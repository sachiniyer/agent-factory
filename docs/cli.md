# The CLI

For scripting `af` — from a shell, a CI job, or another agent. After this page you
will know how a command picks its project, which groups emit JSON, and what each
verb does.

Everything the TUI does is also scriptable. The `af sessions` and `af tasks` command groups output JSON to stdout and errors to stderr, so they compose with `jq` and shell scripts. Pass `--json` to wrap output in a `{data, error}` envelope for structured error handling. The TUI and the CLI share the same state — you can mix them freely.

Run `af <command> --help` for the authoritative flag list of any command.

## Project scoping

Like the TUI and the web UI, **every `af sessions` and `af tasks` command is scoped to one project**. The rules are the same for all of them:

1. `--repo <path>` names the project explicitly, and always wins.
2. Otherwise the current directory's git repository is the project. A linked worktree resolves to its main repository, so a command run from inside a session's worktree still acts on the real project.
3. Outside a git repository there is no project context:
    - `sessions create` and `tasks add` **require** `--repo` — a new binding is never guessed.
    - Listing spans every project.
    - A `<title>` or task `<id-or-name>` resolves across projects, but a title — or a task name — held by several is ambiguous and errors rather than picking one.

Acting on another project always takes an explicit `--repo`. The read-only list
commands also accept `--all` as an explicit opt-in to span every project.

```bash
af sessions list              # this project's sessions
af sessions list --all        # every project's sessions
af sessions list --repo /repos/beta
af sessions list --live --max-age 24h --limit 50
af tasks list                 # this project's tasks
af tasks list --all           # every project's tasks
af tasks list --repo /repos/beta
```

!!! warning "These defaults changed (#1893)"
    `af tasks list` used to list **every** project's tasks; from inside a repository it now lists only that project's. Pass `--all` for the old behavior.

    `af tasks get`, `update`, `remove`, and `trigger` used to accept `--repo` and silently ignore it, so an id reached any project's task from anywhere. They now refuse an id owned by a different project and name the `--repo` that would reach it.

### Remote daemons

**Every `af sessions` verb follows `--daemon-url`/`AF_DAEMON_URL`** — reads and mutations alike, with the per-verb exceptions listed under [`af sessions`](#af-sessions). Rule 2 does not apply to any of them: your current directory names a repository on *this* machine, which says nothing about the daemon's projects. A bare `<title>` resolves across the remote's projects, while an explicit `--repo` still scopes — and for the verbs that name a project on the daemon (`create`, `backends`) it is required, as a path on the daemon's host. All `af projects` verbs and `af quota` follow the target too; paths they take are daemon-host paths sent as typed.

**Every `af tasks` verb follows the target too** (`list`, `add`, `get`, `show`, `update`, `remove`, `trigger`, `restart`). A remote target reaches that daemon's task routes and never falls back to this machine: a daemon that cannot be reached is an error rather than a local answer, a remote-targeted verb never starts a local daemon, and a daemon too old to serve one of the routes is refused by name and version rather than written around.

Two things work differently against a remote daemon, both because a path means something different on each host:

- **`--repo` no longer *scopes*** — `list`, `get`, `show`, `update`, `remove`, `trigger` and `restart` refuse it. A project's identity is derived by hashing its path on *this* machine, so filtering the daemon's tasks by it would silently match nothing whenever the two hosts hold the project at different paths: an empty list for a project that has tasks. Drop it — the id or name resolves across the daemon's projects, exactly as it does from outside a git repository locally: ids are unique, and a name held by several projects errors as ambiguous rather than picking one.
- **`--repo` still *binds*, and `tasks add` requires it.** There it names a path on the daemon's host, sent as typed and resolved there: `~` is not expanded and no local git probe runs. `tasks update --project-path` works the same way. The success line names the daemon URL beside the path, unabbreviated — `~/…` would read as your own file whenever the two hosts share a home layout. An omitted `--program` is left to the daemon's own `default_program` rather than resolved from your config.

```console
$ af tasks add --daemon-url http://box:8443 --repo /srv/projects/alpha \
    --name nightly --prompt "sweep" --cron "0 3 * * *"
{
  "daemon_url": "http://box:8443",
  "id": "a1b2c3d4",
  "project_path": "/srv/projects/alpha"
}
```

## `af` — the TUI

```bash
cd your-project    # a git repo
af                 # launch the TUI
```

| Flag | Description |
|------|-------------|
| `-p`, `--program` | Agent to run in new sessions, one of `claude`, `codex`, `aider`, `gemini`, `amp`, `opencode`, `devin`. To pass custom paths or flags, use `program_overrides` in the config instead — see [configuration.md](configuration.md#choosing-the-agent). |

## `af sessions`

All subcommands honor `--repo <path>` to target a project other than the current directory's (see [Project scoping](#project-scoping)), and `--json` to wrap output in the shared envelope.

Session titles are unique **within a project, not across projects** — the same name may exist in several repos at once. Every command that takes a `<title>` resolves it inside the repo named by `--repo`, falling back to the current directory's repo. With no repo context (no `--repo`, cwd outside a repo) a title held by exactly one session anywhere still resolves; a title held by sessions in several projects is ambiguous and reports an error naming them rather than picking one:

```
session "foo" exists in multiple projects: /repos/alpha, /repos/beta — pass --repo to pick one
```

Against a remote daemon (`--daemon-url`/`AF_DAEMON_URL`) **every `af sessions` verb is routed to that daemon** — it never falls back to the local socket and never spawns a local daemon, and a mutation whose outcome is uncertain (the request may have landed and only the reply been lost) is reported as such rather than re-sent. The transport is uniform; what differs is what each verb needs you to name:

- **Reads and title-scoped verbs** — `list`, `get`, `watch`, `preview`, `attach`, `kill`, `archive`, `restore`, `reparent`, `send-prompt`, `retry-limit`, `handoff`, tab create/delete/rename/reorder — ignore the current directory rather than sending it as a scope, since it names a repo on *your* machine, not the daemon's. A bare title resolves across the remote's projects.
- **`create` and `backends` require `--repo`** naming a path on the *daemon's* host, sent as typed and resolved there — absolute or `~/`, anything else refused. All `af projects` verbs follow the target the same way (a `<path>` argument is a daemon-host path sent as typed, and `delete` requires an explicit one).
- **Refused against a remote target** — `send-prompt --all` and `--create` (broadcast targets and create-time repo resolution are computed on this machine). `whoami` resolves the shell it runs in, so a remote target changes nothing for it. `archive --self` is not refused against a remote daemon: it archives the session a sandbox credential is bound to (the daemon reports it), and is refused only when the credential names no caller — an operator token, or a daemon older than `SnapshotResponse.Caller` that reports no caller field at all.
- **`prune`** — follows the targeted daemon, but against a remote takes only `--all`: a `--repo` or current-directory scope resolves against *this* machine's checkouts and could name a different project on the remote.

Caveat wherever `--repo` *scopes* rather than naming a daemon-host path: it becomes an id by hashing the path **as given on this machine**, so it only disambiguates when the daemon has that project checked out at the same absolute path. Prefer a bare title against a remote and let the ambiguity error tell you when to narrow it.

Session titles for **local, relocatable worktrees** must also map to distinct **archive directories within the project**, across live and archived sessions with af-owned worktrees. In-place (`--here`) sessions and legacy external worktrees do not claim archive directories because af cannot relocate them. Archive directory names must be unique under Unicode case folding and Unicode normalization (NFC) on every platform: `Feature` / `feature` and composed / decomposed `Café` collide. This deliberately stricter comparison keeps a repo’s naming rules consistent on Linux and macOS; the on-disk spelling stays unchanged. Off-box sessions (Docker, SSH, and remote hooks) do not claim local archive directories. For example, `feature/login` and `feature-login` both map to `feature-login`, so creating the second is refused with the colliding title. If an archive destination is already occupied, archive refuses before stopping tabs and names the directory and its recorded owner; the session stays live.

One exception to per-project titles: **remote hook** sessions share a global name namespace, because the slug reaches `launch_cmd`/`delete_cmd` verbatim and external provisioners key real sandboxes on it — see [remote-hooks.md](remote-hooks.md#session-names).

```bash
af sessions list [--all] [--live] [--status <state>]      # list and filter daemon-side
af sessions get <title>                                   # fetch one session
af sessions create <title> [--prompt "..."] [--program <agent>] [--here]
# --name <title> remains an alias for existing scripts
af sessions send-prompt <title> "..."                     # append a prompt; report observed delivery status
af sessions send-prompt <title> "..." --create            # send-or-create; report observed delivery status
af sessions tab-create <title> --kind shell               # spawn the same bare $SHELL Terminal tab the TUI/web opens
af sessions tab-create <title> --command "<cmd>"          # spawn a process tab in the session's worktree
af sessions tab-create <title> --kind web --port 5173     # web/iframe tab pointing at a localhost dev server
af sessions tab-create <title> --kind vscode              # VS Code editor tab on the session's worktree
af sessions tab-delete <title> --name <tab>               # delete a single tab (the daemon won't respawn it)
af sessions tab-rename <title> --name <tab> --new-name <n>   # rename a tab's handle
af sessions tab-reorder <title> --name <tab> --index <n>     # move a tab in the order
af sessions tabs create <title> --command "<cmd>"         # alias for tab-create (hyphen verb still works)
af sessions tabs create <title> --kind web --url <url>    # alias for tab-create (hyphen verb still works)
af sessions tabs delete <title> --name <tab>              # alias for tab-delete
af sessions tabs rename <title> --name <tab> --new-name <n>  # alias for tab-rename
af sessions tabs reorder <title> --name <tab> --index <n>    # alias for tab-reorder
af sessions preview <title>                               # snapshot the session's pane
af sessions watch <title>                                 # block until the agent is idle (fleet form with no title)
af sessions attach <title>                                # attach interactively (foreground)
af sessions whoami                                        # report the session this shell is inside
af sessions archive <title>                               # default done action: restorable later
af sessions archive --self                                # archive the current session (resolved via whoami)
af sessions handoff <title> [--to <agent>] [--account <name>] [--brief <mission>]
af sessions handoff <title> --backend hook [--brief <mission>]   # move a local session to a provision_cmd sandbox
af sessions retry-limit <title>                           # retry a limit resume or inspected, unconfirmed handoff
af sessions kill <title>                                  # permanently destroy + prune owned branch
af sessions kill --id <stable-id>                         # same, targeted by the session's stable id
af sessions kill --forget-record <title>                  # drop ONLY af's record for a session af cannot kill; nothing on disk touched
af sessions restore <title>                               # restore an archived/lost/dead session
af sessions reparent <title> --to <parent>                # move a session and everything below it under <parent> (same project)
af sessions reparent <title> --top                        # move it to the top layer; a stored report_to is unchanged
af sessions prune --older-than 720h [--all]               # list disk reclaimable from old archives (dry run — af writes nothing)
af sessions prune --older-than 720h --apply [--yes]       # delete the worktrees the plan lists (branch kept; row stays a pruned tombstone)
af sessions prune --id <stable-id> --older-than 30d --apply --yes  # one session; exits non-zero naming the reason if it is skipped
af sessions prune --older-than 720h --forget-record       # mark skips af takes on identity grounds; with --apply, drop those rows' records only
```

Flags:

- `list`: `--all` spans every project's sessions explicitly; it is mutually exclusive with `--repo`. `--live` excludes archived rows, including task-spawned archives. Repeat `--status` to select one or more lifecycle states (`running`, `ready`, `lost`, `dead`, `archived`, or `limit-reached`); repeated values are ORed, while `--live`, `--max-age`, and `--limit` compose as additional constraints. `--max-age <duration>` keeps sessions created within that age (for example `24h` or `7d`), and `--limit N` returns at most N rows after filtering in the existing stable order. Every filter is applied by the daemon before transfer; with no filter flags, output is unchanged. If no daemon is running, the same semantics are applied to the local disk fallback; a daemon that is up but not yet answering is reported as not ready for an all-projects read rather than answered from disk, since the on-disk records can lag its live state for a scope that spans every project. Each listed row also names its own enums — `status_name`, `liveness_name`, and `tabs[].kind_name` beside the unchanged integers — so the value to pass back to `--status` is in the output rather than only in this page (`liveness_name` is the one `--status` matches, and it round-trips exactly; `status_name` names the older single-axis integer and is not a filter value — see [the JSON API's session state names](http-api.md#session-state-names)).
- `create`: takes `<title>` positionally; `--name <title>` remains an alias for existing scripts. `--prompt` sends an initial prompt, and `--program` selects the agent enum (defaulting to the configured `default_program`). `--here` (alias `--in-place`) attaches the session to the repo's **existing working tree at its current branch** instead of cutting a new worktree+branch: the agent runs in the repo root, no branch is created, and killing the session never removes the working tree or branch. Requires a git repository (the current directory, or `--repo`); incompatible with remote sessions. Any title is allowed, including `root` — the reserved root-agent title was removed in [#8247](https://github.com/sachiniyer/agent-factory/issues/8247).
- `send-prompt`: adds `status` to its existing `{"ok":true}` acknowledgement: `delivered`, `not-delivered`, `sent-unverified`, or `could-not-confirm`, from the daemon's bounded delivery observation. `sent-unverified` means tmux accepted the paste and Enter while a readable pane did not render exact content proof; `could-not-confirm` means the observer itself was unavailable. Two bounded repairs run inside the delivery before the final status is reported: an observed-absent (`not-delivered`) outcome is redelivered once after a short wait, and a prompt still staged in the composer shortly after Enter, with nothing else drawn since, gets one more Enter (never a second paste). If a remote session's agent-server refuses the connection, nothing was sent: af wakes its host and the command waits up to 5 minutes, then sends the prompt once the session answers again (re-checking that it is the same session, still live, and not parked at a usage limit). If the host does not come back in time, the command fails with `prompt not delivered, nothing was sent` and a non-zero exit, so sending it again is safe. Stopping the command during that wait (Ctrl-C, or a caller's timeout shorter than 5 minutes) is safe too: once the command is gone, af sends nothing. A staged prompt that cannot then be shown to have left the composer earns the `sent-unverified` verdict. That verdict is then re-checked for a bounded window and promoted to `delivered` on positive evidence bound to this send — the agent's own in-turn chrome beginning after it; an emptied composer, a changed pane, or an agent that was already busy is not evidence, and `could-not-confirm` is never promoted. `--create` auto-creates the session if it doesn't exist; `--program` picks the agent when creating (a newly started session is `could-not-confirm` because that path has no pane observation).
- `tab-create`: creates a new tab in a session. `--kind shell` starts the user's bare `$SHELL` through the same daemon operation the TUI and web use. Its canonical kind/base name is `shell`; `Terminal` is the presentation-only UI label, and `--name`/`--command` are rejected for this kind rather than ignored. Shell, process (the default), and VS Code tabs all reject `--url`/`--port` rather than ignoring them. By default, `--command` is run in the worktree as a process tab; `--name` sets the tab's name — the handle the other tab verbs address it by, not the label the TUI renders (defaults to the command's basename; sanitized to `[A-Za-z0-9_-]`, then auto-suffixed `-2`, `-3`, … on collision, so the name you pass is not always the name you get). With `--kind web`, creates an iframe tab targeting `--url` (or `--port` as a localhost:<port> convenience) instead. With `--kind vscode`, creates a VS Code editor tab on the session's own worktree — it takes no target, so `--url`/`--port`/`--command` are rejected, and it needs `code-server` (or `openvscode-server`) installed, which af detects rather than bundles. Both are browser panes with no PTY — see [web.md](web.md). With `--kind docs`, creates the web UI's proposal editor for a proposal of the session's project: it requires `--proposal <slug>` and rejects `--url`/`--port`/`--command`, and the TUI opens the docs read-only on `Enter`/`o`; the editor is web-only; `af proposal start` and `attach` create this tab for you. The resolved tab name is printed as `{"name": "..."}` so scripts/agents can address it. The tab persists and reconnects across a daemon/`af` restart like every other tab — except that a process tab's command runs once at creation and af never runs it again. A command that exits non-zero immediately (a mistyped name, exit 127) fails `tab-create` with its status and last output, and no tab is added. Across a restart af reattaches to the process tab's pane: a running command keeps running, and a finished one keeps its output and records `exit: {status, status_known, at}` on the tab row in `af sessions get`. A process tab whose tmux session is gone entirely restores inert. In an account-scoped session, af stops a running process tab it did not start under the session's account (once, at restart), and an account swap stops every running process tab; neither re-runs the command, and the row's `exit.stopped_by` (`account-scope` or `account-swap`) says why. A finished process tab with nothing left running is kept through both, and archive and kill tear it down like any other tab. An off-box session (docker/ssh/sandbox/hook) admits web and docs tabs: a metadata-only row needs no PTY and spawns no process — and a docs tab needs nothing from the workspace at all, since it edits a proposal in the daemon's own store. An external HTTPS URL is framed directly; a loopback target (including `--port`) is served from the session's own workspace through the agent-server port relay. A VS Code tab opens the editor running on the session's host, rooted at the workspace and relayed through the agent-server (code-server or openvscode-server must be installed there). Shell and process tabs are version-gated on the session's agent-server: when it advertises `tab-api` on `/v1/health`, the session admits them and they run on the session's host (the agent-server creates the tab under the daemon's stable id, and the daemon keeps a roster row whose terminal rides the id-addressed stream); an older agent-server without `tab-api` keeps the refusal, because those kinds then need a daemon-side worktree the off-box session does not have. Plain-HTTP external URLs cannot be framed by the HTTPS web UI.
- `tab-delete`: the counterpart of `tab-create` — `--name` (required) selects the tab to delete. Pass the tab's **name** (as reported by `af sessions get`), not the label the TUI tab bar shows: agent and shell tabs render a fixed `Agent`/`Terminal` that is not their name (`agent`/`shell`). A miss lists the tabs that exist with both spellings, so a wrong name is a next step rather than a dead end. The tab is removed from the daemon's session state and any backing tmux window is killed; the removal is persistent (the daemon won't respawn it, and it doesn't return on restart). The deleted tab's name is printed as `{"name": "..."}`. The agent tab can't be deleted — use `af sessions kill` to tear down the whole session. An **archived** session's tabs can't be deleted either (its preserved web-tab URLs must still be there for `restore`) — restore it first. Targeting a missing tab or session is an error. On remote sessions, web tabs can be deleted, renamed, and reordered; shell and process tabs can be too when the session's agent-server advertises `tab-api` (a delete closes the tab on the session's host), and an older agent-server without it never admits those kinds.
- `tab-rename`: renames a tab's handle — `--name` (the tab to rename) and `--new-name` are both required. The new name is sanitized and collision-suffixed exactly like `tab-create --name`, with one difference: a `--new-name` that sanitizes to nothing is an error rather than falling back to a default name. The resolved name prints as `{"name": "..."}`. Only web, process, VS Code, and docs tabs can be renamed — those are the kinds that display their name; the agent tab always shows `Agent` and shell tabs always show `Terminal`, so renaming one is refused. The rename persists across a daemon/`af` restart and does not disturb the tab's running process. On remote sessions, web tabs can be renamed, and so can process tabs when the session's agent-server advertises `tab-api`; archived sessions must be restored first.
- `tab-reorder`: moves a tab — `--name` and `--index` are both required. `--index` is the destination slot, 0-based, counting the tab bar left to right, and read as the tab's *final* position. Slot 0 is reserved for the agent tab: it can't be moved, and no tab can move in front of it. The new order persists across a daemon/`af` restart and disturbs no tab's process. On remote sessions, web tabs can be reordered, and so can shell and process tabs when the session's agent-server advertises `tab-api`; archived sessions must be restored first. Prints `{"name": "...", "index": <n>}`.
- `tabs {create,delete,rename,reorder}`: additive noun-subcommand aliases — `af sessions tabs create` == `af sessions tab-create`, and likewise for `delete`, `rename`, and `reorder` (same flags and output). The hyphen verbs are kept for existing scripts; nothing is renamed. There is no `tabs list` — list a session's tabs via `af sessions get`.
- `watch`: blocks until a session's agent is idle and awaiting input, then exits 0 — idle does not mean the work succeeded. It polls the daemon's snapshot every `--interval` (default 2s) and exits non-zero if the session reaches a state it cannot leave on its own (lost, dead, or archived), if it disappears, if af has confirmed its agent-server unreachable (`unreachable.since` is present and `unreachable_confirmed_at` is no earlier than it; a lost, dead or archived session reports that state instead), or if `--timeout` elapses first (default 30m). With no `<title>` (or `--all`) it watches every session in scope and returns on the first stop-state change or disappearance, printing which session and why; that fleet form is edge-triggered, so a session already idle when you call does not fire unless `--include-current` is passed to report the starting snapshot (archived sessions are omitted from it — inert by construction — while a session archived *while* you watch is still reported). The fleet form's stop reasons are `idle`, `usage-limited`, `lost`, `dead`, `archived`, `killed`, `gone`, `unreachable` (the confirmed outage that ends the single-title form; an unconfirmed blip is not reported, and a session that answers again is reported on its next stop), and `unknown`. Unlike the single-title form, a reported fleet event still exits 0 — even on `lost`, `dead`, `archived`, `killed`, `gone`, or `unreachable` — so automation must branch on each event's `reason` rather than the exit status; only a polling error or `--timeout` is non-zero. With `--json`, the single-title form emits the final session record; the fleet form emits `{"events": [...]}`, each event naming the session, its stop reason, and — except on `gone` — the nested session record.
- `archive`: the default way to finish with a session. It tears down the session's tmux and **moves its git worktree** out to the global archive directory (`<AGENT_FACTORY_HOME>/archived/<repoID>/<title>/`), preserving the branch and any uncommitted changes. The session is not deleted — it becomes a quiescent **archived** row that survives restarts and is never auto-restored. Shell/process tabs do not survive the archive (their processes are torn down), but **web tabs do** — their target URLs are preserved and render again on `restore`. While archived they are inert: the tab shows a placeholder rather than loading, and it can't be deleted. On success it prints the archived session's record — the same JSON `af sessions get <title>` prints, with `status_name`/`liveness_name` reading `archived` — plus `archived_path`, the relocated worktree's location for a local archive; where an off-box session's work went is the record's `archived_workspace` field. An `ssh` or `sandbox` session publishes nothing by default: the agent stops and the workspace stays on its host, owned by the archived row (the output names where). Pass `--push` — or use `docker`/`hook`, which always push and reap — to push the branch to `origin` and tear the sandbox down instead. Such an archive first asks the sandbox which files of the session's proposal working copy were never checkpointed and refuses while there are any, naming them; run `af proposal checkpoint` in the session, or pass `--force` to drop them. The agent keeps running until the teardown, so stop it first if it is still editing the proposal. Restoring a session archived without a push reattaches that workspace — the tree, index and ignored files come back exactly as archived and the agent resumes its conversation; nothing is cloned, pushed or re-hooked. A session run under a synced account starts a fresh conversation on that restore instead, since that account directory is removed on archive (see [backends](backends.md#archive-and-restore)). If the host proves the workspace gone, restore re-provisions onto the recorded branch or fails. Not available for in-place (`--here`) sessions (they don't own a relocatable worktree). Bring it back with `restore`. Pass `--self` instead of a `<title>` to archive the current session — it resolves the caller's own session the way `whoami` does, so an agent can archive itself once its work is done; `--self` and a `<title>` are mutually exclusive, and it errors with an actionable message when not run from inside a session.
- `handoff`: continues a session under another agent, another account, or both, in the same worktree and branch. Supply `--to <agent>`, `--account <name>`, or both. With `--account` alone, the current agent stays selected; the account must differ from its current account, except to retry a committed account swap (naming the swap's recorded target). With `--to` alone, the target must be a different supported agent. The selected account must be registered for the agent the target's resolved command runs and, on a local session, not currently walled in the limit ledger — an off-box account rotation does not re-check the ledger. An account handoff moves the session's pin to that explicit account; it does not enable automatic rotation. A scoped session changing agents needs `--account` to name the incoming agent's account whenever the target's resolved command can carry one — account names belong to one agent — while a target whose resolved command has no account support drops the scope and reports the drop on `from_account`. Admission classifies the *resolved* command rather than the enum, so `program_overrides` moves a target between the cases: `aider` redirected to `codex` requires a codex account, and `codex` redirected to `aider` drops the scope — while a resolved command af cannot classify as an agent at all refuses rather than drop the pin on an unproven answer. The drop is one-way: a later handoff back to an account-capable agent does not restore it, so name the account again with `--account`. A scope-dropping handoff restarts only the agent pane — shell, process, and VS Code sibling tabs keep running under the dropped account's environment, so the handoff is refused until those tabs are closed. An ambient session can use `--to` alone to remain ambient, or combine `--to` and `--account` to select a registered target-agent account. The session keeps its identity, task binding, and uncommitted work. Agent conversations are not portable between providers, so a different-agent handoff delivers a **mission brief** describing the goal and outgoing work (`git log`/`git diff` on the branch). A same-agent account handoff continues the task on the selected account; for claude and codex on a local worktree it keeps the conversation by copying it into the new account's home and resuming it, and if that copy cannot be made the new account starts fresh with a brief that says why. An off-box (listed-host sandbox) account swap cannot reach the previous account's transcript and always starts a fresh conversation with a notice saying why. An account swap also stops every running process tab — once, and the swap never re-runs its command; the stopped row's `exit.stopped_by` records `account-swap` on `af sessions get`. Use `--brief` to replace a stale stored goal. The recorded branch tip is frozen after the outgoing runtime stops and before the replacement starts, marking the attribution boundary between their work — except an off-box account rotation, which writes no handoff record and no branch tip. Prints `{"ok": true, "title": "...", "from": "claude", "to": "claude", "from_account": "work", "to_account": "personal", "head_sha": "...", "conversation": {"carried": true}}`; account fields are omitted for ambient identities, and `head_sha` is absent on an off-box account rotation. The `conversation` object says whether the replacement resumes the previous conversation — `{"carried": true}` — or starts fresh, with `carry_failure` naming why (a copy that could not be made, a sandbox store af cannot reach, or a different program that cannot read its predecessor's transcript); a completed handoff's ledger entry keeps the same answer under `af sessions get`. Local-worktree sessions, ssh/sandbox sessions whose agent-server advertises `agent-swap`, and an already account-scoped listed-host ssh/sandbox session whose agent-server advertises `account-swap` (same-agent `--account` only, rotating its existing scope) can be handed off in place; a cross-agent `--to` on an account-scoped sandbox session, and any handoff on docker or hook sessions, cannot yet. See [usage-limits.md](usage-limits.md#hand-off-to-another-agent).
- `handoff --backend hook`: moves an idle local session to a `provision_cmd` hook sandbox, keeping its title, mailbox, parent, account and branch. It cannot be combined with `--to` or `--account`; that refusal comes before the daemon is asked. A claude or codex conversation moves too: it is copied into the sandbox and verified there, never over a different file already in the sandbox's store, and counted as carried once the sandbox's launch reports it resumed it; the agent then gets a short notice (plus `--brief`). The local transcript stays where it is. Any other agent, or a copy that fails, starts fresh with a brief (`--brief`, or the stored prompt), and `conversation.carry_failure` says why; the move's ledger entry under `af sessions get` (`reason: "backend move"`, `from_backend`, `to_backend`) keeps the same answer. Uncommitted and untracked files move; ignored files do not, and stay in the old worktree, which is kept and named in `left_behind`. A move takes minutes; the command says on stderr that it started and what it waits for. Prints `{"ok": true, "title": "...", "from": "claude", "to": "claude", "from_backend": "local", "to_backend": "hook", "workspace": "...", "left_behind": "...", "head_sha": "...", "conversation": {"carried": true}}`, and one line on stderr saying where the session runs now and where the old worktree was left (neither line under `--json`). A held move (the sandbox could not be confirmed gone, so no agent runs) is an error with a non-zero exit, not `"ok": true`; a move whose brief delivery is unconfirmed succeeds with a `warning`. Ctrl-C stops only the waiting: the move goes on in the daemon, and `af sessions get` shows it. A daemon that predates the move refuses with "upgrade af and restart the daemon". Held moves, moving back, and the downgrade limit are in [backends.md](backends.md#moving-a-local-session-to-a-hook-sandbox).
- `retry-limit`: resumes a session parked at a provider usage-limit wall or explicitly retries an agent or account handoff whose mission delivery could not be confirmed. It calls the same daemon recovery action as the TUI's `c` key and the web's Retry button: an exited agent is re-spawned when necessary and the pending prompt is re-delivered (or `continue` when a limit-blocked interactive session has no stored prompt). For an unconfirmed handoff, inspect the pane first: the initial submission may already have landed, automatic redelivery is suppressed, and this command is the operator's override — pass `--delivered` instead when the pane shows the mission already landed, to retire it without resending. A startup-unknown agent handoff parked at its limit is a third outcome, not a resend and not a restart: the daemon queues the mission into the session's stored prompt for the next limit resume. That committed transfer still exits 0, and prints a `"note"` field naming how the send happens — the scheduled retry when `limit_auto_resume` is on, or an explicit `c`/`retry-limit` when it is off (the default). The TUI's `c` picker offers the same verb as **Queue for limit resume** and the web pane header as the **Queue for limit resume** button. Prints `{"ok": true, "title": "...", "conversation": {"carried": true}}` — the `conversation` object says whether the agent serving the session afterwards resumes its previous conversation (`carried` with no `carry_failure`) or starts fresh, with `carry_failure` naming why: the committed account swap's carry, the recorded conversation id, a worktree-scoped resume, or a retry that had no recorded conversation id to resume and came up clean rather than guessing at the account's latest. For a sandbox session the answer is whatever the sandbox's own recovery reported: `carried` only when the in-place relaunch it performed resumed this session's own conversation, and `carry_failure` otherwise — a re-provision, a fresh start, or an older sandbox build that sent no report. It refuses a session with neither recovery obligation. If delivery succeeds but its final disk settlement is still pending, the success also carries `"warning": "..."`; the mission landed, so do not retry it. See [usage-limits.md](usage-limits.md#manual-retry).
- `kill`: permanently deletes a session: stops its terminals, deletes the stored row, and removes only the worktrees and branches af owns — user-owned resources stay. Deletion is permanent; uncommitted or unmerged work in af-owned resources may be lost. Use `af sessions archive <title>` to keep it restorable instead. `--force` is accepted but has no effect (kept for backward compatibility). `--id <stable-id>` targets the session by its stable id instead of `<title>`. `--forget-record` is the escape hatch for the rows af cannot otherwise kill (#8265): it drops ONLY af's session record — the instance row, tombstone, and kill-retry/needs-operator bookkeeping — and nothing on disk (no delete, no move, no `git worktree remove`, no branch deletion, no registration change). Only rows whose kill cannot succeed are eligible — a kill that refuses on worktree identity, the needs-operator state `af doctor` reports, or a lost/dead row — while a live, ready, or cleanly killable session is refused with "use `af sessions kill`", so the flag never becomes a lazy kill. Before dropping the record af probes every recorded tmux handle — a still-live tmux session, an unanswerable probe, or a prune already in flight refuses the forget, since dropping the record would strand them. It prints the workspace path, the occupant (the checked-out branch, or "unregistered"), the tmux handles probed not-live, and the note "left in place — inspect and remove by hand"; the daemon also logs a durable line naming the id, title, workspace and branch so the orphan can be found after the record is gone. For an off-box session (ssh, sandbox, docker, hook) the workspace lives on its runtime: the report names the host and the workspace directory on it, never the daemon's local checkout, and the occupant reads "unknown" — af probes nothing off-box. An ssh, sandbox or hook session whose kill is already recorded but cannot finish is eligible too (#8339): use it after you have destroyed the sandbox through its provider, since af takes your word that it is gone. af then also clears its own files for that session on this machine (its tunnel socket, and its pinned host key when no other session needs it), prints the `--name` label the hook scripts were given as `sandbox_label`, and logs the remote host and session directory it could not verify. A kill that af has recorded but cannot finish stays in the TUI and the web as **[kill pending]** with its age, its failed attempts and the last cause; once the cause looks permanent the row also names the command that ends it, and `kill_pending` on `af sessions get` and `list` [carries the same facts](http-api.md#pending-kill) (#8381).
- `restore`: restores an **archived**, **Lost**, or **Dead** session. Archived sessions move their worktree back next to the repo, re-register it, re-spawn the **agent** (shell/process tabs are not restored — their processes were torn down at archive time; **web tabs come back** with their target URLs, since a web tab is just a URL and has no process), and mark the session running. Lost/Dead sessions recover in place, rebuilding a missing worktree when possible and resuming the recorded agent conversation when required. In a worktree af created for the session, a claude or codex session's recorded conversation is resumed only while it is still the newest one there. af follows a codex session to a thread it starts with `/new`, and a claude session to the conversation a `/clear` or `/resume` puts its agent tab on (af's Claude plugin reports it from a `SessionStart` hook that never delays Claude's start), so restore resumes that conversation. A switch af didn't see (the daemon was down, or af had paused following it, as it does during a handoff, for longer than the hook keeps retrying) starts a fresh conversation instead, and af's log says why. A claude or codex session working in your own checkout (`--here`) resumes its recorded conversation regardless, since your own agent and other sessions write conversations there too. For claude, when a newer conversation exists in that directory and the pane's own Claude never reported which conversation it is on (an older af, or a report that never arrived), af's log says the resume may be reopening an older conversation than the one the pane was last in. A recorded claude conversation no transcript store holds any more (Claude never filed it — for example, an incoming handoff pane that died before its first prompt — or its retention deleted the conversation) is started on the same id rather than resumed; af's log says which happened. Prints `{"ok": true, "title": "...", "worktree_path": "..."}`. Fails if the session is not restorable, or if its origin repo is gone (an archived worktree is left intact for manual recovery). Honors `--repo` like `kill`.
- `prune`: the manual reclaim for archived sessions (#5136) — an archive keeps its moved worktree forever, and the dry run tells you what reclaiming it would give back. **Without `--apply`, af writes nothing** — no deletion, no record update, no git write — so it is safe to run at any time. **`--apply` (#5189) prints the same plan, asks you to confirm it** (`--yes` confirms non-interactively — required when stdin is not a terminal), **then deletes exactly the worktrees the plan listed** — the same verdict re-made under each session's lock just before it deletes. The branch is always kept and the session row stays as a **pruned tombstone** naming the branch: `restore` refuses it and says where the work is, a partly-failed run reports `incomplete` rows that a re-run finishes, and a refusal names the first offending paths so you can clean up and re-run. Nothing outside the archived worktree is touched — provider transcripts and other sessions' registrations are left alone. It reads the running daemon's in-flight claims and will not spawn one — a read must not write even a socket or a log — so with no daemon up it refuses with guidance; pass `--daemon-url` or start `af` first. `--older-than <duration>` is required (there is no default retention; e.g. `30d` or `720h` for thirty days) and is measured from each session's **archive time** — the `archived_at` field, falling back to `updated_at` on rows archived before it existed. Scope follows the project rules: `--repo`, the current directory's project, or `--all` for every project (`--all` and `--repo` are mutually exclusive); outside a project and without `--all`, it refuses rather than guessing. Against a **remote** `--daemon-url`/`AF_DAEMON_URL`, only `--all` is accepted — a repo scope resolves against *this* machine's checkout paths and could name a different project on the remote. Prints `{"ok": true, "archived_before": ..., "candidates": [{"id", "title", "repo_id", "branch", "archived_at", "reclaimable_bytes"}...], "skipped": [...], "reclaimable_bytes": ...}` — `candidates` lists each archived session a reclaim would remove, `skipped` lists every refused row with its reason (a row marked `"interrupted": true` had an earlier apply not finish; re-running completes it from its durable intent). An apply run also reports `"applied": true`, `"pruned"`, `"incomplete"`, `"reclaimed_estimate_bytes"` (an up-to sum, never measured free space), and `"free_bytes_before"`/`"free_bytes_after"` — the measured free space on the archive filesystem around the run. `reclaimable_bytes` counts **allocated** disk blocks (`st_blocks` × 512, like `du`) — sparse holes and hard links whose other end lives outside the tree are not counted. It is an upper bound on what a reclaim frees: extents shared with a copy-on-write reflink clone outside the tree are still counted, so on Btrfs/XFS the free space recovered can be less than the total. A row is **refused rather than counted reclaimable** when it is live/lost/dead/in-flight, when it still owes an **undelivered handoff mission** — the takeover brief from its last handoff never confirmed delivery, so reclaiming would destroy it (restore the session to resolve it first), when its archive move is incomplete, when its worktree still holds **uncommitted or gitignored** files (an ignored `.env` exists nowhere else — restore the session or clean the tree first), when the occupant at the recorded path cannot be verified as that session's own worktree, when the record carries no branch for the kept-recovery-handle promise or the recorded branch no longer exists in the origin, and when the origin repository is gone — the archived tree may then be the work's last copy. `--forget-record` is the prune counterpart of `kill --forget-record` (#8265): on a dry run the skipped entries it applies to are marked `"forgettable": true`, and on an `--apply` run those rows' af records are dropped while their directories are left in place — the run lists them under `"forgotten"` with each workspace path, occupant, and the left-in-place note, and a row whose record could not be dropped stays in `skipped` with the failure named.

## `af tasks`

Tasks deliver a prompt to an agent automatically — on a cron schedule or whenever a long-running watch script emits a stdout line. Full semantics (trigger × delivery matrix, watch-script contract, status model) live in [tasks.md](tasks.md). All subcommands honor `--repo <path>` and `--json`, follow the shared [project scoping](#project-scoping) rules, and honor `--daemon-url`/`AF_DAEMON_URL` — see [remote daemons](#remote-daemons).

```bash
af tasks list [--all]
af tasks add --name <n> --prompt <p> --cron "0 9 * * *" [--target-session <title>] [--program <agent>]
af tasks add --name <n> --watch-cmd <cmd> [--prompt "... {{line}} ..."] [--target-session <title>]
af tasks get <id-or-name>
af tasks show <id-or-name>     # human-readable: schedule health and audit trail
af tasks update <id-or-name> [--cron ...|--watch-cmd ...] [--prompt ...] [--target-session ...] [--project-path <repo>] [--program <agent>] [--enabled true|false]
af tasks restart <id-or-name>  # reload an edited watch script (watch tasks only)
af tasks trigger <id-or-name>  # run a cron task immediately (cron tasks only)
af tasks remove <id-or-name>
```

`<id-or-name>` accepts a task's id or its exact name — the same name `af tasks list` and the UIs display. An exact id match always wins: a name that collides with another task's id still resolves to the id, so it can never redirect the command to the wrong task. Otherwise the name resolves only when exactly one task in scope carries it. A name shared by several in-scope tasks is refused and the error lists each match's id — pass one of those. A name held only by another project's tasks is refused and names the `--repo` that would reach it.

`af tasks show` answers "is this thing actually running?": the trigger, whether the daemon has it armed, when the live scheduler entry fires next, whether it has missed scheduled runs and how many, and the bounded audit trail of who created, updated, enabled, disabled, or manually triggered it. The same facts ride `af tasks list`/`get` as the `overdue`, `missed_occurrences`, `next_run_at`, `arming` and `audit` fields, and `af doctor` raises a WARN row for any task that has stopped firing. See [tasks.md](tasks.md#is-it-actually-firing).

Exactly one of `--cron` / `--watch-cmd` per task. On `update`, setting one trigger clears the other. `--target-session ""` explicitly reverts to create-a-session-per-run; omitting the flag leaves it untouched. `--project-path` moves the task to that repository; `--repo` still names the task's current project for authorization. `--program` accepts the same agent enum as `tasks add`; omitting it keeps the task's current program.

A watch command is started again on every daemon start, upgrade and crash recovery, and af does not drop repeated lines. It should print only new events and keep its own cursor, or it repeats whatever it prints on startup — see [Restarts run the command again](tasks.md#restarts-run-the-command-again).

### Project binding

A task is bound to exactly one project when it is created, and every run's worktree is created inside it. The binding comes from `--repo`, or from the current directory's project. The two flags on `update` do different jobs: `--repo` scopes *which* task may be edited and never re-binds one, while `--project-path <repo>` moves the task to another existing git repository — that path becomes both its new working directory and its project binding. So `af tasks update <id-or-name> --repo /repos/alpha --project-path /repos/beta` authorizes the task in alpha and moves it to beta.

The project a task belongs to is recorded as an id resolved when the task is bound, not re-derived from its path on each read. This is why deleting a directory a task points at — a subdirectory or a linked worktree — never hides the task from its own project.

If another client re-binds a task to a different project while a command is acting on it, the command is refused rather than applied to the moved task:

```console
$ af tasks remove a1b2c3d4
{"error":"task \"a1b2c3d4\" was re-bound to a different project while this command was running
 (expected /repos/alpha, now /repos/beta) — nothing was changed; re-run the command to act on it
 in its current project"}
```

Nothing is changed when this happens, and re-running acts on the task where it now lives.

`tasks add` reports the resolved binding, so you can check it is the project you meant:

```console
$ af tasks add --name nightly --prompt "sweep" --cron "0 3 * * *"
{
  "id": "a1b2c3d4",
  "project_path": "/repos/alpha"
}
```

Because the binding is inherited from the current directory, running `tasks add` inside a **throwaway clone** of a repository binds the automation to the clone rather than to the real project — the task's sessions then appear under a project nobody looks at. Creating a task from a clone that lives inside `AGENT_FACTORY_HOME` is refused for that reason; pass `--repo` to name the intended project. Session worktrees under `AGENT_FACTORY_HOME` are unaffected: a linked worktree resolves to its main repository, so an agent adding a task from inside its own session binds to the real project.

## `af daemon`

The background daemon hosts task cron schedules, watch-task scripts, session monitoring, and the web UI. It starts on demand whenever `af` runs and an enabled task exists; installing it as a user-level autostart unit (systemd user service on Linux, launchd agent on macOS) keeps scheduled tasks firing after reboots. See [tasks.md](tasks.md#daemon-lifecycle).

```bash
af daemon install      # register autostart at login
af daemon restart      # restart a running daemon and re-adopt live sessions
af daemon adopt        # hand a detached daemon back to the installed autostart unit
af daemon uninstall    # remove the autostart unit (the daemon still starts on demand)
af daemon status       # read-only health, supervision, and config freshness (+ --json)
```

`af daemon status` uses the same no-spawn Ping as `af doctor`, plus bounded read-only service-manager inspection. It reports the responder PID separately from the recorded PID, whether the installed unit owns that responder, and whether the listener/auth config on disk matches what the daemon booted with. Manager failures and older daemons render as `unknown`; they are never guessed into “unsupervised” or “current.” It never starts, stops, or reloads a daemon or unit.

`af daemon restart` is safe to run after replacing the `af` binary. It asks a
running daemon to shut down cleanly, restarts the autostart unit when one is
installed, otherwise starts an ad-hoc daemon from the current binary. If no
daemon is running, it exits successfully without starting one.

`af daemon adopt` reclaims supervision when a daemon is running detached from
its unit — an ad-hoc child a live `af` spawned, which the service manager can no
longer restart. It stops that daemon, starts the installed unit in its place,
and verifies the unit now owns the process answering the control socket. Live
sessions keep running; the new supervised daemon re-adopts persisted state on
startup, exactly as `af daemon restart` does. It needs an installed unit that
serves this home; if that unit already owns the running daemon, adopt reports so
and changes nothing.

## `af config`

Read the current repository's effective config (or global config outside Git), inspect another repository, and write the **global** config (`~/.agent-factory/config.toml`) from the CLI. Config is a hand-editable file read by the daemon and TUI at startup (not daemon-owned state). `--json` wraps output in the shared envelope (success and error).

```bash
af config list                                      # current repository's effective values
af config get <key>                                 # one current-repository value
af config get <key> --explain                       # candidates and why one won
af config list --repo ../another-project            # inspect another repository
af config get program_overrides.codex --repo . --explain
af config set <key> <value>                         # global write, preserving comments/ordering
af config migrate                                   # rewrite deprecated keys to their current spelling
```

Bare `get`/`list` report the current repository's effective values (defaults plus global, legacy per-repo, checked-in, and personal layers); outside Git they report global values. `--repo <repository-path>` inspects another repository, while the deprecated `--project` read alias remains accepted for compatibility. The path is a selector only and does not register or persist a project. `--explain` reports the on-disk effective value, merge policy, precedence, every candidate's path/presence/result/reason, and per-leaf origins for merged maps/tables. Displayed source locations keep the selected/configured path spelling; symlinks are resolved for identity comparison, never for display. The output also says explicitly that the running daemon value was not checked. JSON mode carries the same data structurally.

`--daemon-url`/`AF_DAEMON_URL` means one thing across the whole group, and it is never silently dropped (#3661, #3679). They are persistent root flags, so they appear in every subcommand's `--help`, and accepting one and ignoring it would hand you a confident verdict about the wrong host — or, on a write, a success line naming a local path for a change you believe you made remotely. Two answers, by what the verb can actually reach:

- **Routed.** Global `af config set` and `af config unset` are sent to the targeted daemon's admission-gated write — the same handler the web config form posts to (#3231) — and the success line names the daemon's own path and URL, so which machine changed is never in doubt. A daemon too old to serve that route is **refused by name and version**; af never falls back to writing this machine's config for a remote target, because that is precisely the wrong-machine mutation the flag exists to prevent. Everything is unchanged with no target set: the local control socket, and today's local write when no daemon is running.
- **Refused.** `get`, `list`, `validate`, `migrate`, and the `--project` form of `set`/`unset` read or write a file on the machine they run on that no remote daemon owns — a personal per-project override, in the `--project` case. They refuse a remote target and tell you to run them on the daemon host.

`set` edits only the target value's bytes and preserves unrelated comments, blank lines, and key ordering. It validates with the loader's own rules before writing, so it cannot produce a config that fails to load. Every global config key is settable: scalars use their ordinary text form, tables and the compact-JSON lists (`session_env_passthrough`, `sandbox_agent_config`) use compact JSON, and `network.cors_allowed_origins`, `network.allowed_hosts`, `limit_account_candidates`, and `remote_env.names` remain comma-separated. `program_overrides` and `limit_patterns` accept either their whole JSON object or a dotted single-entry key. The canonical network keys live under `network.*`; `network.editor_origin_ports` remains the former name of `network.tab_origin_ports`; the old flat spellings `listen_addr`, `preview_listen_addr`, `editor_origin_ports`, `require_token`, `require_loopback_token`, `allow_unauthenticated_network`, `cors_allowed_origins`, and `allowed_hosts` remain permanent TOML, JSON, and CLI aliases. Without `--project`, `set` writes the global config; with `--project <id-or-path>` it writes a permitted personal per-project override instead. `af config unset` clears a per-project override (with `--project`) or one migrated global setting — a `network.*` or backend alias — (without it). A global write uses the same apply-on-save path as both config panes (#2480); most keys take effect at once, and `set` prints the exact notice for keys that wait for the next daemon or `af` launch. A raw hand-edit is not applied for you and takes effect on the next `af`/daemon start.

For TUI appearance, use `af config set appearance light`, `dark`, or `system`
(default); `af config get appearance` reads the choice. It takes effect at the
next TUI launch on that machine. The CLI has no persistent renderer, and the
browser's preference is independent. System uses terminal background
with a dark fallback in the TUI and OS appearance in the browser.

The CLI rejects `theme` and all `theme.*` CLI keys
explicitly, directing users to `appearance`. On read, legacy `theme` Light/Dark
values migrate to matching appearance; auto/system/Nord/Zenburn/custom tables
migrate to System, with any existing valid appearance taking precedence. The
migration logs the old key and replacement value and persists once,
idempotently. No separate `af config migrate` invocation is needed for this
retirement. Read-only diagnostics (`LoadConfigReadOnly` and `af config validate`)
preserve their no-write contract and do not persist migration changes. See
[Appearance migration](configuration.md#appearance-and-legacy-theme-migration).
Launching the TUI reads appearance locally and must never activate pending
listener/auth edits; explicit apply-on-save remains available.

`migrate` is the command the deprecated-key warnings name. It rewrites the deprecated spellings in the global config to their current ones **in place**, prints the diff, and keeps the previous file beside it as `config.toml.bak` (an existing backup is never overwritten — the copy is numbered instead). It changes spelling, never meaning: a value written on one line is carried over as its own bytes, quoting and all, while a value spread over several lines (an array, typically) is re-encoded compactly rather than relocated as raw text, so its formatting can change even though its contents do not. Either way the rewritten file is re-parsed before anything is saved, and a rewrite that would change even one effective value is refused rather than written. A leading byte-order mark is preserved. Running it twice is safe — the second run reports nothing to migrate. The readers of the old spellings stay, so an older config keeps loading and your running configuration is untouched. Worth knowing before a **downgrade**: the grouped spellings have only been read since #3354 (2026-08-14), so an af older than that falls back to the built-in default for a migrated key rather than reading it. For most keys that default is the conservative one (strict host-key checking, no credential mount). Two cases are **not**, both because the listener defaults to a live `127.0.0.1:8443`. Migrating `network.require_token = true` loses the token an older binary could read (`network.require_loopback_token` only matters alongside it, being inert on its own) — exactly what that key exists to prevent on a shared host. And migrating an **empty** `network.listen_addr` hides the fact that the web server was turned *off*, so an older binary starts one where the operator had none. `migrate` compares what such a binary saw before and after the rewrite, and prints a caution naming the backup when a migration costs you either. A legacy `config.json` is converted to `config.toml` on the way in, exactly as any af start would convert it.

Removed keys are deleted rather than rewritten: `root_agents` and `[root_agent]` (the root agent was removed in [#8247](https://github.com/sachiniyer/agent-factory/issues/8247)) are dropped wherever they appear — the removal is what ends their deprecation warning. One thing it will not do: a key written in **both** spellings with **different** values is refused, naming the key — af has a documented winner at load time (the grouped value), but no migration should make that tie-break permanent on your behalf — delete whichever line is wrong and run it again. The same key in both spellings with the *same* value is not ambiguous, so the redundant flat line is simply dropped.

## Maintenance commands

```bash
af version             # print the version and the release URL
af debug               # print the resolved config and its path
af keys                # print the effective TUI key bindings (defaults + [keys] rebinds)
af upgrade             # self-upgrade to the latest GitHub release (Linux/macOS)
af doctor --setup      # verify first-run prerequisites and writable storage
af doctor              # diagnose setup, leaked resources, and daemon health
af doctor --fix        # also apply the safe remediations
af bug-report          # bundle logs + versions + tasks + redacted state into one file to attach
af bug-report --json   # emit the structured manifest to stdout instead of writing a file
af reset               # nuclear option — see below
```

`af bug-report` collects one shareable diagnostics file: the daemon log tail
(bounded to the last ~2MiB / 5000 lines), versions (af, Go, OS/arch, the daemon
snapshot), the configured tasks, the session state from `instances.json`, the
`af daemon status` health snapshot, and the global config. It writes a single
text file (default `~/af-bug-report-<ts>.txt`, mode 0600; override with
`-o/--output`) so you can read the whole thing in one scroll before attaching
it. Redaction is **best-effort**: free-text and secret-bearing fields (session
titles, session prompts, task prompts, tab and session commands, tab names,
account labels, remote metadata) are dropped — a registered account label is
replaced by the same marker wherever it appears, in the session records and in
the daemon log and config sections that name it as text; every directory the bundle names is
replaced by the role it plays (`[repo:N]`, `[worktree:N]`, `[af-home]`, `~`)
rather than by its own name, and your username by `[user]`; and known credential
shapes are scrubbed everywhere — but perfect redaction is impossible, so
**review the file before sharing it publicly**. It is read-only and local (like `af doctor`): it
never dials the daemon or the network, and is not part of the HTTP `af api`
surface.

By default it also opens a pre-filled GitHub issue **draft** in your browser,
always against the agent-factory project — never whatever repo you happen to be
in, since the report is about `af` itself. The draft body carries a bounded,
redacted excerpt of the key diagnostics (versions, daemon status, counts, and the
newest log lines) so the report is useful as filed; the complete bundle is far
too large for a URL, so it stays on disk for you to attach. Nothing is submitted
for you — review the draft, drag the bundle onto it, and click Submit yourself.
Use `-o/--output` or `--file` to skip GitHub and only write the file.

`af doctor --setup` is the first-run profile: it checks AF home/config/state/log
writability, git and git identity, tmux, configured agent commands, daemon
health, and remote-hook setup for the current repo when configured.

`af doctor` is read-only by default: it reports orphaned processes left behind
by dead sessions, processes pegging a CPU core inside live sessions, `af_` tmux
sessions with no backing record, abandoned temp agent-factory homes, af daemons
running a binary no install owns, temp directories holding nothing but a daemon
socket nobody answers on, directories af's own test harness left under the temp
dir when a test run ended before its cleanup, pinned remote host-key directories
no session owns, free space on each filesystem backing the AF home and the
session worktree parent (a warning under the low watermark, a failure nearly
full), interrupted kills marked `kill needs operator` (the occupant at the
recorded worktree path is not provably this session's, or its cleanup handle
cannot be rebuilt; the row carries the id, archived path, occupant and refusal
text, plus the scoped `af sessions kill` to retry once the cause is removed and
the `af sessions kill --forget-record` that drops only af's record; past five,
the oldest five and one summary row with the total and how to list the rest —
a warning that `--fix` never acts on),
one row per host in the global `hosts` list (ready, blocked
by a prerequisite problem, unknown, or unreachable) when the daemon can
complete the host check — the daemon's probe can write here, pinning a newly
learned host key under `accept-new` verification — and daemon problems (stale socket, stale
pid file, a daemon still running a replaced binary). With `--fix` it kills
orphans whose ancestry markers prove they came from a dead Agent Factory session,
removes stale temp homes, stops daemons proven to be running a temp-dir binary,
removes dead-socket directories, removes test-residue dirs af's own test harness
left under the temp dir when a test run ended before its cleanup, and removes
orphaned host-key pins, logging each action; individual observations it
cannot verify are reported, never touched, and stay advisory rather than failing
the run, but a check that stops before finishing counts as incomplete rather than
advisory. Exits 1 when an actionable condition remains or a check stopped before
finishing — advisory warnings do not.

The last two are the debris a test or debug run leaves behind (#3845). A daemon
whose binary lives under the temp dir is not an install, and one that has been up
past a grace window cannot belong to a test run that is still going, so `--fix`
stops it — never the daemon serving this home, and never one whose home could not
be read. A binary that is merely *missing* is reported rather than stopped:
`af upgrade` replaces it in place, so every healthy daemon looks that way until
it restarts. A directory holding nothing but a dead `daemon-http.sock` is removed
with a plain rmdir rather than a recursive delete, so one that has gained
anything since the scan fails instead of being swept up with it.

When the repository you run it in configures a [remote-hook backend](remote-hooks.md),
`af doctor` also validates that setup, so a misconfigured remote surfaces as a
diagnosable problem instead of a cryptic failure at session-launch time:

- **remote-config** — the required `remote_hooks` commands (one of
  `provision_cmd`/`launch_cmd`, plus `delete_cmd`) are present, naming the missing
  field and the in-repo config file when one is not. It also rejects a config
  still carrying the removed pre-PR7 keys (`list_cmd`/`attach_cmd`/`terminal_cmd`),
  naming the stale key and pointing at the migration recipe.
- **remote-hook-script** — every required hook command resolves to something
  runnable: a path that exists and carries the execute bit (with the exact
  `chmod +x` fix otherwise), or a bare name found on `$PATH`.

There is no connectivity round-trip probe: the provision-and-expose contract has
no read-only verb (`launch_cmd` provisions real infrastructure and starts an
`af agent-server`; `delete_cmd` tears it down), so the live wire round-trip is
exercised by actually creating a session, not by a doctor dry-run.

Those two checks run only for a repo that configures `remote_hooks`. Run outside
a git repo, or in a repo with no remote backend — the common local-only case —
they collapse to a single `n/a — no remote backend configured` line and add no
findings, so local users see no new noise. They are validated against the
current working directory's repository; run `af doctor` from inside the repo
whose remote setup you want to check.

One check in this section is deliberately **not** repo-scoped:

- **orphaned-hook-host** — a `provision_cmd` session pins one host key under
  `$AGENT_FACTORY_HOME/hook-hosts/<name>` and owns that directory until its
  `delete_cmd` succeeds; a few paths (notably a `delete_cmd` that answers with
  an error) leave one behind with no owner. Hook names are one namespace for the
  whole machine, so this check asks the running daemon for **every** project's
  sessions and reads every project's records from disk, rather than scoping
  itself to the current repo. It also runs whether or not this repo configures a
  remote backend, because an orphan outlives the config that created it. `--fix`
  removes a directory only on proof that no session — live, archived, mid-kill,
  or killed and awaiting its teardown — owns it; if any part of that inventory
  cannot be read, the directories are reported as undetermined and nothing is
  removed. It is silent on a machine with no `hook-hosts` directory.

`af reset` stops every af daemon running for this AF home (the managed one plus any orphan left behind by an upgrade or a source-built `agent-factory --daemon`), removes the daemon sockets so a stale daemon or socket cannot serve the next `af`, kills **all** Agent Factory tmux sessions, removes **the specific worktrees af created for its sessions — live and archived — plus the session branches af created** from each repo that has stored sessions (linked worktrees and branches you made yourself stay), wipes the durable project registry (registered bindings and their reachable checkout identity markers for this AF home), and deletes all stored session records. Only daemons owned by you AND using this AGENT_FACTORY_HOME are touched; a daemon or autostart unit for a different AF home is left alone. Use it to recover from a corrupted state, not for day-to-day cleanup — `af sessions archive <title>` (or `a` in the TUI) finishes with one session while keeping it restorable.
