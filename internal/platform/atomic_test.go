package platform

import (
	"os"
	"path/filepath"
	"testing"
)

// TestAtomicWrite: AtomicWrite produces correct content and mode, fully replaces
// an existing file, and leaves no temp file behind.
func TestAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.crt")

	if err := AtomicWrite(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("AtomicWrite: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "hello" {
		t.Errorf("content = %q, want hello", data)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0o600", st.Mode().Perm())
	}

	// Overwrite atomically: content is fully replaced (no torn/truncated leftover).
	if err := AtomicWrite(path, []byte("world!!"), 0o644); err != nil {
		t.Fatalf("AtomicWrite overwrite: %v", err)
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
	if err := AtomicWrite(path, []byte("data"), 0o644); err == nil {
		t.Fatal("expected error renaming a file over a directory")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(leftovers) != 0 {
		t.Errorf("temp file not cleaned on error: %v", leftovers)
	}
}
