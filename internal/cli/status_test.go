package cli

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/tls"
)

// The table and --json list peer names from the served state on, address or not,
// and neither does below it.
func TestStatusListsPeerNamesOnlyWhenServed(t *testing.T) {
	rootPEM, rootKeyPEM, csr := enrol(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.52")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/containers/json") {
			_, _ = io.WriteString(w, `[{"Id":"traefik","Names":["/proximo-traefik-1"],"Labels":{"`+docker.RoleLabel+`":"traefik"}},
				{"Id":"api","Names":["/api"],"Labels":{"proximo.hosts":"api.test","proximo.port":"80","proximo.share":"true"},
				"NetworkSettings":{"Networks":{"api_default":{"NetworkID":"net","IPAddress":"172.20.0.2"}}}}]`)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())

	check := func(state string, want bool) {
		t.Helper()
		for _, args := range [][]string{{}, {"--json"}} {
			var out bytes.Buffer
			cmd := newStatusCmd()
			cmd.SetOut(&out)
			cmd.SetArgs(args)
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "api.test") {
				t.Fatalf("%s: status %v does not list the route:\n%s", state, args, &out)
			}
			if got := strings.Contains(out.String(), "api.studio-01.mesh.internal"); got != want {
				t.Errorf("%s: status %v lists the peer name = %v, want %v:\n%s", state, args, got, want, &out)
			}
		}
	}

	check("names known", false)
	intPEM, err := tls.SignIntermediate(rootPEM, rootKeyPEM, csr, "studio-01", "mesh.internal")
	if err != nil {
		t.Fatal(err)
	}
	if err := tls.InstallIntermediate(intPEM); err != nil {
		t.Fatal(err)
	}
	check("served, no address", true)
}

func TestPeerCell(t *testing.T) {
	served := docker.Route{Share: true, Peer: "api.studio-01.mesh.internal", PeerQualified: "api.shop.studio-01.mesh.internal"}
	on := docker.Sharing{State: docker.SharingResolvable}
	cases := []struct {
		name    string
		r       docker.Route
		sharing docker.Sharing
		want    string
	}{
		{"served", served, on, "https://api.studio-01.mesh.internal  + api.shop.studio-01.mesh.internal"},
		{"not shared", docker.Route{}, on, ""},
		{"one missing", served, docker.Sharing{Missing: []string{"machine"}}, warnPrefix + "proximo.share is set; not served on its peer names (machine is not configured)"},
		{"several missing", served, docker.Sharing{Missing: []string{"machine", "address", "intermediate"}}, warnPrefix + "proximo.share is set; not served on its peer names (machine, address and intermediate are not configured)"},
		{"only the address missing", served, docker.Sharing{State: docker.SharingServed, Missing: []string{"address"}}, "https://api.studio-01.mesh.internal  + api.shop.studio-01.mesh.internal  " + warnPrefix + "these names do not resolve (address is not configured)"},
		{"lost a Collision", docker.Route{Share: true, Collision: true, PeerQualified: "api.blog.studio-01.mesh.internal"}, on, "https://api.blog.studio-01.mesh.internal"},
		{"TCP route", docker.Route{ShareTCP: true}, on, warnPrefix + "proximo.share ignored on a TCP route"},
	}
	for _, tc := range cases {
		if got := peerCell(tc.r, tc.sharing); got != tc.want {
			t.Errorf("%s: peerCell = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestStackNote(t *testing.T) {
	cases := []struct {
		name string
		info docker.StackInfo
		want string
	}{
		{"whole", docker.StackInfo{Running: true, Roles: []string{"traefik", "dns", "inspector", "watcher"}}, ""},
		{"down", docker.StackInfo{}, warnPrefix + "the proximo stack is not running, so none of these URLs answers — `proximo doctor`"},
		{"degraded", docker.StackInfo{Running: true, Roles: []string{"traefik", "dns"}}, warnPrefix + "the proximo stack is degraded (watcher is not running), so these URLs may not answer — `proximo doctor`"},
		{"degraded twice", docker.StackInfo{Running: true, Roles: []string{"traefik"}}, warnPrefix + "the proximo stack is degraded (dns and watcher are not running), so these URLs may not answer — `proximo doctor`"},
	}
	for _, tc := range cases {
		if got := stackNote(tc.info); got != tc.want {
			t.Errorf("%s: stackNote = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestListenNote(t *testing.T) {
	ap := netip.MustParseAddrPort
	cases := []struct {
		name string
		info docker.StackInfo
		want string
	}{
		{"loopback", docker.StackInfo{Running: true, Listens: []netip.AddrPort{ap("127.0.0.1:80"), ap("127.0.0.1:443")}}, "Listening on 127.0.0.1:80, 127.0.0.1:443"},
		{"shared", docker.StackInfo{Running: true, Listens: []netip.AddrPort{ap("127.0.0.1:443"), ap("100.89.88.2:443")}}, "Listening on 127.0.0.1:443, 100.89.88.2:443"},
		{"wildcard", docker.StackInfo{Running: true, Listens: []netip.AddrPort{ap("0.0.0.0:443")}}, warnPrefix + "Listening on 0.0.0.0:443: every route is reachable from other hosts on this network"},
		{"down", docker.StackInfo{}, ""},
	}
	for _, tc := range cases {
		if got := listenNote(tc.info); got != tc.want {
			t.Errorf("%s: listenNote = %q, want %q", tc.name, got, tc.want)
		}
	}
}
