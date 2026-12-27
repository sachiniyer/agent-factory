# Sessions and worktrees

For anyone who wants to know exactly what `af` does to their repository. After
this page you will know what a session owns, how its branch and worktree are
created and cleaned up, and the difference between archiving one and killing it.

The core idea in Agent Factory is simple: **one agent, one git worktree, one
branch.** Every session you create is a real, separate working tree of your
repository, checked out on its own branch, with the agent running inside it.

## Why worktrees

Running several AI agents against a single checkout is a recipe for chaos: they
overwrite each other's edits, trip over half-finished changes, and leave you
unable to tell whose work is whose. A [git
worktree](https://git-scm.com/docs/git-worktree) solves this at the level git
already understands — it's a second (third, fourth…) checkout of the *same*
repository, sharing history but with its own working directory and branch.

Because each session gets its own worktree:

- **Agents never collide.** Five sessions can edit overlapping files at the same
  time; each sees only its own working tree. There is no shared mutable state to
  race on.
- **Every session is reviewable.** The work lands on a branch. You review and
  merge it with your normal git and pull-request flow — nothing about Agent
  Factory is in the way of `git diff`, `gh pr create`, or your CI.
- **Finishing work is restorable by default.** Archive a session and `af` moves
  the worktree aside with the branch and changes intact, ready for restore. If
  you really want to discard it, kill permanently removes the session even when
  its branch has uncommitted or unmerged work.

## The lifecycle of a session

1. **Create.** You give a session a name (and optionally a starting prompt).
   `af` creates a branch (prefixed per your config — `username/` by default), adds a worktree
   for it (next to your repo by default; see `worktree_root` in
   [configuration](configuration.md) for the subdirectory option), and starts
   your chosen agent in that directory. Any configured post-worktree setup commands
   run first, so the agent starts in a ready environment.
2. **Work.** The agent runs in its worktree. You watch it in the Agent tab,
   interact in-pane, or attach full-screen. Extra [tabs](tui.md#tabs) can run a
   shell or a long-lived process (a dev server, a test watcher) in the *same*
   worktree, sharing the agent's files.
3. **Archive.** Archiving is the default "done" action: it tears down the
   session's tmux and moves its worktree out of the way, but keeps the record
   and branch. Restore it later and the worktree comes back and the agent
   re-spawns.
4. **Delete session.** Killing a session permanently ends the agent, removes the worktree,
   and deletes the branch when Agent Factory owns it. Uncommitted or unmerged work
   in af-owned resources may be lost; use archive instead when you need the work
   to remain restorable.

## In-place sessions

Sometimes you don't want a new worktree — you want an agent in the repo you're
already sitting in, on the branch you already have checked out. `af sessions
create --here` (alias `--in-place`) does exactly that: the agent runs in the
repo root at its current branch, **no worktree or branch is created**, and
killing the session never removes your working tree or branch.

## Local and remote

Everything above describes **local** sessions — worktrees on the machine running
`af`. Sessions can also run on an **off-box** backend: a container (`docker`),
a host you name (`ssh`), your own ssh command (`sandbox`, see
[backends](backends.md#sandbox-backend)), or [remote hooks](remote-hooks.md),
where your `launch_cmd` provisions a workspace and exposes an `af agent-server`
and `delete_cmd` tears that workspace down. The
session shows up in the same sidebar with the same Agent tab, attach, and kill
experience. The worktree-isolation model is the same; only the machine changes.

**Pasted images.** An image you paste into a session from the web client (`POST /v1/PasteImage`) is saved on the machine where the agent runs, never in
the worktree, so it cannot be committed by accident. af accepts PNG, JPEG, GIF
and WebP up to 10 MiB, checked by content, and picks the file name itself. A
local session's images go in `<AF home>/af-images/<session id>/`, and a
sandbox's go in `af-images/` inside its session directory. When the session's user may not write there, or the session directory is on a read-only file system, the image goes to a private temp folder instead. That happens in a Docker session, whose session directory is the root-owned folder of the `af` binary, and the temp folder goes when the container does. Any other failure is reported as it is. af refuses to save through a linked `af-images` folder, because it will not delete through a link. Both folders are
readable by you only (0700, files 0600). A local session's images are deleted
when the session is killed. Archiving keeps them, so a restored session still
finds them. A sandbox's images go when its session directory is removed, on
kill and on archive. af never logs image bytes, and `af bug-report` never
collects them.

## Who owns the state

You never manage worktrees by hand, and the TUI isn't the thing that creates
them either. A background **daemon** is the single writer that owns every
session record and performs every worktree operation — see
[The daemon](daemon.md). That's what keeps the sidebar, the CLI, and the HTTP
API showing the same truth, and what lets a dead agent process be re-spawned
without losing its worktree.
