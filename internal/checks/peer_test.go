package checks

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/filippolmt/proximo/internal/docker"
)

// sharingEnv is a healthy machine that shares: every peer value set, an
// intermediate valid for a year, and the mesh routing its subtree.
func sharingEnv() Env {
	env := healthyEnv()
	env.Peer.Machine, env.Peer.PeerSuffix, env.Peer.Address = "studio-01", "mesh.internal", "100.89.88.2"
	env.Peer.TeamRoot = "/team-root.crt"
	env.Intermediate = func() (*x509.Certificate, error) {
		return &x509.Certificate{NotAfter: time.Now().AddDate(1, 0, 0), PermittedDNSDomains: []string{".studio-01.mesh.internal"}}, nil
	}
	env.QueryAt = func(_ context.Context, server, _ string) (string, error) {
		if server != "100.89.88.2:5354" {
			return "", errors.New("wrong server " + server)
		}
		return "100.89.88.2", nil
	}
	env.SystemResolve = func(_ context.Context, name string) (string, error) {
		if strings.HasSuffix(name, ".mesh.internal") {
			return "100.89.88.2", nil
		}
		return "127.0.0.1", nil
	}
	env.InterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	env.DialUnheld = func(context.Context, string) error { return syscall.ECONNREFUSED }
	env.PeerPublished = func(context.Context, docker.PeerService, string) (bool, error) { return true, nil }
	env.TLSHandshake = func(_ context.Context, addr, _ string) error {
		if addr != "100.89.88.2:443" && addr != "127.0.0.1:443" {
			return errors.New("wrong address " + addr)
		}
		return nil
	}
	return env
}

func outcomes(env Env) map[string]Result {
	got := map[string]Result{}
	for _, o := range Run(context.Background(), All(env)).Outcomes {
		got[o.Check.ID] = o.Result
	}
	return got
}

// On a machine that has not opted in, every peer Check is Skipped, and the
// local DNS Checks return exactly what they do configured (constraint 9).
func TestPeerChecksSkippedUnconfigured(t *testing.T) {
	unset, set := outcomes(healthyEnv()), outcomes(sharingEnv())
	for _, id := range []string{IDPeerIntermediate, IDPeerRoutes, IDPeerDNS, IDPeerRelay, IDMesh} {
		if unset[id].Status != Skip {
			t.Errorf("%s = %s unconfigured, want skip", id, unset[id].Status)
		}
		if set[id].Status != Pass {
			t.Errorf("%s = %s %q configured, want pass", id, set[id].Status, set[id].Detail)
		}
	}
	for _, id := range []string{IDDNSServer, IDDNSResolver} {
		if unset[id] != set[id] {
			t.Errorf("%s = %+v unconfigured, %+v configured", id, unset[id], set[id])
		}
	}
}

func TestPeerIntermediate(t *testing.T) {
	env := sharingEnv()
	env.Intermediate = func() (*x509.Certificate, error) {
		return &x509.Certificate{NotAfter: time.Now().AddDate(0, 0, 20), PermittedDNSDomains: []string{".studio-01.mesh.internal"}}, nil
	}
	if r := outcomes(env)[IDPeerIntermediate]; r.Status != Fail || r.Remedy != "proximo config csr" || !strings.Contains(r.Detail, "expires") {
		t.Errorf("20 days left = %+v, want a failure a month ahead", r)
	}
	env.Intermediate = func() (*x509.Certificate, error) {
		return &x509.Certificate{NotAfter: time.Now().AddDate(0, 0, -1), PermittedDNSDomains: []string{".studio-01.mesh.internal"}}, nil
	}
	if r := outcomes(env)[IDPeerIntermediate]; r.Status != Fail || !strings.Contains(r.Detail, "expired") {
		t.Errorf("expired = %+v", r)
	}
	env.Intermediate = func() (*x509.Certificate, error) { return nil, nil }
	if r := outcomes(env)[IDPeerIntermediate]; r.Status != Skip {
		t.Errorf("no intermediate = %+v, want skip", r)
	}
}

func TestPeerRoutes(t *testing.T) {
	env := sharingEnv()
	env.Routes = func(context.Context) ([]docker.Route, error) {
		return []docker.Route{
			{Container: "web", Host: "web.test", Share: true},
			{Container: "db", Host: "db.test", ShareTCP: true},
			{Container: "api", Host: "api.example.com", Share: true, ShareOutside: true},
		}, nil
	}
	r := outcomes(env)[IDPeerRoutes]
	if r.Status != Fail || r.Remedy != "docker inspect --format '{{json .Config.Labels}}' db api" || !strings.Contains(r.Detail, "TCP") || !strings.Contains(r.Detail, "api.example.com") {
		t.Errorf("peer-routes = %+v", r)
	}
}

// A shared route this machine does not serve on its peer names is a failure,
// with the command for the first missing value: a colleague would find out first.
func TestPeerRoutesFailsWhenSharedAndNotServed(t *testing.T) {
	none := func() (*x509.Certificate, error) { return nil, nil }
	shared := docker.Route{Container: "web", Host: "web.test", Share: true}
	tcp := docker.Route{Container: "db", Host: "db.test", ShareTCP: true}
	cases := map[string]struct {
		edit   func(*Env)
		routes []docker.Route
		status Status
		remedy string
		detail []string
	}{
		"team root missing": {func(e *Env) { e.Peer.TeamRoot = "" }, []docker.Route{shared},
			Fail, "proximo config team-root <path>", []string{"1 shared route(s) not served", "team-root is not configured"}},
		"intermediate missing": {func(e *Env) { e.Intermediate = none }, []docker.Route{shared},
			Fail, "proximo config csr", []string{"intermediate is not configured"}},
		"every value past the names missing": {func(e *Env) { e.Peer.Address, e.Peer.TeamRoot, e.Intermediate = "", "", none }, []docker.Route{shared},
			Fail, "proximo config address <ip>", []string{"address, team-root and intermediate are not configured"}},
		"a label mistake beside it": {func(e *Env) { e.Peer.TeamRoot = "" }, []docker.Route{shared, tcp},
			Fail, "proximo config team-root <path>", []string{"team-root is not configured", "db is a TCP route"}},
		"only the address missing": {func(e *Env) { e.Peer.Address = "" }, []docker.Route{shared},
			Pass, "", []string{"1 shared route(s)"}},
		"no shared route": {func(e *Env) { e.Peer.TeamRoot = "" }, nil,
			Pass, "", []string{"no route is shared"}},
		"unconfigured": {func(e *Env) { e.Peer.Machine = "" }, []docker.Route{shared},
			Skip, "", nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := sharingEnv()
			env.Routes = func(context.Context) ([]docker.Route, error) { return tc.routes, nil }
			tc.edit(&env)
			r := outcomes(env)[IDPeerRoutes]
			if r.Status != tc.status || r.Remedy != tc.remedy {
				t.Errorf("peer-routes = %+v, want %s with remedy %q", r, tc.status, tc.remedy)
			}
			for _, d := range tc.detail {
				if !strings.Contains(r.Detail, d) {
					t.Errorf("detail = %q, want %q in it", r.Detail, d)
				}
			}
		})
	}
}

// An address the peer services cannot answer with counts as missing: they are
// not in the stack, so there is nothing for these Checks to ask.
func TestPeerServiceChecksSkipAnInvalidAddress(t *testing.T) {
	env := sharingEnv()
	env.Peer.Address = "fd00::1"
	got := outcomes(env)
	for _, id := range []string{IDPeerDNS, IDPeerRelay, IDMesh} {
		if got[id].Status != Skip {
			t.Errorf("%s = %+v, want skip", id, got[id])
		}
	}
}

func TestPeerDNSSaysWhetherTheAddressIsHeld(t *testing.T) {
	env := sharingEnv()
	env.QueryAt = func(context.Context, string, string) (string, error) { return "", errors.New("connection refused") }
	r := outcomes(env)
	if r[IDPeerDNS].Status != Fail || r[IDPeerDNS].Remedy != "proximo up" || !strings.Contains(r[IDPeerDNS].Detail, "held by no interface") {
		t.Errorf("peer-dns = %+v", r[IDPeerDNS])
	}
	// One answer, as dns-server and dns-resolver are: mesh waits on it.
	if r[IDMesh].Status != Skip {
		t.Errorf("mesh = %+v, want skip behind peer-dns", r[IDMesh])
	}
	// Stopping the peer DNS service never fails stack (Acceptance 13).
	if r[IDStack].Status != Pass {
		t.Errorf("stack = %+v", r[IDStack])
	}
}

// The relay is what a colleague reaches, now that Traefik is on the loopback:
// a handshake that does not complete fails with proximo up and says whether
// the mesh address is held at all.
func TestPeerRelaySaysWhetherTheAddressIsHeld(t *testing.T) {
	env := sharingEnv()
	env.TLSHandshake = func(_ context.Context, addr, _ string) error {
		if addr == "127.0.0.1:443" {
			return nil
		}
		return errors.New("connection refused")
	}
	r := outcomes(env)
	if r[IDPeerRelay].Status != Fail || r[IDPeerRelay].Remedy != "proximo up" || !strings.Contains(r[IDPeerRelay].Detail, "held by no interface") {
		t.Errorf("peer-relay = %+v", r[IDPeerRelay])
	}
	if r[IDStack].Status != Pass {
		t.Errorf("stack = %+v", r[IDStack])
	}
	// The relay down says nothing about Traefik's own port.
	if r[IDTraefikHost].Status != Pass {
		t.Errorf("traefik-host = %+v", r[IDTraefikHost])
	}
}

// selfUnreachableEnv is a sharing machine whose packets to its own mesh address
// are lost, while the address is held and both peer services are published: macOS
// with the address on a utun interface.
func selfUnreachableEnv() Env {
	env := sharingEnv()
	lost := &net.OpError{Op: "read", Net: "udp", Err: os.ErrDeadlineExceeded}
	env.QueryAt = func(context.Context, string, string) (string, error) { return "", lost }
	env.TLSHandshake = func(_ context.Context, addr, _ string) error {
		if addr == "127.0.0.1:443" {
			return nil
		}
		return context.DeadlineExceeded
	}
	env.InterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("100.89.88.2"), Mask: net.CIDRMask(32, 32)}}, nil
	}
	env.DialUnheld = func(context.Context, string) error { return lost }
	env.PeerPublished = func(_ context.Context, svc docker.PeerService, address string) (bool, error) {
		switch got := fmt.Sprintf("%s %s:%d/%s", svc.Role, address, svc.Port, svc.Proto); got {
		case "peer-dns 100.89.88.2:5354/udp", "peer-relay 100.89.88.2:443/tcp":
			return true, nil
		default:
			return false, errors.New("wrong question " + got)
		}
	}
	return env
}

// A machine that cannot reach its own mesh address cannot answer for a
// colleague: the Checks are Skipped with the command to run from another machine,
// and doctor exits zero.
func TestPeerServicesSkipWhereTheMachineCannotReachItself(t *testing.T) {
	env := selfUnreachableEnv()
	rep := Run(context.Background(), All(env))
	if !rep.OK() {
		t.Errorf("failures = %+v, want none", rep.Failures())
	}
	r := outcomes(env)
	for id, command := range map[string]string{
		IDPeerDNS:   "dig @100.89.88.2 -p 5354 proximo-doctor.studio-01.mesh.internal +short",
		IDPeerRelay: "openssl s_client -connect 100.89.88.2:443 -servername proximo-doctor.studio-01.mesh.internal",
	} {
		if r[id].Status != Skip || r[id].Remedy != "" || !strings.Contains(r[id].Detail, "cannot reach its own mesh address") || !strings.Contains(r[id].Detail, command) {
			t.Errorf("%s = %+v, want a skip naming %q", id, r[id], command)
		}
	}
	if r[IDMesh].Status != Skip {
		t.Errorf("mesh = %+v, want skip behind peer-dns", r[IDMesh])
	}
}

// Everything short of that whole picture is still a failure cured by proximo up.
func TestPeerServicesFailWhenTheMachineIsNotTheCause(t *testing.T) {
	cases := map[string]struct {
		edit   func(*Env)
		detail string
	}{
		"container not running and published": {func(e *Env) {
			e.PeerPublished = func(context.Context, docker.PeerService, string) (bool, error) { return false, nil }
		}, "is not running and published on 100.89.88.2:"},
		"Docker does not say": {func(e *Env) {
			e.PeerPublished = func(context.Context, docker.PeerService, string) (bool, error) {
				return false, errors.New("daemon down")
			}
		}, "daemon down"},
		"unheld dial refused": {func(e *Env) {
			e.DialUnheld = func(context.Context, string) error { return syscall.ECONNREFUSED }
		}, "is held by an interface"},
		"unheld dial accepted": {func(e *Env) {
			e.DialUnheld = func(context.Context, string) error { return nil }
		}, "is held by an interface"},
		"address held by no interface": {func(e *Env) {
			e.InterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
		}, "is held by no interface"},
		"interfaces unreadable": {func(e *Env) {
			e.InterfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("no") }
		}, ""},
		"connection refused": {func(e *Env) {
			e.QueryAt = func(context.Context, string, string) (string, error) { return "", syscall.ECONNREFUSED }
			e.TLSHandshake = func(context.Context, string, string) error { return syscall.ECONNREFUSED }
		}, "refused"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := selfUnreachableEnv()
			tc.edit(&env)
			r := outcomes(env)
			for _, id := range []string{IDPeerDNS, IDPeerRelay} {
				if r[id].Status != Fail || r[id].Remedy != "proximo up" || !strings.Contains(r[id].Detail, tc.detail) {
					t.Errorf("%s = %+v, want a failure with %q", id, r[id], tc.detail)
				}
			}
		})
	}
	env := selfUnreachableEnv()
	env.QueryAt = func(context.Context, string, string) (string, error) { return "100.89.88.3", nil }
	if r := outcomes(env)[IDPeerDNS]; r.Status != Fail || r.Remedy != "proximo up" {
		t.Errorf("a wrong answer = %+v, want a failure", r)
	}
}

// The unheld dial is made only to explain a timeout.
func TestTheUnheldDialRunsOnlyAfterATimeout(t *testing.T) {
	for name, env := range map[string]Env{"answering": sharingEnv(), "unconfigured": healthyEnv()} {
		env.DialUnheld = func(context.Context, string) error {
			t.Errorf("%s: the unheld dial ran", name)
			return nil
		}
		outcomes(env)
	}
}

func TestMeshRemedy(t *testing.T) {
	env := sharingEnv()
	env.SystemResolve = func(context.Context, string) (string, error) { return "", nil }
	if r := outcomes(env)[IDMesh]; r.Status != Fail || r.Remedy != env.ResolverRemedy {
		t.Errorf("mesh without mesh-remedy = %+v, want the platform command", r)
	}
	env.Peer.MeshRemedy = "meshctl status"
	if r := outcomes(env)[IDMesh]; r.Remedy != "meshctl status" {
		t.Errorf("mesh remedy = %q, want the configured one", r.Remedy)
	}
}

// A configuration that cannot be read says so, rather than claiming a value
// is unset.
func TestPeerChecksNameAnUnreadableConfig(t *testing.T) {
	env := healthyEnv()
	env.ConfigErr = errors.New("invalid character 'x'")
	got := outcomes(env)
	for _, id := range []string{IDPeerIntermediate, IDPeerRoutes, IDPeerDNS, IDPeerRelay} {
		if got[id].Status != Skip || !strings.Contains(got[id].Detail, "could not be read") {
			t.Errorf("%s = %+v", id, got[id])
		}
	}
}

func TestPeerIntermediateWithoutASingleSubtree(t *testing.T) {
	env := sharingEnv()
	env.Intermediate = func() (*x509.Certificate, error) {
		return &x509.Certificate{NotAfter: time.Now().AddDate(1, 0, 0)}, nil
	}
	if r := outcomes(env)[IDPeerIntermediate]; r.Status != Fail || !strings.Contains(r.Detail, "not constrained to a single subtree") {
		t.Errorf("peer-intermediate = %+v", r)
	}
}

// Sharing through a gateway alone: the relay is asked for, every Check about
// peer names is Skipped, and this machine has to resolve its own names itself.
func TestGatewayNames(t *testing.T) {
	env := healthyEnv()
	env.Peer.Machine, env.Peer.GatewaySuffix = "studio-01", "web.example.com"
	if r := outcomes(env)[IDGatewayNames]; r.Status != Fail || r.Remedy != "proximo config address <ip>" {
		t.Errorf("without an address = %+v", r)
	}
	env.Peer.Address = "100.89.88.2"
	env.Routes = func(context.Context) ([]docker.Route, error) {
		return []docker.Route{{Container: "api", Host: "api.test", Share: true, Gateway: "api--studio-01.web.example.com"}}, nil
	}
	var asked string
	env.TLSHandshake = func(_ context.Context, addr, name string) error {
		if addr == "100.89.88.2:443" {
			asked = name
		}
		return nil
	}
	got := outcomes(env)
	for id, want := range map[string]Status{
		IDGatewayNames: Pass, IDPeerRelay: Pass,
		IDPeerDNS: Skip, IDMesh: Skip, IDPeerRoutes: Skip, IDPeerIntermediate: Skip,
	} {
		if got[id].Status != want {
			t.Errorf("%s = %+v", id, got[id])
		}
	}
	if asked != "proximo-doctor--studio-01.web.example.com" {
		t.Errorf("the relay was asked for %q", asked)
	}

	local := env.SystemResolve
	env.SystemResolve = func(ctx context.Context, name string) (string, error) {
		if strings.HasSuffix(name, ".web.example.com") {
			return "100.89.88.9", nil // the gateway's
		}
		return local(ctx, name)
	}
	if r := outcomes(env)[IDGatewayNames]; r.Status != Fail || r.Remedy != "proximo up" {
		t.Errorf("resolved to the gateway = %+v", r)
	}
}
