package tls

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"
)

func TestEnsureCAReused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	certPath, _, err := EnsureCA()
	if err != nil {
		t.Fatalf("EnsureCA: %v", err)
	}
	before, _ := loadCertPEM(certPath)

	if _, _, err := EnsureCA(); err != nil {
		t.Fatalf("EnsureCA (2nd): %v", err)
	}
	after, _ := loadCertPEM(certPath)
	if before.SerialNumber.Cmp(after.SerialNumber) != 0 {
		t.Fatal("CA was regenerated on the second run")
	}
}

func TestIssueHostCertChainsAndMatches(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	certPath, keyPath, err := EnsureCA()
	if err != nil {
		t.Fatalf("EnsureCA: %v", err)
	}
	caCert, caKey, err := LoadCA(certPath, keyPath)
	if err != nil {
		t.Fatalf("LoadCA: %v", err)
	}

	hosts := []string{"whoami.test", "api.test"}
	certPEM, _, err := IssueHostCert(caCert, caKey, hosts)
	if err != nil {
		t.Fatalf("IssueHostCert: %v", err)
	}

	leaf := parseLeaf(t, certPEM)
	if !slices.Equal(leaf.DNSNames, hosts) {
		t.Fatalf("SANs = %v, want %v", leaf.DNSNames, hosts)
	}

	// Apple/Chrome reject leaf certs valid for more than 398 days.
	if got := leaf.NotAfter.Sub(leaf.NotBefore); got > 398*24*time.Hour {
		t.Fatalf("validity %s exceeds 398 days", got)
	}

	// The leaf must verify against the CA for the exact host.
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "whoami.test", Roots: roots}); err != nil {
		t.Fatalf("leaf does not verify for whoami.test: %v", err)
	}
}

func parseLeaf(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("no PEM block in leaf")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse leaf: %v", err)
	}
	return cert
}

// The default certificate names nothing: served for every SNI no leaf
// matches, it must not tell an unserved name from an invented one.
func TestIssueDefaultCertIsNameless(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	certPath, keyPath, err := EnsureCA()
	if err != nil {
		t.Fatalf("EnsureCA: %v", err)
	}
	caCert, caKey, err := LoadCA(certPath, keyPath)
	if err != nil {
		t.Fatalf("LoadCA: %v", err)
	}
	certPEM, _, err := IssueDefaultCert(caCert, caKey)
	if err != nil {
		t.Fatalf("IssueDefaultCert: %v", err)
	}
	leaf := parseLeaf(t, certPEM)
	if len(leaf.DNSNames)+len(leaf.IPAddresses)+len(leaf.EmailAddresses)+len(leaf.URIs) != 0 {
		t.Fatalf("SANs = %v %v %v %v, want none", leaf.DNSNames, leaf.IPAddresses, leaf.EmailAddresses, leaf.URIs)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots}); err != nil {
		t.Fatalf("default cert does not chain to the CA: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: "app.test", Roots: roots}); err == nil {
		t.Fatal("default cert verifies for app.test")
	}
}

// TestEnsureCAReplacesADamagedOne: a CA nothing can be issued with is generated
// again, but one that cannot be read is left alone.
func TestEnsureCAReplacesADamagedOne(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	certPath, keyPath, err := EnsureCA()
	if err != nil {
		t.Fatal(err)
	}
	otherKey := func(path string) error {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		return writeKeyPEM(path, key)
	}
	garbage := func(path string) error { return os.WriteFile(path, []byte("garbage"), 0o600) }
	for name, damage := range map[string]func() error{
		"certificate":      func() error { return garbage(certPath) },
		"key":              func() error { return garbage(keyPath) },
		"another CA's key": func() error { return otherKey(keyPath) },
		"key missing":      func() error { return os.Remove(keyPath) },
		"not a CA": func() error {
			leaf := &x509.Certificate{Subject: pkix.Name{CommonName: "leaf"}, NotAfter: time.Now().Add(time.Hour)}
			return issue(leaf, nil, nil, certPath, keyPath)
		},
	} {
		if err := damage(); err != nil {
			t.Fatal(err)
		}
		if err := CheckCA(); !errors.Is(err, ErrCADamaged) {
			t.Errorf("%s: CheckCA = %v, want ErrCADamaged", name, err)
		}
		if _, _, err := EnsureCA(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, _, err := LoadCA(certPath, keyPath); err != nil {
			t.Errorf("%s: the CA is still damaged: %v", name, err)
		}
	}

	before, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	// A directory reads as an error whoever runs the test.
	if err := errors.Join(os.Remove(keyPath), os.Mkdir(keyPath, 0o700)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := EnsureCA(); err == nil {
		t.Error("want an error for a CA that cannot be read")
	}
	if after, _ := os.ReadFile(certPath); !bytes.Equal(before, after) {
		t.Error("a CA that could not be read was replaced")
	}
}

// TestReplacedCAs: only certificates that carry the local CA's exact name are
// taken for a previous one, and never the current one.
func TestReplacedCAs(t *testing.T) {
	ca := func(cn string) *x509.Certificate {
		pemBytes := teamRootPEM(t, func(c *x509.Certificate) { c.Subject.CommonName = cn })
		c, err := parseCertPEM(pemBytes)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	current, old, other := ca(caCommonName), ca(caCommonName), ca("acme "+caCommonName)
	var bundle []byte
	for _, c := range []*x509.Certificate{old, current, other} {
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	want := []string{fmt.Sprintf("%X", sha1.Sum(old.Raw))}
	if got := replacedCAs(bundle, current.Raw); !slices.Equal(got, want) {
		t.Errorf("replacedCAs = %v, want %v", got, want)
	}
}

// uninstall skips the keychain only when it was read and holds no local CA: on a
// Resolving peer. An unreadable one is left to the delete, which reports it.
func TestNoLocalCAIn(t *testing.T) {
	exit := func(code string) error { return exec.Command("sh", "-c", "exit "+code).Run() }
	ca := []byte("-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n")
	for name, tc := range map[string]struct {
		out  []byte
		err  error
		want bool
	}{
		"found":      {ca, nil, false},
		"none":       {nil, nil, true},
		"not found":  {nil, exit("44"), true},
		"unreadable": {nil, exit("1"), false},
		"not run":    {nil, errors.New("no security command"), false},
	} {
		if got := noLocalCAIn(tc.out, tc.err); got != tc.want {
			t.Errorf("%s: noLocalCAIn = %v, want %v", name, got, tc.want)
		}
	}
}

// Removing a team root that is no longer in the keychain succeeds, and only the
// exact certificate counts as there.
func TestNoTeamRootInReadsTheKeychain(t *testing.T) {
	root, other := teamRootPEM(t, nil), teamRootPEM(t, nil)
	block, _ := pem.Decode(root)
	fp := fmt.Sprintf("%X", sha1.Sum(block.Bytes))
	for name, tc := range map[string]struct {
		out  []byte
		err  error
		want bool
	}{
		"there":            {append(slices.Clone(other), root...), nil, false},
		"same name, other": {other, nil, true},
		"empty keychain":   {nil, nil, true},
		// The delete then runs, and reports what is wrong.
		"unreadable": {nil, errors.New("boom"), false},
	} {
		if got := noTeamRootIn(tc.out, tc.err, fp); got != tc.want {
			t.Errorf("%s: noTeamRootIn = %v, want %v", name, got, tc.want)
		}
	}
}
