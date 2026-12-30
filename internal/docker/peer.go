package docker

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/tls"
)

// proximoShareLabel opts a route in to being served on its peer names
// (docs/routing.md#proximoshare--share-a-route-with-colleagues). A pure switch: it carries no name, no policy
// and no suffix, which are machine configuration.
const proximoShareLabel = "proximo.share"

// The peer material the CLI copies into the stack's ca directory, beside the
// local CA: the names alone (peer.json) for a gateway, the certificate and key too
// once every value peer names need is configured. Its absence is the unconfigured
// machine: the watcher reads nothing, emits no peer router and issues no peer leaf.
const (
	peerFile             = "peer.json"
	peerIntermediateFile = "intermediate.pem"
	peerKeyFile          = "machine-key.pem"
)

// ShareNames is what deriving the names of a shared route needs: this machine's
// label, the Peer suffix and the Gateway suffix, each suffix empty when it is
// not configured. The zero value derives nothing.
type ShareNames struct {
	// "suffix" is what a watcher of an earlier version reads.
	Machine       string `json:"machine"`
	PeerSuffix    string `json:"suffix,omitempty"`
	GatewaySuffix string `json:"gateway,omitempty"`
}

// HasPeerNames reports whether there is a machine label and a Peer suffix to
// derive peer names from.
func (p ShareNames) HasPeerNames() bool { return p.Machine != "" && p.PeerSuffix != "" }

// IsPeerName reports whether host is one of this machine's peer names, by the
// same exact comparison --host makes. The zero value has none.
func (p ShareNames) IsPeerName(host string) bool {
	return p.HasPeerNames() && strings.HasSuffix(strings.ToLower(host), "."+tls.MachineSubtree(p.Machine, p.PeerSuffix))
}

// PeerName derives the peer name of a local host: the host with .<tld> replaced by
// .<machine>.<suffix>. It refuses a host outside the TLD, and a name DNS could
// not carry — longer than 253 octets or with a label longer than 63.
func (p ShareNames) PeerName(host, tld string) (string, bool) {
	base, ok := strings.CutSuffix(strings.ToLower(host), "."+tld)
	if !ok || !p.HasPeerNames() {
		return "", false
	}
	return dnsName(base + "." + tls.MachineSubtree(p.Machine, p.PeerSuffix))
}

// GatewayName derives the gateway name of a local host: <host>--<machine> under
// the Gateway suffix, on one label, since the wildcard a gateway presents covers
// one. It refuses what PeerName refuses, and a name that would start with xn--.
func (p ShareNames) GatewayName(host, tld string) (string, bool) {
	base, ok := strings.CutSuffix(strings.ToLower(host), "."+tld)
	if !ok || p.Machine == "" || p.GatewaySuffix == "" {
		return "", false
	}
	n, ok := dnsName(strings.ReplaceAll(base, ".", "-") + config.GatewayTail(p.Machine, p.GatewaySuffix))
	// xn-- announces an encoded international label, which this is not, so a
	// client may refuse it.
	if !ok || strings.HasPrefix(n, "xn--") {
		return "", false
	}
	return n, true
}

// dnsName returns n, and whether DNS can carry it.
func dnsName(n string) (string, bool) {
	if len(n) > 253 {
		return "", false
	}
	for _, l := range strings.Split(n, ".") {
		if len(l) > 63 {
			return "", false
		}
	}
	return n, true
}

// peerHosts derives the peer names of the hosts rc serves, in order. Called on
// a resolved route, it carries the local Collision over: a host rc lost has no
// peer name either. outside lists the hosts that produce none because they lie
// outside the TLD, and tooLong those whose peer name DNS could not carry —
// label faults the watcher reports.
func (rc routedContainer) peerHosts(tld string, p ShareNames) (hosts, outside, tooLong []string) {
	for _, h := range rc.hosts {
		if !strings.HasSuffix(h, "."+tld) {
			outside = append(outside, h)
			continue
		}
		if n, ok := p.PeerName(h, tld); ok {
			hosts = append(hosts, n)
		} else {
			tooLong = append(tooLong, h)
		}
	}
	return hosts, outside, tooLong
}

// copyPeer places the peer material into the stack's ca directory when the
// peer router may be emitted, and removes it otherwise — so withdrawing a
// value withdraws every peer router at the next `up`.
func copyPeer(caDir, certDir string, cfg config.Config) error {
	served := ReadSharing(cfg).Served()
	material := []string{peerIntermediateFile, peerKeyFile}
	stale := []string{peerFile, peerIntermediateFile, peerKeyFile}
	switch {
	case certDir != "" && served.PeerSuffix != "":
		stale = nil
	case served.GatewaySuffix != "":
		// Gateway names are signed by the local CA: the names are all there is.
		served.PeerSuffix, material, stale = "", nil, material
	}
	if stale != nil {
		for _, f := range stale {
			if err := os.Remove(filepath.Join(caDir, f)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		if served.GatewaySuffix == "" {
			return nil
		}
	}
	names, err := json.Marshal(served)
	if err != nil {
		return err
	}
	// Atomic, since the watcher reads them at every reconcile and takes a file
	// half written for a machine that does not share, withdrawing every peer leaf.
	// The names go last: they are what says the rest is there.
	for _, f := range material {
		data, err := os.ReadFile(filepath.Join(certDir, f))
		if err != nil {
			return err
		}
		if err := platform.AtomicWrite(filepath.Join(caDir, f), data, 0o600); err != nil {
			return err
		}
	}
	return platform.AtomicWrite(filepath.Join(caDir, peerFile), names, 0o644)
}

// shareMaterial is the names the watcher serves shared routes on, and what it
// signs peer leaves with: nil without a Peer suffix.
type shareMaterial struct {
	names        ShareNames
	intermediate *x509.Certificate
	intPEM       []byte
	key          *ecdsa.PrivateKey
}

// Names is what the served names derive from, and the zero value without any.
func (m *shareMaterial) Names() ShareNames {
	if m == nil {
		return ShareNames{}
	}
	return m.names
}

// loadShareMaterial reads the peer material from the stack's ca directory, or
// returns nil without a readable peer.json: the unconfigured machine. A missing
// certificate or key withdraws the peer names, and leaves the gateway names.
func loadShareMaterial(caDir string) *shareMaterial {
	raw, err := os.ReadFile(filepath.Join(caDir, peerFile))
	if err != nil {
		return nil
	}
	var names ShareNames
	if json.Unmarshal(raw, &names) != nil || names.Machine == "" || (names.PeerSuffix == "" && names.GatewaySuffix == "") {
		return nil
	}
	gatewayOnly := &shareMaterial{names: ShareNames{Machine: names.Machine, GatewaySuffix: names.GatewaySuffix}}
	if names.PeerSuffix == "" {
		return gatewayOnly
	}
	intermediate, key, err := tls.LoadCA(filepath.Join(caDir, peerIntermediateFile), filepath.Join(caDir, peerKeyFile))
	if err != nil {
		if names.GatewaySuffix == "" {
			return nil
		}
		return gatewayOnly
	}
	return &shareMaterial{
		names: names, intermediate: intermediate, key: key,
		intPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: intermediate.Raw}),
	}
}

// SyncPeer brings a materialized stack's peer material in line with the
// configuration, so a value set while the stack runs takes effect at the
// watcher's next reconcile — and `proximo status`, which reads the
// configuration, never reports names the watcher does not serve. A host with
// no materialized stack has nothing to sync.
func SyncPeer(cfg config.Config) error {
	dir, err := StackDir()
	if err != nil {
		return err
	}
	caDir := filepath.Join(dir, "ca")
	if _, err := os.Stat(caDir); err != nil {
		return nil
	}
	certDir, err := tls.Dir()
	if err != nil {
		return err
	}
	return copyPeer(caDir, certDir, cfg)
}
