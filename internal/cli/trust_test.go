package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/tls"
)

// TestApplyTrustOrder asserts the trust command writes the system store before
// the NSS store, passing the privileged runner through to both.
func TestApplyTrustOrder(t *testing.T) {
	origSystem, origNSS := installSystemTrust, installNSSTrust
	t.Cleanup(func() { installSystemTrust, installNSSTrust = origSystem, origNSS })

	var order []string
	var systemRunner, nssRunner platform.Runner
	installSystemTrust = func(r platform.Runner) error {
		order = append(order, "system")
		systemRunner = r
		return nil
	}
	installNSSTrust = func(r platform.Runner) error {
		order = append(order, "nss")
		nssRunner = r
		return nil
	}

	if err := applyTrust(io.Discard, defaultRunner); err != nil {
		t.Fatalf("applyTrust: %v", err)
	}

	if len(order) != 2 || order[0] != "system" || order[1] != "nss" {
		t.Errorf("call order = %v, want [system nss]", order)
	}
	if systemRunner != defaultRunner || nssRunner != defaultRunner {
		t.Error("trust writes did not receive the default privileged runner")
	}
}

// TestApplyTrustSystemErrorStops ensures a system-store failure short-circuits
// before the NSS store is touched.
func TestApplyTrustSystemErrorStops(t *testing.T) {
	origSystem, origNSS := installSystemTrust, installNSSTrust
	t.Cleanup(func() { installSystemTrust, installNSSTrust = origSystem, origNSS })

	installSystemTrust = func(platform.Runner) error { return io.ErrClosedPipe }
	nssRan := false
	installNSSTrust = func(platform.Runner) error { nssRan = true; return nil }

	if err := applyTrust(io.Discard, defaultRunner); err == nil {
		t.Fatal("expected system-store error to propagate")
	}
	if nssRan {
		t.Error("NSS trust ran despite a system-store failure")
	}
}

// stubTrust replaces every trust-store write with a recorder.
func stubTrust(t *testing.T) *[]string {
	t.Helper()
	origSystem, origNSS, origRoot, origRootNSS, origRemove := installSystemTrust, installNSSTrust, installTeamRootSystemTrust, installTeamRootNSSTrust, removeTeamRootTrust
	t.Cleanup(func() {
		installSystemTrust, installNSSTrust, installTeamRootSystemTrust, installTeamRootNSSTrust, removeTeamRootTrust = origSystem, origNSS, origRoot, origRootNSS, origRemove
	})
	var calls []string
	installSystemTrust = func(platform.Runner) error { calls = append(calls, "system"); return nil }
	installNSSTrust = func(platform.Runner) error { calls = append(calls, "nss"); return nil }
	installTeamRootSystemTrust = func(_ platform.Runner, path string) error { calls = append(calls, "team-root "+path); return nil }
	installTeamRootNSSTrust = func(platform.Runner, string) error { return nil }
	removeTeamRootTrust = func(_ platform.Runner, fp string) error { calls = append(calls, "remove team-root "+fp); return nil }
	return &calls
}

// configureTeamRoot saves a Peer suffix and a team root that covers it, and
// returns the config with the root's fingerprint.
func configureTeamRoot(t *testing.T) (config.Config, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.PeerSuffix = "mesh.internal"
	cfg.TeamRoot = writeTeamRoot(t)
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	return cfg, fingerprintOf(t, cfg.TeamRoot)
}

// trust installs the team root after the local CA, and records what it
// installed, so uninstall removes it without needing the file.
func TestTrustConfiguredTeamRoot(t *testing.T) {
	calls := stubTrust(t)
	cfg, fp := configureTeamRoot(t)
	var out bytes.Buffer
	if err := trustConfiguredTeamRoot(&out, defaultRunner); err != nil {
		t.Fatal(err)
	}
	if want := []string{"team-root " + cfg.TeamRoot}; !slices.Equal(*calls, want) {
		t.Errorf("calls = %v, want %v", *calls, want)
	}
	if !strings.Contains(out.String(), teamRootApplyMsg) {
		t.Errorf("output = %q", out.String())
	}
	saved, err := config.Load()
	if err != nil || saved.TeamRootTrusted != fp {
		t.Errorf("TeamRootTrusted = %q, %v; want %s", saved.TeamRootTrusted, err, fp)
	}
}

// Without a team root, trust does exactly what it did before.
func TestTrustConfiguredTeamRootUnconfigured(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	calls := stubTrust(t)
	var out bytes.Buffer
	if err := trustConfiguredTeamRoot(&out, defaultRunner); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 || out.Len() != 0 {
		t.Errorf("calls = %v, output = %q; want nothing", *calls, out.String())
	}
}

// A replaced team root leaves the trust stores: the macOS keychain selects by
// fingerprint, so nothing else would ever remove the old one.
func TestTrustTeamRootReplacesTheOldAnchor(t *testing.T) {
	calls := stubTrust(t)
	cfg, fp := configureTeamRoot(t)
	cfg.TeamRootTrusted = "OLD"
	if err := trustTeamRoot(defaultRunner, &cfg); err != nil {
		t.Fatal(err)
	}
	if want := []string{"remove team-root OLD", "team-root " + cfg.TeamRoot}; !slices.Equal(*calls, want) {
		t.Errorf("calls = %v, want %v", *calls, want)
	}
	if cfg.TeamRootTrusted != fp {
		t.Errorf("TeamRootTrusted = %q, want %s", cfg.TeamRootTrusted, fp)
	}
}

// The file is judged again before it reaches a trust store: it may have
// changed, or the suffix may have, since config team-root accepted it.
func TestTrustTeamRootRefusesARootThatNoLongerValidates(t *testing.T) {
	calls := stubTrust(t)
	cfg, _ := configureTeamRoot(t)
	cfg.PeerSuffix = "other.internal"
	if err := trustTeamRoot(defaultRunner, &cfg); err == nil || !strings.Contains(err.Error(), "does not cover other.internal") {
		t.Fatalf("err = %v, want the team root refused", err)
	}
	if len(*calls) != 0 || cfg.TeamRootTrusted != "" {
		t.Errorf("calls = %v, TeamRootTrusted = %q; want nothing installed", *calls, cfg.TeamRootTrusted)
	}
}

// The stack signs with its own copy of the CA, so trust never replaces a damaged
// one: it names the command that does, and touches neither the file nor a store.
func TestTrustRefusesADamagedCA(t *testing.T) {
	calls := stubTrust(t)
	t.Setenv("HOME", t.TempDir())
	_, keyPath, err := tls.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := newTrustCmd()
	cmd.SetOut(io.Discard)
	if err := runTrust(cmd); err == nil || !strings.Contains(err.Error(), "proximo install") {
		t.Errorf("err = %v, want it to name proximo install", err)
	}
	if got, _ := os.ReadFile(keyPath); string(got) != "garbage" || len(*calls) != 0 {
		t.Errorf("trust changed the CA (%q) or the stores (%v)", got, *calls)
	}
}

func runTrustCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newTrustCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// addNSSDatabase gives the test's home a browser store.
func addNSSDatabase(t *testing.T) {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".pki", "nssdb")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cert9.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// One command enrols a Resolving peer from the root team-ca mints: suffix and
// root configured, the fingerprint printed, the root trusted, and no local CA.
func TestTrustFileEnrolsAResolvingPeer(t *testing.T) {
	calls := stubTrust(t)
	t.Setenv("HOME", t.TempDir())
	addNSSDatabase(t)
	rootPEM, _, err := tls.NewTeamRoot("mesh.internal")
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "team-root.crt")
	if err := os.WriteFile(file, rootPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(rootPEM)
	sum := sha256.Sum256(block.Bytes)
	want := strings.ReplaceAll(fmt.Sprintf("% X", sum[:]), " ", ":")

	out, err := runTrustCmd(t, file)
	if err != nil {
		t.Fatal(err)
	}
	// The form openssl prints, which is what the team publishes.
	if !strings.Contains(out, want) {
		t.Errorf("output = %q, want the SHA-256 %s", out, want)
	}
	if strings.Contains(out, "Remedy") || strings.Contains(out, "CA trusted") {
		t.Errorf("output = %q, want no warning and no claim about the local CA", out)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	fp := fingerprintOf(t, file)
	if cfg.PeerSuffix != "mesh.internal" || cfg.TeamRoot == file || cfg.TeamRootTrusted != fp {
		t.Errorf("config = %+v", cfg)
	}
	if want := []string{"team-root " + cfg.TeamRoot}; !slices.Equal(*calls, want) {
		t.Errorf("calls = %v, want %v", *calls, want)
	}
	if err := tls.CheckCA(); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("CheckCA = %v, want no local CA", err)
	}

	// The download is gone, and the copy is enough to trust the root again.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := runTrustCmd(t, cfg.TeamRoot); err != nil {
		t.Errorf("trusting the copy: %v", err)
	}
	if _, err := runTrustCmd(t); err != nil {
		t.Errorf("trust with the download gone: %v", err)
	}
}

func TestTrustFileAlsoTrustsAnExistingLocalCA(t *testing.T) {
	calls := stubTrust(t)
	t.Setenv("HOME", t.TempDir())
	if _, _, err := tls.EnsureCA(); err != nil {
		t.Fatal(err)
	}
	if _, err := runTrustCmd(t, writeTeamRoot(t)); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"system", "nss", "team-root " + cfg.TeamRoot}; !slices.Equal(*calls, want) {
		t.Errorf("calls = %v, want %v", *calls, want)
	}
}

// The suffix is the widest permitted subtree, wherever it is listed.
func TestTrustFileReadsTheWidestSubtree(t *testing.T) {
	stubTrust(t)
	t.Setenv("HOME", t.TempDir())
	if _, err := runTrustCmd(t, writeTeamRoot(t, ".studio-01.mesh.internal", ".Mesh.Internal")); err != nil {
		t.Fatal(err)
	}
	if cfg, _ := config.Load(); cfg.PeerSuffix != "mesh.internal" {
		t.Errorf("PeerSuffix = %q, want mesh.internal", cfg.PeerSuffix)
	}
}

// A refusal comes before the first change: no state home, no store.
func TestTrustFileRefusals(t *testing.T) {
	notARoot := filepath.Join(t.TempDir(), "x.crt")
	if err := os.WriteFile(notARoot, []byte("garbage"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ file, want string }{
		"URL":               {"https://example.com/team-root.crt", "Remedy: proximo trust <file>"},
		"missing file":      {filepath.Join(t.TempDir(), "none.crt"), "no such file"},
		"not a certificate": {notARoot, "not a PEM certificate"},
		"two subtrees":      {writeTeamRoot(t, ".mesh.internal", ".example.com"), "ask a custodian for a root with a single one\n    Remedy: proximo trust <file>"},
		// Not beneath: the names only share their ending.
		"lookalike subtree":  {writeTeamRoot(t, ".mesh.internal", ".xmesh.internal"), "ask a custodian for a root with a single one\n    Remedy: proximo trust <file>"},
		"single-label root":  {writeTeamRoot(t, ".internal"), "at least two DNS labels"},
		"mDNS suffix":        {writeTeamRoot(t, ".mesh.local"), "mDNS"},
		"suffix under .test": {writeTeamRoot(t, ".mesh.test"), "every name under .test"},
	} {
		t.Run(name, func(t *testing.T) {
			calls := stubTrust(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			if _, err := runTrustCmd(t, tc.file); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to mention %q", err, tc.want)
			}
			if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 || len(*calls) != 0 {
				t.Errorf("home = %v, %v; calls = %v; want nothing changed", entries, err, *calls)
			}
		})
	}
}

// A damaged local CA is refused as it is without a file, before the team root
// replaces the one configured.
func TestTrustFileRefusesADamagedCA(t *testing.T) {
	calls := stubTrust(t)
	before, _ := configureTeamRoot(t)
	_, keyPath, err := tls.EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runTrustCmd(t, writeTeamRoot(t, ".other.internal")); err == nil || !strings.Contains(err.Error(), "proximo install") {
		t.Errorf("err = %v, want it to name proximo install", err)
	}
	if after, err := config.Load(); err != nil || after != before || len(*calls) != 0 {
		t.Errorf("config = %+v, %v; calls = %v; want nothing changed", after, err, *calls)
	}
}

// failRunner is a recordRunner whose calls containing fail are refused.
type failRunner struct {
	recordRunner
	fail string
}

func (r *failRunner) result() error {
	if last := r.calls[len(r.calls)-1]; r.fail != "" && strings.Contains(last, r.fail) {
		return errors.New(last + ": refused")
	}
	return nil
}
func (r *failRunner) Sudo(args ...string) error {
	_ = r.recordRunner.Sudo(args...)
	return r.result()
}
func (r *failRunner) WriteFilePrivileged(path string, data []byte, mode os.FileMode) error {
	_ = r.recordRunner.WriteFilePrivileged(path, data, mode)
	return r.result()
}

// trustHost is a Linux machine with no browser store, whose certutil can create
// one, or is missing with no package manager to install it from. The real
// trust-store code runs against the returned runner.
func trustHost(t *testing.T, certutil bool) *failRunner {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the Linux trust stores")
	}
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	if certutil {
		script := "#!/bin/sh\nif [ \"$1\" = -N ]; then : > \"${3#sql:}/cert9.db\"; fi\n"
		if err := os.WriteFile(filepath.Join(bin, "certutil"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	host := &failRunner{}
	orig := defaultRunner
	defaultRunner = host
	t.Cleanup(func() { defaultRunner = orig })
	return host
}

// trustedRoot is the fingerprint the saved configuration records, which is all
// uninstall knows of the anchor.
func trustedRoot(t *testing.T) string {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg.TeamRootTrusted
}

func fingerprintOf(t *testing.T, file string) string {
	t.Helper()
	root, err := readTeamRoot(file)
	if err != nil {
		t.Fatal(err)
	}
	return root.SHA1()
}

// proximo creates Chrome's store and trusts the root there, and still warns: a
// browser that makes its own store at first start does not have the root yet.
func TestTrustFileWarnsWhenItCreatedTheBrowserStore(t *testing.T) {
	host := trustHost(t, true)
	file := writeTeamRoot(t)
	out, err := runTrustCmd(t, file)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(host.calls, "\n"), "certutil -A -d sql:"+filepath.Join(os.Getenv("HOME"), ".pki", "nssdb")) {
		t.Errorf("calls = %v, want the root added to the store proximo created", host.calls)
	}
	if !strings.Contains(out, "proximo created Chrome's") || !strings.Contains(out, "start and quit the browser once") ||
		!strings.Contains(out, "\n    Remedy: proximo trust "+file+"\n") {
		t.Errorf("output = %q, want a warning with the Remedy", out)
	}

	// The store is there now, so there is nothing left to warn about.
	if out, err = runTrustCmd(t, file); err != nil || strings.Contains(out, "Remedy") {
		t.Errorf("second run: %q, %v; want no warning", out, err)
	}
}

// No browser store and no way to install certutil: the system store is done, so
// it is a warning, whether or not a local CA goes through the same stores first.
func TestTrustFileWarnsWithoutCertutilOrABrowserStore(t *testing.T) {
	for name, localCA := range map[string]bool{"no local CA": false, "local CA": true} {
		t.Run(name, func(t *testing.T) {
			host := trustHost(t, false)
			if localCA {
				if _, _, err := tls.EnsureCA(); err != nil {
					t.Fatal(err)
				}
			}
			file := writeTeamRoot(t)
			out, err := runTrustCmd(t, file)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out, "only in the system store") || !strings.Contains(out, "no supported package manager") ||
				!strings.Contains(out, "\n    Remedy: proximo trust "+file+"\n") {
				t.Errorf("output = %q, want a warning with the reason and the Remedy", out)
			}
			if !slices.Contains(host.calls, "write /usr/local/share/ca-certificates/proximo-team-root.crt") {
				t.Errorf("calls = %v, want the team root in the system store", host.calls)
			}
			if got := trustedRoot(t); got != fingerprintOf(t, file) {
				t.Errorf("TeamRootTrusted = %q, want the root recorded", got)
			}
			if localCA {
				if _, err := runTrustCmd(t); err == nil {
					t.Error("trust without a file hid the NSS failure")
				}
			}
		})
	}
}

// Only a missing browser store is forgiven: a system store that fails is a
// failure. The certificate may be written by then, so uninstall must know it.
func TestTrustFileFailsWhenTheSystemStoreDoes(t *testing.T) {
	for _, step := range []string{"proximo-team-root.crt", "update-ca-certificates"} {
		t.Run(step, func(t *testing.T) {
			host := trustHost(t, false)
			host.fail = step
			file := writeTeamRoot(t)
			if _, err := runTrustCmd(t, file); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("err = %v, want the system store's failure", err)
			}
			if got := trustedRoot(t); got != fingerprintOf(t, file) {
				t.Errorf("TeamRootTrusted = %q, want the root recorded", got)
			}
		})
	}
}

// A browser store that exists and cannot be written is a failure, and the
// anchor already in the system store is recorded for uninstall.
func TestTrustFileFailsWhenAnExistingBrowserStoreCannotBeWritten(t *testing.T) {
	trustHost(t, false)
	addNSSDatabase(t)
	file := writeTeamRoot(t)
	if _, err := runTrustCmd(t, file); err == nil || !strings.Contains(err.Error(), "no supported package manager") {
		t.Errorf("err = %v, want the NSS failure", err)
	}
	if got := trustedRoot(t); got != fingerprintOf(t, file) {
		t.Errorf("TeamRootTrusted = %q, want the root recorded", got)
	}
}

// install warns about a team root and goes on, or fails later on the stack: what
// reached the system store is recorded either way.
func TestInstallRecordsATeamRootOnlyTheSystemStoreHas(t *testing.T) {
	host := trustHost(t, false)
	cfg, fp := configureTeamRoot(t)
	steps := hostSteps(host, &cfg)
	if err := steps[len(steps)-1].apply(); err != nil {
		t.Fatal(err)
	}
	if got := trustedRoot(t); got != fp {
		t.Errorf("TeamRootTrusted = %q, want %s", got, fp)
	}
}

// A replaced root that is gone is forgotten at once: macOS cannot delete it a
// second time, and the next run must not try.
func TestTrustForgetsTheReplacedRootWhenTheNewOneFails(t *testing.T) {
	host := trustHost(t, true)
	cfg, _ := configureTeamRoot(t)
	cfg.TeamRootTrusted = "OLD"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	host.fail = "write /usr/local/share/ca-certificates/proximo-team-root.crt"
	file := writeTeamRoot(t)
	if _, err := runTrustCmd(t, file); err == nil {
		t.Fatal("want the install failure")
	}
	if got := trustedRoot(t); got != fingerprintOf(t, file) {
		t.Errorf("TeamRootTrusted = %q, want the new root in place of the removed one", got)
	}
}

func TestTrustAfterTheConfiguredFileIsDeleted(t *testing.T) {
	host := trustHost(t, true)
	file := writeTeamRoot(t)
	for _, args := range [][]string{{"peer-suffix", "mesh.internal"}, {"team-root", file}} {
		if _, err := runConfig(t, args...); err != nil {
			t.Fatal(err)
		}
	}
	fp := fingerprintOf(t, file)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := runTrustCmd(t); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(host.calls, "write /usr/local/share/ca-certificates/proximo-team-root.crt") || trustedRoot(t) != fp {
		t.Errorf("calls = %v; want the team root trusted", host.calls)
	}
}

func TestTrustFileWithANewSuffixWarnsAboutTheIntermediate(t *testing.T) {
	stubTrust(t)
	rootPEM, rootKeyPEM, csr := enrol(t)
	intPEM, err := tls.SignIntermediate(rootPEM, rootKeyPEM, csr, "studio-01", "mesh.internal")
	if err != nil {
		t.Fatal(err)
	}
	if err := tls.InstallIntermediate(intPEM); err != nil {
		t.Fatal(err)
	}
	out, err := runTrustCmd(t, writeTeamRoot(t, ".other.internal"))
	if err != nil || !strings.Contains(out, "Remedy: proximo config csr") {
		t.Errorf("out = %q, err = %v; want a warning naming config csr", out, err)
	}
	if cfg, _ := config.Load(); cfg.PeerSuffix != "other.internal" {
		t.Errorf("PeerSuffix = %q, want other.internal", cfg.PeerSuffix)
	}
}
