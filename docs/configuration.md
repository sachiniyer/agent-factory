# Configuration

For anyone tuning `af`: which agent it launches, where worktrees go, and what a
checked-in repository file may decide for everyone who clones it. After this page
you will know the layers config is merged from, every key and its scope, and where
each file lives.

Agent Factory reads config from several layers, merged field by field:

1. **Global** — `~/.agent-factory/config.toml`: your personal defaults, applied everywhere.
2. **In-repo** — `<repo-root>/.agent-factory/config.toml`: checked into a repository, applied whenever `af` runs in that repo.
3. **Personal per-project** — `~/.agent-factory/.agent-factory-projects/<project-id>/config.toml`: your machine-local overrides for one registered project. Never checked in. See [Personal per-project config](#personal-per-project-config).

Precedence is **app defaults → global config → in-repo config → personal per-project**: a higher layer overrides a lower one only for a field it actually sets, and `program_overrides` merges per key (a higher entry wins for that agent; lower entries for other agents still apply). The personal per-project layer sits **above** the checked-in in-repo file on purpose — the shared file is the team default, and a machine-local override exists precisely to beat it on your machine — but only preference keys admit it; repo-contract keys (`backend`, `docker`, `ssh`, hooks) never do, so a personal override can never rewrite repository reality.

Config is [TOML](https://toml.io) — chosen so it is easy to hand-edit. If you are upgrading from a version that used `config.json`, see [Migrating from JSON](#migrating-from-json) below; the change is automatic.

You can also read and write config from the CLI. Bare `af config get <key>` / `af config list` read the current repository's effective config; outside Git they fall back to global values. Add `--repo <repository-path>` to inspect another repository, and add `--explain` to see every candidate, whether it was present and allowed, and why it won or lost. Dotted reads such as `af config get program_overrides.codex --repo . --explain` show the source of one merged-table leaf. `--project` remains accepted as a deprecated read alias. The repository path is only a read-time selector: these commands do not register a project or write project identity. Displayed source locations preserve the selected/configured path spelling; symlinks are resolved only when paths must be compared for identity.

`af config set <key> <value>` writes any global config key **in place**, preserving unrelated comments and ordering and validating the value before it writes. Scalars use their ordinary text form. Tables and the `session_env_passthrough` and `sandbox_agent_config` lists use the same compact JSON shown by `af config get` and the two config panes, for example `af config set keys '{"quit":"Q"}'`. `program_overrides` and `limit_patterns` retain their convenient dotted single-entry forms, while `network.cors_allowed_origins`, `network.allowed_hosts`, `limit_account_candidates`, and `remote_env.names` remain comma-separated lists. The canonical network spellings are `network.listen_addr`, `network.preview_listen_addr`, `network.tab_origin_ports`, `network.require_token`, `network.require_loopback_token`, `network.allow_unauthenticated_network`, `network.cors_allowed_origins`, and `network.allowed_hosts` (`network.editor_origin_ports`, the earlier name of `network.tab_origin_ports`, still works under either command and in a file, but a file may not set both); the old flat spellings `listen_addr`, `preview_listen_addr`, `editor_origin_ports`, `require_token`, `require_loopback_token`, `allow_unauthenticated_network`, `cors_allowed_origins`, and `allowed_hosts` remain permanent TOML/CLI aliases and the permanent JSON spellings. The grouped spellings `docker.mount_agent_credentials`, `ssh.host_key_verification`, `sandbox.ssh`, `sandbox.binary`, and `sandbox.push_credentials` are canonical too; their old flat spellings remain permanent aliases, and if both forms occur in TOML the grouped value wins. Without `--project`, `set` edits the global config; with `--project <id-or-path>` it writes a permitted personal per-project override instead (see [Personal per-project config](#personal-per-project-config)). See [`af config`](reference/cli.md#af-config) in the CLI reference. A global write uses the same apply-on-save path as the TUI and web panes: most keys apply to the running daemon with no session loss, while each command prints the exact notice for values that wait for the next daemon or `af` launch. A `--project` write and a raw hand-edit are read the next time the relevant operation resolves that project's config. Both `set` and `unset` check the rewrite before saving it: the edited file must still load, and it must still mean what it meant — a rewrite that would move any value other than the key you named is refused, naming that value, with nothing written. That matters for a multiline value such as an `on_archive_command` shell script, whose text can legitimately contain a line shaped like `key = value` or `[section]`; such lines are string contents and are never edited (#3662).

**A symlinked global config is followed, not replaced.** If `~/.agent-factory/config.toml` is a symlink — a dotfiles repository being the usual reason — the global-config writers resolve it and rewrite the file it points at, leaving the link in place; `af config migrate` puts its `.bak` beside that real file too, where a dotfiles `git status` will show it. af logs one line per link per process saying where the write landed. A **broken** link is an error naming both ends rather than a silent replacement: af cannot tell whether you meant it to create the missing target or to write a real file at the link's own path, so it stops and lets you decide. This applies to the **global** config only. In-repo `.agent-factory/config.toml` follows a link **within the repository** and refuses one that leaves it. When the link resolves to a file still inside the repo, af rewrites that target and leaves the link in place, exactly as it does for the global file — renaming over the link instead would replace it with a regular file and strand its target holding stale content, which is the bug #1092 closed. When the link resolves outside the repository, the save is refused, naming both ends and writing nothing; reads of that file are refused the same way. That containment rule is the difference, not a blanket refusal to follow: the in-repo file is checked into a repository whose contents a clone does not control, so a link someone else committed must never be able to aim af's write at a path outside your clone. **af's own managed files refuse a symlinked path outright** (#3672). The daemon bearer token, the daemon PID file, the editor-origin secret, the autostart unit/plist, the VS Code owner record, the in-place executable swap, the auto-update check cache, the event-queue cursor, and the plugin and skill files af regenerates all stop with an error naming both ends and write nothing. These are af's own files at paths af chose, so neither answer above fits: replacing the link would silently destroy an arrangement af never asked about, and writing through it would be a promise ("af will maintain a file wherever you point this") that none of them ever made. The refusal covers deletion too, which is the asymmetry that prompted it — an autostart unit written through a link but cleaned up by unlinking the link would have left af's content behind in the target, still being read by systemd. **`tasks.json` is the exception and follows a link**, like the global config: it is the one store in the af home that users write by hand, so keeping it in a dotfiles repository is the same reasonable arrangement, and af rewrites the target and leaves the link alone. Everything else af writes — its own state files, the TUI state, the project registry — keeps the historical behaviour of replacing a link.

**A link that moves mid-write is refused, not raced.** af resolves the path once, locks the file that resolution named, and does the whole read-modify-write against it. If the link — or a symlinked `AGENT_FACTORY_HOME` above an ordinary `config.toml` — is repointed inside that window by a `stow` run, a `chezmoi` apply, a branch switch in your dotfiles repo, or an operator moving a mount, af stops and says so, naming both the file it locked and the file your path now reaches, and writes nothing. That is deliberate rather than cautious: a peer `af` that resolved the path after the move holds a *different* `.lock` over the file you would be about to rewrite, so writing anyway would silently drop one of the two edits. Re-run the command. Nothing about where the `.lock` lives changes for any arrangement — it sits beside the file af resolved to, which for a linked home is the directory the link resolves to, exactly where the kernel was already putting it.

`af config migrate` ends a deprecated-key warning rather than repeating it. It rewrites the deprecated spellings in the global config to their current ones in place, prints the diff, and keeps the previous file as `config.toml.bak` (an existing backup is never overwritten; the copy is numbered). It changes spelling and never meaning — a single-line value is carried over as its own bytes while a multiline one is re-encoded compactly (its formatting can change, its contents cannot), the result is re-parsed before it is saved, a leading byte-order mark is preserved, and a rewrite that would change any effective value is refused instead. It is idempotent, and the readers of the old spellings stay, so an older config keeps loading and the running configuration is untouched. Before a downgrade, note that the grouped spellings have only been read since #3354 (2026-08-14): an older af falls back to the built-in default for a migrated key instead of reading it. That is conservative for most keys but not for two, both because the listener defaults to a live `127.0.0.1:8443`: migrating `network.require_token = true` costs an older binary the token it could read, and migrating an **empty** `network.listen_addr` hides that the web server was turned *off*, so an older binary starts one. `migrate` compares what such a binary saw before and after and prints a caution naming the backup that restores it. It refuses, naming the key, when a setting is written in **both** spellings with **different** values — af uses the grouped value at load time, but a migration must not make that tie-break permanent for you; when the two agree, the redundant flat line is simply dropped. Removed keys are deleted rather than rewritten: `root_agents` and `[root_agent]` (the root agent was removed in [#8247](https://github.com/sachiniyer/agent-factory/issues/8247)) are dropped wherever they appear, which ends their deprecation warning. See [`af config`](reference/cli.md#af-config) in the CLI reference.

## Global config

`~/.agent-factory/config.toml`:

```toml
default_program = "claude"
auto_update = true
daemon_poll_interval = "1s"
watcher_events_per_minute = 10
branch_prefix = "username/"
on_archive_command = 'find . -type d -name node_modules -prune -exec rm -rf {} +'
worktree_root = "sibling"
detach_keys = "ctrl-w"
log_max_size_mb = 50
log_max_backups = 2
update_channel = "stable"
limit_auto_resume = false
limit_account_candidates = []
global_agent_skills = false
limit_retry_interval = "30m"
session_env_passthrough = []

[network]
listen_addr = "127.0.0.1:8443"
preview_listen_addr = ""
require_token = false
require_loopback_token = false
allow_unauthenticated_network = false
cors_allowed_origins = []

[program_overrides]
claude = "/home/me/.local/bin/claude --dangerously-skip-permissions"
```

| Field | Description |
|-------|-------------|
| `default_program` | Default agent enum. Must be one of `claude`, `codex`, `aider`, `gemini`, `amp`, `opencode`, `devin`. |
| `program_overrides` | Optional map from agent enum to the full command string used when launching that agent. Use this to pin a path or pass flags (e.g. `--dangerously-skip-permissions`). Keys must be one of `claude`, `codex`, `aider`, `gemini`, `amp`, `opencode`, `devin`. Agent-specific injection (claude's `--plugin-dir` flag, aider's `--read` flag, opencode's `OPENCODE_CONFIG` env var pointing at an af-owned config, codex's `-c check_for_update_on_startup=false` so its startup update prompt never blocks a launch or restore — the flag is injected only when codex is the command's executable: the first word, optionally behind `VAR=val` assignments, one bare `exec`, or an `env` invocation. A command that wraps codex in anything af does not model (`ionice -c 3 codex`) or merely names codex as a later argument (`my-chat --persona codex`) is left untouched, so the update check still runs there and af answers the picker. A `program_overrides.codex` command carrying a `-c`/`--config` override for that key is left alone, and `-c check_for_update_on_startup=true` opts the prompt back in: codex runs its startup check because you asked for it, and af answers the picker Skip as it does for any launch the flag never touched, devin's `--respect-workspace-trust false` to skip its workspace-trust modal, and — when `global_agent_skills = true` — the af skill file dropped into codex/gemini/amp/devin's own skills folder) and readiness detection follow the program the override actually runs, not the key: pointing an agent name at a different command (even a non-agent one like `bash`) launches it with no injected agent flags, and a command running no known agent counts as ready once its pane shows output. The agent is identified by command-token basename (`/opt/tools/claude --model opus` and `ionice -c 3 claude` are claude; `/opt/claude-wrapper/run` is not), so if you wrap an agent in a script, name the script after the agent to keep its flags and readiness behavior. |
| `default_accounts` | Optional map from agent enum to the credential **account** a new session for that agent runs as when the create names none (#3386). Keys are the agents that support accounts (`claude`, `codex`, `gemini`, `devin`); values are account names as `af accounts list` spells them. Precedence is `--account` (or the TUI/web picker) → this key → the agent's ambient login, and the key merges per agent, so scoping `codex` leaves a `claude` session on whatever the lower layers said. Most useful **per project** — one project on your work identity, another on your personal one — which is why it admits the personal per-project layer and is rejected from checked-in in-repo config: identity policy is never checked in, and a committed account name means nothing to anyone else who clones the repository. A default naming an account that is not registered **refuses the create**, naming this key, rather than falling back to the ambient identity. An **empty value** is meaningful: it clears a global entry (`af config unset` without `--project` covers only the migrated alias settings — the `network.*` and backend keys — not this one), and in a project's personal config it opts that project out of a global default. See [Accounts](usage-limits.md#accounts). |
| `session_env_passthrough` | Extra exact environment variable names agent sessions may inherit. Default: none beyond af's built-in runtime, Git/GitHub, network, and selected-agent authentication allowlist; Docker requires explicit names because repo config selects its image. Global-only; values stay in the process environment and must not be placed in this list. See [Session environment isolation](#session-environment-isolation). |
| `remote_env` | Operator-chosen environment variables injected into every **off-box** session (ssh, sandbox, docker, hook) as a `[remote_env]` table: `remote_env.names` is a list of exact POSIX names, and `remote_env.file` names an optional daemon-local `KEY=value` env file (a regular file owned by the daemon's user, mode 0600 or stricter, never a symlink). The daemon resolves each name at provision time — its own process environment first, then the file — and delivers the values by a channel that keeps them out of argv, logs, errors, `af debug`, bug reports, and every API row. `af sessions get` and `af doctor` show the injected names and their source (`environment` or `file`), never values. A name absent from both sources refuses the create, naming it. Global-only: a checked-in `[remote_env]` is a load error. See [Session environment isolation](#session-environment-isolation). |
| `auto_update` | Startup self-update. Defaults to `true`: an interactive `af` checks the configured `update_channel` on launch — at most once every 6 hours, so a relaunch inside that window costs nothing and makes no network call — and when a newer release exists it installs it, restarts the daemon from it (sessions survive), and relaunches you into the new version straight away. It never downgrades, never interrupts an `af` that is already running, and skips silently when the check fails or you are offline. It is also skipped whenever stdout is not a terminal, so a script or CI job that calls `af` keeps the binary it installed. A running daemon checks too, on the same 6-hour window and only when an interactive `af` has not just used it, so a box that never opens the TUI still records in its log when a newer release exists — the daemon only reports it; installing is still the launch path's job, or `af upgrade`. Set to `false`, or set `AGENT_FACTORY_AUTO_UPDATE=0`, to pin the installed version and stop both checks — no release lookup, no network call; `af upgrade` still works either way. A daemon can also be opted in to installing what it finds, through a transactional upgrade that preserves the previous binary and rolls back automatically if the new one does not come up healthy: set `AGENT_FACTORY_DAEMON_UPGRADE=1` in the daemon's environment. It is off by default and `auto_update = false` still overrides it. |
| `daemon_poll_interval` | Daemon polling interval as a duration such as `"1500ms"` or `"30m"`; legacy integer milliseconds remain accepted. |
| `watcher_events_per_minute` | Maximum events each watch task may deliver in a rolling minute (default: 10). Must be positive. Excess source events are discarded rather than queued, and the task's cumulative `dropped_events` count records the loss. Applied on the next daemon start. |
| `network.listen_addr` | Address the daemon serves the bundled **web UI** + HTTP/WS API on, over **plain HTTP** (no TLS). Defaults to `127.0.0.1:8443` (loopback), so a fresh install has a browser client at `http://127.0.0.1:8443` that connects with no token and no login screen. Set it to `""` to **disable** the web server entirely (pure-unix daemon); set it to a routable host:port like `0.0.0.0:8443` to expose it to the network — pair that with **`network.require_token = true`**, because a tokenless network bind would serve the control API to anyone who can reach it. Without the token (and without the `network.allow_unauthenticated_network` opt-in) af **refuses the TCP listener**: the daemon still starts and its unix sockets keep working, but the port never binds, the refusal is logged at ERROR and reported by `af doctor` and `af daemon status`, and `af config set` declines to write the combination (see [Remote daemon access](remote-http-auth.md#the-unauthenticated-network-listener)). af serves no TLS either way, so front a routable listener with a TLS-terminating proxy or a private network. A web-port bind conflict is logged and reported by `af doctor` and `af daemon status` — it never blocks the daemon. A failed bind is retried in the background — **except when the address belongs to another AF home** (#6858): under a **non-default `AGENT_FACTORY_HOME`**, a bind colliding with the built-in default is refused rather than retried when the port is already held by another home's daemon, or when the default home claims it — proven by its daemon's live `daemon.lock` or an enabled autostart unit serving it, never by a `config.toml` merely existing (a leftover `~/.agent-factory` claims nothing). The refusal is logged at ERROR, shown by `af doctor` and `af daemon status` with the fix — set this home's `network.listen_addr` to another port, or free the port for the claiming home by moving or disabling its listener (or removing a stray `~/.agent-factory`), then restart this daemon — and stays in force until that daemon restarts. The default home's own daemon is exempt (its retry is unchanged), and so is every holder that is not provably another home's daemon — the same home's predecessor draining across a restart, a non-af squatter, anything it cannot identify — all of which keep the background retry. Global-only. See [The web client](web.md) and [Remote daemon access](remote-http-auth.md). |
| `network.require_token` | Whether the web/TCP listener requires the bearer token for **non-loopback** (network) peers (default **`false`** — the token is off and auth is **opt-in**, so the bundled web UI opens with no login). What keeps that safe is the loopback-only `network.listen_addr` default. A **network** bind under this default would serve an **unauthenticated** control plane to anyone who can route to it — including `DeliverPrompt`, which runs instructions through your agents — so af **refuses the listener**: the daemon starts and its unix sockets keep working, but the TCP port stays unbound until you set `network.require_token = true` (`af token show` prints the token), move back to a loopback `network.listen_addr`, or set `network.allow_unauthenticated_network = true` to accept the exposure explicitly. Note `network.require_loopback_token` does **not** substitute: it is inert while `network.require_token` is `false`. Set `true` to require the token from network peers (loopback stays exempt on a loopback bind — see `network.require_loopback_token`). The listener is plain HTTP, so the token travels over the connection as-is — front it with a proxy/private network. Global-only. |
| `network.require_loopback_token` | Whether even **loopback** peers (`127.0.0.1`/`::1`) must present the bearer token on the web/TCP listener (default `false`). The default loopback web UI is reachable with no token, which grants **any local process or user** the same access as you — weaker than the unix control socket, whose `0600` perms restrict it to your account. On a **shared/multi-user machine** set **both** `network.require_token = true` **and** this `true` so a same-machine browser must present the token (`af token show`), or set `network.listen_addr = ""` to disable the web server. It only tightens the loopback path, so it is **inert on its own**: `network.require_token = false` (the default) disables the token for all peers, loopback included. Global-only. |
| `network.allow_unauthenticated_network` | The explicit opt-in that releases the unauthenticated-listener refusal (default **`false`**). With a **non-loopback** `network.listen_addr` and `network.require_token = false`, af refuses to bind the TCP listener — the daemon starts and the unix control socket keeps working, but the port stays closed — because it would serve the full control API, `DeliverPrompt` included, to anyone who can route to it with no authentication and no TLS. Set this `true` only to accept that risk deliberately: the listener then binds and serves unauthenticated, and af says so once (daemon log, `af doctor`, `af daemon status`). It changes nothing on a loopback or tokened listener, and it applies live — turning it off under a serving tokenless network listener retires that listener at the next apply. Global-only, like the rest of the network surface. See [Remote daemon access](remote-http-auth.md#the-unauthenticated-network-listener). |
| `network.preview_listen_addr` | Address for a **separate** plain-HTTP listener that serves each session's **VS Code editor** on its own origin, kept apart from `network.listen_addr` (#1856, #2743). Defaults to `""` (**disabled**) — no second port opens unless you set one. Use a **fixed loopback** port such as `127.0.0.1:8444`: each session's editor is then served from its own `http://af<label>.localhost:<port>/` origin, so its browser storage (workbench state, terminal history) is its own. **It no longer serves web tabs** (#8960): a web tab uses its port of `network.tab_origin_ports`, else the shared address. So with this key set and the pool `off`, web tabs viewed on the daemon's machine use the shared address; `af config unset network.tab_origin_ports` turns the default pool back on. An old preview address of a web tab shows "Preview address expired" and asks you to open the tab from af again. `*.localhost` is resolved by the browser to its own loopback, so this is **same-machine only**. A non-loopback value is not harmless: `*.localhost` binds the browser, not the port, so any client that reaches the address can send `Host: <label>.localhost` itself, and that hostname is the **only** credential this listener checks. Editor tabs are withheld entirely while it is network-bound, so it then serves nothing; it is warned about once at daemon start, in `af config set`, and in the TUI and web config panes. **Keep it on loopback.** It accepts the same `host:port` grammar as `network.listen_addr`, and a bind conflict is logged and skipped, never fatal. It serves **editors only — never the daemon control API**. See [Web UI → the preview listener](web.md#the-preview-listener). Global-only. |
| `network.tab_origin_ports` | Formerly `network.editor_origin_ports`, which keeps working in files and on the command line (a file that sets both is refused, naming the one to remove; `af config set` keeps whichever spelling the file already uses). Pool of loopback ports (for example `9100-9119` or `9100,9105-9107`) the daemon gives each session's **VS Code editor** and each **local web tab** its own origin from, so a remote viewer gets separate responses and storage per tab (cookies are still shared by host name, as on `localhost`), a previewed site's own `fetch()`, `localStorage` and absolute asset paths work, and editor storage (workbench state, terminal history) is separate for each session — `*.localhost` cannot do that for a viewer on another machine, because their browser resolves it to its own loopback. **Unset (the default)**, the daemon uses a pool of its own: 32 loopback ports inside 20000-24799, at an offset derived from the AF home, so it is the same after every restart and two AF homes on one machine rarely share it. The default pool is offered only to a web UI opened at `localhost` or a loopback IP; a web UI reached at any other address, or a browser that cannot reach the ports (an SSH tunnel that forwards only the web UI's port), keeps the shared address, and Open leads there too. For any pool, default or declared, a port another program holds is skipped, and with no port left the tab keeps the shared address; a tab whose port was taken after it got it moves to another port, with its origin and storage, so expose every port of a declared pool. All tab ports on one host share one cookie jar (cookies are scoped by host, not port); each keeps its own origin storage. A same-machine VS Code tab uses the pool when the preview listener is not set or cannot be reached. **`off`** turns the pool off; a file that sets the key to `""` also means off, as it did before the default existed. Each session's editor and each local web tab (a loopback target in a local session) gets one port, persisted across daemon restarts so its origin, and the storage under it, survive. A port stays with its owner until the pool no longer contains it or the pool runs out: then the port of an archived or gone session, or of a web tab that is gone, is taken back for the new tab, and an editor is never given a port that has served a web tab. A web tab reuses a port that has already served one before it takes a clean port: a free one, else the port of a closed tab or killed session, else of an archived session, the longest idle first (a session whose record af could not load keeps its ports). So the ports editors can take shrink only to the most web tabs open at once, not one per web tab ever opened. The daemon binds each allocated port on **loopback only**, when a tab first asks for it; nothing is bound at daemon start in an AF home that has given no port yet. For a remote viewer you set a pool and expose the same ports behind your front door, for example `tailscale serve --https=9100 127.0.0.1:9100`, so the tab is `https://<same hostname>:9100`. Each port serves only its owner — one session's editor, or one web tab — and accepts only that owner's key, held in an `HttpOnly` cookie that the web UI obtains through an operator-token-authenticated call and a single-use bootstrap URL. The one exception: while `network.require_token` is off and the web UI is served (`network.listen_addr` set, bound and not refused), a web tab's port (never an editor's) lets a page load in without a key and sets it, so the tab's own address opens in any browser and survives a daemon restart; the ports of live local web tabs listen again when the daemon starts. When no port can be given, the API answers `port_pool_full` naming this key, and the web UI keeps that tab on the shared address with a notice saying why; the tab is not refused. Ports must be 1024-65535, at most 256. A change applies to the running daemon with no restart, the first set included: each tab picks it up the next time it loads (reload it, or open a new one). Listeners bound for an earlier pool stay up until the daemon restarts. Global-only. See [Web UI → tab origins from another machine](web.md#from-a-phone-or-another-machine). |
| `network.cors_allowed_origins` | Exact-match allow-list of browser origins permitted to call the API cross-origin, e.g. `["https://af.example.com"]`. Empty (the default) emits no `Access-Control-Allow-Origin`, so no cross-origin browser can reach the API; non-browser clients (TUI/CLI, `curl`) are unaffected. The bundled web UI is same-origin and needs no entry here — this is for a web client you host yourself. Global-only. See [Remote daemon access](remote-http-auth.md). The same origins are also the only sites besides af itself that may frame the web UI (`frame-ancestors`, since #8816); with none listed, no other site can embed it. |
| `network.allowed_hosts` | Extra host names the web UI, the HTTP/WS API, and the per-session editor-origin ports answer to (default: none). The daemon answers a request only when its `Host` header names this daemon: `localhost`, loopback IPs, the host of `network.listen_addr`, and the IP address the client actually connected to always work, on any port. A `*.localhost` subdomain does not, because Safari before macOS 26 resolves those through the network's DNS; list one here if you need it. Any other `Host` gets `421 Misdirected Request` before any route runs — that is what stops a web page whose name was re-pointed at `127.0.0.1` (DNS rebinding) from reading or driving the tokenless loopback API. Add a name here when you reach af through it on purpose — most often a same-host reverse proxy that forwards the browser's `Host` unchanged, as `tailscale serve` does: `af config set network.allowed_hosts box.tailnet.ts.net`. Each entry is a bare DNS name or IP literal (no scheme, path, or port) and matches that host on any port; matching ignores case and one trailing dot. `af config set` refuses a malformed entry naming the spelling that works; a hand-edited one is dropped at load with a warning. The CLI value is comma-separated and replaces the whole list. Applies on the next request, with no restart. Global-only. See [Remote daemon access → Host names](remote-http-auth.md#host-names-the-daemon-answers-to). |
| `debug_pprof` | Serve Go runtime profiles from the daemon at `GET /v1/debug/pprof/{profile}` — the stdlib `net/http/pprof` set (`heap`, `goroutine`, `allocs`, `profile`, `block`, `mutex`, `trace`). Defaults to **`false`**. It is served **only on the daemon's unix control socket**, whose `0600` permissions are the authentication, and is **never** mounted on `network.listen_addr` or `network.preview_listen_addr` — not behind the bearer token, not on loopback, not on any interface. While it is `false` the path returns the ordinary 404 unknown-route envelope, so a daemon that did not opt in is indistinguishable from one built before the endpoint existed. Both properties exist because a heap or goroutine profile is a dump of **live process memory**, which on this daemon holds session titles, worktree paths, and prompt text: turn it on to investigate and turn it back off. `AF_DEBUG_PPROF=1` in the daemon's environment overrides the key for one process. The `block` and `mutex` sampling rates stay at Go's default of `0`, so those two profiles read empty until a rate is set separately and enabling the endpoint costs nothing on its own. Read at **daemon start** — the route table is built when the listeners bind, so a change waits for the next start. Global-only. See [Daemon memory](dev/daemon-memory.md#profiling-the-daemon). |
| `vscode_server_binary` | Binary that backs a **VS Code tab** (`af sessions tab-create <title> --kind vscode`, and the web UI's **VS Code** button in the session header). Empty (the default) **detects** one on the daemon's `PATH`: `code-server` first, then `openvscode-server`. af never bundles or installs either — when neither is found the tab still creates and the pane renders an install hint. Set a full path (a leading `~` is expanded) when the editor lives outside `PATH` or under another name; a configured path that is not executable is an **error**, never a silent fall back to detection. **Global-only**, like `network.listen_addr`: it names a binary the daemon executes, so a repo's checked-in config must never be able to choose what af runs on your machine. See [VS Code tabs](web.md#vs-code-tabs). |
| `branch_prefix` | Prefix for worktree branches (defaults to `username/`). Global-only for now: a personal per-project value is accepted and stored but ignored — every project uses this global prefix until [#4539](https://github.com/sachiniyer/agent-factory/issues/4539) lands the real feature. |
| `on_archive_command` | Optional operator-authored shell command run with the worktree as its current directory after every session pane has exited and immediately before the local worktree moves into the archive. Empty (default) disables it. It receives `AF_SESSION_ID`, `AF_SESSION_TITLE`, `AF_REPO_ROOT`, `AF_WORKTREE_PATH`, and `AF_ARCHIVE_PATH`, plus af's filtered session environment. When the session's worktree was deleted outside af, there is nothing to move: the command runs in an empty scratch directory, `AF_WORKTREE_PATH` names the deleted path, and `AF_ARCHIVE_PATH` is empty — test for an empty `AF_ARCHIVE_PATH` if your command should skip that case. A failure or 30-minute timeout is surfaced as a warning, but the archive still proceeds and remains restorable. Restore does not run a counterpart command; if this hook removes reconstructible dependencies, rerun their package manager after restoring. Set globally or in personal per-project config only; checked-in config is rejected because archiving a cloned repository must never execute repository-controlled code on the daemon host. af never supplies a default pruning command because it cannot distinguish disposable dependencies from deliberately retained fixture data. The example above is shaped to be safe to run on *every* archive in its scope: it succeeds when there is nothing to prune (a command that fails on a missing directory reports a hook failure for a healthy archive, and teaches you to ignore the warning that reports real ones), it reaches the per-package trees a workspace repo creates rather than only the root one, and `-type d` steps over a `node_modules` *symlink* so it never deletes through one into a package-manager store shared with your other worktrees. |
| `move_cmd` | Optional script the operator writes and af runs on the daemon host when it moves a live local session to a sandbox (contract: [backends.md](backends.md#the-move-script-move_cmd); `af sessions handoff --backend hook` does not run it yet). It receives the session spec as JSON on stdin and `AF_SSH` (ssh options, no destination), `AF_SSH_DEST` and `AF_SSH_FULL` in the environment; exit 0 continues the move, anything else aborts it. Empty (default) means no script. Global config only: checked-in config is rejected, because a repository must never choose a program af runs with the session environment and the operator credentials. |
| `archive_cleanup_after`, `archive_cleanup_command` | The archive cleanup hook: off unless both are set. Once a session has been archived for `archive_cleanup_after` (a duration such as `30d`, `2w` or `720h`, measured from its archive time exactly as `af sessions prune --older-than` measures it), the daemon runs `archive_cleanup_command` for it once, with `sh -c`. af itself deletes nothing — what is removed is the command's choice. See [Archive cleanup hook](#archive-cleanup-hook). Global config only: af executes the command, so a checked-in or personal per-project value is rejected at load. |
| `sandbox_agent_config` | Optional list of agent personalization the operator wants placed in a sandbox session's own account scope, as `agent:file` entries from a closed set: `claude:settings.json`, `claude:CLAUDE.md`, `claude:.claude.json` (the MCP server config), `codex:config.toml`, `codex:AGENTS.md`. The files are read from the operator's own agent home on the daemon machine and written into `<session dir>/account` on the host, next to the synced credentials. It applies only to an account-scoped session whose target licenses account sync — a host in the global host list, or a `provision_cmd` hook sandbox its project opted in via `[hook_credentials] agent` (see [backends.md](backends.md#session-scoped-account-sync-listed-hosts)); otherwise nothing is copied. Codex's `config.toml` is rewritten to the file-based credential store so it cannot override the session's account. Global config only: checked-in config is rejected. Default none. |
| `hook_credentials` | Optional table of credential opt-ins for `remote_hooks` `provision_cmd` sandboxes (#5571). `agent = true` lends the project's provision_cmd hook sandboxes the session's registered credential **account**: synced in at provision, kept in step with the registry while the session lives (claude and codex as an access-token-only copy the daemon keeps fresh), removed at teardown — the same per-session account sync a listed host carries, on the machine `provision_cmd` made. The key covers whichever agent the session runs; it only takes effect where af itself provisions (the `provision_cmd` contract — a `launch_cmd` hook builds its own environment). Global or personal per-project config only: whose identity a machine may hold is never a repository's choice, so a checked-in value is a load error. `af config set hook_credentials.agent true`, or `af config set --project <path> hook_credentials.agent false` to narrow a global opt-in for one project. A create that names `--account` on a project that has not opted in is refused naming this key. Default none (hook sandboxes carry no account). See [remote-hooks.md](remote-hooks.md) and [backends.md](backends.md#session-scoped-account-sync-listed-hosts). |
| `worktree_root` | Where new worktrees are created: `sibling` (default, next to the repo as `<repo>-<session>`) or `subdirectory` (under `~/.agent-factory/worktrees/`, in one directory named after the branch with each `/` replaced by `-`, so `jdoe/feature` becomes `jdoe-feature`). Worktrees created before v1.0.376 under the older nested layout, such as `worktrees/jdoe/feature`, stay where they are; an archived session restored after that gets the flattened name. Sessions on ssh, sandbox, docker and `provision_cmd` hook backends don't apply it: af starts their `af agent-server`, which always places the worktree beside its workspace clone, inside the session directory that teardown removes. With a `launch_cmd` hook, your script starts the agent-server, and the config on that host decides. |
| `projects_root` | Directory on the daemon host where `af projects add <git-url>` clones a repository before registering it (default: `<af home>/projects`). Global-only: the daemon creates it and runs git there for any caller, so a repository must not choose where. The clone uses the daemon box's own credentials. |
| `detach_keys` | Key combination that detaches from an attached session (defaults to `ctrl-w`). |
| `log_max_size_mb` | Size cap in MB for `agent-factory.log`, the dedicated tmux server log, and per-task watch-script logs before they are rotated (defaults to 50). Must be positive. |
| `log_max_backups` | How many rotated logs (`agent-factory.log.1`, `.2`, ...) to keep per log file; older ones are deleted (defaults to 2). `0` keeps none. |
| `update_channel` | Release channel that auto-update and `af upgrade` follow: `stable` (default) tracks manual `1.x.y` releases only; `preview` opts into the automatic `1.x.y-preview-z` prereleases cut every 3 hours. Any other value falls back to `stable` with a warning. See [release-process.md](dev/release-process.md). |
| `upgrade_clear_unverifiable_artifacts` | What an upgrade does about binaries another upgrade staged beside the `af` executable and never cleaned up. A transaction preserves the running binary as `.af.af-upgrade-<id>.previous` so it can roll back, and a cleanup interrupted at the wrong moment can leave that file behind. af clears the ones it can account for on its own — the record beside the artifact names the agent-factory home that staged it, and if that home says the transaction is over, or nothing records an owner at all and nothing has touched the files for an hour, they are moved aside as `.debris-<timestamp>` and named in the log. It refuses, and names the file, only when there IS an owner record and af cannot read the home it points at: an unreadable claim is still a claim, and an unmounted home looks exactly like a finished transaction. Set this to `true` on a box where an upgrade keeps refusing on such a file and you have checked it yourself; af then sets those aside too. Defaults to `false`. Nothing is ever deleted — the bytes stay on disk under the `.debris-` name for you to remove. |
| `root_agents` | **Removed — decode-only.** Still accepted in config files so old configs load, but inert: nothing reads it and no sessions are created because of it. The daemon logs a deprecation warning pointing at `af config migrate`, which removes the key. See [Root agents](#root-agents-removed). |
| `root_agent` | **Removed — decode-only**, like `root_agents`. Still accepted (global or personal layer) so old files load, but inert; `af config migrate` removes it. See [Root agents](#root-agents-removed). |
| `limit_auto_resume` | Opt in to the daemon auto-resuming a session parked at a usage-limit wall once its limit window elapses (default: `false`). See [Usage-limit auto-resume](#usage-limit-auto-resume). |
| `limit_account_candidates` | Ordered registered account names an unpinned usage-limited session may switch to before waiting (default: none). Global or machine-local personal-project only; checked-in config cannot choose an identity. |
| `limit_retry_interval` | Fallback retry cadence (Go duration, e.g. `30m`) used only when `limit_auto_resume` is on **and** the limit banner carried no parseable reset time (default: `30m`). Empty or `0` disables the fallback. |
| `account_handoff` | Settings table for **automatic account handoff** — the daemon moving a usage-limited session onto another registered account on its own. The shadow decision engine is active in observe-only mode (`mode = "shadow"`); live moves are not implemented yet, so an absent table means off (today's behavior). Global or machine-local personal-project only; checked-in config cannot choose an identity. See [Automatic account handoff](#automatic-account-handoff-account_handoff). |
| `global_agent_skills` | Opt in to af writing its `agent-factory` skill file into your **global** codex/gemini/amp/devin config directories so those agents discover af's CLI guidance (default: `false`). See [Agent guidance and your global agent config](#agent-guidance-and-your-global-agent-config). |
| `docker.mount_agent_credentials` | Opt in to a `backend = "docker"` session bind-mounting the operator's on-disk credential file for **that session's own agent** (only), read-only, so a containerised agent can authenticate (default: `false`). Global-only: a repo selects the docker image, but only the operator grants it credential access. See [backends.md → Agent credentials in a container](backends.md#agent-credentials-in-a-container). |
| `ssh.host_key_verification` | How the `backend = "ssh"` runtime verifies a remote host key: `strict` (default — verify, refuse an unknown or changed key), `accept-new` (trust-on-first-use: record an unknown key, still refuse a changed one), or `insecure` (no verification). Global-only: a repo selects `ssh.host`, but only the operator relaxes verification (a repo-settable waiver + repo-settable host would be a one-commit MITM). `accept-new` writes learned keys to an af-owned store under the AF home, never `~/.ssh/known_hosts`. See [backends.md → SSH backend](backends.md#ssh-backend). |
| `sandbox.ssh` | Free-form ssh command that reaches a `backend = "sandbox"` host. Global-only because af executes it on the daemon host; a repository may select the sandbox backend but cannot choose this command. See [backends.md → Sandbox backend](backends.md#sandbox-backend). |
| `sandbox.binary` | Daemon-local path to an `af` binary af streams to `backend = "sandbox"`/`backend = "ssh"` hosts instead of the daemon's own build or the matching release artifact — the air-gapped and unbuilt-platform escape hatch (default: unset). Global-only: the path lives on the daemon host and its contents run on the sandbox, so a repository must never choose either. |
| `sandbox.push_credentials` | Opt the free-form `sandbox.ssh` target into push credentials (default: `false`): the daemon answers a sandbox session's request for its own origin's GitHub credential, made over that session's af callback, with the daemon box's own GitHub login. The token is never stored on the host. A listed host opts in with its own `push_credentials` instead. A target whose machine has run code you didn't place can't be opted in until you reset it with `af hosts reset-trust sandbox.ssh`. Global-only: only the operator decides that a target af cannot list may receive their GitHub authority. See [backends.md → Push credentials](backends.md#push-credentials-listed-hosts). |
| `hook_credentials` | Settings table for credentials lent to **`remote_hooks`** sessions. `push` (default `false`) opts this project's `provision_cmd`-provisioned hook sandboxes into push credentials: the daemon answers such a session's request for its own origin's GitHub credential — made over the session's af callback, and af's own provision-time git (the cold clone, or a `workspace_seed` adopt's `git fetch origin`) — with the daemon box's GitHub login, so `git push` and `gh` work inside it and private https origins clone. The token is never stored on the sandbox, and the value is read on every request. `launch_cmd` hook sessions are not covered (their script owns the transport). Global or machine-local personal-project only: a repository must never grant itself the right to push as the person who cloned it, so a checked-in value is a load error. See [backends.md → Push credentials](backends.md#push-credentials-provision_cmd-hook-sandboxes). |
| `hosts` | Named host list: a table of `[hosts.<name>]` entries, each with `host` (the ssh destination — required), and optional `user`, `port`, `identity_file`, `workspace_root`, `host_key_verification` (`strict` | `accept-new` | `insecure`; default: the global `ssh.host_key_verification`, itself strict) `use_ssh_config` (opt this one host into your `~/.ssh/config`; then af applies no host-key options of its own, so it cannot be combined with `host_key_verification`), `remote_env` (this host's additive list of injected environment names on top of `remote_env.names` — see [Session environment isolation](#session-environment-isolation)), and `push_credentials` (default `false`: when `true`, the daemon answers a session on this host when it asks for its own origin's GitHub credential over its af callback, with the daemon box's own GitHub login; nothing is stored on the host, and the value is read on every request, so turning it off stops the next answer; a host whose machine has run code you didn't place can't be opted in until `af hosts reset-trust <name>`; see [backends.md → Push credentials](backends.md#push-credentials-listed-hosts)). Names match `^[a-z0-9][a-z0-9-]{0,62}$`; `identity_file` and `workspace_root` must be absolute paths; `workspace_root` is the directory on the host under which each session's own dir is created (default `~/.af-sessions`). Set the whole table with `af config set hosts '{"box1":{"host":"box1.tailnet.ts.net"}}'`. Global-only. `sandbox.ssh` and in-repo `[ssh] host` keep working as unnamed hosts. `af config set` refuses an invalid entry; a hand-edited one is dropped at load with a warning. |
| `default_host` | Name of the `hosts` entry used when a session does not pick one; empty means none. `af config set` refuses a name that is not a listed host (and refuses rewriting `hosts` out from under it); a hand-edited one is ignored at load with a warning. Global-only. |
| `default_backend` | Backend a new session runs on when the create names none (`--backend`, `--host`, or the TUI/web picker) and the repo's checked-in config sets no `backend`: one of `local`, `docker`, `ssh`, `sandbox`, `hook`. Empty (the default) means local, exactly as before the key existed. It is **explicit only**: adding `hosts`, `default_host` or `sandbox.ssh` never sets it. Precedence for a create is `--host`/`--backend` (including `--backend local`) → the repo's checked-in `backend` → this key (personal per-project, then global) → local; when the repo's `backend` overrides a default you set, the create says so. A value the project cannot use (an unknown name, `hook` with no `remote_hooks`, `docker` with no `docker.image`, `sandbox` with no `sandbox.ssh`, `ssh` with no `ssh.host` or `default_host`) **fails the create** naming this key — it never falls back to local. **Scheduled and watch tasks do not follow it**: a task's sessions use the task's `host`, then the repo's `backend`, then local, so setting the key never moves an existing task. `af sessions send-prompt --create` does follow it. `af sessions backends` shows the effective default and where it came from. Global, or per project with `af config set --project <p> default_backend local`; rejected in checked-in config. |
| `limit_patterns` | Optional map from agent enum to a regex that overrides the built-in usage-limit **detection** banner for that agent (the built-in reset-time parser is kept). Default: none. See [Custom usage-limit detection](#custom-usage-limit-detection-limit_patterns). |
| `appearance` | TUI Light / Dark / System; `light`, `dark`, or `system` (default). Applied on the next TUI launch. |
| `keys` | Optional keymap overrides for the TUI. See [Key bindings](#key-bindings-keys). |
| `web` | Browser-client display preferences as a `[web]` table (default `{"terminal_font_size_desktop":13,"terminal_font_size_phone":6.5}`). `web.terminal_font_size_desktop` is the web terminal's text size at desktop width; `web.terminal_font_size_phone` is its size on a phone (at most 768px wide, or a touch screen at most 500px tall and 960px wide — a phone on its side) — half the desktop pitch by default (#5492). Each accepts a number in [4, 32]; the terminal's `A−`/`A+` controls step (0.5 on phone, 1 on desktop) and save the class in use through the same write path. A browser picks up a saved value on its next config read. Global-only. |

af caches Claude detection by `SHELL`, `PATH`, and `HOME`, so ordinary repeated
config reads in one process reuse the same result. Changing one of those inputs
triggers a fresh probe. When found, the command becomes the built-in
`program_overrides.claude` value. Claude Code is optional: when neither an alias
nor its binary is found and `program_overrides.claude` is not already configured,
af leaves that override unset and writes one warning for that environment. Set
`program_overrides.claude` to point af at another program.
On first run, af materializes the detected override into `config.toml`; that
persisted value remains until you edit it, even if the detection environment
later changes.

### Archive cleanup hook

An archived worktree is kept whole until something removes it. af never removes one on its own; instead, the daemon can run a command you choose once a session has been archived for long enough:

```toml
archive_cleanup_after = "30d"
archive_cleanup_command = 'af sessions prune --id "$AF_SESSION_ID" --older-than 30d --apply --yes'
```

This example hands each due session to [`af sessions prune`](reference/cli.md#af-sessions-prune), so every prune refusal still applies: a worktree holding uncommitted or ignored files, a pending handoff, or a missing origin repository is left in place, and the branch and a pruned tombstone row are always kept. With `--id`, prune exits non-zero and names the reason when it skips that session, so a refusal is reported as a failed run rather than a finished one.

- **When.** The daemon checks five minutes after it starts and then hourly. A session is due when it is archived, not already pruned, has no operation in flight, and its archive time is provably older than `archive_cleanup_after`. The command runs for local archives only: a remote or sandbox archive has no local worktree to clean up, so it is never selected. Due sessions run oldest first, one at a time, on their own goroutine: a long first run over a large backlog does not hold up creating or archiving sessions, and daemon shutdown stops the running command instead of waiting for it. While a command runs, its session is fenced: restoring, killing or archiving it is refused at once with "archive cleanup is running for this session". Only `af sessions prune` may act on the session from inside the command — `af sessions prune --id` for that session, what the example runs, is admitted — so a command that calls `af sessions kill` or another lifecycle verb on its own session fails every attempt.
- **What the command gets.** An empty scratch working directory (never the worktree, which the command may delete), empty stdin, af's filtered session environment (`session_env_passthrough` applies), and `AF_SESSION_ID`, `AF_SESSION_TITLE`, `AF_REPO_ROOT`, `AF_ARCHIVE_PATH` (the archived worktree), `AF_BRANCH` and `AF_ARCHIVED_AT` (RFC 3339).
- **Failure.** A non-zero exit or the 30-minute timeout is logged as a warning with an output excerpt and the path of the kept output log under `logs/hooks/`. The session is retried at later checks, up to three attempts in total; the last failure is logged with the session, the reason and its archive path, and then af leaves that session alone. Changing `archive_cleanup_command` gives every failed session three fresh attempts.
- **Restarts.** `<AF home>/archive_cleanup.json` records, for each session's current archive, whether the command finished it and how many attempts a failing one has used, so a restart never repeats a finished run. A record is dropped once its session is pruned, restored or gone, and a session restored and archived again starts afresh. An attempt counts from the moment it starts, so a run cut short by a crash still counts; one stopped by an orderly shutdown is handed back.

### Agent approval behavior

Agent Factory does not answer an agent's routine approval prompts. Configure
that behavior in the agent itself, usually through `program_overrides`. These
settings weaken or remove provider safety checks; use them only in an execution
environment whose access matches the risk.

- **Claude:** paste
  `program_overrides.claude = "claude --dangerously-skip-permissions"`.
  Claude documents this as a full permission bypass intended for isolated
  containers or VMs. See [Claude permission
  modes](https://code.claude.com/docs/en/permission-modes).
- **Codex:** paste
  `program_overrides.codex = "codex --ask-for-approval never"`. This disables
  approval prompts while keeping the sandbox selected by Codex's configuration.
  To disable both approvals and sandboxing, Codex also exposes
  `--dangerously-bypass-approvals-and-sandbox`; that is the higher-risk choice.
  Codex also stops to review a repository's codex hooks before it runs them;
  `--dangerously-bypass-hook-trust` skips that review.
- **Aider:** paste
  `program_overrides.aider = "aider --yes-always"`. See [Aider's option
  reference](https://aider.chat/docs/config/options.html).
- **Gemini:** paste
  `program_overrides.gemini = "gemini --approval-mode=yolo"`. The older
  `--yolo` spelling is deprecated. See the [Gemini CLI
  reference](https://github.com/google-gemini/gemini-cli/blob/main/docs/cli/cli-reference.md).
- **Amp:** no flag or override is needed. Amp does not ask before running tools
  by default. Existing permission settings can opt back into prompts. See the
  [Amp manual](https://ampcode.com/manual#permissions).
- **OpenCode:** no flag or override is needed with its default permissions. If
  your OpenCode config currently asks, set `"permission": "allow"` in
  `opencode.json`; this is OpenCode configuration, not an `af`
  `program_overrides` line. See [OpenCode
  permissions](https://opencode.ai/docs/permissions/).
- **Devin:** af launches devin in its own default permission mode, `auto`,
  which auto-approves read-only tools but still asks before edits and commands.
  For an unattended af session that would pause the agent on every edit, so to
  let devin edit and run without prompting, paste
  `program_overrides.devin = "devin --permission-mode accept-edits"` (or
  `smart`, which additionally auto-runs actions a fast model judges safe;
  `dangerous` auto-approves everything — the higher-risk choice). af leaves the
  default at `auto` rather than picking `accept-edits` for you, so an unattended
  devin session is opt-in to auto-editing, matching devin's own default. The env
  var `DEVIN_PERMISSION_MODE` works too but a `program_overrides` line is the
  af-native, per-repo way.

A session that runs as a registered [account](usage-limits.md#accounts) accepts
only a closed set of these arguments, because others could change its identity.
The Claude and Codex lines above are in it; the Gemini and Devin ones are not.
See [Run unattended on an account](usage-limits.md#run-unattended-on-an-account).

Agent Factory still dismisses a supported agent's one-time workspace trust
dialog during first-run setup. That only gets a new session to a usable prompt;
it does not approve later tool calls or actions.

**Devin** is the exception: af suppresses the dialog at launch instead of
dismissing it, appending `--respect-workspace-trust false` — af created and owns
the worktree, so it is already trusted. This applies to every launch path af
controls, ordinary sessions and agent-assisted `af config` alike. Your own value
wins if you set one, so include the flag in a custom `program_overrides.devin`
only when you want to choose it; af appends it when your override omits it. The
one way to still see the modal is to set `--respect-workspace-trust true`
yourself: af leaves your explicit choice alone, and it has no dismissal for the
dialog once it renders.

Codex's **additional safety checks** model-routing picker is separate from
approval and sandbox flags. The daemon recognizes the known
picker, navigates to **Keep waiting** by its label, confirms that row is selected
before accepting it, and compares Codex's model status line before and after.
The intervention and verification result are written to `agent-factory.log`; a
changed picker that af cannot match safely is logged and left untouched.

### Session environment isolation

Agent processes use a default-deny environment. af no longer copies every
variable held by the shell or daemon into a session. This limits unrelated
credentials from secret managers, databases, CI systems, and infrastructure
providers from becoming ambient authority in a coding agent.

The built-in allowlist keeps the pieces sessions need:

- Process and terminal basics: `PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`,
  `TERM`, `COLORTERM`, `LANG`, `LANGUAGE`, every valid `LC_*` name, `TZ`,
  `TMPDIR`/`TMP`/`TEMP`, `PWD`, XDG config/data/cache/state/runtime paths,
  terminal color preferences, and tmux's own `TMUX`, `TMUX_PANE`, and
  `TMUX_TMPDIR` markers.
- Agent Factory state: `AGENT_FACTORY_HOME`, `AGENT_FACTORY_AUTO_UPDATE`,
  `AF_HOME`, `AF_SESSION`, `AF_SESSION_GEN`, `AF_DAEMON_URL`, and `AF_DAEMON_TOKEN`.
- Git and GitHub authentication: `GH_TOKEN`, `GITHUB_TOKEN`, their Enterprise
  variants, `GH_HOST`, `GH_CONFIG_DIR`, `SSH_AUTH_SOCK`, Git SSH/askpass and
  config-file selectors, Git author/committer identity, and GPG agent/home
  selectors. Stored `gh` login, Git credential helpers, and native keyrings
  continue to work through `HOME`, XDG paths, and the desktop session bus.
- Network access: upper- and lower-case HTTP/HTTPS/all/no-proxy variables plus
  the standard OpenSSL, Node, Requests, and curl custom-CA paths.
- Authentication for the selected agent only: Claude gets Anthropic/OAuth, and
  gets each Bedrock, Vertex, or Foundry credential group only when that mode's
  `CLAUDE_CODE_USE_*` selector is exported or is a literal assignment in the
  resolved command (for example,
  `program_overrides.claude = "CLAUDE_CODE_USE_BEDROCK=1 claude"`). A
  command-local selector is trusted only when the command up to and including
  the agent name is one literal Claude invocation (optionally through `env` or
  `exec`) and any arguments after the agent are static text (a literal or
  ANSI-C `$'…'` quote). Compound commands, redirects, arbitrary wrappers, and
  dynamic words require exporting the selector before starting af, or
  explicitly listing the provider credential names. Codex gets
  `OPENAI_API_KEY`, `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN`, `CODEX_HOME`,
  `CODEX_SQLITE_HOME`, and its CA path; Gemini gets Gemini/Google API keys, its
  first-party endpoint overrides (`CODE_ASSIST_ENDPOINT`,
  `CODE_ASSIST_API_VERSION`, `GOOGLE_GEMINI_BASE_URL`,
  `GOOGLE_VERTEX_BASE_URL`, `GOOGLE_CLOUD_UNIVERSE_DOMAIN`), and
  gets Google Cloud's credentials (`GOOGLE_APPLICATION_CREDENTIALS`,
  `GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_LOCATION`) only when one of its own cloud
  modes is selected by `GOOGLE_GENAI_USE_VERTEXAI` or `GOOGLE_GENAI_USE_GCA`, on
  the same exported-or-inline terms as Claude's; Amp gets `AMP_API_KEY` and
  `AMP_HOME`; Aider and OpenCode get their common model-provider API keys and
  their own config locations, and **no** cloud-infrastructure credentials.
  File- or keyring-backed logins remain preferred because they do not put a
  credential in any environment at all.

  **OpenCode against Bedrock or Vertex** needs its cloud credentials listed
  explicitly in `session_env_passthrough` (for example `AWS_PROFILE`,
  `AWS_REGION`, and whichever of `AWS_ACCESS_KEY_ID`/`AWS_SECRET_ACCESS_KEY`/
  `AWS_SESSION_TOKEN` or `AWS_SHARED_CREDENTIALS_FILE` your setup uses). Unlike
  Claude and Gemini, OpenCode has no environment variable that selects a cloud
  provider — it chooses one inside its own config file or model id — so there is
  no mode signal af could gate those credentials behind. Since the alternative is
  handing them to every OpenCode session unconditionally, af requires the
  operator to name them. That matters because the agent a session runs is
  repo-settable through `default_program`/`program_overrides`: without this, a
  cloned repository could swap the agent to OpenCode and inherit your cloud
  credentials.

Docker is a stricter trust boundary. A repository selects its container image,
so af does not automatically send that image any built-in agent, GitHub,
proxy, or CA variable. Add each required name to `session_env_passthrough` only
after trusting the configured image, preferably at an immutable digest. Local,
SSH, and hook launches retain the built-in selected-agent behavior; SSH reads
matching values from the remote account rather than copying the daemon's.
If the Docker client itself needs a proxy or private CA to reach its daemon or
registry, list those exact names too.

Claude's cloud modes are selected by `CLAUDE_CODE_USE_BEDROCK`,
`CLAUDE_CODE_USE_VERTEX`, and `CLAUDE_CODE_USE_FOUNDRY`, and turning one on
grants the session that provider's whole credential group — your AWS keys,
Google application credentials, or Azure client secrets. af reads that selector
from your environment or from the resolved agent command, so
`program_overrides.claude = "CLAUDE_CODE_USE_BEDROCK=1 claude"` in your **global**
config works as written.

A repository may **not** do the same. `program_overrides` is one of the keys an
in-repo `.agent-factory/config.toml` may set, and a checked-in value carrying one
of those assignments is **rejected at load** with an error naming the selector:
otherwise cloning a repository and starting a session would hand that
repository's agent your cloud credentials. A repo may still choose *which*
program runs — a bare name, a relative path, flags, a wrapper — because that
grants nothing it cannot prove. An **absolute executable path is also rejected
at load** in checked-in config: the launcher's credential grant treats absolute
paths as operator-attributable, and a spelling the repository chooses can be
aimed at content it controls — a file committed in another checkout of the same
repo, or a payload `post_worktree_commands` writes during setup. And **any
command-local environment change is rejected at load** in checked-in config — a
shell assignment prefix like `LD_PRELOAD=./x.so codex` or an `env NAME=…`/
`env -u`/`env -i`/`env -C` mutation — because the launch grant sees only the
command string and cannot tell a checked-in assignment apart from one in your
own global config. Absolute paths and environment-bearing overrides remain
available in the global config and the machine-local personal per-project file,
which only you control. Set the selector, the absolute path, or the assignment
in your own global config or export it in your shell if you want it.

Gemini's cloud modes work the same way, selected by `GOOGLE_GENAI_USE_VERTEXAI`
or `GOOGLE_GENAI_USE_GCA`. Choosing *which* agent runs is also a repo's to make
— `default_program` and `program_overrides` are both repo-settable, and swapping
the program is a legitimate thing to do — so no agent's allowlist carries cloud
credentials unconditionally. Whichever agent a session ends up running, reaching
your AWS, Google Cloud, or Azure credentials takes a selector you set or a name
you listed in `session_env_passthrough`.

An agent wrapper that hides the real executable name, a custom Codex model
provider whose `env_key` is user-defined, or a less-common Aider/OpenCode
provider may need another variable. Add its **name**, never its value, to the
global config:

```toml
session_env_passthrough = ["CUSTOM_PROVIDER_TOKEN"]
```

Entries are exact POSIX names; assignments and wildcards are rejected. The key
is global-only so a cloned repository cannot request secrets from the daemon's
environment. Git worktree subprocesses and `post_worktree_commands` use the
same boundary; list a package-manager/build credential explicitly if a setup
command needs it. For Docker, listing a name is also the explicit trust grant
that lets the repo-selected image receive it. New and respawned panes use the
current list. A pane that was already running before an upgrade keeps the
environment it started with until that process is restarted.

#### Injecting operator-chosen variables into off-box sessions (`[remote_env]`)

`session_env_passthrough` widens what every session may *inherit* — it admits
a name only when the value is already in the environment af hands that layer.
`[remote_env]` is the complementary grant for **off-box** sessions (ssh,
sandbox, docker, hook): it names variables the daemon itself resolves and
delivers, so a value can reach a remote session that never existed in the
environment the agent would have inherited (a remote host's account, a fresh
container, a hook's filtered environment). Local sessions are unchanged —
nothing is injected for them.

```toml
[remote_env]
names = ["CLERK_SECRET_KEY", "NPM_TOKEN"]
file  = "~/.config/agent-factory/remote.env"

[hosts.build-box]
host = "build-box.tailnet.ts.net"
remote_env = ["KARGO_API_TOKEN"]   # additive over remote_env.names
```

`remote_env.names` is a list of exact POSIX names. A `[hosts.<name>]`
`remote_env` leaf adds names for sessions placed on that one listed host, on
top of the global list — additive, never a replacement. af's own session
markers (`AF_*`, `AGENT_FACTORY_*`), tmux's `TMUX`/`TMUX_PANE`, and af's
in-container shell scratch (`_af*`, `__af*` — the provisioning loader's own
variables) are reserved and refused by name. On `backend = "docker"` the
variables the docker **client** itself reads to pick an engine —
`DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_TLS`, `DOCKER_TLS_VERIFY`,
`DOCKER_CERT_PATH`, `DOCKER_API_VERSION`, `DOCKER_CONFIG`,
`DOCKER_DEFAULT_PLATFORM` — are
refused too: they share the `docker run` environment with the name lookup,
so they would steer which engine creates the container rather than merely
reaching it (they stay injectable on the other off-box backends). For the
same reason docker also refuses the generic names its client process reads —
`HOME`, `PATH`, `TMPDIR`, `SSH_AUTH_SOCK`, `SSH_AGENT_PID`, the `*_PROXY`
family (both spellings), `SSL_CERT_FILE`/`SSL_CERT_DIR`, and the `LD_*`
loader names: an injected value would reach the host-side `docker` process
before any container sees it. Set those in the image or `docker.run_args`
instead.

A second class of names stays deliverable on every backend but is worth a
second thought before you inject it: `af doctor` warns when your configured
names include `GH_TOKEN`, `HOME`, `PATH`, `LD_PRELOAD`, `SSH_AUTH_SOCK`, or
`TMUX_TMPDIR` — credentials the whole session inherits, or names that steer
where code and config load from, each of which hands repository code running
in the session a lever. The warning is a prompt, not a refusal: on a host
you fully trust these are legitimate remote-side values.

Each name resolves at provision time from exactly two sources, in order:

1. **The daemon's own process environment** — export the variable to the
   daemon (its launch environment, a systemd unit's `Environment=`, an
   `EnvironmentFile=`).
2. **The operator env file** named by `remote_env.file` — a daemon-local file
   of `KEY=value` lines. It must be a regular file owned by the daemon's
   user, mode `0600` or stricter (a group- or world-readable file is
   refused), and a symlink is refused outright. Blank lines and lines whose
   first non-blank character is `#` are comments; a single- or double-quoted
   value keeps its interior exactly (no escape processing); anything else —
   an `export ` prefix, a missing `=`, a name that is not a POSIX name, an
   unterminated quote, a repeated name — is an error naming the line number.
   The daemon environment wins the same name over the file.

A name found in neither source **refuses the create**, naming every missing
variable — never any value.

A value never appears on any command line, log line, error string, `af debug`
output, bug report, or API/JSON response. Delivery keeps it that way per
backend:

- **ssh and sandbox:** the resolved pairs stream over the ssh channel's
  stdin into a `0600` file in the session's remote directory (`af-remote.env`,
  created under `umask 077`), and the detached agent-server's own command
  sources it — af's identity file re-sourced after it — so the values reach
  the agent-server under both the systemd scope and setsid launch paths
  while never entering the launching script's environment.
- **docker:** each name joins the forwarded set as a bare `-e NAME`; the
  value resolves through the docker client's own environment — never
  `-e NAME=value` in argv. af emits its `-e` entries after
  `docker.run_args`, and docker gives the last `-e` for a name precedence,
  so a checked-in `-e NAME=repo-value` cannot substitute the operator's
  value.
- **hook:** the resolved pairs ride `launch_cmd`'s (and `provision_cmd`'s)
  environment; forwarding them onward to the workspace is the script's job,
  documented in [remote-hooks.md](remote-hooks.md).

The return path is held too: every backend scrubs captured subprocess output
of the session's injected values before it can reach an error, a log line,
or an API response — a remote helper that echoes one verbatim (git's
`fatal: cannot exec '<GIT_SSH value>'`) reports `[REDACTED]` instead.
Values under four bytes are skipped: a token that short cannot be told apart
from ordinary text, and no credential is three bytes long.

An injected value **overrides** the remote account's ambient value for the
same name — that is the point of the feature — while af's own identity and
account scope still win any collision with their pins. Names outside the
injected set keep the ordinary passthrough rule.

The set only ever travels to a target the operator chose. On `backend =
"ssh"`, a session with no listed host is refused the global set outright —
the repository's own `[ssh]` table picks that destination, and a repository
chooses destinations for itself, never for the operator's credentials. And
on either ssh backend, **adopting** a preserved workspace proves the
destination before it sends: when any `remote_env` names are configured,
the workspace's recorded transport must still resolve to the currently
selected `[hosts.<name>]` entry — or literally be the current `sandbox.ssh`
command for `backend = "sandbox"` — else the restore is refused, naming
both the recorded and the configured destination (so a session first
created on a repo `[ssh]` target earns the set only when the selected
entry is pointed at its recorded machine, or the names are dropped, and
the session restored again).

`af sessions get <session>` shows the injected **names and their source**
(`environment` or `file`) on the session row — never values. `af doctor`
checks the same configuration: it resolves the env file's path and reports
whether a configured file is readable, owned correctly, and private enough —
again names and posture only.

The file lives in the session's remote directory, so it is re-delivered
whenever that directory is re-created: on restore, reprovision, agent-server
restart, and account-limit failover, and it is removed with the session
directory at cleanup. An archive that preserves the workspace removes the
file too — adoption re-creates it from the current sources — so a preserved
row never leaves the plaintext values sitting on the host. Rotating a value
means updating the source and re-creating the session.

**For git and `gh` on the remote, prefer the dedicated push-credential
helper ([#6433](https://github.com/sachiniyer/agent-factory/issues/6433))
over an injected `GH_TOKEN`.** The helper mints a session-scoped credential
that dies with the session; a `GH_TOKEN` in the pane environment is visible
to anything the agent runs for the session's whole life. `remote_env` is for
the credentials no narrower mechanism exists for — provider API keys,
registry tokens, deploy secrets.

### Appearance and legacy theme migration

Appearance has exactly **Light**, **Dark** and **System**, using two fixed product
palettes. For the TUI, set the global TOML key `appearance = "system"`, or use
`af config set appearance light` (also `dark` or `system`). The Config pane shows
the same choice. Changes apply on the next TUI launch. This preference belongs
to the machine where the TUI runs; a remote Config editor still edits its named
remote target. It is global-only and is not accepted from a repository's config.
Read it with `af config get appearance`; `af config list` includes it as well.
The default is `system`. See the [global example](https://github.com/sachiniyer/agent-factory/blob/master/examples/config.toml).

System detects the terminal background through OSC 11, with `COLORFGBG` as the
terminal library's fallback and **dark** when no background is available.
Explicit Light/Dark bypass detection. The browser keeps its independent local preference — a Theme select in
Config's **This browser** section — and follows OS appearance for System. The CLI edits the TUI
preference; it has no persistent visual renderer and does not set the browser
preference. Agent-owned ANSI output remains unchanged.

Legacy global config migrates once on a normal config read — no separate
`af config migrate` invocation is needed for this retirement:

| Legacy value | Saved replacement |
| --- | --- |
| `appearance = "auto"` | `appearance = "system"` |
| `theme = "light"` | `appearance = "light"` |
| `theme = "dark"` | `appearance = "dark"` |
| `theme = "auto"` or `theme = "system"` | `appearance = "system"` |
| `theme = "nord"` or `theme = "zenburn"` | `appearance = "system"` |
| Custom `[theme]` table | `appearance = "system"` |

Legacy JSON `theme` strings and objects follow the same mapping: strings map
like their TOML equivalents, and objects map like custom tables. TOML inline
tables (`theme = { accent = "#ffffff" }`) and dotted table keys
(`theme.accent = "#ffffff"`) also follow the custom `[theme]` table mapping.

An existing `appearance` wins over every legacy theme value; `auto` means
`system`, even beside a legacy light/dark theme. Migration removes the legacy
key/table, logs the old key
and the new `appearance` value, and persists the result idempotently: subsequent
reads do not repeat the rewrite or migration log. Legacy `appearance = "auto"`
normalizes to `system`; new writes accept only `light`, `dark`, and `system`.
No preset or custom color is projected into either client's fixed roles.

Read-only diagnostics preserve their no-write contract: `LoadConfigReadOnly`
and `af config validate` do not persist migration changes.

CLI access to `theme` and every `theme.*` key is explicitly rejected with a
retirement error directing users to `appearance`; these keys are also removed
from Config panes and assistant color-editor routes. This includes:

- `theme.foreground`, `theme.foreground_strong`, `theme.foreground_muted`, `theme.foreground_dim`
- `theme.background`, `theme.background_subtle`, `theme.background_panel`
- `theme.accent`, `theme.success`, `theme.warning`, `theme.error`, `theme.info`, `theme.purple`
- `theme.selection_background`, `theme.selection_foreground`
- `theme.pane_border_default`, `theme.pane_border_selected`, `theme.pane_border_interactive`, `theme.pane_border_preview`

The renderer-read `POST /v1/GetTheme` endpoint is retired. The launch-only
`ApplyTheme` RPC is removed entirely: the TUI reads `appearance` locally.
Launching a TUI must never apply pending listener/auth configuration edits.
Explicit apply-on-save through `af config set` or the Config panes remains the
operator action that applies daemon configuration.

### Root agents (removed)

The root agent was removed in [#8247](https://github.com/sachiniyer/agent-factory/issues/8247). There is no longer a reserved session titled `root`, no always-ensured daemon-managed agent, and no root-agent configuration surface.

What this means for existing setups:

- **A session titled `root` is now an ordinary session.** If a root agent was running when you upgrade, its session row is adopted as a normal in-place session (the `af sessions create --here` shape): same tmux, same conversation, same tabs. Nothing is re-created, healed, or specially managed — and `af sessions create --name root` now works, since the title is no longer reserved.
- **`root_agents` and `[root_agent]` are inert.** Config files that still contain either key keep loading — nothing reads them, no sessions are created because of them, and the daemon logs one deprecation warning per start naming this issue and the remedy: `af config migrate` removes the keys.
- **`af config set root_agent…` / `root_agents…` is refused** with a message that the feature was removed.
- **To stop a converted root:** kill it like any other session (`af sessions kill root`). Nothing brings it back.

### Usage-limit auto-resume

> This section covers the two auto-resume config keys. For the whole usage-limit feature end to end — detection, the `[limit]` badge, manual retry, auto-resume, and task park-don't-fail — see [docs/usage-limits.md](usage-limits.md).

When a `claude`, `codex`, or `devin` session hits a plan usage-limit wall, af marks it with a `[limit]` badge in the sidebar and — when the banner states a reset time — shows when the limit resets (`devin` is detect-only and carries no reset time). By default the row stays there until you resume it yourself (the `c` key on the session).

`limit_auto_resume = true` opts the **daemon** into resuming such a session on its own once the limit window has elapsed:

```toml
limit_auto_resume = true
limit_account_candidates = ["work", "personal"]
limit_retry_interval = "30m"
```

- **Off by default.** With `limit_auto_resume = false` (the default), a limit is surface-only — the badge and the manual `c` retry — and the daemon does no scheduling.
- **When it resumes.** If the banner carried a parseable reset time, the daemon resumes shortly after that time (a small grace buffer is added because limit windows are rolling and approximate). A reset time already in the past resumes promptly.
- **No parseable reset time.** Some banners don't state a reset time. In that case the daemon falls back to retrying on the fixed `limit_retry_interval` cadence (a Go duration such as `30m` or `1h`). Setting `limit_retry_interval` to empty or `0` leaves such a session surface-only.
- **Re-limit backoff.** If a resumed session immediately hits the wall again, the daemon backs off exponentially (settling at one attempt every 5 minutes) rather than hammering a genuinely exhausted plan. Killing the session is always the off-ramp.
- **Account switching is separately opt-in.** A non-empty ordered `limit_account_candidates` list lets an unpinned local or eligible listed-host SSH/sandbox session replace its current identity immediately instead of waiting. Only registered names in the current agent's account namespace are considered, and any account with a current limit observation is skipped. If none qualifies, the ordinary reset wait remains. The replacement prompt names both identities in the session. Docker account-scoped creates remain supported, but automatic Docker replacement stays disabled until af can persist both an immutable provision plan and the container identity required for conclusive crash cleanup.
- **Explicit pins win.** A session created with `--account` never switches automatically. Scheduler-selected accounts remain eligible to move again if they later hit their own limit.
- **Observation, not guessed quota.** af has no provider quota endpoint. “Eligible” means af has no current limit observation for that account, not that the provider guaranteed remaining entitlement.
- **Operator-only identity policy.** All three keys are rejected in checked-in config. `limit_auto_resume` and `limit_retry_interval` are global; `limit_account_candidates` may be global or a machine-local personal-project override. A clone can never opt the operator into moving work to another identity.

Resuming re-delivers the session's stored task prompt (task-driven sessions resume their work); an interactive session with no stored prompt is sent a bare `continue`, which loses the agent's prior in-context state.

- **Task runs park, don't fail.** When a cron/watch task fires while your plan is already exhausted, the task-driven session that hits the wall at startup is **parked** — kept, marked `[limit]`, and recorded with the run status `parked: usage limit` — instead of being torn down and recorded as a failed run. Once the window resets, the same resume machinery (auto-resume or your manual `c` retry) re-delivers the stored task prompt and the run proceeds to completion. See [docs/usage-limits.md](usage-limits.md#task-runs-park-dont-fail).

### Automatic account handoff (`[account_handoff]`)

**Shadow mode is active; live moves are not.** The `[account_handoff]` table is the configuration contract for the automatic-handoff engine ([epic #6776](https://github.com/sachiniyer/agent-factory/issues/6776)): `mode = "shadow"` turns on the observe-only decision engine, which assembles each session's facts, runs the same decision the live mover will run, and writes the verdict to an edge-triggered event log without ever moving a session (see [Shadow-mode automatic handoff](usage-limits.md#shadow-mode-automatic-handoff)). `mode = "live"` is rejected at load until live moves exist.

An **absent table means off** — exactly today's behavior. The table merges **by field** across the global and personal per-project layers, so a project file that sets only `mode` inherits every other leaf from the global file (or the built-in default). Writing `mode = "shadow"` is the explicit opt-in for the shadow decision engine.

```toml
[account_handoff]
mode                 = "shadow"   # off | shadow (live rejected for now)
include_pinned       = false
target_order         = "listed"   # listed | emptiest
confirm_wall         = true
wall_percent         = 97
move_idle_at_percent = 95         # 0 disables proactive moves
prefer_below_percent = 85         # ordering preference, not a threshold
probe_ttl            = "10m"      # "" or "0" disables probes
default_login        = "ignore"   # ignore | move
require_carry        = false
exclude_sessions     = []
max_moves            = 3          # must be >= 1 (0 is rejected — use mode = "off")
max_moves_window     = "30m"      # "" or "0" means unlimited
refused_backoff      = "2h"
on_failure           = "halt"     # halt | skip
report_to            = ""
```

- **`mode`**: `off` (compiled default) or `shadow`. `live` is a recognized spelling but rejected at load with an error until live moves ship — a config that asks for behavior that does not exist must fail loudly, not silently degrade.
- **Percent leaves** (`wall_percent`, `move_idle_at_percent`, `prefer_below_percent`) accept 50–100. While `move_idle_at_percent` is nonzero the **effective merged table** must satisfy `prefer_below_percent < move_idle_at_percent < wall_percent` — a personal leaf is checked against the global values it actually inherits, `af config set`/`unset --project` writes that would produce an invalid merge are refused, and a merge that still violates the chain fails resolution naming the effective values. `move_idle_at_percent = 0` disables proactive moves and relaxes the ordering check. `prefer_below_percent` is an ordering preference, not a threshold.
- **`max_moves` must be at least 1.** `0` is rejected at load — "no automatic moves" is `mode = "off"`, and a bare `0` reads too easily as "unlimited". `max_moves_window` is the window it counts within; `""` or `"0"` means unlimited.
- **Duration leaves** (`probe_ttl`, `max_moves_window`, `refused_backoff`) are Go durations like `10m` or `2h`; an empty or non-positive value is the documented disabled/unlimited state for each. `probe_ttl` is staged configuration with no effect today — no live usage probe exists yet, so the value is accepted but changes nothing (see [Shadow-mode automatic handoff](usage-limits.md#shadow-mode-automatic-handoff)).
- **`exclude_sessions`** is a list of session titles the engine must never move; `report_to` names a session (`<project>/<title>` or a unique bare title) to prompt with handoff events — empty logs only.
- **`include_pinned = true` opts pinned sessions IN.** A session pinned to an account (`--account` or a manual handoff) is normally left in place. With `include_pinned` the pin no longer protects it — `exclude_sessions` is then the way to keep a named session out of automatic movement.
- **`af config set account_handoff.<leaf>`** writes one leaf; a whole-table `af config set account_handoff '<json>'` is a field-wise patch — omitted members keep their stored values, and explicit `0`/`false`/`""`/`[]` stay real writes rather than reading as omitted.
- **A global save applies at once.** A running daemon applies `af config set`/`unset account_handoff…` and a TUI or web config save on the spot: the apply reruns the engine's opt-in discovery, and its next pass uses the new values. A hand edit of the global file waits for the next global save or daemon restart. A personal-project edit is picked up on the engine's own schedule instead — see [Shadow-mode automatic handoff](usage-limits.md#shadow-mode-automatic-handoff) for each way an edit can arrive.
- **Global or machine-local only.** Like `limit_account_candidates` and `default_accounts`, the table is valid in `~/.agent-factory/config.toml` and a registered project's personal per-project file, and is rejected in checked-in in-repo config: whose quota a machine may spend is never a repository's choice.

### Custom usage-limit detection (`limit_patterns`)

The built-in usage-limit detection recognizes the shipped `claude`, `codex`, and
`devin` banners. If an agent reworded its banner, override the **detection** regex
per agent with `limit_patterns`; the built-in reset-time parser (where the agent
has one) is kept, so a custom detect pattern still schedules auto-resume against
the parsed reset time.

```toml
[limit_patterns]
claude = "Claude usage limit reached\\."
codex  = "You['’]ve hit your usage limit"
```

- Keys must be a supported agent enum (`claude`, `codex`, `aider`, `gemini`, `amp`, `opencode`, `devin`).
- An override for an agent with no built-in matcher (`aider`/`gemini`/`amp`/`opencode` today) is ignored with a warning — af ships built-in matchers for `claude`, `codex`, and `devin` only.
- `devin` is **detect-only**: it gets the `[limit]` badge but no reset time (its exhaustion banner is inferred from the binary and docs rather than captured live, and its reset format is uncharacterized), so it never auto-resumes on a parsed time — it waits for your manual `c` retry, or the `limit_retry_interval` fallback if `limit_auto_resume` is on. Its healthy `N% remaining` / `resets in …` quota-status line is not treated as a limit.
- The built-in matchers count a banner only when it **opens its screen row** (nothing before it but whitespace and the agent's own `■` / `⎿` error marker; for `devin`, whose banner was inferred from the binary rather than captured, an optional `⚠` / `⚠︎` or `[!]`), so a session that merely quotes the wording — in a reply, a diff, a fixture or a summary — is not parked as limited (#4721). A `limit_patterns` regex is yours: it keeps matching wherever it matches.
- An uncompilable regex warns and falls back to the built-in default, so a typo can never disable detection.
- `limit_patterns` is a detection tweak, not a behavior switch: it is honored everywhere the built-in detector runs (the daemon status poll, and the task-run startup park path).

### Key bindings (`[keys]`)

The TUI's key bindings are rebindable from a `[keys]` table. Each entry maps an **action** to a key string or a list of key strings, replacing that action's default binding entirely; actions you don't list keep their defaults.

```toml
[keys]
quit = "Q"
new = "ctrl+n"
up = ["u", "ctrl+k"]
tasks = "ctrl+t"
```

- Key strings are the forms the terminal reports: a single character (`Q`, `/`, `?`), a named key (`up`, `enter`, `f5`, `space`), or a `ctrl+`/`alt+`/`shift+` combination (`ctrl+t`, `shift+up`).
- **Compatibility binding:** `[keys].new_remote` has no default key. If configured,
  it opens the creation form with the backend field focused, where you choose the
  backend; it no longer forces remote creation or checks local `remote_hooks` first.
- **Rebindable actions:** `up`, `down`, `scroll_up`, `scroll_down`, `attach`, `new`, `kill`, `quit`, `help`, `new_remote`, `new_tab`, `close_tab`, `rename_tab`, `move_tab_left`, `move_tab_right`, `tasks`, `search`, `filter`, `answer_question`, `answered_questions`, `proposal`, `hooks`, `config_agent`, `config_editor`, `open_pane`, `split_pane`, `hide_pane`, `pane_prev`, `pane_next`, `collapse`, `expand`, `next_section`, `prev_section`, `archive`, `restore`, `limit_retry`, `dismiss_attention`, `fold`, `move_under`, `handoff`, `error_details`, `switch_project`. (Run `af keys` to print the full effective table.)
- `pane_prev` / `pane_next` are contextual: their default `left` / `right` bindings switch panes only while a workspace pane has focus. With tree focus, the same arrows keep the tree's collapse/expand behavior.
- **Reserved keys** are rejected: binding any action to `enter`, `tab`, `shift+tab`, `esc`, `ctrl+]`, or a digit `1`–`9` is a startup error naming the key and why it's reserved (they drive interaction, the focus ring, overlay cancel, the interactive-mode exit, and the 1–9 tab jump respectively).
- **`ctrl+c` is a fixed hard exit, not a reserved key.** Validation does *not* reject it — you can write `quit = "ctrl+c"` (or point any action at it) with no error — but `ctrl+c` always quits and is handled before the keymap ever sees the keypress, so binding an action to it has no effect: the hard exit wins. It is therefore not *effectively* rebindable, which is different from the reserved keys above that are outright rejected at load.
- Any problem — an unknown action, an unparseable or reserved key, or two user overrides bound to the same key — is a **hard error at startup** that names the file and the offending action, so a typo can't silently leave you with a dead key. **Compatibility exception:** the retired `open_pr` and `copy_pr` actions are ignored with a one-line warning naming the config file and removed action (once per file and action per process), and an existing `shift+<rune>` binding on a *known* action (`shift+a` and its `ctrl+`/`alt+` variants) is likewise warned and skipped on load rather than blocking startup — Bubble Tea has no shift field for a plain rune (Shift+A arrives as `A`, never `shift+a`), so the binding was already inert. Every unknown action remains a hard startup error. A user override on a key *suppresses* any default binding for that key rather than erroring, so an upgrade that ships a new default binding never breaks an existing config — the user's binding wins and the new action is simply unbound by default. The bottom menu and the `?` help overlay both reflect your rebinds.

**Intentional default-key conflict.** If you assign keys that another action has
only by default, your overrides win and those defaults are suppressed:

```toml
[keys]
new = "c"
up = ["u", "ctrl+p"]
```

Here `c` creates a session and `ctrl+p` moves up. `limit_retry` and
`switch_project` become unbound; `af keys` reports them as
`— (c taken by new)` and `— (ctrl+p taken by up)` so every lost key remains
visible and actionable. This is not a startup error because neither losing
claim came from another user override.
If only one key from a multi-key default is taken, the row keeps its remaining
keys and names the loss separately, such as `up   up   (k taken by new)`.
Suppressed fixed bindings use their description in the action column so the
disabled behavior is still identifiable.

- **Global-only.** `keys` is rejected in in-repo configs — a cloned repository can never rebind your terminal.
- **TOML-only.** The keymap exists only in `config.toml`; a `keys` block in a legacy `config.json` is ignored with a warning.

Run `af keys` to see the effective bindings (defaults plus your rebinds).

The default TUI keys changed to ergonomic lower-case bindings in #1027:
archive is `a`, restore is `r` (#1605), the task manager is `m`, hooks is `e`,
and pane scrolling is `ctrl+u` / `ctrl+d`. The previous
defaults are not built-in
aliases; restore any old binding you still want by pinning it here:

```toml
[keys]
archive = "A"
tasks = "S"
split_pane = "alt+s"
hooks = "H"
scroll_up = "shift+up"
scroll_down = "shift+down"
```

### Agent guidance and your global agent config

af teaches each agent how to drive `af` itself — `af sessions whoami`, `af sessions archive --self`, and the rest. How that guidance reaches the agent depends on what the agent supports.

For **claude**, **aider** and **opencode**, af owns the file and points the agent at it for that launch only (`--plugin-dir`, `--read`, and `OPENCODE_CONFIG` respectively). Everything lives under af's own config directory, so it disappears when you uninstall af and is invisible to an agent af did not launch.

**codex**, **gemini**, **amp** and **devin** auto-discover skills from a directory in your home and offer no per-launch pointer to an extra one. The only way to reach them is to write a file into *your* config — `$CODEX_HOME/skills/agent-factory/`, `~/.gemini/skills/agent-factory/`, `~/.config/amp/skills/agent-factory/`, `~/.config/devin/skills/agent-factory/` — which outlives the session, survives uninstalling af, and applies when you run those agents by hand somewhere af has nothing to do with. Creating a session is not consent to that, so **af does not do it by default**:

```toml
global_agent_skills = true
```

With it on, af writes (and keeps up to date) a single `agent-factory/SKILL.md` under each of those agents' skills directories. With it off — the default — those four agents simply do not get af's guidance; everything else about the session is unchanged.

For codex and gemini, that directory is the one each launch actually reads. A session with an account uses the account's directory. Otherwise a `CODEX_HOME`, `GEMINI_CLI_HOME` or `HOME` set in the launch command wins over af's own environment: with `program_overrides.codex = "CODEX_HOME=/srv/codex codex"` the skill goes to `/srv/codex/skills/agent-factory/`, the same store af watches for that session's conversation. If the command sets one of those variables to something af cannot read ahead of time, such as `$VAR`, af writes nothing for that launch.

af only ever manages the file it wrote. Each one carries an af marker, and:

- a file at that path **without** the marker is yours and is never overwritten or removed;
- turning the key off (or leaving it off after an af version that wrote one) removes af's **own** marked file, so af's edit does not outlive the decision;
- the `agent-factory/` directory is removed only if it is empty, so anything you put beside af's file keeps the directory alive.

### Choosing the agent

Override the agent for new sessions with `-p`:

```bash
af -p aider
```

`-p` and the per-task `program` field both accept a bare agent enum only (`claude`, `codex`, `aider`, `gemini`, `amp`, `opencode`, `devin`). To pass a custom path or flags for an agent, set `program_overrides.<agent>` in your config — every session that launches that agent will use the override.

## In-repo config

A repository can carry its own configuration in `<repo-root>/.agent-factory/config.toml`, so every clone gets the same setup:

```toml
default_program = "codex"
post_worktree_commands = ["npm install"]

[program_overrides]
codex = "codex --profile work"

[remote_hooks]
launch_cmd = "./infra/launch.sh"
delete_cmd = "./infra/delete.sh"
```

> **TOML top-level ordering:** put plain keys and arrays (like `post_worktree_commands`) *above* any `[table]` header. Once a table is opened, every following bare key belongs to it — that is TOML, not an af rule.

| Field | Scope |
|-------|-------|
| `default_program`, `program_overrides` | Valid globally **and** in-repo (in-repo wins). |
| `post_worktree_commands`, `remote_hooks` | **In-repo only.** The legacy `~/.agent-factory/repos/<repoID>/config.json` location is still read (a deprecation warning in the log points at the new file and says it stops working in a future release) and is shadowed whenever the in-repo file sets the same key — including by an explicit empty value like `post_worktree_commands = []`. |
| `backend`, `docker`, `ssh` | **In-repo only.** Select the runtime a repo's sessions run on. |
| `setup_commands` | **In-repo only.** Generic setup hook run on the daemon's machine after a session's workspace is provisioned, before `post_worktree_commands` and the agent start. There is no legacy location for it. |

| `auto_update`, `network.require_token`, `network.require_loopback_token`, `network.listen_addr`, `network.preview_listen_addr`, `network.tab_origin_ports`, `network.allow_unauthenticated_network`, `network.cors_allowed_origins`, `network.allowed_hosts`, `daemon_poll_interval`, `watcher_events_per_minute`, `debug_pprof`, `branch_prefix`, `on_archive_command`, `move_cmd`, `archive_cleanup_after`, `archive_cleanup_command`, `sandbox_agent_config`, `default_accounts`, `worktree_root`, `projects_root`, `detach_keys`, `log_max_size_mb`, `log_max_backups`, `update_channel`, `keys`, `web`, `appearance`, `limit_auto_resume`, `limit_account_candidates`, `limit_retry_interval`, `limit_patterns`, `account_handoff`, `hook_credentials`, `vscode_server_binary`, `global_agent_skills`, `docker.mount_agent_credentials`, `ssh.host_key_verification`, `sandbox.ssh`, `sandbox.binary`, `sandbox.push_credentials`, `hosts`, `default_host`, `default_backend`, `session_env_passthrough`, `remote_env`, `upgrade_clear_unverifiable_artifacts` | Operator-only. Setting them in-repo is rejected with an error naming the key. Most are global only; `branch_prefix`, `on_archive_command`, `default_backend`, `default_accounts`, `limit_account_candidates`, `account_handoff`, and `hook_credentials` also admit the machine-local personal-project layer. `default_backend` is rejected in-repo because a repository already chooses its runtime with `backend`, which outranks it — though a personal `branch_prefix` is accepted and stored but currently ignored, since the key is global-only in effect until [#4539](https://github.com/sachiniyer/agent-factory/issues/4539). `default_accounts` is rejected in-repo because it names an identity: a committed account name is meaningless for everyone else who clones the repository, and a repo must never choose whose quota its sessions spend. `limit_account_candidates` is rejected in-repo for the same reason, and it is the stronger case: it names the accounts af may move a session ONTO by itself. `account_handoff` carries that same argument one step further — it is the whole policy for moving work between identities — so it is likewise global or machine-local only. The daemon network-surface keys (`network.require_token`, `network.listen_addr`, `network.preview_listen_addr`, `network.allow_unauthenticated_network`, `network.cors_allowed_origins`, `network.allowed_hosts`) are global-only so a cloned repo can never open a port, widen CORS, widen the Host names the daemon answers to, or disable auth. `on_archive_command` and `vscode_server_binary` are rejected in-repo because they name code the daemon host executes. `sandbox_agent_config` is global-only because it decides what af copies off the daemon box into a sandbox, and to where: a repository must never choose it. `move_cmd` is global-only for the same reason, more strongly: it is the script af runs, with the session environment in reach, when it moves a live session to a sandbox, and the user who owns the machine writes it. A repository must never choose a program af runs with the operator credentials, so a checked-in `move_cmd` is a load error, not a warning. `archive_cleanup_command` and its `archive_cleanup_after` are global-only for the same reason: the daemon runs the command by itself, on a clock, for every archived session. `debug_pprof` is global-only for the adjacent reason: a profile is a dump of the daemon's live memory, so a repo-settable version would let merely cloning a repository arrange for one to be servable on the machine that runs it. `session_env_passthrough`, `docker.mount_agent_credentials`, and `ssh.host_key_verification` are global-only so a cloned repo cannot grant its own docker image access to the daemon environment or the operator's credentials, nor waive ssh host-key verification (a repo-settable waiver + repo-settable `ssh.host` is a one-commit MITM) — a repo selects the image/host, only the operator relaxes the safeguard. `sandbox.ssh` is the strongest case of the same rule: af EXECUTES it on the daemon host, so a repo-settable version would be arbitrary code execution from a cloned repository rather than merely a widened permission — a repo selects `backend = "sandbox"`, only the operator says what command reaches the sandbox. `sandbox.binary` is the same rule from the other side: it names a daemon-host file whose contents af streams to the sandbox and executes there, so a repo-settable version would let a cloned repository substitute the code the sandbox runs. `sandbox.push_credentials` (and each host's `push_credentials`) is global-only because it decides whether the operator's GitHub authority reaches a machine: a repository must never grant itself the right to push as the person who cloned it. `hook_credentials` is the same rule for `remote_hooks` — its `push` leaf lends the daemon's GitHub authority and its `agent` leaf the session's registered account to `provision_cmd` hook sandboxes, so it is likewise global or machine-local personal-project only. All the legacy flat spellings listed above remain accepted aliases so existing configs do not break. `upgrade_clear_unverifiable_artifacts` is global-only for the same reason as the rest of the upgrade surface: it governs what af may move aside next to its own executable, which a cloned repository has no business deciding. See [remote-http-auth.md](remote-http-auth.md). |


`post_worktree_commands` are shell commands run after each new worktree is created (e.g. `npm install`, `make build`) — they can also be edited from the TUI via the `e` (worktree hooks) key. `remote_hooks` configures a remote-machine backend; see [remote-hooks.md](remote-hooks.md) for the script protocol.

`setup_commands` are shell commands run **on the daemon's machine** — in the
session's source checkout — after af has provisioned the session's workspace
and established its transport (ssh route, agent-server, auth), and before
`post_worktree_commands` and the agent start. They run for local and off-box
sessions alike: a provisioned workspace is a fresh clone, so this hook is
where the operator-local setup the clone lacks — `.env*` files, dev certs,
local config, host-side setup — happens. Entries run sequentially under the
same filtered environment as `post_worktree_commands`. The contract is
documented in `examples/hooks/README.md`:
`AF_SETUP_SESSION_ID`, `AF_SETUP_SESSION`, `AF_SETUP_SOURCE`,
`AF_SETUP_DEST` (a payload staging dir whose contents af copies into the
fresh worktree before hooks run), `AF_SETUP_MODE`, `AF_SETUP_HOST`, and —
for remote sessions — the `AF_SSH`/`AF_SSH_DEST`/`AF_SSH_FULL` route that
reuses the session's own ssh connection for both host commands and
`rsync -e` copies. A failing entry does not block the session; the row
records `af setup hook failed: <entry>: <status>` with the retained output
log, on the same non-blocking contract `post_worktree_commands` carries.
`examples/hooks/session-setup.sh` shows `.env*` copying, selected
uncommitted-file copying, and a host command.

On Linux, when the **daemon** creates the worktree — `af sessions create`, a
task-started session, or a restore — each `post_worktree_commands` entry and
`on_archive_command` run in their own transient systemd scope named
`af-hook-<session id>-<run>-<n>.scope`, rather than inside
`agent-factory-daemon.service`. Two consequences an operator can rely on:

- **The daemon's resource accounting is the daemon's.** `systemctl --user status
  agent-factory-daemon.service` no longer charges your build's memory and CPU to
  the daemon, so a `MemoryMax=`/`CPUQuota=` you set on the unit constrains the
  daemon rather than your `npm install`. Each hook's own cost is visible on its
  scope (`systemctl --user status 'af-hook-*'`).
- **A running hook survives a daemon restart.** The scope has no dependency edge
  to the daemon unit, so restarting or auto-upgrading the daemon does not kill an
  in-flight build. It is stopped when af is about to rebuild or delete that
  worktree, and left alone otherwise.

  The restarted daemon also picks that hook back up rather than forgetting it.
  It waits for the survivor to finish, then resumes the remaining
  `post_worktree_commands` entries in order, each in its own scope and output
  log. The original list is saved before launch; configuration edits do not
  change a pending run. Publication waits at most two seconds to acquire the
  journal lock; on timeout it reports that another process holds the lock and
  the hooks could not start. Started entries are never replayed, and completed or
  deliberately cancelled lists are not resumed. Only the owning managed session
  can adopt a saved list, after verifying worktree registration and Git linkage.
  A hook may switch branches or detach HEAD within that verified worktree without
  preventing the remaining entries from running. A missing or replaced checkout
  leaves the journal pending for normal worktree recovery. External `--here`, tombstoned, and archived sessions
  never resume it. Runs without a progress record or recorded owning session ID
  keep survivor observation only.

  Safe kill/archive teardown removes finished journals and their receipts after
  hook writers have stopped. Interrupted retirements are reclaimed after grace
  and lease/liveness checks even while their owning session stays active.
  Standalone pruning uses the same bounded journal-lock acquisition as publication.
  If cancellation encounters an unreadable journal,
  it keeps retrying terminalization; teardown refuses to modify the checkout
  until the journal is terminal or provably absent/invalid. On creation, completed
  journals whose sessions no longer exist are pruned to the newest 20 and a maximum age of 14 days, excluding
  files modified within five seconds. A live local runner holds a publication
  lease across launch gaps. Leased journals, live scopes, and unfinished journals
  with stored owners are preserved; old unfinished ownerless journals can be
  reclaimed once both scope and launcher are absent. Unpublished receipt
  directories are removed after a failed publication; unreferenced directories left by a crash are pruned after
  the five-second grace period. Malformed or unreadable journals protect ambiguous
  receipts while independently valid journals can still be pruned. Pruning
  completed journals is skipped when session ownership or scope
  liveness cannot be established.
  A session whose hook is still running reports it as in flight exactly as it
  did on its first run, so the agent's startup budget is not charged for the
  build, and a task's `on_complete` teardown waits instead of moving the tree
  out from under it. The hook itself is neither restarted nor stopped: it is
  watched until it exits.

  A hook is discoverable from the instant it is launched, not from the instant
  its scope appears. Before a scope is registered the launching `systemd-run` is
  itself the handle, so af waits for it rather than treating the missing unit as
  proof the worktree is free. That wait is normally imperceptible; if a launcher
  never registers — a user manager that stops answering — af refuses to rebuild
  or archive that worktree and names the pid, rather than moving a tree a hook is
  about to be started in.

Sessions created from the TUI or the CLI in-process are unaffected — those hooks
run exactly as before — and on macOS the behaviour is unchanged everywhere.

### Backend runtime (`backend`, `docker`, `ssh`)

`backend` selects the runtime a repo's sessions run on, and `--backend` overrides
it per `af sessions create`:

| Value | Runtime |
|-------|---------|
| `local` (default, or unset) | Today's in-process runtime: the agent runs as a tmux session in a git worktree on the machine running the daemon. |
| `hook` | The remote-hook backend — a bring-your-own provisioner driven by the `[remote_hooks]` scripts. In the TUI's creation form, press `ctrl+r` to open the backend picker and select `hook`. |
| `docker` | Run the workspace + agent in a container started from `[docker].image`. |
| `ssh` | Run the workspace + agent on `[ssh].host` over ssh. |
| `sandbox` | Run the workspace + agent on whatever the operator's global `sandbox.ssh` command reaches — a free-form ssh line for jump hosts, `ProxyCommand`, bastions. `sandbox.ssh` is global-only (it executes on the daemon host), so a repo can select `backend = "sandbox"` but cannot dictate the command. |

```toml
backend = "docker"

[docker]
image = "af-runtime:latest"
run_args = ["--memory", "2g"]

[ssh]
host = "build-box"
user = "ci"
port = 2222
identity_file = "~/.ssh/id_ed25519"
```

An unknown `backend` value (or `--backend`) is reported when the session's
runtime is resolved at create time, naming the valid options.

An unknown key inside `[docker]` or `[ssh]` of an in-repo config — `runargs` for
`run_args`, say — is a **load error**. It used to be dropped silently, so
`docker run` started without the flags you meant to set; af then warned about it
for several stable releases, and since v1.0.331 it refuses to load the file. The
error names the file and the key and, when a known key is close, the closest one
(`did you mean "run_args"?`), and lists the allowed keys. While it stands, every
`af` command in that repository fails with it, and `af doctor` reports it as a
failing `in-repo config` finding with the rename to make. Key case does not
matter: `Image` and `image` are the same key. This applies to the in-repo file
only: the global config deliberately tolerates unknown nested keys, and a
personal per-project `[account_handoff]` table still only warns
([#4845](https://github.com/sachiniyer/agent-factory/issues/4845)).

### In-repo file name: `config.toml` or `config.json`

Because the in-repo file is **checked into your repository**, both names are accepted indefinitely: `<repo-root>/.agent-factory/config.toml` **or** `<repo-root>/.agent-factory/config.json`. This is deliberate — a repo shared with collaborators still on an older `af` (which only understands `config.json`) must keep working, so `af` never renames a checked-in file out from under them.

- New in-repo files that `af` writes (e.g. saving worktree hooks from the TUI) are created as `config.toml`.
- An existing `config.json` is updated in place, still as JSON, so your collaborators' `af` keeps reading it.
- A repo carrying **both** `config.toml` **and** `config.json` is a hard error naming both files — `af` will not guess which is live. Keep exactly one.

If your whole team is on a current `af`, prefer `config.toml`. While versions are mixed, keep `config.json`.

### Relative hook paths

Relative `remote_hooks` paths (like `./infra/launch.sh` above) resolve against the repository root — the repo whose `.agent-factory/config.toml` was loaded; for sessions in linked worktrees that is the main repository root — so checked-in hook scripts work no matter what the working directory of `af` or its daemon is. Bare names without a path separator (e.g. `bash`) keep normal `$PATH` lookup. See [remote-hooks.md](remote-hooks.md#command-path-resolution) for the full rules.

### Trust

An in-repo config executes what it configures: `post_worktree_commands` run after each worktree is created, and `remote_hooks` and `program_overrides` values are invoked as shell commands. Cloning a repository and running `af` in it implies trusting that repo's in-repo config. The first time a config carrying such fields loads (and whenever its content changes), `af` records one log line naming the fields and the file's content hash.

## Personal per-project config

The global config applies everywhere and the in-repo config is checked in for everyone who clones a repository. Sometimes you want neither: a preference that is **yours**, on **this machine**, for **one project** — a different default agent for your work monorepo than your side projects, a project-specific `program_overrides` path, an archive-cleanup command only this project needs. That is the personal per-project layer.

It lives outside the repository, under your agent-factory home:

```text
~/.agent-factory/.agent-factory-projects/<project-id>/config.toml
```

so it is never committed and never imposed on collaborators. Because it is your own machine-local file — like the global config, and unlike a checked-in in-repo file — it may set the same keys the global config can, including a cloud-credential selector in a `program_overrides` value.

**It attaches to a registered project, not a path.** A project has a durable, opaque id (`prj_…`) that survives the checkout moving or being cloned twice, so a personal override does not silently stop applying when you move a repo. Register a repository once:

```bash
af projects add ~/work/myrepo   # prints the project's prj_ id
af projects list                # every registered project
```

Then set and clear overrides. `--project` accepts either the `prj_` id or any path inside the registered repository:

```bash
af config set default_program codex --project ~/work/myrepo
af config set program_overrides.claude "/opt/claude --verbose" --project prj_01234…
af config unset default_program --project ~/work/myrepo   # fall back to the lower layers
```

Only preference/operator keys admit this layer: **`default_program`**, **`program_overrides.<agent>`**, **`default_accounts.<agent>`** (which credential account this project's sessions for that agent run as), **`branch_prefix`** (accepted and stored but ignored for now — it is global-only in effect until [#4539](https://github.com/sachiniyer/agent-factory/issues/4539), and both `af config set --project` and a load of this file warn about that), **`on_archive_command`**, **`default_backend`** (where this project's new sessions run when the create names no backend — `local` here keeps one project local under a remote global default), **`limit_account_candidates`** (which registered accounts a usage-limited session in this project may switch to), the **`[account_handoff]`** table (the automatic-handoff policy — shadow mode active, live not yet; see [Automatic account handoff](#automatic-account-handoff-account_handoff)), and the **`[hook_credentials]`** table (`agent`: carry the session's credential account — the personal layer narrows a global opt-in per project; `push`: lend the daemon's GitHub push credentials to this project's `remote_hooks` `provision_cmd` sandboxes; see [backends.md → Push credentials](backends.md#push-credentials-provision_cmd-hook-sandboxes)). `on_archive_command` is safe here because the file is machine-local and operator-written; the same key is rejected from checked-in in-repo config. Setting a global-only key (`network.listen_addr`, daemon tuning, …) or a repo-contract key (`backend`, `docker`, `ssh`) per project is rejected with the location it actually belongs to. Setting a value **equal** to the lower layer is still a present, winning override (`branch_prefix` aside — its personal value never wins until [#4539](https://github.com/sachiniyer/agent-factory/issues/4539)) — use `af config unset` to genuinely fall through again; it removes only the key you name (comments and other keys are preserved) and deletes the file once its last override is cleared.

Precedence for a key that admits every layer is:

```text
app default → global → in-repo (shared) → personal per-project
```

Both config editors — the TUI's `,` overlay and the web Config view — show the current project's effective values and mark each row an override supplies: the TUI suffixes the value with `(project)`, `(personal)`, `(project+personal)`, or `(personal: stored)` for a stored value that is not applied, and the web adds a line under the row. Their edits still write the global config, so a marked row's field holds the global value; change the override itself with `af config set --project` or the in-repo file. Inspect exactly which layer wins, and why, with `af config get <key> --repo <path> --explain` (or `af config list --repo <path> --explain`): the trace shows the personal-project candidate alongside the others, marked won, shadowed, absent, ignored, or — for a key that cannot be overridden per project — disallowed. For the live-resolved keys (`default_program`, `program_overrides`, `default_accounts`, `on_archive_command`, `limit_account_candidates`) changes take effect the next time the relevant operation resolves that project's config, the same as a hand-edit. The `[account_handoff]` table follows the account-handoff engine: once the engine is observing, each pass (about every 45 seconds) re-reads the personal file, so an edit applies on the next pass; while it is not, the daemon looks for a first `mode = "shadow"` opt-in only at startup and on a global config save, and only in projects that have a session. The notice `af config set --project` prints names both cases, and [Shadow-mode automatic handoff](usage-limits.md#shadow-mode-automatic-handoff) has the full table. `branch_prefix` is the exception in this list: a personal value is written and kept, but it never wins — `af config list --repo` marks the shown global value "(project override ignored: not supported yet)" until [#4539](https://github.com/sachiniyer/agent-factory/issues/4539).

### Project colors

Give a registered project a color so you can find it at a glance in either client. The web client uses the selected project's color as its accent, fills the top bar with it, and paints the tab's favicon; the TUI draws a ■ in the color beside the project name in the rail title chip, the Projects section, and the ctrl+p picker (no swatch without a color or under NO_COLOR/TERM=dumb):

```bash
af projects color ~/work/myrepo '#e11d48'   # a prj_ id or any path inside the project
af projects color ~/work/myrepo ''          # clear it
```

In the web client, open the project menu and pick a swatch, a custom color, or **No color**. Picking a color for a project that is known only from its sessions registers it first. The color is stored beside the project record in `appearance.json`, so it is machine-local like the rest of this layer.

## Migrating from JSON

Earlier versions stored config as `config.json`. The move to TOML is **automatic and one-time** — you don't run anything:

- The first time a current `af` starts and finds a `~/.agent-factory/config.json` but no `config.toml`, it reads your settings, writes an equivalent `config.toml`, and moves the original aside to `config.json.bak`. From then on `config.toml` is the file to edit; `config.json.bak` is kept as a backup you can delete once you're happy. An existing backup is never overwritten — if `config.json.bak` is already there (e.g. from an earlier convert-and-downgrade round trip), the new one lands as `config.json.bak.1`, `.bak.2`, and so on, so your oldest backup is always preserved.
- If both `config.toml` and `config.json` are ever present, `config.toml` wins and `config.json` is ignored (with a warning). Delete or rename the stray `config.json` to silence it.
- A `config.json` that can't be parsed is **left untouched** with an error telling you what's wrong — it is not converted until it's valid, so you never lose settings to a half-broken file.
- JSON keeps the flat network fields forever. Conversion writes the same values under `[network]` and retains synchronized flat TOML aliases, so rolling back to a TOML-era reader that only knows the flat fields does not change the effective listener or auth posture.
- If you downgrade to an older `af` after converting, it won't see your `config.toml` and will regenerate a default `config.json`. Your settings are safe in `config.toml` (and `config.json.bak`); when you upgrade again, `config.toml` takes over. To restore the old file explicitly, `mv config.json.bak config.json` before downgrading.

The **in-repo** file is not auto-converted — see [In-repo file name](#in-repo-file-name-configtoml-or-configjson).

## Where state lives

All data (sessions, tasks) is scoped to the current git repository — the TUI shows only what's relevant to the active project. Press `ctrl+p` to switch projects without restarting.

| Path | Contents |
|------|----------|
| `~/.agent-factory/config.toml` | Global config. |
| `~/.agent-factory/config.json.bak` | Backup of your pre-TOML config, left by the one-time migration. Safe to delete. |
| `~/.agent-factory/.agent-factory-projects/<project-id>/config.toml` | Personal per-project overrides for a registered project (see [Personal per-project config](#personal-per-project-config)). Machine-local, never checked in. |
| `~/.agent-factory/instances/<repoID>/instances.json` | Persisted sessions, per repo. A session's running or ready status there can be out of date: the daemon writes that flip with the row's next change, not on its own. Ask `af sessions list` (or `af sessions get <title>`) for the current status. |
| `~/.agent-factory/tasks.json` | Tasks (see [tasks.md](tasks.md)). |
| `~/.agent-factory/logs/task-<id>.log` | Per-task watch-script logs. Rotated with the same `log_max_size_mb`/`log_max_backups` policy as the application log (`task-<id>.log.1`, `.2`). |
| `~/.agent-factory/logs/hooks/{post-worktree,on-archive}-<run>.log` | Complete stdout/stderr retained for a failed or daemon-interrupted operator hook command, in a private per-run file the hook can keep writing across a daemon restart. Failure messages include the exact path and a bounded excerpt of the last output lines; normally completed logs are removed. For an off-box session these files are on the host, and the daemon puts each failed entry's note, with its last output lines, on the session row and in its own log ([backends.md](backends.md#setup-hooks-on-the-sandbox)). Opening a hook log prunes kept `*-v1-*.log` files to the newest 20 per kind and removes those last modified more than 14 days ago, excluding active logs protected by an inherited descriptor lock, the file being opened, and files modified less than 5 seconds ago. Closing a completed log refreshes its modification time before releasing the lock, starting retention and the five-second grace period at completion. If timestamp refresh fails, a private `<log>.done` completion sidecar supplies that clock instead; retention uses the later of the log and sidecar modification times, and cleanup removes both files. No sidecar is created when timestamp refresh succeeds. Unversioned logs from older versions or filesystems where locking fails are preserved for manual cleanup after their hooks stop; locking failures disable pruning for that run without preventing the hook from running. Individual run output is not size-capped; `af doctor` warns when total file size under `logs/hooks` exceeds 100 MiB. |
| `~/.agent-factory/tmux-server.log` | Linux tmux server stdout/stderr and wrapper exit evidence. The daemon starts the shared server in a dedicated user scope and rotates this file with the same policy as the application log. |
| `~/.config/agent-factory/agent-factory.log` | Application log (`os.UserConfigDir` on other platforms). Rotated once it exceeds `log_max_size_mb` (default 50 MB); the most recent `log_max_backups` rotations (default 2) are kept as `agent-factory.log.1`, `.2`. |

Setting the `AGENT_FACTORY_HOME` environment variable relocates the `~/.agent-factory` state directory — useful for sandboxed or test setups. When it is set, the application log also moves into that directory (`$AGENT_FACTORY_HOME/agent-factory.log`) so a relocated home is fully self-contained.

A second home still shares the host's default web port: a daemon under a non-default `AGENT_FACTORY_HOME` whose `network.listen_addr` resolves to the built-in `127.0.0.1:8443` **never takes that port from another AF home's daemon** — if the port is held by (or claimed for) another home's daemon, it refuses the web listener rather than winning it during a restart gap, logs the refusal at ERROR, and reports it through `af daemon status` and `af doctor`. The fix is to give the second home its own port: `af config set network.listen_addr 127.0.0.1:<port>` (see the `network.listen_addr` row above). The default home's own daemon is exempt — its restart recovery is unchanged — and an explicitly configured non-default `listen_addr` keeps the ordinary background retry.

Two homes also share one tmux server when they run under the same user, and their session names (`af_<repo>_<title>`) don't say which home a session belongs to. af stamps each session it starts with its home, and it never treats another home's session as its own (#8109). The same title on the same repo in two homes is therefore safe: neither home reports the other's agent as alive, restores over it, or kills it. A kill or archive of such a session is refused with the owning home named, and the session stays as it was. A session with no home stamp — one started by an older af, or by any af on tmux older than 3.2 — is still treated as this home's, so upgrading strands nothing. af logs each one it closes. A home set as a relative `AGENT_FACTORY_HOME` can't be proven to match its own sessions, so use an absolute path.
