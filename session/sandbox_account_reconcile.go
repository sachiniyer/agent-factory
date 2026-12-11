package session

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// The reconcile pass that makes a refresh reach every live session (W7.3).
//
// #5805's write-back only moves a refreshed credential when the session that
// holds it tears down or swaps: every OTHER live session on the same account
// keeps the copy it synced in until it relaunches — so a refresh-token
// rotation still logs them out, which is the #3103 problem this slice exists
// to solve. The reconcile is the periodic middle of the loop, run per session
// under the provisioner's reapMu (the same lock the teardown and the swap
// hold, so it never races either):
//
//   - PULL: the read-back half of writeBackAccountFrom, judged by the same
//     versioned compare-and-swap. A refresh the agent wrote into this
//     session's scope commits to the registry while the registry still holds
//     this session's baseline; a stale copy can never overwrite a newer one.
//   - PUSH: the missing direction. When the registry holds something newer
//     than this scope — a refresh another session committed — the registry's
//     copy is sent into the scope, CONDITIONALLY and LOSSLESSLY: the remote
//     script displaces each destination aside first, re-proves the displaced
//     inode against the digest the pull observed, then links the staged copy
//     into the emptied path — rename and hard-link, the two atomic primitives
//     every remote shell has. An agent write at ANY point — atomic rename or
//     in-place, before or during — either fails a digest check or wins the
//     path back; no host-side write is ever silently clobbered. The "stale
//     never wins" rule runs in both directions. A credential the scope lost
//     entirely is restored the same way — absence needs no digest proof.
//   - ADOPT: a workspace rebuilt after a daemon restart holds no baseline
//     (restoreAccountWorkspace leaves syncedVersion nil). Where the host's
//     copy still equals the registry's, that equality is proof enough: the
//     session re-arms its baseline to the shared version and participates in
//     write-back again. Where the two diverge, nothing can say which side is
//     newer — the registry is the designated authority when ordering is
//     unprovable, so the scope converges to the registry's copy and the file
//     rejoins sync instead of staying dead for the rest of the session.
//
// claude and codex are the exception to PULL (#8340): their scopes hold an
// access-token-only copy (offBoxCredential), the daemon's credential broker
// refreshes the registry, and nothing a scope writes into those files is ever
// committed. Every comparison is against what a send would put on the wire now
// (registryWireVersion), so the broker's refresh is pushed like any other
// registry change, and a scope whose copy differs for any other reason — an
// agent rewrite, a login inside the sandbox, a whole copy synced before
// access-only sends — converges to the registry's copy.
//
// Convergence, not broadcast: each session pulls and pushes independently
// under its own lock, the registry is the hub, and first committer wins. A
// pull COMMIT is gated twice: the pulled bytes must look like a refresh of
// this account — parse as the agent's format, keep its values' types, and
// name the same account as the registry copy (validatePulledCredential) — and
// the host must still hold the live send licence (accountSendApplies, #7342). A host
// taken off the list keeps its read-back licence (accountSyncApplies) so its
// copy stays reachable and removable, but commits nothing and gets nothing
// new: once delisted, the only credential channel left is teardown.

// accountReconcile is what one reconcile did.
type accountReconcile struct {
	// Written is how many refreshed files the pull committed to the registry.
	Written int
	// Skipped names files the host changed that were NOT written back: the
	// registry moved on, or this process holds no baseline for them.
	Skipped []string
	// Adopted names files whose baseline a restored workspace re-armed: host
	// copy and registry copy were already equal.
	Adopted []string
	// Pushed names files the registry's newer copy replaced in the scope.
	Pushed []string
	// PushSkipped names files marked for push that the script refused: the
	// destination's digest no longer matched the pull's observation, a
	// concurrent agent write won the destination path back mid-install, or
	// the file could not be verified.
	PushSkipped []string
	// PushErr reports a send that never ran — the live licence refused a
	// commit or a push, the caller stopped the pass between pull and push,
	// or the transport failed. The pull half's results stay valid either
	// way.
	PushErr error
}

// reconcileAccount runs one pull+push pass over this session's synced scope.
// The caller holds the provisioner's reapMu (or is a test). A non-nil stop
// channel is honoured between the pull and the push: a session being killed
// must not start a credential send after its stop fired.
func (w *sandboxWorkspace) reconcileAccount(timeout time.Duration, stop <-chan struct{}) (accountReconcile, error) {
	var res accountReconcile
	apply, err := w.accountSyncApplies()
	if err != nil || !apply {
		return res, err
	}
	rels := accountCredentialRel[w.spec.Account.Agent]
	files, err := w.readBackAccountFiles(w.AccountDir(), timeout)
	if err != nil {
		return res, err
	}
	// Everything that writes — a pull commit into the registry and every file
	// the push sends — rides the LIVE send licence, judged against the host
	// list as it is now: a host taken off the list since provision keeps its
	// read-back licence (so its copy stays reachable and removable until
	// teardown) but commits nothing and receives nothing.
	send, sendErr := w.accountSendApplies()
	needSend := false
	if w.syncedVersion == nil {
		w.syncedVersion = map[string]string{}
	}
	// push records, per file marked for it, the digest the pull observed: the
	// proof the remote script re-checks before it overwrites. "" is the
	// observed-absent marker — restoring a file the scope lost needs no proof
	// because nothing is overwritten.
	push := map[string]string{}
	names := make([]string, 0, len(files))
	for rel := range files {
		names = append(names, rel)
	}
	sort.Strings(names)
	rotating := offBoxRotating(w.spec.Account.Agent)
	for _, rel := range names {
		data := files[rel]
		path := filepath.Join(w.spec.Account.Dir, filepath.FromSlash(rel))
		synced, known := w.syncedVersion[rel]
		now := accountVersion(data)
		switch {
		case known && now == synced:
			// The host never changed it. If the registry moved on — another
			// session's refresh, or the broker's — the scope converges to it.
			// The comparison is against what a send would put on the wire
			// now, so a rotating login is compared as its access-only copy.
			want, present, werr := w.registryWireVersion(rel)
			switch {
			case werr != nil && present:
				w.warnSkipped(rel, "unsendable:"+now, "account %q: not refreshing %s in the scope: %v", w.spec.Account.Name, rel, werr)
			case werr == nil && present && want != synced:
				push[rel] = now
			}
		case rotating:
			// The scope's copy of a rotating login changed, or a restored
			// workspace holds no baseline for it. Nothing comes back from an
			// off-box scope (#8340): a copy that already equals what the
			// registry would send re-arms the baseline, and anything else —
			// an agent rewrite, a login made inside the scope, a copy synced
			// before access-only sends — converges to the registry's copy.
			want, present, werr := w.registryWireVersion(rel)
			if werr == nil && present && now == want {
				w.syncedVersion[rel] = now
				if !known {
					res.Adopted = append(res.Adopted, rel)
				}
				continue
			}
			res.Skipped = append(res.Skipped, rel)
			if werr != nil {
				w.warnSkipped(rel, now, "account %q: %s in the off-box scope differs from the registry, which cannot be sent: %v", w.spec.Account.Name, rel, werr)
				continue
			}
			w.warnSkipped(rel, now, "account %q: %s in the off-box scope differs from the registry's access-only copy; af never takes a %s login back from an off-box scope (the daemon refreshes it), so the scope converges to the registry's copy", w.spec.Account.Name, rel, w.spec.Account.Agent)
			if present {
				push[rel] = now
			}
		case known:
			if !send {
				res.Skipped = append(res.Skipped, rel)
				needSend = true
				w.warnSkipped(rel, now, "account %q: not writing %s back — the send licence no longer holds; the registry keeps its copy", w.spec.Account.Name, rel)
				continue
			}
			// The digest and the CAS are an ORDERING proof only. The content
			// gate decides whether the bytes may commit at all — and it runs
			// inside the shared commit, judged against the registry copy the
			// CAS proves still current: a file that does not parse as the
			// agent's format, or does not carry this account's identity, is
			// refused and the scope converges back to the registry's good copy.
			commit, serr := commitPulledCredential(path, rel, synced, data)
			if serr != nil {
				return res, fmt.Errorf("writing refreshed account %q back failed: %w", w.spec.Account.Name, serr)
			}
			switch {
			case commit.refused != nil:
				res.Skipped = append(res.Skipped, rel)
				w.warnSkipped(rel, now, "account %q: not writing %s back — the pulled file is not a refresh of this account (%v); converging the scope to the registry's copy", w.spec.Account.Name, rel, commit.refused)
				push[rel] = now
			case !commit.committed:
				res.Skipped = append(res.Skipped, rel)
				w.warnSkipped(rel, now, "account %q: not writing %s back — the registry's copy is no longer the version this session synced in; converging the scope to it", w.spec.Account.Name, rel)
				push[rel] = now
			default:
				w.syncedVersion[rel] = now
				res.Written++
			}
		default:
			// No baseline (restored workspace). Host and registry agreeing is
			// proof enough to re-arm. A divergence cannot be judged — but the
			// registry is the designated authority when ordering is
			// unprovable, so the scope converges to it and the file rejoins
			// sync rather than staying dead for the session.
			cur, rerr := os.ReadFile(path)
			if rerr == nil && accountVersion(cur) == now {
				w.syncedVersion[rel] = now
				res.Adopted = append(res.Adopted, rel)
			} else {
				res.Skipped = append(res.Skipped, rel)
				w.warnSkipped(rel, now, "account %q: %s diverged from the registry with no baseline to judge by — converging the scope to the registry's copy", w.spec.Account.Name, rel)
				if rerr == nil {
					push[rel] = now
				}
			}
		}
	}
	// A credential the registry holds and the scope lost is restored. Only a
	// rel the registry still has is marked — one that exists nowhere was never
	// this session's to begin with.
	for _, rel := range rels {
		if _, onHost := files[rel]; onHost {
			continue
		}
		if info, serr := os.Stat(filepath.Join(w.spec.Account.Dir, filepath.FromSlash(rel))); serr == nil && info.Mode().IsRegular() {
			push[rel] = ""
		}
	}
	switch {
	case len(push) == 0 && needSend:
		res.PushErr = sendErr
	case len(push) == 0:
	case !reconcileRunning(stop):
		res.PushErr = errReconcileStopped
	case !send:
		res.PushErr = sendErr
	default:
		res.Pushed, res.PushSkipped, res.PushErr = w.pushAccountFiles(push, timeout)
	}
	sort.Strings(res.Skipped)
	sort.Strings(res.Adopted)
	return res, nil
}

// errReconcileStopped is PushErr when the caller's stop fired between the pull
// and the push: the session is going away, so nothing is sent.
var errReconcileStopped = errors.New("reconcile stopped before the push ran")

// reconcileRunning reports whether a stop channel is still open; a nil channel
// means the caller passed no stop.
func reconcileRunning(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return false
	default:
		return true
	}
}

// warnSkipped logs a per-file skip warning at most once per distinct host
// digest: a permanently-refused file warns once, a churning file warns once
// per rotation it never committed — never once per tick.
func (w *sandboxWorkspace) warnSkipped(rel, digest, format string, args ...any) {
	if w.skipWarned == nil {
		w.skipWarned = map[string]string{}
	}
	if w.skipWarned[rel] == digest {
		return
	}
	w.skipWarned[rel] = digest
	log.WarningLog.Printf(format, args...)
}

// pushAccountFiles sends the registry's copy of each marked file into the
// scope. expected maps every marked rel to the digest the pull observed on the
// host ("" for an observed-absent file); the remote script overwrites only a
// destination that still carries that digest, and reports per-file verdicts.
// Applied files re-arm the baseline to the version pushed — the same bytes on
// the same wire, as buildAccountArchive records them.
func (w *sandboxWorkspace) pushAccountFiles(expected map[string]string, timeout time.Duration) (applied, skipped []string, err error) {
	send, err := w.accountSendApplies()
	if err != nil {
		return nil, nil, err
	}
	if !send {
		return nil, nil, nil
	}
	rels := make([]string, 0, len(expected))
	for rel := range expected {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	archive, versions, err := buildAccountArchive(w.spec.Account.Agent, w.spec.Account.Dir, rels, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("account %q refresh fan-out failed: %w", w.spec.Account.Name, err)
	}
	if len(versions) == 0 {
		// Every marked file fell out of the registry — nothing left to converge to.
		return nil, rels, nil
	}
	var b strings.Builder
	b.WriteString("umask 077\ndir=" + shellQuote(w.AccountDir()) + "\n" +
		"[ -d \"$dir\" ] || exit 0\n" +
		// A pass that dies mid-install leaves .afq.* quarantine and .afsync.*
		// staging files behind — credential bytes that would sit in the scope
		// for the session's life. Sweep this pass's own suffixes up front;
		// $$ makes the per-file sweeps below safe against other names.
		"find \"$dir\" \\( -name '*.afq.*' -o -name '*.afsync.*' \\) ! -type d -exec rm -rf {} + 2>/dev/null || :\n" +
		"stage=$(mktemp -d \"${TMPDIR:-/tmp}/af-acct-sync.XXXXXX\") || exit 1\n" +
		"trap 'rm -rf \"$stage\"' EXIT HUP INT TERM\n" +
		"tar -xf - -C \"$stage\" || exit 1\n" +
		// The digest check is the freshness proof; pick the first tool that
		// produces hex sha256 in `<sum> <file>` form. None installed means no
		// destination can be proven — every present file is refused, and only
		// restores (nothing to overwrite) still land.
		"if command -v sha256sum >/dev/null 2>&1; then h() { sha256sum \"$1\" 2>/dev/null; }\n" +
		"elif command -v shasum >/dev/null 2>&1; then h() { shasum -a 256 \"$1\" 2>/dev/null; }\n" +
		"elif command -v openssl >/dev/null 2>&1; then h() { openssl dgst -sha256 -r \"$1\" 2>/dev/null; }\n" +
		"else h() { :; }\nfi\n" +
		// install links the staged copy into the destination — a hard link, so
		// the call FAILS rather than overwrite anything that landed first, and
		// the empty-path check before it shrinks that refusal to the syscall.
		// On filesystems with no hard links (sshfs, SMB mounts) ln fails; the
		// fallback is mv -n — an atomic no-clobber rename on GNU, BSD and
		// busybox mv — verified by the source being consumed (a skipped -n
		// leaves it behind and reads as a failure). There is deliberately no
		// copy-then-delete fallback: a redirect that fails mid-write leaves a
		// truncated credential, which is worse than a refused install.
		"install() { ln \"$1\" \"$2\" 2>/dev/null || { mv -n \"$1\" \"$2\" 2>/dev/null && [ ! -e \"$1\" ]; }; }\n" +
		// putback restores a displaced file while the path is still empty; a
		// file the agent wrote into the gap always wins over what we moved.
		// It uses install — on a no-hardlink filesystem a bare ln would fail,
		// the rm would run next, and the agent's newer write would be lost.
		// And when install itself fails (an mv without -n, a read-only dir),
		// a bare mv renames the file back rather than deleting it: the
		// displaced credential is lost only when restoring it was impossible.
		"putback() { [ -e \"$dst\" ] || install \"$1\" \"$dst\" || { [ ! -e \"$dst\" ] && mv \"$1\" \"$dst\"; }; rm -f \"$1\"; }\n" +
		"set --")
	for _, rel := range rels {
		if _, ok := versions[rel]; !ok {
			continue // the registry dropped it after the mark; nothing to send
		}
		b.WriteString(" " + shellQuote(rel) + " " + shellQuote(expected[rel]))
	}
	b.WriteString("\nwhile [ $# -ge 2 ]; do\n" +
		"  f=$1; want=$2; shift 2\n" +
		"  src=\"$stage/$f\"; dst=\"$dir/$f\"; tmp=\"$dst.afsync.$$\"; q=\"$dst.afq.$$\"\n" +
		// Sweep this file's leftovers too — covers hosts without find, and any
		// same-named debris from a pass that died on a different file list.
		"  rm -f \"$dst\".afq.* \"$dst\".afsync.*\n" +
		"  if [ -f \"$dst\" ]; then\n" +
		"    cur=$(h \"$dst\"); cur=${cur%% *}\n" +
		"    if [ -z \"$cur\" ]; then echo \"unverifiable $f\"; continue; fi\n" +
		"    if [ \"$cur\" != \"$want\" ]; then echo \"changed $f\"; continue; fi\n" +
		// Displace-then-verify. The checked file is moved aside FIRST and the
		// displaced inode re-proved: an atomic rename by the agent in that gap
		// moves a different inode to q; an in-place writer holding the moved
		// inode's fd changes what h(q) reads. Either way the digest catches it
		// and putback returns the path to the newer content.
		"    if ! mv \"$dst\" \"$q\"; then echo \"changed $f\"; continue; fi\n" +
		"    cur=$(h \"$q\"); cur=${cur%% *}\n" +
		"    if [ \"$cur\" != \"$want\" ]; then putback \"$q\"; echo \"changed $f\"; continue; fi\n" +
		"    rm -f \"$tmp\"\n" +
		"    if ! cp \"$src\" \"$tmp\"; then putback \"$q\"; echo \"io $f\"; continue; fi\n" +
		// The path was emptied by the displace: anything at dst now is newer
		// than the check and wins. install's no-clobber is what closes the gap.
		"    if [ ! -e \"$dst\" ] && install \"$tmp\" \"$dst\"; then rm -f \"$q\" \"$tmp\"; echo \"applied $f\"\n" +
		"    else putback \"$q\"; rm -f \"$tmp\"; echo \"changed $f\"; fi\n" +
		"  else\n" +
		"    mkdir -p \"$(dirname \"$dst\")\" || continue\n" +
		"    rm -f \"$tmp\"\n" +
		"    if cp \"$src\" \"$tmp\" 2>/dev/null && install \"$tmp\" \"$dst\"; then rm -f \"$tmp\"; echo \"applied $f\"\n" +
		"    elif [ -e \"$dst\" ]; then rm -f \"$tmp\"; echo \"changed $f\"\n" +
		"    else rm -f \"$tmp\"; echo \"io $f\"; fi\n" +
		"  fi\n" +
		"done\n")
	// The verdict stream is host-controlled input, bounded the way the pull's
	// tar is: a hostile or broken remote cannot make the daemon buffer its
	// noise (P3 — the pull bounds via RunLimited; the push does too).
	var out []byte
	var runErr error
	if ls, ok := w.shell.(limitedShell); ok {
		out, runErr = ls.RunLimited(timeout, b.String(), bytes.NewReader(archive), accountPushOutputLimit)
	} else {
		out, runErr = w.shell.Run(timeout, b.String(), bytes.NewReader(archive), false)
		if runErr == nil && int64(len(out)) > accountPushOutputLimit {
			runErr = ErrOutputOverLimit
		}
	}
	if runErr != nil {
		return nil, nil, fmt.Errorf("pushing account %q to the host failed: %s: %w", w.spec.Account.Name, strings.TrimSpace(string(out)), runErr)
	}
	// The report is host-controlled input: a verdict counts only for a rel
	// this send marked, and only "applied" re-arms a baseline.
	marked := map[string]bool{}
	for rel := range expected {
		marked[rel] = true
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "applied" && marked[fields[1]] {
			if v, ok := versions[fields[1]]; ok {
				w.syncedVersion[fields[1]] = v
				applied = append(applied, fields[1])
				delete(marked, fields[1])
			}
		}
	}
	for rel := range marked {
		skipped = append(skipped, rel)
	}
	sort.Strings(applied)
	sort.Strings(skipped)
	return applied, skipped, nil
}
