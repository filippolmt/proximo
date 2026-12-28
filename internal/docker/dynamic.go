package docker

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	cryptotls "crypto/tls"
	"crypto/x509"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/filippolmt/proximo/internal/tls"
	"golang.org/x/crypto/bcrypt"
)

const (
	// routerFilePrefix prefixes the per-container Traefik dynamic config files
	// written into the file-provider directory.
	routerFilePrefix = "proximo-route-"

	// defaultCertFile and defaultKeyFile hold the nameless default certificate
	// in the certs directory. The .pem extension keeps them clear of every
	// per-container <safe>.crt/.key pair and of the stale sweep's *.crt glob.
	defaultCertFile = "default.pem"
	defaultKeyFile  = "default-key.pem"
	// dashboardFile is the stable dynamic-config filename of the dashboard
	// self-route. It deliberately does not match the proximo-route-* cleanup
	// glob, so the per-container stale sweep can never collect it.
	dashboardFile = "proximo-dashboard.yml"

	// peerCertSuffix names a shared container's peer leaf in the certs directory,
	// <safe>.peer.pem. It never matches a local <safe>.crt nor the local sweep's
	// *.crt glob, so the two leaves of one route have separate lifecycles.
	peerCertSuffix = ".peer.pem"
	peerKeySuffix  = ".peer-key.pem"

	// tlsDigestPrefix starts the first line of the TLS config, a comment that
	// changes whenever a certificate the config lists does.
	tlsDigestPrefix = "# certificates: "
)

// dynamicDir is Traefik's file-provider directory: the router files, the leaf
// certificates and the TLS config that lists them. publish is its one operation,
// and nothing else writes there.
type dynamicDir struct {
	path, certs string
	// caCertPath and caKeyPath are read again at every publish, so a CA replaced
	// on the host is picked up without a restart.
	caCertPath, caKeyPath string
	// ca is the local CA last read; its cert is nil when none ever was. Routes
	// are then published with no new certificate.
	ca signer
	// caErr is why the CA could not be read, logged when it changes.
	caErr string
	// authHashes caches the bcrypt hash of each plaintext basic-auth secret
	// (keyed by user+"\x00"+plaintext) so a stable hash is reused across
	// reconciles. bcrypt's random salt would otherwise produce a different hash
	// every pass, rewriting the router file and thrashing Traefik's file-provider
	// reload on every reconcile.
	authHashes map[string]string
}

// signer is what a leaf is issued under: a certificate and its key, and the PEM
// presented after the leaf, empty for a CA clients already hold.
type signer struct {
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	chain []byte
}

// openDynamicDir is the dynamic directory at path, its certificates signed by the
// CA in the two files.
func openDynamicDir(path, caCertPath, caKeyPath string) *dynamicDir {
	d := &dynamicDir{
		path: path, certs: filepath.Join(path, "certs"),
		caCertPath: caCertPath, caKeyPath: caKeyPath,
		authHashes: map[string]string{},
	}
	// Sweep temp files a prior crash mid-write may have stranded: atomicWrite
	// removes its own temps, so only a hard kill leaves one behind — one sweep at
	// startup is enough.
	cleanStrayTemps(d.certs, d.path)
	d.readCA()
	return d
}

// readCA reads the local CA. One that cannot be read leaves the last one in use:
// the CLI may be replacing its two files.
func (d *dynamicDir) readCA() {
	cert, key, err := tls.LoadCA(d.caCertPath, d.caKeyPath)
	if err == nil {
		d.ca, d.caErr = signer{cert: cert, key: key}, ""
		return
	}
	if err.Error() == d.caErr {
		return
	}
	d.caErr = err.Error()
	if d.ca.cert != nil {
		log.Printf("proximo watcher: CA not readable, still using the previous one: %v", err)
		return
	}
	log.Printf("proximo watcher: CA not available, HTTPS certs disabled: %v", err)
}

// publish makes the directory serve exactly the plan's routes, with peer leaves
// signed from peer (nil on a machine that does not share). It returns the plan as
// published: a route none of whose passwords could be hashed is withheld from it,
// so its rows and warnings are the ones to report. A failed write is logged and
// tried again at the next publish.
func (d *dynamicDir) publish(plan routePlan, peer *peerMaterial) routePlan {
	plan = d.hashPasswords(plan)
	d.syncRoutes(plan.routes)
	d.readCA()
	d.syncCerts(plan.routes, peer)
	return plan
}

// hashPasswords makes every planned basic-auth password the hash Traefik reads.
// A route left with no credential is withheld before anything is written, which
// may give its hosts to a route not hashed yet: hence the loop, one container
// shorter each time.
func (d *dynamicDir) hashPasswords(plan routePlan) routePlan {
	for {
		failed := map[string]string{}
		for i := range plan.routes {
			rc := &plan.routes[i]
			if len(rc.mw.auth) == 0 {
				continue
			}
			d.materializeAuth(rc)
			if len(rc.mw.auth) == 0 {
				failed[rc.id] = authUnusableNote("no password could be hashed")
			}
		}
		if len(failed) == 0 {
			return plan
		}
		plan = plan.withhold(failed)
	}
}

// materializeAuth replaces each plaintext basic-auth secret in rc with its
// bcrypt hash (the form Traefik's basicAuth consumes), passing through secrets
// already in htpasswd hash form. Hashes are cached per plaintext so the emitted
// router file is byte-stable across reconciles (see dynamicDir.authHashes). A
// hashing failure drops that one credential with a warning, leaving the rest;
// hashPasswords withholds a route left with none.
func (d *dynamicDir) materializeAuth(rc *routedContainer) {
	var kept []authCred // never the label's own slice: the plan still holds it
	for _, c := range rc.mw.auth {
		if c.hashed {
			kept = append(kept, c)
			continue
		}
		key := c.user + "\x00" + c.secret
		h, ok := d.authHashes[key]
		if !ok {
			b, err := bcrypt.GenerateFromPassword([]byte(c.secret), bcrypt.DefaultCost)
			if err != nil {
				log.Printf("proximo watcher: container %s: hashing a %s password: %v; credential dropped", rc.name, proximoAuthLabel, err)
				continue
			}
			h = string(b)
			d.authHashes[key] = h
		}
		kept = append(kept, authCred{user: c.user, secret: h, hashed: true})
	}
	rc.mw.auth = kept
}

// syncRoutes writes one Traefik dynamic config file per proximo-routed
// container (HTTP router + service) and per container with denied native rules,
// and removes stale files for containers that are no longer routed.
func (d *dynamicDir) syncRoutes(routed []routedContainer) {
	active := map[string]bool{}
	for _, rc := range routed {
		if !rc.proximo && rc.denied == nil {
			continue
		}
		config := renderRouter(rc)
		if rc.denied != nil {
			config = renderDeny(rc)
		}
		// Traefik runs the file as a Go template before parsing it as YAML. A
		// "{{" can only come from a label, inside a double-quoted string.
		config = bytes.ReplaceAll(config, []byte("{{"), []byte(`\x7b\x7b`))
		active[rc.safe] = true
		path := filepath.Join(d.path, routerFilePrefix+rc.safe+".yml")
		if rc.internal {
			// The dashboard self-route lives under its own stable filename,
			// outside the proximo-route-* glob, so the stale sweep below can
			// never collect it.
			path = filepath.Join(d.path, dashboardFile)
		}
		if err := writeFileIfChanged(path, config, 0o644); err != nil {
			log.Printf("proximo watcher: write router config %s: %v", rc.safe, err)
		}
	}

	matches, _ := filepath.Glob(filepath.Join(d.path, routerFilePrefix+"*.yml"))
	for _, path := range matches {
		safe := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), routerFilePrefix), ".yml")
		if active[safe] {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("proximo watcher: remove stale router config %s: %v", safe, err)
			continue
		}
		log.Printf("proximo watcher: removed stale router config for %s", safe)
	}
}

// syncCerts gives every routed container a leaf signed by the local CA (SANs =
// that container's hosts), and a shared one a peer leaf, regenerates the Traefik
// dynamic TLS file listing those that load, and removes the leaves of containers
// no longer routed. Without a default certificate, the first (sorted) local leaf
// that loads backs the default store, keeping a trusted issuer.
func (d *dynamicDir) syncCerts(routed []routedContainer, peer *peerMaterial) {
	if d.ca.cert == nil {
		// With no CA and nothing issued earlier there is nothing to serve. Leaves
		// from an earlier run stay in service, and are still cleaned up.
		if _, err := os.Stat(d.certs); err != nil {
			return
		}
	}
	if err := os.MkdirAll(d.certs, 0o755); err != nil {
		log.Printf("proximo watcher: mkdir certs: %v", err)
		return
	}

	var def certPair
	if d.syncDefaultCert() {
		def = d.defaultPair()
	}

	active := map[string]bool{}
	peerActive := map[string]bool{}
	var leaves []certPair
	routed = slices.Clone(routed) // the plan keeps its order
	sort.Slice(routed, func(i, j int) bool { return routed[i].safe < routed[j].safe })
	for _, rc := range routed {
		if len(rc.hosts) == 0 {
			continue
		}
		active[rc.safe] = true
		if pair := d.leafPair(rc.safe); pair.sync(rc.safe, "certificate", slices.Sorted(slices.Values(rc.hosts)), d.ca) {
			leaves = append(leaves, pair)
			if def == (certPair{}) {
				log.Printf("proximo watcher: no default certificate; the default store falls back to %s's", rc.safe)
				def = pair
			}
		}
		if len(rc.peer) == 0 || peer == nil {
			continue
		}
		peerActive[rc.safe] = true
		// A colleague's machine holds only the team root, so the intermediate is
		// presented after the leaf.
		by := signer{cert: peer.intermediate, key: peer.key, chain: peer.intPEM}
		if pair := d.peerPair(rc.safe); pair.sync(rc.safe, "peer certificate", rc.peer, by) {
			leaves = append(leaves, pair)
		}
	}

	// Order matters: regenerate the TLS config (dropping references to departed
	// containers) before unlinking their cert files. The reverse order leaves a
	// window where proximo-tls.yml still points at an already-removed .crt, so
	// Traefik's file provider reloads against a missing cert and logs
	// "failed to find any PEM data". Writing the config first makes the
	// intermediate state "cert present but no longer referenced" — harmless.
	// A config that could not be replaced still references them, so they stay.
	if err := d.writeTLSConfig(def, leaves); err != nil {
		log.Printf("proximo watcher: write tls config: %v", err)
		return
	}
	removeStale(d.leafPair, "certificate", active)
	removeStale(d.peerPair, "peer certificate", peerActive)
}

// certPair is a certificate file and its key's.
type certPair struct{ crt, key string }

func (d *dynamicDir) leafPair(safe string) certPair {
	return certPair{filepath.Join(d.certs, safe+".crt"), filepath.Join(d.certs, safe+".key")}
}

func (d *dynamicDir) defaultPair() certPair {
	return certPair{filepath.Join(d.certs, defaultCertFile), filepath.Join(d.certs, defaultKeyFile)}
}

func (d *dynamicDir) peerPair(safe string) certPair {
	return certPair{filepath.Join(d.certs, safe+peerCertSuffix), filepath.Join(d.certs, safe+peerKeySuffix)}
}

// renewBefore is how long before it expires a certificate is reissued.
const renewBefore = 30 * 24 * time.Hour

// loads reports whether Traefik can load the pair: both files are there, and
// the key is the certificate's.
func (p certPair) loads() bool {
	_, err := cryptotls.LoadX509KeyPair(p.crt, p.key)
	return err == nil
}

// current reports whether the pair on disk is what would be issued now: it
// loads, names exactly hosts, is signed by by, presents its chain and is not
// about to expire. The files are the only record of what was issued, so a
// restart reissues nothing.
func (p certPair) current(hosts []string, by signer) bool {
	c, err := cryptotls.LoadX509KeyPair(p.crt, p.key)
	if err != nil || by.cert == nil {
		return false
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return false
	}
	// The machine key outlives a ceremony: a leaf signed under the previous
	// intermediate still verifies, and only the one presented tells them apart.
	if len(by.chain) > 0 && (len(c.Certificate) < 2 || !bytes.Equal(c.Certificate[1], by.cert.Raw)) {
		return false
	}
	return slices.Equal(slices.Sorted(slices.Values(leaf.DNSNames)), slices.Sorted(slices.Values(hosts))) &&
		leaf.CheckSignatureFrom(by.cert) == nil &&
		time.Until(leaf.NotAfter) > renewBefore
}

// sync issues the leaf of the route safe unless the pair is already current, and
// reports whether there is one to serve: a failed issue leaves the previous one,
// if any, in service and is tried again at the next publish.
func (p certPair) sync(safe, what string, hosts []string, by signer) bool {
	if p.current(hosts, by) {
		return true
	}
	if by.cert == nil {
		return p.loads()
	}
	certPEM, keyPEM, err := tls.IssueHostCert(by.cert, by.key, hosts)
	if err == nil {
		err = p.write(append(certPEM, by.chain...), keyPEM)
	}
	if err != nil {
		log.Printf("proximo watcher: issue %s for %s: %v", what, safe, err)
		return p.loads()
	}
	log.Printf("proximo watcher: issued %s for %s: %s", what, safe, strings.Join(hosts, ","))
	return true
}

// write replaces both files or neither: when the key cannot be written, the
// certificate goes back to what it was. The certificate goes first because the
// stale sweeps look for certificates: a key left alone by a kill would stay.
func (p certPair) write(certPEM, keyPEM []byte) error {
	oldCert, readErr := os.ReadFile(p.crt)
	if err := atomicWrite(p.crt, certPEM, 0o644); err != nil {
		return err
	}
	err := atomicWrite(p.key, keyPEM, 0o600)
	if err == nil {
		return nil
	}
	// Should this fail too, loads tells that the two no longer match.
	if readErr == nil {
		_ = atomicWrite(p.crt, oldCert, 0o644)
	} else {
		_ = os.Remove(p.crt)
	}
	return err
}

// syncDefaultCert issues the nameless default certificate unless the one on disk
// is current, and reports whether it is. Unlike a leaf, one that is not current
// is never served: a pair from an earlier run may chain to a CA since replaced.
func (d *dynamicDir) syncDefaultCert() bool {
	pair := d.defaultPair()
	if pair.current(nil, d.ca) {
		return true
	}
	if d.ca.cert == nil {
		return false
	}
	certPEM, keyPEM, err := tls.IssueDefaultCert(d.ca.cert, d.ca.key)
	if err == nil {
		err = pair.write(certPEM, keyPEM)
	}
	if err != nil {
		log.Printf("proximo watcher: issue default certificate: %v", err)
		return false
	}
	log.Printf("proximo watcher: issued the default certificate")
	return true
}

// writeTLSConfig regenerates proximo-tls.yml from pairs that load: every
// route's leaves, local and peer, and def for the default store, the zero value
// when there is none. The default store holds the nameless default certificate
// rather than a route's leaf: a name this machine does not serve gets a certificate
// that names nothing, rather than another route's names or Traefik's built-in
// self-signed default. Only when it is missing does syncCerts pass a leaf as def.
// sniStrict is not used: it is global, and would turn local clients without SNI
// into handshake failures.
func (d *dynamicDir) writeTLSConfig(def certPair, leaves []certPair) error {
	tlsPath := filepath.Join(d.path, "proximo-tls.yml")
	if len(leaves) == 0 && def == (certPair{}) {
		if err := os.Remove(tlsPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}

	// Traefik watches this directory but not certs/ below it, and the paths stay
	// the same when a certificate is reissued: without this line it would keep
	// serving the old one.
	sum := sha256.New()
	for _, pair := range append([]certPair{def}, leaves...) {
		if pair == (certPair{}) {
			continue
		}
		data, err := os.ReadFile(pair.crt)
		if err != nil {
			return err
		}
		sum.Write(data)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s%x\n", tlsDigestPrefix, sum.Sum(nil))
	b.WriteString("tls:\n")
	if def != (certPair{}) {
		b.WriteString("  stores:\n    default:\n      defaultCertificate:\n")
		fmt.Fprintf(&b, "        certFile: %s\n", def.crt)
		fmt.Fprintf(&b, "        keyFile: %s\n", def.key)
	}
	if len(leaves) > 0 {
		b.WriteString("  certificates:\n")
	}
	// SNI selects between a route's two leaves: the peer names are on the peer
	// one only, never on the local CA's.
	for _, pair := range leaves {
		fmt.Fprintf(&b, "    - certFile: %s\n", pair.crt)
		fmt.Fprintf(&b, "      keyFile: %s\n", pair.key)
	}
	return writeFileIfChanged(tlsPath, []byte(b.String()), 0o644)
}

// removeStale deletes the pairs of every route absent from active: of one no
// longer routed, or for a peer leaf no longer shared. A route still served keeps
// its pair, which certPair.write replaces in place, so a host-set change never
// goes through a remove-then-recreate window. Callers must run writeTLSConfig
// first (see syncCerts): what is removed here is then already unreferenced.
func removeStale(pairOf func(safe string) certPair, what string, active map[string]bool) {
	glob := pairOf("*").crt
	before, after, _ := strings.Cut(glob, "*")
	matches, _ := filepath.Glob(glob)
	for _, crt := range matches {
		safe := strings.TrimSuffix(strings.TrimPrefix(crt, before), after)
		if active[safe] {
			continue
		}
		// The key first: this sweep finds a pair by its certificate.
		pair := pairOf(safe)
		_ = os.Remove(pair.key)
		_ = os.Remove(pair.crt)
		log.Printf("proximo watcher: removed %s for %s", what, safe)
	}
}

// writeFileIfChanged writes data to path only when the current content differs.
// The reconcile loop regenerates every dynamic-config file each pass (30s + on
// Docker events); skipping no-op writes spares Traefik's file-provider watcher
// spurious change events and config reloads. The write itself is atomic so the
// file provider never reloads against a half-written router/TLS file.
func writeFileIfChanged(path string, data []byte, perm os.FileMode) error {
	if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, data) {
		return nil
	}
	return atomicWrite(path, data, perm)
}

// atomicWrite materializes data at path atomically: it writes a temp file in
// path's own directory (so the rename stays on one filesystem), Syncs and Closes
// it, Chmods to mode, then renames it over path. A concurrent reader (Traefik's
// file provider) therefore only ever sees the old complete file or the new
// complete file, never a torn write. The temp file is removed on any error,
// leaving the original untouched. The "*.tmp-*" name matches cleanStrayTemps so a
// temp stranded by a hard crash is swept on the next startup.
func atomicWrite(path string, data []byte, mode os.FileMode) error {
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

// cleanStrayTemps removes leftover atomicWrite temp files. A crash mid-write can
// strand a "*.tmp-*" file; Traefik ignores non-.crt/.yml files so a stray temp is
// inert, but sweeping them keeps the dynamic dir tidy.
func cleanStrayTemps(dirs ...string) {
	for _, dir := range dirs {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.tmp-*"))
		for _, p := range matches {
			_ = os.Remove(p)
		}
	}
}
