package docker

import (
	"bytes"
	"crypto/rand"
	cryptotls "crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/filippolmt/proximo/internal/tls"
	"golang.org/x/crypto/bcrypt"
)

// localCA is a directory holding a freshly generated local CA (ca.pem and
// ca-key.pem), in a home of its own.
func localCA(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	certPath, _, err := tls.EnsureCA()
	if err != nil {
		t.Fatalf("EnsureCA: %v", err)
	}
	return filepath.Dir(certPath)
}

// testDir is an empty dynamic directory published with a local CA.
func testDir(t *testing.T) *dynamicDir {
	t.Helper()
	ca := localCA(t)
	return openDynamicDir(t.TempDir(), filepath.Join(ca, "ca.pem"), filepath.Join(ca, "ca-key.pem"))
}

// bareDir is an empty dynamic directory published without a CA.
func bareDir(t *testing.T) *dynamicDir {
	t.Helper()
	return openDynamicDir(t.TempDir(), "", "")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// planFor is a plan serving exactly routes.
func planFor(routes ...routedContainer) routePlan { return routePlan{routes: routes} }

func TestPublishPerContainer(t *testing.T) {
	d := testDir(t)
	certsDir := filepath.Join(d.path, "certs")

	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	db := routedContainer{name: "db", safe: "db", hosts: []string{"db.test"}, proximo: true}

	// Two containers → two certs and a TLS config listing both.
	d.publish(planFor(app, db), nil)
	appCrt := filepath.Join(certsDir, "app.crt")
	dbCrt := filepath.Join(certsDir, "db.crt")
	if !fileExists(appCrt) || !fileExists(dbCrt) {
		t.Fatal("expected one cert per container")
	}
	tlsYAML, err := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil {
		t.Fatalf("read tls config: %v", err)
	}
	if !strings.Contains(string(tlsYAML), "app.crt") || !strings.Contains(string(tlsYAML), "db.crt") {
		t.Error("tls config should list both certificates")
	}

	// Same host set → not reissued (bytes unchanged).
	before, _ := os.ReadFile(appCrt)
	d.publish(planFor(app, db), nil)
	after, _ := os.ReadFile(appCrt)
	if !slices.Equal(before, after) {
		t.Error("unchanged host set should not reissue the certificate")
	}

	// Host change → that container's cert is reissued.
	appPlus := routedContainer{name: "app", safe: "app", hosts: []string{"app.test", "extra.test"}, proximo: true}
	d.publish(planFor(appPlus, db), nil)
	reissued, _ := os.ReadFile(appCrt)
	if slices.Equal(before, reissued) {
		t.Error("host change should reissue the certificate")
	}

	// Dropping a container removes its cert files and, crucially, drops the
	// reference from proximo-tls.yml. publish writes the TLS config before
	// unlinking stale certs precisely so this end state is never "cert removed
	// but still referenced" — the window that made Traefik log "no PEM data".
	d.publish(planFor(db), nil)
	if fileExists(appCrt) || fileExists(filepath.Join(certsDir, "app.key")) {
		t.Error("cert files should be removed when a container stops being routed")
	}
	if !fileExists(dbCrt) {
		t.Error("remaining container's cert should survive")
	}
	tlsYAML, err = os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil {
		t.Fatalf("read tls config: %v", err)
	}
	if strings.Contains(string(tlsYAML), "app.crt") {
		t.Error("tls config must not reference a removed container's certificate")
	}
	if !strings.Contains(string(tlsYAML), "db.crt") {
		t.Error("tls config should still list the surviving certificate")
	}

	// No routed containers → the TLS config still carries the default.
	d.publish(planFor(), nil)
	tlsYAML, err = os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil {
		t.Fatalf("read tls config with nothing routed: %v", err)
	}
	if strings.Contains(string(tlsYAML), ".crt") || !strings.Contains(string(tlsYAML), "defaultCertificate") {
		t.Errorf("tls config with nothing routed should hold only the default:\n%s", tlsYAML)
	}
}

// The default store serves a certificate with no SAN, signed by the local CA,
// never a route's leaf: the leaves stay listed, and SNI still selects each.
func TestPublishDefaultIsNameless(t *testing.T) {
	d := testDir(t)
	certsDir := filepath.Join(d.path, "certs")
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}

	for _, routed := range [][]routedContainer{nil, {app}} {
		d.publish(planFor(routed...), nil)
		tlsYAML, err := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
		if err != nil {
			t.Fatalf("read tls config: %v", err)
		}
		def := filepath.Join(certsDir, defaultCertFile)
		wantDefault := "defaultCertificate:\n        certFile: " + def + "\n"
		if !strings.Contains(string(tlsYAML), wantDefault) {
			t.Fatalf("default store does not reference %s:\n%s", def, tlsYAML)
		}
		if strings.Count(string(tlsYAML), "certFile: "+def) != 1 {
			t.Errorf("the default certificate is listed as a leaf:\n%s", tlsYAML)
		}
		data, err := os.ReadFile(def)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(data)
		if block == nil {
			t.Fatal("default certificate is not PEM")
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.DNSNames)+len(c.IPAddresses) != 0 {
			t.Errorf("default certificate names %v %v", c.DNSNames, c.IPAddresses)
		}
		if err := c.CheckSignatureFrom(d.ca.cert); err != nil {
			t.Errorf("default certificate not signed by the local CA: %v", err)
		}
	}
	tlsYAML, err := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tlsYAML), "- certFile: "+filepath.Join(certsDir, "app.crt")) {
		t.Errorf("the route's leaf is no longer listed:\n%s", tlsYAML)
	}
}

// When the default cannot be issued, the store falls back to a route's leaf —
// the behaviour before the default existed, a trusted issuer — never to a
// leftover default from an earlier run, nor to Traefik's self-signed one.
func TestPublishDefaultFallsBackToALeaf(t *testing.T) {
	d := testDir(t)
	certsDir := filepath.Join(d.path, "certs")
	// A directory where the default certificate goes makes its write fail,
	// while a leftover key from an earlier run is still there.
	if err := os.MkdirAll(filepath.Join(certsDir, defaultCertFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certsDir, defaultKeyFile), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	d.publish(planFor(app), nil)
	tlsYAML, err := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil {
		t.Fatal(err)
	}
	want := "defaultCertificate:\n        certFile: " + filepath.Join(certsDir, "app.crt") + "\n"
	if !strings.Contains(string(tlsYAML), want) || strings.Contains(string(tlsYAML), defaultKeyFile) {
		t.Errorf("default store should fall back to the app leaf:\n%s", tlsYAML)
	}
}

// tlsConfig is the published TLS config, "" when there is none. It fails the
// test when a file the config references is not half of a pair that loads.
func tlsConfig(t *testing.T, d *dynamicDir) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil {
		return ""
	}
	for _, m := range regexp.MustCompile(`certFile: (.*)\n\s*keyFile: (.*)`).FindAllStringSubmatch(string(data), -1) {
		if _, err := cryptotls.LoadX509KeyPair(m[1], m[2]); err != nil {
			t.Errorf("the TLS config references an unusable pair: %v", err)
		}
	}
	return string(data)
}

// block makes every write to path fail, by a directory in its place: the tests
// run as root, which permission bits do not stop.
func block(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func unblock(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// badHost cannot be put in a certificate: a SAN is an IA5String.
const badHost = "caffè.test"

// TestPublishReferencesOnlyIssuedLeaves: a leaf that could not be issued, or of
// which only half could be written, is not referenced; the other routes are, and
// the next publish tries again.
func TestPublishReferencesOnlyIssuedLeaves(t *testing.T) {
	for _, half := range []string{"app.crt", "app.key"} {
		t.Run(half, func(t *testing.T) {
			d := testDir(t)
			app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
			db := routedContainer{name: "db", safe: "db", hosts: []string{"db.test"}, proximo: true}
			block(t, filepath.Join(d.certs, half))
			d.publish(planFor(app, db), nil)
			if got := tlsConfig(t, d); strings.Contains(got, filepath.Join(d.certs, "app.crt")) || !strings.Contains(got, filepath.Join(d.certs, "db.crt")) {
				t.Errorf("want db's leaf and not app's:\n%s", got)
			}
			if !fileExists(filepath.Join(d.path, routerFilePrefix+"app.yml")) {
				t.Error("the route went with its certificate")
			}

			unblock(t, filepath.Join(d.certs, half))
			d.publish(planFor(app, db), nil)
			if got := tlsConfig(t, d); !strings.Contains(got, filepath.Join(d.certs, "app.crt")) {
				t.Errorf("app's leaf was not issued at the next publish:\n%s", got)
			}
		})
	}
}

// TestPublishWithNoUsableCertificate: with no default certificate and no leaf
// there is nothing to reference.
func TestPublishWithNoUsableCertificate(t *testing.T) {
	d := testDir(t)
	block(t, filepath.Join(d.certs, defaultCertFile))
	bad := routedContainer{name: "bad", safe: "bad", hosts: []string{badHost}, proximo: true}
	d.publish(planFor(bad), nil)
	if got := tlsConfig(t, d); got != "" {
		t.Errorf("want no TLS config, got:\n%s", got)
	}
}

// TestPublishPeerLeafNeverBacksTheDefaultStore: a peer leaf is listed, but the
// default store does not fall back to it.
func TestPublishPeerLeafNeverBacksTheDefaultStore(t *testing.T) {
	d := testDir(t)
	block(t, filepath.Join(d.certs, defaultCertFile))
	caDir, _ := peerCA(t)
	shared := routedContainer{name: "bad", safe: "bad", hosts: []string{badHost}, peer: []string{"bad.shop.studio-01.mesh.internal"}, proximo: true}
	d.publish(planFor(shared), loadPeerMaterial(caDir))
	if got := tlsConfig(t, d); !strings.Contains(got, "- certFile: "+filepath.Join(d.certs, "bad"+peerCertSuffix)) || strings.Contains(got, "defaultCertificate") {
		t.Errorf("want the peer leaf alone:\n%s", got)
	}
}

// TestPublishDefaultFallsBackToAUsableLeaf: the default store falls back to the
// first leaf that is usable, not to the first route's.
func TestPublishDefaultFallsBackToAUsableLeaf(t *testing.T) {
	d := testDir(t)
	block(t, filepath.Join(d.certs, defaultCertFile))
	bad := routedContainer{name: "bad", safe: "bad", hosts: []string{badHost}, proximo: true}
	zed := routedContainer{name: "zed", safe: "zed", hosts: []string{"zed.test"}, proximo: true}
	d.publish(planFor(bad, zed), nil)
	if got := tlsConfig(t, d); !strings.Contains(got, "defaultCertificate:\n        certFile: "+filepath.Join(d.certs, "zed.crt")) {
		t.Errorf("the default store should fall back to zed's leaf:\n%s", got)
	}
}

// TestPublishKeepsThePreviousPair: when a leaf cannot be reissued, the pair
// already on disk stays in place and referenced, the peer leaf as the local one,
// also when it was issued before a restart.
func TestPublishKeepsThePreviousPair(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		t.Run(fmt.Sprintf("restarted=%t", restarted), func(t *testing.T) {
			d := testDir(t)
			caDir, _ := peerCA(t)
			peer := loadPeerMaterial(caDir)
			rc := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, peer: []string{"app.shop.studio-01.mesh.internal"}, proximo: true}
			d.publish(planFor(rc), peer)
			files := []string{"app.crt", "app.key", "app" + peerCertSuffix, "app" + peerKeySuffix}
			before := map[string]string{}
			for _, f := range files {
				before[f] = string(mustRead(t, filepath.Join(d.certs, f)))
			}
			if restarted {
				caCert, caKey, err := tls.EnsureCA() // the one testDir generated
				if err != nil {
					t.Fatal(err)
				}
				d = openDynamicDir(d.path, caCert, caKey)
			}

			bad := rc
			bad.hosts, bad.peer = []string{badHost}, []string{"caffè.mesh.internal"}
			for range 2 {
				d.publish(planFor(bad), peer)
				got := tlsConfig(t, d)
				for _, f := range files {
					if !strings.Contains(got, filepath.Join(d.certs, f)+"\n") {
						t.Errorf("%s is no longer referenced:\n%s", f, got)
					}
					if data, _ := os.ReadFile(filepath.Join(d.certs, f)); string(data) != before[f] {
						t.Errorf("%s changed", f)
					}
				}
			}

			good := rc
			good.hosts = []string{"app.test", "new.test"}
			good.peer = nil
			d.publish(planFor(good), peer)
			if got := tlsConfig(t, d); string(mustRead(t, filepath.Join(d.certs, "app.crt"))) == before["app.crt"] || strings.Contains(got, peerCertSuffix) {
				t.Errorf("want a new local leaf and no peer leaf:\n%s", got)
			}
			if fileExists(filepath.Join(d.certs, "app"+peerCertSuffix)) {
				t.Error("the peer leaf of a route no longer shared is still there")
			}
		})
	}
}

// TestPublishReplacesBothHalvesOrNeither: when one file of a pair cannot be
// written, the other keeps what it had, so no certificate is left with another's
// key. The certificate goes first: a process killed between the two leaves no
// lone key, which the stale sweeps would not find.
func TestPublishReplacesBothHalvesOrNeither(t *testing.T) {
	rc := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, peer: []string{"app.shop.studio-01.mesh.internal"}, proximo: true}
	for blocked, other := range map[string]string{
		"app.crt": "app.key", "app.key": "app.crt",
		"app" + peerCertSuffix: "app" + peerKeySuffix, "app" + peerKeySuffix: "app" + peerCertSuffix,
	} {
		t.Run(blocked, func(t *testing.T) {
			d := testDir(t)
			caDir, _ := peerCA(t)
			peer := loadPeerMaterial(caDir)
			block(t, filepath.Join(d.certs, blocked))
			d.publish(planFor(rc), peer)
			if fileExists(filepath.Join(d.certs, other)) {
				t.Errorf("%s was written alone", other)
			}
			if got := tlsConfig(t, d); strings.Contains(got, filepath.Join(d.certs, blocked)) || strings.Contains(got, filepath.Join(d.certs, other)) {
				t.Errorf("the failed pair is referenced:\n%s", got)
			}

			old := []byte("previous")
			if err := os.WriteFile(filepath.Join(d.certs, other), old, 0o600); err != nil {
				t.Fatal(err)
			}
			past := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(filepath.Join(d.certs, other), past, past); err != nil {
				t.Fatal(err)
			}
			d.publish(planFor(rc), peer)
			if got := mustRead(t, filepath.Join(d.certs, other)); !bytes.Equal(got, old) {
				t.Errorf("%s was replaced alone", other)
			}
			info, err := os.Stat(filepath.Join(d.certs, other))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(other, "key") && !info.ModTime().Equal(past) {
				t.Errorf("%s was written before its certificate", other)
			}
			if leftovers, _ := filepath.Glob(filepath.Join(d.certs, "*.tmp-*")); len(leftovers) != 0 {
				t.Errorf("temp files left: %v", leftovers)
			}
		})
	}
}

// TestPublishReissuesAMismatchedPair: two files that are not a pair do not pass
// for an issued leaf, though the hosts did not change.
func TestPublishReissuesAMismatchedPair(t *testing.T) {
	d := testDir(t)
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	d.publish(planFor(app), nil)
	if err := os.WriteFile(filepath.Join(d.certs, "app.key"), mustRead(t, filepath.Join(d.certs, defaultKeyFile)), 0o600); err != nil {
		t.Fatal(err)
	}
	d.publish(planFor(app), nil)
	if got := tlsConfig(t, d); !strings.Contains(got, filepath.Join(d.certs, "app.crt")) {
		t.Errorf("app's leaf is not referenced:\n%s", got)
	}
}

// TestPublishKeepsReferencedPairsWhenTheTLSConfigFails: the config left in place
// still lists a departed route's leaves, so they stay until it is replaced.
func TestPublishKeepsReferencedPairsWhenTheTLSConfigFails(t *testing.T) {
	d := testDir(t)
	caDir, _ := peerCA(t)
	peer := loadPeerMaterial(caDir)
	rc := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, peer: []string{"app.shop.studio-01.mesh.internal"}, proximo: true}
	files := []string{"app.crt", "app.key", "app" + peerCertSuffix, "app" + peerKeySuffix}
	d.publish(planFor(rc), peer)

	block(t, filepath.Join(d.path, "proximo-tls.yml"))
	d.publish(planFor(), peer)
	for _, f := range files {
		if !fileExists(filepath.Join(d.certs, f)) {
			t.Errorf("%s was removed while the TLS config could not be replaced", f)
		}
	}
	// The same when the config is to be removed, with nothing left to list.
	block(t, filepath.Join(d.certs, defaultCertFile))
	d.publish(planFor(), peer)
	if !fileExists(filepath.Join(d.certs, "app.crt")) {
		t.Error("app.crt was removed while the TLS config could not be")
	}

	unblock(t, filepath.Join(d.path, "proximo-tls.yml"))
	d.publish(planFor(), peer)
	for _, f := range files {
		if fileExists(filepath.Join(d.certs, f)) {
			t.Errorf("%s outlived its route", f)
		}
	}
}

// TestPublishRetainsRoutedContainer: a still-routed container keeps its cert
// across reconciles (no delete, no rewrite when hosts are unchanged); only a
// container that leaves the routed set has its cert/key removed.
func TestPublishRetainsRoutedContainer(t *testing.T) {
	d := testDir(t)
	certsDir := filepath.Join(d.path, "certs")
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	db := routedContainer{name: "db", safe: "db", hosts: []string{"db.test"}, proximo: true}

	d.publish(planFor(app, db), nil)
	appCrt := filepath.Join(certsDir, "app.crt")
	appKey := filepath.Join(certsDir, "app.key")
	first, _ := os.ReadFile(appCrt)

	// Both stay routed → no delete log, cert retained and not rewritten.
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	d.publish(planFor(app, db), nil)
	log.SetOutput(old)

	if !fileExists(appCrt) || !fileExists(appKey) {
		t.Fatal("still-routed container must keep its cert/key")
	}
	if again, _ := os.ReadFile(appCrt); !slices.Equal(first, again) {
		t.Error("unchanged host set must not rewrite the cert")
	}
	if strings.Contains(logs.String(), "removed certificate") {
		t.Errorf("still-routed container must not be deleted; log: %q", logs.String())
	}

	// app leaves the routed set → its cert/key are removed; db survives.
	d.publish(planFor(db), nil)
	if fileExists(appCrt) || fileExists(appKey) {
		t.Error("departed container's cert/key must be removed")
	}
	if !fileExists(filepath.Join(certsDir, "db.crt")) {
		t.Error("still-routed db cert must survive")
	}
}

func TestPublishPeerLeaf(t *testing.T) {
	d := testDir(t)
	caDir, root := peerCA(t)
	peer := loadPeerMaterial(caDir)
	rc := sharedRoute([]string{"api.test"}, "shop")
	rc.peer, _, _ = rc.peerHosts("test", peer.names)
	d.publish(planFor(rc), peer)

	certsDir := filepath.Join(d.path, "certs")
	leafFile := filepath.Join(certsDir, "api"+peerCertSuffix)
	data, err := os.ReadFile(leafFile)
	if err != nil {
		t.Fatal(err)
	}
	// The file presents the intermediate after the leaf: a colleague's machine
	// holds only the root.
	var chain []*x509.Certificate
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		chain = append(chain, c)
	}
	if len(chain) != 2 {
		t.Fatalf("chain has %d certificates, want leaf + intermediate", len(chain))
	}
	if !slices.Equal(chain[0].DNSNames, rc.peer) {
		t.Errorf("SANs = %v, want exactly %v", chain[0].DNSNames, rc.peer)
	}
	roots, inter := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(root)
	inter.AddCert(chain[1])
	if _, err := chain[0].Verify(x509.VerifyOptions{DNSName: "api.shop.studio-01.mesh.internal", Roots: roots, Intermediates: inter}); err != nil {
		t.Errorf("the peer leaf does not verify against the team root: %v", err)
	}
	tlsYAML, _ := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if !strings.Contains(string(tlsYAML), "- certFile: "+leafFile) {
		t.Errorf("the peer leaf is not listed:\n%s", tlsYAML)
	}
	// With the peer values set, the default store is still the nameless
	// certificate and the local leaf is still listed (Acceptance 10).
	if !strings.Contains(string(tlsYAML), "defaultCertificate:\n        certFile: "+filepath.Join(certsDir, defaultCertFile)) ||
		!strings.Contains(string(tlsYAML), "- certFile: "+filepath.Join(certsDir, "api.crt")) {
		t.Errorf("the local TLS config changed with sharing on:\n%s", tlsYAML)
	}

	// Removing proximo.share withdraws the peer leaf at the next reconcile
	// (Acceptance 15); the local leaf stays.
	rc.share, rc.peer = false, nil
	d.publish(planFor(rc), peer)
	if fileExists(leafFile) || fileExists(filepath.Join(certsDir, "api"+peerKeySuffix)) {
		t.Error("the peer leaf outlived proximo.share")
	}
	if !fileExists(filepath.Join(certsDir, "api.crt")) {
		t.Error("the local leaf went with it")
	}
	tlsYAML, _ = os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if strings.Contains(string(tlsYAML), peerCertSuffix) {
		t.Errorf("the TLS config still lists the peer leaf:\n%s", tlsYAML)
	}
}

func TestPublishWritesAndCleans(t *testing.T) {
	d := bareDir(t)
	rc := routedContainer{name: "whoami", safe: "whoami", hosts: []string{"whoami.test"}, port: 80, proximo: true}

	d.publish(planFor(rc), nil)
	routerFile := filepath.Join(d.path, routerFilePrefix+"whoami.yml")
	if !fileExists(routerFile) {
		t.Fatal("expected router config file to be written")
	}

	// No longer routed → file removed.
	d.publish(planFor(), nil)
	if fileExists(routerFile) {
		t.Error("stale router config should be removed")
	}
}

// TestPublishLeavesNoTemps: the route file and TLS config are written
// through the atomic helper and leave no stray temp files in either directory.
func TestPublishLeavesNoTemps(t *testing.T) {
	d := testDir(t)
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, port: 80, proximo: true}

	d.publish(planFor(app), nil)

	if !fileExists(filepath.Join(d.path, routerFilePrefix+"app.yml")) {
		t.Fatal("route file not written")
	}
	tlsYAML, err := os.ReadFile(filepath.Join(d.path, "proximo-tls.yml"))
	if err != nil || !strings.Contains(string(tlsYAML), "app.crt") {
		t.Fatalf("tls config missing app.crt: %v", err)
	}
	for _, dir := range []string{d.path, filepath.Join(d.path, "certs")} {
		if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(leftovers) != 0 {
			t.Errorf("temp files left in %s: %v", dir, leftovers)
		}
	}
}

// TestPublishHashesPasswordsAndIsStable: plaintext secrets are bcrypt-hashed (and
// verify against the original), pre-hashed values pass through, and the cached
// hash is byte-stable across publications so the router file does not churn.
func TestPublishHashesPasswordsAndIsStable(t *testing.T) {
	d := bareDir(t)
	users := func() []string {
		t.Helper()
		d.publish(planFor(routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, port: 80, proximo: true, mw: middlewareSet{auth: []authCred{
			{user: "alice", secret: "secret"},
			{user: "bob", secret: "$2y$alreadyhashed", hashed: true},
		}}}), nil)
		var out []string
		router := string(mustRead(t, filepath.Join(d.path, routerFilePrefix+"app.yml")))
		for _, m := range regexp.MustCompile(`- "((?:alice|bob):.*)"`).FindAllStringSubmatch(router, -1) {
			out = append(out, m[1])
		}
		return out
	}

	first := users()
	if len(first) != 2 {
		t.Fatalf("users = %v, want 2 creds", first)
	}
	alice, _ := strings.CutPrefix(first[0], "alice:")
	if err := bcrypt.CompareHashAndPassword([]byte(alice), []byte("secret")); err != nil {
		t.Errorf("alice's %q does not verify against the plaintext: %v", alice, err)
	}
	if first[1] != "bob:$2y$alreadyhashed" {
		t.Errorf("pre-hashed secret should pass through, got %q", first[1])
	}

	// The same plaintext again is written with the cached hash.
	if again := users(); !slices.Equal(first, again) {
		t.Errorf("hash not stable across publications: %q != %q", again, first)
	}
}

// TestPublishUnchangedWritesNothing: every write wakes Traefik's file provider,
// so publishing the same routes again leaves each file as it is.
func TestPublishUnchangedWritesNothing(t *testing.T) {
	d := testDir(t)
	caDir, _ := peerCA(t)
	plan := func() routePlan {
		return planOf(t, testPeer, append(stackServices(),
			app("shop/api-1", proximoHostsLabel, "api.test", proximoPortLabel, "80", proximoShareLabel, "true", proximoAuthLabel, "alice:secret"))...)
	}
	d.publish(plan(), loadPeerMaterial(caDir))

	// The mode each file must have. Backdated, so that a rewrite shows.
	want := map[string]os.FileMode{
		dashboardFile:                     0o644,
		routerFilePrefix + "shop-api.yml": 0o644,
		"proximo-tls.yml":                 0o644,
		"certs/default.pem":               0o644,
		"certs/default-key.pem":           0o600,
		"certs/dashboard.crt":             0o644,
		"certs/dashboard.key":             0o600,
		"certs/shop-api.crt":              0o644,
		"certs/shop-api.key":              0o600,
		"certs/shop-api.peer.pem":         0o644,
		"certs/shop-api.peer-key.pem":     0o600,
	}
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	for name := range want {
		if err := os.Chtimes(filepath.Join(d.path, name), past, past); err != nil {
			t.Fatal(err)
		}
	}
	d.publish(plan(), loadPeerMaterial(caDir))

	got := map[string]os.FileMode{}
	err := filepath.WalkDir(d.path, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		st, err := e.Info()
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(d.path, path)
		got[name] = st.Mode().Perm()
		if !st.ModTime().Equal(past) {
			t.Errorf("%s was rewritten", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestPublishReissuesPeerLeavesUnderANewIntermediate: a new ceremony replaces
// every peer leaf, and only those, though no host changed.
func TestPublishReissuesPeerLeavesUnderANewIntermediate(t *testing.T) {
	d := testDir(t)
	rc := sharedRoute([]string{"api.test"}, "shop")
	rc.peer, _, _ = rc.peerHosts("test", testPeer)
	local := filepath.Join(d.path, "certs", "api.crt")

	caDir, _ := peerCA(t)
	d.publish(planFor(rc), loadPeerMaterial(caDir))
	before := mustRead(t, local)

	caDir, _ = peerCA(t)
	peer := loadPeerMaterial(caDir)
	d.publish(planFor(rc), peer)
	// The machine key outlives a ceremony, so the old leaf's signature would pass
	// under the new intermediate too: the one presented after it tells them apart.
	if !bytes.HasSuffix(mustRead(t, filepath.Join(d.path, "certs", "api"+peerCertSuffix)), peer.intPEM) {
		t.Error("the peer leaf does not present the new intermediate")
	}
	if !slices.Equal(before, mustRead(t, local)) {
		t.Error("the local leaf was reissued with it")
	}
}

// TestPublishWithoutACA: with no CA the routes are still served, and no
// certificate or TLS config is written.
func TestPublishWithoutACA(t *testing.T) {
	d := bareDir(t)
	d.publish(planOf(t, PeerNames{}, append(stackServices(), app("web", proximoHostsLabel, "web.test", proximoPortLabel, "80"))...), nil)
	entries, err := os.ReadDir(d.path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if want := []string{dashboardFile, routerFilePrefix + "web.yml"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestOpenDynamicDirSweepsStrandedTemps: a process killed mid-write leaves its
// temporary file, which the next one removes.
func TestOpenDynamicDirSweepsStrandedTemps(t *testing.T) {
	path := t.TempDir()
	certs := filepath.Join(path, "certs")
	if err := os.Mkdir(certs, 0o755); err != nil {
		t.Fatal(err)
	}
	stray := []string{filepath.Join(path, "proximo-tls.yml.tmp-1"), filepath.Join(certs, "app.key.tmp-2")}
	for _, f := range stray {
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	openDynamicDir(path, "", "")
	for _, f := range stray {
		if fileExists(f) {
			t.Errorf("%s was not swept", f)
		}
	}
}

// TestWriteFileIfChanged: a same-content write is skipped (no touch — Traefik's
// file watcher must not see spurious change events on every resync), a changed
// write and a first write go through.
func TestWriteFileIfChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "route.yml")

	if err := writeFileIfChanged(path, []byte("v1"), 0o644); err != nil {
		t.Fatalf("first write: %v", err)
	}

	// Backdate the mtime, rewrite identical content: the file must not be touched.
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	if err := writeFileIfChanged(path, []byte("v1"), 0o644); err != nil {
		t.Fatalf("same-content write: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !st.ModTime().Equal(past) {
		t.Error("same-content write should not touch the file")
	}

	// Changed content goes through.
	if err := writeFileIfChanged(path, []byte("v2"), 0o644); err != nil {
		t.Fatalf("changed write: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "v2" {
		t.Errorf("content = %q, want v2", data)
	}
}

// TestAtomicWrite: atomicWrite produces correct content and mode, fully replaces
// an existing file, and leaves no temp file behind.
func TestAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f.crt")

	if err := atomicWrite(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("atomicWrite: %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "hello" {
		t.Errorf("content = %q, want hello", data)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0o600", st.Mode().Perm())
	}

	// Overwrite atomically: content is fully replaced (no torn/truncated leftover).
	if err := atomicWrite(path, []byte("world!!"), 0o644); err != nil {
		t.Fatalf("atomicWrite overwrite: %v", err)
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
	if err := atomicWrite(path, []byte("data"), 0o644); err == nil {
		t.Fatal("expected error renaming a file over a directory")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*")); len(leftovers) != 0 {
		t.Errorf("temp file not cleaned on error: %v", leftovers)
	}
}

// TestPublishTLSConfigChangesWithACertificate: Traefik does not watch certs/, so
// a reissued leaf must show in the TLS config, whose paths stay the same. A
// restart reissues nothing.
func TestPublishTLSConfigChangesWithACertificate(t *testing.T) {
	d := testDir(t)
	caDir, _ := peerCA(t)
	rc := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, peer: []string{"app.shop.studio-01.mesh.internal"}, proximo: true}
	d.publish(planFor(rc), loadPeerMaterial(caDir))
	first := tlsConfig(t, d)

	d = openDynamicDir(d.path, d.caCertPath, d.caKeyPath)
	d.publish(planFor(rc), loadPeerMaterial(caDir))
	if got := tlsConfig(t, d); got != first {
		t.Errorf("a restart changed the TLS config:\n%s\nwas\n%s", got, first)
	}

	more := rc
	more.hosts = []string{"app.test", "new.test"}
	d.publish(planFor(more), loadPeerMaterial(caDir))
	second := tlsConfig(t, d)
	if second == first {
		t.Error("a reissued leaf left the TLS config as it was")
	}

	caDir, _ = peerCA(t)
	d.publish(planFor(more), loadPeerMaterial(caDir))
	if tlsConfig(t, d) == second {
		t.Error("a reissued peer leaf left the TLS config as it was")
	}
}

// TestPublishRenewsBeforeExpiry: a leaf is reissued before it expires, though
// nothing else changed.
func TestPublishRenewsBeforeExpiry(t *testing.T) {
	d := testDir(t)
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	d.publish(planFor(app), nil)
	crt := filepath.Join(d.certs, "app.crt")
	for left, renewed := range map[time.Duration]bool{renewBefore + time.Hour: false, renewBefore - time.Hour: true} {
		pair, err := cryptotls.LoadX509KeyPair(crt, filepath.Join(d.certs, "app.key"))
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
		leaf.NotAfter = time.Now().Add(left)
		der, err := x509.CreateCertificate(rand.Reader, leaf, d.ca.cert, leaf.PublicKey, d.ca.key)
		if err != nil {
			t.Fatal(err)
		}
		aged := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		if err := os.WriteFile(crt, aged, 0o644); err != nil {
			t.Fatal(err)
		}
		d.publish(planFor(app), nil)
		if got := !bytes.Equal(mustRead(t, crt), aged); got != renewed {
			t.Errorf("%v before expiry: renewed = %t, want %t", left, got, renewed)
		}
	}
}

// TestPublishFollowsAReplacedCA: a new CA takes effect at the next publish, the
// default certificate included, and one half replaced changes nothing.
func TestPublishFollowsAReplacedCA(t *testing.T) {
	d := testDir(t)
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	d.publish(planFor(app), nil)
	first := tlsConfig(t, d)

	other := testDir(t) // a CA of its own
	for i, f := range [][2]string{{other.caCertPath, d.caCertPath}, {other.caKeyPath, d.caKeyPath}} {
		if err := os.WriteFile(f[1], mustRead(t, f[0]), 0o600); err != nil {
			t.Fatal(err)
		}
		d.publish(planFor(app), nil)
		if got := tlsConfig(t, d); (got == first) != (i == 0) {
			t.Errorf("after %d of the CA's 2 files: TLS config changed = %t", i+1, got != first)
		}
	}
	for _, f := range []string{"app.crt", defaultCertFile} {
		block, _ := pem.Decode(mustRead(t, filepath.Join(d.certs, f)))
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.CheckSignatureFrom(other.ca.cert); err != nil {
			t.Errorf("%s is not signed by the new CA: %v", f, err)
		}
	}
}

// TestPublishAfterLosingTheCA: restarted without its CA, the Watcher keeps the
// leaves it has in service and still removes a departed route's.
func TestPublishAfterLosingTheCA(t *testing.T) {
	d := testDir(t)
	app := routedContainer{name: "app", safe: "app", hosts: []string{"app.test"}, proximo: true}
	db := routedContainer{name: "db", safe: "db", hosts: []string{"db.test"}, proximo: true}
	d.publish(planFor(app, db), nil)

	d = openDynamicDir(d.path, "", "")
	d.publish(planFor(app), nil)
	if got := tlsConfig(t, d); !strings.Contains(got, "- certFile: "+filepath.Join(d.certs, "app.crt")) || strings.Contains(got, "db.crt") {
		t.Errorf("want app's leaf and not db's:\n%s", got)
	}
	if fileExists(filepath.Join(d.certs, "db.crt")) || fileExists(filepath.Join(d.certs, "db.key")) {
		t.Error("the departed route's leaf is still there")
	}
}
