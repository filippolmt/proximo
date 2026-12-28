package docker

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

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
)

// dynamicDir is Traefik's file-provider directory: the router files, the leaf
// certificates and the TLS config that lists them. publish is its one operation,
// and nothing else writes there.
type dynamicDir struct {
	path, certs string
	// caCert and caKey are the local CA. nil without one: routes are then
	// published with no certificate.
	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
	// lastHosts caches the last-issued host set per container (keyed by safe
	// name) so certs are reissued only when a container's hosts change. A
	// peer leaf is keyed "peer:"+safe (":" is never in a safe name) and caches
	// the intermediate's fingerprint with its peer names.
	lastHosts map[string]string
	// defaultIssued records that this process issued the default certificate,
	// so it is issued once per watcher start, under the CA it holds.
	defaultIssued bool
	// authHashes caches the bcrypt hash of each plaintext basic-auth secret
	// (keyed by user+"\x00"+plaintext) so a stable hash is reused across
	// reconciles. bcrypt's random salt would otherwise produce a different hash
	// every pass, rewriting the router file and thrashing Traefik's file-provider
	// reload on every reconcile.
	authHashes map[string]string
}

// openDynamicDir is the dynamic directory at path, its certificates signed by the
// CA in the two files. A CA that cannot be read disables HTTPS certificates.
func openDynamicDir(path, caCertPath, caKeyPath string) *dynamicDir {
	d := &dynamicDir{
		path: path, certs: filepath.Join(path, "certs"),
		lastHosts: map[string]string{}, authHashes: map[string]string{},
	}
	// Sweep temp files a prior crash mid-write may have stranded: atomicWrite
	// removes its own temps, so only a hard kill leaves one behind — one sweep at
	// startup is enough.
	cleanStrayTemps(d.certs, d.path)
	caCert, caKey, err := tls.LoadCA(caCertPath, caKeyPath)
	if err != nil {
		log.Printf("proximo watcher: CA not available, HTTPS certs disabled: %v", err)
		return d
	}
	d.caCert, d.caKey = caCert, caKey
	return d
}

// publish makes the directory serve exactly the plan's routes, with peer leaves
// signed from peer (nil on a machine that does not share). It returns the plan as
// published: a route none of whose passwords could be hashed is withheld from it,
// so its rows and warnings are the ones to report. A failed write is logged and
// tried again at the next publish.
func (d *dynamicDir) publish(plan routePlan, peer *peerMaterial) routePlan {
	plan = d.hashPasswords(plan)
	d.syncRoutes(plan.routes)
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

// syncCerts issues one CA-signed certificate per routed container (SANs = that
// container's hosts), regenerates the Traefik dynamic TLS file listing them all,
// and removes certs for containers no longer routed. A container's cert is
// reissued only when its host set changes.
func (d *dynamicDir) syncCerts(routed []routedContainer, peer *peerMaterial) {
	if d.caCert == nil {
		return
	}
	if err := os.MkdirAll(d.certs, 0o755); err != nil {
		log.Printf("proximo watcher: mkdir certs: %v", err)
		return
	}

	hasDefault := d.syncDefaultCert()

	active := map[string]bool{}
	peerActive := map[string]bool{}
	var entries []routedContainer
	for _, rc := range routed {
		if len(rc.hosts) == 0 {
			continue
		}
		active[rc.safe] = true
		entries = append(entries, rc)
		if d.syncPeerLeaf(rc, peer) {
			peerActive[rc.safe] = true
		}
		d.syncLeaf(rc)
	}

	// Order matters: regenerate the TLS config (dropping references to departed
	// containers) before unlinking their cert files. The reverse order leaves a
	// window where proximo-tls.yml still points at an already-removed .crt, so
	// Traefik's file provider reloads against a missing cert and logs
	// "failed to find any PEM data". Writing the config first makes the
	// intermediate state "cert present but no longer referenced" — harmless.
	d.writeTLSConfig(entries, peerActive, hasDefault)
	d.removeStaleCerts(active)
	d.removeStalePeerLeaves(peerActive)
}

// syncLeaf issues a route's own leaf, signed by the local CA with its hosts as
// SANs, when none is in place for that host set.
func (d *dynamicDir) syncLeaf(rc routedContainer) {
	hosts := append([]string(nil), rc.hosts...)
	sort.Strings(hosts)
	key := strings.Join(hosts, ",")
	crt := filepath.Join(d.certs, rc.safe+".crt")
	pkey := filepath.Join(d.certs, rc.safe+".key")
	if d.lastHosts[rc.safe] == key && fileExists(crt) && fileExists(pkey) {
		return
	}

	certPEM, keyPEM, err := tls.IssueHostCert(d.caCert, d.caKey, hosts)
	if err != nil {
		log.Printf("proximo watcher: issue cert for %s: %v", rc.safe, err)
		return
	}
	if err := atomicWrite(crt, certPEM, 0o644); err != nil {
		log.Printf("proximo watcher: write cert %s: %v", rc.safe, err)
		return
	}
	if err := atomicWrite(pkey, keyPEM, 0o600); err != nil {
		log.Printf("proximo watcher: write key %s: %v", rc.safe, err)
		return
	}
	d.lastHosts[rc.safe] = key
	log.Printf("proximo watcher: issued certificate for %s: %s", rc.safe, key)
}

// syncPeerLeaf issues a shared route's peer leaf: signed by this machine's
// intermediate, its peer names as exact SANs, the intermediate presented after
// it, since a colleague's machine holds only the team root. It is reissued
// when the peer names or the intermediate change, and reports whether a leaf
// is in place.
func (d *dynamicDir) syncPeerLeaf(rc routedContainer, peer *peerMaterial) bool {
	if len(rc.peer) == 0 || peer == nil {
		return false
	}
	hosts := append([]string(nil), rc.peer...)
	sort.Strings(hosts)
	key := peer.fingerprint + ":" + strings.Join(hosts, ",")
	cacheKey := "peer:" + rc.safe
	crt := filepath.Join(d.certs, rc.safe+peerCertSuffix)
	pkey := filepath.Join(d.certs, rc.safe+peerKeySuffix)
	if d.lastHosts[cacheKey] == key && fileExists(crt) && fileExists(pkey) {
		return true
	}
	certPEM, keyPEM, err := tls.IssueHostCert(peer.intermediate, peer.key, rc.peer)
	if err != nil {
		log.Printf("proximo watcher: issue peer certificate for %s: %v", rc.safe, err)
		return false
	}
	if err := atomicWrite(crt, append(certPEM, peer.intPEM...), 0o644); err != nil {
		log.Printf("proximo watcher: write peer cert %s: %v", rc.safe, err)
		return false
	}
	if err := atomicWrite(pkey, keyPEM, 0o600); err != nil {
		log.Printf("proximo watcher: write peer key %s: %v", rc.safe, err)
		return false
	}
	d.lastHosts[cacheKey] = key
	log.Printf("proximo watcher: issued peer certificate for %s: %s", rc.safe, strings.Join(hosts, ","))
	return true
}

// syncDefaultCert issues the nameless default certificate once per watcher
// start, and again should its files disappear. It reports whether this process
// wrote them: a leftover pair from an earlier run may chain to a CA since
// replaced, so a failed issuance never falls back to it.
func (d *dynamicDir) syncDefaultCert() bool {
	crt := filepath.Join(d.certs, defaultCertFile)
	pkey := filepath.Join(d.certs, defaultKeyFile)
	if d.defaultIssued && fileExists(crt) && fileExists(pkey) {
		return true
	}
	d.defaultIssued = false
	certPEM, keyPEM, err := tls.IssueDefaultCert(d.caCert, d.caKey)
	if err != nil {
		log.Printf("proximo watcher: issue default certificate: %v", err)
		return false
	}
	if err := atomicWrite(crt, certPEM, 0o644); err != nil {
		log.Printf("proximo watcher: write default certificate: %v", err)
		return false
	}
	if err := atomicWrite(pkey, keyPEM, 0o600); err != nil {
		log.Printf("proximo watcher: write default key: %v", err)
		return false
	}
	d.defaultIssued = true
	log.Printf("proximo watcher: issued the default certificate")
	return true
}

// writeTLSConfig regenerates proximo-tls.yml listing every per-container
// certificate. The default store holds the nameless default certificate, never
// a route's leaf: a name this machine does not serve gets a certificate that
// names nothing, rather than another route's names or Traefik's built-in
// self-signed default. Should the default be missing, the first (sorted) leaf
// backs the store instead, keeping a trusted issuer. sniStrict is not used: it
// is global, and would turn local clients without SNI into handshake failures.
func (d *dynamicDir) writeTLSConfig(entries []routedContainer, peerActive map[string]bool, hasDefault bool) {
	tlsPath := filepath.Join(d.path, "proximo-tls.yml")
	if len(entries) == 0 && !hasDefault {
		_ = os.Remove(tlsPath)
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].safe < entries[j].safe })

	defCrt, defKey := defaultCertFile, defaultKeyFile
	if !hasDefault {
		log.Printf("proximo watcher: no default certificate; the default store falls back to %s's", entries[0].safe)
		defCrt, defKey = entries[0].safe+".crt", entries[0].safe+".key"
	}
	var b strings.Builder
	b.WriteString("tls:\n")
	b.WriteString("  stores:\n    default:\n      defaultCertificate:\n")
	fmt.Fprintf(&b, "        certFile: %s\n", filepath.Join(d.certs, defCrt))
	fmt.Fprintf(&b, "        keyFile: %s\n", filepath.Join(d.certs, defKey))
	if len(entries) > 0 {
		b.WriteString("  certificates:\n")
	}
	for _, rc := range entries {
		fmt.Fprintf(&b, "    - certFile: %s\n", filepath.Join(d.certs, rc.safe+".crt"))
		fmt.Fprintf(&b, "      keyFile: %s\n", filepath.Join(d.certs, rc.safe+".key"))
		// SNI selects between a route's two leaves: the peer names are on this
		// one only, never on the local CA's.
		if peerActive[rc.safe] {
			fmt.Fprintf(&b, "    - certFile: %s\n", filepath.Join(d.certs, rc.safe+peerCertSuffix))
			fmt.Fprintf(&b, "      keyFile: %s\n", filepath.Join(d.certs, rc.safe+peerKeySuffix))
		}
	}
	if err := writeFileIfChanged(tlsPath, []byte(b.String()), 0o644); err != nil {
		log.Printf("proximo watcher: write tls config: %v", err)
	}
}

// removeStaleCerts deletes cert/key files (and forgets cached host sets) only
// for containers absent from the current routed set. A still-routed container
// keeps its cert: when its host set changes the cert is rewritten in place via
// atomicWrite (see syncCerts), so a host-set change never goes through a
// remove-then-recreate empty-file window — only a genuinely departed container's
// cert is removed here. Callers must run writeTLSConfig first (see syncCerts):
// the certs removed here are already unreferenced by proximo-tls.yml, so
// Traefik's reload on the deletion event never hits a referenced-but-absent cert.
func (d *dynamicDir) removeStaleCerts(active map[string]bool) {
	matches, _ := filepath.Glob(filepath.Join(d.certs, "*.crt"))
	for _, crt := range matches {
		safe := strings.TrimSuffix(filepath.Base(crt), ".crt")
		if active[safe] {
			continue
		}
		pkey := filepath.Join(d.certs, safe+".key")
		_ = os.Remove(crt)
		_ = os.Remove(pkey)
		delete(d.lastHosts, safe)
		log.Printf("proximo watcher: removed certificate for %s", safe)
	}
}

// removeStalePeerLeaves deletes the peer leaf of every route no longer shared,
// so removing proximo.share withdraws it at the next reconcile. Like
// removeStaleCerts, it runs after the TLS config stopped referencing them.
func (d *dynamicDir) removeStalePeerLeaves(active map[string]bool) {
	matches, _ := filepath.Glob(filepath.Join(d.certs, "*"+peerCertSuffix))
	for _, crt := range matches {
		safe := strings.TrimSuffix(filepath.Base(crt), peerCertSuffix)
		if active[safe] {
			continue
		}
		_ = os.Remove(crt)
		_ = os.Remove(filepath.Join(d.certs, safe+peerKeySuffix))
		delete(d.lastHosts, "peer:"+safe)
		log.Printf("proximo watcher: removed peer certificate for %s", safe)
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
