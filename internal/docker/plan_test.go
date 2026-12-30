package docker

import (
	"bytes"
	"context"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

// planOf plans cs with every container exposing 8080/tcp, and fails the test if
// the plan logs or inspects a container twice.
func planOf(t *testing.T, peer ShareNames, cs ...container.Summary) routePlan {
	t.Helper()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	inspected := map[string]int{}
	expose := exposeInspect(network.PortSet{network.MustParsePort("8080/tcp"): {}})
	plan := planRoutes(t.Context(), func(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
		inspected[id]++
		return expose(ctx, id, o)
	}, cs, "test", peer)
	for id, n := range inspected {
		if n > 1 {
			t.Errorf("%s inspected %d times, want at most once", id, n)
		}
	}
	if logs.Len() != 0 {
		t.Errorf("the plan logged:\n%s", &logs)
	}
	return plan
}

// planText is the plan in short: "<safe name> <hosts> <backends>" per route,
// "<kind> <container> <host>" per row, and the texts of the warnings.
func planText(p routePlan) (routes, rows, warnings []string) {
	for _, rc := range p.routes {
		s := rc.safe + " " + strings.Join(append(slices.Clone(rc.hosts), rc.peer...), ",")
		if len(rc.servers) > 0 && !rc.internal {
			s += " " + strings.Join(rc.servers, ",")
		}
		routes = append(routes, s)
	}
	kinds := map[RowKind]string{RowServed: "served", RowObserved: "observed", RowCollision: "collision", RowFlagged: "flagged"}
	for _, r := range p.rows {
		rows = append(rows, strings.TrimSpace(kinds[r.Kind()]+" "+r.Container+" "+r.Host))
	}
	for _, w := range p.warnings {
		warnings = append(warnings, w.text)
	}
	slices.Sort(routes)
	return routes, rows, warnings
}

// TestPlanRoutes: a container list in, the whole decision out.
func TestPlanRoutes(t *testing.T) {
	const (
		hosts, port = proximoHostsLabel, proximoPortLabel
		rule        = "traefik.http.routers.r.rule"
		dash        = "dashboard traefik.test"
		dashRow     = "served proximo-traefik-1 traefik.test"
	)
	for name, tc := range map[string]struct {
		cs                     []container.Summary
		peer                   ShareNames
		routes, rows           []string
		traefikNet, inspectNet []string
		warnings               []string // one substring each, in order
	}{
		"nothing routed": {routes: []string{dash}, rows: []string{dashRow}},
		"port detected": {
			cs:         []container.Summary{app("shop/api-1", hosts, "api.test")},
			routes:     []string{dash, "shop-api api.test,api.shop.test shop-api-1"},
			rows:       []string{"served shop-api-1 api.test", dashRow},
			traefikNet: []string{"shop-api-1-net"},
		},
		"starting": {
			cs:     []container.Summary{withHealth(app("web", hosts, "web.test", port, "80", proximoInspectLabel, "true"), container.Starting)},
			routes: []string{dash},
			rows:   []string{dashRow, "flagged web web.test"},
		},
		"unresolved port keeps its networks": {
			cs:         []container.Summary{app("web", hosts, "web.test", port, "nope", proximoInspectLabel, "true")},
			routes:     []string{dash},
			rows:       []string{dashRow, "flagged web web.test"},
			traefikNet: []string{"web-net"}, inspectNet: []string{"web-net"},
			warnings: []string{"container web has invalid proximo.port"},
		},
		"invalid path has no row": {
			cs:         []container.Summary{app("web", hosts, "web.test", port, "80", proximoPathLabel, "nope")},
			routes:     []string{dash},
			rows:       []string{dashRow},
			traefikNet: []string{"web-net"},
			warnings:   []string{"invalid proximo.path"},
		},
		"unusable auth frees the host": {
			cs: []container.Summary{
				app("a", hosts, "web.test", port, "80", proximoAuthLabel, "alice"),
				app("b", hosts, "web.test", port, "80"),
			},
			routes:     []string{"b web.test b", dash},
			rows:       []string{dashRow, "flagged a web.test", "served b web.test"},
			traefikNet: []string{"a-net", "b-net"},
			warnings:   []string{"ignoring invalid credential", "container a: not routed"},
		},
		"replicas refuse Inspection": {
			cs: []container.Summary{
				app("shop/web-2", hosts, "web.test", port, "80", proximoInspectLabel, "true"),
				app("shop/web-1", hosts, "web.test", port, "80", proximoInspectLabel, "true"),
			},
			routes:     []string{dash, "shop-web web.test,web.shop.test shop-web-1,shop-web-2"},
			rows:       []string{dashRow, "served shop-web-1 web.test"},
			traefikNet: []string{"shop-web-1-net", "shop-web-2-net"}, inspectNet: []string{"shop-web-1-net", "shop-web-2-net"},
			warnings: []string{"shop-web-2 joins shop-web-1", "proximo.inspect ignored"},
		},
		"native rule beside its own proximo route": {
			cs:         []container.Summary{app("both", hosts, "both.test, mine.test", port, "80", enableLabel, "true", rule, "Host(`both.test`)")},
			routes:     []string{"both mine.test both", dash, "native-both-id both.test"},
			rows:       []string{"collision both both.test", "served both both.test", "served both mine.test", dashRow},
			traefikNet: []string{"both-net"},
			warnings:   []string{"both.test is also matched by a traefik.* rule"},
		},
		"native rule asking for auth": {
			cs:         []container.Summary{app("g", enableLabel, "true", rule, "Host(`g.test`)", proximoAuthLabel, "alice:$2y$hash")},
			routes:     []string{dash, "deny-g-id g.test"},
			rows:       []string{"flagged g g.test", dashRow},
			traefikNet: []string{"g-net"},
			warnings:   []string{"the traefik.* rule for g.test is blocked"},
		},
		"shared": {
			cs:         []container.Summary{app("web", hosts, "web.test, web.example.com", port, "80", proximoShareLabel, "true")},
			peer:       ShareNames{Machine: "m", PeerSuffix: "mesh.internal"},
			routes:     []string{dash, "web web.test,web.example.com,web.m.mesh.internal web"},
			rows:       []string{dashRow, "served web web.example.com", "served web web.test"},
			traefikNet: []string{"web-net"},
			warnings:   []string{"web.example.com is outside .test"},
		},
		"observed": {
			cs:     []container.Summary{app("worker", TranscriptLabel, "true")},
			routes: []string{dash},
			rows:   []string{dashRow, "observed worker"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := planOf(t, tc.peer, append(stackServices(), tc.cs...)...)
			routes, rows, warnings := planText(p)
			if !slices.Equal(routes, tc.routes) {
				t.Errorf("routes = %q, want %q", routes, tc.routes)
			}
			if !slices.Equal(rows, tc.rows) {
				t.Errorf("rows = %q, want %q", rows, tc.rows)
			}
			if got := slices.Sorted(maps.Keys(p.traefikNets)); !slices.Equal(got, tc.traefikNet) {
				t.Errorf("Traefik's networks = %q, want %q", got, tc.traefikNet)
			}
			if got := slices.Sorted(maps.Keys(p.inspectorNets)); !slices.Equal(got, tc.inspectNet) {
				t.Errorf("the Inspector's networks = %q, want %q", got, tc.inspectNet)
			}
			if !slices.EqualFunc(warnings, tc.warnings, strings.Contains) {
				t.Errorf("warnings = %q, want %q", warnings, tc.warnings)
			}
		})
	}
}

// TestPlanWithhold: a route the Watcher could not give its authentication
// leaves the plan with its row flagged, and its host goes to the next claimant.
// The plan it was derived from is untouched.
func TestPlanWithhold(t *testing.T) {
	p := planOf(t, ShareNames{}, append(stackServices(),
		app("a", proximoHostsLabel, "web.test", proximoAuthLabel, "alice:s3cret"),
		app("b", proximoHostsLabel, "web.test"))...)
	before, _, _ := planText(p)
	if !slices.Equal(before, []string{"a web.test a", "dashboard traefik.test"}) {
		t.Fatalf("routes = %q, want a to hold web.test", before)
	}

	after := p.withhold(map[string]string{"a-id": "no usable credential"})
	routes, rows, warnings := planText(after)
	if !slices.Equal(routes, []string{"b web.test b", "dashboard traefik.test"}) {
		t.Errorf("routes = %q, want b to hold web.test", routes)
	}
	if !slices.Equal(rows, []string{"served proximo-traefik-1 traefik.test", "flagged a web.test", "served b web.test"}) {
		t.Errorf("rows = %q, want a flagged and b served", rows)
	}
	if !slices.EqualFunc(warnings, []string{"container a: not routed: no usable credential"}, strings.Contains) {
		t.Errorf("warnings = %q", warnings)
	}
	if !after.traefikNets["a-net"] {
		t.Error("a withheld route's network must stay joined")
	}
	if again, _, _ := planText(p); !slices.Equal(again, before) {
		t.Errorf("withhold changed the plan it was called on: %q", again)
	}
}

// TestPlanReservedHost: traefik.<tld> is the dashboard's before any container
// is looked at, so no name, path or route kind takes it.
func TestPlanReservedHost(t *testing.T) {
	const (
		hosts, port = proximoHostsLabel, proximoPortLabel
		dash        = "dashboard traefik.test"
		dashRow     = "served proximo-traefik-1 traefik.test"
		reserved    = "traefik.test is reserved for the Traefik dashboard"
		noneLeft    = reserved + " and this container has no host left — give it a different proximo.hosts"
		rule        = "traefik.http.routers.r.rule"
		native      = reserved + ", and a traefik.* rule on this container also matches it: proximo cannot withhold that rule — give it another host"
		tcpRule     = reserved + ", which answers there: the traefik.tcp.* rule on this container never does — give it another host"
		withheld    = reserved + ", so this container does not get it even once it can be routed — give it a different proximo.hosts"
		denied      = reserved + "; the traefik.* rule on this container is blocked, because proximo.auth does not apply to it — give it another host"
	)
	for name, tc := range map[string]struct {
		cs           []container.Summary
		routes, rows []string // besides the dashboard's own
		warnings     []string // one substring each, in order
	}{
		"a name before the dashboard's": {
			cs:       []container.Summary{app("a", hosts, "traefik.test", port, "80")},
			rows:     []string{"collision a traefik.test"},
			warnings: []string{"container a: " + noneLeft},
		},
		"a name after the dashboard's": {
			cs:       []container.Summary{app("z", hosts, "traefik.test", port, "80")},
			rows:     []string{"collision z traefik.test"},
			warnings: []string{"container z: " + noneLeft},
		},
		"the dashboard route's own name": {
			cs:       []container.Summary{app("traefik", hosts, "traefik.test", port, "80")},
			rows:     []string{"collision traefik traefik.test"},
			warnings: []string{"container traefik: " + noneLeft},
		},
		// Traefik matches hosts in any case.
		"another spelling": {
			cs:       []container.Summary{app("a", hosts, "Traefik.TEST", port, "80")},
			rows:     []string{"collision a traefik.test"},
			warnings: []string{"traefik.test is reserved"},
		},
		"at a path": {
			cs:       []container.Summary{app("a", hosts, "traefik.test", port, "80", proximoPathLabel, "/api")},
			rows:     []string{"collision a traefik.test"},
			warnings: []string{noneLeft + ` (path "/api")`},
		},
		"other hosts are kept": {
			cs:       []container.Summary{app("a", hosts, "traefik.test, web.test", port, "80")},
			routes:   []string{"a web.test a"},
			rows:     []string{"collision a traefik.test", "served a web.test"},
			warnings: []string{reserved + "; this container keeps its other hosts"},
		},
		// The only name proximo derives for a container is the qualified host,
		// which always carries the Namespace.
		"the derived host is not reserved": {
			cs:       []container.Summary{app("shop/traefik-1", hosts, "traefik.test", port, "80")},
			routes:   []string{"shop-traefik traefik.shop.test shop-traefik-1"},
			rows:     []string{"collision shop-traefik-1 traefik.test"},
			warnings: []string{reserved + "; this container answers at traefik.shop.test"},
		},
		"a TCP route": {
			cs:       []container.Summary{app("a", hosts, "traefik.test, db.test", proximoTCPPortLabel, "5432")},
			routes:   []string{"a db.test a"},
			rows:     []string{"collision a traefik.test", "served a db.test"},
			warnings: []string{reserved},
		},
		"a replica set": {
			cs: []container.Summary{
				app("shop/web-1", hosts, "traefik.test, web.test", port, "80"),
				app("shop/web-2", hosts, "web.test, traefik.test", port, "80"),
			},
			routes:   []string{"shop-web web.test,traefik.shop.test,web.shop.test shop-web-1,shop-web-2"},
			rows:     []string{"collision shop-web-1 traefik.test", "served shop-web-1 web.test"},
			warnings: []string{reserved, "shop-web-2 joins shop-web-1"},
		},
		"a starting container": {
			cs:   []container.Summary{withHealth(app("a", hosts, "traefik.test", port, "80"), container.Starting)},
			rows: []string{"flagged a traefik.test"},
		},
		"a native rule": {
			cs:       []container.Summary{app("a", enableLabel, "true", rule, "Host(`traefik.test`) || Host(`web.test`)")},
			routes:   []string{"a web.test"},
			rows:     []string{"collision a traefik.test", "served a web.test"},
			warnings: []string{native},
		},
		"a native rule on that host alone": {
			cs:       []container.Summary{app("z", enableLabel, "true", rule, "Host(`Traefik.test.`) && PathPrefix(`/api`)")},
			rows:     []string{"collision z Traefik.test."},
			warnings: []string{"Traefik.test. is reserved"},
		},
		"a native rule beside a proximo route": {
			cs:       []container.Summary{app("a", hosts, "web.test, traefik.test", port, "80", enableLabel, "true", rule, "Host(`traefik.test`)")},
			routes:   []string{"a web.test a"},
			rows:     []string{"collision a traefik.test", "served a web.test"},
			warnings: []string{native},
		},
		"a native rule on a route withheld": {
			cs:       []container.Summary{app("a", hosts, "web.test", port, "nope", enableLabel, "true", rule, "Host(`traefik.test`)")},
			rows:     []string{"collision a traefik.test", "flagged a web.test"},
			warnings: []string{"invalid proximo.port", native},
		},
		"a native TCP rule": {
			cs:       []container.Summary{app("a", enableLabel, "true", "traefik.tcp.routers.r.rule", "HostSNI(`traefik.test`) || HostSNI(`db.test`)")},
			rows:     []string{"collision a traefik.test"},
			warnings: []string{tcpRule},
		},
		"a native HTTP rule and a TCP one": {
			cs:       []container.Summary{app("a", enableLabel, "true", rule, "Host(`traefik.test`)", "traefik.tcp.routers.r.rule", "HostSNI(`traefik.test`)")},
			rows:     []string{"collision a traefik.test"},
			warnings: []string{native},
		},
		// Traefik's default rule names the container, never a host under the TLD.
		"a native rule Traefik derives": {
			cs: []container.Summary{app("traefik.test", enableLabel, "true")},
		},
		// The deny router stays, or the rule would be served without authentication.
		"a native rule asking for auth": {
			cs:       []container.Summary{app("a", enableLabel, "true", rule, "Host(`traefik.test`)", proximoAuthLabel, "alice:$2y$hash")},
			routes:   []string{"deny-a-id "},
			rows:     []string{"collision a traefik.test"},
			warnings: []string{denied},
		},
		// Withheld for a reason of its own: both are said at once.
		"a proximo route asking for auth": {
			cs:       []container.Summary{app("a", hosts, "traefik.test", port, "80", proximoAuthLabel, "alice")},
			rows:     []string{"collision a traefik.test", "flagged a traefik.test"},
			warnings: []string{"ignoring invalid credential", "not routed", withheld},
		},
		"an unresolved port": {
			cs:       []container.Summary{app("a", hosts, "traefik.test, web.test", port, "nope", proximoPathLabel, "/api")},
			rows:     []string{"collision a traefik.test", "flagged a traefik.test", "flagged a web.test"},
			warnings: []string{"invalid proximo.port", withheld + ` (path "/api")`},
		},
		"an invalid path": {
			cs:       []container.Summary{app("a", hosts, "traefik.test, web.test", port, "80", proximoPathLabel, "nope")},
			rows:     []string{"collision a traefik.test", "flagged a traefik.test"},
			warnings: []string{"invalid proximo.path", withheld},
		},
		"two withheld replicas": {
			cs: []container.Summary{
				app("shop/a-1", hosts, "traefik.test", port, "nope"),
				app("shop/a-2", hosts, "traefik.test", port, "nope"),
			},
			rows:     []string{"collision shop-a-1 traefik.test", "collision shop-a-2 traefik.test", "flagged shop-a-1 traefik.test", "flagged shop-a-2 traefik.test"},
			warnings: []string{"invalid proximo.port", "invalid proximo.port", "shop-a-1: " + withheld, "shop-a-2: " + withheld},
		},
		"an invalid path while starting": {
			cs: []container.Summary{withHealth(app("a", hosts, "traefik.test", port, "80", proximoPathLabel, "nope"), container.Starting)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := planOf(t, ShareNames{}, append(stackServices(), tc.cs...)...)
			routes, rows, warnings := planText(p)
			if want := slices.Sorted(slices.Values(append(tc.routes, dash))); !slices.Equal(routes, want) {
				t.Errorf("routes = %q, want %q", routes, want)
			}
			slices.Sort(rows)
			if want := slices.Sorted(slices.Values(append(tc.rows, dashRow))); !slices.Equal(rows, want) {
				t.Errorf("rows = %q, want %q", rows, want)
			}
			if !slices.EqualFunc(warnings, tc.warnings, strings.Contains) {
				t.Errorf("warnings = %q, want %q", warnings, tc.warnings)
			}
			for _, r := range p.rows {
				if r.Collision && r.CollisionOwner != "proximo-traefik-1" {
					t.Errorf("%s lost %s to %q, want the stack's Traefik", r.Container, r.Host, r.CollisionOwner)
				}
			}
		})
	}
}

// TestPlanCollisionsWhileTheStackIsDown: a Collision names the claimant that
// kept the host only when it is a running container. The dashboard is not one
// then, so nothing is named.
func TestPlanCollisionsWhileTheStackIsDown(t *testing.T) {
	const hosts, port = proximoHostsLabel, proximoPortLabel
	p := planOf(t, ShareNames{},
		app("shop/api-1", hosts, "api.test", port, "80"),
		app("work/api-1", hosts, "api.test, traefik.test", port, "80"))
	got, err := NewInventory(p.rows).MarshalIndent()
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "routes": [
    {
      "container": "shop-api-1",
      "claimed": "api.test",
      "warning": "not served — the stack's Traefik is not running"
    },
    {
      "container": "work-api-1",
      "collision": {
        "host": "api.test",
        "served_by": "shop-api-1"
      }
    },
    {
      "container": "work-api-1",
      "collision": {
        "host": "traefik.test",
        "served_by": ""
      }
    }
  ]
}
`
	if string(got) != want {
		t.Errorf("inventory = %s\nwant %s", got, want)
	}
}

// TestPlanDashboardOutranksDenyRouters: a deny router that can match the
// dashboard's host would refuse the dashboard too, so the dashboard goes above
// it, and never below the priority Traefik gives it by default.
func TestPlanDashboardOutranksDenyRouters(t *testing.T) {
	for _, tc := range []struct {
		rule, priority string
		want           int
	}{
		{rule: "Host(`traefik.test`)", want: 22}, // 20 for the rule, 21 for its deny router
		{rule: "Host(`traefik.test`) && PathPrefix(`/x`)", want: 42},
		{rule: "Host(`traefik.test`)", priority: "1000", want: 1002},
		{rule: "Host(`traefik.test`)", priority: "1", want: 0},
		// Named or not, the host is matched.
		{rule: "HostRegexp(`^.+$`)", priority: "1000", want: 1002},
		{rule: "PathPrefix(`/`)", priority: "1000", want: 1002},
		{rule: "PathPrefix(`/`)", priority: "19", want: 21}, // its deny router, at 20, ties with the dashboard's default
		{rule: "PathPrefix(`/`)", want: 0},
		{rule: "Host(`*.test`)", priority: "1000", want: 1002},
		{rule: `HOST("traefik.test")`, priority: "1000", want: 1002},
		{rule: "Host(`other.test`) || PathPrefix(`/`)", priority: "1000", want: 1002},
		{rule: "!Host(`other.test`)", priority: "1000", want: 1002},
		// Bound to other hosts, it never meets a request for the dashboard.
		{rule: "Host(`other.test`)", priority: "1000", want: 0},
		{rule: "(Host(`other.test`) || Host(`more.test`)) && PathPrefix(`/`)", priority: "1000", want: 0},
	} {
		p := planOf(t, ShareNames{}, app("a", enableLabel, "true", proximoAuthLabel, "alice:$2y$hash",
			"traefik.http.routers.r.rule", tc.rule, "traefik.http.routers.r.priority", tc.priority))
		denied := false
		for _, rc := range p.routes {
			denied = denied || rc.denied != nil
			if rc.internal && rc.priority != tc.want {
				t.Errorf("%s at %q: the dashboard's priority is %d, want %d", tc.rule, tc.priority, rc.priority, tc.want)
			}
		}
		if !denied {
			t.Errorf("%s: the deny router is gone", tc.rule)
		}
	}
}

// TestPlanReadsNativeLabelsAsTraefikDoes: a native rule in any spelling Traefik
// serves takes its host from a proximo route and gets a row; one it does not
// serve takes nothing. Every case was tried on a running Traefik v3.8.3.
func TestPlanReadsNativeLabelsAsTraefikDoes(t *testing.T) {
	const rule, syntax, plain = "traefik.http.routers.r.rule", "traefik.http.routers.r.rulesyntax", "Host(`x.test`)"
	for _, tc := range []struct {
		labels []string
		served []string // the hosts listed under the native rule
		note   string   // of the flagged row, when Traefik rejects the rule
	}{
		{[]string{enableLabel, "true", rule, plain}, []string{"x.test"}, ""},
		{[]string{enableLabel, "1", rule, plain}, []string{"x.test"}, ""},
		{[]string{enableLabel, "t", rule, plain}, []string{"x.test"}, ""},
		{[]string{enableLabel, "TRUE", rule, plain}, []string{"x.test"}, ""},
		{[]string{"traefik.ENABLE", "true", rule, plain}, []string{"x.test"}, ""},
		{[]string{"traefik.ENABLE", "false", enableLabel, "true", rule, plain}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", "traefik.HTTP.Routers.r.Rule", plain}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", "Traefik.foo", "", rule, plain}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", rule, `Host("x.test")`}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", rule, `Host("\x78.test")`}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", rule, "HOST(`x.test`)"}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", rule, "host(`x.test`)"}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", rule, "Host ( `x.test` , )"}, []string{"x.test"}, ""},
		{[]string{enableLabel, "true", rule, "Host(`X.test`)"}, []string{"X.test"}, ""},
		{[]string{enableLabel, "true", rule, "Host(`x.test.`)"}, []string{"x.test."}, ""},
		{[]string{enableLabel, "true", rule, "Host(`x.test`, `y.test`)", syntax, "v2"}, []string{"x.test", "y.test"}, ""},
		{[]string{enableLabel, "true", rule, "Hostheader(`x.test`)", syntax, "v2"}, []string{"x.test"}, ""},

		{[]string{enableLabel, "yes", rule, plain}, nil, ""},
		{[]string{enableLabel, "tRue", rule, plain}, nil, ""},
		{[]string{"traefik.ENABLE", "true", enableLabel, "false", rule, plain}, nil, ""},
		{[]string{enableLabel, "true", rule, "Host('x.test')"}, nil, "r.rule serves nothing — Traefik rejects the rule: 1:6: illegal rune literal"},
		{[]string{enableLabel, "true", rule, "hOST(`x.test`)"}, nil, "unknown matcher hOST"},
		{[]string{enableLabel, "true", rule, "HostHeader(`x.test`)"}, nil, "unknown matcher HostHeader"},
		{[]string{enableLabel, "true", rule, "Host(`x.test`, `y.test`)"}, nil, "Host does not take 2 argument(s)"},
		{[]string{enableLabel, "true", rule, "Host(`x.test`, `y.test`)", syntax, "V2"}, nil, "Host does not take 2 argument(s)"},
		{[]string{"Traefik.Enable", "true", enableLabel, "true", rule, plain}, nil, ""},
		{[]string{enableLabel, "true", "Traefik.http.routers.r.rule", plain}, nil, ""},
		{[]string{enableLabel, "true", "Traefik.docker.network", "n", rule, plain}, nil, ""},
		// Served on Traefik's default host, which no row has ever listed.
		{[]string{enableLabel, "1"}, nil, ""},
	} {
		t.Run(strings.Join(tc.labels, " "), func(t *testing.T) {
			p := planOf(t, ShareNames{}, append(stackServices(), app("n", tc.labels...), app("web", proximoHostsLabel, "x.test"))...)
			want := []string{"served proximo-traefik-1 traefik.test", "served web x.test"}
			if tc.served != nil {
				want[1] = "collision web x.test"
			}
			for _, h := range tc.served {
				want = append(want, "served n "+h)
			}
			if tc.note != "" {
				want = append(want, "flagged n")
				if i := slices.IndexFunc(p.rows, func(r Route) bool { return strings.Contains(r.Note, tc.note) }); i < 0 {
					t.Errorf("no row says %q: %+v", tc.note, p.rows)
				}
			}
			_, rows, _ := planText(p)
			slices.Sort(rows)
			slices.Sort(want)
			if !slices.Equal(rows, want) {
				t.Errorf("rows = %q, want %q", rows, want)
			}
		})
	}
}

// TestPlanBlocksEveryDoubtfulNativeRule: with proximo.auth on the container a
// rule is blocked even in a spelling Traefik does not serve today.
func TestPlanBlocksEveryDoubtfulNativeRule(t *testing.T) {
	const rule = "traefik.http.routers.r.rule"
	for _, labels := range [][]string{
		{"Traefik.Enable", "true", rule, "Host(`x.test`)"},
		{enableLabel, "1", "Traefik.http.routers.r.rule", "Host(`x.test`)"},
		{enableLabel, "true", rule, "Host('x.test')"},
		{enableLabel, "true", rule, "Host(`x.test`, `y.test`)"},
		{enableLabel, "true", rule, "!Host(`x.test`)"},
		{enableLabel, "true"},
	} {
		p := planOf(t, ShareNames{}, app("n", append(labels, proximoAuthLabel, "alice:$2y$hash")...))
		if !slices.ContainsFunc(p.routes, func(rc routedContainer) bool { return rc.denied != nil }) {
			t.Errorf("%q: not blocked", labels)
		}
	}
}

// TestPlanReportsNativeTCPRulesOnTheReservedHost: HostSNI in the spellings
// Traefik v3.8.3 accepts, tried on a running one.
func TestPlanReportsNativeTCPRulesOnTheReservedHost(t *testing.T) {
	for _, tc := range []struct {
		rule, syntax string
		want         bool
	}{
		{rule: "HostSNI(`traefik.test`)", want: true},
		{rule: "HostSNI ( `Traefik.test.` )", want: true},
		{rule: `HOSTSNI("tr\x61efik.test")`, want: true},
		{rule: "Hostsni(`traefik.test`)", want: true},
		{rule: "HostSNI(`db.test`, `traefik.test`)", syntax: "v2", want: true},
		{rule: "HostSNI(`db.test`, `traefik.test`)"},
		{rule: "HostSNI('traefik.test')"},
		{rule: "hostSNI(`traefik.test`)"},
		{rule: "HostSNI(`db.test`)"},
	} {
		p := planOf(t, ShareNames{}, append(stackServices(), app("a", enableLabel, "1",
			"traefik.TCP.Routers.r.Rule", tc.rule, "traefik.tcp.routers.r.ruleSyntax", tc.syntax))...)
		if got := slices.ContainsFunc(p.rows, func(r Route) bool { return r.Collision }); got != tc.want {
			t.Errorf("%s %s: Collision = %v, want %v", tc.rule, tc.syntax, got, tc.want)
		}
	}
}

// TestObservedReadsNativeLabelsAsTraefikDoes: an event carries labels alone, and
// a container is observed when they route it.
func TestObservedReadsNativeLabelsAsTraefikDoes(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "1": true, "t": true, "yes": false, "false": false, "": false} {
		if got := isObserved(map[string]string{enableLabel: v}); got != want {
			t.Errorf("enable=%q: observed = %v, want %v", v, got, want)
		}
	}
}

// TestPlanRejectedNativeRule: a rule Traefik rejects serves no host, so it takes
// none from a proximo route, and a row and a warning say why.
func TestPlanRejectedNativeRule(t *testing.T) {
	const (
		router = "traefik.http.routers."
		tcp    = "traefik.tcp.routers.t.rule"
		bad    = "Host(`x.test`) && Foo(`y`)"
		note   = "x.test is not served by traefik.http.routers.bad.rule — Traefik rejects the rule: unknown matcher Foo"
		dash   = "served proximo-traefik-1 traefik.test"
		web    = "web x.test web"
	)
	auth := []string{proximoAuthLabel, "alice:$2y$hash"}
	for name, tc := range map[string]struct {
		cs                     []container.Summary
		routes, rows, warnings []string
	}{
		"another container gets the host": {
			cs:       []container.Summary{app("n", enableLabel, "true", router+"bad.rule", bad), app("web", proximoHostsLabel, "x.test")},
			routes:   []string{web},
			rows:     []string{"flagged n x.test", "served web x.test"},
			warnings: []string{"container n: " + note},
		},
		"the container's own proximo route gets the host": {
			cs:       []container.Summary{app("web", enableLabel, "true", router+"bad.rule", bad, proximoHostsLabel, "x.test")},
			routes:   []string{web},
			rows:     []string{"flagged web x.test", "served web x.test"},
			warnings: []string{note},
		},
		"the good router is kept": {
			cs:       []container.Summary{app("n", enableLabel, "true", router+"bad.rule", bad, router+"good.rule", "Host(`good.test`)")},
			routes:   []string{"n good.test"},
			rows:     []string{"flagged n x.test", "served n good.test"},
			warnings: []string{note},
		},
		"the reserved host is not claimed": {
			cs: []container.Summary{app("n", enableLabel, "true", router+"bad.rule", "Host(`traefik.test`) &&",
				tcp, "HostSNI(`traefik.test`) || HostSNI('x')")},
			rows: []string{"flagged n traefik.test", "flagged n traefik.test"},
			warnings: []string{"traefik.test is not served by traefik.http.routers.bad.rule — Traefik rejects the rule: 1:",
				"traefik.test is not served by traefik.tcp.routers.t.rule — Traefik rejects the rule: HostSNI takes strings"},
		},
		"a reason of one line": {
			cs:       []container.Summary{app("n", enableLabel, "true", router+"bad.rule", "PathRegexp(`(\n`)")},
			rows:     []string{"flagged n"},
			warnings: []string{"traefik.http.routers.bad.rule serves nothing — Traefik rejects the rule: PathRegexp: error parsing regexp: missing closing ): `( `"},
		},
		// Blocked all the same, in case Traefik does serve it.
		"with proximo.auth the rule stays blocked": {
			cs: []container.Summary{
				app("n", append(auth, enableLabel, "true", router+"bad.rule", bad)...), app("web", proximoHostsLabel, "x.test")},
			routes:   []string{"deny-n-id ", web},
			rows:     []string{"flagged n x.test", "served web x.test"},
			warnings: []string{note},
		},
		"with proximo.auth and a good rule": {
			cs:       []container.Summary{app("n", append(auth, enableLabel, "true", router+"bad.rule", bad, router+"good.rule", "Host(`good.test`)")...)},
			routes:   []string{"deny-n-id good.test"},
			rows:     []string{"flagged n good.test", "flagged n x.test"},
			warnings: []string{note, "the traefik.* rule for good.test is blocked"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := planOf(t, ShareNames{}, append(stackServices(), tc.cs...)...)
			routes, rows, warnings := planText(p)
			if want := slices.Sorted(slices.Values(append(tc.routes, "dashboard traefik.test"))); !slices.Equal(routes, want) {
				t.Errorf("routes = %q, want %q", routes, want)
			}
			slices.Sort(rows)
			if want := slices.Sorted(slices.Values(append(tc.rows, dash))); !slices.Equal(rows, want) {
				t.Errorf("rows = %q, want %q", rows, want)
			}
			if !slices.EqualFunc(warnings, tc.warnings, strings.Contains) {
				t.Errorf("warnings = %q, want %q", warnings, tc.warnings)
			}
			for _, rc := range p.routes {
				if rc.safe == "deny-n-id" && !slices.ContainsFunc(rc.denied, func(r denyRule) bool { return r.rule == bad }) {
					t.Errorf("the rejected rule is not blocked: %+v", rc.denied)
				}
			}
		})
	}
}

// TestPlanHostsInAnyCase: Traefik matches a host in any case, so two spellings
// of one are one claim, wherever the hosts of a label go.
func TestPlanHostsInAnyCase(t *testing.T) {
	const hosts, port = proximoHostsLabel, proximoPortLabel
	peer := ShareNames{Machine: "studio-01", PeerSuffix: "mesh.internal"}
	for name, tc := range map[string]struct {
		cs           []container.Summary
		routes, rows []string
	}{
		"two containers": {
			cs:     []container.Summary{app("a", hosts, "Web.test", port, "80"), app("b", hosts, "web.test", port, "81")},
			routes: []string{"a web.test a"},
			rows:   []string{"collision b web.test", "served a web.test"},
		},
		"one container": {
			cs:     []container.Summary{app("a", hosts, "Web.test, web.TEST")},
			routes: []string{"a web.test a"},
			rows:   []string{"served a web.test"},
		},
		"replicas": {
			cs:     []container.Summary{app("shop/web-1", hosts, "Web.test", port, "80"), app("shop/web-2", hosts, "web.test", port, "80")},
			routes: []string{"shop-web web.test,web.shop.test shop-web-1,shop-web-2"},
			rows:   []string{"served shop-web-1 web.test"},
		},
		"TCP routes": {
			cs:     []container.Summary{app("a", hosts, "DB.test", proximoTCPPortLabel, "1"), app("b", hosts, "db.test", proximoTCPPortLabel, "2")},
			routes: []string{"a db.test a"},
			rows:   []string{"collision b db.test", "served a db.test"},
		},
		"qualified and peer names": {
			cs:     []container.Summary{app("shop/api-1", hosts, "Api.TEST", proximoShareLabel, "true")},
			routes: []string{"shop-api api.test,api.shop.test,api.studio-01.mesh.internal,api.shop.studio-01.mesh.internal shop-api-1"},
			rows:   []string{"served shop-api-1 api.test"},
		},
		"a native rule": {
			cs:     []container.Summary{app("a", hosts, "WEB.test"), app("n", enableLabel, "true", "traefik.http.routers.n.rule", "Host(`Web.test`)")},
			routes: []string{"n Web.test"},
			rows:   []string{"collision a web.test", "served n Web.test"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			routes, rows, _ := planText(planOf(t, peer, append(stackServices(), tc.cs...)...))
			routes = slices.DeleteFunc(routes, func(s string) bool { return strings.HasPrefix(s, "dashboard ") })
			rows = slices.DeleteFunc(rows, func(s string) bool { return strings.HasSuffix(s, " traefik.test") })
			slices.Sort(rows)
			if !slices.Equal(routes, tc.routes) || !slices.Equal(rows, tc.rows) {
				t.Errorf("routes = %q, rows = %q, want %q and %q", routes, rows, tc.routes, tc.rows)
			}
		})
	}
}
