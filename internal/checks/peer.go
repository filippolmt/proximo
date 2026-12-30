package checks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/tls"
)

// The peer Checks (docs/cli.md#the-peer-checks). On a machine that has not
// opted in every one of them is Skipped, and no other Check reads a peer value.
const (
	IDPeerIntermediate = "peer-intermediate"
	IDPeerRoutes       = "peer-routes"
	IDPeerDNS          = "peer-dns"
	IDPeerRelay        = "peer-relay"
	IDMesh             = "mesh"
	IDGatewayNames     = "gateway-names"
)

// intermediateMargin is how long before expiry peer-intermediate fails, so
// doctor exits non-zero a month ahead: proximo would otherwise go on issuing
// valid leaves under an expired intermediate that only a colleague's browser
// would see.
const intermediateMargin = 30 * 24 * time.Hour

// sharingOf is the sharing state this Env describes. An intermediate that cannot
// be read counts as missing here: why it cannot is peer-intermediate's answer.
func sharingOf(env Env) docker.Sharing {
	intermediate, err := env.Intermediate()
	if err != nil {
		intermediate = nil
	}
	return docker.SharingOf(env.Peer, intermediate)
}

// peerSkip is the Skip a peer Check returns on a machine with no peer names,
// or — for the Checks that ask a peer service — with that service not in the
// stack, or when the configuration could not be read at all; ok means it may
// run.
func peerSkip(env Env, service string) (Result, bool) {
	if env.ConfigErr != nil {
		return Skipped("the configuration could not be read: %v", env.ConfigErr), false
	}
	switch sharing := sharingOf(env); {
	case slices.Contains(sharing.PeerServices(), service):
		return Result{}, true
	case service == docker.PeerRelay.Role:
		return Skipped("machine, a peer-suffix or gateway-suffix, or a usable address is not configured"), false
	case service != "":
		return Skipped("machine, peer-suffix or a usable address is not configured"), false
	case sharing.State < docker.SharingNamesKnown:
		return Skipped("machine or peer-suffix is not configured"), false
	}
	return Result{}, true
}

// heldDetail is the one cause of a failed peer bind proximo can see: whether
// any interface of this machine holds the mesh address at all.
func heldDetail(env Env, addr string) string {
	if addrs, err := env.InterfaceAddrs(); err == nil && !config.AddressHeld(addr, addrs) {
		return config.AddressNotHeld
	}
	return "is held by an interface of this machine"
}

// unanswered is a question a peer service did not answer rightly.
type unanswered struct {
	svc       docker.PeerService
	err       error  // nil when the answer was wrong
	detail    string // what happened, for the Detail
	elsewhere string // the command that asks from another machine on the mesh
}

// result is a failure, unless the machine cannot reach its own mesh address: a
// path no colleague takes, so all it can say is that Docker has the service up,
// and which command asks from elsewhere.
func (u unanswered) result(ctx context.Context, env Env) Result {
	addr := env.Peer.Address
	addrs, addrsErr := env.InterfaceAddrs()
	// A timeout alone is not enough: under Docker Desktop a wedged service can
	// time out too.
	if !timedOut(u.err) || addrsErr != nil || !config.AddressHeld(addr, addrs) || !timedOut(env.DialUnheld(ctx, addr)) {
		return Failed("proximo up", "%s; %s %s", u.detail, addr, heldDetail(env, addr))
	}
	switch up, err := env.PeerPublished(ctx, u.svc, addr); {
	case err != nil:
		return Failed("proximo up", "%s; Docker could not say whether %s is running: %v", u.detail, u.svc.Role, err)
	case !up:
		return Failed("proximo up", "%s; %s is not running and published on %s:%d", u.detail, u.svc.Role, addr, u.svc.Port)
	}
	return Skipped("this machine cannot reach its own mesh address %s; ask from another machine on the mesh: %s", addr, u.elsewhere)
}

func timedOut(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func peerChecks(env Env) []Check {
	p := env.Peer
	subtree := tls.MachineSubtree(p.Machine, p.PeerSuffix)
	sentinel := dns.Sentinel(subtree)
	// The relay carries gateway names on a machine that has no peer names.
	relayName := sentinel
	if p.PeerSuffix == "" {
		relayName = strings.TrimSuffix(dns.Sentinel(""), ".") + config.GatewayTail(p.Machine, p.GatewaySuffix)
	}
	return []Check{
		{
			ID:   IDPeerIntermediate,
			Name: "The machine's intermediate is valid for at least 30 more days",
			Doc:  "the-machines-intermediate-is-about-to-expire",
			Run: func(context.Context) Result {
				if skip, ok := peerSkip(env, ""); !ok {
					return skip
				}
				c, err := env.Intermediate()
				switch {
				case err != nil:
					return Failed("proximo config csr", "the installed intermediate could not be read: %v", err)
				case c == nil:
					return Skipped("no intermediate is installed")
				}
				switch got := tls.IntermediateSubtree(c); {
				case got == "":
					return Failed("proximo config csr", "the installed intermediate is not constrained to a single subtree")
				case got != subtree:
					return Failed("proximo config csr", "the installed intermediate is constrained to %s, not %s", got, subtree)
				}
				day := c.NotAfter.Format("2006-01-02")
				switch left := time.Until(c.NotAfter); {
				case left <= 0:
					return Failed("proximo config csr", "it expired on %s", day)
				case left < intermediateMargin:
					return Failed("proximo config csr", "it expires on %s, in under 30 days", day)
				}
				return Passed("valid until %s", day)
			},
		},
		{
			ID:    IDPeerRoutes,
			Name:  "Every shared route is served on its peer names",
			Doc:   "a-shared-route-is-not-served-on-its-peer-names",
			Needs: []string{IDStack},
			Run: func(ctx context.Context) Result {
				if skip, ok := peerSkip(env, ""); !ok {
					return skip
				}
				routes, err := env.Routes(ctx)
				if err != nil {
					return Failed("docker ps --filter label=proximo.share", "could not list routes: %v", err)
				}
				var faults, containers []string
				shared := 0
				for _, r := range routes {
					switch {
					case r.ShareTCP:
						faults = append(faults, fmt.Sprintf("%s is a TCP route, which is never shared", r.Container))
					case r.ShareOutside:
						faults = append(faults, fmt.Sprintf("%s: %s is outside .%s, so it has no peer name", r.Container, r.Host, env.TLD))
					case r.Share:
						shared++
						continue
					default:
						continue
					}
					if !slices.Contains(containers, r.Container) {
						containers = append(containers, r.Container)
					}
				}
				// A missing value comes before a label mistake: no shared route is
				// served at all. The first one can be the address, which alone would
				// not stop a route from being served.
				if sharing := sharingOf(env); shared > 0 && sharing.State < docker.SharingServed {
					unserved := fmt.Sprintf("%d shared route(s) not served: %s", shared, sharing.MissingNote())
					return Failed(docker.PeerValueCommand(sharing.Missing[0]), "%s", strings.Join(append([]string{unserved}, faults...), "; "))
				}
				if len(faults) > 0 {
					return Failed("docker inspect --format '{{json .Config.Labels}}' "+strings.Join(containers, " "), "%s", strings.Join(faults, "; "))
				}
				if shared == 0 {
					return Passed("no route is shared")
				}
				return Passed("%d shared route(s)", shared)
			},
		},
		{
			ID:    IDPeerDNS,
			Name:  "The proximo DNS server answers the Peer suffix",
			Doc:   "proximo-does-not-answer-on-the-mesh-address",
			Needs: []string{IDStack},
			Run: func(ctx context.Context) Result {
				if skip, ok := peerSkip(env, docker.PeerDNS.Role); !ok {
					return skip
				}
				server := fmt.Sprintf("%s:%d", p.Address, config.PeerDNSPort)
				addr, err := env.QueryAt(ctx, server, sentinel)
				if err == nil && addr == p.Address {
					return Passed("%s answers %s on %s", sentinel, p.Address, server)
				}
				detail := fmt.Sprintf("%s answered %q for %s, want %s", server, addr, sentinel, p.Address)
				if err != nil {
					detail = fmt.Sprintf("%s did not answer %s: %v", server, sentinel, err)
				}
				return unanswered{
					svc: docker.PeerDNS, err: err, detail: detail,
					elsewhere: fmt.Sprintf("dig @%s -p %d %s +short", p.Address, config.PeerDNSPort, sentinel),
				}.result(ctx, env)
			},
		},
		{
			ID:    IDPeerRelay,
			Name:  "Traefik answers TLS on the mesh address, through the peer relay",
			Doc:   "proximo-does-not-answer-on-the-mesh-address",
			Needs: []string{IDStack},
			Run: func(ctx context.Context) Result {
				if skip, ok := peerSkip(env, docker.PeerRelay.Role); !ok {
					return skip
				}
				// Traefik listens on the loopback only; a colleague reaches it
				// through the relay. A completed handshake is the proof: whether
				// the certificate is valid is peer-intermediate's question.
				server := net.JoinHostPort(p.Address, strconv.Itoa(config.PeerRelayPort))
				detail, err := answersTLS(ctx, env, server, relayName)
				if err == nil {
					return Passed("%s", detail)
				}
				return unanswered{
					svc: docker.PeerRelay, err: err, detail: detail,
					elsewhere: fmt.Sprintf("openssl s_client -connect %s -servername %s", server, relayName),
				}.result(ctx, env)
			},
		},
		{
			ID:    IDMesh,
			Name:  "This machine's peer names resolve through the system resolver",
			Doc:   "this-machines-peer-names-do-not-resolve",
			Needs: []string{IDPeerDNS},
			Run: func(ctx context.Context) Result {
				// Unset, the platform command shows whether a resolver exists for
				// the suffix and where it points: only a declared cure is missing.
				remedy := p.MeshRemedy
				if remedy == "" {
					remedy = env.ResolverRemedy
				}
				addr, err := env.SystemResolve(ctx, sentinel)
				switch {
				case err != nil:
					return Failed(remedy, "the system resolver could not be asked for %s: %v", sentinel, err)
				case addr != p.Address:
					return Failed(remedy, "%s resolves to %q through the system resolver, not %s", sentinel, addr, p.Address)
				}
				return Passed("%s resolves to %s", sentinel, p.Address)
			},
		},
		{
			ID:    IDGatewayNames,
			Name:  "This machine opens its own gateway names itself",
			Doc:   "this-machine-does-not-open-its-own-gateway-names",
			Needs: []string{IDStack, IDDNSServer},
			Run: func(ctx context.Context) Result {
				if env.ConfigErr != nil {
					return Skipped("the configuration could not be read: %v", env.ConfigErr)
				}
				sharing := sharingOf(env)
				if !sharing.Gateway.Configured {
					return Skipped("gateway-suffix is not configured")
				}
				if missing := sharing.Gateway.Missing; len(missing) > 0 {
					return Failed(docker.PeerValueCommand(missing[0]), "%s", sharing.Gateway.MissingNote())
				}
				routes, err := env.Routes(ctx)
				if err != nil {
					return Failed("docker ps --filter label=proximo.share", "could not list routes: %v", err)
				}
				names := docker.GatewayNames(routes)
				for _, n := range names {
					switch addr, err := env.SystemResolve(ctx, n); {
					case err != nil:
						return Failed(env.ResolverRemedy, "the system resolver could not be asked for %s: %v", n, err)
					case addr != "127.0.0.1":
						return Failed("proximo up", "%s resolves to %q on this machine, not 127.0.0.1", n, addr)
					}
				}
				return Passed("%d gateway name(s)", len(names))
			},
		},
	}
}
