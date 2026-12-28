package docker

import (
	"crypto/x509"
	"slices"
	"strings"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/tls"
)

// SharingState is how far this machine is configured for peer sharing
// (docs/architecture.md#the-sharing-states). The states are ordered: each one
// has everything the one before it has.
type SharingState int

const (
	// SharingNotConfigured: the machine label or the Peer suffix is missing, so
	// there are no peer names.
	SharingNotConfigured SharingState = iota
	// SharingNamesKnown: peer names can be derived, and no route answers on them.
	SharingNamesKnown
	// SharingServed: the Team root and a matching Intermediate are there too, so
	// a shared route answers on its peer names.
	SharingServed
	// SharingResolvable: a usable address too, so those names resolve.
	SharingResolvable
)

// Sharing is the one answer to "is sharing on". Every reader that needs to know
// starts here and asks its own question of it.
type Sharing struct {
	State SharingState
	// Names is what peer names derive from: the zero value when not configured.
	Names PeerNames
	// Missing lists the values this machine lacks, as the words of the config
	// subcommands, in the order `proximo status` names them. A value that cannot
	// be used is missing: an Intermediate constrained to another machine label
	// or Peer suffix, an address that is not IPv4.
	Missing []string
}

// ReadSharing is SharingOf with the installed Intermediate; one that cannot be
// read is missing.
func ReadSharing(cfg config.Config) Sharing {
	intermediate, err := tls.Intermediate()
	if err != nil {
		intermediate = nil
	}
	return SharingOf(cfg, intermediate)
}

// SharingOf derives the sharing state from the configuration and the installed
// Intermediate, nil when there is none.
func SharingOf(cfg config.Config, intermediate *x509.Certificate) Sharing {
	// Judged again here: a value saved before config address refused IPv6, or a
	// hand-edited file, must not yield a peer service that crash-loops.
	_, addressErr := config.ParseAddress(cfg.Address)
	matching := intermediate != nil && tls.IntermediateSubtree(intermediate) == tls.MachineSubtree(cfg.Machine, cfg.PeerSuffix)

	var s Sharing
	for _, v := range []struct {
		name string
		ok   bool
	}{
		{"machine", cfg.Machine != ""}, {"peer-suffix", cfg.PeerSuffix != ""},
		{"address", addressErr == nil}, {"team-root", cfg.TeamRoot != ""},
		{"intermediate", matching},
	} {
		if !v.ok {
			s.Missing = append(s.Missing, v.name)
		}
	}
	switch {
	case s.lacks("machine") || s.lacks("peer-suffix"):
		return s
	case s.lacks("team-root") || s.lacks("intermediate"):
		s.State = SharingNamesKnown
	case s.lacks("address"):
		s.State = SharingServed
	default:
		s.State = SharingResolvable
	}
	s.Names = PeerNames{Machine: cfg.Machine, Suffix: cfg.PeerSuffix}
	return s
}

func (s Sharing) lacks(value string) bool { return slices.Contains(s.Missing, value) }

// HasPeerServices reports whether the peer DNS service and the peer relay
// belong in the stack: they need peer names and an address to answer with, and
// no certificate, so the question cuts across the states.
func (s Sharing) HasPeerServices() bool {
	return s.State >= SharingNamesKnown && !s.lacks("address")
}

// MissingNote says which values are missing: "address and intermediate are not
// configured".
func (s Sharing) MissingNote() string {
	switch n := len(s.Missing); n {
	case 0:
		return ""
	case 1:
		return s.Missing[0] + " is not configured"
	default:
		return strings.Join(s.Missing[:n-1], ", ") + " and " + s.Missing[n-1] + " are not configured"
	}
}

// PeerValueCommand is the command that supplies a missing value. For the
// Intermediate that is the CSR, the first step of getting one. A word that is
// not in Missing's vocabulary has none: "".
func PeerValueCommand(value string) string {
	switch value {
	case "machine":
		return "proximo config machine <label>"
	case "peer-suffix":
		return "proximo config peer-suffix <suffix>"
	case "address":
		return "proximo config address <ip>"
	case "team-root":
		return "proximo config team-root <path>"
	case "intermediate":
		return "proximo config csr"
	}
	return ""
}
