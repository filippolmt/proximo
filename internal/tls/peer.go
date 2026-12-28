package tls

import (
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/filippolmt/proximo/internal/platform"
)

// teamRootName is the state home's copy of the team root, in the TLS directory.
const teamRootName = "team-root.pem"

// TeamRoot is a parsed team root certificate.
type TeamRoot struct{ cert *x509.Certificate }

// ParseTeamRoot reads the first certificate in pemBytes. It judges nothing:
// Validate does.
func ParseTeamRoot(pemBytes []byte) (TeamRoot, error) {
	c, err := parseCertPEM(pemBytes)
	return TeamRoot{c}, err
}

// Validate refuses a team root that could sign outside the Peer
// suffix. It is the one peer value whose rule is checked completely, and the
// one with the largest consequence: proximo installs this certificate into a
// trust store that serves a colleague's real browsing (ADR 0010).
//
// Constraining dNSName alone is not enough — under RFC 5280 a name type absent
// from the permitted subtrees is unrestricted — so every IP range, every email
// address and every URI must be excluded too.
func (t TeamRoot) Validate(suffix string) error {
	c := t.cert
	var missing []string
	if !c.IsCA {
		missing = append(missing, "it is not a CA")
	}
	// The local CA leaves the macOS keychain by a common-name match, which is
	// a substring match: this name would go with it.
	if strings.Contains(strings.ToLower(c.Subject.CommonName), strings.ToLower(caCommonName)) {
		missing = append(missing, fmt.Sprintf("its common name contains %q, the local CA's", caCommonName))
	}
	covered, outside := permittedSubtrees(c.PermittedDNSDomains, suffix)
	if !covered {
		missing = append(missing, fmt.Sprintf("its permitted DNS subtree does not cover %s", suffix))
	}
	if len(outside) > 0 {
		missing = append(missing, fmt.Sprintf("it permits %s, outside %s", strings.Join(outside, ", "), suffix))
	}
	missing = append(missing, nameTypeFaults(c)...)
	if len(missing) > 0 {
		return fmt.Errorf("refused: %s", strings.Join(missing, "; "))
	}
	return nil
}

// Subtree is the one permitted DNS subtree that contains every other, which is
// the Peer suffix the root was minted for, or "" when there is none.
func (t TeamRoot) Subtree() string {
	for _, raw := range t.cert.PermittedDNSDomains {
		subtree := strings.ToLower(strings.TrimPrefix(raw, "."))
		if _, outside := permittedSubtrees(t.cert.PermittedDNSDomains, subtree); len(outside) == 0 {
			return subtree
		}
	}
	return ""
}

// SHA256 is the team root's SHA-256 as openssl prints it, the form a team
// publishes: colon-separated upper-case hex.
func (t TeamRoot) SHA256() string {
	sum := sha256.Sum256(t.cert.Raw)
	return strings.ReplaceAll(fmt.Sprintf("% X", sum[:]), " ", ":")
}

// SHA1 is the selector `security delete-certificate -Z` takes: it names exactly
// one certificate, where -c matches a substring of a common name the team chose.
func (t TeamRoot) SHA1() string {
	return fmt.Sprintf("%X", sha1.Sum(t.cert.Raw))
}

// Store keeps a copy of the team root in the state home and returns its path.
// Only the certificate Validate judged is copied: on Linux the whole file
// reaches the trust store, with whatever follows the first block.
func (t TeamRoot) Store() (string, error) {
	path, err := pathIn(teamRootName)
	if err != nil {
		return "", err
	}
	return path, platform.AtomicWrite(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: t.cert.Raw}), 0o644)
}

// nameTypeFaults lists what leaves a CA's name constraints open: constraints
// not marked critical, and any name type — IP, email, URI — not excluded
// entirely. The team root and every intermediate are held to it alike.
func nameTypeFaults(c *x509.Certificate) []string {
	var faults []string
	if !c.PermittedDNSDomainsCritical {
		faults = append(faults, "its name constraints are not marked critical")
	}
	if !excludesAll(c.ExcludedIPRanges, "0.0.0.0/0") || !excludesAll(c.ExcludedIPRanges, "::/0") {
		faults = append(faults, "it does not exclude every IP address (0.0.0.0/0 and ::/0)")
	}
	if !slices.Contains(c.ExcludedEmailAddresses, "") {
		faults = append(faults, "it does not exclude every email address")
	}
	if !slices.Contains(c.ExcludedURIDomains, "") {
		faults = append(faults, "it does not exclude every URI")
	}
	return faults
}

func parseCertPEM(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("not a PEM certificate")
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse certificate: %w", err)
	}
	return c, nil
}

// permittedSubtrees reports whether one permitted DNS subtree is the suffix
// itself, and lists every one that is not at or beneath it. Covering the suffix
// is not enough: an ancestor, or a second unrelated subtree, would let the root
// sign outside it (constraint 7, docs/sharing.md#constraints). Go writes a subdomains-only subtree with a
// leading dot.
func permittedSubtrees(permitted []string, suffix string) (covered bool, outside []string) {
	for _, raw := range permitted {
		p := strings.ToLower(strings.TrimPrefix(raw, "."))
		switch {
		case p == suffix:
			covered = true
		case !strings.HasSuffix(p, "."+suffix):
			outside = append(outside, raw)
		}
	}
	return covered, outside
}

func excludesAll(ranges []*net.IPNet, cidr string) bool {
	_, want, _ := net.ParseCIDR(cidr)
	for _, r := range ranges {
		if r.String() == want.String() {
			return true
		}
	}
	return false
}
