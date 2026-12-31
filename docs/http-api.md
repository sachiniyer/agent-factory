# The HTTP API

For anyone integrating with the daemon over HTTP rather than the CLI. After this
page you will know the transport and socket path, how requests are authenticated,
the response envelope every endpoint uses, and where the generated endpoint table
lives.

The Agent Factory daemon exposes a small JSON API — a 1:1 mirror of the session
and task operations the `af` CLI performs — over a **local Unix socket**. It is
the same daemon core (`#960` single-writer model) the TUI and `af sessions` /
`af tasks` commands already drive, reached over HTTP instead of the internal
`net/rpc` control socket, so the two surfaces can never diverge.

This page is a hand-written guide to the transport, auth, and envelope; the
enumerated endpoint table is generated from the route catalog (see
[HTTP API reference](reference/api.md)). There is deliberately **no
OpenAPI/Swagger document** in v1. To discover the surface from the command line
without reading this file, run:

```bash
af api          # human-readable catalog: socket path, auth model, every endpoint + a curl example
af api --json   # the same catalog as JSON, wrapped in the shared {data,error} envelope
```

`af api` is read-only and local: it prints the catalog and the resolved socket
path but never dials the socket or starts the daemon. Its catalog is derived
from the daemon's actual route table, so it always matches what the server
serves.

## Transport & socket path

The API is served over a dedicated Unix socket:

```
$AGENT_FACTORY_HOME/daemon-http.sock
```

`$AGENT_FACTORY_HOME` is where Agent Factory keeps its state. It resolves as:

1. the `AGENT_FACTORY_HOME` environment variable, if set (with a leading `~` /
   `~/` expanded); otherwise
2. the default config dir, `~/.agent-factory`.

So on a default install the socket is `~/.agent-factory/daemon-http.sock`. `af
api` prints the resolved path for your environment.

The socket is created when the daemon starts (on demand — a bare `af` launch
starts it, or via an autostart unit — see
[tasks.md](tasks.md#daemon-lifecycle)). If the socket does not exist, the daemon
is not running.

## Authentication

On this socket there is **no token**. Authentication is the filesystem:

- The socket is a **Unix domain socket**, reachable only from the local host —
  never the network.
- It is created with **`0600` permissions** (owner read/write only), so only
  the user who owns the daemon process can connect. Group and other have no
  access.

This matches the model of the daemon's internal control socket. It is a
single-user, local-only API by design: anyone who can read the socket already
runs as your user and could drive `af` directly, so no additional secret buys
anything. Do not proxy this socket to a network interface.

!!! note "Reaching the daemon from another machine"

    To drive the daemon from a **different host** — a remote TUI, or the
    browser web client — don't proxy this socket. SSH to the host and run `af`
    there, or expose the HTTP+token TCP listener to the network (it's on by
    default on loopback; point `network.listen_addr` at a routable host:port). The
    listener is plain HTTP — front it with a TLS-terminating proxy or a private
    network. Both are covered in [Remote daemon access](remote-http-auth.md).
    The TCP listener answers only requests whose `Host` names this daemon
    (`localhost`, loopback IPs, its own address, or a `network.allowed_hosts` entry) and
    refuses any other with `421 Misdirected Request` before routing — see
    [Host names the daemon answers to](remote-http-auth.md#host-names-the-daemon-answers-to).
    It also refuses any cross-site browser request, and any POST, PUT, PATCH or
    DELETE that does not send `Content-Type: application/json` (even with no
    body) — see [Cross-site browser
    requests](remote-http-auth.md#cross-site-browser-requests-are-refused).
    The Unix socket has neither check: a browser cannot reach it, and the
    `curl --unix-socket … -d` examples below keep working.

## Response envelope

Every response — success or failure, on every endpoint — is the same
`{data, error}` JSON envelope shape the CLI's `--json` flag emits. HTTP
errors additionally carry the daemon outcome markers described below.

A **success** carries the payload under `data` with `error: null`:

```json
{
  "data": { "ok": true },
  "error": null
}
```

A **failure** sets `data: null` and populates `error.message`:

```json
{
  "data": null,
  "error": {
    "message": "agent-factory daemon is starting (restoring sessions); retry shortly",
    "daemon_rejected": true
  }
}
```

Both members always serialize (no `omitempty`), so a consumer can branch on
`error === null` without a presence check. Every response sets
`Content-Type: application/json`.

Ordinary errors emitted by the daemon's HTTP handler include
`error.daemon_rejected: true`, an optional boolean identifying a daemon
rejection. Only the boolean `true` counts; strings and other truthy values do not. A JSON `error` body or a `500`/`503` status alone does not establish
that provenance: a reverse proxy may return its own error after forwarding a
mutation that the daemon accepted. Clients must treat an unmarked `5xx`, a lost
reply, or an unfamiliar error envelope as an uncertain outcome, check the
session's state, and avoid automatically retrying the mutation. The web client
also treats `502` and `504` as uncertain even if a marker is present, since the
daemon does not emit those gateway statuses. The marker is a
protocol convention, not authentication against a proxy that deliberately copies
it.

`error.code: "proposal_conflict"` is the one failure that also carries `data`:
a `409` from `SaveProposalDoc` puts the three versions of the doc there so the
editor can show the conflict. Every other failure keeps `data: null`.

`error.code: "mutation_committed"` is the existing, separate outcome marker for a
mutation that reached durable storage before a follow-up failed. It takes
precedence over `daemon_rejected` if both occur: surface the detail without
retrying the completed mutation. The daemon omits `daemon_rejected` from these
committed-outcome envelopes. CLI `--json` ordinary errors retain their existing
shape without the HTTP provenance marker.

`error.code: "project_rebound"` (status `409`, with `daemon_rejected: true`) is
the refusal both rebind routes give a compare-and-set rebind — see
[Rebinding a project](#rebinding-a-project). Nothing was written, so it is a
definitive refusal, not an uncertain outcome.

`error.code: "daemon_restarting"` (status `503`, with `daemon_rejected: true`)
says the daemon refused the request without running it because it is
restarting: whoever stopped it starts its successor (`af upgrade`, `af daemon
restart`, `af daemon adopt`, the CLI auto-update, or a `systemctl --user
restart` of its unit).
Retry the request, and it reaches the successor. Classify the refusal by its
code, never by `error.message`, whose wording may change.

`error.code: "mail_refusal"` and `error.code: "mail_unhandled_cap"` (always
with `daemon_rejected: true`) are the mail routes' refusal categories — the
same classes `af mail`'s exit codes map: `mail_unhandled_cap` is a full
recipient mailbox (status `507`): one recipient of the message already holds
10,000 messages it has not handled. Only that mailbox's mail is refused, and
the message names it; the recipient makes room by running `af mail check`.
Every other `mailError` is
`mail_refusal`. A sandbox credential's response scrub may replace
`error.message`, so the code — not the text — is the contract a remote
caller classifies by.

## Status codes

| Status | Meaning |
|--------|---------|
| `200 OK` | Success. `data` holds the response payload; `error` is `null`. |
| `400 Bad Request` | The request body was not valid JSON, or it carried a field this daemon does not recognize (see [Unknown fields](#unknown-fields)). |
| `404 Not Found` | Unknown route (e.g. `POST /v1/Nope`), or an id-keyed tab RPC (`CloseTab`/`RenameTab`/`ReorderTab`) whose `tab_id` was resolved against the roster but vanished before the mutation committed (a concurrent close won the race); `error.code` is `tab_gone`. A `tab_id` that was never in the roster is a `500` — `resolveTabTarget` refuses to fall back to the name or index and returns a descriptive `error.message` instead. |
| `405 Method Not Allowed` | Wrong verb — RPC routes are POST-only; `/v1/health` is GET-only. |
| `409 Conflict` | `POST /v1/RebindProject` and `POST /v1/RebindProjectGuarded`: part of the request's expected pair no longer matches the project's record — `expected_root` against the recorded root, `expected_checkout_id` against the recorded checkout marker (which a same-path reclone or repair rotates) — because another rebind or re-clone landed first. `error.code` is `project_rebound`. See [Rebinding a project](#rebinding-a-project). |
| `409 Conflict` | `SaveProposalDoc`: the save conflicts with a newer edit and nothing was committed. `error.code` is `proposal_conflict`, and `data` is not `null` — it holds `{ours, theirs, base, head}` (see `docs/dev/proposals/proposal-mode/api.md`). |
| `413 Request Entity Too Large` | The body exceeded the 16 MiB cap. The request is **rejected, never truncated-then-processed** — the daemon is never reached. |
| `503 Service Unavailable` | The daemon refused the request without running it, because of where it is in its lifecycle. A daemon that is starting, validating an upgrade, handing off to one, or restarting (`error.code` is `daemon_restarting`) refuses only for a moment, so retry. A daemon shutting down for good answers "agent-factory daemon is shutting down; retry after it restarts": retry once a daemon is running again. |
| `500 Internal Server Error` | The handler ran but returned an error (validation failure, not-found session, a disabled task refused by `TriggerTask`, etc.). `error.message` carries the detail. |

The status maps the *transport* outcome; a business-logic failure (e.g. "session
not found") is a `500` with a descriptive `error.message`, not a bare status.

## Unknown fields

How the daemon treats a request field it does not recognize depends on whether the
request identifies itself as an af client, because the same unknown field means
opposite things to the two kinds of caller.

**Hand-authored requests** (curl, `af api`, your own scripts) are decoded
**strictly**: an unrecognized key is a `400`. This is deliberate. An unknown key is
almost always a typo, and dropping it silently can *widen* what an RPC does — a
typo'd `repo_idd` leaves `repo_id` empty, which turns a one-repo `Snapshot` into an
all-repo `Snapshot`. Failing loudly is the safer answer:

```console
$ curl --unix-socket ~/.agent-factory/daemon-http.sock \
    -X POST http://af/v1/Snapshot -d '{"repo_idd":"typo"}'
{"data":null,"error":{"message":"malformed JSON request body: json: unknown field \"repo_idd\"","daemon_rejected":true}}
```

**Requests carrying the `X-AF-Client-Version` header** — which the `af` TUI and CLI
send automatically — are decoded **leniently**: unrecognized keys are ignored. The
daemon is upgraded independently of its clients, so a client newer than the daemon
legitimately sends fields the daemon has never heard of. Fields are additive and
never renamed, so ignoring an unknown one is always safe, whereas rejecting it
would turn every version skew into a hard failure.

The bundled web UI sends the header too and is decoded leniently. Its service
worker and an already-open tab can outlive a daemon restart, so
`RestoreSession.expected_daemon_boot_id` is sent only after a Snapshot supplies a
`boot_id`; a current daemon refuses a mismatch before restore admission, while a
legacy Snapshot keeps the older request shape.

Setting the header by hand is supported but simply opts you out of typo checking —
it is not an authentication or trust boundary.

Note this lenient decoding only exists in daemons that ship with it. If a **newer
client** talks to an **older daemon**, that daemon still rejects the newer field,
and af clients report it as a version skew:

```text
daemon is out of date and rejected the "tab_id" field this client sent —
restart it with `af daemon restart`
```

Restarting the daemon (so it matches the `af` binary on disk) is the fix.

## Warm-up behavior

The daemon binds its sockets **before** it finishes restoring sessions. During that window:

- `GET /v1/health` answers immediately (it is a pure liveness probe) — it does
  not wait for the restore.
- State-dependent routes (session and task RPCs) return an error envelope with
  the message `agent-factory daemon is starting (restoring sessions); retry
  shortly`. Treat it as **retryable**: the daemon is alive; the same request
  succeeds once the restore completes.

## Endpoints

The full, enumerated route table — every method, path, and request-body field —
is generated from the daemon's route catalog and lives in the
**[HTTP API reference](reference/api.md)**. It cannot drift from the server:
the same catalog backs the mux, the `af api` command, and that page. Request-body
fields are the JSON keys of each RPC request struct; a route with no listed
fields accepts an empty body (`-d '{}'` or no `-d` at all).

`GET /v1/health` is the one non-POST route: a liveness probe (alias for the
internal `Ping` RPC) that answers even while the daemon is restoring sessions,
with response `data` of `{ "ok": true }`.

### Rebinding a project

`POST /v1/RebindProject` moves a registered project's stable `id` to the
checkout at `path`. It accepts an optional observed pair — `expected_root`,
the root the caller last saw the project bound to, and `expected_checkout_id`,
the checkout marker behind it (the `root` and `checkout_id` from
`POST /v1/ListProjects`):

```bash
curl --unix-socket ~/.agent-factory/daemon-http.sock \
    -X POST http://af/v1/RebindProject -d '{"id":"prj_…","path":"/home/me/src/repo","expected_root":"/home/me/old/repo","expected_checkout_id":"chk_…"}'
```

With either expected field set, the rebind is a compare-and-set on the pair.
The daemon applies it only if the registry still records that root *and* that
checkout id when the registry lock is taken — the checkout half is what sees a
reclone or repair at the same path, which keeps the root spelling but mints a
new marker — so of two rebinds made from the same observed pair, exactly one
applies. The other gets `409` with `error.code: "project_rebound"`, and its
message names the root and checkout the project is bound to now. Re-read the
registry, show the user the current pair, and retry with it if they still want
the move. A request whose `path` is already the recorded root and whose
checkout still matches also succeeds, so a retried request that already landed
is not refused.

`expected_root` and `expected_checkout_id` are optional. A request that omits
both is applied whatever the project is bound to, so the last writer wins —
what clients written before the fields existed send, never refused for the
omission. The TUI and web client send the pair they displayed. `af projects
rebind` does not; it rebinds unconditionally, as before.

A daemon that predates the fields treats them like any unknown fields (see
[Unknown fields](#unknown-fields)). It rejects a hand-authored request with
`400`. For a request with `X-AF-Client-Version`, such as the TUI's, it ignores
them and applies the rebind without the check — which is why a guarded client
sends the pair to `POST /v1/RebindProjectGuarded` instead: that route exists
only on daemons that implement the precondition, so a daemon that predates it
answers its marked 404 and the client surfaces an upgrade refusal rather than
silently downgrading to last writer wins. The route is the capability check —
atomic with the mutation, where a `GET /v1/health` probe answered by one
daemon could never vouch for the sibling a proxy might route the mutation to.
`RebindProjectGuarded` refuses a request that omits both expected fields;
last-writer-wins stays on `POST /v1/RebindProject`.

**Not in the catalog.** The generated table is `af api`'s discovery surface — the
client-facing session and task RPCs — so the daemon serves several routes it does
not list. They fall into three groups:

- **Internal JSON-envelope RPCs**, same shape as the cataloged ones but deliberately
  unadvertised as public API: `POST /v1/Preview` (the TUI's render path),
  `POST /v1/PauseStatusPoll` and `POST /v1/ResumeStatusPoll` (attach coordination),
  `POST /v1/HandoffSessionV2` (the version-bound account-aware handoff transport),
  `POST /v1/WorkspaceFacts` (reads a session's workspace for kill
  confirmations: the off-box TUI's remote measurement of what a kill destroys,
  and the web client's local kept-branch lookup), `POST /v1/FollowClaudeConversation`
  (the report af's Claude `SessionStart` hook sends when a Claude session's agent
  tab starts or moves to a conversation; a sandbox credential reports only for its
  own session), and `POST /v1/GitCredential`
  (the push credential a sandbox session's own git credential helper asks for).
  `GitCredential` answers only a sandbox
  session's own callback credential, only on the dedicated sandbox callback
  endpoint, and only for that session's own origin on a host the operator opted in
  with `push_credentials` (or, for a `provision_cmd` hook sandbox, where the
  project opted in via `hook_credentials.push` — see
  [backends.md](backends.md#push-credentials-provision_cmd-hook-sandboxes));
  the operator's token, and a sandbox credential presented on the network
  listener, get a refusal. Every route a sandbox credential may
  call accepts it only through its own session's ssh forward to that endpoint: the
  same credential sent through another session's forward, or to a listener with no
  forward, is refused as unauthorized. The mail routes (`SendMail`, `CheckMail`,
  `ListMail`, `GetMail`, `FinishDispatch`) are in that credential's scope: the
  bound session IS the caller — `from` is always its title (a request `from` is
  refused), the mailbox read is always its own, and the project is always its
  own — the same rules a local session lives under, with nothing narrower.
  The question routes (`AskQuestion`, `GetQuestion`, `ListQuestions`,
  `AnswerQuestion`) follow the same rule: the bound session asks and answers as
  itself, so it can never answer a question to `human` (see
  [Questions](#questions-af-ask)). Five proposal routes (`AttachProposal`,
  `DetachProposal`, `ReadProposalDoc`, `PullProposalChanges`,
  `CheckpointProposal`) are in that scope for an off-box session's working copy
  of its proposal: the bound session attaches, reads only its attached
  proposal, pulls and checkpoints as itself, in its own project, and gets no
  daemon-host path back (see "Sandbox credential" in
  `docs/dev/proposals/proposal-mode/api.md`).
- **Non-RPC surfaces**, which speak something other than the envelope: the WebSocket
  planes `GET /v1/sessions/{id}/stream`, `GET /v1/sessions/{id}/stream-info` and
  `GET /v1/events`; the config-assistant trio on `/v1/config-assistant` and the
  account-login stream `GET /v1/account-login/stream` (bare-session PTY WebSockets
  that serve no Instance); `GET /v1/auth-info`, the tokenless probe that reports
  whether this peer must present a token (see
  [remote daemon access](remote-http-auth.md)); `GET /v1/preview-auth`, which gives a VS Code tab's `*.localhost` editor origin on the preview listener (an empty `origin` for any other tab, a web tab included, since #8960); `POST /v1/editor-origin`, which mints a session's editor-origin bootstrap URL for a remote viewer (see [Web UI](web.md#from-a-phone-or-another-machine)); `POST /v1/tab-origin?session=<id>&tab=<tab id>`, the same for one local web tab, which answers `409` with error code `port_pool_full` when every pool port belongs to a live tab; `GET /v1/tab-open?session=<id>&tab=<tab id>`, a web tab's Open link, which redirects (`303`) to the tab's port through a single-use bootstrap, to the shared `/v1/webtab/` address when there is no pool or the tab gets no port, or answers a short page when the pool is full (`409`) or the request did not come from the web UI (`403`: without fetch metadata it needs a `Referer` from the web UI's own address). A top-level page load the browser labels `cross-site` or `same-site` (WebKit's label for a modified click on the web UI's link) is the one cross-site request the guard lets through to this route, and it gets a static page whose link is the route again; it allocates nothing. When `?access_token=` is in the URL, no answer is a page: what would be one (that page, `403`, `409`, `503`, `400`) is a `303` to the web UI's session route (`/#/session/<id>`, or `/` without a valid id), so the token never stays in the address bar or history. A request without fetch metadata that does not carry the operator token gets no bootstrap: on an install that needs no token it is sent to the tab's plain port address, otherwise to the shared address; and the
  web-tab reverse proxy under `/v1/webtab/`.
- **The profiling endpoint**, `GET /v1/debug/pprof/{profile}`, when it is switched
  on. It is **off by default**, is served on **this socket only** and never on
  `network.listen_addr`, and returns the ordinary 404 unknown-route envelope while
  it is off. Its handlers are `net/http/pprof`'s, mounted with the same `GET`-only
  method qualification the stdlib uses. See
  [Profiling the daemon](dev/daemon-memory.md#profiling-the-daemon).

**Reading a session's screen.** `PreviewSession` takes
`{ "id": "<session-id>", "lines": <1-40> }` and returns `{ "text": "…" }`: the last
`lines` lines (default 40) of the session's agent tab as plain text. Escape sequences
and control characters other than newline and tab are removed, and trailing blank
rows are dropped. It is read only and sits behind the same authentication as every
other route; a scoped sandbox credential may call it for sessions inside its own
project, like the rest of its bounded surface. `id` is the session's
stable id (`id` in a `Snapshot` row); a title does not resolve. An unknown id, an
archived session, a session that is not running, and one being deleted are errors,
never empty text. For other tabs, scrollback, or raw escapes, use
`af sessions preview`.

**Response shapes.** These are not part of the generated request-field catalog,
so they are documented here. `CreateSession` returns `{ "instance": <session>, "backend_note"?: "…" }` — `backend_note` is present when the repo's checked-in `backend` overrode the caller's `default_backend`, and says where the session actually runs; `ListBackends` reports the same as `default_note`, beside `default_source` (why `default` is the default);
`Snapshot` returns `{ "instances": [<session>…] }`;
`ArchiveSession` returns `{ "ok": true, "archived_path": "…", "instance": <session> }` — `instance` is the committed post-archive row (the same projection `Snapshot` serves), so `status_name`/`liveness_name` read `archived` without a second read; `archived_workspace` names where an off-box session's work went, absent for a local archive.
`RestoreArchived` returns `{ "ok": true, "worktree_path": "…" }`;
`SendPrompt` returns `{ "ok": true, "status": "delivered" | "not-delivered" | "sent-unverified" | "could-not-confirm" }`;
`sent-unverified` means the paste and Enter were accepted while a readable pane
did not render exact prompt content; `could-not-confirm` means the pane observer
itself was unavailable. Neither status claims delivery.
A send the session's host refuses at the dial is held for up to 5 minutes while
af reconnects the host, then either goes through or fails with an error saying
nothing was sent, so a `SendPrompt` client needs a longer timeout; nothing is
sent once the client gives up.
`PruneSessions` returns
`{ "ok": true, "older_than": "<duration>", "archived_before": "<rfc3339>", "candidates": [<entry>…], "skipped"?: [<entry>…], "reclaimable_bytes": <int>, "warnings"?: [<string>…] }`:
without `"apply"` it is the read-only dry run for the archived-session
reclaim — it lists in `candidates` each archived session a reclaim would
remove — `{ "id"?, "title", "repo_id", "branch", "archived_at",
"reclaimable_bytes" }` — while af writes nothing: no deletion, no record
update, no git write. With `"apply": true` it deletes exactly the
worktrees that same verdict lists — the branch is always kept and each
deleted row stays as a tombstone marked pruned — and the response gains
`"applied": true`, `"pruned": [<entry>…]` (the rows whose worktree was
deleted), `"incomplete": [<entry>…]` (deletion started but the record is
not final; a re-run finishes them), `"reclaimed_estimate_bytes"` (an
"up to" sum of the pruned rows' allocated-size estimates, never measured
free space), and `"free_bytes_before"`/`"free_bytes_after"`/
`"free_bytes_known"` (the measured free space on the archive
filesystem(s) around the run, so reflinks and shared extents surface as a
visible gap rather than silent credit). `"only": [<session id>…]` binds an
apply to the plan a caller already saw and confirmed — the CLI sends it
after the operator approves the dry-run listing — and is refused on a dry
run. `skipped` entries (`{ "id"?, "title", "repo_id", "reason" }`) were
evaluated and refused; one marked `"interrupted": true` had an earlier
apply not finish and belongs in a re-run's plan. An archived
worktree still holding uncommitted or ignored files is **refused**, not
counted: the kept branch does not contain them and they are the only copy —
restore the session or clean the tree first. `older_than` is required and
must be a positive duration measured from each session's archive time;
the request needs a scope — `repo_id` or `all: true`, which are mutually
exclusive. `reclaimable_bytes` counts **allocated** disk
blocks (`st_blocks` × 512, like `du`): sparse holes are not counted, and a
hard-linked file is credited only when deleting the tree removes its last
link. It is an upper bound on what a deletion frees, not apparent file size:
extents shared with a copy-on-write reflink clone outside the tree are still
counted, so on Btrfs/XFS the free space recovered can be less than the total. A
session whose recorded origin repository
is gone is refused — with the repo deleted there is no kept branch, so the
archived worktree may be the last copy of the work;
`DeliverPrompt` returns `{ "status": "started" | "sent" }`; `CreateTab`
returns `{ "id"?: "<stable-tab-id>", "name": "<resolved-tab-name>", "tmux_name"?: "<tmux-session>" }`
(`id` is the stable tab id minted by the daemon, which an older daemon may omit; `tmux_name` is the tmux session the tab was spawned under, omitted for a
web/vscode tab that owns no PTY; it normally tracks the name but diverges
after a rename, so read it from the response rather than re-deriving it);
`CloseTab` returns `{ "name": "<resolved-tab-name>" }`; `RenameTab` returns `{ "name": "<resolved-tab-name>" }`; `ReorderTab` returns `{ "name": "<resolved-tab-name>", "index": <int> }`; `ListTasks` returns
`{ "tasks": [<task>…] }`; `AddTask` and `UpdateTask` return
`{ "ok": true, "task": <task> }` (the stored record; an older daemon omits
`AddTask`'s); the rest return `{ "ok": true }`. `AddTask`'s `task` is the bare
stored record — the daemon sets it before reloading schedules and, unlike
`UpdateTask`'s live-enriched record, never attaches the live schedule-health
fields (`arming`, `next_run_at`) that the next sentence attributes to every
returned task; and a sandbox-credential `AddTask` receives a narrowed
projection (`sandboxSafeTask`) that withholds persisted fields such as
`project_path`, `repo_id`, `sandbox_owner`, and the audit trail. The request `task` field of
`AddTask` is a full task object — the CLI/TUI build and validate it, and the
daemon re-validates and owns the write. `UpdateTask` instead takes a target `id`
and a FIELD-LEVEL `update` patch carrying only the fields to change (e.g.
`{ "id": "ab12cd34", "update": { "enabled": false } }`): the daemon merges the
patch onto the freshly-loaded record under its file lock and leaves every
unspecified field — and the scheduler-owned fields — as-stored, so a single-field
edit cannot clobber a concurrent edit another client made (#1700). Both mutating
calls take an optional `actor` naming the calling surface (`cli`, `tui`, `api`,
`daemon-upgrade`) for the task's audit trail; a client that sends none is
recorded from the transport, so an HTTP caller is `api` (#3623). `TriggerTask`
takes the same optional `actor`, recorded as a `triggered` entry when the
manual fire lands — scheduled cron and watch fires write no entry (#6318).
Every task the
daemon returns carries its schedule health — `overdue`, `missed_occurrences`,
and, from the live scheduler entry, `next_run_at` and `arming` — derived at read
time and never stored. See [tasks.md](tasks.md) for the task shape and
[Is it actually firing?](tasks.md#is-it-actually-firing) for what those mean.

Session JSON timestamps (`af sessions list --json` and session responses) use
RFC 3339 timestamps:

| Field | Meaning |
| --- | --- |
| `created_at` | When the session was created. |
| `updated_at` | When the session state last mutated: lifecycle, identity, prompt delivery, tab roster, or pane activity. Reads, serialization, and cache refreshes do not advance it. |
| `archived_at` | When the session's archive move committed; `--older-than` for `PruneSessions` is measured from it. Omitted on live sessions; records archived before the field existed report nothing and prune falls back to `updated_at`. |

`updated_at` survives saves and restarts. Older records retain their last save
time; a missing or zero stored value falls back to `created_at` when loaded.

`Snapshot` accepts additive list filters in the request body: `live: true`
excludes archived sessions; `statuses` is an array of lifecycle names
(`running`, `ready`, `lost`, `dead`, `archived`, or `limit-reached`) matched as
OR alternatives; `created_after` is an RFC 3339 creation-time lower bound; and
`limit` is a positive maximum row count. These filters compose, run after
`repo_id` scoping, and are applied by the daemon before the response is encoded.
Omitting every filter preserves the complete response and its existing stable order.

`UpdateTask`, `RemoveTask`, and `TriggerTask` also accept an optional `expect`
object — `{ "enforce": true, "project_path": "/repos/alpha" }` — asserting the
project the task was bound to when the caller authorized it. The daemon
re-checks it against the freshly-loaded record inside the same locked operation
and refuses the write if the task has since been re-bound, so a client that
checks scope in one request and mutates in another cannot act on a task that
moved projects in between. Omitting `expect` (or sending `enforce: false`) skips
the check, which is what a caller with no project context does — existing
clients are unaffected.

### Session tree

A session created by another session records its creator in `parent_id`
(the creator's stable id); `parent` is that id's title, resolved on each read.
Session rows also carry `shown_under`: the stable id of the nearest ancestor
that is not archived, absent at the top layer. Group a tree by `shown_under`,
not `parent_id`. While a parent is archived its children show under its own
nearest live ancestor, and they return under it once it is restored. The
daemon resolves `shown_under` against every row it holds, including archived
rows a live-only snapshot leaves out. A `parent_id` that names a session that
no longer exists reads as the top layer, and so does a loop or a chain deeper
than 64. `Snapshot` rows and every `session.*` row event carry the field.

`POST /v1/ReparentSession` moves a session, with everything below it, under
another session of its project or to the top layer. Name the session with `id`
(or `title` and `repo_id`), and set exactly one of `parent_id`, `parent` (a
title in the same project) or `top: true`; anything else is `400`. A move under
the session itself or one of its descendants, or under a session in another
project, is `409`, and a parent that names no session is `404` — the same
refusals as `CreateSession`'s `parent`. The reply is `{"instance": <row>}`, and
a move to where the session already sits changes nothing. A stored `report_to`
is never changed; a row recorded before `report_to` existed stores none, and its
effective `report_to` follows its current parent, as it always has. The tree grants no authority: a sandbox credential may move any
session of its own project.

Killing a session moves its children up one layer: they take its `parent_id`,
or the top layer. Archiving rewrites nothing. Every row whose `parent`,
`parent_id` or `shown_under` changes is announced as `session.updated`.

### Session state names

The `<session>` objects above spell three of their enums twice, on purpose
(#3631).

`status`, `liveness` and `tabs[].kind` are **integers** and stay integers —
external scripts already decode them as numbers, and retyping them would break
every one of those consumers. Beside each sits a **string twin** that names the
same value, so a payload can be read without consulting Go source:

| Integer | Twin | Vocabulary |
|---------|------|------------|
| `status` | `status_name` | `running`, `ready`, `loading`, `deleting`, `dead`, `lost`, `archived` |
| `liveness` | `liveness_name` | `running`, `ready`, `lost`, `dead`, `archived`, `limit-reached` |
| `tabs[].kind` | `tabs[].kind_name` | `agent`, `shell`, `process`, `web`, `vscode`, `docs` |

`liveness` alone is not "is it idle": a row being created already reads
`ready`. See **`in_flight_op`** below for the rule.

The twins are **always present** — never omitted, even when the integer beside
them is (`liveness` carries `omitempty`) — and they are derived by whichever
binary encodes the payload rather than stored, so a record read off disk or
received from an older daemon is named correctly all the same. Nothing decodes
them back: a client that sends one is ignored.

`liveness_name` is the vocabulary the `statuses` filter above accepts, and it is
resolved by the SAME derivation the filter runs — including the fallback to the
legacy `status` int for a record written before `liveness` existed. So the round
trip holds: every row a `statuses` value selects reports that value as its
`liveness_name`, and vice versa.

That derivation refuses to guess. A record whose liveness cannot be resolved —
one from a daemon predating `liveness` that was caught mid-create or mid-kill, so
its only state is a transient `status`, or one carrying a `status` this `af` does
not know — reports `liveness_name: ""` and is selected by **no** `statuses`
value. It is still listed; it simply does not claim a state it is not in. Such a
row still names its own legacy axis (`status_name: "deleting"`), so the pair
says exactly what is known.

`status_name` names the LEGACY composed axis, which is not always the same
answer, and the difference is the reason both fields exist:

- `loading` and `deleting` are in-flight operations with no liveness of their
  own, so no `statuses` word can select them.
- A session parked at a usage-limit wall has no legacy `status` value at all: it
  composes to `ready` (`status: 1`, `status_name: "ready"`) while
  `liveness_name` reports `limit-reached`. **Filter and branch on
  `liveness_name`**; read `status_name` only when you are reading `status`.

`tabs[].kind_name` uses the same words as `tab_kinds[].kind` — the two arrays no
longer disagree about what a `kind` is. Every creatable kind's name is also its
`--kind` / `CreateTab` `kind` value, so a tab's reported kind can be handed
straight back to a create call; `agent` and `process` are named but are not
creatable (see `tab_kinds` for what a session will accept).

An integer this binary does not recognize — a record from a newer `af` — names
itself `""` rather than guessing a word, in every one of the three twins.

### Session idle diagnosis

The `<session>` objects above mirror `af sessions list` output. Two of their
fields carry the daemon's **idle diagnosis** (#3168, #3175) and deserve a
contract statement, because reading more into them than they promise is exactly
the mistake they were designed to prevent:

**`idle_reason`** (string, omitted when no reason is established) — the daemon's
mechanically established explanation for why a session is not doing visible
work. The vocabulary is closed:

| Value | The daemon observed |
|-------|---------------------|
| `usage-limit` | The session is parked at a [usage-limit wall](usage-limits.md). |
| `process-exited` | The agent process is gone — the row's liveness is Lost or Dead. |
| `restore-gave-up` | The process is gone and automatic Lost-session recovery has stopped — it exhausted its failed-attempt budget, it confirmed enough restore-and-die cycles to conclude the agent cannot stay up, or a requested archive left the row fenced because the user asked for the session to stop. See `lost_restore_failure` below for the verdicts. |
| `restore-waiting-on-environment` | The process is gone and automatic Lost-session recovery is parked on an environmental failure — a condition outside the session itself, such as a full disk, not a session defect — and retries on a capped backoff without spending the structural attempt budget. See `lost_restore_wait` below. |
| `prompt-not-delivered` | The prompt from the last send did not reach the agent — proven at send time, or by a post-reconnect settlement that read the prompt still staged in the composer. |
| `delivery-unconfirmed` | The last send ended `sent-unverified` or `could-not-confirm` (uncertainty, not failure — see `SendPrompt` above), and no pane change has been observed since. |
| `no-pane-change-since-delivery` | The last prompt was delivered, and the pane has not changed since. |
| `settled-after-pane-change` | The row settled back to Ready, and the pane changed *after* the last prompt attempt. When later churn resolves an unconfirmed send, this is all af reports — it never retroactively claims delivery (#3162). |

**`lost_restore_failure`** (object, omitted unless the row is fenced) —
the durable terminal result: `{ "attempts": 6, "error": "...", "kind": "..." }`.
The session remains Lost, and the daemon does not automatically retry it again.
An explicit restore remains available; a successful runtime replacement clears
the field. Because it is stored on the session record, daemon restarts and the
TUI, web, and HTTP clients retain the same last error.

`kind` is the verdict discriminator (omitted — never `""` — on rows written
before it existed):

- **Failed-attempt exhaustion** (`kind` absent) — `attempts` counts consecutive
  FAILED restore attempts that spent the structural budget (6 by default), and
  `error` is the last attempt's failure: the spawn died before it could be
  confirmed alive, the preserve push failed, and so on.
- **Confirmed-flap give-up** (`kind` absent) — `attempts` counts CONFIRMED
  SUCCESSFUL restores (4 inside a 30-minute window) that each went lost again
  anyway, and `error` begins `the session was confirmed restored N times in
  30m0s and went lost again each time`. Four successes are not four failures:
  a consumer that renders this as "4 attempts failed" inverts the evidence —
  every one of those spawns worked, and the agent exited after it was
  confirmed up.
- **`archive-did-not-finish`** — a REQUESTED archive did not finish: its
  teardown refused, or the committed archive was rolled back after a later
  step failed. `attempts` is 1 (no restore ever ran), and `error` begins
  `archive did not finish — retry the archive, or restore the session to
  resume it`. The session stays down until the archive is retried or the
  session is restored; the automatic loop never restarts it.
- **`account-swap-did-not-finish`** — a committed account swap's replacement
  kept dying after the runtime was lost, so af retired the swap without
  delivering its handoff notice (#8498). `attempts` counts the failed
  relaunches (3), and `error` begins `account swap from … to … did not
  finish`. The session keeps the incoming account; it stays down until it is
  restored, and the automatic loop never restarts it.

The confirmed-flap count is in-memory evidence only: it does not survive a
daemon restart the way this record does, and a restart re-opens the count at
zero while the durable verdict stands.

Clients that render a row detail should prefer the verdict-aware form: for
`kind: "archive-did-not-finish"` or `kind: "account-swap-did-not-finish"` show
`error` as written; for absent or
unknown `kind` show `restore gave up after N attempt(s): error`. Rows with an
unrecognized `kind` are still terminal fences — the verdict vocabulary is
open, the fence semantics are not.

**`lost_restore_wait`** (object, omitted unless automatic recovery is waiting on
the environment) — the non-terminal counterpart of `lost_restore_failure`:
`{ "attempts": 3, "error": "..." }`. `attempts` counts consecutive environmental
failures in the current episode and `error` is the last observed environmental
error, sanitized the same way. The session remains Lost and the daemon keeps
retrying on a capped backoff — these attempts do NOT draw down the budget
`lost_restore_failure` reports against. A successful restore, a runtime
replacement, a structural failure, or a kill tombstone clears the field, and a
row that reloads inert — one no automatic retry can ever reach, such as a
sandbox session after a daemon restart — drops it on load rather than report
an armed retry that does not exist.

**`last_pane_churn_at`** (RFC 3339 timestamp, omitted when no churn is on
record) — when the daemon last observed the session's pane **render different
bytes**. The evidence is cleared when the agent process is replaced, so a
retired process's output is never attributed to its successor.

**No value in this vocabulary means "the task finished" — and none means "asked
a question" or "wedged".** The daemon observes pane churn (bytes changing in a
terminal) and prompt-delivery evidence, not the meaning of the agent's output. A
completed task, a question waiting for your answer, and a stuck agent can render
exactly alike, so af reports the observation — `settled-after-pane-change` —
and leaves the interpretation to you: read the pane. An absent `idle_reason` is
likewise "no reason established" (the row is working, an operation is in flight,
or there is no delivery evidence yet), not "all clear".

The vocabulary can grow. Treat an unknown value as no reason — the TUI and web
rows render no idle-reason label for values they don't know, so an older client
never mislabels a newer daemon's observation.

### Session operation state

Other `<session>` fields describe an operation in flight rather than an idle
verdict. They are **diagnostic**: they report what the daemon is doing to the
row, not a state to filter or branch lifecycle decisions on.

**`in_flight_op`** (integer, omitted when `0`) — the client/executor operation
overlaid on the row's liveness right now: `1` creating, `2` killing,
`3` archiving, `4` restoring, `5` a handoff between its outgoing and incoming
runtime, `6` a limit resume re-spawning the runtime, `7` a backend move between
its source and destination runtimes. It is process-local by design — disk
writers scrub it before persistence, so a record read off disk or a row after a
daemon restart reports none even when a recovery is genuinely mid-flight (the
exceptions are rebuilt from the row's durable records on load, so a restarted
row still reports them: `7`, from its move record, and `5`, from a pending
handoff mission whose delivery the daemon still owns) — and it can legitimately
disagree with a request the client just
sent, since the op may have been raised after the snapshot was taken. Read it
to explain why a row is ignoring a gesture; never read its absence as proof
that nothing is in flight.

**Read `liveness` together with `in_flight_op`.** A non-zero `in_flight_op`
means the row is in motion whatever its `liveness` says: a session still being
created reports `liveness: 2` (`ready`) until its create confirms the agent
live, and a row mid-restore or mid-handoff keeps its last liveness. Treat a row
as idle only when `liveness_name` is `ready` **and** `in_flight_op` is `0` — the
rule `af sessions watch` applies (#8317).

**`pending_account_swap`** (object, omitted when absent) — an account swap
whose replacement runtime still owes the session its notice and stored task.
The record is committed only once the incoming identity's checkpoint landed
(`to` equals the session's `account`); an uncommitted record holds the intended
target rather than a live identity, so the object's presence alone does not
prove the active account changed. Unlike `in_flight_op` it is durable: it
survives a daemon restart because the obligation does. While it is present,
competing lifecycle actions and tab spawns on the row are refused, and the
refusal names the one admitted retry — `af sessions handoff --account <to> -- <title>`,
which the pending-swap fence recognizes as the recorded transaction's retry
rather than a new one. A committed **manual** swap whose mission was never
delivered also admits a handoff to a *different* agent or account — that
abandons the stranded transaction, retiring its ledger entry failed
(never delivered). `af sessions retry-limit <title> --delivered` is another
admitted exit on any row whose delivery verdict is still confirmable
(ambiguous, or a recorded delivery whose settle a crash interrupted) — Running,
Ready, LimitReached, and startup-unknown rows as well as a recorded Lost/Dead
row — once the replacement panes have started, there is no kill tombstone, and
the operation state is eligible: it retires the obligation on the attestation
that the notice already landed, probing the pane for the runtime proof a live
row still needs while a recorded-dead row needs none. A recorded Lost/Dead row
is otherwise the exception to the one-retry claim: there `af sessions restore
<title>` is admitted as the committed retry when the swap committed on a
backend that supports account-swap recovery and the recorded transaction still
matches the session's account selection. A committed dead row on an unsupported
backend or with selection drift, like an uncommitted dead row whose `to` never
landed, instead reaches the restore refusal, which names `--delivered` (while
still confirmable) and `kill`, never `handoff --account`. `--delivered` excludes
`PromptNotDelivered`. Status refresh skips recorded-gone pending swaps, but the
limit scheduler owns a **committed** dead row whose verdict permits a resend
(never attempted, or positively not delivered): it retries the committed swap
with backoff, and after 3 relaunches that leave the runtime gone it retires
the swap without its notice, leaving the row Lost with a
`lost_restore_failure` of kind `account-swap-did-not-finish` (#8498). The
plain `af sessions restore <title>` then resumes it under the committed
account. A committed dead row whose verdict may already have landed still
needs an explicit `restore` or `--delivered`, and an uncommitted one's refusal
leaves only `kill`.
The object's `to` names the intended target account and `from` the outgoing one
(omitted for the ambient identity); `to` equal to the session's `account` is
the proof the identity checkpoint landed. The rest is recovery bookkeeping —
conversation carry and delivery evidence — that consumers should treat as
opaque rather than a vocabulary.

**`off_box_swap_in_flight`** (object, omitted when absent) — the durable
record of an off-box account swap prepared for sending but with no reconciled
verdict yet (#7793). The record is written before the request crosses to the
host, so a daemon restart after the write but before the send still finds the
field present and reconciles a "never ran" verdict; treat its presence as
evidence of a durably prepared swap, not proof the request crossed. Like
`pending_account_swap` it is durable: it survives a daemon restart because the
unresolved swap does, and its presence is the admission fence — a further
swap, relaunch, reprovision, recovery, and archive are refused while it
stays. The fence clears only on a definite verdict from the agent-server (a
daemon restart re-runs the reconcile before anything binds) or `af sessions
kill`; no operator verb lifts it yet (#7797). The object's `to` names the
target account and `from` the outgoing one (omitted for the ambient
identity); the rest is recovery bookkeeping that consumers should treat as
opaque rather than a vocabulary.

### Session pause state

Two `<session>` fields report the [remote-hook idle pause](remote-hooks.md#idle-pause-pause_cmd-and-resume_cmd)
(#5571), which applies only to sessions on the `hook` backend whose repo
configures `remote_hooks.pause_cmd`:

**`paused`** (object, omitted when the session is not suspended) —
`{ "since": "<RFC 3339>", "reason": "<why af paused it>" }`. The marker is
durable: it survives a daemon restart, and a paused session is deliberately
unreachable — the daemon suspended it on purpose — so it is never probed and
never reported Lost. `reason` is a human-readable one-liner such as
`idle for 15m`; it is diagnostic text, not a vocabulary to branch on.

**`resuming`** (boolean, omitted when false) — a pause→awake transition is in
flight: `resume_cmd` is running or the transport is rebuilding. Resuming a
cold worker can take minutes, so clients should render this as a state, not
a spinner wait. Process-local like `in_flight_op` — a row read off disk or
after a daemon restart reports `paused` only.

Any operation that needs the remote — attach, preview, send-prompt, tab ops,
task or mail delivery, handoff, restore, archive — waits for a resumed row
before proceeding; `kill` is the exception and never resumes first.

### Setup running

**`setup_running`** (object, omitted when nothing is running) — an off-box
session's `post_worktree_commands` are still running in its sandbox (#5571
W2.6): `{ "since": "<RFC 3339>", "output": ["<line>", …] }`. `since` is on
the daemon's clock, derived from the elapsed time the host reports, so a host
clock that disagrees does not skew it. `output` holds the last lines (at most
five) of the running entry's output log, with recognised credentials redacted.
The field is present from the moment the run is seen, including on the pending
row of a create still waiting for its agent. While it is present, the agent's
readiness budget waits for the run, as it does for a local session, for up to
ten minutes. Like `resuming`, it is process-local: a row read off disk or after
a daemon restart omits it. A sandbox credential never reads it, for any session
including its own, and a bug report replaces each line with a marker. An entry
that fails puts its note on `setup_hook_failed` (below).

### Pending kill

A kill that af has recorded but not finished keeps its row, and the daemon
retries the teardown behind it. While it does, the row's liveness is out of date:
read these fields instead.

**`user_killed`** (boolean, omitted when false) — the kill is recorded. The
session cannot be opened, restored or archived.

**`kill_pending`** (object, present exactly while `user_killed` is true) — how the
kill is going:

| Field | Meaning |
| --- | --- |
| `since` | When the kill was first recorded (RFC 3339). Omitted when af recorded it before it kept this. |
| `state` | `recorded`: no attempt has failed yet. `retrying`: an attempt failed and the cause may clear on its own. `failing`: the daemon still retries, but enough attempts in a row failed that the cause looks permanent. `stopped`: retrying cannot help, so the daemon no longer does. Treat a value you do not know as `retrying`. |
| `failures` | How many attempts have failed in a row, across daemon restarts. |
| `last_cause` | Why the last attempt failed: one line, at most 512 characters. Diagnostic text, not a vocabulary to branch on. Omitted before the first failure. |
| `remedy` | What you can do about it, as a sentence that contains the exact command. Only on a `failing` or `stopped` kill, and only when af would accept that command now. |

The object is durable, and each failed attempt updates it and publishes
`session.updated`. A request that carries a sandbox's own credential does not
receive it.

### Session warnings

Session objects also carry daemon-projected warnings as additive,
omitted-when-empty fields. Four are single strings — `archive_warning` (an
incomplete archive's bounded notice), `callback_unavailable` (why the session
has no af callback), `setup_hook_failed` (why a session's non-blocking
daemon-side setup did not fully run), and `account_refresh` (why the daemon
cannot keep the session's synced account logged in) — and one is a list:

**`agent_config_skipped`** (array of strings, omitted when empty) — one
`agent:file: <reason>` entry per declared [`sandbox_agent_config`](backends.md#ssh-backend)
file the session's account-scope placement refused: missing, unreadable, not a
regular file, unparsable, or pushing the placement archive over its 64 MiB
bound. On an account swap to a scope-discovered agent (Codex or Gemini),
af's own `agent-factory` skill rides the same list when the policy
snapshot that decides whether to stage it cannot be read or parsed.
Recorded at provision and
refreshed by every reprovision and account swap that stages a scope, so a clean
placement clears it and the row never warns about a file the live scope now
holds. Every surface renders the joined entries under the `af agent config
skipped:` prefix.

**`setup_hook_failed`** (string, omitted when empty) — an opaque note on why
a session's non-blocking daemon-side setup did not fully run: a
`setup_commands` hook failure, or `post_worktree_commands` that did not run
because the project config could not be resolved (a read that timed out
(#7079) or a config the repo answered as invalid (#7084)), or because the
durable run list for the post-worktree hooks could not be persisted before
starting, or — for an off-box session — a `post_worktree_commands` entry that
failed in the sandbox: `post_worktree_commands entry "<command>" failed:
<status> (full output: <log on the host>) — last output: <lines joined by
" | ">`, with recognised credentials redacted. Once these notes fill about
4 KiB, a further note keeps its entry, status and log path and drops the quoted
output. For the `setup_commands` case, the note is produced once the setup
pipeline is running: when the staging root is unusable, when a staging
directory cannot be created, when a Docker payload transfer or
worktree-overlay step fails, or when an entry fails, times out, cannot
start, or cannot open its output log. (An in-repo `setup_commands` document
cannot be loaded is logged rather than reported here — the session proceeds
without running its setup and the field stays empty.) The pre-entry and
transfer forms carry a plain reason string. An entry failure always carries
the entry index; it adds the retained output log once a log could be opened,
and the exit status or timeout once the command actually started. None of
these block the session; the note persists on the row (in the same
durability class as `callback_unavailable`)
so every surface can render `af setup hook failed: …` rather than leaving the
operator to wonder why the workspace is missing its setup. See
[backends.md](backends.md#session-setup-hook-setup_commands) for the hook
contract.

**`account_refresh`** (string, omitted when empty) — the daemon credential
broker's verdict on the claude or codex account an off-box session (a listed
host or hook sandbox) carries, while it needs attention (#8340). It starts with
its label: `refresh failed: …` (the token endpoint or the network failed; the
daemon retries), `login required: …` (the provider no longer accepts the
refresh token; log the account in again with `af accounts login`), or
`refresh unsupported: …` (the daemon cannot refresh this login). Such a session
holds no refresh token of its own, so its access token runs out within the hour
of the last good refresh. Unlike the notes above, the field is not persisted:
the daemon re-derives it every minute, and it clears when the refresh recovers.
Every surface renders it under the `af account ` prefix (`af account refresh
failed: …`). See
[usage-limits.md](usage-limits.md#refresh-of-off-box-claude-and-codex-accounts).

**`remote_env`** (array of `{"name": "…", "source": "environment"|"file"}`,
omitted when empty) — the durable provision record of the operator's
`[remote_env]` variables injected into this off-box session (#8236): one entry
per injected name with the source its value resolved from. The record carries
no value by construction — the field is the only form of a resolved variable
any API or stored row is allowed to show, and `af sessions get` prints it
unchanged. See
[configuration.md → Session environment isolation](configuration.md#session-environment-isolation).

**`continued_origin_branch`** (boolean, omitted when false) — set at create
when the session's branch already existed on `origin` with work its default
branch does not contain, so the session continues that work instead of
starting from the default branch (#5571 W8.7). `af sessions create` also prints
a note on stderr. A merged leftover of the same name (contained in the default
branch, or squash-merged so merging it changes nothing) is not continued, nor
is a branch already deleted on `origin`, and the field stays omitted.

### Config reads

`POST /v1/GetConfig` returns every user-facing config key as a `ConfigEntry`
row — `key`, `type`, `default`, `purpose`, `value`, and the rest — plus `path`,
the global `config.toml`. `POST /v1/ExplainConfig` explains one `key`: every
source candidate and why it won, was shadowed, was absent, or is disallowed.
Both read on-disk config fresh on every call.

Both accept an optional **`repo_path`**: a project on the **daemon's host**,
absolute or starting with `~/` (expanded against the daemon host's home). A
relative path is refused, because the daemon has no access to your working
directory. A linked worktree resolves to its main checkout, the same project
`af config get --repo <path>` reads.

Without `repo_path`, both routes answer exactly as they always have; the
response does not carry any of the fields below. With it:

- **`GetConfig` returns the project's effective values** — what af uses for
  sessions in that project, the same values `af config get --repo` prints.
  Each row a non-global layer supplies carries two more fields:
  - **`scope`** (string, omitted on global rows) names that layer: `project` (the
    checked-in `.agent-factory/config.toml` or the legacy per-repo file),
    `personal` (the machine-local
    per-project layer `af config set --project` writes), `project+personal` (a
    table whose entries came from both), or `personal-ignored` (a personal value
    is stored but not applied, so `value` is still the global value — today only
    `branch_prefix`). **This is an open set.** Treat any value you do not
    recognize as "the effective value comes from a non-global layer" rather
    than rejecting it, so a layer af adds later does not break your client.
  - **`global_value`** (string) is the global file's value in the same form —
    the value `POST /v1/SetConfigValue` writes. It is omitted when the global
    value is empty, so read a missing `global_value` on a scoped row as `""`.

  A row without `scope` is the global row, exactly as a read without
  `repo_path` returns it. The response also carries **`project_root`**, the
  repository root the daemon resolved: the scope the rows were actually read
  in.
- **If the project cannot be resolved**, `GetConfig` still succeeds: the rows
  are the global ones, `project_root` is absent, and **`project_error`** says
  why — for example `not a git repository: /srv/app`. The message names only
  the path you sent, never other paths on the daemon's host. If you sent
  `repo_path` and get neither `project_root` nor `project_error`, the daemon
  predates the field and the rows are global.
- **`ExplainConfig` explains the key in that project** and sets the response's
  `scope` to `project` (it is `global` otherwise). An explain that cannot
  resolve the project is refused with the same requested-path-only message
  rather than answering with a global trace.

Writes stay global. `SetConfigValue` and `UnsetConfigValue` always edit the
global file, so an edit on a scoped row changes `global_value`. It changes
`value` only where the project still inherits from the global file — another
entry of a merged table such as `program_overrides`, or a `personal-ignored`
row — so read `GetConfig` with the same `repo_path` again after a write rather
than assuming either way. Seed an edit field from `global_value` on a scoped
row, and say on screen that the edit is global. The TUI's `,` editor and the
web Config view both do this.

### Questions (`af ask`)

An agent asks the human a structured question and keeps working; the human
answers when they get to it, and the agent picks the answer up the next time it
checks. Nothing is injected into the agent's pane — the agent polls. Questions
and answers are mail messages (type `question` and type `answer`, the answer's
`reply_to` naming the question), so they are stored durably per project and
carry the mailbox's identity rules: every request names its caller with
`session_id`, or nothing for the sessionless `human`, plus `repo_id` or
`repo_path` for a sessionless caller's project. The asker and the answerer are
stamped by the daemon from that identity, never taken from the request.

| Route | Request | Response `data` |
|-------|---------|-----------------|
| `POST /v1/AskQuestion` | `to` (`human` when empty, or one session title in the caller's project — groups are refused), `question` (required, ≤ 1000 characters), `header` (optional chip; longer than 40 characters is cut to fit), `options` (1–8 `{label, description?}`, labels unique ignoring case, label ≤ 80 and description ≤ 300 characters, single line), `multi`, `allow_other` | `{id, from, to, created_at, attention}` — returns at once |
| `POST /v1/GetQuestion` | `id`, `wait_ms` (optional, ≤ 30 minutes: hold until answered) | a question view |
| `POST /v1/ListQuestions` | `state` (`open` when empty, `answered`, or `all`), `all_projects`, optional `from` (asker title), `from_session_id` (asker session id), `since` (RFC 3339), `limit`, `order` (`oldest` when empty, or `newest`) | `{questions: [question view…], total}`, oldest first unless `order` is `newest`; `total` counts every match before `limit` |
| `POST /v1/AnswerQuestion` | `id`, `choices` (option labels, spelled exactly as listed), `text` (≤ 2000 characters) | the question view, now answered |

When `GetQuestion` returns an answered question to its **asker**, the answer
mail is marked handled for the asker — reading the answer through
`af ask get`/`wait` is reading it, so it does not linger in the asker's
`af mail` as unread. It is idempotent, and the addressee's reads mark nothing.

A **question view** is `{id, repo_id, from, from_session_id, to, created_at,
question, header, options, multi, allow_other, state, answer}`:
`from_session_id` is the asking session's id, omitted for `human` and for a
question stored before af recorded it. `state` is `open` or `answered`,
and `answer` is `null` while open, then `{id, from, created_at, choices,
text}`. `allow_other` is not defaulted on the wire — send `true` to accept a
free-text answer (`af ask` sends it unless `--no-other`).

**Who may do what.**

- An id the caller may not touch — one that does not exist, or a question
  (or any mail) the caller neither asked nor was asked — gets one refusal,
  `404` with the same message either way, on `GetQuestion` and
  `AnswerQuestion` alike, so no caller can learn from a refusal whether an id
  exists or whose it is.
- Only the asker and the addressee can read a question (`GetQuestion`), and
  `ListQuestions` lists only questions the caller asked or must answer.
  `all_projects` lists every project's questions to `human` and is refused for a
  session caller.
- One session's history is `from_session_id` set to its id, `from` set to its
  title, `since` set to its `created_at`, `state: "answered"`, `order:
  "newest"` and a `limit`. A question records its asker's session id and is
  matched on it alone, so it stays in its session's history after that
  session is renamed and never shows in another session's under the same
  title. A question stored before af recorded the id is matched by `from` and
  `since` instead: a killed session's title can be reused, and `since` keeps a
  previous holder's questions out of the new session's history. With no
  `from_session_id`, `from` and `since` apply to every question.
- Only the addressee answers. A question to `human` is answered only by the
  sessionless human caller — a terminal outside any af session, or the web UI
  or TUI as the operator — so an agent session, local or sandboxed, can never
  answer it. A question to a session is answered only by that session. Nobody
  answers their own question.
- **The first answer stands.** A second answer is refused with `409` and the
  first is kept; the check and the write are one step, so two racing answers can
  never both land.

**An answer must fit its question:** every choice is one of the labels; a
question without `multi` takes one choice, or the free text instead; free text
needs `allow_other`; and an answer says something.

**"Needs you."** Asking `human` from a session raises an attention request on
the asking session, with the question's header (or its first line) as the
reason; `attention` in the response says whether it was raised. It is not
raised over a request the daemon raised for its own reasons (a held launch
dialog). Answering clears that request only while it is still the one this
question raised — never one the agent or the daemon raised since — and, if the
session has another open question to `human`, raises it again for the newest
one. Unlike the agent's own request, it does not clear when the agent resumes
work after an idle spell — the agent is meant to keep working while it waits.
It does clear when the user replies in the agent's pane or dismisses it; the
question itself stays open until it is answered.

Only a structured answer settles a question. A plain mail of type `answer`
replying to it (`af mail send --type answer --reply-to <id>`) is ordinary mail:
the question stays open and `AnswerQuestion` still accepts the real answer.

Refusals are `mail_refusal` envelopes: `400` for a malformed question or an
answer that does not fit, `403` for the asker answering its own question,
`404` for an id the caller may not touch (see above), `409` for a second
answer.

A structured question is never compacted out of the mailbox, whatever its
age: open, its asker is still polling; answered, it is kept forever together
with the answer that settled it, as the session's history of answered
questions. Ordinary mail keeps the 30-day rule for handled messages. A plain
mail of type `question` (sent with `af mail send`), and a plain `answer` reply
that did not settle a question, compact like any other mail. Kept questions
and answers that every recipient has handled do not count against any
mailbox's 10,000 unhandled-message cap.

### Web notifications

A device subscribed from the web app gets a notification when a session
starts to need the user, and the app's icon shows how many do (#8796). The
web app subscribes by default (#8901): on a device that never chose, it asks
the browser for permission at the first tap after sign-in, and a device that
turned notifications off, or refused, is not asked again (see
[Notifications on your phone](web.md#notifications-on-your-phone)). The
daemon sends them itself with Web Push (RFC 8291 encryption, RFC 8292 VAPID):
the push service (Apple, Google, Mozilla) carries the message encrypted for
the device and sees neither the title nor the text. Nothing is contacted until
a device's browser allows notifications and subscribes.

| Route | Request | Response `data` |
|-------|---------|-----------------|
| `POST /v1/NotificationsKey` | `{}` | `{public_key}`: the VAPID key a browser subscribes with, base64url. Made on first use. |
| `POST /v1/NotificationsSubscribe` | `endpoint`, `keys: {p256dh, auth}` (a browser's `PushSubscription.toJSON()`) | `{}`. Repeating it for the same endpoint refreshes the keys and keeps the opt-in time. At most 20 devices. |
| `POST /v1/NotificationsUnsubscribe` | `endpoint` | `{}`. An unknown endpoint is ignored. |
| `POST /v1/NotificationsTest` | `endpoint` | `{sent, error?}`: one test notification, to that device only. `error` is a fixed class such as `timeout` or `refused address`. |

These take the same authentication as every other mutation and are refused to
a sandbox's callback credential.

**When one is sent.** A request is what the web marks as needing you: an
attention request on a live session, which includes an open `af ask` question
to the human. It is announced when it is raised, once:

- A request is a session's `attention.set_at`. The daemon records each one it
  announces, in its state file, before sending, and never announces a
  recorded one again — not after a restart, an upgrade or a restore. The
  record is kept for as long as the request is open.
- Requests already open when a device opts in are not sent to it.
- Requests within three seconds of each other become one notification
  ("2 sessions need you"); one answered within those seconds is left out.
- A session is announced at most once a minute; a newer request is held, not
  dropped. A request af raises itself (a held launch dialog, unread task
  mail) that is re-stamped while still open is the same request and is not
  announced again.

The notification carries the session's id, its title and the reason or the
question's summary, cut to fit and with control characters removed, plus
the badge count: the sessions that need the user, by the app's rule (an
attention request or an open question to the human, on a ready or working
row). Every push must show a notification, so a request answered
elsewhere cannot lower the badge on its own: it is corrected when the app is
opened or becomes visible, and with the next notification.

**Sending.** A worker sends, never the request that raised it, the poll loop
or anything holding a lock. Each device is sent to on its own, so one whose
push service is unreachable delays neither the others nor the next request:
a 10 s timeout, at most two retries honouring `Retry-After` and only while a
request in the notification is still open, and a device the push service
reports gone (404/410) is removed. A send in flight ends when the daemon
stops. The endpoint comes from the client, so the daemon only calls an
`https` URL, follows no redirect, uses no proxy, and judges the address it
dials, after DNS: an IPv4 address must not be loopback, private,
link-local, CGNAT or the tailnet's; an IPv6 address must be global unicast
(`2000::/3`, less Teredo and documentation ranges), and a form that carries an
IPv4 address (mapped, NAT64 `64:ff9b::/96`, 6to4) is judged by that address.
The token's `aud` is the endpoint's exact origin.

**State.** `<AF home>/web-notifications.json`, mode 0600: the VAPID private
key, the devices and the record. If the file cannot be read, notifications
stay off and the log and the routes name the file; turning notifications on
after repairing or removing it works without a restart. If the stored key
cannot be read, a new one is made and every device must turn notifications
on again. The key, endpoints and device keys are
secrets. Logs name a device only by a short hash, errors never quote an
endpoint, and `af bug-report` does not collect the file.

## Examples

Health check:

```bash
curl --unix-socket ~/.agent-factory/daemon-http.sock http://localhost/v1/health
# {"data":{"ok":true},"error":null}
```

List every session (all repos):

```bash
curl --unix-socket ~/.agent-factory/daemon-http.sock \
  http://localhost/v1/Snapshot -d '{}'
```

Send a prompt into an existing session:

```bash
curl --unix-socket ~/.agent-factory/daemon-http.sock \
  http://localhost/v1/SendPrompt \
  -d '{"title":"fix-auth","prompt":"run the tests and report failures"}'
# {"data":{"ok":true,"status":"delivered"},"error":null}
```

List tasks (no body needed):

```bash
curl --unix-socket ~/.agent-factory/daemon-http.sock http://localhost/v1/ListTasks -d '{}'
```

Wrong verb → `405`:

```bash
curl -i --unix-socket ~/.agent-factory/daemon-http.sock http://localhost/v1/ListTasks
# HTTP/1.1 405 Method Not Allowed
# {"data":null,"error":{"message":"method GET not allowed; use POST","daemon_rejected":true}}
```

Oversize body → `413` (rejected, never processed):

```bash
head -c 20000000 /dev/zero | tr '\0' 'a' \
  | curl -i --unix-socket ~/.agent-factory/daemon-http.sock \
      http://localhost/v1/AddTask --data-binary @-
# HTTP/1.1 413 Request Entity Too Large
# {"data":null,"error":{"message":"request body exceeds 16777216-byte limit: …","daemon_rejected":true}}
```

## Relationship to the CLI

The HTTP API and `af sessions` / `af tasks` are two front-ends over one daemon
core. Prefer the CLI for interactive and scripting use — it handles daemon
startup, `--repo` resolution, and flag validation for you. Reach for the HTTP
API when you want to call the daemon from a language or tool without shelling
out to `af`, from inside an agent, or from a small local service. Both emit the
identical `{data, error}` envelope, so a consumer written against one reads the
other unchanged.

### Task completion choices

`POST /v1/ListOnComplete` accepts `{}` and returns
a shared-envelope payload whose `values` array contains `{value, hint}` options,
for example `{"value":"kill","hint":"deletes the run's session and its branch — permanent"}`.
Values follow
`task.OnCompleteValues()` order, least destructive first. Clients should render
this catalog rather than copy the enum or consequence wording. The default is
the first option. Send `on_complete` on the task in `AddTask`, or on `update` in
`UpdateTask`; send the selected verb unchanged. The store canonicalizes keep to
empty on both create and update. Completion policies apply only to spawned
sessions, so tasks with `target_session` must use empty.

### Task delivery mode

A task's `deliver` field is `"mail"`, `"prompt"`, or absent (empty) for the default. Send
it on the task in `AddTask`, or on `update` in `UpdateTask`, where `""` returns a task to
the default. The store keeps each value as sent, refuses an unknown mode, and refuses
`"mail"` on a task without a `target_session` that can receive mail. The default resolves
at each run: mail when the target's launch command (with `program_overrides`) runs claude
or codex, the session is on the daemon's machine or holds a live af callback, it can own a
mailbox and the prompt fits the 64 KiB body limit, and a typed prompt otherwise. An
explicit `"mail"` to an existing target that cannot call back is refused. A mailed run stores its prompt
as mail from `task:<id>` to the target session and records `last_run_status: "mailed"`;
see [Delivering as mail](tasks.md#delivering-as-mail) for the full list of targets, the
wake and the needs-you flag.

A client must see `task_deliver_mail: true` on `/v1/health` (or, for a sandbox
credential, in `Snapshot`'s `capabilities`) before it sends `"mail"`: a daemon without
it drops the field and keeps typing the prompt. It must see `task_deliver_prompt: true`
before it sends `"prompt"`: a daemon without it stores prompt as the default, which a
later daemon mails.
