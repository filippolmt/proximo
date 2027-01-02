# Get a container routed

Reached from [`SKILL.md`](../SKILL.md) when `proximo status` shows no route for
the container, or shows one flagged with a warning.

## Steps

1. **Find where the container is declared.** A Compose service is the normal
   case, and the Namespace that gives the container its qualified host comes from
   the Compose project name — so labels go on the service, not on a
   `docker run` line or a Dockerfile `LABEL`, whenever there is a Compose file to
   put them in.
2. **Ask which services to route.** When the project's services carry no
   `proximo.hosts`, list them and ask the developer which to route: all, some,
   one, or none. Say for each what it is: a web app or an admin UI usually wants
   a host; a database, a cache or a queue usually does not, and a worker is better
   served by `proximo.transcript=true`. Label nothing until the developer answers.
3. **Propose a host for each one chosen.** The TLD is already configured: it is
   the suffix of the `traefik.<tld>` row in `proximo status`. Derive the name from
   the project and what the service does: the application under its product name
   (`<app>.<tld>`), a companion tool under a name that says what it is, scoped to
   the app (`mail.<app>.<tld>`, `admin.<app>.<tld>`), so two projects' tools do
   not contest the same bare host. Present the names; the developer confirms or
   changes them before they go into `proximo.hosts`.
4. **Settle the port.** Omit `proximo.port` when the image `EXPOSE`s exactly one
   port. When it exposes none or several, proximo skips the container and
   `proximo status` flags it `⚠ set proximo.port`; add the label explicitly.
5. **Apply and confirm.** `docker compose up -d`, then `proximo status` — the
   route appears with both its hosts.
6. **Verify against the qualified host.** It always belongs to this container,
   while the bare host is the one a Collision can contest.

   ```sh
   curl -sS -o /dev/null -w '%{http_code}\n' https://<name>.<project>.test
   ```

Done when the qualified host returns the container's own response over HTTPS
with no certificate warning. A 502 or 503 at this point is a routing question,
not a labelling one: [`routing.md`](routing.md). A 500 is the container's own,
and it is already diagnosable — no label needed: [`transcript.md`](transcript.md).

## What a flagged row means

| `proximo status` shows | Do |
| --- | --- |
| `⚠ set proximo.port` | Add the label: the image exposes no port, or several |
| `⚠ not served — proximo.auth has no usable credential (…)` | The route asked for authentication and has none, so it is withheld. Fix the entry named by position: a plaintext password is at most 72 bytes, and a blank label is often an unset Compose variable. Removing the label serves the route open: that is the developer's decision |
| `⚠ the traefik.* rule for … is blocked` (the host answers 403) | A native rule on a container that carries `proximo.auth`, which cannot guard it: move the host to `proximo.hosts`. |
| `⚠ … — Traefik rejects the rule: …` | A native rule with an invalid part, which serves none of its hosts: fix what the reason names |
| `(one-off container)` | A `docker compose run`, never routed by design: `docker compose up` serves the route |
| A Collision, `traefik.<tld>` included | [`routing.md`](routing.md), *A Collision* |

## Choosing among the optional labels

- The container declares a Docker healthcheck and the developer wants it routed
  before it is healthy → `proximo.health=false`.
- Several containers must share one host on different prefixes →
  `proximo.path=/api`, plus `proximo.path.strip=true` when the backend expects
  the prefix already removed.
- A plain `http://` visit should land on HTTPS → `proximo.redirect=true`. It is
  opt-in and answers 302.
- The page must ask for a login → `proximo.auth=user:password`. With no usable
  credential the route is withheld, never served open, and `proximo status` says
  why.
- The service is not HTTP — a database, gRPC, MQTT → `proximo.tcp.port`. SNI
  routes by host alone, so give each TCP service its own host.
- The developer wants to see what the browser reports on this page →
  `proximo.inspect=true`, then [`inspection.md`](inspection.md).

## The label contract

<!-- generated:start source=docs/routing.md#the-proximo-labels -->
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
| `proximo.inspect` | no | `false` | Serve the container's HTTP routes through the Inspection hop, which injects a reporting agent into HTML responses and records what the browser reports. Truthy: `true`/`1`/`yes`. HTTP-only; ignored on TCP routes and on replica sets. See [Inspection](https://filippolmt.github.io/proximo/observability.html#inspection--what-the-browser-saw). |
| `proximo.share` | no | `false` | Also serve the container's HTTP routes on their [peer names](https://filippolmt.github.io/proximo/routing.html#proximoshare--share-a-route-with-colleagues), for colleagues on the team's mesh. Truthy: `true`/`1`/`yes`. Declares intent, not reachability. HTTP-only; ignored with a warning on TCP routes. |
| `proximo.tcp.port` | no | — | Route the container's hosts over **TCP-over-TLS by SNI** on the given backend port (for DBs, gRPC, MQTT, HTTPS backends). Invalid values are skipped with a warning. |
| `proximo.tcp.ports` | no | — | Comma-separated form of `proximo.tcp.port`. Note: SNI routes by host only, so several ports on one host cannot be told apart — give each TCP service its own host. |
| `proximo.tcp.tls` | no | `terminate` | TLS mode for TCP routes: `terminate` (proxy terminates with the per-host proximo cert, forwards plaintext) or `passthrough` (proxy routes the raw TLS stream by SNI; the backend terminates). |
| `proximo.transcript` | no | `false` | **Routes nothing.** Makes a container with no host known to proximo, so what the runtime declares about it — an exit, a restart, an OOM kill — is recorded and its output can be quoted. For workers, queue consumers and jobs. Truthy: `true`/`1`/`yes`. See [Incidents](https://filippolmt.github.io/proximo/observability.html#incidents--what-the-runtime-declared). |
<!-- generated:end -->

Full contract, with examples:
<https://filippolmt.github.io/proximo/routing.html#the-proximo-labels>.

## Every route answers on two hosts

| | Example | Contested? |
| --- | --- | --- |
| **Bare host** — what the developer declared | `api.test` | yes: one container serves it |
| **Qualified host** — with the Namespace inserted | `api.shop.test` | never |

The Namespace is the Compose project name, with `_` rewritten to `-`, derived
from the *declared host* rather than the container name — so every replica of a
scaled service shares it. A container outside a Compose project has no namespace,
and therefore no qualified host.

Both hosts go into one router rule and one certificate. Prefer the qualified host
in anything you write down or hand back: it survives a Collision, and the bare
one may not.
<https://filippolmt.github.io/proximo/routing.html#the-two-hosts-every-route-gets>
