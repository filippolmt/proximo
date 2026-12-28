// Package docker materializes and drives the embedded reverse-proxy stack
// (Traefik + DNS server + network watcher) via `docker compose`, and hosts the
// network-attach watcher used inside the stack.
package docker

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/observability"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/tls"
	"github.com/filippolmt/proximo/internal/version"
)

//go:embed all:assets
var assets embed.FS

// Sentinels replaced with configured values when assets are materialized.
const (
	tldSentinel         = "__TLD__"
	dnsPortSentinel     = "__DNSPORT__"
	dataDirSentinel     = "__DATADIR__"
	obsEmailSentinel    = "__OBS_USER_EMAIL__"
	obsHubPortSentinel  = "__OBS_HUBPORT__"
	inspectPortSentinel = "__INSPECTPORT__"
	watcherPortSentinel = "__WATCHERPORT__"
	imageSentinel       = "__IMAGE__"
)

// Observability profile + service names, used to bring the opt-in services up
// out-of-band from the core converge.
const (
	observabilityProfile = "observability"
	svcDozzle            = "dozzle"
	svcBeszel            = "beszel"
	svcBeszelAgent       = "beszel-agent"
)

// observabilityServices are every service of the observability profile.
var observabilityServices = []string{svcDozzle, svcBeszel, svcBeszelAgent}

// StackDir returns the directory the embedded stack is materialized into.
func StackDir() (string, error) {
	return config.SubDir("stack")
}

// materialize writes the embedded stack assets to disk, substituting the TLD
// and the host data-dir path, creates the bind-mounted data subdirectories,
// copies the TLS material from certDir into the stack, writes the compose
// environment file pinning the stack image, and returns the stack directory.
// cfg decides the peer material and the peer services.
func materialize(tld, certDir, image string, cfg config.Config) (string, error) {
	dir, err := StackDir()
	if err != nil {
		return "", err
	}
	dataDir, err := config.DataDir()
	if err != nil {
		return "", err
	}
	// Create the bind-mount sources so `docker compose` resolves the mounts and
	// the host dirs are owned by the user (not root-created by the daemon, which
	// would later block uninstall's RemoveHome). The watcher regenerates
	// routes/certs into data/traefik on its first reconcile; the metrics hub
	// persists into data/beszel when the observability profile is active (an empty
	// dir is harmless when it is not).
	for _, sub := range []string{"traefik", "beszel", config.InventorySubdir} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o755); err != nil {
			return "", err
		}
	}
	walkErr := fs.WalkDir(assets, "assets", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("assets", path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dest := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		data, err := assets.ReadFile(path)
		if err != nil {
			return err
		}
		data = replaceSentinels(data, tld, config.DNSPort, dataDir)
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dest, data, 0o644)
	})
	if walkErr != nil {
		return "", walkErr
	}
	if err := copyCA(dir, certDir); err != nil {
		return "", err
	}
	// The peer material rides the ca mount the watcher already has, so the
	// Compose file is the same whether or not this machine shares.
	if err := copyPeer(filepath.Join(dir, "ca"), certDir, cfg); err != nil {
		return "", err
	}
	if err := writeEnv(dir, tld, image, cfg.Subnet); err != nil {
		return "", err
	}
	if err := writeDevOverride(dir, image); err != nil {
		return "", err
	}
	if ReadSharing(cfg).HasPeerServices() {
		if err := appendPeerServices(dir, cfg); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// replaceSentinels substitutes the materialization sentinels (__TLD__,
// __DNSPORT__, __DATADIR__ — the absolute host data-dir path, the observability
// user email, the observability hub port, the Inspection read-API port, the
// watcher's Incident read-API port, and the canonical stack image) in an
// embedded asset. It is deterministic
// so the substitution can be unit tested directly; the materialize WalkDir
// closure calls it per file. Data with no sentinel is returned unchanged. The
// observability email is deterministic from the TLD (its canonical form is
// observability.Email); only the generated password is injected at runtime via
// the 0600 beszel-hub.env file. __IMAGE__ is only the compose-level fallback
// for a missing .env — the ref the services actually run comes from
// PROXIMO_IMAGE, which is what makes an override survive a boot-time restart.
func replaceSentinels(data []byte, tld string, dnsPort int, dataDir string) []byte {
	for _, s := range []struct{ sentinel, value string }{
		{tldSentinel, tld},
		{dnsPortSentinel, strconv.Itoa(dnsPort)},
		{dataDirSentinel, dataDir},
		{obsEmailSentinel, observability.Email(tld)},
		{obsHubPortSentinel, strconv.Itoa(config.ObsHubPort)},
		{inspectPortSentinel, strconv.Itoa(config.InspectAPIPort)},
		{watcherPortSentinel, strconv.Itoa(config.WatcherAPIPort)},
		{imageSentinel, CanonicalImage()},
	} {
		// Guard the substitution so an absent sentinel skips ReplaceAll's copy.
		if needle := []byte(s.sentinel); bytes.Contains(data, needle) {
			data = bytes.ReplaceAll(data, needle, []byte(s.value))
		}
	}
	return data
}

// dockerfile is the stack-image build file at the repo root. The published
// image and a PROXIMO_SRC local build come from the same file, so the two paths
// cannot drift.
const dockerfile = "Dockerfile"

// devImage is the tag a local-source build is written to. It is deliberately
// not a ghcr.io ref: nothing must ever push or pull it by accident.
const devImage = "proximo:src"

// writeDevOverride wires a docker-compose.override.yml that builds the stack
// image from the PROXIMO_SRC checkout instead of pulling it. It is written only
// when the resolved image IS the local one: an explicit --image wins over
// PROXIMO_SRC, and nothing may then rebuild over the ref the developer named.
// Otherwise any stale override is removed, so the published image is used
// again. The override is loaded automatically by `docker compose` alongside the
// base file; the services already point at ${PROXIMO_IMAGE}, which the .env has
// set to devImage, so it only has to add the build.
func writeDevOverride(stackDir, image string) error {
	overridePath := filepath.Join(stackDir, "docker-compose.override.yml")

	src := os.Getenv("PROXIMO_SRC")
	if src == "" || image != devImage {
		if err := os.Remove(overridePath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	abs, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	// The services share one build definition and one tag: composeConvergeCmds
	// builds the first alone, and the others find it built.
	// The same build identity the CLI carries, so a locally built stack logs the
	// commit it was built from rather than "none". The values are quoted because
	// YAML would otherwise read the RFC 3339 date as a timestamp and hand
	// compose back a re-serialized one with spaces in it, which splits the -X
	// linker flag it ends up in.
	const svc = `  %s:
    build:
      context: %s
      dockerfile: %s
      args:
        VERSION: "%s"
        COMMIT: "%s"
        DATE: "%s"
`
	var b strings.Builder
	b.WriteString("services:\n")
	for _, name := range []string{"dns", "watcher", "inspector"} {
		fmt.Fprintf(&b, svc, name, abs, dockerfile, version.Version, version.Commit, version.Date)
	}
	return os.WriteFile(overridePath, []byte(b.String()), 0o644)
}

// copyCA places the CA certificate and key into the stack so the watcher can
// mount them and mint per-host certificates. Missing files are skipped (e.g.
// `proximo up` before `install`), in which case the watcher runs without TLS.
func copyCA(stackDir, certDir string) error {
	dest := filepath.Join(stackDir, "ca")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	if certDir == "" {
		return nil
	}
	for _, name := range []string{"ca.pem", "ca-key.pem"} {
		data, err := os.ReadFile(filepath.Join(certDir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		// Atomic: the watcher reads both again at every reconcile.
		if err := platform.AtomicWrite(filepath.Join(dest, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// imageEnvKey is the compose variable the stack image ref is passed through. It
// lives in the materialized .env, which is what makes an --image override
// sticky across container restarts at boot.
const imageEnvKey = "PROXIMO_IMAGE"

// subnetEnvKey is the compose variable the Stack network's subnet is passed
// through.
const subnetEnvKey = "PROXIMO_SUBNET"

func writeEnv(stackDir, tld, image, subnet string) error {
	// PROXIMO_VERSION stamps the materialized services with the CLI version (a
	// proximo.version label) so the running stack's version can be read back for
	// skew detection; PROXIMO_IMAGE is the image every proximo service runs, and
	// is stamped back as proximo.image so a stack can never run one thing and
	// declare another.
	content := fmt.Sprintf("PROXIMO_TLD=%s\n%s=%s\nPROXIMO_VERSION=%s\n%s=%s\n",
		tld, imageEnvKey, image, version.Version, subnetEnvKey, subnet)
	return os.WriteFile(filepath.Join(stackDir, ".env"), []byte(content), 0o644)
}

// envImage returns the stack image ref recorded in the materialized .env, or ""
// when nothing has been materialized yet. It is how a converge sees the
// sticky --image override it is about to keep or clear.
func envImage() (string, error) {
	dir, err := StackDir()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, ".env"))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if ref, ok := strings.CutPrefix(line, imageEnvKey+"="); ok {
			return strings.TrimSpace(ref), nil
		}
	}
	return "", nil
}

// imageRepo is the published multi-architecture image holding all four
// in-stack binaries. Old version tags are load-bearing: a binary installed at
// vX.Y.Z asks for that tag for as long as it stays installed.
const imageRepo = "ghcr.io/filippolmt/proximo"

// imageTag turns the build version into the published image tag. Released
// binaries carry a bare semver because GoReleaser's {{ .Version }} strips the
// leading "v"; restore it so the value is the tag the release pipeline pushed
// (vX.Y.Z). Local/dev builds ("dev" or empty) fall back to the branch tag the
// main pipeline pushes.
func imageTag(v string) string {
	switch {
	case v == "" || v == "dev":
		return "main"
	case strings.HasPrefix(v, "v"):
		return v
	default:
		return "v" + v
	}
}

// imageRef is the canonical stack image for a CLI version. proximo pins the
// exact version and never reads :latest — a floating tag would let a binary
// installed weeks ago pull services speaking a label contract it has never
// seen, in the one place skew detection cannot look.
func imageRef(v string) string {
	return imageRepo + ":" + imageTag(v)
}

// CanonicalImage is the stack image this CLI pins itself to. An --image
// override replaces it wholesale; `status` compares against this to tell the
// developer an override is in effect.
func CanonicalImage() string {
	return imageRef(version.Version)
}

func compose(stackDir string, args ...string) error {
	cmd := exec.Command("docker", append([]string{"compose"}, args...)...)
	cmd.Dir = stackDir
	cmd.Env = append(cmd.Environ(), "COMPOSE_PROGRESS="+composeProgress(isTerminal(os.Stdout) && isTerminal(os.Stderr)))
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	var tail tailBuffer
	cmd.Stderr = io.MultiWriter(os.Stderr, &tail)
	if err := cmd.Run(); err != nil {
		return composeError{err, string(tail)}
	}
	return nil
}

// composeProgress is the COMPOSE_PROGRESS a command runs with. Compose picks
// its live display by looking for a terminal on its stderr, which is now the
// pipe that captures it, so proximo looks in its place. An explicit choice
// wins, and Compose refuses "tty" when ANSI is disabled.
func composeProgress(terminal bool) string {
	progress := os.Getenv("COMPOSE_PROGRESS")
	if terminal && (progress == "" || progress == "auto") && os.Getenv("COMPOSE_ANSI") != "never" {
		return "tty"
	}
	return progress
}

// isTerminal reports whether f is a terminal. The null device is a character
// device too, and a build told to draw on it fails.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(info, null)
}

// tailBuffer keeps the last stderrTail bytes written to it.
type tailBuffer []byte

const stderrTail = 8 << 10

func (b *tailBuffer) Write(p []byte) (int, error) {
	*b = append(*b, p...)
	if over := len(*b) - stderrTail; over > 0 {
		*b = append((*b)[:0], (*b)[over:]...)
	}
	return len(p), nil
}

// Composer runs a docker compose subcommand in a materialized stack directory.
// The production adapter (execComposer) shells out via compose(); tests pass a
// fake that records the commands so Converge's sequencing is verifiable without
// Docker. Only execution is bound — composeConvergeCmds stays the pure, tested
// source of the command sequence.
type Composer interface {
	Compose(stackDir string, args ...string) error
}

// execComposer is the production Composer: it runs `docker compose` with the
// working directory and stdio that compose() configures.
type execComposer struct{}

func (execComposer) Compose(stackDir string, args ...string) error {
	return compose(stackDir, args...)
}

// composeError is a failed Compose command with the end of what it wrote on
// stderr. The text stays out of Error(): the terminal already showed it.
type composeError struct {
	error
	stderr string
}

func (e composeError) Unwrap() error { return e.error }

// defaultComposer is the Composer used by the exported bring-up/teardown
// entrypoints. Tests drive the unexported variants with a fake instead.
var defaultComposer Composer = execComposer{}

// ConvergeOpts tunes how Converge brings the stack up.
type ConvergeOpts struct {
	// Force re-pulls the stack image even when its tag is already cached. A
	// benign no-op on an immutable vX.Y.Z, and the only way to advance a mobile
	// ref that has not changed name.
	Force bool
	// Image overrides the stack image ref verbatim — a tag, a digest, or a
	// locally built image. Empty means CanonicalImage(). It replaces the whole
	// stack, never one component, and is written into the materialized .env so
	// containers restarting at boot keep it.
	Image string
	// Subnet overrides the configured Stack network subnet for this converge
	// only; empty means the configured one. `config subnet` converges onto a
	// value before it persists it.
	Subnet string
	// Prepare, when set, runs once the image change is reported and before
	// anything is written or taken down; its error stops the converge.
	Prepare func() error
}

// convergeDeps is what a converge works through: Compose, what it asks
// Docker, and the command's standard output. Tests replace the first two.
type convergeDeps struct {
	compose Composer
	stack   stackReader
	out     io.Writer
}

// EffectiveImage resolves the ref a converge with these options runs. An
// explicit --image wins; then a PROXIMO_SRC checkout, which is built rather
// than pulled; otherwise the version-pinned published ref. Whatever it returns
// is what the .env records and the services stamp as proximo.image, so the
// stack can never run one image and declare another — and whoever compares or
// reports the image must resolve it through here, for the same reason.
func (o ConvergeOpts) EffectiveImage() string {
	switch {
	case o.Image != "":
		return o.Image
	case os.Getenv("PROXIMO_SRC") != "":
		return devImage
	default:
		return CanonicalImage()
	}
}

// Converge materializes the embedded stack to disk and brings it up with
// ref-aware pull freshness. It is the single bring-up path shared by `proximo
// up`, `install`, and `proximo update`, so "update now" and "update on next
// start" cannot drift. out is the command's standard output, where a change of
// stack image is announced.
func Converge(out io.Writer, tld string, opts ConvergeOpts) error {
	return convergeWith(convergeDeps{defaultComposer, dockerStackReader{}, out}, tld, opts)
}

// convergeWith is Converge with its dependencies injected, so fakes can assert
// the issued command sequence for mobile/immutable refs and Force without
// Docker.
func convergeWith(d convergeDeps, tld string, opts ConvergeOpts) error {
	_, err := convergeCore(d, tld, opts)
	return err
}

// reportImage prints the image a converge is about to run whenever it differs
// from the one the .env records — most importantly the reversal when a sticky
// --image override is dropped, which any converge without the flag does and
// which would otherwise be silent. It must run before the .env is rewritten.
func reportImage(out io.Writer, image string) {
	prev, err := envImage()
	if err != nil || prev == "" || prev == image {
		return
	}
	fmt.Fprintf(out, "Stack image: %s (was %s).\n", image, prev)
}

// convergeCore resolves the certificate directory, reports a change of stack
// image, runs opts.Prepare, materializes the stack and runs the core converge,
// returning the stack directory so a caller can stage further compose commands
// into the same project. It is the one place the effective image is resolved
// and the one place a failure becomes a Remedy — which is why the
// observability bring-up runs outside it: those services run their own
// upstream images, and the stack image has nothing to do with them failing.
// The one exception is a converge that recreates the Stack network: its down
// removed the observability services, so it brings back the ones that were
// running, best-effort.
func convergeCore(d convergeDeps, tld string, opts ConvergeOpts) (string, error) {
	certDir, err := tls.Dir()
	if err != nil {
		return "", err
	}
	image := opts.EffectiveImage()
	reportImage(d.out, image)
	if opts.Prepare != nil {
		if err := opts.Prepare(); err != nil {
			return "", err
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	if opts.Subnet != "" {
		cfg.Subnet = opts.Subnet
	}
	// Refused before anything is taken down: a hand-edited value Docker
	// would reject must not cost the stack a restart.
	if _, err := config.NormalizeSubnet(cfg.Subnet); err != nil {
		return "", fmt.Errorf("config.json: %w\nRemedy: proximo config subnet <cidr>", err)
	}
	peerServices := ReadSharing(cfg).HasPeerServices()
	// A value unset since the last converge leaves peer services that only the
	// previous Compose file still describes: remove them before that file is
	// rewritten. A machine that never configured them runs nothing here.
	if stack, err := StackDir(); err == nil && !peerServices {
		if roles := composePeerRoles(stack); len(roles) > 0 {
			if err := d.compose.Compose(stack, peerRemoveCmd(roles)...); err != nil {
				fmt.Fprintf(os.Stderr, "⚠ %s: could not remove the peer services: %v\n", strings.Join(roles, ", "), err)
			}
		}
	}
	// Asked before the converge recreates Traefik on the loopback, so the one
	// converge that narrows a stack published on every interface says so.
	wasEverywhere := d.stack.OnEveryInterface()
	run := coreRun{convergeDeps: d, tld: tld, certDir: certDir, image: image, force: opts.Force}
	old, obs, err := leaveSubnet(d, cfg.Subnet)
	var dir string
	if err == nil {
		dir, err = run.onto(cfg)
	}
	if err != nil {
		if old == "" {
			return "", err
		}
		// The move failed: back onto the subnet read before the down. A
		// successful rollback still fails the converge, after what follows
		// has restored what the down removed.
		if dir, err = run.rollBack(cfg, old, err); dir == "" {
			return "", err
		}
	}
	if wasEverywhere {
		note := "traefik: now listening on 127.0.0.1 only; routes are no longer reachable from other hosts"
		if peerServices {
			note += " (shared routes still are, on the mesh address)"
		}
		fmt.Fprintln(os.Stderr, note)
	}
	if peerServices {
		startPeerServices(d.compose, dir, tld, cfg)
	}
	// The down took the observability profile with it; its env files and hub
	// data survive the re-materialize, so no new bootstrap is needed. Like the
	// peer services, a failure here never fails the command that serves the TLD.
	if obs {
		if err := d.compose.Compose(dir, "--profile", observabilityProfile, "up", "-d"); err != nil {
			fmt.Fprintf(os.Stderr, "⚠ observability did not come back after the stack restarted: %v\n    Remedy: proximo up --observability\n", err)
		}
	}
	if err != nil {
		return "", err
	}
	return dir, nil
}

// leaveSubnet takes the stack down, with every profile, when the Stack network
// exists on a subnet other than want. Docker never moves an existing network,
// and Compose will not recreate one a running profile service is attached to
// (docs/adr/0009). It returns the subnet left ("" when the network stays) and
// whether the observability services were running. An unreadable network is
// left to the converge, which fails on its own terms.
func leaveSubnet(d convergeDeps, want string) (old string, obs bool, err error) {
	old, err = d.stack.Subnet()
	if err != nil || old == "" || old == want {
		return "", false, nil
	}
	obs, err = d.stack.ObservabilityRunning()
	if err != nil {
		// Never a reason to keep the old network: the move is the fix.
		fmt.Fprintf(os.Stderr, "⚠ could not tell whether the observability services run (%v); if they did, bring them back after this converge.\n    Remedy: proximo up --observability\n", err)
	}
	fmt.Fprintf(os.Stderr, "stack network: moving from %s to %s; the stack's services restart\n", old, want)
	return old, obs, downWith(d.compose)
}

// coreRun is what every core converge of one command shares, whichever subnet
// it converges onto.
type coreRun struct {
	convergeDeps
	tld, certDir, image string
	force               bool
}

// materializeError is a converge that failed before Docker was asked
// anything: no subnet is to blame, so nothing is rolled back.
type materializeError struct{ error }

func (e materializeError) Unwrap() error { return e.error }

// onto materializes the stack for cfg and runs the core converge.
func (r coreRun) onto(cfg config.Config) (string, error) {
	dir, err := materialize(r.tld, r.certDir, r.image, cfg)
	if err != nil {
		return "", materializeError{err}
	}
	for _, args := range composeConvergeCmds(r.image, r.force) {
		if err := r.compose.Compose(dir, args...); err != nil {
			return "", remedyFor(r.stack, r.image, err)
		}
	}
	return dir, nil
}

// rollBack converges back onto old after moving to cfg.Subnet failed with
// moveErr — typically Docker refusing the new network after Compose removed
// the old one, or the down itself failing. Only a refusal gets the Remedy of
// another subnet, which cures nothing else. It returns the stack directory when
// the stack is back up, and always an error. A missing stack image or a stack
// that could not be written is no network problem and would fail the rollback
// too, so either keeps its own error and Remedy.
func (r coreRun) rollBack(cfg config.Config, old string, moveErr error) (string, error) {
	if errors.As(moveErr, new(materializeError)) || imageMissing(r.stack, r.image) {
		return "", moveErr
	}
	want := cfg.Subnet
	cfg.Subnet = old
	reason, advice := "the stack could not converge onto "+want, ""
	if subnetRefused(moveErr) {
		reason = "Docker refused " + want + ": it overlaps another Docker network"
		advice = " Move the stack elsewhere.\nRemedy: proximo config subnet <cidr>"
	}
	dir, err := r.onto(cfg)
	if err != nil {
		return "", fmt.Errorf("%w\n\n%s, and converging the stack back onto %s failed too: %v\nthe stack is down.%s", moveErr, reason, old, err, advice)
	}
	return dir, fmt.Errorf("%w\n\n%s; the stack is back on %s.%s", moveErr, reason, old, advice)
}

// subnetRefused reports whether err is Compose failing because Docker refused
// the network's subnet. The text is ErrPoolOverlap in moby's
// daemon/libnetwork/ipamapi, which reaches the CLI as nothing but this line.
func subnetRefused(err error) bool {
	var ce composeError
	return errors.As(err, &ce) && strings.Contains(ce.stderr, "Pool overlaps with other one on this address space")
}

// stackQueryTimeout bounds each Docker question converge asks before it runs:
// a daemon that does not answer costs the notice or the network move, never
// the converge.
const stackQueryTimeout = 5 * time.Second

// stackNetwork is the Compose name of the Stack network.
const stackNetwork = stackProject + "_default"

// StackSubnet reads the Stack network's actual IPv4 subnet, "" when the
// network does not exist.
func StackSubnet(ctx context.Context) (string, error) {
	cli, err := newClient()
	if err != nil {
		return "", err
	}
	defer cli.Close()
	// The name filter matches substrings, so the exact name is picked here.
	res, err := cli.NetworkList(ctx, client.NetworkListOptions{
		Filters: make(client.Filters).Add("name", stackNetwork),
	})
	if err != nil {
		return "", err
	}
	for _, n := range res.Items {
		if n.Name != stackNetwork {
			continue
		}
		for _, c := range n.IPAM.Config {
			if c.Subnet.Addr().Is4() {
				return c.Subnet.String(), nil
			}
		}
	}
	return "", nil
}

// stackReader is everything a converge asks Docker. Like Composer it is bound
// only for execution, so the converge logic is testable with a fake.
type stackReader interface {
	// Subnet is the Stack network's actual IPv4 subnet, "" when the network
	// does not exist. An IPv6 one the daemon adds is not part of the decision
	// (docs/adr/0009).
	Subnet() (string, error)
	ObservabilityRunning() (bool, error)
	// OnEveryInterface reports whether the running stack publishes routed
	// traffic on an unspecified address; no stack, or no Docker, is false.
	OnEveryInterface() bool
	// ImagePresent reports whether the image is already on the host.
	ImagePresent(ref string) bool
}

// dockerStackReader is the production stackReader: it asks Docker.
type dockerStackReader struct{}

func (dockerStackReader) Subnet() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), stackQueryTimeout)
	defer cancel()
	return StackSubnet(ctx)
}

func (dockerStackReader) ObservabilityRunning() (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), stackQueryTimeout)
	defer cancel()
	cli, err := newClient()
	if err != nil {
		return false, err
	}
	defer cli.Close()
	res, err := cli.ContainerList(ctx, client.ContainerListOptions{
		Filters: make(client.Filters).Add("label", composeProjectLabel+"="+stackProject),
	})
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(res.Items, func(c container.Summary) bool {
		return slices.Contains(observabilityServices, c.Labels[ComposeServiceLabel])
	}), nil
}

func (dockerStackReader) OnEveryInterface() bool {
	ctx, cancel := context.WithTimeout(context.Background(), stackQueryTimeout)
	defer cancel()
	info, err := StackStatus(ctx)
	return err == nil && info.OnEveryInterface()
}

func (dockerStackReader) ImagePresent(ref string) bool {
	return exec.Command("docker", "image", "inspect", ref).Run() == nil
}

// imageMissing reports whether a published stack image is absent from the
// host: the state a failed pull leaves behind. A local build is never missing
// in that sense.
func imageMissing(stack stackReader, image string) bool {
	return image != devImage && !stack.ImagePresent(image)
}

// remedyFor adds an actionable next step to a failed converge when the stack
// image is not on the host — the state a failed pull leaves behind. It states
// only what it can check (the image is absent) and hands over a command whose
// own output names the cause: a tag that was never published, a package that is
// no longer public, or no route to the registry at all. Other services can fail
// the same converge, so it does not claim the pull is what broke.
//
// proximo prints the remedy and stops; it deliberately does NOT fall back to
// building the image on the host. That fallback fails on one network path and
// retries on a path that needs the same network, so it usually fails twice and
// ten times slower — and in the rare case it succeeds it leaves the developer
// running an image nobody else has, without knowing.
func remedyFor(stack stackReader, image string, err error) error {
	if !imageMissing(stack, image) {
		return err
	}
	return fmt.Errorf("%w\n\nthe stack image %s is not on this host.\nRemedy: docker pull %s",
		err, image, image)
}

// ConvergeObservability brings the stack up with the opt-in observability
// profile active. It runs the normal core converge, brings up the log viewer and
// metrics hub, runs the supplied bootstrap (which must write the agent env file
// once the hub is reachable), then brings up the metrics agent. Sequencing the
// agent after the bootstrap guarantees it never starts without its hub
// credentials (design D4). bootstrap may be nil (e.g. in tests).
func ConvergeObservability(out io.Writer, tld string, opts ConvergeOpts, bootstrap func(stackDir string) error) error {
	return convergeObservabilityWith(convergeDeps{defaultComposer, dockerStackReader{}, out}, tld, opts, bootstrap)
}

// convergeObservabilityWith is ConvergeObservability with its dependencies
// injected, so fakes can assert the staged command sequence without Docker.
// The default `up` carries no --profile flag (core only); only the hub and
// agent bring-ups activate the observability profile.
func convergeObservabilityWith(d convergeDeps, tld string, opts ConvergeOpts, bootstrap func(stackDir string) error) error {
	dir, err := convergeCore(d, tld, opts)
	if err != nil {
		return err
	}
	for _, args := range composeObservabilityHubCmds() {
		if err := d.compose.Compose(dir, args...); err != nil {
			return err
		}
	}
	if bootstrap != nil {
		if err := bootstrap(dir); err != nil {
			return err
		}
	}
	for _, args := range composeObservabilityAgentCmds() {
		if err := d.compose.Compose(dir, args...); err != nil {
			return err
		}
	}
	return nil
}

// composeObservabilityHubCmds brings up the hub-side observability services (log
// viewer + metrics hub) under the observability profile. The agent is deferred
// to composeObservabilityAgentCmds, after the bootstrap. The bring-up re-pulls so
// the pinned images pick up rebuilds.
func composeObservabilityHubCmds() [][]string {
	return [][]string{
		{"--profile", observabilityProfile, "up", "-d", "--pull", "always", svcDozzle, svcBeszel},
	}
}

// composeObservabilityAgentCmds brings up the metrics agent under the
// observability profile, once the bootstrap has written its env file.
func composeObservabilityAgentCmds() [][]string {
	return [][]string{
		{"--profile", observabilityProfile, "up", "-d", svcBeszelAgent},
	}
}

// semverTag matches a canonical release tag (vX.Y.Z, optionally pre-released):
// the only tag family the release pipeline publishes and never moves. A prefix
// match on purpose; internal/version's releaseVersion is the anchored test of
// whether a module version is a release.
var semverTag = regexp.MustCompile(`^v\d+\.\d+\.\d+`)

// isMobileRef reports whether an image ref can change under a fixed name, and
// so must be re-pulled on every converge. A digest pins bytes; a canonical
// release tag (vX.Y.Z) is published once and never moved. Everything else —
// main, sha-<short>, latest, an untagged ref, a locally built tag — is treated
// as mobile, because pulling too often only costs a manifest check while
// pulling too rarely runs stale code.
func isMobileRef(ref string) bool {
	if strings.Contains(ref, "@") {
		return false
	}
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i+1:], "/") {
		return true // untagged: docker resolves it to the mobile :latest
	}
	return !semverTag.MatchString(ref[i+1:])
}

// composeConvergeCmds returns the docker compose command(s) Converge runs, in
// order, for a given stack image ref and force flag.
//
// Traefik (and the observability images) are pinned to tags their upstreams
// move for patches, so they are refreshed on every converge however the stack
// image is pinned; failures are ignored so an offline host still converges from
// what it already has. The stack image itself follows the mobile/immutable
// asymmetry: a mobile ref (or --force) pulls always, a release tag pulls only
// when missing, since it can never have changed. --build is a no-op unless a
// PROXIMO_SRC override added a build section.
//
// A local build runs for one service first. Built together, the services export
// one tag at the same moment, and Compose 2.40 with buildx 0.30 (Ubuntu 24.04)
// fails the first build with "proximo:src already exists".
func composeConvergeCmds(image string, force bool) [][]string {
	pull := "missing"
	if force || isMobileRef(image) {
		pull = "always"
	}
	cmds := [][]string{{"pull", "--ignore-pull-failures", "traefik"}}
	if image == devImage {
		cmds = append(cmds, []string{"build", "dns"})
	}
	return append(cmds, []string{"up", "-d", "--build", "--pull", pull})
}

// Down stops and removes the whole stack — core services plus the opt-in
// observability dashboards — without touching host configuration. A plain
// `docker compose down` leaves profile-gated services running, so the
// observability and peer profiles must be enabled (and --remove-orphans added)
// for the dashboards and the peer services to be torn down with the core.
func Down() error {
	return downWith(defaultComposer)
}

// Purge is Down plus proximo's own stack images — the pinned version in use and
// every superseded one `update` deliberately left cached. `uninstall` reverses
// everything proximo put on the host, and those images are one of those things;
// a plain `down` keeps them, because stopping the stack must not make the next
// `up` re-download it.
//
// Third-party images (Traefik, the observability dashboards) are left alone:
// proximo did not author them, and a developer may well be sharing them with
// another project. That is why this is not `compose down --rmi all`.
func Purge() error {
	return purgeWith(defaultComposer)
}

// purgeWith is Purge with the Composer injected for testing.
func purgeWith(c Composer) error {
	if err := downWith(c); err != nil {
		return err
	}
	purgeImages()
	return nil
}

// purgeImages best-effort removes every proximo stack image on the host. A var
// so uninstall's wiring stays testable, and errors are ignored throughout: an
// image still referenced by something else is a reason to leave it, not to fail
// an uninstall that has already reversed the host.
var purgeImages = func() {
	// By ref, never by image ID: one build publishes several tags, so an ID can
	// be referenced more than once and `docker image rm <id>` refuses it.
	out, err := exec.Command("docker", "image", "ls",
		"--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference="+imageRepo).Output()
	if err != nil {
		return
	}
	refs := []string{devImage}
	for _, ref := range strings.Fields(string(out)) {
		if !strings.Contains(ref, "<none>") {
			refs = append(refs, ref)
		}
	}
	for _, ref := range refs {
		_ = exec.Command("docker", "image", "rm", ref).Run()
	}
}

// downWith is Down with the Composer injected so a fake can assert the issued
// teardown command without Docker.
func downWith(c Composer) error {
	dir, err := StackDir()
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(filepath.Join(dir, "docker-compose.yml")); statErr != nil {
		// Nothing materialized; nothing to tear down.
		return nil
	}
	// Both profiles, or their services outlive the core stack.
	err = c.Compose(dir, "--profile", observabilityProfile, "--profile", peerProfile, "down", "--remove-orphans")
	emptyInventory()
	return err
}

// emptyInventory says the stack serves nothing, after a down. The stopping
// watcher says it first; this covers one that was already gone. It runs even
// when compose failed — a watcher still running refills the file within a pass
// — and it is best-effort: a directory a consumer's bind mount created as root
// must not fail a down that did stop the stack. A var so down stays testable
// without a home directory.
var emptyInventory = func() {
	dir, err := config.InventoryDir()
	if err != nil || os.MkdirAll(dir, 0o755) != nil {
		return
	}
	_, _ = WriteInventory(dir, NewInventory(nil))
}

// DownObservability stops and removes only the opt-in observability services,
// leaving the core stack running. It is the scoped counterpart to Down behind
// `proximo down --observability`.
func DownObservability() error {
	return downObservabilityWith(defaultComposer)
}

// downObservabilityWith is DownObservability with the Composer injected for
// testing. `rm -s -f` stops then force-removes just the observability services;
// the profile flag is required to address the profile-gated services.
func downObservabilityWith(c Composer) error {
	dir, err := StackDir()
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(filepath.Join(dir, "docker-compose.yml")); statErr != nil {
		// Nothing materialized; nothing to tear down.
		return nil
	}
	return c.Compose(dir, append([]string{"--profile", observabilityProfile, "rm", "-s", "-f"}, observabilityServices...)...)
}
