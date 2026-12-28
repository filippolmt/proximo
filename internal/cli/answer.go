package cli

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/inspect"
	"github.com/filippolmt/proximo/internal/transcript"
)

// How `proximo errors` and its `transcript` build what they answer: which
// Exchanges, Incidents, Transcripts and Readings a question selects, and what
// proximo owes beside them. The commands read flags and print; the sources are
// joined here, where a test reaches it without Docker.

// question is what `proximo errors` was asked.
type question struct {
	host    string // empty is every host
	service string // as typed: bare or qualified; empty is every service
	since   time.Time
	limit   int
	all     bool // the Exchanges with nothing wrong too
}

// answer is the whole listing. The text and the --json render this one value.
type answer struct {
	Exchanges   []inspect.Exchange               `json:"exchanges"`
	Incidents   []docker.Incident                `json:"incidents"`
	Transcripts map[string]transcript.Transcript `json:"transcripts"` // by Exchange or Incident id
	Notes       []string                         `json:"notes,omitempty"`
	// Omitted entirely when nothing was read, so an invocation that
	// named no service carries no "readings" member at all rather
	// than one an agent would have to second-guess.
	Readings []docker.Reading `json:"readings,omitempty"`

	// service is the qualified name question.service resolved to.
	service docker.Service
	// hopRestarted says the Notes already explain why this is empty.
	hopRestarted bool
}

// sources is everything an answer is read from.
type sources struct {
	// containers is the output of the containers and, in Traefik's, the Access
	// records.
	containers *transcript.Reader
	hop        func(since time.Time) []inspect.Exchange
	// incidents is everything the store holds, never a window of it: what bounds
	// an Incident's window is the previous one, often older than --since.
	incidents func(context.Context) (docker.IncidentListing, error)
	config    func() (config.Config, error)

	// What the notes ask about the stack itself.
	contestedHost func(ctx context.Context, host string) string
	accessLogged  func(context.Context) (bool, error)
	stack         func(context.Context) (docker.StackInfo, error)
	hopUptime     func() time.Duration // zero when the hop cannot be asked
}

// stackSources are the sources of the running stack.
func stackSources(r *transcript.Reader) sources {
	return sources{
		containers: r,
		hop:        hopExchanges,
		incidents: func(ctx context.Context) (docker.IncidentListing, error) {
			return docker.IncidentsFromStack(ctx, 0)
		},
		config:        config.Peek,
		contestedHost: contestedHostWarning,
		accessLogged:  docker.StackRecordsAccessLog,
		stack:         docker.StackStatus,
		hopUptime:     hopUptime,
	}
}

// answerTo answers q from s. An unreadable access log and a service nothing
// answers to are errors; an Incident store that cannot be asked is a note.
func answerTo(ctx context.Context, q question, s sources) (answer, error) {
	// The window is every Exchange the sources hold; the listing is the
	// subset asked for. Overlaps are counted against the window, because
	// a request that interleaved its lines with this one did so whether or
	// not the filter kept it.
	window, err := exchangesSince(ctx, s, q.since)
	if err != nil {
		return answer{}, err
	}
	// The second source, asked for everything it holds rather than for
	// --since: the left edge of the window an Incident fixes is the
	// *previous* Incident of that service, which is very often older than
	// the window being listed. Fetching only --since would leave the
	// oldest listed Incident with no predecessor and an unbounded left
	// edge — for a container the restart policy reuses, that quotes every
	// earlier lifetime, which is the failure the window exists to prevent.
	// The listing itself is windowed below, by SelectIncidents.
	//
	// Its failure is reported rather than swallowed: an absent Incident and
	// an unreachable Incident store look the same from here, and one of
	// them hides a restart-looping worker.
	declared, incErr := s.incidents(ctx)
	var a answer
	if q.service != "" {
		if a.service, err = resolveService(q.service, s.containers.Services(), declared.Incidents); err != nil {
			return answer{}, err
		}
	}

	// Whether an Exchange arrived on a peer name is read off this
	// machine's subtree; nothing about the client is read. Unconfigured,
	// nothing is one.
	// A configuration that cannot be read degrades to no peer names:
	// this command serves .test, and sharing must never break it.
	var peer docker.PeerNames
	cfg, cfgErr := s.config()
	if cfgErr == nil {
		peer = docker.PeerNames{Machine: cfg.Machine, Suffix: cfg.PeerSuffix}
	}
	markPeer(window, peer)
	// Grouped before the clean requests and the limit are taken out: which
	// Service is behind a host does not depend on what is listed, and the limit
	// counts what was asked for.
	grouped := byService(s.containers, inspect.Select(window, q.host, q.since, 0, false))
	asked := window
	if a.service != "" {
		asked = grouped[a.service]
	}
	a.Exchanges = inspect.Select(asked, q.host, q.since, q.limit, !q.all)
	// An Incident carries no host, so a --host narrows it by the service
	// that served that host's requests rather than dropping every one.
	var narrowed map[docker.Service]bool
	if q.host != "" {
		narrowed = servicesServing(grouped)
	}
	a.Incidents = docker.SelectIncidents(declared.Incidents, docker.IncidentQuery{
		Service: a.service, Services: narrowed, Since: q.since, Limit: q.limit,
	})

	a.Transcripts = s.containers.Join(ctx, quotable(a.Exchanges), window, transcript.DefaultLimit)
	for id, tr := range quoteIncidents(ctx, s.containers, a.Incidents, declared.Incidents, transcript.DefaultLimit) {
		a.Transcripts[id] = tr
	}

	// Every notice applies whether the listing is empty or not, and
	// whether it is read by a person or parsed: an agent asking with
	// --json is the reader that will never run `proximo doctor` on its own.
	a.Notes = listingNotes(ctx, s, q.host, len(a.Exchanges)+len(a.Incidents) == 0)
	if q.host != "" {
		servicesOf := func(ex []inspect.Exchange) []docker.Service {
			return slices.Sorted(maps.Keys(byService(s.containers, ex)))
		}
		if note := peerExclusionNote(window, q, cfg.TLD, peer, servicesOf); note != "" {
			a.Notes = append(a.Notes, note)
		}
	}
	if note := incidentsNote(ctx, s, incErr); note != "" {
		a.Notes = append(a.Notes, note)
	}
	if note := watcherRestartNote(declared, len(a.Incidents) == 0); note != "" {
		a.Notes = append(a.Notes, note)
	}
	// The readings for a named service, taken whether or not the listing
	// has anything to show: an Incident answers *what happened* and a
	// Reading *how it is now*, and the second does not stop having an
	// answer because the first has one.
	if a.service != "" {
		a.Readings = s.containers.ReadingsOf(ctx, a.service)
		if len(a.Readings) == 0 {
			a.Notes = append(a.Notes, noReadingNote(a.service))
		}
	}
	// A named host or service has its own reasons to be empty.
	if q.host == "" && a.service == "" && len(a.Exchanges)+len(a.Incidents) == 0 {
		notes := hopRestartNotes(s.hopUptime())
		a.hopRestarted = len(notes) > 0
		a.Notes = append(a.Notes, notes...)
	}
	return a, nil
}

// exchangesSince is every Exchange the sources hold since t, unfiltered.
func exchangesSince(ctx context.Context, s sources, t time.Time) ([]inspect.Exchange, error) {
	logged, err := s.containers.Access(ctx, t)
	if err != nil {
		return nil, err
	}
	return s.containers.Merge(logged, s.hop(t)), nil
}

// quotation is one Transcript and the window it was cut to.
type quotation struct {
	window     quotedWindow
	transcript transcript.Transcript
}

// quotedWindow is what fixed a Transcript's window: an Exchange, an Incident or
// --since alone. Its heading names it above the quote, so a Transcript is never
// read out of context.
type quotedWindow interface{ heading() []string }

type (
	exchangeWindow struct{ inspect.Exchange }
	incidentWindow struct{ docker.Incident }
	plainWindow    struct {
		service      docker.Service
		since, until time.Time
	}
)

// unknownID is an id neither source holds.
type unknownID struct {
	id string
	// storeErr is why the Incident store could not be asked, if it could not.
	storeErr error
}

func (e unknownID) Error() string { return "no Exchange and no Incident " + e.id }

// quoteService quotes what a service, typed bare or qualified, wrote since t.
// limit is in bytes.
func quoteService(ctx context.Context, service string, t time.Time, limit int, s sources) (quotation, error) {
	// A service that is not running is still known by its Incidents. Without the
	// store, only the running ones resolve.
	declared, _ := s.incidents(ctx)
	svc, err := resolveService(service, s.containers.Services(), declared.Incidents)
	if err != nil {
		return quotation{}, err
	}
	now := time.Now()
	return quotation{
		window:     plainWindow{service: svc, since: t, until: now},
		transcript: s.containers.QuoteService(ctx, svc, t, now, limit),
	}, nil
}

// quoteID quotes the window of the Exchange or the Incident called id. An
// Incident is looked for first, so quoting one needs no access log, and in
// everything the store holds: t windows the Exchanges only. limit is in bytes.
func quoteID(ctx context.Context, id string, t time.Time, limit int, s sources) (quotation, error) {
	declared, storeErr := s.incidents(ctx)
	for _, inc := range declared.Incidents {
		if inc.ID == id {
			return quotation{
				window:     incidentWindow{inc},
				transcript: s.containers.QuoteIncident(ctx, inc, declared.Incidents, limit),
			}, nil
		}
	}

	window, err := exchangesSince(ctx, s, t)
	if err != nil {
		return quotation{}, err
	}
	for _, e := range window {
		if e.ID == id {
			return quotation{
				window:     exchangeWindow{e},
				transcript: s.containers.JoinOne(ctx, e, window, limit),
			}, nil
		}
	}
	return quotation{}, unknownID{id: id, storeErr: storeErr}
}
