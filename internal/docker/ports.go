package docker

import (
	"context"
	"slices"
	"strconv"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Host port ownership. Which container publishes a host port is not a routing
// question, so it lives beside routes rather than inside them.

// PortOwner is the container publishing a loopback port, and whether it is one of
// proximo's own — which is the difference between a healthy machine and a
// contested port.
type PortOwner struct {
	Container string
	Stack     bool
}

// LoopbackPorts maps each port published on the loopback, keyed by PortKey, to
// the container publishing it. A port on every interface counts; one on another
// address alone does not, because it leaves the loopback free: the peer services
// on the mesh address, or a stranger on a LAN one. A Check asks who holds a port rather than whether it
// is free: a healthy machine has :443 bound, by proximo.
//
// Docker is asked rather than inferred from a failed bind, because a bind is
// not a reliable answer everywhere: on BSD (macOS) SO_REUSEADDR lets a
// loopback-specific bind succeed while another process holds the wildcard
// address, which is exactly how Docker publishes :80 and :443.
func LoopbackPorts(ctx context.Context) (map[string]PortOwner, error) {
	cs, err := listContainers(ctx)
	if err != nil {
		return nil, err
	}
	return portOwners(cs), nil
}

// PeerPublished reports whether svc is running and publishes its port on
// address. LoopbackPorts cannot say: it leaves the mesh address out.
func PeerPublished(ctx context.Context, svc PeerService, address string) (bool, error) {
	cs, err := listContainers(ctx)
	if err != nil {
		return false, err
	}
	return peerPublished(cs, svc, address), nil
}

// listContainers is Docker's default list, the containers that are not stopped.
func listContainers(ctx context.Context) ([]container.Summary, error) {
	cli, err := newClient()
	if err != nil {
		return nil, err
	}
	defer cli.Close()

	res, err := cli.ContainerList(ctx, client.ContainerListOptions{})
	return res.Items, err
}

func peerPublished(cs []container.Summary, svc PeerService, address string) bool {
	return slices.ContainsFunc(cs, func(c container.Summary) bool {
		// The list also holds paused and restarting containers.
		return c.Labels[RoleLabel] == svc.Role && c.State == container.StateRunning &&
			slices.ContainsFunc(c.Ports, func(p container.PortSummary) bool {
				return p.IP.String() == address && int(p.PublicPort) == svc.Port && p.Type == svc.Proto
			})
	})
}

// PortKey is the map key LoopbackPorts uses, e.g. "443/tcp".
func PortKey(port int, proto string) string {
	return strconv.Itoa(port) + "/" + proto
}

func portOwners(cs []container.Summary) map[string]PortOwner {
	owners := make(map[string]PortOwner)
	for _, c := range cs {
		_, isStack := c.Labels[RoleLabel]
		for _, p := range c.Ports {
			if p.PublicPort == 0 {
				continue
			}
			if p.IP.IsValid() && !p.IP.IsLoopback() && !p.IP.IsUnspecified() {
				continue
			}
			// Two containers can still claim one port, 127.0.0.1 and [::] for
			// one, so the stack's claim is never overwritten by a stranger's.
			k := PortKey(int(p.PublicPort), p.Type)
			if owners[k].Stack && !isStack {
				continue
			}
			owners[k] = PortOwner{Container: primaryName(c), Stack: isStack}
		}
	}
	return owners
}
