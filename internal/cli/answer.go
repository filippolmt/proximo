package cli

import (
	"context"
	"slices"
	"time"

	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/filippolmt/proximo/internal/inspect"
	"github.com/filippolmt/proximo/internal/transcript"
)

// How `proximo errors` builds what it answers: which Exchanges, Incidents,
// Transcripts and Readings a question selects, and what proximo owes beside
// them. The command reads flags and prints; every rule joining the sources is
// here, where a test reaches it without Docker.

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
	logged, err := s.containers.Access(ctx, q.since)
	if err != nil {
		return answer{}, err
	}
	// The window is every Exchange the sources hold; the listing is the
	// subset asked for. Overlaps are counted against the window, because
	// a request that interleaved its lines with this one did so whether or
	// not the filter kept it.
	window := s.containers.Merge(logged, s.hop(q.since))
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
	a.Exchanges = inspect.Select(window, q.host, q.since, q.limit, !q.all)
	grouped := byService(s.containers, a.Exchanges)
	if a.service != "" {
		a.Exchanges = grouped[a.service]
	}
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
