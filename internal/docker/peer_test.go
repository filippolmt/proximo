package docker

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/tls"
)

var testPeer = ShareNames{Machine: "studio-01", PeerSuffix: "mesh.internal"}

func sharedRoute(hosts []string, ns string) routedContainer {
	rc := routedContainer{name: "api", safe: "api", hosts: hosts, proximo: true, share: true, ns: ns, port: 80}
	rc.qualifyHosts("test")
	return rc
}

func TestPeerHosts(t *testing.T) {
	cases := map[string]struct {
		rc      routedContainer
		want    []string
		outside []string
	}{
		"bare and qualified": {sharedRoute([]string{"api.test"}, "shop"),
			[]string{"api.studio-01.mesh.internal", "api.shop.studio-01.mesh.internal"}, nil},
		"multi-label host keeps its base": {sharedRoute([]string{"api.v2.test"}, "shop"),
			[]string{"api.v2.studio-01.mesh.internal", "api.v2.shop.studio-01.mesh.internal"}, nil},
		"host already carries its Namespace": {sharedRoute([]string{"api.shop.test"}, "shop"),
			[]string{"api.shop.studio-01.mesh.internal"}, nil},
		"outside a Compose project": {sharedRoute([]string{"api.test"}, ""),
			[]string{"api.studio-01.mesh.internal"}, nil},
		"outside the TLD": {sharedRoute([]string{"api.example.com", "api.test"}, ""),
			[]string{"api.studio-01.mesh.internal"}, []string{"api.example.com"}},
		"longer than 253 octets": {sharedRoute([]string{strings.Repeat(strings.Repeat("a", 60)+".", 4) + "test"}, ""),
			nil, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, outside, _ := tc.rc.peerHosts("test", testPeer)
			if !slices.Equal(got, tc.want) || !slices.Equal(outside, tc.outside) {
				t.Errorf("peerHosts = %v, %v; want %v, %v", got, outside, tc.want, tc.outside)
			}
		})
	}
	// A name DNS cannot carry is reported, not silently dropped.
	long := strings.Repeat(strings.Repeat("a", 60)+".", 4) + "test"
	if _, _, tooLong := sharedRoute([]string{long}, "").peerHosts("test", testPeer); !slices.Equal(tooLong, []string{long}) {
		t.Errorf("tooLong = %v, want [%s]", tooLong, long)
	}
	// A container that lost its Bare host to a Collision keeps only what it
	// still serves.
	rc := sharedRoute([]string{"api.test"}, "shop")
	rc.hosts = []string{"api.shop.test"}
	if got, _, _ := rc.peerHosts("test", testPeer); !slices.Equal(got, []string{"api.shop.studio-01.mesh.internal"}) {
		t.Errorf("after a lost Collision, peerHosts = %v", got)
	}
}

// The peer router is the local one through other names, on the peer entrypoint:
// same service, same middleware chain, Host never rewritten. The redirect stays
// local: no peer reaches the web entrypoint.
func TestRenderRouterPeer(t *testing.T) {
	rc := sharedRoute([]string{"api.test"}, "shop")
	rc.redirect = true
	rc.mw = middlewareSet{cors: &corsSpec{allowAll: true}}
	local := string(renderRouter(rc))
	rc.peer, _, _ = rc.peerHosts("test", testPeer)
	out := string(renderRouter(rc))

	if !strings.HasPrefix(out, strings.Split(local, "  middlewares:")[0]) {
		t.Errorf("the local routers changed:\n%s", out)
	}
	peerRule := "\"Host(`api.studio-01.mesh.internal`) || Host(`api.shop.studio-01.mesh.internal`)\""
	want := "    proximo-api-peer:\n      entryPoints:\n        - peer,proximo\n      rule: " + peerRule + "\n      service: proximo-api\n      middlewares:\n        - proximo-api-cors\n      tls: {}\n"
	if !strings.Contains(out, want) {
		t.Errorf("missing\n%s\nin\n%s", want, out)
	}
	if strings.Contains(out, "-peer-redirect") || strings.Count(out, "        - web\n") != 1 {
		t.Errorf("want the local router alone on web:\n%s", out)
	}
	if strings.Contains(out, "Host:") || strings.Contains(out, "customRequestHeaders") {
		t.Errorf("the peer router rewrites a header:\n%s", out)
	}
}

// The peer relay reaches the peer entrypoint alone, so a router on it is a
// router on the mesh: over everything the Watcher writes in every routing case,
// the peer routers and no other are there.
func TestOnlyPeerRoutersUseThePeerEntryPoint(t *testing.T) {
	files, err := filepath.Glob("testdata/routeplan/*.golden")
	if err != nil {
		t.Fatal(err)
	}
	router := regexp.MustCompile(`(?m)^    (\S+):\n      entryPoints:\n((?:        - .+\n)+)`)
	peers := 0
	for _, f := range files {
		for _, m := range router.FindAllStringSubmatch(string(mustRead(t, f)), -1) {
			isPeer := strings.HasSuffix(m[1], "-peer")
			if isPeer {
				peers++
			}
			if onPeer := m[2] == "        - peer,proximo\n"; onPeer != isPeer || strings.Contains(m[2], "peer") != isPeer {
				t.Errorf("%s: router %s is on\n%s", f, m[1], m[2])
			}
		}
	}
	if peers == 0 {
		t.Error("no case has a peer router")
	}
}

// No label can put a native router on the peer entrypoint: Traefik splits an
// entryPoints label on its commas, and a router that names no entrypoint gets
// the asDefault ones. Everything else the peer entrypoint does is websecure's,
// merged from it. The relay targets it, and the host never publishes it.
func TestThePeerEntryPointIsForPeerRoutersAlone(t *testing.T) {
	yml := string(mustRead(t, "assets/traefik/traefik.yml"))
	for name, want := range map[string]string{
		"web":       "\n  web:\n    address: \":80\"\n    asDefault: true\n",
		"websecure": "\n  websecure: &websecure\n    address: \":443\"\n    asDefault: true\n",
		"peer":      "\n  peer,proximo:\n    <<: *websecure\n    address: \":8443\"\n    asDefault: false\n\n",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("traefik.yml: want the %s entrypoint to be%s", name, want)
		}
	}
	cfg := config.Default()
	cfg.Address = "100.89.88.2"
	if got := peerRelayService(cfg); !strings.Contains(got, `PROXIMO_RELAY_TARGET: "traefik:8443"`) {
		t.Errorf("the relay does not target the peer entrypoint:\n%s", got)
	}
	if compose := string(mustRead(t, "assets/docker-compose.yml")); strings.Contains(compose, "8443") {
		t.Error("docker-compose.yml mentions the peer entrypoint's port: it must never be published")
	}
}

// An unshared route renders exactly as it did before sharing existed.
func TestRenderRouterUnsharedIsUnchanged(t *testing.T) {
	rc := sharedRoute([]string{"api.test"}, "shop")
	rc.share = false
	if out := string(renderRouter(rc)); strings.Contains(out, "-peer") {
		t.Errorf("an unshared route has a peer router:\n%s", out)
	}
}

// peerCA is a stack's ca directory holding this machine's peer material, minted
// by the whole ceremony (team root, CSR, intermediate), and the team root. Each
// call is a new ceremony. It needs the home localCA sets.
func peerCA(t *testing.T) (caDir string, root *x509.Certificate) {
	t.Helper()
	rootPEM, rootKey, err := tls.NewTeamRoot("mesh.internal")
	if err != nil {
		t.Fatal(err)
	}
	csr, err := tls.MachineCSR("studio-01", "mesh.internal")
	if err != nil {
		t.Fatal(err)
	}
	intPEM, err := tls.SignIntermediate(rootPEM, rootKey, csr, "studio-01", "mesh.internal")
	if err != nil {
		t.Fatal(err)
	}
	if err := tls.InstallIntermediate(intPEM); err != nil {
		t.Fatal(err)
	}
	certDir, err := tls.Dir()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Machine, cfg.PeerSuffix, cfg.TeamRoot = "studio-01", "mesh.internal", "/team-root.crt"
	caDir = t.TempDir()
	if err := copyPeer(caDir, certDir, cfg); err != nil {
		t.Fatal(err)
	}
	if loadShareMaterial(caDir) == nil {
		t.Fatal("no peer material loaded")
	}
	block, _ := pem.Decode(rootPEM)
	root, _ = x509.ParseCertificate(block.Bytes)
	return caDir, root
}

// peerWatcher is a testWatcher on a machine that shares.
func peerWatcher(t *testing.T) *Watcher {
	t.Helper()
	w := testWatcher(t)
	w.caDir, _ = peerCA(t) // reconcile reloads the material from here
	return w
}

// Nothing peer is copied into the stack until every value the peer router
// needs is configured, so an unconfigured machine's stack is today's.
func TestCopyPeerIsInertUnconfigured(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	certDir, _ := tls.Dir()
	caDir := t.TempDir()
	cfg := config.Default()
	cfg.Machine, cfg.PeerSuffix = "studio-01", "mesh.internal"
	if err := copyPeer(caDir, certDir, cfg); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(caDir); len(entries) != 0 {
		t.Errorf("peer files copied with team-root and intermediate missing: %v", entries)
	}
	if loadShareMaterial(caDir) != nil {
		t.Error("peer material loaded from an empty directory")
	}
}

func TestShareIgnoredOnATCPRoute(t *testing.T) {
	c := makeSummary(map[string]string{
		proximoHostsLabel:   "db.test",
		proximoTCPPortLabel: "5432",
		proximoShareLabel:   "true",
	})
	rc, _, info := classify(t.Context(), failInspect(t), c, "test")
	if rc.share || !slices.Contains(info.tcpIgnoredHTTP, proximoShareLabel) {
		t.Errorf("share = %v, ignored = %v; want the label dropped and reported", rc.share, info.tcpIgnoredHTTP)
	}
}

func TestServedRoutesCarryPeerNames(t *testing.T) {
	shared := sharedRoute([]string{"api.test"}, "shop")
	plain := routedContainer{name: "web", safe: "web", hosts: []string{"web.test"}, proximo: true, port: 80}
	loser := sharedRoute([]string{"api.test"}, "blog")
	loser.name = "blog-api"
	db := routedContainer{name: "db", safe: "db", hosts: []string{"db.test"}, proximo: true, tcpPorts: []int{5432}, tcpTLS: tcpTLSTerminate, shareTCP: true}
	res := resolveRoutes([]routedContainer{shared, plain, loser, db})
	rows := servedRoutes(res, "test", testPeer)

	byKey := map[string]Route{}
	for _, r := range rows {
		byKey[r.Container+" "+r.Host] = r
	}
	if r := byKey["api api.test"]; !r.Share || r.Peer != "api.studio-01.mesh.internal" || r.PeerQualified != "api.shop.studio-01.mesh.internal" {
		t.Errorf("shared row = %+v", r)
	}
	if r := byKey["web web.test"]; r.Share || r.Peer != "" {
		t.Errorf("unshared row = %+v", r)
	}
	// The container that lost the Collision keeps only its Qualified peer name.
	if r := byKey["blog-api api.test"]; !r.Collision || r.Peer != "" || r.PeerQualified != "api.blog.studio-01.mesh.internal" {
		t.Errorf("collision row = %+v", r)
	}
	if r := byKey["db db.test"]; !r.ShareTCP {
		t.Errorf("TCP row = %+v, want the ignored label flagged", r)
	}
	// Without peer names (a value missing), the label still shows.
	rows = servedRoutes(res, "test", ShareNames{})
	for _, r := range rows {
		if r.Container == "api" && (!r.Share || r.Peer != "") {
			t.Errorf("unserved shared row = %+v", r)
		}
	}
}

// A replica set is shared as one route: replicas merge whatever their
// proximo.share says, and the route is shared when any of them asks.
func TestReplicasMergeAcrossShare(t *testing.T) {
	a := sharedRoute([]string{"api.test"}, "shop")
	b := a
	b.name, b.share = "api-2", false
	res := resolveRoutes([]routedContainer{b, a})
	if len(res.kept) != 1 || len(res.collisions) != 0 || !res.kept[0].share || len(res.kept[0].backends()) != 2 {
		t.Fatalf("kept = %+v, collisions = %+v", res.kept, res.collisions)
	}
}
