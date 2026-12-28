package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
)

// TestStopAndCleanStackWiring asserts uninstall stops the stack (which also
// removes the profiled observability containers) and then purges the
// observability secret + env files, in that order, passing the materialized
// stack dir to the cleanup.
func TestStopAndCleanStackWiring(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	var order []string
	var purgedDir string

	origTeardown, origPurge := teardownStack, purgeObservability
	t.Cleanup(func() { teardownStack, purgeObservability = origTeardown, origPurge })

	teardownStack = func() error {
		order = append(order, "teardown")
		return nil
	}
	purgeObservability = func(stackDir string) error {
		order = append(order, "purge")
		purgedDir = stackDir
		return nil
	}

	if err := stopAndCleanStack(io.Discard); err != nil {
		t.Fatalf("stopAndCleanStack: %v", err)
	}

	if len(order) != 2 || order[0] != "teardown" || order[1] != "purge" {
		t.Errorf("call order = %v, want [teardown purge]", order)
	}
	if purgedDir == "" {
		t.Error("purge was not given the stack dir")
	}
}

// TestStopAndCleanStackTeardownErrorStops ensures a teardown failure short-
// circuits before the secret is purged.
func TestStopAndCleanStackTeardownErrorStops(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	origTeardown, origPurge := teardownStack, purgeObservability
	t.Cleanup(func() { teardownStack, purgeObservability = origTeardown, origPurge })

	teardownStack = func() error { return io.ErrClosedPipe }
	purged := false
	purgeObservability = func(string) error { purged = true; return nil }

	if err := stopAndCleanStack(io.Discard); err == nil {
		t.Fatal("expected teardown error to propagate")
	}
	if purged {
		t.Error("purge ran despite teardown failure")
	}
}

// uninstallHost is a machine that trusted a team root, with a docker command
// that fails, or none when dockerScript is "". It returns the host calls an
// uninstall makes and the state home.
func uninstallHost(t *testing.T, dockerScript string) (host *recordRunner, home string) {
	t.Helper()
	cfg, fp := configureTeamRoot(t)
	cfg.TeamRootTrusted = fp
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	bin := t.TempDir()
	if dockerScript != "" {
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\n"+dockerScript+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	host = &recordRunner{}
	orig := defaultRunner
	defaultRunner = host
	t.Cleanup(func() { defaultRunner = orig })
	home, err := config.HomePath()
	if err != nil {
		t.Fatal(err)
	}
	return host, home
}

// A Resolving peer has no stack: uninstall skips it and still reverses the rest.
func TestUninstallWithoutAStack(t *testing.T) {
	host, home := uninstallHost(t, "")
	cmd := newUninstallCmd()
	cmd.SetOut(io.Discard)
	if err := runUninstall(cmd); err != nil {
		t.Fatal(err)
	}
	for _, anchor := range []string{"proximo-team-root.crt", "proximo-local-ca.crt"} {
		if !slices.Contains(host.calls, "remove /usr/local/share/ca-certificates/"+anchor) {
			t.Errorf("calls = %v, want %s removed", host.calls, anchor)
		}
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("the state home is still there (stat err = %v)", err)
	}
}

func materializeStack(t *testing.T) {
	t.Helper()
	stack, err := docker.StackDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stack, "docker-compose.yml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A materialized stack that cannot be stopped may still be running on the state
// home: with the daemon down, uninstall changes nothing.
func TestUninstallStopsWhenAStackCannotBeStopped(t *testing.T) {
	host, home := uninstallHost(t, "exit 1")
	materializeStack(t)
	cmd := newUninstallCmd()
	cmd.SetOut(io.Discard)
	if err := runUninstall(cmd); err == nil {
		t.Error("want the failure to stop the stack")
	}
	if len(host.calls) != 0 {
		t.Errorf("calls = %v, want none", host.calls)
	}
	if _, err := os.Stat(home); err != nil {
		t.Errorf("the state home is gone: %v", err)
	}
}

// Docker removed after the stack ran: uninstall says what it could not stop, and
// still reverses the host.
func TestUninstallWithDockerRemoved(t *testing.T) {
	host, home := uninstallHost(t, "")
	materializeStack(t)
	var out bytes.Buffer
	cmd := newUninstallCmd()
	cmd.SetOut(&out)
	if err := runUninstall(cmd); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "the stack was not stopped") {
		t.Errorf("output = %q, want a warning about the stack", out.String())
	}
	if !slices.Contains(host.calls, "remove /usr/local/share/ca-certificates/proximo-team-root.crt") {
		t.Errorf("calls = %v, want the team root removed", host.calls)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("the state home is still there (stat err = %v)", err)
	}
}
