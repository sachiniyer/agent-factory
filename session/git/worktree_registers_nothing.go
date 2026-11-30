package git

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// This file owns the "registers nothing" proof behind the factory reset's
// RemoveWorktreeDir shortcut (#2110, #8003): the evidence a de-git'd or
// deleted repo root must carry before AF's orphaned worktree directory may be
// removed without any git listing to consult — and, when the proof is
// blocked, the named, actionable refusal the reset reports instead of git's
// bare "fatal: not a git repository" dead end.
//
// Split out of worktree_remove.go for the file-length limit (#1145).

// repoRegistersNothing reports whether repoRoot definitively cannot hold a
// worktree registration: the directory is gone, or git itself says the
// directory is not a repository.
//
// "Registers nothing" needs git, or a positively identified root, to say so
// (#8003): a bare origin has no `.git` child — its metadata lives directly at
// the root — yet registers worktrees at its top level, so reading the absent
// `.git` as "registers nothing" made `af reset` remove the recorded path
// unconditionally, never probing the registry, never pruning the registration
// or checking the occupant. It deleted an unrelated retarget occupant's files
// and left the registration's admin leaf behind.
//
// The de-git'd directory — the case this gate exists for (#2110) — is settled
// by git's own verdict instead: GIT_DIR is pinned to this exact directory so
// `rev-parse` answers for IT and cannot discover an enclosing repo upward (the
// pin DeleteLocalBranch's bare layout needs, #5136); only git's C-locale
// "not a git repository" refusal counts, and even that verdict is determinate
// only when no registration metadata remains (N3) — git gives the same
// refusal for a repo it cannot inspect (an unreadable HEAD on a bare origin
// with live registrations) as for a directory that was never a repo. Anything
// else — a bare layout that works, a stall, a spawn failure, surviving
// metadata — is not "registers nothing": the flow below then runs its git
// commands under runBoundedWorktreeGit's own pin, so they answer about this
// directory too (or fail closed), and the listing-miss arbitration proves
// what it can.
//
// When the verdict IS determinate-but-blocked — git says "not a repository"
// while registration metadata survives or could not be inspected — the old
// code fell through to the git flow, which re-asked git and re-printed its
// "fatal: not a git repository" verbatim: neither the entry that blocked the
// shortcut nor a way out, so every re-run repeated it (#8003's carried P2,
// the #2110 dead end). The refusal now names every blocking entry and the
// remedy instead, wrapped in ErrWorktreeStillRegistered so reset retains the
// record and a remedied re-run can finish.
//
// The alternative — letting a de-git'd repo fall through to the probe — reads
// worse than it sounds: the probe fails, the worktree is reported as possibly
// still registered, and reset retains the session record. But no re-run could
// ever clear it, so the user is left with a permanent record and advice to
// unlock a worktree that no longer has a repo to be registered with. That is the
// same unactionable dead end #2110 is about, so this case is settled here.
func repoRegistersNothing(repoRoot string) (bool, error) {
	if _, err := BoundedStat(repoRoot); err != nil {
		return os.IsNotExist(err), nil
	}
	// .git is a directory in a main worktree and a file in a linked one; Stat
	// accepts either. A failed observation that is not "does not exist" cannot
	// say "registers nothing" either — leave the conservative path to handle it.
	dotGit := filepath.Join(repoRoot, ".git")
	if _, err := BoundedStat(dotGit); err == nil {
		return false, nil
	} else if !os.IsNotExist(err) {
		return false, nil
	}
	absRepoRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return false, nil
	}
	env := append(repositoryPathEnvironment(os.Environ()),
		"GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_DIR="+absRepoRoot)
	_, probeErr := runBoundedBranchGit(repoRoot, env, false, "rev-parse", "--git-dir")
	if !definitiveNotARepository(probeErr) {
		return false, nil
	}
	blockers := registrationMetadataBlockers(repoRoot, dotGit)
	if len(blockers) == 0 {
		return true, nil
	}
	return false, registrationMetadataRemainsError(repoRoot, blockers)
}

// registrationMetadataBlocker names one top-level entry under a would-be repo
// root that keeps the registers-nothing verdict from being determinate: either
// registration metadata git's own repository-layout check could still use, or
// an entry that could not be inspected — an uninspectable entry is never read
// as absent. path is the blocking entry's full path (what the refusal names);
// why is the one-line reason it counts.
type registrationMetadataBlocker struct {
	path string
	why  string
}

// registrationMetadataBlockers enumerates the top-level entries under repoRoot
// that keep git's "not a git repository" verdict from meaning "registers
// nothing" (#8003's N3): git produces the same refusal for a repo it cannot
// INSPECT as for a directory that was never a repo — `chmod 000 HEAD` on a
// bare origin with live registrations reproduces it — so the verdict is
// determinate only when no registration metadata remains to protect. Every
// surviving or uninspectable entry comes back as a blocker the caller names
// in its refusal; an empty result is the proven "registers nothing".
//
// Only entries git's own layout check could use count as blocking metadata: a
// HEAD that is a regular file with ref-shaped content, objects/ and refs/ as
// directories, and any leaf surviving under worktrees/. The one newly admitted
// shape is a HEAD regular file whose content git's validate_headref provably
// could not use — an empty file, arbitrary text — which is debris, not
// metadata: it registers no worktree, so its presence no longer keeps the
// record pinned. Every other present-or-uninspectable entry still blocks,
// named in the refusal so the operator knows what to remove.
func registrationMetadataBlockers(repoRoot, dotGit string) []registrationMetadataBlocker {
	var blockers []registrationMetadataBlocker
	block := func(path, why string) {
		blockers = append(blockers, registrationMetadataBlocker{path: path, why: why})
	}

	// A `.git` that Stat read as absent may still be a DANGLING symlink: the
	// name is occupied and its target — an unmounted volume, a moved mount —
	// may carry the registry. Only Lstat sees it.
	if lst, err := BoundedLstat(dotGit); err == nil {
		block(dotGit, describeMetadataEntry(lst)+" is still present — its target may hold the registry")
	} else if !os.IsNotExist(err) {
		block(dotGit, "could not be inspected: "+err.Error())
	}

	// HEAD counts only in the shape git's own layout check could use: a
	// regular file with ref-shaped content. A readable HEAD with no
	// ref-shaped content is debris; anything else cannot be inspected as the
	// ref file it names and blocks all the same.
	if b, ok := headRegistrationBlocker(filepath.Join(repoRoot, "HEAD")); ok {
		blockers = append(blockers, b)
	}

	// objects/ and refs/ count only as directories — the shape git's layout
	// check requires each to be. A non-directory (a link, resolvable or not,
	// or a plain file) cannot be inspected as the directory it occupies the
	// name of, so it blocks too.
	for _, name := range []string{"objects", "refs"} {
		member := filepath.Join(repoRoot, name)
		lst, err := BoundedLstat(member)
		switch {
		case err == nil && lst.IsDir():
			block(member, "a directory git's repository-layout check could still use")
		case err == nil:
			block(member, describeMetadataEntry(lst)+
				" cannot be inspected as the directory git's repository layout expects")
		case os.IsNotExist(err):
		default:
			block(member, "could not be inspected: "+err.Error())
		}
	}

	// A surviving admin leaf is a registration; an unreadable worktrees/
	// cannot prove none survives. Only a readable-empty or absent one can.
	// Lstat first: a `worktrees` that is itself a link — resolvable or not —
	// counts as metadata present (item 5): ReadDir follows links, so a
	// dangling one reads absent while the registry it names may hold live
	// leaves on a volume the stat could not see. The same Lstat rationale as
	// `.git` above.
	worktreesDir := filepath.Join(repoRoot, "worktrees")
	switch lst, err := BoundedLstat(worktreesDir); {
	case err == nil && !lst.IsDir():
		block(worktreesDir, describeMetadataEntry(lst)+
			" occupies the registry path without being a directory git could enumerate")
	case err == nil:
		entries, readErr := BoundedReadDir(worktreesDir)
		switch {
		case readErr != nil:
			block(worktreesDir, "could not be read: "+readErr.Error())
		case len(entries) > 0:
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			block(worktreesDir, "still holds registration leaf(s): "+strings.Join(names, ", "))
		}
	case os.IsNotExist(err):
	default:
		block(worktreesDir, "could not be inspected: "+err.Error())
	}
	return blockers
}

// headRegistrationBlocker classifies the top-level HEAD entry under a
// de-git'd root. It returns a blocker — the entry plus the reason — unless
// HEAD is absent or is a regular file whose content git's own
// repository-layout check (validate_headref) provably could not use: git
// reads HEAD for a "ref: <target>" symref or a full object id, and anything
// else is debris that registers no worktree — the one shape this gate admits.
// A link, a non-regular file, or a read that cannot answer is never "absent":
// it blocks, named, so the refusal can say what could not be inspected.
func headRegistrationBlocker(headPath string) (registrationMetadataBlocker, bool) {
	// readBoundedPointerLine is the O_NOFOLLOW, regular-file, size-capped
	// reader the pointer proofs already use: a HEAD symlink fails its open
	// and a FIFO fails its fstat, so both read "uninspectable" here. Wrap it
	// in one bounded op because its own syscalls are unbounded — a stalled
	// mount must surface as a deadline (unknown → refuse), never a hang.
	content, err := BoundedFSOp("inspecting "+headPath,
		func() (string, error) { return readBoundedPointerLine("repository HEAD", headPath) })
	switch {
	case err == nil && refShapedHEAD(content):
		return registrationMetadataBlocker{headPath,
			fmt.Sprintf("a HEAD file git's repository-layout check could still use (%q)",
				strings.TrimSpace(content))}, true
	case err == nil:
		return registrationMetadataBlocker{}, false
	case errors.Is(err, os.ErrNotExist):
		return registrationMetadataBlocker{}, false
	default:
		return registrationMetadataBlocker{headPath, "could not be inspected: " + err.Error()}, true
	}
}

// refShapedHEAD reports whether content is a HEAD git's repository-layout
// check could use: a "ref: <target>" symref (git accepts any refname-shaped
// target — a bare one-level name included — so the only admitted symref is an
// EMPTY one), or a leading full object id — 40 hex (SHA-1) or 64 hex
// (SHA-256) — for a detached checkout, which git reads without caring what
// follows. Anything else is content git provably cannot use.
func refShapedHEAD(content string) bool {
	if rest, ok := strings.CutPrefix(content, "ref:"); ok {
		return strings.TrimSpace(rest) != ""
	}
	for _, width := range []int{64, 40} {
		if len(content) < width {
			continue
		}
		hex := true
		for _, r := range content[:width] {
			if !('0' <= r && r <= '9' || 'a' <= r && r <= 'f' || 'A' <= r && r <= 'F') {
				hex = false
				break
			}
		}
		if hex {
			return true
		}
	}
	return false
}

// describeMetadataEntry gives the refusal its one-word name for what an
// Lstat result occupies the path as — "a directory", "a symlink", "a regular
// file" — so the operator sees both the entry and its shape.
func describeMetadataEntry(info os.FileInfo) string {
	switch {
	case info.IsDir():
		return "a directory"
	case info.Mode()&os.ModeSymlink != 0:
		return "a symlink"
	case info.Mode().IsRegular():
		return "a regular file"
	case info.Mode()&os.ModeNamedPipe != 0:
		return "a named pipe"
	case info.Mode()&os.ModeSocket != 0:
		return "a socket"
	default:
		return "an entry (" + info.Mode().Type().String() + ")"
	}
}

// registrationMetadataRemainsError builds the ACTIONABLE refusal for a blocked
// registers-nothing verdict (#8003's carried P2): git says the root is not a
// repository, but the named entries either are repository metadata its layout
// check could still use or could not be inspected — so "registers nothing"
// was never proven and nothing may be deleted. Each blocking entry is named
// with the reason it counts, and the remedy is spelled out: remove the named
// entries for a decommissioned repository, or restore the metadata for a live
// one, then re-run — a remedied re-run can finish where the bare "fatal: not
// a git repository" loop never could. ErrWorktreeStillRegistered wraps it so
// reset retains the record as the handle for that re-run.
func registrationMetadataRemainsError(repoRoot string, blockers []registrationMetadataBlocker) error {
	var msg strings.Builder
	fmt.Fprintf(&msg,
		"%s is not a git repository, but it is not proven to register nothing — the entries below are "+
			"registration metadata git's repository-layout check could still use, or could not be inspected:",
		repoRoot)
	for _, b := range blockers {
		fmt.Fprintf(&msg, "\n  - %s: %s", b.path, b.why)
	}
	fmt.Fprintf(&msg,
		"\nIf the repository is decommissioned, remove the named entries (or the whole directory) and re-run "+
			"`af reset`; if it is still in use, restore its metadata first. "+
			"The recorded worktree, its registration and the session record are left in place")
	return fmt.Errorf("%w: %s", ErrWorktreeStillRegistered, msg.String())
}

// definitiveNotARepository reports only git's own C-locale refusal of the
// pinned directory — "fatal: not a git repository" — as determinate
// "registers nothing". Every other outcome (a timeout, a spawn failure, a
// different diagnostic, success) is not determinate: the caller falls through
// to the ordinary git-driven flow, fail-closed.
func definitiveNotARepository(probeErr error) bool {
	var exitErr *exec.ExitError
	if !errors.As(probeErr, &exitErr) {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(exitErr.Stderr)),
		"fatal: not a git repository")
}
