package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/filippolmt/proximo/internal/config"
)

// The materialized Compose file is assembled from an embedded asset and Go
// templates (the peer services), and the other tests read it as text. This one
// hands it to Compose itself, every profile enabled, so an indentation or key
// mistake fails here rather than at the first `proximo up` that reaches it.
// Skipped where the docker CLI is absent; `make test` runs in an image that
// has it (hack/test-image), and CI's go test runs on a host that has it.
func TestComposeAcceptsTheMaterializedFile(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found")
	}
	for _, sharing := range []bool{false, true} {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if sharing {
			savePeerDNSConfig(t)
		}
		dir, err := materializeStack("test", "", "ghcr.io/filippolmt/proximo:v0.1.0")
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("docker", "compose", "--project-directory", dir,
			"-f", filepath.Join(dir, "docker-compose.yml"),
			"--profile", peerProfile, "--profile", "observability", "config", "-q")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("sharing=%v: docker compose config: %v\n%s", sharing, err, out)
		}
	}
}

// Traefik reads its static configuration once, at startup, and Compose recreates
// a container only when its config hash moves. A build of the same version
// changes no other value the service carries, so the file's content has to.
func TestAChangedTraefikConfigRecreatesTraefik(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const image = "ghcr.io/filippolmt/proximo:v0.1.0"
	var dir string
	converge := func() string {
		t.Helper()
		var err error
		if dir, err = materializeStack("test", "", image); err != nil {
			t.Fatal(err)
		}
		return composeHash(t, dir, "traefik")
	}
	first := converge()
	if again := converge(); again != first {
		t.Errorf("an unchanged traefik.yml moved the hash: %s, then %s", first, again)
	}
	dns := composeHash(t, dir, "dns")
	yml := filepath.Join(dir, "traefik", "traefik.yml")
	if err := os.WriteFile(yml, append(mustRead(t, "assets/traefik/traefik.yml"), "# another build\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeEnv(dir, "test", image, config.Config{Subnet: "10.101.0.0/24"}); err != nil {
		t.Fatal(err)
	}
	if changed := composeHash(t, dir, "traefik"); changed == first {
		t.Error("a changed traefik.yml left the hash alone: Compose would keep the running Traefik")
	}
	if got := composeHash(t, dir, "dns"); got != dns {
		t.Error("a changed traefik.yml moved the hash of dns, which does not read it")
	}
}

// composeHash is the config hash Compose compares to decide on a recreate.
func composeHash(t *testing.T, dir, service string) string {
	t.Helper()
	out, err := exec.Command("docker", "compose", "--project-directory", dir,
		"-f", filepath.Join(dir, "docker-compose.yml"), "config", "--hash", service).Output()
	if err != nil {
		t.Fatalf("docker compose config --hash %s: %v", service, err)
	}
	return string(out)
}
