package docker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/moby/moby/api/types/container"
)

var testGateway = ShareNames{Machine: "studio-01", GatewaySuffix: "web.example.com"}

func TestGatewayName(t *testing.T) {
	for host, want := range map[string]string{
		"api.test":    "api--studio-01.web.example.com",
		"API.v2.test": "api-v2--studio-01.web.example.com",
		// Outside the TLD, and longer than one label can be.
		"api.example.com":                 "",
		strings.Repeat("a", 60) + ".test": "",
		"xn.test":                         "",
		"xn--caf-dma.test":                "",
	} {
		if got, ok := testGateway.GatewayName(host, "test"); got != want || ok != (want != "") {
			t.Errorf("GatewayName(%s) = %q, %v; want %q", host, got, ok, want)
		}
	}
	for _, p := range []ShareNames{{}, testPeer, {GatewaySuffix: "web.example.com"}} {
		if got, ok := p.GatewayName("api.test", "test"); ok {
			t.Errorf("%+v derives %q", p, got)
		}
	}
	one, _ := ShareNames{Machine: "01", GatewaySuffix: "web.example.com"}.GatewayName("api-studio.test", "test")
	if two, _ := testGateway.GatewayName("api.test", "test"); one == two {
		t.Errorf("two machines derive %q", one)
	}
	if n, ok := testGateway.PeerName("api.test", "test"); ok {
		t.Errorf("a peer name without a Peer suffix: %q", n)
	}
}

// A gateway alone needs neither a Team root nor a Peer suffix.
func TestSharingThroughAGateway(t *testing.T) {
	cfg := config.Default()
	cfg.Machine, cfg.GatewaySuffix = "studio-01", "web.example.com"
	s := SharingOf(cfg, nil)
	if !s.GatewayOnly() || s.Served() != testGateway || s.Gateway.MissingNote() != "address is not configured" || s.PeerServices() != nil {
		t.Errorf("without an address: %+v, services %v", s, s.PeerServices())
	}
	cfg.Address = "100.89.88.2"
	if s = SharingOf(cfg, nil); len(s.Gateway.Missing) != 0 || !slices.Equal(s.PeerServices(), []string{PeerRelay.Role}) {
		t.Errorf("with an address: %+v, services %v", s, s.PeerServices())
	}
	// Peer names not signed for yet: the gateway ones are served all the same.
	cfg.PeerSuffix = "mesh.internal"
	if s = SharingOf(cfg, nil); s.GatewayOnly() || s.Served() != testGateway || len(s.PeerServices()) != 2 {
		t.Errorf("with a Peer suffix: %+v, services %v", s, s.PeerServices())
	}
	cfg.Machine = ""
	if s = SharingOf(cfg, nil); s.Served() != (ShareNames{}) || !slices.Equal(s.Gateway.Missing, []string{"machine"}) {
		t.Errorf("without a machine label: %+v", s)
	}
}

// The gateway name answers on the mesh and on this machine, with one leaf of the
// local CA; an unshared route gets none, and nothing is signed for a peer.
func TestGatewayRoutes(t *testing.T) {
	w := testWatcher(t)
	w.caDir = t.TempDir()
	cfg := config.Default()
	cfg.Machine, cfg.GatewaySuffix = testGateway.Machine, testGateway.GatewaySuffix
	if err := copyPeer(w.caDir, t.TempDir(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := loadShareMaterial(w.caDir).Names(); got != testGateway {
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
		app("zed", proximoHostsLabel, "zed.test, zed--studio-01.web.example.com", port, "80", proximoShareLabel, "true"),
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
	cfg.Machine, cfg.GatewaySuffix, cfg.Address = testGateway.Machine, testGateway.GatewaySuffix, "100.89.88.2"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	got := materializedCompose(t)
	if !strings.Contains(got, "\n  peer-relay:\n") || strings.Contains(got, "\n  peer-dns:\n") {
		t.Error("want the peer relay and no peer DNS service")
	}
	dir, _ := StackDir()
	if env := string(mustRead(t, filepath.Join(dir, ".env"))); !strings.Contains(env, "\nPROXIMO_GATEWAY_TAIL=--studio-01.web.example.com\n") {
		t.Errorf(".env does not name the gateway:\n%s", env)
	}
}

// One gateway name leads to one app, whatever the paths; the routes that split a
// host by path split its name too.
func TestGatewayNameBelongsToOneApp(t *testing.T) {
	shared := func(name, hosts, path string) container.Summary {
		return app(name, proximoHostsLabel, hosts, proximoPortLabel, "80", proximoShareLabel, "true", proximoPathLabel, path)
	}
	startDaemon(t, testWatcher(t), nil, append(stackServices(),
		shared("dash", "a-b.test", "/p"), shared("dot", "a.b.test", "/"),
		shared("site", "site.test", "/"), shared("site-api", "site.test", "/api"),
		withHealth(app("slow", proximoHostsLabel, "slow.test", proximoPortLabel, "80", proximoShareLabel, "true"), container.Starting),
	)...)
	routes, err := Routes(t.Context(), "test", testGateway)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Route{}
	for _, r := range routes {
		got[r.Container] = r
	}
	if d := got["dash"]; d.Gateway != "a-b--studio-01.web.example.com" || d.GatewayNote != "" {
		t.Errorf("the first claimant: %q, %q", d.Gateway, d.GatewayNote)
	}
	if d := got["dot"]; d.Gateway != "" || d.GatewayNote != "the gateway name a-b--studio-01.web.example.com already belongs to dash" {
		t.Errorf("the other host: %q, %q", d.Gateway, d.GatewayNote)
	}
	for _, c := range []string{"site", "site-api"} {
		if r := got[c]; r.Gateway != "site--studio-01.web.example.com" || r.GatewayNote != "" {
			t.Errorf("%s: %q, %q", c, r.Gateway, r.GatewayNote)
		}
	}
	// Not served yet, and already listed for the host resolver.
	if s := got["slow"]; s.Kind() != RowFlagged || !slices.Contains(GatewayNames(routes), "slow--studio-01.web.example.com") {
		t.Errorf("a starting container: %+v in %v", s, GatewayNames(routes))
	}
}

// A traefik.* rule keeps a gateway name it matches, on whichever container it is.
func TestGatewayNameClaimedByANativeRule(t *testing.T) {
	startDaemon(t, testWatcher(t), nil, append(stackServices(),
		app("api", proximoHostsLabel, "api.test", proximoPortLabel, "80", proximoShareLabel, "true"),
		app("hybrid", proximoHostsLabel, "h.test", proximoPortLabel, "80", "traefik.enable", "true",
			"traefik.http.routers.r.rule", "Host(`api--studio-01.web.example.com`)"),
	)...)
	routes, err := Routes(t.Context(), "test", testGateway)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range routes {
		if r.Host == "api.test" && (r.Gateway != "" || !strings.Contains(r.GatewayNote, "traefik.* rule on hybrid")) {
			t.Errorf("api: %q, %q", r.Gateway, r.GatewayNote)
		}
	}
}

// A path beats the whole host on every entrypoint, however long the names make the
// other rule, and sharing changes nothing about the rule for the TLD.
func TestPathOutranksTheWholeHost(t *testing.T) {
	cs := func(share string) []container.Summary {
		return append(stackServices(),
			app("root", proximoHostsLabel, "site.test", proximoPortLabel, "80", proximoShareLabel, share),
			app("sub", proximoHostsLabel, "site.test", proximoPortLabel, "80", proximoPathLabel, "/a"),
			app("subsub", proximoHostsLabel, "site.test", proximoPortLabel, "80", proximoPathLabel, "/a/b"))
	}
	rule := map[string]string{}
	for _, share := range []string{"false", "true"} {
		by := map[string]routedContainer{}
		for _, rc := range planOf(t, testGateway, cs(share)...).routes {
			by[rc.name] = rc
		}
		longest := max(len(routerRule(by["root"])), len(hostRule(by["root"].sharedHosts(), "")))
		if a, b := by["sub"].priority, by["subsub"].priority; a <= longest || b <= a {
			t.Errorf("share=%s: priorities %d and %d, over a rule of %d", share, a, b, longest)
		}
		rule[share] = routerRule(by["root"])
	}
	if rule["true"] != rule["false"] {
		t.Errorf("sharing changes the local rule: %s, then %s", rule["false"], rule["true"])
	}
}
