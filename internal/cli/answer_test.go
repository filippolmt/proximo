package cli

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/inspect"
	"github.com/filippolmt/proximo/internal/transcript"
	"github.com/moby/moby/client"
)

// sources is the machine as answerTo reads it.
func (m *fakeMachine) sources(t *testing.T) sources {
	t.Helper()
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	cli, err := client.New(client.WithHost("tcp://" + srv.Listener.Addr().String()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cli.Close() })
	r, err := transcript.NewReader(t.Context(), cli)
	if err != nil {
		t.Fatal(err)
	}
	return sources{
		containers: r,
		hop:        func(time.Time) []inspect.Exchange { return m.hop },
		incidents: func(context.Context) (docker.IncidentListing, error) {
			if m.watcherDown {
				return docker.IncidentListing{}, errors.New("connection refused")
			}
			return docker.IncidentListing{Started: m.watcherStarted, Incidents: m.incidents}, nil
		},
		config: func() (config.Config, error) {
			return config.Config{TLD: "test", Machine: "studio-01", PeerSuffix: "mesh.internal"}, nil
		},
		contestedHost: func(context.Context, string) string { return "" },
		accessLogged:  func(context.Context) (bool, error) { return true, nil },
		stack:         func(context.Context) (docker.StackInfo, error) { return docker.StackInfo{Running: true}, nil },
		hopUptime: func() time.Duration {
			if m.hopStarted.IsZero() {
				return 0
			}
			return time.Since(m.hopStarted)
		},
	}
}

// ask answers q, over the window the fixtures are laid out in.
func (m *fakeMachine) ask(t *testing.T, q question) (answer, error) {
	t.Helper()
	q.since = clock("13:50:00")
	return answerTo(t.Context(), q, m.sources(t))
}

func mustAsk(t *testing.T, m *fakeMachine, q question) answer {
	t.Helper()
	a, err := m.ask(t, q)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func incidentIDs(a answer) []string {
	out := []string{}
	for _, inc := range a.Incidents {
		out = append(out, inc.ID)
	}
	return out
}

// The container a restart policy reuses keeps its whole output, so only the
// previous Incident keeps an earlier lifetime out of the quote, listed or not.
func TestAnIncidentQuotesNothingFromBeforeItsPredecessor(t *testing.T) {
	for name, tc := range map[string]struct {
		previous string
		limit    int
	}{
		"older than --since":   {previous: "13:40:00"},
		"held back by --limit": {previous: "13:55:00", limit: 1},
	} {
		t.Run(name, func(t *testing.T) {
			m := newFakeMachine()
			m.writes("shop-worker-1", "13:39:00", "an earlier lifetime")
			m.writes("shop-worker-1", "14:05:08", "out of memory")
			m.declared("previous", tc.previous, "shop/worker", docker.IncidentExited, 1)
			m.declared("listed", "14:05:09", "shop/worker", docker.IncidentExited, 137)

			a := mustAsk(t, m, question{limit: tc.limit})
			if got := incidentIDs(a); !slices.Equal(got, []string{"listed"}) {
				t.Errorf("listed Incidents = %v, want only the one asked for", got)
			}
			if got := a.Transcripts["listed"].Head; !slices.Equal(got, []string{"out of memory"}) {
				t.Errorf("quoted %q, want only the lifetime this Incident ended", got)
			}
		})
	}
}

// Every filter that hides the other request must leave its overlap counted: its
// lines are in the quote either way.
func TestAnOverlapCountsAnExchangeTheFilterLeftOut(t *testing.T) {
	for name, tc := range map[string]struct {
		q          question
		host       string
		statusCode int
	}{
		"a clean one":          {host: "web.test", statusCode: 200},
		"another host":         {q: question{host: "web.test"}, host: "web.shop.test", statusCode: 500},
		"one beyond the limit": {q: question{limit: 1}, host: "web.test", statusCode: 500},
	} {
		t.Run(name, func(t *testing.T) {
			m := newFakeMachine()
			m.requested(clock("14:05:00"), time.Second, "GET", tc.host, "/other", tc.statusCode, "shop-web-1:8080")
			m.requested(clock("14:05:01"), time.Second, "POST", "web.test", "/checkout", 500, "shop-web-1:8080")

			a := mustAsk(t, m, tc.q)
			if len(a.Exchanges) != 1 || a.Exchanges[0].Path != "/checkout" {
				t.Fatalf("listed %+v, want only /checkout", a.Exchanges)
			}
			if got := a.Transcripts[a.Exchanges[0].ID].Overlap; got != 1 {
				t.Errorf("Overlap = %d, want 1", got)
			}
		})
	}
}

func TestAHostKeepsOnlyTheIncidentsOfTheServicesServingIt(t *testing.T) {
	m := newFakeMachine()
	m.requested(clock("14:05:00"), time.Second, "GET", "web.test", "/", 502, "shop-web-1:8080")
	m.requested(clock("14:05:00"), time.Second, "GET", "blog.test", "/", 502, "blog-web-1:8080")
	m.declared("i-shop", "14:04:00", "shop/web", docker.IncidentExited, 1)
	m.declared("i-blog", "14:04:01", "blog/web", docker.IncidentExited, 1)
	m.declared("i-worker", "14:04:02", "shop/worker", docker.IncidentExited, 1)

	a := mustAsk(t, m, question{host: "web.test"})
	if len(a.Exchanges) != 1 || a.Exchanges[0].Host != "web.test" {
		t.Errorf("Exchanges = %+v, want the one on web.test", a.Exchanges)
	}
	if got := incidentIDs(a); !slices.Equal(got, []string{"i-shop"}) {
		t.Errorf("Incidents = %v, want only shop/web's", got)
	}
	// Nothing served the host, so no Incident can be attributed to it.
	if got := incidentIDs(mustAsk(t, m, question{host: "nowhere.test"})); len(got) != 0 {
		t.Errorf("Incidents = %v for a host nothing served", got)
	}
}

// The Service behind a host is behind it whether its requests failed or not, and
// whether or not they are listed.
func TestAHostFindsItsServicesFromRequestsTheListingLeavesOut(t *testing.T) {
	m := newFakeMachine()
	m.requested(clock("14:05:00"), time.Second, "GET", "web.test", "/", 200, "shop-web-1:8080")
	m.declared("i-shop", "14:06:00", "shop/web", docker.IncidentExited, 1)

	a := mustAsk(t, m, question{host: "web.test"})
	if got := incidentIDs(a); len(a.Exchanges) != 0 || !slices.Equal(got, []string{"i-shop"}) {
		t.Errorf("clean request: Exchanges = %+v, Incidents = %v, want only i-shop", a.Exchanges, got)
	}

	m.requested(clock("14:07:00"), time.Second, "GET", "web.test", "/", 502, "blog-web-1:8080")
	a = mustAsk(t, m, question{host: "web.test", limit: 1})
	if got := incidentIDs(a); len(a.Exchanges) != 1 || !slices.Equal(got, []string{"i-shop"}) {
		t.Errorf("beyond the limit: Exchanges = %+v, Incidents = %v, want one Exchange and i-shop", a.Exchanges, got)
	}
}

func TestALimitCountsOnlyTheServiceAskedFor(t *testing.T) {
	m := newFakeMachine()
	m.requested(clock("14:03:00"), time.Second, "GET", "web.test", "/older", 502, "shop-web-1:8080")
	m.requested(clock("14:04:00"), time.Second, "GET", "web.test", "/newer", 502, "shop-web-1:8080")
	m.requested(clock("14:05:00"), time.Second, "GET", "blog.test", "/", 502, "blog-web-1:8080")

	a := mustAsk(t, m, question{service: "shop/web", limit: 1})
	if len(a.Exchanges) != 1 || a.Exchanges[0].Path != "/newer" {
		t.Errorf("Exchanges = %+v, want shop/web's most recent one", a.Exchanges)
	}
}

func TestAnAmbiguousServiceIsAnError(t *testing.T) {
	_, err := newFakeMachine().ask(t, question{service: "web"})
	if err == nil || !strings.Contains(err.Error(), "blog/web, shop/web") {
		t.Errorf("err = %v, want both candidates named", err)
	}
}

// A Reading is how it is now, so an Incident in the listing does not replace it.
func TestAServiceHasItsReadingsWithAndWithoutAnIncident(t *testing.T) {
	m := newFakeMachine()
	for _, incidents := range []int{0, 1} {
		a := mustAsk(t, m, question{service: "worker"})
		if len(a.Incidents) != incidents || len(a.Readings) != 1 || a.Readings[0].Container != "shop-worker-1" {
			t.Errorf("with %d Incidents: Incidents = %v, Readings = %+v", incidents, incidentIDs(a), a.Readings)
		}
		m.declared("i-worker", "14:04:02", "shop/worker", docker.IncidentExited, 1)
	}
}

func TestAServiceWithNoRunningContainerIsANote(t *testing.T) {
	m := newFakeMachine()
	m.declared("i-imp", "14:04:00", "shop/importer", docker.IncidentExited, 1)

	a := mustAsk(t, m, question{service: "importer"})
	if got := incidentIDs(a); !slices.Equal(got, []string{"i-imp"}) {
		t.Errorf("Incidents = %v, want the one it left behind", got)
	}
	if len(a.Readings) != 0 || !slices.Equal(a.Notes, []string{noReadingNote("shop/importer")}) {
		t.Errorf("Readings = %+v, Notes = %q, want no Reading and the note saying why", a.Readings, a.Notes)
	}
}

func TestExchangesOnThePeerNameAreExcludedAndCounted(t *testing.T) {
	m := newFakeMachine()
	m.requested(clock("14:03:00"), time.Second, "GET", "web.studio-01.mesh.internal", "/", 502, "shop-web-1:8080")
	m.requested(clock("14:05:00"), time.Second, "GET", "web.test", "/", 502, "shop-web-1:8080")

	a := mustAsk(t, m, question{host: "web.test"})
	if len(a.Exchanges) != 1 || a.Exchanges[0].Peer {
		t.Errorf("Exchanges = %+v, want only the local one", a.Exchanges)
	}
	if len(a.Notes) != 1 || !strings.HasPrefix(a.Notes[0], "1 Exchange(s) arrived on web.studio-01.mesh.internal") ||
		!strings.Contains(a.Notes[0], "--service shop/web") {
		t.Errorf("Notes = %q, want the peer Exchange counted and its service named", a.Notes)
	}

	// A configuration that cannot be read means no peer names, never an error.
	s := m.sources(t)
	s.config = func() (config.Config, error) { return config.Config{}, errors.New("unreadable") }
	a, err := answerTo(t.Context(), question{since: clock("13:50:00")}, s)
	if err != nil || len(a.Notes) != 0 || len(a.Exchanges) != 2 || a.Exchanges[0].Peer || a.Exchanges[1].Peer {
		t.Errorf("Exchanges = %+v, Notes = %q, err = %v, want both and neither marked", a.Exchanges, a.Notes, err)
	}
}

// The two sources fail differently: without the Incidents there is still a
// listing, without the access log there is none.
func TestAnUnreachableIncidentStoreIsANoteAndAnUnreadableAccessLogAnError(t *testing.T) {
	m := newFakeMachine()
	m.requested(clock("14:05:00"), time.Second, "GET", "web.test", "/", 502, "shop-web-1:8080")
	m.watcherDown = true

	a := mustAsk(t, m, question{})
	if len(a.Exchanges) != 1 || !slices.Equal(a.Notes, []string{incidentsNoteFor(false)}) {
		t.Errorf("Exchanges = %+v, Notes = %q, want the Exchange and one note", a.Exchanges, a.Notes)
	}

	m.logsErr["proximo-traefik-1"] = true
	if _, err := m.ask(t, question{}); err == nil || !strings.Contains(err.Error(), "reading Traefik's log") {
		t.Errorf("err = %v, want the access log named", err)
	}
}

// A restarted hop explains an empty listing to whoever reads it, --json
// included. A listing that has something, or that asked for one host or service,
// is not explained by it.
func TestARestartedHopIsANoteOnAnEmptyListing(t *testing.T) {
	m := newFakeMachine()
	m.hopStarted = time.Now().Add(-time.Minute)
	if a := mustAsk(t, m, question{}); !a.hopRestarted || len(a.Notes) != 2 || !strings.Contains(a.Notes[0], "hop restarted 1m") {
		t.Errorf("Notes = %q, want the restart and what to do", a.Notes)
	}
	for _, q := range []question{{host: "web.test"}, {service: "worker"}} {
		if a := mustAsk(t, m, q); a.hopRestarted || len(a.Notes) != 0 {
			t.Errorf("%+v: Notes = %q, want none", q, a.Notes)
		}
	}
	m.declared("i-worker", "14:04:02", "shop/worker", docker.IncidentExited, 1)
	if a := mustAsk(t, m, question{}); a.hopRestarted || len(a.Notes) != 0 {
		t.Errorf("Notes = %q beside an Incident, want none", a.Notes)
	}
}

// quoteID and quoteService ask over the window the fixtures are laid out in.
func (m *fakeMachine) quoteID(t *testing.T, id string) (quotation, error) {
	t.Helper()
	return quoteID(t.Context(), id, clock("13:50:00"), transcript.DefaultLimit, m.sources(t))
}

func (m *fakeMachine) quoteService(t *testing.T, service string) (quotation, error) {
	t.Helper()
	return quoteService(t.Context(), service, clock("13:50:00"), transcript.DefaultLimit, m.sources(t))
}

func TestAnExchangeIDIsQuotedWithItsOverlap(t *testing.T) {
	m := newFakeMachine()
	m.requested(clock("14:05:00"), time.Second, "GET", "web.test", "/other", 200, "shop-web-1:8080")
	m.requested(clock("14:05:01"), time.Second, "POST", "web.test", "/checkout", 500, "shop-web-1:8080")
	m.writes("shop-web-1", "14:04:00", "an earlier request")
	m.writes("shop-web-1", "14:05:02", "panic: nil cart")
	id := mustAsk(t, m, question{}).Exchanges[0].ID

	got, err := m.quoteID(t, id)
	if err != nil {
		t.Fatal(err)
	}
	if e, ok := got.window.(exchangeWindow); !ok || e.Path != "/checkout" {
		t.Errorf("window = %+v, want /checkout's", got.window)
	}
	if !slices.Equal(got.transcript.Head, []string{"panic: nil cart"}) || got.transcript.Overlap != 1 {
		t.Errorf("quoted %q with Overlap %d, want this request's window and 1", got.transcript.Head, got.transcript.Overlap)
	}
}

// The Incident store is asked for everything it holds, or --since would hide
// both an older id and the predecessor that bounds a listed one.
func TestAnIncidentIDIsQuotedFromItsPredecessorWhateverSince(t *testing.T) {
	m := newFakeMachine()
	m.writes("shop-worker-1", "13:39:00", "an earlier lifetime")
	m.writes("shop-worker-1", "14:05:08", "out of memory")
	m.declared("previous", "13:40:00", "shop/worker", docker.IncidentExited, 1)
	m.declared("listed", "14:05:09", "shop/worker", docker.IncidentExited, 137)

	for id, want := range map[string]string{"previous": "an earlier lifetime", "listed": "out of memory"} {
		got, err := m.quoteID(t, id)
		if err != nil {
			t.Fatal(err)
		}
		if inc, ok := got.window.(incidentWindow); !ok || inc.ID != id || !slices.Equal(got.transcript.Head, []string{want}) {
			t.Errorf("%s: window = %+v, quoted %q, want %q", id, got.window, got.transcript.Head, want)
		}
	}
}

func TestAServiceAloneIsQuotedFromSince(t *testing.T) {
	m := newFakeMachine()
	m.writes("shop-worker-1", "13:49:00", "before the window")
	m.writes("shop-worker-1", "13:51:00", "in the window")

	got, err := m.quoteService(t, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := got.window.(plainWindow); !ok || w.service != "shop/worker" || !slices.Equal(got.transcript.Head, []string{"in the window"}) {
		t.Errorf("window = %+v, quoted %q, want shop/worker from --since on", got.window, got.transcript.Head)
	}
	if _, err := m.quoteService(t, "web"); err == nil || !strings.Contains(err.Error(), "blog/web, shop/web") {
		t.Errorf("err = %v, want both candidates named", err)
	}
}

func TestAnUnknownIDSaysWhichSourceCouldNotBeAsked(t *testing.T) {
	m := newFakeMachine()
	for _, tc := range []struct {
		watcherDown bool
		want        string
	}{
		{false, "no Incident nope the watcher still holds"},
		{true, "Incident store could not be asked (connection refused)"},
	} {
		m.watcherDown = tc.watcherDown
		_, err := m.quoteID(t, "nope")
		var unknown unknownID
		if !errors.As(err, &unknown) {
			t.Fatalf("err = %v, want an unknownID", err)
		}
		err = unknownIDError(unknown, "15m")
		if !strings.Contains(err.Error(), "no Exchange nope in the window --since 15m covers") ||
			!strings.Contains(err.Error(), tc.want) {
			t.Errorf("err = %v, want %q", err, tc.want)
		}
	}
}
