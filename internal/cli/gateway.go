package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/platform"
)

// converge is docker.Converge plus the one thing it cannot do from the stack:
// have the host resolve this machine's gateway names. Every command that
// converges goes through it, but for `up --observability`, which syncs them itself.
func converge(ctx context.Context, out io.Writer, cfg config.Config, opts docker.ConvergeOpts) error {
	if err := convergeStack(out, cfg.TLD, opts); err != nil {
		return err
	}
	syncGatewayNames(ctx, cfg)
	return nil
}

// syncGatewayNames points the gateway names of this machine's shared routes at
// proximo in the host resolver: a gateway refuses to carry a machine's request
// back to itself (docs/adr/0015). It asks for a password only when the set
// changes, and a failure never fails the command that serves the TLD.
func syncGatewayNames(ctx context.Context, cfg config.Config) {
	if err := updateGatewayNames(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "%sthis machine may not open its own gateway names: %v\n    Remedy: %s\n", warnPrefix, err, gatewayRemedy(err))
	}
}

// gatewayRemedy is never the bare command that just failed: it settles, or
// shows, what stopped it.
func gatewayRemedy(err error) string {
	if errors.Is(err, dns.ErrNoSystemdResolved) {
		return "systemctl status systemd-resolved"
	}
	return "sudo -v && proximo up"
}

func updateGatewayNames(ctx context.Context, cfg config.Config) error {
	installed, err := dns.GatewayNames()
	if err != nil {
		return err
	}
	names := docker.ReadSharing(cfg).Served()
	var (
		tail   string
		served []string
	)
	if names.GatewaySuffix != "" {
		tail = config.GatewayTail(names.Machine, names.GatewaySuffix)
		routes, err := gatewayRoutes(ctx, cfg.TLD, names)
		if err != nil {
			return err
		}
		served = docker.GatewayNames(routes)
	}
	want := wantedGatewayNames(installed, served, tail)
	if slices.Equal(want, installed) {
		return nil
	}
	platform.SudoPrime("resolve this machine's gateway names locally")
	return dns.SyncGateway(defaultRunner, want)
}

// gatewayRoutes is swapped in tests.
var gatewayRoutes = docker.Routes

// wantedGatewayNames is served plus every installed name that is still this
// machine's, tail being how those end and "" without a gateway: a stopped
// container keeps its name, so a restart never asks for the password again.
func wantedGatewayNames(installed, served []string, tail string) []string {
	want := slices.Clone(served)
	for _, n := range installed {
		if tail != "" && strings.HasSuffix(n, tail) && !slices.Contains(want, n) {
			want = append(want, n)
		}
	}
	slices.Sort(want)
	return want
}
