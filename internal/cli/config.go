package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"

	"github.com/filippolmt/proximo/internal/checks"
	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/tls"
	"github.com/spf13/cobra"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect and change proximo configuration",
	}
	cmd.AddCommand(newConfigTLDCmd())
	cmd.AddCommand(newConfigSubnetCmd())
	cmd.AddCommand(newConfigCAPathCmd())
	cmd.AddCommand(newConfigInventoryDirCmd())
	cmd.AddCommand(newConfigMachineCmd())
	cmd.AddCommand(newConfigPeerSuffixCmd())
	cmd.AddCommand(newConfigGatewaySuffixCmd())
	cmd.AddCommand(newConfigAddressCmd())
	cmd.AddCommand(newConfigTeamRootCmd())
	cmd.AddCommand(newConfigMeshRemedyCmd())
	cmd.AddCommand(newConfigCSRCmd())
	cmd.AddCommand(newConfigIntermediateCmd())
	cmd.AddCommand(newConfigUnsetCmd())
	return cmd
}

// The peer values are set one per subcommand — config csr can set two — and
// validated here — at the moment a person types them, never at reconcile and
// never as a refusal to start. What a machine can decide is refused; what it
// cannot is reported.

func newConfigMachineCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "machine <label>",
		Short: "Set this machine's label in its peer names",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := config.NormalizeMachine(args[0])
			if err != nil {
				return err
			}
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			warnIntermediate(cmd, m, cfg.PeerSuffix)
			return savePeerValue(cmd, "machine", m, func(c *config.Config) { c.Machine = m }, config.MachineRule)
		},
	}
}

func newConfigPeerSuffixCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "peer-suffix <suffix>",
		Short: "Set the suffix every peer name lives under",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Peek()
			if err != nil {
				return err
			}
			s, err := checkPeerSuffix(cmd.OutOrStdout(), args[0], cfg.TLD)
			if err != nil {
				return err
			}
			// The team root was judged against the old suffix. A report, not a
			// refusal: there is no other order in which to change both.
			if cfg.TeamRoot != "" {
				if _, err := checkTeamRoot(cfg.TeamRoot, s); err != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "%s%v\n    Remedy: proximo config team-root <path>\n", warnPrefix, err)
				}
			}
			warnIntermediate(cmd, cfg.Machine, s)
			return savePeerValue(cmd, "peer-suffix", s, func(c *config.Config) { c.PeerSuffix = s }, "")
		},
	}
}

func newConfigGatewaySuffixCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "gateway-suffix <suffix>",
		Short: "Set the suffix the team's gateway serves shared routes under",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := config.NormalizeGatewaySuffix(args[0])
			if err != nil {
				return err
			}
			cfg, err := config.Peek()
			if err != nil {
				return err
			}
			if err := checkOutsideTLD("gateway", s, cfg.TLD); err != nil {
				return err
			}
			// Saved before two dashes in a row were refused.
			if cfg.Machine != "" {
				if _, err := config.NormalizeMachine(cfg.Machine); err != nil {
					return fmt.Errorf("%w\n    Remedy: %s", err, docker.PeerValueCommand("machine"))
				}
			}
			return savePeerValue(cmd, "gateway-suffix", s, func(c *config.Config) { c.GatewaySuffix = s }, config.GatewayRule)
		},
	}
}

// checkPeerSuffix normalises raw, refuses a suffix this machine could never
// resolve, and warns on out about one nobody reserved.
func checkPeerSuffix(out io.Writer, raw, tld string) (string, error) {
	s, err := config.NormalizePeerSuffix(raw)
	if err != nil {
		return "", err
	}
	if w := config.PeerSuffixWarning(s); w != "" {
		fmt.Fprintf(out, "%s%s\n", warnPrefix, w)
	}
	return s, checkOutsideTLD("peer", s, tld)
}

// checkOutsideTLD refuses a suffix of the given kind under the TLD: proximo's own
// DNS answers every name there with 127.0.0.1, ahead of any nameserver the mesh
// configures.
func checkOutsideTLD(kind, suffix, tld string) error {
	if strings.HasSuffix("."+suffix, "."+tld) {
		return fmt.Errorf("%s suffix %q is under .%s: proximo answers every name under .%s on this machine, so none would reach a colleague", kind, suffix, tld, tld)
	}
	return nil
}

// interfaceAddrs is swapped in tests.
var interfaceAddrs = net.InterfaceAddrs

func newConfigAddressCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "address <ip>",
		Short: "Set the address proximo answers this machine's peer names with",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := config.ParseAddress(args[0])
			if err != nil {
				return err
			}
			warnAddress(cmd.OutOrStdout(), a)
			return savePeerValue(cmd, "address", a, func(c *config.Config) { c.Address = a }, config.AddressRule)
		},
	}
}

// warnAddress reports an address no interface holds. A report, never a refusal:
// a correct address is held by nothing whenever the mesh client is down.
func warnAddress(out io.Writer, a string) {
	if addrs, err := interfaceAddrs(); err == nil && !config.AddressHeld(a, addrs) {
		fmt.Fprintf(out, "%s%s is not held by any interface of this machine right now.\n", warnPrefix, a)
	}
}

func newConfigTeamRootCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "team-root <path>",
		Short: "Point proximo at the team root certificate",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if cfg.PeerSuffix == "" {
				return fmt.Errorf("the peer suffix is not set, so the team root's coverage cannot be judged\n    Remedy: proximo config peer-suffix <suffix>")
			}
			root, err := checkTeamRoot(args[0], cfg.PeerSuffix)
			if err != nil {
				return err
			}
			path, err := root.Store()
			if err != nil {
				return err
			}
			return savePeerValue(cmd, "team-root", path, func(c *config.Config) { c.TeamRoot = path }, "")
		},
	}
}

func readTeamRoot(path string) (tls.TeamRoot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return tls.TeamRoot{}, err
	}
	root, err := tls.ParseTeamRoot(data)
	if err != nil {
		return tls.TeamRoot{}, fmt.Errorf("team root %s: %w", path, err)
	}
	return root, nil
}

// checkTeamRoot returns the team root at path once it is judged against suffix.
func checkTeamRoot(path, suffix string) (tls.TeamRoot, error) {
	root, err := readTeamRoot(path)
	if err != nil {
		return tls.TeamRoot{}, err
	}
	if err := root.Validate(suffix); err != nil {
		return tls.TeamRoot{}, fmt.Errorf("team root %s: %w", path, err)
	}
	return root, nil
}

func newConfigMeshRemedyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mesh-remedy <command>",
		Short: "Set the command the mesh Check offers as its Remedy",
		Long: "Store, verbatim, the command the mesh Check offers when it fails —\n" +
			"typically the transport's own status command. proximo cannot judge a\n" +
			"transport's command, so nothing is validated.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r := args[0]
			return savePeerValue(cmd, "mesh-remedy", r, func(c *config.Config) { c.MeshRemedy = r }, "")
		},
	}
}

func newConfigCSRCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "csr [<label> <mesh-ip>]",
		Short: "Print the certificate signing request for this machine's intermediate",
		Long: "Print, on stdout and nothing else, the CSR a custodian signs into this\n" +
			"machine's intermediate. The machine key is created only if none exists\n" +
			"and never leaves the machine; run again, the same CSR is printed.\n\n" +
			"With a machine label and this machine's own address on the mesh, it sets\n" +
			"both first, as config machine and config address do, and says so on stderr.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 && len(args) != 2 {
				return fmt.Errorf("config csr takes the machine label and this machine's address on the mesh, or neither\n    Remedy: proximo config csr <label> <mesh-ip>")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 2 {
				return runConfigCSRSet(cmd, args[0], args[1])
			}
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if err := requirePeerValues(cfg, "machine", "peer-suffix"); err != nil {
				return err
			}
			csr, err := tls.MachineCSR(cfg.Machine, cfg.PeerSuffix)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(csr)
			return err
		},
	}
}

// runConfigCSRSet sets the machine label and the address, and prints the CSR.
// Everything is judged before the first change, and stdout carries the CSR
// alone.
func runConfigCSRSet(cmd *cobra.Command, label, ip string) error {
	machine, err := config.NormalizeMachine(label)
	if err != nil {
		return err
	}
	address, err := config.ParseAddress(ip)
	if err != nil {
		return err
	}
	// Peek, not Load: a refusal must not create the state home.
	cfg, err := config.Peek()
	if err != nil {
		return err
	}
	if err := requirePeerValues(cfg, "peer-suffix"); err != nil {
		return err
	}
	// With these values already set, doctor's Remedy for the same intermediate
	// is all that is left to do.
	remedy := "proximo config unset intermediate"
	if cfg.Machine == machine && cfg.Address == address {
		remedy = "proximo config csr"
	}
	installed, err := tls.Intermediate()
	if err != nil {
		return fmt.Errorf("the installed intermediate could not be read: %w\n    Remedy: %s", err, remedy)
	}
	if want := tls.MachineSubtree(machine, cfg.PeerSuffix); installed != nil && tls.IntermediateSubtree(installed) != want {
		return fmt.Errorf("the installed intermediate is constrained to %s, not %s\n    Remedy: %s",
			strings.Join(installed.PermittedDNSDomains, ", "), want, remedy)
	}
	// Before the save: a damaged machine key fails here.
	csr, err := tls.MachineCSR(machine, cfg.PeerSuffix)
	if err != nil {
		return err
	}
	cfg.Machine, cfg.Address = machine, address
	if err := savePeerConfig(cfg); err != nil {
		return err
	}
	errOut := cmd.ErrOrStderr()
	warnAddress(errOut, address)
	reportSaved(errOut, "machine", machine, config.MachineRule)
	reportSaved(errOut, "address", address, config.AddressRule)
	_, err = cmd.OutOrStdout().Write(csr)
	return err
}

func newConfigIntermediateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "intermediate <file>",
		Short: "Install the intermediate a custodian signed from this machine's CSR",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if err := requirePeerValues(cfg, "machine", "peer-suffix", "team-root"); err != nil {
				return err
			}
			// The root is judged again: the file may have changed since config
			// team-root accepted it, and the intermediate inherits its reach.
			if _, err := checkTeamRoot(cfg.TeamRoot, cfg.PeerSuffix); err != nil {
				return err
			}
			data, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			root, err := os.ReadFile(cfg.TeamRoot)
			if err != nil {
				return err
			}
			if err := tls.ValidateIntermediate(data, root, cfg.Machine, cfg.PeerSuffix); err != nil {
				return fmt.Errorf("intermediate %s: %w", args[0], err)
			}
			if err := tls.InstallIntermediate(data); err != nil {
				return err
			}
			if err := docker.SyncPeer(cfg); err != nil {
				return err
			}
			c, err := tls.Intermediate()
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Saved intermediate for %s, valid until %s\n",
				tls.MachineSubtree(cfg.Machine, cfg.PeerSuffix), c.NotAfter.Format("2006-01-02"))
			return nil
		},
	}
}

// unsetters return each peer value to its unconfigured state. The team root's
// trust anchor is not removed here — that needs sudo, and `uninstall` removes
// what was trusted — and the machine key is never removed: it is the one thing
// a new intermediate must match.
var unsetters = map[string]func(*config.Config){
	"machine":        func(c *config.Config) { c.Machine = "" },
	"peer-suffix":    func(c *config.Config) { c.PeerSuffix = "" },
	"gateway-suffix": func(c *config.Config) { c.GatewaySuffix = "" },
	"address":        func(c *config.Config) { c.Address = "" },
	"team-root":      func(c *config.Config) { c.TeamRoot = "" },
	"mesh-remedy":    func(c *config.Config) { c.MeshRemedy = "" },
}

func newConfigUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset <machine|peer-suffix|gateway-suffix|address|team-root|intermediate|mesh-remedy>",
		Short: "Return a peer-sharing value to its unconfigured state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			switch unset, ok := unsetters[name]; {
			case name == "intermediate":
				if err := tls.RemoveIntermediate(); err != nil {
					return err
				}
			case ok:
				unset(&cfg)
				if err := cfg.Save(); err != nil {
					return err
				}
			default:
				return fmt.Errorf("%q is not a peer-sharing value: machine, peer-suffix, gateway-suffix, address, team-root, intermediate or mesh-remedy", name)
			}
			if err := docker.SyncPeer(cfg); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Unset %s.\n", name)
			return nil
		},
	}
}

// requirePeerValues refuses, with a Remedy, when one of the named values is
// unset — the first missing one, in the order they are set.
func requirePeerValues(cfg config.Config, names ...string) error {
	missing := docker.ReadSharing(cfg).Missing
	for _, n := range names {
		if slices.Contains(missing, n) {
			return fmt.Errorf("%s is not configured\n    Remedy: %s", n, docker.PeerValueCommand(n))
		}
	}
	return nil
}

// warnIntermediate reports an installed intermediate that a new machine label
// or Peer suffix leaves behind: it is constrained to the old one.
func warnIntermediate(cmd *cobra.Command, machine, suffix string) {
	if old, ok := tls.IntermediateFor(machine, suffix); old != "" && !ok {
		fmt.Fprintf(cmd.OutOrStdout(), "%sthe installed intermediate is constrained to %s, so it no longer signs this machine's peer names.\n    Remedy: proximo config csr\n", warnPrefix, old)
	}
}

// savePeerConfig persists cfg. A materialized stack gets the change at once: its
// watcher re-reads the peer material every reconcile.
func savePeerConfig(cfg config.Config) error {
	if err := cfg.Save(); err != nil {
		return err
	}
	return docker.SyncPeer(cfg)
}

// savePeerValue persists one peer value and reports it.
func savePeerValue(cmd *cobra.Command, name, value string, set func(*config.Config), rule string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	set(&cfg)
	if err := savePeerConfig(cfg); err != nil {
		return err
	}
	reportSaved(cmd.OutOrStdout(), name, value, rule)
	return nil
}

// reportSaved says what was stored, followed by the rule a person has to apply
// when there is one.
func reportSaved(out io.Writer, name, value, rule string) {
	fmt.Fprintf(out, "Saved %s: %s\n", name, value)
	if rule != "" {
		fmt.Fprintln(out, rule)
	}
}

func newConfigCAPathCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ca-path",
		Short: "Print the path of the local CA certificate",
		Long: "Print the absolute path of proximo's local CA certificate (PEM).\n" +
			"The path is printed even when the file does not exist yet (proximo not\n" +
			"installed), so external tools can rely on it as a stable contract and\n" +
			"check existence themselves. The command is side-effect free: it never\n" +
			"creates directories on the host.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := tls.CACertLocation()
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), path)
			return nil
		},
	}
}

func newConfigInventoryDirCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "inventory-dir",
		Short: "Print the directory holding the effective-route inventory",
		Long: "Print the absolute path of the directory the watcher keeps routes.json in:\n" +
			"the `proximo status --json` document, kept current while the stack runs.\n" +
			"Mount the directory, not the file — the file is replaced by rename. Like\n" +
			"ca-path, the path is printed even when it does not exist yet, and the\n" +
			"command never creates directories on the host.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := config.InventoryDir()
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), path)
			return nil
		},
	}
}

// stackRunning and convergeStack are swapped in tests.
var (
	// No daemon runs no stack: the value only has to wait for the next up.
	// A daemon that answers but cannot list the stack is an error, never
	// "stopped", or the value would be saved without the move it declares.
	stackRunning = func(ctx context.Context) (bool, error) {
		if checks.DockerReachable(ctx) != nil {
			return false, nil
		}
		info, err := docker.StackStatus(ctx)
		return info.Running, err
	}
	convergeStack = docker.Converge
)

func newConfigSubnetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "subnet <cidr>",
		Short: "Move the stack network to another IPv4 subnet",
		Long: "Declare the IPv4 subnet the stack network occupies (default " + config.DefaultSubnet + ").\n" +
			"Move it when a container cannot reach an address the host can: the stack\n" +
			"network shadows a route the host already has. A running stack is moved\n" +
			"first, and the value is saved only if Docker accepts it; a stopped stack\n" +
			"takes it at the next `proximo up`.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			subnet, err := config.NormalizeSubnet(args[0])
			if err != nil {
				return err
			}
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			running, err := stackRunning(cmd.Context())
			if err != nil {
				return fmt.Errorf("could not read whether the stack runs, so the subnet is not saved: %w", err)
			}
			if running {
				if err := converge(cmd.Context(), out, cfg, docker.ConvergeOpts{Subnet: subnet}); err != nil {
					return err
				}
			}
			cfg.Subnet = subnet
			if err := cfg.Save(); err != nil {
				return err
			}
			if running {
				fmt.Fprintf(out, "Saved subnet: %s\n", subnet)
			} else {
				fmt.Fprintf(out, "Saved subnet: %s (it takes effect at the next proximo up)\n", subnet)
			}
			return nil
		},
	}
}

func newConfigTLDCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tld <tld>",
		Short: "Change the configured TLD and update resolver, certificate, and routing",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runConfigTLD(cmd, args[0])
		},
	}
}

func runConfigTLD(cmd *cobra.Command, raw string) error {
	out := cmd.OutOrStdout()
	newTLD, err := config.NormalizeTLD(raw)
	if err != nil {
		return err
	}
	// A TLD nobody reserved is served all the same — the choice is the user's —
	// but it is never served silently.
	if w := config.TLDWarning(newTLD); w != "" {
		fmt.Fprintf(out, "%s%s\n", warnPrefix, w)
	}

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	oldTLD := cfg.TLD
	if newTLD == oldTLD {
		fmt.Fprintf(out, "TLD is already .%s; nothing to change.\n", newTLD)
		return nil
	}

	for kind, suffix := range map[string]string{"peer": cfg.PeerSuffix, "gateway": cfg.GatewaySuffix} {
		if err := checkOutsideTLD(kind, suffix, newTLD); err != nil {
			return fmt.Errorf("%w\n    Remedy: proximo config unset %s-suffix", err, kind)
		}
	}

	if err := checks.DockerReachable(cmd.Context()); err != nil {
		return err
	}
	platform.SudoPrime("update the host resolver for the new TLD")

	fmt.Fprintf(out, "==> Switching TLD: .%s -> .%s\n", oldTLD, newTLD)
	if err := dns.RemoveResolver(defaultRunner, oldTLD); err != nil {
		return err
	}

	cfg.TLD = newTLD
	if err := cfg.Save(); err != nil {
		return err
	}

	if err := dns.ConfigureResolver(defaultRunner, newTLD); err != nil {
		return err
	}

	if err := converge(cmd.Context(), out, cfg, docker.ConvergeOpts{}); err != nil {
		return err
	}

	fmt.Fprintf(out, "Done. Route containers under .%s via their Traefik labels.\n", newTLD)
	return nil
}
