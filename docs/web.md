# The web client

Open the client, choose a project, create a session, and follow its work without
leaving your browser. This tour walks through **Sessions · Tasks · Config** using
stills from a recorded demo. The demo agent's output is scripted; the controls
are the web client's own.

## Open it in a browser

With the daemon running, open **<http://127.0.0.1:8443>** on the same machine.
The default listener needs no configuration or token. If nothing answers,
`af daemon status` reports whether the daemon is running without starting it.
Run `af` in a git repository to open the TUI and start the daemon. A port conflict
can leave the daemon running without the web listener; `af doctor` and
`af daemon status` name the conflict and the fix if the browser still cannot
connect. For automatic startup at login, use `af daemon install`.

For another machine or a shared host, read [Beyond localhost](#beyond-localhost)
after the tour. [Remote daemon access](remote-http-auth.md) is the full setup guide.

## A tour of the app

### Sessions view

<figure markdown>
![Sessions view with the project rail and the selected session’s agent tab](assets/web/dashboard.png#only-light)
![Sessions view with the project rail and the selected session’s agent tab](assets/web/dashboard-dark.png#only-dark)
<figcaption>Choose a project, then select a session to see its tabs.</figcaption>
</figure>

The app bar's **Sessions**, **Tasks**, and **Config** buttons switch views.
The **project switcher** scopes Sessions and Tasks to one repository and remembers
that choice across reloads. Its menu shows session and working counts per project.
Config's **This browser** section holds settings saved only in this browser.
**Theme** chooses Light, Dark or System; System follows your operating system.
**Log out** forgets the browser's saved daemon token and returns to the login
screen. **Install app**, when offered by the browser, opens its installation
prompt; its **×** dismisses the offer. See [Install it as an app](#install-it-as-an-app).

If the project list is empty, choose **+ Add project** in the switcher. Browse the
filesystem on the daemon's host: click directories to descend, **Up** for the
parent, and **Home** for its home directory. **Use** on a git checkout fills
**Repository path or git URL**; you can also type an absolute or `~`-prefixed
path on the daemon host, or a git URL (`https://host/owner/repo`,
`ssh://host/owner/repo`, or `git@host:owner/repo`) for the daemon to clone and
register — a clone can take a while, so the dialog closes and the project
appears when it finishes. Click **Add project** to register it. **Cancel**
leaves it unchanged. The switcher's
**Delete project** asks for confirmation, then archives ordinary live sessions
(restorable) and tears down in-place or external-worktree sessions, removing
their session records (not restorable). Those in-place
worktrees, branches, and uncommitted changes stay where they are. It removes the
project registration while preserving the real repository.

The **rail** lists the selected project's sessions. Click a row to select it and
attach its terminal. The main pane shows that session's title and tabs. The rail count
is the number of rows currently shown. Live sessions come oldest first, then
archived sessions newest first.

The rail shows state by glyph only. Hover a row to read its state in words.

| Rail signal | Meaning |
| --- | --- |
| Blinking yellow circle | The session needs you — the agent ran `af sessions attention`, or the daemon flagged a prompt whose delivery it couldn't confirm (`sent-unverified` or `could-not-confirm`) still staged in the composer, or the daemon found an agent stopped on a launch dialog af won't answer by itself (a folder-trust dialog in a pane too narrow to read, for example). Hover the row for its reason |
| No glyph | The agent is idle |
| Muted spinner | Work is in progress |
| Hollow circle | The agent process is dead, or a prompt was not delivered |
| Dashed circle | The session is lost |
| Diamond | A usage limit has been reached |
| Archive icon and dimmed row | Archived session |

The secondary line shows the branch when available. The selected row also shows
idle detail, such as `pane changed · 12m ago`. These are observations of terminal activity,
not a claim that the agent finished or asked a question. Diagnostic title prefixes
such as `[lost]`, `[deleting]`, `[kill pending]`, `[limit]`, and `[remote]` add
context. The session's name always keeps its share of the row: on a narrow rail
the prefixes shorten first (a limited row's reset time before the `[limit]` word),
so two limited sessions still show two different names. The glyph still marks the
state, hovering the row reads it in words, and a screen reader hears the whole title.

Agents learn `af sessions attention --self` from the af skill, and run it only when
they are blocked on a decision or question that only you can answer. The yellow
circle clears when you submit a line in the agent pane or send a prompt, dismiss it with the **×** on
the **Attention** chip in the session header, or when the agent starts work again
after it went idle. A prompt from another session, a task or a mail nudge does not
clear it, and neither does the work that prompt starts. An open `af ask` question keeps the circle lit — and hides
the chip's × — until you answer it. Typing a draft or just viewing the tab does not clear it. On a phone, a count on **Toggle sessions** shows how many *other* sessions need attention, and the open drawer says so in words ("1 session needs attention"), so you do not need hover to find out. While
any session in the selected project needs attention, the browser tab's favicon also
swaps its tile and mark colors every second, so you can see it from another tab.
When your system asks for reduced motion, neither the circle nor the favicon blinks,
the circle has a ring around it, the working spinner does not turn, and the chip's bell is still.

Once you answer a session's `af ask` question, its card goes away completely:
nothing stays between the session header and its terminal. The answer is kept
behind the **Answered questions (N)** button in the top bar, next to the
microphone, shown only while the session has answered at least one question.
Press it to open the list over the terminal: each answered question, newest
first, with the question, the options you picked and any text you wrote, who
answered, and when. The list shows the newest 50 and scrolls when it is long.
Press the button again, press Esc, or select another session to close it; it
never opens by itself and is closed again after a reload. Answered questions
and their answers are kept forever. A session lists only the questions it asked, even after it is
renamed, and never those of an earlier session with the same title. (A
question asked before af recorded the asking session's id is matched by title,
so it stays with the title through a rename.)

Mail that agents send you with `af mail send --to human`, and the `done`,
`failed` and `blocked` reports of sessions that report to you, are behind the
**Mail from agents** button (an envelope), right after **Answered questions**.
On a phone the button gives its room to the session title: choose **Mail from
agents** in the session's actions instead — in the app bar's **⋯** menu, or in
the pane head's **⋯** menu while a Docs tab is open. It is there whenever a
session is selected, and lists the mail of that session's project: newest first, each row with its sender, type, subject and time. Press a
row to read its body, shown as plain text. The list is read when you open it and
again each time you reopen it; nothing polls, counts or notifies. Reading it
marks nothing as handled, so an agent's own `af mail check` and `af mail list`
are unaffected. Two kinds of mail are left out: the daemon's automatic notices
(a session that ended or sat idle without reporting, or became unreachable),
which `af mail list` still shows, and `af ask` questions, which have their own
cards. Press the button again, press Esc (the focus returns to the button, or
to that **⋯** on a phone), or select another session to close it.

When the browser loses its connection to the daemon (the event stream or the focused terminal's socket) for more than about two seconds, the pane header shows **Reconnecting…** with the time of the next retry, and the rail says the same on desktop. It is a static glyph plus words, with no animation, and it clears when the connection returns. Keystrokes typed meanwhile are queued, in order, and delivered on reconnect; only past a 64 KiB backlog does the terminal say "typing was not delivered".

The **funnel** opens state checkboxes: **Needs attention · Idle · Working · Waiting
on a limit · Broken · Archived**. Archived sessions start hidden. The filter applies inside the
selected project and is remembered by this browser; a dot on the funnel marks a
non-default filter. If it hides everything, the empty state reports hidden rows.

The rail is a tree. A session you created sits at the top layer; a session an
agent created sits under the session that created it, one indent step per
level (capped at three steps on a phone so titles stay readable). Rows below
another are folded by default. The button at the right of a row with sessions
below it opens or folds them, and this browser remembers which rows you opened.
A folded row shows how many sessions are below it and, when one of them needs
you, the same needs-you mark a row of its own would show; the page title, the
badge and the header chip keep counting sessions at any depth. Selecting a
session, following a link to one, or narrowing the filter opens the rows above
it without changing what is remembered. While a session's parent is archived,
it shows under the nearest ancestor that is not; archived rows stay flat in
their own group. To move a session, with everything below it, choose **Move
under…** in its **…** menu and pick another session of the project or **Top
layer**; a move the daemon refuses keeps the dialog open with its reason.

On a phone, selecting a terminal gives it the screen: one compact row holds
**Toggle sessions**, the truncating session title, the microphone, **Add
photo**, the **Terminal** icon button, and **…**. The menu contains project
choices, Sessions · Tasks · Config, session actions (with **New VS Code tab**
where the session offers it) and tabs. Escape closes it and returns focus.
Below 360 px the row tightens its spacing and the attention chip shows only
its bell, so every control still fits. The first tap on that bell shows the
agent's reason; a second tap while it shows dismisses the request.
**Toggle sessions** opens the rail drawer; selecting a session or tapping its
backdrop closes it. Opening the drawer leaves the terminal in place at the same
size. On a phone the drawer's heading is the project's name: tap
it to unfold the project list in place, and tap a project to switch to it; the
drawer stays open on that project's sessions. Tasks and Config keep their phone layouts.

While the terminal owns the keyboard, one bottom row provides Ctrl, Alt, Esc,
Tab, **^C**, **Paste** and **Arrows**, with 44px targets. Arrows replaces that row with arrow
keys, **A−**/**A+** and More keys. The A−/A+ pair steps the terminal's text
size by half a pixel per press and is display state, not input — it sends no
keys to the session. Tap Ctrl or Alt to modify the next key, including the bar’s own
keys; double tap to lock (shown
by ▸ and an outline), then tap again to release. IME composition is sent unchanged
and leaves armed modifiers for the next key. Keys retain terminal focus and
the terminal resizes above the soft keyboard. With that keyboard closed, the
terminal occupies at least 85% of the visual viewport at the verified phone widths.

**Terminal text size.** At desktop width the terminal header carries the same
**A−**/**A+** pair (one-pixel steps); on a phone it lives in the keybar's arrow
row. Each device class keeps its own size — stepping one never touches the
other — and both persist in the daemon's `[web]` config table
(`web.terminal_font_size_phone`, `web.terminal_font_size_desktop`, each a
number in [4, 32]) so the size survives a reload and follows every browser
attached to this daemon.

![Session-first phone terminal](assets/design/3981/after-phone-session-390.png)

**Pasting an image.** A terminal carries text only, so af sends an image you
give a session to the daemon, saves it on the machine where the agent runs, and
pastes the saved file's path into the tab you gave it to: the agent's input box,
or the command line of a shell tab. Claude Code and Codex attach an image when a
paste is nothing but its path. Other agents and shells get the path as text. The
path is never submitted, and text you already typed stays.

- **Desktop:** press Ctrl+V (Cmd+V on a Mac) with an image on the clipboard, or
  drop image files on the terminal. A clipboard that holds text and an image
  pastes the text, exactly as before.
- **Phone:** the **Add photo** button, beside the microphone in the top row
  whenever a terminal is on screen, opens the system picker in one tap — on an
  iPhone that offers Photo Library, Take Photo and Choose File — and pastes
  each chosen image into the tab that was open when you tapped it. You can pick
  several at once; cancelling does nothing. The **Paste** key also pastes an
  image from the clipboard where the browser lets a page read one, and its
  sheet (shown when there is nothing to paste) has **Choose photo**, the same
  picker. If the tab is closed by the time the picker answers, or the upload
  fails, af says so rather than dropping the image.
- **Several images:** each image is uploaded in turn, and its path is pasted
  as a paste of its own, in order — also across quick pastes into one tab. A path that needs quoting (a folder with a
  space or an apostrophe) is quoted as one shell word; a plain path stays bare.

af takes PNG, JPEG, GIF and WebP up to 10 MiB, checked by content, and says so
when a file is not an image or is too large. It works for local sessions and
sandboxes; a sandbox running an older af that cannot take a file is named as
one. The file is saved outside the worktree, readable by you only, and removed
with the session (see [pasted images](sessions.md#local-and-remote)).

**Voice input.** The microphone button types what you say into the session: in
the top bar beside **Keys** on a desktop, and beside the attention chip in the
phone's top row (hidden there while **Reconnecting…** shows, and on a phone
screen without a terminal). Tap it, allow the microphone, and speak; it reads **Listening** until you
tap it again, press Esc, switch session, tab or view, or open a dialog or the
phone's session drawer: a microphone never stays on out of sight. Until then
it stays on through pauses — when the browser ends recognition by itself, af
starts it again — and Enter sends your message without turning it off. Right
after the tap, and within about 10 seconds of the last words typed, everything
it hears goes in. After a longer pause a phrase needs three words before any
of it appears, so stray noise stays out; a shorter one still goes in once the
browser settles it, if it is confident of it (a "yes" after the agent's turn),
and otherwise af shows what it heard instead of typing it. After 10
minutes without words it turns off and says so, and a browser that will not
restart recognition without a new tap stops with a notice. Some phones play a
sound each time recognition starts, so they may play it after every pause.
While the microphone is on, the first Esc only turns it off and does not reach
the agent; to interrupt the agent, press Esc a second time. The words appear in the
session's input while you speak, through the same path as **Paste**, and are never submitted:
newlines and control characters become spaces, and you press Enter yourself.
When the browser revises a word it has not settled yet, af backspaces over just
the part that changed and types the new end, so the input ends up as exactly the
final text. af only ever backspaces over words it typed itself and the browser
has not settled: if you type, paste, click or press any key while you speak,
what is already there stays as it is, nothing of it is deleted, and af carries
on with the words that follow — after Enter, at the start of the new line.
At that seam a word may be repeated or dropped when the browser revises it.
Only input from this browser tab counts: keys typed into the same session from
another client do not stop af correcting. Words with a letter or emoji made of
several code points (Devanagari, a family or skin-tone emoji) appear once the
browser settles them, as they did before. A tap to stop keeps the words already typed and still takes the
browser's last correction, which usually arrives just after the tap; Esc, a
switch, a lost connection or a hidden page keep the words already typed and
change nothing more. Esc while listening (on a
phone, the key bar's **Esc**) only stops listening and never reaches the agent.
Dictating again right after a dictation, with no key in between, puts one space
between the two. On a phone, starting leaves the on-screen keyboard down; the
tap that stops brings the terminal back, so Enter is there. The button is
unavailable while a web or VS Code tab is in front, and says so: it types only
into a terminal.

It uses the browser's own speech recognition (Chrome, Edge, Safari, and Firefox
160 or later on the desktop). Where that is missing, or the page is plain `http://` on
another machine (browsers allow the microphone only on `https` or `localhost`),
or recognition failed in this browser before (Brave's desktop speech API has no
speech service behind it, for one), the button opens a **Dictate** sheet instead:
tap your keyboard's own microphone key (on a desktop, start the system's
dictation), speak, and tap **Insert**. That needs no
microphone permission from the page and no `https`, and it is the route for
Brave on an iPhone if its recognition fails. **Try voice again** in the sheet
retries the browser's recognition. Once recognition has worked in a browser, a
network outage only stops listening, and the next tap listens again.
A blocked or missing microphone, or a browser that refuses to recognise speech,
leads to the sheet on the next tap; for a blocked microphone the notice says to
allow it in the browser's settings.

**Privacy.** Some browsers send the audio to their maker's servers to turn it
into text. Where the browser offers recognition on the device for your language
already installed, af asks for that and the audio stays on the device; otherwise
af says so once, before the first use, with Continue and Cancel. af itself
neither receives nor stores any audio; only the recognised text reaches the
session.

**Share a link to a session.** Open **…** in the pane header and choose **Copy link**,
or copy the address bar: it follows your selection.
Links use the stable session ID (`/#/session/<id>`) and open on this daemon,
switching projects and revealing Archived when needed. Login preserves the target;
a missing session shows a notice and returns to the dashboard.

| Control | Action |
| --- | --- |
| Copy link | Copy the selected session's URL to the clipboard |

### Create a session

Click **+ New** in the rail. If there are no projects, add one through the project
switcher first; creation stays disabled until a project is available.

<figure markdown>
![New session form with Title, Project, Prompt, Account, and a Defaults disclosure](assets/web/new-session.png#only-light)
![New session form with Title, Project, Prompt, Account, and a Defaults disclosure](assets/web/new-session-dark.png#only-dark)
<figcaption>Describe the work, choose an identity, and expand Defaults to change Program or Backend.</figcaption>
</figure>

| Field | What to choose |
| --- | --- |
| Title | A session name. Leave it empty to use the suggested name, if one has loaded. |
| Project | The repository to work in; starts with the selected project. |
| Program (Defaults) | The agent to run, or **Repo default**. Choices come from the project's agent catalog. |
| Backend (Defaults) | Where the session runs, or **Repo default**. Unavailable choices explain why they cannot be used. |
| Account | A registered identity for the selected agent. The project's default is preselected when offered; changing Program refreshes the account list. **Use configured default (…)** inherits the named default; **Use agent login (no default)** uses the agent’s own login when none is configured. **Use daemon default** leaves resolution to the daemon. These rows send no account override. |
| Prompt | Optional initial instructions to send to the agent. |

An account without a credential is labelled but still selectable. A
registration-only account explains why it cannot scope a session and blocks
creation if selected. Register and sign in to accounts in [Config](#config-view).
**Create** checks required fields in the browser; missing values show inline
errors and leave the form and its values open. After those checks pass, the modal
closes before sending the request. A pending row tracks creation, then the session
opens attached on success. A confirmed daemon refusal reopens the retained form
with an inline error when no newer form is open; otherwise it shows a notice.
If the outcome is uncertain, check the session list before retrying. **Cancel**, the backdrop, or `Escape`
closes the form before submission.

### Watch and interact with the agent

<figure markdown>
![The newly created tidy-tests session with its Agent terminal selected](assets/web/agent-tab.png#only-light)
![The newly created tidy-tests session with its Agent terminal selected](assets/web/agent-tab-dark.png#only-dark)
<figcaption>The Agent tab shows the session’s live terminal; type here to give it the next instruction.</figcaption>
</figure>

The **Agent** tab streams the agent's terminal output. Click the terminal to give
it keyboard focus and type a follow-up prompt. While attached, ordinary keys go
to the agent, including `Escape`; the agent decides what they do. Press `Ctrl+]`
to return keyboard focus to navigation. Clicking the rail or opening its mobile
drawer also returns to navigation.

To find text the agent printed earlier, choose **Find…** in the pane header's
**⋯** menu (the app bar's **⋯** on a phone), or press `Ctrl+Shift+F` (`Cmd+F` on
a Mac) while the terminal has the keyboard. Plain `Ctrl+F` still goes to the
program. A bar opens over the pane. Type the text you're looking for. Case is
ignored and the text is matched as typed, with no patterns. The bar starts at
the newest match and shows where you are, for example "2 of 7":

- `Enter` or **↑** goes to the next older match. `Shift+Enter` or **↓** goes
  back to a newer one. The bar doesn't wrap: at the oldest match it says so
  and stays there.
- It searches only the lines this browser holds: the last 5,000 lines
  or so of the terminal's history, and nothing older. With more than 1,000
  matches it shows the total but not your place.
- A full-screen program (an editor, a pager, an agent's full-screen view) has
  no history in the terminal. The bar searches only what is on the screen and
  tells you the program keeps its own history.
- While the bar is open, new output doesn't move the view, and text you
  select in the terminal stays selected. The count catches up when the output
  pauses. If new output removes the match you were on, the bar says so.
- `Escape` or **×** closes the bar and gives the keyboard back to the
  terminal.

Searching sends nothing to the agent and doesn't resize its terminal. What you
type in the bar never reaches the program, and voice input doesn't type into
the terminal while the bar has the keyboard. On a phone the bar sits just
above the on-screen keyboard, and the current match is moved up clear of it.
Tapping into the terminal to type closes the bar. The TUI doesn't offer this. There, use your
terminal emulator's or tmux's own search.

With navigation focused, `j` and `k` (or the arrow keys) move the rail selection
without attaching. `Enter` attaches the selected session. The pane's accent border
marks the pane you are driving. See the [keyboard reference](#keyboard-reference)
for tab and view navigation.

The pane header's **Retry limit** appears for a session waiting on a usage limit
and requests another attempt. If an agent or account handoff could not confirm
mission delivery, inspect the pane first; the same place shows **Retry handoff**
as the explicit override while automatic redelivery stays suppressed,
**Queue for limit resume** when the unconfirmed handoff is parked at its
usage-limit wall with an unknown startup state — the daemon queues the
mission for the next resume rather than resending or restarting — and
**Mark delivered** to retire it without resending when the pane shows the mission
already landed. If that retry delivers the mission while its final disk
settlement remains pending, the web keeps a confirmed-mutation warning on screen
because the mission has already landed and must not be retried. Open **…** in the pane header for **Handoff**, which appears when the session supports swapping
agents in place. Choose **New agent** in its modal and confirm **Hand off** to stop
the current agent and continue with the replacement. A limit-blocked local
session can offer both; see [usage limits](usage-limits.md).

Open a rail row’s **…** menu for **Archive** and **Delete session**. Other actionable rows
reveal the menu on hover, or by keyboard: with navigation focused, `j`/`k`
selects the row and Tab reaches its actions trigger, then `Enter` opens the
menu. A kill-only recovery row that `j`/`k` skips — such as one in
`startup_state_unknown` or awaiting an account swap — keeps its actions
trigger in the Tab order directly, so Tab to it and `Enter` open the menu
without selecting the row first. Archive and Delete session each open a
confirmation:

- **Archive** tears down a local session's terminal and moves its worktree into
  the archive. Docker and remote-hook sessions push the branch to `origin` and
  tear down the remote sandbox (no local worktree to move); an SSH or sandbox
  session stops the agent and leaves the workspace on its host.
- **Restore**, in the archive action's place on an archived row, moves a local
  worktree back and respawns the agent. A local restore starts at once, with no
  confirmation: a dialog shows its progress and offers **Retry restore** if the
  daemon refuses it. For a remote session, it asks for confirmation first, then
  provisions a fresh sandbox from the pushed branch and relaunches the agent; the
  old sandbox's conversation does not return. Restoring an SSH or sandbox session
  archived without a push reattaches its preserved workspace — the tree, index and
  ignored files come back exactly as archived and the agent resumes its
  conversation, unless it ran under a synced account (whose directory is removed
  on archive, so restore starts a fresh conversation). Reveal **Archived** in
  the filter first.
- **Delete session** permanently tears down the session and removes its record. It removes
  Agent Factory-managed worktrees and deletes only branches created by Agent
  Factory. In-place or external worktrees and pre-existing branches are preserved.

Pending creation rows have no destructive actions. An action belongs to the row
whose button you clicked, even when a different session is selected.

### Review the work in another tab

<figure markdown>
![The diff tab beside Agent showing a branch diff](assets/web/review.png#only-light)
![The diff tab beside Agent showing a branch diff](assets/web/review-dark.png#only-dark)
<figcaption>Switch tabs to review the work while keeping the agent’s terminal available.</figcaption>
</figure>

Click an existing process tab, such as **diff** in the still, to attach it. To
inspect changes yourself, click **Terminal** in the pane header and run `git diff` in
the shell. The still's diff is terminal output, not a separate diff-view control.
Tabs run in the session's worktree. Click **Agent** to return to the agent.

**VS Code**, beside it, opens an editor for the worktree;
see [VS Code tabs](#vs-code-tabs) for the required host editor. The **×** on a
deletable tab opens a confirmation naming the tab and session; the Agent tab
cannot be deleted independently. Confirm with **Delete tab** or choose Cancel.
Hiding a pane leaves the tab available; deletion requests runtime cleanup. Double-click
a process, web, VS Code, or docs tab's label to rename it. Drag a tab onto a pane edge
to split that pane, or onto its center to replace the displayed tab.

There is no nine-tab limit: the strip scrolls as it fills. In navigation mode,
`t` opens a terminal tab and `T` (shift) a VS Code tab, when the session supports
that kind. `w` asks to delete the active deletable tab, and `1`–`9` select a tab
without attaching. Clicking a tab selects and attaches it.

When a backend cannot create local tabs, the **Terminal** button is hidden, the
**VS Code** button stays when the backend offers the editor relay, and **…**
explains the restriction only when no menu kind remains available. The button
reflects the backend's capability, not whether an editor binary is installed: a
remote backend projects the `vscode` kind as long as its host supports it, and
the binary is detected only when the pane opens — a missing one leaves the tab
created and shows an install hint (see [VS Code tabs](#vs-code-tabs)).
Archived sessions must be restored before creating tabs. Agents can also create
[web tabs](#web-tabs) for dev-server previews through the CLI or API; these do not
appear as a creation button in the pane header.

### Tasks view

Choose **Tasks** in the app bar to manage automations for the selected project.

<figure markdown>
![Tasks view with nightly-tests and weekly-dependency-sweep cron tasks and row actions](assets/web/tasks.png#only-light)
![Tasks view with nightly-tests and weekly-dependency-sweep cron tasks and row actions](assets/web/tasks-dark.png#only-dark)
<figcaption>Read the next run and last outcome, then use the row's icons and switch.</figcaption>
</figure>

Each row shows its name, cron schedule or watch command, optional target session,
arming or next-run information, and last-run outcome. The switch on the right
shows whether the task is enabled. A health mark at the start of the row flags a
problem, with explanatory text in the row.

| Control | Action |
| --- | --- |
| Switch | Turn the task on or off. |
| Edit (pencil) | Open the existing task's form to change it. |
| Trigger (play) | Run an enabled cron task now; greyed out for watch and disabled tasks. |
| Remove (trash can) | Delete the task after confirmation. |
| + Add | Open a form to create a task. |

On a phone, Edit, Trigger and Remove move into the row's **…** menu.

In the form, enter **Name**, choose **Project**, and choose a **Trigger**. A
**Cron schedule** uses a schedule picker with time, interval, or weekday controls
as appropriate; **Custom (cron)** accepts a raw cron expression. **Watch command** shows
a command field instead. **Prompt** supplies the instructions (required for cron);
a watch prompt may use `{{line}}` for the matched line. **Target session** is
optional; **Program** selects the agent for a new session. **On done** chooses
Keep, Archive or Kill for a session spawned by the task; its hint explains the
consequence. A task targeting an existing session cannot apply that cleanup.
Submit with **Add** or
**Save**, or leave with **Cancel**. Invalid values show an inline error.
See [Tasks and automation](tasks.md) for scheduling semantics.

### Config view

Choose **Config** to edit global settings on the daemon's host. The header names
the `config.toml` being written, and every edit writes that global file.

The values shown are the selected project's: what af uses for sessions there,
the same values `af config get --repo <path>` prints. A banner under the header
names the project. A row whose value comes from a project or personal override
carries a line saying so, with the value the project uses, while the field
above it holds — and edits — the global value. Switching projects re-reads the
values. If the daemon cannot resolve the project, the banner says why and the
rows show global values.

<figure markdown>
![Config view with common settings, the advanced settings toggle, and Accounts registration and login controls](assets/web/config-accounts.png#only-light)
![Config view with common settings, the advanced settings toggle, and Accounts registration and login controls](assets/web/config-accounts-dark.png#only-dark)
<figcaption>Edit settings by tier, then register and sign in to agent accounts below them.</figcaption>
</figure>

Settings are grouped in the daemon's tier order. Each row explains the key's
purpose and shows its current value. Click a key to see which config layer
supplied the value; for a selected project, the trace is that project's. **Show N advanced settings** expands the
advanced tier; **Hide advanced settings** folds it again.

Checkboxes and dropdowns save when changed. For text or structured values, edit
the field and click its **Save** button or press `Enter`; unchanged values leave
Save disabled. Each write affects one key. The row shows either the saved value,
an applicable restart notice, or the validation error.

**Configure with assistant** opens a terminal overlay for conversational setup.
Type your request there and use **×** to close it and return to the settings.

The **Accounts** section groups registered identities by agent and shows their
names, credential directories, and **Logged in** or **Not logged in** state.
Logged in means a credential file exists; it does not verify that the credential
is valid or unexpired. These identities are managed separately from config keys.
See [Accounts](usage-limits.md#accounts) for login, project defaults, Docker
mounting, and identity boundaries.

Type a name in an agent's account field and click **Register** to create its
credential directory. **Log in** or **Log in again** opens the agent's own login
flow in a terminal on this page, running on the daemon host. Follow that pane's
URL in your own browser and complete the agent-specific code step. Codex takes
the device code in the browser; Claude and Gemini may ask for an authorization
code in the pane. The flow writes the credential on the host; there is no
credential-entry field in the web form.
Close the login overlay with **×** when finished.

Accounts supported for session scoping are available in the new-session form's
**Account** field. A registration-only account displays a notice that sessions
cannot yet be scoped to it. Registration and login failures appear beside the
relevant row.

To opt a project out of a global account default, set an empty project entry as
described in [Project accounts](usage-limits.md#scoping-an-account-to-a-project).

## Beyond localhost

### Listener and remote access

The default `network.listen_addr` is `127.0.0.1:8443`: the browser client and JSON
API share a plain-HTTP listener. An absent key inherits that default; explicitly
setting `network.listen_addr = ""` disables the listener. Listener settings are
global-only. `af config set` — or a save in either config pane — applies them to
the running daemon in place, no restart; a raw hand-edit still needs
`af daemon restart`.

For remote use, keep loopback and forward the port over SSH, or configure a
network bind with authentication and transport protection. Follow
[Remote daemon access](remote-http-auth.md) for the commands, CORS settings,
reverse proxies, and TLS setup.

### The auth model

By default, `network.require_token = false`, so any peer that can reach the
listener gets full control without a token. Loopback binding keeps that access
on the host; it does not separate the host's local users. A **non-loopback**
bind under this default is refused — the port never opens — unless
`network.allow_unauthenticated_network = true` accepts the exposure explicitly.

With `network.require_token = true`, network peers must authenticate. Loopback
peers are exempt only on a loopback-bound listener, unless
`network.require_loopback_token = true` too. A network-bound listener enforces
the token even for a loopback-origin connection.

When required, the login screen asks for the daemon token. On the host, use
`af token show`, then paste the value and click **Connect**. The browser stores
it for that origin and reuses it on reload. A rejected token is forgotten;
other connection errors keep it for a retry. **Log out** in Config clears it.

### Security notes

On a shared machine, enable both `network.require_token` and
`network.require_loopback_token`, or disable the listener. Before binding a
routable address, enable `network.require_token`; otherwise af refuses the
listener — `network.allow_unauthenticated_network = true` is the explicit
opt-in that binds it anyway and serves the control API to anyone who can reach
it.
Use an SSH tunnel, private network, or TLS-terminating proxy for remote transport.
The daemon itself serves plain HTTP.

The token grants full access. Keep it private, use **Log out** on shared
browsers, and use `af token rotate` if it is exposed. Read the
[remote access security notes](remote-http-auth.md#security-notes) before exposing
the listener or putting it behind a proxy.

## Reference

### Keyboard reference

These are the web client's bindings. Shortcuts for the rail and view switching
apply outside focused form controls and attached terminals. While attached, `Ctrl+]`
detaches, and `Alt+j`, `Alt+k`, and `Alt+w` still act on panes. Other keys pass
through to the agent unless a modal or menu handles them.

| Key | Action |
| --- | --- |
| `j` · `k`, `↓` · `↑` | Move the Sessions rail selection without attaching |
| `→` · `←` | Show · fold the sessions under the selected rail row |
| `Enter` | Attach the selected session in navigation mode |
| `Ctrl+]` | Detach the terminal and return to navigation |
| `Ctrl+Shift+F` · `Cmd+F` | Find text in the attached terminal; plain `Ctrl+F` goes to the program. In the find bar: `Enter` older match, `Shift+Enter` newer match, `Escape` close |
| `Escape` | Close an open modal or menu; otherwise pass through to an attached agent |
| `1`–`9` | Select a tab in navigation mode |
| `t` · `T` | Open a terminal tab · a VS Code tab, when the session supports that kind |
| `w` | Ask to delete the active tab; confirm with Delete tab, or cancel; never the Agent tab |
| `[` · `]` | Cycle Sessions · Tasks · Config in navigation mode |
| `Alt+j` · `Alt+k` | Cycle pane focus in Sessions, including while attached |
| `Alt+w` | Close the focused pane in Sessions |
| `?` | Show the keyboard-shortcut overlay in navigation mode; `Escape` or `?` closes it |

The same reference lives inside the app: press `?` in navigation mode or click
**Keys** in the app bar for the overlay, which the client generates from its own
bindings table. With a terminal focused, `?` types into the terminal instead.
The Keys button is desktop-only; on a phone the keybar is the input surface.

The web view-cycle and split-pane chords are defined by the browser client;
the TUI has its own [keyboard reference](tui.md).

### JSON API

The same listener serves the app at `/` and the API under `/v1/`. Use the
[HTTP API guide](http-api.md) for requests and authentication, and the
[API reference](reference/api.md) for endpoints. A separate frontend server is
not needed.

### Install it as an app

The client can be installed as a standalone app window. In a browser that offers
installation, click **Install app** in the app bar to open its prompt. The
button's **×** remembers a dismissal in this browser. You can also use the
browser's own installation or add-to-home-screen controls where supported.

#### Why the install button is not showing

The button appears only when the browser offers an install prompt, the app is
not already installed, and you have not dismissed the offer. A secure context is
required: loopback HTTP and HTTPS qualify; plain HTTP on a LAN or Tailscale
address does not. Use a TLS-terminating proxy for remote installation; see
[transport encryption](remote-http-auth.md#transport-encryption-terminate-tls-yourself).

#### What gets installed

The app uses the same daemon and page, with its own icon and standalone window.
Browser chrome follows the **Theme** setting. The service worker caches the
static shell, using the network first, so an unreachable daemon can show the
app's connection-error screen. It does not cache API requests, event streams,
terminal streams, or previews. Installing is optional.

### Notifications on your phone

A device can be notified when a session starts to need you: an attention
request or an open `af ask` question, the same rows the app marks. The
notification's title is the session's title and its text is the reason or the
question; tapping it opens that session (or the app, when several arrived
together). While notifications are on, the app's icon shows how many sessions
need you, over all projects; turning them off clears it.
It works with the app closed, and the phone does not need to be on your
tailnet to receive one, only to open the session.

Notifications are **on by default**. A browser lets a site ask for permission
only from a tap, so on a device that never chose, Agent Factory asks once, at
your first tap in the app after signing in; the tap still does what you meant
it to. A device that turned them on subscribes again without asking if its
subscription is lost. A device with no record whose browser already allows
notifications but holds no subscription is treated as having turned them off,
since that is what it looked like before notifications were on by default. Nothing is sent anywhere until the browser allows it. Each
request is announced once; a request already open when a device turns
notifications on is not.

Turning them off, refusing the browser's question or dismissing it is
remembered on that device, and Agent Factory does not ask again. A device that
had turned notifications off before they were on by default stays off.

**Configuration → This browser → Notifications on this device** shows the
state and is the way back: **Turn on**, **Send a test** (to this device only)
and **Turn off**. Agent Factory does not ask where notifications cannot work:
a page not on HTTPS or localhost, an iPhone or iPad browser tab outside the
home screen, or a browser without web push.

The row shows one of these states:

| State | What it means |
|---|---|
| **Not asked yet** | This device never chose; Agent Factory asks at your next tap. |
| **Off** | Turned off, or the question was dismissed; **Turn on** asks again. |
| **On** | This device is notified. |
| **Not confirmed** | This device is subscribed, but Agent Factory could not confirm it with the daemon; **Try again** in the row. |
| **Blocked** | You denied permission. Allow notifications for the site in the browser's settings. |
| **Needs the home screen** | An iPhone or iPad browser tab; see below. |
| **Not available** | The browser has no web push, or the page is not on HTTPS or localhost. |

#### On iPhone and iPad

iOS 16.4 or later delivers notifications only to a web app added to the home
screen and opened from there, over HTTPS:

1. Open Agent Factory in the browser over HTTPS.
2. Tap **Share**, then **Add to Home Screen**.
3. Open Agent Factory from the home screen; it asks for permission at your
   first tap there.

The app on the home screen may ask you to sign in again: iOS can keep its
storage apart from the browser's. Signing out or in again does not change
notifications: a device stays subscribed until it is turned off there.

Whether another iOS browser's **Add to Home Screen** gives a full web app
depends on the browser; the row reads **Needs the home screen** until it
does.

#### Why the count can be one too high

Every push must show a notification, so a request answered somewhere else
cannot lower the icon's count on its own. The count is corrected when you open
the app or bring it back into view, and with the next notification.

The daemon sends through the browser's push service (Apple, Google or
Mozilla), encrypted for your device: the service sees neither the title nor
the text. See [Web notifications](http-api.md#web-notifications) for what is
sent, when, and how the daemon keeps it safe.

### Web tabs

A **web tab** shows a site in an iframe instead of a terminal. Its main use is a
live dev-server preview: an agent starts a dev server in its worktree and adds a
tab for it, so you watch the app while the agent builds it.

You or an agent create web tabs with the CLI or the API. The pane header has no
button for them, because the target comes from whatever the agent is running. (A
[VS Code tab](#vs-code-tabs) always opens the worktree, so it does have one.)

```bash
# a dev server on port 5173
af sessions tab-create my-session --kind web --port 5173

# a specific page, or any URL
af sessions tab-create my-session --kind web --url http://localhost:8899/viewer.html
af sessions tab-create my-session --kind web --url https://example.com/docs
```

What the pane shows depends on the target:

- **A loopback target** (`--port`, `localhost`, `127.0.0.1`, `::1`) is reached
  by the daemon, not by your browser, so it works when you view the web UI from
  another machine too. In an off-box session that loopback is the session's
  workspace, reached through its agent-server. The daemon proxies only loopback
  targets, so it cannot be used as an open proxy.
- **An external target** (`https://…`) is not embedded, because many sites
  refuse to be framed. The pane says "This site may block embedding." and links
  to the site.

The bar above the frame has **Reload** and **Open**, which opens the tab in a
browser tab of its own. If the dev server is not running, the pane says so;
start it and press **Retry**.

#### Telling the agent about a page

To comment on a page without leaving it, press **Tell the agent** in the bar (on
a phone, the robot icon). A box opens over the bottom of the page, above the
on-screen keyboard on a phone. Type or dictate, then press **Enter** or **Send**;
**Shift+Enter** starts a new line. The message goes to the session's agent with
one line in front naming the tab:

```
About the web tab "Preview" (opened at http://localhost:5173/settings?tab=2):
The save button is under the footer on a narrow window.
```

The address is the one the tab was created with, without any `user:password@`
part. The name and address are put on one line, with control characters removed
and long values cut short, so a tab name cannot add lines to your message.

You stay on the page. The box says what happened:

- **Delivered to the agent**: the box is cleared.
- **Sent, but af could not confirm delivery**: the agent may have it. Check the
  Agent tab before sending it again.
- **Not delivered**: af refused it before sending anything, with the reason.
  Your text stays in the box.

Any other error, such as a dropped connection or a failure partway through,
reads as "could not confirm delivery" with the error, because the message may
have arrived. While a send takes a while the box says "Waiting for the session
to answer…". Closing the box does not stop a send: open it again to see it
still sending, and then its result. **Esc** or **Close** closes the box and
keeps what you typed for that tab until you reload
the page. The microphone in the box types into it, as it does in a terminal, and
never sends by itself. Closing the box stops it.

The box is on web tabs only, not on VS Code or Proposal tabs, and not while the
session is archived. The page in the frame cannot open, fill or send it.

A web tab is only a URL, with no process behind it. It survives a daemon restart
and an archive and restore. While its session is archived the tab is kept but
inert: the pane says "This session is archived. Restore it to load this web
tab.", the daemon does not proxy the target, and the tab cannot be deleted. The
target is a `localhost` port from when the tab was created, and by now that port
may belong to another program. `af sessions restore` brings the tab back.

In the **TUI** a web tab shows its URL and a pointer to the web UI. Tab
navigation treats it like any other tab.

#### With no setup

A page works best on an origin of its own. Then its own `fetch()` calls,
`localStorage`, cookies and absolute asset paths (`/assets/app.js`) work as they
do when you open the dev server directly. So each web tab with a loopback target
in a local session gets **its own local port**. The pane shows the tab at the
web UI's own host with the tab's port (`http://127.0.0.1:<port>/` for the
default web UI), at the target's own path. The dev server needs no
configuration.

With [`network.tab_origin_ports`](configuration.md#global-config) unset, the
daemon uses a default pool of 32 ports inside 20000–24799. Where in that range
depends on the af home, so the pool is the same after every restart, and two af
homes on one machine rarely share it.

- The default pool is offered only to a web UI opened at `localhost` or a
  loopback IP, such as the default `http://127.0.0.1:8443`. At any other address
  tabs use the [shared address](#the-shared-address-and-its-limits).
- A port is bound, on loopback only, when a tab first asks for one. A port that
  another program holds is skipped.
- Before the web UI moves a tab to its port, it checks that this browser can
  reach the port and keep a cookie there. If not (an SSH tunnel that forwards
  only the web UI's port, or a browser that blocks cookies), the tab stays on the
  shared address with no notice. The page then stops trying the default pool
  until you reload it.
- A tab keeps its port across daemon restarts (the daemon stores it in
  `editor-origin-ports.json` in the af home), so the page's storage is kept too.
- **Open** leads to the tab's port once the pane has reached it. Before that, it
  leads to the shared address.

A VS Code tab you view on this machine uses the same pool, one port per session,
unless the [preview listener](#the-preview-listener) serves it.

#### From a phone or another machine

A browser on another machine cannot reach the default pool. Declare a pool, and
expose its ports the same way you expose the web UI:

```sh
af config set network.tab_origin_ports 9100-9119
for p in $(seq 9100 9119); do tailscale serve --bg --https=$p 127.0.0.1:$p; done
```

- A tab then lives at the web UI's own scheme and host name, with the tab's
  port: `https://<host name>:9100`. So serve the ports with the same scheme as
  the web UI. A web UI on `https://` cannot frame a port on plain `http://`, and
  the pane says the port is not reachable.
- Expose every port in the pool. A tab can land on any of them: a port another
  program holds is skipped, and a tab whose port was taken later moves to
  another one, with its storage.
- Add the front door's host name to `network.allowed_hosts`, as for the web UI.
  A proxy that rewrites `Host` must send the browser's in `X-Forwarded-Host`. See
  [Host names the daemon answers to](remote-http-auth.md#host-names-the-daemon-answers-to)
  and [Behind a reverse proxy](remote-http-auth.md#behind-a-reverse-proxy).
- Over SSH, forward each pool port to the same port number, as well as the web
  UI's port.
- No restart is needed. Reload a tab, or open a new one, and it gets its port.
  The save names any port that another program already holds. Ports bound for an
  earlier pool stay bound until the daemon restarts.
- With a declared pool, **Open** leads to the tab's port at once. If the pool has
  no port to give, Open shows "No address for this tab" instead, or returns to
  the session in the web UI when the web UI needs the token.

#### Turning it off

```sh
af config set network.tab_origin_ports off
```

Every web tab then uses the shared address (the preview listener no longer
serves web tabs), and so does a VS Code tab on this machine that the preview
listener does not serve. A config file that sets the key
to `""` also means off. `af config unset network.tab_origin_ports` brings back
the default pool.

#### The shared address and its limits

A tab without a port of its own is served from the web UI's own address, under
`/v1/webtab/<session>/<tab>/`. That happens when:

- the pool is off;
- the web UI is not at a loopback address and no pool is declared;
- this browser cannot reach the tab's port, or does not keep a cookie there;
- every port in the pool belongs to a live tab;
- the session is off-box;
- the web UI was opened at an IPv6 literal such as `http://[::1]:8443`. Open it
  at a host name or an IPv4 address instead.

There the page runs in a sandbox with an opaque origin, so it cannot reach the web
UI or read its token. The daemon sends the same sandbox with every answer, so the
address behaves the same when you open it in a browser tab of its own. The path
under the prefix follows the dev server's path, so relative URLs (`x.css`,
`../shared.css`) work. Over a listener that needs the token, a cookie limited to
this path keeps the page's own loads authorized (see
[the web-tab preview cookie](remote-http-auth.md#the-web-tab-preview-cookie-and-x-forwarded-proto)).

The opaque origin costs the page three things:

- **Absolute asset paths.** `/assets/app.js` resolves outside the tab's prefix
  and gets a 404 that names the problem. Give the dev server a base path that
  matches the prefix (Vite `base`, webpack `publicPath`, Next `basePath`), or use
  relative URLs.
- **The page's own requests.** A `fetch()` or `XMLHttpRequest` to its own server
  is a cross-origin request with `Origin: null`. Scripts, styles and images still
  load, so the page renders without its data. Chromium logs a CORS error; Safari
  reports only `TypeError: Load failed`. When the daemon asks for the token, such
  a request never reaches the dev server. When it does not
  (`network.require_token` off, or a loopback request with
  `network.require_loopback_token` off), a simple `GET` succeeds only if the dev
  server answers `Access-Control-Allow-Origin: null` (Vite: `server.cors`). That
  lets every sandboxed page read it, so keep it to a local dev server. A request
  that needs a CORS preflight, such as a JSON `POST` or one with a custom header,
  always fails: the daemon answers the preflight itself.
- **Storage.** `localStorage`, `sessionStorage` and `document.cookie` throw a
  `SecurityError`, so an app that reads them at startup without a guard does not
  render. IndexedDB and service workers are not available.

When a page's own request is refused here, the pane shows a notice with the next
step (see [Troubleshooting web tabs](#troubleshooting-web-tabs)).

#### The preview listener

[`network.preview_listen_addr`](configuration.md#global-config) is an older way
to give a tab an origin of its own, and it is planned to go. It now serves
**VS Code tabs only**. Set to a fixed loopback address such as `127.0.0.1:8444`,
it opens a second plain-HTTP port that serves each session's editor at
`http://af<label>.localhost:8444/` (see
[Per-session editor origins](#per-session-editor-origins)). The port never serves
the control API, and it is off by default.

Web tabs no longer use it. A web tab gets a port of the
[pool](#with-no-setup), else the [shared address](#the-shared-address-and-its-limits).
Against the preview listener, that costs a web tab:

- **Its own cookie jar.** All tab ports on one host share one, as described
  below.
- **Service workers.** A tab's port refuses them.
- **An unlimited number of tabs.** When every port in the pool belongs to a live
  tab, the next tab uses the shared address and the pane says so.

If you had `network.preview_listen_addr` set and the pool off
(`network.tab_origin_ports off`), web tabs viewed on this machine now use the
shared address. Turn the pool back on with `af config unset
network.tab_origin_ports`. An old preview address of a web tab, still open or
bookmarked, shows "Preview address expired" and asks you to open the tab from af
again.

- It works only in a browser on the daemon's machine that resolves
  `*.localhost` (Chromium and Firefox do; Safari does not), with the web UI on
  plain `http://` at a loopback address. Where it works, the web UI uses it for
  an editor before the pool.
- Keep it on loopback. On this port the host name is the only key, and anything
  that reaches the port can send it. af warns about a network bind and serves no
  editors on it, so a network-bound preview listener serves nothing.

#### Who can open a tab's address

- Tab ports listen on loopback only. Another machine reaches them only through
  forwarding you set up.
- **With the token on** (`network.require_token`), every request to a tab's port
  needs that tab's key: an `HttpOnly` cookie that a browser gets only through the
  web UI, by a call that needs the token and a link that works once. Without the
  key the port shows "Tab address expired".
- **With the token off** (the default) and the web UI served, the shared address
  already serves every tab to anyone who can reach the daemon. So a web tab's port
  lets a page load in without a key, and sets the key. The tab's address then
  opens in another browser, as a Home Screen app, or after a daemon restart. Only
  a page load gets in this way; the page's own requests need the cookie it set. A
  link from another website gets a page with a link to the tab instead.
  `network.require_loopback_token` changes nothing here, because behind
  `tailscale serve` every visitor looks like loopback. Turning the token on
  applies to the next request.
- An editor's port always needs the key, with the token on or off, because it
  serves a shell.
- **One cookie jar.** Browsers keep cookies by host name, not by port, so all tab
  ports on one host share one cookie jar, as dev servers on different `localhost`
  ports already do. An app's cookies are sent to every other tab on that host, and
  pages there can read them unless they are `HttpOnly`. Two apps that use the same
  cookie name overwrite each other's. Each port keeps its own `localStorage`,
  IndexedDB and other storage. af's own cookies are `HttpOnly` and are never
  passed to a dev server. A page's `Clear-Site-Data` there cannot clear
  the shared cookies: af removes `"cookies"` from it and turns `"*"` into
  `"cache"`, `"storage"` and `"executionContexts"`.
- A port answers only its own page's requests and a page load into it. Only the
  port itself and the web UI addresses that opened it may frame it. It refuses
  service workers and its answers are not cached. When a port goes to a new tab,
  the browser clears its old storage for that port first. A page of the old tab
  that is still open in another window shares the new tab's origin, so close a
  preview's other windows when you delete it.

#### Troubleshooting web tabs

In the pane:

- **"No dev server is answering at … yet."** Start the dev server, then press
  **Retry**.
- **"Could not reach the daemon to check …"** The browser lost the daemon. Check
  `af daemon status` and that the web UI still loads.
- **"This site may block embedding."** The tab's target is external. Use the
  link.
- **"Cannot open web target … safely"** The target looks local to the browser
  but is not a loopback address the daemon proxies. Recreate the tab with
  `--port` or a `http://localhost:<port>` URL.

Notices above the frame. Each can be dismissed, and stays dismissed for that tab:

- **"Every port in network.tab_origin_ports belongs to a live tab…"** Widen the
  pool, or archive sessions you are done with, then reload. A full pool takes
  back only the port of an archived or deleted session or tab.
- **"Every port in network.tab_origin_ports that this editor could use has served
  a web tab…"** An editor never takes a port that a web tab used, because a page
  of that tab may still be open. A new web tab reuses such a port, taking it back
  from a closed tab first, before it takes one an editor could use. So this
  appears only when more web tabs and editors are open at once than the pool
  holds, or on an install whose ports were used up by v1.0.402 or earlier, which
  gave every new web tab a fresh port. Move the pool to a new range, for example
  `af config set network.tab_origin_ports 9200-9219`, and expose those ports.
  Each tab then starts with empty browser storage, once.
- **"This tab's own address (port …) is not reachable from this browser…"** Only
  for a declared pool. Expose that port with the same scheme as the web UI, as
  the notice's `tailscale serve` line does, then reload.
- **"This page's own requests to its server are being refused…"** The page is on
  the shared address and its own requests fail. With no pool declared, the notice
  gives the `af config set network.tab_origin_ports 9100-9119` and
  `tailscale serve` lines; otherwise it asks you to expose the pool. It appears
  only after such a request failed.

On a tab's own address, or after **Open**:

- **"Tab address expired"** The key is gone, after a daemon restart or in a
  window at another address. Reload the af web UI.
- **"Web tab closed"** The tab was closed, archived or pointed off this
  machine. Open it again from its session.
- **"Cookies are off"** Allow cookies for that address, then reload.
- **"Open this web tab?"** The visit came from another website, or the browser
  did not say where it began. Safari and every iPhone browser do this for a
  long-press or a modified click on **Open**. Click the link on the page.
- **"No address for this tab"** Open found the declared pool full. See the
  first notice above.
- **"Open this tab from af"** Open's link was used from outside the web UI. Open
  the tab from its session.
- **A 404 that names an absolute-path asset.** See
  [the shared address](#the-shared-address-and-its-limits).

When the web UI needs the token, the pages that **Open** would show ("Open this
web tab?", "No address for this tab" and "Open this tab from af") are replaced by
a return to the session in the web UI, so the token never stays in the address
bar. If Open seems to do nothing, use a plain click on Open, or widen the pool.

### VS Code tabs

A **VS Code tab** is a full VS Code editor, in the browser, opened on the
session's **worktree** — so you can read and edit what an agent is building
without leaving the web UI. It renders as a pane like any other tab, and works in
splits and drag/drop.

Unlike a web tab it takes **no target**: the session's worktree is always what it
opens. That is what makes it offerable from the pane header's **VS Code** button,
next to **Terminal**. From the CLI:

```bash
af sessions tab-create my-session --kind vscode --name editor
```

!!! note "code-server is not bundled — install it yourself"
    af **detects** an editor rather than shipping one. It looks for
    [`code-server`](https://github.com/coder/code-server#install) first, then
    [`openvscode-server`](https://github.com/gitpod-io/openvscode-server), on the
    daemon's `PATH`. If neither is installed the tab still creates, and the pane
    shows an install hint instead of an error — install the editor and reload the
    pane. To point af at a binary outside `PATH` (or under another name), set:

    ```toml
    # ~/.agent-factory/config.toml
    vscode_server_binary = "/opt/code-server/bin/code-server"
    ```

    This key is **global-only**: it names a binary the daemon executes, so a
    repo's checked-in config can never choose what af runs on your machine.

    For an **off-box** session (docker, ssh, sandbox, or a remote-hook backend)
    the editor is detected, started, and stopped on the **session's host** by the
    agent-server running there — not on the daemon's machine — so the `PATH`
    search runs on the workspace host: install `code-server`/`openvscode-server`
    there, and the daemon only relays the editor's socket to the browser (see
    [Remote hooks](remote-hooks.md#capabilities-and-the-agent-server)). The
    `vscode_server_binary` override is read from the host's
    `~/.agent-factory/config.toml` only by an agent-server launched **without**
    the install policy — a launch-style remote hook. The built-in `docker`,
    `ssh`, and `sandbox` backends start the agent-server with `--policy-file`,
    whose policy does not carry `vscode_server_binary`, so on those the editor is
    selected by the `PATH` lookup alone, which only recognises the names
    `code-server` and `openvscode-server`: to use a renamed or out-of-PATH binary
    there, put it on the workspace host's `PATH` under one of those names (a
    symlink or wrapper works).

**How it runs.** Locally the daemon starts **one** code-server per session — shared by
every VS Code tab and pane in it — the first time a pane renders, listening on
a **0600 unix socket** in a `0700` directory under the af home (no TCP listener
at all). For an off-box session the agent-server on the session's host starts
that code-server instead, and the daemon relays its socket. A local editor is
reached through the daemon's `/v1/webtab/` proxy when it has no origin of its own,
which is what makes it work for a **remote viewer** (Tailscale/SSH) and what puts
the daemon's auth policy in front of that route. On a cold start the pane briefly
shows "VS Code is still starting…" and resolves itself.

**An off-box session's editor opens only on an origin of its own.** Its bytes come
from the session's workspace, and VS Code cannot run sandboxed, so af never serves
it on the web UI's address: a compromised workspace would otherwise run script as
the web UI itself. It opens on the [per-session editor
origin](#per-session-editor-origins) when `network.preview_listen_addr` is set to a
fixed loopback port and you view from this machine, or on a [port of
`network.tab_origin_ports`](#from-a-phone-or-another-machine) when you view from
elsewhere. With neither, the pane says which one to turn on.

#### Per-session editor origins

A VS Code tab gets an origin per **session**, not per tab, so both of a session's
editors share one. This keeps sessions apart: VS Code in the browser keeps its
state in the origin's storage, and its terminal history is not tied to a
workspace. On one shared origin, *Terminal: Run Recent Command* in one session
would offer another session's commands, which can hold paths, branch names and
secrets.

- From this machine, with `network.preview_listen_addr` on a fixed loopback port,
  the editor gets a `*.localhost` origin on that port. Unlike a web tab's, it is
  the same after a restart, because the layout and history live behind it. It is
  derived from `editor-origin-secret` in the af home; delete that file and every
  editor starts fresh. A network bind or a `:0` port gives editors no origin.
- Otherwise the editor gets a port of `network.tab_origin_ports`, or of the
  default pool when you view from this machine (see [Web tabs](#with-no-setup)).
- An editor's state does not move when its origin changes, so it starts empty
  once. Settings, extensions and themes are shared by every session's editor and
  are kept.

The editor is stopped when its last VS Code tab is closed, and when the session is
archived or killed — and, **locally**, on daemon shutdown, so nothing is left
running. For an off-box session the stop on tab close is best effort: if the
agent-server is unreachable at that moment the tab still closes and the failure
is only logged, so the host-side editor keeps running until the session is
archived or killed (or the agent-server itself is torn down). An **off-box** editor is owned by the agent-server on the session's
host, which uses a separate namespace from the daemon's, so a daemon restart does
not stop it: it keeps running and is relayed again on the next render. If it
ever dies, the next render starts a fresh one. Nothing about it is persisted: the
tab survives a restart and simply starts a new editor when you next open it.

!!! warning "`--auth none`, and why that is safe here"
    The editor runs with authentication **off**, because it is only ever
    reachable through its 0600 unix socket, which is gated to **your** account by
    filesystem permissions — the same posture the daemon's own control socket
    has. Anything running as you can dial that socket; that same-user boundary is
    the protection, not the proxy. Your browser reaches it through the daemon's
    `/v1/webtab/` proxy, so the daemon's auth policy applies to that route. It
    runs as **you**, with your `PATH` and your code-server settings/extensions.

    That filesystem boundary is the protection only **locally**, where the
    editor's socket never leaves the daemon host. For an **off-box** session the
    editor is instead reached through the agent-server's `/v1/agent/relay`
    route, which `startTCPListener` token-gates with the agent-server's bearer
    token over the same plain-HTTP listener its other routes use — so the
    boundary there is that token plus the private transport the agent-server
    is reached over — the tunnel or network the built-in `docker`, `ssh` and
    `sandbox` backends set up themselves, or, for a launch-style remote hook,
    whatever your `launch_cmd` exposes it on — not a same-user socket.

    Note that a VS Code pane is deliberately **not** origin-sandboxed the way a web
    tab is: VS Code cannot run under an opaque origin. For a **local** session that
    is acceptable because the daemon controls what is served there (a code-server it
    started, on your worktree), and a local workspace already runs as you. Only the
    editor's own workbench keeps a real origin: its shell, VS Code's own static
    files and its sign-in callback. Everything else the editor serves answers as an
    opaque-origin page, on every origin the editor is reached through. That covers
    code-server's port forwarding (`/proxy/<port>/`, `/absproxy/<port>/`, in any
    spelling) and VS Code's route for worktree files (`vscode-remote-resource`). So
    a dev server or a repository's HTML file opened there runs neither as the web UI
    nor as the editor, whose origin is its terminal.

    **Webviews are the exception.** VS Code renders notebook outputs and extension
    views inside its webview host, which is part of the workbench and gives them a
    real origin, and code-server serves that host on the editor's own origin. So
    a notebook's HTML output, or an extension's view, runs with the editor's origin.
    For a local editor opened on the web UI's address, that is the web UI's origin,
    with its token. Open notebooks only from repositories you trust there, or give
    local editors an origin of their own: `network.preview_listen_addr` when you
    view from this machine, `network.tab_origin_ports` from elsewhere (above).
    af bounds who may load those pages as a class, not by name: an editor's static
    documents are framed or navigated only by the editor's own origin. A page under
    the editor's static tree loaded into a nested browsing context (an iframe,
    frame, object or embed) from another origin — another editor-origin port shares
    the hostname and differs only by port — is refused. So one session's editor
    cannot hand its webview or extension-host channel to a page on another, and a
    code-server version with a third such host page is covered without an update.

    Editor routes also serve only a **canonical** path. A request whose path has an
    empty segment (`//`), a `.`/`..` segment, or an encoded separator (`%2F`, `%5C`)
    is answered with `400` rather than left for the editor to collapse. One
    user-visible effect: a **code-server port-forwarded app** (reached through
    `/proxy/<port>/` or `/absproxy/<port>/`) that requests a URL containing `//` or
    an encoded slash now gets a `400`; it must send the cleaned path. A dev server
    reached as a web tab is unaffected.

    The editor's WebSocket, which carries that terminal, is accepted
    only from the editor's own page: af refuses a handshake whose `Origin` names any
    other origin, on every address the editor is served on. It works behind the
    same front doors the web UI's own streams do: the front-door name must be in
    `network.allowed_hosts`, and a proxy that rewrites `Host` must forward the
    browser's in `X-Forwarded-Host` (see [Host names the daemon answers
    to](remote-http-auth.md#host-names-the-daemon-answers-to) and [behind a reverse
    proxy](remote-http-auth.md#behind-a-reverse-proxy)). An **off-box** session's
    editor is never served on the web UI's address at all (above). Do not expose the
    daemon's listener to a network you do not trust.

In the **TUI** a VS Code tab shows a placeholder — a terminal can't render an
editor. Tab navigation (`1`–`9`, the sidebar tree) treats it like any other tab.

### Proposal tabs

A **Proposal tab** edits a proposal: a set of markdown docs that you and the agent
write together. `af proposal start` and `af proposal attach` create it. From the
CLI:

```bash
af sessions tab-create my-session --kind docs --proposal auth-rework
```

- The strip at the top has one tab for each doc. **+** adds a doc from a template
  that the proposal does not use yet, or a blank doc.
- The editor shows markdown rendered. The line with the cursor shows its source.
  Callouts `> [!question]`, `> [!todo]` and `> [!decision]` each get a colour.
- Your edits save 500 ms after you stop typing. The header shows "Saved",
  "Saving…" or "Merged agent edits". The question count in the header goes to
  the next open question, in any doc.
- When the agent changes a doc that you have not edited, the tab reloads it and
  keeps your cursor. When you both changed the same lines, a banner asks you to
  keep yours, take the agent's, or show both. "Show both" puts both versions
  between conflict markers, and autosave waits until you remove them. If you
  close the tab or the page first, the doc saves with the markers in it, so no
  edit is lost and the agent sees both sides.

The editor loads the first time a Proposal tab opens. In the **TUI**, `Enter`/`o`
on a Proposal tab opens its docs read-only.
