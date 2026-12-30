package docker

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/moby/moby/api/types/container"
)

// routePlan is every routing decision about one container list: what the Watcher
// applies and what `proximo status` prints. Building one inspects each container
// at most once and has no other effect: it does not log, write files or change
// networks.
type routePlan struct {
	// routes is everything to publish, each under its final safe name and with
	// the peer names it answers on: the containers' own routes, the dashboard
	// (internal), the deny routers of blocked native rules (denied) and, for
	// their certificate alone, the hosts Traefik serves from a proximo
	// container's native rule. Basic-auth passwords are as the labels carry
	// them, plaintext included: hash them before rendering, and withhold a route
	// left with none.
	routes []routedContainer
	// rows is what status lists, in order.
	rows []Route
	// traefikNets and inspectorNets are the network IDs each must be joined to.
	traefikNets, inspectorNets map[string]bool
	// warnings is what the plan has to tell the developer, in order.
	warnings []planWarning

	// What the fields above are settled from, kept so that withhold needs no
	// second look at Docker.
	containers []container.Summary
	candidates []candidate
	tld        string
	names      ShareNames
}

// planWarning is one line for the Watcher's log. once marks a standing condition,
// worth a line when it appears; the others are repeated on every pass.
type planWarning struct {
	text string
	once bool
}

// candidate is one routed container as classify read it. gated is why its
// health withholds it, and withheld why it is not routed for any other reason
// that flags its hosts: an unresolved port, or authentication it cannot be given.
type candidate struct {
	rc              routedContainer
	ok              bool
	info            classifyInfo
	gated, withheld string
}

// planRoutes decides the routes of the running containers cs. names is the zero
// value on a machine that shares nothing.
func planRoutes(ctx context.Context, inspect inspector, cs []container.Summary, tld string, names ShareNames) routePlan {
	p := routePlan{containers: cs, tld: tld, names: names, traefikNets: map[string]bool{}, inspectorNets: map[string]bool{}}
	for _, c := range cs {
		if !isRouted(c) {
			continue
		}
		cand := candidate{gated: healthGateNote(c)}
		cand.rc, cand.ok, cand.info = classify(ctx, inspect, c, tld)
		if cand.info.portFailed {
			cand.withheld = cand.info.port.hint()
		} else if !cand.ok {
			cand.withheld = cand.info.middleware.authUnusable
		}
		p.candidates = append(p.candidates, cand)
		if cand.gated != "" {
			continue
		}
		// Joined even for a route withheld below. The Inspector's networks follow
		// the label rather than the resolved route, so a replica set whose
		// Inspection is refused leaves it on networks it will not use: harmless.
		for _, id := range targetNetworks(c) {
			p.traefikNets[id] = true
			if isProximoInspect(c.Labels) {
				p.inspectorNets[id] = true
			}
		}
	}
	p.settle()
	return p
}

// withhold is the plan without the routes of the given container IDs, for a
// reason found only while applying it. Each value is the note its row carries.
// Their hosts are free for the next claimant, and their networks stay joined.
func (p routePlan) withhold(why map[string]string) routePlan {
	p.candidates = slices.Clone(p.candidates)
	for i := range p.candidates {
		if c := &p.candidates[i]; why[c.rc.id] != "" {
			c.ok, c.withheld = false, why[c.rc.id]
		}
	}
	p.settle()
	return p
}

// settle derives the routes, the rows and the warnings from the candidates.
func (p *routePlan) settle() {
	p.warnings = nil
	rows := dashboardRoutes(p.containers, p.tld)
	dashboard := dashboardRoute(p.tld)
	stackDown := len(rows) == 0
	if !stackDown {
		dashboard.name = rows[0].Container // the claimant a Collision names; none while the stack is down
	}
	var claims []routedContainer
	for _, c := range p.candidates {
		if c.gated == "" {
			p.warnClassify(c)
			if c.ok {
				claims = append(claims, c.rc)
				continue
			}
			claims = append(claims, c.rc.withheldClaims(p.tld))
		}
		rows = append(rows, c.withheldRows(p.tld, p.names)...)
	}
	for _, c := range p.candidates {
		for _, r := range c.info.rejectedRules {
			rows = append(rows, Route{Container: c.rc.name, Host: r.host, Note: r.note})
		}
	}
	claims = append(claims, deniedNatives(p.containers)...)

	res := resolveRoutes(append(claims, dashboard))
	// Safe names are assigned on the resolved set: replicas of one service share
	// a base, so naming them before the merge would suffix the survivor away from
	// the stable name it is entitled to.
	assignSafeNames(res.kept)
	for i := range res.kept {
		p.sharePeer(&res.kept[i])
	}
	p.shareGateway(res)
	rankPaths(res.kept)
	p.warnResolution(res)
	p.routes = append(res.kept, nativeCerts(res.proximoNatives)...)

	rows = append(rows, observedRoutes(p.containers)...)
	rows = append(rows, servedRoutes(res, p.tld, p.names)...)
	sortRows(rows)
	if stackDown {
		rows = markStackDown(rows)
	}
	p.rows = rows
}

// withheldRows is one row per host the container declared and does not get,
// saying why. A container that asked for no proximo route has none, and one
// whose proximo.path is invalid only on the dashboard's host, beside its
// Collision there.
func (c candidate) withheldRows(tld string, names ShareNames) []Route {
	hosts, note := c.rc.bareHosts(), c.withheld
	if !c.ok && note == "" {
		if c.info.invalidPath == "" || c.gated != "" {
			return nil
		}
		hosts, _ = partition(hosts, func(h string) bool { return IsDashboardHost(h, tld) })
		note = fmt.Sprintf("invalid %s=%q (must start with %q)", proximoPathLabel, c.info.invalidPath, "/")
	}
	var rows []Route
	for _, host := range hosts {
		r := Route{Container: c.rc.name, Host: host, Note: note}
		if c.gated != "" {
			r.Note, r.Path = c.gated, c.rc.path
			// Known before it is served, so that the host can resolve it by then.
			if c.rc.share {
				r.Gateway, _ = names.GatewayName(host, tld)
			}
		} else if slices.ContainsFunc(c.rc.natives, func(n string) bool { return hostKey(n) == hostKey(host) }) {
			r.Note += "; Traefik still serves it through this container's own traefik.* rule"
		}
		rows = append(rows, r)
	}
	return rows
}

// sharePeer gives a shared route its peer names, from the hosts it serves once
// resolved.
func (p *routePlan) sharePeer(rc *routedContainer) {
	if !rc.sharedHTTP() || !p.names.HasPeerNames() {
		return
	}
	var outside, tooLong []string
	rc.peer, outside, tooLong = rc.peerHosts(p.tld, p.names)
	for _, h := range outside {
		p.warn(false, "container %s: %s is outside .%s, so it has no peer name; its other hosts are still shared", rc.name, h, p.tld)
	}
	for _, h := range tooLong {
		p.warn(false, "container %s: the peer name of %s would exceed 253 octets or a 63-octet label; not served on it", rc.name, h)
	}
}

// shareGateway gives the shared routes their gateway names, and keeps each name
// on one app. Two hosts can derive the same one (a.b.test and a-b.test), and a
// container can claim it outright: a native rule wins, as it does for any host, then
// a declared host, then the first route in order. The routes that split one host by
// path split its name too.
func (p *routePlan) shareGateway(res routeResolution) {
	kept := res.kept
	if p.names.GatewaySuffix == "" {
		return
	}
	// hosts are the ones whose requests belong with the name.
	type owner struct {
		container string
		hosts     []string
	}
	owners := map[string]owner{}
	own := func(name, container string, hosts ...string) {
		o := owners[name]
		if o.container == "" {
			o.container = container
		}
		o.hosts = append(o.hosts, hosts...)
		owners[name] = o
	}
	for _, rc := range kept {
		for _, h := range rc.hosts {
			own(hostKey(h), rc.name, rc.hosts...)
		}
	}
	native := map[string]string{}
	for _, n := range res.proximoNatives {
		native[hostKey(n.host)] = n.name
	}
	for i := range kept {
		rc := &kept[i]
		if !rc.sharedHTTP() {
			continue
		}
		refuse := func(host, note string) {
			if rc.gatewayNotes == nil {
				rc.gatewayNotes = map[string]string{}
			}
			rc.gatewayNotes[host] = note
			p.warn(false, "container %s: %s; not served on it", rc.name, note)
		}
		// From the Bare hosts alone: the Namespace is already lost once the dots are
		// dashes, so a qualified name would promise a stability it does not have.
		for _, h := range rc.bareHosts() {
			if !strings.HasSuffix(h, "."+p.tld) {
				continue
			}
			n, ok := p.names.GatewayName(h, p.tld)
			if !ok {
				refuse(h, fmt.Sprintf("the gateway name of %s would exceed 253 octets or a 63-octet label, or start with xn--", h))
				continue
			}
			if by := native[n]; by != "" {
				refuse(h, fmt.Sprintf("the gateway name %s is matched by a traefik.* rule on %s", n, by))
				continue
			}
			o, taken := owners[n]
			if taken && o.container != rc.name && !slices.ContainsFunc(o.hosts, func(x string) bool { return hostKey(x) == hostKey(h) }) {
				refuse(h, fmt.Sprintf("the gateway name %s already belongs to %s", n, o.container))
				continue
			}
			own(n, rc.name, h)
			rc.gateway = union(rc.gateway, []string{n})
		}
	}
}

// rankPaths puts every path route above every route with no path. Those have the
// priority Traefik derives from the length of their rule, so a path outranks them
// only from above the longest one; among paths the longest prefix still wins.
func rankPaths(kept []routedContainer) {
	longest := 0
	for _, rc := range kept {
		if rc.proximo && !rc.internal && !rc.isTCP() && rc.path == "" {
			longest = max(longest, len(routerRule(rc)), len(hostRule(rc.gateway, "")), len(hostRule(rc.sharedHosts(), "")))
		}
	}
	for i := range kept {
		if rc := &kept[i]; rc.path != "" {
			rc.priority = longest + len(rc.path)
		}
	}
}

func (p *routePlan) warn(once bool, format string, args ...any) {
	p.warnings = append(p.warnings, planWarning{text: fmt.Sprintf(format, args...), once: once})
}

// warnResolution warns about what resolving the claims cost each container.
func (p *routePlan) warnResolution(res routeResolution) {
	for _, c := range res.collisions {
		p.warn(true, "container %s: %s (path %q)", c.name, c.note, c.path)
	}
	for _, rc := range res.kept {
		if rc.denied != nil {
			for _, r := range deniedRows(rc) {
				p.warn(true, "container %s: %s", rc.name, r.Note)
			}
		}
	}
	for _, m := range res.merges {
		p.warn(true, "container %s joins %s as a round-robin replica on host %q (identical host and backend); traffic is balanced across them", m.member, m.rep, m.host)
	}
	for _, name := range res.inspectDropped {
		p.warn(true, "container %s: %s ignored — the route balances across several replicas and Inspection forwards to a single backend; scale the service to one replica to inspect it", name, proximoInspectLabel)
	}
}

// warnClassify warns about what classify found wrong with a container's labels.
func (p *routePlan) warnClassify(c candidate) {
	rc, info := c.rc, c.info
	warn := func(format string, args ...any) {
		p.warn(false, "container %s: "+format, append([]any{rc.name}, args...)...)
	}
	for _, h := range info.invalidHosts {
		warn("ignoring invalid host %q in %s", h, proximoHostsLabel)
	}
	if info.invalidPath != "" {
		warn("invalid %s=%q (must start with %q); not routed", proximoPathLabel, info.invalidPath, "/")
	}
	if info.portFailed {
		p.warn(false, "%s", info.port.warning(rc.name))
	}
	for _, port := range info.invalidTCPPorts {
		warn("ignoring invalid TCP port %q in %s/%s", port, proximoTCPPortLabel, proximoTCPPortsLabel)
	}
	if info.tcpDowngraded {
		warn("no valid TCP port left; not TCP-routed, falling back to HTTP classification")
	}
	// The TLS mode only matters for a TCP route; warn about a bad value only when
	// the container is actually TCP-routed, so a stray label on an HTTP container
	// is not reported as if it changed anything.
	if info.invalidTCPTLS != "" && rc.isTCP() {
		warn("invalid %s=%q (want %s or %s); defaulting to %s", proximoTCPTLSLabel, info.invalidTCPTLS, tcpTLSTerminate, tcpTLSPassthrough, tcpTLSTerminate)
	}
	for _, lbl := range info.tcpIgnoredHTTP {
		warn("%s set on a TCP route but ignored — SNI routing has no HTTP layer; remove the label or drop %s if you need HTTP middlewares/path", lbl, proximoTCPPortLabel)
	}
	for _, why := range info.middleware.invalidAuth {
		warn("ignoring invalid credential in %s, %s", proximoAuthLabel, why)
	}
	if info.middleware.emptyCors {
		warn("ignoring blank %s (want true or an origin list); other routing unaffected", proximoCorsLabel)
	}
	for _, h := range info.middleware.invalidHeaders {
		warn("ignoring %s%s with invalid header name; other routing unaffected", proximoHeaderPrefix, h)
	}
	for _, r := range info.rejectedRules {
		p.warn(true, "container %s: %s", rc.name, r.note)
	}
	if c.withheld != "" && !info.portFailed {
		warn("not routed: %s", c.withheld)
	}
}

// sortRows puts the rows in the order status lists them: by host, then path,
// then container.
func sortRows(rows []Route) {
	sort.SliceStable(rows, func(i, j int) bool {
		// A row with no host is a container that is observed and not routed. It
		// sorts last: the table is a listing of names proximo answers for, and
		// these are the ones it does not.
		if (rows[i].Host == "") != (rows[j].Host == "") {
			return rows[j].Host == ""
		}
		if rows[i].Host != rows[j].Host {
			return rows[i].Host < rows[j].Host
		}
		if rows[i].Path != rows[j].Path {
			return rows[i].Path < rows[j].Path
		}
		return rows[i].Container < rows[j].Container
	})
}
