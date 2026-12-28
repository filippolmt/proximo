package docker

import (
	"bytes"
	"os"
	"path/filepath"

	"github.com/filippolmt/proximo/internal/platform"
)

// writeFileIfChanged writes data to path only when the current content differs.
// The reconcile loop regenerates every dynamic-config file each pass (30s + on
// Docker events); skipping no-op writes spares Traefik's file-provider watcher
// spurious change events and config reloads. The write itself is atomic so the
// file provider never reloads against a half-written router/TLS file.
func writeFileIfChanged(path string, data []byte, perm os.FileMode) error {
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, data) {
		return nil
	}
	return platform.AtomicWrite(path, data, perm)
}

// cleanStrayTemps removes leftover platform.AtomicWrite temp files. A crash
// mid-write can strand a "*.tmp-*" file; Traefik ignores non-.crt/.yml files so a
// stray temp is inert, but sweeping them keeps the dynamic dir tidy.
func cleanStrayTemps(dirs ...string) {
	for _, dir := range dirs {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
		for _, p := range matches {
			_ = os.Remove(p)
		}
	}
}
