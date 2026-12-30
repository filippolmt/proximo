package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/dns"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/tls"
)

// defaultRunner is the production privileged-exec runner the host commands use.
// Tests drive the step sequencer with a fake Runner instead.
var defaultRunner platform.Runner = platform.ExecRunner{}

// hostStep is one reversible host mutation. apply performs it; revert undoes it.
// applyMsg/revertMsg are the user-facing "==>" progress lines printed before the
// respective action (empty means the step is grouped under the previous line's
// banner, reproducing today's "system + NSS" trust grouping).
type hostStep struct {
	applyMsg  string
	revertMsg string
	apply     func() error // nil: not applied here, only reverted
	revert    func() error
	// inPlace reports that the host already had what apply sets up, so a failed
	// install leaves it: undoing it would break a working host. nil means never.
	inPlace func() bool
}

// hostSteps is the single source of truth for the host mutations install
// applies and uninstall reverses, in install order: CA, resolver, system trust,
// NSS trust, and the team root when one is configured or was trusted. The one
// mutation made elsewhere, by converge once the routes are known, is the gateway
// names: their step has no apply, and uninstall reverts it here. install
// applies the list forward; uninstall reverts it in reverse, so a mutation can
// never be applied without a matching reversal. Privileged exec is routed
// through r so the sequence is testable with a fake Runner. The team root step
// saves what it trusted in cfg itself.
func hostSteps(r platform.Runner, cfg *config.Config) []hostStep {
	tld := cfg.TLD
	hasCA := func() bool { return tls.CheckCA() == nil }
	steps := []hostStep{
		{
			applyMsg: "==> Generating local CA",
			apply:    func() error { _, _, err := tls.EnsureCA(); return err },
			revert:   func() error { return tls.Purge() },
			inPlace:  hasCA,
		},
		{
			applyMsg:  fmt.Sprintf("==> Configuring host resolver for .%s", tld),
			revertMsg: fmt.Sprintf("==> Removing host resolver for .%s", tld),
			apply:     func() error { return dns.ConfigureResolver(r, tld) },
			revert:    func() error { return dns.RemoveResolver(r, tld) },
			inPlace: func() bool {
				path, err := dns.ResolverPath(tld)
				if err != nil {
					return false
				}
				_, err = os.Stat(path)
				return err == nil
			},
		},
		{
			// The trust banner is split across the system+NSS pair so it prints
			// once on the way in (before the first apply) and once on the way out
			// (before the first revert, which in reverse order is NSS).
			applyMsg: "==> Installing CA trust (system + NSS)",
			apply:    func() error { return tls.InstallSystemTrust(r) },
			revert:   func() error { return tls.RemoveSystemTrust(r) },
			// Trusting a CA the host already had is worth keeping, trusted before
			// or not.
			inPlace: hasCA,
		},
		{
			revertMsg: "==> Removing CA trust (system + NSS)",
			apply:     func() error { return tls.InstallNSSTrust(r) },
			revert:    func() error { return tls.RemoveNSSTrust(r) },
		},
	}
	// None on a machine that never had a gateway.
	if names, err := dns.GatewayNames(); err == nil && len(names) > 0 {
		steps = append(steps, hostStep{
			revertMsg: "==> Removing the host resolver for the gateway names",
			revert:    func() error { return dns.SyncGateway(r, nil) },
		})
	}
	if cfg.TeamRoot == "" && cfg.TeamRootTrusted == "" {
		return steps
	}
	// A peer-side failure never fails the command that serves .test: the team
	// root warns and lets install finish, and uninstall go on to the local CA.
	step := hostStep{
		revertMsg: teamRootRevertMsg,
		apply: func() error {
			if cfg.TeamRoot == "" {
				return nil
			}
			if err := trustTeamRoot(r, cfg); err != nil {
				fmt.Fprintf(os.Stderr, "proximo: warning: the team root is not in every trust store: %v\n", err)
			}
			return nil
		},
		revert: func() error {
			if cfg.TeamRootTrusted == "" {
				return nil
			}
			if err := removeTeamRootTrust(r, cfg.TeamRootTrusted); err != nil {
				fmt.Fprintf(os.Stderr, "proximo: warning: the team root was not removed: %v\n", err)
			}
			return nil
		},
	}
	if cfg.TeamRoot != "" {
		step.applyMsg = teamRootApplyMsg
	}
	return append(steps, step)
}

// applySteps applies steps in order, printing each applyMsg first. When a step
// fails, the already-applied prefix is reverted in reverse (best-effort), except
// what the host had before, so a mid-install failure leaves the host in its
// pre-install state, and the original error is returned.
func applySteps(out io.Writer, steps []hostStep) error {
	// Asked before anything is applied: a step may create what a later one asks for.
	keep := make([]bool, len(steps))
	for i, s := range steps {
		keep[i] = s.apply == nil || s.inPlace != nil && s.inPlace()
	}
	for i, s := range steps {
		if s.apply == nil {
			continue
		}
		if s.applyMsg != "" {
			fmt.Fprintln(out, s.applyMsg)
		}
		if err := s.apply(); err != nil {
			for j := i - 1; j >= 0; j-- {
				if !keep[j] {
					_ = steps[j].revert()
				}
			}
			return err
		}
	}
	return nil
}

// revertSteps reverts steps in reverse order (full uninstall), printing each
// revertMsg first. It returns the first revert error, matching the prior
// uninstall's fail-fast behavior.
func revertSteps(out io.Writer, steps []hostStep) error {
	for i := len(steps) - 1; i >= 0; i-- {
		s := steps[i]
		if s.revertMsg != "" {
			fmt.Fprintln(out, s.revertMsg)
		}
		if err := s.revert(); err != nil {
			return err
		}
	}
	return nil
}
