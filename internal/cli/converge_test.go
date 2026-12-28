package cli

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/observability"
)

// stubHost is a machine whose stack runs prev and where every command
// succeeds: a daemon that lists the stack, and a PATH holding only programs
// that do nothing, so no command here can reach the real host.
func stubHost(t *testing.T, prev string) {
	t.Helper()
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PROXIMO_SRC", "")
	t.Setenv("PATH", bin)
	for name, script := range map[string]string{
		"docker": "", "certutil": "",
		"systemctl": "echo active", // systemd-resolved, on Linux
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runner := defaultRunner
	defaultRunner = &recordRunner{}
	t.Cleanup(func() { defaultRunner = runner })

	stack := fmt.Sprintf(`[{"Id":"traefik","Names":["/proximo-traefik-1"],"Labels":{"%s":"traefik"},"Ports":[
		{"IP":"127.0.0.1","PublicPort":80,"Type":"tcp"},
		{"IP":"127.0.0.1","PublicPort":443,"Type":"tcp"},
		{"IP":"127.0.0.1","PublicPort":%d,"Type":"udp"}]}]`, docker.RoleLabel, config.DNSPort)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.52")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = io.WriteString(w, stack)
		case strings.HasSuffix(r.URL.Path, "/networks"):
			_, _ = io.WriteString(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())

	dir, err := docker.StackDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("PROXIMO_IMAGE="+prev+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Every command that converges announces a change of stack image on its
// standard output, before the line that says the converge starts or ended.
func TestEveryConvergeReportsTheImageOnStdout(t *testing.T) {
	const prev = "ghcr.io/filippolmt/proximo:sha-abc1234"
	for _, tc := range []struct {
		name  string
		cmd   func() *cobra.Command
		args  []string
		after string // what stdout says next
	}{
		{"install", newInstallCmd, nil, "\nInstalled."},
		{"up", newUpCmd, nil, "Proximo stack started."},
		{"update", newUpdateCmd, nil, "Converging stack "},
		{"config tld", newConfigCmd, []string{"tld", "localtest"}, "Done."},
		{"config subnet", newConfigCmd, []string{"subnet", "10.42.0.0/24"}, "Saved subnet:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubHost(t, prev)
			stdout, stderr, err := runSplit(t, tc.cmd(), tc.args...)
			if err != nil {
				t.Fatalf("%v\n%s%s", err, stdout, stderr)
			}
			want := "Stack image: " + docker.CanonicalImage() + " (was " + prev + ").\n" + tc.after
			if !strings.Contains(stdout, want) {
				t.Errorf("stdout = %q, want %q in it; stderr = %q", stdout, want, stderr)
			}
		})
	}

	// The hub's secret is prepared after the report, so a host that cannot
	// store it has still been told which image was asked for.
	t.Run("up --observability", func(t *testing.T) {
		stubHost(t, prev)
		secret, err := observability.SecretPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(secret, 0o700); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, err := runSplit(t, newUpCmd(), "--observability")
		if err == nil {
			t.Fatal("up --observability succeeded without a secret")
		}
		if want := "Stack image: " + docker.CanonicalImage() + " (was " + prev + ").\n"; stdout != want {
			t.Errorf("stdout = %q, want %q; stderr = %q", stdout, want, stderr)
		}
	})
}

// runSplit runs cmd and returns its two output streams apart.
func runSplit(t *testing.T, cmd *cobra.Command, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SilenceUsage = true
	cmd.SetArgs(append([]string{}, args...))
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errOut.String(), err
}
