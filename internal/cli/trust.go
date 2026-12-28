package cli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/platform"
	"github.com/filippolmt/proximo/internal/tls"
	"github.com/spf13/cobra"
)

// Seams for the trust-store writes so the wiring is unit-testable without
// touching the host (mirrors uninstall.go's teardownStack/purgeObservability).
var (
	installSystemTrust   = tls.InstallSystemTrust
	installNSSTrust      = tls.InstallNSSTrust
	installTeamRootTrust = tls.InstallTeamRootTrust
	removeTeamRootTrust  = tls.RemoveTeamRootTrust
)

func newTrustCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "trust [team-root.crt]",
		Short: "(Re)install the local CA into the system and NSS trust stores",
		Long: "trust re-adds proximo's local CA to the OS system trust store and, when\n" +
			"present, the NSS store (Firefox / Chromium). Unlike install it touches\n" +
			"neither DNS nor the Docker stack, so it is safe to run while proximo is\n" +
			"up — use it when a browser stops trusting https://<name>.<tld>, e.g. after\n" +
			"the CA was regenerated or never made it into the store. The trust writes\n" +
			"are idempotent. Fully restart the browser afterwards to pick up the CA.\n" +
			"A damaged CA is refused: `proximo install` replaces it and hands the new\n" +
			"one to the stack.\n\n" +
			"With the team root certificate, a local file, trust enrols this machine to\n" +
			"open colleagues' shared routes: it keeps a copy, reads the Peer suffix from\n" +
			"it, prints its SHA-256 and trusts it. It creates no local CA.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				return runTrustFile(cmd, args[0])
			}
			return runTrust(cmd)
		},
	}
}

func runTrust(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()

	if err := checkCA(); errors.Is(err, tls.ErrCADamaged) {
		return err
	}
	if _, _, err := tls.EnsureCA(); err != nil {
		return err
	}
	platform.SudoPrime("trust the local CA")
	if err := applyTrust(out, defaultRunner); err != nil {
		return err
	}
	if err := trustConfiguredTeamRoot(out, defaultRunner); err != nil {
		return err
	}

	fmt.Fprintln(out, "\nCA trusted. Fully restart your browser to pick it up.")
	return nil
}

// checkCA is tls.CheckCA with the way out of a damaged CA. Only install hands a
// new CA to the stack: replacing a damaged one here would untrust every
// certificate the stack still signs with its own copy.
func checkCA() error {
	err := tls.CheckCA()
	if errors.Is(err, tls.ErrCADamaged) {
		return fmt.Errorf("%w; run `proximo install` to replace it", err)
	}
	return err
}

// runTrustFile configures the team root in file, with the Peer suffix it is
// constrained to, and trusts it. Everything is judged before the first change.
// A machine without a local CA is given none: it serves no .test route, and an
// unconstrained anchor would only expose it (constraint 7,
// docs/sharing.md#constraints).
func runTrustFile(cmd *cobra.Command, file string) error {
	out := cmd.OutOrStdout()
	if strings.Contains(file, "://") {
		return fmt.Errorf("%s is a URL, and proximo does not fetch trust anchors: download the certificate and pass its path", file)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	subtree, err := tls.TeamRootSubtree(data)
	if err != nil {
		return fmt.Errorf("team root %s: %w", file, err)
	}
	if subtree == "" {
		return fmt.Errorf("team root %s: no permitted DNS subtree contains all the others, so the peer suffix cannot be read from it\n    Remedy: proximo config peer-suffix <suffix>", file)
	}
	// Peek, not Load: a refusal must not create the state home.
	cfg, err := config.Peek()
	if err != nil {
		return err
	}
	suffix, err := checkPeerSuffix(out, subtree, cfg.TLD)
	if err != nil {
		return err
	}
	if err := tls.ValidateTeamRoot(data, suffix); err != nil {
		return fmt.Errorf("team root %s: %w", file, err)
	}
	fingerprint, err := tls.TeamRootSHA256(data)
	if err != nil {
		return err
	}
	caErr := checkCA()
	if caErr != nil && !errors.Is(caErr, fs.ErrNotExist) {
		return caErr
	}

	fmt.Fprintf(out, "Team root SHA-256: %s\n", fingerprint)
	warnIntermediate(cmd, cfg.Machine, suffix)
	path, err := tls.StoreTeamRoot(data)
	if err != nil {
		return err
	}
	cfg.PeerSuffix, cfg.TeamRoot = suffix, path
	if err := cfg.Save(); err != nil {
		return err
	}
	if err := docker.SyncPeer(cfg); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved peer-suffix: %s\nSaved team-root: %s\n", suffix, path)

	platform.SudoPrime("trust the team root")
	if caErr == nil {
		if err := applyTrust(out, defaultRunner); err != nil {
			return err
		}
	}
	if err := trustConfiguredTeamRoot(out, defaultRunner); err != nil {
		return err
	}
	if tls.NSSDatabaseMissing() {
		fmt.Fprintf(out, "%sno browser certificate store exists yet, so the team root is only in the system store.\n    Remedy: start and quit the browser once, then run proximo trust %s\n", warnPrefix, shellQuote(file))
	}
	fmt.Fprintln(out, "\nTeam root trusted. Fully restart your browser to pick it up.")
	return nil
}

// applyTrust installs the CA into the system store then the NSS store, in that
// order, under a single banner — matching the "system + NSS" grouping install
// uses. Unlike install it runs no checks, so it works with the stack up.
func applyTrust(out io.Writer, r platform.Runner) error {
	fmt.Fprintln(out, "==> Installing CA trust (system + NSS)")
	if err := installSystemTrust(r); err != nil {
		return err
	}
	return installNSSTrust(r)
}

const (
	teamRootApplyMsg  = "==> Installing team root trust (system + NSS)"
	teamRootRevertMsg = "==> Removing team root trust (system + NSS)"
)

// trustConfiguredTeamRoot installs the team root when one is configured, after
// the local CA, and does nothing otherwise. Unlike install, trust reports a
// failure: it is the command a colleague runs to trust the team root, and the
// local CA is already in place by then.
func trustConfiguredTeamRoot(out io.Writer, r platform.Runner) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.TeamRoot == "" {
		return nil
	}
	fmt.Fprintln(out, teamRootApplyMsg)
	if err := trustTeamRoot(r, &cfg); err != nil {
		return err
	}
	return cfg.Save()
}

// trustTeamRoot installs the configured team root and records its
// fingerprint, judging the file again first: it may have changed, or the Peer
// suffix may have, since config team-root accepted it, and the store it reaches
// serves real browsing. A different root trusted earlier is removed first.
func trustTeamRoot(r platform.Runner, cfg *config.Config) error {
	if err := checkTeamRoot(cfg.TeamRoot, cfg.PeerSuffix); err != nil {
		return err
	}
	fp, err := tls.TeamRootFingerprint(cfg.TeamRoot)
	if err != nil {
		return err
	}
	if cfg.TeamRootTrusted != "" && cfg.TeamRootTrusted != fp {
		if err := removeTeamRootTrust(r, cfg.TeamRootTrusted); err != nil {
			return err
		}
		cfg.TeamRootTrusted = ""
	}
	if err := installTeamRootTrust(r, cfg.TeamRoot); err != nil {
		return err
	}
	cfg.TeamRootTrusted = fp
	return nil
}
