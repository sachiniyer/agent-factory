package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/git"
)

// Adopting a pre-seeded workspace (#5571 W11): when provision_cmd's record
// carries "workspace_seed", the clone that would normally create the session's
// workspace is replaced by verifying and adopting the checkout the provisioned
// host already holds — a snapshot's copy of the project with its dependencies
// installed and its builds done. Everything downstream of the workspace step
// (repo-local git identity, the agent-server, hooks) then runs in the seed
// exactly as it would in the clone.
//
// The two scripts below run over the provisioned host's ssh session.
//
// The check prints ONE verdict line on stdout:
//
//	MISSING      — the path does not exist
//	NOTDIR       — the path exists but is not a directory
//	NOTREPO      — not a git working tree (includes a bare repo and a .git leaf)
//	NOTROOT <r>  — inside a work tree but not at its root <r>
//	NOWRITE      — the ssh user cannot write the checkout or its git metadata
//	LEASED <b>   — a live session on branch <b> already adopted this seed
//	NOORIGIN     — a work tree with no origin remote
//	DIRTY        — tracked or staged changes; untracked files do not count
//	SUBMODULE <r>— the seed carries submodule state <r>
//	EMBEDDED <r> — an untracked embedded checkout (a second .git) in the
//	              workspace <r>
//	SPARSE <r>   — the index carries bits that lie about content <r>
//	SYMREF <r>   — a snapshot-planted symbolic ref <r>
//	LINKED <r>   — a linked worktree (a .git file/symlink or commondir
//	              indirection): the repo metadata is shared with a parent
//	              the scrub and repoint must not rewrite <r>
//	ALTERNATES <r>— objects/info/alternates borrows another repo's store <r>
//	SHALLOW <r>  — a shallow clone: fetch/push depth diverges from a cold
//	              clone's <r>
//	MIDOP <r>    — a merge/cherry-pick/rebase is in progress <r>
//	RUNTIME <r>  — the workspace contains af's own runtime session root or
//	              is $HOME (or an ancestor of it) <r>
//	OK <u> [<u>] — a clean, writable work tree; the last fields are the seed's
//	              origin URL and this session's clone URL, each resolved to its
//	              canonical path on the host when it names a directory (a
//	              symlinked /var must compare equal to its /private/var target)
//
// A verdict other than OK declines the ADOPTION in one of two ways. Most
// non-OK verdicts — the whole decline probe (SUBMODULE/EMBEDDED/SPARSE/
// SYMREF/LINKED/ALTERNATES/SHALLOW/MIDOP/RUNTIME) plus the legitimate-but-unusable
// states
// (MISSING, NOORIGIN, DIRTY, LEASED) — fall back to the cold clone: a seed
// is only an optimisation, so the clone the record would have produced
// anyway is always the right answer when adoption cannot proceed, and the
// reason is logged rather than failing the provision. The hard refuses that
// remain are truth violations — a different repository (MISMATCH), a path
// that is not the checkout it claims (NOTDIR/NOTREPO/NOTROOT), or a checkout
// the user cannot write (NOWRITE) — where a clone would mask a broken
// record. Git's own diagnostics go to stderr, which the caller folds into
// the error rather than discarding.
//
// The adopt script then claims the seed's single-session lease, scrubs the
// repo-local config the snapshot carried (the checkout is not trusted — see
// the script comments), repoints origin at the session's clone URL, fetches
// it in place — with an explicit refspec for the archived branch on a
// restore, so a --single-branch seed whose fetch config names only its
// snapshot branch still materializes it — checks out the session's branch —
// created from the default-branch head on a fresh create, resumed at its
// archived commit on a restore — and records the untracked set for
// archive --push. Untracked build outputs (node_modules, dist, …) are never
// touched: they are what makes the seed worth adopting.

// workspaceSeedGitcDef is the shell function af's git in the seed runs
// through: the checkout's repo-local config is not trusted, so hooksPath and
// fsmonitor are pinned off for every call (no repo-configured exec may fire)
// and submodule recursion is pinned off (a fetch/checkout/status must never
// descend into a submodule worktree on its own — every fetch below also
// carries --no-recurse-submodules). The untracked cache is pinned too: a
// stale cache the image carried would hand `ls-files --others` a made-up
// answer — the EMBEDDED probe and the untracked baseline both read that
// enumeration. -c propagates through GIT_CONFIG_PARAMETERS into submodule
// children. System and global config are NOT dropped: they are the host
// admin's own layer — outside the checkout the threat model distrusts —
// and legitimate hosts carry real configuration there (safe.directory
// exemptions for bind-mounted mirrors, corporate CAs, proxies,
// url.*.insteadOf mirrors) that the cold clone this adopt replaces would
// read exactly the same way; the -c pins still outrank every layer for the
// exec surfaces they name.
const workspaceSeedGitcDef = `gitc() { GIT_NO_REPLACE_OBJECTS=1 git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.untrackedCache=false -c submodule.recurse=false -C "$d" "$@"; }
`

// workspaceSeedDeclineProbe detects seed state af cannot cheaply prove safe —
// declined into the cold clone rather than sanitized piecemeal, because a
// seed is only an optimisation. LINKED state (a .git file/symlink or
// commondir indirection: the repo metadata is shared with a parent repo,
// and the scrub/repoint/fetches below would rewrite state the parent and
// its sibling worktrees own); SUBMODULE state (an initialized .git/modules
// tree, a .gitmodules file, a gitlink in the index or in HEAD's tree — a
// second repository with its own config, hooks, replace refs and gitdir
// indirection); EMBEDDED state (an untracked embedded checkout — the same
// second-repository state as SUBMODULE, minus the registration; archive
// would publish it as a gitlink whose contents no clone can fetch);
// RUNTIME state (the workspace contains af's own runtime session root, or
// is $HOME or an ancestor of it — a home or dotfiles checkout: the files
// af writes there after adoption, callback tokens included, would sit in
// the worktree archive --push sweeps, #8332);
// SPARSE state (index bits that lie about content:
// skip-worktree outlives the scrub's removal of sparse config so the
// adopted checkout misses files a cold clone has, and assume-unchanged
// makes status report a modified file clean forever); FILTERED state
// (repo-configured filter.* drivers — status runs the clean filter to
// re-hash a stat-dirty file, and a read-only check can neither pin that
// exec nor trust the verdict it writes); PARTIAL state (a --filter
// clone — the scrub removes its promisor config, stranding the objects
// it never fetched and landing a checkout with files absent);
// ALTERNATES state
// (objects/info/alternates couples the workspace to another repo's object
// store); SHALLOW state (a --depth clone's fetch/push semantics diverge
// from a cold clone's); MIDOP state (merge/cherry-pick/rebase markers that
// would steer the agent's first commit); and SYMREF state (a symbolic ref
// af did not write — a planted remote-tracking or branch symref resolves
// the fetch destinations and ancestry reads through attacker-chosen
// indirection; only a clone's own origin/HEAD into refs/remotes/origin/ is
// tolerated). The reason lands in $decline_why for the stage's own verdict
// line (the check emits "$decline_kind $decline_why"; the adopt writes
// workspace_seed_fallback:). The probe is reads-only — the check stage
// mutates nothing at all, and in the adopt it runs before the config scrub.
const workspaceSeedDeclineProbe = `decline_kind=""; decline_why=""
# af_inside answers whether a path lies in the workspace or IS it — both
# sides physical, so a symlinked $HOME compares as the directory it names.
# A path that does not exist yet keeps its spelling.
seed_phys=$(cd "$d" 2>/dev/null && pwd -P) || seed_phys=""
af_inside() {
  p=$1
  [ -n "$p" ] && [ -n "$seed_phys" ] || return 1
  if [ -d "$p" ]; then p=$(cd "$p" 2>/dev/null && pwd -P) || return 1; fi
  [ "$seed_phys" = / ] && return 0
  case "$p/" in "$seed_phys"/*) return 0 ;; esac
  return 1
}
# af's own runtime session root inside the workspace — or the workspace
# being $HOME or one of its ancestors, which holds the default root and the
# binary cache beside it — puts every file af writes there after adoption
# (callback tokens, the runtime identity, synced accounts) in the tree
# archive --push sweeps. Decline into the clone, whose workspace lives in
# the session dir instead (#8332).
if af_inside "$af_root" || af_inside "$HOME"; then
  decline_kind=RUNTIME; decline_why="the workspace holds af's runtime session directory — it is the home directory, an ancestor of it, or contains the session root";
elif [ -f "$d/.git" ] || [ -L "$d/.git" ] || [ -f "$gd/commondir" ]; then
# A .git FILE or symlink — or a commondir pointer inside the gitdir — is a
# linked worktree: the repo metadata is SHARED with the parent repo and its
# sibling worktrees, so the scrub, the origin repoint and the fetches below
# would rewrite state the parent owns. There is no per-worktree way to
# isolate that — decline into the clone.
  decline_kind=LINKED; decline_why="a linked worktree or redirected gitdir — its repo metadata is shared with a parent af must not rewrite";
elif [ -d "$cdir/modules" ]; then decline_kind=SUBMODULE; decline_why="an initialized .git/modules tree";
elif [ -f "$d/.gitmodules" ]; then decline_kind=SUBMODULE; decline_why="a .gitmodules file";
elif gitc ls-files -s | grep -q '^160000 '; then decline_kind=SUBMODULE; decline_why="a gitlink recorded in the index";
elif gitc cat-file -e "HEAD:.gitmodules" 2>/dev/null; then decline_kind=SUBMODULE; decline_why=".gitmodules in HEAD's tree";
elif gitc ls-tree -r HEAD 2>/dev/null | grep -q '^160000 '; then decline_kind=SUBMODULE; decline_why="a gitlink in HEAD's tree";
# An untracked embedded checkout is the same class — a second .git inside
# the workspace with its own config, hooks and replace refs, none of which
# the scrub reaches. ls-files --others lists it as a trailing-slash entry.
elif gitc ls-files --others -z | tr '\0' '\n' | grep -q '/$'; then decline_kind=EMBEDDED; decline_why="an embedded checkout in the workspace — an untracked .git af cannot cheaply prove safe";
elif gitc ls-files -t | grep -q '^S '; then decline_kind=SPARSE; decline_why="skip-worktree entries in the index (a sparse checkout)";
# assume-unchanged is the same lie: status reports a modified file clean,
# and the bit survives adoption, hiding that file from archive's gate
# forever. -v lowercases the tag for it (H cached -> h).
elif gitc ls-files -v | grep -q '^[a-z] '; then decline_kind=SPARSE; decline_why="assume-unchanged entries in the index — status would report a modified seed clean";
# filter.* drivers in the seed's own config are the one exec surface a
# READ-ONLY check cannot pin: status re-hashes a stat-dirty file through
# the clean filter, so the seed's own command would exec mid-check and its
# output answers the dirty verdict — both unverifiable. Repo scope only
# (local + worktree config and their include chains): a global/system
# filter.* is the host's own layer a cold clone reads identically.
elif [ -n "$(gitc config --local --includes --get-regexp '^filter\.' 2>/dev/null; gitc config --worktree --includes --get-regexp '^filter\.' 2>/dev/null)" ]; then
  decline_kind=FILTERED; decline_why="repo-configured filter drivers — status's clean-filter exec cannot be pinned read-only";
# A --filter partial clone couples the workspace to a promisor remote for
# objects it never fetched — and the config scrub drops remote.*.promisor
# and remote.*.partialclonefilter, so the omitted blobs can NEVER be
# retrieved: checkout reports success with the filtered files absent and
# reported deleted. A cold clone materializes them all. The config keys
# say it outright; the *.promisor pack markers catch a seed whose config
# was already stripped.
elif [ -n "$(find "$cdir/objects/pack" -name '*.promisor' -print -quit 2>/dev/null)" ] || [ -n "$(gitc config --local --includes --get-regexp '^(remote\..*\.(promisor|partialclonefilter)|extensions\.partialclone)$' 2>/dev/null; gitc config --worktree --includes --get-regexp '^(remote\..*\.(promisor|partialclonefilter)|extensions\.partialclone)$' 2>/dev/null)" ]; then
  decline_kind=PARTIAL; decline_why="a partial clone — its omitted objects can never be lazily fetched once the promisor config is scrubbed";
# A --shared/--reference seed borrows another repo's object store: absent
# on a re-imaged host every local-object read dies mid-session, and present
# it couples this workspace's survival to that repo's gc forever.
elif [ -s "$cdir/objects/info/alternates" ]; then decline_kind=ALTERNATES; decline_why="an objects/info/alternates — the seed borrows another repo's object store";
# A --depth seed carries shallow semantics a cold clone never has: history
# reads, fetch and push depth all diverge.
elif [ -f "$cdir/shallow" ]; then decline_kind=SHALLOW; decline_why="a shallow clone — its fetch/push depth diverges from a cold clone's";
# Mid-operation marker state survives a clean tree — CHERRY_PICK_HEAD alone
# would steer the agent's first commit.
elif [ -e "$gd/MERGE_HEAD" ] || [ -e "$gd/CHERRY_PICK_HEAD" ] || [ -e "$gd/REVERT_HEAD" ] || [ -e "$gd/REBASE_HEAD" ] || [ -d "$gd/rebase-merge" ] || [ -d "$gd/rebase-apply" ] || [ -e "$gd/sequencer" ]; then
  decline_kind=MIDOP; decline_why="a mid-operation state (merge, cherry-pick or rebase in progress)";
fi
# Symbolic refs are the same class: a snapshot-planted symref — a remote-
# tracking ref aimed at refs/heads/*, a branch name, a tag — resolves the
# fetch destinations and ancestry/checkout reads through attacker-chosen
# indirection (refs/remotes/origin/<b> → refs/heads/<b> overwrites the local
# branch before the restore guard reads it). for-each-ref resolves and
# hides a symref whose target is missing, so scan the loose ref files
# instead — symrefs are never packed. A fresh clone writes exactly one —
# origin/HEAD into the tracking namespace — tolerate only that.
# The scan is a function, called as $(af_foreign_symrefs), and never inlined
# into the $(...): bash 3.2 — macOS's /bin/sh — ends a command substitution
# at the first unparenthesized ")" of a case pattern inside it, so the inline
# form read EVERY seed as SYMREF there, a plain clone included (#8444).
af_foreign_symrefs() {
  find "$cdir/refs" -type f 2>/dev/null | while read -r rf; do
    IFS= read -r first < "$rf" 2>/dev/null || continue
    case "$first" in ref:\ *) ;; *) continue ;; esac
    case "$rf:${first#ref: }" in
      */refs/remotes/origin/HEAD:refs/remotes/origin/*) ;;
      *) echo "$rf" ;;
    esac
  done
}
if [ -z "$decline_kind" ]; then
  if [ -n "$(af_foreign_symrefs)" ]; then
    decline_kind=SYMREF
    decline_why="a symbolic ref in the snapshot — only a clone's own origin/HEAD may be one"
  fi
fi
`

// workspaceSeedConfigScrub rewrites EVERY config file git can read inside
// the seed to ONLY the keys a fresh checkout legitimately holds. It runs
// ONLY inside the adopt, AFTER the lease claim — never in the check: the
// check must be strictly read-only, because two provisions can verify the
// same seed concurrently, and a losing provision's scrub running after the
// winner claimed and configured would delete the live session's committer
// identity and credential helper. The lease claim is the serialization
// point: whoever holds it owns the checkout's config. A blocklist
// cannot win here — filter.*.clean/smudge, diff.*.textconv, merge.*.driver,
// core.pager, core.editor, gpg.program, url.*.insteadOf, include*,
// credential.*.helper, remote.*.uploadpack/receivepack/proxy/pushurl/push
// and more all reach exec or redirect surfaces af's fetch/checkout/status
// calls will hit — so the config is rebuilt instead of audited, and not just
// the top one: a linked worktree's config.worktree gets the same treatment.
// `git config --file --list` is a pure file read: it executes nothing, and
// --show-origin lets only entries that came FROM that file survive
// (include-supplied keys can never enter the rewrite). core.worktree stays:
// a relocated gitdir (a linked worktree's) needs it to find its checkout
// back. submodule.* keys do NOT stay: any submodule state was refused
// outright above, so surviving ones are stale leftovers a fresh checkout
// would not carry.
const workspaceSeedConfigScrub = `cdir=$(gitc rev-parse --git-common-dir 2>/dev/null)
case "$cdir" in /*) ;; *) cdir="$d/$cdir";; esac
normcfg() {
  cfg="$1"
  [ -f "$cfg" ] || [ -L "$cfg" ] || return 0
  # A config path resolving to a DIRECTORY is not a config file — a symlink
  # naming one would make mv follow it and write <dir>/config on the host.
  if [ -d "$cfg" ]; then
    echo "workspace_seed: $cfg resolves to a directory, not a config file — declining"; return 1
  fi
  cfgdir=${cfg%/*}
  if [ ! -w "$cfgdir" ]; then
    echo "workspace_seed: cannot normalize $cfg — its directory is not writable; declining"; return 1
  fi
  # The replacement is written inside a fresh private (0700) mktemp -d
  # directory — created inside the config's own directory so the mv is a
  # same-filesystem atomic rename. Neither the dir nor the file inside it
  # has a name the snapshot could have pre-planted: a predictable
  # .af-normalized would have let a planted symlink redirect the
  # truncation at a host file.
  newdir=$(mktemp -d "$cfgdir/.af-scrub.XXXXXX") || return 1
  newcfg="$newdir/config"
  git config --file "$cfg" --list --show-origin 2>/dev/null | \
  while IFS="$(printf '\t')" read -r src kv; do
    [ "$src" = "file:$cfg" ] || continue
    case "$kv" in *=*) v=${kv#*=};; *) v=true;; esac
    case "${kv%%=*}" in
      remote.origin.fetch)
        # Only tracking-namespace destinations survive. A refspec whose DST
        # is outside refs/remotes/* — refs/heads/* overwriting the seed's own
        # local branches (the session branch the restore guard reads AFTER a
        # fetch), refs/replace/* smuggling replacement objects in — is not a
        # shape a fresh checkout writes and is dropped outright.
        case "$v" in *:refs/remotes/*)
          gitc config --file "$newcfg" --add "remote.origin.fetch" "$v" ;;
        esac ;;
      core.repositoryformatversion|core.filemode|core.bare|core.worktree|\
core.logallrefupdates|core.ignorecase|core.precomposeunicode|\
extensions.*|remote.origin.url|\
branch.*.remote|branch.*.merge)
        gitc config --file "$newcfg" --add "${kv%%=*}" "$v" ;;
    esac
  done
  # No allowlisted keys at all still means a (empty) normalized config —
  # gitc --add only creates the file when something survived.
  [ -f "$newcfg" ] || : > "$newcfg"
  if mv -f "$newcfg" "$cfg"; then
    rmdir "$newdir"
  else
    rm -f "$newcfg"; rmdir "$newdir"; return 1
  fi
}
{
  printf '%s\n' "$cdir/config" "$cdir/config.worktree"
  if [ -d "$cdir/worktrees" ]; then
    find "$cdir/worktrees" -name 'config.worktree' \( -type f -o -type l \) -print
  fi
} | while IFS= read -r cfg; do
  normcfg "$cfg" || { echo "workspace_seed: could not normalize $cfg — declining"; exit 1; }
done || exit 1
# Replace refs and grafts are not config keys — no rewrite reaches them, and
# a planted refs/replace/<sha> makes every read (this probe, the checkout,
# the agent's own git calls for the life of the workspace) materialize
# different content under the real SHA. A fresh clone has none, so delete
# them outright; GIT_NO_REPLACE_OBJECTS in gitc already covers the interim
# and the fetch-destination filter above keeps new ones out.
gitc for-each-ref --format='%(refname)' refs/replace 2>/dev/null | \
while IFS= read -r rr; do
  [ -z "$rr" ] && continue
  gitc update-ref -d "$rr" || exit 1
done || { echo "workspace_seed: could not drop inherited replace refs — declining"; exit 1; }
# info/exclude and info/attributes are the image's LOCAL rules: a fresh
# clone carries neither (exclude is template comments, attributes nothing),
# and keeping them would let image ignore rules hide session files from
# archive --push's add or skew checkout fidelity vs. the cold clone.
rm -f "$cdir/info/grafts" "$cdir/info/exclude" "$cdir/info/attributes"
`

// workspaceSeedLeaseRefusal is the adopt script's claim-stage refusal line —
// printed on the workspace_seed_fallback marker so losing the lease race gets
// the clone, not a failed provision. It is also the ONLY line that
// distinguishes "another session holds the lease" from a post-claim failure:
// adoptWorkspaceSeed greps for it to decide whether this attempt owns the
// lease its teardown may later release.
const workspaceSeedLeaseRefusal = "the seed is already leased to a live session; refusing to re-branch its workspace"

// workspaceSeedCheckScript reports the one-line verdict described above.
// It is STRICTLY READ-ONLY — no config rewrite, no ref delete, no info/
// removal — because two provisions can verify the same seed concurrently:
// a slower loser's mutation landing after the winner claimed the lease and
// configured the workspace would delete the live session's committer
// identity and credential helper. Every git call runs through gitc (hooks,
// fsmonitor, the untracked cache and submodule recursion pinned off, and
// GIT_NO_REPLACE_OBJECTS covering the reads) so the unscrubbed config
// cannot make the verdict lie; the config rewrite itself happens in the
// adopt, after the lease claim serializes the two attempts.
//
// sessionRoot is the shell word naming the root the provision mktemp's its
// session dir under (sessionRootDir) — the decline probe's RUNTIME verdict
// compares it against the seed.
func workspaceSeedCheckScript(seed, cloneURL, sessionRoot string) string {
	return fmt.Sprintf(
		`d=%s
af_root=%s
if [ ! -e "$d" ]; then echo MISSING; exit 0; fi
if [ ! -d "$d" ]; then echo NOTDIR; exit 0; fi
%sif ! gitc rev-parse --is-inside-work-tree >/dev/null 2>&1; then echo NOTREPO; exit 0; fi
root=$(gitc rev-parse --show-toplevel 2>/dev/null)
if [ -z "$root" ] || [ "$root" != "$(cd "$d" && pwd -P)" ]; then echo "NOTROOT $root"; exit 0; fi
gd=$(gitc rev-parse --absolute-git-dir 2>/dev/null)
cdir=$(gitc rev-parse --git-common-dir 2>/dev/null)
case "$cdir" in /*) ;; *) cdir="$d/$cdir";; esac
if [ -f "$gd/%s" ]; then echo "LEASED $(cat "$gd/%s" 2>/dev/null)"; exit 0; fi
# LEASED and the decline probe answer BEFORE the writability gate: all of
# them fall back to the clone anyway, and a leased or shared-metadata seed
# on a read-only gitdir must decline, not hard-refuse the provision.
%sif [ -n "$decline_kind" ]; then echo "$decline_kind $decline_why"; exit 0; fi
if [ ! -w "$d" ] || [ -z "$gd" ] || [ ! -w "$gd" ] || [ -z "$cdir" ] || [ ! -w "$cdir" ]; then echo NOWRITE; exit 0; fi
if ! gitc remote get-url origin >/dev/null 2>&1; then echo NOORIGIN; exit 0; fi
if [ -n "$(gitc status --porcelain -uno)" ]; then echo DIRTY; exit 0; fi
# A URL that names a directory resolves to its canonical path right here on
# the host, so a path crossing a symlink (/var to /private/var, a linked
# checkout dir) compares equal to the same directory spelled differently.
canonurl() {
  (
    cd "$d" || exit 0
    case "$1" in
      file://*) p=${1#file://}; if [ -d "$p" ]; then cd "$p" && printf 'file://%%s\n' "$(pwd -P)"; else printf '%%s\n' "$1"; fi ;;
      *) if [ -d "$1" ]; then cd "$1" && pwd -P; else printf '%%s\n' "$1"; fi ;;
    esac
  )
}
printf 'OK\t%%s\t%%s\n' "$(canonurl "$(gitc remote get-url origin)")" "$(canonurl %s)"`,
		shellQuote(seed), sessionRoot, workspaceSeedGitcDef, git.SeedLeaseFileName, git.SeedLeaseFileName,
		workspaceSeedDeclineProbe, shellQuote(cloneURL))
}

// seedFallbackError is a seed refusal that falls back to the cold clone: the
// seed's state could not be cheaply proven safe (today: ANY submodule
// state, or a sparse index), and a seed is only an optimisation — the clone
// the record would have produced anyway is always the safe answer. The
// caller distinguishes it from a hard refusal with errors.As.
type seedFallbackError struct {
	seed   string
	reason string
}

func (e *seedFallbackError) Error() string {
	return fmt.Sprintf("workspace_seed %q: %s; falling back to a clean clone", e.seed, e.reason)
}

// workspaceSeedFallbackMarker is the adopt script's stderr prefix for a
// decline that falls back to the clone — the post-check window's equivalent
// of the check's SUBMODULE verdict (seed state planted after the check, or
// submodule state the fetched target revision carries). Other declines stay
// hard failures.
const workspaceSeedFallbackMarker = "workspace_seed_fallback:"

// seedFromBundle streams spec.SeedBundlePath into the session dir and fetches
// spec.SeedRefs from it as local refs of the cloned workspace (W7.9). A no-op
// when no bundle was given, so every ordinary create is unchanged.
func (w *sandboxWorkspace) seedFromBundle(timeout time.Duration) error {
	if w.spec.SeedBundlePath == "" {
		return nil
	}
	if len(w.spec.SeedRefs) == 0 {
		return fmt.Errorf("seeding the remote workspace: a bundle was given with no refs to fetch")
	}
	f, err := os.Open(w.spec.SeedBundlePath)
	if err != nil {
		return fmt.Errorf("seeding the remote workspace: %w", err)
	}
	defer f.Close()
	dst := w.SeedBundlePath()
	if out, err := w.shell.Run(timeout, "cat > "+shellQuote(dst), f, true); err != nil {
		return fmt.Errorf("streaming the seed bundle to the remote failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	args := make([]string, 0, len(w.spec.SeedRefs))
	for _, ref := range w.spec.SeedRefs {
		args = append(args, shellQuote(ref+":"+ref))
	}
	// git refuses to fetch into the branch a non-bare repo has checked out, and
	// the clone has the origin's default branch checked out — the very branch a
	// session working on it brings (#5685). When the clone's HEAD is born, detach
	// HEAD first: the clone was made a moment ago and is clean, so this moves
	// nothing on disk, and the session's worktree is created later by the
	// agent-server on its own branch.
	//
	// An unborn HEAD (empty origin) needs the --update-head-ok spelling: git
	// treats an unborn branch as occupied, so a plain fetch into it is refused
	// outright. But that is NOT the "no checkout to protect" case an earlier
	// comment claimed — if the seed brings the very branch HEAD is unborn on
	// (the #5685 case), the fetch "borns" it: HEAD comes to point at the seeded
	// commit while the index and worktree still reflect the empty pre-seed
	// state, and the branch is left checked out in the clone's own tree. The
	// downstream `git worktree add <branch>` (session/git/worktree_ops.go) is
	// then refused with "'<branch>' is already used by worktree at
	// '.../workspace'", and the staged deletions the stale index shows mean a
	// later commit in the clone silently empties the branch. So after that
	// fetch, apply the same detach + reset cleanup the born arm gets — but ONLY
	// once HEAD is actually born: seeding a non-matching branch leaves HEAD
	// unborn, where `checkout --detach` fails ("You are on a branch yet to be
	// born") and the pre-seed state is already correct. `reset --hard` resyncs
	// the index/worktree to the seeded commit, clearing the phantom staged
	// deletions, and detaching frees the branch for the agent-server's later
	// `worktree add`.
	ws := shellQuote(w.WorkspacePath())
	script := fmt.Sprintf(
		"if git -C %[1]s rev-parse -q --verify HEAD >/dev/null; then git -C %[1]s checkout -q --detach && git -C %[1]s fetch %[2]s %[3]s; "+
			"else git -C %[1]s fetch --update-head-ok %[2]s %[3]s && if git -C %[1]s rev-parse -q --verify HEAD >/dev/null; then git -C %[1]s checkout -q --detach && git -C %[1]s reset -q --hard; fi; "+
			"fi && rm -f %[2]s",
		ws, shellQuote(dst), strings.Join(args, " "))
	if out, err := w.shell.Run(timeout, script, nil, true); err != nil {
		return fmt.Errorf("seeding the remote workspace from the move bundle failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// overlayMoveWorktree creates a moved session's linked worktree on its branch
// and lays the snapshot's uncommitted work over it (#8656), then marks it
// adopted so the agent-server binds it and starts no agent of its own. A no-op
// unless the spec carries a move overlay.
func (w *sandboxWorkspace) overlayMoveWorktree(timeout time.Duration) error {
	if w.spec.MoveOverlay == "" {
		return nil
	}
	wt := w.SessionDir + "/" + moveWorktreeSubdir
	script := fmt.Sprintf("git -C %s worktree add -q %s %s && cd %s && { %s\n}",
		shellQuote(w.WorkspacePath()), shellQuote(wt), shellQuote(w.spec.Branch), shellQuote(wt), w.spec.MoveOverlay)
	if out, err := w.shell.Run(timeout, script, nil, true); err != nil {
		return fmt.Errorf("creating the moved session's worktree on the sandbox failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	w.adoptedWorktree = wt
	return nil
}

// SeedBundlePath is where the seed bundle is staged inside the session dir.
func (w *sandboxWorkspace) SeedBundlePath() string { return w.SessionDir + "/seed.bundle" }

// provisionWorkspace gives the session its workspace: the adopted seed when
// provision_cmd named one and it verifies, the cold clone otherwise — and
// the cold clone TOO when the seed declines, since a seed is only an
// optimisation: state af cannot cheaply prove safe never fails the provision
// or gets sanitized piecemeal; it falls back with a one-line reason in the
// log. The lease acquisition fact is carried either way, so the reap
// releases only what this attempt actually claimed.
func (p *sandboxProvisioner) provisionWorkspace(w *sandboxWorkspace) error {
	if w.spec.WorkspaceSeed == "" {
		return w.cloneWorkspace(sshProvisionStepTimeout, sshShortStepTimeout)
	}
	if err := w.adoptWorkspaceSeed(sshProvisionStepTimeout, sshShortStepTimeout); err != nil {
		p.seedLeaseHeld = w.seedLeaseHeld
		var fb *seedFallbackError
		if !errors.As(err, &fb) {
			return err
		}
		log.WarningLog.Printf("sandbox provision: %v", err)
		return w.cloneWorkspace(sshProvisionStepTimeout, sshShortStepTimeout)
	}
	p.seedLeaseHeld = w.seedLeaseHeld
	return nil
}

// WorkspacePath is the session workspace's location: the clone inside the
// session directory, or the adopted seed's own path when provision_cmd named
// one — the seed IS the workspace, not a staging area to copy out of.
func (w *sandboxWorkspace) WorkspacePath() string {
	if w.seedPath != "" {
		return w.seedPath
	}
	return w.SessionDir + "/" + sshWorkspaceSubdir
}

// seedLeaseBranchOf is the branch this attempt's adoption lease names — the
// session branch on a create, the archived one on a restore. Persisted in
// the cleanup record so a restarted reap can still satisfy the lease's
// content guard; the in-memory field covers the restored-record path.
func (p *sandboxProvisioner) seedLeaseBranchOf() string {
	if p.seedLeaseBranch != "" {
		return p.seedLeaseBranch
	}
	if p.spec.RestoreBranch != "" {
		return p.spec.RestoreBranch
	}
	return p.spec.Branch
}

// seedLeaseReleaseScript is the reap's lease-release fragment, or "" when
// nothing may be released. A seeded workspace's adoption lease survives the
// session dir — it lives in the SEED's git dir — so a provision that failed
// after the lease was claimed, or an agent-server that died before its own
// cleanup ran, would leave the snapshot declining every later session. The
// release is guarded by content — the file is removed only when it names
// THIS session's branch — and by acquisition: only an attempt that actually
// CLAIMED the lease may release it, or a same-named sibling refused at the
// check or the adopt's noclobber could delete a live session's lease under
// it mid-run. Best effort — the rm of the session dir remains the group's
// answer.
func (p *sandboxProvisioner) seedLeaseReleaseScript() string {
	if p.spec.WorkspaceSeed == "" || !p.seedLeaseHeld {
		return ""
	}
	lease := "\"$sgd\"/" + git.SeedLeaseFileName
	return "; sgd=$(git -C " + shellQuote(p.spec.WorkspaceSeed) + " rev-parse --absolute-git-dir 2>/dev/null)" +
		" && [ -f " + lease + " ]" +
		" && [ \"$(cat " + lease + " 2>/dev/null)\" = " + shellQuote(p.seedLeaseBranchOf()) + " ]" +
		" && rm -f " + lease + " || true"
}

// workspaceSeedFallbackReason extracts the marker's reason from an adopt
// run's combined output — "" when the run declined for another reason.
func workspaceSeedFallbackReason(out string) string {
	reason := ""
	for _, line := range strings.Split(out, "\n") {
		if i := strings.Index(line, workspaceSeedFallbackMarker); i >= 0 {
			reason = strings.TrimSpace(line[i+len(workspaceSeedFallbackMarker):])
		}
	}
	return reason
}

// workspaceSeedCheckVerdict turns a check run's stdout into a refusal, or nil
// when the verdict is OK and the seed's origin is this session's own.
func (w *sandboxWorkspace) workspaceSeedCheckVerdict(seed, out string) error {
	verdict := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if strings.TrimSpace(line) != "" {
			verdict = strings.TrimSpace(line)
		}
	}
	if verdict == "OK" || strings.HasPrefix(verdict, "OK ") || strings.HasPrefix(verdict, "OK\t") {
		// The last two tab-separated fields are the canonicalized URLs the
		// script resolved on the host; an older/one-field answer compares
		// against the spec's clone URL as-is.
		parts := strings.Split(strings.TrimSpace(verdict[len("OK"):]), "\t")
		origin := strings.TrimSpace(parts[0])
		want := w.spec.CloneURL
		if len(parts) > 1 && strings.TrimSpace(parts[1]) != "" {
			want = strings.TrimSpace(parts[1])
		}
		if !sameGitRemoteURL(origin, want) {
			return fmt.Errorf("workspace_seed %q is a checkout of %q, not this session's origin %q; refusing to adopt it",
				seed, origin, want)
		}
		return nil
	}
	if strings.HasPrefix(verdict, "LEASED") {
		// A live session's workspace is untouchable — but a seed is only an
		// optimisation, so the second session gets the clone, not a failed
		// provision.
		reason := "already adopted by a live session"
		if holder := strings.TrimSpace(strings.TrimPrefix(verdict, "LEASED")); holder != "" {
			reason = fmt.Sprintf("already adopted by the live session on branch %q", holder)
		}
		return &seedFallbackError{seed: seed, reason: reason}
	}
	if strings.HasPrefix(verdict, "NOTROOT") {
		if root := strings.TrimSpace(strings.TrimPrefix(verdict, "NOTROOT")); root != "" {
			return fmt.Errorf("workspace_seed %q is inside the checkout rooted at %q — it must name the checkout's root, not a subdirectory", seed, root)
		}
		return fmt.Errorf("workspace_seed %q is inside a git work tree but not at its root — it must name the checkout's root", seed)
	}
	switch verdict {
	// The legitimate-but-unusable states fall back to the clone too: a
	// tweaked golden image, an init+fetch seed with no origin, or a seed the
	// image rotated away between archive and restore all give the clone the
	// same workspace it would have built — refusing buys nothing.
	case "MISSING":
		return &seedFallbackError{seed: seed, reason: "no longer exists on the provisioned host"}
	case "NOORIGIN":
		return &seedFallbackError{seed: seed, reason: fmt.Sprintf("no origin remote to compare against this session's %q", w.spec.CloneURL)}
	case "DIRTY":
		return &seedFallbackError{seed: seed, reason: "uncommitted changes"}
	case "NOTDIR":
		return fmt.Errorf("workspace_seed %q is not a directory", seed)
	case "NOTREPO":
		return fmt.Errorf("workspace_seed %q is not a git working tree", seed)
	case "NOWRITE":
		return fmt.Errorf("workspace_seed %q is not writable by the ssh user", seed)
	}
	for _, kind := range []string{"SUBMODULE", "SPARSE", "SYMREF", "LINKED", "ALTERNATES", "SHALLOW", "MIDOP", "EMBEDDED", "FILTERED", "PARTIAL", "RUNTIME"} {
		if verdict == kind || strings.HasPrefix(verdict, kind+" ") {
			reason := strings.TrimSpace(strings.TrimPrefix(verdict, kind))
			if reason == "" {
				reason = "unverifiable seed state"
			}
			return &seedFallbackError{seed: seed, reason: reason}
		}
	}
	return fmt.Errorf("the provisioned host's answer about workspace_seed %q was not understood: %q", seed, out)
}

// workspaceSeedAdoptScript claims the seed's lease, scrubs the untrusted
// repo-local config, points origin at the session's clone URL — same
// repository, but the transport and credentials af was configured for — then
// fetches it and checks out the session's branch. On a restore the branch is
// the one archive pushed: a seed that already holds it locally keeps it when
// it matches origin's tip and fast-forwards to origin's tip when it is
// strictly behind — but a local tip containing work origin does not is
// refused, because deleting a commit the snapshot claims is the session's
// would lose work af cannot see. On a fresh create the branch is created at
// the default-branch head (or origin's branch of that name with unmerged work,
// #5571 W8.7), and a leftover local branch of that name makes
// checkout fail loudly rather than attach to state from a different session.
//
// sessionRoot is the shell word sessionRootDir gives, as for the check.
func workspaceSeedAdoptScript(seed, branch, restoreBranch, cloneURL, persistCmd, sessionRoot string) string {
	d := shellQuote(seed)
	b := shellQuote(branch)
	u := shellQuote(cloneURL)
	// The preamble both arms share: claim the lease, then rebuild the
	// snapshot's config to the allowlist before the first fetch or checkout
	// touches it.
	preamble := fmt.Sprintf(`set -e
cd %s
d=%s
af_root=%s
# Every git command af runs in the seed goes through gitc: the checkout is
# the provisioner's and its config is NOT trusted, so hooksPath and fsmonitor
# are pinned off for the whole adopt — no repo-configured exec fires here or
# in the submodule children (-c propagates through GIT_CONFIG_PARAMETERS).
# The host's system/global config is honored as a cold clone honors it —
# safe.directory exemptions, CAs and proxies live there, outside the
# untrusted checkout — while the checkout's own config is rebuilt below.
%sgd=$(gitc rev-parse --absolute-git-dir)
cdir=$(gitc rev-parse --git-common-dir 2>/dev/null)
case "$cdir" in /*) ;; *) cdir="$d/$cdir";; esac
# A seed is only an optimisation — state af cannot cheaply prove safe (any
# submodule state, or a sparse index whose bits outlive the scrub) declines
# into the cold clone rather than a piecemeal sanitization or a failed
# provision. seed_decline is the adopt stage's marker for it; rev_submod_why
# probes a fetched revision the check could not see.
# seed_decline drops THIS attempt's own lease before exiting: a declined
# seed must not stay named-leased to a session that never adopted it — on a
# persistent host that would brick it for every later session.
seed_decline() { rm -f "$gd/%s"; echo "workspace_seed_fallback: $1" >&2; exit 1; }
rev_submod_why() {
  gitc cat-file -e "$1:.gitmodules" 2>/dev/null && { echo ".gitmodules in the revision to check out"; return 0; }
  gitc ls-tree -r "$1" 2>/dev/null | grep -q '^160000 ' && { echo "a gitlink in the revision to check out"; return 0; }
  return 1
}
# The lease is claimed BEFORE anything else is touched: two sessions handed
# the same seed would each re-branch the other's live workspace without it.
# noclobber makes the create atomic — a second claim fails outright, so the
# check-to-adopt window cannot admit two adopters. The holder is this
# session's branch; teardown (and the daemon-side reap on a failed
# provision) releases it only when the file names that branch.
( set -C; printf '%%s\n' %s > "$gd/%s" ) 2>/dev/null || {
  # Losing the race for the lease is a decline, not a failure — and the
  # lease stays PUT: it names the other session's live workspace, so the
  # marker line goes out directly rather than through seed_decline's rm.
  echo "workspace_seed_fallback: %s" >&2
  exit 1
}
# The check probed the same state too, but the check-to-adopt window lets a
# hostile host plant it — probe again before anything else runs.
%sif [ -n "$decline_kind" ]; then seed_decline "$decline_why"; fi
# Rebuild the config to the allowlist BEFORE the first fetch/checkout —
# the check is read-only by design (a losing concurrent provision must not
# strip this attempt's live config), so this run of the scrub is the only
# one, and the lease above already serialized the adopters.
%s# Exactly one origin URL — the session's configured one, what a fresh
# checkout's origin would hold: the snapshot's url value survived the
# allowlist but may spell a transport the session's credentials cannot
# answer.
gitc config --local --replace-all remote.origin.url %s
# Suppress the checkout's own hooks PERSISTENTLY, not just for this script:
# .git/hooks is image content — an executable prepare-commit-msg in the
# snapshot would otherwise run as the remote user on every later commit in
# the bound workspace (archive --push's snapshot commit included), which no
# config rewrite can stop. /dev/null is never a directory, so this resolves
# to "no hooks" for every git call in the workspace forever after — the same
# state a fresh clone's sample-only hooks dir is in.
gitc config --local --replace-all core.hooksPath /dev/null
`, d, d, sessionRoot, workspaceSeedGitcDef, git.SeedLeaseFileName, b, git.SeedLeaseFileName,
		workspaceSeedLeaseRefusal, workspaceSeedDeclineProbe, workspaceSeedConfigScrub, u)
	if persistCmd != "" {
		// Same credential-helper persistence the clone writes (#5571 W2.6),
		// re-added AFTER the scrub so it is the only helper in the file: the
		// fetches below and any later pushes authenticate against the
		// environment's GitHub credentials. Only the GitHub URL form gets it.
		preamble += persistCmd + "\n"
	}
	// The shared tail both arms end with: record the untracked baseline for
	// archive --push. No submodule work runs here — a checkout carrying any
	// submodule state was declined into the clone fallback above.
	epilogue := fmt.Sprintf(`
# Record what the image carried untracked — the baked build outputs —
# so archive --push can keep them out of the snapshot commit instead of
# publishing them (and any baked secrets) to origin. NO --exclude-standard:
# an ignored .env is image content too, and a session that later edits the
# ignore rules must not resurrect it into the push as if it were new work.
gitc ls-files --others -z > "$gd/%s"
# A trailing-slash baseline entry is an embedded checkout — a second .git
# that slipped in between the check's probe and now. The same class, the
# same answer: decline into the clone fallback rather than publish a
# gitlink whose contents no clone can fetch.
if [ -s "$gd/%s" ] && tr '\0' '\n' < "$gd/%s" | grep -q '/$'; then
  seed_decline "an embedded checkout in the workspace"
fi
# Parallel identity tokens, one LF line per baseline path IN ORDER: archive
# unstages only baseline paths whose ENTRY is still exactly what the image
# carried — a session edit to an image-shipped file, or a session retarget
# of an image symlink, is work to archive, not a baked output to hide. The
# token is the path's type-qualified identity, not a bare content hash:
#   symlink      -> "link:" + hex of the literal target (hash-object would
#                   FOLLOW the link, so a retargeted link to identical
#                   content would falsely compare unchanged)
#   regular file -> "755:"/"644:" + hash-object --no-filters. Raw bytes
#                   (a session-added .gitattributes eol= rule must not make
#                   identical bytes hash differently and publish a baked
#                   secret) plus the OWNER-exec bit — git records 100755 vs
#                   100644, so a session chmod +x on an image script is
#                   work to archive, not an unchanged entry to drop. The
#                   bit is probed with find -perm -0100: test -x answers
#                   for the CALLING user, while git keys on S_IXUSR —
#                   adopt (shell) and archive (Go) must read the same bit.
#   anything else -> AF_UNHASHABLE (fifo/socket/dir: unreadable, unhashable
#                   without blocking — it stays staged, the archive-side
#                   bias toward keeping uncertain work)
# One LF line per baseline path, aligned — a per-path guard, never a bare
# batch: one failed hash must not truncate the manifest (a truncated
# manifest matches nothing and archive then publishes every baked file).
# xargs cannot call the gitc shell function, and hash-object/readlink are
# pure reads with no exec surface the pins exist for: plain git is fine.
# The sh -c per batch keeps this POSIX (read has no -d in POSIX sh), and
# the ./ prefix keeps -leading names off option positions on BSD readlink.
if [ -s "$gd/%s" ]; then
  xargs -0 sh -c 'sd=$1; shift; cd "$sd" || exit 1; for p in "$@"; do
    if [ -L "./$p" ]; then
      t=$(readlink "./$p" 2>/dev/null) && h=link:$(printf %%s "$t" | od -An -v -tx1 | tr -d " \n") || h=AF_UNHASHABLE
    elif [ -f "./$p" ]; then
      if [ -n "$(find "./$p" -perm -0100 2>/dev/null)" ]; then m=755; else m=644; fi
      h=$(git hash-object --no-filters -- "./$p" 2>/dev/null) && h="$m:$h" || h=AF_UNHASHABLE
    else
      h=AF_UNHASHABLE
    fi
    printf "%%s\n" "$h"
  done' sh "$d" < "$gd/%s" > "$gd/%s"
else
  : > "$gd/%s"
fi`, git.SeedUntrackedBaselineName,
		git.SeedUntrackedBaselineName, git.SeedUntrackedBaselineName,
		git.SeedUntrackedBaselineName, git.SeedUntrackedBaselineName,
		git.SeedUntrackedHashesName, git.SeedUntrackedHashesName)
	if restoreBranch != "" {
		return preamble + fmt.Sprintf(`# The rest of origin under the snapshot's own refspec — best effort, and
# FIRST: the snapshot's fetch config is image content, so a preserved refspec
# like +refs/heads/old:refs/remotes/origin/<branch> would map some other
# branch onto the session branch's tracking ref. It must run before the
# explicit fetch below — that fetch decides what origin/<branch> means, and
# its forced refspec makes last write win. A renamed-away branch still dies
# the configured fetch harmlessly: the explicit fetch is what restores need.
# Never recurse into submodules: a submodule-bearing target is declined into
# the clone fallback below rather than fetched into.
gitc fetch --no-recurse-submodules origin 2>/dev/null || true
# Fetch ONLY the archived branch, by explicit refspec — the same shape
# fetchRestoreBranch uses for fresh checkouts. REQUIRED and last, so no
# preserved refspec can overwrite the tracking ref it lands.
if ! gitc fetch --no-recurse-submodules origin "+refs/heads/%s:refs/remotes/origin/%s" 2>/dev/null; then
  echo "the archived branch %s is not on origin; cannot restore into the seed" >&2
  exit 1
fi
# The fetched archived tip may carry submodule state the seed's HEAD did not
# — decline into the clone fallback before any checkout lands it.
submod_why=$(rev_submod_why "refs/remotes/origin/%s") || true
if [ -n "$submod_why" ]; then seed_decline "$submod_why"; fi
# Fully qualified refs in every comparison: a snapshot could carry a tag
# with the session branch's name, and unqualified revs would resolve to the
# tag — passing or failing the ancestry check on the wrong commit.
if gitc rev-parse -q --verify "refs/heads/%s" >/dev/null 2>&1; then
  if [ "$(gitc rev-parse "refs/heads/%s")" = "$(gitc rev-parse "refs/remotes/origin/%s")" ]; then
    gitc checkout -q %s
  elif gitc merge-base --is-ancestor "refs/heads/%s" "refs/remotes/origin/%s"; then
    gitc checkout -q -B %s "refs/remotes/origin/%s"
  else
    echo "the seed's branch %s has commits origin/%s does not contain; refusing to overwrite them" >&2
    exit 1
  fi
else
  gitc checkout -q -b %s "refs/remotes/origin/%s"
fi`,
			// Bare command arguments take the shell-quoted name; operands
			// already inside double quotes take it plain.
			branch, branch,
			branch,
			branch,
			branch,
			branch, branch,
			b,
			branch, branch,
			b, branch,
			branch, branch,
			b, branch) + epilogue
	}
	return preamble + fmt.Sprintf(`# Resolve the session branch's base from the remote's CURRENTLY advertised
# HEAD, fetched by explicit refspec — before anything touches the snapshot's
# own fetch config, which a --single-branch seed narrows to a branch origin
# may have renamed away since; a configured-refspec fetch first would die
# on the dead ref. The fetch that produces the base is REQUIRED — if no
# fetch can reach origin, the tracking refs are unverifiably stale and must
# not quietly authorize the session (a cold checkout would fail loudly here).
# One ls-remote answers the default-branch question: the HEAD symref when
# the remote advertises it, else a bare main/master advertisement — the
# next-best truth a remote with no HEAD naming can offer.
lsremote=$(gitc ls-remote --symref origin 2>/dev/null || true)
defref=$(printf '%%s\n' "$lsremote" | sed -n 's/^ref: refs\/heads\/\([^[:space:]]*\).*/\1/p' | head -n1)
if [ -z "$defref" ]; then
  defref=$(printf '%%s\n' "$lsremote" | awk '$2=="refs/heads/main"||$2=="refs/heads/master"{print substr($2,12);exit}')
fi
if [ -n "$defref" ]; then
  # The advertised name is remote-controlled text interpolated into ref
  # arguments below — it must be a plain portable branch name AND a legal
  # ref. The charset test alone lets ".." through, and check-ref-format
  # alone lets shell metachars through ($ is a legal ref char), so it takes
  # both before the name reaches a double-quoted refspec.
  case "$defref" in
    ''|*[!A-Za-z0-9._/-]*)
      echo "origin advertised a default-branch name af will not use: $defref" >&2
      exit 1 ;;
  esac
  if ! gitc check-ref-format "refs/heads/$defref"; then
    echo "origin advertised a default-branch name that is not a valid ref: $defref" >&2
    exit 1
  fi
  # the rest of origin under the snapshot's own refspec — best effort, and
  # FIRST for the same reason as the restore arm: a preserved refspec could
  # map another branch onto origin/$defref, so it must run before the
  # explicit fetch that decides the default's tracking ref
  gitc fetch --no-recurse-submodules origin 2>/dev/null || true
  if ! gitc fetch --no-recurse-submodules origin "+refs/heads/$defref:refs/remotes/origin/$defref" 2>/dev/null; then
    echo "cannot fetch origin's advertised default $defref into the seed" >&2
    exit 1
  fi
  # the origin/HEAD a fresh checkout writes — fetch alone never updates it
  gitc symbolic-ref refs/remotes/origin/HEAD "refs/remotes/origin/$defref" 2>/dev/null || true
elif ! gitc fetch --no-recurse-submodules origin 2>/dev/null; then
  # no advertised default to fetch explicitly — the configured fetch IS
  # the required one
  echo "cannot reach origin; refusing to adopt the seed" >&2
  exit 1
else
  # The remote answers but names no default at all: the only base left is
  # the snapshot's own tracking refs — honest staleness af cannot verify
  # against anything. Decline into the clone, which answers the same remote
  # its own way.
  seed_decline "origin advertises no default branch — the only base would be the snapshot's own tracking refs"
fi
# --no-recurse-submodules on every fetch: a submodule-bearing target is
# declined into the clone fallback below rather than fetched into.
# Qualified refs only: an unqualified origin/HEAD would resolve a
# seed-local tag or branch of that name ahead of the remote-tracking ref
# the fetch just refreshed, silently branching the session off wrong work.
base=$(gitc rev-parse -q --verify refs/remotes/origin/HEAD 2>/dev/null || \
  gitc rev-parse -q --verify refs/remotes/origin/main 2>/dev/null || \
  gitc rev-parse -q --verify refs/remotes/origin/master 2>/dev/null || true)
if [ -z "$base" ]; then
  echo "the seed's origin has no default branch to create %s from" >&2
  exit 1
fi
# #5571 W8.7: continue origin's branch of this name (originBranchToContinueScript),
# only after an explicit fetch of it, never from a snapshot's stale tracking ref.
if gitc fetch --no-recurse-submodules origin %s 2>/dev/null; then
  ctip=$( %s ) || ctip=
  if [ -n "$ctip" ]; then base=$ctip; echo %s; fi
fi
# The fetched tip may carry submodule state the seed's HEAD did not
# — decline into the clone fallback before any checkout lands it.
submod_why=$(rev_submod_why "$base") || true
if [ -n "$submod_why" ]; then seed_decline "$submod_why"; fi
gitc checkout -q -b %s "$base"`,
		branch, shellQuote("+refs/heads/"+branch+":refs/remotes/origin/"+branch),
		originBranchToContinueScript("gitc", branch), originBranchContinuedMarker, b) + epilogue
}

// adoptWorkspaceSeed verifies the record's pre-seeded checkout on the
// provisioned host and, when it passes, claims the seed's lease, fetches
// origin, and checks out the session's branch in it. On success the
// workspace's path is the seed's, so the agent-server and every later step
// run against the adopted checkout. Any refusal — missing, relative,
// unwritable, not a work tree, a different origin, uncommitted changes, a
// live sibling session's lease — aborts the provision; the check-stage
// verdicts run before anything in the seed is modified, so a seed refused
// there is left exactly as found. One refusal is different: submodule state
// returns a seedFallbackError, which the caller answers with the cold clone
// (a seed is an optimisation, never a requirement). An ADOPT-stage failure
// is different again: the lease, the rewritten origin, and the config scrub
// have already landed — see docs/remote-hooks.md for the mutation contract.
func (w *sandboxWorkspace) adoptWorkspaceSeed(cloneTimeout, shortTimeout time.Duration) error {
	seed := w.spec.WorkspaceSeed
	// Absolute and exactly what it claims to be: starts with "/", holds no
	// backslash (a separator spelling the remote shell would honor but the
	// check's quoting would not), and is already clean — so "//x" (POSIX
	// gives a leading double-slash an implementation-defined meaning),
	// "/a/./b", "/a/../b", "/a//b" and a trailing "/" are all refused rather
	// than adopted under a path af normalized away.
	if len(seed) < 2 || seed[0] != '/' || seed[1] == '/' || seed[1] == '\\' ||
		strings.Contains(seed, "\\") || filepath.Clean(seed) != seed {
		return fmt.Errorf("workspace_seed %q is not a clean absolute path on the provisioned host", seed)
	}
	out, err := w.shell.Run(shortTimeout, workspaceSeedCheckScript(seed, w.spec.CloneURL, sessionRootDir(w.spec)), nil, false)
	if err != nil {
		return fmt.Errorf("checking workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	if err := w.workspaceSeedCheckVerdict(seed, string(out)); err != nil {
		return err
	}
	// On a restore the checkout is the archived ref the checkpoint recorded
	// (equal to spec.Branch on every path that reaches here); on a create it is
	// the daemon-named session branch the agent-server will be told --branch.
	checkout := w.spec.Branch
	if w.spec.RestoreBranch != "" {
		checkout = w.spec.RestoreBranch
	}
	if err := w.provisionCredential(); err != nil {
		return err
	}
	adoptScript := workspaceSeedAdoptScript(seed, checkout, w.spec.RestoreBranch, w.spec.CloneURL,
		gitPersistCredentialCommand(w.spec.CloneURL, seed), sessionRootDir(w.spec))
	if w.cloneCredential != "" {
		// The adopt's fetches authenticate exactly like the clone path — see
		// credentialEnvExports for the transient mechanism.
		adoptScript = credentialEnvExports(w.spec.CloneURL) + adoptScript
	}
	out, err = w.runCredentialedGit(cloneTimeout, adoptScript)
	if err != nil {
		// The claim is the script's first mutation and its ONLY refusal that
		// leaves the lease in somebody else's hands: a failure carrying the
		// refusal line never claimed, but any other failure got past the
		// noclobber create — the lease names this session, and the reap must
		// be allowed to release it.
		w.seedLeaseHeld = !strings.Contains(string(out), workspaceSeedLeaseRefusal)
		if reason := workspaceSeedFallbackReason(string(out)); reason != "" {
			return &seedFallbackError{seed: seed, reason: reason}
		}
		return fmt.Errorf("adopting workspace_seed %q on the remote failed: %s: %w",
			seed, strings.TrimSpace(string(out)), err)
	}
	w.seedLeaseHeld = true
	w.seedPath = seed
	// The create arm continued origin's branch of this name (#5571 W8.7).
	w.continuedOriginBranch = w.spec.RestoreBranch == "" && strings.Contains(string(out), originBranchContinuedMarker)
	return nil
}
