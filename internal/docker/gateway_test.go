package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
)

var testGateway = PeerNames{Machine: "studio-01", Gateway: "web.example.com"}

func TestGatewayName(t *testing.T) {
	for host, want := range map[string]string{
		"api.test":    "api-studio-01.web.example.com",
		"API.v2.test": "api-v2-studio-01.web.example.com",
		// Outside the TLD, and longer than one label can be.
		"api.example.com":                 "",
		strings.Repeat("a", 60) + ".test": "",
	} {
		if got, ok := testGateway.GatewayName(host, "test"); got != want || ok != (want != "") {
			t.Errorf("GatewayName(%s) = %q, %v; want %q", host, got, ok, want)
		}
	}
	for _, p := range []PeerNames{{}, testPeer, {Gateway: "web.example.com"}} {
		if got, ok := p.GatewayName("api.test", "test"); ok {
			t.Errorf("%+v derives %q", p, got)
		}
	}
	if n, ok := testGateway.Name("api.test", "test"); ok {
		t.Errorf("a peer name without a Peer suffix: %q", n)
	}
}

// A gateway alone needs neither a Team root nor a Peer suffix.
func TestSharingThroughAGateway(t *testing.T) {
	cfg := config.Default()
	cfg.Machine, cfg.GatewaySuffix = "studio-01", "web.example.com"
	s := SharingOf(cfg, nil)
	if !s.GatewayOnly() || s.Served() != testGateway || s.GatewayMissingNote() != "address is not configured" || s.PeerServices() != nil {
		t.Errorf("without an address: %+v, services %v", s, s.PeerServices())
	}
	cfg.Address = "100.89.88.2"
	if s = SharingOf(cfg, nil); len(s.GatewayMissing) != 0 || !slices.Equal(s.PeerServices(), []string{PeerRelay.Role}) {
		t.Errorf("with an address: %+v, services %v", s, s.PeerServices())
	}
	// Peer names not signed for yet: the gateway ones are served all the same.
	cfg.PeerSuffix = "mesh.internal"
	if s = SharingOf(cfg, nil); s.GatewayOnly() || s.Served() != testGateway || len(s.PeerServices()) != 2 {
		t.Errorf("with a Peer suffix: %+v, services %v", s, s.PeerServices())
	}
	cfg.Machine = ""
	if s = SharingOf(cfg, nil); s.Served() != (PeerNames{}) || !slices.Equal(s.GatewayMissing, []string{"machine"}) {
		t.Errorf("without a machine label: %+v", s)
	}
}

// The gateway name answers on the mesh and on this machine, with one leaf of the
// local CA; an unshared route gets none, and nothing is signed for a peer.
func TestGatewayRoutes(t *testing.T) {
	w := testWatcher(t)
	w.caDir = t.TempDir()
	cfg := config.Default()
	cfg.Machine, cfg.GatewaySuffix = testGateway.Machine, testGateway.Gateway
	if err := copyPeer(w.caDir, t.TempDir(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := loadPeerMaterial(w.caDir).Names(); got != testGateway {
		t.Fatalf("the watcher reads %+v", got)
	}
	port := proximoPortLabel
	d := startDaemon(t, w, nil, append(stackServices(),
		app("shop/api-1", proximoHostsLabel, "api.test", port, "80", proximoShareLabel, "true"),
		app("shop/web-1", proximoHostsLabel, "web.test", port, "80"),
		// Derives the name dots.a derives, and loses it to the first in order.
		app("one", proximoHostsLabel, "a.b.test", port, "80", proximoShareLabel, "true"),
		app("two", proximoHostsLabel, "a-b.test", port, "80", proximoShareLabel, "true"),
		// Declares the name outright: it is not listed twice.
		app("zed", proximoHostsLabel, "zed.test, zed-studio-01.web.example.com", port, "80", proximoShareLabel, "true"),
	)...)
	checkGolden(t, "gateway", d.pass(t, w, testGateway))

	// Withdrawn with the value.
	cfg.GatewaySuffix = ""
	if err := copyPeer(w.caDir, t.TempDir(), cfg); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(w.caDir); len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestGatewayAloneRunsTheRelayAlone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Machine, cfg.GatewaySuffix, cfg.Address = testGateway.Machine, testGateway.Gateway, "100.89.88.2"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	got := materializedCompose(t)
	if !strings.Contains(got, "\n  peer-relay:\n") || strings.Contains(got, "\n  peer-dns:\n") {
		t.Error("want the peer relay and no peer DNS service")
	}
	dir, _ := StackDir()
	if env := string(mustRead(t, filepath.Join(dir, ".env"))); !strings.Contains(env, "\nPROXIMO_GATEWAY_TAIL=-studio-01.web.example.com\n") {
		t.Errorf(".env does not name the gateway:\n%s", env)
	}
}
