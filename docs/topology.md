# One daemon, many machines

This page is for someone who has installed `af` and wants to run the daemon on
one always-on machine, run the sessions on other machines, and drive it all from
a laptop or phone. It covers the pieces, which to use, a worked setup, what you
trust, and what happens when a part goes down. Mechanics live on the pages it
links to.

## The pieces

| Piece | Where it runs | What it needs |
|---|---|---|
| **Daemon** | One machine you keep up: the *daemon box* | `af`, `git`, OpenSSH 7.6 or newer, ssh keys for your hosts, and a `gh` login if sessions should push |
| **Session hosts** | Listed hosts, or one fresh machine per session that your hook script makes | `git`, `tmux` 3.2 or newer, `sh`, the agent CLIs; af copies its own binary over |
| **Clients** | Anywhere: the TUI or CLI on a laptop, a browser, a phone | `af` (or just a browser) and a route to the daemon |

You own the network between them. af opens no VPN and edits no ssh config. The
examples here use a tailnet, but any private network works.

Everything that is not a session's workspace stays on the daemon box: session
records, the project registry and clones from `af projects add <git-url>`,
registered accounts, hook scripts and `setup_commands` (both run there, as you),
and every `local` session. Sessions without `--host` or a repository backend
are still local, so the daemon box needs tmux and an agent CLI too if you run
any there.

## Choosing where sessions run

| | Listed host (`backend = "ssh"`) | Hook sandbox (`backend = "hook"` with `provision_cmd`) |
|---|---|---|
| **What it is** | A long-lived machine in your global `[hosts.<name>]` list | A machine your script makes for one session and deletes after it |
| **Set up with** | `af hosts add` | A provision script and a delete script checked into the repository |
| **Agent login** | The host's own, or a registered account af syncs into the session | The machine's own, or a registered account with `hook_credentials.agent` on |
| **Push as you** | `push_credentials` on a dedicated host | `hook_credentials.push` per project |
| **Read** | [SSH backend](backends.md#ssh-backend) | [Remote hooks](remote-hooks.md) |

Start with a listed host: it needs no scripting. Move to hook sandboxes when you
want a clean machine per session, or many at once. `backend = "sandbox"` is the
listed-host path through your own ssh command, for jump hosts and bastions; see
[Sandbox backend](backends.md#sandbox-backend).

To make one the default, set
[`default_backend`](configuration.md#global-config):
`af config set default_backend hook` for every project, or
`af config set --project <p> default_backend ssh` for one. Nothing switches by
itself: with the key unset, sessions stay local even after you add hosts. A
repository's own checked-in `backend` wins over it, and the create says so.
Scheduled and watch tasks ignore it and run where the task's `host` or the
repository's `backend` puts them, on the daemon box by default. A session you
coordinate others from (one titled `root`, say) is an ordinary session, so start
it with `--backend local` to keep it on the daemon box. `--backend local` is
also the way back for any single session.

## A worked setup

A daemon box called `box`, one listed host called `build`, both on a tailnet,
and a laptop.

**1. Install the daemon so it survives logout and reboot.** On `box`:

```bash
af daemon install
```

On Linux this turns on systemd lingering for your user. If it can't, it stops
and prints the `sudo loginctl enable-linger <you>` to run first. See
[The daemon](daemon.md#lifecycle).

**2. Put the web listener behind `tailscale serve`.** The listener stays on its
default loopback address, `127.0.0.1:8443`. Tailscale terminates TLS with a
certificate for the box's tailnet name, so turn on HTTPS certificates for your
tailnet first.

```bash
af config set network.require_token true
af config set network.require_loopback_token true
af config set network.allowed_hosts box.tailnet.ts.net
tailscale serve --bg http://127.0.0.1:8443
```

`tailscale serve` connects to af from loopback, and af does not ask a loopback
peer on a loopback listener for the token. Without the two `require_*` lines,
every device on your tailnet can drive the daemon with no token. The
`allowed_hosts` line lets af answer the tailnet name `tailscale serve`
forwards. See
[Reverse proxies and the loopback exemption](remote-http-auth.md#reverse-proxies-and-the-loopback-exemption)
and [Host names the daemon answers to](remote-http-auth.md#host-names-the-daemon-answers-to).

**3. Add a session host.** Still on `box`:

```bash
af hosts add build af@build.tailnet.ts.net --default
```

This saves the host, probes it for `git`, `tmux` and `gh`, and prints the fix for
anything missing. `--default` sets `default_host`, which a repository's
`backend = "ssh"` with no `[ssh]` host of its own falls back to. Add
`--push-credentials` only on a fresh machine that runs nothing but your af
sessions (see [Trust](#what-you-trust)). See
[Adding and checking a listed host](backends.md#adding-and-checking-a-listed-host).

**4. Register a project by URL.** From `box` or any client:

```bash
af projects add https://github.com/you/widgets
af projects list            # shows the clone's path on the daemon box
```

The daemon clones it under `projects_root` (default `~/.agent-factory/projects`)
with its own git credentials.

**5. Point the laptop at the daemon.** On the laptop:

```bash
ssh box 'af token show --json' | jq -r .data.token \
  | af target set https://box.tailnet.ts.net --token-stdin
af                          # the TUI, now on box
```

The browser client is at `https://box.tailnet.ts.net` and asks for the same
token. See [Save the target once](remote-http-auth.md#save-the-target-once).

**6. Start a session on the host.**

```bash
af sessions create fix-login --repo <path from af projects list> --host build \
  --prompt "fix the login redirect"
```

Against a remote daemon, `--repo` is a path on the daemon box and is required.
`--host` implies `--backend ssh`. The TUI and web pickers offer the same hosts.
To make a host the default for a repository, commit `backend = "ssh"` to its
`.agent-factory/config.toml` and rely on `default_host`. To make it your default
everywhere without committing anything, run `af config set default_backend ssh`
on `box`; see [Choosing where sessions run](#choosing-where-sessions-run).

A few verbs act on files that exist only on the daemon box, so they refuse a
remote target: `af hosts`, `af token`, `af daemon restart`/`install`,
`af doctor`, and `af accounts login`. Run them over ssh. See
[Which verbs follow the target](remote-http-auth.md#which-verbs-follow-the-target).

### Credentials on the hosts

- **Agent login.** A listed host uses the agent CLI's own login on that host. To
  use one of your registered accounts instead, pass `--account <name>` or set
  `default_accounts`; af copies only the credential files into the session's own
  directory and removes them at teardown. See
  [Session-scoped account sync](backends.md#session-scoped-account-sync-listed-hosts).
  A hook sandbox gets an account only with `af config set hook_credentials.agent true`.
  See [the session's credential account](remote-hooks.md#the-sessions-credential-account-on-a-provision_cmd-sandbox).
- **git and `gh`.** The clone needs no token when the origin is public, or when
  the host has its own credentials. To let sessions push and open pull requests
  as you, opt in with `push_credentials` on the host entry or
  `hook_credentials.push` for a project. Each use fetches the daemon box's `gh`
  token over the session's own callback; nothing is stored on the host. To lend
  a narrower token, see
  [Token source for lent push credentials](backends.md#token-source-for-lent-push-credentials).
- **Other variables.** `[remote_env]` sends values the daemon resolves; see
  [Session environment isolation](configuration.md#session-environment-isolation).
  An absolute `program_overrides` path such as `/opt/codex` launches off-box
  without its agent's credential variables, because only a bare agent name is
  granted them there; list the names it needs in `session_env_passthrough`.

### Faster hook sandboxes

A hook machine made from an image that already holds a checkout can hand it to
af with `workspace_seed`, instead of a fresh clone per session. See
[Skipping the clone](remote-hooks.md#skipping-the-clone-workspace_seed).

## What you trust

- **The daemon box is the root of trust.** It holds your agent logins, your
  `gh` login, the ssh keys to every host, and the bearer token. Anyone with a
  shell as you there controls everything else.
- **The token is full access.** Anyone holding it drives every session.
  `af token rotate` replaces it at once. See
  [Security notes](remote-http-auth.md#security-notes).
- **Sessions call back with their own credential, not the token.** Each session
  reaches the daemon over its own ssh connection, with a credential scoped to its
  project. It works with the network listener off or token-protected. It can do
  what a local agent in that project can, including create sessions.
- **A listed host opted in to push credentials is trusted as a whole machine.**
  Every session there runs as the same ssh user, so any process that user ever
  ran can ask for a session's push credential. af refuses to lend it on a host
  where code you didn't place has run, and on sessions other sessions
  created. See [Push credentials (listed hosts)](backends.md#push-credentials-listed-hosts).
- **A hook project opted in to push credentials trusts its sandboxes and its
  scripts.** Anything inside a live sandbox can push to that session's origin,
  and the repository's `provision_cmd` runs on the daemon box as you. See
  [Push credentials (hook sandboxes)](backends.md#push-credentials-provision_cmd-hook-sandboxes).

A repository can never turn on any of these opt-ins: `hosts`,
`push_credentials`, `hook_credentials`, `remote_env`, `session_env_passthrough`
and the `network` keys are global or machine-local only, and a checked-in value
is refused.

## When a part goes down

| What fails | What happens |
|---|---|
| **A client** (laptop closed, browser tab gone) | Nothing. Sessions keep running; reconnect when you like. |
| **The network between client and daemon** | Clients can't reach the daemon. Sessions keep running. If hosts are on the same network, see the host rows below. |
| **The daemon restarts, or the daemon box reboots** | The agents on hosts keep running: their agent-server is detached from the daemon. On start the daemon reattaches each ssh, sandbox and hook session to its running agent-server in the background, with no re-clone, and upgrades a mismatched agent-server in place. While the daemon is down, prompts, tasks, callbacks and push credentials are unavailable. |
| **The ssh connection to a host drops** | The daemon reconnects with no action from you. |
| **The agent-server dies but the host is up** | Once the host shows the old process is gone, the daemon restarts it from its recorded launch and adopts the existing workspace, so uncommitted work stays. |
| **A host is unreachable while the daemon runs** | The session can't be reached. af doesn't treat unreachable as dead, so it won't replace the workspace. It reconnects when the host answers. |
| **A listed host is unreachable when the daemon starts** | The session stays Lost and shows ssh's error from the last attempt. af retries the reattach on its own (after 1 minute, doubling to every 30 minutes) and binds the session to its running agent-server once the host accepts the connection; `af sessions restore` does the same at once, and refuses while the host is down. Only `af sessions restore --force-reap` replaces the workspace with a fresh one from `origin`, discarding uncommitted files and unpushed commits. The same holds when the host answers but its agent-server is gone and cannot be restarted in place: before af replaces the sandbox, it asks the host whether the workspace holds uncommitted or untracked files, commits on no remote (on any local branch), or a stash, and refuses if it does, naming what it found and the `--force-reap` command for that session. A host that does not answer that check is waited for, like a host that is down: af retries, and recovery goes ahead once it answers. A docker session's container is checked the same way before the replacement removes it: a running container with `docker exec`, a stopped one through a throwaway copy that has no network and none of the session's environment, which af removes afterwards. A volume or bind mount over `/workspace` can't be read that way, so it refuses as "can't tell". A hook session also retries on its own, and wakes a paused machine with `resume_cmd`. |
| **A hook machine is deleted** | Restore provisions a new one from the session's branch on `origin`. Only pushed work comes back. |
| **The daemon box is lost** | Session records live only there, and a new daemon does not adopt workspaces left on hosts. Push work you care about. |

The details, including archive and restore, are in
[Host requirements, credentials and restarts](backends.md#host-requirements-credentials-and-restarts).
