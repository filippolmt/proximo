# proximo

proximo makes a locally running service reachable at a stable, trusted name
(`https://<name>.<tld>`) on the developer's own machine, and answers what that
service did when a developer opens it. Docker is the current implementation
vehicle, not the purpose: the domain is the local development environment — the
names it answers to, and what it can be made to say about itself.

## Language

### The environment

**Stack**:
The set of long-running services proximo itself manages — `traefik`, `dns`,
`watcher`, `inspector`, plus the opt-in observability services. There is exactly one per host:
it owns `:80` and `:443` on the loopback (and `:443` on the mesh address, on a
machine that shares), the DNS port, and the compose project name `proximo`.
_Avoid_: proxy, infrastructure, services (when the user's containers are meant)

**Stack network**:
The single Docker network the Stack's own services share, and the address space
it occupies on the host. proximo declares it rather than accepting one, because
an address space it did not choose can silently shadow a route the host already
has. A Project's containers are never on it: the Stack joins *their* networks to
reach them.
_Avoid_: bridge, docker0, the proximo network

**Project**:
A developer's own set of containers, the things proximo routes *to*. Never part
of the stack. Identified by its Docker Compose project name.
_Avoid_: stack, app, deployment

**Service**:
One named part of a Project — a Compose service — and the thing a developer
actually asks about: "what did the worker say" is a question about the service,
where "what did worker-2 say" is one you can only ask after seeing all three.
Its qualified form carries the Namespace, `shop/worker`, and a qualified service
and a Namespace are the same concept rather than two: a bare service name is
accepted when nothing contests it and reported with its candidates when
something does, exactly as a Bare host is. A container outside a Compose project
belongs to no service and names itself.
_Avoid_: container, replica, app, process

**Route**:
The binding of one host name to the backends serving it, live only while their
containers are running. Routes are derived from container labels, never declared
by hand.
_Avoid_: mapping, rule, proxy entry

**Host**:
A single name proximo answers for, e.g. `api.test`. Always the full name
including the TLD. Every route has both a Bare host and a Qualified host.
_Avoid_: domain, hostname, URL, address

**Bare host**:
The short, unqualified name a developer actually writes — `api.test`. It is a
convenience, and the only name that can be contested: when two containers claim
it, one of them is not served under it.
_Avoid_: canonical host, primary host

**Qualified host**:
The bare host with the Namespace inserted before the TLD — `api.shop.test`.
Derived from the *declared* host and never from the container name, so replicas
of one service share it. Always present and never moved by a Collision, which is
what makes it the name a developer can rely on.
_Avoid_: alias, secondary host, fallback

**TLD**:
The single DNS label proximo claims on the host resolver, `test` by default.
Exactly one per machine: the Namespace, never a second TLD, is how two groups of
projects are kept apart. `test` is the only value carrying a guarantee (RFC 6761
reserves it); any other label is a name someone else may one day own.
_Avoid_: domain suffix, zone

### Naming and collisions

**Namespace**:
The qualifier that distinguishes two routes claiming the same bare host — for
example the same service running from two worktrees of one repository. Derived
from the project's Compose project name, never invented by the developer: a
hand-picked namespace would be a second host name, and host names are already
declared by `proximo.hosts`. A container outside a Compose project has no
namespace, and therefore no qualified host.
_Avoid_: profile, environment, workspace, instance

**Collision**:
Two containers claiming the same host, or one claiming the host reserved for the
stack's dashboard. proximo reports a collision; it never resolves one in favour
of a claimant, except that the reserved host always stays the dashboard's. A collision costs a bare host, not a
service: every claimant stays reachable at its own qualified host, and only the
contested bare host is served by one of them. It is scoped to the host, so a
container losing one host keeps every other host it declared.
_Avoid_: conflict, duplicate, override

**Replica**:
One of several containers of a single Project producing the same route,
differing only in the backend they point at. Replicas are not claimants and
there is nothing to report about them: they are one route with several backends,
balanced round-robin. Replicas live inside one Project — containers of different
Projects are never replicas.
_Avoid_: collision, duplicate, instance

**One-off**:
A container `docker compose run` started from a Service: it carries the
Service's labels but runs a command — a shell, a migration — instead of serving.
It is never routed and never a Replica, and a Reading does not count it among
the Service's replicas; it is still observed, so the Incident of a migration that
dies is filed under its Service.
_Avoid_: replica, run container

### Sharing with colleagues

**Peer suffix**:
The multi-label DNS suffix every peer name lives under, supplied as
configuration. It is not a TLD: proximo claims nothing for it on the host
resolver. See [sharing](docs/sharing.md).
_Avoid_: zone, domain, mesh domain

**Machine label**:
The single label that names one machine in the mesh. It names a **machine, not a
person**, and colleagues write it down, so it is neutral and stable.
_Avoid_: hostname, username, device name

**Peer name**:
A name a route answers on for colleagues, `<…>.<machine>.<suffix>`, derived from
one of its local hosts. The **Bare peer name** is derived from the Bare host: the
convenient form, and like the Bare host the one a Collision can move. The
**Qualified peer name** is derived from the Qualified host, is never moved by a
Collision, and is the one to send a colleague.
_Avoid_: public name, external URL, share link

**Peer host**:
Any host a route answers on that is a peer name, as opposed to its `.test` hosts.
_Avoid_: remote host, mesh host

**Peer entrypoint**:
The Traefik entrypoint a colleague's request arrives on. It serves the routes that
are shared, on their peer names and gateway names, and nothing else.
_Avoid_: mesh entrypoint

**Gateway**:
The HTTPS reverse proxy a team runs on its mesh, which presents a publicly trusted
certificate and forwards to the machines that share. proximo never talks to it.
See [sharing](docs/sharing.md#sharing-through-a-gateway).
_Avoid_: proxy (Traefik is one too), load balancer, ingress

**Gateway suffix**:
The multi-label DNS suffix every gateway name lives under, supplied as
configuration.
_Avoid_: public domain, zone

**Gateway name**:
The name a shared route answers on through the gateway,
`<name>--<machine>.<gateway-suffix>`, derived from its Bare host. On the machine that
shares it, it resolves to the loopback.
_Avoid_: public name, external URL, share link

**Publishing peer**:
A machine that exposes routes for others to reach. Being one means its own names
must resolve for everyone else.
_Avoid_: server, host machine

**Resolving peer**:
A machine that must resolve other people's peer names: anyone who opens those
pages. A different and larger set than the publishing peers. *You resolve to
consult; you publish to offer.* A publishing peer is always a resolving peer too.
_Avoid_: client, consumer

**Team root**:
The certificate authority a colleague installs to trust peer names.
Name-constrained to the Peer suffix, in every name type, and kept offline.
_Avoid_: team CA, shared CA, root certificate (when the local CA is meant)

**Intermediate**:
The certificate authority one machine holds, signed by the team root and
constrained to `<machine>.<suffix>`. proximo signs that machine's peer leaves
with it.
_Avoid_: machine CA, sub-CA

**Sharing state**:
How far one machine is configured for sharing, as one of four ordered states,
each having everything the one before it has. **Not configured**: the Machine
label or the Peer suffix is missing, so there are no peer names. **Names known**:
peer names can be derived, and no route answers on them. **Served**: with the
Team root and a matching Intermediate, shared routes answer on their peer names.
**Resolvable**: with a usable address too, those names can resolve. It is read
from the configuration and the installed Intermediate, so it never says that the
mesh is up or that a colleague can connect.
_Avoid_: enabled, disabled, sharing mode

### Diagnosis and observation

**Check**:
One independently verifiable statement about the environment — the resolver is
installed, nothing else holds `:443`, the CA is trusted, this container's labels
are well-formed. A check reports; it never repairs. It also never elevates:
anything that needs a privilege the developer must grant is a Remedy, not a
check, because a diagnosis that asks for a password is one nobody runs at the
moment they need it most.
_Avoid_: test, validation, probe

**Remedy**:
The exact command a developer runs after a failed Check, and every failed check
carries one. A refused invocation carries one too. Where a cure exists the remedy is the cure; where the cause is
unknown it is the command whose own output names it — a port held by an unnamed
process has no fix, but it has a question. proximo prints remedies; the
developer runs them, so every mutation of the host stays a verb the developer
typed.
_Avoid_: fix, autofix, repair

**Report**:
The outcome of one complete pass of Checks. Each check passed, failed, or was
skipped — skipped when the environment could not answer it, never when the
answer was inconvenient, and a skip names what it waited on. A report is one
whole thing rather than a stream of errors, which is why it shows the checks
that passed too: those say where *not* to look, and narrow the search as much as
a failure does. A report is where Remedies live, and `proximo doctor` is the only
command that prints a whole one. An inventory of what is running is not a report,
and `proximo status` is an inventory, which is why it never prints a Remedy at
all. A command that is neither may still hand over the Remedy for a Check it
names, when the reason it has nothing to show is the stack itself: `proximo
errors` does, because the reader it exists for is an agent that will not run a
second command to learn a one-word answer.
_Avoid_: diagnosis, output, summary, health check

**Access record**:
The metadata of one request that passed through the stack — host, method,
status, latency, size, and the backend that served it. Deliberately excludes
request and response bodies. One part of an Exchange: what the stack saw from
outside the application. Every route produces one, whether or not it is under
Inspection, because a developer learns they need a diagnosis only after the
request they needed it for is over.
_Avoid_: trace, transaction, log entry

**Transcript**:
What a Project's own container wrote in a window, quoted verbatim and never
interpreted — the only thing proximo hands over that the project itself authored
rather than proximo observed. The window is always fixed from outside the text,
by something that is not a reading of it: an Exchange fixes it most precisely
when there is one, an Incident fixes it for a container no request ever reaches,
and `--since` fixes it when neither exists. proximo never holds a Transcript: it
is read back on demand, because the container's output already exists somewhere
that keeps it. The cut is therefore temporal, not causal, and says only *what the
container wrote in this window* — never *what this request caused*: where two
Exchanges of one container overlap, proximo reports the overlap rather than
attributing a line, the same way it reports a Collision rather than resolving
one. A Transcript is bounded, and an elision is always declared: a truncation
nobody is told about is the one after which a reader stops looking. It is raw
application output, so it may carry credentials and personal data; proximo
redacts nothing, because redacting is interpreting, and a redaction that misses
is worse than none.
_Avoid_: log, logs, stderr, output, stack trace, server error

**Incident**:
A fact the runtime declares about a container: a non-zero exit, a restart, an
OOM kill, and the loss of a healthcheck that was passing. Never a line that was
read — the boundary is the term, because proximo may remember what the runtime
declares and never what the project wrote, and the first matcher for `panic:`
breaks nothing else that is written down. An Incident is dated history, which is
what separates it from a Check: a check is present-tense and repeatable, an
Incident happened once, at an instant, and fixes the window of a Transcript
around itself. proximo remembers Incidents and only Incidents: tens of bytes of
runtime metadata per container, capped per Service so a container restarting
every three seconds cannot evict another's only one. Every container proximo
knows about produces them, routed or not; a container with no Route becomes known
by asking to be, and being observed is a separate thing from being reachable.
The healthcheck one is *out of healthy* and not merely into unhealthy, which is
the whole of what separates a container that stopped working from one that has
not started yet: a worker waiting on postgres was never healthy, and a stall was.
It is therefore the one Incident a project can cause on purpose, and the only way
"not progressing" becomes a fact proximo can report — the judgement being the
project's, declared in the project's own terms
([ADR 0008](docs/adr/0008-proximo-measures-the-project-concludes.md)).
_Avoid_: error, event, crash, failure, fault

**Reading**:
What the runtime says about a container *right now*, as opposed to a dated
Incident: whether it is running and since when, what its healthcheck says, how
many times it has been restarted, and the instant its output last moved. A
reading is measured, never interpreted — the instant a stream last moved is the
runtime's to declare, while what the line said is the project's — and proximo
states it without drawing the conclusion, the same way a Check reports and never
repairs. A reading that could not be taken is named as such and never reported as
a zero, because a measurement nobody could take is not a measurement of nothing.
It is what proximo has to offer about a container that is alive and may not be
progressing, and its limit is declared with it: no reading proximo can take by
itself distinguishes a consumer with nothing to do from one that is stuck. A
healthcheck changes that answer — but that is the project declaring it, in the
project's own terms, and the reading only repeats what the runtime was told.
A reading stays a fact about one container, so a Service asked about produces one
per container of it that is running and none for a container that is not: a
container that died has already declared an Incident, and dated history and the
present tense are kept apart rather than said twice. Asking about a Service
always takes them, whether or not the window holds an Incident too — *what
happened* and *how it is now* are two questions, and the second does not stop
having an answer because the first has one.
_Avoid_: metric, status, health, probe, sample

**Inspection**:
The collection of Exchanges for one route, live only while its container carries
the `proximo.inspect` label. Inspection is never on by omission: it rewrites the
responses a project produced, so it is always something the developer asked for.
_Avoid_: monitoring, tracing, debugging, instrumentation

**Reserved path**:
A path prefix on a project's *own* origin that proximo answers for instead of the
backend, so that a page can report to proximo same-origin. There is one,
`/.proximo/`, and it is unavailable to the project for as long as the route is
under Inspection.
_Avoid_: internal route, hook, callback, endpoint

**Client report**:
What the browser observed about one page — an uncaught exception, a rejected
promise, a policy violation — together with the Breadcrumbs and the Snapshot that
led up to it. The other half of an Exchange. Capture is deliberately wide and
filtering happens at display: a report is never dropped at collection time
because it looked redundant.
_Avoid_: error, log, event, exception (alone) — as names for the concept. The
`proximo errors` command is exempt: it is the question a developer asks, not the
name of the thing they get back.

**Breadcrumb**:
One thing that happened before a Client report — a console call, a request the
page made, a click, a navigation. Breadcrumbs are the sequence; the report is the
end of it.
_Avoid_: history, timeline, trace, span

**Snapshot**:
The page's DOM as it stood when the *first* Client report of an Exchange was
raised. One per Exchange, not one per report: a page rarely changes shape between
two errors of the same load, and a copy of the DOM is the heaviest thing proximo
holds. Never printed to a
terminal: it is handed over as a file, because it is meant to be read by whoever
is diagnosing, not scrolled past.
_Avoid_: dump, capture, replay

**Exchange**:
One Access record, the Transcript of the container that served it, and the
Client reports that arose while the page it served was live. The unit proximo
hands to a developer or an agent for one request, and the most precise of the
windows a Transcript can be cut to rather than the owner of the Transcript: it
fixes a window when there is a request, and a container no request reaches still
has output to quote. The reason all three parts are collected:
no one of them says on its own whether a broken page is the backend's fault or
the front-end's. The parts are joined, never merged: a Client report about a
request the page made carries the identity of the Exchange that request
produced, so a front-end error leads to the serving container's Transcript in
one step, and an Exchange stays one request rather than becoming a tree.
_Avoid_: session, request, correlation

### What proximo hands to an agent

**Skill**:
The artefact proximo hands an agent so the agent can operate proximo on a
developer's behalf: what to ask, in what order, and what not to do. Not
documentation, which is written for a person who is reading, and not a command,
which is written for a shell — it is the procedure an agent follows when the
developer asks *it*, rather than proximo, why a page is broken. There is exactly
one: the developer's question is never "is this a routing problem or a front-end
one", so the answer is never a choice between two skills.
_Avoid_: plugin, integration, prompt, tool, agent instructions

**Managed copy**:
A copy of the Skill that proximo itself wrote, and whose version and content it
therefore knows. proximo keeps a managed copy level with the CLI, and on
uninstall removes the ones it recognises. A copy that arrived by any other route
is not managed: proximo neither updates nor deletes it, because it did not put it
there — and it says so, rather than leaving an agent to assume a copy is current.
A copy a developer has edited stops being current without stopping being theirs:
proximo reports it and leaves it alone.
_Avoid_: installed skill, tracked copy, vendored skill
