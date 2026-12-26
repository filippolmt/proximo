package docker

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func makeSummary(labels map[string]string) container.Summary {
	return container.Summary{Labels: labels}
}

func TestHostsFromLabels(t *testing.T) {
	labels := map[string]string{
		"traefik.enable":                                     "true",
		"traefik.http.routers.web.rule":                      "Host(`web.test`)",
		"traefik.http.routers.api.rule":                      "Host(`api.test`) || Host(`api2.test`)",
		"traefik.http.services.web.loadbalancer.server.port": "80",
		"unrelated": "Host(`nope.test`)",
	}
	got := hostsFromLabels(labels)
	slices.Sort(got)
	want := []string{"api.test", "api2.test", "web.test"}
	if !slices.Equal(got, want) {
		t.Fatalf("hostsFromLabels = %v, want %v", got, want)
	}
}

func TestHealthRoutableAndNote(t *testing.T) {
	mk := func(status container.HealthStatus, labels map[string]string) container.Summary {
		c := container.Summary{Labels: labels}
		if status != "" {
			c.Health = &container.HealthSummary{Status: status}
		}
		return c
	}

	cases := []struct {
		name     string
		c        container.Summary
		routable bool
		noteHas  string // substring expected in healthGateNote ("" = empty note)
	}{
		{"no healthcheck", mk("", nil), true, ""},
		{"explicit none", mk(container.NoHealthcheck, nil), true, ""},
		{"healthy", mk(container.Healthy, nil), true, ""},
		{"starting gated", mk(container.Starting, nil), false, "starting"},
		{"unhealthy gated", mk(container.Unhealthy, nil), false, "unhealthy"},
		{"starting opt-out", mk(container.Starting, map[string]string{proximoHealthLabel: "false"}), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isHealthRoutable(tc.c); got != tc.routable {
				t.Errorf("isHealthRoutable = %v, want %v", got, tc.routable)
			}
			note := healthGateNote(tc.c)
			if tc.noteHas == "" {
				if note != "" {
					t.Errorf("healthGateNote = %q, want empty", note)
				}
			} else if !strings.Contains(note, tc.noteHas) {
				t.Errorf("healthGateNote = %q, want substring %q", note, tc.noteHas)
			}
		})
	}
}

func TestIsRoutedOptIn(t *testing.T) {
	if !isRouted(makeSummary(map[string]string{"traefik.enable": "true"})) {
		t.Error("traefik.enable=true should be routed")
	}
	if isRouted(makeSummary(map[string]string{})) {
		t.Error("no label should not be routed (opt-in)")
	}
	if isRouted(makeSummary(map[string]string{"proximo.role": "traefik", "traefik.enable": "true"})) {
		t.Error("stack containers must never be routed")
	}
	// `docker compose run` copies the service's labels onto a container that
	// runs a command; joining the route would round-robin requests into it.
	oneOff := map[string]string{proximoHostsLabel: "app.test", composeOneOffLabel: "True"}
	if isRouted(makeSummary(oneOff)) {
		t.Error("a compose run one-off must not be routed")
	}
	if !isObserved(oneOff) {
		t.Error("a compose run one-off must still be observed, so its Incidents are recorded")
	}
	if !isRouted(makeSummary(map[string]string{proximoHostsLabel: "app.test", composeOneOffLabel: "False"})) {
		t.Error("oneoff=False is the service itself and must be routed")
	}
}

// TestObservedRoutesNameAOneOff: status lists a one-off as observed without a
// route, and says why — not the proximo.transcript label it never carried.
func TestObservedRoutesNameAOneOff(t *testing.T) {
	run := container.Summary{
		Names: []string{"/shop-web-run-1a2b"},
		Labels: map[string]string{
			proximoHostsLabel: "app.test", composeOneOffLabel: "True",
			composeProjectLabel: "shop", ComposeServiceLabel: "web",
		},
	}
	got := observedRoutes([]container.Summary{run})
	if len(got) != 1 || !strings.Contains(got[0].Note, OneOffNote) || strings.Contains(got[0].Note, TranscriptLabel) {
		t.Fatalf("observed rows = %+v, want one row naming the one-off", got)
	}
}

// TestRouteDisplay: an HTTP route shows its URL; a TCP route shows a
// tcp://host:ports (mode) summary; a route with more than one backend is marked
// balanced.
func TestRouteDisplay(t *testing.T) {
	tests := []struct {
		name  string
		route Route
		want  string
	}{
		{"http", Route{Host: "web.test", URL: "https://web.test", Backends: 1}, "https://web.test"},
		{"http balanced", Route{Host: "app.test", URL: "https://app.test", Backends: 2}, "https://app.test (balanced ×2)"},
		{"tcp terminate", Route{Host: "db.test", TCPPorts: []int{5432}, TLSMode: "terminate", Backends: 1}, "tcp://db.test:5432 (terminate)"},
		{"tcp passthrough multi-port", Route{Host: "mqtt.test", TCPPorts: []int{8883, 1883}, TLSMode: "passthrough", Backends: 1}, "tcp://mqtt.test:8883,1883 (passthrough)"},
		{"tcp balanced", Route{Host: "db.test", TCPPorts: []int{5432}, TLSMode: "terminate", Backends: 3}, "tcp://db.test:5432 (terminate) (balanced ×3)"},
		{"qualified rides the bare host's row", Route{Host: "api.test", Qualified: "api.shop.test", URL: "https://api.test", Backends: 1}, "https://api.test  + api.shop.test"},
		{"qualified on a tcp route", Route{Host: "db.test", Qualified: "db.shop.test", TCPPorts: []int{5432}, TLSMode: "terminate", Backends: 1}, "tcp://db.test:5432 (terminate)  + db.shop.test"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.route.Display(); got != tt.want {
				t.Errorf("Display() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestServedRoutes: a resolution becomes status rows — one row per declared
// host carrying its qualified host, and one row per host a route did not get,
// so a Collision is visible rather than an absence.
func TestServedRoutes(t *testing.T) {
	resolved := routeResolution{
		kept: []routedContainer{{
			name: "shop-api-1", hosts: []string{"api.test", "api.shop.test"}, port: 80, proximo: true,
			ns: "shop", qual: map[string]string{"api.test": "api.shop.test"},
		}},
		collisions: []hostCollision{{name: "work-api-1", host: "api.test", note: "api.test is served by shop-api-1"}},
	}
	routes := servedRoutes(resolved, nil, nil, "test", PeerNames{})
	if len(routes) != 2 {
		t.Fatalf("routes = %+v, want one served row and one collision row", routes)
	}
	if routes[0].Container != "work-api-1" || routes[0].Note == "" || routes[0].URL != "" {
		t.Errorf("collision row = %+v, want the loser with a note and no URL", routes[0])
	}
	served := routes[1]
	if served.Host != "api.test" || served.Qualified != "api.shop.test" || served.URL != "https://api.test" {
		t.Errorf("served row = %+v, want api.test carrying api.shop.test", served)
	}
}

// TestServedRoutesCollisionRowCarriesWhatItKeeps: the loser's row names the
// claimant that kept the bare host and the qualified host the loser still
// answers on, as fields — `status --json` must not read them out of the note.
func TestServedRoutesCollisionRowCarriesWhatItKeeps(t *testing.T) {
	resolved := routeResolution{
		kept: []routedContainer{{
			name: "work-api-1", hosts: []string{"api.work.test"}, port: 80, proximo: true,
			ns: "work", qual: map[string]string{"api.test": "api.work.test"},
		}},
		collisions: []hostCollision{{name: "work-api-1", host: "api.test", owner: "shop-api-1", note: "api.test is served by shop-api-1"}},
	}
	routes := servedRoutes(resolved, nil, nil, "test", PeerNames{})
	if len(routes) < 1 || routes[0].CollisionOwner != "shop-api-1" || routes[0].Qualified != "api.work.test" {
		t.Fatalf("collision row = %+v, want owner shop-api-1 and qualified api.work.test", routes)
	}
}

// TestServedRoutesListsNativeHostsOfProximoContainers: a host a traefik.* rule
// on a proximo container matches is served by Traefik's own provider, so it is
// listed as served — including when proximo withdrew its own router on it,
// which used to leave the name in no row at all.
func TestServedRoutesListsNativeHostsOfProximoContainers(t *testing.T) {
	both := routedContainer{name: "aaa", hosts: []string{"x.test"}, natives: []string{"x.test"}, proximo: true}
	rows := servedRoutes(resolveRoutes([]routedContainer{both}), nil, nil, "test", PeerNames{})
	var served bool
	for _, r := range rows {
		if r.Container == "aaa" && r.Host == "x.test" && r.Note == "" && r.URL == "https://x.test" {
			served = true
		}
	}
	if !served {
		t.Fatalf("rows = %+v, want x.test listed as served by aaa's native rule", rows)
	}

	// A native-only container is already a row of its own: never listed twice.
	nat := routedContainer{name: "zzz", hosts: []string{"y.test"}, natives: []string{"y.test"}}
	rows = servedRoutes(resolveRoutes([]routedContainer{nat}), nil, nil, "test", PeerNames{})
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want the native container once", rows)
	}
}

// TestServedRoutesDropsWithdrawnQualified: a qualified host that went to another
// claimant must not be advertised on the bare host's row.
func TestServedRoutesDropsWithdrawnQualified(t *testing.T) {
	resolved := routeResolution{kept: []routedContainer{{
		name: "shop-api-1", hosts: []string{"api.test"}, port: 80, proximo: true,
		ns: "shop", qual: map[string]string{"api.test": "api.shop.test"},
	}}}
	routes := servedRoutes(resolved, nil, nil, "test", PeerNames{})
	if len(routes) != 1 || routes[0].Qualified != "" {
		t.Fatalf("routes = %+v, want no qualified host advertised", routes)
	}
}

// A stack is whole only when the services routing depends on it are running:
// traefik alone is a degraded stack, which is exactly the state that stops
// routes from updating.
func TestMissingRolesNamesTheServicesThatAreDown(t *testing.T) {
	cases := []struct {
		name  string
		roles []string
		want  string
	}{
		{"whole", []string{"traefik", "dns", "watcher", "inspector"}, ""},
		{"no watcher", []string{"traefik", "dns"}, "watcher"},
		{"nothing", nil, "traefik,dns,watcher"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(StackInfo{Running: true, Roles: tc.roles}.MissingRoles(), ",")
			if got != tc.want {
				t.Errorf("MissingRoles = %q, want %q", got, tc.want)
			}
		})
	}
}

// Who publishes a host port is the question the port checks ask, and the
// stack's own claim must be told apart from a stranger's: only the second is a
// failure, and only the second has a container to point the developer at.
func TestPortOwnersNamesTheContainerAndWhetherItIsTheStack(t *testing.T) {
	cs := []container.Summary{
		{
			Names:  []string{"/proximo-traefik-1"},
			Labels: map[string]string{RoleLabel: "traefik"},
			Ports: []container.PortSummary{
				{PublicPort: 80, PrivatePort: 80, Type: "tcp"},
				{PublicPort: 443, PrivatePort: 443, Type: "tcp"},
			},
		},
		{
			Names: []string{"/some-nginx"},
			Ports: []container.PortSummary{{PublicPort: 8080, PrivatePort: 80, Type: "tcp"}},
		},
		{
			// A container port nobody published: not a claim on the host.
			Names: []string{"/internal-only"},
			Ports: []container.PortSummary{{PrivatePort: 5432, Type: "tcp"}},
		},
	}

	owners := portOwners(cs)
	if got := owners[PortKey(443, "tcp")]; got.Container != "proximo-traefik-1" || !got.Stack {
		t.Errorf(":443 owner = %+v, want the stack's traefik", got)
	}
	if got := owners[PortKey(8080, "tcp")]; got.Container != "some-nginx" || got.Stack {
		t.Errorf(":8080 owner = %+v, want a non-stack container", got)
	}
	if _, ok := owners[PortKey(5432, "tcp")]; ok {
		t.Error("an unpublished container port was reported as holding a host port")
	}
	if _, ok := owners[PortKey(443, "udp")]; ok {
		t.Error(":443/tcp answered for :443/udp")
	}
}

// A container that carries proximo.transcript and no host is inventory: it is
// listed, marked as having no route, and it is not a warning. Without the row
// the only way to learn the label took effect is to wait for something to go
// wrong.
func TestObservedRoutesListTheContainersProximoWatchesWithoutRouting(t *testing.T) {
	worker := container.Summary{
		Names:  []string{"/shop-worker-1"},
		Labels: map[string]string{TranscriptLabel: "true", composeProjectLabel: "shop", ComposeServiceLabel: "worker"},
	}
	routed := container.Summary{
		Names:  []string{"/shop-web-1"},
		Labels: map[string]string{proximoHostsLabel: "app.test", TranscriptLabel: "true"},
	}
	plain := container.Summary{Names: []string{"/postgres"}}
	stack := container.Summary{
		Names:  []string{"/proximo-watcher-1"},
		Labels: map[string]string{RoleLabel: "watcher", TranscriptLabel: "true"},
	}

	got := observedRoutes([]container.Summary{worker, routed, plain, stack})
	if len(got) != 1 {
		t.Fatalf("observed rows = %+v, want only the routeless worker", got)
	}
	row := got[0]
	switch {
	case row.Container != "shop-worker-1":
		t.Errorf("row names %q, want shop-worker-1", row.Container)
	case !row.Observed:
		t.Error("the row must be marked observed, so status prints it as inventory rather than as a warning")
	case row.Host != "" || row.URL != "":
		t.Errorf("row = %+v, want no host and no URL", row)
	case !strings.Contains(row.Note, "no route") || !strings.Contains(row.Note, "shop/worker"):
		t.Errorf("note = %q, want it to say there is no route and name the service to ask about", row.Note)
	case strings.Contains(row.Note, "`"):
		t.Errorf("note = %q, want no command: `status` is an inventory and never prints a Remedy", row.Note)
	}
}

// status says where routed traffic is listened on from what Docker reports,
// so a stack still on the wildcard is told apart from one on the loopback.
func TestListensAreTraefikAndThePeerRelay(t *testing.T) {
	lo, mesh, any := netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("100.89.88.2"), netip.MustParseAddr("0.0.0.0")
	cs := []container.Summary{
		{Labels: map[string]string{RoleLabel: "traefik"}, Ports: []container.PortSummary{
			{IP: lo, PublicPort: 443, PrivatePort: 443, Type: "tcp"},
			{IP: lo, PublicPort: 80, PrivatePort: 80, Type: "tcp"},
		}},
		{Labels: map[string]string{RoleLabel: peerRelayRole}, Ports: []container.PortSummary{
			{IP: mesh, PublicPort: 443, PrivatePort: 443, Type: "tcp"},
		}},
		// The DNS ports and a Project container are not routed traffic.
		{Labels: map[string]string{RoleLabel: "dns"}, Ports: []container.PortSummary{{IP: lo, PublicPort: 5354, Type: "udp"}}},
		{Ports: []container.PortSummary{{IP: any, PublicPort: 8080, Type: "tcp"}}},
	}
	info := StackInfo{Listens: listensOf(cs)}
	want := []netip.AddrPort{
		netip.AddrPortFrom(mesh, 443), netip.AddrPortFrom(lo, 80), netip.AddrPortFrom(lo, 443),
	}
	if !slices.Equal(info.Listens, want) {
		t.Errorf("Listens = %v, want %v", info.Listens, want)
	}
	if info.OnEveryInterface() {
		t.Error("a loopback stack reported as on every interface")
	}
	old := StackInfo{Listens: listensOf([]container.Summary{{Labels: map[string]string{RoleLabel: "traefik"}, Ports: []container.PortSummary{
		{IP: any, PublicPort: 443, PrivatePort: 443, Type: "tcp"},
	}}})}
	if !old.OnEveryInterface() {
		t.Error("a stack on 0.0.0.0 not reported as on every interface")
	}
}

// The stack's claim is the one the port checks see, whatever order Docker lists
// a stranger in.
func TestPortOwnersKeepsTheStackOverAStranger(t *testing.T) {
	stranger := container.Summary{Names: []string{"/lan-nginx"}, Ports: []container.PortSummary{
		{IP: netip.MustParseAddr("::"), PublicPort: 443, PrivatePort: 443, Type: "tcp"},
	}}
	traefik := container.Summary{Names: []string{"/proximo-traefik-1"}, Labels: map[string]string{RoleLabel: "traefik"}, Ports: []container.PortSummary{
		{IP: netip.MustParseAddr("127.0.0.1"), PublicPort: 443, PrivatePort: 443, Type: "tcp"},
	}}
	for _, cs := range [][]container.Summary{{traefik, stranger}, {stranger, traefik}} {
		if got := portOwners(cs)[PortKey(443, "tcp")]; got.Container != "proximo-traefik-1" || !got.Stack {
			t.Errorf(":443 owner = %+v, want the stack's traefik", got)
		}
	}
}

// A stranger holds the loopback port when it publishes on the loopback or on
// every interface. On a LAN address alone it leaves the port free for Traefik,
// so it must not block `up`.
func TestPortOwnersCountsAStrangerOnlyOnTheLoopback(t *testing.T) {
	for ip, holds := range map[string]bool{"127.0.0.1": true, "0.0.0.0": true, "::": true, "192.168.1.10": false} {
		cs := []container.Summary{{Names: []string{"/nginx"}, Ports: []container.PortSummary{
			{IP: netip.MustParseAddr(ip), PublicPort: 443, PrivatePort: 443, Type: "tcp"},
		}}}
		if _, ok := portOwners(cs)[PortKey(443, "tcp")]; ok != holds {
			t.Errorf("a stranger on %s holds :443 = %v, want %v", ip, ok, holds)
		}
	}
}

// On a machine that shares, the peer relay publishes :443 on the mesh address:
// that is not the loopback port the Checks ask about, so it is never the owner.
func TestPortOwnersIgnoresThePeerRelay(t *testing.T) {
	relay := container.Summary{Names: []string{"/proximo-peer-relay-1"}, Labels: map[string]string{RoleLabel: peerRelayRole}, Ports: []container.PortSummary{
		{IP: netip.MustParseAddr("100.89.88.2"), PublicPort: 443, PrivatePort: 443, Type: "tcp"},
	}}
	traefik := container.Summary{Names: []string{"/proximo-traefik-1"}, Labels: map[string]string{RoleLabel: "traefik"}, Ports: []container.PortSummary{
		{IP: netip.MustParseAddr("127.0.0.1"), PublicPort: 443, PrivatePort: 443, Type: "tcp"},
	}}
	for _, cs := range [][]container.Summary{{traefik, relay}, {relay, traefik}} {
		if got := portOwners(cs)[PortKey(443, "tcp")]; got.Container != "proximo-traefik-1" {
			t.Errorf(":443 owner = %+v, want the stack's traefik", got)
		}
	}
	if got, ok := portOwners([]container.Summary{relay})[PortKey(443, "tcp")]; ok {
		t.Errorf(":443 owner = %+v with the relay alone, want none", got)
	}
}
