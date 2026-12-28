package tls

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/filippolmt/proximo/internal/platform"
)

const linuxTrustPath = "/usr/local/share/ca-certificates/proximo-local-ca.crt"
const macSystemKeychain = "/Library/Keychains/System.keychain"

// The team root is a second anchor beside the local CA, installed and removed
// under names of its own, so removing one anchor can never remove the other
// (ADR 0010): its own Linux trust file, its own NSS nickname, and on macOS a
// deletion by SHA-1 rather than by a common name the team chose.
const (
	linuxTeamRootPath = "/usr/local/share/ca-certificates/proximo-team-root.crt"
	teamRootNickname  = "proximo team root"
)

// InstallSystemTrust adds the local CA to the OS system trust store using
// built-in OS tooling. Privileged operations go through the injected Runner so
// the install step is testable.
func InstallSystemTrust(r platform.Runner) error {
	caPath, err := CACertPath()
	if err != nil {
		return err
	}
	if err := installSystemAnchor(r, caPath, linuxTrustPath); err != nil {
		return err
	}
	removeReplacedCAs(r, caPath)
	return nil
}

// removeReplacedCAs takes out of the macOS keychain every local CA but the one at
// caPath. The keychain adds a regenerated CA beside the old one, which would stay
// trusted, and uninstall removes by name, which security refuses when two match.
// Linux and NSS keep one CA under one name. Best-effort: the current CA is
// already trusted.
func removeReplacedCAs(r platform.Runner, caPath string) {
	_ = platform.Dispatch(
		func() error {
			ca, err := loadCertPEM(caPath)
			if err != nil {
				return err
			}
			// A non-zero exit means no match.
			out, _ := keychainCAs(context.Background())
			for _, fp := range replacedCAs(out, ca.Raw) {
				if err := r.Sudo("security", "delete-certificate", "-Z", fp, macSystemKeychain); err != nil {
					fmt.Fprintf(os.Stderr, "proximo: warning: a previous local CA (SHA-1 %s) is still trusted: %v\n", fp, err)
				}
			}
			return nil
		},
		func() error { return nil },
	)
}

// replacedCAs is the SHA-1 of every local CA in a PEM bundle other than current.
// The common name is compared whole: keychainCAs matches a substring.
func replacedCAs(bundle, current []byte) []string {
	var fps []string
	for block, rest := pem.Decode(bundle); block != nil; block, rest = pem.Decode(rest) {
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil || c.Subject.CommonName != caCommonName || bytes.Equal(c.Raw, current) {
			continue
		}
		fps = append(fps, fmt.Sprintf("%X", sha1.Sum(c.Raw)))
	}
	return fps
}

// RemoveSystemTrust removes the local CA from the OS system trust store.
// A machine that only trusted a team root never had one, and macOS fails to
// delete a certificate it does not hold.
func RemoveSystemTrust(r platform.Runner) error {
	if osType, err := platform.Current(); err == nil && osType == platform.MacOS && noLocalCAIn(keychainCAs(context.Background())) {
		return nil
	}
	return removeSystemAnchor(r, []string{"-c", caCommonName}, linuxTrustPath)
}

// noLocalCAIn reads keychainCAs' answer: true only when the keychain was read
// and holds no local CA. `security` exits 44 (errSecItemNotFound) for no match;
// any other failure is left to the delete, which reports it.
func noLocalCAIn(out []byte, err error) bool {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode() == 44
	}
	return err == nil && len(bytes.TrimSpace(out)) == 0
}

// InstallTeamRootSystemTrust adds the team root at path to the system store,
// beside the local CA.
func InstallTeamRootSystemTrust(r platform.Runner, path string) error {
	return installSystemAnchor(r, path, linuxTeamRootPath)
}

// InstallTeamRootNSSTrust adds the team root at path to the NSS databases,
// beside the local CA.
func InstallTeamRootNSSTrust(r platform.Runner, path string) error {
	return installNSSAnchor(r, path, teamRootNickname, "team root")
}

// RemoveTeamRootTrust removes the team root that was installed with the given
// fingerprint from the system and NSS stores. It needs no file: the one
// configured now may have been replaced or deleted since it was trusted.
func RemoveTeamRootTrust(r platform.Runner, fingerprint string) error {
	return errors.Join(removeTeamRootSystemTrust(r, fingerprint), removeNSSAnchor(r, teamRootNickname))
}

// TeamRootFingerprint is the SHA-1 of the team root's DER, the selector
// `security delete-certificate -Z` takes: it names exactly one certificate,
// where -c matches a substring of a common name the team chose.
func TeamRootFingerprint(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		return "", errors.New("the team root is not a PEM certificate")
	}
	return fmt.Sprintf("%X", sha1.Sum(block.Bytes)), nil
}

// removeTeamRootSystemTrust succeeds when the team root is already gone from the
// macOS keychain, as on Linux: a person may have deleted it by hand.
func removeTeamRootSystemTrust(r platform.Runner, fingerprint string) error {
	if osType, err := platform.Current(); err == nil && osType == platform.MacOS {
		if out, err := keychainCerts(context.Background()); noTeamRootIn(out, err, fingerprint) {
			return nil
		}
	}
	return removeSystemAnchor(r, []string{"-Z", fingerprint}, linuxTeamRootPath)
}

// noTeamRootIn reads keychainCerts' answer: true only when the keychain was read
// and holds no certificate with this SHA-1.
func noTeamRootIn(out []byte, err error, fingerprint string) bool {
	if err != nil {
		return noLocalCAIn(out, err)
	}
	for block, rest := pem.Decode(out); block != nil; block, rest = pem.Decode(rest) {
		if fmt.Sprintf("%X", sha1.Sum(block.Bytes)) == fingerprint {
			return false
		}
	}
	return true
}

func installSystemAnchor(r platform.Runner, path, linuxPath string) error {
	return platform.Dispatch(
		func() error {
			return r.Sudo("security", "add-trusted-cert", "-d",
				"-r", "trustRoot", "-k", macSystemKeychain, path)
		},
		func() error {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := r.WriteFilePrivileged(linuxPath, data, 0o644); err != nil {
				return err
			}
			return r.Sudo("update-ca-certificates")
		},
	)
}

func removeSystemAnchor(r platform.Runner, macSelector []string, linuxPath string) error {
	return platform.Dispatch(
		// security fails on a certificate it does not hold: callers ask first.
		func() error {
			return r.Sudo(append(append([]string{"security", "delete-certificate"}, macSelector...), macSystemKeychain)...)
		},
		func() error {
			if err := r.RemoveFilePrivileged(linuxPath); err != nil {
				return err
			}
			return r.Sudo("update-ca-certificates", "--fresh")
		},
	)
}
