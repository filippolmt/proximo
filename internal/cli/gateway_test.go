package cli

import (
	"slices"
	"testing"

	"github.com/filippolmt/proximo/internal/docker"
)

func TestWantedGatewayNames(t *testing.T) {
	names := docker.PeerNames{Machine: "studio-01", Gateway: "web.example.com"}
	installed := []string{"api-old.web.example.com", "stopped-studio-01.web.example.com"}
	want := []string{"api-studio-01.web.example.com", "stopped-studio-01.web.example.com"}
	if got := wantedGatewayNames(installed, []string{"api-studio-01.web.example.com"}, names); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := wantedGatewayNames(installed, nil, docker.PeerNames{}); len(got) != 0 {
		t.Errorf("without a gateway %v stay", got)
	}
}

func TestGatewayCell(t *testing.T) {
	on := docker.Sharing{Gateway: true}
	served := docker.Route{Share: true, Gateway: "api-studio-01.web.example.com"}
	for name, tc := range map[string]struct {
		r    docker.Route
		s    docker.Sharing
		want string
	}{
		"served":     {served, on, "https://api-studio-01.web.example.com"},
		"not shared": {docker.Route{}, on, ""},
		"no address": {served, docker.Sharing{Gateway: true, GatewayMissing: []string{"address"}},
			warnPrefix + "proximo.share is set; the gateway cannot reach it (address is not configured)"},
		"TCP route": {docker.Route{ShareTCP: true}, on, warnPrefix + "proximo.share ignored on a TCP route"},
	} {
		if got := gatewayCell(tc.r, tc.s); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
