package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
)

// ErrSetupRemovalOwnershipUnproven means Setup refused before making any
// worktree mutation because the path selected for this create could not be
// proven safe to reclaim. A failed-create caller must not follow this error
// with ordinary Cleanup: that broader operation is for an explicitly selected
// session and could destroy the occupant Setup just refused to touch.
//
// Two refusals carry it: the occupant-ownership gate below, when the selected
// path cannot be proven this create's to reclaim, and Setup's
// branch-existence probe, when it cannot produce a determinate verdict — a
// refusal before ANY fact about the selected path is proven leaves the same
// contract the marker states (#8037 review).
var ErrSetupRemovalOwnershipUnproven = errors.New("setup could not prove ownership of the selected worktree path")

// afterSetupOwnershipGate runs between the gate's verdict and the first git
// command that acts on it. Production leaves it a no-op; a test uses it to
// change the selected path inside that window (#8082 S3).
var afterSetupOwnershipGate = func(worktreePath string) {}

// requireSetupRemovalOwnership is the gate in front of Setup's speculative
// cleanup. It returns the registrations Setup may force-remove, each spelled
// as git lists it, or a refusal carrying the marker. The path resolver's free
// path is only a point-in-time observation: restore can register another
// session there before Setup gets here (#4342).
//
// A listing miss is not proof that nothing is registered (#8082). git chooses
// the registration `git worktree remove -f <path>` acts on by its own rules —
// a suffix match, else a resolved-path match, case-folded under
// core.ignorecase — so a scan that missed can still be followed by a removal
// that lands on another session's worktree. The gate therefore:
//
//   - collects every registration git could select for the selected path
//     (setupRemovalMatches), and requires each of them to be on this
//     create's branch. Detached, bare and differently branched ones refuse.
//   - on a miss, returns nothing to remove. Setup then runs no `remove -f`
//     at all, and the selected path must hold nothing but, at most, an empty
//     real directory; any other entry is refused and left in place. The
//     `worktree add` that follows is the authority on whether the path can be
//     used.
//   - refuses a selected path that is itself a symbolic link, dangling or not.
//     af never places a worktree at one and the free-path selector never picks
//     one, and a removal reached through it can land wherever it points.
//   - returns each proven registration by git's own spelling for it, and only
//     when that spelling selects no other registration. The removal is then
//     git's suffix match on exactly that registration, and git validates the
//     registration's own .git back-pointer before deleting anything, so a
//     directory swapped in at the path after this check fails validation
//     instead of being removed.
//
// Anything the gate cannot determine — the listing, core.ignorecase, the
// selected path's lstat — refuses. A registration that does not resolve (S5)
// refuses only a forced removal, the one decision it could change: on a miss
// nothing is removed. A deadline stays in the chain, so the restore loop reads
// a stalled filesystem as environmental.
func (g *GitWorktree) requireSetupRemovalOwnership() ([]string, error) {
	output, err := g.runGitLocalCommand(g.repoPath, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, fmt.Errorf(
			"%w: cannot verify the registered branch at %s: %w",
			ErrSetupRemovalOwnershipUnproven, g.worktreePath, err,
		)
	}
	if err := requireCompleteWorktreeListing(output); err != nil {
		return nil, fmt.Errorf(
			"%w: cannot read the complete worktree registration set for %s: %w",
			ErrSetupRemovalOwnershipUnproven, g.worktreePath, err,
		)
	}
	// Resolve a relative worktree path against the daemon's launch cwd BEFORE
	// the filesystem observations below — the same resolution the git runners
	// in this sequence apply to their `-C` argument and the branch-probe
	// applies to its repoPath (ef0ce70d). Without it the bounded stats and the
	// match resolver observe the path relative to the post-chdir process cwd
	// (the AF home), while the git commands target the launch-cwd spelling, so
	// the stats and the git commands disagree on the directory they observe —
	// the ownership-proof contract the gate exists to provide (#8082). Empty
	// daemonLaunchCwd (tests, non-daemon callers) leaves the path untouched so
	// it resolves against the current cwd as before.
	resolved := g.resolvedWorktreePath()
	occupant, occupantErr := BoundedLstat(resolved)
	if occupantErr != nil && !errors.Is(occupantErr, fs.ErrNotExist) {
		return nil, fmt.Errorf(
			"%w: cannot check what occupies the selected worktree path %s: %w",
			ErrSetupRemovalOwnershipUnproven, resolved, occupantErr,
		)
	}
	occupied := occupantErr == nil
	isLink := occupied && occupant.Mode()&os.ModeSymlink != 0
	ignoreCase, err := g.setupGitIgnoresCase()
	if err != nil {
		return nil, fmt.Errorf(
			"%w: cannot read core.ignorecase in %s, which decides which registrations "+
				"`git worktree remove -f %s` can select: %w",
			ErrSetupRemovalOwnershipUnproven, g.repoPath, resolved, err,
		)
	}
	matches, unresolved, err := setupRemovalMatches(output, resolved, ignoreCase)
	if err != nil {
		return nil, fmt.Errorf(
			"%w: cannot read the worktree registrations for %s: %w",
			ErrSetupRemovalOwnershipUnproven, resolved, err,
		)
	}
	for _, match := range matches {
		if match.Detached || match.Branch != g.branchName {
			return nil, fmt.Errorf(
				"%w: refusing to remove worktree %s: git can select its registration at %s for that removal, "+
					"and that registration carries %s, not the create's expected branch %q",
				ErrSetupRemovalOwnershipUnproven, resolved, match.Path,
				describeRegisteredCheckout(match), "refs/heads/"+g.branchName,
			)
		}
	}
	if isLink {
		return nil, setupSymlinkRefusal(resolved)
	}
	if len(matches) == 0 {
		// A miss authorizes no removal, so a registration that could not be
		// resolved changes nothing here: the `worktree add` that follows is
		// git's own check against every registration. Refusing on it would let
		// one stale registration elsewhere in the repository block every create.
		if occupied {
			return nil, requireSetupOccupantEmptyDir(resolved, g.branchName, occupant)
		}
		return nil, nil
	}
	if unresolved != nil {
		return nil, fmt.Errorf(
			"%w: refusing to remove worktree %s: git registers it on this create's branch, but another "+
				"registration could not be resolved and may be the one git's removal lands on: %w",
			ErrSetupRemovalOwnershipUnproven, resolved, unresolved,
		)
	}
	reclaim := make([]string, 0, len(matches))
	for _, match := range matches {
		only, err := gitSelectsOnlyBySuffix(output, match, ignoreCase)
		if err != nil {
			return nil, fmt.Errorf(
				"%w: cannot read the worktree registration for %s: %w",
				ErrSetupRemovalOwnershipUnproven, resolved, err,
			)
		}
		if !only {
			return nil, fmt.Errorf(
				"%w: refusing to remove worktree %s: git's own spelling of its registration, %s, "+
					"also matches another registration, so git cannot be pointed at exactly that one",
				ErrSetupRemovalOwnershipUnproven, resolved, match.Path,
			)
		}
		reclaim = append(reclaim, match.Path)
	}
	// Checked again last, nearest the removal it guards, so a link planted
	// while the listing was read is still caught.
	if err := requireSetupPathNotSymlink(resolved); err != nil {
		return nil, err
	}
	return reclaim, nil
}

// requireSetupPathNotSymlink refuses a selected worktree path whose final
// component is a symbolic link, dangling or not (#8082). The check is bounded:
// a stalled mount surfaces as a deadline wrapped in the ownership marker — an
// environmental non-answer — rather than an unbounded lstat wedging the create.
func requireSetupPathNotSymlink(worktreePath string) error {
	info, err := BoundedLstat(worktreePath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf(
			"%w: cannot check what occupies the selected worktree path %s: %w",
			ErrSetupRemovalOwnershipUnproven, worktreePath, err,
		)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return setupSymlinkRefusal(worktreePath)
	}
	return nil
}

// requireSetupOccupantEmptyDir decides a listing miss whose selected path
// already holds an entry. An empty real directory passes untouched: it holds
// no one's content and `git worktree add` accepts it, so a rebuild at a
// recorded path that left one behind is not stranded. Setup never removes it.
// Any other entry refuses and is left in place.
func requireSetupOccupantEmptyDir(worktreePath, branchName string, occupant fs.FileInfo) error {
	if occupant.IsDir() {
		entries, err := fsprobe.ReadDir(worktreePath)
		if err != nil {
			return fmt.Errorf(
				"%w: cannot list the directory already at the selected worktree path %s: %w",
				ErrSetupRemovalOwnershipUnproven, worktreePath, err,
			)
		}
		if len(entries) == 0 {
			return nil
		}
	}
	kind := describeOccupant(occupant)
	if occupant.IsDir() {
		kind = "non-empty directory"
	}
	return fmt.Errorf(
		"%w: refusing to prepare worktree path %s: a %s already exists there, and git registers "+
			"no worktree of this create's branch %q at that path. Setup force-removes only a "+
			"registration it has proven is this session's, so the entry is left in place; move or "+
			"remove it, then retry",
		ErrSetupRemovalOwnershipUnproven, worktreePath, kind, branchName,
	)
}

func setupSymlinkRefusal(worktreePath string) error {
	return fmt.Errorf(
		"%w: refusing to prepare worktree path %s: it is a symbolic link, and `git worktree remove -f` "+
			"would resolve through it onto whatever worktree its target names, which af cannot prove is "+
			"this session's. af never places a worktree at a symlink, so the link is left in place; "+
			"remove it if it is stale, then retry",
		ErrSetupRemovalOwnershipUnproven, worktreePath,
	)
}

// describeRegisteredCheckout names what a registration has checked out, for a
// refusal message.
func describeRegisteredCheckout(binding WorktreeBranchBinding) string {
	switch {
	case binding.Detached:
		return "a detached HEAD"
	case binding.Branch == "":
		return "no branch"
	}
	return fmt.Sprintf("branch %q", "refs/heads/"+binding.Branch)
}

// describeOccupant names the kind of entry at a path, for a refusal message.
func describeOccupant(info fs.FileInfo) string {
	switch {
	case info.IsDir():
		return "directory"
	case info.Mode().IsRegular():
		return "file"
	}
	return "filesystem entry"
}
