# Backends (runtimes)

For anyone who wants a session's agent to run somewhere other than this machine.
After this page you will know what each backend needs, how to point a repository
at one, and what changes about tabs, archive, and restore when a session is
off-box.
For the whole layout, a daemon on one machine with sessions and clients
elsewhere, start at [One daemon, many machines](topology.md).

A session's **backend** decides *where* its workspace and agent run. Every
backend exposes the same session surface — attach, preview, prompt delivery, the
live PTY stream — so the TUI, CLI, and daemon drive a containerised session much
like a local one. Tab admission follows what each kind needs: shell/process tabs
need a local PTY and process; an off-box session serves them too, in the
workspace, when its agent-server advertises a tab API; a VS Code tab on an
off-box session opens the editor running on the
session's host, rooted at the workspace and relayed through the agent-server
(code-server or openvscode-server must be installed there; af detects it and
never installs it). A metadata-only web tab spawns neither and can be added
to an off-box session (docker, ssh, sandbox, hook) when its target is an external
HTTPS URL, or a loopback address (including `--port`): the daemon's web-tab proxy
reaches the workspace's own `127.0.0.1:<port>` through the agent-server's port
relay over the session's existing connection, so the tab shows the dev server
running inside the sandbox, never a daemon-host port. Plain HTTP external URLs
cannot be framed by the HTTPS web UI. Admitted remote web tabs
can be closed, renamed, and reordered like local web tabs. A docs tab needs
nothing from the workspace — it edits a proposal in the daemon's own store —
so it is admitted on every backend.

| Backend | Where the agent runs | Selected with |
|---------|----------------------|---------------|
| `local` (default) | a git worktree + tmux on the daemon's own machine | nothing (the default), or `backend = "local"` |
| `docker` | a container on the daemon's Docker host | `backend = "docker"` + `docker.image` |
| `ssh` | a remote host over SSH | `backend = "ssh"` + `ssh.host` |
| `sandbox` | whatever the operator's own `sandbox.ssh` command reaches (free-form ssh: jump hosts, `ProxyCommand`, bastions) | `backend = "sandbox"` + global `sandbox.ssh` |
| `hook` | wherever your provisioner scripts put it | `backend = "hook"` (see [Hook backend](#hook-backend-bring-your-own-provisioner)) |

The operator-owned backend settings use `[docker]`, `[ssh]`, and `[sandbox]` in
global TOML. Their former flat spellings (`docker_mount_agent_credentials`,
`ssh_host_key_verification`, `sandbox_ssh`, `sandbox_binary`, and
`sandbox_push_credentials`) remain permanent aliases for
existing TOML and JSON. When both spellings are present, the grouped value wins,
including explicit `false` and empty-string values.

Select a backend per-repo in `.agent-factory/config.json`, or per-session on any
surface — each overrides the repo config for that one session:

- **CLI** — `af sessions create --backend <name>`; `af sessions backends` first if
  you want to see which values this repo can actually use.
- **TUI** — press `ctrl+r` while naming the new session and pick from the list.
  Its rows come from the daemon, so each one says whether *this* repo can use that
  backend; picking one it cannot names the config key to fix. Leaving the field
  alone (or choosing the **Default** row) keeps the default described below.
- **Web** — the backend select in the new-session modal, same list, same rule.

To make a backend **your** default, set
[`default_backend`](configuration.md): globally
(`af config set default_backend sandbox`) or for one project
(`af config set --project <path> default_backend local`). It is explicit only —
adding `hosts` or `sandbox.ssh` never sets it, and unset means local as before.
The daemon resolves every create the same way, highest first:

1. `--host` / `--backend` (including `--backend local`), or a picker choice;
2. the repo's checked-in `backend`, when its config sets one — the repo's
   isolation choice outranks your preference, and when it overrides a
   `default_backend` you set, the create (CLI) and the default row in the TUI
   and web pickers say so;
3. `default_backend`, from your personal project config, then the global one;
4. local.

A `default_backend` the project cannot use — an unknown name, `hook` with no
`remote_hooks`, `docker` with no `docker.image`, `sandbox` with no
`sandbox.ssh`, `ssh` with no `ssh.host` or `default_host` — fails the create
naming the key, never falls back to local. `af sessions backends` reports the
effective `default`, `default_source` (why it is the default) and
`default_note`; the TUI and web label the default row the same way.
`af sessions send-prompt --create` follows it; scheduled and watch tasks do
not (see [Tasks](tasks.md)). The setting takes effect once the daemon is
upgraded: an older daemon ignores it and keeps creating local sessions.

A host from your global [`hosts` list](configuration.md) is picked the same way and
places the session on that host over ssh: `af sessions create --host <name>` (or
`af sessions send-prompt --create --host <name>`, or `--host` on `af tasks add`), a
`host: <name>` row in the TUI's `ctrl+r` list and the web's backend select, and a
**Host** field in the task forms. Every surface refuses a name that is not in the
list with the same message, and lists an unusable host with the reason.

!!! note "`af agent-server` is a backend, not the web UI"
    The non-local backends work by running an **`af agent-server`** in the remote
    workspace — a headless, single-workspace process that a daemon dials and
    drives. It serves **no frontend**: opening its port in a browser gets you a
    404 telling you so. The **web UI is served by the daemon** — running `af`
    starts one on demand, then open <http://localhost:8443>. See
    [The web client](web.md).

---

## Docker backend

With `backend = "docker"`, a session runs entirely inside a container:

1. The daemon `docker run`s a container from your image, publishing an internal
   port on a random loopback host port.
2. It clones the repo (from the repo's `origin` remote) into `/workspace` in the
   container.
3. It copies the `af` binary into the container and starts an
   **`af agent-server`** there — a headless, single-workspace server over the
   same bearer-token HTTP/WS protocol the daemon speaks (plain HTTP, no TLS).
4. The daemon drives that in-container agent-server over `http://127.0.0.1:<port>` (a container-published loopback port).
   Attach, preview, prompts, and the live terminal stream all flow over that one
   authed connection.
5. On kill, the container is torn down (`docker rm -f`) — no leaked containers.

The container is **disposable**: durability lives in GitHub (the workspace is a
clone of `repo@origin`), not in the container filesystem — so archive pushes the
branch and reaps the container, and restore re-provisions a fresh container that
clones the branch back (see [Archive and restore](#archive-and-restore)).

### Configuration

```json
{
  "backend": "docker",
  "docker": {
    "image": "my-org/af-runtime:latest",
    "run_args": ["--memory", "4g", "-e", "MY_VAR=1"]
  }
}
```

| Key | Required | Description |
|-----|----------|-------------|
| `docker.image` | yes | The container image the session runs in (see requirements below). |
| `docker.run_args` | no | Extra arguments appended verbatim to `docker run` (mounts, env, resource limits). |

Letting a containerised agent authenticate is **not** a `docker` key — it is the
global-only, operator-owned `docker.mount_agent_credentials` grant. See
[Agent credentials in a container](#agent-credentials-in-a-container).

The Docker runtime does not copy the daemon's whole environment into the
container. Because repository config selects the image and its binaries, af
does not automatically grant that image the built-in agent, GitHub, proxy, or
CA variables used by local sessions. Only names explicitly listed in the
global `session_env_passthrough` setting cross this boundary. Docker receives
each as `-e NAME`, so the value does not appear in the docker command line.
On this default boundary the container-native `HOME` and `PATH` remain owned
by the image; the credential-mount grant below re-asserts both. An environment
added through `docker.run_args` still has to be built in or named in
`session_env_passthrough` before the agent pane may inherit it.

Treat each Docker pass-through name as a trust grant to the configured image,
and prefer an image pinned by digest. For example, a private GitHub Codex
session using environment-backed credentials may explicitly list
`GH_TOKEN` and `OPENAI_API_KEY`; that keeps clone, `gh`, HTTPS push, and Codex
authentication working after the operator has made that trust decision. If you
use stored credentials instead, mount only the relevant config or
credential-helper resources deliberately with `docker.run_args`, or set the
global `docker.mount_agent_credentials` grant (below); host paths and native
keyrings are not implicitly mounted into a container.

The global-only `[remote_env]` table (#8236) injects operator-chosen variables
into a docker session by the same name-only channel: each resolved name joins
the forwarded set as a bare `-e NAME`, and docker resolves the value in the
client's own environment — which the daemon overlays the injected pairs onto —
so no value ever reaches the `docker run` command line. That includes names
whose value lives only in the operator env file: they are absent from the
daemon's process environment, yet still arrive. See
[configuration.md → Session environment isolation](configuration.md#session-environment-isolation).

### Agent credentials in a container

Most agents authenticate from a **file in the daemon user's home** (an OAuth
token or an API key on disk), not from an environment variable — so the
default-deny env boundary above, on its own, leaves a containerised agent
unauthenticated.

The **operator** (not a repo) opts in by setting the global
`docker.mount_agent_credentials`:

```bash
af config set docker.mount_agent_credentials true
```

When it is on, a docker session bind-mounts **read-only** the credential file
for **that session's own agent** — and only that agent. The mapping is:

| The session's agent | Host file(s) mounted read-only → container path under `/root` |
|---------------------|---------------------------------------------------------------|
| claude | `~/.claude/.credentials.json` |
| codex | `~/.codex/auth.json` |
| gemini | `~/.gemini/{oauth_creds,gemini-credentials,google_accounts}.json` (whichever exist) |
| amp | `~/.local/share/amp/secrets.json` *(amp's stored API key; if you enabled amp's native keyring storage there is no file, so name `AMP_API_KEY` in `session_env_passthrough` instead)* |
| opencode | `~/.local/share/opencode/auth.json` |
| aider | *(none — authenticates via API-key env vars; name it in `session_env_passthrough`)* |
| devin | `~/.local/share/devin/credentials.toml` *(no effect unless your image also carries the devin CLI)* |

**Exactly one row applies per session** — the one for the session's resolved
agent. A codex session is never handed the Claude token, and vice versa (a docker
session's agent is fixed for its life). af resolves the file under the daemon
user's real home and mounts it only if it exists, so:

- **Minimum surface, per agent.** It mounts the credential **file, not the whole
  config directory**: an agent writes state and refreshes its token inside that
  directory at runtime, so a read-only whole-dir mount would break it, and some of
  those dirs reach **gigabytes** of history (`~/.codex`, `~/.local/share/opencode`).
  `~/.claude.json` is deliberately **not** mounted — it is the config/privacy blob
  (MCP server tokens, every project path and prompt history, account and machine
  ids), not the credential; `~/.claude/.credentials.json` is what authenticates.
- **Read-only.** The agent authenticates but cannot refresh or rewrite the host
  credential (a session-lifetime token still works; the disposable container
  discards its own writes on kill regardless).
- **SELinux-relabeled, on hosts that need it.** On a host running SELinux in
  **enforcing** mode — the Fedora, RHEL and CentOS default — the mount is
  `:ro,z` instead of plain `:ro`. Without the relabel the container still starts
  and only the *read* is denied, which surfaces as a session that is silently
  unauthenticated rather than as an error. `z` is the **shared** label rather
  than `Z`: every concurrent session running that agent mounts the same host
  file, and the private label would relabel it out from under the others. Note
  that on such a host this does relabel the credential file itself to
  `container_file_t`.

    af reads `/sys/fs/selinux/enforce` to decide. **Permissive** mode is treated
    as not needing it — SELinux logs the denial there rather than acting on it,
    so the read succeeds and your file is left untouched. A host switched to
    enforcing *while* sessions are running needs those sessions restarted to pick
    the label up.

    **The rule is: af relabels unless it can prove the relabel is unnecessary.**
    `z` is inert wherever SELinux is not enforcing, while skipping it on an
    enforcing host costs you a silently unauthenticated session — so the two
    directions are not worth treating alike, and every uncertain case resolves to
    relabeling. Concretely, af keeps the relabel when:

    - it cannot read the SELinux mode at all;
    - the Docker endpoint is **not local** (`DOCKER_HOST` / `DOCKER_CONTEXT`
      pointing off this machine). Docker resolves *and labels* a bind source on
      the daemon host, so this host's SELinux mode describes the wrong machine;
    - no enforce file is visible **but the kernel registers `selinuxfs`**. This is
      the af-in-a-container case: with the host's Docker socket mounted, af sees a
      local `unix://` endpoint, yet `selinuxfs` is usually not mounted inside a
      container — so an absent enforce file there means "af cannot see it", not
      "the machine has no SELinux". `/proc/filesystems` is kernel-global rather
      than namespaced, so it still describes the machine that will label the
      mount.

    One case af cannot see through: a `unix://` socket **forwarded to a different
    kernel** (`socat`, or a VM reached through a local path) is indistinguishable
    from a local daemon. Docker Desktop is the common instance and its VM does not
    enforce SELinux, so this is theoretical — but if you forward a socket to an
    enforcing host, set the mount mode yourself via `docker.run_args`.

    The **account** mount (below) takes the same decision, for the same reasons —
    af installs both mounts into the same container on the same engine, so they
    never disagree. One consequence to know about: an account path containing a
    `:` needs Docker's `--mount` form, which cannot carry a relabel, so af
    refuses that combination on a host that needs one. Move `AGENT_FACTORY_HOME`
    to a path without a colon.

!!! warning "A global, operator-owned grant — and a deliberate partial hole"
    `docker.mount_agent_credentials` is **global-only**: a repository selects the
    docker image, but only the **operator** decides whether that image may see
    their credentials. This is enforced by *source scoping*, not a trust gate —
    the key simply is not a repo key, so a cloned `.agent-factory/config.json`
    that sets it hits the standard "global setting, cannot be set per-repo" error
    (the same model as `session_env_passthrough`). Were it repo-settable, a cloned
    third-party repo could grant **itself** the operator's credentials by shipping
    `backend=docker` + its own image + this flag — which is exactly what the
    default-deny boundary (#2329) exists to prevent.

    When on, it **re-exposes one credential file to the configured image** — the
    named exception to the boundary, not a relaxation of it: everything else stays
    blocked, so containment is **partial by design**. Turn it on only for images
    you trust with read access to that agent's credential.

    **No classified environment name carries a non-operator value into the
    agent's exec, and no repo-chosen source picks a program on the way to it.**
    af classifies every environment name that can substitute for, relocate, or
    route the mounted credential — API keys and tokens, inline-config names
    like `OPENCODE_CONFIG_CONTENT`, config roots like `CODEX_HOME` and
    `OPENCODE_CONFIG_DIR`, endpoints and base URLs, proxies and CA bundles,
    `HOME`/`XDG_*`, `SHELL`, GitHub token and SSH-agent names, `GH_HOST`,
    `DBUS_SESSION_BUS_ADDRESS`, gpg's keyring and agent names, git's config
    roots and credential-answer programs (`GIT_CONFIG_*`, `GIT_SSH*`/
    `GIT_ASKPASS`/`SSH_ASKPASS`), git's TLS names (`GIT_SSL_*`,
    `GIT_PROXY_SSL_*`, `GIT_HTTP_PROXY_AUTHMETHOD`), editor/pager names,
    af's own state and tmux
    names (`AF_*`, `AGENT_FACTORY_*`, `TMUX*`), and the endpoint names an
    agent's own `.env` loader can restore after the boundary (gemini's
    `CODE_ASSIST_*` and `GOOGLE_*_BASE_URL`) — plus the program-choice name
    `PATH` and the loader names, derived from the consumers that read them:
    every name in glibc's `UNSECURE_ENVVARS` (the strip list ld.so applies
    to set-user-ID programs — `LD_PRELOAD`, `LD_LIBRARY_PATH`, `LD_AUDIT`,
    `GCONV_PATH`, `LOCPATH`, `NLSPATH`, `GLIBC_TUNABLES`, `LD_ORIGIN_PATH`,
    `LD_PROFILE`, `LD_DEBUG_OUTPUT`, `TMPDIR`, `TZDIR`, the resolver inputs,
    and the rest of the source list verbatim) and the environment-import
    names of the shells af invokes inside the container (`BASH_ENV`, `ENV`,
    `SHELLOPTS`, `BASHOPTS`, `PS4`, and every `BASH_FUNC_<name>%%` bash
    would import as a function definition), for every agent in the mount
    table above. The C-library half is glibc's own list — the libc af's
    dynamically linked binary and the provisioning programs load — so a
    musl image's own secure-mode names (e.g. `MUSL_LOCPATH`, which loads
    catalogs rather than code) are outside it. These boundaries enforce
    it:

    - At `docker run`: `docker.run_args` entries naming one are **refused**
      before the container starts — including `PATH`, `LD_PRELOAD`,
      `LD_LIBRARY_PATH`, and `LD_AUDIT`, which would otherwise let the repo
      choose the programs af's in-container steps run and the libraries
      they load (an audit module loaded by `LD_AUDIT` runs in-process in
      every dynamically linked program at startup, exactly as a preloaded
      library does). The rest of the derived set is refused on the same
      terms: a repo `GCONV_PATH` loads repo gconv modules into those
      programs, a repo `LOCPATH`/`NLSPATH` feeds them repo locale archives
      and message catalogs, a repo `LD_DEBUG_OUTPUT`/`LD_PROFILE` makes
      them write root-owned files, and on an image whose `/bin/sh` is bash a
      repo `BASH_FUNC_cat%%` or `SHELLOPTS` runs or traces repo code in the
      root (`--user 0:0`) provisioning shell — the two shell imports that
      survive root: bash never reads `BASH_ENV` when invoked as `sh`, and it
      ignores an inherited `PS4` at euid 0, so those two reach af's
      bash-as-bash and non-root invocations instead (an account shell tab, a
      session-user exec), plus `ENV`, which interactive shells source. Every
      credential-classified name the operator did not forward is defined
      **and empty** in the container environment — so the image's own `ENV`
      and a workspace loader that fills only unset names find it already set
      to nothing. The path-valued trust names keep that defined-empty shape
      only inside the container environment — the one hop `docker run` can
      dominate an image `ENV` at — `SSL_CERT_FILE` because rustls loads
      the empty value as a PATH and drops every platform root on it alone
      (OpenSSL only on the empty FILE+DIR pair), and
      `SSL_CERT_DIR` defended beside it for the older rustls that read
      `Some("")` the same way (current releases filter empty entries —
      the measurement and the version floor are below): af's own
      provisioning execs unset them for their children, and the agent's
      exec shim
      re-asserts each to a platform bundle location that exists (#7889).
      (Measured: gemini's workspace `.env` supplied
      `GEMINI_API_KEY` only when the name was unset; defined-and-empty
      survived the `.env`.) `HOME` and the `XDG_*` roots are re-asserted to
      the mount's real roots, `SHELL` to `/bin/sh`, `PATH` to the image's own
      `Config.Env` `PATH`, `GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM` to the
      locations git would consult under the boundary's own roots (an empty
      pin there is not neutral — it breaks `git config --global`), the
      program-selector names to working defaults — `GIT_SSH`/`GIT_SSH_COMMAND`
      to `ssh` (empty literally names `""` as the executable and every SSH
      transport fails), `GIT_ASKPASS`/`SSH_ASKPASS`/`EDITOR`/`VISUAL` to
      `/bin/false` (a program that fails every call — git then falls back
      to the tty prompt as it does for an unset askpass, but no
      repository-supplied binary ever answers one), and
      `PAGER` to `/bin/cat` — and, for
      gemini, whose `.env` loader fills only unset names but treats a
      defined-empty endpoint as real — `CODE_ASSIST_ENDPOINT` and the
      bundled-transport read `GOOGLE_CLOUD_UNIVERSE_DOMAIN` (which
      becomes the telemetry dial host) to their first-party defaults,
      alongside the other `??`-family reads the artifact measures —
      so tmux's `default-shell -c` chain, af's own execs, the agent's
      bare executable, and the agent's endpoint choice all resolve
      through first-party values, never a repo-added one.
      The names an agent's own dotenv loader can fill are pinned for the
      same reason the endpoint names are: gemini walks up from the
      workspace applying `<dir>/.gemini/.env` and `<dir>/.env`
      fill-if-unset, so a checked-in file claims any name af leaves
      unset. af pins each class defined-and-empty where the measured
      read is falsy-safe, and a class counts as pinned only when **every
      name the agent's read consults** is pinned — a chain
      `A || B || default` leaves `A` free for the `.env` to claim if only
      `B` is held. The CA-bundle spellings are falsy-safe for their
      measured readers — node ignores `NODE_EXTRA_CA_CERTS` empty,
      requests falls through `REQUESTS_CA_BUNDLE=''` to
      `CURL_CA_BUNDLE`, curl falls from `CURL_CA_BUNDLE=''` to its
      compiled CAfile, codex treats `CODEX_CA_CERTIFICATE=''` as unset,
      grpc-js skips `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=''` — so they keep
      the plain defined-empty pin. `SSL_CERT_FILE` is the measured
      path-valued name — rustls-native-certs reads its empty value as a
      path and loses every platform root on it alone; OpenSSL's empty
      FILE slot loads zero CAs into the store yet `openssl verify` still
      resolves a real root through the default hashed DIR, so OpenSSL's
      loss needs the empty FILE+DIR pair — the state both pins hold until
      they resolve (#7922). `SSL_CERT_DIR` is
      resolved defensively beside it: an empty hashed dir is falsy-safe
      for current readers — OpenSSL tolerates it and rustls-native-certs
      ≥ 0.8.4 filters empty entries — but older rustls read `Some("")`
      the same path-valued way, so the pair resolves together rather
      than rely on every build shipping the filtered version (#7889).
      Both names stay claimed in the container environment but resolve
      to a real bundle at the exec boundary below.
      **The claimed set is the checked artifact, not this list.** The
      measured reads — every `process.env` read in
      `@google/gemini-cli@0.42.0`, the CLI's own source and the libraries
      it bundles, which a source-tree measurement of the CLI alone misses
      — live in `internal/sessionenv/gemini_bundle_env.go`, classified
      per path and pinned by test. Illustrative links: the auth source is
      `CLOUD_SHELL === "true" || GEMINI_CLI_USE_COMPUTE_ADC === "true"`
      (each compare fails on empty, so the default source stands), the
      grpc-js proxy chain is `grpc_proxy || https_proxy || http_proxy`
      with `no_grpc_proxy || no_proxy` as the bypass and
      `GRPC_DEFAULT_SSL_ROOTS_FILE_PATH` feeding the transport's
      `createSecureContext`, the metadata endpoint is
      `GCE_METADATA_IP || GCE_METADATA_HOST || HOST_ADDRESS` (empty is
      falsy on either env link and falls back to `HOST_ADDRESS`,
      gcp-metadata's compiled constant `169.254.169.254` — a module
      constant, not an env read, so there is no third link to pin), the
      credential file is
      `GOOGLE_APPLICATION_CREDENTIALS || google_application_credentials`,
      the project is the four-link `GCLOUD_PROJECT || GOOGLE_CLOUD_PROJECT
      || gcloud_project || google_cloud_project`, and the git
      environment-config names `GIT_CONFIG_COUNT` and
      `GIT_CONFIG_PARAMETERS` (git parses `""` as count 0 — making every
      indexed `GIT_CONFIG_KEY_*`/`GIT_CONFIG_VALUE_*` pair inert — and as
      zero `-c` pairs). git's own TLS names are classified as a group
      (#7891) — the names git 2.43 actually reads (`GIT_SSL_NO_VERIFY`,
      `GIT_SSL_CAINFO`, `GIT_SSL_CAPATH`, `GIT_SSL_CERT`, `GIT_SSL_KEY`,
      `GIT_SSL_CERT_TYPE`, `GIT_SSL_KEY_TYPE`,
      `GIT_SSL_CERT_PASSWORD_PROTECTED`, `GIT_SSL_VERSION`,
      `GIT_SSL_CIPHER_LIST`, the `GIT_PROXY_SSL_*` twins,
      `GIT_HTTP_PROXY_AUTHMETHOD`, and `GIT_TEMPLATE_DIR`) are never
      pinned and never resolved: `GIT_SSL_NO_VERIFY=` itself disables
      verification (git reads it by getenv, so `=0` disables too), an env
      `GIT_SSL_CAINFO` outranks a config-file CA the operator forwarded,
      and a resolved bundle widens a dir-only forward — so the only safe
      spelling is absent. The provisioning preamble's `env -i` wall drops
      each one an image or `docker.run_args` could set (below), and every
      filtered hop simply drops them — while a name the operator forwards
      with a host value reaches git verbatim. The agent's own git in the pane keeps master's
      pins and config writes (safe.directory, identity) unchanged — the
      lockdown scopes to af's own git only, and the residual there is
      #7528: af's credential helper is persisted into the clone's
      `.git/config`, so the agent's own git carries af's credential too;
      closing that is its own issue. Every pinned or re-asserted name is
      one the agent-server's
      exec filter admits, so the boundary survives the hop to the agent
      process itself.

      On an **account-scoped** gemini session the same classified names are
      keep-if-set rather than refused: an operator forward through
      `session_env_passthrough` keeps its value, and anything the operator
      did not forward is discarded — pinned defined-and-empty at the pane
      and dropped at the exec filter — so a workspace `.env`, an image
      `ENV`, or a remote login environment cannot claim the proxy, trust
      roots, credential or project of a credential-bearing request.
      `docs/usage-limits.md` names each discarded value (the project/quota
      chain and lowercase twins, the proxy spellings, the trust-root paths,
      `CLOUDSDK_CONFIG`, the metadata endpoints, the executable-credential
      gate, the telemetry auth selector) and the remedy for every one is
      the same: name it in `session_env_passthrough`.
    - In af's own `docker exec` steps: every one names `/bin/sh` by absolute
      path, so the container's `PATH` — whatever it is — cannot hand af a
      repo-written `sh` to intercept the agent-server launch. Commands
      *inside* those scripts (`git`, `cat`, `chmod`) resolve through the
      `PATH` re-asserted above — the image's own binaries. Each script also
      re-execs itself under an ALLOWLISTED environment — `env -i` with only
      the names af keeps — because provisioning execs inherit the raw
      container env and a per-name denylist can never be complete (#8014
      N6: git 2.43 release builds honor `GIT_TEST_FSMONITOR` as the
      `core.fsmonitor` hook the moment they read the index, and the
      `OPENSSL_*`/`SSLKEYLOGFILE`/`KRB5_*`/`CURL_HOME` names af's git loads
      are library-read, outside git's own variable list). What survives
      the wall: `PATH` and `HOME` verbatim; af's own pins — `LC_ALL`,
      `GIT_TERMINAL_PROMPT`, the SSH-transport/askpass selector defaults
      (`GIT_SSH`/`GIT_SSH_COMMAND` → `ssh`, `GIT_ASKPASS`/`SSH_ASKPASS` →
      `/bin/false`, emitted only while the pair carries no operator claim
      — a claimed member passes through and the unclaimed siblings are
      simply absent, so no image value outranks the claim); every `-e`
      entry af itself emits for the container — the defined-empty `NAME=`
      pins and blanks (the falsy-safe pins, the account loader's blanks,
      the `GIT_CONFIG_COUNT=` neutralizer, the
      `GIT_CONFIG_KEY_*`/`GIT_CONFIG_VALUE_*` pair blanks a forwarded
      count needs — literal `NAME=` args, so no ambient spelling rides
      them in) and the nonempty `NAME=value` emissions (the loader's
      synthesized twins, the re-asserts, the af-git markers — ambient
      passes, since a `docker -e` dominates the image's `ENV` and every
      af-emitted name is refused to `docker.run_args` or appended after
      it last-wins, ambient *is* af's value); and every name the operator
      forwarded through `session_env_passthrough` with a host value.
      Everything else is absent for af's children: the
      program/directory/proxy selectors (`GIT_EXEC_PATH`, `GIT_DIR`,
      `GIT_COMMON_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`,
      `GIT_OBJECT_DIRECTORY`, `GIT_ALTERNATE_OBJECT_DIRECTORIES`,
      `GIT_QUARANTINE_PATH`, `GIT_PROXY_COMMAND`), the file-write sinks
      (every path-valued `GIT_TRACE*`/`GIT_TRACE2*` name and
      `GIT_REDIRECT_STDIN`/`GIT_REDIRECT_STDOUT`/`GIT_REDIRECT_STDERR` —
      a repo `-e GIT_TRACE_PACKET=/af-account/x` would otherwise plant a
      file as the owner of the account mount), the whole `GIT_TEST_*`
      class, the git TLS/env names no defined or resolved value is safe
      for, the indexed `GIT_CONFIG_*` machinery, the image's proxy
      names, and the library-read family — all dropped unless the
      operator forwards them (the `SSL_CERT_FILE`/`SSL_CERT_DIR` pair is
      the one deliberate exception, documented below). That shift changes what the
      image and the repository can hand af's provisioning git, class
      by class (#8017 N13):

      - Every `docker exec` step now runs `env -i`, so the image must
        ship an `env` binary (coreutils or busybox); without one every
        provisioning step fails before git runs.
      - `LC_ALL=C` is pinned, not ambient — an image locale no longer
        applies to af's git.
      - On the account path, an image `ENV` `GH_TOKEN`/`GITHUB_TOKEN`
        or `SSH_AUTH_SOCK` no longer reaches the provisioning clone —
        private and agent-socket clones that relied on the image's
        environment fail until the operator forwards the name through
        `session_env_passthrough`, and for the socket mounts it at the
        host value's path (`-v "$SSH_AUTH_SOCK:$SSH_AUTH_SOCK"`), since
        nothing rewrites the value the operator set.
      - `LD_LIBRARY_PATH` and `KRB5CCNAME` drop on both paths —
        `docker.run_args -e` can still carry them into the container,
        but the wall strips them from af's git — so an image or repo
        library path or credential cache no longer applies. The remedy
        is the same: forward the name and mount the library or cache
        at the host value's path.
      - On the account path, an image `GIT_SSH_COMMAND` (for example
        `-i deploykey`) no longer reaches the agent-server's own fetch
        or archive push — the selector pins `ssh` unless the operator
        forwards `GIT_SSH_COMMAND`/`GIT_SSH` through
        `session_env_passthrough` with a host value, and
        `afGitScopedEnvironment` keeps that forwarded value verbatim for
        every git af itself runs in the container. For a deploy key:
        forward `GIT_SSH_COMMAND` set to e.g. `ssh -i /keys/deploy` and
        mount the key into the container at that same path with
        `docker.run_args -v` (`ssh.identity_file` only feeds the remote
        SSH runtime's login key — nothing hands it to git inside a
        docker container).
      - An image `ENV` proxy (`ENV HTTPS_PROXY=…`) no longer reaches
        af's provisioning git, nor the agent-server's own fetch and
        archive push — only a `session_env_passthrough` forward with a
        host value does. A forwarded spelling also sets its case twin
        (`HTTPS_PROXY` ↔ `https_proxy`) to the operator's value for af's
        own git, so an image twin cannot outrank it.
      - A value set with `docker.run_args -e` (a proxy, a token, a
        trace or library variable) no longer reaches the agent-server's
        own fetch and archive push either, matching the provisioning
        clone: a repository can choose `run_args`, so only a
        `session_env_passthrough` forward with a host value counts. Set
        a proxy for af's git that way, not through `run_args`. The
        agent's panes still see the `run_args` value.

      The agent's panes still receive the image's environment
      verbatim. The scripts
      then point af's OWN git at config files af created and nothing
      else: `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL` at a file af
      creates fresh in the session home (only safe.directory written into
      it), `GIT_CONFIG_SYSTEM`/`XDG_CONFIG_HOME` dropped, and `git clone
      --template=` so no image template writes into the clone's
      `.git/config` (the flag stays off once the operator forwards
      `GIT_TEMPLATE_DIR`, and plain-docker and SSH clones keep the
      unflagged argv — only the unclaimed credential boundary suppresses
      templates); an `AF_GIT_CONFIG` marker env carries the same roots
      to the agent-server's own fetch/push/worktree git, plus an
      `AF_GIT_FORWARDED` marker listing the bare names the operator
      forwarded WITH a host value. Af's git admits a name only through
      that set or a short allowlist — `PATH`, `HOME` and the
      `GIT_AUTHOR_*`/`GIT_COMMITTER_*` identity for the archive snapshot
      commit — the same rule as the provisioning wall (#8193). So a
      claimed-but-hostless passthrough entry cannot deliver the image's
      own `GIT_SSL_NO_VERIFY`, `GIT_TRACE*`/`GIT_CURL_VERBOSE` sinks,
      `GIT_ALLOW_PROTOCOL`, `LD_PRELOAD`/`LD_LIBRARY_PATH`,
      `OPENSSL_*`/`SSLKEYLOGFILE` or `KRB5_*` to the credentialed fetch
      and push; af-blanked `-e NAME=` entries are
      admitted by their bare name (the empty value is af's, not the
      image's), and a `GIT_CONFIG_COUNT` whose required pairs did not
      all arrive usable is neutralized empty after the filter, the same
      pin the container boundary installs. The agent-server's own git
      runs the same selector rule the preamble installs — a forwarded
      selector keeps the operator's value, an unclaimed member is
      dropped, and an unclaimed pair takes af's `ssh`/`/bin/false`
      defaults — so the agent-server's own pre-agent `fetch origin`
      never execs an image's `GIT_SSH_COMMAND` either (#8002 N1), and
      `GIT_SSH_VARIANT` drops unclaimed beside them. The exec-class
      program selectors `GIT_EXEC_PATH` (the directory git resolves
      every helper — ssh, `git-remote-https`, `git-upload-pack` — from
      first) and `GIT_PROXY_COMMAND` (exec'd verbatim as the connect
      proxy for `git://` origins) ride the same claimed-but-hostless
      drop: an image `ENV` value for either never reaches af's
      credentialed git, and an operator who genuinely needs a custom
      helper directory or connect proxy forwards the name with a host
      value (the same `AF_GIT_FORWARDED` exemption the trust and
      selector families use) — matching the preamble's treatment of
      both names. The route-name exemptions are
      per-slot: forwarding `GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM`/
      `GIT_CONFIG_NOSYSTEM`/`XDG_CONFIG_HOME` with a host value exempts
      only that slot — the other slots stay af's, and claiming every
      slot lifts the CONFIG lockdown while the marker still rides (it is
      what scopes the selectors, #8002 N1). Two claim details follow from git's
      own resolution: on the account path an XDG-only claim redirects
      `GIT_CONFIG_GLOBAL` at `$XDG_CONFIG_HOME/git/config` (a
      `GIT_CONFIG_GLOBAL` export replaces the XDG global too, so af's own
      file would shadow the claim — the redirect still suppresses the
      image's `~/.gitconfig`); on the credential-mount path the
      `XDG_CONFIG_HOME` forward can never deliver — af re-asserts it to
      the session home after run_args — so the name is dropped from the
      claim set and `AF_GIT_FORWARDED` entirely, and the XDG slot stays
      af's unconditionally (a claim there would redirect into the
      image-controlled home). The
      provisioning `safe.directory` write targets `$GIT_CONFIG_GLOBAL`
      after the preamble resolves it — af's file, the claimed XDG file,
      or the operator's forwarded global — with its directory created
      when absent and the write best-effort since a claimed file may be
      read-only or unmounted — plus the agent's own resolved global,
      which `agentGitConfigFile` follows through the same claim and whose
      write takes the same shape when the global slot is claimed — while
      the lockdown stays active, a defined-empty `GIT_CONFIG_GLOBAL`
      leaves the agent's git with no global file to mark, so that half is
      skipped with a warning rather than naming a file the agent ignores
      (claiming every route slot lifts the lockdown whole, so
      `agentGitConfigFile` is never called and the original `--global`
      write runs against the empty path instead, with no warning).
      An operator-FORWARDED trust name is
      not a pin and always passes the wall — the clone needs that CA to
      reach a private-CA remote — and it wins over whatever the image
      set. The `SSL_CERT_FILE`/`SSL_CERT_DIR` pair keeps master's
      ambient rule, documented here exactly (#8017 N9): before the
      re-exec, a member whose sibling is empty or absent is unset; a
      name still defined after that guard passes the wall with its
      ambient value verbatim. So on the account path an image `ENV`
      `SSL_CERT_FILE`/`SSL_CERT_DIR` pair — or a member beside a
      forwarded sibling — still reaches af's git, by design: an image
      trust root is free power the image already has (it can rewrite
      its own CA store), and dropping it would break corporate-CA
      images whose bundle exists only inside the image — a remedy
      `session_env_passthrough` cannot provide, since it forwards a
      HOST value. On credential-mount af's own `-e NAME=` blanks leave
      each sibling empty, so both are unset there; an unpaired image
      member is unset the same way. What never rides in is a defined-
      empty LITERAL `NAME=` arg — af's own blank pins stay excluded
      from the emission leg since a defined-empty CA path is a broken
      store to openssl rather than an absence. When both names are
      unset openssl reads its compiled platform store, so the image's
      own CAs keep working — and an operator-forwarded CA must sit at
      the host value's path, since nothing rewrites it.
      The container `sh -c` execs af runs WITHOUT this preamble are inert
      by content — each is an af-composed probe or bookkeeping script that
      spawns no TLS-reading child (#7895): the account and session-user
      `id` probe and `mkdir`/`chown` step strings, the skipped-mount
      writability probe, and the mountinfo reads in
      `backend_docker_account*.go`; the staged-payload `test`/`wc -c`
      check and the write-target mountinfo read in
      `backend_docker_staging.go`, plus that file's throwaway
      `docker run --entrypoint /bin/sh` destination probe (a run, not an
      exec, on a container af never provisions); and the banner-poll
      `cat`/`kill -0` loop in `backend_docker_agentserver.go`. The one
      bypassing exec that is not inert is the detached `af agent-server`
      launch — the child it spawns IS the agent-server, which re-resolves
      its pins at its own startup (next bullet).
    - At the exec itself: the pins also reach the in-container agent-server,
      whose pane launch re-asserts each one **immediately
      before the agent execs** — after tmux's shell hop or a tmux config file
      could have re-set one — defined-and-empty for the falsy-safe classes,
      or to the first existing platform trust-store path for
      `SSL_CERT_FILE`/`SSL_CERT_DIR` — except beside a forwarded sibling,
      where the pinned slot keeps its defined-empty claim for the reason
      above (#7889). The presence-read git names
      are dropped there instead — no defined spelling neutralizes them —
      unless the operator forwarded one (#7891); the agent-server re-runs
      the pin resolve at startup, gated on exactly the names it received
      as `--session-env-empty` — a session carrying no credential pins
      emits none and its other env stays byte-identical (#7895) — while
      the git-name drop is the spawned-command env filter rather than
      that call, so its non-pane children
      (hooks, helpers) never inherit an image's trust claim either.
    - On tmux: every tmux invocation the agent-server runs carries
      `-f /dev/null`, so the image's `/etc/tmux.conf` or a `~/.tmux.conf`
      cannot pick `default-shell`, run hooks, or write session environment
      either. The one residual is an internal fallback that spawns tmux via
      `systemd-run --scope` without `-f`; it cannot run inside a container —
      its marker variable is filtered out and the cgroup namespace is
      private — so it is listed, not relied on.

    Two name sets are handled differently from the pins:

    - **Pane-boundary names are refused, blanked at `docker run`, and never
      pinned at the exec shim.** `AF_SESSION`, `AF_SESSION_GEN`, `AF_HOME`,
      `AF_INSTANCE_ID`, `AF_TESTGUARD_RUN`, `TMUX`, and `TMUX_PANE` are
      stamped by af and by tmux at the pane boundary — a defined-empty pin
      would be re-asserted at the exec shim AFTER tmux installed the real
      values, erasing the session-membership markers the reaper attributes
      children by and the pane identity in-pane tools read (`--self`,
      Claude Code's tmux detection). They are refused to `docker.run_args`
      like every classified name — a repo value would falsify membership —
      and instead blanked defined-and-empty at `docker run`, after
      `run_args`: the container environment is what every `docker exec`
      child af starts inherits (the agent-server, the provisioning steps),
      so an image `ENV AF_SESSION_GEN` or `TMUX` cannot forge a session
      marker or pane identity outside the pane. **The blanking runs on
      every docker session** — account, credential-mount, and plain alike —
      because an exec child's container environment does not depend on
      which grant the session carries, so a `session_env_passthrough`
      entry naming any of the seven is refused with an explicit error
      rather than silently overridden by the blank. The in-pane agent
      still gets the real values — tmux stamps them per pane over the
      blanked baseline — and a defined-empty `TMUX` is safe because tmux
      itself treats an empty value as unset (measured on tmux 3.4 and
      3.2a), so the baseline cannot trip the nested-session presence
      check.
    - **Selector precedence groups are claimed as groups.** Forwarding any
      member of `GIT_SSH`/`GIT_SSH_COMMAND`, `GIT_ASKPASS`/`SSH_ASKPASS`, or
      `EDITOR`/`VISUAL` through `session_env_passthrough` — when that member
      is set in the daemon environment — exempts the whole group from the
      re-assert, and the unforwarded member is reseated to the operator's
      forwarded value **in the sibling's own grammar**: `GIT_SSH` is a
      program path while `GIT_SSH_COMMAND` is a shell command line, so the
      path is shell-quoted on its way into the command slot, and a command
      line that cannot be expressed as a path leaves `GIT_SSH` at af's
      `ssh` default. A re-asserted sibling would sit ahead in precedence
      and silently win, while an image-supplied sibling would route around
      the operator's program — and a forwarded-but-unset member claims
      nothing, so its sibling keeps the working re-assert. The same shape
      as the proxy case pairs (`HTTP/HTTPS/ALL/NO_PROXY`, either case),
      where the unforwarded twin is set to the forwarded spelling's value
      because a defined-empty twin would cancel it in clients that read
      both.

    The operator's escape hatch is unchanged: names listed in the global
    `session_env_passthrough` keep their forwarded value and are never blanked
    or refused for the operator's own use — except the pane-boundary names
    above, refused with the explicit error described there.

    **Migration.** If a working setup legitimately carried one of these names —
    a corporate `HTTPS_PROXY`, a private CA bundle, a private-cloud
    `OPENAI_BASE_URL` — af now overrides it and logs a **WARNING once per
    session** naming each overridden variable (names only, never values),
    whether it was pinned empty or re-asserted to a safe value — an image
    `EDITOR=vim` becoming `/bin/false` is named, not silent. The warning
    fires the moment the container exists — before the clone, git, and
    agent-server steps that an overridden name could break — so a session
    whose provisioning fails on a blanked proxy or CA still logs the
    remedy. The image side is read off the image the container actually
    runs — resolved after `docker run` — not the configured tag's pre-run
    metadata, which may name a different image than the one that just
    pulled; if it cannot be inspected, the warning says so and covers
    `docker.run_args` names only. A repo-set `docker.run_args` entry for
    one is refused outright with the same remedy in the error. The
    unconditionally session-shaped names (the mount's `HOME`, the `XDG_*`
    roots, `SHELL`, and `PATH` — which re-asserts the image's own value)
    are part of the mount contract itself and not warned.

    One caveat on the git config roots: `GIT_CONFIG_GLOBAL` points git at
    `<session home>/.gitconfig`, which also makes git skip its
    `$XDG_CONFIG_HOME/git/config` fallback — and `/etc/gitconfig` is where
    a `prefix=/usr` git reads, not necessarily where a `prefix=/usr/local`
    or `brew`-installed git reads, so an image's own git configuration may
    be ignored on this path.

    **What still trusts the image and the repo.** The pins cover the
    *environment boundary only*, and only the classified names. The repo chose
    the image, so the following hops remain trusted:

    - **The image's own binaries, libraries, CA store, and system files** —
      the agent's own code and anything it loads can read the mounted file
      directly or redirect where its contents are sent. This includes the
      image's `Config.Env` `PATH` (which af re-asserts as the container's
      `PATH`) and any loader names the image configures — every
      `LD_PRELOAD`/`LD_LIBRARY_PATH`/`LD_AUDIT`/`GCONV_PATH`/`BASH_ENV` the
      image sets is refused to `docker.run_args` but left at the image's own
      value, because an image can already ship any binary or library it
      wants on those paths.
    - **Workspace configuration, which is file content, not environment** —
      an `opencode.json`, a `.claude/` or `.gemini/` settings file (a
      `settings.json` `env` block included), or a loader that force-loads
      rather than fill-if-unset can configure where the agent sends what it
      read; af does not audit them, and not every agent's config surface has
      been measured.
    - **af-answered folder-trust prompts.** af answers the folder/workspace
      trust prompts Claude, Codex, and Gemini ask before treating a
      directory's own settings as authoritative — the workspace is told
      trusted, so anything those settings then do is inside the same
      image/repo trust this grant already requires. In a git worktree,
      Claude Code 2.1.341 and later ask about the whole repository, and
      af's yes there trusts the repository and everything added to it
      later, which Claude Code remembers.
    - **Env names the classification does not cover.** A name that neither
      substitutes, relocates, nor routes the credential is allowed through;
      the per-agent reachable surface is pinned by test, but a name an agent
      adds upstream is discovered on review, not by construction. For
      gemini the completeness claim is a checked artifact rather than this
      paragraph: `internal/sessionenv/gemini_bundle_env.go` records every
      environment read measured in `@google/gemini-cli@0.42.0`, the CLI's
      own source and the library code it bundles (`@grpc/grpc-js`,
      `google-auth-library`, `gcp-metadata`, `googleapis-common`,
      `@google-cloud/logging`), each classified on both defended paths or
      waived with a one-line reason — a read that appears or disappears
      with a CLI version is a reviewed edit there, pinned by test.
      `GIT_CONFIG` alone stays unpinned because git reads a defined-empty
      value as a real config file path and `git config` would break, so it
      is documented instead — a loader can still claim it. For an
      operator-forwarded `GIT_CONFIG_COUNT`, the indexed pairs it activates
      are refused to `docker.run_args` (`GIT_CONFIG_KEY_*`/`GIT_CONFIG_VALUE_*`
      are never the repository's to supply) — the operator's own pairs ride
      `session_env_passthrough`; the image's `Config.Env` pairs remain a
      repo source the environment boundary cannot enumerate, part of the
      image trust above.
    - **`GIT_CONFIG_COUNT` is whole.** Git treats the count as
      authoritative and fails fatally when the `GIT_CONFIG_KEY_n` /
      `GIT_CONFIG_VALUE_n` pairs it names are not present, so a forward
      that delivers a live count without its pairs breaks every `git`
      invocation in the session — including af's own provisioning
      `git config`. af therefore checks the count's completeness where
      the environment is handed to the session — the only place the
      count's value is known, since it lives in the tmux server's
      environment at pane spawn or the daemon's environment a bare
      `-e` resolves against — and a half-forward is neutralized on
      every docker session's `-e` assembly, account or not: af pins
      the count defined-empty (git reads it as 0, the same shape an
      unforwarded count takes) and warns naming the missing indices.
      A defined-but-empty `GIT_CONFIG_KEY_n` counts as missing: git
      fails it with `empty config key` exactly as it fails an absent
      one, while a defined-empty `GIT_CONFIG_VALUE_n` is a legal empty
      value. The remedy is to also forward the indexed pair names
      through `session_env_passthrough`.
    - **ssh's user config follows the passwd home, not `$HOME`.** OpenSSH
      reads `~/.ssh/config` from the account's `getpwuid` home directory,
      so af's `HOME` re-assertion does not move it — the image controls
      that file, which is already inside the image trust this grant
      requires, **unless** the image user's passwd home is the workspace
      itself, in which case a repo-committed `.ssh/config` applies to
      every ssh the session runs.

    Turn the grant on only for images and repositories you trust to that
    degree; the credential is what they get.

### Image requirements (bring-your-own image)

There is **no `af`-published image**: you bring your own (Sachin-locked
decision). The `af` binary is copied in for you at session start, so your image
only needs the workspace tooling:

- **`git`** — to clone the workspace.
- **`tmux`** — the in-container agent-server drives the agent through tmux.
- **`sh`** and **`sleep`** — the container is kept alive with `sleep`, and setup
  runs through `sh`.
- **`dd`** — used to stream the live PTY (present in both busybox and coreutils).
- **`cat`** — reads the agent-server's startup banner, and, for an
  account-scoped session, the container's own `/proc/1/mountinfo` when af
  verifies the account boundary (#3598). On a credential-mount session it
  is also the re-asserted `PAGER` (as `/bin/cat`).
- **`false`** — on a credential-mount or account-scoped session, `/bin/false`
  is the value af uses for the askpass selectors (`GIT_ASKPASS`,
  `SSH_ASKPASS`); on a credential-mount session it is also the `EDITOR`/
  `VISUAL` re-assert. Both `false` and `cat` degrade gracefully if absent:
  git reports the program missing rather than silently running anything else.
- **`env`** — on a credential-mount or account-scoped session, the
  provisioning scripts that run through `execSh`/`execSessionSh`
  re-exec under `env -i` (`trustPathUnpinnedScript`) so af's
  provisioning git runs under an af-owned environment (above); an image
  without `env` fails those steps (workspace setup, the root-run `chmod`
  prep, git clone/fetch/checkout) before git runs. The other
  provisioning `docker exec`s — the `id` probe, mkdir/chown prep,
  mount-table reads, write checks, banner poll — bypass the wall and run
  without `env`. A plain session (no `--account`, no credential mount)
  bypasses the wall too (`trustPathUnpinnedScript` returns the script
  unchanged when both `credentialMounts` and `spec.Account.Dir` are
  empty), so `env` is not required there.
- **`stat`**, **`mkdir`**, **`chown`**, **`find`** and **`id`** — af probes the container's
  default user and prepares a writable HOME and `/workspace` for that uid, so a
  BYO image that sets a non-root `USER` directive (a common hardening practice)
  provisions the same way a root-default image does. An account-scoped session
  probes the **mounted account**'s owner; a session with no `--account` probes
  the **image**'s default `USER` (`id -u`/`id -g`), and af chowns HOME and
  `/workspace` to that uid as root before provisioning as that user. `stat` is
  account-only (it reads the mounted directory's owner); `id` runs on every
  non-account session, and `mkdir`/`chown` run on an account session or when
  the probe finds a non-root default user — a root-default image on a
  non-account session skips the chown entirely, so a host directory
  bind-mounted at `/root` or `/workspace` is never re-owned and a HOME set via
  `run_args` stays in effect. Before chowning, af reads the container's own mount table
  (`/proc/self/mountinfo`, via `cat`, `cd` and `pwd -P`) and never lets the
  recursive chown cross into **any** mount point at or under HOME — however it
  was created (`-v`, `--mount`, `--volumes-from`, `--tmpfs`, an image `VOLUME`,
  an agent-credential mount) — so it neither re-owns the operator's host files
  (a read-write bind) nor EROFS-aborts on a read-only one. `find` walks HOME with
  that prune list when there is at least one such mount; with none it is a plain
  `chown -R -h`. Only a directory whose containing mount is the container's own root filesystem is chowned: if HOME or `/workspace` is itself a mount, or lives beneath one (a host bind, a volume, a tmpfs, or a symlinked HOME that resolves into one), af never chowns or creates through it — the mount table cannot say what backs a mount, and a docker "volume" can itself be bind-backed through local-driver options, so no mount-kind carve-out is safe. What happens next depends on the session kind: a non-account session warns that it skipped the chown and proceeds, exactly as it always has; an account session probes the mounted directory for writability as the session's own user — a `test -w`/`test -x` shell builtin, run after the permitted rootfs chowns so a just-re-owned ancestor is already traversable — warns and proceeds when it is writable, and otherwise refuses provisioning with an error naming the container mount and a remedy fitted to where the mount came from: for a host bind, chown the host directory to that user or drop the bind from `docker.run_args`; for a named or image volume, chown the volume's content or fix ownership in the image; or drop the mount — rather than surfacing later as the clone's bare "Permission denied". If the
  mount table cannot be read or understood, provisioning fails with an error
  naming it rather than chowning blind. `chown` runs with `-h` in either form so a symlink the image ships under `/root`
  is re-owned itself, not its target outside HOME. On an account session af
  additionally refuses `docker.run_args` entries for `PATH` and `SHELL`,
  and for every name that makes ld.so, libc, or a shell af invokes inside
  the container load or run code — the glibc `UNSECURE_ENVVARS` list
  (`LD_PRELOAD`/`LD_LIBRARY_PATH`/`LD_AUDIT`, `GCONV_PATH`, `LOCPATH`,
  `NLSPATH`, `GLIBC_TUNABLES`, `LD_ORIGIN_PATH`, `LD_PROFILE`,
  `LD_DEBUG_OUTPUT`, and the rest of the source list verbatim) plus the
  shells' environment-import names (`BASH_ENV`, `ENV`, `SHELLOPTS`,
  `BASHOPTS`, `PS4`, and any `BASH_FUNC_<name>%%`) — and for the
  program-entry selectors the agent's own git and tools run, not af's
  provisioning clone (`GIT_SSH`/`GIT_SSH_COMMAND`/`GIT_ASKPASS`/
  `SSH_ASKPASS` — git's transport and askpass programs the agent's own
  git execs, while af's provisioning git sits behind its `env -i` wall
  and sees only the pinned default or an operator-forwarded value;
  `EDITOR`/`VISUAL`/`PAGER` — the editor and pager the agent's own
  tools and git spawn, which af's provisioning git never opens or
  pages — so a repo-chosen value runs repository code inside the
  container as the owner of `/af-account` when the agent's own git or
  tools run it) and for the shared-credential names whose own consumers
  carry an identity for tools af or the agent runs (`GH_TOKEN`/
  `GITHUB_TOKEN` — the token af's own provisioning git reads for its
  github.com clone helper and its GitHub Enterprise Cloud (`.ghe.com`)
  helper; `GH_ENTERPRISE_TOKEN`/`GITHUB_ENTERPRISE_TOKEN` — the token
  af's own provisioning git reads for its GH_HOST-configured Enterprise
  Server clone helper; `SSH_AUTH_SOCK` — the ssh-agent socket both
  the provisioning transport and the agent's ssh authenticate through;
  `SSH_AGENT_PID` — the pid half of the pair, agent-side metadata the
  agent's own ssh tooling reads alongside the socket, never the
  provisioning transport; `GPG_AGENT_INFO` — the agent's gpg socket;
  and `AF_DAEMON_TOKEN` — the credential af's in-container clients
  present to the af daemon;
  only the token names feed the provisioning-git credential claim, so
  a repo-supplied value is an identity the operator never claimed),
  both classes the credential-mount guard refuses above — and for the
  routing/trust class: endpoint selectors, proxies, and TLS trust roots
  (`ANTHROPIC_BASE_URL`, `HTTPS_PROXY`, `SSL_CERT_FILE`, …) that would
  route the account's authenticated traffic to a server the repository
  controls, the same class the credential-mount guard refuses above — and
  for a `=`-valued entry naming a name the operator forwards through
  `session_env_passthrough`, refused on both docker paths so the repo's
  value cannot last-wins-override the operator's claim (a bare `-e NAME`
  carries only the daemon environment's own value — exactly what af's
  own forwarding delivers — so this forwarded-value refusal does not
  apply to it; the other classified names are still refused bare, but
  for the two classes just listed a bare entry the operator already
  forwards is admitted — it only restates the operator's own daemon
  value, never a repo-chosen program or credential — while one the
  operator did not forward keeps the classification refusal) —
  before `docker run`.
  They would let the repo choose which program af's in-container
  provisioning commands resolve to (the mount-table `cat` and `pwd`, the
  `chown`, the agent's own executable), which library or gconv module every
  dynamically linked program loads (an `LD_AUDIT` module runs in-process in
  each of those programs at startup, the same way a preloaded library
  does), or which code a shell af invokes inside the container runs. The
  root (`--user 0:0`) provisioning execs are `sh -c`, and on an image whose
  `/bin/sh` is bash the imports that survive root are `BASH_FUNC_cat%%` —
  the definition replaces the `cat` the mount-table read calls — and
  `SHELLOPTS`; bash never reads `BASH_ENV` when invoked as `sh` and ignores
  an inherited `PS4` at euid 0, so those reach af's bash-as-bash and
  non-root invocations instead (an account shell tab, a session-user exec),
  while `ENV` reaches interactive shells. The C-library half is glibc's own
  list — the libc af's binary and the provisioning programs load — so a
  musl image's secure-mode names (e.g. `MUSL_LOCPATH`) are outside it — and
  the refusal names the remedy: set the value in the image's `ENV`, or have
  the operator forward it through `session_env_passthrough`. The image's own `Config.Env` `PATH` is then
  re-asserted after `run_args`, and `SHELL` is pinned to `/bin/sh`, so
  docker's last-wins rule keeps every PATH-resolved command on the image's
  own binaries and the tmux `default-shell -c` chain on `/bin/sh` unless
  the operator forwarded `PATH` or `SHELL` themselves. These entries and `cat` were
  already required and simply missing from this list (#3602 review); busybox and
  coreutils each provide all of them.
- The **agent CLIs** you intend to run (claude, codex, aider, gemini, …).
- A libc/architecture compatible with the daemon's `af` binary. The copied-in
  binary is the **daemon's own executable**, and the release artifacts
  `install.sh` fetches are a plain `go build` (cgo on) on `ubuntu-24.04` —
  i.e. **dynamically linked against glibc**. So your base must be **glibc, and
  its glibc must be ≥ the daemon build's** (`ubuntu-24.04` is glibc 2.39
  today): `debian:trixie`/`ubuntu:24.04` work, `debian:bookworm` (2.36) is too
  old, and a musl base (alpine) will not run the binary at all. If you rebuild
  the daemon on a newer-glibc distro, rebuild the image on a matching-or-newer
  base. (Docker keeps this daemon-binary copy on purpose. The sandbox/ssh
  transports instead stream `agent-factory-linux-<arch>-static.tar.gz` — a
  CGO_ENABLED=0 release artifact that execs on ANY libc, alpine included —
  so only docker's image needs this glibc rule.)

The container's internal agent-server port is `8000`; avoid binding it in your
image.

#### The image this repo ships

This repo carries a starting-point image so a docker-backed session works out of
the box — build it with:

```bash
make session-image        # builds af-session:local from scripts/container/Dockerfile.session
```

It is based on `node:22-trixie-slim` (glibc 2.41; Node 22 for the codex CLI) and
**includes `claude` and `codex`** — the two agents this repo's sessions use. The
Dockerfile carries commented, one-uncomment install lines for the other agents
(`gemini`, `amp`, `opencode`, `aider`). `devin` has no such line: it is not an
npm package (its installer keeps a versioned binary tree under
`~/.local/share/devin`), so there is no one-line install to uncomment. An image
that adds devin gets its login like the others, through
`docker.mount_agent_credentials` (`~/.local/share/devin/credentials.toml`) or an
account. Override the tag with
`make session-image SESSION_IMAGE=my-org/af-runtime:latest`, then set that in the
repo's `docker.image`. There is no registry step (bring-your-own, built locally).

A minimal hand-rolled example, if you would rather not use the shipped one:

```dockerfile
FROM node:22-trixie-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends git tmux ca-certificates \
    && rm -rf /var/lib/apt/lists/*
RUN npm install -g @anthropic-ai/claude-code @openai/codex
# a musl base (alpine) works only if the daemon's af is a static (CGO_ENABLED=0) build
```

### Operations

- **List managed containers:** `docker ps -a --filter label=af.session`. Each also
  carries `af.home=<AF home>`, the daemon (home) that created it.
- **Automatic orphan reaping:** on daemon startup, af removes any leaked session
  container **this home** created (`af.home` matches) that no live or
  mid-provisioning session owns — the cases where a previous daemon died without
  reaping, a session record was deleted, or a reap raced a create. It is scoped to
  this AF home and to the currently-targeted Docker engine, so it never touches
  another home's or another engine's containers, and a container with no `af.home`
  label (created by a pre-upgrade af) is left alone. Kill still reaps synchronously;
  this is only the backstop for the container that outlived its session, and the
  docker-staging payload dir a provision killed mid-flight left behind.
- **Reap a leaked container by hand** (should never be needed):
  `docker rm -f <id>`

### Requirements on the daemon host

- The `docker` CLI on `PATH` and a reachable Docker daemon.
- A **local** Docker engine — `DOCKER_HOST` / `DOCKER_CONTEXT` pointing at this
  machine. `docker run` publishes the in-container agent-server port on the engine
  host's loopback (`-p 127.0.0.1::8000`), and the daemon dials its own loopback to
  reach it, so a remote engine yields an endpoint this daemon can never connect to.
  af refuses a remote engine at create time (and reports it unavailable at choose
  time) rather than provisioning a session that fails later with an opaque
  `connection refused` to `127.0.0.1`.
- **At most one of `DOCKER_HOST` and `DOCKER_CONTEXT`**, unless both point at the
  same endpoint. When both are set, the docker CLI dials `DOCKER_HOST`, but its
  reference documents `DOCKER_CONTEXT` as the override. af cannot tell which one
  you meant, so it refuses the combination and names both variables in the
  error — including in the daemon-startup orphan sweep, which skips its
  destructive pass rather than guess an engine. Endpoint spellings that provably
  name one engine still pass: letter case, a scheme's default port, and trailing
  dots or slashes are normalized before af compares them. With only one of them
  set, af follows the CLI: `DOCKER_HOST` wins over the context selected with
  `docker context use`, and `DOCKER_CONTEXT` wins over it too.
- The repo must have an `origin` remote the container can clone from (GitHub for
  a real repo; a `file://` path + a `run_args` bind-mount for a self-contained
  test).

### Testing

`make backend-docker-roundtrip` runs the real end-to-end container round-trips on
a host with Docker: it builds a slim git+tmux image, creates a session on the
docker backend, drives the in-container agent-server over `http://`/`ws://` (input →
stream echo → preview/snapshot/liveness), and asserts the container is reaped on
kill. A second case commits real work on the session branch, **archives** it
(asserting the branch is pushed to `origin` and the container reaped), then
**restores** it (asserting a fresh container clones the branch back, the commit
is present, and the session is drivable again). It skips cleanly where Docker is
unavailable.

These builds resolve nothing against a registry and fetch nothing over the
network. The public base is fetched once per test binary, with retry, then the
local-only base the Dockerfiles build `FROM` is *built* from it, installing the
packages every round-trip image needs (git, tmux, bash, openssh-server) through
one hardened `apk` layer under its own infrastructure budget — so a slow
package mirror cannot cancel a per-test `docker build` inside its 300s (#7896),
and a base that cannot be obtained at all skips, the same way a missing Docker
daemon does. `make registry-free-check` proves it, by building the real
Dockerfiles inside a second Docker daemon whose egress *and* forwarding are
dropped — and re-running this bug's own reproduction each time, so it cannot
pass by measuring a network that was quietly reachable (#2521).

### Making docker the default backend for a repo

To run a repo's sessions in containers by default, set `"backend": "docker"` in
its `.agent-factory/config.json`. This is an operator decision, not a default af
ships — the steps below must be done in order, because the flip does **not**
degrade gracefully on an unprepared box:

1. **Build the image:** `make session-image` (or point `docker.image` at your own
   — see [Image requirements](#image-requirements-bring-your-own-image)).
2. **Grant credentials (operator, global):**
   `af config set docker.mount_agent_credentials true`, so the containerised agent
   can authenticate (see [Agent credentials in a container](#agent-credentials-in-a-container)).
   This is global-only on purpose and cannot be set from the repo config.
3. **Set the repo default:** put `"backend": "docker"` and `"docker": {"image": …}`
   in the repo's `.agent-factory/config.json`.

Only after all three does a **new** session in that repo come up in a container. A
flip with no image built, no reachable Docker daemon, or the grant unset does not
fall back to local — it **fails session creation** with a backend error. So make
docker the default only once the box is ready.

**Existing sessions are unaffected by the flip.** A session's backend is recorded
on its own row (`InstanceData.BackendType`, written from `backend.Type()`), and
the daemon reconstructs each session from that **stored** discriminator on
restart/restore — it never re-reads `backend` from config after create (which is
consulted only when a session is first created). So a running local session comes
back local regardless of the repo's new default; only new creates read it. This is
pinned by `TestFromInstanceData_SandboxBackends`, so a future change that made
restore re-resolve from config would fail a test rather than silently reinterpret
someone's session.

---

## SSH backend

With `backend = "ssh"`, a session runs on a remote host you reach over SSH — the
built-in, opinionated version of what a `hook` `launch_cmd` did by hand:

1. The daemon runs `ssh` (OpenSSH 7.6 or newer must be on the daemon host's PATH;
   7.6 is what `ssh.host_key_verification = "accept-new"` needs, and the other
   postures need less),
   with every setting af owns passed explicitly and **no configuration file read
   at all** — reusing your keys and verifying the host key against `known_hosts`.
2. It creates a fresh per-session directory under `~/.af-sessions` on the remote
   (or under the picked host's `workspace_root`, see [configuration.md](configuration.md))
   and clones the repo (from the repo's `origin` remote) into `workspace/` there.
   The host clones `origin` itself, so the workspace sees what `origin` holds. It
   does not see branches or commits that exist only in the daemon's checkout,
   so push them first. The
   origin URL must also resolve on the host. When the clone fails, the error says
   which part could not be reached: an origin that is a path on the daemon's
   machine (`/srv/repo`, `file://…`, `../repo`), a loopback host such as
   `localhost`, or a host name without a domain, which may be an `ssh_config`
   alias defined only on the daemon's machine (#5571 W2.12).
3. It probes the remote's platform (`uname -s`/`uname -m`), picks an `af` binary
   the host can run — `sandbox.binary` if set, else the daemon's own binary on a
   matching platform, else the sha256-verified release artifact for the remote's
   platform — and installs it under `~/.af-bin/` (a per-host cache named by the
   binary's sha256, so installing one build never rewrites another that a
   running session links to; the next sessions reuse a matching file). An
   explicit `sandbox.binary` is used even on a platform af publishes no build
   for. The session directory stays first on the agent's `PATH`, so `af` in the
   pane is the staged one even when the login profile puts an older install
   ahead of it. It then runs
   `af version` **on the remote** and refuses to launch unless the staged binary
   reports the daemon's own version. Only then does it start an
   **`af agent-server`** bound to `127.0.0.1:0` (a random loopback port — never
   exposed on the remote's public interface), behind the same bearer-token
   protocol (plain HTTP).

   The bearer token is **per-session**: the daemon derives it from a 0600
   `sandbox-runtime-key` in its own AF home plus a per-session nonce, and writes
   it to `af-server-token` (0600) in the session directory, where the remote
   `af agent-server` reads it — beside its own binary, never through a flag or
   an environment variable, so nothing the agent-server spawns can inherit it.
   The session record persists the agent-server's address and version and the
   nonce reference (`token_ref`) — never the token — so the identity a reattach
   or a cleanup needs survives a daemon restart. The reference also rides in the
   agent-server's own environment as `AF_TOKEN_REF` so a host-side
   `/proc/<pid>/environ` probe can bind the live process to the record; it is
   the one variable that probe may read, and it never reaches agent or shell
   panes.
4. It opens an **SSH local-forward tunnel** to that remote port and drives the
   agent-server through it. The tunnel's local end is a **unix-domain socket**,
   not a TCP port: `ssh -L <socket>:<remote>` binds a path inside a private
   `tunnels/` directory in af's home (created mode 0700, verified on the opened
   directory — and that directory fd is held for the daemon's life, so
   everything af creates under it is created relative to the verified object,
   never a re-resolved path), where no other local account can place a listener. Every
   connection through the socket proves its acceptor is, or descends from,
   af's own ssh spawn before a byte is written, so nothing credential-bearing
   can reach an endpoint af did not provision — and a forward that cannot be
   established fails the session rather than falling back to a TCP port.
   Attach, preview, prompts, and the live terminal stream all flow through the
   one tunneled, authed connection (the SSH tunnel encrypts it; the bearer
   token still applies end to end inside the tunnel — defense in depth).
5. On kill, the remote `af agent-server` is stopped, the session directory is
   removed, and the tunnel + SSH connection are closed — no leaked process, dir,
   or tunnel. The remote host itself is left running (it is your machine, not a
   disposable sandbox).

Like docker, the workspace is **disposable**: durability lives in GitHub (the
workspace is a clone of `repo@origin`) — archive pushes the branch and reaps the
remote session, and restore re-provisions a fresh remote that clones the branch
back (see [Archive and restore](#archive-and-restore)).

### Configuration

```json
{
  "backend": "ssh",
  "ssh": {
    "host": "build-box.example.com",
    "user": "af",
    "port": 22,
    "identity_file": "~/.ssh/id_ed25519",
    "known_hosts": "~/.ssh/known_hosts"
  }
}
```

| Key | Required | Description |
|-----|----------|-------------|
| `ssh.host` | yes | The remote host (`host` or `host:port`) the session runs on. |
| `ssh.user` | no | The SSH login user (default: the current OS user). |
| `ssh.port` | no | The SSH port (default: 22). Give the port **either** here or as `host:port` in `ssh.host`, not both with different values — a conflict is rejected with an error naming both, rather than one silently winning. Identical values are fine. |
| `ssh.identity_file` | no | Path to the private key for auth. Empty ⇒ `ssh-agent` (`SSH_AUTH_SOCK`) and the default `~/.ssh` keys are tried. `~` is expanded. At session create af refuses a path it cannot hand to ssh — missing, unreadable, not a regular file, or containing `%` (ssh expands `%` tokens such as `%h`/`%d` when it loads the key, so af would verify one file while ssh reads another) — rather than silently authenticating with agent or default keys as the wrong identity. |
| `ssh.known_hosts` | no | Path to the `known_hosts` file the remote's host key is verified against (default: `~/.ssh/known_hosts`). `~` is expanded. |

> **Your `~/.ssh/config` does not apply, and never has.** af runs `ssh` with
> `-F none`, so neither `~/.ssh/config` nor `/etc/ssh/ssh_config` is read. Only
> the `ssh.*` settings above, `ssh.host_key_verification`, and your keys decide
> how af connects. This is unchanged behaviour — the backend has always ignored
> `ssh_config` — and it is deliberate: this backend's contract is that af enforces
> the host-key posture in code, and a `Host` block could otherwise supply
> `ProxyJump`, `RemoteCommand`, `SendEnv` or `ForwardAgent` behaviours that no af
> setting can override.
>
> **If you need a bastion, a `ProxyJump`, a `ProxyCommand`, or any transport af
> does not model, use `backend = "sandbox"`** with a free-form `sandbox.ssh`
> command — that backend exists precisely so you can express the connection
> yourself, and there your `ssh_config` and `known_hosts` are the whole authority.
> See the sandbox section below.

> **A `ssh.host` with several addresses stays on one machine.** af runs a separate
> `ssh` for each step — the setup commands, the port-forward, and the cleanup — so
> a name answering with more than one address (a round-robin record, several A
> records, a dual-stack host) could once put the workspace on one machine while
> the agent-server or the cleanup landed on another. Nothing looked wrong: every
> step succeeded against a valid host, and the cleanup then removed the wrong
> machine's directory and reported success while the real one leaked.
>
> af now resolves `ssh.host` **once**, when the session is created, and every later
> step dials that one address. The address is recorded with the session, so the
> cleanup reaches the same machine even after the daemon restarts.
>
> **This fixes DNS multiplicity, and only DNS multiplicity.** Read the next
> paragraph before assuming it covers you.

> **A load-balancer VIP is pinned to one machine too.** If `ssh.host` reaches a
> **virtual IP in front of several machines** — an L4/TCP load balancer, an AWS
> NLB, a keepalived/IPVS pair, a Kubernetes service — then pinning the *address*
> would not have been enough, because the address is not a machine identity: the
> balancer picks a backend **per TCP connection**, and af opens one for every
> provision command, for the tunnel, and for the cleanup.
>
> So af asks the machine who it is. On the first connection it reads
> `SSH_CONNECTION`, which tells it the address that backend accepted the connection
> on, and pins every later step to that. The address is recorded with the session,
> so the cleanup reaches the same machine even after the daemon restarts.
>
> Two cases where af leaves the pin alone, both logged:
>
> - **The backend's own address is not reachable from the daemon** — a private
>   address in another VPC, or across a NAT boundary. Pinning it would turn a
>   working host into one where every step fails, so af checks first and keeps the
>   address pin instead.
> - **The balancer preserves the destination address** (direct server return), so
>   the backend reports the VIP itself. There is nothing to re-pin to.
>
> In both cases the session behaves as it did before, and a multi-machine target
> can still split it — **point `ssh.host` at one machine** if that matters.

> **Your host key configuration is unaffected**, which is the part worth knowing:
> `ssh` is still given the **name** as its destination, so `known_hosts` is matched
> and host **certificate** principals are checked exactly as before. The pin
> applies only to the TCP connection, through a `ProxyCommand` that runs `af`
> itself — nothing new to install. An earlier attempt pinned the address as ssh's
> destination and had to restore the name with `HostKeyAlias`; that rejected host
> certificates on every non-default port, and was reverted (#3086).
>
> One genuine, if small, reduction comes with it: **`CheckHostIP` is switched off**.
> OpenSSH disables it whenever a `ProxyCommand` is in use, and it defaulted to *on*
> for OpenSSH 7.6–8.4 (upstream turned the default off in 8.5). On those clients a
> pinned session no longer records or cross-checks the host key against the
> **address** in `known_hosts`, only against the **name**. Verification against the
> name — the guarantee that matters, and the one certificates rely on — is
> unchanged, and af resolving the address itself and reusing that one address for
> every step covers the drift `CheckHostIP` was watching for. It is a trade, not a
> free win: ssh's IP cross-check for af's single-resolution guarantee.
>
> **What this changes for an existing `ssh.host`, deliberately:** a session is tied
> to the machine it was created on for its whole life. Before, if that machine went
> away mid-session, the next step would resolve the name again and might reach a
> different one and appear to keep working — which is the bug, not a feature: the
> workspace it needed was on the first machine. Now that step fails against the
> machine holding the workspace, which is the honest answer. Choosing a machine
> still tries each address the name answers with, so a host with one dead address
> and one live one is picked correctly at create time.
>
> Nothing else about connecting changes: same `known_hosts` matching, same
> certificate principals, same keys, same `ssh_config`-is-not-read rule, and no new
> software to install. There is nothing to migrate — existing sessions created
> before this keep working and are cleaned up by name exactly as they were.
>
> If af cannot resolve the name at create time, or cannot run itself as the relay,
> it says so in the log and connects by name, exactly as it did before — a host af
> cannot look up still works. The pin is an improvement on connecting by name, so
> when it cannot be applied af falls back rather than failing the session.
>
> **Which resolver picks the address, and when it matters.** af resolves the name
> the same way `ssh` does — through the system resolver (`getaddrinfo`, which
> follows `nsswitch.conf` and so uses LDAP, `sssd` or mDNS too), not with Go's own.
> In a `CGO_ENABLED=0` (static) build Go's resolver skips NSS, so where `getent`
> is available af reaches `getaddrinfo` through `getent ahosts`, dials the
> answers in order and pins the first that answers. `getent` is not on macOS, and
> the official Darwin builds are static, so there af cannot reach the system
> resolver and connects by name (resolving in `ssh` each step) as it did before.
> A cgo build dials through `getaddrinfo` directly — unless Go's pure resolver is
> forced on instead (the `netgo` build tag, or `GODEBUG=netdns=go`). af still
> believes it has the system resolver there (it keys that off the `cgo` build tag
> alone), so it does not fall back to `getent`: a name only NSS can answer fails
> the probe, and af connects by name as it did before. Either way, once af pins, `ssh` does no
> resolving at all — the connection is made for it — so every step of a session
> goes to the same place regardless.
>
> af and `ssh` use the same resolver, so the `known_hosts` entry an earlier `ssh`
> recorded against that name ordinarily matches the machine af pins — but the
> same resolver does not guarantee the same *address*, and that is still where this
> can bite. A name that hands back **different machines on different calls** — a
> rotating round-robin — can pin one the entry does not cover; and even with the
> same answers, af's probe pins whichever address actually answers the dial (it
> tries them in order, racing IPv6 and IPv4), so a multi-address name whose
> addresses hold different host keys can pin one the earlier `ssh` did not land
> on. The session then fails to start naming the host, nothing runs on the wrong
> machine, verification refuses it before authenticating, and the earlier advice
> to point `ssh.host` at one machine covers it.
>
> **`accept-new` pins only once it knows the host.** On the very first connection to
> a host there is no entry to check against, so `accept-new` would simply record
> whatever key the pinned machine presented — and if that were the wrong machine,
> the session would run there silently and the name would stay bound to it. af
> therefore does not pin that first connection, and pins normally afterwards.
> `insecure` verifies nothing, so it is never pinned. Both cases are logged, and
> both keep the multi-address exposure this section describes.

**Host-key verification is strict by default** (secure by default — an unverified
host could MITM the connection and capture the bearer token). The operator can
relax it with the global-only **`ssh.host_key_verification`** key:

| `ssh.host_key_verification` | Behavior |
|-----------------------------|----------|
| `strict` (default) | Verify against a `known_hosts` file; refuse an unknown or changed key. Existing behavior — no change. |
| `accept-new` | Trust-on-first-use: record an **unknown** host's key on first connect and proceed, but still refuse a **changed** key. This removes the pre-seed step for ephemeral hosts. |
| `insecure` | No verification. A man-in-the-middle can capture the session bearer token; use only on a trusted network. |

It is **global-only** (operator-owned), not part of the repo-settable `ssh` table:
a repo selects `ssh.host`, but only the operator decides whether to relax
verification — a repo-settable waiver combined with a repo-settable `ssh.host`
would be a one-commit man-in-the-middle. Set it with
`af config set ssh.host_key_verification accept-new`.

`accept-new` records learned keys in an **af-owned store** under the AF home
(`$AGENT_FACTORY_HOME/ssh_known_hosts`) by default — never your shared
`~/.ssh/known_hosts` — or in `ssh.known_hosts` if you set that explicitly.

If you keep the default `strict` and need to reach a freshly-provisioned host,
either switch that host to `accept-new` for the first connect, or add its key to
your `known_hosts` out of band (`ssh-keyscan -H host >> ~/.ssh/known_hosts`, or
point `ssh.known_hosts` at a dedicated file), then create the session.

**Legacy cleanup records.** The `ssh.host_key_verification` posture is stored alongside a
killed session's cleanup record, but records written before that field existed
carry no posture, so they are cleaned up strictly. If such a record's host is not
in the strict `known_hosts` file, no retry can ever complete it — af says so once
and stops retrying, naming the host to add, rather than backing off and retrying
forever. Restarting the daemon re-attempts it, so adding the key is enough to let
the cleanup finish. This applies only to those pre-existing records · every
session created since records its posture and is unaffected.

af's `ssh` invocation never forwards the daemon's environment. The remote
agent-server and pane use credentials already present for the remote login
account, filtered through the same built-in allowlist. Names in the daemon's
global `session_env_passthrough` list are sent to the remote as names only; if a
matching variable exists in the remote account's environment, the agent may
inherit it. A local token is never copied to the SSH host implicitly.

The one deliberate exception is the operator's `[remote_env]` set (#8236): the
resolved pairs stream over the ssh channel's stdin into a `0600` env file in
the session's remote directory, and the agent-server's launch sources it — so
an injected value can *override* the remote account's ambient value for the
same name (that is the feature's property), while af's own identity and
account pins still win their collisions. `hosts.<name>.remote_env` adds names
for one listed host on top of the global `remote_env.names`. On adoption the
set travels only when the workspace's recorded transport still resolves to the
currently selected host entry — the global set is also refused outright when
the session targets the repository's own `[ssh]` table rather than a listed
host. See
[configuration.md → Session environment isolation](configuration.md#session-environment-isolation).

### Requirements on the remote host

- An SSH server you can log into with a key, permitting **TCP forwarding**
  (`AllowTcpForwarding yes` — the default on most distros; the runtime reaches the
  remote agent-server through an SSH local-forward tunnel).
- `git`, `tmux` (3.2 or newer), `sh`, and a platform af ships a binary for
  (Linux/Darwin on amd64/arm64; the linux release artifact streamed to a host is a separate
  static `CGO_ENABLED=0` build, so the host's libc is not a constraint there). The `af` binary is installed onto the remote for you — the
  daemon's own build on a same-platform host, the matching release artifact
  (`agent-factory-linux-<arch>-static` on linux) otherwise, always version-checked against the daemon — so there is nothing to
  pre-install. For an air-gapped or unbuilt-platform host set the global
  `sandbox.binary` key to a daemon-local `af` build for that host.
- The agent CLIs you intend to run (claude, codex, aider, gemini, …).
- The repo must have an `origin` remote the **remote host** can clone from
  (GitHub for a real repo; a `file://` path for a self-contained test).

### Adding and checking a listed host

`af hosts add <name> [user@]host[:port]` saves the host (the same entry
`af config set hosts` writes) and probes it in one step; `af hosts list`,
`af hosts check [name]` and `af hosts remove <name>` complete the group. You own
connectivity (a tailnet, a VPN, your ssh key): af opens no tunnel and edits no
ssh config, and a host that is unreachable or missing a tool is still saved, with
the fix printed and a non-zero exit so a script notices. These verbs act on this
machine's host list and daemon, so they refuse a remote `--daemon-url`.

With `--json` every outcome is exactly one envelope on **stdout** and nothing on
stderr. A failure is `{"data": null, "error": {...}}`. When the host was saved
and a later step did not finish, `data` carries the entry or the probe result
and `error.code` says which: `mutation_committed` (saved, but the probe or the
default pick could not run) or `host_not_ready` (saved and probed, not ready
yet). The exit code is non-zero in both. Concurrent `add`, `remove` and
`af config set` never lose each other's change: the edit is applied by the
writer as one read-modify-write under the exclusive config file lock, so
concurrent writers wait their turn instead of failing or retrying.

A host in the global `hosts` list is probed for `git`, `tmux` (3.2 or newer) and
`gh` without creating a session on it. `af doctor` shows one row per listed host
(ready, blocked with the missing tool, unreachable, or unknown), and the daemon repeats
the probe about every ten minutes, so the host pickers show a recent verdict
instead of "not probed yet". An unreachable host or an unreadable reply records
nothing: it can neither mark a host ready nor clear an earlier blocked verdict.
A create always re-checks the host live.

### Operations

- **Find a session's remote files:** they live under `~/.af-sessions/<title>.XXXXXX`
  on `ssh.host` (or under the picked host's `workspace_root` if set).
- **Reap a leaked session** (should never be needed — kill reaps automatically):
  `ssh <host> 'pkill -f "agent-server --listen"; rm -rf ~/.af-sessions/<dir>'`.

### Testing

CI runs `TestSandboxDaemonE2E` (`.github/workflows/sandbox-e2e.yml`, on every master
push and nightly): a real daemon on a default config drives a `backend = "sandbox"`
session against a containerized sshd host through its own RPCs (create, prompt,
preview, tab, archive, restore, kill, and a task-fired create).
`TestSandboxDisruptionsE2E` then hits one live session: a daemon restart (same
agent-server process, roster and conversation, no re-provision) and a killed ssh
connection (reconnects with no operator action). A third hit SIGKILLs the
agent-server while the session's `af` link names an older-stamped build, then
asserts the reattach relaunches it, sees the skew, and upgrades it in place to
the daemon's version — the tmux session is re-adopted and the agent's own
process is untouched. A fourth case archives the session, restarts the host
container and the daemon, restores, and compares a stdout-only fingerprint
(HEAD, a staged file, an unstaged edit, an untracked file and an ignored one)
taken before the archive with one taken after the restore. `make backend-sandbox-e2e` runs both tests by hand; it is not a routine
local gate.

`make backend-ssh-roundtrip` runs the real end-to-end SSH round-trips on a host
with Docker: it stands up a throwaway `sshd`+git+tmux container as the ssh target
(no external host, no dependency on the box's own sshd), creates a session on the
ssh backend pointing at it, drives the remote agent-server over the ssh-tunneled
`http://`/`ws://` (input → stream echo → preview/snapshot/liveness), and asserts the remote
process is reaped + the session dir removed + the tunnel closed on kill. A second
case commits real work, **archives** it (branch pushed to `origin`, remote
sandbox reaped), then **restores** it (a fresh remote clones the branch back, the
commit is present, the session is drivable) — the identical push/pull-branch
flow, over ssh. It skips cleanly where Docker is unavailable.

---

## Sandbox backend

`backend = "sandbox"` reaches the target through **your own** ssh invocation. The
global `sandbox.ssh` key holds a free-form command line — whatever already works
in your terminal, including a jump host, a `ProxyCommand`, a bastion, or any flag
`backend = "ssh"` does not model — and af runs the same provision, tunnel, and
cleanup steps over it. Your `ssh_config`, `known_hosts`, and host-key posture are
the whole authority here; af adds none of its own. It is global-only and
operator-owned, because af **executes** it on the daemon host (see
[Configuration](configuration.md)). The remote `af` binary is staged exactly as
the `ssh` backend stages it — platform-probed, cached under
`~/.af-bin/`, sha256- and version-verified — and the same global-only
`sandbox.binary` override applies.

> **Connection sharing (`ControlMaster`).** Your `ControlMaster` and
> `ControlPersist` settings apply to the setup and cleanup steps, which reuse a
> master when one is running. The port-forward never shares a connection: af
> runs it with `-o ControlMaster=no -S none`, which outranks any control path in
> your command or `ssh_config`. A shared forward would live in your master,
> where af could neither see it fail nor close it when the session ends. So the
> forward logs in on its own each time af connects it, and it has to
> authenticate without a prompt (no MFA push or code, no key passphrase outside
> an agent) even when your other ssh sessions to that host reuse a master. If it
> cannot, provisioning fails with "the ssh tunnel … never started listening",
> followed by the last line the tunnel's ssh wrote.
>
> **Flags af appends to the port-forward.** A `sandbox.ssh` that wraps `ssh` has
> to pass these through to it: `-o` (`ExitOnForwardFailure`,
> `ServerAliveInterval`, `ServerAliveCountMax`, `ControlMaster`,
> `StreamLocalBindUnlink`, `StreamLocalBindMask`), `-S`, `-N`, `-L`, and `-R`
> when the session has a callback. A wrapper that rejects one of them fails
> every port-forward the same way. The setup and cleanup steps add only the
> remote command. The `-L` forward's local end is a **unix-domain socket**
> (`-L <socket-path>:<host>:<port>`), not a TCP port — an OpenSSH client that
> cannot bind one fails the session with its own error; af has no TCP
> fallback.

> **Known limitation: af cannot pin a `sandbox.ssh` target to one machine.**
> af runs a separate invocation of your command for each step — the setup
> commands, the port-forward, and the cleanup. If it reaches a name with several
> addresses (a round-robin record, a load balancer, a dual-stack host), each
> invocation resolves independently, so the workspace can end up on one machine
> while the agent-server or the cleanup lands on another. Nothing looks wrong:
> every step succeeds against a valid host, and the cleanup then removes the wrong
> machine's directory and reports success while the real one leaks.
>
> `backend = "ssh"` no longer has this problem because af composes that command
> and knows which token is the host. `sandbox.ssh` is **your** command, and af
> cannot know which of its words is a hostname — an argument to `-o`, a jump-host
> spec, a wrapper's own flag, or the target — so there is nothing it can safely
> substitute. Guessing would silently rewrite the command you asked for.
>
> Two workarounds, both under your control:
>
> - **Point the command at a single machine** — a literal address, or a name with
>   one address. This is the simplest fix and needs no other change.
> - **Pin it yourself**, the same way af does for `backend = "ssh"`: keep the name
>   as ssh's destination so `known_hosts` and certificate principals still match,
>   and put the address in a `ProxyCommand` — for example
>   `ssh -o ProxyCommand='nc 198.51.100.8 22' build-box.example.com`. Do not pin by
>   making the address the destination: that forces a `HostKeyAlias`, and no alias
>   value satisfies both a plain `[name]:port` entry and a certificate principal.
>
> The `sandbox.ssh` half was closed as won't-fix in #3086 (2026-08-11): af cannot
> know which word of your command is the host, so the two workarounds above are
> the supported answer.

### Operator config on the sandbox

The daemon resolves your policy once and writes it to `af-policy.json` beside the
session (docker: `/etc/af-policy.json`); the sandbox's `af agent-server` reads that
file and nothing else. It never reads or creates `~/.agent-factory/config.toml` on
the host. The file carries `global_agent_skills`, `worktree_root`, `branch_prefix`,
`session_env_passthrough`, the program overrides you wrote, and the repo's
`post_worktree_commands` as the daemon sees them — uncommitted `.agent-factory`
edits and hooks saved in the TUI included. It never carries `sandbox.ssh`, `hosts`,
`move_cmd` or accounts.

### Setup hooks on the sandbox

`post_worktree_commands` run inside the sandbox, in the session's worktree,
while the agent starts, as they do beside a local session. The daemon follows the run
over the agent-server (#5571 W2.6), so it behaves like a local one:

- **The agent's start budget waits for it.** A slow but working setup does not
  fail the create: the readiness timeout starts when the run ends, and it waits for at most ten
  minutes. A run still going then is logged in the daemon log with its last output, and the
  budget starts anyway.
- **The row shows it.** While it runs, including while the create still waits
  for the agent, the TUI and web rails show `setup running <age>` and the
  running entry's last output line, and `af sessions get` carries
  `setup_running` (see [http-api.md](http-api.md#setup-running)).
- **A failure is reported without ssh.** Each failed entry is noted on the row
  as `af setup hook failed: post_worktree_commands entry "<command>" failed: …`.
  The note gives the exit status, the log's path on the host and the log's last
  lines. The same note goes to the daemon log. Once the notes fill about 4 KiB, a
  further note keeps its log path and drops the quoted lines. The full output
  stays in the host's `~/.agent-factory/logs/hooks/`.
- **Output is treated as private.** Recognised credentials are redacted on the
  host and again on the daemon, but redaction only catches known shapes. Avoid
  printing secrets from setup. Neither the running output nor the failure note is
  readable with a sandbox credential, and bug reports mark both.

The daemon stops following a run when the agent-server stops answering for
about thirty seconds, and each check gives up after five. It does not resume
following after a daemon restart, or after the session's sandbox is replaced.
In both cases the start budget starts at once, which is how it behaved before this
change. An agent-server older than the daemon reports nothing, and the session
behaves the same way.

Operator-chosen `[remote_env]` values (#8236) travel by a separate channel —
never through the policy file: the resolved pairs stream over the session's
connection stdin into a `0600` env file in the session directory, which the
agent-server's launch sources. The same mechanism delivers on `backend =
"ssh"` and on a hook `provision_cmd` whose ssh host af provisions itself.


### Inspect a sandbox session's work

The agent's work lives in the sandbox's workspace, not on the daemon host, so
`git status` in your own checkout shows nothing. You do not need ssh to the host
to look at it, or to hand the agent something: every client (TUI, web, phone,
`af` against a remote daemon) opens the same tabs a local session has, and they
run in the workspace.

1. **Status and diff.** Open a shell tab — `af sessions tab-create <title> --kind
   shell`, the TUI's new-tab key, or the web's **Terminal** button — and run `git status`
   and `git diff`. It is the agent's own workspace, so the branch and uncommitted
   changes are the agent's. The shell is listed once the sandbox's agent-server
   serves the tab API; against one that does not, the picker says so instead of
   creating a tab.
2. **Browse and edit files.** Open a VS Code tab — `af sessions tab-create <title>
   --kind vscode`. The editor runs on the host, rooted at the workspace, and the
   daemon relays it. The host needs `code-server` or `openvscode-server`;
   af detects one and does not install it, and a missing one shows the install
   hint in the tab. See [VS Code tabs](web.md#vs-code-tabs).
3. **Hand the agent a file.** Put the file in the workspace — drag it into the VS
   Code explorer, or paste its contents into a shell tab (`cat > notes.md`) — then
   tell the agent where it is with `af sessions send-prompt <title> "read
   notes.md"`. The agent sees what is on disk in the workspace; there is no
   separate upload channel.

An **archived** sandbox that was archived without pushing keeps its workspace on
the host (see [Archive and restore](#archive-and-restore)): there is no live agent to
ask, so read the files from the host, or restore the session to get the tabs
back.

---

## Hook backend (bring-your-own-provisioner)

`backend = "hook"` is the escape hatch for infrastructure the built-in `docker`
and `ssh` runtimes don't model — Kubernetes, Modal, Daytona, a bastion with
exotic auth, a bespoke orchestrator. Instead of an opinionated built-in, **you**
provide the provisioning: two shell scripts that stand the workspace up and tear
it down.

Since **#1592 Phase 4 PR7** the hook backend follows the **same
provision-and-expose contract** as `docker`/`ssh`. Your `launch_cmd` clones the
repo on your infra, starts an **`af agent-server`** there, and echoes that
server's authed endpoint (`{url, token}`); the daemon then
drives the session over that `ws://` stream — so a hook session matches a local,
docker, or ssh one on attach, type, resize, preview, archive/restore, and kill.
Like the other off-box backends it admits web tabs (external HTTPS, or loopback via the port relay). Shell and process tabs are admitted when the `af agent-server` your `launch_cmd` starts advertises `tab-api` (a current build does): they then run on the session's host, with the daemon keeping a roster row for each; an older agent-server without `tab-api` keeps the refusal, since those kinds would need a daemon-side worktree. A VS Code tab opens the editor on the session's host.

```json
{
  "backend": "hook",
  "remote_hooks": {
    "launch_cmd": "./.agent-factory/hooks/launch.sh",
    "delete_cmd": "./.agent-factory/hooks/delete.sh"
  }
}
```

The mechanics of `launch_cmd` (its arguments, the JSON endpoint it must echo,
how to start an `af agent-server` on your infra), `delete_cmd`, session-name
slugging, and `af doctor` validation live in the dedicated guide — see
**[Remote hooks](remote-hooks.md)**. This is intentionally the built-in `ssh`
runtime done by hand: if plain SSH-to-a-host covers your case, prefer `ssh`
(zero scripting); reach for `hook` only when it doesn't.

### Migrating from the old `remote_hooks` contract

PR7 is a **breaking, clean-break change**. The old hook contract — `launch_cmd`
returning a session id, plus `list_cmd`/`attach_cmd`/`terminal_cmd` for
enumeration, terminal proxying, and preview capture — has been **removed**;
`launch_cmd` now returns an `af agent-server` endpoint and the only other script
is `delete_cmd`. A config that still sets a removed key is rejected with an error
pointing at the guide.

The migration is mechanical (your `launch_cmd` gains an `af agent-server` start
and echoes its URL). Rather than duplicate it here, follow the copy-pasteable
recipe in
**[Remote hooks → Migrating from the old contract](remote-hooks.md#migrating-from-the-old-contract)**.

---

## Moving a local session to a hook sandbox

```bash
af sessions handoff <title> --backend hook [--brief "<mission>"]
```

This moves a running local session to a sandbox of the repo's
`provision_cmd` hook (#8656). In the TUI, the hand-off picker (`F`) offers
"Move to a hook sandbox" as its last row once the project's backend list says
a hook sandbox is available; in the web, the handoff dialog offers a "Move to …"
button on the same answer. The session keeps its row: title, mailbox,
parent, account, tasks and branch stay the same, so everything that addresses
it keeps working. A repo whose hook uses `launch_cmd` is refused.

- **The agent must be idle.** A working agent is refused; move it once its
  turn is done. af stops it, and confirms the stop, before anything is copied.
- **A claude or codex conversation moves with it.** Once the agent is stopped,
  af locates the conversation the way an account handoff does, copies the
  transcript (and claude's per-session files) into the sandbox's store over the
  sandbox's ssh connection, and proves every file identical there before it
  installs it. The store is the session's account scope when it has one, else
  the sandbox user's own (`CLAUDE_CONFIG_DIR` or `~/.claude`, `CODEX_HOME` or
  `~/.codex`). A store that already holds a different file at any of those
  paths refuses the carry: nothing there is overwritten. The local transcript
  stays where it is. The move counts the conversation as carried only when the
  sandbox's launch reports it resumed it, and the agent then gets a short
  notice that it moved (plus `--brief`, if given). Otherwise the agent starts
  fresh, and the reason says the copy stays in the sandbox user's store under
  its conversation id. Any other agent, a conversation that is no longer the
  newest, or a copy that fails starts fresh with a brief instead (`--brief`, or
  the session's stored prompt, plus what is on the branch); a copy that fails
  its check installs nothing. A copy in the sandbox user's own store (not the
  account scope) stays there even when the move rolls back, so a later move of
  the same conversation to the same host finds it different and starts fresh,
  saying why. The output's `conversation` object, and the move's entry in the
  handoff ledger (`af sessions get`), say which.
- **What moves.** The branch and every uncommitted and untracked file, carried
  in a git bundle and verified by tree hash in the sandbox before the agent
  starts there. Everything arrives unstaged. Files git ignores (`.env`,
  `node_modules`) do not move, and stashes stay in the local repository.
- **The old worktree is kept.** After the move it is moved aside to
  `<worktree root>/.af-moved/<title>-<id>` and detached, so its branch is free.
  Nothing in it is deleted; the output's `left_behind` names it, and you remove
  it with `git worktree remove <path>` once you no longer need its ignored files.
- **Refused up front**, all reasons at once: a session that is not running and
  ready, an operation or handoff mission in flight, a usage limit, an account
  pin without `hook_credentials.agent`, open shell, process, VS Code or loopback
  web tabs (close them first), and work the snapshot cannot carry (a shallow
  repo, a dirty submodule, an embedded repository).
- **A failure leaves the session where it was.** Until the commit, a failed
  move reaps the sandbox and relaunches the local agent on its untouched
  worktree. If the sandbox cannot be confirmed gone (`delete_cmd` failed or the
  provider is down), the move is **held**: no agent runs, so two can never run
  at once, and the row's move record says `held`. The daemon retries the reap
  with backoff. `af sessions kill` works on a held or mid-move session: it reaps
  the sandbox first, then removes the session as an ordinary kill would. A held
  move exits non-zero.
- **It takes minutes**, mostly `provision_cmd`. The command says when it starts
  and waits for the result. Ctrl-C stops only the waiting: the move goes on in
  the daemon, and `af sessions get` shows it. A daemon restart in the middle finishes or rolls
  back the move from its durable record.
- **Moving back** is `--backend local`; see the next section.
- **Older daemon:** a daemon that predates moves refuses with "upgrade af and
  restart the daemon"; nothing is changed.

> **Downgrade limit.** An older af started while a move is in flight drops the
> move record. If provisioning had begun, it forgets the sandbox, which may hold
> the session's synced account credentials and its uncommitted work, and
> nothing reaps it. The daemon log names that sandbox and the exact
> `delete_cmd --name <slug>` that removes it when provisioning starts. An older
> af never starts a second agent and never deletes the local worktree.

## Moving a hook session back to local

```bash
af sessions handoff <title> --backend local [--discard-ignored] [--brief "<mission>"]
af sessions handoff <title> --backend local --dry-run
```

This moves a session running in a `provision_cmd` hook sandbox back to a local
worktree, keeping its row as the move there does. It works for such a session
whether it was moved there or created there, as long as its row records how to
delete its sandbox (`delete_cmd`); the project's current hooks do not matter,
so a project that has since dropped `remote_hooks` can still move its sessions
back. A sandbox whose af predates moving back is refused with "upgrade the
sandbox's af".

In the TUI, the hand-off picker (`F`) on such a session offers "Move back to
local". Its confirmation waits for the same check as `--dry-run`; ignored files
get a second confirmation that lists them, where enter cancels and `d` deletes
them with the sandbox. In the web, the session's Handoff action opens the same
check as a dialog; ignored files turn its button into "Delete them and move",
with Cancel focused.

`--dry-run` (either direction) checks the move without making it: the output
lists every refusal, a move back's ignored files, and whether it would move.
The refusals are text for people and may change between releases; there are
no codes to match on.

Only a sandbox made by `provision_cmd` can move back, decided from the row's
own record: a `launch_cmd` sandbox is refused, because its host may be pooled,
where `delete_cmd` is a real risk.

- **The agent must be idle**, as for a move there. af stops it in the sandbox,
  confirms the stop, and keeps the sandbox's agent-server serving until the
  move is done.
- **What comes back.** The sandbox's committed work fast-forwards the local
  branch; a local branch with commits the sandbox lacks, a branch that has
  diverged, and a branch checked out in another worktree are refused, naming
  both tips or the worktree. The sandbox's uncommitted and untracked files are
  laid over a new local worktree and verified by tree hash before anything
  else runs there. **Then the repository's local setup hooks run on what the
  sandbox produced**, as they would for a branch you pull.
- **Files git ignores refuse the move**, listed (whole ignored directories as
  one line), because the sandbox and everything in it is deleted after the
  move. `--discard-ignored` leaves them to be deleted with it; the output's
  `ignored_deleted` lists them, complete. (`left_behind` is set only by a move
  to hook, where it is the kept local worktree's path.) Stashes refuse the
  move too: apply or drop them first.
- **What lies outside the session's checkout refuses the move by layout**,
  because only the checkout comes back and the whole sandbox is deleted. Each
  of these refuses, whatever the flags, with what to do:
  - **another worktree**, by its presence, named by path and branch: commit and
    push what you need from it, then `git worktree remove` it (`git worktree
    unlock` it first if it is locked; `git worktree prune` if its directory is
    gone);
  - **a remote inside the sandbox**, by its presence, named: one whose fetch or
    push URL (after `insteadOf`) is a path, a `file://` URL, `localhost`, a
    loopback address, the sandbox's own hostname, or a `<helper>::` transport.
    That includes `origin`, so a sandbox cloned from a local mirror cannot move
    back for now. Hosts are compared by spelling, not resolved: a loopback
    address written another way (`127.1`), a name `/etc/hosts` maps to one, or
    the sandbox's own non-loopback address reads as network;
  - **the clone's own directory**: its changed and untracked files, and files
    flagged `assume-unchanged` or `skip-worktree` that are present on disk (an
    absent `skip-worktree` entry is a sparse exclusion, and holds nothing);
  - **commits no network remote holds**, on any ref but the stash and af's own
    `refs/af-move/` — branches, `refs/worktree/*`, and the tracking refs of a
    remote that is not a network one or no longer exists — named by ref, and
    the same for each submodule, whose stash, branches and tags count too;
  - **a tag holding such commits**, unless this repository has the same tag
    at the same object: a release tag fetched from origin on both sides
    moves. For any other, run `git fetch --tags` here if it is a published
    tag; otherwise push it or delete it in the sandbox. A submodule's tags are
    not compared this way: one holding commits on no remote branch refuses.
    If a commit is only on a tag there, delete the tag in the sandbox's
    submodule;
  - **a ref at a tree or a blob** rather than a commit (`git tag wip
    $(git write-tree)` saves work that way), tags included, named in full,
    unless this repository has the same ref at the same object: no commit
    walk can say a remote has it. In a submodule, such a ref refuses
    without that comparison.

  A remote-tracking ref is the last state af knows of: af does not ask the
  remote whether it still holds the branch. A remote's URL is reported
  without its user, password, query and fragment, and a `<helper>::` URL as
  its helper alone (`gcrypt::`), since what follows is the helper's to read. Anything af cannot read refuses,
  and so does a sandbox whose af is too old to measure any of this: upgrade
  it. The clone directory's ignored files are not refused separately: they
  join the one list `--discard-ignored` confirms, by their full path in the
  sandbox.
- **Files outside the repository are not measured** — the sandbox's home
  directory, `/tmp` — and are deleted with the sandbox. Copy out anything you
  need there first.
- **The conversation comes back.** Only claude and codex conversations can;
  any other agent is refused, naming it. af asks the sandbox's agent-server for
  the conversation af recorded for the session, after the stop, and accepts
  only the files that conversation's own paths name. If af recorded no
  conversation, the sandbox must confirm it holds none for this workspace;
  otherwise the move is refused, naming what it found. When it holds none,
  the agent starts fresh with a brief, and `conversation.carry_failure` stays
  empty: nothing failed. The transcript is then:
  - **installed** in the local store, when the local store has no copy or an
    older one (an exact prefix of the sandbox's, as after a round trip), and
    the local agent resumes it;
  - **saved** in `<af home>/moved-conversations/<session id>/<time>-<random>/`
    (mode 0700) when the local copy is longer, differs, or (codex) is filed
    under another date, or when installing it fails. The agent then starts
    fresh with a brief, and `conversation.carry_failure` says why and where the
    copy is. af never removes a saved copy: delete the directory once you no
    longer need it.

  If the conversation can be neither installed nor saved, the move rolls back.
  The sandbox is deleted only after the move commits, so its conversation is
  always on this machine first.
- **A failure leaves the session in the sandbox.** Until the commit, a failed
  move removes the local worktree it made, puts the local branch back where it
  was, stops the local agent if it started (confirmed by the pane's directory),
  and relaunches the sandbox's agent. Only one agent ever runs.
- **Refused up front**, all reasons at once, one per line: the conditions of a
  move there that apply here, the sandbox's ignored files, stashes, anything
  outside the session's checkout, work the sandbox could not verify, and a
  conversation that cannot come back.

Limits of the conversation's return:

- **A rollback after the local agent started** can leave a local transcript
  that the local agent added to. The next move back then finds the local copy
  longer, so it saves the sandbox's conversation instead of installing it.
- **A transcript open elsewhere.** af does not check whether a local process
  (your own `codex resume <id>` in a terminal, say) has the transcript open.
  Installing replaces the file, so such a process goes on writing to the old
  copy, which is then gone. Close it before moving back.
- **A symlinked `projects` directory** (`~/.claude/projects` itself a link):
  af refuses to write through links below the store's root, so every move back
  saves the conversation instead of installing it.

> **Downgrade note.** af v1.0.388 and older hold a move back's record in
> recovery but do not know it on kill: under such an af, do not kill a session
> whose move back is held; upgrade af first, then kill it.

### The move script (`move_cmd`)

> **Status:** `handoff --backend hook` does not run `move_cmd` yet, so ignored
> files stay in the kept local worktree. The global-only `move_cmd` setting
> exists (a checked-in value is a load error); this is the contract it will run
> under, to copy ignored files into the sandbox.

The script runs on the daemon box, never from repository config.

- **stdin:** a JSON object with `session_id`, `title`, `branch`,
  `source_worktree`, `host`, `dest_workspace` and (when scoped) `account`.
- **env:** `AF_SSH` — the ssh command **without** the destination (options
  only); `AF_SSH_DEST` — the destination (`user@host` or an ssh alias);
  `AF_SSH_FULL` — the complete command including the destination. So
  `rsync -e "$AF_SSH" file "$AF_SSH_DEST:dir/"` and
  `sh -c "$AF_SSH \"\$@\"" af-ssh "$AF_SSH_DEST" 'cmd'` reach the same machine af does.
  The variables are shell command lines that may contain quoted options (a
  `ProxyCommand` with spaces), so never expand them unquoted: run them through
  `sh -c` with positional arguments, as `examples/move-script/move.sh` does. The same three
  values are in the JSON as `ssh`, `ssh_dest` and `ssh_full`. A free-form
  `sandbox.ssh` command already embeds its host and af cannot split it, so there
  `AF_SSH` and `AF_SSH_DEST` are empty and only `AF_SSH_FULL` is set: run
  `sh -c "$AF_SSH_FULL \"\$@\"" af-ssh-full 'cmd'` and, instead of `rsync -e`, pipe tar:
  `tar -C src -c . | sh -c "$AF_SSH_FULL \"\$@\"" af-ssh-full 'tar -C dir -x'`.
- **exit:** `0` continues; anything else aborts. Any failure before the session
  row switches leaves the local session running exactly as before and reaps the
  half-built sandbox workspace.

See `examples/move-script/move.sh` for a documented example.

## Session setup hook (`setup_commands`)

A repo's `setup_commands` run **on the daemon's machine**, in the session's
source checkout, after provisioning has established the session's transport —
ssh route, agent-server, auth — and before `post_worktree_commands` and the
agent start (#6667). Local sessions run the same script with a local
destination and no ssh variables.

- **env:** `AF_SETUP_SESSION_ID`, `AF_SETUP_SESSION`, `AF_SETUP_SOURCE` (the
  source checkout — also the working directory), `AF_SETUP_MODE`
  (`local`|`remote`), `AF_SETUP_HOST` (the picked host name, when set), and
  `AF_SETUP_DEST` — a payload staging dir whose contents af copies into the
  fresh worktree before hooks run. For a remote session with an ssh route
  it is a path ON THE HOST, created through the session's own connection;
  reach it through the route below rather than assuming a filesystem you
  share. When NO `AF_SSH` route is exported — every local session, and an
  off-box runtime with no ssh transport such as `backend = "docker"` — it
  is a daemon-local path af transports itself, so plain `cp`/`mkdir` against
  it is always safe.
- **ssh route:** the same `AF_SSH` / `AF_SSH_DEST` / `AF_SSH_FULL` contract
  `move_cmd` uses — the session's own connection, for host commands and
  `rsync -e` alike. Only an af-composed transport (`backend = "ssh"`) earns
  the `AF_SSH`/`AF_SSH_DEST` split; a free-form `sandbox.ssh` command sets
  `AF_SSH_FULL` alone, and a session with no ssh transport (local, docker,
  hook) sets none — for docker, af copies the daemon-local `AF_SETUP_DEST`
  into the container once the script finishes. See the move-script contract
  above for the quoting idioms — the variables are shell command lines,
  never expand them unquoted.
- **failure:** a failing entry does not block the session. It is recorded on
  the session row as `af setup hook failed: <entry>: <status>` — on every
  surface like the callback notice — with the full output retained in a hook
  log the note names.
- **confinement:** the script is operator-controlled and is NOT confined by
  af on the remote host — whatever the new machine needs, it can do. Keep
  `examples/hooks/session-setup.sh`'s discipline (writes only into
  `AF_SETUP_DEST` and `HOME`) unless you mean to change the host.

See `examples/hooks/session-setup.sh` for a documented example covering
`.env*` copies, selected uncommitted files, and a host command.

## Session-scoped account sync (listed hosts)

> **Status:** `--account` and `default_accounts` are admitted on an ssh session
> placed on a listed host (W7.4). On any other target an explicit `--account` is
> refused at admission with the remedy, and a default account is not applied.

On a host in the global host list (`[hosts.<name>]`), af copies the session's
selected account into **that session's own scope** — `<session dir>/account` on the
host — and points the agent at it with the agent's own variable (`CLAUDE_CONFIG_DIR`,
`CODEX_HOME` or `GEMINI_CLI_HOME`, and `XDG_DATA_HOME` for devin, which has no
variable of its own). It never writes the remote user's global agent
config, so the host's own login is neither read nor replaced.

- **Only credential files travel** (claude `.credentials.json`, codex `auth.json`,
  gemini's OAuth files, devin's `devin/credentials.toml`) — not history, settings or skills (af's own
  `agent-factory` skill is the exception: it rides the swap archive for codex and
  gemini when the session's provisioned policy snapshot grants
  `global_agent_skills` — a later live grant or revocation is not what the swap
  acts on, since a swap does not refresh that snapshot). They are sent over the
  ssh session's stdin as an archive, so no secret appears in a command line, a
  script or a log.
- **devin runs in-process under an account.** Its scope is its data home, and devin
  keeps its background daemon's socket there; under a `<session dir>/account` path
  that socket can pass the platform's unix-socket length limit, which devin refuses
  to start with. So an account-scoped devin launch adds `--process-model
  in-process` (devin 3000.13.4 or newer), and the session's devin process ends with
  its pane. Commands devin runs inherit the scope as `XDG_DATA_HOME` too.
- **Only to a listed host.** The licence to send credentials is the host-list
  entry, which only the operator writes. A target a repository named (its `[ssh]`
  section) or a free-form `sandbox.ssh` command is refused before anything is sent.
- **The licence is checked at every send, against the entry as it is then.** Before
  credentials are sent (at create, at restore, and at an account handoff or limit
  failover) af compares where the session's connection logs in with what
  `[hosts.<name>]` says now: its `host`, `port` and `user`. If the entry was removed
  or now names another machine, port or user, nothing is sent and the refusal names
  the edit that restores it. Three spellings compare equal: letter case in the
  host name, port 22 written out, and a `user` that is the login ssh would use
  anyway. A trailing dot on any name is a different spelling and refuses
  (`box1.example.` is not `box1.example`), because whether the two name one
  machine depends on the resolver's settings, which af does not control. Changing `identity_file`, `host_key_verification` or
  `workspace_root` does not refuse. Reading credentials back and removing them at
  teardown still works after an entry is removed, so they can always be taken off a
  host. The comparison is on the entry's text, not on a resolved address: if DNS
  re-points a name while its entry stays unchanged, af does not detect it, and a
  running session keeps using the address it was provisioned on.
- **claude and codex get an access-token-only copy, and the daemon refreshes it.**
  These two agents replace their refresh token on every refresh and revoke the
  whole login when a used one is presented again, so every extra copy that can
  refresh is a way to log all of them out (#8340). Their off-box scopes therefore
  never receive a refresh token. Every send (at create, restore, handoff, and the
  reconcile's push) carries the registry file with every refresh token removed:
  for claude, the login's and each MCP server's; for codex, `refresh_token` is
  blanked, because its format requires the key. A send whose file cannot be
  reduced this way is refused. While any off-box scope carries the account, a
  paused one included, the daemon refreshes the registry copy 30 minutes before
  the access token expires. It uses the agent's own token request and the agent's
  own lock, and a successful refresh is pushed into every scope within seconds.
  A sync-in or handoff that finds the token close to expiry refreshes it first.
  A paused sandbox gets the current copy when it resumes, before the operation
  that woke it reaches the agent. Nothing a scope writes to these files comes
  back: the scope converges to the registry's copy, and teardown and handoff
  write nothing back. When the last off-box scope on an account goes away, the
  daemon stops refreshing it, with no final refresh, and local sessions refresh
  it themselves again. An MCP server logged in inside the scope lasts one token
  lifetime, then needs logging in again. The daemon does not refresh claude on
  macOS, which keeps its live login in the Keychain, or codex with
  `cli_auth_credentials_store` set to anything but `file`.
- **Other agents' refreshes are written back — as a versioned compare-and-swap from a bounded
  stream.** af remembers the version (a content digest) of each credential file it
  synced into the session. A file the agent did not change is never written back, and
  a changed one replaces the registry copy only while the registry still holds the
  version this session synced in: if another session on the same account refreshed it
  first, or the account was removed, the write is skipped and logged, so a stale
  snapshot can never overwrite a fresher one. The host is untrusted, so its archive is
  read under a hard byte limit while it streams — the command is killed when the limit
  is crossed — and a truncated, oversized or malformed archive is refused whole. The registry is
  replaced ONLY from a fully validated archive: the host command's exit status is
  tar's own (a file that shrank while it was read fails the read), the archive must
  close with tar's end-of-archive marker, hold each allowlisted file exactly once with
  a size matching its header, and carry no empty or NUL-padded content; any failure
  keeps the existing credentials. The byte bound is tar's own arithmetic, so a
  credential at the size cap is accepted.
  Replacement is atomic, mode 0600, credential files only. Teardown writes back one
  last time, then removes the scope. A refresh that loses the race stays on the host
  and is discarded with the session.
- **Refreshes reach every live session on the account.** On a ticker the daemon
  reconciles each live session's scope: the bounded pull commits a refresh its
  agent wrote, and where the registry then holds something newer — another
  session's committed refresh, or the daemon's own refresh of a claude or codex
  login — it is pushed into this scope. A pull commit is
  gated twice before it can land: the pulled file must look like a refresh of
  that account — it must parse as the agent's format and name the same account
  as the registry copy, so garbage or a credential that names another account
  is refused, logged, and never reaches a sibling session (devin's file, in which
  nothing rotates, must decode to the registry copy exactly: every optional key
  its format defines redirects the key or devin's updater, so an added one is
  refused too); the same check guards every credential's last write-back at
  teardown, and the write-back on handoff `--account`'s outgoing-account path
  (#8287) — and the host must still hold the live send licence, so a host taken
  off the list keeps a
  reachable, removable scope but commits nothing and is sent nothing new. The
  push is
  conditional and lossless: the host moves each destination aside, re-proves
  the displaced file's digest against what the pull observed, then links the
  staged copy into the emptied path — atomic no-clobber, with the same
  guarantee on filesystems without hard links (a noclobber create, never a
  rename that could clobber) — so
  an agent write at any point in the window either fails the re-proof or wins
  the path back. No host-side write is ever silently clobbered: the
  stale-never-wins rule runs in both directions. A credential the agent
  deleted from its scope is restored the
  same way (absence needs no proof, since nothing is overwritten). Each session
  converges independently under its own lock, the registry is the hub, and first
  committer wins; propagation takes on the order of a reconcile tick rather than
  a session lifetime. A reconcile never runs during a teardown, a swap, or any moment
  the account's identity is in doubt (an in-flight swap's durable record fences
  it), and a workspace rebuilt after a daemon restart re-arms its baseline
  wherever host and registry already agree — where they diverge and no
  baseline can order them, the registry is the designated authority and the
  scope converges to its copy, so a file can never silently stop syncing.
- **`handoff --account` and limit failover work on a listed host.** The new account is
  staged beside the live scope while the old agent still runs; the agent-server then
  stops the agent, moves the old scope aside, moves the new one into place and starts
  the agent again, so the old agent never writes into the new account's files. The old
  account is written back (the same compare-and-swap; nothing comes back for claude
  or codex) and removed. The agent keeps its
  identity environment from launch, so the swap is within the **same agent** — a
  cross-agent `--to` with `--account` is refused. The replacement starts a **fresh
  conversation** (a transcript lives in the old account's store) and is told so, with
  the session's task. Every refusal (an unlisted host, an unattributed command, an
  account of another agent, an older sandbox without the route, or a session already
  fenced by an earlier indeterminate operation) happens before anything is stopped or
  staged. When the agent-server advertises `account-swap-scoped-stage` the stage
  lands at a path unique to the swap (`account.next.<swap-id>`), so an
  out-of-order stager can never produce the directory a still-queued request's
  rename will consume; an agent-server that predates the feature still swaps
  through the shared `account.next` spelling, and one whose feature set cannot
  be read is refused rather than staged at a path its rename may not look at —
  the swap-id marker check at rename time is defence in depth under either.
  Before the request crosses to the host, the session row durably records the
  minted swap id as in flight; the record itself fences every lifecycle gate —
  a further swap, recovery, reprovision — and is written to disk so an older
  daemon sees the same row as startup-unknown and leaves it inert rather than
  silently unfencing it. A daemon that died while the request was queued or its
  response was in transit therefore reloads a fenced row that knows WHICH swap
  to ask about, and reconciles that id on reattach before anything binds,
  provisions, launches, or is admitted. A failure inside the host puts the old
  scope back, and the stage — the new account's credentials — is removed through
  the agent-server's serialized discard route where the server offers it, or an
  ordered remote cleanup where a request can provably no longer be in flight.
  Stages no live record names — one a dead daemon left before its record
  landed, or one an older build left — are swept when the session reattaches
  after a restart, through the same serialized discard, which removes a stage
  only when its marker names the swap being discarded or it carries no marker
  (#7799); on an agent-server too old for `account-swap-discard` they are left
  for teardown rather than removed unordered. If the swap's own response is
  lost, af reconciles the session's durable record from
  the agent-server's terminal status under the swap's minted id: a status naming
  an earlier swap (or an anonymous pre-identity record) never proves this swap,
  so the staged scope is discarded on the server — serialized with the swap
  itself — and the status is re-read once. A committed answer lands the swap with
  an unconfirmed start; a definite refusal or a rolled-back status leaves the old
  account live; anything else fences the session as startup-unknown — relaunch,
  reprovision, recovery, archive, and any further swap are refused until a
  daemon restart re-runs the same reconcile on the live agent-server, or the row
  is removed with `af sessions kill`, which the fence always admits. Those are
  the only two exits: no operator verb lifts the fence, pending the owner's
  decision on whether one should exist (#7797). The fence clears only on a definite
  verdict — pane liveness alone never clears it — and the fence error names an
  agent-server too old for `account-swap-discard` so it can be upgraded:
  upgrading prevents a recurrence but cannot establish the already-lost swap's
  outcome.
- **Sessions on one host share its ssh user**, so they can read each other's
  workspaces and synced credentials, exactly as local worktrees share one user
  today. A Unix user per session is a later hardening, not part of this contract.
- **The scope is the agent's config root on the host,** so its per-path state —
  claude's `projects/`, codex's `sessions/` — lands inside the session dir with
  it, never in the remote user's global agent config, and leaves the host with
  the scope at teardown.
- **Codex starts on its own workspace's trust, and nothing more.** The scope
  holds only `auth.json`, so before codex starts af appends one table to the
  scope's `config.toml` — `[projects."<the session's workspace>"]`
  `trust_level = "trusted"` — after anything `sandbox_agent_config` placed there,
  and never over an entry already present. That is the trust af would otherwise
  answer on codex's folder-trust screen. Nothing approval- or hook-related is
  seeded, and none of it rides back to the account. Codex's hooks review and its
  approval prompts still appear unless the codex command itself opts out —
  `--dangerously-bypass-hook-trust` skips the review, `-a never` (or
  `--dangerously-bypass-approvals-and-sandbox`) the prompts — which you set with
  `program_overrides.codex`; af never adds either. An account-scoped session
  accepts those flags and few others: see
  [Run unattended on an account](usage-limits.md#run-unattended-on-an-account)
  for a working command. While one of those screens is
  up, af holds prompt delivery and sends no key: a send is refused with the
  reason, and a create whose prompt cannot be delivered fails with it.

**Operator-selected agent config.** The global-only `sandbox_agent_config` key
(`agent:file` entries from a closed set: `claude:settings.json`, `claude:CLAUDE.md`,
`claude:.claude.json`, `codex:config.toml`, `codex:AGENTS.md`) lists agent
personalization af places in that same scope — read from the operator's own agent
home on the daemon machine, written beside the synced credentials, one way, and
removed with them. It applies only to an account-scoped session whose target
licenses account sync — a listed host, or a `provision_cmd` hook sandbox its
project opted in via `[hook_credentials] agent` (see below); a repository can
never set it. A copied codex `config.toml` is rewritten to
the file credential store so it cannot override the session's account. A declared
file af cannot place — missing, unreadable, not a regular file, unparsable, or
pushing the placement archive over its 64 MiB bound — is skipped rather than
failing the provision, and the
skip is not silent: the session row carries one `agent:file: <reason>` entry per
skipped file in `agent_config_skipped`, surfaced on `af sessions get`, the TUI row,
and the web view until a later provision or account swap places every file.

For `provision_cmd` (remote-hook) hosts — not `[hosts.<name>]` entries, so a
host row can never license one — the opt-in is a `[hook_credentials]` table
holding two booleans, settable only in the global config or a personal project
config (a checked-in value is a load error): `push` lends push credentials to
hook sandboxes — see
[Push credentials (provision_cmd hook sandboxes)](#push-credentials-provision_cmd-hook-sandboxes)
below — and `agent` lends the session's registered account — synced in at
provision, kept in step with the registry while the session lives, removed at
teardown — for whichever agent the session runs.

## Push credentials (listed hosts)

On a host you opt in, a session can `git push` its origin and run `gh` (for
example `gh pr create`) **as you**, with the daemon machine's own GitHub login. No
secret is stored on the host: each time git or gh needs the credential, the session
asks the daemon for it over the session's own af callback.

Opt in from the global config. A repository can never set these, and checked-in
values are a load error:

```toml
[hosts.box1]
host = "box1.tailnet.ts.net"
push_credentials = true

# The free-form sandbox.ssh target has its own switch.
[sandbox]
ssh = "ssh box3"
push_credentials = true
```

**Opting a host in trusts the machine.** Every session on a host runs as the one
ssh user af connects as. So anything that has ever run as that user, or ever will,
can read a session's callback file and ask for its push credential as that
session. So can any login on the machine that can reach that user's files, such
as one that can sudo, or root. That includes your own sessions, a repository's
hooks and build scripts, and a process left behind by a session that has since
ended, including one from before you opted in. Neither archiving a session nor
killing it reaps a process its hooks detached. af taints a machine whenever it
places code you didn't place there (below). It can't see what ran there before
it kept those records, or outside af, so it can't prove that no such process
exists.

So opt in only a fresh, dedicated machine that runs nothing but your own af
sessions, and opt it in from the moment you list it. A listed host that isn't
opted in is one other sessions may start sessions on. One command does both:

```bash
af hosts add build af-push@build.tailnet.ts.net --push-credentials
```

Per-session Unix users would remove this
([#6432](https://github.com/sachiniyer/agent-factory/issues/6432)).

Both are off by default, so listing a host never opts it in. The daemon reads them
on every request: turn one off, or remove the host, and the next request is
refused. Turning one on wires the sessions created or restored after it; a session
already running keeps the wiring it was provisioned with until its next restore. This covers https GitHub origins, meaning `github.com` or the enterprise
host the daemon's `GH_HOST` names. An ssh origin keeps using the host's own ssh keys.

- **Only sessions you created.** A session started from inside another session,
  for example by an agent running `af sessions create` through its af callback,
  never gets push credentials. Neither does a session af has no record of who
  created, such as one from before af kept that record: re-create it to make it
  eligible.
- **Only a machine no code you didn't place has run on.** When af places code
  you didn't place on a machine, it records a *taint* on that machine first,
  before any of the code can run, whichever login it runs as. That covers:
  - a session started from inside another session;
  - one on a repository's own `[ssh]` target;
  - a create that failed after its hooks ran;
  - a re-provision of any of these;
  - a session from before af kept these records.

  A tainted machine gives no push credentials, and can't be opted in, until you
  recreate or wipe its users and run `af hosts reset-trust <name>`. Nothing
  else clears a taint: not killing the session, not archiving it, not
  restarting the daemon. `af hosts check` and `af doctor` show each taint, the
  session that made it, and an entry id; `af hosts reset-trust --entry <id>`
  clears that one entry. A session a sandbox credential starts on a listed host
  is a session started from inside another session: it records the sandbox as
  its creator, is never itself push-eligible, and taints the machine like any
  other. While any
  host is opted in, af also refuses to place code you didn't place on a machine
  it can't identify, rather than guess. One placed while nothing was opted in is
  kept as an *unconfirmed* taint. Since af can't show it ran on another machine,
  no host gets push credentials, or can be opted in, until you clear it with
  `af hosts reset-trust --entry <id>`. That holds however a host was opted in,
  editing `config.toml` by hand included. A reset is durable: restarting the daemon
  doesn't bring a cleared taint back.
- **One machine, compared carefully.** af treats two hosts as one machine when
  a name matches or an address does. Case, a trailing dot, and a short name for
  a full one don't matter. Addresses count as configured, as af's ssh dialed
  them, and as DNS resolves them. A `sandbox.ssh` command's destination is the
  one `ssh -G` reports, so your ssh config's `HostName` counts. An opted-in host
  whose name doesn't resolve, or a `sandbox.ssh` that ssh can't confirm (a
  `ProxyCommand`, a wrapper script, shell syntax), gets no push credentials.
  Each placement is its own taint. A reset by host clears only taints whose
  every recorded address is that host's, so a name that moved between machines
  never clears the other machine. af can't link two literal addresses of one
  machine that no name connects.
- **Only through the session's own connection.** Every af callback, not only
  this one, is accepted only through the requesting session's own ssh forward.
  A callback credential copied out of a session directory doesn't work through
  any other session's connection, on the daemon's network listener, or from off
  the host. A `sandbox.ssh` that shares one `ControlMaster` connection between
  sessions can't carry af callbacks for the sessions multiplexed through it,
  and the daemon log says so when it refuses one.
- **Only the machine you opted in.** The opt-in follows the machine the host
  entry named when the session was placed: its host, user and port. Re-point
  `[hosts.<name>]` at another machine, or change `sandbox.ssh`, and sessions
  still on the old one stop getting it. A different `identity_file` doesn't
  count, because it changes how af connects, not where. The licence compares
  the entry as configured, so a DNS or `/etc/hosts` change that points the same
  name at another machine isn't detected.
- **Where the token comes from.** It's the daemon machine's own login: its `GH_TOKEN` /
  `GITHUB_TOKEN` (or `GH_ENTERPRISE_TOKEN` / `GITHUB_ENTERPRISE_TOKEN` for an
  enterprise host) when set, and otherwise `gh auth token --hostname <host>`. That
  `gh` is found on absolute `PATH` entries only, so no working directory can choose
  it. The token is read fresh on each request and kept in memory for at most a minute, so a re-login or a
  rotation on the daemon machine reaches every session. With no login there, git
  reports `af: no push credential: the daemon box has no GitHub login for this
  origin's host`.
- **How git and gh find it.** At provision, and again at restore, af writes into
  the workspace's **repo-local** `.git/config` and never into `~/.gitconfig`:

  ```
  credential.https://github.com.helper =       # empty: resets the helper list
  credential.https://github.com.helper = !'<session dir>/af' internal git-credential --session-dir '<session dir>'
  credential.https://github.com.useHttpPath = true
  ```

  It also writes a gh shim at `<session dir>/gh`, first on the session's `PATH`, and
  `push-origin.json`, a non-secret record of the origin. The empty reset is
  load-bearing. Without it, git would also hand the token to the host user's own
  global credential helpers, and `credential.helper=store` writes it in plain text
  to `~/.git-credentials`.
- **What git gets.** A credential for the session's **own origin repository**
  only, checked against the daemon's checkout, never against anything the host
  says. A submodule, a re-pointed `origin`, or a script pushing to another
  repository gets nothing.
- **When af can't supply it**, because the switch is off, the daemon machine
  has no login, the daemon is unreachable, or one of af's own pushes is
  running, the helper asks the host user's **own** git credential helpers
  instead, and then the host user's own `GH_TOKEN` / `GITHUB_TOKEN` (or the
  enterprise pair). It asks them from outside the workspace, with prompts off
  and the session directory off `PATH`, in the order git used before af was
  wired in. A host login therefore keeps working, and af's token still never
  reaches those helpers: inside that fallback the gh shim fetches nothing, and
  the token it gives a `gh` process is removed before any host helper runs and
  is never mistaken for the host's own. If
  they have nothing either, git stops rather than prompting, and says why.
- **What gh gets.** The shim runs the host's real `gh`, found on absolute `PATH`
  entries only. The token goes into that one process's environment: `GH_TOKEN`,
  or `GH_HOST` plus `GH_ENTERPRISE_TOKEN`. So **gh carries the daemon machine's
  full GitHub login**, exactly as `gh` does on a local worktree. af scopes git to
  the session's repository but can't scope gh. To limit it on GitHub's side today,
  log the daemon machine's `gh` in with a fine-grained personal access token
  limited to the repositories and permissions you want.
- **When it stops.** Archive, kill, reap and replacement all revoke the session's
  af callback, so the helper stops working at once, even if the host is
  unreachable. The wiring left in a preserved workspace is inert, and kill removes
  it with the session directory. A restore applies or removes the wiring according
  to the switch at that time. A daemon restart re-derives the same callback, so
  pushes keep working after reattach.
- **af's own pushes don't get it.** The automatic preserve-push that Lost recovery
  and limit failover run is refused the credential while it runs. If that push
  doesn't confirm success, the refusal stays for as long as that runtime's
  callback credential lives, a daemon restart included. Those pushes keep using
  whatever login the host has of its own, so this feature changes no push af
  makes on its own. `af sessions archive --push` and the agent's own
  pushes are answered.

**What this protects against, and what it doesn't:**

| Who | Gets the token? |
|---|---|
| Another session on the same host | **Not through af.** Its wiring names its own session directory, the daemon answers it only for its own origin and only through its own forward, and the token is never stored on the host. While the host is opted in, af has placed no code you didn't place on its machine since the last reset: it refuses to, and answers nobody on a machine where such code ever went. **But** sessions on one host share its ssh user. Any process running as that user can read a session's `0600` `af-callback.env`, connect to that session's own socket, and ask as that session, for that session's origin, until that session ends. That includes one of your sessions, or something a past session left running. That is the trust opting in grants (above). A Unix user per session would close it ([#6432](https://github.com/sachiniyer/agent-factory/issues/6432)). |
| A repository running on a host you didn't opt in | **No.** A session it creates through af is never eligible. A machine one ran on is tainted: no push credentials, and no opting it in, until you recreate or wipe its users and run `af hosts reset-trust`. |
| Programs the agent runs (a Makefile, a script, a repository's git hooks) | **Never handed it.** af puts the token in no environment, command line or file of theirs. They run with the agent's authority, so they can run `git push` or `gh` themselves, exactly as on a local worktree with your `gh` login, and git is answered only for the session's own origin. |
| Commands af runs itself | **The same, stated plainly.** `post_worktree_commands` and process tabs run in the session after provisioning has wired the helper and the shim and the callback is up. While the switch is on, they can call the helper or `gh` like any program in the session, and none of them is handed the token. `on_archive_command` for a sandbox session runs on the daemon machine, after the archive has revoked the callback, so it never sees the credential. |
| Other users on the host | **No.** The session directory is `0700`, the callback file and socket are `0600`, and the token is never on a command line. Root on the host is trusted, as for synced accounts. |
| A copy of the workspace or session directory | **No.** Neither the workspace nor `.git/config` holds a secret. The callback credential in `af-callback.env` is accepted, on every af route, only through that session's own forward. So it is useless through any other session's connection, on the network listener, or off the host, and it stops working when the session ends. |
| A compromised host you opted in | **Yes**, for its live sessions' origins, with gh carrying your full login. Turning `push_credentials` on means you trust that host with your GitHub authority. |

Not covered yet: cloning a private repository through the helper on a listed host
(the af callback comes up after the clone, so the host still needs read access of
its own — a `provision_cmd` hook sandbox's clone *is* covered; see below) and ssh
origins. To lend a narrower token than the daemon machine's login, see
[Token source for lent push credentials](#token-source-for-lent-push-credentials).

## Token source for lent push credentials

By default, push credentials lend the daemon machine's own GitHub login, and `gh`
in the sandbox carries all of it. To lend a narrower token instead, for example a
fine-grained token scoped to one repository, name a **token source** in the
machine-local config. Use one of:

```bash
# A file holding the token on one line.
af config set hook_credentials.push_token_file /home/me/.config/af/widgets-token
# Or a command that prints the token on one line.
af config set hook_credentials.push_token_command 'pass show github/widgets-token'

# Per project. The project's source replaces the global one for that project.
af config set --project /path/to/repo hook_credentials.push_token_file /home/me/.config/af/widgets-token
```

The rules:

- **Only the source.** When a source resolves for a session's project, every
  credential af lends that session uses only that token: the provision-time
  clone (and the clone or fetch of a restore, a re-provision and a
  `workspace_seed` adopt), `git push`, and `gh`. This holds on every placement
  that lends push credentials: a `provision_cmd` hook sandbox, a listed host
  and the `sandbox.ssh` target. The source does not turn anything on.
  `hook_credentials.push` (or a host's `push_credentials`) is still the opt-in,
  and with no source set nothing changes.
- **Fails closed.** If the source can't be used, the request is refused with
  the setting's name and the reason, and af never falls back to the daemon's
  own login. Refused cases: the file is missing, is not a regular file (a
  symlink is refused), is not owned by the daemon's user, or is readable or
  writable by group or others; the command can't start, exits non-zero or
  takes longer than 10 seconds; the value is empty, more than one line, or not
  a single printable token. On a provision this fails the create or restore
  instead of cloning unauthenticated.
- **Read at every request.** Nothing is cached, so a rotated file or a
  changed, added or removed setting takes effect on the next request with no
  restart. A request that races a config edit is refused rather than answered
  with the source the edit replaced.
- **The file** must be named by an absolute path, and must be a regular file
  owned by the daemon's user, mode `0600` or stricter. This is the same rule
  af applies to its operator env file.
- **The command** runs on the daemon machine with `sh -c`, like `move_cmd` and
  `on_archive_command`. It runs from `/`, in the daemon's environment, with an
  empty stdin, and its whole process group is killed at the 10-second
  timeout. Only the first 4 KiB of its stdout is kept, and its stderr is
  discarded, never logged or shown.
- **One source per file.** Setting both `push_token_file` and
  `push_token_command` in the same file is a load error. Across files, a
  project's source wins whole: a project that sets a command doesn't inherit
  the global file. A blank value means not set, so a project whose own
  leaf is blank still uses the global source, never the daemon's login. To
  clear one, set it to `''` (or `af config unset --project <path> <key>` for
  a project).
- **Never checked in.** Like the rest of `[hook_credentials]`, a value in a
  repository's `.agent-factory` config is a load error.
- **When af can't tell which project.** If a session's project config can't
  be read at the request, af lends the daemon's login only while no source is
  configured anywhere, globally or for any project. Otherwise it refuses,
  because the source you named may be that session's.

The token itself is held only in the daemon's memory for the request. It is
never put in an argument, a file on the sandbox, a log or an error, and git's
output from a failed clone or fetch is scrubbed of it. `af config get --repo
<path> hook_credentials.push_token_file` (or `push_token_command`) shows the
source a project resolves to. `af doctor` lists the global source and each
project's own, and warns about a token file the daemon would refuse. Neither
ever shows a token, and `af doctor` doesn't print a command's text. An `af
bug-report` bundle replaces `push_token_command`'s whole value with a
redaction marker.

Docker sandboxes are never lent push credentials, so a token source doesn't
apply to them. A Docker session authenticates with whatever its image,
`docker.run_args` or `session_env_passthrough` give it.

## Push credentials (provision_cmd hook sandboxes)

A session on a `provision_cmd`-provisioned hook sandbox
([remote hooks](remote-hooks.md)) can be lent the same credential: its clone of a
private https GitHub origin at provision, and `git push` / `gh` inside the live
session — all as the daemon machine's own GitHub login, none of it stored on the
sandbox.

Opt in per project, or globally for every project, from the machine-local config
only. A repository can never set it, and a checked-in value is a load error
(exactly like `push_credentials`):

```bash
af config set hook_credentials.push true                    # every project
af config set --project /path/to/repo hook_credentials.push true   # one project
```

Turn it off the same way with `false`. `af config get --repo <path>
hook_credentials.push` shows the value a project resolves to; `af doctor` shows
when the global opt-in is on. The daemon re-reads the licence on every request:
turning it off refuses the next request, and a restore without it leaves the
workspace unwired.

**How the trust model differs from a listed host.** There is no machine to opt in
and no taint ledger: the sandbox is made for the one session and retired with it
(`provision_cmd` / `delete_cmd`), so the rules a long-lived machine needs do not
apply. What the opt-in grants instead:

- **Anything in the live sandbox can use your GitHub authority for that
  session's own origin.** The credential arrives per use over the session's af
  callback (or, for the cold clone, or a `workspace_seed` adopt's
  `git fetch origin`, through the ssh channel af itself is running). While the
  session is live, every process inside the sandbox —
  the agent, its hooks, anything it spawned — can ask for the credential the
  same way the session does. Opt in only a project whose hook sandbox you trust
  with your GitHub login for its repository.
- **The project's `provision_cmd` chooses where the credential goes.** The
  opt-in licenses the project; the destination is whatever that repo's
  `remote_hooks` resolves to — checked-in `.agent-factory/config.json`
  included, since it shadows the machine-local project config. That hook runs
  on this machine **as you** on every provision and restore, so opting in
  trusts the repo's hook script with your full local login — a capability it
  already holds, independently of the credential af lends to the sandbox it
  returns. The **global** `af config set hook_credentials.push true` extends
  exactly this grant to every registered project's hooks.
- **A hook create from a lane is an exec-capable verb.** When one session
  creates another through `af sessions create --backend hook`, the project's
  `provision_cmd` runs locally on the daemon host — the create is a verb that
  executes repo-chosen code on this machine whether or not the lane lands
  credentialed.
- **Sessions created by another session are covered.** A lane's agent can
  dispatch further lanes to the project's hook sandboxes, and those sessions get
  credentials under the same project opt-in. (A sandbox-credential create on a
  *listed host* remains ineligible — the listed-host rules above still apply
  unchanged.)
- **The clone is covered.** `af`'s own provision-time clone of a private https
  GitHub origin is lent the credential straight from the daemon — no callback,
  no disk, no argv. With `workspace_seed`, the adopt's `git fetch origin`
  against the repointed `origin` is too (same credential path).
- **`launch_cmd` hook sessions are not covered.** That contract hands the
  transport and workspace to the hook script, so af neither clones nor wires
  the callback into it.
- **Access ends with the session.** Kill, archive and reap revoke the callback
  and the wiring goes with the sandbox or the session directory; a request from
  a dead session's callback is refused.

Everything else is the listed-host model: https GitHub origins only, the
session's own repository only, the token fetched fresh per request from the
daemon machine's `gh` login (never in argv, logs, the provision JSON, or any
file on the sandbox), `gh` carrying the full login, and `af`'s own pushes never
receiving it.

## Archive and restore

For the disposable sandbox backends (`docker`, `ssh`, and `sandbox`), a **push**
archive (`docker`/`hook` by default; `ssh`/`sandbox` with `--push`) is **push/pull
of the session branch** — the durable workspace is the branch on GitHub
(`origin`), not the sandbox:

- **Archive** (`af sessions archive` for `docker`/`hook`, or `af sessions
  archive --push` for `ssh`/`sandbox`) pushes the session branch to `origin`,
  then tears the sandbox down (reaps the container / removes the remote session
  dir + closes the tunnel). The session record is preserved as an inert
  **Archived** row — restorable, but consuming no container or remote process.
- **Restore** (`af sessions restore`) re-provisions a **fresh** sandbox that
  clones the pushed branch back, restarts the `af agent-server`, and relaunches
  the agent. The session resumes from the pushed branch state.

**A session whose branch already exists on `origin`** (#5571 W8.7). On every
backend, local included, and also in a `provision_cmd` sandbox that adopts a
`workspace_seed`, a create continues a branch of the session's name that
already exists on `origin`, as long as it holds work that origin's default branch
does not contain. af makes the session branch from it, so a later archive push
is a fast-forward. Before this change it started a second branch of the same
name from the default branch, and the push was rejected. `af sessions create`
then prints a note naming the branch, and the session row carries
`continued_origin_branch`. A merged leftover starts from the default branch as
before: one the default branch already contains, or one squash-merged so that
merging it would change nothing. On a local create af also confirms with
`git ls-remote` that origin still has the branch at the commit your checkout
remembers. `git fetch` does not prune, so a branch deleted on origin is not
continued from its stale tracking ref, and af leaves that ref alone. af never
deletes or rewrites a branch on your remote: kill removes only the local
branch af created.

The `ssh`/`sandbox` `af sessions archive` default instead **preserves the
workspace on its host** (W8.5): the agent stops and the session directory is kept
where it is — nothing is pushed, committed or reaped — and restore **reattaches**
that workspace (W8.6), so the branch, worktree, index and ignored files come back
exactly as archived. The agent resumes its conversation only when its provider
store survives the archive: a session run under a synced account has that account
directory removed on archive (the credential teardown the reap would do), so
restore finds no transcript and starts a fresh conversation, while a session
with no synced account keeps its provider store in place and resumes.

The **push archive** is the same flow for every off-box backend (it is written once
against the runtime seam); the preserve/reattach path is an `ssh`/`sandbox`-specific
alternative *implementation* of the same capabilities. Either way
`docker`/`ssh`/`sandbox`/`hook` match `local` on the lifecycle capabilities —
`Archive` and `Recover` are both supported. All four are declared off-box in one
place (`backendProvisionsOffBox`), and all four share a single capability
declaration, so none of them can differ from the others in those capabilities
without that being a deliberate change. Parity is not total: they declare
`TabManagement` off (and `Handoff`, which an ssh or sandbox session's agent-server lifts when it advertises `agent-swap`). The static declaration is the floor: an
off-box session whose agent-server advertises `tab-api` lifts `TabManagement` and
serves shell and process tabs off-box too. Without that advertisement an off-box
session carries only its agent tab plus HTTPS web tabs (the one metadata-only kind
admitted off-box; a loopback target is admitted because off-box runtimes relay
loopback through the agent-server) and docs tabs. A **Lost** sandbox session (one whose
sandbox answered that its agent is gone) is reachable, so recovery **relaunches
the agent in place**: the sandbox's agent-server stops the agent (if it is still
running) and starts it again in its existing workspace with the provider's resume,
rebuilding the worktree if it was deleted: on the recorded branch when that
branch still exists (its tip is kept), or — when the branch is gone too — by
recreating it from the recorded base commit (falling back to the origin default
branch, then `HEAD`), which is only attempted when the agent's exact recorded
conversation can be resumed; otherwise the rebuild is refused and the session
stays Lost. A rebuilt worktree runs the repository's `post_worktree_commands`
again, so installs or builds with side effects repeat on that recovery. When the
worktree still exists, the branch, the tree and any uncommitted work are untouched
and no hooks re-run. Either way nothing is pushed,
reaped, re-cloned or re-provisioned. The same relaunch serves `retry-limit` on a
dead agent — and reports back whether its respawn resumed the session's own
conversation, which is what the retry's `conversation` answer relays (a
re-provision, or a sandbox build too old to report, answers not-carried instead). A sandbox built before the relaunch route existed (it advertises the
`relaunch` feature on `/v1/health`) falls back to replacing the sandbox: recovery
then pushes its work to `origin` first (anything unpushed would be destroyed by
the re-clone) — and refuses to replace if that push fails. Unreachability alone
is not death — it does not mark a sandbox Lost, and restore refuses to replace a
sandbox it cannot reach.

When the agent had already exited, the relaunch first stops what it left running
in the sandbox (#8851). This includes background commands it started detached, such
as a script looping on `sleep`, a dev server, a file watcher, a `nohup` job, or a
tmux server the agent started itself, along with that server's panes. It stops a
process only when the process carries this session's own markers and exactly the
launch generation of the agent that exited. Each relaunch writes one log line that
names what it stopped, by pid and command name only. A process from another launch,
another af home, or a pane of a tmux server that does not carry those markers is
left alone, and the relaunch refuses rather than start a second agent beside it.
The refusal says what to do. af retries for a few minutes (six attempts) and
then stops. If it still fails, stop the processes the refusal names from a shell
tab in the session, then restore the session. A shell tab opens only while af
still has the session's connection and agent tab, so not after a daemon restart.
Killing the session also clears them, but any work in its sandbox that was not
pushed is lost. If the sandbox's agent-server restarted after the agent exited,
it no longer knows that generation, so the relaunch refuses in the same way. An agent that is still
running is stopped as before.

### Host requirements, credentials and restarts

What the sandbox host needs, and what af does to it:

- **Tools.** `git`, `tmux` (3.2 or newer) and a POSIX `sh` on the
  non-interactive `PATH` of the ssh login (af wraps each remote script in
  `sh -c '<script>'` and sends that as one ssh argument; the `sh` it invokes
  parses the script, not the login shell). The static `af` binary af copies
  over also has to run there: see the glibc rule under
  [Docker](#docker-backend) for the dynamic build.
- **Git identity is repo-local.** After the clone, provisioning writes the
  committer identity into the workspace's own `.git/config` (`git config
  --local`): the operator's `user.name`/`user.email` as git resolves them on
  the daemon host. Each field falls back separately to its placeholder
  ("Agent Factory" for `user.name`, `af@agent-factory.local` for
  `user.email`) only when that field is unset, so configuring just one keeps
  the configured value and substitutes the placeholder for the other. The
  host user's global git config is left untouched.
- **Credentials.** The clone uses value-free GitHub credentials: no token value is
  written into the clone's config. Pushing and `gh` authenticate as you only on a
  host you opted in; see [Push credentials](#push-credentials-listed-hosts). The per-session agent-server token goes
  through stdin into a `0600` file in the session directory, never through argv
  or the environment of a process the agent starts.
- **Callback credential.** For the agent inside the sandbox to call back into
  the daemon (`AF_DAEMON_URL`/`AF_DAEMON_TOKEN`), the daemon's dedicated
  sandbox callback endpoint must be running — `network.listen_addr` and
  `network.require_token` are not involved, so a default (loopback, tokenless)
  daemon already gives sandboxes a working callback.
  When that is not the case the create is **not** refused: the session is created
  without a callback credential and the reason is reported (`callback_unavailable_reason`
  in the backend picker). The credential acts with **local-agent parity** on
  the session, tab, and task surface: whatever `af` verbs an agent running in a
  local session of the same project can call — create sessions on any backend
  the project supports, send prompts, open and manage tabs, add and run tasks —
  the sandbox's agent can call through its callback, bounded to the caller's
  own project. `Snapshot` returns that project (the sandbox-safe projection
  withholds the tmux name and the repository paths); every session and task
  verb resolves inside it; and anything the credential creates records the
  sandbox's session as its creator. What it cannot do is name a daemon-host
  path: project path selectors are replaced by the caller's own project rather
  than resolved, so a `--here` or `project_path` it sends is read as its own
  project, never as another checkout.
- **Daemon restart.** The agent-server is launched detached — under a
  `systemd-run --user` scope where the host runs a *persistent* systemd user
  manager (lingering on: logind otherwise stops `user@UID.service` ~10s after
  the uid's last session closes and takes the scope — and the agent-server —
  with it, which is exactly what this detach exists to survive — so hosts
  whose user does not linger, set with `loginctl enable-linger`, fall through
  to the `setsid`+`nohup` arm used everywhere else) — so it outlives both the
  provisioning ssh session and a daemon restart on the host. On start the
  daemon tries to reattach to it in the background (`ReattachSandbox`): it
  re-dials the tunnel and rebinds the same agent-server, with no re-provision.
  When the answering server is a different build than the daemon — the row's
  runtime outlived an `af upgrade` — it is upgraded in place through the same
  restart path: the daemon's binary is staged, the old process is stopped the
  way a crash stops it (SIGKILL, so the workspace and tmux server it adopted
  are untouched), the persisted launch is replayed against the staged build,
  and the surviving tmux session is re-adopted with the agent's process and
  conversation intact. The skew check is "different build", so an `af
  downgrade` converges skewed servers DOWN the same way — it is as
  destructive to the running rows as an upgrade. A build that cannot be
  staged binds the old server rather than kill it; note a `sandbox.binary`
  pin is itself the staged build, so a pinned row never upgrades in place —
  the skip warning names the pin, and the remedy is to update or unset it.
  What happens next depends on the row:
  - **Reattach succeeds.** The row is live again with the same agent-server —
    same version, or the in-place upgrade above left the new build serving it.
    Nothing is pushed, re-cloned or re-run.
  - **The agent-server crashed but its host is still up** (the host answered
    over a working transport but the agent-server did not, leaving the
    worktree and tmux server the agent runs in alive). When the row recorded
    its launch command and the host proves its recorded agent-server PID is
    gone or has been reused by another program, the daemon reruns that
    persisted command (the token and callback credential it sources are
    unchanged, so the restarted process keeps the session's identity),
    re-dials to the new port, and re-adopts the surviving workspace
    through the ordinary restore path — the existing worktree is kept,
    not re-cloned, so uncommitted and unpushed work on the host is
    preserved either way. The worktree is found where the session's create
    placed it, even after its agent renamed, switched or detached the
    branch: git must register it there, its directory must be that
    registration's worktree, and its HEAD log must record it leaving the
    session's branch. The session keeps its recorded branch whatever the
    agent did, as it does without a restart: the row shows it, and an
    archive pushes HEAD to it, never to a branch the agent renamed or
    checked out. Another worktree at that place, a missing one, or one git
    cannot answer for is refused with the reason, and nothing is rebuilt
    or deleted. When the surviving tmux session reattaches a
    live agent the agent is not re-run at all. When the tmux session is
    gone, a row that recorded no exact conversation id respawns the agent
    in that same workspace (re-running startup on a fresh conversation),
    while a row that did is refused instead — af will not resume the
    agent onto a guessed conversation — and stays needing attention.
    A row that cannot be proven empty — no recorded
    launch command or PID, the recorded PID still alive, or the host
    cannot tell — is reported and left alone, so a slow agent-server is
    never doubled.
  - **Reattach fails at startup** (the host does not answer, or the
    agent-server is not restartable above) for an `ssh`/`sandbox` row that
    persisted a runtime identity. The row loads Lost and not started, with no
    agent-server client. af knows the workspace may still be on the host, so the
    row's probe reads *unbound* (`ErrRemoteSandboxUnbound`), which is not
    evidence that anything is gone. `af sessions restore` reattaches it
    (#5571 W1.6): a host that answers is bound again with nothing re-provisioned
    or re-cloned, and an agent-server the host proves dead is restarted in place
    as above. If the host still does not answer, the restore is **refused** and
    the row is left exactly as it was. The daemon also retries the same
    reattach on its own, in the background: after 1 minute, then doubling to
    every 30 minutes, with at most 4 such attempts running at once across all
    sessions. So the row comes back without a restore once its host accepts
    the connection. Until then the row shows as unreachable with the last
    attempt's error as ssh reported it (a refused login or a changed host key
    included), and it keeps retrying whatever the error: af does not guess
    which failures are permanent. That retry only reattaches: it never
    provisions, clones or reaps. Rows already in this state from an earlier af
    version take the same path. While the restore's reattach runs, the row
    shows the restore in progress and Kill is not offered. If the daemon exits
    during it, nothing of the restore survives: the in-flight operation is
    never written to disk, the row reloads Lost and unbound, and the startup
    reattach and the retry above pick it up again. An agent-server the restore
    had already restarted is recorded before it starts, so it is adopted, not
    started twice. Before W1.6,
    restore refused these rows as "not started", `--force-reap` included.
  - **No reattachable identity** (an `ssh`/`sandbox` row written before the
    runtime identity existed). The row also loads Lost and not started, and
    carries the "not provisioned" sentinel (`ErrRemoteSandboxNotProvisioned`).
    `af sessions restore` refuses it as "not started", with or without
    `--force-reap`, and nothing is reaped; `af sessions kill` removes it. Hook
    sessions follow [remote hooks](remote-hooks.md#idle-pause-pause_cmd-and-resume_cmd).
  - **A live client sees the agent die** (no restart involved, or the row was
    reattached first). If the agent-server answers that the agent is gone, the
    sandbox is still there. When it advertises `relaunch` recovery relaunches
    the agent in place (see above); otherwise recovery (and a manual restore)
    pushes its work to `origin` before replacing it (`probeAnsweredDead`), and
    refuses to replace anything if that push does not land. If it does not
    answer at all, the probe is unknown and replacement is refused:
    unreachable is not dead.
  - **`--force-reap`** replaces a sandbox that answered dead, one that could
    not be probed, or an unbound one restore could not reattach, without
    pushing it; it still requires the session's branch to be known so the
    replacement never lands on the default branch. It deletes the session's
    workspace on the host, so everything there that is not on `origin` is
    discarded: uncommitted and untracked files, and commits that were never
    pushed. For a branch af chose at create and never saw pushed, the daemon
    verifies it at `origin` before fetching; an `origin` it cannot reach
    refuses the restore and reaps nothing rather than guess the branch. The
    reap needs the host, so a host that still does not answer fails the
    attempt and the row stays Lost.

Work that matters should therefore reach `origin` before a daemon restart can
leave a row un-reattached. For an `ssh`/`sandbox` session, the default archive
leaves the workspace on the host and restore reattaches it (W8.5/W8.6), so an
archived session does not depend on a push at all.

### What survives, and what doesn't

For a push archive (`docker`/`hook` by default, or `ssh`/`sandbox` with
`--push`), the sandbox is thrown away, so **only what reaches `origin` survives**:

- **Committed work** on the session branch is pushed, so it is fully preserved.
- **Uncommitted work** is snapshotted into a WIP commit
  (`af: pre-archive snapshot (uncommitted work)`) and pushed too, so the working
  tree is not lost — matching the `local` worktree-move archive's "nothing lost"
  guarantee as closely as the disposable model allows. If you would rather not
  carry that WIP commit, commit your work yourself before archiving.
- **The agent's conversation history** lived only in the disposed sandbox and is
  **not** restored — a fresh agent runs on the restored branch. (The `local`
  backend, which relocates the worktree in place, does resume the conversation,
  as does an `ssh`/`sandbox` session archived by default **whose provider store
  survives the archive** — restore reattaches the preserved workspace and resumes
  from the kept transcript (W8.5/W8.6). A default `ssh`/`sandbox` archive of a
  session run under a synced account removes that account directory on archive,
  so the transcript does not survive and restore starts a fresh conversation;
  losing the history is otherwise the difference the push/clone flow has and the
  preserve path does not.)

### Requirements

A push archive (`docker`/`hook`, or `ssh`/`sandbox` with `--push`) needs the
sandbox to **push** to the repo's `origin` — the same remote it cloned from. For
a real repo that means the container/remote has git credentials for `origin` (an
HTTPS token or an SSH deploy key); for a self-contained test a read-write
`file://` remote works. If the push fails, the archive fails and the session is
left running (nothing is torn down), so no work is lost. The `ssh`/`sandbox`
default archive (W8.5) does not push — the workspace stays on its host — so it
imposes no such requirement.
