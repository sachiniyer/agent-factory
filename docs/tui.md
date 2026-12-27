# The TUI

For anyone driving the fleet from a terminal. After this page you will know the
layout, the two ways into a session, how tabs and panes work, and where to change
any key binding.

The `af` terminal UI is the home base for running agents. It's built to keep you
in one screen: a list of everything running on the left, a live look at any
agent on the right, and a keystroke to dive into any of them full-screen.

Launch it from inside a git repository to open scoped to that project, or from
anywhere to open on your project registry and pick one:

```bash
cd your-project   # opens scoped to this project
af
```

Run outside a git repository and `af` still opens — on the project registry, so
you can select a known project or add one.

<video controls muted loop playsinline preload="metadata"
       poster="https://sachiniyer.github.io/agent-factory/assets/tui/demo-poster.png"
       aria-label="Three Codex agents working in parallel in isolated git worktrees while an operator moves between live Agent panes and opens a Terminal tab to run that branch's tests">
  <source src="https://sachiniyer.github.io/agent-factory/assets/tui/demo.webm" type="video/webm">
  <source src="https://sachiniyer.github.io/agent-factory/assets/tui/demo.mp4" type="video/mp4">
  <img src="https://sachiniyer.github.io/agent-factory/assets/tui/demo.gif" alt="Three Codex agents working in parallel in isolated git worktrees while an operator moves between live Agent panes and opens a Terminal tab to run that branch's tests">
</video>

Demo: [MP4](assets/tui/demo.mp4) · [WebM](assets/tui/demo.webm) ·
[GIF](assets/tui/demo.gif). Nothing in those panes is a transcript — three
real Codex sessions are working in three AF-owned worktrees, recorded by
`scripts/container/record-demo.sh`. The web client's own demo is on the
[home page](index.md); see [Demo assets](dev/demo-assets.md) for how both are
produced.

## Layout

- **Sidebar.** Every session, with a live status indicator (waiting on
  you, hit a usage limit, dead-and-being-recovered). Sessions are grouped and
  navigable with the arrow keys or `j`/`k`.
- **Agent tab.** A snapshot of the selected agent's terminal, updated as it
  works — so you can follow progress across several agents without attaching to
  any of them. Toggle it with `s` (open) and `x` (hide).
- **Session tree.** A session an agent created sits under the session that
  created it, indented one step per level; the top layer holds everything
  else, in the usual order. A parent starts folded, and a folded parent shows
  how many sessions are below it (`+3`), with the static `!` mark when one of
  them needs you. **`z`** folds or unfolds the selected session. The selected
  session is always drawn: selecting one inside a fold (a search pick, for
  example) unfolds the rows above it. While the state filter hides a state,
  every row is unfolded. Fold state lasts for this run of the TUI, and a row
  opened to show the selection stays open after the cursor leaves it. The indent
  stops at four steps (fewer on a narrow sidebar), so a deep row keeps its
  title. A list with
  no parent sessions looks exactly as it did before the tree. The tree follows
  the daemon's `shown_under`, so it matches the web and
  [`af sessions list`](http-api.md#session-tree).
- **Tab rows.** An expanded session lists its tabs under it. The tab a pane
  shows ends in ` · open`, and a terminal tab that has exited ends in ` · dead`.
  On a narrow sidebar these shorten to ` *` and ` ○` so the tab's name still
  fits.

<figure markdown>
![The TUI showing a selected session and its Agent pane](assets/tui/pane-dark.png)
</figure>

An idle row also says **why** it's idle, as far as the daemon can mechanically
tell — `usage limit`, `process exited`, `restore gave up after 6 attempts: …`,
`archive did not finish — …`, `no change after delivery`,
`pane changed · 12m ago` — next to its branch name.
The detail reports mechanically established facts only: process and restore
state, prompt-delivery evidence, and when the pane's rendered bytes last changed.
No reason ever claims the agent *finished*, *asked a question*, or is
*wedged* — those can render identically in a terminal, so af reports the
observation and leaves reading the pane to you (#3168). The full `idle_reason`
vocabulary is in the
[HTTP API guide](http-api.md#session-idle-diagnosis).

## Interacting with a session

There are two ways in, split deliberately:

- **`↵` (Enter) — interact in-pane.** Type to the selected agent directly inside
  the layout, without a full-screen takeover. `ctrl+]` returns you to navigation
  mode.
- **`o` — attach full-screen.** Hand the whole terminal to the session's tmux.
  The tmux detach key returns you to the sidebar. The agent keeps running either
  way.

Each pane is a real tmux session named `af_<session>`, so `tmux attach -t
af_<name>` works too. af pins `window-size manual` on its session and tab
panes, so attaching with tmux shows the pane at its current size instead of
resizing it to your terminal — the same shape it already has once any af
viewer has attached. Use `tmux resize-window` if you want the pane at a
different size. (Account login panes and the config agent are the exception:
they still size to the attaching client, the way tmux does by default.)

**Voice input.** The TUI has no microphone button: a terminal program cannot
reach the microphone. Your operating system's dictation already types into
any terminal, so use it while a pane has the keyboard. On a Mac, use the
Dictation shortcut or the microphone key
([Apple](https://support.apple.com/guide/mac-help/use-dictation-mh40584/mac)). On Windows,
press Windows key+H
([Microsoft](https://support.microsoft.com/en-us/windows/use-voice-typing-to-talk-instead-of-type-on-your-pc-fec94565-c4bd-329d-e59a-af033fa5689f)).
It works over ssh too, because the words are typed on your own machine.
**A spoken "new line" presses Return, which submits the prompt to the agent**:
dictation arrives as ordinary keystrokes, so af cannot hold it back. For text
that is never submitted, use the web client's microphone button (see
[voice input](web.md#sessions-view) in the web client docs).

**Images.** A terminal hands af text only, never image data, so the TUI cannot
send an image for you. Claude Code and Codex attach an image when a paste is
nothing but the path of an image file. To give the agent an image from the TUI,
put the file on the machine where the agent runs and paste its absolute path on
its own. For an off-box session, that means copying the file to the sandbox
first, for example with `scp`. The web client does this for you: see
[pasting an image](web.md#sessions-view) in the web client docs.

## Accounts

On the new-session naming form (`n`), press `ctrl+o` to choose an account for
the selected agent. The picker preselects the project default and labels it
`project default`. Register and log in before creating the session; account
names belong to one agent, so changing the agent changes the choices.
See [Accounts](usage-limits.md#accounts) for login, project defaults, clearing a
default, and the boundaries on handoff and automatic switching.

## Tabs

A session isn't limited to its agent. Each one can hold as many **tabs** as you
make, all running in the *same* worktree (there used to be a nine-tab cap
matching the 1-9 jump keys; it was removed in #3023):

- **`t`** opens a new-tab picker. Choose **Terminal** for a shell in the
  worktree, or **VS Code** for a browser editor on that worktree (the TUI shows
  its placeholder; open the web client to use the editor).
- **`1`–`9`** jump straight to a tab by number. **`g`** opens a prompt that jumps
  to any of the session's tabs by number or name — past the ninth, or to the one
  called `deploy`.
- **`w`** asks to delete the focused tab and names its session. Press `y` to
  confirm or `n`/`Esc` to cancel. The agent tab stays; use Delete session for it.
  Hiding a pane leaves its tab available; deletion requests runtime cleanup.
- **`R`** opens a rename prompt for the focused tab, seeded with its current
  name selected: typing replaces it, and an arrow key keeps it to edit. Only tabs that display a name can be renamed — web, process, VS Code,
  and docs tabs. The agent tab always shows "Agent" and a Terminal tab always
  shows "Terminal", so they refuse; `af sessions tab-rename` is the CLI
  equivalent.
- **`<`** / **`>`** move the focused tab one slot left or right — the same
  reorder the web tab bar performs by dragging. The agent tab is pinned to the
  first slot, so nothing moves past it in either direction. Like `w`/`R`,
  this works on any non-archived session — including an off-box row, whose
  roster mirrors the snapshot; archived sessions keep their roster frozen
  for restore.

Tabs persist across restarts, and each is a real process the daemon tracks.
(Remote sessions are more limited — see [Remote hooks](remote-hooks.md).)

For a named long-running command or a web preview with a URL/port, use
`af sessions tab-create`; those kinds need input beyond this two-item picker.

## Working with results

- **`e`** runs the repo's worktree hooks.
- **`/`** searches; **`?`** shows the full, live help overlay.
- **`f`** filters the session rail by state — Needs attention · Idle ·
  Working · Waiting on a limit · Broken · Archived — with a count beside each.
  `Space` toggles a state, `Enter` applies, `Esc` leaves the filter as it was.
  Every state shows by default; while any is off, the **Sessions** header reads
  "filtered · N hidden". Hidden sessions stay in search and in the attention
  count, and the selected session is never hidden.

## Sessions, tasks, and other surfaces

- **`n`** opens the creation form; use **`ctrl+r`** to choose its backend.
  The legacy **`N`** shortcut is retired. An explicitly configured `[keys].new_remote`
  binding remains accepted and opens the creation form with the backend field focused;
  it does not force a remote backend.
- **`a`** archives the selected live session as the default done action, behind
  a confirmation — on an archived, Lost, or Dead row it answers with a notice
  pointing at `r` rather than archiving. **`r`**
  restores an archived, Lost, or Dead session. **`D`** permanently kills a
  session, removing only the worktrees and branches af owns — user-owned
  resources stay; uncommitted or unmerged work in af-owned resources may be lost.
- **`m`** opens the tasks view to manage [scheduled and event-driven
  automations](tasks.md).

<figure markdown>
![The TUI tasks view listing scheduled and watch automations](assets/tui/tasks-dark.png)
</figure>

- **`M`** opens **Move under…** for the selected live session: **Top layer**
  or another live session of its project, minus the session itself and the
  sessions below it. The session moves with everything below it. If the
  daemon refuses (a move under one of its own descendants, or a session that is
  gone), its message is shown as it is. The same move is
  `af sessions reparent <title> --to <parent>` or `--top`.
- **`c`** retries a session that's parked on a [usage limit](usage-limits.md).
- **`!`** dismisses the selected session's request for your attention — the
  same `!` the row's status slot paints while the request stands. It clears
  exactly the request shown, so a newer `af sessions attention` call survives
  it. While any live session is asking, the **Sessions** header counts them
  ("· N need attention"); inside a pane, the count moves to the status bar.
  On a question row (below), `!` dismisses the request only: the question
  stays open, in `af ask list`, and behind **`i`**.
- **`i`** answers the selected session's open `af ask` question. An agent that
  asked you a question keeps working; its row reads **`? <the question's
  header>`** instead of "needs attention", and its pane leads with the same
  line. `i` opens the question with its options and their descriptions:
  `Enter` picks the highlighted option, or — on a multi-select — `Space` checks
  options and `Enter` sends them. When the agent allowed free text, an
  **Other** line takes a typed answer. The highlighted option's label always
  shows in full, and on a short terminal the options scroll with the cursor.
  `Esc` closes the form and changes nothing. The first answer stands: if someone answered first from the web or
  `af ask answer`, the TUI shows that answer instead. The agent picks the
  answer up with `af ask get`; nothing is typed into its pane.
- **`I`** lists the selected session's answered `af ask` questions, newest
  first, under **Answered questions (N)**. Each entry is one line — the
  question's header, the answer, who answered and when — and `Enter` (or `→`)
  expands the highlighted one to the whole question, the chosen options and
  any free text. `Esc` closes the list. A session with no answered questions
  gets a notice instead. Answered questions are kept forever, and the list
  shows only what this session asked, even after it is renamed: a killed or
  archived session's questions do not show up under a new session that reuses
  its title. (A question asked before af recorded the asking session's id is
  matched by title, so it stays with the title through a rename.)
- **`p`** opens the selected session's proposals: every proposal of its
  project, newest edit first, with its doc count and the sessions attached to
  it. **New proposal…** asks for a name (lowercase letters, digits and dashes;
  the dimmed `auth-rework` is only an example, so an empty name is refused)
  and starts one from the doc templates; a proposal's row attaches the session
  to it; **Detach** drops the session's attachment. Starting or attaching
  opens the proposal's Docs tab beside the agent and briefs the agent with the
  proposal's working rules — the status line says so if either did not happen.
  The TUI does not edit docs: the agent edits them, and you edit them in the
  web UI or with `$EDITOR` on `af proposal path <slug>`.
- **`Enter`** (or **`o`**) on a proposal's **Proposal** tab opens its docs,
  read-only, over the workspace: each doc rendered as markdown, with the
  `> [!question]`, `> [!todo]` and `> [!decision]` callouts in the web editor's
  colours, a strip of the proposal's docs in template order, and its count of
  open questions. `←`/`→` move between docs, `↑`/`↓`, `PgUp`/`PgDn` and `g`/`G`
  scroll, `r` reads the proposal again (the view does not follow edits live),
  and `Esc` closes it. Nothing here edits a doc.
- **`s`** opens the selected tab as a workspace pane; **`S`** commits an
  active preview as another pane. With more than one pane open, a preview
  borrows the focused pane, and the status bar names the pane it covers;
  `Esc` gives it back.
- **`Left`** / **`Right`** move focus between open workspace panes when a pane
  has focus.
- **`ctrl+u`** / **`ctrl+d`** scroll the selected tab's pane. In a full-screen attach the child program owns input and scrolling; these only work in AF's navigation mode.
- **`ctrl+p`** switches the active project without restarting the TUI. It works
  from navigation only — while you're attached to a pane, `ctrl+p` is forwarded
  to the running program, so detach (`ctrl+]`) first.

## Key bindings are yours

Every binding above is the default. You can rebind almost all of them in the
`[keys]` table of your config — a handful of structural keys (Enter, Tab,
Shift-Tab, Esc, `ctrl+]`, the `1`–`9` tab jumps) are reserved. Run:

```bash
af keys
```

to print every action with its **effective** binding (default or your rebind).
See [Configuration → key bindings](configuration.md#key-bindings-keys) for how
to set them, including how to restore pre-#1027 keys, and the
[CLI reference](reference/cli.md#af-keys) for the command.
