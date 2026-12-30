package docker

import (
	"crypto/x509"
	"slices"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
)

// The one table of sharing states: configuration in, state out.
func TestSharingOf(t *testing.T) {
	constrained := func(domains ...string) *x509.Certificate {
		return &x509.Certificate{PermittedDNSDomains: domains}
	}
	matching := constrained(".studio-01.mesh.internal")
	cases := map[string]struct {
		edit         func(*config.Config)
		intermediate *x509.Certificate
		state        SharingState
		missing      []string
		services     bool
	}{
		"everything set": {nil, matching, SharingResolvable, nil, true},
		"nothing set": {func(c *config.Config) { *c = config.Default() }, nil,
			SharingNotConfigured, []string{"machine", "peer-suffix", "address", "team-root", "intermediate"}, false},
		// A new label or suffix leaves the installed intermediate behind.
		"no machine": {func(c *config.Config) { c.Machine = "" }, matching,
			SharingNotConfigured, []string{"machine", "intermediate"}, false},
		"no Peer suffix": {func(c *config.Config) { c.PeerSuffix = "" }, matching,
			SharingNotConfigured, []string{"peer-suffix", "intermediate"}, false},
		"no Team root":    {func(c *config.Config) { c.TeamRoot = "" }, matching, SharingNamesKnown, []string{"team-root"}, true},
		"no Intermediate": {nil, nil, SharingNamesKnown, []string{"intermediate"}, true},
		"an Intermediate for another machine": {nil, constrained(".studio-02.mesh.internal"),
			SharingNamesKnown, []string{"intermediate"}, true},
		"an Intermediate without a single subtree": {nil, constrained(".studio-01.mesh.internal", ".other.internal"),
			SharingNamesKnown, []string{"intermediate"}, true},
		"no address":        {func(c *config.Config) { c.Address = "" }, matching, SharingServed, []string{"address"}, false},
		"an IPv6 address":   {func(c *config.Config) { c.Address = "fd00::1" }, matching, SharingServed, []string{"address"}, false},
		"not an IP address": {func(c *config.Config) { c.Address = "studio" }, matching, SharingServed, []string{"address"}, false},
		"names alone": {func(c *config.Config) { c.Address, c.TeamRoot = "", "" }, nil,
			SharingNamesKnown, []string{"address", "team-root", "intermediate"}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Machine, cfg.PeerSuffix = "studio-01", "mesh.internal"
			cfg.Address, cfg.TeamRoot = "100.89.88.2", "/team-root.crt"
			if tc.edit != nil {
				tc.edit(&cfg)
			}
			got := SharingOf(cfg, tc.intermediate)
			if got.State != tc.state || !slices.Equal(got.Missing, tc.missing) || (len(got.PeerServices()) == 2) != tc.services {
				t.Errorf("SharingOf = %+v, peer services %v; want state %d, missing %v, peer services %v",
					got, (len(got.PeerServices()) == 2), tc.state, tc.missing, tc.services)
			}
			want := ShareNames{}
			if tc.state >= SharingNamesKnown {
				want = testPeer
			}
			if got.Names != want {
				t.Errorf("Names = %+v, want %+v", got.Names, want)
			}
		})
	}
}
