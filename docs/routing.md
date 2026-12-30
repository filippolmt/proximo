# Routing — exposing a container

[← back to docs index](README.md)

Routing is **opt-in**: a container is exposed only when you label it. The
primary path is the small **proximo-native** label set; native Traefik labels
keep working for advanced cases.

## The proximo labels

| Label | Required | Default | Meaning |
| --- | --- | --- | --- |
| `proximo.hosts` | **yes** | — | Comma-separated hostname(s) under the configured TLD. **Its presence opts the container in.** |
| `proximo.port` | no | auto-detected | Backend port. Omit when the image `EXPOSE`s exactly one port. |
| `proximo.enable` | no | `true` | Opt-out switch. Set to `false`/`0`/`no` to park the container. |
| `proximo.redirect` | no | `false` | Opt in to an HTTP→HTTPS redirect for the container's hosts. Truthy: `true`/`1`/`yes`. |
| `proximo.path` | no | — | Path **prefix** (must start with `/`) scoping the routes, so several containers can share one host on distinct prefixes. Invalid values skip the container. |
| `proximo.path.strip` | no | `false` | Strip the matched prefix before the backend (so `/api/users` arrives as `/users`). Truthy: `true`/`1`/`yes`. |
| `proximo.health` | no | `true` | Gate routing on the container's Docker healthcheck: a container that declares one is routed only while `healthy`. Set to `false`/`0`/`no` to route as soon as it is running. No effect on containers without a healthcheck. |
| `proximo.auth` | no | — | Require HTTP basic auth. Comma-separated `user:password` pairs; plaintext passwords are hashed on disk and at most 72 bytes long. An invalid pair is skipped with a warning; with no valid pair left, a blank label included, the route is **not served**. HTTP-only; ignored with a warning on TCP routes. |
| `proximo.cors` | no | — | Add CORS response headers. `true` for permissive CORS, or a comma-separated allowed-origin list. A blank value is skipped with a warning. |
| `proximo.header.<Name>` | no | — | Add a custom response header `<Name>: <value>`. Repeatable; an invalid header name is skipped with a warning. |
| `proximo.inspect` | no | `false` | Serve the container's HTTP routes through the Inspection hop, which injects a reporting agent into HTML responses and records what the browser reports. Truthy: `true`/`1`/`yes`. HTTP-only; ignored on TCP routes and on replica sets. See [Inspection](observability.md#inspection--what-the-browser-saw). |
| `proximo.share` | no | `false` | Also serve the container's HTTP routes on their [peer names](#proximoshare--share-a-route-with-colleagues), for colleagues on the team's mesh. Truthy: `true`/`1`/`yes`. Declares intent, not reachability. HTTP-only; ignored with a warning on TCP routes. |
| `proximo.tcp.port` | no | — | Route the container's hosts over **TCP-over-TLS by SNI** on the given backend port (for DBs, gRPC, MQTT, HTTPS backends). Invalid values are skipped with a warning. |
| `proximo.tcp.ports` | no | — | Comma-separated form of `proximo.tcp.port`. Note: SNI routes by host only, so several ports on one host cannot be told apart — give each TCP service its own host. |
| `proximo.tcp.tls` | no | `terminate` | TLS mode for TCP routes: `terminate` (proxy terminates with the per-host proximo cert, forwards plaintext) or `passthrough` (proxy routes the raw TLS stream by SNI; the backend terminates). |
| `proximo.transcript` | no | `false` | **Routes nothing.** Makes a container with no host known to proximo, so what the runtime declares about it — an exit, a restart, an OOM kill — is recorded and its output can be quoted. For workers, queue consumers and jobs. Truthy: `true`/`1`/`yes`. See [Incidents](observability.md#incidents--what-the-runtime-declared). |

Every label above is about how a container is *reached*, with one exception:
`proximo.transcript` says a container can be *quoted*. Those are two independent
axes — a worker has no host and still has output worth reading — and the label is
listed here, among proximo's labels, because a label kept outside the list of
labels is one nobody finds. It publishes no route, no certificate and no DNS
name; on a container that is already routed it is redundant and accepted in
silence.

Minimal example — the port is auto-detected because `traefik/whoami` exposes a
single port:

```yaml
services:
  whoami:
    image: traefik/whoami
    labels:
      - "proximo.hosts=whoami.test"
```

```sh
docker compose up -d
open https://whoami.test     # trusted HTTPS, no warning
proximo status
```

## The two hosts every route gets

Every proximo route answers on **two** hosts, always, with no label to write and
no switch to turn off:

| | Example | Contested? |
| --- | --- | --- |
| **Bare host** — what you declared | `api.test` | yes: one container serves it |
| **Qualified host** — with the Namespace inserted | `api.shop.test` | never |

The **Namespace** is the container's Compose project name (`shop` above,
`_` rewritten to `-`), so the qualified host needs nothing from you beyond
already using Compose. It is derived from the *declared host*, not the container
name, so every replica of a scaled service shares it.

```sh
$ proximo status
CONTAINER   URL
shop-api-1  https://api.test  + api.shop.test
```

Both hosts go into the same router rule and the same certificate, so both are
trusted HTTPS from the first request. Because the qualified host can never be
taken from a container by another claimant, it is the name to put in a README, a
`.env`, or a colleague's bookmark.

Two cases get **no** qualified host:

- **A container outside a Compose project** — there is no project name to insert,
  and it is the one case with no safety net. The remedy is short: put it in a
  Compose project.
- **A declared host outside the configured TLD** (`api.example.com`) — the local
  resolver answers for `<tld>` only, so a qualified form of it would never
  resolve.

The stack's own routes (`traefik.<tld>`, and `logs`/`metrics` under
[observability](observability.md)) stay unqualified: the stack is not a project.

A collision inside **one** project is the one case the qualified host cannot
soften — two containers of `shop` claiming `api.test` also claim
`api.shop.test`, so the loser is left with nothing and `proximo status` says so.
Give one of the two a different `proximo.hosts`.

> **Cookie scope.** Under `api.shop.test` an app served at `shop.test` can set
> `Domain=shop.test` and be sent that cookie by every qualified host of the
> project — whereas `api.test` and `db.test` are isolated origins, because
> browsers refuse `Domain=test` for a single-label TLD. Inside one project that
> is usually what you want; it is a deliberate trade
> ([ADR 0003](adr/0003-every-route-answers-on-a-qualified-host.md)).

## proximo.hosts — opt in and pick the host(s)

Declaring `proximo.hosts` is the **only mandatory step** to be routed; no
separate enable label is needed.

```yaml
labels:
  - "proximo.hosts=app.test, api.test"   # both route to this container
```

- Multiple hosts are comma-separated; all of them route to the container and all
  land in the container's certificate SANs.
- Surrounding whitespace is trimmed and empty entries are ignored
  (`app.test,,  ,api.test` → `app.test`, `api.test`).
- Case does not matter, as in Traefik: a host is lowercased when the label is
  read and listed once, so `Web.test` and `web.test` are one host. On two
  containers they are a [Collision](troubleshooting.md#a-host-collision-is-reported),
  or [replicas](#round-robin-across-replicas) when the rest matches too.
- Hostnames are validated to a hostname character set; invalid entries are
  rejected and a warning is logged (see
  [where to read watcher warnings](troubleshooting.md#where-to-read-watcher-warnings)) —
  this also prevents injection into the generated config.
- Use hostnames under the configured TLD (default `.test`) so DNS resolves them.
- Each host under the TLD also gets its qualified counterpart
  ([the two hosts every route gets](#the-two-hosts-every-route-gets)):
  `app.test, api.test` in project `shop` is served on four names.
- Declaring a host that proximo would have generated (`api.shop.test`) is
  allowed and wins: proximo withdraws its own generated name and reports the
  withdrawal in `proximo status`.

> **Reserved host.** `traefik.<tld>` (e.g. `traefik.test`) is reserved for the
> stack's own Traefik dashboard, whatever the claiming container is called. A
> container that declares it in `proximo.hosts` never gets it, at any
> `proximo.path` and as a TCP route too: `proximo status` reports a
> [Collision](troubleshooting.md#a-host-collision-is-reported), and the
> container keeps its other hosts, `traefik.<project>.<tld>` included. A
> [native HTTP rule](#native-traefik-labels-backward-compatible) naming it
> is reported the same way but not withheld, because Traefik serves it without
> proximo: it can still answer in the dashboard's place until you move it. A
> native TCP rule naming it is reported because it never answers there: the
> dashboard does. A native rule that matches the host without naming it, such as
> a `HostRegexp` or a bare `PathPrefix`, is not reported: see
> [which native rules proximo reads](#which-native-rules-proximo-reads).

> **Collisions are reported, not resolved.** When two containers claim one bare
> host other than the reserved one, one of them serves it and the other is listed in `proximo status` with
> the reason and the name of the container that won — it keeps every other host
> it declared and stays reachable at its qualified host. See
> [a host collision is reported](troubleshooting.md#a-host-collision-is-reported).

## proximo.port — usually you can omit it

The backend port is resolved as:

1. `proximo.port` if set, else
2. the single exposed TCP port, auto-detected by inspecting the container, else
3. **skipped** — when the container exposes zero or several ports and no
   `proximo.port` is given, the container is not routed and a warning describing
   the ambiguity is logged (see
   [where to read watcher warnings](troubleshooting.md#where-to-read-watcher-warnings)).
   `proximo status` reflects this: it shows the
   container flagged (`⚠ set proximo.port`) rather than as a working route, since
   the watcher does not actually serve it.

```yaml
labels:
  - "proximo.hosts=app.test"
  - "proximo.port=8080"      # needed only when EXPOSE is 0 or many ports
```

## proximo.enable — temporary opt-out

Defaults to `true`. Park a container without deleting its labels:

```yaml
labels:
  - "proximo.hosts=app.test"
  - "proximo.enable=false"   # not routed until you flip it back
```

Falsy values are `false`, `0`, `no` (case-insensitive). Anything else (or
absence) means enabled.

## proximo.redirect — opt in to the HTTP→HTTPS redirect

Defaults to `false`. By default a routed container is served on HTTPS only:
`https://<host>` routes, while a plain `http://<host>` request is **not**
redirected and **not** served — Traefik returns 404 on `:80` for that host
(the proxy still listens on `:80`, it just has no router for the host). Opt in
per container to redirect HTTP to HTTPS:

```yaml
labels:
  - "proximo.hosts=app.test"
  - "proximo.redirect=true"   # http://app.test -> https://app.test (302)
```

Truthy values are `true`, `1`, `yes` (case-insensitive); anything else (or
absence) leaves the redirect off. When enabled, the watcher writes an extra
`web`-entrypoint router with a `redirectScheme` middleware for the container's
hosts; the redirect is a 302 (non-permanent) so removing the label later is not
sticky in browser caches. The HTTPS router is unchanged.

> **BREAKING (behavior change).** Earlier versions redirected **every** host
> from HTTP to HTTPS globally. That global redirect is gone — the redirect is now
> opt-in per container. A host that relied on the automatic redirect must add
> `proximo.redirect=true` to keep it; the one-line fix is the label above. This
> takes effect on the next `proximo update`/`up`.

## proximo.health — wait for the container to be healthy

Defaults to `true`. When a container declares a Docker `HEALTHCHECK`, proximo
publishes its route and certificate **only while it reports `healthy`**, and
withdraws the route when it turns `unhealthy`. This closes the window where a
container is up but still booting (DB migrations, JIT warmup, slow start) and
would otherwise answer `502`/`503` until it is actually ready.

```yaml
services:
  app:
    image: my/app
    healthcheck:
      test: ["CMD", "curl", "-f", "http://localhost:8080/healthz"]
      interval: 5s
      retries: 5
    labels:
      - "proximo.hosts=app.test"   # routed only once health == healthy
```

- A container **without** a healthcheck is unaffected: it routes as soon as it
  is running, exactly as before. The gating is strictly additive.
- While a health-gated container is starting, `proximo status` lists it as
  `starting (waiting for healthy)` — recognized and opted in, just not serving
  yet — so "not ready" is distinct from "misconfigured/absent".
- The watcher reacts to Docker `health_status` events, so the route appears
  within moments of the container turning healthy, not at the next 30s resync.
- Opt out with `proximo.health=false` (truthy off-values `false`/`0`/`no`) when
  the healthcheck is stricter than "can serve HTTP" (e.g. it waits for a warm
  cache); the container then routes on running regardless of health.

```yaml
labels:
  - "proximo.hosts=app.test"
  - "proximo.health=false"   # route on running, ignore the healthcheck
```

> A broken healthcheck never reaches `healthy`, so the route never appears.
> `proximo status` shows the container as `starting` (not silently missing);
> `proximo.health=false` is the escape hatch.

## proximo.path — split one host across containers

By default a host maps wholesale to one container. `proximo.path=<prefix>` scopes
a container's routes to a URL **prefix**, so several containers can share one host
under different prefixes — the classic SPA-plus-API split:

```yaml
services:
  frontend:
    image: my/spa
    labels:
      - "proximo.hosts=app.test"          # serves everything else: app.test/
  backend:
    image: my/api
    labels:
      - "proximo.hosts=app.test"
      - "proximo.path=/api"               # app.test/api/... routes here
      - "proximo.path.strip=true"         # backend sees /users, not /api/users
```

- The match is a **prefix**, not an exact path: `proximo.path=/api` matches
  `/api`, `/api/`, `/api/users`, etc. (`proximo.path=/` is equivalent to no path.)
- The prefix **must start with `/`**; an invalid value skips the container and
  logs a warning (see
  [where to read watcher warnings](troubleshooting.md#where-to-read-watcher-warnings)).
- The most specific (longest) prefix wins automatically — `/api/v2` beats `/api`
  beats a bare host, however many names that one has — so you never tune Traefik
  priorities by hand.
- `proximo.path.strip=true` removes the matched prefix before the request reaches
  the backend (off by default, since many backends expect the full path).
- A bare container with no `proximo.path` (the `frontend` above) keeps matching
  **all** paths for its hosts, so it naturally serves as the fallback.
- Two containers claiming the same host **and** the same prefix collide; the
  lexicographically-first container name serves it and the other is reported by
  `proximo status` — the same host-by-host resolution as any other
  [collision](troubleshooting.md#a-host-collision-is-reported).

`proximo status` lists each container with its prefix in the URL
(`https://app.test/api`), so you can see the split at a glance.

## proximo middlewares — auth, CORS, custom headers

Three curated labels reproduce the edge behavior you usually need in front of a
dev container without hand-writing `traefik.*` middleware blocks. They are opt-in
and compose: a router can carry all three, applied in the fixed order
**auth → CORS → custom headers**. Each validates independently — a malformed
value invalidates only *that* middleware (skipped with a warning), leaving the
container's routing and its other middlewares intact. The one exception is a
`proximo.auth` with no usable credential, which withholds the route.

```yaml
services:
  api:
    image: my/api
    labels:
      - "proximo.hosts=api.test"
      - "proximo.auth=alice:s3cret, bob:hunter2"  # basic auth, two users
      - "proximo.cors=true"                        # permissive CORS
      - "proximo.header.X-Env=dev"                 # X-Env: dev on responses
```

**`proximo.auth`** — comma-separated `user:password` pairs. Requests without
valid credentials get `401`; valid ones are forwarded. Plaintext passwords are
**bcrypt-hashed when written to the proxy config**, so the dynamic file never
stores a cleartext secret. A value already in htpasswd hash form (`$2y$`/`$2a$`/
`$2b$`/`$apr1$`/`$1$` prefix) is passed through unchanged — use it to keep the
plaintext out of your compose file entirely.

A pair is **invalid** when it lacks the `:`, the user or the password, or when a
plaintext password is longer than 72 bytes, bcrypt's limit (a pre-hashed value has
no such limit). An invalid pair among valid ones is dropped with a watcher
warning, and the other users still get in.

**A route that asks for authentication is never served without it.** When no pair
is usable — all of them invalid, or the label blank, as an unset Compose variable
leaves it — the route is withheld on every host, its
[peer names](#proximoshare--share-a-route-with-colleagues) included, and
`proximo status` flags it with the cause. The offending entry is named by its
position, never by its text:

```
⚠ not served — proximo.auth has no usable credential (entry 1: password over 72 bytes)
```

To serve the route without authentication, remove the label.

`proximo.auth` guards the route proximo builds from `proximo.hosts`, and cannot
guard a [native `traefik.*` rule](#native-traefik-labels-backward-compatible) on
the same container: that rule is
[blocked](#proximoauth-blocks-the-containers-native-rules) instead.

> **Security note.** The password you put in the label is visible in
> `docker inspect` (Docker stores labels verbatim). proximo hashes it *on disk*
> in the proxy config, not in the label. This is a dev-time tool; for a host you
> care about, pass a pre-hashed value so no cleartext lives anywhere.

**`proximo.cors`** — `true` (or `1`/`yes`) emits permissive CORS response
headers (all origins, common methods, any header) and answers `OPTIONS`
preflight. Scope it instead with a comma-separated origin list, e.g.
`proximo.cors=https://app.test`, to advertise only those origins.

**`proximo.header.<Name>`** — adds a custom response header. Repeat the label
for several headers (`proximo.header.X-Env=dev`,
`proximo.header.X-Region=eu`); they accumulate.

`proximo status` shows a **MIDDLEWARES** column listing the active middlewares
per container so you can confirm what is wired.

> **The curated set is deliberately small.** Rate limiting, retries,
> forward-auth, IP allowlists and the rest of Traefik's catalog are out of scope
> — raw `traefik.*` middlewares remain the escape hatch (see
> [Native Traefik labels](#native-traefik-labels-backward-compatible)).

## proximo.inspect — see what the browser saw

An inspected route is served **through a proximo hop** instead of straight to
your container. The hop injects a small reporting agent into HTML responses, and
records the request it served alongside whatever the browser reported while that
page was live — an uncaught exception, a rejected promise, a CSP violation, the
console and network breadcrumbs that led up to it, and a snapshot of the DOM at
the moment it broke.

```yaml
services:
  web:
    image: node:22
    labels:
      - "proximo.hosts=web.test"
      - "proximo.inspect=true"
```

```sh
proximo errors --host web.test
```

It is **opt-in and never opt-out**, because it is the one proximo label that
changes the bytes your project sent: every other label only adds routing. It
applies to HTTP routes only — a TCP (SNI) route has no response body to inject
into, so the label is ignored with a warning — and it is refused for a
[replica set](#round-robin-across-replicas), because the hop forwards to a single
backend; scale the service to one replica to inspect it.

Read [Inspection](observability.md#inspection--what-the-browser-saw) for what is
captured, what is deliberately not, and where the data lives.

## proximo.share — share a route with colleagues

*[Constraints](sharing.md#constraints) 1, 2, 3.*

`proximo.share` is a **pure switch**: not required, default `false`, truthy
`true`/`1`/`yes` (case-insensitive), anything else leaves sharing off — the
grammar of `proximo.redirect`, `proximo.inspect` and `proximo.transcript`. It
carries no name, no list of people and no suffix:

- **No name.** The peer names are derived. A label that could set one would let
  two routes on one machine claim the same peer name.
- **No policy.** The mesh grants access to a *machine*, never to a route
  ([who can reach a shared route](sharing.md#who-can-reach-a-shared-route)), and proximo
  holds no identity a list could be matched against. A list in the label would
  look enforced and would not be. A route that must be narrower than its machine
  carries [`proximo.auth`](#proximo-middlewares--auth-cors-custom-headers).
- **No suffix.** The machine label, the Peer suffix and the certificates are
  machine configuration ([`docs/cli.md`](cli.md#proximo-config-machine)).

A shared route keeps its Bare and Qualified `.test` hosts, unchanged in name and
in meaning. It **gains two peer names**, always both:

| | Derivation | `api.test` in project `shop` |
| --- | --- | --- |
| **Bare peer name** | the declared host, with `.<tld>` replaced by `.<machine>.<suffix>` | `api.<machine>.<suffix>` |
| **Qualified peer name** | the Qualified host, with `.<tld>` replaced by `.<machine>.<suffix>` | `api.shop.<machine>.<suffix>` |

The rule is the local one with a longer suffix, so it holds wherever the local
rule holds:

- **A multi-label declared host keeps its whole base.** `api.v2.test` in project
  `shop` answers at `api.v2.<machine>.<suffix>` and
  `api.v2.shop.<machine>.<suffix>`.
- **A route whose host already carries its Namespace** (`api.shop.test` in
  project `shop`) has no Qualified host, so it gets one peer name,
  `api.shop.<machine>.<suffix>`.
- **A container outside a Compose project** has no Namespace and gets the Bare
  peer name only — the same missing safety net
  [the two hosts every route gets](#the-two-hosts-every-route-gets)
  already declares.
- **A declared host outside the TLD** (`api.example.com`) produces no peer names,
  with a watcher warning. The route's other hosts are still shared.
- **A container that loses a Collision** for its Bare host keeps only its
  Qualified peer name: there is no Bare host to derive the other from. A
  Collision between peer names on one machine is the local Collision carried
  over, reported by the same machinery. Two machines never collide: the machine
  label separates them.
- **A peer name longer than 253 octets, or with a label longer than 63**, is not
  served, with a watcher warning — a label fault, like every other.

On a machine with a [gateway](sharing.md#sharing-through-a-gateway) configured the
route also gains a **gateway name**, `<name>--<machine>.<gateway-suffix>`: the
declared host without its TLD, its dots turned into dashes, then **two** dashes and
the machine label. A host that would make it start with `xn--` has none. It is derived from
the Bare host only, so a container that loses that host has none. Two hosts that
derive the same one (`a.b.test` and `a-b.test`) are settled whatever their paths: one
keeps it, and the other is reported by the watcher and in the `GATEWAY` column of
`proximo status`.

Everything else about the route travels with it unchanged. The peer names go to
the **same service** through the **same middleware chain** — `proximo.auth`,
`proximo.cors`, `proximo.header.*` and `proximo.inspect` included — so a
colleague's request is the request a local browser makes, through another name.
`proximo.redirect` is the exception: it covers the local hosts only, because a
colleague reaches this machine on `:443` and never on `:80`. **Replica sets are
shared normally**: the peer names point at the service, not at one backend.

`proximo.share` is per container, so a host split across containers with
`proximo.path` is shared per container. Sharing only the container that serves
`/api` gives a peer name that answers `404` at its root and serves `/api`. That
is the contract working: a peer name is the union of the routes that opted in,
not a proxy for the whole site.

**TCP routes are not shared.** A route declaring `proximo.tcp.port` is routed by
SNI and has no HTTP layer, and a `passthrough` backend could not present a peer
certificate anyway. The label is ignored, with a watcher warning and a
[`proximo status`](cli.md#the-peer-column) row.

**The label declares intent, never reachability.**

> `proximo.share` declares that this route is to be served on its peer names.
> Whether a colleague can actually reach it additionally depends on this
> machine's machine label, Peer suffix, team root and intermediate being
> configured, and on the mesh being up — none of which the label controls.

On a machine with a [gateway](sharing.md#sharing-through-a-gateway), its gateway name
needs only the machine label and the address. With any of the four missing, proximo
emits no route for the peer names: the label is set,
correctly honoured, and the route does not answer on its peer names.
`proximo status` says which value is missing. With the mesh down, proximo
cannot tell, and says nothing.

**An unshared route is unreachable from the mesh by construction.** The mesh
reaches [an entrypoint](architecture.md#the-peer-relay) that serves peer routes
and nothing else: an unshared route, a TCP route, a native `traefik.*` route and
the dashboard are not on it, whatever name or `Host` a colleague sends. Without
the label there is no peer route at all, so a colleague who guesses an unshared
route's peer name gets exactly what a name nobody declared gets
([a shared link fails with a certificate error](troubleshooting.md#a-colleague-sees-a-certificate-error-on-a-shared-link)).
Removing the label withdraws the peer route at the next reconcile, with no
draining and no grace period: a colleague holding the page open holds a page,
not a session.

**Send the Qualified peer name.** `proximo status` prints both, because it
reports facts, but the Bare peer name is the one a Collision can move.

### What an app needs to be shareable

*[Constraints](sharing.md#constraints) 4.* proximo detects nothing here. An app is shareable when it has two
properties, and the self-test below checks both:

1. **Every absolute URL is derived from the request** — `Host`, or
   `X-Forwarded-Host` — never from a configured base URL (`APP_URL`,
   `SITE_URL`, `ROOT_URL` and the like). Traefik passes `Host` through
   unrewritten and sets `X-Forwarded-Host` to the peer name and
   `X-Forwarded-Proto` to `https`, so an app that builds URLs from the request
   needs no change. One built from a configured base sends a colleague's browser
   to a `.test` host that does not resolve on their machine.
2. **Cookies are host-only**, with no `Domain` attribute. A cookie pinned to
   `Domain=<name>.test` is refused on the peer name, so the login appears to
   succeed and never sticks. A cookie pinned to the Peer suffix is sent to every
   shared route of every colleague, because the whole mesh is one site.

**The self-test**: open your own route's **Qualified** peer name in your own
browser, log in, and navigate. If you stay on the peer name and the session
holds, the app is shareable. It needs no colleague, because this machine's
resolver reaches its own peer names like anyone else's.

A WebSocket needs no caveat: Traefik proxies the upgrade on the same route, and
`Origin` and `Host` carry the same peer name, so an origin check comparing them
passes.

A session started on the `.test` host does not follow onto the peer name, and
the reverse: they are different sites. You log in once per name.

## proximo.tcp.port — route TCP services by name (SNI)

HTTP routing multiplexes every host on `:443` by the `Host` header, but raw TCP
services (Postgres, Redis, MySQL, gRPC, MQTT, HTTPS backends) have no such key.
Because those services speak TLS, proximo routes them by the connection's **TLS
SNI** — the hostname in the ClientHello — on the *same* `:443` entrypoint, so a
DB is reachable by name with no extra port and no host-port collisions between
parallel stacks.

```yaml
services:
  db:
    image: postgres:17
    environment: { POSTGRES_PASSWORD: dev }
    labels:
      - "proximo.hosts=db.test"
      - "proximo.tcp.port=5432"     # TCP-over-TLS by SNI, no new port
```

```sh
docker compose up -d
# Connect on :443 (where the SNI router listens), not the backend port 5432.
# db.test resolves to 127.0.0.1; SNI db.test routes the TLS stream to the backend's 5432.
psql "postgresql://postgres:dev@db.test:443/postgres?sslmode=require"
proximo status                       # lists the TCP route + its TLS mode
```

- **The client must use TLS with SNI.** SNI is the only routing key, so the
  client connects to `db.test:443` with SNI `db.test` (e.g. `sslmode=require`).
  Plain TCP without TLS/SNI has no key and is **not** supported (nor is UDP) —
  publish those directly with `-p` and use the free `*.test` DNS name.
- **TLS mode.** By default proximo **terminates** TLS at the proxy using the
  per-host certificate its CA already issues (the same trust as HTTPS) and
  forwards **plaintext** to the backend — zero TLS setup in the container. Set
  `proximo.tcp.tls=passthrough` when the backend must terminate TLS itself.
- **Hosts route, not ports.** Each host in `proximo.hosts` routes by SNI to the
  declared port. Since SNI carries only the hostname, give each TCP service its
  own host; declaring several ports on one host cannot be disambiguated by SNI.
- **Coexists with HTTP.** A connection whose SNI matches a TCP route is served by
  it; every other SNI falls through to the HTTP routers on the same `:443`.

## Round-robin across replicas

Two or more containers declaring the **same host and the same backend port** —
HTTP (`proximo.port`) or TCP (`proximo.tcp.port`) — are treated as replicas of one
service: proximo emits a single router whose load balancer carries one server per
container and distributes traffic round-robin. A lone container is unchanged (one
server). Containers on the same host and the same path that differ in middleware or
redirect are **not** merged — they still resolve deterministically as a collision (see
[proximo.path](#proximopath--split-one-host-across-containers)). `proximo status`
marks a balanced route with `(balanced ×N)`.

A One-off — the container `docker compose run` starts — never joins the route: it
inherits the service's labels (proximo and `traefik.*` alike) but runs a command,
so it is not routed at all. It is still observed for Incidents, and `proximo status` lists it
as a one-off container with no route. Serve the route with `docker compose up`.

## What happens behind the scenes

For each routed container the watcher:

- writes a Traefik HTTP router + service targeting `http://<container-name>:<port>`,
  or, for a TCP-labeled container, a TCP router matching `HostSNI(<host>)` + service
  targeting `<container-name>:<port>` on the shared `:443` entrypoint,
- collapses replicas (same host + port) into one router/service with a server per
  backend,
- issues one CA-signed certificate whose SANs are exactly that container's hosts,
- ensures DNS resolves those hosts to `127.0.0.1`.

So the hostnames you declare are exactly the ones that resolve **and** the ones
the certificate covers — HTTPS is trusted with no browser warning. See
[Architecture](architecture.md#the-watcher) for the reconcile loop.

## Native Traefik labels (backward compatible)

Existing setups using native `traefik.*` labels keep working unchanged — the
Docker provider stays enabled. A container is still routed when it sets
`traefik.enable=true` and a `Host(...)` router rule, and the watcher issues its
certificate the same way ([which rules it reads](#which-native-rules-proximo-reads)).

```yaml
labels:
  - "traefik.enable=true"
  - "traefik.http.routers.web.rule=Host(`web.test`)"
  - "traefik.http.services.web.loadbalancer.server.port=80"
```

Reach for raw `traefik.*` labels when you need features not expressible with
proximo labels — middlewares beyond the curated set, exact-`Path` or regex
rules, header matching. The common edge needs no longer require them: use
[`proximo.path`](#proximopath--split-one-host-across-containers) for the
SPA-plus-API split and the
[proximo middlewares](#proximo-middlewares--auth-cors-custom-headers) for basic
auth, CORS, and custom response headers. You can mix schemes across containers
freely.

> **Avoid declaring the same host in both schemes.** If a host appears in both a
> `proximo.hosts` label and a native `traefik.*` router rule, proximo withdraws
> its own router and the native rule serves the host alone; `proximo status`
> lists the host under the container carrying the rule and reports the withdrawal
> (see [a host collision is reported](troubleshooting.md#a-host-collision-is-reported)).
> Use one scheme per host.

### Which native rules proximo reads

Traefik serves a native rule whether or not proximo understands it. What proximo
reads is the hosts the rule names: each gets a certificate and a row in
`proximo status`, and no proximo route is put on it. It reads them the way the
stack's Traefik does.

| Read | Not read, because Traefik does not serve it |
| --- | --- |
| `traefik.enable` set to `true`, `1` or `t` | `yes`, or mixed case such as `tRue` |
| `traefik.HTTP.Routers.web.Rule`: a key in any case after `traefik.` | `Traefik.enable`, `Traefik.http…`: Traefik then skips the container |
| ``Host(`web.test`)``, `Host("web.test")`, with spaces around the parentheses | `Host('web.test')` |
| `Host`, `host`, `HOST` | `hOST` |
| ``Host(`a.test`, `b.test`)`` with `ruleSyntax=v2`, `HostHeader` included | the same without `ruleSyntax=v2` |

One invalid part makes Traefik reject the whole rule: an unknown matcher, a wrong
number of arguments, a value it cannot read such as a broken regular expression,
or a syntax error. So ``Host(`web.test`) && Foo(`x`)`` serves nothing. proximo
checks each rule as Traefik does and takes no host from a rejected one, which
leaves `web.test` to a `proximo.hosts` route. The container's other rules are
unaffected. `proximo status` flags the rejected rule, one row per host it names,
and the watcher logs the same line:

```
⚠ web.test is not served by traefik.http.routers.web.rule — Traefik rejects the rule: unknown matcher Foo
```

Only the rule is checked, not the rest of the router: its service, entrypoints,
priority and TLS settings.

Host names compare in any case, with or without a trailing dot. Not read although
Traefik serves them:

- a rule that names no host (`HostRegexp`, a bare `PathPrefix`), and the rule
  Traefik makes for a container that states none;
- the hosts of a TCP rule (`HostSNI`, in the same spellings), except the
  [reserved host](#proximohosts--opt-in-and-pick-the-hosts).

They get no certificate, no row and no Collision, unless
[`proximo.auth` blocks the rule](#proximoauth-blocks-the-containers-native-rules).

### proximo.auth blocks the container's native rules

Traefik serves a native rule by itself, and proximo cannot put `proximo.auth` in
front of it. So on a container that carries the label, whatever its value, every
native HTTP rule answers `403` on both entrypoints. That includes the default
rule Traefik gives a container with `traefik.enable=true` and no router rule, and
a rule proximo expects Traefik to reject.
Native TCP and UDP routers are untouched, and a `proximo.hosts` route on another
host of the same container is served as usual. `proximo status` flags the rule:

```
⚠ the traefik.* rule for web.test is blocked — proximo.auth does not apply to it; route it with proximo.hosts, or remove proximo.auth to serve it without authentication
```

- **The watcher applies the block**, at the reconcile that follows a container's
  start, not at the start itself. Until then, and for a container started while
  the watcher is down, Traefik serves the rule without authentication.
- **A block matches requests, not containers.** It takes a priority one above the
  rule's own, so a more specific rule on another container is still served, and
  another container's rule for the same requests is refused too. The dashboard's
  [reserved host](#proximohosts--opt-in-and-pick-the-hosts) is the exception: the
  dashboard outranks every block that could cover it, and answers there itself.

A rule Traefik [rejects](#which-native-rules-proximo-reads) is flagged as rejected
instead, and stays blocked.

To authenticate a native rule, drop `proximo.auth` and attach a Traefik
`basicAuth` middleware to the router with `traefik.*` labels.

## Multiple networks

When a container is attached to several Docker networks, select the one Traefik
should use to reach it:

```yaml
labels:
  - "proximo.hosts=app.test"
  - "traefik.docker.network=<network>"
```

A container that names no network, such as a plain `docker run`, is on Docker's
default `bridge`. It is routed there by its address, because Docker resolves no
container name on that network. When it has another network too, that one is used.

## Calling a route from another container

A Project's container resolves names and trusts certificates on its own: to call
a route from it with the certificate verified, pin the route's
[qualified host](#the-two-hosts-every-route-gets) and add proximo's CA, in a
development-only override:

```yaml
services:
  api:
    extra_hosts:
      - "storage.shop.test:host-gateway"
    volumes:
      - ${PROXIMO_CA:?set to the output of proximo config ca-path}:/usr/local/share/ca-certificates/proximo.crt:ro
```

- Append the CA to the container's system bundle (`update-ca-certificates`, or a
  file concatenating the system bundle and the CA). `SSL_CERT_FILE` replaces the
  bundle it points at, so aimed at the CA alone it turns every other HTTPS call
  into a certificate error.
- `host-gateway` reaches Traefik on Docker Desktop. On a native Linux Engine it
  is the bridge address, and Traefik answers only on the loopback
  ([ADR 0014](adr/0014-the-stack-listens-on-the-loopback.md)): the connection
  is refused, and proximo offers no route from a container there.

## Quick reference

```yaml
# Single host, auto-detected port
- "proximo.hosts=app.test"

# Multiple hosts
- "proximo.hosts=app.test, api.test"

# Explicit port (image exposes 0 or many)
- "proximo.hosts=app.test"
- "proximo.port=8080"

# Temporarily parked
- "proximo.hosts=app.test"
- "proximo.enable=false"

# Opt in to the HTTP->HTTPS redirect (off by default)
- "proximo.hosts=app.test"
- "proximo.redirect=true"

# Share one host across containers by path prefix
- "proximo.hosts=app.test"
- "proximo.path=/api"          # app.test/api/... -> this container
- "proximo.path.strip=true"    # strip /api before the backend (optional)

# Middlewares: basic auth, CORS, custom response headers (compose in order)
- "proximo.hosts=api.test"
- "proximo.auth=alice:s3cret"  # plaintext hashed on disk; or pass a $2y$ hash
- "proximo.cors=true"          # or a comma-separated allowed-origin list
- "proximo.header.X-Env=dev"   # repeatable

# TCP service by name (SNI) — e.g. a database; client uses TLS+SNI to <host>:443
- "proximo.hosts=db.test"
- "proximo.tcp.port=5432"      # default: proxy terminates TLS, plaintext to backend
- "proximo.tcp.tls=passthrough"  # optional: backend terminates TLS end-to-end

# See client-side errors, correlated with the response that caused them
labels:
  - "proximo.hosts=web.test"
  - "proximo.inspect=true"

# Share with colleagues on the team's mesh (needs this machine configured: see sharing.md)
labels:
  - "proximo.hosts=web.test"
  - "proximo.share=true"

# Advanced: native Traefik labels
- "traefik.enable=true"
- "traefik.http.routers.web.rule=Host(`web.test`)"
- "traefik.http.services.web.loadbalancer.server.port=80"
```
