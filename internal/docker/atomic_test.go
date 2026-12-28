package docker

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWriteFileIfChanged: a same-content write is skipped (no touch — Traefik's
// file watcher must not see spurious change events on every resync), a changed
// write and a first write go through.
func TestWriteFileIfChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "route.yml")

	if err := writeFileIfChanged(path, []byte("v1"), 0o644); err != nil {
		t.Fatalf("first write: %v", err)
	}

	// Backdate the mtime, rewrite identical content: the file must not be touched.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if err := writeFileIfChanged(path, []byte("v1"), 0o644); err != nil {
		t.Fatalf("same-content write: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !st.ModTime().Equal(past) {
		t.Error("same-content write should not touch the file")
	}

	// Changed content goes through.
	if err := writeFileIfChanged(path, []byte("v2"), 0o644); err != nil {
		t.Fatalf("changed write: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "v2" {
		t.Errorf("content = %q, want v2", data)
	}
}
