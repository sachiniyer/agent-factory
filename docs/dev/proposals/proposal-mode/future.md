# Proposal mode: future

These features are not part of the current plan. The current design must not
block them.

## Export into the repo

`af proposal export <slug> <dir>` copies the docs into the project, for
example into `docs/design/`. Then a proposal can go into a PR.

- Keep the docs as plain markdown with no af-only syntax, except the
  callouts. Then an export needs no conversion.
- The export could remove open `[!todo]` callouts, or it could refuse to
  run while `[!question]` callouts are still open.

## Hand a proposal to the sessions that implement it

`af sessions create --proposal <slug>` attaches a new session when it starts.
For example, one session for each step in `goals.md`.

- Cursors and attachments use the session ID, so this needs no change to
  storage.
- More than one session can be attached to the same proposal. `changes`
  already shows each session the edits by other sessions.

## Remote and sandboxed agents

Docker, ssh and sandbox sessions cannot read the host disk.

- `cat` and `write` give them access through the CLI.
- The CLI runs over the daemon routes (step 2), so `--daemon-url` works too.
- Shipped (#8654): a sandbox session's own af keeps a working copy of its
  proposal in the sandbox, pulled by `changes` and merged into the store by
  `checkpoint` (api.md, "Sandbox sessions"). The store layout does not change.
- Shipped (#8654): an archive that removes the sandbox refuses while the
  working copy holds text that was never checkpointed; `--force` drops it.
  Lost recovery and `restore --force-reap` still replace the sandbox without
  asking.
- Still refused from a sandbox: `start`, `list`, `add-doc` and `remove-doc`.
  Each can follow with the same constraint pattern as the other routes.

## Read-only view in the TUI (shipped)

The TUI renders a proposal's docs read-only over the workspace — `p` lists
the project's proposals, and `Enter` (or `o`) on the Proposal tab opens each
doc as markdown with the callouts, the doc strip, and the open-question
count (#8449). It reads the same files, so it needed no new API; it edits
nothing — the web Docs tab stays the editor.

## History and undo in the Docs tab

Every save is already a commit. A history panel could show the commits for a
doc, with author and time, and restore an old version as a new commit.

## Selection actions

Select text in the Docs tab, then choose **Ask agent** or **Expand**. This
sends a prompt that quotes the selection and names the doc. It uses the same
prompt send path the rules briefing uses.

## Cross-references

Links between docs (`[API](api.md#routes)`) work as plain markdown. Later,
the Docs tab could follow them to the right sub-tab and heading.

## Things the current design does not try to support

- Two humans who edit the same doc at the same time. This needs a CRDT, and
  the three-way merge does not cover it.
- Proposals that span more than one project. The store is per project.
- Proposal status. If users ask for it later, add it as a field in a small
  metadata file in the proposal folder, not as a folder layout.
