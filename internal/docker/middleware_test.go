package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"golang.org/x/crypto/bcrypt"
)

func TestParseAuth(t *testing.T) {
	creds, invalid := parseAuth("alice:secret, bob:$2y$pre, broken, :nouser, user:")
	if want := []string{"entry 3: want user:password", "entry 4: want user:password", "entry 5: want user:password"}; !slices.Equal(invalid, want) {
		t.Errorf("invalid = %v, want %v", invalid, want)
	}
	if len(creds) != 2 {
		t.Fatalf("creds = %v, want 2 entries", creds)
	}
	if creds[0] != (authCred{user: "alice", secret: "secret", hashed: false}) {
		t.Errorf("creds[0] = %+v, want plaintext alice:secret", creds[0])
	}
	if creds[1] != (authCred{user: "bob", secret: "$2y$pre", hashed: true}) {
		t.Errorf("creds[1] = %+v, want pre-hashed bob:$2y$pre", creds[1])
	}
}

func TestParseCors(t *testing.T) {
	if spec, empty := parseCors(map[string]string{}); spec != nil || empty {
		t.Errorf("absent label = (%v, empty=%v), want (nil, false)", spec, empty)
	}
	if spec, _ := parseCors(map[string]string{proximoCorsLabel: "true"}); spec == nil || !spec.allowAll {
		t.Errorf("true = %+v, want allowAll", spec)
	}
	spec, _ := parseCors(map[string]string{proximoCorsLabel: "https://app.test, https://b.test"})
	if spec == nil || spec.allowAll || !slices.Equal(spec.origins, []string{"https://app.test", "https://b.test"}) {
		t.Errorf("origin list = %+v, want origins", spec)
	}
	if spec, empty := parseCors(map[string]string{proximoCorsLabel: "  "}); spec != nil || !empty {
		t.Errorf("blank = (%v, empty=%v), want (nil, true)", spec, empty)
	}
}

func TestParseHeaders(t *testing.T) {
	headers, invalid := parseHeaders(map[string]string{
		proximoHeaderPrefix + "X-Env":      "dev",
		proximoHeaderPrefix + "X-App":      "proximo",
		proximoHeaderPrefix + "bad header": "x",
		"proximo.hosts":                    "app.test",
	})
	// Sorted by name: X-App before X-Env.
	if len(headers) != 2 || headers[0] != (headerKV{"X-App", "proximo"}) || headers[1] != (headerKV{"X-Env", "dev"}) {
		t.Errorf("headers = %v, want sorted [X-App X-Env]", headers)
	}
	if !slices.Equal(invalid, []string{"bad header"}) {
		t.Errorf("invalid = %v, want [bad header]", invalid)
	}
}

func TestMiddlewareActiveAndChainOrder(t *testing.T) {
	m := middlewareSet{
		auth:    []authCred{{user: "a", secret: "b"}},
		cors:    &corsSpec{allowAll: true},
		headers: []headerKV{{"X-Env", "dev"}},
	}
	if got := m.active(); !slices.Equal(got, []string{"auth", "cors", "headers"}) {
		t.Errorf("active = %v, want [auth cors headers]", got)
	}
	if got := m.chainRefs("proximo-app"); !slices.Equal(got, []string{"proximo-app-auth", "proximo-app-cors", "proximo-app-headers"}) {
		t.Errorf("chainRefs = %v, want auth/cors/headers refs", got)
	}
	if !(middlewareSet{}).empty() || m.empty() {
		t.Error("empty() wrong for zero/non-zero middlewareSet")
	}
}

// TestActiveMatchesChainRefs: `proximo status` reports m.active() and the
// watcher attaches m.chainRefs(id); both must name the same middlewares in the
// same order for every subset, so status never disagrees with what the watcher
// actually wired (3.2).
func TestActiveMatchesChainRefs(t *testing.T) {
	auth := []authCred{{user: "a", secret: "b"}}
	cors := &corsSpec{allowAll: true}
	hdr := []headerKV{{"X-Env", "dev"}}
	for _, m := range []middlewareSet{
		{},
		{auth: auth},
		{cors: cors},
		{headers: hdr},
		{auth: auth, cors: cors},
		{auth: auth, headers: hdr},
		{cors: cors, headers: hdr},
		{auth: auth, cors: cors, headers: hdr},
	} {
		active := m.active()
		refs := m.chainRefs("proximo-app")
		if len(active) != len(refs) {
			t.Fatalf("active %v and chainRefs %v differ in length for %+v", active, refs, m)
		}
		for i := range active {
			if refs[i] != "proximo-app-"+active[i] {
				t.Errorf("ref %q does not match active %q for %+v", refs[i], active[i], m)
			}
		}
	}
}

// TestRenderRouterMiddlewares: a proximo router with auth + cors + headers
// references the chain in fixed order (before any strip) and emits each
// middleware definition block.
func TestRenderRouterMiddlewares(t *testing.T) {
	rc := routedContainer{
		name: "whoami", safe: "whoami", hosts: []string{"app.test"}, port: 80, proximo: true,
		path: "/api", strip: true,
		mw: middlewareSet{
			auth:    []authCred{{user: "alice", secret: "$2y$hashed", hashed: true}},
			cors:    &corsSpec{allowAll: true},
			headers: []headerKV{{"X-Env", "dev"}},
		},
	}
	out := string(renderRouter(rc))

	// Chain reference order on the websecure router: auth, cors, headers, strip.
	refs := []string{"- proximo-whoami-auth", "- proximo-whoami-cors", "- proximo-whoami-headers", "- proximo-whoami-strip"}
	idx := make([]int, len(refs))
	for i, r := range refs {
		idx[i] = strings.Index(out, r)
		if idx[i] < 0 {
			t.Fatalf("missing chain ref %q\n---\n%s", r, out)
		}
	}
	if !slices.IsSorted(idx) {
		t.Errorf("chain refs out of order: %v\n---\n%s", idx, out)
	}

	for _, w := range []string{
		"basicAuth:",
		`- "alice:$2y$hashed"`,
		"accessControlAllowOriginList:",
		"customResponseHeaders:",
		`X-Env: "dev"`,
	} {
		if !strings.Contains(out, w) {
			t.Errorf("renderRouter missing %q\n---\n%s", w, out)
		}
	}
}

// TestRenderRouterCorsOrigins: an origin-scoped CORS advertises only the listed
// origins, never the permissive wildcard.
func TestRenderRouterCorsOrigins(t *testing.T) {
	rc := routedContainer{
		name: "api", safe: "api", hosts: []string{"api.test"}, port: 80, proximo: true,
		mw: middlewareSet{cors: &corsSpec{origins: []string{"https://app.test"}}},
	}
	out := string(renderRouter(rc))
	if !strings.Contains(out, `- "https://app.test"`) {
		t.Errorf("missing scoped origin\n---\n%s", out)
	}
	if strings.Contains(out, "accessControlAllowOriginList:\n          - \"*\"") {
		t.Errorf("origin-scoped CORS must not advertise wildcard origin\n---\n%s", out)
	}
}

// TestMaterializeAuthHashesAndIsStable: plaintext secrets are bcrypt-hashed (and
// verify against the original), pre-hashed values pass through, and the cached
// hash is byte-stable across reconciles so the router file does not churn.
func TestMaterializeAuthHashesAndIsStable(t *testing.T) {
	w := &Watcher{authHashes: map[string]string{}}
	rc := routedContainer{name: "app", mw: middlewareSet{auth: []authCred{
		{user: "alice", secret: "secret"},
		{user: "bob", secret: "$2y$alreadyhashed", hashed: true},
	}}}

	w.materializeAuth(&rc)
	if len(rc.mw.auth) != 2 {
		t.Fatalf("auth = %v, want 2 creds", rc.mw.auth)
	}
	alice := rc.mw.auth[0]
	if !alice.hashed || alice.secret == "secret" {
		t.Errorf("alice not hashed: %+v", alice)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(alice.secret), []byte("secret")); err != nil {
		t.Errorf("alice hash does not verify against plaintext: %v", err)
	}
	if rc.mw.auth[1].secret != "$2y$alreadyhashed" {
		t.Errorf("pre-hashed secret should pass through, got %q", rc.mw.auth[1].secret)
	}

	// Re-materializing the same plaintext returns the cached hash unchanged.
	rc2 := routedContainer{name: "app", mw: middlewareSet{auth: []authCred{{user: "alice", secret: "secret"}}}}
	w.materializeAuth(&rc2)
	if rc2.mw.auth[0].secret != alice.secret {
		t.Errorf("hash not stable across reconciles: %q != %q", rc2.mw.auth[0].secret, alice.secret)
	}
}

// TestClassifyMiddlewares: classify parses middlewares on the proximo path,
// records per-middleware invalid entries, and a single invalid middleware leaves
// the route and the other middlewares intact (2.5).
func TestClassifyMiddlewares(t *testing.T) {
	c := makeSummary(map[string]string{
		proximoHostsLabel:             "app.test",
		proximoPortLabel:              "8080",
		proximoAuthLabel:              "alice:secret, broken", // one valid, one without a colon
		proximoCorsLabel:              "true",                 // valid
		proximoHeaderPrefix + "X-Env": "dev",                  // valid
	})
	rc, ok, info := classify(context.Background(), failInspect(t), c, "test")
	if !ok {
		t.Fatal("container with one invalid middleware should still route")
	}
	if len(rc.mw.auth) != 1 {
		t.Errorf("the valid credential should survive the invalid one, got %v", rc.mw.auth)
	}
	if rc.mw.cors == nil || len(rc.mw.headers) != 1 {
		t.Errorf("valid cors/header middlewares should survive an invalid auth: %+v", rc.mw)
	}
	if !slices.Equal(info.middleware.invalidAuth, []string{"entry 2: want user:password"}) {
		t.Errorf("invalidAuth = %v, want entry 2", info.middleware.invalidAuth)
	}
}

// TestNativeRouteAskingForAuthIsNotRouted: proximo cannot put proximo.auth in
// front of a traefik.* rule, so such a container is not classified as served.
func TestNativeRouteAskingForAuthIsNotRouted(t *testing.T) {
	c := makeSummary(map[string]string{
		enableLabel:                   "true",
		"traefik.http.routers.w.rule": "Host(`x.test`)",
		proximoAuthLabel:              "alice:secret",
	})
	if rc, ok, _ := classify(context.Background(), failInspect(t), c, "test"); ok || len(rc.natives) != 0 {
		t.Errorf("a native route asking for proximo.auth was classified as served: %+v", rc)
	}
}

// authPass is one reconcile over a single container carrying labels: the router
// file written for it ("" when it has none), its status row and the log.
func authPass(t *testing.T, w *Watcher, labels map[string]string) (router string, row Route, logs string) {
	t.Helper()
	f := newFakeDocker()
	f.containers = []container.Summary{
		{ID: "traefikcid", Names: []string{"/traefik"}, Labels: map[string]string{RoleLabel: traefikRole}},
		{ID: "appcid", Names: []string{"/app"}, Labels: labels},
	}
	w.cli = f
	if w.authHashes == nil {
		w.authHashes = map[string]string{}
	}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	if err := w.reconcile(t.Context()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(w.dynamicDir, routerFilePrefix+"app.yml"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var rows []Route
	for _, r := range planRoutes(t.Context(), f.ContainerInspect, f.containers, "test", w.peer.Names()).rows {
		if r.Container == "app" {
			rows = append(rows, r)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("status rows for app = %+v, want one", rows)
	}
	return string(raw), rows[0], buf.String()
}

func authLabels(auth string) map[string]string {
	return map[string]string{proximoHostsLabel: "app.test", proximoPortLabel: "8080", proximoAuthLabel: auth}
}

// TestReconcileWithholdsARouteWithNoUsableCredential: a route that asks for
// authentication is never served without it. The Watcher withdraws the router
// it had written, on the local and the peer names alike, and status flags the
// row with the cause and never the secret.
func TestReconcileWithholdsARouteWithNoUsableCredential(t *testing.T) {
	long := strings.Repeat("hunter2", 11) // 77 bytes
	for name, tc := range map[string]struct {
		auth, cause string
		secrets     []string
	}{
		"over-long":          {"alice:" + long, "entry 1: password over 72 bytes", []string{"hunter2"}},
		"over-long in bytes": {"alice:" + strings.Repeat("é", 37), "entry 1: password over 72 bytes", []string{"é"}},
		"malformed":          {"s3cret, :s3cret", "entry 2: want user:password", []string{"s3cret"}},
		"no password":        {"alice:", "entry 1: want user:password", nil},
		"blank":              {"  ", "the label is blank", nil},
		"empty":              {"", "the label is blank", nil},
		"only separators":    {" , ", "the label is blank", nil},
	} {
		for _, shared := range []bool{false, true} {
			t.Run(name+map[bool]string{true: " shared"}[shared], func(t *testing.T) {
				w := plainWatcher(t, nil)
				good, bad := authLabels("alice:ok"), authLabels(tc.auth)
				if shared {
					w, _ = peerWatcher(t)
					good[proximoShareLabel], bad[proximoShareLabel] = "true", "true"
				}

				router, row, _ := authPass(t, w, good)
				if router == "" || row.Kind() != RowServed || shared != strings.Contains(router, "app.studio-01.mesh.internal") {
					t.Fatalf("precondition: want a served route, on its peer name only when shared; row %+v\n%s", row, router)
				}

				router, row, logs := authPass(t, w, bad)
				if router != "" {
					t.Errorf("a route without its authentication was written:\n%s", router)
				}
				if certs, _ := filepath.Glob(filepath.Join(w.dynamicDir, "certs", "app*")); len(certs) != 0 {
					t.Errorf("certificates kept for a withheld route: %v", certs)
				}
				if row.Kind() != RowFlagged || row.Host != "app.test" || row.URL != "" || row.Peer != "" {
					t.Errorf("row = %+v, want app.test flagged and served on no name", row)
				}
				for what, text := range map[string]string{"note": row.Note, "log": logs} {
					if !strings.Contains(text, proximoAuthLabel) || !strings.Contains(text, tc.cause) {
						t.Errorf("%s does not name the cause %q: %s", what, tc.cause, text)
					}
					for _, s := range tc.secrets {
						if strings.Contains(text, s) {
							t.Errorf("%s prints the secret: %s", what, text)
						}
					}
				}
			})
		}
	}
}

// TestReconcileKeepsTheUsableCredentials: a bad credential among good ones is
// dropped with a warning and the route is served to the rest. A pre-hashed
// secret is not a bcrypt input, so the 72-byte limit does not apply to it.
func TestReconcileKeepsTheUsableCredentials(t *testing.T) {
	atLimit, over := strings.Repeat("a", 72), strings.Repeat("hunter2", 11)
	preHashed := "$2y$" + strings.Repeat("h", 80)

	w := plainWatcher(t, nil)
	router, row, logs := authPass(t, w, authLabels("alice:"+atLimit+", bob:"+over+", s3cret, carol:"+preHashed))
	if row.Kind() != RowServed || !slices.Equal(row.Middlewares, []string{"auth"}) {
		t.Errorf("row = %+v, want served with auth", row)
	}
	for _, want := range []string{"- proximo-app-auth", `"alice:$2a$`, `"carol:` + preHashed + `"`} {
		if !strings.Contains(router, want) {
			t.Errorf("router misses %q:\n%s", want, router)
		}
	}
	if strings.Contains(router, "bob") {
		t.Errorf("the over-long credential was kept:\n%s", router)
	}
	for _, want := range []string{"entry 2: password over 72 bytes", "entry 3: want user:password"} {
		if !strings.Contains(logs, want) {
			t.Errorf("log misses %q:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "hunter2") || strings.Contains(logs, "s3cret") {
		t.Errorf("log prints a secret:\n%s", logs)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

// TestReconcileWithholdsARouteWhoseHashingFails: bcrypt salts from rand.Reader,
// so an entropy failure stands in for any hashing error the label's own
// validation cannot foresee.
func TestReconcileWithholdsARouteWhoseHashingFails(t *testing.T) {
	old := rand.Reader
	t.Cleanup(func() { rand.Reader = old })
	rand.Reader = failingReader{}

	w := plainWatcher(t, nil)
	w.inventoryDir = t.TempDir()
	// The inventory, not the status rows: only the Watcher hashes, so only it knows.
	inventory := func() string {
		raw, err := os.ReadFile(filepath.Join(w.inventoryDir, InventoryFile))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	router, _, logs := authPass(t, w, authLabels("alice:s3cret"))
	if inv := inventory(); !strings.Contains(inv, `"claimed": "app.test"`) || !strings.Contains(inv, `"warning": "not served — proximo.auth`) ||
		strings.Contains(inv, `"bare": "app.test"`) || strings.Contains(inv, "s3cret") {
		t.Errorf("want app.test flagged with the cause and no secret:\n%s", inv)
	}
	if router != "" {
		t.Errorf("a route without its authentication was written:\n%s", router)
	}
	if !strings.Contains(logs, "not routed") || strings.Contains(logs, "s3cret") {
		t.Errorf("log must say the route is withheld and print no secret:\n%s", logs)
	}

	// A credential that needs no hashing is still enough to serve the route.
	if router, _, _ = authPass(t, w, authLabels("alice:s3cret, bob:$2y$pre")); !strings.Contains(router, `"bob:$2y$pre"`) || strings.Contains(router, "alice") {
		t.Errorf("want the route served to bob alone:\n%s", router)
	}
	if inv := inventory(); !strings.Contains(inv, `"bare": "app.test"`) || strings.Contains(inv, "warning") {
		t.Errorf("want app.test served and no longer flagged:\n%s", inv)
	}
}

// TestReconcileTCPRouteIgnoresAnUnusableAuth: SNI routing has no HTTP layer, so
// the label is ignored with a warning whatever it holds.
func TestReconcileTCPRouteIgnoresAnUnusableAuth(t *testing.T) {
	for _, auth := range []string{"alice:ok", "s3cret", ""} {
		router, row, logs := authPass(t, plainWatcher(t, nil), map[string]string{
			proximoHostsLabel: "app.test", proximoTCPPortLabel: "5432", proximoAuthLabel: auth,
		})
		if !strings.Contains(router, "HostSNI(`app.test`)") || row.Kind() != RowServed {
			t.Errorf("proximo.auth=%q: want the TCP route served, row %+v\n%s", auth, row, router)
		}
		if !strings.Contains(logs, "set on a TCP route but ignored") || strings.Contains(logs, "s3cret") {
			t.Errorf("proximo.auth=%q: want an ignored warning and no secret:\n%s", auth, logs)
		}
	}
}

// TestWithheldRouteKeepsItsNativeClaims: Traefik's own provider serves a
// container's traefik.* rule whether or not proximo withholds its route, so
// status lists the host as served and another container claiming it withdraws.
func TestWithheldRouteKeepsItsNativeClaims(t *testing.T) {
	for name, tc := range map[string]struct {
		label, value string
		flagged      bool // an invalid proximo.path has no row of its own
	}{
		"unresolved port": {proximoPortLabel, "nope", true},
		"invalid path":    {proximoPathLabel, "nope", false},
	} {
		t.Run(name, func(t *testing.T) {
			labels := map[string]string{
				proximoHostsLabel: "app.test", proximoPortLabel: "8080",
				enableLabel: "true", "traefik.http.routers.app.rule": "Host(`app.test`)",
			}
			labels[tc.label] = tc.value
			f := newFakeDocker()
			f.containers = []container.Summary{
				{ID: "traefikcid", Names: []string{"/traefik"}, Labels: map[string]string{RoleLabel: traefikRole}},
				{ID: "appcid1", Names: []string{"/app-1"}, Labels: labels},
				{ID: "appcid2", Names: []string{"/app-2"}, Labels: labels}, // a replica, withheld alike
				{ID: "othercid", Names: []string{"/other"}, Labels: map[string]string{proximoHostsLabel: "app.test", proximoPortLabel: "80"}},
			}
			w := plainWatcher(t, f)
			w.inventoryDir = t.TempDir()
			if err := w.reconcile(t.Context()); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if files, _ := filepath.Glob(filepath.Join(w.dynamicDir, routerFilePrefix+"*")); len(files) != 0 {
				t.Errorf("routers written beside the native rule: %v", files)
			}

			rows := planRoutes(t.Context(), f.ContainerInspect, f.containers, "test", PeerNames{}).rows
			has := func(name string, kind RowKind) bool {
				return slices.ContainsFunc(rows, func(r Route) bool {
					return r.Container == name && r.Host == "app.test" && r.Kind() == kind &&
						(kind != RowFlagged || strings.Contains(r.Note, "traefik.* rule"))
				})
			}
			for _, app := range []string{"app-1", "app-2"} {
				if !has(app, RowServed) || has(app, RowFlagged) != tc.flagged {
					t.Errorf("%s: want app.test served by its native rule, and flagged=%v naming it: %+v", app, tc.flagged, rows)
				}
			}
			if !has("other", RowCollision) || has("other", RowServed) {
				t.Errorf("other must withdraw from the native rule's host: %+v", rows)
			}
		})
	}
}

// TestTemplateBracesInALabelAreEscaped: Traefik runs a dynamic file as a Go
// template, and one it cannot run costs every route in the directory.
func TestTemplateBracesInALabelAreEscaped(t *testing.T) {
	labels := authLabels("al{{{ice:$2y$pre")
	labels[proximoHeaderPrefix+"X-T"] = "{{ nope }}"
	router, _, _ := authPass(t, plainWatcher(t, nil), labels)
	if strings.Contains(router, "{{") || !strings.Contains(router, `"\x7b\x7b nope }}"`) || !strings.Contains(router, `"al\x7b\x7b{ice:$2y$pre"`) {
		t.Errorf("a label's braces reach Traefik's template engine:\n%s", router)
	}
}

// denyFiles is the content of every deny file the Watcher keeps, joined.
func denyFiles(t *testing.T, w *Watcher) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(w.dynamicDir, routerFilePrefix+"deny-*.yml"))
	var out string
	for _, f := range files {
		out += string(mustRead(t, f))
	}
	return out
}

// TestReconcileDeniesNativeRulesAskingForAuth: Traefik serves a traefik.* rule
// by itself and cannot apply proximo.auth to it, so the Watcher outranks it with
// a router that refuses every client, and status says the host is blocked.
func TestReconcileDeniesNativeRulesAskingForAuth(t *testing.T) {
	const rule = "traefik.http.routers.app.rule"
	for name, tc := range map[string]struct {
		labels map[string]string // proximo.auth is blank unless set
		rules  []string          // denied, as written in the file; none means no file
		prio   string            // of the first rule
		hosts  []string          // of the blocked rows
		served []string          // hosts still served by the container
	}{
		"blank":     {map[string]string{rule: "Host(`app.test`)"}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, nil},
		"malformed": {map[string]string{rule: "Host(`app.test`)", proximoAuthLabel: "s3cret"}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, nil},
		"valid":     {map[string]string{rule: "Host(`app.test`)", proximoAuthLabel: "alice:ok"}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, nil},
		"beside a proximo route": {map[string]string{
			rule: "Host(`app.test`)", proximoHostsLabel: "ok.test", proximoPortLabel: "80", proximoAuthLabel: "alice:ok",
		}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, []string{"ok.test"}},
		"proximo disabled": {map[string]string{
			rule: "Host(`app.test`)", proximoHostsLabel: "ok.test", proximoEnableLabel: "false",
		}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, nil},
		"unresolved port": {map[string]string{
			rule: "Host(`app.test`)", proximoHostsLabel: "ok.test", proximoPortLabel: "nope", proximoAuthLabel: "alice:ok",
		}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, nil},
		"no rule":             {nil, []string{"\"Host(`my-app`)\""}, "15", []string{"my-app"}, nil},
		"no rule in compose":  {map[string]string{composeProjectLabel: "my_shop", ComposeServiceLabel: "web.v1"}, []string{"\"Host(`web-v1-my-shop`)\""}, "23", []string{"web-v1-my-shop"}, nil},
		"router with no rule": {map[string]string{"traefik.http.routers.app.entrypoints": "web"}, []string{"\"Host(`my-app`)\""}, "15", []string{"my-app"}, nil},
		"path and priority": {map[string]string{
			rule: "Host(`app.test`) && PathPrefix(`/api`)", "traefik.http.routers.app.priority": "500",
		}, []string{"\"Host(`app.test`) && PathPrefix(`/api`)\""}, "501", []string{"app.test"}, nil},
		"no host in the rule": {map[string]string{rule: "PathPrefix(`/api`)"}, []string{"\"PathPrefix(`/api`)\""}, "19", []string{""}, nil},
		"several routers": {map[string]string{
			rule: "Host(`app.test`)", "traefik.http.routers.b.rule": "Host(`b.test`)",
		}, []string{"\"Host(`app.test`)\"", "\"Host(`b.test`)\""}, "17", []string{"app.test", "b.test"}, nil},
		// Traefik reads the keys under traefik. in any case, and any ParseBool truth.
		"key case and enable=1": {map[string]string{
			enableLabel: "1", "traefik.HTTP.Routers.app.Rule": "Host(`app.test`)",
		}, []string{"\"Host(`app.test`)\""}, "17", []string{"app.test"}, nil},
		// The file provider runs each file as a Go template before parsing it.
		"quotes and template braces": {map[string]string{
			rule: "Host(`app.test`) && Query(\"a\", \"{{b}}\")\n",
		}, []string{`"Host(` + "`app.test`" + `) && Query(\"a\", \"\x7b\x7bb}}\")\n"`}, "41", []string{"app.test"}, nil},
		"old rule syntax": {map[string]string{
			rule: "Host(`app.test`)", "traefik.http.routers.app.ruleSyntax": "v2",
		}, []string{"\"Host(`app.test`)\"\n      ruleSyntax: \"v2\""}, "17", []string{"app.test"}, nil},

		"tcp only":     {map[string]string{"traefik.tcp.routers.db.rule": "HostSNI(`db.test`)"}, nil, "", nil, nil},
		"one-off":      {map[string]string{rule: "Host(`app.test`)", composeOneOffLabel: "True"}, nil, "", nil, nil},
		"not enabled":  {map[string]string{rule: "Host(`app.test`)", enableLabel: "false"}, nil, "", nil, nil},
		"two services": {map[string]string{"traefik.http.services.a.loadbalancer.server.port": "1", "traefik.http.services.b.loadbalancer.server.port": "2"}, nil, "", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			labels := map[string]string{enableLabel: "true", proximoAuthLabel: ""}
			maps.Copy(labels, tc.labels)
			f := newFakeDocker()
			// Links put another name first; Traefik reads the container's own. An
			// unhealthy one stays blocked: Traefik may serve it before the Watcher.
			f.containers = []container.Summary{
				{ID: "traefikcid", Names: []string{"/traefik"}, Labels: map[string]string{RoleLabel: traefikRole}},
				{ID: "appcid", Names: []string{"/my_app"}, Labels: labels},
			}
			w := testWatcher(t)
			w.cli, w.authHashes = f, map[string]string{}
			for _, health := range []*container.HealthSummary{nil, {Status: container.Unhealthy}} {
				f.containers[1].Health = health
				if err := w.reconcile(t.Context()); err != nil {
					t.Fatal(err)
				}
				got := denyFiles(t, w)
				if n := strings.Count(got, "      rule: "); n != 2*len(tc.rules) {
					t.Fatalf("%d deny routers, want one per entrypoint for %d rules:\n%s", n, len(tc.rules), got)
				}
				for _, r := range tc.rules {
					if strings.Count(got, "      rule: "+r+"\n") != 2 {
						t.Errorf("no deny router per entrypoint for %s:\n%s", r, got)
					}
				}
				if tc.rules != nil && !strings.Contains(got, "      priority: "+tc.prio+"\n") {
					t.Errorf("want priority %s, one above the native router's:\n%s", tc.prio, got)
				}
				var blocked, served []string
				for _, r := range planRoutes(t.Context(), f.ContainerInspect, f.containers, "test", PeerNames{}).rows {
					if r.Container != "my_app" {
						continue
					}
					switch {
					case r.Kind() == RowServed:
						served = append(served, r.Host)
					case strings.Contains(r.Note, "blocked"):
						if r.URL != "" || !strings.Contains(r.Note, proximoAuthLabel) || !strings.Contains(r.Note, proximoHostsLabel) {
							t.Errorf("row = %+v, want no URL and a note naming both labels", r)
						}
						blocked = append(blocked, r.Host)
					}
				}
				if !slices.Equal(blocked, tc.hosts) {
					t.Errorf("blocked rows for %v, want %v", blocked, tc.hosts)
				}
				if health == nil && !slices.Equal(served, tc.served) {
					t.Errorf("served rows for %v, want %v", served, tc.served)
				}
			}

			delete(labels, proximoAuthLabel)
			if err := w.reconcile(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := denyFiles(t, w); got != "" {
				t.Errorf("deny file kept once proximo.auth is gone:\n%s", got)
			}
		})
	}
}

// TestDeniedNativeHostIsStillClaimed: the rule still stands in Traefik, so
// another container claiming its host withdraws rather than reading as served
// behind a router that refuses it.
func TestDeniedNativeHostIsStillClaimed(t *testing.T) {
	f := newFakeDocker()
	f.containers = []container.Summary{
		{ID: "traefikcid", Names: []string{"/traefik"}, Labels: map[string]string{RoleLabel: traefikRole}},
		{ID: "appcid", Names: []string{"/app"}, Labels: map[string]string{
			proximoHostsLabel: "app.test, ok.test", proximoPortLabel: "80", proximoAuthLabel: "alice:ok",
			composeProjectLabel: "shop", enableLabel: "true", "traefik.http.routers.app.rule": "Host(`app.test`)",
		}},
		{ID: "othercid", Names: []string{"/other"}, Labels: map[string]string{proximoHostsLabel: "app.test", proximoPortLabel: "80"}},
	}
	w := testWatcher(t)
	w.cli, w.authHashes = f, map[string]string{}
	if err := w.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(w.dynamicDir, routerFilePrefix+"other.yml")) {
		t.Error("other must withdraw from app.test")
	}
	for _, r := range planRoutes(t.Context(), f.ContainerInspect, f.containers, "test", PeerNames{}).rows {
		if r.Host == "app.test" && r.Kind() == RowServed {
			t.Errorf("app.test is blocked and listed as served: %+v", r)
		}
		if r.Container == "app" && r.Collision && r.Qualified != "app.shop.test" {
			t.Errorf("the collision row lost the qualified host the container keeps: %+v", r)
		}
	}
}
