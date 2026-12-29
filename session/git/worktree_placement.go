package git

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// resolveWorktreePlacement computes a session's worktree path under the
// configured placement mode — the single source of truth NewGitWorktree (create)
// and RestoreWorktreePath (archive restore, #1540) share, so both honor
// worktree_root identically. Subdirectory mode nests the branch name under
// $AF_HOME/worktrees; sibling mode nests {repoName}-{safeSessionName} beside the
// repo. The base path is validated to sit strictly inside worktreeDir (#461),
// refused if an ancestor is itself a registered worktree (so no session's
// worktree can ever nest inside another's under the shared subdirectory root),
// and a numeric suffix is appended when it is already occupied.
func resolveWorktreePlacement(cfg *config.Config, repoRoot, worktreeDir, sessionName, branchName string) (string, error) {
	basePath, err := preferredWorktreePlacement(cfg, repoRoot, worktreeDir, sessionName, branchName)
	if err != nil {
		return "", err
	}
	if err := rejectNestedWorktreePlacement(basePath, worktreeDir); err != nil {
		return "", err
	}
	return firstFreeWorktreePath(basePath)
}

// preferredWorktreePlacement is resolveWorktreePlacement before the collision
// suffix: the validated base path the placement mode derives, whether or not
// something already occupies it. It is a pure function of its inputs.
func preferredWorktreePlacement(cfg *config.Config, repoRoot, worktreeDir, sessionName, branchName string) (string, error) {
	var basePath string
	if cfg != nil && cfg.WorktreeRoot == config.WorktreeRootSubdirectory {
		// Subdirectory mode nests the branch name under the worktrees root. A
		// record with no persisted branch (an old/edge archive) would otherwise
		// resolve to worktreeDir itself, fail the strict-inside guard below, and
		// block a restore the title-based path could still complete — so fall back
		// to the sanitized session name as the leaf. A freshly created session
		// always has a branch, so this fallback only ever engages on restore.
		//
		// The branch-derived leaf is collapsed into a SINGLE path component
		// (subdirectoryLeafForBranch replaces "/" with "-"). Branch names keep
		// "/" (the default branch_prefix ends in "/"), and a raw "/"-bearing leaf
		// joined under the SHARED {AF_HOME}/worktrees root can place one repo's
		// worktree inside another's directory, so the outer session's
		// Cleanup()/ArchiveWorktree() recursively deletes or relocates the inner
		// — silent, unrecoverable data loss. A single-component leaf can never be
		// an ancestor or descendant of another, so no worktree can nest. The
		// collision suffix (-N) still disambiguates distinct branches that
		// compress to the same leaf.
		leaf := branchName
		if strings.TrimSpace(leaf) != "" {
			leaf = subdirectoryLeafForBranch(leaf)
		} else {
			// The fallback leaf is a standalone component (no repo-name prefix),
			// so bound it against NAME_MAX on its own. Branch-derived leaves are
			// bounded by subdirectoryLeafForBranch.
			leaf = DerivedWorktreeSubdirectoryTitleSegment(sessionName)
			if leaf == "" {
				leaf = "session"
			}
		}
		basePath = filepath.Join(worktreeDir, leaf)
	} else {
		// Sibling mode: {repoParent}/{repoName}-{sessionName}. The directory name is
		// the JOINED "<repoName>-<segment>" component — and git derives the
		// .git/worktrees/<id> admin dir from its basename — so both must fit
		// NAME_MAX. Budget the segment against the ACTUAL repo-name prefix here at
		// the join site; a fixed cap on the segment alone silently overruns once the
		// repo name is long (#2528).
		repoBase := filepath.Base(repoRoot)
		segment := DerivedWorktreePathTitleSegment(repoRoot, sessionName)
		if segment == "" {
			segment = boundWorktreeComponent(repoBase, "session")
		}
		basePath = filepath.Join(worktreeDir, repoBase+"-"+segment)
	}

	// Ensure the worktree path is strictly nested inside worktreeDir. We use
	// IsStrictlyInside instead of a HasPrefix check so the validation is correct
	// when worktreeDir is the filesystem root ("/"): the naive prefix check
	// produces "//" and rejects every valid child path. See #461.
	absBase, _ := filepath.Abs(basePath)
	absDir, _ := filepath.Abs(worktreeDir)
	if !pathutil.IsStrictlyInside(absBase, absDir) {
		return "", fmt.Errorf("invalid session name %q: would place worktree outside %s", sessionName, worktreeDir)
	}
	return basePath, nil
}

// subdirectoryLeafForBranch compresses a branch name into a single filesystem
// path component for use as the subdirectory-mode worktree leaf. Branch names
// keep "/" (the default branch_prefix ends in "/", so refs look like
// "<user>/<title>"), and a raw "/"-bearing leaf joined under the shared
// {AF_HOME}/worktrees root can place one repo's worktree inside another's
// directory — the outer session's Cleanup()/ArchiveWorktree() then recursively
// deletes or relocates the inner, silent, unrecoverable data loss (the
// 02d8598 regression, which removed the randomizing hex suffix that had made
// such nesting practically unreachable).
//
// Replacing "/" with "-" collapses the branch into one component, mirroring
// what the no-branch title-derived fallback leaf already does
// (worktreePathTitleSegment strips "/") and what sibling mode's segment does,
// so no worktree can be an ancestor or descendant of another under the shared
// root. The collision suffix (-N) in firstFreeWorktreePath still disambiguates
// distinct branches that compress to the same leaf (e.g. "user/release" and
// "user-release" both -> "user-release", the second gets "-2").
//
// The leaf is bounded against NAME_MAX with the collision-suffix reserve so the
// directory name and the .git/worktrees/<id> admin dir git derives from its
// basename both fit (#2528).
func subdirectoryLeafForBranch(branchName string) string {
	leaf := strings.ReplaceAll(branchName, "/", "-")
	leaf = strings.Trim(leaf, "-")
	leaf = boundWorktreeComponent("", leaf)
	if leaf == "" {
		leaf = "session"
	}
	return leaf
}

// rejectNestedWorktreePlacement refuses a candidate worktree path whose ancestor
// directory is itself a registered worktree. Under worktree_root=subdirectory
// every repository shares one root, and a leaf that spans multiple path
// components (a branch name with "/") can place one session's worktree inside
// another repo's; the outer session's Cleanup()/ArchiveWorktree() then
// recursively deletes or relocates the inner — silent data loss. subdirectory-
// LeafForBranch already collapses a branch name into a single component so
// nesting cannot arise on the placement it derives, but this walk is the
// symmetric guard that also refuses any future reintroduction: it walks each
// intermediate ancestor between worktreeDir and the candidate, and refuses if
// one holds a worktree's `.git` pointer file. A single-component leaf has no
// intermediate ancestors, so the common case walks nothing.
//
// BoundedLstat keeps the walk bounded like every other placement-time
// filesystem probe (#1917): a stalled NFS/FUSE mount surfaces as a deadline
// rather than wedging create/restore.
func rejectNestedWorktreePlacement(basePath, worktreeDir string) error {
	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return fmt.Errorf("cannot resolve worktree placement %s: %w", basePath, err)
	}
	absDir, err := filepath.Abs(worktreeDir)
	if err != nil {
		return fmt.Errorf("cannot resolve worktree root %s: %w", worktreeDir, err)
	}
	rel, err := filepath.Rel(absDir, absBase)
	if err != nil {
		return nil // Unrelated paths cannot nest; the strict-inside guard covers containment.
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == "" || rel == ".." || strings.HasPrefix(rel, ".."+"/") {
		return nil // basePath is the root or escapes it; no ancestors to walk.
	}
	parts := strings.Split(rel, "/")
	// Walk every intermediate directory between the root and the leaf, excluding
	// the root itself and the candidate leaf. A single-component leaf has none.
	ancestor := absDir
	for i := 0; i < len(parts)-1; i++ {
		ancestor = filepath.Join(ancestor, parts[i])
		_, lerr := BoundedLstat(filepath.Join(ancestor, ".git"))
		if lerr == nil {
			// A `.git` entry at an ancestor means it is itself a registered
			// worktree (or a repository root). Placing this session's worktree
			// beneath it risks wholesale deletion/relocation on the ancestor's
			// Cleanup/Archive — the exact silent data loss this guard exists to
			// prevent.
			return fmt.Errorf(
				"refusing worktree placement %s: ancestor %s is a registered worktree, "+
					"and nesting one session's worktree inside another's risks silent data loss "+
					"on the outer session's cleanup or archive",
				basePath, ancestor,
			)
		}
		if !os.IsNotExist(lerr) {
			return fmt.Errorf("cannot check ancestor %s for a nested worktree: %w", ancestor, lerr)
		}
	}
	return nil
}

// DerivedWorktreePathTitleSegment returns the user-title-derived part of the
// default sibling worktree directory name, after the same sanitizing and
// repo-name-dependent length bound used by resolveWorktreePlacement. It returns
// empty when the title contributes no safe bytes: in that case placement uses
// the fixed, AF-authored "session" fallback, which is not a representation of
// the user's title.
func DerivedWorktreePathTitleSegment(repoRoot, title string) string {
	segment := worktreePathTitleSegment(title)
	if segment == "" {
		return ""
	}
	return boundWorktreeComponent(filepath.Base(repoRoot), segment)
}

// DerivedWorktreeSubdirectoryTitleSegment returns the user-title-derived leaf
// used when a legacy subdirectory-mode restore has no persisted branch. The
// component has no repo-name prefix, so it receives the standalone NAME_MAX
// bound. An empty result means placement uses AF's fixed "session" fallback.
func DerivedWorktreeSubdirectoryTitleSegment(title string) string {
	segment := worktreePathTitleSegment(title)
	if segment == "" {
		return ""
	}
	return boundWorktreeComponent("", segment)
}

const (
	// nameMax is the Linux per-component filesystem limit (NAME_MAX). A worktree
	// directory name — and the .git/worktrees/<id> admin dir git derives from its
	// basename — must both satisfy it, or `git worktree add` fails ENAMETOOLONG for
	// a long title (#2528).
	nameMax = 255
	// worktreeCollisionSuffixReserve leaves room within nameMax for
	// firstFreeWorktreePath's "-N" collision suffix, which extends the SAME
	// directory component when the base path is already occupied.
	worktreeCollisionSuffixReserve = 16
)

// boundWorktreeComponent trims segment so the worktree directory component stays
// within NAME_MAX with room for the collision suffix. In sibling mode the
// component is "<repoBase>-<segment>", so the segment's allowance is derived from
// the actual repo-name prefix — the budgeting a fixed per-segment cap got wrong by
// ignoring that prefix entirely (#2528). Pass repoBase "" for a standalone
// component (the subdirectory-mode fallback leaf).
//
// repoBase is itself a real directory name and therefore already <= NAME_MAX; when
// it is long enough to crowd the segment out, the segment collapses to a one-byte
// floor and the collision suffix still disambiguates. segment is ASCII
// (worktreePathTitleSegment), so a byte truncation is rune-safe.
func boundWorktreeComponent(repoBase, segment string) string {
	allow := nameMax - worktreeCollisionSuffixReserve
	if repoBase != "" {
		allow -= len(repoBase) + len("-")
	}
	if allow < 1 {
		allow = 1
	}
	if len(segment) <= allow {
		return segment
	}
	segment = strings.Trim(segment[:allow], "-.")
	if segment == "" {
		// Never return empty: it would collapse "<repoBase>-<segment>" to a trailing
		// separator (and a standalone leaf to nothing).
		segment = "s"
	}
	return segment
}

// firstFreeWorktreePath returns basePath, or basePath with the lowest "-N"
// (N>=2) suffix that does not yet exist on disk — the collision discipline both
// worktree creation and archive restore use so a session never clobbers an
// occupied path.
//
// Lstat, not Stat: any existing entry occupies the path, a dangling symlink
// included (#8082). Stat follows a final link and reads a dangling one as
// absent, which handed Setup a path that `git worktree remove -f` resolves
// through the link onto whatever worktree its target names.
//
// BoundedLstat, not os.Lstat: this collision loop runs on create and
// restore placement, and a bare os.Lstat on a stalled NFS/FUSE/sshfs mount
// blocks forever — for restore, wedging the row in its optimistic Restoring
// state under the daemon's per-session guard; for create, hanging the
// launch (#1917). BoundedLstat surfaces the stall as an ordinary error
// wrapping context.DeadlineExceeded instead.
//
// Ordinary is all it is: the loop runs outside relocateWorktreeTo, so the
// deadline never reaches noteDeadline — it does not latch
// markRelocationStalled and does not join ErrRelocateStateUnknown. Create
// fails with it before any branch, worktree directory or session row
// exists; restore reports a plain path failure with nothing moved.
func firstFreeWorktreePath(basePath string) (string, error) {
	p := basePath
	for i := 2; ; i++ {
		_, err := BoundedLstat(p)
		if os.IsNotExist(err) {
			return p, nil
		}
		if err != nil {
			return "", fmt.Errorf("cannot check worktree path %q: %w", p, err)
		}
		p = fmt.Sprintf("%s-%d", basePath, i)
	}
}
