package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pathutil"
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
// why is the one-line reason it counts; uninspectable marks the entries the
// refusal must offer "fix access" for — never "remove" (#8003 N2).
type registrationMetadataBlocker struct {
	path          string
	why           string
	uninspectable bool
	// cause is the inspection error behind an "could not be inspected"/"could
	// not be read" blocker, so a deadline on it can carry
	// ErrWorktreeRemovalTimedOut into the refusal's chain (#8183 S6) instead
	// of being flattened into the `why` text.
	cause error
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
// Only entries git's own layout check could use count as blocking metadata:
// any readable HEAD file (a round-3 stop-rule decision: no input may newly
// admit at the root level, so presence alone blocks exactly as on master —
// the earlier debris-HEAD admit is dropped, #8003 M1–M3), objects/ and refs/
// as directories, and any leaf surviving under worktrees/. Every
// present-or-uninspectable entry blocks, named in the refusal so the operator
// knows what to remove.
func registrationMetadataBlockers(repoRoot, dotGit string) []registrationMetadataBlocker {
	var blockers []registrationMetadataBlocker
	block := func(path, why string, uninspectable bool, cause error) {
		blockers = append(blockers,
			registrationMetadataBlocker{path: path, why: why, uninspectable: uninspectable, cause: cause})
	}

	// A `.git` that Stat read as absent may still be a DANGLING symlink: the
	// name is occupied and its target — an unmounted volume, a moved mount —
	// may carry the registry. Only Lstat sees it.
	if lst, err := BoundedLstat(dotGit); err == nil {
		block(dotGit, describeMetadataEntry(lst)+" is still present — its target may hold the registry", false, nil)
	} else if !os.IsNotExist(err) {
		block(dotGit, "could not be inspected: "+err.Error(), true, err)
	}

	// HEAD blocks on presence alone: any readable file (round-3 stop rule —
	// no input newly admits at the root level). Anything else cannot be
	// inspected as the ref file it names and blocks all the same.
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
			block(member, "a directory git's repository-layout check could still use", false, nil)
		case err == nil:
			block(member, describeMetadataEntry(lst)+
				" cannot be inspected as the directory git's repository layout expects", true, nil)
		case os.IsNotExist(err):
		default:
			block(member, "could not be inspected: "+err.Error(), true, err)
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
			" occupies the registry path without being a directory git could enumerate", true, nil)
	case err == nil:
		entries, readErr := BoundedReadDir(worktreesDir)
		switch {
		case readErr != nil:
			block(worktreesDir, "could not be read: "+readErr.Error(), true, readErr)
		case len(entries) > 0:
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			block(worktreesDir, "still holds registration leaf(s): "+strings.Join(names, ", "), false, nil)
		}
	case os.IsNotExist(err):
	default:
		block(worktreesDir, "could not be inspected: "+err.Error(), true, err)
	}
	return blockers
}

// headRegistrationBlocker classifies the top-level HEAD entry under a
// de-git'd root. Every READABLE HEAD counts (#8003 round-3 stop rule: no
// input may newly admit at the root level — the debris-HEAD admit added in
// this branch's first cut is dropped, so presence alone blocks exactly as it
// did on master). A link, a non-regular file, or a read that cannot answer is
// never "absent" either: it blocks, named, so the refusal can say what could
// not be inspected.
func headRegistrationBlocker(headPath string) (registrationMetadataBlocker, bool) {
	// readBoundedPointerLine is the O_NOFOLLOW, regular-file, size-capped
	// reader the pointer proofs already use: a HEAD symlink fails its open
	// and a FIFO fails its fstat, so both read "uninspectable" here. Wrap it
	// in one bounded op because its own syscalls are unbounded — a stalled
	// mount must surface as a deadline (unknown → refuse), never a hang.
	content, err := BoundedFSOp("inspecting "+headPath,
		func() (string, error) { return readBoundedPointerLine("repository HEAD", headPath) })
	switch {
	case err == nil:
		return registrationMetadataBlocker{path: headPath,
			why: fmt.Sprintf("a HEAD file present at the root — git's repository-layout check reads it (%q)",
				strings.TrimSpace(content))}, true
	case errors.Is(err, os.ErrNotExist):
		return registrationMetadataBlocker{}, false
	default:
		return registrationMetadataBlocker{path: headPath,
			why:           "could not be inspected: " + err.Error(),
			uninspectable: true,
			cause:         err}, true
	}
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
// with the reason it counts, and the remedy is spelled out so a remedied
// re-run can finish where the bare "fatal: not a git repository" loop never
// could. ErrWorktreeStillRegistered wraps it so reset retains the record as
// the handle for that re-run.
//
// The way out is shaped by what was found (#8003 N2, M4, M5, M7):
//
//   - an entry that could not be INSPECTED is offered "fix access" first,
//     before the move-aside: it cannot be confirmed unused, and the headline
//     cannot claim "not a git repository" while an observation failed;
//   - the NON-DESTRUCTIVE option comes next — move the directory aside to a
//     destination OUTSIDE the AF home, re-run, restore it afterwards if it is
//     still needed. Inside the AF home a set-aside copy is not safe: under
//     worktree_root=subdirectory the recorded worktree lives there, so the
//     re-run this sentence recommends would wipe the copy it is told to keep;
//   - removal is suggested only behind its confirmation — nothing may be
//     removed until the operator has checked that nothing uses the named
//     entries (for a worktrees/ leaf, that each leaf's `gitdir` names no live
//     checkout) — and the WHOLE-directory suggestion only when the root is
//     shown to be pure repository metadata, a bare layout. A project
//     directory that was never a repository, or whose layout no longer reads
//     as bare, gets the entry-level remedy only.
func registrationMetadataRemainsError(repoRoot string, blockers []registrationMetadataBlocker) error {
	uninspectable := false
	for _, b := range blockers {
		uninspectable = uninspectable || b.uninspectable
	}
	var msg strings.Builder
	if uninspectable {
		fmt.Fprintf(&msg,
			"%s could not be fully inspected, so it is not proven to register nothing — the entries below "+
				"are registration metadata git's repository-layout check could still use, or could not be inspected:",
			repoRoot)
	} else {
		fmt.Fprintf(&msg,
			"%s is not a git repository, but it is not proven to register nothing — the entries below are "+
				"registration metadata git's repository-layout check could still use:",
			repoRoot)
	}
	for _, b := range blockers {
		fmt.Fprintf(&msg, "\n  - %s: %s", b.path, b.why)
		if b.uninspectable {
			msg.WriteString(" — fix access so it can be inspected")
		}
	}
	if uninspectable {
		msg.WriteString("\nEntries that could not be inspected need their access repaired, not removed —" +
			" fix the permissions or the dangling link, then re-run.")
	}
	fmt.Fprintf(&msg,
		"\nWay out: move the directory aside — `mv %s %s` — and re-run `af reset`, restoring it "+
			"afterwards if it is still needed.",
		config.ShellQuotePath(repoRoot), config.ShellQuotePath(moveAsideDestination(repoRoot)))
	fmt.Fprintf(&msg,
		" If the repository is decommissioned, confirm nothing still uses the named entries — for a "+
			"`worktrees/` leaf, that each leaf's `gitdir` names no live checkout — and only then remove "+
			"the confirmed-unused entries")
	if !uninspectable && rootIsBareMetadata(repoRoot) {
		msg.WriteString(" (or the whole directory — it is only repository metadata)")
	}
	fmt.Fprintf(&msg,
		" and re-run `af reset`. If the repository is still in use, restore its metadata first. "+
			"The recorded worktree, its registration and the session record are left in place")
	// A deadline on one of the inspections is a stall, not an answer — chain it
	// through worktreeProbeStall so the refusal carries
	// ErrWorktreeRemovalTimedOut exactly as every other deadline-caused reset
	// error does (#8183 S6).
	for _, b := range blockers {
		if errors.Is(b.cause, context.DeadlineExceeded) {
			return fmt.Errorf("%w: %s: %w", ErrWorktreeStillRegistered,
				msg.String(), worktreeProbeStall(b.cause))
		}
	}
	return fmt.Errorf("%w: %s", ErrWorktreeStillRegistered, msg.String())
}

// rootIsBareMetadata reports whether the root is shown to be PURE repository
// metadata — every member of a bare layout (HEAD, config, objects/, refs/)
// present with the right shape AND no other name beside it (#8003 M4). The
// shape check alone cannot earn the whole-directory suggestion: a project
// directory carrying HEAD/config/objects/refs alongside its sources reads as
// bare-shaped while holding files a removal would destroy. Only a root whose
// contents are exclusively git's admin names gets it. A failed observation is
// not "bare": the whole-directory suggestion is withheld and only the
// entry-level remedy stands.
func rootIsBareMetadata(repoRoot string) bool {
	pure, err := BoundedFSOp("checking whether "+repoRoot+" is pure repository metadata",
		func() (bool, error) {
			bare, err := bareMetadataLayout(repoRoot, os.Stat)
			if err != nil || !bare {
				return false, err
			}
			entries, err := os.ReadDir(repoRoot)
			if err != nil {
				return false, err
			}
			for _, e := range entries {
				if !bareMetadataNames[e.Name()] {
					return false, nil
				}
			}
			return true, nil
		})
	return err == nil && pure
}

// bareMetadataNames is every top-level name a bare repository's metadata may
// legitimately carry: the layout members plus the admin entries git writes
// and reads itself (hooks/, info/, packed-refs, branches/, logs/, the
// worktree registry, the commondir/gitdir links, shallow, and the transient
// state files and dirs). Anything else at the root is not shown to be
// repository metadata, so a directory containing it never earns the
// whole-directory suggestion.
var bareMetadataNames = map[string]bool{
	"HEAD": true, "config": true, "description": true,
	"hooks": true, "info": true, "objects": true, "refs": true,
	"packed-refs": true, "branches": true, "logs": true,
	"worktrees": true, "commondir": true, "gitdir": true, "shallow": true,
	"index": true, "modules": true,
	"FETCH_HEAD": true, "ORIG_HEAD": true, "MERGE_HEAD": true,
	"CHERRY_PICK_HEAD": true, "REVERT_HEAD": true, "BISECT_LOG": true,
	"MERGE_MSG": true, "MERGE_MODE": true, "MERGE_RR": true,
	"SQUASH_MSG": true, "COMMIT_EDITMSG": true, "AUTO_MERGE": true,
	"rebase-merge": true, "rebase-apply": true, "sequencer": true,
	"rr-cache": true, "bisect": true,
}

// moveAsideDestination names the set-aside target the way out suggests. It is
// outside the AF home on purpose (#8003 M5): the re-run the message recommends
// deletes the recorded worktree's own directory, and under
// worktree_root=subdirectory that directory lives inside the AF home — so a
// copy parked beside it (or a moved root parked inside the AF home when the
// root itself sits there) would be wiped by the very re-run meant to be safe.
// Beside the AF home directory — not inside it — keeps the set-aside copy out
// of the wipe's reach while staying easy to find and restore.
func moveAsideDestination(path string) string {
	base := filepath.Base(filepath.Clean(path)) + ".aside"
	if afHome, err := config.GetConfigDir(); err == nil && afHome != "" {
		return filepath.Join(filepath.Dir(afHome), base)
	}
	return filepath.Join(os.TempDir(), base)
}

// proveOccupantRegistrationGone is the OCCUPANT half of the shortcut's
// authorization (#8003 N1): repoRegistersNothing proves only that the
// RECORDED root holds no registry — it says nothing about the worktree
// itself, whose own .git names the admin leaf its registration lives under,
// under ANY metadata root. A live leaf there means the checkout is still
// registered and the recorded root's "not a git repository" verdict
// authorizes nothing for it — the delete of a live bare-linked
// registration's checkout the round-2 review measured.
//
// nil means proven: the occupant carries no .git pointer (nothing names a
// leaf), or the leaf its .git names is proven gone — the registration cannot
// exist anywhere git could find it. Anything else refuses with
// ErrWorktreeStillRegistered, naming the entry and the way out:
//
//   - the .git pointer could not be read, parsed or followed — uninspectable
//     is never absent;
//   - the leaf it names EXISTS — a live registration, whatever the recorded
//     root says;
//   - the leaf's own ENOENT could not be proven absence — the admin
//     directory that must hold it could not answer (proveAdminLeafGone's
//     dangling-ancestor guard, shared with the listing-miss proof).
func proveOccupantRegistrationGone(worktreePath string) error {
	_, err := BoundedFSOp("verifying the occupant's .git names no live registration leaf under "+worktreePath,
		func() (struct{}, error) {
			pointerPath := filepath.Join(worktreePath, ".git")
			target, err := readGitdirPointerFile("worktree .git pointer", pointerPath, worktreePath)
			if err != nil {
				if pathutil.IsAbsent(err) {
					// "No .git pointer" never proves a registration gone
					// (#8003 M3): a worktree whose pointer was removed reads
					// identically while git still lists it — git's own
					// worktree remove refuses a locked one outright and
					// refuses an unlocked one on validation. Only a pointer
					// naming a leaf proven gone proves deregistration. An
					// absent OCCUPANT stays a clean no-op.
					if _, serr := os.Stat(worktreePath); serr != nil {
						if pathutil.IsAbsent(serr) {
							return struct{}{}, nil
						}
						return struct{}{}, occupantRegistrationUnknownError(worktreePath,
							fmt.Sprintf("the occupant %s could not be inspected: %v", worktreePath, serr))
					}
					return struct{}{}, occupantNoPointerError(worktreePath)
				}
				return struct{}{}, occupantRegistrationUnknownError(worktreePath,
					fmt.Sprintf("the occupant's .git pointer %s could not be inspected: %v", pointerPath, err))
			}
			switch _, lerr := os.Lstat(target); {
			case lerr == nil:
				return struct{}{}, occupantLiveLeafError(worktreePath, target)
			case !pathutil.IsAbsent(lerr):
				return struct{}{}, occupantRegistrationUnknownError(worktreePath,
					fmt.Sprintf("the admin leaf %s the occupant's .git names could not be inspected: %v", target, lerr))
			default:
				if err := proveAdminLeafGone(target); err != nil {
					return struct{}{}, occupantRegistrationUnknownError(worktreePath, err.Error())
				}
				if err := proveOccupantRegistryHoldsNoLeaf(worktreePath, target); err != nil {
					return struct{}{}, err
				}
				return struct{}{}, nil
			}
		})
	if err != nil && !errors.Is(err, ErrWorktreeStillRegistered) {
		// The bounded op's own deadline — a stalled filesystem — escaped every
		// inner wrapper. The registration is still unknown, so the refusal must
		// stay sentinel-classified or reset would drop the record on an answer
		// nobody got (the same rule worktreeStalledError applies to a stalled
		// `git worktree remove`, #2531).
		return fmt.Errorf(
			"%w: the occupant registration check under %s could not complete, so a live "+
				"registration cannot be ruled out and the recorded root's \"not a git repository\" "+
				"verdict authorizes nothing: %w — check the filesystem the worktree lives on (a "+
				"hung network mount, a stuck process) and re-run `af reset`; the directory, the "+
				"registration and the session record are left in place",
			ErrWorktreeStillRegistered, worktreePath, worktreeProbeStall(err))
	}
	return err
}

// occupantLiveLeafError is the refusal for the leaf that still exists: the
// checkout IS still registered — the leaf lives under a different metadata
// root than the recorded one, so the recorded root's verdict authorizes
// nothing. For an admin-leaf-shaped target (<root>/worktrees/<name>) the
// remedy names the git commands that drop the registration at its real root;
// any other live gitdir target gets the generic inspect-or-move-aside way
// out. Both keep the non-destructive option first.
func occupantLiveLeafError(worktreePath, leaf string) error {
	aside := "Move it aside to " + config.ShellQuotePath(moveAsideDestination(worktreePath)) +
		" and re-run `af reset`, restoring it afterwards if it is still needed"
	if filepath.Base(filepath.Dir(leaf)) == "worktrees" {
		metadataRoot := filepath.Dir(filepath.Dir(leaf))
		return fmt.Errorf(
			"%w: %s is still registered — its .git names the live admin leaf %s under %s, so the "+
				"recorded root's \"not a git repository\" verdict authorizes nothing for it. %s; or "+
				"drop the registration first — `git -C %s worktree remove %s` for a live checkout, "+
				"`git -C %s worktree prune` for a stale one. The directory, the registration and "+
				"the session record are left in place",
			ErrWorktreeStillRegistered, worktreePath, leaf, metadataRoot, aside,
			config.ShellQuotePath(metadataRoot), config.ShellQuotePath(worktreePath),
			config.ShellQuotePath(metadataRoot))
	}
	return fmt.Errorf(
		"%w: %s is bound by its .git pointer to live repository metadata at %s, so the recorded "+
			"root's \"not a git repository\" verdict authorizes nothing — the checkout belongs to "+
			"metadata that is still on disk. %s; or inspect %s and drop the registration it belongs "+
			"to first. The directory, the registration and the session record are left in place",
		ErrWorktreeStillRegistered, worktreePath, leaf, aside, leaf)
}

// occupantRegistrationUnknownError is the refusal for the leaf state that
// could not be established: a live registration cannot be ruled out, so the
// recorded root's verdict authorizes nothing. "Fix access", not "remove" —
// the entry that could not be inspected cannot be confirmed unused either —
// then the non-destructive move-aside outside the AF home.
func occupantRegistrationUnknownError(worktreePath, detail string) error {
	return fmt.Errorf(
		"%w: %s — a live registration cannot be ruled out, so the recorded root's \"not a git "+
			"repository\" verdict authorizes nothing. Fix access to the named entry — permissions, "+
			"a dangling link — or move it aside to %s and re-run `af reset`, restoring it afterwards "+
			"if it is still needed. The directory, the registration and the session record are left "+
			"in place",
		ErrWorktreeStillRegistered, detail, config.ShellQuotePath(moveAsideDestination(worktreePath)))
}

// occupantNoPointerError is the refusal for an occupant that exists but
// carries no `.git` pointer (#8003 M3): an absent pointer is not a
// deregistration proof — git still lists the worktree and its own `worktree
// remove` refuses it — so the delete is refused with the non-destructive way
// out first and the drop-the-registration way out second.
func occupantNoPointerError(worktreePath string) error {
	return fmt.Errorf(
		"%w: %s carries no .git pointer — a worktree whose pointer was removed reads identically "+
			"while git still lists it, so the recorded root's \"not a git repository\" verdict "+
			"authorizes nothing. Move it aside to %s and re-run `af reset`, restoring it afterwards "+
			"if it is still needed; or confirm no repository's worktrees/ leaf names this path and "+
			"remove it only then. The directory, the registration and the session record are left "+
			"in place",
		ErrWorktreeStillRegistered, worktreePath,
		config.ShellQuotePath(moveAsideDestination(worktreePath)))
}

// proveOccupantRegistryHoldsNoLeaf finishes the deregistration proof a gone
// pointer leaf only STARTS (#8003 M9): the occupant's `.git` names
// `<root>/worktrees/<name>` and that leaf is proven gone — but a SURVIVING
// leaf in the same registry can still hold this path's registration (the
// occupant's pointer was retargeted, or the leaf renamed), and git reads the
// registration from the leaf's `gitdir` backpointer, not the occupant's
// pointer. The pointer's root must therefore be a positively identified
// repository metadata root — anything else proves nothing about the registry
// — and no leaf in it may name this worktree's `.git`.
func proveOccupantRegistryHoldsNoLeaf(worktreePath, leaf string) error {
	adminDir := filepath.Dir(leaf)
	lst, lerr := os.Lstat(adminDir)
	switch {
	case lerr == nil && lst.IsDir():
		// fall through to the root identification below
	case lerr != nil && pathutil.IsAbsent(lerr):
		return nil // no registry exists at all — nothing could hold a leaf
	case lerr != nil:
		return occupantRegistrationUnknownError(worktreePath,
			fmt.Sprintf("the admin directory %s the occupant's .git resolves into could not be inspected: %v", adminDir, lerr))
	default:
		return occupantRegistrationUnknownError(worktreePath,
			fmt.Sprintf("the admin directory %s the occupant's .git resolves into is not a directory (a symlink or file)", adminDir))
	}
	root := filepath.Dir(adminDir)
	bare, berr := bareMetadataLayout(root, os.Stat)
	switch {
	case berr != nil:
		return occupantRegistrationUnknownError(worktreePath,
			fmt.Sprintf("the metadata root %s the occupant's .git resolves into could not be inspected: %v", root, berr))
	case !bare:
		return occupantRegistrationUnknownError(worktreePath,
			fmt.Sprintf("the metadata root %s the occupant's .git resolves into is not a positively identified repository root — the registry under it cannot prove the leaf's absence is a deregistration", root))
	}
	entries, rerr := os.ReadDir(adminDir)
	if rerr != nil {
		return occupantRegistrationUnknownError(worktreePath,
			fmt.Sprintf("the admin directory %s could not be read: %v", adminDir, rerr))
	}
	resolvedTarget := pathutil.ResolveForCompare(worktreePath)
	for _, entry := range entries {
		if t := entry.Type(); !t.IsDir() && t&os.ModeSymlink == 0 {
			continue // a stray non-directory entry is invisible to git's scan too
		}
		leafDir := filepath.Join(adminDir, entry.Name())
		backpointer, err := readWorktreeBackpointer(leafDir)
		if err != nil {
			if pathutil.IsAbsent(err) {
				return occupantUnbackpointedLeafError(worktreePath, leafDir)
			}
			return occupantRegistrationUnknownError(worktreePath,
				fmt.Sprintf("admin leaf %s could not be accounted for: %v", leafDir, err))
		}
		if pathutil.ResolveForCompare(filepath.Dir(backpointer)) == resolvedTarget {
			return occupantSiblingLeafError(worktreePath, leafDir)
		}
	}
	return nil
}

// occupantSiblingLeafError is the refusal for the leaf the registry SCAN found
// (#8003 M9, F5): the occupant's own .git names a DIFFERENT leaf — one proven
// gone — so it is not the evidence. The evidence is the surviving leaf under
// the same registry whose `gitdir` backpointer names this worktree: the live
// registration git reads it as. The remedy mirrors the live-leaf refusal —
// move-aside first, then the git commands that drop the registration at the
// registry it lives under.
func occupantSiblingLeafError(worktreePath, leaf string) error {
	registry := filepath.Dir(filepath.Dir(leaf))
	aside := "Move it aside to " + config.ShellQuotePath(moveAsideDestination(worktreePath)) +
		" and re-run `af reset`, restoring it afterwards if it is still needed"
	return fmt.Errorf(
		"%w: %s is still registered — the admin leaf %s under %s names this worktree through its "+
			"gitdir backpointer, so the recorded root's \"not a git repository\" verdict authorizes "+
			"nothing. %s; or drop the registration first — `git -C %s worktree remove %s` for a "+
			"live checkout, `git -C %s worktree prune` for a stale one. The directory, the "+
			"registration and the session record are left in place",
		ErrWorktreeStillRegistered, worktreePath, leaf, registry, aside,
		config.ShellQuotePath(registry), config.ShellQuotePath(worktreePath),
		config.ShellQuotePath(registry))
}

// occupantUnbackpointedLeafError is the refusal for a leaf under the pointer's
// registry whose `gitdir` backpointer is missing: git silently omits such a
// leaf from its listing while the leaf stays behind, so whether it holds this
// worktree's registration cannot be proven. `git worktree prune` clears the
// leaf — the remedy that works — not "fix access", which does not apply to a
// file that is simply absent (F5).
func occupantUnbackpointedLeafError(worktreePath, leaf string) error {
	registry := filepath.Dir(filepath.Dir(leaf))
	return fmt.Errorf(
		"%w: the admin leaf %s under %s has no gitdir backpointer, so whether it holds %s's "+
			"registration cannot be proven — git omits such a leaf from its listing while it stays "+
			"behind. Clear it with `git -C %s worktree prune` and re-run `af reset`; or move the "+
			"worktree aside to %s and re-run, restoring it afterwards if it is still needed. The "+
			"directory, the registration and the session record are left in place",
		ErrWorktreeStillRegistered, leaf, registry, worktreePath,
		config.ShellQuotePath(registry), config.ShellQuotePath(moveAsideDestination(worktreePath)))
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
