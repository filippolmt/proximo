package dns

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/platform"
)

// The gateway names of this machine's shared routes resolve to the loopback on
// this machine alone, ahead of whatever the mesh answers for their suffix: both
// macOS and systemd-resolved send a name to the resolver whose domain matches
// most of its labels, and these match all of them (docs/adr/0015).

// Vars so tests never read or write the host's.
var (
	resolverDirDarwin   = "/etc/resolver"
	gatewayDropInMarker = "# proximo: gateway names"
)

// requireResolved is swapped in tests.
var requireResolved = requireSystemdResolved

// gatewayDropIn holds every name on Linux. No TLD can name the same file:
// resolvedDropInPath starts with proximo-.
func gatewayDropIn() string { return filepath.Join(resolvedDropInDir, "proximo.gateway.conf") }

func gatewayFileDarwin() string {
	return fmt.Sprintf("%s\nnameserver 127.0.0.1\nport %d\n", gatewayDropInMarker, config.DNSPort)
}

func gatewayFileLinux(names []string) string {
	return fmt.Sprintf("%s\n[Resolve]\nDNS=127.0.0.1:%d\nDomains=~%s\n",
		gatewayDropInMarker, config.DNSPort, strings.Join(names, " ~"))
}

// GatewayNames lists the names the host resolver sends to proximo because
// SyncGateway configured them, sorted.
func GatewayNames() ([]string, error) {
	var names []string
	err := platform.Dispatch(
		func() (err error) { names, err = gatewayNamesDarwin(); return err },
		func() (err error) { names, err = gatewayNamesLinux(); return err },
	)
	return names, err
}

func gatewayNamesDarwin() ([]string, error) {
	entries, err := os.ReadDir(resolverDirDarwin)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		// Only a file written here: anyone may keep one of their own beside it.
		data, err := os.ReadFile(filepath.Join(resolverDirDarwin, e.Name()))
		if err == nil && string(data) == gatewayFileDarwin() {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func gatewayNamesLinux() ([]string, error) {
	data, err := os.ReadFile(gatewayDropIn())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for line := range strings.Lines(string(data)) {
		if domains, ok := strings.CutPrefix(strings.TrimSpace(line), "Domains="); ok {
			return slices.Sorted(strings.FieldsFuncSeq(domains, func(r rune) bool { return r == ' ' || r == '~' })), nil
		}
	}
	return nil, nil
}

// SyncGateway makes names the whole set the host resolver sends to proximo.
func SyncGateway(r platform.Runner, names []string) error {
	return platform.Dispatch(
		func() error { return syncGatewayDarwin(r, names) },
		func() error { return syncGatewayLinux(r, names) },
	)
}

func syncGatewayDarwin(r platform.Runner, names []string) error {
	installed, err := gatewayNamesDarwin()
	if err != nil {
		return err
	}
	for _, n := range installed {
		if !slices.Contains(names, n) {
			if err := r.RemoveFilePrivileged(filepath.Join(resolverDirDarwin, n)); err != nil {
				return err
			}
		}
	}
	for _, n := range names {
		if !slices.Contains(installed, n) {
			if err := r.WriteFilePrivileged(filepath.Join(resolverDirDarwin, n), []byte(gatewayFileDarwin()), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncGatewayLinux(r platform.Runner, names []string) error {
	prior, err := os.ReadFile(gatewayDropIn())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(names) == 0 && prior == nil {
		return nil
	}
	resolved := requireResolved()
	if len(names) == 0 {
		// Nothing to reload when systemd-resolved is not running, and never put
		// back: uninstall must be able to finish.
		if err := r.RemoveFilePrivileged(gatewayDropIn()); err != nil || resolved != nil {
			return err
		}
		return reloadResolved(r)
	}
	if resolved != nil {
		return resolved
	}
	// put writes the drop-in, or removes it when there was none.
	put := func(data []byte) error {
		if data == nil {
			return r.RemoveFilePrivileged(gatewayDropIn())
		}
		return r.WriteFilePrivileged(gatewayDropIn(), data, 0o644)
	}
	if err := put([]byte(gatewayFileLinux(names))); err != nil {
		return err
	}
	if err := reloadResolved(r); err != nil {
		// Put back, or the next sync would find the names in place and never
		// reload the systemd-resolved that does not know them.
		return errors.Join(err, put(prior))
	}
	return nil
}
