# Development — building, testing, releasing

[← back to docs index](README.md)

Contributor guide: how to build and test from source, run the stack from a
local checkout, and how versioning and releases work.

## Build and test

No local Go toolchain is required — every Make target runs Go inside the
`golang` image (with a persistent module/build cache volume reused across
runs), so **Docker is the only prerequisite**:

```sh
make build      # build bin/proximo-<os>-<arch> for the host (Go runs in Docker)
make build-all  # cross-compile all targets (darwin,linux × amd64,arm64)
make check      # everything CI checks, plus the links: run it before a commit
make test       # run the test suite (always Linux, in the golang image + docker CLI)
make test PKG=./internal/docker RUN=TestImageRef   # one package, one test (-v)
make vet        # go vet
make fmt        # gofmt every file in place
make fmt-check  # fail on files gofmt would change
make tidy       # go mod tidy
make doc SYM=github.com/moby/moby/client.Client.NetworkList  # go doc, dependencies included
make check-links # validate Markdown links + anchors (lychee, offline — same check as CI)
```

Run `make tidy` whenever a change touches imports, and commit the resulting
`go.mod`/`go.sum`. CI (`.github/workflows/ci.yml`) runs the same checks on every
PR and on `main` — build, `go vet`, `gofmt -l`, `go mod tidy -diff` and the test
suite — and fails on an untidy module graph the same way it fails on unformatted
code. `make check` runs those same steps locally.

The tests run in `proximo-go-test`, the `golang` image plus the docker CLI and
Compose ([`hack/test-image`](../hack/test-image/Dockerfile)), built on first use
and cached by Docker. It exists so `TestComposeAcceptsTheMaterializedFile` —
`docker compose config` on the materialized stack, every profile enabled — runs
locally as it does in CI, rather than skipping. It needs no daemon.

The binary is named per OS/arch (`bin/proximo-darwin-arm64`,
`bin/proximo-linux-amd64`, …) so a macOS and a Linux build never overwrite each
other in a shared working tree. Override the host target with
`make build GOOS=linux GOARCH=amd64`.

If a local Go toolchain satisfying the `go` directive in `go.mod` is present you
can run `go build/test/vet ./...` directly; the Docker path is just the
no-toolchain-required default.

## Lifecycle targets

These build first (so the binary always matches the host) and run the host
binary, which talks to the host Docker socket. They pass `PROXIMO_SRC=$(pwd)`
automatically so the in-stack images build from
[local source](#local-source-builds):

```sh
make install    # host setup (CA, resolver, trust) + start stack — asks for sudo
make up         # start the stack (no host changes, but for gateway names)
make status     # list routed containers
make doctor     # every check on this host, with a remedy per failure
make errors     # Exchanges from inspected routes (ARGS="--host web.test")
make down       # stop the stack
make uninstall  # reverse host changes + tear down
make e2e        # install + start the whoami demo + check https://whoami.test + open it
make e2e-inspect    # prove Inspection end to end against the running stack
make e2e-transcript # prove the Transcript end to end (real access log, real log stream)
make e2e-incident   # prove Incidents end to end (real Docker event stream, routeless worker)
make e2e-peer       # prove the mesh reaches shared routes and nothing else (no stack needed)
make e2e-down   # stop demo + uninstall
```

`make e2e` requests `https://whoami.test` with a plain `curl`, so the name goes
through the host resolver and the certificate through the system trust store that
`install` set up. It retries for up to 30 seconds and fails without a 200 over a
valid certificate; failing to open a browser is ignored.

The `e2e` job in `.github/workflows/ci.yml` runs `make e2e` on `ubuntu-latest`,
on every PR that touches more than Markdown and `docs/`, and on `main` under the
same filter. It is the only job that runs `proximo install`. When it fails, it
prints `proximo doctor` and the logs of the stack's containers.

`make e2e-peer` ([`hack/e2e-peer/run.sh`](../hack/e2e-peer/run.sh)) needs
no stack and touches none on this host. The sharing machine is
a Docker daemon in a privileged container, enrolled by the
[lab ceremony](../hack/netbird-lab/ceremony.sh), and the colleague is a second
container on the same network. It checks what the peer relay serves and what it
refuses, then again after `proximo config subnet`, and removes what it created.
It pulls every image afresh, so it needs the network.

## Local source builds

The stack's `dns`, `watcher` and `inspector` services normally run the
**published image** `ghcr.io/filippolmt/proximo:<version>` (one image, every
in-stack binary, selected per service with an `entrypoint`; the peer services run it too). Setting `PROXIMO_SRC` to
the checkout path (the Make lifecycle targets do this) generates a
`docker-compose.override.yml` that builds that image **from local source** —
the same root `Dockerfile` the release pipeline uses, so the two paths cannot
drift — tags it `proximo:src` and points all three services at it (the peer services
reach it through `PROXIMO_IMAGE`). No push, no
pull. Run the binary without `PROXIMO_SRC` to use the published image instead.

To run a *published* image other than the pinned one — a `sha-…` build, a
digest, an image you built by hand — use
[`up --image` / `update --image`](updating.md#running-a-different-image) rather
than `PROXIMO_SRC`.

## Version and image ref

Build metadata is injected via ldflags into `internal/version` (`Version`,
`Commit`, `Date`) — for the CLI *and*, through the root `Dockerfile`, for the
in-stack binaries. GoReleaser's `.Version` strips the leading `v`,
so `version.Version` is a **bare semver** (`0.1.0`) while the published image
tag keeps it — so `internal/docker/stack.go:imageRef()` re-adds it
(`0.1.0`→`:v0.1.0`; `dev`/empty→`:main`). Keep `version.Version` usable as a
display string and normalize at the image-ref consumer, not at the goreleaser
source.

A CLI built by `go install github.com/filippolmt/proximo@vX.Y.Z` carries no
linker flag. When `Version` is still `dev`, `internal/version` takes the module
version from `debug.ReadBuildInfo()` — only if it is a release tag (`vX.Y.Z` or
`vX.Y.Z-rc.N`) — and strips its `v`, so that binary and a release archive of the
same release report the same string. A build from a checkout is stamped with a
pseudo-version (`v0.17.1-0.2026…-<sha>+dirty`, Go 1.24+), which no published
image carries, so it stays `dev`. A linker flag always wins.

The in-stack binaries are `go build`-ed from the checkout, not `go install`-ed
from the module, so `debug.ReadBuildInfo().Main.Version` is empty in them:
their build-identity log line reads `internal/version` instead.

## Embedded stack assets

The compose project lives in `internal/docker/assets/` and is compiled into
the binary (`//go:embed`), then materialized to `~/.proximo/stack/` with the
`__TLD__`, `__DNSPORT__`, `__DATADIR__`, `__OBS_HUBPORT__` and `__INSPECTPORT__`
sentinels substituted. The image ref, the TLD and the CLI version are **not**
sentinels: they go through the generated `.env` (`PROXIMO_IMAGE`, `PROXIMO_TLD`,
`PROXIMO_VERSION`), which is what makes an `--image` override survive a
boot-time container restart. The `.env` also holds `PROXIMO_TRAEFIK_CONFIG`, the
digest of the materialized `traefik.yml`, which the `traefik` service carries as
a label. Three consequences:

- **Editing an asset has no effect until the binary is rebuilt AND the stack
  re-materialized** (re-`install`/`up`/`update`).
- **A new file on disk does not reach a running container by itself.** Compose
  recreates a service when its definition changes, not when a bind-mounted file
  does. The digest label turns a changed `traefik.yml` into a changed definition,
  even between two `dev` builds; an unchanged one recreates nothing. Another
  bind-mounted file that its service reads only at startup would need its own.
- Installed users only get an asset fix on the **next release** — the binary
  carries its own asset copy.

## The published skill (`skills/`)

The word "skill" means two things in this tree, and they are not the same
directory:

| Directory | What it is |
| --- | --- |
| `skills/proximo/` | What proximo **publishes** — the single source of the [agent Skill](skill.md), compiled into the binary and written out by `proximo skill install`. A public, stable path: a marketplace entry pins a `git-subdir` on it. |
| `.claude/skills/` | What proximo **consumes** while it is being developed — skills this repository vendors for its own contributors. Nothing ships from here. |

`skills/embed.go` exists only so the source has a Go package to be embedded
from: `//go:embed` cannot reach out of its own directory, and the source must
stay at `skills/proximo/`.

The Skill's `references/` quote contracts out of `docs/` verbatim, inside
`<!-- generated:start source=docs/<file>.md#<anchor> -->` markers. Regenerate
them after editing the source section:

```sh
make skill-refs
```

`go test ./...` fails when they drift, and the **Docs** workflow runs the same
check — CI ignores `docs/**`, and a docs edit is exactly what makes the Skill
drift. The generator takes the first table or ordered list in the named section
and rewrites every relative link to the published site: an installed copy has
no `docs/` beside it, so a repository-relative link out of the Skill would
resolve to nothing.

The Skill's version is the CLI's version. There is no independent release
cadence to reason about — and no way to ship a Skill fix without shipping a
binary.

## The docs section map

[docs/README.md](README.md) is the canonical section-level map: every `##`
section of every guide is linked from it. That is a **test**, not a convention —
`internal/skill/docsindex_test.go` fails the build when a guide grows a `##`
section the map does not link, and when the map links a heading that no longer
exists. It lives in the skill package because that package already reads `docs/`
and already knows how a heading becomes a GitHub anchor.

A map nobody enforces drifts, and a drifted map is worse than none: a reader who
finds four of five sections listed concludes the fifth does not exist. `make
check-links` is the other half — it validates every link and anchor offline, the
way CI does.

## The injected agent

The [Inspection](observability.md#inspection--what-the-browser-saw) hop injects
`internal/inspect/assets/agent.js`, which is proximo's own — no bundle to build,
no version to pin, no artifact to regenerate. Edit it like any other source file;
`make build` embeds it.

It is one half of a contract whose other half is `internal/inspect/report.go`:
the agent posts JSON proximo defines, and the Go decodes it. Nothing compiles the
two together, so `TestAgent` checks that every field the decoder reads is one the
agent actually sets. Add a field to one side and that test tells you about the
other.

**Chrome is the supported browser.** The agent leans on what
`window.onerror` hands over — the message, the file, the line, the column and the
`Error` object, whose `stack` the browser has already formatted — plus
`unhandledrejection` and `securitypolicyviolation`. All of it is verified on
Chrome; other engines are likely to work and are not tested. The raw stack is
always kept on the report, so a stack proximo cannot parse into frames is printed
as the browser wrote it rather than dropped.

## Releases

Push a `vX.Y.Z` tag → `.github/workflows/release.yml` runs GoReleaser
(Homebrew cask `filippolmt/tap/proximo`, release archives), and
`.github/workflows/image.yml` publishes the stack image. CI on PRs and `main`:
`.github/workflows/ci.yml` ([the checks listed above](#build-and-test)) and
`.github/workflows/docs.yml` (Markdown link + anchor check).

A breaking change carries `!` in the PR title (`fix(stack)!: …`): PRs are
squash-merged, so the title is the commit subject GoReleaser lists in the
changelog.

A tag with a pre-release suffix — `v0.16.0-rc.1` — is a **release candidate**:
GoReleaser publishes it as a GitHub pre-release and skips the Homebrew tap, so
no `brew upgrade` ever installs it, and its stack image never moves `latest`.
Install one by hand from the release's archive; the binary pins the
`v0.16.0-rc.1` image like any other version.

`ci.yml` also carries a `cask` job that renders the Homebrew cask with
`goreleaser release --snapshot --skip=publish,validate` and greps the result.
It exists because `goreleaser check` validates the schema only: it reports a
`.goreleaser.yaml` whose `staged_path` template is unescaped as valid, and without
the job the first render of the cask would be the release tag itself. Change
the `custom_block` and read that job's assertions.

### The stack image

`image.yml` builds the root `Dockerfile` for `linux/amd64` and `linux/arm64`
(cross-compiled from the build platform — Go needs no emulation) and publishes
**two tag families from two triggers**:

| Trigger | Tags |
| --- | --- |
| push to `main` | `main` (mobile), `sha-<short>` (immutable) |
| push of `vX.Y.Z` | `vX.Y.Z`, `latest` |
| push of a pre-release `vX.Y.Z-rc.N` | `vX.Y.Z-rc.N` only |

Mobile `vX.Y` / `vX` tags are deliberately **not** published: proximo pins the
exact version programmatically, and a mobile major tag would reintroduce the
skew the pinning exists to prevent. For the same reason **old version tags must
never be deleted** from GHCR, and the package must stay **public** — an
authenticated pull would put a `docker login` between a user and their first
`proximo up`.

The workflow's `paths:` filter cannot be narrow: the image is built from the
whole Go module, so it triggers on `**.go`, `go.mod`, `go.sum`, the `Dockerfile`
and the workflow itself.

A `smoke` job then brings the stack up from the **just-published digest**,
without `PROXIMO_SRC` and without logging in to GHCR. It is the only place the
pull path is exercised (every Make lifecycle target sets `PROXIMO_SRC`) and the
only place the watcher meets a real Docker socket — so a package that quietly
went private fails there, not on a user's first install.
