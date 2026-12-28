package cli

import (
	"context"
	"fmt"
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
}

// sources is everything an answer is read from.
type sources struct {
	// containers is the output of the containers and, in Traefik's, the Access
	// records.
	containers *transcript.Reader
	hop        func(since time.Time) []inspect.Exchange
	incidents  func(ctx context.Context, since time.Duration) (docker.IncidentListing, error)
	config     func() (config.Config, error)

	// What the notes ask about the stack itself.
	contestedHost func(ctx context.Context, host string) string
	accessLogged  func(context.Context) (bool, error)
	stack         func(context.Context) (docker.StackInfo, error)
}

// stackSources are the sources of the running stack.
func stackSources(r *transcript.Reader) sources {
	return sources{
		containers:    r,
		hop:           hopExchanges,
		incidents:     docker.IncidentsFromStack,
		config:        config.Peek,
		contestedHost: contestedHostWarning,
		accessLogged:  docker.StackRecordsAccessLog,
		stack:         docker.StackStatus,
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
	declared, incErr := s.incidents(ctx, 0)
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
		serviceOf := func(ex []inspect.Exchange) []string {
			var names []string
			for svc := range byService(s.containers, ex) {
				names = append(names, string(svc))
			}
			slices.Sort(names)
			return names
		}
		if note := peerExclusionNote(window, q.host, cfg.TLD, peer, q.since, q.all, serviceOf); note != "" {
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

// transcriptQuestion is what `proximo errors transcript` was asked: a service's
// plain window, or an id when service is empty.
type transcriptQuestion struct {
	service   string // as typed: bare or qualified
	id        string // of an Exchange or an Incident
	since     time.Time
	sinceFlag string // since as typed, for the error that names it
	limit     int    // bytes
}

// quotation is one Transcript and what fixed its window: an Exchange, an
// Incident or, with neither, the service's plain window up to until.
type quotation struct {
	exchange   *inspect.Exchange
	incident   *docker.Incident
	service    docker.Service
	until      time.Time
	transcript transcript.Transcript
}

// transcriptFor finds the window q names and quotes it from s. An Incident id is
// looked for first, so quoting one needs no access log.
func transcriptFor(ctx context.Context, q transcriptQuestion, s sources) (quotation, error) {
	// Everything the store holds: an Incident's window is anchored to the
	// previous one, and an id a developer pasted is worth resolving for as
	// long as the watcher remembers it — the store's own retention is the
	// bound, not --since, which windows the Exchange lookup below.
	declared, incErr := s.incidents(ctx, 0)

	if q.service != "" {
		svc, err := resolveService(q.service, s.containers.Services(), declared.Incidents)
		if err != nil {
			return quotation{}, err
		}
		now := time.Now()
		return quotation{
			service: svc, until: now,
			transcript: s.containers.QuoteService(ctx, svc, q.since, now, q.limit),
		}, nil
	}

	for _, inc := range declared.Incidents {
		if inc.ID == q.id {
			return quotation{
				incident:   &inc,
				transcript: s.containers.QuoteIncident(ctx, inc, declared.Incidents, q.limit),
			}, nil
		}
	}

	window, err := exchangesSince(ctx, s, q.since)
	if err != nil {
		return quotation{}, err
	}
	for _, e := range window {
		if e.ID == q.id {
			return quotation{
				exchange:   &e,
				transcript: s.containers.JoinOne(ctx, e, window, q.limit),
			}, nil
		}
	}
	// Which of the two sources came up empty matters: an unreachable
	// Incident store is why an Incident id would not be found here,
	// and it is not the developer's window that is wrong.
	if incErr != nil {
		return quotation{}, fmt.Errorf("no Exchange %s in the window --since %s covers, and the watcher's Incident store could not be asked (%v) — so an Incident id cannot be found either. Run `proximo doctor`",
			q.id, q.sinceFlag, incErr)
	}
	return quotation{}, fmt.Errorf("no Exchange %s in the window --since %s covers, and no Incident %s the watcher still holds — widen the window, or list them again with `proximo errors` (identities are derived, so they are stable across invocations)",
		q.id, q.sinceFlag, q.id)
}
