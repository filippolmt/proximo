package dns

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/filippolmt/proximo/internal/platform"
	"github.com/miekg/dns"
)

// fileRunner does the privileged writes as the user, in the test's directory.
type fileRunner struct {
	platform.Runner
	writes, sudo int
	sudoErr      error
}

func (r *fileRunner) WriteFilePrivileged(p string, data []byte, mode os.FileMode) error {
	r.writes++
	return os.WriteFile(p, data, mode)
}
func (r *fileRunner) RemoveFilePrivileged(p string) error { r.writes++; return os.Remove(p) }
func (r *fileRunner) Sudo(...string) error                { r.sudo++; return r.sudoErr }

func TestSyncGatewayDarwin(t *testing.T) {
	orig := resolverDirDarwin
	resolverDirDarwin = t.TempDir()
	t.Cleanup(func() { resolverDirDarwin = orig })
	// Files that are not proximo's gateway names stay, whatever happens.
	foreign := map[string]string{"test": "nameserver 127.0.0.1\nport 5354\n", "corp.example.com": "nameserver 10.0.0.1\n"}
	for n, data := range foreign {
		if err := os.WriteFile(filepath.Join(resolverDirDarwin, n), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := &fileRunner{}
	for _, tc := range []struct {
		names  []string
		writes int
	}{
		{[]string{"a--m.example.com", "b--m.example.com"}, 2},
		{[]string{"a--m.example.com", "b--m.example.com"}, 0},
		{[]string{"b--m.example.com", "c--m.example.com"}, 2},
		{nil, 2},
	} {
		r.writes = 0
		if err := syncGatewayDarwin(r, tc.names); err != nil {
			t.Fatal(err)
		}
		if got, _ := gatewayNamesDarwin(); !slices.Equal(got, tc.names) || r.writes != tc.writes {
			t.Errorf("names %v with %d writes, want %v with %d", got, r.writes, tc.names, tc.writes)
		}
	}
	for n, data := range foreign {
		if got, _ := os.ReadFile(filepath.Join(resolverDirDarwin, n)); string(got) != data {
			t.Errorf("%s changed: %q", n, got)
		}
	}
}

func TestSyncGatewayLinux(t *testing.T) {
	orig := resolvedDropInDir
	resolvedDropInDir = t.TempDir()
	t.Cleanup(func() { resolvedDropInDir = orig })
	names := []string{"a--m.example.com", "b--m.example.com"}
	if err := os.WriteFile(gatewayDropIn(), []byte(gatewayFileLinux(names)), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := gatewayNamesLinux(); err != nil || !slices.Equal(got, names) {
		t.Errorf("names = %v, %v", got, err)
	}
	origResolved := requireResolved
	requireResolved = func() error { return nil }
	t.Cleanup(func() { requireResolved = origResolved })
	// A systemd-resolved that did not restart does not know the new name: it is
	// not listed, so the next sync tries again.
	failing := &fileRunner{sudoErr: errors.New("boom")}
	if err := syncGatewayLinux(failing, append(names, "c--m.example.com")); err == nil {
		t.Error("a failed restart is not reported")
	}
	if got, err := gatewayNamesLinux(); err != nil || !slices.Equal(got, names) {
		t.Errorf("after a failed restart: names = %v, %v", got, err)
	}
	// Removing is another matter: a second uninstall must get past it.
	if err := syncGatewayLinux(failing, nil); err == nil {
		t.Error("a failed restart is not reported on removal")
	}
	if err := syncGatewayLinux(failing, nil); err != nil {
		t.Errorf("second removal: %v", err)
	}
	// Nor is there anything to restart when systemd-resolved is gone.
	if err := os.WriteFile(gatewayDropIn(), []byte(gatewayFileLinux(names)), 0o644); err != nil {
		t.Fatal(err)
	}
	requireResolved = func() error { return ErrNoSystemdResolved }
	r := &fileRunner{}
	if err := syncGatewayLinux(r, nil); err != nil || r.sudo != 0 {
		t.Errorf("removal without systemd-resolved: %v, %d restarts", err, r.sudo)
	}
	if got, _ := gatewayNamesLinux(); len(got) != 0 {
		t.Errorf("left behind: %v", got)
	}
}

type answer struct {
	dns.ResponseWriter
	msg *dns.Msg
}

func (a *answer) WriteMsg(m *dns.Msg) error { a.msg = m; return nil }

// Only this machine's gateway names join the TLD on the loopback: a colleague's
// goes upstream like any other name.
func TestServerAnswersGatewayNames(t *testing.T) {
	up, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	upstream := &dns.Server{PacketConn: up, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetRcode(r, dns.RcodeNameError)
		_ = w.WriteMsg(m)
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	defer upstream.Shutdown()

	ask := func(tail, name string) string {
		s := &Server{TLD: "test", GatewayTail: tail, Upstream: []string{up.LocalAddr().String()}, answer: net.IPv4(127, 0, 0, 1), client: &dns.Client{}}
		q, a := new(dns.Msg), &answer{}
		q.SetQuestion(dns.Fqdn(name), dns.TypeA)
		s.handle(a, q)
		if len(a.msg.Answer) == 1 {
			return a.msg.Answer[0].(*dns.A).A.String()
		}
		return ""
	}
	const tail = "--studio-01.web.example.com"
	for _, tc := range []struct{ tail, name, want string }{
		{tail, "api--studio-01.web.example.com", "127.0.0.1"},
		{tail, "api.test", "127.0.0.1"},
		{tail, "api--studio-02.web.example.com", ""},
		{"", "api--studio-01.web.example.com", ""},
		{"", "api.test", "127.0.0.1"},
	} {
		if got := ask(tc.tail, tc.name); got != tc.want {
			t.Errorf("tail %q: %s = %q, want %q", tc.tail, tc.name, got, tc.want)
		}
	}
}
