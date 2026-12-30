package cli

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/filippolmt/proximo/internal/checks"
	"github.com/filippolmt/proximo/internal/config"
	"github.com/filippolmt/proximo/internal/docker"
	"github.com/spf13/cobra"
)

// warnPrefix marks a warning line in `proximo status` output — the per-route
// and inspection notes. Nothing else: a failure carrying a Remedy belongs to
// `proximo doctor`.
const warnPrefix = "⚠ "

// writeInspectionNotes reports, under the route table, which routes are under
// Inspection and anything proximo had to do to their responses to get there.
// Relaxing a page's Content-Security-Policy is the one that must never be
// invisible, and it belongs here rather than only in `proximo errors`: it is a
// property of the route for as long as it carries the label, not of one request
// that may already have been evicted from the hop's buffer.
func writeInspectionNotes(out io.Writer, routes []docker.Route) {
	var inspected []docker.Route
	for _, r := range routes {
		if r.Inspect || r.InspectNote != "" {
			inspected = append(inspected, r)
		}
	}
	if len(inspected) == 0 {
		return
	}

	// Best-effort: the hop holds the warnings, and a stack without it (or one
	// still starting) simply has none to report.
	warnings := inspectRouteWarnings()

	fmt.Fprintln(out)
	for _, r := range inspected {
		if r.InspectNote != "" {
			fmt.Fprintf(out, "%s%s: %s\n", warnPrefix, r.Container, r.InspectNote)
			continue
		}
		fmt.Fprintf(out, "%s under inspection — `proximo errors --host %s`\n", r.Host, r.Host)
		for _, note := range warnings[r.Host] {
			fmt.Fprintf(out, "  %s%s\n", warnPrefix, note)
		}
	}
}

// stackNote is the one line status prints about the stack itself: the routes
// are read off container labels, so without it a stopped stack lists every route
// as if it answered. A fact about reachability, not a Remedy — that is doctor's.
func stackNote(info docker.StackInfo) string {
	if !info.Running {
		return warnPrefix + "the proximo stack is not running, so none of these URLs answers — `proximo doctor`"
	}
	if missing := info.MissingRoles(); len(missing) > 0 {
		verb := "is"
		if len(missing) > 1 {
			verb = "are"
		}
		return fmt.Sprintf("%sthe proximo stack is degraded (%s %s not running), so these URLs may not answer — `proximo doctor`",
			warnPrefix, strings.Join(missing, " and "), verb)
	}
	return ""
}

// listenNote says where routed traffic is accepted, as Docker reports it: the
// loopback alone, plus the mesh address when a route is shared. A wildcard is
// the one state worth a warning, because it puts every route on the LAN.
func listenNote(info docker.StackInfo) string {
	if !info.Running || len(info.Listens) == 0 {
		return ""
	}
	addrs := make([]string, len(info.Listens))
	for i, a := range info.Listens {
		addrs[i] = a.String()
	}
	note := "Listening on " + strings.Join(addrs, ", ")
	if info.OnEveryInterface() {
		note = warnPrefix + note + ": every route is reachable from other hosts on this network"
	}
	return note
}

func newStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "List routed containers and their URLs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if err := checks.DockerReachable(ctx); err != nil {
				return err
			}
			out := cmd.OutOrStdout()

			// Version skew and an --image override are things to do
			// something about, not inventory: they belong to `proximo doctor`,
			// the only command that prints a Remedy. status keeps its per-route
			// notes, which are facts about what is reachable right now.
			// Peer names are listed only when the route is served on them, the
			// rule the watcher serves peer routers by, so the table, the --json
			// document and the inventory file agree.
			sharing := docker.ReadSharing(cfg)
			routes, err := docker.Routes(ctx, cfg.TLD, sharing.Served())
			if err != nil {
				return err
			}
			if asJSON {
				data, err := docker.NewInventory(routes).MarshalIndent()
				if err != nil {
					return err
				}
				_, err = out.Write(data)
				return err
			}
			// Best-effort: Docker is reachable, so an error here only loses the note.
			// Deferred so it prints last, under the table and the inspection notes.
			if info, err := docker.StackStatus(ctx); err == nil {
				defer func() {
					if note := listenNote(info); note != "" {
						fmt.Fprintln(out, "\n"+note)
					}
					if note := stackNote(info); note != "" {
						fmt.Fprintln(out, "\n"+note)
					}
				}()
			}
			if len(routes) == 0 {
				fmt.Fprintln(out, "No routed containers.")
				return nil
			}
			// The MIDDLEWARES, PEER and GATEWAY columns appear only when at least one
			// route needs them, so the common listing stays a two-column table.
			anyMW, anyPeer := false, false
			for _, r := range routes {
				anyMW = anyMW || len(r.Middlewares) > 0
				anyPeer = anyPeer || r.Share || r.ShareTCP
			}
			anyGateway := anyPeer && sharing.Gateway.Configured
			anyPeer = anyPeer && !sharing.GatewayOnly()

			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			header := []string{"CONTAINER", "URL"}
			if anyPeer {
				header = append(header, "PEER")
			}
			if anyGateway {
				header = append(header, "GATEWAY")
			}
			if anyMW {
				header = append(header, "MIDDLEWARES")
			}
			fmt.Fprintln(w, strings.Join(header, "\t"))
			for _, r := range routes {
				val := r.Display()
				// An observed container's row is a fact about the inventory, not
				// a warning: nothing is wrong with a worker that has no route.
				switch r.Kind() {
				case docker.RowObserved:
					val = r.Note
				case docker.RowCollision, docker.RowFlagged:
					val = warnPrefix + r.Note
				}
				cells := []string{r.Container, val}
				if anyPeer {
					cells = append(cells, peerCell(r, sharing))
				}
				if anyGateway {
					cells = append(cells, gatewayCell(r, sharing))
				}
				if anyMW {
					cells = append(cells, strings.Join(r.Middlewares, ", "))
				}
				fmt.Fprintln(w, strings.Join(cells, "\t"))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			writeInspectionNotes(out, routes)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit every name each route answers on as JSON, for tools that pin them")
	return cmd
}

// peerCell renders a route's PEER cell, mirroring the URL cell: the Bare peer
// name with https://, the Qualified one bare after "  + ". A shared route not
// served on its peer names says which values are missing, and one served on
// names that do not resolve says so — a fact, never a command. With the mesh
// down the cell is unchanged: proximo cannot observe it.
func peerCell(r docker.Route, sharing docker.Sharing) string {
	if !r.Share {
		return unsharedCell(r)
	}
	if sharing.State < docker.SharingServed {
		return fmt.Sprintf("%sproximo.share is set; not served on its peer names (%s)", warnPrefix, sharing.MissingNote())
	}
	var cell string
	switch {
	case r.Peer == "" && r.PeerQualified == "":
		return ""
	case r.Peer == "":
		cell = "https://" + r.PeerQualified
	case r.PeerQualified == "":
		cell = "https://" + r.Peer
	default:
		cell = "https://" + r.Peer + "  + " + r.PeerQualified
	}
	if sharing.State < docker.SharingResolvable {
		cell += fmt.Sprintf("  %sthese names do not resolve (%s)", warnPrefix, sharing.MissingNote())
	}
	return cell
}

// unsharedCell is the PEER and the GATEWAY cell of a route that is not shared.
func unsharedCell(r docker.Route) string {
	if r.ShareTCP {
		return warnPrefix + "proximo.share ignored on a TCP route"
	}
	return ""
}

// gatewayCell renders a route's GATEWAY cell: its gateway name, or what keeps
// the route from having one or the gateway from reaching it. Whether the gateway serves the name is not
// something proximo can observe.
func gatewayCell(r docker.Route, sharing docker.Sharing) string {
	switch {
	case !r.Share:
		return unsharedCell(r)
	case len(sharing.Gateway.Missing) > 0:
		return fmt.Sprintf("%sproximo.share is set; the gateway cannot reach it (%s)", warnPrefix, sharing.Gateway.MissingNote())
	case r.GatewayNote != "":
		return warnPrefix + r.GatewayNote
	case r.Gateway == "":
		return ""
	}
	return "https://" + r.Gateway
}
