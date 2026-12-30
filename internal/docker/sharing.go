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
	// GatewayMissing lists what the gateway names lack, in the same words, and
	// is nil on a machine with no Gateway suffix. They need no certificate of
	// the team's, so they do not take part in State.
	GatewayMissing []string
	// Gateway is true when a Gateway suffix is configured.
	Gateway bool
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
	if s.Gateway = cfg.GatewaySuffix != ""; s.Gateway {
		for _, v := range []string{"machine", "address"} {
			if s.lacks(v) {
				s.GatewayMissing = append(s.GatewayMissing, v)
			}
		}
		if cfg.Machine != "" {
			s.Names = PeerNames{Machine: cfg.Machine, Gateway: cfg.GatewaySuffix}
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
	s.Names.Machine, s.Names.Suffix = cfg.Machine, cfg.PeerSuffix
	return s
}

func (s Sharing) lacks(value string) bool { return slices.Contains(s.Missing, value) }

// GatewayOnly reports a machine that shares through a gateway and has no Peer
// suffix: what its peer names would lack is not missing.
func (s Sharing) GatewayOnly() bool { return s.Gateway && s.lacks("peer-suffix") }

// Served is the names the watcher serves shared routes on: peer names only once
// there is an Intermediate to sign for them, gateway names as soon as they can
// be derived. The zero value when there are none.
func (s Sharing) Served() PeerNames {
	n := s.Names
	if s.State < SharingServed {
		n.Suffix = ""
	}
	if n.Suffix == "" && n.Gateway == "" {
		return PeerNames{}
	}
	return n
}

// PeerServices lists the roles of the peer services that belong in the stack.
// Each needs an address to answer on and no certificate, so the question cuts
// across the states: the peer DNS service answers peer names alone, the relay
// carries gateway names too.
func (s Sharing) PeerServices() []string {
	switch {
	case s.lacks("address"):
		return nil
	case s.State >= SharingNamesKnown:
		return []string{PeerDNS.Role, PeerRelay.Role}
	case s.Names.Gateway != "":
		return []string{PeerRelay.Role}
	}
	return nil
}

// MissingNote says which values are missing: "address and intermediate are not
// configured".
func (s Sharing) MissingNote() string { return missingNote(s.Missing) }

// GatewayMissingNote is MissingNote for what the gateway names lack.
func (s Sharing) GatewayMissingNote() string { return missingNote(s.GatewayMissing) }

func missingNote(missing []string) string {
	switch n := len(missing); n {
	case 0:
		return ""
	case 1:
		return missing[0] + " is not configured"
	default:
		return strings.Join(missing[:n-1], ", ") + " and " + missing[n-1] + " are not configured"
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
