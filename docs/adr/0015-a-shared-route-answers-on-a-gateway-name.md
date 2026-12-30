---
status: accepted
---

# A shared route answers on a gateway name

Peer names cost a team a certificate authority: a root key in two offline copies,
one signature per sharing machine, and an anchor in the trust store of everyone
who only wants to open a page
([ADR 0010](0010-peer-certificates-come-from-a-name-constrained-team-root.md)).
Many teams already run what makes that unnecessary: an HTTPS reverse proxy that
listens on the mesh, holds a publicly trusted wildcard certificate and knows who
may reach what. This is the **gateway**.

**Decision.** With a machine label and a **Gateway suffix** configured, a shared
route also answers on `<name>--<machine>.<gateway-suffix>`. The gateway terminates
the colleague's TLS and forwards to `<address>:443`, where the peer relay already
listens. It needs no team root, no intermediate and no Peer suffix.

1. **One label.** A public wildcard covers one label, so the dots of the host
   become dashes and the machine label is joined with two:
   `api.v2.test` is `api-v2--studio-01.<gateway-suffix>`. Two, so that `api-studio` on
   `01` and `api` on `studio-01` differ: no machine sees the other's names, and a
   machine label with two dashes in a row is refused. A name that would start with
   `xn--`, the mark of an encoded international label, is not served.
2. **From the Bare host only.** With the dots gone, a Namespace is no longer a
   subtree of its own, so a qualified form would promise a stability it lacks. A
   container that loses its Bare host has no gateway name. Two hosts that derive
   the same name are settled as proximo settles any contested host: one keeps it,
   whatever their paths, and the other is reported.
3. **`Host` is not rewritten**, on proximo's side or the gateway's
   ([ADR 0012](0012-a-peer-host-is-answered-without-rewriting-host.md)): the
   gateway passes the name that was requested, and Traefik routes on it.
4. **The gateway does not verify proximo's certificate**, which the machine's
   local CA signs. The mesh authenticates and encrypts that leg already.
5. **On the sharing machine the name means the loopback.** A gateway can refuse to
   carry a machine's request back to itself, and the machine that shares is the
   one where the page is developed. A local router of its own and the local CA's
   leaf carry the gateway name, proximo's DNS server answers it, and `proximo up` writes a
   host resolver entry **for each exact name**. The resolver prefers the domain
   that matches most labels, so the entry wins over the mesh's for the whole
   suffix, and a colleague's name under that suffix is untouched.
6. **proximo stays unaware of which gateway it is.** It is told a suffix, calls no
   API, and creates nothing on the gateway.

It amends two earlier decisions. The router on the peer entrypoint no longer needs a
Peer suffix, a team root and an intermediate when it carries gateway names alone
([ADR 0012](0012-a-peer-host-is-answered-without-rewriting-host.md)): the chain a
colleague's browser checks is the gateway's. And the peer relay no longer lives and
fails with the peer DNS service
([ADR 0014](0014-the-stack-listens-on-the-loopback.md)): without a Peer suffix it
runs alone.

## Considered options

**A certificate from a public CA on every machine.** Rejected in ADR 0010, and
still: a DNS credential on every laptop.

**The resolver entry for the whole suffix.** One password instead of one per name.
Rejected: it ties with the mesh's own entry for that suffix, and would put every
colleague's page behind this machine's DNS server.

**`<name>.<machine>.<gateway-suffix>`**, which one resolver entry per machine would
cover. Rejected: it needs a wildcard certificate per machine, and each is
published in the Certificate Transparency logs with the machine's label in it.

**`/etc/hosts`.** Rejected: one file shared with everything else on the host.

**Replacing peer names.** Rejected: a team without a gateway has nothing else, and
a page shared by peer name depends on no central service.

## Consequences

- **`proximo up` can ask for a password**, when a gateway is configured and a
  shared route has a name this machine does not resolve yet. A failure there is a
  warning: `.test` is served all the same.
- **Every command that converges the stack can too**, `update` included.
- **The gateway needs an entry for each page.** proximo creates none.
- **The gateway reads the traffic, and is a single point of failure** for every
  page shared through it.
- **A page opened on the sharing machine does not cross the gateway**, so it does
  not prove that a colleague can open it.
- **Cookies.** An app can set a cookie for the parent of its gateway name. Under a
  domain that also serves other sites, those sites receive it
  ([ADR 0011](0011-a-shared-route-answers-on-two-derived-peer-names.md)). A
  domain of its own avoids it.
