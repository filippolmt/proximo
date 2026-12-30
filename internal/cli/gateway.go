package cli

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/platform"
)

// syncGatewayNames points the gateway names of this machine's shared routes at
// proximo in the host resolver: a gateway refuses to carry a machine's request
// back to itself (docs/adr/0015). It asks for a password only when the set
// changes, and a failure never fails the command that serves the TLD.
func syncGatewayNames(ctx context.Context, cfg config.Config) {
	if err := updateGatewayNames(ctx, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "%sthis machine may not open its own gateway names: %v\n    Remedy: proximo up\n", warnPrefix, err)
	}
}

func updateGatewayNames(ctx context.Context, cfg config.Config) error {
	installed, err := dns.GatewayNames()
	if err != nil {
		return err
	}
	names := docker.ReadSharing(cfg).Served()
	if names.Gateway == "" && len(installed) == 0 {
		return nil
	}
	var served []string
	if names.Gateway != "" {
		routes, err := gatewayRoutes(ctx, cfg.TLD, names)
		if err != nil {
			return err
		}
		served = docker.GatewayNames(routes)
	}
	want := wantedGatewayNames(installed, served, names)
	if slices.Equal(want, installed) {
		return nil
	}
	platform.SudoPrime("resolve this machine's gateway names locally")
	return dns.SyncGateway(defaultRunner, want)
}

// gatewayRoutes is swapped in tests.
var gatewayRoutes = docker.Routes

// wantedGatewayNames is served plus every installed name that is still this
// machine's: a container that is stopped or starting keeps its name, so a
// restart never asks for the password again.
func wantedGatewayNames(installed, served []string, names docker.PeerNames) []string {
	want := slices.Clone(served)
	for _, n := range installed {
		if names.Gateway != "" && strings.HasSuffix(n, config.GatewayTail(names.Machine, names.Gateway)) && !slices.Contains(want, n) {
			want = append(want, n)
		}
	}
	slices.Sort(want)
	return want
}
