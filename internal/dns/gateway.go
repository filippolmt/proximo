package dns

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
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

// gatewayDropIn holds every name on Linux. No TLD can name the same file:
// resolvedDropInPath starts with proximo-.
func gatewayDropIn() string { return filepath.Join(resolvedDropInDir, "proximo.gateway.conf") }

// The marker line carries the tail the names were derived with. Their own text
// cannot tell: a name of studio-01 also ends like one of a machine called 01.
func gatewayMarkerLine(tail string) string { return gatewayDropInMarker + " ending in " + tail }

func gatewayTailOf(data string) (tail string, ours bool) {
	line, _, _ := strings.Cut(data, "\n")
	rest, ours := strings.CutPrefix(line, gatewayDropInMarker)
	return strings.TrimPrefix(rest, " ending in "), ours
}

func gatewayFileDarwin(tail string) string {
	return fmt.Sprintf("%s\nnameserver 127.0.0.1\nport %d\n", gatewayMarkerLine(tail), config.DNSPort)
}

func gatewayFileLinux(names map[string]string) string {
	var tail string
	for _, tail = range names { // one machine, one tail
		break
	}
	return fmt.Sprintf("%s\n[Resolve]\nDNS=127.0.0.1:%d\nDomains=~%s\n",
		gatewayMarkerLine(tail), config.DNSPort, strings.Join(slices.Sorted(maps.Keys(names)), " ~"))
}

// GatewayNames is the names the host resolver sends to proximo because
// SyncGateway configured them, each with the tail (config.GatewayTail) it was
// derived with.
func GatewayNames() (map[string]string, error) {
	var names map[string]string
	err := platform.Dispatch(
		func() (err error) { names, err = gatewayNamesDarwin(); return err },
		func() (err error) { names, err = gatewayNamesLinux(); return err },
	)
	return names, err
}

func gatewayNamesDarwin() (map[string]string, error) {
	entries, err := os.ReadDir(resolverDirDarwin)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	names := map[string]string{}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(resolverDirDarwin, e.Name()))
		if err != nil {
			continue
		}
		// Only a file written here: anyone may keep one of their own beside it.
		if tail, ours := gatewayTailOf(string(data)); ours {
			names[e.Name()] = tail
		}
	}
	return names, nil
}

func gatewayNamesLinux() (map[string]string, error) {
	data, err := os.ReadFile(gatewayDropIn())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	tail, _ := gatewayTailOf(string(data))
	for line := range strings.Lines(string(data)) {
		if domains, ok := strings.CutPrefix(strings.TrimSpace(line), "Domains="); ok {
			for n := range strings.FieldsFuncSeq(domains, func(r rune) bool { return r == ' ' || r == '~' }) {
				names[n] = tail
			}
		}
	}
	return names, nil
}

// SyncGateway makes names, in the form GatewayNames returns them, the whole set
// the host resolver sends to proximo.
func SyncGateway(r platform.Runner, names map[string]string) error {
	return platform.Dispatch(
		func() error { return syncGatewayDarwin(r, names) },
		func() error { return syncGatewayLinux(r, names) },
	)
}

func syncGatewayDarwin(r platform.Runner, names map[string]string) error {
	installed, err := gatewayNamesDarwin()
	if err != nil {
		return err
	}
	for _, n := range slices.Sorted(maps.Keys(installed)) {
		if _, wanted := names[n]; !wanted {
			if err := r.RemoveFilePrivileged(filepath.Join(resolverDirDarwin, n)); err != nil {
				return err
			}
		}
	}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		if tail, there := installed[n]; !there || tail != names[n] {
			if err := r.WriteFilePrivileged(filepath.Join(resolverDirDarwin, n), []byte(gatewayFileDarwin(names[n])), 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func syncGatewayLinux(r platform.Runner, names map[string]string) error {
	prior, err := os.ReadFile(gatewayDropIn())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(names) == 0 && prior == nil {
		return nil
	}
	var next []byte
	if len(names) > 0 {
		if err := requireSystemdResolved(); err != nil {
			return err
		}
		next = []byte(gatewayFileLinux(names))
	}
	// put writes the drop-in, or removes it when there is nothing to hold.
	put := func(data []byte) error {
		if data == nil {
			return r.RemoveFilePrivileged(gatewayDropIn())
		}
		return r.WriteFilePrivileged(gatewayDropIn(), data, 0o644)
	}
	if err := put(next); err != nil {
		return err
	}
	if err := reloadResolved(r); err != nil {
		// Put back, or the next sync would find the names in place and never
		// reload the systemd-resolved that does not know them.
		return errors.Join(err, put(prior))
	}
	return nil
}
