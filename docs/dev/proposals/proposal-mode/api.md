# Proposal mode: API design

## CLI

All commands print JSON, the same as the other `af` commands.

| Command | Needs a session | What it does |
|---|---|---|
| `af proposal start <slug> [--docs goals,technical,api,ui,steps,future]` | yes | Creates the proposal from templates, attaches, and prints the rules. Fails if the slug exists. The default is all six docs. |
| `af proposal attach [<slug>]` | yes | Attaches to an existing proposal and prints the rules. With no slug, prints the current proposal and the rules again. |
| `af proposal detach` | yes | Removes this session's attachment and cursor. |
| `af proposal list` | no | Lists proposals by last edit: slug, docs, attached sessions, and last edit time. |
| `af proposal path <slug>` | no | Prints the absolute folder path. |
| `af proposal add-doc <slug> <name>` | no | Adds a doc from a template, or a blank doc if there is no template with that name. |
| `af proposal remove-doc <slug> <doc>` | no | Removes a doc from a proposal; it stays in the proposal's history. |
| `af proposal changes` | yes | Prints the edits that other people and other sessions made since this session's cursor, then moves the cursor. |
| `af proposal checkpoint` | yes | Commits this session's edits and moves its cursor. |
| `af proposal cat <slug> <doc>` | no | Prints a doc. This is for agents that cannot read the host disk. |
| `af proposal write <slug> <doc>` | no | Replaces a doc with stdin and commits as `agent` when there is a session, or as `external` when there is no session. |

Common flags: `--repo <path>`, and `--session <title>` for the commands that
need a session.

### start / attach output

```json
{
  "slug": "auth-rework",
  "path": "/home/u/.agent-factory/repos/7b11341568c3/proposals/auth-rework",
  "docs": ["goals.md", "technical.md", "api.md"],
  "attached_sessions": ["auth-planner"],
  "rules": "You are working on proposal auth-rework …"
}
```

`rules` is the working contract for the agent. It is a fixed text that has the
path filled in:

1. The docs are at `<path>`. Edit them with your normal file tools.
2. Before you edit, run `af proposal changes` and read what the user changed.
3. After each round of edits, run `af proposal checkpoint`.
4. Put questions for the user in `> [!question]` callouts, in the doc they
   belong to. Then stop and tell the user.
5. Do each `> [!todo]` callout, then delete it.
6. Do not change a `> [!decision]` callout without asking the user.
7. To add a doc, run `af proposal add-doc`.
8. If you lose track of the proposal, run `af proposal attach`.
9. A fenced code block whose info string is mermaid renders as a diagram in
    the user's web proposal view (the terminal shows the source), so keep the
    source valid mermaid.

### changes output

```json
{
  "slug": "auth-rework",
  "from": "3f2a…",
  "to": "9c1d…",
  "edits": [
    {"author": "human", "at": "2026-10-20T22:41:14Z",
     "files": ["api.md"], "patch": "@@ -12,3 +12,4 @@ …"}
  ]
}
```

An empty `edits` array means that nobody else changed the proposal.

Output stays under about 28,000 bytes, counting the `--json` envelope,
`next` and a sandbox's `kept`, because some agent shells cut output at 30,000
characters. The edits come oldest first, and `changes` prints those that fit,
always at least one. `to` is then the last edit printed, and the cursor moves
only that far. `remaining` counts the edits left and `next` says to run
`changes` again; neither appears when everything fits. An edit that alone
passes the limit is printed with a partial patch and `"truncated": true`, and
`next` says to read the current text of the docs it names, in the proposal
folder or, in a sandbox, the working copy. The working copy in a sandbox
session follows the same rule.

### Errors

- No session found: "af proposal changes needs a session: run it inside an af
  session, or pass --session <title>".
- With `--daemon-url`, `--repo` is a path on the daemon host. With no `--repo`
  and no session, the error asks for `--repo`, because the current directory
  does not name a project on the remote host.
- Unknown slug: the error lists the slugs that exist.
- Off-box session without a sandbox credential (docker, or any of them from
  the web, the TUI or the operator's CLI): `start` and `attach` fail, because
  the agent cannot open the docs on the daemon host. The error asks for a
  session with a local worktree. A sandbox session's own af keeps a working
  copy instead; see [Sandbox sessions](#sandbox-sessions).

### Sandbox sessions

Inside a sandbox session, the session's own af (`<session dir>/af`, with
`af-callback.env` next to it) runs `attach`, `detach`, `changes` and
`checkpoint` against a working copy of the proposal, over the session's
callback credential. The other verbs need the daemon's machine: `start`,
`list`, `add-doc` and the rest are refused by the daemon.

- **Where.** `<session dir>/proposal/<slug>/<doc>.md` holds the docs the agent
  edits. `<session dir>/proposal/.af/` holds af's bookkeeping: a pristine copy
  of each doc as last synced and `state.json` with the commit each was read at.
  The session directory holds the workspace clone, so the working copy is next
  to the repository, never in it, and the sandbox teardown removes it.
- **attach** downloads every doc and prints the same reply as on the daemon's
  machine, with `path` set to the working copy and `rules` worded for it (a
  conflict, and "ask the user to add a doc"). Every download finishes before
  anything is written, so a failed attach leaves no half copy. A repeated
  attach repairs the copy: it downloads every doc again, so a doc the agent
  deleted or one a lost `changes` reply left old comes back, but it never
  replaces a doc with uncheckpointed edits (`kept` lists those). attach also
  refuses to replace a doc file af did not write. Each doc is checked again
  right before it is written, so an edit saved while the downloads run is
  kept too; the same holds for `changes`.
- **detach**, and attaching to another slug, refuse while the copy holds text
  that was never checkpointed: an edited doc, or any other file in the
  proposal's folder, such as one the agent created or a doc someone else
  removed. They name the files. They then delete only the docs af syncs, each
  checked again right before it goes, and the folder once it is empty.
- **Attached elsewhere.** When the session was attached to another proposal
  from the web or the TUI, `changes` and `checkpoint` send the working copy's
  slug, so the daemon refuses them and nothing reaches the other proposal. A
  bare `attach` follows the new attachment only when the copy holds no
  uncheckpointed text. Otherwise it changes nothing and exits non-zero. All
  three name both proposals and say how to keep the text: attach the old
  proposal, checkpoint, then attach the new one; or move the files out.
- **changes** prints the same `edits` as on the daemon's machine, then
  downloads the docs they touched. A doc with uncheckpointed edits is left as
  it is and listed in `kept`; the next checkpoint merges it. The docs to
  download are recorded before downloading, so a failed download is retried by
  the next `changes`.
- **checkpoint** sends each doc that differs from its pristine copy, with its
  base, and `working_copy: true` (also when nothing changed). The reply is the
  local one plus `docs`, one `{doc, status, base}` per doc sent. `merged`
  replaces the local file with the merged text. `conflict` writes both
  versions into the local file between `<<<<<<< af: your edit` and
  `>>>>>>> af: proposal at <commit>`, `removed` keeps the local file and stops
  syncing it, and `unresolved` (af's markers are still there) changes nothing;
  each of the three exits non-zero, naming the doc and what to do. A file in
  the folder that is not a doc of the proposal is never sent: the reply names
  it in `untracked`, and `untracked_note` says that a sandbox cannot add a doc
  and the user has to. A request
  over the daemon's 16 MiB body limit is refused before it is sent. A failed
  checkpoint changes no local file, and running it again is safe.
- **An older daemon** answers the sandbox credential with `unauthorized` on
  these routes; af says to upgrade af on the daemon's host. **An older af in
  the sandbox** sends no `working_copy`, and the daemon tells it it is too old.
- **Archive.** Edits not checkpointed live only in the sandbox. An archive that
  removes the session directory (`--push`, or any docker or hook archive) first
  asks the in-sandbox agent-server (`/v1/agent/proposal-uncheckpointed`) which
  files of the working copy were never checkpointed: every file under
  `proposal/` outside `.af/` except a doc of the attached proposal that af
  syncs and the agent has not edited (`detach` applies the same test to the
  attached proposal's folder). When af cannot read `state.json`, every file
  counts. The agent keeps running until the teardown, so a save after the
  check is lost; the help says to stop it first. While
  there are any it refuses before anything is pushed or torn down, names
  them, and says to checkpoint or pass `--force`. `af sessions archive --self`
  from inside the sandbox gets the same refusal. An ssh or sandbox archive
  without `--push` keeps the directory and is never refused. An agent-server
  that predates the route, or one that cannot be asked, archives as before;
  an unreachable sandbox fails at the push as it always has.
- **Other paths that remove the sandbox** do not ask. Kill drops the copy.
  `restore --force-reap` drops it, and its help says so. Recovering a Lost
  session whose sandbox still answers pushes the branch and then replaces the
  sandbox, which drops the copy; the rules tell the agent so. A handoff keeps
  the session directory and loses nothing.

## HTTP (step 2)

The CLI and the Docs tab use these routes. They follow the conventions of
`daemon/httproutes.go`:

- Every route is `POST /v1/<Verb>` with a JSON body, under the existing daemon
  auth. Five routes are open to an off-box session's sandbox credential; see
  [Sandbox credential](#sandbox-credential).
- Every reply is the shared envelope `{"data": …, "error": null}`. A failure is
  `{"data": null, "error": {"message": "…", "code": "…"}}` with status 500,
  except the save conflict below (409).
- Unknown request fields are refused (400) unless the request carries the af
  client version header.

### Project target

Every route that is not session-only takes exactly one of these fields, which
name the project:

| Field | Meaning |
|---|---|
| `session_id` | The session's stable ID. The daemon uses the session's project. The Docs tab sends this. |
| `repo_id` | The project ID (12 hex characters). |
| `repo_path` | An absolute path (or `~/…`) inside the project on the daemon host. The CLI sends this with `--daemon-url --repo`. |

A request with none of them, or more than one, fails.

`slug` is a proposal slug. `doc` is a doc name with or without `.md` (`api`
or `api.md`). Replies always use the file name (`api.md`).

### Routes

| Route | Request | Reply `data` |
|---|---|---|
| `POST /v1/ListProposals` | target | `{proposals: [proposal]}`, newest edit first |
| `POST /v1/GetProposal` | target, `slug` | `proposal detail` |
| `POST /v1/StartProposal` | `session_id`, `slug`, `docs`, `deliver_rules` (optional) | `attached proposal` |
| `POST /v1/AttachProposal` | `session_id`, `slug` (optional), `deliver_rules` (optional), `working_copy` (optional) | `attached proposal` |
| `POST /v1/DetachProposal` | `session_id` | `{slug, detached, tab}` |
| `POST /v1/AddProposalDoc` | target, `slug`, `name`, `author` | `{slug, doc, path, commit}` |
| `POST /v1/RemoveProposalDoc` | target, `slug`, `doc`, `author` | `{slug, doc, path, commit}`; the doc stays in history |
| `POST /v1/ReadProposalDoc` | target, `slug`, `doc` | `{slug, doc, text, commit}` |
| `POST /v1/SaveProposalDoc` | target, `slug`, `doc`, `text`, `base`, `writer`, `seq` | `{slug, doc, text, commit, merged}`, or 409 |
| `POST /v1/WriteProposalDoc` | target, `slug`, `doc`, `text`, `author` | `{slug, doc, path, commit, author}` |
| `POST /v1/PullProposalChanges` | `session_id`, `slug` (optional) | the `changes` output above |
| `POST /v1/CheckpointProposal` | `session_id`, `working_copy` (optional), `docs` (optional), `slug` (optional) | `{slug, commit, cursor, unseen, docs}`; `docs` only for a working copy |

Shapes:

```jsonc
// proposal (ListProposals rows)
{"slug": "auth-rework", "path": "/abs/path/on/daemon/host",
 "docs": ["goals.md", "api.md"], "attached_sessions": ["auth-planner"],
 "last_edit": "2026-10-20T22:41:14Z"}

// proposal detail (GetProposal)
{"slug": "auth-rework", "path": "/abs/path/on/daemon/host",
 "head": "9c1d…",
 "docs": [{"name": "goals", "file": "goals.md", "open_questions": 0},
          {"name": "api", "file": "api.md", "open_questions": 2}],
 "templates": ["technical", "ui", "future"],
 "open_questions": 2,
 "attached_sessions": ["auth-planner"]}

// attached proposal (StartProposal, AttachProposal)
{"slug": "auth-rework", "path": "…", "docs": ["goals.md"],
 "attached_sessions": ["auth-planner"], "rules": "You are working on …",
 "tab": "docs",
 "rules_delivery": "delivered", "rules_error": ""}
```

- `templates` lists the template names (built-in and user) that the proposal
  does not use yet, in template order. The **+** menu shows them.
- `open_questions` counts the `> [!question]` callouts in all docs of the
  proposal; each doc's own `open_questions` counts its own, so the Docs tab
  shows the counts without reading every doc. A daemon that predates the
  per-doc count omits it.
- `head` is the store commit that the docs are at. Every doc read returns the
  same kind of commit as `commit`.
- `tab` is the name of the session's Docs tab for this slug. Start and attach
  create the tab when the session has none for the slug. `tab` is absent when
  the daemon cannot create it; then `tab_error` holds the reason. Detach closes
  the session's Docs tabs for the slug, and its `tab` is the closed tab name or
  `""`. Detach, and an attach that moves the session to another slug, close the
  old Docs tabs first. When that close fails, the request fails and the
  attachment does not change, so a retry closes them.
- `docs` in `StartProposal` is a list of doc names. Empty means all
  built-in templates.
- `deliver_rules` is optional on start and attach. Set it (the web does) when
  the caller cannot show `rules` to the agent itself the way the CLI's printed
  reply does: the daemon then owes the agent one delivery of the rules as a
  prompt — server-generated from the daemon's own slug/path — sent only into a
  pane that can take it (ready agent, no client holding the pane), and retried
  on the poll tick until it lands
  or settles. `rules_delivery` in the reply reports `delivered` (confirmed
  paste), `unconfirmed` (may have landed; never resent), `held` (still owed —
  the pane cannot take it yet, or the session has no live agent), or `failed`
  (the send refused it; still owed, retried), and `rules_error` says why for
  the last three. The debt is durable, so a repeated attach of the same slug
  pastes nothing and a daemon restart still delivers; detach clears it, so
  re-attach briefs again. Without `deliver_rules` nothing is delivered and the
  fields are absent.
- `author` is `human`, `agent` or `external`. `agent` needs `session_id`, and
  the commit records that session. The Docs tab sends `human`.
- `working_copy` on `CheckpointProposal` makes it an off-box session's
  checkpoint of its working copy (#8654), and `docs` is then `[{doc, text,
  base}]`, one entry for each doc it changed, with `base` the commit it read that doc at. The daemon merges each
  doc with the edits others made since `base`, the same three-way merge the
  Docs tab's save uses, and commits the docs that merge as one agent commit for
  the session. Each reply entry is `{doc, status, text, theirs, base}`, where
  `status` is `saved`, `merged` (`text` is the result), `conflict` (not
  committed; `text` holds both versions between `<<<<<<< af: your edit` and
  `>>>>>>> af: proposal at <commit>`, `theirs` the doc at `base`), `removed`
  (someone else removed the doc; nothing committed), or `unresolved` (the text
  still holds af's own conflict markers; nothing committed). `base` is the
  commit the working copy now holds the doc at. Without `working_copy` the
  checkpoint commits the store's files on disk, as before; with it, an empty
  `docs` commits nothing.
- `slug` on `PullProposalChanges` and a working-copy `CheckpointProposal` names
  the proposal the working copy holds. When the session is attached to another
  proposal, the request fails before anything is committed or the cursor
  moves, so one proposal's text never lands in another. Empty means the
  attached proposal.
- `ReadProposalDoc` first commits uncommitted edits of that doc as `external`,
  and publishes that commit as a `proposal.changed` event. Then `text` is the doc at `commit`, and the tab can send that `commit` as
  the `base` of its next save.

### Sandbox credential

An off-box session's agent cannot open the docs in the daemon's store, so its
own af keeps a working copy in the sandbox and syncs it over the session's
callback credential (`AF_DAEMON_URL`/`AF_DAEMON_TOKEN`, #8654). That
credential reaches five routes, each acting as the credential's own session in
its own project. A `session_id`, `repo_id` or `repo_path` in the request is
ignored, and the daemon stamps commits with the credential's session.

| Route | For the sandbox credential |
|---|---|
| `AttachProposal` | `working_copy: true` is required. The reply has no `path` and no `rules`, because both name the daemon host's layout. |
| `DetachProposal` | Detaches the credential's session. |
| `ReadProposalDoc` | Only the proposal the session is attached to. |
| `PullProposalChanges` | The session's own cursor. `slug` is required. The reply has no `next`, because it names the daemon host's proposal folder; the in-sandbox af writes its own from `edits` and `remaining`. |
| `CheckpointProposal` | `working_copy: true` and `slug` are required, with `docs` empty when nothing changed. The store's files on disk are never committed under the session's name. |

A slug in another project, one the session is not attached to, and one that
does not exist get the same refusal, so the routes reveal nothing about other
proposals. An older in-sandbox af, which sends no `working_copy`, is
told it is too old, and so is one that sends no `slug` on a pull or a
checkpoint. A `slug` other than the session's current proposal gets one
constant refusal and changes nothing. A request body over the daemon's 16 MiB limit is refused
before anything is done, with a message that says so; the store's own limit is
8 MiB per doc. Starting a proposal, listing proposals and adding or removing
docs stay closed to the sandbox credential, and so do attach and start for an
off-box session from the web, the TUI or the operator's CLI.

### Save and merge

`SaveProposalDoc` is the Docs tab save. It always commits as `human`.

- `writer` and `seq` are optional. `writer` names one editor (a Docs tab's
  sync) and `seq` counts its saves upward. A save whose `seq` is not above
  the highest the daemon has saved from that `writer` for the doc is refused
  with 409 `proposal_stale_save` and commits nothing. Fencing requires a
  nonempty `writer` and a positive `seq`; an empty `writer`, a zero `seq`,
  or omitting both leaves the save unfenced. The fence is process-local and
  bounded: the high-water mark lives only in the daemon's memory, is cleared
  on every restart, and the oldest writer/doc key is forgotten past 4,096
  entries — after either, a save at or below the old sequence is admitted
  again rather than refused with `proposal_stale_save`.
- `base` is the `commit` from the last read or save of this doc. It is
  required, and it must be a lowercase hex commit id (7 to 64 characters). Any
  other value, such as a ref name, fails with `unknown base commit`.
- The daemon first commits uncommitted edits of the doc as `external`. Then
  "theirs" is the doc at the new head. When that makes a commit and the save
  writes nothing (no change, or a conflict), the daemon publishes the
  external commit as a `proposal.changed` event.
- If theirs is the same as the doc at `base`, the daemon writes `text` and
  commits it. Reply: `merged: false`.
- If theirs changed, the daemon runs `git merge-file` with ours = `text`,
  base = the doc at `base`, theirs = the doc at head.
  - A clean merge: the daemon writes and commits the merged text. Reply:
    `merged: true`, and `text` is the merged text.
  - A conflict: the daemon does not commit `text` and replies with status
    409:

```json
{"data": {"ours": "…", "theirs": "…", "base": "…", "head": "9c1d…"},
 "error": {"message": "api.md changed since base 3f2a…, and the edits conflict",
           "code": "proposal_conflict"}}
```

- `commit` in a 200 reply is the new head. When nothing changed, no commit is
  made and `commit` is the current head. Send it as the next `base`.
- After a 409 `proposal_conflict`, the tab resolves the conflict and saves
  again with `base` set to `head` from the 409 reply. A 409
  `proposal_stale_save` carries `data: null` (no `head`) and is a terminal
  refusal, not a merge conflict: do not retry it with `base` set to `head`.

### Event

When a doc of a watched proposal changes, the daemon publishes this event on
the existing events socket (`GET /v1/events`):

```json
{"type": "proposal.changed",
 "data": {"repo_id": "7b11341568c3",
          "session_ids": ["8f0c…"],
          "slug": "auth-rework", "doc": "api.md",
          "commit": "9c1d…", "author": "human"}}
```

- A proposal is watched when a session is attached to it or has a Docs tab for
  it.
- `session_ids` lists those sessions. It can be empty.
- Saves, writes and add-doc through the daemon publish the event with their
  commit and author.
- The daemon also checks the watched docs on disk in its poll loop (mtime and
  size). An edit on disk, for example by an agent, publishes the event with
  `"commit": null` and `"author": "external"`, the author that the next
  snapshot gives it. The check does not commit; the next read, save,
  `changes` or `checkpoint` does.
- A deleted doc publishes the event too. The tab reads the proposal again.

## Tab kind (step 2)

```
af sessions tab-create <title> --kind docs --proposal <slug>
```

- The tab kind `docs` is value 5 in `tabs[].kind`, and `tabs[].kind_name` is
  `"docs"`. The tab record has `"proposal": "<slug>"`.
- `CreateTabRequest` takes `kind: "docs"` and `proposal: "<slug>"`. The slug
  must exist in the session's project. `--proposal` is not valid for other
  kinds.
- The tab has no tmux process, like a web tab. It works for every backend,
  because the store is on the daemon host.
- The TUI opens the docs read-only on `Enter`/`o`; the editor is web-only.
- `start` and `attach` create this tab for the calling session when it has no
  Docs tab for the slug, and print `"tab": "<name>"`. `detach` closes it.
