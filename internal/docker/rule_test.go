package docker

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"testing"
)

// TestRuleHostsMatchesTraefik: proximo reads a host from exactly the rules a
// running Traefik accepted. The file is that Traefik's API output: every rule came
// from its file provider, and every accepted one names a host. It is named after
// the version the stack pins, so an upgrade fails here until the rules are run
// again on the new one.
func TestRuleHostsMatchesTraefik(t *testing.T) {
	var cases []struct{ Kind, Rule, RuleSyntax, Status, Error string }
	pin := regexp.MustCompile(`image: traefik:(v[\d.]+)`).FindSubmatch(mustRead(t, "assets/docker-compose.yml"))
	if pin == nil {
		t.Fatal("no Traefik version in assets/docker-compose.yml")
	}
	if err := json.Unmarshal(mustRead(t, fmt.Sprintf("testdata/traefik-%s-rules.json", pin[1])), &cases); err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		hosts, err := ruleHosts(tc.Kind+".routers", tc.Rule, tc.RuleSyntax)
		if accepted := tc.Status == "enabled"; accepted != (err == nil) || accepted != (len(hosts) > 0) {
			t.Errorf("%s %q (%s): hosts %q, error %v; Traefik: %s %s", tc.Kind, tc.Rule, tc.RuleSyntax, hosts, err, tc.Status, tc.Error)
		}
	}
}

func TestRuleHostsListsEveryHostNamed(t *testing.T) {
	for _, tc := range []struct {
		kind, rule, syntax string
		want               []string
	}{
		{"http.routers", "Host(`b.test`) || !(HOST(\"a.test\") && Path(`/x`))", "", []string{"b.test", "a.test"}},
		{"http.routers", "Host(`a.test`, `b.test`) && hostheader(`c.test`)", "v2", []string{"a.test", "b.test", "c.test"}},
		{"http.routers", "PathPrefix(`/`)", "", nil},
		{"tcp.routers", "HostSNI(`a.test`, `*`)", "v2", []string{"a.test", "*"}},
	} {
		if got, err := ruleHosts(tc.kind, tc.rule, tc.syntax); err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q, %v, want %q", tc.rule, got, err, tc.want)
		}
	}
}
