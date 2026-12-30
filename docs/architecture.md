# Architecture — how it works

[← back to docs index](README.md)

`proximo` combines three things developers usually wire up by hand —
`Host`-based routing, local DNS, and a trusted certificate — into one tool. This
page explains how the pieces fit together.

## The big picture

```
            ┌─────────────────────────── your host ───────────────────────────┐
            │                                                                   │
  browser   │   /etc/resolver/<tld>            system + NSS trust stores        │
  https://  │   (macOS)  ─┐                    └─ contain the proximo local CA  │
  app.test  │             │  *.test → 127.0.0.1:5354/udp                        │
     │      │   resolved  ┘                                                     │
     │      │   drop-in (Linux)                                                 │
     │      │                                                                   │
     ▼      │                  ┌──────────── docker compose stack ───────────┐ │
  127.0.0.1 │   :5354/udp ─────┼──▶ dns      (miekg/dns: *.tld → 127.0.0.1)   │ │
  :443 ─────┼──▶ traefik ◀─────┼─── watcher  (labels → dynamic config + certs)│ │
            │      │           │       │  attaches traefik to backend nets    │ │
            │      ▼           └───────┼──────────────────────────────────────┘ │
            │   your container  ◀──────┘  http://<name>:<port>                   │
            │   (proximo.hosts=app.test)                                         │
            └───────────────────────────────────────────────────────────────────┘
```

1. The browser resolves `app.test` through the host resolver, which sends
   `*.<tld>` queries to the local DNS server → `127.0.0.1`.
2. The browser opens `https://app.test`; Traefik (publishing `:443`) terminates
   TLS with a CA-signed certificate your system already trusts.
3. Traefik matches the `Host` header to a router and forwards to your container
   over the Docker network the watcher attached it to.
4. When the route is under [Inspection](observability.md#inspection--what-the-browser-saw),
   Traefik forwards to the inspector instead. The inspector passes the request on
   to your container and adds the reporting agent to an HTML response on its way
   back.

The same steps for an HTTP route:

```mermaid
sequenceDiagram
    participant B as Browser
    participant R as Host resolver
    participant D as dns
    participant T as Traefik
    participant I as inspector
    participant C as Project's container
    B->>R: app.test?
    R->>D: app.test? (127.0.0.1:5354/udp)
    D-->>R: 127.0.0.1
    R-->>B: 127.0.0.1
    B->>T: TLS handshake for app.test (127.0.0.1:443)
    T-->>B: certificate signed by the local CA
    B->>T: request, Host: app.test
    alt route under Inspection
        T->>I: request, with the container's name and port
        I->>C: request, Host: app.test
        C-->>I: response
        I-->>T: response, agent added to HTML
    else any other route
        T->>C: request, Host: app.test
        C-->>T: response
    end
    T-->>B: response
```

## The CLI is a one-shot orchestrator

There is **no proximo daemon** on your host. Each CLI command performs its action
and exits:

- `install` → generate CA, configure resolver, install trust, `compose up`.
- `up` / `down` → start / stop the stack.
- `update` → converge the running stack to the installed CLI version (pull the
  stack image pinned to it, re-pull Traefik); a soft no-op when Docker/stack is
  down.
- `config tld` → rewrite the resolver and restart the stack.
- `uninstall` → reverse all host changes, `compose down`.

The only long-running processes are the **stack containers**. They are an
embedded `docker compose` project, materialized to `~/.proximo/stack/`
from assets compiled into the binary (`//go:embed`), with the TLD and DNS port
substituted in.

## The stack: four services

The Go services share **one published image**,
`ghcr.io/filippolmt/proximo:<cli-version>` — every in-stack binary in it, one
picked per service with an `entrypoint`; the two peer services, on a machine
that shares, run it too. Nothing is compiled on your host, and
the tag is the CLI's own version, never `latest`, so a binary can never pull
services speaking a label contract it has never seen
([ADR 0002](adr/0002-stack-services-ship-as-one-published-image.md)).

| Service | Image | Role |
| --- | --- | --- |
| **traefik** | `traefik:v3.8.x` (patch pinned in `internal/docker/assets/docker-compose.yml`) | Reverse proxy. Published on the loopback only ([ADR 0014](adr/0014-the-stack-listens-on-the-loopback.md)): terminates HTTPS on `127.0.0.1:443`, listens on `127.0.0.1:80` (no redirect by default — a host opts in with `proximo.redirect`), routes by `Host`. Two providers: the **Docker provider** (native `traefik.*` labels) and the **file provider** watching `/etc/traefik/dynamic`. Its built-in **dashboard** (`api.dashboard`, read-only — `api.insecure` stays off) is served at `https://traefik.<tld>`. |
| **dns** | `proximo` (`dnsserver`) | Wildcard DNS server (`miekg/dns`). Answers `*.<tld>` and this machine's [gateway names](#gateway-names) → `127.0.0.1`, forwards everything else upstream. Published on `127.0.0.1:5354/udp`. |
| **watcher** | `proximo` (`watcher`) | Reads container labels, writes Traefik dynamic config + per-container certificates, and attaches Traefik and the inspector to backend networks. Records [Incidents](observability.md#incidents--what-the-runtime-declared) from the Docker event stream and publishes them on a loopback-only read API for `proximo errors`. Keeps the [effective-route inventory](cli.md#proximo-config-inventory-dir) in `~/.proximo/data/inventory`. Mounts the Docker socket and the CA. |
| **inspector** | `proximo` (`inspector`) | The [Inspection](observability.md#inspection--what-the-browser-saw) hop. In the request path only for containers labelled `proximo.inspect`; idle otherwise. Publishes a loopback-only read API for `proximo errors` and holds Exchanges in memory, never on disk. |
| **peer-dns** | `proximo` (`dnsserver`) | Only on a machine that [shares](sharing.md): answers this machine's peer subtree on its mesh address, `<address>:5354`, and refuses every other name. Profile-gated and not a core service — see [the peer DNS service](#the-peer-dns-service). |
| **peer-relay** | `proximo` (`peerrelay`) | Only on a machine that [shares](sharing.md): published on `<address>:443`, copies TCP to Traefik's peer entrypoint, which serves the shared routes alone. Profile-gated and not a core service — see [the peer relay](#the-peer-relay). |

The watcher and Traefik share the host directory `~/.proximo/data/traefik`
(**bind-mounted** into both at `/etc/traefik/dynamic`, not a Docker named volume):
the watcher writes routes + certs to it, Traefik's file provider reads from it.
Because it is a bind mount, the data is visible on the host and survives a
`docker volume prune`. See [the state home](installation.md#state-home-proximo).

Every stack service shares one Compose network, `proximo_default` — the
**Stack network**. Its IPv4 subnet is declared, never taken from Docker's
default pool: `10.101.0.0/24` unless moved with
[`proximo config subnet`](cli.md#proximo-config-subnet), passed to Compose as
`PROXIMO_SUBNET` in the stack's `.env`. A converge that finds the network on
another subnet takes the stack down and recreates it, and goes back to the old
subnet if Docker refuses the new one
([ADR 0009](adr/0009-the-stack-declares-its-own-address-space.md) says which other
failures are rolled back).

An opt-in **observability profile** (`up --observability`) adds two more services
— Dozzle (logs) and a Beszel hub + agent (metrics) — routed through the same
label contract at `logs.<tld>` / `metrics.<tld>` (both opt into the HTTP→HTTPS
redirect). They are inert unless the flag is passed, and the hub persists into
the `~/.proximo/data/beszel` bind mount. See
[Dev-time observability](observability.md).

## DNS

The DNS server (`internal/dns`) is intentionally tiny:

- A query for the TLD or any subdomain of it (`app.test`, `api.test`) →
  authoritative `A` record `127.0.0.1`. Non-`A` types return `NOERROR` with no
  records (the TLD is IPv4 loopback only).
- The same for this machine's [gateway names](#gateway-names), when it has any.
- Every other query is forwarded to an upstream resolver (Cloudflare/Google by
  default).

It publishes on host port **5354/udp** (not 53, to avoid a privileged bind; not
5353, which macOS mDNSResponder already owns). The host resolver points the TLD
at it:

- **macOS** — `/etc/resolver/<tld>` with `nameserver 127.0.0.1` and `port 5354`.
- **Linux** — a `systemd-resolved` drop-in
  (`/etc/systemd/resolved.conf.d/proximo-<tld>.conf`) with
  `DNS=127.0.0.1:5354` and `Domains=~<tld>`, then `systemd-resolved` is
  restarted.

Because DNS answers `*.<tld>`, **which hostnames exist is driven entirely by the
labels you set** — there is no per-host DNS registration. Gateway names are the
exception: they live outside the TLD, so the host resolver gets one entry for each.

## TLS and trust

`proximo` runs its own certificate authority so HTTPS is trusted with no browser
warning and no public ACME round-trip.

- **Local CA** (`internal/tls`) — a P-256 ECDSA CA generated on first
  `install` (10-year validity, `IsCA`, path-len 0) and reused afterwards, unless
  its files are damaged: then a new one replaces it. Stored
  as `tls/ca.pem` + `tls/ca-key.pem` in your [state home](installation.md#state-home-proximo)
  (`~/.proximo`).
- **Trust** — the CA is added to the **OS system trust store** (via built-in OS
  tooling) and the **NSS store** (Firefox/Chromium DBs, via `certutil`) when
  present. `uninstall` removes both.
- **Leaf certificates** — the watcher issues **one certificate per routed
  container**, with that container's hostnames as SANs, signed by the CA. Leaf
  validity is capped under **398 days** to satisfy the Apple/Chrome policy.
- **No wildcard** — a single `*.<tld>` is deliberately avoided: browsers reject
  TLD-level wildcards like `*.test`. Exact SANs are used instead.

## The watcher

The watcher (`internal/docker/watcher.go`) runs a reconcile loop — once at
start, then on Docker events (except the `exec_*` a healthcheck probe emits,
which change no routing), with a 30s safety resync.

Which routes exist, and why one is not served, is decided once, in the **route
plan** (`internal/docker/plan.go`): running containers in; routes to publish,
status rows, networks to join and warnings out. Building a plan inspects each
container at most once and changes nothing. The watcher applies it and logs its
warnings; `proximo status` builds the same plan and prints its rows. One reason
is known only while applying: when none of a route's `proximo.auth` passwords
can be hashed, publishing withholds the route from the plan before it writes
anything, and `proximo status` on the host cannot report it.

What Traefik reads is written in one place, the **dynamic directory**
(`internal/docker/dynamic.go`). The watcher hands it the plan and the peer
material, and it makes the directory match, in the order that never points
Traefik at a certificate already removed. A file whose content did not change is
not written, so Traefik does not reload for nothing.

The files are the only record of what was issued. At each reconcile a leaf is
reissued when it does not load, does not name exactly the route's hosts, is not
signed by the CA in use, or expires within 30 days; a restart of the watcher
reissues nothing. The CA is read again each time, so a new one needs no restart
either. Traefik watches the directory but not `certs/` below it, so the TLS config
starts with a digest of the certificates it lists: a reissued one changes the
file, and Traefik loads it.

A leaf is listed in the TLS config only when its certificate and key are both on
disk and match. When one cannot be issued or written, the previous pair stays in
service, or, with none, the route is served with the default certificate. If that
one cannot be issued either, the first local leaf that loads, another route's, takes its place.
The other routes are unaffected, and the next reconcile tries again. If the TLS
config itself cannot be written, no certificate is removed until it can.

```mermaid
flowchart TD
    event["Docker event"]
    tick["Watcher start, then every 30s"]
    incidents["Incident store"]
    plan["Route plan, from the running containers"]
    nets["Networks of Traefik and the inspector"]
    traefik["Traefik"]
    event -->|"first"| incidents
    event -->|"then, unless exec_*"| plan
    tick --> plan
    plan --> nets
    nets --> dynamic
    subgraph dynamic ["Dynamic directory"]
        routers["Router files"]
        certs["Certificates"]
        tls["TLS config"]
        stale["Removal of stale certificates"]
        routers --> certs --> tls --> stale
    end
    dynamic -.->|"router files and TLS config, reloaded on change"| traefik
```

Each reconcile:

1. **Finds Traefik** (the container labeled `proximo.role=traefik`), and stops
   here when it is not running.
2. **Selects routed containers** — opted in via `proximo.hosts` (and not
   `proximo.enable=false`), or via native `traefik.enable=true`. Stack
   containers (`proximo.role`) are never routed. Every rule about what a
   container's labels *declare* lives in `internal/docker/labels.go`, so the
   watcher, `proximo status` and the Incident store cannot disagree about whether
   a container is proximo's and what it asked for.
3. **Resolves the backend port** — `proximo.port` if set; otherwise the single
   exposed TCP port (auto-detected via `ContainerInspect`); ambiguous cases are
   skipped with a warning.
4. **Attaches Traefik to backend networks** so it can reach the containers, and
   detaches it from networks no longer needed. The inspector gets the same, for
   the containers labelled `proximo.inspect` only.
5. **Writes Traefik dynamic config** — one router + service file per
   container, or per set of Replicas, targeting `<container-name>:<port>` for
   each, or the inspector when under Inspection. `proximo.auth` passwords are
   hashed first. Stale files are removed.
6. **Issues the certificates** and the TLS config that lists them, and removes
   those of containers no longer routed.

The backend URL uses the **container name**, not its IP: once Traefik is on the
container's network, Docker's embedded DNS resolves the name, and names survive
restarts whereas IPs change. The exception is a container only on Docker's
default `bridge`, which has no such DNS: it is
[reached by its address](routing.md#multiple-networks).

The same event stream feeds one more thing. Every message is offered to the
**Incident** store before the reconcile runs, and it keeps the
[four kinds of Incident](observability.md#incidents--what-the-runtime-declared)
for any container proximo knows — routed, or carrying `proximo.transcript`. The
store is here rather than in the inspector because the watcher is the only stack
service holding both the Docker socket and the subscription, and the inspector
deliberately has neither: it sits in the request path. It is memory only, capped
per service and by age, and published on a loopback port for `proximo errors`.
See [ADR 0007](adr/0007-proximo-remembers-what-the-runtime-declares.md).

An Incident is one of the facts that fix the window of a
[Transcript](observability.md#transcripts--what-the-container-said). With a
request, the Exchange fixes it: the window is the time the request was live, and
the Exchange holds the Access record, the Transcript and, on an inspected route,
the Client reports. Without one, the Incident does, from the Service's previous
Incident, if any, up to itself.

```mermaid
flowchart TD
    subgraph request ["With a request"]
        access["Access record"]
        reports["Client reports, on an inspected route"]
        exchange["Exchange"]
        during["Window: while the request was live"]
        quoted["Transcript"]
        access -->|"part of"| exchange
        reports -->|"part of"| exchange
        exchange -->|"fixes"| during
        during -->|"cuts the container's output into"| quoted
        quoted -->|"part of"| exchange
    end
    subgraph norequest ["Without a request"]
        incident["Incident"]
        before["Window: up to this Incident, from the Service's previous one if any"]
        alone["Transcript"]
        incident -->|"fixes"| before
        before -->|"cuts the container's output into"| alone
    end
```

### The dashboard self-route

The Traefik container itself carries `proximo.role=traefik` and is therefore
**excluded** from container routing — so the watcher injects a **self-route** on
every reconcile, independently of the container list: a router for
`Host(traefik.<tld>)` targeting Traefik's internal `api@internal` service (no
backend port), plus a CA-signed leaf with `traefik.<tld>` as a SAN, listed in
`proximo-tls.yml` like any other. Unlike user containers (opt-in via
`proximo.redirect`), the self-route always includes the HTTP→HTTPS redirect:
`http://traefik.<tld>` 302-redirects to `https://` instead of 404ing on `:80`.
The route lives under the stable filename
`proximo-dashboard.yml` (outside the `proximo-route-*` cleanup glob) and its
reserved `dashboard` id is part of the active set each pass, so stale cleanup
never collects either file. The watcher learns the TLD from the `PROXIMO_TLD`
environment variable the compose file passes it (same as the `dns` service),
falling back to the default TLD. `traefik.<tld>` is reserved for the
stack: the route plan gives it to the self-route before containers compete for
hosts, and reports a claim on it as a Collision, even from a container withheld
for a reason of its own. Two are not reported: that of a container still starting
or unhealthy, whose row gives its health alone, and that of a native rule which
matches the host without [naming it](routing.md#which-native-rules-proximo-reads).

See [Routing](routing.md) for the label contract that drives all of this.

## Peer sharing

How a route labelled `proximo.share` reaches a colleague's browser — the how-to is
[sharing.md](sharing.md), the label [routing.md](routing.md#proximoshare--share-a-route-with-colleagues).
Every part of it is inert on a machine that has not opted in.

The mesh routes a colleague's DNS query to the peer DNS service, which answers
with this machine's mesh address. The peer relay accepts the connection on that
address and copies it to Traefik, which serves the route as it does locally.

```mermaid
sequenceDiagram
    participant B as Colleague's browser
    participant R as Colleague's resolver
    box This machine
        participant D as peer-dns
        participant P as peer-relay
        participant T as Traefik
        participant C as Project's container
    end
    B->>R: peer name?
    R->>D: peer name? (mesh address, port 5354)
    D-->>R: the mesh address
    R-->>B: the mesh address
    B->>P: TCP connection (mesh address, port 443)
    P->>T: every byte copied, over the Stack network
    Note over B,T: Everything below passes through peer-relay, unread
    B->>T: TLS handshake for the peer name
    T-->>B: peer leaf and Intermediate
    B->>T: request, Host: the peer name
    Note over T,C: By way of the inspector<br/>under Inspection
    T->>C: request, Host: the peer name
    C-->>T: response
    T-->>B: response
```

### The sharing states

One module turns the configuration and the installed intermediate into one state
(`internal/docker/sharing.go`); every reader that needs to know whether sharing
is on asks it, so a partly configured machine gets one answer. The states are ordered:

| State | Needs, besides the state above | Who asks for it |
| --- | --- | --- |
| Not configured | — | the peer Checks, which are then Skipped |
| Names known | machine label and Peer suffix | `proximo errors`, to recognise a peer name |
| Served | team root and an intermediate for this machine's subtree | `proximo status`, the `peer-routes` Check, the watcher's peer material |
| Resolvable | a usable (IPv4) address | `proximo status`, to warn when it is not reached |

The state also lists the missing values. The peer DNS service and the peer relay
cut across it: they need the names and a usable address, and no certificate. For the
relay, a [gateway name](#gateway-names) is enough.

A [gateway](#gateway-names) is not a state: its names need a machine label and a
Gateway suffix, and nothing of the above.

### Gateway names

*[ADR 0015](adr/0015-a-shared-route-answers-on-a-gateway-name.md).*

A shared route answers on its gateway names twice. On the peer entrypoint they join
the peer router: that is the team's gateway asking, through the peer relay. On
`websecure`, with SANs on the local CA's leaf, they have a router of their own: that
is this machine's own browser. In the local router they would lengthen its rule, and
so change which requests for the TLD it wins. A
machine with a gateway and no Peer suffix runs the relay without the peer DNS
service, and its `peer.json` carries the names alone.

On this machine the names resolve to the loopback. The `dns` service is told how
they end (`PROXIMO_GATEWAY_TAIL`) and answers them like the TLD; the CLI writes one
host resolver entry per exact name (`internal/dns/gateway.go`), marked as
proximo's, because the watcher runs in a container and cannot. The names are
synced after every converge. One whose container is starting is included, and one
whose container stopped is kept, so a restart asks for no password; all go when the
machine label or the suffix changes, at the next `up`, and at `uninstall`.

### The peer DNS service

*[Constraints](sharing.md#constraints) 6, 9. [ADR 0013](adr/0013-proximo-answers-the-peer-subtree.md).*

proximo's DNS server answers this machine's own peer subtree, `<machine>.<suffix>`,
and each colleague's resolver is routed to it by the mesh. Nothing central holds
records about the machines: a machine's routes are known only to that machine,
and are answered only by it, at any depth. A machine that is off stops answering
for its names; nothing else answers for it with a stale address.

- **A separate, peer-only listener.** The loopback DNS handler does not change.
  The peer handler answers `A` for any name under `<machine>.<suffix>`, at any
  depth, with the configured `<address>`; `AAAA` and every other type with
  NOERROR and no records, as the loopback handler does for the TLD. Every name
  outside the subtree gets **`REFUSED`**: no upstream forwarding and no `.test`,
  so the publishing machine is never a recursive resolver for the mesh.
- **Its own container port**, 5354. Docker Desktop rewrites the source address of a
  published port, so the server cannot tell a mesh query from a loopback one by
  its sender. The two handlers are kept apart by container port.
- **Its own Compose service**, published only on `<address>:5354`, UDP and TCP.
  A publish bound to an address no interface holds leaves its container
  `created`, and Docker's restart policy never retries it. Inside the `dns`
  service that would take `.test` down on every machine whose mesh is down at
  start; in a service of its own it fails alone. Every interface is not an
  option: Docker refuses a second publish of the loopback port, and it would
  expose the listener on the LAN.
- **Present if and only if** `machine`, the Peer suffix and a usable `address`
  are all configured. In any other state the service is absent from the materialised
  Compose file, which is then byte-identical to that of a machine that does not
  share; configured, the service is appended after the others and is
  profile-gated, so the core `up` never waits on it. The certificates are not
  required: a name that resolves while TLS fails is a stated state, not an error.
- **The watcher restarts it.** Docker Desktop and the mesh client both start at
  login, in no fixed order. Whenever the peer DNS service is `created` or
  `exited`, the watcher runs `docker start` on it on its fixed 30-second tick, never on an
  event, and logs a failed start once. It never
  inspects host interfaces, touches no other service, and does nothing on a
  machine where the service does not exist.
- **Not a core service.** It is not one of the services `stack` requires, so a
  mesh problem never fails `stack` and never skips the rest of `doctor`.

### The peer relay

*[ADR 0014](adr/0014-the-stack-listens-on-the-loopback.md).*

Traefik is published on `127.0.0.1` only, so a colleague's request cannot reach
it directly. The peer relay is what listens on `<address>:443`: it accepts TCP
and copies each connection, byte for byte, to Traefik's **peer entrypoint**,
`traefik:8443`, over the Stack network.

- **The peer entrypoint holds the peer routers and nothing else**, so a local
  name sent to `<address>:443` gets Traefik's 404. It is never published on the
  host, and takes every other setting from `websecure`. Native `traefik.*`
  routers stay off it: one that names no entrypoint gets `web` and `websecure`,
  the `asDefault` ones, and no label can name this one, `peer,proximo`
  ([why](adr/0014-the-stack-listens-on-the-loopback.md)).
- **TLS terminates at Traefik.** The relay reads nothing, so the SNI a
  colleague's browser sends arrives intact and [the peer route](#the-peer-route)
  matches it as before.
- **No PROXY protocol.** Nothing in proximo reads the client address. Traefik's
  access log records the relay's address for a shared request, which on Docker
  Desktop was already a rewritten one.
- **The peer DNS service's lifecycle.** Same profile, present under the
  same three values — or, for [gateway names](#gateway-names), with a Gateway suffix
  in place of the Peer suffix — started after the core converge, restarted by the watcher
  on the same tick, never a core service. A publish on an address no interface
  holds leaves it `created` without touching Traefik, which is why `<address>:443`
  is not one of Traefik's own publishes.
- **Only `:443`.** The mesh admits TCP 443 and 5354 between peers.

### The peer route

*[Constraints](sharing.md#constraints) 1, 4. [ADR 0012](adr/0012-a-peer-host-is-answered-without-rewriting-host.md).*

For a shared HTTP route the watcher writes a **second router** on the
[peer entrypoint](#the-peer-relay), the only kind of router there. Its rule is the alternation of the route's peer names
and [gateway names](#gateway-names)
(with the route's path prefix, when it has one); it points at the **same
service** as the local router — the Inspection hop's, when the route is
inspected — and carries the **same middleware chain**. `Host` is never rewritten.
`proximo.redirect` adds nothing to it: peers reach `:443` only.

- **Peer hosts are a distinct field** of the routed container, never merged into
  its local hosts. The local host list feeds the router rule, the SANs the local
  CA signs and the Collision detector; a peer name reaching the local CA's
  certificate would be valid and untrusted, and silent until a colleague's
  browser refused it.
- **The peer router carries peer names only when** the machine label, the Peer suffix,
  the team root and an intermediate for this machine's subtree are all
  configured; [gateway names](#gateway-names) need none of the last three. The CLI then copies the peer material — the machine label and
  suffix (`peer.json`), the intermediate and the machine key — into the stack's
  `ca/` directory, which the watcher already mounts, so the Compose file does not
  change; every `config` setter copies it at once and the watcher re-reads it each
  reconcile (`internal/docker/peer.go`). Without them the route
  stays local and fully working. A peer router served under an untrusted chain
  would warn exactly as an interception does.
- **proximo does not know a mesh exists.** The mesh client runs on the host
  beside the stack, and [the peer relay](#the-peer-relay) is published on the
  address it holds. proximo calls no mesh API, discovers nothing and names no
  vendor: it is told a label, a suffix and an address.

### Peer certificates and the default certificate

*[Constraints](sharing.md#constraints) 7, 8. [ADR 0010](adr/0010-peer-certificates-come-from-a-name-constrained-team-root.md).*

- **The team root** is a trust anchor of its own, never in place of the machine's
  local CA, and alone on a machine that only opens shared routes and has none. It is installed and removed under **names of its own**, so
  removing one anchor can never remove the other: its own Linux trust file
  (`proximo-team-root.crt`), its own NSS nickname (`proximo team root`), and on
  macOS deletion by SHA-1 fingerprint, because `delete-certificate -c` matches a
  substring of a common name the team chose.
- **The intermediate** is held in the TLS state directory with the machine key
  that never leaves the machine.
- **Peer leaves** are signed locally with the intermediate, exactly as the local
  CA signs `.test` leaves: one per shared container, its peer names as exact
  SANs, 397 days, reissued under the [same rule](#the-watcher), a new intermediate
  included, and removed when the
  container stops being shared. The certificate file presents the intermediate
  after the leaf, since a colleague's machine holds only the root. Traefik reads
  them through the same file provider. SNI selects between a route's two leaves.
- **No wildcard**, at any level ([constraint 8](sharing.md#constraints)).
- **The default certificate is nameless.** Traefik has one TLS store and one
  default certificate, served whenever no leaf matches the SNI. proximo writes a
  certificate with **no SAN at all**, signed by the local CA, as that default —
  with zero routes and whether or not the machine is configured. Only when it
  cannot be issued does a route's leaf stand in for it. A name
  this machine does not serve therefore gets the same certificate whether it is
  an unshared route or an invented name, and the certificate names none of the
  machine's local routes. A local `.test` name with no route stays in the error
  class it had before: a trusted issuer and the wrong name. `sniStrict` is not
  used: it is global, and would turn local clients without SNI into handshake
  failures.

## Source map

| Path | Responsibility |
| --- | --- |
| `main.go`, `internal/cli/` | The `proximo` command surface (Cobra). |
| `internal/config/` | Persisted config (TLD, the peer-sharing values and their validation), per-user paths. |
| `internal/dns/` | The wildcard DNS server + host-resolver wiring. |
| `internal/tls/` | Local CA, leaf issuance, system + NSS trust; the team root as a second anchor, the machine key, its CSR and its intermediate (`intermediate.go`, `peer.go`). |
| `internal/docker/` | Embedded stack (`assets/`), `compose` driver, the watcher, the route plan it shares with `proximo status` (`plan.go`), the [sharing states](#the-sharing-states) (`sharing.go`), what a container's labels declare (`labels.go`), the dynamic directory Traefik reads (`dynamic.go`), the native rules Traefik serves for a container and their blocking (`native.go`) and their validity (`rule.go`), the Incident store and its loopback read API. |
| `internal/observability/` | Opt-in observability: generated hub secret + env files, Beszel hub-client bootstrap. |
| `internal/platform/` | OS / package-manager detection, privileged host ops. |
| `internal/checks/` | The Check registry, the Report, and the host readings behind them (`proximo doctor`, and the pre-install subset `install`/`up` gate on). |
| `internal/transcript/` | Reading a Transcript back: the window an Exchange or an Incident fixes, the cut, and the silences it tells apart. |
| `internal/inspect/` | The Inspection hop: the injected agent (`assets/agent.js`), response injection, CSP reconciliation, report ingest, the in-memory Exchange store. |
| `cmd/dnsserver/`, `cmd/watcher/`, `cmd/inspector/` | Entrypoints for the in-stack services — all three built into the one published image by the root `Dockerfile`. |
| `tools/team-ca/` | The custodian's tool: mints the team root and signs intermediates, run through Docker by `team-ca.sh`. Not shipped in the CLI. |
