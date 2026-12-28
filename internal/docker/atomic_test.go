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

// TestAtomicWrite: atomicWrite produces correct content and mode, fully replaces
// an existing file, and leaves no temp file behind.
func TestAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.crt")

	if err := atomicWrite(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("atomicWrite: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "hello" {
		t.Errorf("content = %q, want hello", data)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0o600", st.Mode().Perm())
	}

	// Overwrite atomically: content is fully replaced (no torn/truncated leftover).
	if err := atomicWrite(path, []byte("world!!"), 0o644); err != nil {
		t.Fatalf("atomicWrite overwrite: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "world!!" {
		t.Errorf("content = %q, want world!!", data)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0o644", st.Mode().Perm())
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}
}

// TestAtomicWriteCleansTempOnError: a failed rename (target is a directory)
// must surface the error and remove the temp file, leaving the dir clean.
func TestAtomicWriteCleansTempOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "busy")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(path, []byte("data"), 0o644); err == nil {
		t.Fatal("expected error renaming a file over a directory")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(leftovers) != 0 {
		t.Errorf("temp file not cleaned on error: %v", leftovers)
	}
}
