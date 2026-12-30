package docker

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
)

// fakeDaemon is a Docker API server over one container list. The Watcher and
// Routes both reach it through the real client, so a case drives the two from
// the same containers without naming anything between them.
type fakeDaemon struct {
	mu         sync.Mutex
	containers []container.Summary
	exposed    map[string][]string // container ID -> exposed ports; inspecting any other container fails
	inspected  map[string]int      // container ID -> inspections
	networks   []string            // "<verb> <container> <network>", one per call
}

func (d *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	w.Header().Set("Api-Version", "1.52")
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) > 3 { // drop the negotiated /v1.xx
		parts = parts[1:]
	}
	switch {
	case parts[len(parts)-1] == "_ping":
	case strings.HasSuffix(r.URL.Path, "/containers/json"):
		_ = json.NewEncoder(w).Encode(d.containers)
	case parts[0] == "containers" && parts[2] == "json":
		id := parts[1]
		d.inspected[id]++
		ports, ok := d.exposed[id]
		if !ok {
			http.Error(w, `{"message":"no answer"}`, http.StatusInternalServerError)
			return
		}
		set := network.PortSet{}
		for _, p := range ports {
			set[network.MustParsePort(p)] = struct{}{}
		}
		_ = json.NewEncoder(w).Encode(container.InspectResponse{ID: id, Config: &container.Config{ExposedPorts: set}})
	case parts[0] == "networks":
		var body network.ConnectRequest
		_ = json.NewDecoder(r.Body).Decode(&body)
		d.networks = append(d.networks, fmt.Sprintf("%s %s %s", parts[2], body.Container, parts[1]))
		_, _ = w.Write([]byte("{}"))
	default:
		http.NotFound(w, r)
	}
}

// pass is one reconcile, rendered as text: the networks it joined and left, the
// files it left in the dynamic directory, the inventory it published, and the
// rows `proximo status` lists for the same containers. Certificates are random,
// so one is shown as the names it covers, and their digest is left out.
func (d *fakeDaemon) pass(t *testing.T, w *Watcher, peer ShareNames) string {
	t.Helper()
	d.inspected, d.networks = map[string]int{}, nil
	if err := w.reconcile(t.Context()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	for id, n := range d.inspected {
		if n > 1 {
			t.Errorf("one reconcile inspected %s %d times, want at most once", id, n)
		}
	}
	rows, err := Routes(t.Context(), "test", peer)
	if err != nil {
		t.Fatalf("Routes: %v", err)
	}
	inventory := string(mustRead(t, filepath.Join(w.inventoryDir, InventoryFile)))
	if fromStatus, err := NewInventory(rows).MarshalIndent(); err != nil || string(fromStatus) != inventory {
		t.Errorf("status lists (%v)\n%s\nand the Watcher published\n%s", err, fromStatus, inventory)
	}

	var out strings.Builder
	slices.Sort(d.networks)
	fmt.Fprintf(&out, "-- networks --\n")
	for _, n := range d.networks {
		fmt.Fprintln(&out, n)
	}
	err = filepath.WalkDir(w.dynamic.path, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || strings.HasSuffix(path, ".key") || strings.HasSuffix(path, "-key.pem") {
			return err
		}
		raw := mustRead(t, path)
		if block, _ := pem.Decode(raw); block != nil {
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return err
			}
			raw = []byte(fmt.Sprintln("names", cert.DNSNames))
		}
		if bytes.HasPrefix(raw, []byte(tlsDigestPrefix)) {
			_, raw, _ = bytes.Cut(raw, []byte("\n"))
		}
		name, _ := filepath.Rel(w.dynamic.path, path)
		fmt.Fprintf(&out, "-- %s --\n%s", name, strings.ReplaceAll(string(raw), w.dynamic.path, "$DYNAMIC"))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(&out, "-- inventory --\n%s-- status --\n", inventory)
	for _, r := range rows {
		// Only what a row says: a field it leaves empty is not printed, so a
		// field added to Route later does not touch every case.
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		var said []string
		for _, k := range slices.Sorted(maps.Keys(fields)) {
			switch v := fields[k]; v {
			case nil, "", false, 0.0:
			default:
				said = append(said, fmt.Sprintf("%s=%v", k, v))
			}
		}
		fmt.Fprintln(&out, strings.Join(said, " | "))
	}
	return out.String()
}

// checkGolden compares got with testdata/routeplan/<name>.golden byte for byte.
func checkGolden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "routeplan", name+".golden")
	if want := string(mustRead(t, path)); got != want {
		t.Errorf("%s: got\n%s\nwant\n%s", path, got, want)
	}
}

// startDaemon serves cs as the Docker daemon every client of this test reaches,
// and returns a Watcher on it that publishes an inventory.
func startDaemon(t *testing.T, w *Watcher, exposed map[string][]string, cs ...container.Summary) *fakeDaemon {
	t.Helper()
	d := &fakeDaemon{containers: cs, exposed: exposed}
	srv := httptest.NewServer(d)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())
	cli, err := newClient()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	w.cli, w.inventoryDir = cli, t.TempDir()
	return d
}

// stackServices are the stack's Traefik and Inspector, each on the stack
// network; Traefik is also still on the network of a container named "gone".
func stackServices() []container.Summary {
	service := func(role string, nets map[string]string) container.Summary {
		return container.Summary{ID: role, Names: []string{"/proximo-" + role + "-1"}, Labels: map[string]string{RoleLabel: role}, NetworkSettings: netSummary(nets)}
	}
	return []container.Summary{
		service("traefik", map[string]string{"proximo_default": "stack-net", "gone_default": "gone-net"}),
		service("inspector", map[string]string{"proximo_default": "stack-net"}),
	}
}

// app is a container on its own network. A "project/service" name puts it in a
// Compose project, and labels alternate name and value.
func app(name string, labels ...string) container.Summary {
	m := map[string]string{}
	for i := 0; i < len(labels); i += 2 {
		m[labels[i]] = labels[i+1]
	}
	if project, rest, ok := strings.Cut(name, "/"); ok {
		m[composeProjectLabel], m[ComposeServiceLabel] = project, strings.TrimRight(rest, "-0123456789")
		name = project + "-" + rest
	}
	return container.Summary{ID: name + "-id", Names: []string{"/" + name}, Labels: m,
		NetworkSettings: netSummary(map[string]string{name + "_default": name + "-net"})}
}

func withHealth(c container.Summary, s container.HealthStatus) container.Summary {
	c.Health = &container.HealthSummary{Status: s}
	return c
}

// TestRoutingDecisions pins what the Watcher publishes and what status lists
// for the same containers, one rule per case.
// Expected results are testdata/routeplan/*.golden.
func TestRoutingDecisions(t *testing.T) {
	const (
		hosts, port = proximoHostsLabel, proximoPortLabel
		rule        = "traefik.http.routers.r.rule"
	)
	onBridge := app("solo", hosts, "solo.test", port, "80")
	onBridge.NetworkSettings = netSummary(map[string]string{"bridge": "bridge-net"})
	onBridge.NetworkSettings.Networks["bridge"].IPAddress = netip.MustParseAddr("172.17.0.5")
	twoNets := app("multi", hosts, "multi.test", port, "80", networkLabel, "front")
	twoNets.NetworkSettings = netSummary(map[string]string{"front": "front-net", "back": "back-net"})

	for _, tc := range []struct {
		name    string
		exposed map[string][]string
		cs      []container.Summary
	}{
		{name: "nothing-routed"},
		// A gated container joins no network, claims no host and says why it
		// waits, ahead of a port that would not resolve either.
		{name: "health-gate", cs: []container.Summary{
			withHealth(app("shop/api-1", hosts, "api.test", port, "80", proximoPathLabel, "/v1", proximoInspectLabel, "true"), container.Starting),
			withHealth(app("shop/web-1", hosts, "web.test", port, "80"), container.Unhealthy),
			withHealth(app("shop/noport-1", hosts, "noport.test", port, "nope"), container.Starting),
			withHealth(app("blog/web-1", hosts, "web.test", port, "80"), container.Healthy),
			withHealth(app("optout", hosts, "optout.test", port, "80", proximoHealthLabel, "false"), container.Starting),
			withHealth(app("gone", enableLabel, "true", rule, "Host(`gone.test`)"), container.Unhealthy),
		}},
		// Withheld for a reason other than health: nothing is written, the
		// host is free for another container, and the network is still joined.
		{name: "withheld", exposed: map[string][]string{
			"shop-two-1-id": {"80/tcp", "81/tcp"}, "shop-none-1-id": {"53/udp"}, "blog-one-1-id": {"8080/tcp", "53/udp"},
		}, cs: []container.Summary{
			app("shop/two-1", hosts, "one.test", proximoInspectLabel, "true"),
			app("shop/none-1", hosts, "none.test"),
			app("shop/failed-1", hosts, "failed.test"),
			app("shop/bad-1", hosts, "bad.test", port, "nope", enableLabel, "true", rule, "Host(`bad.test`)"),
			app("shop/path-1", hosts, "path.test", port, "80", proximoPathLabel, "nope"),
			app("shop/auth-1", hosts, "auth.test", port, "80", proximoAuthLabel, "alice"),
			app("blog/one-1", hosts, "one.test"),
		}},
		// Replicas become one route with every backend; one that is not
		// healthy stays out, and Inspection is refused for the set alone.
		{name: "replicas", cs: []container.Summary{
			app("shop/web-2", hosts, "web.test", port, "80", proximoInspectLabel, "true"),
			app("shop/web-1", hosts, "web.test", port, "80", proximoInspectLabel, "true"),
			withHealth(app("shop/web-3", hosts, "web.test", port, "80", proximoInspectLabel, "true"), container.Starting),
			app("shop/one-1", hosts, "one.test", port, "80", proximoInspectLabel, "true"),
			app("shop/db-1", hosts, "db.test", proximoTCPPortLabel, "5432"),
			app("shop/db-2", hosts, "db.test", proximoTCPPortLabel, "5432"),
			// The same host on the same path is a Collision, never a Replica set.
			app("shop/docs-1", hosts, "web.test", port, "80", proximoPathLabel, "/docs"),
			app("shop/docs-2", hosts, "web.test", port, "80", proximoPathLabel, "/docs"),
		}},
		{name: "collisions", cs: []container.Summary{
			app("work/api-1", hosts, "api.test, only.test", port, "80"),
			app("shop/api-1", hosts, "api.test", port, "81"),
			app("shop/loser-1", hosts, "api.test", port, "82"), // the same qualified host too: nothing left
			// A qualified host yields to one written by hand.
			app("zed", hosts, "api.work.test", port, "80"),
			app("shop/docs-1", hosts, "api.test", port, "80", proximoPathLabel, "/docs"),
		}},
		{name: "native-rules", cs: []container.Summary{
			app("native", enableLabel, "true", rule, "Host(`native.test`)"),
			app("off", rule, "Host(`off.test`)"),
			app("shop/both-1", hosts, "both.test, mine.test", port, "80", enableLabel, "true", rule, "Host(`both.test`)"),
			app("shop/rival-1", hosts, "native.test, rival.test", port, "80"),
			app("guarded", enableLabel, "true", rule, "Host(`guarded.test`)", proximoAuthLabel, "alice:$2y$hash"),
			app("shop/claims-1", hosts, "guarded.test", port, "80"),
		}},
		// Claimed from either side of the dashboard's name, and by a rule whose
		// deny router the dashboard has to outrank.
		{name: "reserved-host", cs: []container.Summary{
			app("a", hosts, "traefik.test", port, "80"),
			app("shop/web-1", hosts, "traefik.test, web.test", port, "80"),
			app("guarded", enableLabel, "true", rule, "Host(`traefik.test`)", proximoAuthLabel, "alice:$2y$hash"),
		}},
		{name: "tcp", cs: []container.Summary{
			app("shop/db-1", hosts, "db.test", proximoTCPPortLabel, "5432", proximoInspectLabel, "true", proximoShareLabel, "true"),
			app("shop/mq-1", hosts, "mq.test", proximoTCPPortsLabel, "8883, nope, 1883", proximoTCPTLSLabel, tcpTLSPassthrough),
			app("shop/http-1", hosts, "http.test", port, "80", proximoTCPPortLabel, "nope"),
			app("work/db-1", hosts, "db.test", proximoTCPPortLabel, "5433"),
		}},
		// Everything an HTTP router file can carry, and how a backend is reached.
		{name: "http-options", cs: []container.Summary{
			app("shop/all-1", hosts, "all.test, all.example.com", port, "8080", proximoPathLabel, "/api", proximoPathStripLabel, "true",
				proximoRedirectLabel, "true", proximoInspectLabel, "true", proximoAuthLabel, "alice:$2y$hash",
				proximoCorsLabel, "https://a.test", proximoHeaderPrefix+"X-Env", "{{dev}}"),
			onBridge, twoNets,
			app("watched", TranscriptLabel, "true"),
			app("dashboard", hosts, "board.test", port, "80"), // its file name is the dashboard's: suffixed
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := testWatcher(t)
			d := startDaemon(t, w, tc.exposed, append(stackServices(), tc.cs...)...)
			checkGolden(t, tc.name, d.pass(t, w, ShareNames{}))
		})
	}

	sharedApps := []container.Summary{
		app("shop/api-1", hosts, "api.test, api.example.com", port, "80", proximoShareLabel, "true", proximoRedirectLabel, "true"),
		// One replica asking shares the set; a Collision loser keeps only its
		// qualified peer name.
		app("shop/web-1", hosts, "web.test", port, "80"),
		app("shop/web-2", hosts, "web.test", port, "80", proximoShareLabel, "true"),
		app("work/api-1", hosts, "api.test", port, "80", proximoShareLabel, "true"),
		app("shop/db-1", hosts, "db.test", proximoTCPPortLabel, "5432", proximoShareLabel, "true"),
		app("plain", hosts, "plain.test", port, "80"),
	}
	t.Run("shared", func(t *testing.T) {
		w := peerWatcher(t)
		d := startDaemon(t, w, nil, append(stackServices(), sharedApps...)...)
		checkGolden(t, "shared", d.pass(t, w, ShareNames{Machine: "studio-01", PeerSuffix: "mesh.internal"}))
	})
	t.Run("shared-unconfigured", func(t *testing.T) {
		w := testWatcher(t)
		d := startDaemon(t, w, nil, append(stackServices(), sharedApps...)...)
		checkGolden(t, "shared-unconfigured", d.pass(t, w, ShareNames{}))
	})
}

// TestRoutingDecisionsWhileTheStackIsDown: with no Traefik the rows stay and
// say nothing is served, while no network changes and the files of the last
// pass that had one are left as they were.
func TestRoutingDecisionsWhileTheStackIsDown(t *testing.T) {
	w := peerWatcher(t)
	d := startDaemon(t, w, map[string][]string{"two-id": {"80/tcp", "81/tcp"}}, append(stackServices(),
		app("shop/api-1", proximoHostsLabel, "api.test", proximoPortLabel, "80", proximoShareLabel, "true"))...)
	peer := ShareNames{Machine: "studio-01", PeerSuffix: "mesh.internal"}
	d.pass(t, w, peer)

	d.containers = append(d.containers[1:], // the Inspector is still there, Traefik is not
		app("work/api-1", proximoHostsLabel, "api.test", proximoPortLabel, "80", proximoShareLabel, "true"),
		app("shop/db-1", proximoHostsLabel, "db.test", proximoTCPPortLabel, "5432"),
		withHealth(app("slow", proximoHostsLabel, "slow.test", proximoPortLabel, "80"), container.Starting),
		app("two", proximoHostsLabel, "two.test"),
		app("native", enableLabel, "true", "traefik.http.routers.r.rule", "Host(`native.test`)"),
		app("watched", TranscriptLabel, "true"))
	checkGolden(t, "stack-down", d.pass(t, w, peer))
}
