# Tasks

For anyone who wants an agent to start work without being asked. After this page
you will be able to run a prompt on a cron schedule or on every line a watch
command prints, choose whether each run gets a fresh session, and tell whether a
task is actually firing.

A task delivers a prompt to an AI agent session automatically. Every task has exactly one **trigger** — a cron schedule (`cron_expr`) or a long-running watch script (`watch_cmd`) — and one **delivery mode**: create a fresh session per fire, or send the prompt into an existing session (`target_session`).

Tasks are hosted by the agent-factory daemon, which starts automatically whenever `af` runs against the default local target and an enabled task exists. There are no per-task OS scheduler units — see [Daemon lifecycle](#daemon-lifecycle) and [Migration notes](#migration-notes).

## Trigger × delivery matrix

|  | `target_session` empty | `target_session` set |
|---|---|---|
| **`cron_expr`** | create a session per fire | send `prompt` into the session at schedule |
| **`watch_cmd`** | each stdout line → create a session with the rendered prompt | each stdout line → send the rendered prompt into the session |

When `target_session` is set, the session title is looked up in the task's own repo (a same-titled session in an unrelated repo can never receive the prompt). If no session with that title exists at fire time, it is **auto-created** with the task's `project_path`/`program` and the rendered prompt as its initial prompt — same behavior as `af sessions send-prompt --create`.

A targeted task also has a **how**: stored as af mail for the session to read (`deliver: mail`) or typed into the session's composer (`deliver: prompt`). With neither set — the default, and every task written before the field existed — a run is mailed when the target is an existing claude session af can wake (on this machine, or in a sandbox that supports it), otherwise typed into it (a missing target is created with the prompt) — see [Delivering as mail](#delivering-as-mail). `deliver: prompt` is the way back to typing every run.

## Worked examples

Run these from the repository you want the task to own, with Claude installed
and signed in. Each command creates an enabled task and returns its id and
`project_path`; check that path before leaving it running. Cron times use the
daemon's timezone. These are independent examples: enable only the ones you
want to keep, and use `af tasks remove <id>` when finished.

### Cron → new session

```bash
af tasks add --name "Daily triage" --program claude --cron "0 9 * * 1-5" --prompt "Review recent commits and write a triage summary; do not edit code"
```

At 09:00 each weekday, a new session appears with a title based on Daily triage.
Its first prompt asks for the summary. Each fire gets a separate worktree and
conversation; the task records `started` after startup, not after the review
finishes. Completed sessions stay available for inspection by default.

### Cron → existing session

```bash
af tasks add --name "Daily captain check" --program claude --cron "0 9 * * 1-5" --target-session captain --prompt "Review recent commits and summarize what changed since your last check; do not edit code"
```

At the same weekday time, the prompt arrives in this project's `captain`
session, preserving its conversation and worktree. If it does not exist, the
first fire creates it. Later deliveries record `sent` (or `sent-unverified` / `sent-unconfirmed` when delivery stayed unproven — neither is a failure, and neither is proof; see the `last_run_status` row below); they do not create a
new session for each check. The program flag selects the agent for creation,
not a replacement for the agent already running in the target.

### Watch command → new session

```bash
af tasks add --name "Review events" --program claude --watch-cmd 'while sleep 300; do date -u +%Y-%m-%dT%H:%M:%SZ; done' --prompt "At {{line}}, review the latest commit and summarize it; do not edit code" --max-concurrent-runs 1
```

Five minutes after the watcher starts, and every five minutes afterwards, it
emits a timestamp. Each line becomes a prompt with that timestamp substituted
for `{{line}}`, delivered to a new session. One session may run at a time;
further events queue until it finishes. Replace this demonstration clock with
your own event source when ready; the [script contract](#script-contract)
explains stdout, stderr, and queue limits.

### Watch command → existing session

```bash
af tasks add --name "Captain events" --program claude --watch-cmd 'while sleep 300; do date -u +%Y-%m-%dT%H:%M:%SZ; done' --target-session captain --prompt "Checkpoint {{line}}: summarize progress since the last checkpoint; do not edit code"
```

Each timestamp becomes another prompt in this project's `captain` session,
auto-created on the first event if missing. Deliveries happen in order and
reuse the conversation. There is no concurrency cap here: that flag applies
only to watch tasks creating a session per event. A silent watcher produces
no prompt, even while its state says `watching`.

## Versioned task prompts

Repository-owned prompts live in `.agent-factory/tasks/`. The Master Health
Watch prompt is [master-health-watch.md](https://github.com/sachiniyer/agent-factory/blob/master/.agent-factory/tasks/master-health-watch.md),
for task `4ab7ba4f`. `examples/tasks/` contains watch scripts, not task prompt
copies. The daemon still stores the delivered prompt; it does not automatically
reload this file. Edit the file in a PR, review the diff, and apply it only after
merge from the updated master checkout.

With an `af` build containing `--prompt-file`, Captain runs this on the
maintainer's box (not from a feature worktree):

```bash
cd /home/siyer/Desktop/claude-squad
# First bring this master checkout to the reviewed, merged commit.
AF_DAEMON_URL= af tasks update 4ab7ba4f --repo /home/siyer/Desktop/claude-squad --prompt-file /home/siyer/Desktop/claude-squad/.agent-factory/tasks/master-health-watch.md
```

`--prompt-file <path>` reads the caller's local file verbatim, preserving trailing
newlines, and is mutually exclusive with `--prompt`. Missing, unreadable, empty,
and whitespace-only files are rejected before any write. For remote updates the
file is still read on the caller's machine. The empty `AF_DAEMON_URL`
above clears any remote target in the environment.

The live task will be **behind origin/master from merge until Captain
applies it**. The comparison is expected to report drift during that window.
Run the read-only comparison from your session worktree's repository root:

```bash
# Build a binary so its exit 1 (drift) and exit 2 (tooling) stay distinct;
# go run wraps both as exit 1.
prompt_drift_bin=$(mktemp)
go build -o "$prompt_drift_bin" ./scripts/prompt-drift &&
  "$prompt_drift_bin" 4ab7ba4f .agent-factory/tasks/master-health-watch.md
prompt_drift_status=$?
rm -f "$prompt_drift_bin"
printf 'prompt-drift exit: %s\n' "$prompt_drift_status"
```

The [helper](https://github.com/sachiniyer/agent-factory/blob/master/scripts/prompt-drift/main.go)
runs `git fetch origin master` in the invoking repository, then reads the
expected bytes with `git show origin/master:<repo-relative-prompt-file>`.
It never reads the working file, so a stale checkout cannot manufacture drift.
It uses `af tasks get <id> --json` to read the live prompt and compares exact
bytes. Exit 0 is silent on equality; exit 1 starts with `FINDING:` for real
drift; exit 2 starts with `TOOLING:` when fetching, reading the ref, or reading
or decoding the task fails. Failure diagnostics preserve command stderr,
including the task error envelope that `af` writes there.

The watch reports drift and tooling findings separately, with command output
as evidence, through its existing dedupe and issue conventions, and continues
its existing checks. The helper never applies changes or executes prompt
contents. Captain applies PR-reviewed prompt edits only after merge with
`af tasks update --prompt-file`; the watch never runs `af tasks update`.
Tests use temporary Git repositories and a stub `af`, including an intentionally
stale working file and error envelopes on stderr; they never execute the watch.

## Task fields

Tasks live in `~/.agent-factory/tasks.json`. Manage them via `af tasks` (JSON CLI) or the TUI Tasks pane: `m` opens the selected task's edit form, and `esc` goes to the list, where `n` creates a task and `r` runs one.

The Tasks pane saves when you close it. Until then a toggled (`x`) or edited task is a draft: its row, and its edit form's title and footer, carry `· unsaved`, and `af tasks get` and the rail still show the saved value. The marker goes once the close saves the edit; if the save fails it stays, beside the error, until a later save lands. An edit whose save could not be confirmed reads `· unconfirmed` instead, because the next close does not re-send it.

| Field | Meaning |
|---|---|
| `id` | 8-char hex identifier, generated on add |
| `name` | Display name; also seeds created-session titles |
| `prompt` | Prompt to deliver. Required for cron tasks. Optional for watch tasks: empty delivers the raw emitted line; otherwise every `{{line}}` occurrence is replaced with the line |
| `cron_expr` | Time trigger — 5-field cron expression (exactly one of `cron_expr` / `watch_cmd`) |
| `watch_cmd` | Event trigger — long-running command; each stdout line fires the task (exactly one of `cron_expr` / `watch_cmd`) |
| `target_session` | Deliver into this session by title (auto-created if missing). Empty = create a new session per fire |
| `max_concurrent_runs` | Cap on how many sessions this watch task may have in flight at once. `0` (the default) = unlimited. Excess events are queued in order and delivered as sessions finish, rather than spawning more runs (subject to the durable queue's retention limits). Watch tasks with an empty `target_session` only (see [Limiting concurrent sessions](#limiting-concurrent-sessions)) |
| `deliver` | How a run reaches `target_session`: `mail` stores the rendered prompt as af mail from `task:<id>`, `prompt` types it into the session. Absent (the default) decides per run: mailed when the target is an existing claude session af can wake (on this machine, or in a sandbox that supports it), otherwise typed into it (a missing target is created with the prompt) (see [Delivering as mail](#delivering-as-mail)). An explicit `mail` requires a `target_session` that can receive mail (not `human`), and its prompt must fit af mail's 64 KiB body limit |
| `on_complete` | What happens to a session this task spawned once its run finishes: `keep` (the default — leave it in place), `archive`, or `kill`. Rejected on a `target_session` task, whose session exists to be reused (see [What happens to a run's session](#what-happens-to-a-runs-session)) |
| `host` | Listed host (from your global [`hosts`](configuration.md) list) to place the sessions this task creates on, over ssh; empty uses the repo's backend, then local. Task sessions never follow your [`default_backend`](configuration.md) setting, so setting it does not move a task that already exists. A name not in the list is refused on add or update, and `--host ""` on `update` clears it |
| `project_path` | Repo the task operates on; also the watch script's working directory |
| `repo_id` | The owning project's id, resolved once when the task is bound and retained. Derived, not editable — it is recomputed only when `project_path` changes. It exists so that deleting the recorded directory cannot strand the task outside its own project; rows created before this field fall back to resolving `project_path` |
| `program` | Agent to run (`claude`, `codex`, `aider`, `gemini`, `amp`, `opencode`, `devin`). Empty = configured `default_program` |
| `enabled` | Disabled tasks never fire; their watch script is stopped |
| `last_run_at` / `last_run_status` | Set by the daemon: `started` (session created — also what a watch earns back once a re-armed run stays healthy for a full crash window, see below), `sent` (prompt delivered into a session — the pane showed it land, or a `sent-unverified`/`sent-unconfirmed` verdict was promoted on evidence the agent's own turn began after the send), `sent-unverified` (the prompt was pasted and submitted into a session but the pane never proved it landed and the bounded re-check found no positive turn evidence either — a collapsed-paste placeholder that stayed staged, a remedy Enter withheld, or a redelivery withheld; the daemon logs the same verdict as a `submit:` warning, and keeps the send's turn evidence armed past the bounded window: the status poll feeds it and promotes the verdict to `sent` if the agent demonstrably begins that send's turn inside its evidence window), `mailed` (a `deliver: mail` run stored its prompt in the target session's af mailbox — the store is the whole receipt, so it never reads `sent`), `sent-unconfirmed` (the send went out but the pane could not be observed, so there is no verdict either way; the daemon keeps the same turn-evidence watch armed and promotes the verdict to `sent` if the agent demonstrably begins that send's turn inside its evidence window — a pane that stays unobservable, or no turn starting, leaves it unconfirmed), `parked: usage limit` (a created or targeted session is waiting at a plan usage-limit wall, not failed — see [usage-limits.md](usage-limits.md#task-runs-park-dont-fail)), `held: …` (the daemon restarted mid-delivery, and the local session this cron occurrence created came back Lost with nothing proving its agent stopped, so the occurrence is not delivered again on a guess: if the session is reattached it counts as delivered, and if it is killed meanwhile the occurrence is consumed as `aborted: the session it was held on was removed`; if its agent is respawned the occurrence is delivered once — a respawn proves the first agent gone, not that it never finished, so after a long hold this can re-run an occurrence that agent had already completed; the task's next fire never waits on it), `target-lost` (three consecutive deliveries refused because the `target_session` was Lost or Dead — recover or retarget the session; once marked, retries pace at one attempt per 30 minutes until a delivery reaches the target, which clears the marker and the count), and for watch tasks `stopped`, `errored` — a crash-loop give-up reads `errored: gave up after N failures in W (last: <exit>): <newest output line>` — or `dropped: event rate limit exceeded` (see below) |
| `last_failed_run_at` / `last_failed_run_status` | Set by the daemon: the most recent run that failed — its time and the `errored: …` status it recorded as `last_run_status`. Unlike `last_run_status`, a later run does not overwrite it — only a newer failure does — so a lost fire stays visible after the next tick reports `started`. A status-only supervision note (a watch's crash-loop give-up, an arming refusal) is not a run and does not set it. Absent on a task none of whose runs has failed. Daemon-owned and not editable; `af tasks show` prints it as `Last failure` once a later run has replaced it as the last run |
| `dropped_events` | Cumulative source events this watch task lost without delivering or queueing them: events past `watcher_events_per_minute`, and undelivered events the durable replay queue could not accept (no queue available, a failed append, or a stop while the queue was unreadable). Each one records `last_run_status` as `dropped: event rate limit exceeded`, whatever the cause, unless the watcher has since stopped or errored — that newer terminal status is preserved rather than clobbered by the drop. Daemon-owned and not editable. It does not count the separately bounded durable queue's overflow or expiry |
| `audit` | Bounded trail (last 20 entries) of mutations to this task: `{at, actor, action, fields}`, where `action` is `created` / `updated` / `enabled` / `disabled` / `triggered` and `actor` is the surface that made it (`cli`, `tui`, `api`, `daemon-upgrade`, `unknown`). `triggered` records a manual fire (`af tasks trigger`, the TUI/web run-now, or their shared HTTP route); scheduled cron and watch-line fires write nothing. `triggered` entries are evicted first when the trail overflows, so fires can never push the configuration history — `created` included — out of the window. Written by the task store inside the same locked write that commits the change; never a client input. See [Is it actually firing?](#is-it-actually-firing) |
| `overdue` / `missed_occurrences` | **Derived at read time, never stored.** Whether an enabled cron task has gone more than one slack window past its most recent scheduled occurrence, and how many fires the schedule has had since — both measured from the latest of its last run, its last enable or retime, and its creation. Absent (`false` / `0`) on a task that is on schedule |
| `missed_occurrences_capped` | **Derived at read time, never stored.** The count above hit the derivation's cap (10000) and is a *floor*, not an exact number |
| `unschedulable` | **Derived at read time, never stored.** The scheduler cannot derive a next run from this task's cron expression — it does not parse, or nothing matches within its search horizon. Such a task is not overdue (nothing was ever due) and is not healthy either |
| `unschedulable_reason` | **Derived at read time, never stored.** Which shape it is — `no-trigger`, `invalid-expression`, or `no-occurrence` — straight from the classifier below, so a surface that cannot call it words the verdict the same way instead of re-deriving one from `cron_expr`. Absent unless `unschedulable` is set |
| `unassessable` | **Derived at read time, never stored.** No lateness verdict could be reached: there is no instant to measure from, or none the schedule can be evaluated against. Unknown, not healthy |
| `next_run_at` | **Derived at read time, never stored.** When the daemon's *live* scheduler entry will next fire this task — read off what is armed, not recomputed from `cron_expr`. Absent when the task is not armed, and that absence is itself the signal |
| `next_run_far` | **Derived at read time, never stored.** `true` when the task is enabled and `next_run_at` is more than 60 days away; absent otherwise |
| `arming` | **Derived at read time, never stored.** `armed`, `not-armed`, or absent when no running daemon answered (nothing observed it — which is not the same as "not armed") |

A task with both triggers set is always invalid. An enabled task must have exactly one; a disabled task with neither is tolerated as a draft. An enabled cron task must carry a non-empty prompt — there is no event line to fall back to. Watch tasks are exempt (empty prompt defaults to the emitted line). Disabled drafts are tolerated regardless of prompt.

`max_concurrent_runs` is rejected on a cron task or one with a `target_session` set, rather than stored and ignored: overlapping cron fires already coalesce, and deliveries into a single target session already serialize, so there would be nothing for the cap to bound.

`on_complete` is rejected on a task with a `target_session` for the same class of reason: that session is one long-lived session you named so runs could share it, and archiving or killing it after every run would destroy the thing the target exists to reuse.

An **all-whitespace** `target_session` means the same thing as an empty one — create a session per fire — and is stored as empty. A session title is otherwise kept **exactly** as written, including any leading or trailing spaces: titles are matched byte-for-byte at delivery, so a task targeting `" build "` keeps looking for `" build "` and is never silently re-pointed at `"build"`.

## Cron tasks

`cron_expr` is a standard 5-field expression (`minute hour day-of-month month day-of-week`) with Vixie semantics, including the DOM/DOW OR rule when both fields are restricted. The daemon evaluates expressions in-process — what you write is exactly what is evaluated, with no conversion to OS timer formats.

Run this from the git repository the task should work on. The add command
returns JSON containing the task's `id` and `project_path`; check the project,
then replace `<id>` below with that returned id — or just use the task's name
(`"Daily triage"` here), which every id-taking verb also accepts.

```bash
af tasks add --name "Daily triage" --prompt "Triage open issues" --cron "0 9 * * 1-5"
af tasks trigger <id>     # run a cron task immediately
af tasks trigger "Daily triage"   # same thing, by name
```

`af tasks trigger` (and the TUI `r` key) work for cron tasks only — a watch task has no event line to render its prompt with, so manual triggers are refused.

A run whose session create fails in a way that provably left nothing behind is tried again, up to three attempts in all: one whose `git worktree add` fails transiently, and one that times out waiting for another worktree operation in the same repository (another create, a restore, or a resume — the wait is 30 seconds per attempt). Every other failure is attempted once. A run that still fails records `errored: …` as its `last_run_status`, and keeps it as `last_failed_run_status` after the next run replaces it (see [Task fields](#task-fields)).

## Watch tasks

A watch task keeps a script running and turns its output into events:

```bash
af tasks add --name "gh-issues" --watch-cmd "./watch-issues.sh" \
  --prompt "Triage: {{line}}" --target-session captain
```

### Script contract

- The script is **long-lived**. The daemon runs it via `$SHELL -c <watch_cmd>` with the task's `project_path` as the working directory, and keeps it running while the task is enabled.
- **Each newline-terminated stdout line is one event.** Lines over 64KB are truncated to the cap (the remainder is discarded with a logged note). Unterminated trailing output at exit is not an event. Silence is fine — a quiet watcher is healthy; there is no output timeout.
- **stderr** appends to `~/.agent-factory/logs/task-<id>.log`, size-capped by the same `log_max_size_mb`/`log_max_backups` rotation as the main log. Use it for all logging — anything on stdout becomes an event.
- **Environment**: the script receives `AF_TASK_ID`, `AF_TASK_NAME`, and `AF_PROJECT_PATH` on top of the daemon's environment.
- **Exit 0 = intentional stop.** The task's status becomes `stopped` and the script is not restarted until a gesture that names **this** task — see [Re-arming a stopped watcher](#re-arming-a-stopped-watcher). The status is recorded up to 5 seconds after the exit: an exit 0 that the daemon's own stop caused (a script that handles SIGTERM by exiting 0) is not recorded as `stopped` at all.
- **Non-zero exit = failure.** The script is restarted with exponential backoff, 1s doubling to a 5-minute cap. A run that stays healthy for 10 minutes resets the backoff.
- **Crash-loop breaker**: 5 or more non-zero exits within 10 minutes set the status to `errored: gave up after N failures in W (last: <exit>): <newest output line>` — naming the give-up and the run's last diagnostic line — and stop restarts, again until a gesture that names this task — [Re-arming a stopped watcher](#re-arming-a-stopped-watcher).
- **A daemon stop is not a failure.** Once the daemon begins stopping, it restarts no watch command, and nothing that ends from then on counts toward the breaker. Under systemd, stopping the daemon's unit also stops each watch command's bound scope, so the script's SIGTERM can land just before the daemon's own, and a restart in that window is refused by systemd (`Failed to start transient scope unit: … agent-factory-daemon.service has 'stop' job queued …`). Either exit waits up to 5 seconds for the daemon's stop to arrive, and is counted like any other failure only if it doesn't. An exit 0 waits the same way before it is recorded as `stopped`. Each wait ends the moment a stop arrives, so it never delays the stop itself. The breaker likewise waits that long for a stop before it gives up. The next daemon start re-arms every enabled watch.
- **Stale status recovery**: when a watch does run again (after `af tasks restart`, re-enable, or a daemon restart), a stale `stopped`/`errored` `last_run_status` clears to `started` once the new run has stayed **continuously alive for a full 10-minute crash window** — the same budget the breaker counts, so a still-crash-looping watch never clears its own failure. The clear is a compare-and-swap over the row's supervision evidence only — its status and last-run stamp, rate-drop count, `enabled`, and the fields that name the watch process — rather than the whole row: it is replaced only while nothing that bears on the watcher's health has moved since arming, so a fresh `errored: not armed — …` refusal, a delivery (`sent`/`sent-unverified`/`sent-unconfirmed`), `dropped:`, or `parked:` outcome, or an edit that changes the watch process is never clobbered; a delivery-only edit (prompt, program) leaves the same process running and does not strand a healthy watcher. The cost of that gate is that a stale terminal status can legitimately display for up to 10 minutes after a healthy re-arm. And a script that exits 0 by design never stays alive for a window, so a stale `errored` on it clears only on its next delivery.
- **Rate limit**: at most `watcher_events_per_minute` events per minute per task (default: 10). Excess events are dropped — never silently: the cumulative count is stored as `dropped_events`, returned by `af tasks list`, and logged. A dropped event records `last_run_status` as `dropped: event rate limit exceeded` rather than leaving the loss indistinguishable from `sent`; later successful deliveries may update that status (and a newer `stopped`/`errored:` terminal status is preserved against the drop), but the cumulative count remains. Rate-dropped events are not queued for replay (the limit is protective policy against a chatty script, not an outage signal). This is a limit on the event *rate*, and is independent of `max_concurrent_runs`, which bounds in-flight *sessions* and queues rather than drops — the two are never the binding constraint at the same time (see [Limiting concurrent sessions](#limiting-concurrent-sessions)).
- **Prompt rendering**: an empty `prompt` delivers the raw line; otherwise `{{line}}` is substituted. An event whose rendered prompt is empty is dropped with an error log.
- **Ordering**: deliveries are serialized per task in emission order. A slow delivery backpressures the script's stdout rather than reordering events, and replayed events (below) land before newer live ones.
- **Process tree**: each script runs in its own process group. On stop the group gets SIGTERM, then SIGKILL after 5 seconds — backgrounded children do not outlive the watcher. Scripts should treat SIGTERM as "clean up and exit".
- **Daemon death**: the script's lifetime is bound to the daemon that started it, even when the daemon dies uncleanly (SIGKILL, OOM, a crash). A small `af` process leads the script's process group and watches a pipe only the daemon holds; when the daemon is gone, that group gets the same SIGTERM, then SIGKILL after 5 seconds. A replacement armed inside that grace can briefly run beside a stale copy that is still ignoring its SIGTERM — bounded by the grace and ended by the SIGKILL — rather than waiting out the drain. That `af` process is the watch command's parent in `ps` (`af __watch-lifeline …`); it never reads or writes the script's output. This guarantee lapses while the daemon is running degraded — when its own binary cannot be resolved, when the resolved binary does not answer the lifeline protocol, or for up to a minute after a failed probe while the daemon waits to retry it. A run started in one of those windows is spawned directly, but it does not stay unbound: once the window has ended a second `af` lifeline joins the run's existing process group and supervises it from inside, retried whenever a probe re-arms and at the probe cadence. The lapse therefore covers only the degraded stretch and the bind after it; the daemon log warns on each such degradation and notes when the lifeline re-arms.
- **Deliberately detached processes**: anything the script moves out of its process group — `setsid` on Linux, or a program that daemonizes itself into its own session — is not part of the watch command, and the stop, reload and daemon-death kills above do not reach it. Three conditions apply:
  - **Close the watcher's output.** A detached process must not keep the script's stdout or stderr: redirect both (`setsid cmd >/dev/null 2>&1 &`, or to a file of its own). If it does hold one, stopping, reloading or editing the task — and a graceful daemon shutdown — waits for the watcher's reader to sit idle for a whole 5-second grace, after which the watcher closes the pipe itself and logs a warning, so the daemon proceeds; the detached process keeps running, and its later writes then hit EPIPE. That grace is an idle timeout, not a hard limit: it restarts whenever the reader delivered an event, read a line, or sat parked on usage-limit backpressure during the last 5 seconds, because the pipe holds events not yet delivered and closing it would discard them. A detached process that keeps writing lines (or a backlog of events that takes longer than the grace to deliver) therefore keeps the stop waiting for as long as that continues — redirect its output as above.
  - **Under the installed systemd service, leave the scope too.** On Linux, when the daemon runs as `agent-factory-daemon.service`, each watch command runs in a transient scope bound to the service, and `setsid` changes the process group but not the scope. Stopping the service, or losing it to a crash, SIGKILL or OOM, stops the scope and everything in it; a restart (which `af upgrade` uses) currently leaves the old scope running with whatever escaped into it. Rely on neither: to outlive the daemon there, start the process in its own unit, for example `systemd-run --user --collect cmd`.
  - **A helper that stops or restarts the daemon must start outside the tree.** Anything still in the script's process group gets the lifeline's SIGTERM/SIGKILL when the daemon goes down, and under the installed service the scope teardown reaches everything `setsid` detached — so a helper launched inside a watch tree that stops the daemon kills itself with the same stop, before whatever it meant to do next (the restart, the edit, the follow-up command) can run. Detaching at launch time does not fix this: the helper must never have been inside the tree. The supported route is a unit of its own — launch it with `systemd-run --user` (for example `systemd-run --user --collect --unit=af-helper cmd`), which puts it outside the watch command's process group and the daemon's service scope, so the daemon's teardown cannot reach it.
- **Delivery failures are queued and replayed**: an event whose delivery fails — the target session unreachable, e.g. during a tmux outage — is appended to a durable per-task queue under `~/.agent-factory/events/` instead of dropped, and replayed **in emission order, before newer live events**, once deliveries succeed again (under the same configured rate window). The backlog survives daemon restarts and reloads. Semantics and bounds:
  - **At-least-once**: a daemon crash mid-replay redelivers at most one event. Prompts should tolerate a rare duplicate.
  - **Bounds**: at most 500 events / 256KB queued per task — overflow drops the *oldest* with a logged count; events older than **72h** are expired at replay time, also logged. Sources worth watching re-emit on their next poll, so scripts that poll should still track their own cursor (see `examples/tasks/gh-issue-poll.sh`).
  - **Usage-limit park**: when `target_session` is already `[limit]`, the event is retained for replay instead of typed into the pane. This known, bounded recovery wait is exempt from the 72h expiry and oldest-event overflow policy. At the same 500-event / 256KB threshold, the daemon backpressures the watch command's stdout until replay makes room, keeping AF's disk use bounded without dropping distinct events. The on-disk park marker and backlog both survive daemon restarts; as with every watcher restart, scripts should retain their own source cursor for output not yet read from the pipe.
  - **Committed auto-create (not replayed)**: when a delivery's auto-create commits durable state but cannot confirm its startup outcome (the "unsure" session [What happens to a run's session](#what-happens-to-a-runs-session) keeps for inspection), it is logged with a warning instead of being queued for replay — replaying it could create a second session or paste the prompt twice. Inspect the target session the warning names rather than waiting for a replay.
  - **Disabled vs deleted**: a disabled task keeps its backlog and replays it on re-enable; a deleted task's queue is removed.

### Restarts run the command again

af starts every enabled watch command again on every daemon start, including
after `af upgrade` and crash recovery, and including one that had stopped or
errored. The new run starts from nothing, and af
does not drop lines that look like ones it delivered before, because it can't
tell a repeated line from a repeated event. A command that prints current state
when it starts ("the open PRs", `tail -n 1`, a poller's first pass) therefore
delivers that state again on each restart. Print only new events, and keep your
own cursor so a restart resumes where the last run stopped.

The command stops when the daemon stops, so nothing runs while af is down. On a
clean stop, af still delivers the lines already written to the pipe. If the
daemon dies abruptly, lines it had not read yet are lost. Events that happen
while af is down are picked up by the next run, from its cursor.

This command prints each new line of `app.log` once, across restarts:

```bash
log=app.log; cur="${XDG_STATE_HOME:-$HOME/.local/state}/af-watch-$AF_TASK_ID"
mkdir -p "$(dirname "$cur")"
[ -f "$cur" ] || echo $(($(wc -l < "$log"))) > "$cur"  # first run: start at the end
while :; do
  n=$(cat "$cur"); total=$(($(wc -l < "$log")))
  [ "$total" -lt "$n" ] && n=0                         # truncated or rotated
  if [ "$total" -gt "$n" ]; then
    sed -n "$((n + 1)),${total}p" "$log" || exit 1     # af's end is gone: keep the cursor
  fi
  echo "$total" > "$cur"                               # saved only after printing
  sleep 10
done
```

The cursor is saved only after the lines are printed, so a crash between the two
can repeat a line but never skips one. A cursor that counts lines can't see a
rotation, though: lines rotated away between two checks are skipped.
`examples/tasks/gh-issue-poll.sh` applies the same idea to the GitHub API.

### Re-arming a stopped watcher

Both terminal states — `stopped` (exit 0) and `errored` (crash-loop breaker) — are **durable**. Exactly these re-arm one:

- `af tasks restart <id>` — the explicit, synchronous re-arm.
- `af tasks update <id> --enabled true` (or a disable followed by an enable).
- an edit to that task's `watch_cmd`, `project_path`, or `name` — a different process to run, so it starts.
- a daemon start.
- the daemon's `ReloadTasks` route, which re-arms every watch task at once (unadvertised; the TUI and CLI do not need it, since their writes reload in the same call).

Nothing else does. In particular, **writing some other task does not re-arm it**: until #3837 every add/update/remove ran a store-wide reconcile that dropped stopped watchers and started fresh ones with their failure count and backoff chain reset, so on a box with routine task churn a permanently broken script spawned forever and its `errored` status flapped in and out of the TUI. Adding, editing or deleting an unrelated task now leaves a stopped watcher exactly where it stopped.

An ordinary edit to the stopped task itself — `prompt`, `target_session`, `program` — is not a re-arm either; it patches the delivery fields the next event will use, and the watcher stays down.

Edits to delivery fields (`prompt`, `target_session`, `program`) apply from the next event without restarting the script; edits to `watch_cmd`, `project_path`, or `name` restart it. Editing the contents of a script at the same `watch_cmd` path is intentionally not polled. Run `af tasks restart <id>` after that edit: the command synchronously stops and joins the old process group, then starts exactly one replacement from the current script. A disable update uses the same stop-and-join path, so a subsequent enable cannot overlap the old watcher.

### Limiting concurrent sessions

A watch task that creates a session per event has no bound on how many of those sessions run at once — a burst of events means a burst of agents, each starting up, running its `post_worktree_commands`, and working in parallel. `max_concurrent_runs` bounds it:

```bash
af tasks add --name "DLQ triage" \
  --watch-cmd ./poll-dlq.sh --prompt "Triage: {{line}}" \
  --max-concurrent-runs 3
```

The default is `0` — unlimited, which is exactly the historical behavior. A cap is opt-in; existing tasks are unaffected. The same bound is settable in the task form: the TUI editor and the web modal both carry a "Max runs" / "Max concurrent runs" field on a watch task with no `target_session`, and show the reason instead of the input on any other shape.

How it behaves:

- **A session counts against the cap from the moment its create begins** — before the agent is up, and while its `post_worktree_commands` are still running. This is the window an external monitor cannot see, and why one that lists sessions and matches titles overshoots its own cap.
- **Events over the cap are queued, never dropped on the admission path.** They land in the same durable per-task queue as a failed delivery (above), replay **in emission order**, and survive daemon restarts. They share that queue's retention bounds: a task that stays at its cap past the 72h age limit, or accumulates more than the 500-event / 256KB backlog, expires or drops its *oldest* parked events exactly as the delivery-failure path does — the bound exists so a permanently-saturated cap cannot grow the queue without limit. In normal use sessions finish and the backlog drains long before that.
- **A slot frees when the run ends**, or when the session is archived or killed. A run does not end on the first idle: a fresh-spawned session is held until the agent has demonstrably taken its turn, so a still-booting pane is not reaped (or filed for `on_complete`) before the turn — with a bounded fallback that releases only after sustained, successfully observed quiet (a still pane falls to the longer silent grace), so a pane that keeps churning without recognized in-turn chrome holds its slot until it finally goes quiet, since neither arm rewards unobserved time. It does *not* wait for you to archive the session: a cap that only freed on archive would stall the task until a human intervened, and the backlog would age out. It also does not wait for `post_worktree_commands` to finish, so a hung hook cannot wedge the task permanently.
- **The cap counts runs, not sessions.** A run starts when an event creates its session and ends when the agent goes idle after taking its turn. One exception is a delivery the daemon can prove it never made — a definitively `PromptNotDelivered` event never arms the turn gate, so that run ends failed where the verdict lands — without waiting for a turn the agent never received — and its session releases its slot then. It is not the only one: the quiet and silent fallbacks above can end a run without observed in-turn chrome, so a completed run has not always proven turn evidence. The runtime-replacement path below can also end a run without a turn, but as an interrupt, not a completion. Nothing that happens to the session afterwards — an outage, a failed archive, work you start in it yourself — puts it back under the task's cap.
- **A run interrupted mid-flight keeps its slot** while the daemon is still trying to restore it. Freeing it sooner would let the task admit replacements and then exceed its cap once the originals came back. The restore loop retries with exponential backoff and gives up at a bounded terminal verdict — either the structural-failure budget (a consecutive-failure count) or the confirmed-flap bound (four restored-then-lost-again cycles inside a rolling 30-minute window) — releasing the slot at that terminal give-up; a failure in the environmental errno class — resource exhaustion such as a full disk (ENOSPC) or the kernel resource limits, plus socket timeouts (`ETIMEDOUT` from a dead or unresponsive network mount) — waits on the environment instead of reaching give-up, so the slot stays held until the condition clears, while a deadline-class non-answer (a bounded probe that did not respond) only gets a bounded share of the restore budget before it charges the structural budget, so it still reaches give-up and releases the slot. `af sessions kill` is the manual off-ramp to free it sooner. The one wrinkle is a runtime *replacement*: if recovery swaps the pane before turn evidence is observed, the replacement owns neither the send it did not make nor the chrome it did not show, so `ClearIdleEvidence` retires the run's `taskRunPromptAttemptAt` and the turn gate does not survive the swap — the restore's `ConfirmLive` edge interrupts the run and frees its slot; `on_complete` does not reap the kept session — unless the agent resumes its own turn within 15 minutes, when in-turn chrome re-arms the run and the next idle edge completes it so `on_complete` then reaps (`TestTaskRunInterruptedWhenRestoreRespawned`, `TestInterruptedRunResumesOnInTurnEvidenceAndCompletesOnIdle`). The interrupted-run hold therefore only persists while the *same* runtime is being restored; the 15-minute window preserves only the run's eligibility to re-arm, not the slot, which another event can be admitted into until in-turn chrome actually calls `ResumeInterruptedTaskRunAtEpoch`.
- **Archiving a session releases its slot**, even mid-run: you parked it deliberately, and holding the slot until someone restored it would wedge the task.
- **A session that fails to load keeps its slot while it can come back.** If the daemon restarts and cannot rebuild a session, the agent may still be running — so its run keeps its slot rather than quietly freeing one, and `af sessions kill` on the broken session releases it. A restart-lost off-box session (docker/ssh/sandbox/hook) is a partial exception: a non-archived off-box row is reloaded inert on every daemon restart, so when its reconstructed activity is terminal its slot frees on its own rather than wedging the cap (an ssh/sandbox row with a persisted runtime identity whose agent-server is still alive is an exception — the daemon rebinds it after the loader publishes it; see [backends](backends.md#host-requirements-credentials-and-restarts); otherwise the row stays inert). One with a pending handoff or account-swap obligation is still in flight, so it keeps the slot until that settles — `af sessions kill` on it releases it sooner. The log names the task and session when this happens.
- **The cap is scoped to the task and its repo**, keyed on the task id recorded on each session it spawns — not on a session-title prefix.
- **A parked task is healthy**, not failing: it logs quietly and never raises the delivery-failure alarm.

Pick the cap from what a run actually costs. If each event triggers an expensive post-worktree build, a low cap keeps the machine usable; if runs are cheap, leave it unlimited and let `watcher_events_per_minute` be the only bound.

## Delivering as mail

A mailed run stores the rendered prompt as one af mail message — from `task:<id>`,
subject the task's name — and lets the session read it when it is ready, instead of
typing it into the composer and pressing Enter whatever the agent is doing:

```bash
af tasks add --name "Nightly review" --cron "0 2 * * *" --target-session captain \
  --prompt "Review yesterday's merged PRs and file issues for regressions"
```

**Mail is the default for a target that can read it and be woken.** A task with no
`deliver` set — including every task written before the field existed — resolves at each
run. The agent is the one the session's launch command really starts, with
`program_overrides` applied: an override that points `claude` at another agent counts as
that agent, and a session whose running agent and relaunch command disagree is typed into.

| Target | What the run does |
|---|---|
| A session on this machine running claude | Mailed, then woken as below |
| A session on another machine (sandbox, hook, ssh) running claude, whose agent-server reports its input box (this release or later) and that holds a live af callback | Mailed, then woken as below. If it is idle-paused when the task fires it is typed into, which resumes it |
| Any other session on another machine (an older agent-server, docker, no af callback) | Typed into, as before: the wake reads the pane's cursor, which af reads off this machine only through an agent-server that reports it. An explicit `mail` still reaches one that holds a live af callback |
| A session running codex | Typed into, as before, for now: af has not yet proven it can wake codex in every theme and state. An explicit `mail` still reaches it |
| A session running gemini, aider, amp, opencode or devin | Typed into, as before. af cannot prove these composers empty (gemini's empty composer reads as a draft; the others have no captured composer), so the wake line could never be typed and the mail would wait for the 30-minute flag |
| A session running any other program (a custom command) | Typed into |
| A missing target | Auto-created with the prompt, as before. A freshly started agent's composer shows a hint af cannot prove empty in every theme (Claude's light themes and `NO_COLOR` draw it undimmed), so a session created without its prompt could wait forever for the nudge. Later runs to the session it created follow the rows above |
| A title that cannot own a mailbox (`human`, a group, a `task:` address) | Typed into |
| A rendered prompt over af mail's 64 KiB body limit | Typed into |
| Lost, Dead, Archived or being deleted | Refused exactly as prompt mode refuses it, and counted toward `target-lost` |
| No `target_session` | Unchanged: a new session per run, started with the prompt |

**The way back is `--deliver prompt`.** To keep a task typing its prompt into the target
on every run, as it did before this default, run
`af tasks update <id-or-name> --deliver prompt` (or pick "Type into the session" in the task
form). The choice is stored, so later changes to the default do not move the task. Releases
v1.0.388–v1.0.392 stored that choice as no choice. On upgrade, af restores `prompt` once for
every task whose audit trail shows a person switching it from mail back to typing. A task
added with `--deliver prompt` on those releases left no trace, so set it again.

`--deliver mail` or `--deliver prompt` fixes the mode for every run instead. An explicit
`mail` works for any agent: a target that cannot be woken keeps the mail and is flagged
after 30 minutes, as below. An explicit `mail` to a session that cannot call back is
refused with the reason: `tasks add` and `tasks update` refuse it when the target exists,
and a run refuses to store it (`errored: task mail not stored … cannot read af mail`). A
missing target that would be created off this machine is refused the same way, before
anything is created.

- **Nothing is typed into a busy session.** The mail is stored whatever the target is
  doing — working, attached in a TUI, or parked at a usage limit — and the run records
  `mailed`. A target that prompt mode would refuse as not live (Lost, Dead, Archived,
  or being deleted) is refused the same way: nothing is stored, the run fails with the
  same message, and three refusals in a row mark the task `target-lost` with the same
  backoff.
- **The wake.** On each status poll the daemon checks sessions with unread task mail.
  When a session is idle, not at a usage limit, has no TUI attached or focused on it,
  is not waiting on you in its pane (a held launch dialog or its own attention request),
  and its composer is provably empty, the daemon types
  one fixed line: `You have N new af messages. Run: af mail check`. It never types a
  message body, and one line covers all the unread mail. Claude's dim ghost text — the
  prompt it suggests after a turn, or a fresh session's `Try "…"` hint — counts as an
  empty composer; anything typed is a draft and holds the nudge. If any check fails,
  nothing is typed and a later poll looks again. A nudge held for 5 minutes is logged
  with its reason, and logged again only if the reason changes, at most once every 10
  minutes. Mail already nudged is not nudged again — not after
  a daemon restart either — and new mail can nudge again. An open `af ask` question does
  not hold the nudge: the agent keeps working while it waits, and the nudge neither
  answers nor clears the question.
- **Mail from the default also reaches undimmed ghost text.** Claude's light themes and
  `NO_COLOR` draw the `Try "…"` hint and the post-turn suggestion like ordinary text, so
  for mail the default stored, the daemon also reads the pane cursor, from the same
  capture as the text and again just before it types. Claude parks the cursor at the
  start of the input under ghost text, and typing leaves it at the end of what was typed:
  - text with the cursor **at the start of the input** is nudged. If it was a draft whose
    cursor a person moved back to the start, the nudge line lands in front of it, as a
    typed task's prompt does today;
  - text with the cursor **anywhere past the start** is a person's draft, and the mail
    waits for it;
  - a pane where af finds no input row, or a cursor outside it, holds the mail with its own
    reason in the log and the needs-you flag ("af cannot read its input box"), never
    "holds text".

  Mail from an explicit `mail` keeps the stricter rule: only a provably empty composer is
  nudged.
- **A draft left in the box holds the run.** A typed task used to clear whatever was in
  the target's input and type its prompt, so a half-written message was erased. Mail from
  the default waits for it instead: the run is stored, needs-you is raised after 30
  minutes naming the draft, and the nudge goes once the draft is sent or cleared — so a
  draft left overnight holds a nightly task until morning. For a task that must run
  regardless, use `--deliver prompt`.
- **Unread mail raises needs-you.** If task mail is still unread 30 minutes after its
  nudge — or 30 minutes after it arrived, when no nudge was possible — the session is
  flagged as needing you, once per batch. When the nudge never went out, the flag says
  why — for example, that the session's input box holds a draft. The flag clears when the mail is handled
  (`af mail check`) or you dismiss it, and the agent working does not clear it. A session
  parked at a usage limit is already flagged and is not flagged twice. The flag never
  replaces another needs-you request: while a question is open the batch waits unflagged
  and is raised once the question is answered, and a question asked while the flag is up
  takes it over and hands it back when answered. There is no repeating nudge.
- **An idle-paused sandbox** (`remote_hooks` pause) is woken once per batch of new task
  mail, in the background, through the same resume a typed prompt runs; once awake it is
  nudged as above. A wake that fails is not retried on every poll — only newer mail (or a
  daemon restart) wakes again — and the 30-minute flag covers mail that never gets read.
- **A missing target with an explicit `mail`** is still auto-created, but with no initial
  prompt: the mail is stored for it and the wake reaches it once its agent is idle and its
  composer reads empty. With no stored choice the target is created with the prompt
  instead (see the table).
- **Refusals fail the run visibly.** A rendered prompt over af mail's 64 KiB body limit,
  or a mailbox at its 10,000-unhandled-message cap, stores nothing and records
  `errored: task mail not stored …`. A watch event refused this way stays in the durable
  replay queue rather than being dropped. `af doctor` warns under **Automations** once a
  mailbox reaches 8,000 unhandled messages (80 % of the cap), naming the mailbox, its
  project and its count. The mailbox's owner clears it with `af mail check` (`--limit N`
  reads it in batches): a session from inside itself (restored first if it is archived),
  the `human` mailbox from a terminal outside any session in that project. A killed
  session's mailbox is left out, since mail to it is refused already. `af doctor --fix`
  has nothing to do, because only the recipient can mark its mail handled.
- A watch burst stores one message per line, and one nudge covers the batch.
- **Agent mail wakes too, but never flags.** A direct `af mail send --to <title>` of type
  `message`, `question`, `answer`, `done`, `failed` or `blocked` to one session takes the
  same nudge, to the same sessions the default mails (the table above), and never resumes
  a paused sandbox. It always takes the strict composer rule: any text in the box holds it, even
  with the cursor at the input start, because agent mail typed nothing before and must
  never land in front of a draft (Claude's dim suggestion text still counts as empty). A
  held nudge is tried again every 30 seconds. Mail to any other session
  waits for its `af mail check`, as before. It waits until the recipient's newest such
  message is a minute old, so a burst becomes one line, and a recipient gets at most one
  agent-mail nudge per 10 minutes (the limit is kept in memory, so a daemon restart can
  allow one extra nudge); `done`, `failed` and `blocked` skip that limit, but
  not the minute, and only once per recipient per 10 minutes, so two sessions answering
  `done` to each other cannot loop. `status` mail, group sends (`@idle`, `@program:<name>`), mail to
  `human` and mail a session sends itself never wake anyone, and
  `af mail send --no-wake` leaves one message out. Two limits keep a backlog quiet:
  agent mail more than an hour old never wakes anyone (so an upgrade or a long daemon
  outage does not wake every idle session for old mail), and a session with more than
  50 unhandled messages is never woken for agent mail (it evidently reads with
  `af mail list`, which marks nothing handled, and `af mail check` would hand it every
  unread body at once). A session with a large backlog should clear it with
  `af mail check --limit 50`, repeated, before it is made the target of a task: a task
  nudge's `af mail check` returns every unhandled message. The age limit also means a recipient busy for more than an
  hour is not woken, once idle, for the mail that arrived while it worked; it finds that
  mail at its next check. A question sent to a session with `af ask` is mail of type
  `question` and wakes it the same way; `af ask` has no `--no-wake`. The daemon's "session <title>
  ended without reporting" notice, mailed to the session that dispatched work when the
  worker ends holding an open dispatch, is a `failed` and wakes the dispatcher the same way;
  its "idle without reporting done" notice is `status` and does not. Agent mail never raises needs-you,
  and its held nudges are not logged; only task mail does either. A task nudge covers
  the agent mail waiting beside it.
- **Off-box sessions** with a live callback take the same guarded send and the same composer
  check, which reads the pane and its cursor through the session's agent-server in one
  read (an older agent-server reports the text alone, which only an explicit `mail` relies
  on). When that read fails or cannot prove the composer empty, nothing is typed, the mail
  stays stored, and task mail flags the session after 30 minutes. A read is given 5 seconds
  and the nudge's send 20 seconds (a normal confirmed send takes a few). A read or send that
  fails or times out holds that sandbox for 30 seconds, with no call to it in between; a send
  that timed out may still have typed the line, so it counts as sent and is never retyped.
  The pump visits sessions one at a time, so a sandbox that stops answering delays the
  nudges after it by at most about 30 seconds (two reads and one send), once per 30 seconds.
  The guard judges a frame read in the sandbox a moment before the line is typed: a person
  attached to the sandbox's own tmux, outside af, could start a draft in that gap.
  The read is not activity: it never resets a sandbox's idle-pause window and never
  resumes a paused one. Task mail, explicit or default, resumes an idle-paused sandbox
  once per batch of new mail, so mail that waited past a pause still arrives; agent mail
  never does, and waits until something else resumes it.

`--deliver prompt` on `update` switches to typing, and `--deliver ""` returns a task to the
default. A task with an explicit `mail` is not allowed to lose its target:
`--target-session ""` on it is refused until you also pass another `--deliver`. The mode
shows in `af tasks get/list` as `deliver` (absent means the default), in `af tasks show`
as the Delivery row, and as the Deliver row (TUI) and the Delivery picker (web) of the
task form, where `default` is the first choice.

**Mixed versions.** An `af` client refuses `--deliver mail` against a daemon that predates
the field, rather than let it drop the mode and keep typing, and refuses `--deliver prompt`
against a daemon that predates this default, which would store it as no choice and mail
the task once upgraded. A task added with no `--deliver` is accepted by any daemon: an
older one keeps typing into its target until it is upgraded, and from then on the task
follows the default, like every existing task.

## What happens to a run's session

A task with no `target_session` creates **a new session per run**. Until `on_complete`
existed, af had no policy for what became of it: the run finished, the agent went idle,
and the session then held its tmux session and its git worktree indefinitely. A daily
cron task leaked one session a day, forever, and the only thing standing between a
schedule and unbounded growth was a line of prose in the prompt asking the agent to
archive itself — which nothing enforced and `af tasks list` could not show.

`on_complete` moves that decision onto the task, where it is declared once and visible:

```bash
af tasks add --name "Docs drift audit" --prompt "Audit the docs" \
  --cron "17 6 * * *" --on-complete kill
```

| Value | What happens when the run finishes |
|---|---|
| `keep` | Nothing. The session stays live and idle. **The default**, and exactly what every task did before this field existed |
| `archive` | The session is archived — inert and restorable, and it keeps its full worktree |
| `kill` | The session is permanently deleted, reclaiming its worktree and pruning the branch it owned |

In the TUI Tasks pane the same three verbs are the **On done** row of the task form,
between Target and Path. It shows what an existing task already declares, so a task set
to `kill` is legible before you edit it rather than only from `af tasks get`. On a task
with a `target_session` the row states why there is nothing to choose instead of
offering a picker: that pair is refused (see [Task fields](#task-fields)), so a form that let
you assemble it would turn a save into an error about a combination it offered.

**Choosing between `archive` and `kill` is the real decision, and af does not make it
for you.** Archiving is restorable, but an archived worktree is retained whole —
gitignored build output included. `af sessions prune` reclaims archives older than a
cutoff, but it refuses any worktree still holding uncommitted or ignored files, since
those may be the only copy of that output — so a daily task set to `archive` trades a
session leak for a disk one that only cleanup or a commit clears (the
[archive cleanup hook](configuration.md#archive-cleanup-hook) can run that cleanup on a schedule). Killing
reclaims that space and prunes the session's own branch, which is the right trade when
the run's output already lives somewhere durable: a pushed branch, or a merged PR. A run
you might need to read afterwards wants `archive`; a run whose result is already in git
usually wants `kill`.

That is why the default is `keep` rather than either verb — af will not silently reap a
session, and an existing task's behavior does not change when you upgrade.

How it behaves:

- **It fires on the run's completion edge**, the same moment `max_concurrent_runs`
  releases a slot: the agent has gone idle and the session is sitting healthy. It is not
  a background sweep over old sessions, which matters because "a task session whose run
  has finished" stays true forever — including for a session you have since adopted and
  are working in yourself. The completion edge fires once; if a restart drops a
  teardown mid-flight, the next daemon generation re-drives only the obligation the
  edge already filed — never a sweep that reconsiders completed sessions.
- **A session you took over is yours.** If you prompt a finished run's session, the work
  is not the task's, and no policy applies to it.
- **A session created outside a task is never touched**, whatever the tasks in that
  project declare.
- **A failed teardown leaves the session in place** and logs. The run itself already
  succeeded, so a failure to reap never marks the run failed; finish it by hand with
  `af sessions archive`/`kill` if you want to.
- **If the policy cannot be read** — an unreadable task store, or a task deleted since
  the run started — the session is kept. Removing a task does not retroactively
  authorize destroying the work its runs produced.
- **A session the daemon is unsure about is kept.** A create whose startup outcome was
  never established is deliberately retained so you can inspect the workspace it may have
  left behind; that is not a completed run and is never reaped.

Not covered here: pruning worktrees that are *already* archived (#2573), and the
`--keep-runs N` / idle-TTL shapes floated on #2595. Both need a standing sweep over
sessions whose runs have ended, which is exactly the shape that can reap a session
someone has adopted; `on_complete` is edge-triggered and cannot.

### Watch-task status

The TUI Tasks pane shows each watch task's supervision state, derived from the persisted fields:

- **watching** — enabled, script supervised by the daemon
- **stopped** — script exited 0 (or the task is disabled)
- **errored** — crash-loop breaker tripped (`last_run_status` reads `errored: gave up after N failures in W (last: <exit>): <newest output line>`), or arming refused the task because its target relationship is unsafe (e.g. the target session is archived). The full `last_run_status`, shown on the row's detail line, says which; for a crash loop, check `~/.agent-factory/logs/task-<id>.log`. A stale `errored`/`stopped` clears to `started` once a re-armed run stays alive for a full crash window — up to 10 minutes after a healthy re-arm, by design

## Debugging a task

Start with the id returned by add (replace `<id>` below):

```bash
af tasks show <id>
af tasks list --all
```

`show` gives the trigger, project, last run, live arming state, next cron run,
and audit trail. `list --all` locates a task bound to another project; use
`af tasks show <id> --repo /path/to/repo` to inspect it locally. An enabled task
with `not-armed` cannot fire; unknown arming means no daemon reported a verdict.
Check the audit trail for a disable or retime before interpreting overdue runs.

For a cron task, `af tasks trigger <id>` exercises delivery immediately without
waiting for the next scheduled occurrence. Watch tasks need an actual stdout
line; manual trigger is refused. Check their stderr in
`~/.agent-factory/logs/task-<id>.log` (or `logs/task-<id>.log` under your custom
AF home), especially after a stopped or errored watcher. After fixing a script,
`af tasks restart <id>` re-arms that enabled watcher.

Search the daemon's `agent-factory.log` for the task id. With
`AGENT_FACTORY_HOME` set, the log is in that directory; otherwise it is under
the OS user config directory's `agent-factory` folder (`~/.config/agent-factory`
on Linux, subject to `XDG_CONFIG_HOME`). The message bodies include:

```text
task <id> started successfully as instance "<title>"
task <id> delivered prompt to target session "captain" (sent)   # or (sent-unverified) / (sent-unconfirmed)
task <id> parked at a usage limit as instance "<title>"; waiting for the limit window to reset
scheduled task <id> failed to run: <reason>
```

The last line reports a cron delivery failure; watch stderr and the daemon log
explain watch failures and queued deliveries. A successful startup or delivery
proves the task fired, not that the agent completed its work. A parked run needs
the [usage-limit recovery path](usage-limits.md#task-runs-park-dont-fail).
The following section explains the health fields in more detail.

## Is it actually firing?

`enabled: true` is a claim about this instant, not about whether the task is running. Two enabled hourly tasks once went dark for 18 days on a healthy daemon and every surface still reported them healthy: their `last_run_status` said `started`, because the last run really did start — 18 days earlier — and the one place that showed a next-fire time recomputed it from `cron_expr`, so the rail cheerfully rendered `next 04:20 · last Aug 14 14:20` and left the subtraction to the reader (#3623).

Three things answer it now, and none of them adds a field to `tasks.json`.

**Overdue is derived.** Every read compares a cron task's `last_run_at` against its own schedule. The task is overdue when its most recent scheduled occurrence is more than one **slack window** later than that last run, where the slack is one full period of its own schedule (or five minutes, whichever is larger). One period is the only lateness indistinguishable from ordinary operation — an hourly task whose last run was 59 minutes ago simply has not reached its next occurrence — so a daily task is owed a day and a per-minute watchdog is owed five minutes. A task that has never run measures from `created_at`, which is what catches one created and then never armed.

Lateness is measured from the **latest** of the last run, the last time the schedule the task is on *began*, and (for a task that has never run) its creation. The schedule begins when the task is enabled or when its `cron_expr` changes — both are a fresh start, exactly as a first run is. Without that rule a task deliberately paused and switched back on would report every occurrence it missed while intentionally off (#3623's own tasks, disabled 2026-08-14 and re-enabled 2026-09-01, would have read `overdue · missed 432` from the moment they came back until their next fire), and a daily task retimed to run every minute would immediately claim a day of per-minute misses that happened before that schedule existed. An ordinary edit — the prompt, the target session, the program — restarts nothing.

Those times come from the audit trail below, so they are bounded too: a restart old enough to have fallen out of the window leaves the reference at the last run, which can only make the verdict more eager, never hide a task that has genuinely stopped.

A record with **none** of those — no last run, no creation time, no trail — is reported as `unassessable` rather than healthy. Every create is stamped, so only a hand-edited row can get there, but "on schedule" would be a clean bill for a task that may never have fired. The same verdict covers a reference the schedule cannot be evaluated against, which a long-gap expression reaches (see below). `af doctor` treats both as unknowns: named in the row, never an alarm, and the rail marks the row `[?]`.

A task **the scheduler cannot fire** is reported in its own right, as `unschedulable`. That covers three shapes, classified once in `task.UnschedulableReason` so every surface words the same verdict: a record enabled with **no trigger at all**, an expression that **does not parse**, and one that parses but **matches no date** within the scheduler's five-year search horizon — `0 0 31 2 *` is February 31st, which it happily arms with a next-fire time of never. Nothing is ever late because nothing was ever due, so the rail marks the row `[!]` (its detail reads `No upcoming run`, or `Invalid cron expression` when it does not parse, where the verdict fits the column), and `af tasks show` and the `af doctor` row say so instead of reporting health. It is derived from the record, so a box whose daemon is down gets the verdict too. `af tasks add --cron` and `af tasks update --cron` catch the last shape as you type it: the task is still saved and stdout still carries the same JSON, but one warning line on stderr says the expression matches no date and to fix it with `af tasks update <id> --cron`.

The verdict is deliberately a claim about the **scheduler**, not about the calendar: the scheduler is what will or will not run the task, and it consults the same horizon. `0 0 29 2 *` asked in 2096 finds no match before 2104 — 2100 is not a leap year — so the daemon will not fire it during that window even though the calendar eventually would. "Cannot be scheduled" is true and actionable in both cases; "can never fire" would be false in the second.

Watch tasks are never overdue: they fire when their command emits a line, which may legitimately be never. Neither is a disabled task — whether disabling it was *intended* is what the audit trail answers.

**`next_run_at` comes from the live scheduler entry.** Present when the daemon has the task armed, absent when it does not. An enabled task with `arming: "not-armed"` is **enabled but not armed**: it will not fire at all until that is fixed (check the daemon log for an arming refusal, then `af daemon restart`). When no daemon answers, `arming` is absent — nothing observed it — and no surface reports that as "not armed".

**A next run more than 60 days out is flagged.** Cron has no year field, so a dated expression such as `0 7 21 9 *` re-arms for the same date next year after it fires; the TUI and web task lists show such a run as `next 2027-09-21 (in 11 months)`, `af tasks show` appends `· in 11 months` to its next-run row, and `af tasks list`/`get` set `next_run_far: true` — disable the task if the re-arm was not intended.

**Every mutation leaves a line.** `audit` records who created, updated, enabled, disabled, or manually triggered the task, when, and which fields moved, bounded to the last 20 entries. A `triggered` entry names the surface that asked for an off-schedule fire — `af tasks trigger`, the TUI's run-now, or the web's — while cron and watch fires, not being actor actions, write nothing. `triggered` entries are routine fires rather than configuration history, so when the trail overflows they are evicted first: no number of manual triggers can push the `created` entry or an edit out of the window. The store writes it inside the same locked operation that commits the change, diffed against the record actually replaced, so it cannot describe a change that did not happen.

```bash
af tasks show <id-or-name>      # trigger, arming, next run, overdue verdict, audit trail
af tasks list | jq '.[] | select(.overdue)'   # --json wraps this in {data,error}: use .data[]
af doctor                       # WARN row naming overdue and unarmed tasks
```

`af doctor` raises one row under **Automations**: `N enabled tasks have not fired on schedule; oldest missed <time> — <id> "<name>" (missed N)`, plus any task that is enabled but not armed, plus any whose expression the scheduler cannot fire. It exits non-zero on those, so a health probe on a box nobody watches catches a task that quietly stopped. Tasks whose health could not be established are named in the row but never raise an alarm, and only cron tasks are counted as "firing on schedule" — a watch task has no schedule, so an armed watcher proves its process is supervised and nothing more.

In the TUI, an automation that has stopped firing — or whose expression the scheduler cannot fire — carries a static `[!]` in place of its enabled tick, and its expanded row leads with the reason (`overdue · missed N`, or `Invalid cron expression`) where the reason fits the column. One whose health could not be established carries `[?]` and reads `Health unknown`: an unknown is not a failure, so it is marked but never counted as one.

## Daemon lifecycle

The daemon is the single scheduler host: it evaluates cron expressions and supervises watch scripts.

- On the default local target, every `af` invocation ensures the daemon is running whenever an enabled task exists, and the daemon keeps running after the TUI exits. Remote-targeted task and TUI operations never start a local daemon for scheduling — the target owns the schedule (see [remote daemons](cli.md#remote-daemons)). `af upgrade` is client-local and still restarts this machine's daemon by default.
- To keep tasks firing across **reboots** without opening `af`, register the user-level autostart unit (a systemd user service on Linux, a launchd agent on macOS):

```bash
af daemon install      # register autostart at login
af daemon uninstall    # remove it (the daemon still starts on demand)
```

- Task edits made through `af tasks` or the TUI go through the daemon: writes persist and the daemon re-arms its schedules in one RPC. The write lands first; if the schedule refresh fails, the edit is already committed and the daemon reports the post-commit failure rather than rolling it back. The daemon is the sole task writer; the TUI sends field-level patches (`UpdateTask(id, patch)`) so a single-field edit cannot clobber a concurrent edit another client made to a different field (#1700).

## Migration notes

Versions before #791 installed one systemd timer / launchd plist **per task** (`agent-factory-task-*`, `agent-factory-sched-*` units). That conversion layer is gone:

- The daemon evaluates cron expressions directly; the autostart unit registered by `af daemon install` is the only OS-level unit left.
- On first start, the daemon **sweeps** any leftover per-task units from older versions (disabled, deleted, logged) so tasks cannot double-fire.
- `tasks.json` is unchanged — existing tasks work as-is, and the new `watch_cmd` / `target_session` / `max_concurrent_runs` fields are optional extensions.

## CLI quick reference

```bash
af tasks list [--all]
af tasks add --name <n> --prompt <p> --cron "0 9 * * *" [--target-session <title> [--deliver mail|prompt]] [--on-complete keep|archive|kill] [--host <name>] [--program <agent>]
af tasks add --name <n> --watch-cmd <cmd> [--prompt "… {{line}} …"] [--target-session <title> [--deliver mail|prompt]] [--max-concurrent-runs <n>] [--on-complete keep|archive|kill] [--host <name>]
af tasks get <id-or-name>
af tasks show <id-or-name>     # human-readable: schedule health and audit trail
af tasks update <id-or-name> [--cron …|--watch-cmd …] [--prompt …|--prompt-file <path>] [--target-session …] [--deliver mail|prompt] [--max-concurrent-runs <n>] [--on-complete keep|archive|kill] [--host <name>|--host ""] [--project-path <repo>] [--program <agent>] [--enabled true|false]
af tasks restart <id-or-name>  # enabled watch tasks only; reloads an edited script
af tasks trigger <id-or-name>  # cron tasks only
af tasks remove <id-or-name>
```

`--host <name>` places every session the task creates (including a missing `--target-session`) on a host from your global `hosts` list, over ssh. A name that is not in the list is refused when you add or update the task, with the same message `af sessions create --host` gives; `--host ""` on `update` clears it. The same flag exists on `af sessions send-prompt --create`, where it applies only to a session that call creates.

**Tasks do not follow `default_backend`.** A session a task creates — per run, or a missing `--target-session` — runs on the task's `--host`, else the repo's checked-in `backend`, else locally, whatever [`default_backend`](configuration.md) says. That keeps every existing task where it was when the key is set later. To run a task's sessions off this machine, give it `--host`, or set `backend` in the repo's config. (`af sessions send-prompt --create` is a create you run yourself, so it does follow `default_backend`.)

`<id-or-name>` accepts a task's id or its exact name. An id match always wins — a name that collides with another task's id still resolves to the id — while a name resolves only when exactly one task in scope carries it: several in-scope matches are refused with their ids listed, so a shared name can never act on a task at random.

Every subcommand is scoped to one project — the current directory's, or the one `--repo` names — so `tasks list` shows this project's tasks (`--all` spans every project) and an id or name belonging to another project is refused rather than acted on. `tasks add` binds the task to the resolved project and reports it as `project_path`. On `tasks update`, `--repo` authorizes the task in its current project while `--project-path` moves it to a new project and working directory. See [Project scoping](cli.md#project-scoping) for the full contract.

On `update`, setting one trigger clears the other (switching watch→cron requires a prompt when the resulting cron task is enabled). `--target-session ""` explicitly reverts to create-per-run; omitting the flag leaves it untouched. `--max-concurrent-runs 0` explicitly reverts to unlimited; omitting the flag leaves the current cap untouched. `--on-complete keep` explicitly reverts to leaving sessions in place; omitting the flag leaves the current policy untouched. `--deliver prompt` explicitly reverts to typing; omitting the flag leaves the mode untouched. `--program` accepts the same agent enum as `tasks add`; omitting it keeps the task's current program.

## Examples

See `examples/tasks/` for runnable watch-script skeletons: a log tailer (`log-tail.sh`) and a GitHub issue poller (`gh-issue-poll.sh`).
