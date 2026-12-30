package checks

import (
	"context"
	cryptotls "crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/skill"
	"github.com/filippolmt/proximo/internal/tls"
	"github.com/filippolmt/proximo/internal/version"
	"github.com/moby/moby/client"
)

// PortHolder says who holds a host port. Three of the four outcomes are
// healthy, which is why the check asks who rather than whether.
type PortHolder string

const (
	// PortFree means nothing is listening.
	PortFree PortHolder = "free"
	// PortStack means a proximo stack container publishes it.
	PortStack PortHolder = "stack"
	// PortContainer means another container publishes it — nameable, so the
	// remedy can be a docker question.
	PortContainer PortHolder = "container"
	// PortProcess means no container publishes it, so a host process does.
	PortProcess PortHolder = "process"
)

// Env is everything the checks read the host through. Checks take their
// dependencies as parameters, the way the install host steps do, so the suite
// can build a machine with no resolver, a port held by a stranger, or no NSS
// store, without touching the host running the tests.
type Env struct {
	// TLD is the domain proximo claims, and the suffix of the sentinel name the
	// DNS checks resolve.
	TLD string
	// CLIVersion is the version of this binary, compared against the stack's.
	CLIVersion string
	// PinnedImage is the stack image an `up` without --image runs: the one this
	// CLI pins, or the local build of a PROXIMO_SRC checkout.
	PinnedImage string

	// CAPath and ResolverPath are the two host artifacts that together mean
	// "installed": the CA on disk and the file pointing the TLD at proximo.
	CAPath       string
	ResolverPath string

	// ResolverRemedy and CertutilRemedy are OS-specific commands, resolved once
	// here so the registry stays free of platform branching.
	ResolverRemedy string
	CertutilRemedy string

	FileExists func(path string) bool
	// CheckCA says what is wrong with the CA on disk (tls.CheckCA).
	CheckCA func() error
	// PortHeldBy says who holds a port on the loopback, and the container's name
	// when one does.
	PortHeldBy    func(ctx context.Context, port int, proto string) (PortHolder, string)
	QueryLocal    func(ctx context.Context, name string) (string, error)
	SystemResolve func(ctx context.Context, name string) (string, error)
	SystemTrusted func(ctx context.Context) (bool, error)
	NSSTrusted    func(ctx context.Context) (found, total int, err error)
	// CertutilInstallable reports whether browser trust can be installed at
	// all — before `install` writes anything that would have to be undone.
	CertutilInstallable func() bool
	Docker              func(ctx context.Context) error
	Stack               func(ctx context.Context) (docker.StackInfo, error)
	Routes              func(ctx context.Context) ([]docker.Route, error)
	// AccessLog reports whether the Traefik that is running records an access
	// log. Without one no route produces an Exchange, and `proximo errors` is
	// silent for a reason that has nothing to do with a developer's code.
	AccessLog func(ctx context.Context) (bool, error)
	// Incidents reports whether the running watcher publishes the Incident read
	// API. Without it nothing says that a container exited, restarted or was
	// OOM-killed, and `proximo errors` is silent about a restart-looping worker
	// for a reason that has nothing to do with a developer's code.
	Incidents func(ctx context.Context) (bool, error)
	// Subnet is the declared Stack network subnet, read from the same
	// configuration as Peer; StackSubnet reads the one the network actually has, "" when it does
	// not exist.
	Subnet      string
	StackSubnet func(ctx context.Context) (string, error)
	// AgentSkill reports every copy of the agent Skill proximo can see, so the
	// registry can tell a copy that is level with this binary from one that is
	// behind it and one it may not touch.
	AgentSkill func() ([]skill.Copy, error)

	// Peer holds the peer-sharing values; on a machine that has not opted in
	// they are empty and every peer Check is Skipped.
	Peer config.Config
	// ConfigErr is why the configuration could not be read, if it could not:
	// the peer Checks and the subnet Check then say so rather than claim a
	// value is unset.
	ConfigErr error
	// Intermediate returns the installed intermediate, nil when there is none.
	Intermediate func() (*x509.Certificate, error)
	// QueryAt asks a DNS server (host:port) directly for a name's A record.
	QueryAt func(ctx context.Context, server, name string) (string, error)
	// InterfaceAddrs lists every interface address of this machine, so a
	// failed peer DNS bind can say whether the mesh address is held at all.
	InterfaceAddrs func() ([]net.Addr, error)
	// DialUnheld dials TCP to an address on a port nobody holds. Anything but a
	// timeout means this machine reaches the address.
	DialUnheld func(ctx context.Context, address string) error
	// PeerPublished reports whether Docker has a peer service running and
	// published on address.
	PeerPublished func(ctx context.Context, svc docker.PeerService, address string) (bool, error)
	// TLSHandshake completes a TLS handshake with addr for serverName, without
	// judging the certificate: it proves something answered TLS there.
	TLSHandshake func(ctx context.Context, addr, serverName string) error
}

// DefaultEnv wires the checks to the real host. It fails only where proximo
// itself cannot run — an unsupported platform, or no home directory — since
// every other unknown is a check's answer to give, not an error to return.
func DefaultEnv(tld string) (Env, error) {
	// CACertLocation, not CACertPath: resolving the path must not create the
	// state home. A check reads the host; it never writes it — not even a
	// directory, and least of all on the machine that was never installed.
	caPath, err := tls.CACertLocation()
	if err != nil {
		return Env{}, err
	}
	resolverPath, err := dns.ResolverPath(tld)
	if err != nil {
		return Env{}, err
	}

	// A configuration that cannot be read leaves the peer values empty: the
	// peer Checks are then Skipped, and every other Check is unaffected.
	peer, peerErr := config.Peek()

	return Env{
		Subnet:              peer.Subnet,
		StackSubnet:         docker.StackSubnet,
		Peer:                peer,
		ConfigErr:           peerErr,
		Intermediate:        tls.Intermediate,
		QueryAt:             dns.QueryAt,
		InterfaceAddrs:      net.InterfaceAddrs,
		DialUnheld:          dialUnheld,
		PeerPublished:       docker.PeerPublished,
		TLSHandshake:        tlsHandshake,
		TLD:                 tld,
		CLIVersion:          version.Version,
		PinnedImage:         docker.ConvergeOpts{}.EffectiveImage(),
		CAPath:              caPath,
		ResolverPath:        resolverPath,
		ResolverRemedy:      dns.ResolverRemedy(),
		CertutilRemedy:      tls.CertutilRemedy(),
		FileExists:          fileExists,
		CheckCA:             tls.CheckCA,
		QueryLocal:          dns.QueryLocal,
		SystemResolve:       dns.SystemResolves,
		SystemTrusted:       tls.SystemTrusted,
		NSSTrusted:          tls.NSSTrusted,
		CertutilInstallable: tls.CertutilInstallable,
		PortHeldBy:          portHeldBy(once(docker.LoopbackPorts)),
		Docker:              DockerReachable,
		Stack:               docker.StackStatus,
		AccessLog:           docker.StackRecordsAccessLog,
		Incidents:           docker.StackRecordsIncidents,
		AgentSkill:          skill.Survey,
		Routes: func(ctx context.Context) ([]docker.Route, error) {
			return docker.Routes(ctx, tld, docker.ShareNames{Machine: peer.Machine, GatewaySuffix: peer.GatewaySuffix})
		},
	}, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// DockerReachable pings the Docker daemon. It is the one reading the rest of
// the CLI shares: every command that talks to Docker needs the same answer, and
// this way it is worded once.
func DockerReachable(ctx context.Context) error {
	if !platform.Has("docker") {
		return fmt.Errorf("docker is not installed or not on PATH")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return fmt.Errorf("docker client: %w", err)
	}
	defer cli.Close()

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := cli.Ping(ctx, client.PingOptions{}); err != nil {
		return fmt.Errorf("cannot reach the Docker daemon (is Docker running?): %w", err)
	}
	return nil
}

// portHeldBy answers who holds a host port. Docker is asked first because it is
// the only authoritative answer: it names the container, which is what picks
// the remedy, and a bind cannot be trusted to fail against a published port on
// every OS. Only when no container publishes the port does a bind decide
// between "free" and "a host process holds it" — the one holder proximo cannot
// name, and the one whose remedy is a question rather than a cure.
func portHeldBy(ports func(context.Context) (map[string]docker.PortOwner, error)) func(context.Context, int, string) (PortHolder, string) {
	return func(ctx context.Context, port int, proto string) (PortHolder, string) {
		if published, err := ports(ctx); err == nil {
			if owner, ok := published[docker.PortKey(port, proto)]; ok {
				if owner.Stack {
					return PortStack, owner.Container
				}
				return PortContainer, owner.Container
			}
		}
		if held(port, proto) {
			return PortProcess, ""
		}
		return PortFree, ""
	}
}

// held reports whether something outside Docker is on the port.
//
// A TCP port is asked by connecting, not by binding: :80 and :443 cannot be
// bound by the unprivileged user proximo runs as, so a bind would answer EACCES
// on a perfectly free port and report a stranger holding it — a false failure
// that would refuse to install on a healthy machine. A connection that is
// accepted proves a listener; one that is refused proves none.
//
// UDP has no handshake to lean on, so the DNS port is asked by binding it and
// closing it again. That port is unprivileged by design, so the bind is
// permitted, and the check never keeps a port it was asked about.
func held(port int, proto string) bool {
	addr := net.JoinHostPort(loopback, strconv.Itoa(port))
	if proto == "udp" {
		c, err := net.ListenPacket("udp", addr)
		if err != nil {
			return true
		}
		return c.Close() != nil
	}
	c, err := net.DialTimeout("tcp", addr, dialTimeout)
	if err != nil {
		return false
	}
	return c.Close() == nil
}

// dialTimeout bounds the TCP questions. They only ever dial an address of this
// machine, where a listener answers or the kernel refuses immediately; the
// timeout is for the pathological case, not the normal one.
const dialTimeout = time.Second

// unheldPort is tcpmux: privileged, so no ordinary process holds it, and
// obsolete, so no service does.
const unheldPort = "1"

func dialUnheld(ctx context.Context, address string) error {
	d := net.Dialer{Timeout: dialTimeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(address, unheldPort))
	if err != nil {
		return err
	}
	return c.Close()
}

// handshakeTimeout bounds the TLS questions. Unlike dialTimeout it also covers
// the mesh address, where a dropped packet looks like silence, and a listener
// that accepts and then says nothing.
const handshakeTimeout = 5 * time.Second

func tlsHandshake(ctx context.Context, addr, serverName string) error {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	// The certificate is not judged here: the trust Checks and peer-intermediate
	// own that, and neither a leaf under the team root nor Traefik's default
	// certificate would verify on this machine anyway.
	d := cryptotls.Dialer{Config: &cryptotls.Config{ServerName: serverName, InsecureSkipVerify: true}}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	return c.Close()
}
