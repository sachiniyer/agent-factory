# Remote hooks (bring-your-own-provisioner backend)

For operators whose infrastructure the built-in backends do not model. After this
page you will be able to write the two scripts that let `af` run a session on
anything you can provision.

Agent Factory ships first-class off-box backends — [`docker`, `ssh`, and `sandbox`](backends.md) — that need zero scripting. The **remote-hook backend** is the escape hatch for infrastructure those don't model (Kubernetes, Modal, Daytona, a bespoke orchestrator): you provide two shell scripts and `af` runs your session on whatever you provision.

Since **#1592 Phase 4 PR7** the hook backend follows the same **provision-and-expose** contract as `docker`/`ssh`: your `launch_cmd` starts an [`af agent-server`](backends.md) in the remote workspace and echoes its authed URL; the daemon then drives the session over that `ws://` stream. A remote-hook session matches a local one on attach, type, resize, preview, archive/restore, and kill. The off-box capabilities are all version-gated on the agent-server's build: shell/process tabs need a current agent-server advertising `tab-api` (older hosts keep the daemon-side-worktree refusal), and a VS Code tab and a loopback web preview likewise require a current agent-server — the editor relay needs the `editor` health feature (the tab is still created, because the backend admits it, but on an older host its pane shows the update error instead of the editor) and the loopback relay has no compatibility fallback — so a `launch_cmd` that returns an older agent-server gets the older behavior for each rather than the lift described here. External HTTPS web tabs that pass the web-target host checks are metadata-only and are admitted (see [Capabilities and the agent-server](#capabilities-and-the-agent-server)).

> **Transport:** the `af agent-server` serves **plain HTTP** (no TLS — af terminates none of its own). The URL must be `http://` (or `ws://`), and the bearer token travels over the connection, so your `launch_cmd` must make the agent-server reachable from the daemon over a private network or tunnel it controls (a container's published loopback port, an SSH forward, a tailnet address).

> **⚠️ Breaking change (#2845): `launch_cmd`'s stdout is now the endpoint's alone.** stdout must carry the `{"url","token"}` JSON and **nothing else** — no tunnel logs, no progress lines. Anything else on it fails the provision with an error reporting the violation (the offending output is redacted, not quoted verbatim). Only scripts that let another writer share stdout are affected, and the fix is one redirect. See [Migrating to an endpoint-only stdout](#migrating-to-an-endpoint-only-stdout).

> **⚠️ Breaking change (#1592 Phase 4 PR7).** The old hook contract — `launch_cmd` returning a session id, plus `list_cmd`/`attach_cmd`/`terminal_cmd` scripts for enumeration, terminal proxying, and preview capture — has been **removed**. `launch_cmd` now returns an `af agent-server` endpoint, and the only other script is `delete_cmd`. A config that still sets `list_cmd`, `attach_cmd`, or `terminal_cmd` is **rejected** with an error pointing here. See [Migrating from the old contract](#migrating-from-the-old-contract) for a copy-pasteable recipe.

## Two contracts: `provision_cmd` or `launch_cmd`

A remote-hook repo picks **one** of these. They answer the same question — how does this session get a workspace — in opposite ways, and setting both is rejected rather than resolved by preference.

| | `provision_cmd` (#2847) | `launch_cmd` |
|---|---|---|
| Your script returns | an **ssh host** + its host key | an `af agent-server` **endpoint** (`{url,token}`) |
| Who starts `af agent-server` | **af** | your script |
| Who owns the bearer token | **af** — it never enters your script | your script: argv, stdout, logs, errors |
| Who keeps a tunnel alive | **af** | your script |
| Needs sshd on the target | yes | no |

**Prefer `provision_cmd`.** Your script collapses to *make a machine, print how to reach it*, and the parts that have historically gone wrong stop being your problem: no token to leak, no tunnel to background, no agent-server lifecycle. Because a host address and a host **public** key are not secrets, nothing on this path needs redacting.

**`launch_cmd` remains the escape hatch**, and is not deprecated. Some targets have no sshd — certain Kubernetes pods, serverless runners, WebSocket-only PaaS — and returning a URL is the only option there.

### `provision_cmd`

Same arguments as `launch_cmd` (`--name`, `--title`, `--repo`, and `--branch` on restore). **stdout carries one JSON object and nothing else:**

```json
{"host": "10.0.0.7", "user": "af", "port": 2222, "host_key": "ssh-ed25519 AAAAC3Nz…"}
```

- `host` (**required**) — the address af connects to. May carry the port as `host:port` instead of using `port`.
- `host_key` (**required**) — the machine's **public** host key, in `authorized_keys` form.
- `user`, `port` — optional.

Progress goes on **stderr**; anything else on stdout fails the provision the same way, with the offending output redacted rather than quoted.

#### Why `host_key` is required

A machine created seconds ago has no `known_hosts` entry, and the resulting prompt is precisely what an unattended provision cannot answer. None of af's host-key postures solves it: `strict` refuses an unknown host, `accept-new` is trust-on-first-use where **every** session is a first contact (and its store later refuses a legitimate VM once an address is recycled), and `insecure` invites the man-in-the-middle who would then see the bearer token.

Your script is the only party with an **authentic** channel to that key — it is talking to the provider's control plane, which af cannot reach. So it returns the key, and af writes a **per-session** `known_hosts` containing exactly it, then connects with `StrictHostKeyChecking=yes`, `GlobalKnownHostsFile=/dev/null`, `KnownHostsCommand=none` and `RemoteCommand=none`. That is a real verification rather than trust on sight, and it is stronger than what `backend = "ssh"` can do.

> **This path needs OpenSSH 8.5 or newer on the daemon host** — a higher floor than
> the 7.6 that `backend = "ssh"` asks for. `KnownHostsCommand` arrived in 8.5, and an
> unrecognised option makes `ssh` abort while parsing its arguments, so on an older
> client every hook provision that returns a `host_key` fails before it connects.
> The option is kept here deliberately: unlike `backend = "ssh"`, this command
> **does** read your `ssh_config`, so without it a matching `Host` block could hand
> OpenSSH a different key and satisfy verification without af's per-session pin ever
> deciding anything. Dropping it would trade a version floor for a key-substitution
> hole, which is the worse bargain.
>
> `RemoteCommand=none` is pinned for a different reason than the host-key options:
> af always supplies its own one-shot remote script (every step — `mktemp`, `git clone`,
> `cat > file`, `nohup af …` — is passed as ssh's command-line remote command), and a
> `Host` block's `RemoteCommand` would make ssh refuse outright — "Cannot execute
> command-line and remote command." — so every provision step and the live-teardown
> sandbox re-entry would fail before any af command reached the remote. It is the
> documented default (no command), no hook workflow depends on a config-injected one,
> and it arrived in OpenSSH 7.6 — beneath the `KnownHostsCommand` 8.5 floor — so it
> costs no version.
>
> **The pin is keyed on the name ssh actually looks up, not the record's `host`.** Because
> this command reads your `ssh_config`, a `Host` block that matches the record's `host` can
> rewrite the destination with `HostName` (or to supply a `User`/`IdentityFile` for an
> alias the record returns), and OpenSSH keys its `known_hosts` lookup on the *resolved*
> name. A pin written under the record's verbatim `host` would then never be consulted
> and host-key verification would fail on every dial of the session — for a machine
> created seconds ago, with an error that reads like a wrong-key alarm rather than naming
> the `HostName` that caused it. So af resolves the effective destination with `ssh -G`
> (the same resolution the free-form `sandbox.ssh` backend uses — its destination is "the
> one `ssh -G` reports, so your ssh config's `HostName` counts") and spells the pin under
> the reported `hostname` and `port` instead. A `HostKeyAlias` in your config is handled
> the same way: when set, ssh keys the lookup on the alias VERBATIM — it does NOT spell
> the lookup as `[alias]:port` the way it would for a plain hostname on a non-default
> port — so af pins under the bare alias and suppresses the port. The dial
> target is unchanged — ssh still dials the record's `host` so your `User`/`ProxyJump`/
> `HostName` resolution carries on — only the *pin's* lookup name is resolved. If `ssh -G`
> cannot run (the binary is absent or reports no hostname) af falls back to the record's
> own `host` and logs a warning: in that fallback a `HostName` rewrite would defeat the
> pin, so the warning names the record host and points here.

> **The port-forward never shares a connection.** Because this command reads your
> `ssh_config`, a `ControlMaster` there carries af's setup and cleanup steps. The
> port-forward does not ride it: af runs it with `-o ControlMaster=no -S none`, so
> it is a connection of its own that af supervises and closes with the session. It
> logs in fresh each time af connects it, under `BatchMode=yes`, so the machine has
> to accept a login without a prompt (no MFA push or code, no key passphrase
> outside an agent) even when your other ssh sessions to it reuse a master. If it
> cannot, provisioning fails with "the ssh tunnel … never started listening",
> followed by the last line the tunnel's ssh wrote.

Two ways to get the key, both ordinary practice:

```bash
# read it back from the provider
aws ec2 get-console-output --instance-id "$ID" | sed -n 's/^ssh-ed25519 /ssh-ed25519 /p' | head -1

# or inject one you generated, before first boot (strictly better: nothing is
# ever trusted on sight)
ssh-keygen -q -t ed25519 -N "" -f hostkey
# …pass hostkey to cloud-init as /etc/ssh/ssh_host_ed25519_key…
printf '{"host":"%s","user":"af","host_key":"%s"}\n' "$IP" "$(cat hostkey.pub)"
```

There is **no opt-out**. A record without a key is refused, because an escape hatch here would restore exactly the trust-on-sight this design removes.

#### Skipping the clone: `workspace_seed`

A provisioned host whose image already holds a checkout of the project — a snapshot with dependencies installed and builds done — can hand it to af instead of letting af cold-clone `origin` on every session. Add one field to the record:

```json
{"host": "10.0.0.7", "host_key": "ssh-ed25519 AAAAC3Nz…", "workspace_seed": "/workspace/detail"}
```

`workspace_seed` (**optional**) is an **absolute path on the provisioned host** naming a git checkout of the **same `origin`** af would have cloned — **unique per concurrent session** (see the lease below). af verifies it before touching it and answers in one of three ways — adopt, refuse the provision, or **decline into the cold clone** the record would have produced anyway. A seed is only an optimisation, so anything that is not provably adoptable never fails the session.

**Refused outright** (the provision fails — the checkout itself is never deleted or repaired):

- the path is relative, not a directory, or not an already-clean absolute path: `//x`, a backslash, `.`/`..`/empty segments, or a trailing `/` are refused outright;
- it is not a git work tree, names a directory **inside** a work tree rather than the checkout's root, or the ssh user cannot write it;
- its `origin` URL does not match the session's after normalization (the ssh and https spellings of one repository **do** match — `git@github.com:org/repo.git` equals `https://github.com/org/repo`. Host case always folds — DNS is case-insensitive — but the path folds case and its `.git` suffix only on services known to name repositories case-insensitively (GitHub, GitLab, Bitbucket); a generic HTTP or SSH remote's path is a literal filesystem path where `/ORIGIN.git` and `/origin.git` are different repositories — and on generic SSH the relative/absolute distinction is part of the identity too: `git@host:repo.git` is home-relative while `ssh://git@host/repo.git` and `git@host:/repo.git` are the server's `/repo.git`, so only the two absolute spellings match each other (the home spellings `~/x`, `./x`, and `~user/x` fold among themselves). On filesystem paths `.git` is part of the identity too, so `/srv/repo` never stands in for `/srv/repo.git`. Both URLs resolve through symlinks on the host before comparing, so `/var/...` and `/private/var/...` name the same checkout).

**Declined into the clone** (the provision succeeds on af's own clone, with a one-line reason in the log) — the legitimate-but-unusable states:

- the path **no longer exists** on the host, the checkout has **no `origin` remote**, or it carries **uncommitted changes** — staged or modified tracked files (untracked files — `node_modules`, `dist`, build outputs — do not count; they are the point);
- it already carries a live session's **lease** (below) — a second concurrent session gets the clone, never a re-branched workspace;
- **any submodule state** — an initialized `.git/modules/` tree, a `.gitmodules` file, or a gitlink in the index or in the revision af would check out (a submodule is a second repository with its own config, hooks and gitdir indirection);
- **an embedded checkout** — an untracked directory carrying its own `.git` is the same second-repository class without the registration, and the untracked baseline would publish it as a gitlink no clone can fetch;
- **sparse-checkout state** — index bits that lie about content: skip-worktree outlives the scrub's removal of sparse config so the adopted checkout misses files a cold clone has, and assume-unchanged makes status report a modified file clean forever;
- **repo-configured `filter.*` drivers** — a clean filter is the one repo-configured command `git status` itself can exec (re-hashing a stat-dirty file), and its output answers the dirty verdict; a read-only check can neither pin the exec nor trust the verdict (global and system `filter.*` keys do not count — that is the host's own layer, which a cold clone reads identically);
- **a partial clone** — a `--filter` clone's promisor config is the only way its omitted objects can ever be fetched, and the config rewrite drops it: checkout lands the filtered files absent, reported as deleted. A cold clone materializes everything;
- **a linked worktree or redirected gitdir** — a `.git` *file*, a `.git` symlink, or a `commondir` pointer inside the gitdir means the repo metadata is shared with a parent af must not rewrite;
- **borrowed or truncated history** — a non-empty `objects/info/alternates` (the seed reads objects from another repo that may be gone on the next host) or a `shallow` file (fetch/push depth diverges from a cold clone's);
- **a mid-operation state** — `MERGE_HEAD`/`CHERRY_PICK_HEAD`/`REVERT_HEAD`/`REBASE_HEAD`, a `rebase-merge`/`rebase-apply` dir or `sequencer` in the gitdir (an in-flight operation's marker would steer the session's first commit);
- **a planted symbolic ref** — any symref af did not write resolves fetch destinations and ancestry/checkout reads through attacker-chosen indirection; only a clone's own `origin/HEAD` into `refs/remotes/origin/` is tolerated.
- **af's own runtime directory** — a seed that is the ssh user's `$HOME`, an ancestor of it, or that contains the host's session root (`~/.af-sessions`, or the host's `workspace_root`) would put the files af writes there after adoption — the callback token in `af-callback.env` among them — inside the tree `archive --push` sweeps. As a second layer, `archive --push` from a seeded workspace never stages `~/.af-sessions`, `~/.af-bin`, or the session's own runtime dir, whatever the seed.

When it passes, af **adopts the checkout as the session workspace** — and adoption *does* rewrite the seed's repo-local `.git/config`, deliberately: the checkout is not trusted, so before the first fetch af claims a **lease** (`$seed/.git/af-seed-lease`, naming the session's branch — a second session's check answers `LEASED` and declines into the clone rather than re-branching a live workspace) and **rebuilds the config to an allowlist** — the keys a fresh checkout holds (`core.repositoryformatversion`/`filemode`/`bare`/`logallrefupdates`/`ignorecase`/`precomposeunicode`, `extensions.*`, `remote.origin.url`/`fetch`, `branch.*.remote`/`merge`, plus `core.worktree`, which a relocated gitdir legitimately carries) — dropping everything else, because a blocklist cannot enumerate every exec/redirect surface (`filter.*.clean` fires on `git status` itself, and `diff.*.textconv`, `merge.*.driver`, `core.pager`/`editor`, `gpg.program`, `url.*.insteadOf`, `include*`, `credential.*` helpers and `remote.*` pack/proxy overrides all exist). The rewrite reads the file with `git config --file --list --show-origin` — a pure file read that executes nothing and can never pull included-file keys in — and covers **every config git can reach inside the seed**: the common config and any `config.worktree` files (a linked worktree's lives under `.git/worktrees/<name>/`). Submodule-bearing seeds never get this far — the submodule probe runs before the rewrite and declines them into the clone fallback. Two things the rewrite cannot reach get their own treatment: `remote.origin.fetch` survives only when its destination sits under `refs/remotes/` (a refspec writing `refs/heads/*` would let a fetch overwrite the seed's own local branches — including the session branch the restore guard reads after the fetch — or smuggle `refs/replace/*` in), and inherited `refs/replace/*` refs plus `info/grafts` are deleted outright, since a planted replacement makes checkout materialize different content under the real SHA (`gitc` also pins `GIT_NO_REPLACE_OBJECTS` so even the interim reads see upstream's objects). The rewrite then repoints `origin` at the session's configured clone URL — verification proved the same repository, but the snapshot may carry a different transport spelling (ssh where the session authenticates over https, or vice versa), and a fresh clone's `origin` is always the configured URL. The rewrite also sets `core.hooksPath=/dev/null` in the repo config itself — persistent, because a `-c` pin dies with the script while an executable hook planted in the seed's `.git/hooks/` would still fire on the agent-server's later commits (`/dev/null` is never a directory, so git resolves "no hooks" on every call there) — and every git call af runs in the seed carries `core.fsmonitor`/`submodule.recurse` pinned off, so no repo-configured exec fires anywhere in the flow and no command descends into a submodule unbidden — while the host's own system/global config is honored exactly as a cold clone honors it (a host may legitimately carry `safe.directory` exemptions for bind-mounted mirrors, CA or proxy settings there; the threat model distrusts the checkout, not the provisioned host). It then fetches, checks out the session's branch — created from the default branch head on a fresh create (or, when origin already holds that branch with work the default branch does not contain, from its tip after an explicit fetch of it, by the same rule as every other backend; see [backends.md](backends.md)), materialized from the archived branch on restore — and records the untracked set for `archive --push`. Every git call af runs in the seed carries `submodule.recurse=false` and every fetch `--no-recurse-submodules`, and the fetched target revision is probed for submodule state before checkout — a submodule-bearing target declines into the same clone fallback, since the seed's HEAD at check time can differ from what origin serves. On a create the session branch starts from the remote's **currently advertised** default branch (af asks the remote for its HEAD rather than trusting the snapshot's `origin/HEAD`, which a `git fetch` never refreshes — and an advertisement whose name is not a portable branch name is refused, since it is remote-controlled text), or from the origin branch above. Untracked build outputs are left in place, which is where the speed comes from: an incremental `make dev_install` runs against the existing `node_modules` instead of starting from an empty clone. The agent-server is launched with the seed as its workspace — and re-verified to be **on the session's branch** — so `post_worktree_commands` — which for `provision_cmd` sessions run inside the sandbox, in the session's worktree, resolved from the workspace's own `.agent-factory/config.toml` — run in the adopted checkout exactly as they would in the clone.

Two consequences of that contract:

- **The lease is one session at a time.** Give every *concurrent* session its own seed path — the provision command gets `--name <slug>`, so a script can derive one (`"workspace_seed": "/opt/seeds/$name"`, or hand out per-image slots). A lease is released when the session tears down; if a host dies mid-session the file can go stale — delete `$seed/.git/af-seed-lease` by hand once the session is provably gone.
- **An adopt mutates the seed's config.** The allowlist rewrite (every non-allowlisted key dropped), the repointed `origin`, the lease file, and `archive --push`'s untracked baseline all survive kill and archive — the next image or user of that checkout sees them. The check itself is **strictly read-only** — every check-stage verdict, dirty and wrong-origin included, leaves the checkout byte-for-byte as found, because two provisions can verify the same seed concurrently and a losing provision's rewrite landing after the winner claimed and configured would delete the live session's committer identity and credential helper. The rewrite runs only inside the adopt, after the lease claim serializes the two attempts — while an adopt-stage decline (state planted after the check, or carried by the fetched target) drops only the lease that attempt claimed, so a declined seed is never left named-leased to a session that never adopted it. A failure *after* the lease lands keeps the mutations; retrying af's adopt is safe and self-consistent. `archive --push` never commits the image's untracked files: the adopt records that baseline as a path set plus a per-path identity token — ignored files included, since a snapshot that removes an ignore rule must not suddenly publish a baked secret — and the archive's snapshot commit excludes only paths whose ENTRY still matches what the image carried — the manifest records a type-qualified identity per path (owner-exec bit plus a raw-bytes `--no-filters` hash for files, the literal target for symlinks so a session retarget counts as work, an `AF_UNHASHABLE` sentinel for anything unhashable — one bad path can never truncate the manifest), so a session edit to an image-shipped file is snapshotted as work rather than excluded as baked. Image ignore rules also cannot hide session files: the seeded workspace's archive stages with `add -Af`.

Two edge cases worth knowing on **restore**: if the seed already holds a local branch of the session's name, af keeps it when it matches `origin`'s tip and fast-forwards it when strictly behind — but a tip containing commits `origin` lacks is refused rather than overwritten, since that would be work af cannot account for. The archived branch is fetched by explicit refspec, so a `--single-branch` seed restores too — even when the snapshot's own fetch refspec names a branch origin has since renamed away. On a fresh **create**, a leftover local branch with the session's name fails the checkout loudly instead of attaching to a different session's state, and an origin af cannot fetch from at adopt time is refused outright — a session never silently branches off the snapshot's unverifiably stale tracking refs, exactly as a cold clone's failure would stop the provision.

Compatibility notes: an **older af** given a record carrying `workspace_seed` refuses the whole record rather than ignoring the field — gate it on the daemon's version. A restore whose `workspace_seed` **no longer exists** on the host declines into the clone like every other unusable seed state, so an image rotated between archive and restore still lands the session — on a cold clone of the branch it pushed. And the path-cleanliness check runs on the daemon's platform: a Windows daemon refuses every POSIX-absolute seed — hook sessions assume a POSIX host.

Without the field nothing changes: af clones into the session directory exactly as before.

## Configuration

Add remote hooks to the repo's own config file at `<repo-root>/.agent-factory/config.toml` (check it into the repo so every clone gets the same backend), and select the backend:

```toml
backend = "hook"

[remote_hooks]
# One of provision_cmd (preferred) or launch_cmd — see above.
provision_cmd = "./.agent-factory/hooks/provision.sh"
delete_cmd = "./.agent-factory/hooks/delete.sh"

# Optional idle pause — see "Idle pause" below. Both scripts or neither;
# pause_after defaults to "15m" once pause_cmd is set, and "0" disables.
pause_cmd = "./.agent-factory/hooks/pause.sh"
resume_cmd = "./.agent-factory/hooks/resume.sh"
pause_after = "15m"
```

(The in-repo file may also be named `config.json` for compatibility with older `af` versions — see [configuration.md](configuration.md#in-repo-file-name-configtoml-or-configjson). The JSON block further down this page is `launch_cmd` **output**, not config.)

`delete_cmd` owns the disk: the `af agent-server` keeps its workspace when it is stopped by a signal (a reboot, `docker stop`, a service manager), so on a pooled or persistent host `delete_cmd` must remove the workspace itself, not only stop a process.

`delete_cmd` is **required**, and so is exactly one of `provision_cmd` / `launch_cmd`. An empty or missing value is rejected when the backend is resolved, with an error naming the missing field (e.g. `remote_hooks.provision_cmd or remote_hooks.launch_cmd is required`, `remote_hooks.delete_cmd is required`) rather than a cryptic `exec: no command` at operation time. Setting **both** provisioning keys is rejected too — they are alternatives, not layers.

`remote_hooks` is an in-repo-only setting — it describes the repository, so it is not accepted in the global `~/.agent-factory/config.toml`. Configuring `backend = "hook"` selects the backend for that repo; you can also create a one-off hook session with `af sessions create --backend hook` or, in the TUI, press `n` for the creation form, then `ctrl+r` to open the backend picker and select `hook`.

### Command path resolution

Each command value is the path of one executable — it is run directly, not through a shell. Where that path may point:

- **Relative paths resolve against the repository root** — the root of the repository whose `.agent-factory/config.toml` was loaded. `./infra/launch.sh`, `infra/launch.sh`, and `../shared/launch.sh` all work no matter what the current working directory of `af` or its daemon is. For sessions created from a linked worktree, the base is still the **main** repository root (where the config file lives), never the worktree's own path.
- **Absolute paths** are used as-is.
- **Bare names without any path separator** (`coder-launch`, `bash`) are looked up on `$PATH`, exactly like `exec`. A separator is what opts a value into repo-root resolution — so a script at the repo root must be written `./launch.sh`, not `launch.sh`.

### Validating your setup

Run `af doctor` from inside the repository to check the remote-hook setup: it validates that your provisioning command (`provision_cmd` or `launch_cmd`) and `delete_cmd` are configured (and that no removed key lingers), and that each configured script exists and is executable. There is no read-only connectivity probe — neither contract has a dry-run verb (running either provisioning script provisions real infrastructure), so the live wire round-trip is exercised by actually creating a session.

### Collecting orphaned host-key pins

A `provision_cmd` session pins one host key under `$AGENT_FACTORY_HOME/hook-hosts/<name>` and owns that directory until its `delete_cmd` succeeds. A few situations leave one behind with no owner — a `delete_cmd` that answers with an **error** keeps the pin on purpose, so a later retry can still verify the machine, and the record may go away before the retry does.

`af doctor` reports those, and `af doctor --fix` removes them. It removes a directory only when it can PROVE nothing owns it: it asks the running daemon for every session on the machine — every project, not just this repository, since hook names are one namespace for the whole box — and reads every project's records from disk. If any part of that cannot be read (the daemon is unreachable or does not answer, a project's records are unreadable), the directories are reported as undetermined and **nothing is removed**. A live, archived, mid-kill or killed-but-not-yet-reaped session all count as owners: removing a live session's pin would make every later teardown fail host-key verification, stranding the machine it was supposed to destroy.

This check is silent on a machine with no `hook-hosts` directory, so a local-only setup never sees it.

## Script protocol

Both scripts run directly (not through a shell) and return exit code 0 on success. Write progress and log lines to **stderr** — af reads it for diagnostics and never for endpoints, so a script may say as much there as it likes, and so may anything it backgrounds. `launch_cmd`'s **stdout is reserved for its endpoint JSON**: see [stdout is the endpoint's, exclusively](#stdout-is-the-endpoints-exclusively).

### Session names

The `<name>` passed to hooks via `--name` is a slug derived from the session title:

1. lowercase the title
2. replace spaces with `-`
3. drop every character that is not `[a-z0-9-]`
4. truncate to 200 bytes (so the slug stays a legal filesystem component for `mktemp`/`mkdir`)
5. trim leading/trailing `-`
6. reject the remote-hook title if the result is empty

Examples: `"Fix Auth Bug"` → `fix-auth-bug`, `"my_app"` → `myapp`, `"af-test"` stays `af-test`. Two titles that slugify to the same value are rejected at create time, since `delete_cmd` keys on the slug. There is no hidden hash suffix.

A remote-hook title must therefore retain at least one ASCII letter or digit in
the bounded result. Titles such as `日本語` and `!!!` are rejected before
`launch_cmd` runs instead of receiving the generic name `session`. The check is
applied after the 200-byte bound too: a title made of 200 hyphens followed by
`a` is rejected because truncation removes its only letter. Add an ASCII
component that survives the bound (for example, `日本語-2`) to derive a specific
hook name.

**Hook names are global across projects.** Session titles are otherwise unique only *within* a project — the same title may exist in several repos at once (see [cli.md](cli.md#af-sessions)). Remote hook names are the deliberate exception: the slug reaches your scripts verbatim, with no repo component, and they tag and reap real sandboxes by it. Two projects using one name would let a second `launch_cmd` clobber the first sandbox, and either `delete_cmd` reap the survivor. So a remote-hook session's title must not collide with a remote-hook session in *any* project; af refuses the create and names the project already using it. Local sessions are unaffected — only hook-backed remote sessions share this namespace.

### `launch_cmd`

Provisions the workspace on your infrastructure, starts an `af agent-server` there, and echoes that server's authed endpoint.

**Arguments:**

| Flag | Meaning |
|---|---|
| `--name <slug>` | Stable session slug (also passed to `delete_cmd`). |
| `--title <title>` | The session title — pass it to `af agent-server --title` so the daemon dials the right workspace. |
| `--repo <url>` | The repo's `origin` URL to clone the workspace from (GitHub is the durable store). |
| `--branch <branch>` | **Only on restore** — the archived branch to materialize (see [Archive and restore](#archive-and-restore)). Absent on a fresh create. |
| `--program <p>` | The agent program to run (optional; forward to `af agent-server --program`). |
| `--program-resolved` | Present with `--program`; forward it to `af agent-server` so the cloned repo cannot apply a second `program_overrides` lookup. |
| `--session-env <name>` | Repeated for each global `session_env_passthrough` name; forward each one to `af agent-server --session-env`. Values are never command arguments. |

Both hook scripts themselves run with af's filtered session environment: core
runtime/Git/GitHub variables, authentication for the selected agent, and the
explicit `session_env_passthrough` names. Unrelated daemon secrets are absent.
If `launch_cmd` provisions another machine or container, it is responsible for
delivering approved values through that provider's secret mechanism and for
forwarding the `--session-env` **names** to the remote agent-server. Do not put a
credential value in argv or endpoint JSON.

The operator's `[remote_env]` set (#8236) rides this same environment: each
resolved name is already present in the hook process's own environment with
its value, and its name also arrives as a `--session-env` flag. **Forwarding
the values onward to the workspace is the script's job** — af cannot know what
your provisioner's secret mechanism is. Export them to the agent-server's
environment, write them through your provider's secret store, or pass them as
the provider's env API — keeping them out of argv and stdout the same way the
endpoint's token stays out. On the `provision_cmd` path, when af provisions
the ssh host itself the file delivery described in
[configuration.md → Session environment isolation](configuration.md#session-environment-isolation)
applies instead and this paragraph's manual step is unnecessary.

`delete_cmd` receives the same injected set when it is resolvable — but its
delivery is **best-effort**: teardown never gates on resolving `[remote_env]`
values, so after a daemon restart with a removed env file or dropped name the
script runs without them. Write `delete_cmd` to need nothing from the injected
set — it owns cleanup for a slug, not the session's environment.

Injected values are also scrubbed out of every captured-output excerpt af
puts in an error or log — if your script echoes one (a provider diagnostic
that quotes the credential it was called with), you will see `[REDACTED]`
where it appeared. The scrub never touches the endpoint parse itself: the
raw stdout still supplies the `{"url","token"}` record.

**stdout (the endpoint JSON, and nothing else):**

```json
{"url": "http://10.0.0.7:8443", "token": "…bearer…"}
```

- `url` (**required**) — the `af agent-server`'s base URL (`http://host:port` or `ws://host:port`), reachable from the daemon. It must be plain HTTP — a `wss://`/`https://` URL is rejected (af serves no TLS).
- `token` (**required**) — the bearer token the server printed on startup.

These values are the `af agent-server` startup banner (`addr`/`token`). A legacy `tls_fingerprint` field is accepted-and-ignored, so an old script keeps parsing, but it does nothing — drop it. If `launch_cmd` fails in any way after it has started, af runs `delete_cmd` to reap whatever it may have provisioned — see [`delete_cmd` runs on any failed launch](#delete_cmd-runs-on-any-failed-launch).

#### stdout is the endpoint's, exclusively

**`launch_cmd`'s stdout carries that JSON object and nothing else.** Not a progress line, not a tunnel's log, not a second JSON record — the whole stream, from the first byte to the last, is one endpoint object. Surrounding whitespace is fine (a trailing newline, an indent, a blank line); everything else is a contract violation and **fails the provision**:

```
launch_cmd (./.agent-factory/hooks/launch.sh) printed something other than its endpoint on stdout: [REDACTED]
stdout carries the {"url","token"} endpoint JSON and nothing else. Redirect every other writer off it — start a tunnel as `mytunnel >/dev/null 2>&1 &`, or send it to a file — and write progress to stderr instead. See docs/remote-hooks.md
```

The error reports the violation rather than quoting the offending stdout verbatim: only a complete JSON value keeps its structure (with `token` fields removed), and anything unparseable collapses to `[REDACTED]`. The script's full output is attached below the headline, redacted the same way.

The object itself is checked against the schema above: a top-level object with `url` and `token` both non-empty, and **no field beyond** `url`, `token`, and the legacy `tls_fingerprint`. So a structured log that happens to carry `url` and `token` is never mistaken for an endpoint, and printing one instead of the record fails with the schema error rather than this one.

**Why the stream is reserved.** af used to read the endpoint out of a stdout it shared with a backgrounded tunnel, which meant deciding, per line, whether it was the record the script echoed or part of a log. That question has **no answer** — `[INVALID,` opening a log array matches `[INFO] opening {config` on every property a classifier can inspect, yet the two require opposite handling ([#2845](https://github.com/sachiniyer/agent-factory/issues/2845) has the proof, and the seven rules that each closed one counterexample and admitted the next). Guessing wrong in the dangerous direction means **dialing a URL and sending a bearer token both lifted from a log line**, and anything that can write to your hook's stdout chooses those bytes. Reserving the stream deletes the question instead of ranking answers to it: the endpoint is a parse now.

**stderr is unchanged** and still takes everything else — your own progress lines, and any output from a process you background. Nothing about the endpoint is read from it.

### `delete_cmd`

Tears down whatever `launch_cmd` provisioned (the runtime teardown). Runs on kill, on archive, and on a failed provision.

**Arguments:** `--name <slug>`

**stdout:** anything (a `{"deleted": true}` acknowledgement is conventional but not required).

#### `delete_cmd` runs on any failed launch

Once `launch_cmd` has **started**, af treats the sandbox as possibly-existing and runs `delete_cmd --name <slug>` on every provisioning failure — including when `launch_cmd`:

- exited 0 but echoed no parseable endpoint JSON,
- exited **non-zero**, at any point,
- **timed out** and was killed (see [Script timeouts](#script-timeouts)).

A failed `launch_cmd` is not evidence that nothing was created. A script that creates a VM and then dies has left a VM billing to your account, and because the session never finished provisioning, af keeps **no record** of it — nothing else will ever clean it up. So af reaps on the weaker signal ("the script ran") rather than the stronger one ("the script succeeded").

This means your `delete_cmd` must **tolerate being called for a sandbox that was never fully built, or never built at all**: a slug it has never seen, a half-created VM, a resource still coming up. Make it slug-deterministic and idempotent, and treat a missing resource as success rather than an error — the [reference implementation](#migration-recipe) already does this (`|| true`, `2>/dev/null`). If yours would fail or exit non-zero on an unknown slug, fix that.

af does **not** run `delete_cmd` when `launch_cmd` could not start at all — a missing file, a file that is not executable, a bad shebang. Nothing ran, so nothing was provisioned.

If `delete_cmd` itself answers with an error, af cannot clean up and does not retry. It reports the slug and the exact command to run by hand, both on the session-create error and at error level in the log:

```
A sandbox may still be running on your infrastructure — delete_cmd could not reap it, and af will not retry.
launch_cmd ran for session "fix auth bug" (hook name "fix-auth-bug"), so it may hold real resources: a VM, a pod, a cloud sandbox.
Reap it by hand, then check your provider for anything still running:
    './.agent-factory/hooks/delete.sh' --name 'fix-auth-bug'
delete_cmd error: …
```

That command is shell-quoted and safe to paste as-is, whatever your `delete_cmd` path contains.

The same warning is logged whenever `delete_cmd` fails on a kill or an archive, where the sandbox certainly did exist.

### Idle pause: pause_cmd and resume_cmd

Providers' own idle auto-pause is unreliable for af sessions: once a sandbox sits on a VPN, its keepalive traffic counts as use and the provider never suspends it. So af decides idleness itself and calls your `pause_cmd` explicitly. Setting `pause_cmd` opts the repo's hook sessions into it; **both** `pause_cmd` and `resume_cmd` are required together — `pause_cmd` without `resume_cmd` is a config error, since a session af can suspend but never wake is a session it has lost.

Both scripts take the same `--name <slug>` argument as `delete_cmd`, write progress to **stderr**, and exit 0 on success. `pause_cmd` puts the machine to sleep however your provider does it; **`resume_cmd` must not exit 0 until the host is reachable again** — af dials it immediately after, and a resume that reports early is a resume that fails. Memory, processes, and files surviving the pause is the provider's contract, and every mainstream suspend implementation keeps them.

**What af does around the scripts.** When the idle verdict (below) lands, af first records the session **paused** on disk — the durable intent precedes every destructive step, so a daemon death mid-suspend can never strand a suspended host behind an unmarked row — *then* quiesces the session (stops its own probes and keepalives, closes the PTY brokers and relays, and shuts the ssh tunnel a `provision_cmd` session rides), then runs `pause_cmd`. A paused row is never probed and never reported lost; it sleeps until something needs it. Any operation that reaches for the remote — attach, preview, send-prompt, a tab create or close, task or mail delivery, handoff, restore, archive — first waits out any transition in flight, then runs `resume_cmd`, rebuilds the transport, and proceeds. Concurrent callers share one resume; the row shows `resuming` in the interim. **Kill is the exception**: `delete_cmd` closes a paused host without waking it — so a delete script that health-checks or drains the host before destroying it must tolerate (or first wake) a suspended machine. af wakes a host for a kill only when the teardown could not be completed without it (below).

**A host paused or stopped outside af.** If you or the provider suspend a sandbox, af holds no record of it: the host just stops answering. So af also runs `resume_cmd` when it cannot explain an outage. To get this without idle pausing, configure both scripts and set `pause_after = "0"`.

- **Reconnect.** When a session has been unreachable long enough to be shown as such, af runs `resume_cmd` and reconnects. It tries again after 1 minute, doubling to every 30 minutes, whether or not the last attempt worked. The same happens for a session that did not answer when the daemon started.
- **Restore.** `af sessions restore` on a session whose host did not answer at daemon start wakes the host and reconnects to the sandbox it already has. If the wake fails the restore is refused, because replacing the sandbox would discard anything it had not pushed; `--force-reap` replaces it anyway.
- **Restore of a session whose agent-server died.** `af sessions restore` on a session still marked running but unreachable, or already marked lost and not answering its probe, runs `resume_cmd`, then asks the host over ssh whether the agent-server af recorded for the session is still running. If the host proves it is gone, af starts the agent-server again in the existing workspace. It re-adopts the agent's tmux session if that survived, or relaunches the agent on the same conversation. If the host proves it is still running, only af's connection is broken: af re-dials it and starts nothing beside it. Nothing is re-provisioned. If ssh does not answer, or the check is not conclusive, the restore is refused and says why. If the reconnect itself fails, the session shows as paused and af keeps retrying the reconnect, after a daemon restart too, until the host answers. That works with or without a `resume_cmd`.
- **Telling report_to.** When an outage is confirmed (the probes went unanswered for a minute, and a confirming probe got no answer either), af mails the session's report_to once, and once more when the session answers again. A shorter blip sends nothing. A session af paused itself sends nothing. A daemon restart does not repeat the mail. `af sessions list` and `get` show the outage as `unreachable.since` and `unreachable_confirmed_at` beside the last-known status. `af sessions watch <title>` exits non-zero once the outage is confirmed, and the fleet form (`af sessions watch` with no title, or `--all`) reports it as the stop reason `unreachable`.
- **Kill.** When the teardown cannot reach the host, af runs `resume_cmd` and tears down once more. If that fails, the error names `resume_cmd`, the kill stays recorded, and af keeps retrying.

af never closes or replaces a sandbox because `resume_cmd` failed: a host that cannot be woken may still exist. If you have destroyed it through your provider, kill the session and then run `af sessions kill --forget-record <title>`. That drops af's record and af's own files for the session on this machine, and logs the host, session directory and `--name` label it could not check.

`resume_cmd` may therefore run against a host that is already awake, and must exit 0 there.

**`pause_after`** is the quiet window the idle verdict must hold for, end to end: it defaults to `"15m"` when `pause_cmd` is set, and **only an explicit `"0"` disables pausing** — leaving the key unset does not turn the feature off. The verdict is deliberately strict — every one of these must hold continuously for the window:

- the agent is idle by af's own detection (Ready, not working). Agents af has no in-turn indicator for must instead *show* provable awaiting-input evidence when the window closes: aider's bare `> ` line at the pane tail, or codex/devin's composer with no in-flight row beside it — a silent mid-turn wait draws neither. An agent with no provable idle evidence (gemini, custom programs) is **never auto-paused**;
- no client is attached or streaming any tab (TUI attach, web pane, terminal or shell tab, VS Code relay, web tab proxy);
- no af operation has targeted the session (send-prompt, preview, tab ops, task or mail delivery, handoff);
- the remote process tree is quiet — CPU below a small threshold across the whole window, measured by the agent-server over the panes plus the subtrees it supervises outside them (code-server and its language servers, debug sessions, and integrated-terminal builds). **If CPU cannot be measured af does not pause**, so a running build or test always wins — including one still running in the VS Code terminal after its tab closes. Two blind spots are worth knowing: on **macOS-hosted sandboxes** the kernel gives no reaped-children accounting, so a build whose workers are born and die entirely inside `pause_after` can measure as quiet; and work that self-daemonizes out of any af-visible parentage (`setsid` + reparent, `docker compose` containers, `systemd-run`, supervisor-managed daemons) is invisible to the walk from userspace;
- no provision, restore, handoff, archive, kill, or pause/resume transition is in flight.

Any leg that flickers restarts the window. If `pause_cmd` fails af reconnects the transport and leaves the session running, with a warning in the log — a failed pause is a stayed-awake session, never a stuck one. When the reconnect itself cannot complete either, af leaves the durable pause marker in place and arms the reconnect sweep to retry it (and re-arms it on the next daemon restart), so an idle session is never stranded over an awake host: the marker is what keeps the reachable host from reading as never-provisioned, and the sweep is what eventually clears it. The same supervision covers a host af finds awake over ssh while its agent-server is not — if that transport rebuild fails the durable marker stays and the sweep drives the retry. A `resume_cmd` that exhausts its timeout surfaces an actionable error to the operation that asked; the session stays paused for the next attempt.

**`launch_cmd` sessions pause too.** For `provision_cmd` sessions af owns the transport and closes it for you; for `launch_cmd` the transport is yours — af drops its client connections and re-proves the endpoint's liveness after `resume_cmd`, but a tunnel your launch script backgrounded keeps running while the host sleeps (it is a local process, so this is usually correct; if yours should die with the host, have `pause_cmd` kill it and `resume_cmd` restart it).

```bash
#!/usr/bin/env bash
# pause.sh — suspend the sandbox; exit 0 once the provider confirms it sleeps.
while [[ $# -gt 0 ]]; do case $1 in --name) NAME="$2"; shift 2 ;; *) shift ;; esac; done
myprovider suspend "$NAME" --wait >&2
```

```bash
#!/usr/bin/env bash
# resume.sh — wake the sandbox; exit 0 ONLY once ssh/agent-server answers again.
while [[ $# -gt 0 ]]; do case $1 in --name) NAME="$2"; shift 2 ;; *) shift ;; esac; done
myprovider resume "$NAME" --wait >&2   # cold workers can take minutes — see timeouts
myprovider wait-healthy "$NAME" >&2
```

### Script timeouts

| Script | Budget |
|---|---|
| `launch_cmd` | 5 minutes |
| `delete_cmd` | 60 seconds |
| `pause_cmd` | 2 minutes |
| `resume_cmd` | 10 minutes |

A script that exceeds its budget is killed and the operation fails.

**A timed-out `launch_cmd` is reaped, not left running.** When the budget expires af kills the script, so it will never return an endpoint and af will never dial whatever it was building. Any sandbox it did create is already orphaned at that moment — leaving it alone would not preserve a resource you could still use, only one you would still pay for. So a timeout is treated as a failure that reaps.

**A reap stops the whole launch tree first, then runs `delete_cmd`.** If your `launch_cmd` shells out to a provisioner (`terraform`, `gcloud`, `kubectl`) and is killed at its budget while that provisioner is still working, af kills the entire process group it started *before* running `delete_cmd`. Without that, the surviving provisioner would finish creating infrastructure **after** `delete_cmd` had already reaped and reported success — a resource that bills with nothing pointing at it, since a failed provision leaves af no record of the session.

This applies only to a `launch_cmd` that **just failed**, where everything it started is garbage by definition. It never applies to one that succeeded — see [Backgrounding a tunnel](#backgrounding-a-tunnel-is-supported-redirect-its-stdout) — and it does not apply on kill or archive, where the launch ended long ago. Making `delete_cmd` idempotent is still worthwhile, and a `launch_cmd` that cleans up after itself on `EXIT`/`TERM` is still good practice.

### Backgrounding a tunnel is supported: redirect its stdout

Many `launch_cmd`s must leave a process running to make the agent-server reachable — an `ssh -L` forward, a `kubectl port-forward`, a tunnel client. That process is not a leak: it is the thing af then dials. af treats it as **yours** and never touches it.

- af bounds and kills **the script**, never anything a script that **succeeded** left running. (A launch that *failed* is torn down as a tree — see [Script timeouts](#script-timeouts). If you want a process to survive even that, start it with `setsid`.)
- The script's stdout and stderr go to two temporary **files**, not pipes. A background process may hold them open and keep writing as long as it likes: af has already stopped reading, and there is no pipe whose closure could disturb it.
- af stops reading when the **script** exits, and its **exit status** decides success.

**Give the tunnel somewhere else to write.** stdout belongs to the endpoint record ([above](#stdout-is-the-endpoints-exclusively)), so a backgrounded process must not inherit it:

```bash
# Pick one — all three keep stdout clean:
mytunnel --to "$HOST" >/dev/null 2>&1 &                 # discard the tunnel's output
mytunnel --to "$HOST" >>"$WORKDIR/tunnel.log" 2>&1 &    # or keep it, in a file
mytunnel --to "$HOST" >&2 &                             # or fold it into stderr
```

Any of the three is fine — af reads stderr for diagnostics only, never for an endpoint. What fails is inheriting **stdout**, and it fails loudly at provision time rather than silently later.

Two rules, and they are the whole contract:

1. **Echo the endpoint JSON from the script itself, before it exits** — not from the background process. af reads what the script had written by the time it exited.
2. **Nothing else writes to stdout**, for the life of the script.

> **Also fixed earlier.** A `launch_cmd` that backgrounded a process holding stdout once **hung the provision**: af waited for the output pipe to close and the tunnel held it open indefinitely, so the 5-minute budget never applied. That is long fixed — output goes to files now — so the redirect above is about the *content* of stdout, not about avoiding a hang.

## Capabilities and the agent-server

Because the session is driven through a real `af agent-server`, a remote-hook session matches local and docker/ssh on the capabilities listed below — with shell/process tabs version-gated on the agent-server's build, and one exception: handoff in place needs the shared provisioner that only a `provision_cmd` session keeps, so a `launch_cmd` hook session cannot hand off its agent in place:

- **Attach / input / resize** happen client-side over the agent-server's `ws://` PTY stream — there is no hook attach proxy or preview-capture loop anymore.
- **Preview / liveness / prompt delivery** go over the same REST surface.
- The agent-server drives the terminal surface, so a remote session gets its Agent tab with no per-config gating. A current agent-server advertises a `tab-api` feature, which lifts `TabManagement` for the remote workspace and runs **shell and process tabs on the session's host** (the daemon keeps a tmux-less roster row whose data plane is the id-addressed stream); only an older host lacking that advertisement keeps the daemon-side-worktree refusal for those PTY-backed kinds. A VS Code tab runs on the session's host and is relayed to the daemon (needs the `editor` health feature); an external HTTPS web tab is metadata-only and is admitted; a **loopback** web target is admitted through the agent-server's port relay (`--port` previews the workspace's own loopback). A **docs** tab is admitted on every backend — it edits a proposal in the daemon's own store, so the workspace's location does not matter. The remaining refusals are the web-target checks that precede the scheme test: browser-loopback shorthands such as `http://127.1` and unspecified addresses such as `http://0.0.0.0` are refused (an HTTPS variant of either is refused too, because the host check runs before the scheme), and beyond those only external **plain-HTTP** targets remain refused (see [backends.md](backends.md)).
- **Proposals.** The agent works on a proposal through its own `af`: `af proposal attach <slug>` copies the docs into the session directory, next to the workspace and outside it, `af proposal changes` pulls others' edits into that copy, and `af proposal checkpoint` sends the docs the agent changed, which the daemon merges with others' edits. A doc with edits that are not checkpointed is never replaced; a conflict leaves both versions in the doc. Starting or listing proposals needs the daemon's machine, and an archive that removes the sandbox refuses while edits are not checkpointed (`--force` drops them); recovering a Lost session onto a new sandbox, `restore --force-reap` and kill drop them. See "Sandbox sessions" in `docs/dev/proposals/proposal-mode/api.md`.

## The session's credential account on a `provision_cmd` sandbox

A `provision_cmd` machine af makes is eligible for the same per-session
**account sync** a host in the global `[hosts.<name>]` list carries (#5571):
the session's registered account is placed into the session's own scope at
provision, kept in step with the registry while the session lives, and removed
at teardown. A claude or codex account arrives as an access-token-only copy that
the daemon keeps fresh; see
[backends.md](backends.md#session-scoped-account-sync-listed-hosts). A hook machine is not a listed host, so it needs its own opt-in —
`[hook_credentials] agent`, set in the global config or narrowed per project in
its personal project config (`af config set --project <path>
hook_credentials.agent false`); a checked-in value is a load error, because
whose identity a machine may hold is never a repository's choice.

With the opt-in on, `af sessions create --account work` (or a project's
`default_accounts` entry) on a `provision_cmd` repo carries the account onto
the machine the hook returned — the record's own `host`/`port`/`user` is the
send target; there is no listed name to resolve. The licence is re-read at
every send, so revoking the opt-in stops the next send while the read-back and
teardown removal stay licensed for the recorded machine — the credentials
already placed can still leave it. Without the opt-in a create that names an
account is refused naming `hook_credentials.agent`, before any hook script
runs. The opt-in covers whichever agent the session runs, and applies only to
`provision_cmd` — a `launch_cmd` hook builds its own environment, so nothing is
sent to it.

See [backends.md](backends.md#session-scoped-account-sync-listed-hosts) for the
account-sync mechanics the hook lane shares, and [configuration.md](configuration.md)
for the key's full layering rules.

## Push credentials (`provision_cmd` only)

A `provision_cmd` session can be lent the daemon machine's GitHub login — the
same mechanism as [push credentials on a listed host](backends.md#push-credentials-listed-hosts),
opted in per project instead of per host:

```bash
af config set hook_credentials.push true                         # every project
af config set --project /path/to/repo hook_credentials.push true # one project
```

Off by default; set `false` to turn it back off. Both writes go to the
machine-local config — a checked-in value is a load error, so a repository can
never opt itself in.

**What it trusts.** While the session is live, anything inside that sandbox —
the agent, the scripts it runs, anything it leaves running — can use the
daemon's GitHub authority **for that session's own origin repository**: `git
push`, and `gh` carrying the full login. af's own provision-time clone is lent
it too, which is what lets a private https GitHub origin clone. With
`workspace_seed`, the adopt's `git fetch origin` against the repointed
`origin` is too (same credential path). The credential is fetched per use over
the session's af callback (for the clone or the adopt, straight from the
daemon over the ssh channel af is running); it is never written to a file,
an argument, a log, or the provision JSON on the sandbox. Kill, archive and
reap end access at once — a request from a dead session's callback is refused.
The agent gets its first prompt a moment before af finishes creating the
session, so a `git` or `gh` call made in that moment waits for the create (up
to 15 seconds) and is then answered like any later one. If the create is still
running after that, the refusal says the session is still starting; try again
in a moment.

Because the sandbox is made for the one session and retired with it, sessions
created by *another* session (an agent dispatching lanes — a sandbox session's
own callback credential can run `af sessions create --backend hook` in its
project, the same create a local agent can run) get credentials under the same
project opt-in — the per-host creator rule that listed hosts keep does not
apply here. In its place is a creator-eligibility stamp: a lane an ineligible
session dispatched is not lent credentials, and while the licence is on an
ineligible creator cannot run the hook create at all.

**A narrower token.** By default the lent token is the daemon machine's own
login. Set `hook_credentials.push_token_file` (a `0600` file holding one token
line) or `hook_credentials.push_token_command` (a command printing one) to lend
only that token instead, globally or per project. The project's source
replaces the global one. The source is read at every request. If it can't be
used, the request (and a provision) fails, naming the setting, and af never
falls back to the daemon's login. See
[Token source for lent push credentials](backends.md#token-source-for-lent-push-credentials).

**`launch_cmd` sessions are not covered.** That contract hands the transport
and the workspace to your script — af neither clones nor wires a callback into
it, and `hook_credentials.push` changes nothing there. Your script keeps owning
whatever authentication its clone and its `git push` need.

## Archive and restore

Durability lives in **GitHub, not the sandbox** (the epic's push/pull-branch model), identical to docker (an `ssh`/`sandbox` session preserves its workspace by default instead):

- **Archive** pushes the session branch to `origin`, then runs `delete_cmd` to reap the sandbox. The instance record persists (branch, backend, repo) — restorable.
- **Restore / recover** re-runs `launch_cmd` (with `--branch <archived-branch>`) to re-provision a fresh sandbox that clones the pushed state back, then restarts the agent. Your `launch_cmd` must fetch/checkout `--branch` when it is set (see the recipe).

## Migration recipe

`af agent-server` is a shipped subcommand, so migrating an existing remote-hook setup is mechanical: your `launch_cmd` clones `repo@branch`, runs `af agent-server`, and echoes its banner. A minimal reference `launch.sh` (the remote already has `af`, `git`, and `tmux` on `PATH`):

```bash
#!/usr/bin/env bash
set -euo pipefail

NAME="" TITLE="" REPO="" BRANCH="" PROGRAM="" PROGRAM_RESOLVED=""
SESSION_ENV=()
while [ $# -gt 0 ]; do
  case "$1" in
    --name)    NAME="$2";    shift 2;;
    --title)   TITLE="$2";   shift 2;;
    --repo)    REPO="$2";    shift 2;;
    --branch)  BRANCH="$2";  shift 2;;
    --program) PROGRAM="$2"; shift 2;;
    --program-resolved) PROGRAM_RESOLVED="--program-resolved"; shift;;
    --session-env) SESSION_ENV+=("$2"); shift 2;;
    *) shift;;
  esac
done

WORKDIR="$HOME/.af-hook/$NAME"          # or provision a pod / VM / sandbox here
rm -rf "$WORKDIR"; mkdir -p "$WORKDIR"
git clone -q "$REPO" "$WORKDIR/workspace"
if [ -n "$BRANCH" ]; then               # restore: bring the archived branch back
  # Mirror the built-in ssh/docker/provision_cmd fetchRestoreBranch. The fresh
  # clone has the origin's default branch checked out, and git refuses to fetch
  # into a branch that is checked out, so when HEAD is born we detach it first.
  # Without this, restoring a branch whose name equals the default (e.g. an
  # operator who set branch_prefix="" on a session titled "main") fails with
  # exit 128. An empty origin whose HEAD is unborn (no commits yet) can't be
  # detached — `checkout --detach` exits 128 with "You are on a branch yet to
  # be born" — so that arm uses --update-head-ok to admit the fetch into the
  # unborn branch, and only detaches + resets if the fetch "borns" HEAD (the
  # restore branch is the one HEAD was unborn on); a fetch onto a different
  # branch leaves HEAD unborn and needs no cleanup, keeping the restored
  # branch free for the agent-server's later `git worktree add`.
  WS="$WORKDIR/workspace"
  if git -C "$WS" rev-parse -q --verify HEAD >/dev/null; then
    git -C "$WS" checkout -q --detach
    git -C "$WS" fetch -q origin "$BRANCH:$BRANCH"
  else
    git -C "$WS" fetch -q --update-head-ok origin "$BRANCH:$BRANCH"
    if git -C "$WS" rev-parse -q --verify HEAD >/dev/null; then
      git -C "$WS" checkout -q --detach
      git -C "$WS" reset -q --hard
    fi
  fi
fi

# Start the agent-server; capture its startup banner (one JSON line on stdout).
# `nohup … &` detaches it: this script exits as soon as it has the banner, and the
# server must outlive it. Both redirects are required. `>"$BANNER"` keeps the
# server off THIS script's stdout, which carries the endpoint record and nothing
# else, and gives us the banner to read; `2>"$LOG"` is where its own startup
# errors land, for the failure branch below to surface.
BANNER="$WORKDIR/banner.json"
LOG="$WORKDIR/agent-server.log"
ARGS=(agent-server --listen 0.0.0.0:0 --repo "$WORKDIR/workspace" --title "$TITLE")
[ -n "$PROGRAM" ] && ARGS+=(--program "$PROGRAM")
[ -n "$PROGRAM_RESOLVED" ] && ARGS+=("$PROGRAM_RESOLVED")
for ENV_NAME in "${SESSION_ENV[@]}"; do ARGS+=(--session-env "$ENV_NAME"); done
nohup af "${ARGS[@]}" >"$BANNER" 2>"$LOG" &
echo $! > "$WORKDIR/pid"

# Wait for the banner, then re-emit it as the endpoint contract.
for _ in $(seq 1 200); do grep -q '"addr"' "$BANNER" && break; sleep 0.1; done
ADDR=$(sed -n 's/.*"addr":"\([^"]*\)".*/\1/p' "$BANNER")
TOKEN=$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "$BANNER")
# Always echo the server's own output on failure. af reports what this script
# prints, so anything you do not surface here reaches nobody.
[ -n "$ADDR" ] || { echo "af agent-server printed no banner; its output was:" >&2; cat "$LOG" >&2; exit 1; }
printf '{"url":"http://%s","token":"%s"}\n' "$ADDR" "$TOKEN"
```

> **Why `nohup` and not `setsid`?** `setsid` is part of util-linux and **does not
> exist on macOS**, so a Mac user copying an earlier version of this recipe got
> `setsid: command not found` (#1946). `nohup` is POSIX and present on both.
>
> What the detach actually needs here is for the server to outlive this script,
> and the `&` alone already delivers that: the script exits immediately, and the
> kernel reparents the server to `init`/`launchd`. `nohup` adds immunity to the
> `SIGHUP` you would get by running this script by hand from a terminal that then
> closes. `setsid` additionally made the server a session leader, which this
> recipe never relied on.
>
> If you replace this with your own launcher, keep the two properties that matter:
> the server **survives this script**, and it **does not inherit this script's
> stdout**. A process writing to stdout puts its output where only the endpoint
> record belongs, and the provision fails naming the line. Its stderr may be
> inherited freely.

The matching `delete.sh`:

```bash
#!/usr/bin/env bash
set -euo pipefail
NAME=""
while [ $# -gt 0 ]; do case "$1" in --name) NAME="$2"; shift 2;; *) shift;; esac; done
WORKDIR="$HOME/.af-hook/$NAME"
[ -f "$WORKDIR/pid" ] && kill "$(cat "$WORKDIR/pid")" 2>/dev/null || true
rm -rf "$WORKDIR"
```

For a real orchestrator, replace `WORKDIR=…` / `nohup af …` with your provisioning (create a pod, `ssh` to a host, spin up a Modal/Daytona sandbox) and run `af agent-server` there, then surface its banner however you reach it (e.g. read a published address). The daemon only needs the `url` and `token` back — over plain HTTP, so make sure the address you hand back is reachable from the daemon on a private network or tunnel.

## Migrating to an endpoint-only stdout

Since [#2845](https://github.com/sachiniyer/agent-factory/issues/2845), `launch_cmd`'s stdout carries the endpoint JSON and nothing else. **Most scripts need no change** — if yours only ever `echo`s the endpoint, and everything it backgrounds is already redirected, you are done. What breaks is a script that lets another writer inherit stdout, and the fix is one redirect per writer.

**Do I need to change anything?** Run your `launch_cmd` by hand with stderr discarded, so what you see is exactly what af parses. **This provisions real infrastructure**, so the reap is part of the check, not an afterthought — run both lines:

```bash
./.agent-factory/hooks/launch.sh --name migration-check --title 'migration check' \
  --repo "$(git remote get-url origin)" 2>/dev/null
./.agent-factory/hooks/delete.sh --name migration-check      # reap it, whatever the above printed
```

One JSON object and nothing else means you are already compliant. Any other line — a progress message, a tunnel's log, a second record — is what af now refuses.

**Before** — the tunnel inherits stdout, so its log lines land on the endpoint's stream:

```bash
# provision, then open the forward that makes the server reachable
kubectl port-forward "pod/$NAME" 8443:8443 &                    # ← prints "Forwarding from …" on stdout
echo "waiting for the agent-server"                             # ← and this is on stdout too
printf '{"url":"http://127.0.0.1:8443","token":"%s"}\n' "$TOKEN"
```

**After** — every other writer is given somewhere else to go:

```bash
kubectl port-forward "pod/$NAME" 8443:8443 >/dev/null 2>&1 &    # ← or >>"$WORKDIR/tunnel.log" 2>&1
echo "waiting for the agent-server" >&2                         # ← progress belongs on stderr
printf '{"url":"http://127.0.0.1:8443","token":"%s"}\n' "$TOKEN"
```

The endpoint `printf` is unchanged, and always is: it is the one thing stdout is for. The three substitutions around it cover essentially every script:

| On stdout today | Change to |
|---|---|
| `mytunnel &` | `mytunnel >/dev/null 2>&1 &` — or `mytunnel >>"$WORKDIR/tunnel.log" 2>&1 &` to keep the log |
| `echo "progress…"` | `echo "progress…" >&2` |
| `some-cli provision` (chatty, output unused) | `some-cli provision >&2` — or `some-cli provision >/dev/null 2>&1` to drop it |

Keep the endpoint `printf`/`echo` itself exactly as it is: it is the one thing stdout is for. If you miss a writer, af tells you the contract was violated and names the redirect.

## Migrating from the old contract

| Old | New |
|---|---|
| `launch_cmd` echoes `{"name","status"}` | `launch_cmd` echoes `{"url","token"}` (plain-HTTP URL) and starts an `af agent-server` |
| `list_cmd` enumerated remote sessions | **Removed.** The daemon owns sessions; restore re-runs `launch_cmd --branch`. |
| `attach_cmd` proxied a terminal / captured preview | **Removed.** Attach + preview go over the agent-server's `ws://` stream. |
| `terminal_cmd` powered the Terminal tab | **Removed.** The agent-server manages tabs natively. |
| `delete_cmd --name <slug> --json` | `delete_cmd --name <slug>` (unchanged in spirit) |

Delete the `list_cmd`, `attach_cmd`, and `terminal_cmd` keys from your config — they now cause an actionable error — and update `launch_cmd` per the recipe above.

## Example

See `examples/remote-hooks/` for skeleton `launch.sh` / `delete.sh` implementing this protocol.
