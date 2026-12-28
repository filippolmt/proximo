package dns

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/platform"
)

// The resolver wiring itself is privileged/OS-bound (sudo, systemctl) and out of
// unit-test scope; the pure path builders are covered here, and the one removal
// that has nothing to undo.

func TestResolverFileDarwin(t *testing.T) {
	if got, want := resolverFileDarwin("test"), "/etc/resolver/test"; got != want {
		t.Fatalf("resolverFileDarwin = %q, want %q", got, want)
	}
}

func TestResolvedDropInPath(t *testing.T) {
	want := fmt.Sprintf("%s/proximo-dev.conf", resolvedDropInDir)
	if got := resolvedDropInPath("dev"); got != want {
		t.Fatalf("resolvedDropInPath = %q, want %q", got, want)
	}
}

func TestResolverPathsAreTLDSpecific(t *testing.T) {
	// Distinct TLDs must yield distinct files so concurrent TLDs never collide.
	if resolverFileDarwin("a") == resolverFileDarwin("b") {
		t.Error("darwin resolver files collide across TLDs")
	}
	if resolvedDropInPath("a") == resolvedDropInPath("b") {
		t.Error("linux drop-in paths collide across TLDs")
	}
	// Sanity: the constant is referenced so the test tracks the real default.
	if config.DNSPort == 0 {
		t.Error("DNSPort constant unexpectedly zero")
	}
}

// noResolved is a host whose systemd-resolved cannot be restarted.
type noResolved struct{ platform.Runner }

func (noResolved) RemoveFilePrivileged(string) error { return nil }
func (noResolved) Sudo(...string) error              { return errors.New("Unit systemd-resolved.service not found") }

// A machine that never configured the resolver may not run systemd-resolved at
// all: uninstall has nothing to reload there. One that did configure it still
// reports the failed restart.
func TestRemoveResolverLinuxWithoutSystemdResolved(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no systemctl, so systemd-resolved is not active
	orig := resolvedDropInDir
	resolvedDropInDir = t.TempDir()
	t.Cleanup(func() { resolvedDropInDir = orig })
	if err := removeResolverLinux(noResolved{}, "test"); err != nil {
		t.Errorf("err = %v, want nothing to undo", err)
	}
	if err := os.WriteFile(resolvedDropInPath("test"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := removeResolverLinux(noResolved{}, "test"); err == nil {
		t.Error("want the failed restart reported when proximo had configured the resolver")
	}
}
