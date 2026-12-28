package docker

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/tls"
)

// materializeStack materializes the stack from the saved configuration.
func materializeStack(tld, certDir, image string) (string, error) {
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	return materialize(tld, certDir, image, cfg)
}

// TestReplaceSentinels covers the pure substitution lifted out of materialize:
// __TLD__, __DNSPORT__, and __DATADIR__ are replaced, and content with no
// sentinel passes through unchanged.
func TestReplaceSentinels(t *testing.T) {
	got := string(replaceSentinels([]byte("host: app.__TLD__\nport: __DNSPORT__\ndata: __DATADIR__/traefik\n"), "test", 5354, "/home/u/.proximo/data"))
	want := "host: app.test\nport: 5354\ndata: /home/u/.proximo/data/traefik\n"
	if got != want {
		t.Errorf("replaceSentinels = %q, want %q", got, want)
	}

	// Both sentinels may appear more than once.
	multi := string(replaceSentinels([]byte("__TLD__ __TLD__ __DNSPORT__"), "dev", 99, "/d"))
	if multi != "dev dev 99" {
		t.Errorf("repeated sentinels = %q, want %q", multi, "dev dev 99")
	}

	// No sentinel: passthrough, byte-identical.
	plain := []byte("nothing to replace here")
	if out := replaceSentinels(plain, "test", 5354, "/d"); string(out) != string(plain) {
		t.Errorf("passthrough = %q, want %q", out, plain)
	}
}

// TestMaterializeBindMounts asserts the materialized compose carries the
// absolute host data-dir bind mount (no unreplaced __DATADIR__ sentinel) and no
// longer declares a top-level named volumes block, and that materialize creates
// the data/traefik bind-mount source.
func TestMaterializeBindMounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	dir, err := materializeStack("test", "", "ghcr.io/filippolmt/proximo:v0.1.0")
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	composeBytes, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil {
		t.Fatalf("read compose: %v", err)
	}
	yaml := string(composeBytes)

	dataDir := filepath.Join(home, ".proximo", "data")
	wantMount := filepath.Join(dataDir, "traefik") + ":/etc/traefik/dynamic"
	if !strings.Contains(yaml, wantMount) {
		t.Errorf("compose missing bind mount %q:\n%s", wantMount, yaml)
	}
	if strings.Contains(yaml, dataDirSentinel) {
		t.Errorf("compose still contains unreplaced %s:\n%s", dataDirSentinel, yaml)
	}
	// A top-level (column-0) "volumes:" block must no longer be declared; the
	// service-level volumes: keys are indented and so don't match.
	for line := range strings.SplitSeq(yaml, "\n") {
		if line == "volumes:" {
			t.Errorf("compose still declares a top-level named volumes block:\n%s", yaml)
		}
	}
	if fi, err := os.Stat(filepath.Join(dataDir, "traefik")); err != nil || !fi.IsDir() {
		t.Errorf("materialize did not create data/traefik: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dataDir, "beszel")); err != nil || !fi.IsDir() {
		t.Errorf("materialize did not create data/beszel: %v", err)
	}
}

// recordComposer is a fake Composer that records the compose commands it is
// asked to run, so Converge's sequencing is verifiable without Docker.
type failComposer struct{}

func (failComposer) Compose(string, ...string) error { return errors.New("compose down failed") }

// recordComposer records every compose command and panics on one that names a
// service the Compose file in dir does not define — the command real Compose
// refuses outright. A panic, not an error: converge turns some compose errors
// into warnings, and a returned error would pass the test that should fail.
type recordComposer struct{ cmds [][]string }

func (r *recordComposer) Compose(dir string, args ...string) error {
	r.cmds = append(r.cmds, append([]string(nil), args...))
	if err := undefinedService(dir, args); err != nil {
		panic(fmt.Sprintf("compose %v: %v", args, err))
	}
	return nil
}

// undefinedService returns Compose's own error for the first service args
// names that the Compose file in dir lacks. Without a file there is nothing to
// check against.
func undefinedService(dir string, args []string) error {
	data, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil {
		return nil
	}
	defined := composeServices(string(data))
	for _, name := range namedServices(args) {
		if !slices.Contains(defined, name) {
			return fmt.Errorf("no such service: %s", name)
		}
	}
	return nil
}

// composeServices lists the keys of the top-level services mapping.
func composeServices(file string) []string {
	var names []string
	in := false
	for _, line := range strings.Split(file, "\n") {
		switch {
		case line == "services:":
			in = true
		case line != "" && line[0] != ' ' && line[0] != '#':
			in = false
		case in && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":"):
			names = append(names, strings.TrimSuffix(strings.TrimSpace(line), ":"))
		}
	}
	return names
}

// namedServices returns the services a compose command names: the
// positional arguments after a subcommand that takes them.
func namedServices(args []string) []string {
	// Before the subcommand -f is --file; after it, rm's -f is --force. Only
	// the value-taking flags of each side swallow the next argument.
	global := map[string]bool{"--profile": true, "-f": true, "--file": true, "-p": true, "--project-name": true, "--env-file": true}
	local := map[string]bool{"--pull": true}
	takesServices := map[string]bool{"up": true, "rm": true, "pull": true, "build": true, "start": true, "stop": true, "restart": true, "create": true}
	var sub string
	var names []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case sub == "" && global[a], sub != "" && local[a]:
			i++
		case strings.HasPrefix(a, "-"):
		case sub == "":
			sub = a
		case takesServices[sub]:
			names = append(names, a)
		}
	}
	return names
}

func TestRecordComposerRefusesAnUndefinedService(t *testing.T) {
	dir := t.TempDir()
	file := "name: proximo\nservices:\n  traefik:\n    image: x\n  peer-dns:\n    profiles: [peer]\nnetworks:\n  default:\n"
	if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(file), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := undefinedService(dir, []string{"--profile", "peer", "rm", "-s", "-f", "peer-dns"}); err != nil {
		t.Errorf("a defined service refused: %v", err)
	}
	if err := undefinedService(dir, []string{"up", "-d", "--build", "--pull", "missing"}); err != nil {
		t.Errorf("a flag value read as a service: %v", err)
	}
	if err := undefinedService(dir, []string{"--profile", "peer", "rm", "-s", "-f", "peer-dns", "peer-relay"}); err == nil || err.Error() != "no such service: peer-relay" {
		t.Errorf("an undefined service = %v, want no such service: peer-relay", err)
	}
	// networks.default is not a service.
	if err := undefinedService(dir, []string{"up", "-d", "default"}); err == nil {
		t.Error("a network key read as a service")
	}
	defer func() {
		if recover() == nil {
			t.Error("recordComposer ran a command naming an undefined service")
		}
	}()
	_ = (&recordComposer{}).Compose(dir, "--profile", "peer", "rm", "-s", "-f", "peer-relay")
}

// TestConvergeRunsCommandSequence asserts convergeWith issues exactly the
// command sequence composeConvergeCmds produces — for an immutable tag (cache
// reused), a mobile ref (cache busted), and Force on a tag — so execution
// faithfully follows the pure, tested decision.
func TestConvergeRunsCommandSequence(t *testing.T) {
	equalCmds := func(a, b [][]string) bool {
		return slices.EqualFunc(a, b, slices.Equal[[]string])
	}
	cases := []struct {
		name  string
		image string
		force bool
	}{
		{"release tag pulls only when missing", "ghcr.io/filippolmt/proximo:v0.1.0", false},
		{"mobile ref pulls always", "ghcr.io/filippolmt/proximo:main", false},
		{"force on a tag pulls always", "ghcr.io/filippolmt/proximo:v0.1.0", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			c := &recordComposer{}
			if err := convergeWith(convergeDeps{c, fakeStackReader{}, io.Discard}, "test", ConvergeOpts{Force: tc.force, Image: tc.image}); err != nil {
				t.Fatalf("convergeWith: %v", err)
			}
			want := composeConvergeCmds(tc.image, tc.force)
			if !equalCmds(c.cmds, want) {
				t.Errorf("convergeWith ran %v, want %v", c.cmds, want)
			}
		})
	}
}

// TestConvergeWritesImageEnv asserts the ref a converge runs is the one written
// into the materialized .env — the sticky store that survives a boot-time
// container restart — and that an empty ConvergeOpts.Image falls back to the
// version-pinned canonical ref rather than to nothing.
func TestConvergeWritesImageEnv(t *testing.T) {
	for _, tc := range []struct{ name, give, src, want string }{
		{"override is written verbatim", "ghcr.io/other/proximo:v9", "", "ghcr.io/other/proximo:v9"},
		{"no override pins the CLI version", "", "", CanonicalImage()},
		// A PROXIMO_SRC checkout is built, not pulled — and must be declared as
		// what it is, or the stack runs one image and labels another.
		{"PROXIMO_SRC declares the local image", "", "/checkout", devImage},
		// An explicit --image wins over PROXIMO_SRC.
		{"--image wins over PROXIMO_SRC", "ghcr.io/other/proximo:v9", "/checkout", "ghcr.io/other/proximo:v9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("PROXIMO_SRC", tc.src)
			if err := convergeWith(convergeDeps{&recordComposer{}, fakeStackReader{}, io.Discard}, "test", ConvergeOpts{Image: tc.give}); err != nil {
				t.Fatalf("convergeWith: %v", err)
			}
			got, err := envImage()
			if err != nil {
				t.Fatalf("envImage: %v", err)
			}
			if got != tc.want {
				t.Errorf("envImage = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDevOverridePointsAtLocalSource asserts PROXIMO_SRC redirects all three Go
// services to one locally built image (never a ghcr ref, which could be pushed
// or pulled by accident), and that clearing PROXIMO_SRC removes the override so
// the published image is used again.
func TestDevOverridePointsAtLocalSource(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	src := t.TempDir()
	t.Setenv("PROXIMO_SRC", src)

	dir, err := materializeStack("test", "", ConvergeOpts{}.EffectiveImage())
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	overridePath := filepath.Join(dir, "docker-compose.override.yml")
	data, err := os.ReadFile(overridePath)
	if err != nil {
		t.Fatalf("read override: %v", err)
	}
	override := string(data)
	for _, want := range []string{"  dns:", "  watcher:", "  inspector:",
		"context: " + src, "dockerfile: " + dockerfile} {
		if !strings.Contains(override, want) {
			t.Errorf("dev override missing %q:\n%s", want, override)
		}
	}
	if strings.Contains(override, imageRepo) {
		t.Errorf("dev override must not name the published repo:\n%s", override)
	}
	if n := strings.Count(override, "build:"); n != 3 {
		t.Errorf("dev override builds %d services, want 3:\n%s", n, override)
	}
	// Every build arg is quoted: an unquoted RFC 3339 date is a YAML timestamp,
	// and compose hands it back re-serialized with spaces, which splits the -X
	// linker flag it is interpolated into.
	for _, arg := range []string{"VERSION", "COMMIT", "DATE"} {
		if !strings.Contains(override, arg+`: "`) {
			t.Errorf("dev override does not quote the %s build arg:\n%s", arg, override)
		}
	}
	// The label the services stamp must name what they actually run.
	if got, err := envImage(); err != nil || got != devImage {
		t.Errorf("envImage = %q (err %v), want %q", got, err, devImage)
	}

	// An explicit --image wins over PROXIMO_SRC: nothing may rebuild over the
	// ref the developer named.
	if _, err := materializeStack("test", "", "ghcr.io/other/proximo:v9"); err != nil {
		t.Fatalf("materialize with --image: %v", err)
	}
	if _, err := os.Stat(overridePath); !os.IsNotExist(err) {
		t.Errorf("--image did not disable the PROXIMO_SRC build: %v", err)
	}

	t.Setenv("PROXIMO_SRC", "")
	if _, err := materializeStack("test", "", CanonicalImage()); err != nil {
		t.Fatalf("materialize without PROXIMO_SRC: %v", err)
	}
	if _, err := os.Stat(overridePath); !os.IsNotExist(err) {
		t.Errorf("stale dev override left behind: %v", err)
	}
}

func TestImageRef(t *testing.T) {
	cases := map[string]string{
		// Released binaries carry a bare semver (GoReleaser drops the "v"); the
		// published tag has it, so it is restored here.
		"0.1.0":     imageRepo + ":v0.1.0",
		"1.2.3":     imageRepo + ":v1.2.3",
		"0.1.0-rc1": imageRepo + ":v0.1.0-rc1",
		// Already-canonical refs are left untouched.
		"v0.1.0": imageRepo + ":v0.1.0",
		// Local/dev builds fall back to the branch tag the main pipeline pushes.
		"dev": imageRepo + ":main",
		"":    imageRepo + ":main",
	}
	for in, want := range cases {
		if got := imageRef(in); got != want {
			t.Errorf("imageRef(%q) = %q, want %q", in, got, want)
		}
	}
	// :latest is published for a human browsing the package page; proximo never
	// pins itself to it, because a floating tag is exactly the skew this design
	// exists to prevent.
	for _, v := range []string{"", "dev", "0.1.0", "v1.2.3"} {
		if got := imageRef(v); strings.HasSuffix(got, ":latest") {
			t.Errorf("imageRef(%q) = %q, must never pin :latest", v, got)
		}
	}
}

func TestIsMobileRef(t *testing.T) {
	mobile := []string{
		imageRepo + ":main",
		imageRepo + ":sha-abc1234",
		imageRepo + ":latest",
		imageRepo,     // untagged: docker resolves it to :latest
		"proximo:src", // a locally built image is rebuilt under a fixed name
		"",
	}
	for _, ref := range mobile {
		if !isMobileRef(ref) {
			t.Errorf("isMobileRef(%q) = false, want true", ref)
		}
	}
	immutable := []string{
		imageRepo + ":v0.1.0",
		imageRepo + ":v1.2.3",
		imageRepo + ":v0.1.0-rc1",
		imageRepo + "@sha256:0123456789abcdef",
		"registry.local:5000/proximo:v1.2.3",
	}
	for _, ref := range immutable {
		if isMobileRef(ref) {
			t.Errorf("isMobileRef(%q) = true, want false", ref)
		}
	}
	// A registry port must not be mistaken for a tag.
	if !isMobileRef("registry.local:5000/proximo") {
		t.Error("isMobileRef on an untagged ref with a registry port = false, want true")
	}
}

// TestLocalBuildRunsOnceBeforeUp: a local-source converge builds one service
// before the bring-up that names them all; a published image is never built.
func TestLocalBuildRunsOnceBeforeUp(t *testing.T) {
	cmds := composeConvergeCmds(devImage, false)
	if got, want := cmds[len(cmds)-2], []string{"build", "dns"}; !slices.Equal(got, want) {
		t.Errorf("before the bring-up ran %v, want %v", got, want)
	}
	for _, args := range composeConvergeCmds(CanonicalImage(), true) {
		if args[0] == "build" {
			t.Errorf("a published image is built: %v", args)
		}
	}
}

func TestComposeConvergeCmds(t *testing.T) {
	upPullPolicy := func(cmds [][]string) string {
		up := cmds[len(cmds)-1]
		if up[0] != "up" {
			t.Fatalf("last command is %v, want the bring-up", up)
		}
		i := slices.Index(up, "--pull")
		if i < 0 || i+1 >= len(up) {
			t.Fatalf("bring-up has no --pull policy: %v", up)
		}
		return up[i+1]
	}

	tests := []struct {
		name     string
		image    string
		force    bool
		wantPull string
	}{
		// A release tag is published once and never moved, so a cached copy is
		// necessarily current.
		{"release tag pulls only when missing", imageRepo + ":v0.1.0", false, "missing"},
		{"mobile ref pulls always", imageRepo + ":main", false, "always"},
		{"empty ref pulls always", "", false, "always"},
		{"force on a tag pulls always", imageRepo + ":v0.1.0", true, "always"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmds := composeConvergeCmds(tt.image, tt.force)
			if got := upPullPolicy(cmds); got != tt.wantPull {
				t.Errorf("composeConvergeCmds(%q, %v) pull policy = %q, want %q",
					tt.image, tt.force, got, tt.wantPull)
			}
			// Traefik is pinned to a tag its upstream moves for patches, so it is
			// refreshed on every converge however the stack image is pinned — and
			// best-effort, so an offline host still converges from cache.
			pull := cmds[0]
			for _, want := range []string{"pull", "--ignore-pull-failures", "traefik"} {
				if !slices.Contains(pull, want) {
					t.Errorf("first command %v missing %q", pull, want)
				}
			}
		})
	}
}

// TestComposeRunsThePublishedImage asserts the embedded compose no longer
// compiles Go on the host: each Go service names the image and picks its binary
// with an entrypoint, and the compose-level default matches the ref the CLI
// computes, so a missing .env cannot silently resolve to a different repo.
func TestComposeRunsThePublishedImage(t *testing.T) {
	raw, err := assets.ReadFile("assets/docker-compose.yml")
	if err != nil {
		t.Fatalf("read embedded compose: %v", err)
	}
	compose := string(raw)

	if strings.Contains(compose, "build:") {
		t.Errorf("compose still builds a service on the host:\n%s", compose)
	}
	if strings.Contains(compose, "PROXIMO_REF") {
		t.Error("compose still references the module ref PROXIMO_REF")
	}
	for _, bin := range []string{"dnsserver", "watcher", "inspector"} {
		if want := `entrypoint: ["/usr/local/bin/` + bin + `"]`; !strings.Contains(compose, want) {
			t.Errorf("compose missing %q", want)
		}
	}
	// One image for the core services (the peer services are appended only on a
	// machine that shares) — plus the label that records it, so a running
	// stack can never declare a ref it is not running.
	if n := strings.Count(compose, "image: *proximo-image"); n != 3 {
		t.Errorf("compose points %d services at the shared image anchor, want 3", n)
	}
	if n := strings.Count(compose, "proximo.image=${"+imageEnvKey); n != 3 {
		t.Errorf("compose stamps proximo.image on %d services, want 3", n)
	}
	// The asset must hold no second copy of the repo name: the compose-level
	// fallback is materialized from the CLI's own canonical ref.
	if strings.Contains(compose, imageRepo) {
		t.Errorf("compose hardcodes the image repo instead of using %s", imageSentinel)
	}
	if !strings.Contains(compose, "x-image: &proximo-image ${"+imageEnvKey+":-"+imageSentinel+"}") {
		t.Error("compose does not define the stack image ref in one place")
	}
}

// TestImageSentinelSubstituted asserts the compose-level fallback materializes
// to the ref this CLI pins itself to, so a stack brought up with a missing .env
// still runs the version the binary asks for rather than a stale hardcoded tag.
func TestImageSentinelSubstituted(t *testing.T) {
	raw, err := assets.ReadFile("assets/docker-compose.yml")
	if err != nil {
		t.Fatalf("read embedded compose: %v", err)
	}
	out := string(replaceSentinels(raw, "test", config.DNSPort, "/home/u/.proximo/data"))
	if strings.Contains(out, imageSentinel) {
		t.Errorf("sentinel %q left unsubstituted", imageSentinel)
	}
	if want := "${" + imageEnvKey + ":-" + CanonicalImage() + "}"; !strings.Contains(out, want) {
		t.Errorf("substituted compose missing %q", want)
	}
}

// TestObservabilitySentinelsInCompose substitutes the embedded compose asset for
// a given TLD and asserts the observability services come out with the right
// routing hosts, seeded email/auto-login, and loopback bootstrap port — and that
// no sentinel is left behind.
func TestObservabilitySentinelsInCompose(t *testing.T) {
	raw, err := assets.ReadFile("assets/docker-compose.yml")
	if err != nil {
		t.Fatalf("read embedded compose: %v", err)
	}
	out := string(replaceSentinels(raw, "example", config.DNSPort, "/home/u/.proximo/data"))

	wantContains := []string{
		"proximo.hosts=logs.example",
		"proximo.hosts=metrics.example",
		"proximo.port=8080",
		"proximo.port=8090",
		"USER_EMAIL: proximo@proximo.example",
		"AUTO_LOGIN: proximo@proximo.example",
		fmt.Sprintf("127.0.0.1:%d:8090", config.ObsHubPort),
		// The hop's read API is loopback-only; its proxy side is never published.
		fmt.Sprintf("127.0.0.1:%d:9001", config.InspectAPIPort),
		"proximo.role=inspector",
	}
	for _, want := range wantContains {
		if !strings.Contains(out, want) {
			t.Errorf("substituted compose missing %q", want)
		}
	}
	// Both dashboards opt into the HTTP->HTTPS redirect so http://logs|metrics
	// always lands on the CA-trusted https host.
	if n := strings.Count(out, "proximo.redirect=true"); n != 2 {
		t.Errorf("want proximo.redirect=true on both observability dashboards (x2), got %d", n)
	}
	for _, sentinel := range []string{tldSentinel, dnsPortSentinel, obsEmailSentinel, obsHubPortSentinel, inspectPortSentinel, imageSentinel} {
		if strings.Contains(out, sentinel) {
			t.Errorf("sentinel %q left unsubstituted", sentinel)
		}
	}
	// The observability services must not carry a proximo.role label, or the
	// watcher would exclude them from routing.
	if strings.Contains(out, "proximo.role=dozzle") || strings.Contains(out, "proximo.role=beszel") {
		t.Error("observability service must not have a proximo.role label")
	}
	// The hop must never publish its proxy port: only Traefik reaches it.
	if strings.Contains(out, ":9000\"") {
		t.Error("the hop's proxy port must not be published to the host")
	}
}

// TestObservabilityConvergeSequence asserts the staged bring-up: the core `up`
// carries no profile flag, the hub and agent bring-ups activate the observability
// profile, and the bootstrap runs between the hub and the agent so the agent
// never starts without its hub credentials.
func TestObservabilityConvergeSequence(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	c := &recordComposer{}
	bootstrapAt := -1
	bootstrap := func(_ string) error {
		bootstrapAt = len(c.cmds)
		return nil
	}
	if err := convergeObservabilityWith(convergeDeps{c, fakeStackReader{}, io.Discard}, "test", ConvergeOpts{}, bootstrap); err != nil {
		t.Fatalf("convergeObservabilityWith: %v", err)
	}

	if len(c.cmds) != 4 {
		t.Fatalf("ran %d commands, want 4 (traefik pull, core up, hub up, agent up): %v", len(c.cmds), c.cmds)
	}
	core, hub, agent := c.cmds[1], c.cmds[2], c.cmds[3]

	if slices.Contains(core, "--profile") {
		t.Errorf("core up activated a profile: %v", core)
	}
	if core[0] != "up" {
		t.Errorf("first command is %v, want core up", core)
	}
	for _, want := range []string{"--profile", observabilityProfile, svcDozzle, svcBeszel} {
		if !slices.Contains(hub, want) {
			t.Errorf("hub up missing %q: %v", want, hub)
		}
	}
	if slices.Contains(hub, svcBeszelAgent) {
		t.Errorf("hub up must not start the agent before bootstrap: %v", hub)
	}
	for _, want := range []string{"--profile", observabilityProfile, svcBeszelAgent} {
		if !slices.Contains(agent, want) {
			t.Errorf("agent up missing %q: %v", want, agent)
		}
	}
	if bootstrapAt != 3 {
		t.Errorf("bootstrap ran at index %d, want 3 (after core+hub, before agent)", bootstrapAt)
	}
}

// TestStackLogCaps asserts every stack container gets a small, rotated
// json-file log cap via the shared x-logging anchor, so container stdout/stderr
// the daemon retains cannot grow unbounded on the dev host.
func TestStackLogCaps(t *testing.T) {
	raw, err := assets.ReadFile("assets/docker-compose.yml")
	if err != nil {
		t.Fatalf("read embedded compose: %v", err)
	}
	compose := string(raw)
	for _, want := range []string{
		"x-logging: &proximo-logging",
		"driver: json-file",
		`max-size: "5m"`,
		`max-file: "3"`,
		"logging: *proximo-logging",
	} {
		if !strings.Contains(compose, want) {
			t.Errorf("compose missing log-cap config %q", want)
		}
	}
}

// TestDownEmptiesTheInventory: a stopped stack serves nothing, and its watcher
// is no longer there to say so — down does, or a consumer keeps pinning names
// nothing answers on.
func TestDownEmptiesTheInventory(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := materializeStack("test", "", "ghcr.io/filippolmt/proximo:v0.1.0"); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	dir, err := config.InventoryDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteInventory(dir, NewInventory([]Route{{Container: "a", Host: "a.test", URL: "https://a.test"}})); err != nil {
		t.Fatalf("WriteInventory into the materialized dir: %v", err)
	}
	// Even a failed compose down empties it: a watcher still running refills it
	// within one pass, and one that is gone cannot.
	if err := downWith(failComposer{}); err == nil {
		t.Fatal("downWith: want the compose error")
	}
	raw, err := os.ReadFile(filepath.Join(dir, InventoryFile))
	if err != nil || strings.TrimSpace(string(raw)) != "{\n  \"routes\": []\n}" {
		t.Fatalf("inventory after down = %q (%v), want an empty one", raw, err)
	}
}

// TestDownTearsDownEverything asserts a plain `down` enables the observability
// profile and removes orphans, so profile-gated dashboards are torn down with
// the core stack (a bare `docker compose down` leaves them running).
func TestDownTearsDownEverything(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := materializeStack("test", "", "ghcr.io/filippolmt/proximo:v0.1.0"); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	c := &recordComposer{}
	if err := downWith(c); err != nil {
		t.Fatalf("downWith: %v", err)
	}
	if len(c.cmds) != 1 {
		t.Fatalf("ran %d commands, want 1: %v", len(c.cmds), c.cmds)
	}
	for _, want := range []string{"--profile", observabilityProfile, peerProfile, "down", "--remove-orphans"} {
		if !slices.Contains(c.cmds[0], want) {
			t.Errorf("down cmd missing %q: %v", want, c.cmds[0])
		}
	}
}

// TestDownObservabilityScoped asserts `down --observability` removes only the
// observability services (stop + force-remove) and never runs a project-wide
// down that would stop the core stack.
func TestDownObservabilityScoped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := materializeStack("test", "", "ghcr.io/filippolmt/proximo:v0.1.0"); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	c := &recordComposer{}
	if err := downObservabilityWith(c); err != nil {
		t.Fatalf("downObservabilityWith: %v", err)
	}
	if len(c.cmds) != 1 {
		t.Fatalf("ran %d commands, want 1: %v", len(c.cmds), c.cmds)
	}
	got := c.cmds[0]
	for _, want := range []string{"--profile", observabilityProfile, "rm", svcDozzle, svcBeszel, svcBeszelAgent} {
		if !slices.Contains(got, want) {
			t.Errorf("down --observability cmd missing %q: %v", want, got)
		}
	}
	if slices.Contains(got, "down") {
		t.Errorf("scoped observability teardown must not run a project-wide down: %v", got)
	}
}

// TestPurgeRemovesImages asserts uninstall's teardown also removes proximo's
// own images, and that it does so without asking compose to delete the
// third-party ones a plain `down` leaves cached for the next `up`.
func TestPurgeRemovesImages(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err := materializeStack("test", "", CanonicalImage()); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	called := false
	orig := purgeImages
	purgeImages = func() { called = true }
	t.Cleanup(func() { purgeImages = orig })

	if err := purgeWith(&recordComposer{}); err != nil {
		t.Fatalf("purgeWith: %v", err)
	}
	if !called {
		t.Error("Purge did not remove the stack images")
	}

	// Third-party images (traefik, the dashboards) must survive: compose must
	// never be asked to remove every image the project references.
	c := &recordComposer{}
	if err := downWith(c); err != nil {
		t.Fatalf("downWith: %v", err)
	}
	if slices.Contains(c.cmds[0], "--rmi") {
		t.Errorf("teardown must not remove third-party images: %v", c.cmds[0])
	}
}

// errComposer is a Composer whose every command fails, so the converge error
// path can be exercised without Docker.
type errComposer struct{}

func (errComposer) Compose(string, ...string) error { return errors.New("pull access denied") }

// TestConvergeRemedyOnFailedPull asserts a converge that leaves the stack image
// absent reports the command that fixes it — and that it never invents a pull
// remedy for an image the host was supposed to build, or for a failure that has
// nothing to do with the image.
func TestConvergeRemedyOnFailedPull(t *testing.T) {
	const ref = "ghcr.io/filippolmt/proximo:v9.9.9"
	cases := []struct {
		name       string
		image      string
		present    bool
		wantRemedy bool
	}{
		{"image never landed", ref, false, true},
		{"image is there, the failure is something else", ref, true, false},
		{"a local build failure is not a pull failure", devImage, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("PROXIMO_SRC", "")

			err := convergeWith(convergeDeps{errComposer{}, fakeStackReader{noImage: !tc.present}, io.Discard}, "test", ConvergeOpts{Image: tc.image})
			if err == nil {
				t.Fatal("convergeWith on a failing composer returned nil")
			}
			if got := strings.Contains(err.Error(), "Remedy: docker pull "+tc.image); got != tc.wantRemedy {
				t.Errorf("remedy present = %v, want %v: %v", got, tc.wantRemedy, err)
			}
			if !strings.Contains(err.Error(), "pull access denied") {
				t.Errorf("remedy dropped the underlying error: %v", err)
			}
		})
	}
}

// TestTraefikRecordsAccessLogs asserts every route produces an Access record,
// not only the routes already under Inspection: JSON on stdout, where the
// compose logging anchor already bounds and rotates it. See
// docs/adr/0006-the-transcript-is-quoted-never-stored.md.
func TestTraefikRecordsAccessLogs(t *testing.T) {
	raw, err := assets.ReadFile("assets/traefik/traefik.yml")
	if err != nil {
		t.Fatalf("read embedded traefik.yml: %v", err)
	}
	cfg := string(raw)

	if !strings.Contains(cfg, "accessLog:") {
		t.Fatalf("traefik records no access log, so routes outside Inspection produce no Exchange:\n%s", cfg)
	}
	// JSON is how the CLI tells access lines apart from Traefik's own
	// operational lines: they share one stream.
	if !strings.Contains(cfg, "format: json") {
		t.Error("the access log is not JSON, so it cannot be told apart from Traefik's operational log")
	}
	// stdout, never a file: the container's log driver already bounds and
	// rotates the stream, and proximo persists nothing of its own.
	if strings.Contains(cfg, "filePath:") {
		t.Error("the access log is written to a file; it must go to stdout, which the compose logging anchor bounds")
	}
}

// TestAccessLogConfigured reads the config the running Traefik actually has
// mounted, not the copy on disk this CLI would materialize: a stack that
// predates the access log keeps running its own file until it is restarted, and
// that skew is exactly what the Check exists to report.
func TestAccessLogConfigured(t *testing.T) {
	const dst = "/etc/traefik/traefik.yml"
	files := map[string]string{
		"/data/new/traefik.yml": "log:\n  level: INFO\naccessLog:\n  format: json\n",
		"/data/old/traefik.yml": "log:\n  level: INFO\n",
	}
	read := func(path string) ([]byte, error) {
		b, ok := files[path]
		if !ok {
			return nil, fmt.Errorf("no such file: %s", path)
		}
		return []byte(b), nil
	}

	cases := map[string]struct {
		mounts  []container.MountPoint
		want    bool
		wantErr bool
	}{
		"records them": {
			mounts: []container.MountPoint{
				{Source: "/data/ca", Destination: "/ca"},
				{Source: "/data/new/traefik.yml", Destination: dst},
			},
			want: true,
		},
		"a stack that predates them": {
			mounts: []container.MountPoint{{Source: "/data/old/traefik.yml", Destination: dst}},
			want:   false,
		},
		// Not knowing is not the same as knowing it is off: an unreadable or
		// unmounted config must be an error the Check can report as such, never a
		// silent "no".
		"config not mounted":  {mounts: []container.MountPoint{{Source: "/data/ca", Destination: "/ca"}}, wantErr: true},
		"config not readable": {mounts: []container.MountPoint{{Source: "/data/gone/traefik.yml", Destination: dst}}, wantErr: true},
	}
	for name, tc := range cases {
		got, err := accessLogConfigured(tc.mounts, read)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: want an error, got %v", name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if got != tc.want {
			t.Errorf("%s: accessLogConfigured = %v, want %v", name, got, tc.want)
		}
	}
}

// envSpy is a command's standard output that notes, at every write, the stack
// image the .env still records and how many compose commands already ran.
type envSpy struct {
	bytes.Buffer
	c    *failingUps
	seen []string
	ran  int
}

func (s *envSpy) Write(p []byte) (int, error) {
	image, err := envImage()
	if err != nil {
		return 0, err
	}
	s.seen = append(s.seen, image)
	s.ran += len(s.c.cmds)
	return s.Buffer.Write(p)
}

// TestConvergeReportsAnImageChange pins that a converge which changes the stack
// image says so once, on the command's output, while the .env still records the
// ref being replaced and before any compose command runs. The refs are the
// ones the converge uses: naming the canonical one while a PROXIMO_SRC checkout
// starts a local image would announce one thing and run another.
func TestConvergeReportsAnImageChange(t *testing.T) {
	const prev = "ghcr.io/filippolmt/proximo:v0.0.1"
	core := func(c Composer, r stackReader, out io.Writer, opts ConvergeOpts) error {
		return convergeWith(convergeDeps{c, r, out}, "test", opts)
	}
	withObs := func(c Composer, r stackReader, out io.Writer, opts ConvergeOpts) error {
		return convergeObservabilityWith(convergeDeps{c, r, out}, "test", opts, nil)
	}
	for _, tc := range []struct {
		name     string
		converge func(Composer, stackReader, io.Writer, ConvergeOpts) error
		subnet   string // the network the stack is on, "" for none
		failUps  int
		opts     ConvergeOpts
		src      string
		want     string
	}{
		{name: "core", converge: core, opts: ConvergeOpts{Image: testImage}, want: testImage},
		{name: "observability", converge: withObs, opts: ConvergeOpts{Image: testImage}, want: testImage},
		{name: "a cleared override", converge: core, want: CanonicalImage()},
		{name: "a PROXIMO_SRC checkout", converge: core, src: "/checkout", want: devImage},
		{name: "subnet move", converge: core, subnet: "172.18.0.0/16", opts: ConvergeOpts{Image: testImage, Subnet: "10.9.0.0/24"}, want: testImage},
		{name: "subnet rollback", converge: core, subnet: "172.18.0.0/16", failUps: 1, opts: ConvergeOpts{Image: testImage, Subnet: "10.9.0.0/24"}, want: testImage},
		{name: "subnet rollback with observability", converge: withObs, subnet: "172.18.0.0/16", failUps: 1, opts: ConvergeOpts{Image: testImage, Subnet: "10.9.0.0/24"}, want: testImage},
		{name: "unchanged image", converge: core, opts: ConvergeOpts{Image: prev}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stack := stubStack(t, tc.subnet, false)
			t.Setenv("PROXIMO_SRC", tc.src)
			if _, err := materializeStack("test", "", prev); err != nil {
				t.Fatal(err)
			}
			c := &failingUps{n: tc.failUps}
			out := &envSpy{c: c}
			err := tc.converge(c, stack, out, tc.opts)
			if (err != nil) != (tc.failUps > 0) {
				t.Fatalf("converge = %v", err)
			}
			if tc.want == "" {
				if out.Len() != 0 {
					t.Errorf("output = %q, want nothing when the image is unchanged", out.String())
				}
				return
			}
			if want := "Stack image: " + tc.want + " (was " + prev + ").\n"; out.String() != want {
				t.Errorf("output = %q, want %q", out.String(), want)
			}
			if !slices.Equal(out.seen, []string{prev}) {
				t.Errorf(".env image at each write = %v, want one write while it still records %s", out.seen, prev)
			}
			if out.ran != 0 {
				t.Errorf("reported after %d compose commands, want before the first", out.ran)
			}
		})
	}
}

// A converge finds the CA itself: without it the watcher would run without TLS
// and nothing would say so.
func TestConvergeCopiesTheCA(t *testing.T) {
	stack := stubStack(t, "", false)
	certDir, err := tls.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "ca.pem"), []byte("the CA"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := convergeWith(convergeDeps{&recordComposer{}, stack, io.Discard}, "test", ConvergeOpts{Image: testImage}); err != nil {
		t.Fatal(err)
	}
	dir, err := StackDir()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "ca", "ca.pem")); err != nil || string(got) != "the CA" {
		t.Errorf("stack CA = %q (err %v), want the one in the certificate directory", got, err)
	}
}

// Prepare is where a command puts what must follow the image report but precede
// any change. A failure there leaves the stack exactly as it was.
func TestConvergePreparesBetweenTheReportAndTheChange(t *testing.T) {
	const prev = "ghcr.io/filippolmt/proximo:v0.0.1"
	for _, fail := range []error{nil, errors.New("not ready")} {
		stack := stubStack(t, "172.18.0.0/16", false)
		if _, err := materializeStack("test", "", prev); err != nil {
			t.Fatal(err)
		}
		c := &recordComposer{}
		out := &bytes.Buffer{}
		prepared := 0
		err := convergeWith(convergeDeps{c, stack, out}, "test", ConvergeOpts{
			Image:  testImage,
			Subnet: "10.9.0.0/24",
			Prepare: func() error {
				prepared++
				if !strings.Contains(out.String(), "Stack image: "+testImage) {
					t.Errorf("prepared before the image was reported: output = %q", out)
				}
				if image, err := envImage(); err != nil || image != prev {
					t.Errorf("prepared with .env at %q (err %v), want still %s", image, err, prev)
				}
				if len(c.cmds) != 0 {
					t.Errorf("prepared after compose ran %v", c.cmds)
				}
				return fail
			},
		})
		if !errors.Is(err, fail) || prepared != 1 {
			t.Fatalf("converge = %v after %d preparations, want %v after one", err, prepared, fail)
		}
		if fail == nil {
			continue
		}
		if image, err := envImage(); err != nil || image != prev || len(c.cmds) != 0 {
			t.Errorf("a failed preparation left .env at %q (err %v) and ran %v", image, err, c.cmds)
		}
	}
}

// Without the certificate directory the stack would come up with no CA, and
// HTTPS would be off with nothing said.
func TestConvergeStopsWithoutTheCertificateDirectory(t *testing.T) {
	stack := stubStack(t, "", false)
	certDir, err := tls.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(certDir); err != nil {
		t.Fatal(err)
	}
	// A file in its place cannot be opened as a directory, even by root.
	if err := os.WriteFile(certDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &recordComposer{}
	if err := convergeWith(convergeDeps{c, stack, io.Discard}, "test", ConvergeOpts{Image: testImage}); err == nil {
		t.Error("converged without a certificate directory")
	}
	if len(c.cmds) != 0 {
		t.Errorf("ran %v", c.cmds)
	}
}
