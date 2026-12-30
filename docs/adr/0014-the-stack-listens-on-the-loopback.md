---
status: accepted
---

# The stack listens on the loopback

Traefik published `:80` and `:443` on every interface, while every other stack
service was published on `127.0.0.1`
([#122](https://github.com/filippolmt/proximo/issues/122)). A route has no
authentication unless it opts into `proximo.auth`, and a local-dev app usually
has none. The point of proximo is that a container stops publishing ports of
its own, so the developer stops thinking about exposure — and the proxy made it
broader than the `ports:` it replaced: every routed container answered, by
`Host`, to anyone on the same network. Nothing a container declares could
narrow it.

**Decision.** Traefik is published on `127.0.0.1:80` and `127.0.0.1:443` only.
A shared route reaches it through the **peer relay**: a Compose service of its
own, beside the peer DNS service, published only on `<address>:443`, that copies
TCP to Traefik over the Stack network.

1. **Loopback is the default, not an option.** `.test` resolves only to
   `127.0.0.1` (`A` records, no `AAAA`), so nothing local needs another address.
   There is no `bind` setting: its one proposed use — opening a page on a phone
   on the same Wi-Fi — does not work anyway, because the phone neither resolves
   `.test` nor trusts the local CA.
2. **The relay copies bytes, nothing else.** TLS terminates at Traefik, so the
   SNI a colleague's browser sends arrives intact and the peer router of
   [ADR 0012](0012-a-peer-host-is-answered-without-rewriting-host.md) matches it
   as before. No PROXY protocol: nothing in proximo reads the client address,
   and Docker Desktop already rewrites it.
3. **It lives and fails with the peer DNS service.** Same profile, same
   if-and-only-if (machine, Peer suffix and address configured), started after
   the core converge, restarted by the watcher on its 30-second tick — for the
   reason [ADR 0013](0013-proximo-answers-the-peer-subtree.md) gives: a publish
   on an address no interface holds leaves the container `created`. (Since
   [ADR 0015](0015-a-shared-route-answers-on-a-gateway-name.md) a machine with a
   Gateway suffix and no Peer suffix runs the relay alone.)
4. **Only `:443`.** The mesh admits TCP 443 and 5354 between peers, nothing else
   ([sharing.md — Constraints](../sharing.md#constraints)).
5. **The relay reaches the peer routers and nothing else.** It copies to a
   **peer entrypoint** of its own, `:8443` inside the Traefik container and never
   published on the host. As first shipped it copied to `websecure`, which serves
   every local route: a peer that sent `Host: <name>.test` got unshared routes and
   the dashboard ([#246](https://github.com/filippolmt/proximo/issues/246)).
   `web` and `websecure` are `asDefault`, so a native `traefik.*` router, HTTP or
   TCP, that names no entrypoint stays on those two. One that names its own cannot
   name this one: it is called `peer,proximo`, and Traefik splits an `entryPoints`
   label on its commas.

## Considered options

**Keep every interface, add an opt-out.** It breaks no existing setup, which is
its whole argument. Rejected: the developer who needs the opt-out is exactly the
one who does not know they are exposed.

**A `bind` setting, defaulting to the loopback.** Rejected for now: no use case
it would serve works, and the one non-loopback consumer that does — sharing —
already has its own address.

**Add `<address>:443` to Traefik's own publishes.** Rejected: whenever the mesh
is down at start, Traefik would stay `created` and `.test` would go down with it.

**A peer entrypoint with an ordinary name, and a deny router for each native rule
that names it.** Rejected: the watcher would write the refusal after Traefik starts
serving the rule, an HTTP deny router does not cover a TCP rule, and a rule at
Traefik's maximum priority ties with its own refusal.

**A relay that filters by SNI.** Rejected: `Host` is inside the TLS stream, so a
peer could still send a shared name's SNI and an unshared `Host`.

**Keep every interface on a machine that shares.** Rejected: a sharing machine
would put every route — shared or not — on the LAN, the exposure ADR 0013
refused for the DNS listener.

## Consequences

- **Breaking for anyone who reached routes from another host** without the mesh
  (a VM, another machine with an `/etc/hosts` entry). The converge that moves a
  stack off the wildcard says so in one line.
- **`proximo status` says where routed traffic is accepted**, as Docker reports
  it, and warns when that is an unspecified address.
- **A shared request's client address is the relay's** in Traefik's access log.
- **`doctor` gains `peer-relay`**, a TLS handshake on `<address>:443`. It inherits
  the limit of `peer-dns`: on a machine that cannot reach its own mesh address it is
  skipped, on the same proof
  ([ADR 0013](0013-proximo-answers-the-peer-subtree.md#consequences)).
- **A peer name is served through the relay only.** On `127.0.0.1:443` Traefik
  answers 404 for it.
- **The router a shared route got on `web`** for `proximo.redirect` was reached by
  nothing over the mesh, and was removed
  ([#174](https://github.com/filippolmt/proximo/issues/174)).
