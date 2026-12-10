# Running tests safely on a shared box

For contributors who need to run tests or play-tests without disturbing other
sessions on a shared machine. This page explains the container boundary and
the commands that use it.

Read the [contributor overview](index.md) and the repository operating contract
first. Then choose the focused harness below; CI owns routine full-suite runs.
To show that a new `daemon/`, `app/` or `integration/` test fails without its
fix, use a [fail-first probe run](probe-runs.md) in CI rather than a container.

`af`'s test suite and play-tests drive **real tmux servers and real `af`
daemons**. The tests themselves are hermetic (every tmux-touching package
runs on a private tmux server via `internal/testguard`, so plain
`go test ./...` is safe on a normal machine and in CI) — but on a shared
dev box where a real `af` daemon and other people's tmux sessions are
running, one escaped process or one environment mistake is an outage.
This repo ships a container harness that makes that whole class
structurally impossible: the suite and play-tests run inside docker (or
podman) with **no access to the host tmux server, the real
`~/.agent-factory`, or the repo checkout** (mounted read-only).

Requirements: docker or podman on `PATH`. Everything else lives in the
image (`scripts/container/Dockerfile.test`: golang 1.25 + tmux + git).

## `make test-container` — the full suite

```bash
make test-container
# narrow or extend the run:
make test-container GOTESTARGS="-race ./daemon/..."
```

Runs `go test -count=1 -timeout=30m ./...` inside the container — an explicit
budget rather than Go's 10m-per-package default, which the `daemon` package has
crossed on a slow CI runner; a `-timeout` in `GOTESTARGS` overrides it. This is the **one
sanctioned way to run the bare full suite on a shared box** — on the host,
skip the `daemon` and `app` packages (`go test $(go list ./... | grep -vE '/(daemon|app)')`),
which spawn real `af` daemons and drive real tmux next to live sessions, or
use this target.

What the harness does:

- mounts the repo **read-only** at `/src` and copies it to a writable tree
  inside the container before running, so no test can modify the checkout;
- caches modules and build artifacts in named volumes
  (`af-testbox-gomod`, `af-testbox-gobuild`) so the second run is fast;
- if the host has a warm Go module cache, exposes it as a read-only
  `file://` module proxy, so runs need no network (`go.sum` still verifies
  every module);
- caps pids and memory (`AF_TESTBOX_PIDS`, `AF_TESTBOX_MEMORY`) so a
  runaway process generator suffocates inside the container instead of
  taking the box down;
- cleans up after itself on the way out, pass or fail, so repeated runs don't
  grow `/var/lib/docker` — see [disk footprint](#disk-footprint).

If a container refuses to start at all, the box's bridge may be gone — see
[running offline](#running-offline-with-af_testbox_network).

## Running offline with `AF_TESTBOX_NETWORK`

`docker0` is a device the docker daemon creates, and a daemon restart can come
back without it. Every default-network container then dies before running
anything:

```
failed to set up container networking: … adding interface veth… to bridge
docker0 failed: Device does not exist
```

That takes out this whole harness, and with it the only sanctioned way to run
the `daemon` and `app` suites — they never run on the host. Confirm with
`ip link show docker0`, then run off the network entirely:

```bash
AF_TESTBOX_NETWORK=none make test-container
AF_TESTBOX_NETWORK=none make test-container GOTESTARGS="./daemon -run TestFoo -v"
```

The value is passed verbatim to `--network` on every container the harness
runs, so `host` or a named network work the same way. Unset — the default —
passes no `--network` at all and leaves the engine's own default in place;
notably it does **not** default to `bridge`, which is docker's default network
name but not podman's, and this harness supports either engine.

What can actually run offline:

| target | offline | why |
| --- | --- | --- |
| `test-container`, including focused `GOTESTARGS` runs | yes, verified | the warm host module cache is mounted as a `file://` GOPROXY, and the suite binds only to loopback inside the container |
| `playtest-container` | yes, verified | same GOPROXY; the sandbox builds `af` from source and reaches `playtest-ready` with no network. `AF_PLAYTEST_AGENT=codex` does not — it downloads a release — but the default standin agent needs nothing |
| `web-selftest-container` | **no** | its entry script runs `npm ci`, and its run flags do not mount the host `file://` GOPROXY either (that mount lives in `RUN_FLAGS`, which this target does not use) |
| `lifecycle-container` | **no** | it downloads published releases |
| image builds (`testbox-image`, and the first run of any target) | **no** | apt and Go module fetches — `--network` is deliberately never applied to `build` |

So on a bridge-less box you need an image that already exists. Compare
`docker inspect -f '{{.Created}}' agent-factory-testbox` against
`git log -1 --format=%ci -- scripts/container/Dockerfile.test` to see whether
yours is current.

Repairing the bridge is the real fix, but it means restarting the docker
daemon — on a shared box that is an outage for everyone else's containers, so
this option exists to keep working without calling one.

## Disk footprint

This harness once filled a 2TB dev box (#2133). `/` hit 100%, and the first
thing to break was not the tests — it was the running `af` daemon, which
shares the filesystem and could no longer persist session state. So every
target here is now **self-limiting on disk**, and none of the cleanup can
reach anything the harness did not create.

Every image, container, and cache volume the harness makes carries the label
`af.harness=testbox` — the same idea as the `af.session` label the docker
backend puts on session containers. Cleanup filters on it, so a prune here can
only ever match the harness's own artifacts.

**On every run**, on the way out — including when the suite *fails*, which is
exactly the run you re-run and therefore the one that used to compound fastest:

- containers are `--rm`, so no writable layer and no anonymous volume survives;
- images this harness built that no longer carry a tag are pruned. Every target
  builds a *stable* tag, so editing a Dockerfile — or just running from a
  sibling worktree whose Dockerfile differs — moves the tag off the previous
  image (~1.2GB for the testbox image, ~4GB for web-selftest). Whether that
  image then lingers depends on the engine: the classic `overlay2` image store
  leaves it as a dangling `<none>` forever, while the containerd snapshotter
  (docker 29's default) collects it itself. The reap costs nothing on the
  engines that don't need it;
- the shared BuildKit cache is held under a ceiling (default 10GB,
  `AF_TESTBOX_CACHE_MAX`). This is the one cleanup that cannot be
  label-scoped — BuildKit cache records carry no labels — so it is deliberately
  a *ceiling* and not a wipe: docker evicts least-recently-used records until
  the total fits, which leaves another builder's warm cache alone as long as it
  is warmer than ours, and anything evicted is rebuildable. Set
  `AF_TESTBOX_CACHE_MAX=off` to skip it entirely.

The net effect: images, containers and build cache cost about as much for N
runs as for one. The Go cache volumes are the honest exception — they keep
growing with how much you build, bounded only by Go's own 5-day cache trim,
which is why `make testbox-clean` exists.

**When you want the space back**, including the Go caches:

```bash
make testbox-clean
```

That removes the harness's stopped containers and images, empties the four
named cache volumes (`af-testbox-{gomod,gobuild}`,
`af-web-selftest-{gomod,gobuild}`), caps the build cache, and prints
`docker system df`. The Go build cache volume is the largest thing here — tens
of GB on a busy box — and no automatic step touches it, because emptying it
costs the next run a full cold rebuild. Go trims its own cache at 5 days, so it
is bounded, just generously.

`make testbox-clean` reports **running** containers rather than removing them
and prints the exact `docker rm -f` for each. On a box with several worktrees a
running labelled container is most likely a sibling's in-flight suite or a
parked play-test sandbox, and a cleanup target is not allowed to be the thing
that kills it.

Nothing here ever runs `docker system prune` or an unfiltered
`docker volume prune`. Both would have fixed the disk and deleted co-tenants'
images to do it. `make testbox-selftest` asserts exactly that, against a fake
docker, in about a second — it gates every PR.

Tagged-image cleanup is also serialized against the only unsafe window in a
sibling run: from rebuilding a stable harness tag until Docker/Podman reports
the first container using it as running. The lock is shared across worktrees and
released at that positive engine observation, so suites still run concurrently;
afterward the container reference itself prevents image deletion. This keeps
`image prune -a` and the legacy exact-tag cleanup fallback from deleting a local-
only image between build and `run`, and also keeps two sibling Dockerfile builds
from retagging the name out from under a not-yet-created container.

**Before a run**, if free space on the docker root filesystem is under 20GB
(`AF_TESTBOX_MIN_FREE_GB`, `0` silences it), the harness says so and points at
`make testbox-clean`. It warns and continues rather than refusing: nothing here
knows how much room a given run needs, and a harness that won't start is its
own outage. Every way of *not* being able to tell — a remote engine, an
unreadable root — stays quiet instead of guessing.

### What actually accumulates

Measured on the box that filled up, so the next person doesn't have to re-derive
it. Categories, largest first:

| Category | Bounded by | Notes |
| --- | --- | --- |
| Cache volumes (~30GB) | Go's own 5-day cache trim; `make testbox-clean` | The largest item by far, and `docker system prune -af` does **not** touch volumes |
| Build cache (~5GB) | the per-run ceiling above | Nothing pruned it before |
| Harness images (~5GB) | the per-run reap above | Only strands copies on `overlay2`; see above |
| Containers | `--rm` | Never a leak; `--rm` was always there |

One correction to the incident write-up in #2133 while we're here. The reclaim
that recovered the box was `docker system prune -af` **plus** clearing the
host's `~/.cache/go-build`, and the "post-prune `/var/lib/docker` was 4.0K"
reading that the write-up took as "docker held essentially all of it" was a
`du` without root — `/var/lib/docker` is `drwx--x---  root root`, so a non-root
`du` prints a permission error on stderr and `4.0K` on stdout. Docker did not
hold all 312GB; the host Go build cache held a share of it that this reading
could not see. Both are regenerable, and only the docker half is this harness's
to bound — but if this box fills again, check `~/.cache/go-build` too.

> One-time note for boxes that ran the harness before this landed: images built
> then carry no label, so the label-scoped reap cannot see them. Clear that
> backlog once with `docker image prune -f` (dangling images only).

## `make remote-roundtrip-container` — mock remote hooks

```bash
make remote-roundtrip-container
```

Runs the focused remote-hook round-trip inside the testbox (#1592 Phase 4 PR7).
The test builds `af`, configures a repo `backend=hook` with a mock `launch_cmd`
that clones the workspace and starts a REAL `af agent-server` on the host, then
drives the migrated provision-and-expose path end to end: create (launch_cmd
echoes the agent-server's `{url,token}`) → the daemon drives it
over `http://`/`ws://` → Subscribe + typed Input echoes back over the stream → Preview/
Snapshot/Alive reflect the pane → Kill runs `delete_cmd`, which reaps the
agent-server (no leak). It does not need Docker-in-Docker; the agent-server runs
as a host subprocess inside the already-isolated test container (needs git + tmux).

## `make playtest-container` — TUI play-testing

```bash
make playtest-container
```

Builds `af` from your checkout inside the container and drops you into a
shell with a ready-made sandbox: a throwaway `AGENT_FACTORY_HOME`, a small
mock project repo to drive sessions against, and the container's own tmux
server — `tmux kill-server` in there is harmless. Exiting the shell tears
down everything: the daemon, the tmux server, and every process the
play-test spawned. Teardown is container exit, not a checklist.

By default, instances run a cheap bash stand-in. It is deliberately loud:
the sandbox banner identifies it, and every stand-in pane prints that it is
bash rather than an agent plus the UI behavior it cannot prove. Its prompt also
retains a stand-in marker after command output scrolls. This keeps a captured
pane from being mistaken for real-agent evidence.

For a real agent pane, ask the harness to install Codex with its official
standalone installer:

```bash
AF_PLAYTEST_AGENT=codex make playtest-container
# Pin the release when evidence must be reproducible:
AF_PLAYTEST_AGENT=codex AF_PLAYTEST_CODEX_RELEASE=0.147.0 make playtest-container
```

The real-agent path requires network access and downloads only when selected;
the ordinary testbox image and its cheap self-tests stay unchanged. The sandbox
banner records the installed CLI version. No host Codex home or credentials are
mounted. An unauthenticated launch shows Codex's real sign-in UI, but af does not
mistake that modal for a ready composer; an end-to-end session therefore needs
explicit throwaway authentication inside the container.

For scripted/agent-driven play-tests (the `tui-playtest` skill), park the
sandbox in the background and drive it with `docker exec`. The container name
defaults to a **unique per-run value** (#1171) so concurrent runs can't
`docker rm -f` each other — pin it with `AF_PLAYTEST_NAME` so every
`docker exec`/`rm` targets this run's container:

```bash
export AF_PLAYTEST_NAME="af-playtest-$$"
make playtest-container-detached
docker exec "$AF_PLAYTEST_NAME" sh -c 'until [ -f /home/dev/sandbox/playtest-ready ]; do sleep 1; done'
docker exec "$AF_PLAYTEST_NAME" tmux new-session -d -s drive -x 80 -y 24
docker exec "$AF_PLAYTEST_NAME" tmux send-keys -t drive 'cd ~/sandbox/mock-repo && af' Enter
docker exec "$AF_PLAYTEST_NAME" tmux capture-pane -p -t drive
docker rm -f "$AF_PLAYTEST_NAME"   # teardown: one command reaps everything
```

Detached sandboxes have a six-hour maximum lifetime, including setup time.
Set `AF_PLAYTEST_MAX_LIFETIME` to a positive integer number of seconds before
starting one to change it (for example, `AF_PLAYTEST_MAX_LIFETIME=10800 make
playtest-container-detached` for three hours). The container's own deadline
terminates setup/hold, with a five-second forced-exit grace period, so `--rm`
collects it even when the driving agent dies. Tear down promptly when finished;
the deadline is a backstop, not a reason to leave a finished sandbox running.
Interactive shells still rely on exiting the shell.

Detached starts and driver reuse also sweep containers matching both
`af.harness=testbox` and the `af-playtest-` name prefix. New launches also carry
`af.playtest.mode=detached` or `interactive`; interactive shells are excluded.
For legacy containers without a mode label, only the exact entrypoint command
`bash /src/scripts/container/playtest-entry.sh hold` identifies a detached run.
Only detached containers whose `StartedAt` has reached their configured lifetime
are reaped; older containers without that setting use six hours. The sweep rechecks the label and prefix,
skips unknown timestamps or invalid lifetimes, and removes by container ID.
Name collisions never trigger removal, and a later caller's lifetime override
does not shorten an existing run. Custom names outside `af-playtest-` retain
the self-imposed deadline but are outside the sweep. `af doctor` lists expired
sandboxes using the same scope and age policy, without removing them.

## Throwaway sandboxes on the host

Play-tests are not the only throwaway sandboxes: audit harnesses and the
host-side play-test recipe in `.claude/skills/tui-playtest.md` also create
temporary AF homes whose daemon, driver, and agent processes must never
outlive the run (#6844). These carry the same lifetime contract, enforced by
the sandbox's own daemon rather than by a container engine.

A throwaway sandbox is declared by one file —
`$AGENT_FACTORY_HOME/throwaway-sandbox.json` — written at scaffold time. Any
host tooling that creates a disposable AF home can mark it with:

```bash
bash scripts/container/sandbox-lifetime.sh mark "$AGENT_FACTORY_HOME" "$SANDBOX_ROOT" <kind>
```

The marker records the deadline (`AF_SANDBOX_MAX_LIFETIME` seconds,
defaulting to `AF_PLAYTEST_MAX_LIFETIME` then six hours), optionally the
creator's process identity (`AF_SANDBOX_OWNER_PID`), and the sandbox's
private `TMUX_TMPDIR` when one exists. A scaffold that creates a dedicated
sandbox root plants the creation sentinel at creation —
`.af-throwaway-sandbox` in the root, via `sandbox-lifetime.sh create-root`
— and `mark` adopts its stamp as the marker's `created_unix`. That
sentinel is the positive proof that this sandbox made the tree; `mark`
never writes it, so an existing or shared directory can never be blessed
retroactively. The marker is the ONLY identity the enforcement recognizes
— nothing is ever reaped by path prefix or process name, and an
unreadable marker authorizes nothing.

Two safety nets share the marker:

- **Self-enforcement.** A daemon serving a marked home arms a watchdog at
  startup: at the deadline — or within `AF_THROWAWAY_CHECK_INTERVAL` seconds
  (default 30) of the declared owner dying — it exits, and its unwind-time
  teardown kills the proven member set. Membership never reads environment
  variables — tmux copies a creator's environment into a shared server's
  global environment, so an inherited `AGENT_FACTORY_HOME` can sit inside a
  production pane. A process is a member only when it runs under the
  sandbox's own private tmux server — proven by the socket the kernel
  reports it holding, inside a tmux dir the sentinel verifies the sandbox
  created — or when its (pid, start id) was recorded in the home's
  `throwaway-pids.json` scoped to the boot and PID namespace it was written
  in (the daemon records itself at startup, which is how teardown still
  reaches it after it reparents to init). Off Linux there is
  no socket evidence, so recorded pids are the only members; a marker
  without a usable private tmux dir likewise yields only recorded members.
  Everything else — shared servers, their panes, foreign sockets — is left
  alone.
- **Next-start sweep.** A marked daemon also registers its home in a
  per-user registry under `/tmp`. On startup it tears down each registered
  home that is expired or whose declared owner is provably dead (pid gone,
  recycled, or stamped to a different boot). Its session containers are
  reaped after readiness, so the home stays registered until they are gone.
  Only marked daemons sweep —
  the real install never does — and teardown refuses the default AF home
  outright, whatever a file claims.

Scaffolds that run their driver under a private tmux server get the whole
pane tree as members automatically — that is what `$TMUX_TMPDIR` inside the
sandbox root plus the marker's `tmux_tmpdir` record is for. Processes a
scaffold starts outside the private server can be added to
`throwaway-pids.json` by writing
`{"pid": N, "start_id": M, "boot_id": "<boot id>", "ns_id": "<pidns id>"}`
entries scoped to the current boot and PID namespace — an unscoped record
is never selected.
`AF_SANDBOX_OWNER_PID`, when used, must name a durable process — the driver
pane or a dedicated keeper — not `$$` inside the marking shell, which dies
with the call and trips the owner-death watchdog immediately.

Set `AF_PLAYTEST_AGENT=codex` (and optionally
`AF_PLAYTEST_CODEX_RELEASE`) before the detached target to use the same real-agent
path there.

Rather than hand-rolling `send-keys`/`capture-pane`/`sleep`, drive the TUI
through the **deterministic driver** (`scripts/tui-driver.sh`): every action
waits on a screen marker instead of a blind sleep, and it ships real
assertions. `make tui-driver-selftest` is the acceptance gate; `make
tui-driver` drops you into a live driven session. See
[tui-manual-testing.md](tui-manual-testing.md).

GitHub's `TUI driver selftest` workflow runs the same
`scripts/testbox.sh selftest` container entry point after TUI-scoped pushes to
`master`, on manual dispatch, and on a pull request: `pr.yml` calls it as a
reusable workflow when the diff touches the TUI surface (see
[What CI runs where](#what-ci-runs-where)), so on those PRs it is a gate on the
head. The auto-merger (`.github/auto-merge.md`)
also re-dispatches it after every later merge because the merger's
`GITHUB_TOKEN` suppresses push workflows; dispatch intentionally ignores the
path filter. A failure uploads the driver's console transcript from the runner.

## `make lifecycle-container` — clean install + upgrade

```bash
make lifecycle-container
make lifecycle-container LIFECYCLE_SCENARIO=scenario-a   # narrow it
```

The one target here that does **not** just test this tree: it installs a REAL
previous release into a throwaway machine, puts sessions on it, upgrades it the
way a user does (`af upgrade` and the launch-time auto-update), and asserts the
machine is coherent afterwards — daemon restarted onto the new binary, no
client/daemon version skew, exactly one daemon, sessions survived, `af doctor`
clean. That version boundary is where #1921 and #796 shipped, and no
single-version test can construct it.

Two things make it unlike the other targets: it needs **network** (it downloads
published release tarballs), so it is wired **nightly** rather than per-PR; and
it **cannot** cover the autostart-supervision assertion here, because there is no
systemd in the container — that assertion is SKIPped loudly and covered by the
CI runner leg. See [lifecycle-testing.md](lifecycle-testing.md).

## Known limitations

- **No systemd inside** — autostart-unit flows (`af daemon install`) still
  need CI or careful host testing. It fails outright in the container (no
  `systemctl`/`loginctl`), which is why the lifecycle gate SKIPs its
  supervision assertion here and runs it on the CI runner instead.
- **Network-dependent flows** (`gh`, pushing branches) need an explicitly
  injected token; the sandbox has none by default, which keeps external
  access opt-in and visible.
- The first image build downloads the golang base image (a few minutes);
  every run after that reuses cached layers.

## Where the container is NOT the answer

CI runs the suite bare on GitHub runners (already isolated) and external
contributors will always run plain `go test ./...` — both fine, because
the in-tree isolation (`internal/testguard`, #1122/#1125) makes the tests
themselves safe. The container is the belt-and-suspenders outer wall for
shared dev boxes, not a substitute for hermetic tests.

## Performance and visual regression

`make perf-container` uses the Web selftest fence for three-run web/TUI metrics
and pixel-diffs of all demo stills in both themes. See
[perf-baselines.md](perf-baselines.md) for the synthetic 1,000-session fixture,
committed numbers, CI margins, and the explicit golden-update command.

## What CI runs where

Per-PR CI (`pr.yml`, `pull_request`) runs the fast, high-signal jobs — Lint,
the Linux `Test` job, `Web`, `Registry-free image build` and `Build` — plus the
`Performance and visual baselines` and `TUI driver selftest` jobs when the PR
touches that job's surface (the `web-selftest-scope` job decides from the
changed-file list; a skipped call is `skipped`, which `Build` counts as
success). The always-off-PR heavy jobs — `Test (macOS)`, `Test (systemd, …)`
and `Web selftest` — run on a push to master, on the nightly schedule (04:37
UTC), on `merge_group` and on `workflow_dispatch`, so a regression they catch
is named on master (or in the merge queue) rather than blocking each PR.

`Build` stays honest because it still lists every gating job in `needs`: on a
PR an out-of-scope heavy job is `skipped` by design while `Build` runs; on any
other event `Build` fails unless systemd and perf succeeded, so a skip can
never stand in for a pass on master. `Test (macOS)` is the deliberate
exception — it is **advisory for now** (owner decision 2026-12-10,
[#6631](https://github.com/sachiniyer/agent-factory/issues/6631)): GitHub's
hosted macOS runners keep cancelling queued legs before they start, so the leg
is out of `Build`'s `needs` and runs `continue-on-error`, and neither a red nor
a cancelled leg can fail a required check. It still runs on the post-PR lanes,
and `macos-verdict.js` feeds the advisory warnings in the auto-merger and the
release workflows. A master push also runs
`web-selftest.yml` directly (path-filtered), which is why `pr.yml` skips its own
`Web selftest` call on `push` only. Push workflows cancel a superseded run
(`concurrency` keyed on workflow + ref), so a burst of merges verifies the tip
— `pr.yml` on master is the exception: it runs one at a time (newest pending
kept) so the macOS verdict lands rather than being cancelled mid-merge
(`.github/auto-merge.md`).
