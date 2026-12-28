package cli

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/inspect"
	"github.com/moby/moby/api/types/container"
)

var update = flag.Bool("update", false, "rewrite testdata/errors from the current output")

// errorsAt is the instant every fixture is laid out around, and errorsSince the
// --since the tests ask for: an Incident at 13:40 is older than the window.
var errorsAt = time.Date(2026, 8, 31, 14, 0, 0, 0, time.UTC)

const errorsSince = "2026-08-31T13:50:00Z"

// clock is an instant of the fixtures' day, given as 15:04:05.
func clock(v string) time.Time {
	t, err := time.Parse(time.DateTime, "2026-08-31 "+v)
	if err != nil {
		panic(err)
	}
	return t
}

// wroteLine is one line of a container's output, at the instant Docker stamps it.
type wroteLine struct {
	at   time.Time
	text string
}

// fakeMachine is a machine `proximo errors` can be asked about without Docker:
// a daemon with its containers and their output, a hop and a watcher.
type fakeMachine struct {
	containers []container.Summary
	wrote      map[string][]wroteLine // container name -> its output, oldest first
	hop        []inspect.Exchange
	hopStarted time.Time
	incidents  []docker.Incident
	// watcherDown refuses the connection to the Incident store.
	watcherDown    bool
	watcherStarted time.Time
	// logsErr fails reading one container's output back.
	logsErr map[string]bool
	// traefikYML is the static config the running Traefik mounts.
	traefikYML string
}

func (m *fakeMachine) add(name, state string, labels ...string) {
	l := map[string]string{}
	for i := 0; i < len(labels); i += 2 {
		l[labels[i]] = labels[i+1]
	}
	m.containers = append(m.containers, container.Summary{
		ID: name, Names: []string{"/" + name}, Labels: l,
		Created: errorsAt.Add(-time.Hour).Unix(), State: container.ContainerState(state),
	})
}

func composeLabels(project, service string) []string {
	return []string{"com.docker.compose.project", project, docker.ComposeServiceLabel, service}
}

// newFakeMachine is a stack and two projects, shop and blog, both with a web
// claiming web.test. Nothing has happened on it yet.
func newFakeMachine() *fakeMachine {
	m := &fakeMachine{
		wrote: map[string][]wroteLine{}, logsErr: map[string]bool{},
		watcherStarted: errorsAt.Add(-time.Hour), traefikYML: "accessLog:\n  format: json\n",
	}
	m.add("proximo-traefik-1", "running", docker.RoleLabel, "traefik", docker.ComposeServiceLabel, "traefik")
	m.add("proximo-inspector-1", "running", docker.RoleLabel, "inspector", docker.ComposeServiceLabel, "inspector")
	routed := []string{"proximo.hosts", "web.test", "proximo.port", "8080"}
	m.add("shop-web-1", "running", append(composeLabels("shop", "web"), routed...)...)
	m.add("blog-web-1", "running", append(composeLabels("blog", "web"), routed...)...)
	m.add("shop-worker-1", "running", composeLabels("shop", "worker")...)
	m.add("shop-importer-1", "exited", composeLabels("shop", "importer")...)
	return m
}

// requested has Traefik log one Access record.
func (m *fakeMachine) requested(at time.Time, took time.Duration, method, host, path string, code int, backend string) {
	line, err := json.Marshal(map[string]any{
		"StartUTC": at, "Duration": int64(took), "RequestMethod": method, "RequestHost": host,
		"RequestPath": path, "DownstreamStatus": code, "ServiceAddr": backend,
	})
	if err != nil {
		panic(err)
	}
	m.wrote["proximo-traefik-1"] = append(m.wrote["proximo-traefik-1"], wroteLine{at.Add(took), string(line)})
}

func (m *fakeMachine) writes(name, at, text string) {
	m.wrote[name] = append(m.wrote[name], wroteLine{clock(at), text})
}

func (m *fakeMachine) declared(id, at string, service docker.Service, kind docker.IncidentKind, code int) {
	inc := incident(id, service, clock(at), kind)
	inc.ExitCode = code
	m.incidents = append(m.incidents, inc)
}

// ServeHTTP is the Docker daemon.
func (m *fakeMachine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := regexp.MustCompile(`^/v[0-9.]+/`).ReplaceAllString(r.URL.Path, "/")
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	if path == "/_ping" {
		return
	}
	if path == "/containers/json" {
		listed := []container.Summary{}
		for _, c := range m.containers {
			if c.State == container.StateRunning || r.URL.Query().Get("all") == "1" {
				listed = append(listed, c)
			}
		}
		reply(listed)
		return
	}
	name, what, _ := strings.Cut(strings.TrimPrefix(path, "/containers/"), "/")
	switch what {
	case "json":
		var in container.InspectResponse
		in.ID, in.Name = name, "/"+name
		in.Config = &container.Config{}
		for _, c := range m.containers {
			if c.ID == name {
				in.Config.Labels = c.Labels
			}
		}
		in.State = &container.State{StartedAt: errorsAt.Add(-time.Hour).Format(time.RFC3339Nano)}
		in.RestartCount = 2
		if name == "proximo-traefik-1" {
			in.Mounts = []container.MountPoint{{Source: m.traefikYML, Destination: "/etc/traefik/traefik.yml"}}
		}
		reply(in)
	case "logs":
		if m.logsErr[name] {
			http.Error(w, `{"message":"configured logging driver does not support reading"}`, http.StatusInternalServerError)
			return
		}
		m.serveLogs(w, r, m.wrote[name])
	default:
		http.NotFound(w, r)
	}
}

// serveLogs honours the window the way Docker does, so a test reads which lines
// were quoted rather than which window was asked for.
func (m *fakeMachine) serveLogs(w http.ResponseWriter, r *http.Request, lines []wroteLine) {
	q := r.URL.Query()
	bound := func(key string) (time.Time, bool) {
		sec, nsec, _ := strings.Cut(q.Get(key), ".")
		s, err := strconv.ParseInt(sec, 10, 64)
		n, _ := strconv.ParseInt(nsec, 10, 64)
		return time.Unix(s, n), err == nil && s != 0
	}
	var kept []wroteLine
	for _, l := range lines {
		if from, ok := bound("since"); ok && l.at.Before(from) {
			continue
		}
		if to, ok := bound("until"); ok && l.at.After(to) {
			continue
		}
		kept = append(kept, l)
	}
	if q.Get("tail") == "1" && len(kept) > 1 {
		kept = kept[len(kept)-1:]
	}
	for _, l := range kept {
		text := l.text + "\n"
		if q.Get("timestamps") == "1" {
			text = l.at.Format(time.RFC3339Nano) + " " + text
		}
		hdr := [8]byte{1}
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(text)))
		_, _ = w.Write(append(hdr[:], text...))
	}
}

// RoundTrip is the loopback APIs of the hop and the watcher, which the CLI
// reaches on fixed ports a test must not bind.
func (m *fakeMachine) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	switch r.URL.Port() + r.URL.Path {
	case fmt.Sprintf("%d/exchanges", config.InspectAPIPort):
		_ = json.NewEncoder(rec).Encode(m.hop)
	case fmt.Sprintf("%d/dom", config.InspectAPIPort):
		_, _ = rec.WriteString("<html>cart</html>")
	case fmt.Sprintf("%d/info", config.InspectAPIPort):
		_ = json.NewEncoder(rec).Encode(map[string]time.Time{"started": m.hopStarted})
	case fmt.Sprintf("%d/incidents", config.WatcherAPIPort):
		if m.watcherDown {
			return nil, errors.New("connection refused")
		}
		// Windowed as the watcher's own is, so asking for less than everything shows.
		var from time.Time
		if since := r.URL.Query().Get("since"); since != "" {
			d, err := time.ParseDuration(since)
			if err != nil {
				return nil, err
			}
			if d > 0 {
				from = time.Now().Add(-d)
			}
		}
		_ = json.NewEncoder(rec).Encode(docker.IncidentListing{
			Started: m.watcherStarted, Incidents: docker.SelectIncidents(m.incidents, docker.IncidentQuery{Since: from}),
		})
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	return rec.Result(), nil
}

// start puts the machine where the real clients look for one.
func (m *fakeMachine) start(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	yml := filepath.Join(home, "traefik.yml")
	if err := os.WriteFile(yml, []byte(m.traefikYML), 0o600); err != nil {
		t.Fatal(err)
	}
	m.traefikYML = yml
	if err := os.MkdirAll(filepath.Join(home, ".proximo"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `{"tld":"test","machine":"studio-01","peer_suffix":"mesh.internal"}`
	if err := os.WriteFile(filepath.Join(home, ".proximo", "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+srv.Listener.Addr().String())

	transport, local := http.DefaultClient.Transport, time.Local
	http.DefaultClient.Transport, time.Local = m, time.UTC
	t.Cleanup(func() { http.DefaultClient.Transport, time.Local = transport, local })
}

// busyMachine is newFakeMachine with something of every kind in the window.
func busyMachine() *fakeMachine {
	m := newFakeMachine()
	m.writes("proximo-traefik-1", "13:59:00", `{"level":"info","msg":"Configuration loaded"}`)
	m.requested(clock("14:03:00"), 40*time.Millisecond, "GET", "web.studio-01.mesh.internal", "/cart", 502, "shop-web-1:8080")
	m.requested(clock("14:05:01"), 5*time.Millisecond, "GET", "web.test", "/health", 200, "shop-web-1:8080")
	m.requested(clock("14:05:00"), 2*time.Second, "POST", "web.test", "/checkout", 500, "shop-web-1:8080")
	m.requested(clock("14:07:00"), time.Millisecond, "GET", "nowhere.test", "/", 404, "")
	m.requested(clock("14:08:00"), time.Millisecond, "GET", "blog.test", "/", 200, "inspector:8080")
	m.writes("shop-web-1", "14:03:00", "upstream reset")
	m.writes("shop-web-1", "14:05:01", "GET /health")
	m.writes("shop-web-1", "14:05:02", "panic: nil cart")
	m.writes("shop-worker-1", "13:39:00", "an earlier lifetime")
	m.writes("shop-worker-1", "13:41:00", "worker ready")
	m.writes("shop-worker-1", "14:05:08", "out of memory")
	m.declared("i-old", "13:40:00", "shop/worker", docker.IncidentExited, 1)
	m.declared("i-new", "14:05:09", "shop/worker", docker.IncidentExited, 137)
	m.incidents[1].OOM = true
	m.declared("i-web", "14:06:00", "shop/web", docker.IncidentUnhealthy, 0)
	m.hop = []inspect.Exchange{{
		ID: "hop1", At: clock("14:08:00"), Host: "blog.test", Method: "GET", Path: "/", Status: 200,
		Duration: 12 * time.Millisecond, Bytes: 900, Backend: "blog-web-1:8080", HasSnapshot: true,
		Reports: []inspect.Report{{
			At: clock("14:08:01"), Message: "TypeError: x is undefined",
			Frames:      []inspect.Frame{{File: "app.js", Line: 3, Col: 7, Func: "render"}},
			Breadcrumbs: []inspect.Breadcrumb{{Level: "info", Category: "console", Message: "HMR update"}},
		}},
	}}
	return m
}

// ages is the part of a Reading, and of a restart, that moves with the wall clock.
var ages = regexp.MustCompile(`(running for|last wrote|watcher restarted|hop restarted) [0-9hms]+`)

// The whole output of `proximo errors`, text and JSON, byte for byte: it is a
// contract agents parse, so whatever builds the listing must not move it.
func TestErrorsOutput(t *testing.T) {
	quiet := func(m *fakeMachine) { *m = *newFakeMachine() }
	noted := func(m *fakeMachine) {
		quiet(m)
		m.requested(clock("14:03:00"), time.Millisecond, "GET", "web.studio-01.mesh.internal", "/cart", 502, "shop-web-1:8080")
		m.traefikYML = "log:\n"
	}
	for _, tc := range []struct {
		name string
		args []string
		on   func(*fakeMachine)
	}{
		{name: "default"},
		{name: "all", args: []string{"--all"}},
		{name: "limit", args: []string{"--limit", "1"}},
		{name: "host", args: []string{"--host", "web.test"}},
		{name: "service", args: []string{"--service", "worker"}},
		{name: "service-with-exchanges", args: []string{"--service", "shop/web"}},
		{name: "service-ambiguous", args: []string{"--service", "web"}},
		{name: "service-not-running", args: []string{"--service", "shop/importer"}, on: func(m *fakeMachine) {
			m.declared("i-imp", "13:30:00", "shop/importer", docker.IncidentExited, 1)
		}},
		{name: "incidents-unreachable", on: func(m *fakeMachine) { m.watcherDown = true }},
		{name: "access-log-unreadable", on: func(m *fakeMachine) { m.logsErr["proximo-traefik-1"] = true }},
		{name: "stack-down", on: func(m *fakeMachine) { m.containers, m.watcherDown = m.containers[2:], true }},
		{name: "empty", on: quiet},
		{name: "empty-hop-restarted", on: func(m *fakeMachine) {
			quiet(m)
			m.hopStarted = time.Now().Add(-time.Minute)
		}},
		{name: "empty-all", args: []string{"--all"}, on: quiet},
		{name: "empty-service", args: []string{"--service", "worker"}, on: quiet},
		// Every note a listing can carry, in its order. Two cases, because a
		// watcher that cannot be asked cannot say it restarted either.
		{name: "notes-watcher-restarted", args: []string{"--host", "web.test", "--service", "shop/importer"}, on: func(m *fakeMachine) {
			noted(m)
			m.watcherStarted = time.Now().Add(-time.Minute)
			m.declared("i-imp", "13:30:00", "shop/importer", docker.IncidentExited, 1)
		}},
		{name: "notes-watcher-down", args: []string{"--host", "web.test"}, on: func(m *fakeMachine) {
			noted(m)
			m.watcherDown = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := busyMachine()
			if tc.on != nil {
				tc.on(m)
			}
			m.start(t)

			var got bytes.Buffer
			for _, extra := range [][]string{nil, {"--json"}} {
				runErrors(t, &got, append(append([]string{"--since", errorsSince}, tc.args...), extra...)...)
			}
			compareGolden(t, tc.name, ages.ReplaceAllString(got.String(), "$1 <age>"))
		})
	}
}

// until is the right edge of a plain window, which is the instant of the run.
var until = regexp.MustCompile(`→ [0-9:]{8}  \(no Incident`)

// The whole output of `proximo errors transcript`, byte for byte.
func TestErrorsTranscriptOutput(t *testing.T) {
	const checkout = "a04caa21a8a65ff7"
	watcherDown := func(m *fakeMachine) { m.watcherDown = true }
	logDown := func(m *fakeMachine) { m.logsErr["proximo-traefik-1"] = true }
	for _, tc := range []struct {
		name string
		args []string
		on   func(*fakeMachine)
	}{
		{name: "exchange", args: []string{checkout}},
		{name: "exchange-watcher-down", args: []string{checkout}, on: watcherDown},
		{name: "exchange-access-log-unreadable", args: []string{checkout}, on: logDown},
		{name: "exchange-from-the-hop", args: []string{"hop1"}},
		{name: "incident", args: []string{"i-new"}},
		{name: "incident-limit", args: []string{"i-web", "--limit", "12"}},
		// The access log is not needed to resolve an Incident.
		{name: "incident-access-log-unreadable", args: []string{"i-new"}, on: logDown},
		// Not windowed by --since: it is worth resolving while the store holds it.
		{name: "incident-older-than-since", args: []string{"i-old"}},
		{name: "service", args: []string{"--service", "worker"}},
		{name: "service-watcher-down", args: []string{"--service", "worker"}, on: watcherDown},
		{name: "service-ambiguous", args: []string{"--service", "web"}},
		{name: "service-beside-an-id", args: []string{"i-new", "--service", "shop/web"}},
		{name: "unknown", args: []string{"nope"}},
		// An unset shell variable is an id nothing has, not the lack of one.
		{name: "empty-id", args: []string{"", "--service", "worker"}},
		{name: "unknown-watcher-down", args: []string{"nope"}, on: watcherDown},
		{name: "nothing-asked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := busyMachine()
			if tc.on != nil {
				tc.on(m)
			}
			m.start(t)

			var got bytes.Buffer
			runErrors(t, &got, append([]string{"transcript", "--since", errorsSince}, tc.args...)...)
			compareGolden(t, "transcript-"+tc.name, until.ReplaceAllString(got.String(), "→ <now>  (no Incident"))
		})
	}
}

// A Transcript and a DOM may carry credentials, and a file already at the path
// brings its own mode.
func TestErrorsOutIsReadableOnlyByItsOwner(t *testing.T) {
	busyMachine().start(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"transcript": {args: []string{"transcript", "--since", errorsSince, "i-new"}, want: "out of memory"},
		"dom":        {args: []string{"dom", "hop1"}, want: "<html>cart</html>"},
	} {
		for _, exists := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, exists=%v", name, exists), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "out")
				stale := strings.Repeat("stale ", 1000)
				if exists {
					if err := os.WriteFile(path, []byte(stale), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				var got bytes.Buffer
				runErrors(t, &got, append(tc.args, "--out", path)...)
				if strings.Contains(got.String(), tc.want) || strings.Contains(got.String(), "error:") {
					t.Errorf("printed %q, want the content in the file alone", got.String())
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("mode = %v, want 0600", info.Mode().Perm())
				}
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(body), tc.want) || strings.Contains(string(body), "stale") {
					t.Errorf("wrote %q, want %q and nothing of the old file", body, tc.want)
				}
			})
		}
	}
}

// `--out /dev/stdout >> log` names the file the shell opened: it is appended to,
// and its mode is not proximo's to change.
func TestErrorsOutOntoStdoutKeepsWhatTheShellOpened(t *testing.T) {
	busyMachine().start(t)
	path := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(path, []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	stdout := os.Stdout
	os.Stdout = log
	t.Cleanup(func() { os.Stdout = stdout })

	var got bytes.Buffer
	runErrors(t, &got, "transcript", "--since", errorsSince, "i-new", "--out", path)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(body), "kept\n") || !strings.Contains(string(body), "out of memory") {
		t.Errorf("log = %q, want the Transcript after what it held", body)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, %v, want 0644 kept", info.Mode().Perm(), err)
	}
}

// runErrors runs `proximo errors` as a shell would, and appends to got the
// command line, its output and its error.
func runErrors(t *testing.T, got *bytes.Buffer, args ...string) {
	t.Helper()
	fmt.Fprintf(got, "$ proximo errors %s\n", strings.Join(args, " "))
	cmd := newErrorsCmd()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(args)
	cmd.SetOut(got)
	cmd.SetErr(io.Discard)
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		fmt.Fprintf(got, "error: %v\n", err)
	}
}

func compareGolden(t *testing.T, name, out string) {
	t.Helper()
	path := filepath.Join("testdata", "errors", name+".golden")
	if *update {
		if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want) {
		t.Errorf("%s: got\n%s\nwant\n%s", path, out, want)
	}
}
