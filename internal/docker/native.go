package docker

import (
	"fmt"
	"go/scanner"
	"go/token"
	"maps"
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
		// Every rule is blocked, but one Traefik rejects holds no host.
		var hosts []string
		for _, r := range rules {
			named, _ := ruleHosts("http.routers", r.rule, r.syntax)
			hosts = append(hosts, named...)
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

// nativeLabels is a container's traefik.* labels, read the way the Docker
// provider of Traefik v3.8 reads them: keys in any case, sorted, the last
// spelling of a key winning.
type nativeLabels struct {
	enabled bool // traefik.enable
	// badRoot: a label root in another case, for which Traefik skips the whole
	// container. Reading one is still right for a rule to block.
	badRoot  bool
	declared map[string]map[string]*nativeRouter // "http.services" -> name; the value is filled in for routers only
}

// nativeRouter is one router as its labels state it.
type nativeRouter struct{ rule, syntax, priority string }

func readNative(labels map[string]string) nativeLabels {
	n := nativeLabels{declared: map[string]map[string]*nativeRouter{}}
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		v, lower := labels[k], strings.ToLower(k)
		parts := strings.Split(lower, ".")
		if parts[0] != "traefik" {
			continue
		}
		if !strings.HasPrefix(k, "traefik") && slices.ContainsFunc(decodedLabels, func(p string) bool { return strings.HasPrefix(lower, p) }) {
			n.badRoot = true
		}
		if lower == enableLabel {
			n.enabled, _ = strconv.ParseBool(v)
		}
		if len(parts) < 4 {
			continue
		}
		kind, name := parts[1]+"."+parts[2], parts[3]
		if n.declared[kind] == nil {
			n.declared[kind] = map[string]*nativeRouter{}
		}
		r := n.declared[kind][name]
		if r == nil {
			r = &nativeRouter{}
			n.declared[kind][name] = r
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
	return n
}

// decodedLabels are the prefixes of the labels Traefik decodes: on any other, a
// root in another case is ignored rather than an error.
var decodedLabels = []string{"traefik.enable", "traefik.docker.", "traefik.http", "traefik.tcp", "traefik.udp", "traefik.tls.stores.default"}

// isNativeRoute reports whether Traefik's Docker provider takes the container's
// traefik.* labels.
func isNativeRoute(labels map[string]string) bool {
	n := readNative(labels)
	return n.enabled && !n.badRoot
}

// routerHosts returns the hosts named by the rules of one kind of router that
// Traefik accepts, sorted. The host of a rule Traefik derives is left out: it is
// the container's name, not one anybody asked for.
func (n nativeLabels) routerHosts(kind string) []string {
	var hosts []string
	for _, r := range n.declared[kind] {
		named, _ := ruleHosts(kind, r.rule, r.syntax)
		hosts = append(hosts, named...)
	}
	// Two routers may name one host, and a map has no order.
	slices.Sort(hosts)
	return slices.Compact(hosts)
}

// rejectedRules says, one note per host, which native rules Traefik rejects and
// why. A note with no host is for a rule whose hosts cannot be read.
func rejectedRules(labels map[string]string) []rejectedRule {
	var out []rejectedRule
	n := readNative(labels)
	for _, k := range []struct {
		kind    string
		hostsOf func(rule, syntax string) []string
	}{{"http.routers", hostsOfRule}, {"tcp.routers", sniOfRule}} {
		for _, name := range slices.Sorted(maps.Keys(n.declared[k.kind])) {
			r := n.declared[k.kind][name]
			if r.rule == "" {
				continue
			}
			_, err := ruleHosts(k.kind, r.rule, r.syntax)
			if err == nil {
				continue
			}
			label := "traefik." + k.kind + "." + name + ".rule"
			reject := func(host, what string) {
				note := what + " — Traefik rejects the rule: " + err.Error()
				// It may quote the label, line breaks included.
				out = append(out, rejectedRule{host, strings.Map(func(r rune) rune {
					if unicode.IsPrint(r) {
						return r
					}
					return ' '
				}, note)})
			}
			hosts := k.hostsOf(r.rule, r.syntax)
			slices.Sort(hosts)
			for _, h := range slices.Compact(hosts) {
				reject(h, h+" is not served by "+label)
			}
			if len(hosts) == 0 {
				reject("", label+" serves nothing")
			}
		}
	}
	return out
}

// rejectedRule is one host of a rule Traefik rejects, and what to tell the
// developer about it.
type rejectedRule struct{ host, note string }

// hostsOfRule returns the hosts a native HTTP rule names, negated ones included,
// whether or not Traefik accepts the rule: it reads the pieces mayMatch cuts and
// what a rejected rule meant to serve. ruleHosts is for what is served.
func hostsOfRule(rule, syntax string) []string {
	if syntax == "v2" {
		return matcherHosts(rule, syntax, "Host", "HostHeader")
	}
	return matcherHosts(rule, syntax, "Host")
}

// sniOfRule is hostsOfRule for a native TCP rule.
func sniOfRule(rule, syntax string) []string { return matcherHosts(rule, syntax, "HostSNI") }

// matcherHosts returns the arguments of the given matchers in a rule. A rule is
// a Go expression to Traefik, so Go's scanner reads its strings and spacing; no
// parser, because a piece of a rule or a rejected one may not parse. A matcher
// takes several hosts in the v2 syntax alone.
func matcherHosts(rule, syntax string, matchers ...string) []string {
	type tok struct {
		kind token.Token
		text string
	}
	var toks []tok
	var s scanner.Scanner
	s.Init(token.NewFileSet().AddFile("", -1, len(rule)), []byte(rule), nil, 0)
	for {
		_, kind, text := s.Scan()
		toks = append(toks, tok{kind, text})
		if kind == token.EOF {
			break
		}
	}
	var hosts []string
	for i, t := range toks {
		if t.kind != token.IDENT || toks[i+1].kind != token.LPAREN || !slices.ContainsFunc(matchers, func(m string) bool { return spells(t.text, m) }) {
			continue
		}
		var args []string
		j := i + 2
		for ; toks[j].kind == token.STRING; j++ {
			arg, _ := strconv.Unquote(toks[j].text)
			args = append(args, arg)
			if toks[j+1].kind == token.COMMA {
				j++
			}
		}
		if toks[j].kind == token.RPAREN && (len(args) == 1 || syntax == "v2") {
			hosts = append(hosts, slices.DeleteFunc(args, func(h string) bool { return h == "" })...)
		}
	}
	return hosts
}

// traefikRules returns the HTTP rules Traefik's Docker provider may serve for a
// container: the default rule for a router that states none, and a router of its
// own making for a container that declares no router. It blocks rather than
// routes, so it lists a rule Traefik would reject, or skip for a badRoot.
func traefikRules(c container.Summary) []denyRule {
	n := readNative(c.Labels)
	// The same one-off constraint as traefik.yml, exact case included.
	if !n.enabled || c.Labels[composeOneOffLabel] == "True" {
		return nil
	}
	routers := n.declared["http.routers"]
	if len(routers) == 0 {
		has := func(kinds ...string) bool {
			return slices.ContainsFunc(kinds, func(k string) bool { return len(n.declared[k]) > 0 })
		}
		tcpOnly := has("tcp.routers", "tcp.services", "udp.routers", "udp.services") && !has("http.middlewares", "http.services")
		if tcpOnly || len(n.declared["http.services"]) > 1 {
			return nil
		}
		routers = map[string]*nativeRouter{"": {}}
	}

	var rules []denyRule
	for _, n := range slices.Sorted(maps.Keys(routers)) {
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
	// A rule Traefik rejects has rows of its own, saying why.
	if slices.ContainsFunc(rc.denied, func(r denyRule) bool {
		hosts, err := ruleHosts("http.routers", r.rule, r.syntax)
		return err == nil && len(hosts) == 0
	}) {
		rows = append(rows, row("", "a traefik.* rule"))
	}
	return rows
}
