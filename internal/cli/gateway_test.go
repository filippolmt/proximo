package cli

import (
	"errors"
	"fmt"
	"maps"
	"testing"

	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/docker"
)

func TestWantedGatewayNames(t *testing.T) {
	const tail = "-01.web.example.com"
	installed := map[string]string{
		"stopped-01.web.example.com": tail,
		// From when this machine was studio-01: they end like today's names, and
		// may be a colleague's tomorrow.
		"api-studio-01.web.example.com": "-studio-01.web.example.com",
	}
	want := map[string]string{"api-01.web.example.com": tail, "stopped-01.web.example.com": tail}
	if got := wantedGatewayNames(installed, []string{"api-01.web.example.com"}, tail); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := wantedGatewayNames(installed, nil, ""); len(got) != 0 {
		t.Errorf("without a gateway %v stay", got)
	}
}

// A Remedy that only repeats what failed is a loop.
func TestGatewayRemedy(t *testing.T) {
	if got := gatewayRemedy(fmt.Errorf("%w (detected: x)", dns.ErrNoSystemdResolved)); got != "systemctl status systemd-resolved" {
		t.Errorf("without systemd-resolved: %q", got)
	}
	if got := gatewayRemedy(errors.New("sudo: a password is required")); got != "sudo -v && proximo up" {
		t.Errorf("without a password: %q", got)
	}
}

func TestGatewayCell(t *testing.T) {
	on := docker.Sharing{Gateway: docker.GatewaySharing{Configured: true}}
	served := docker.Route{Share: true, Gateway: "api-studio-01.web.example.com"}
	for name, tc := range map[string]struct {
		r    docker.Route
		s    docker.Sharing
		want string
	}{
		"served":     {served, on, "https://api-studio-01.web.example.com"},
		"not shared": {docker.Route{}, on, ""},
		"no address": {served, docker.Sharing{Gateway: docker.GatewaySharing{Configured: true, Missing: []string{"address"}}},
			warnPrefix + "proximo.share is set; the gateway cannot reach it (address is not configured)"},
		"name taken": {docker.Route{Share: true, GatewayNote: "x-studio-01.web.example.com already belongs to one"}, on,
			warnPrefix + "x-studio-01.web.example.com already belongs to one"},
		"TCP route": {docker.Route{ShareTCP: true}, on, warnPrefix + "proximo.share ignored on a TCP route"},
	} {
		if got := gatewayCell(tc.r, tc.s); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
