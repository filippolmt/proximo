package docker

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/moby/moby/api/types/container"
)

// Traefik's Docker provider serves a container's traefik.* rules without the
// watcher, and nothing in it can apply proximo.auth to them. A constraint
// cannot exclude such a container either: Traefik reads an absent label as "",
// the same as a blank one. So the watcher outranks each rule with a router that
// refuses every client.

// denyRule is one native HTTP router to outrank: its rule verbatim, the syntax
// it is written in, and the priority its deny router needs.
type denyRule struct {
	rule, syntax string
	priority     int
}

// maxTraefikPriority is the highest priority Traefik accepts from a user.
const maxTraefikPriority = math.MaxInt - 1000

// deniedNatives lists the containers that carry proximo.auth, usable or not,
// and a traefik.* rule Traefik serves. Each is a native route of its own, apart
// from the container's proximo route: it claims its hosts, gets a certificate
// so the refusal is readable over HTTPS, and is written as deny routers. It
// ignores health, proximo.enable and the port: the watcher's view of them can
// lag behind the moment Traefik starts serving the rule.
// shortcut: a deny router matches requests, not containers, so another
// container's native rule for the same requests, at the same priority or lower,
// is refused too while its row still reads as served. Telling needs Traefik's
// own rule matching.
func deniedNatives(cs []container.Summary) []routedContainer {
	var out []routedContainer
	for _, c := range cs {
		if _, asked := c.Labels[proximoAuthLabel]; !asked {
			continue
		}
		rules := traefikRules(c)
		if len(rules) == 0 {
			continue
		}
		var hosts []string
		for _, r := range rules {
			hosts = append(hosts, hostsOfRule(r.rule)...)
		}
		slices.Sort(hosts)
		hosts = slices.Compact(hosts)
		out = append(out, routedContainer{
			name: primaryName(c), id: c.ID, safe: "deny-" + short(c.ID),
			hosts: hosts, natives: hosts, denied: rules,
		})
	}
	return out
}

// traefikRules returns the HTTP rules Traefik's Docker provider serves for a
// container, read the way Traefik v3.8 reads them: label keys in any case, sorted,
// the last spelling winning; the default rule for a router that states none; and
// a router of its own making for a container that declares no router.
func traefikRules(c container.Summary) []denyRule {
	keys := make([]string, 0, len(c.Labels))
	for k := range c.Labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	type router struct{ rule, syntax, priority string }
	var enable string
	routers := map[string]*router{}
	declared := map[string]map[string]bool{} // "http.services" -> names
	for _, k := range keys {
		v, parts := c.Labels[k], strings.Split(strings.ToLower(k), ".")
		if strings.EqualFold(k, enableLabel) {
			enable = v
		}
		if parts[0] != "traefik" || len(parts) < 4 {
			continue
		}
		kind, name := parts[1]+"."+parts[2], parts[3]
		if declared[kind] == nil {
			declared[kind] = map[string]bool{}
		}
		declared[kind][name] = true
		if kind != "http.routers" {
			continue
		}
		r := routers[name]
		if r == nil {
			r = &router{}
			routers[name] = r
		}
		switch strings.Join(parts[4:], ".") {
		case "rule":
			r.rule = v
		case "rulesyntax":
			r.syntax = v
		case "priority":
			r.priority = v
		}
	}
	// The same one-off constraint as traefik.yml, exact case included.
	if on, _ := strconv.ParseBool(enable); !on || c.Labels[composeOneOffLabel] == "True" {
		return nil
	}
	if len(routers) == 0 {
		has := func(kinds ...string) bool {
			return slices.ContainsFunc(kinds, func(k string) bool { return len(declared[k]) > 0 })
		}
		tcpOnly := has("tcp.routers", "tcp.services", "udp.routers", "udp.services") && !has("http.middlewares", "http.services")
		if tcpOnly || len(declared["http.services"]) > 1 {
			return nil
		}
		routers[""] = &router{}
	}

	names := make([]string, 0, len(routers))
	for n := range routers {
		names = append(names, n)
	}
	slices.Sort(names)
	var rules []denyRule
	for _, n := range names {
		r := routers[n]
		if r.rule == "" {
			r.rule = "Host(`" + traefikDefaultHost(c) + "`)"
		}
		// One above the router it outranks, not the maximum: a rule with no
		// host, such as PathPrefix(`/`), matches every other container's
		// requests too, and must beat only what the native router would have.
		// Traefik's own default is the rule's length, less for some wildcards.
		// shortcut: a native router already at the maximum ties with its deny
		// router; Traefik accepts nothing higher from a user.
		p, _ := strconv.Atoi(r.priority)
		if p == 0 {
			p = len(r.rule)
		}
		rules = append(rules, denyRule{rule: r.rule, syntax: r.syntax, priority: min(p, maxTraefikPriority-1) + 1})
	}
	return rules
}

// traefikDefaultHost is the host of Traefik's default rule,
// Host(`{{ normalize .Name }}`): the Compose service and project, else the
// container's own name, with every run of other characters turned into "-".
func traefikDefaultHost(c container.Summary) string {
	name := primaryName(c)
	for _, n := range c.Names {
		// A name with a second slash is a link's alias.
		if n = strings.TrimPrefix(n, "/"); !strings.Contains(n, "/") {
			name = n
			break
		}
	}
	if p, s := c.Labels[composeProjectLabel], c.Labels[ComposeServiceLabel]; p != "" && s != "" {
		name = s + "_" + p
	}
	return strings.Join(strings.FieldsFunc(name, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}), "-")
}

// renderDeny renders the routers that refuse every client on rc's native rules,
// on both entrypoints. The refusal is an allow list no client can be in.
func renderDeny(rc routedContainer) []byte {
	id := "proximo-" + rc.safe
	var b strings.Builder
	b.WriteString("http:\n  routers:\n")
	for i, r := range rc.denied {
		for _, entryPoint := range []string{"web", "websecure"} {
			fmt.Fprintf(&b, "    %s-%d-%s:\n", id, i, entryPoint)
			fmt.Fprintf(&b, "      entryPoints:\n        - %s\n", entryPoint)
			fmt.Fprintf(&b, "      rule: %q\n", r.rule)
			if r.syntax != "" {
				fmt.Fprintf(&b, "      ruleSyntax: %q\n", r.syntax)
			}
			fmt.Fprintf(&b, "      priority: %d\n", r.priority)
			b.WriteString("      service: noop@internal\n")
			fmt.Fprintf(&b, "      middlewares:\n        - %s\n", id)
			if entryPoint == "websecure" {
				b.WriteString("      tls: {}\n")
			}
		}
	}
	fmt.Fprintf(&b, "  middlewares:\n    %s:\n      ipAllowList:\n        sourceRange:\n          - 255.255.255.255/32\n", id)
	return []byte(b.String())
}

// deniedRows renders a denied native route: one row per host, and one more when
// a rule names no host.
func deniedRows(rc routedContainer) []Route {
	row := func(host, what string) Route {
		return Route{Container: rc.name, Host: host, Note: fmt.Sprintf("%s is blocked — %s does not apply to it; route it with %s, or remove %s to serve it without authentication",
			what, proximoAuthLabel, proximoHostsLabel, proximoAuthLabel)}
	}
	var rows []Route
	for _, h := range rc.hosts {
		rows = append(rows, row(h, "the traefik.* rule for "+h))
	}
	if slices.ContainsFunc(rc.denied, func(r denyRule) bool { return len(hostsOfRule(r.rule)) == 0 }) {
		rows = append(rows, row("", "a traefik.* rule"))
	}
	return rows
}
