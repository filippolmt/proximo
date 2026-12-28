package platform

import (
	"os"
	"path/filepath"
)

// AtomicWrite materializes data at path atomically: it writes a temp file in
// path's own directory (so the rename stays on one filesystem), Syncs and Closes
// it, Chmods to mode, then renames it over path. A concurrent reader (Traefik's
// file provider) therefore only ever sees the old complete file or the new
// complete file, never a torn write. The temp file is removed on any error,
// leaving the original untouched. The "*.tmp-*" name is the one
// internal/docker sweeps at startup, after a hard crash stranded one.
func AtomicWrite(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()

	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// os.CreateTemp makes the file 0600; Chmod sets the exact requested mode
	// (0644 cert / 0600 key) regardless of the process umask.
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	committed = true
	return nil
}
