# Share a route with a colleague

Reached from [`SKILL.md`](../SKILL.md) when a route carries `proximo.share`, or a
colleague reports a shared link that times out, lands on a `.test` address, loses
its login, or fails at the certificate.

Setting it up: [sharing](https://filippolmt.github.io/proximo/sharing.html).

## Read `proximo status`

- **`PEER`** says whether the route is served on its peer names, and warns when
  it is served on names that do not resolve (`address` missing).
- **`GATEWAY`** appears when the team shares through a gateway: its cell is the
  name to send. On this machine that name resolves to `127.0.0.1`, so opening it
  here proves nothing about the colleague. `proximo up` asks for a password when
  such a name is new; without a terminal it warns: hand the command to the
  developer.

## Read `proximo doctor`

It checks this machine's side only (`peer-intermediate`, `peer-routes`,
`peer-dns`, `peer-relay`, `mesh`, `gateway-names`); nothing here can see the
colleague's.

- **`peer-routes` failed** — a shared route is not served. The Remedy is the
  `proximo config` command for the first missing value.
- **`peer-routes` Skipped, no Remedy** — the machine label or the Peer suffix is
  missing, and the `PEER` cell names which. The values are the developer's to
  choose: `proximo config machine <label>`, `proximo config peer-suffix <suffix>`.
- **`peer-dns` or `peer-relay` Skipped because this machine cannot reach its own
  mesh address** — neither a pass nor a fault. The Detail carries the command
  that settles it, to be run from another machine on the mesh: hand it to the
  developer.

## Match the symptom

| The colleague sees | Read |
| --- | --- |
| A name that does not resolve, or a timeout | [troubleshooting](https://filippolmt.github.io/proximo/troubleshooting.html#a-shared-link-does-not-resolve-or-times-out) |
| A redirect to a `.test` address | [troubleshooting](https://filippolmt.github.io/proximo/troubleshooting.html#a-shared-link-lands-on-a-test-address-that-does-not-resolve) |
| A login that does not stick | [troubleshooting](https://filippolmt.github.io/proximo/troubleshooting.html#login-on-a-shared-link-does-not-stick) |
| A certificate error | [troubleshooting](https://filippolmt.github.io/proximo/troubleshooting.html#a-colleague-sees-a-certificate-error-on-a-shared-link) |
| A 404 | [troubleshooting](https://filippolmt.github.io/proximo/troubleshooting.html#a-shared-link-answers-404) |
