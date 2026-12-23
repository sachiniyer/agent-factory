package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/printsafety"
	"github.com/sachiniyer/agent-factory/move"
)

// MoveBackBeyond is what a sandbox's repository holds outside the session's
// checkout, which a move back does not bring and the sandbox's deletion would
// destroy (#8656): every other worktree's changed, untracked and ignored files
// (the clone's own directory included), commits that neither the session's
// HEAD nor a remote-tracking ref contains, the local branches that hold them,
// and submodules with commits of their own that are not pushed. A move back
// refuses on any of it.
//
// It is measured with a move back's ignored list (IncludeIgnored), and its
// presence on WorkspaceFacts is the marker that it was: an agent-server that
// predates it leaves it out, which refuses the move rather than reading as
// "nothing there".
type MoveBackBeyond struct {
	// Worktrees are the other worktrees that hold something, each with what.
	Worktrees []BeyondWorktree `json:"worktrees,omitempty"`
	// Commits counts the distinct commits reachable from a local branch, a tag
	// or any worktree's HEAD that the session's HEAD and every remote-tracking
	// ref lack.
	Commits int `json:"commits,omitempty"`
	// Branches are the local branches other than the session's that hold such
	// commits, checked out or not.
	Branches []string `json:"branches,omitempty"`
	// Submodules are submodules, in any worktree, with commits no remote of
	// theirs holds: "<worktree path>: <submodule path>".
	Submodules []string `json:"submodules,omitempty"`
	// Unreadable names each thing af could not read, or could not read
	// fully, so it cannot say what it holds: a worktree registered whose
	// directory is gone, a locked one, a git read that failed.
	Unreadable []string `json:"unreadable,omitempty"`
}

// BeyondWorktree is one worktree other than the session's checkout and what
// it holds that a move back would lose.
type BeyondWorktree struct {
	Path string `json:"path"`
	// Branch is its checked-out branch, "" when detached.
	Branch string `json:"branch,omitempty"`
	// Commits counts commits its HEAD holds that the session's HEAD and every
	// remote-tracking ref lack.
	Commits int `json:"commits,omitempty"`
	// Changed lists its tracked changes and untracked files.
	Changed []string `json:"changed,omitempty"`
	// Ignored lists its ignored files, a wholly ignored directory as one entry.
	Ignored []string `json:"ignored,omitempty"`
}

// measureMoveBackBeyond measures, from the session's linked checkout, what the
// rest of its repository holds. The session's own checkout is what the move
// carries, so it is left out except for its submodules, whose commits the
// snapshot cannot carry either.
func measureMoveBackBeyond(checkout string) *MoveBackBeyond {
	b := &MoveBackBeyond{}
	unreadable := func(format string, args ...any) {
		b.Unreadable = append(b.Unreadable, fmt.Sprintf(format, args...))
	}
	if st, err := os.Stat(checkout); checkout == "" || err != nil || !st.IsDir() {
		unreadable("the session's checkout %s", checkout)
		return b
	}
	head, err := runWorkspaceGit(checkout, "rev-parse", "--verify", "HEAD")
	if err != nil {
		unreadable("the session's HEAD")
		return b
	}
	sessionHead := strings.TrimSpace(string(head))
	m := repoMeasure{dir: checkout, facts: &WorkspaceFacts{}}
	trees, ok := m.worktrees()
	if !ok {
		unreadable("the repository's worktree list")
		return b
	}
	self := resolvedPath(checkout)
	sessionBranch := ""
	registered := make([]string, 0, len(trees))
	for _, t := range trees {
		registered = append(registered, resolvedPath(t.path))
	}
	var heads []string
	for _, t := range trees {
		if t.head != "" && strings.Trim(t.head, "0") != "" {
			heads = append(heads, t.head)
		}
		if resolvedPath(t.path) == self {
			sessionBranch = t.branch
			b.measureSubmodules(t.path)
			continue
		}
		switch {
		case t.gone:
			unreadable("the worktree %s, registered but its directory is gone (git worktree prune removes the registration)", t.path)
			continue
		case t.locked:
			unreadable("the worktree %s, which is locked (git worktree lock)", t.path)
			continue
		}
		w, ok := measureBeyondWorktree(t, sessionHead, registered)
		if !ok {
			unreadable("the worktree %s", t.path)
		}
		if w.Commits > 0 || len(w.Changed) > 0 || len(w.Ignored) > 0 {
			b.Worktrees = append(b.Worktrees, w)
		}
		b.measureSubmodules(t.path)
	}
	args := append([]string{"rev-list", "--branches", "--tags"}, heads...)
	if out, err := runWorkspaceGit(checkout, append(args, "--not", sessionHead, "--remotes")...); err != nil {
		unreadable("the repository's commits")
	} else {
		b.Commits = countLines(out)
	}
	refs, err := runWorkspaceGit(checkout, "for-each-ref", "--format=%(refname:short)", "refs/heads")
	if err != nil {
		unreadable("the repository's branches")
		return b
	}
	for _, name := range strings.Fields(string(refs)) {
		if name == sessionBranch {
			continue
		}
		out, err := runWorkspaceGit(checkout, "rev-list", "-n1", "refs/heads/"+name, "--not", sessionHead, "--remotes")
		switch {
		case err != nil:
			unreadable("the branch %s", name)
		case strings.TrimSpace(string(out)) != "":
			b.Branches = append(b.Branches, name)
		}
	}
	return b
}

// measureBeyondWorktree reads what one other worktree holds. A path that is
// itself, or contains, a registered worktree is that worktree's, not this
// one's: a checkout nested inside the clone's directory shows there as an
// untracked directory. ok is false when a read failed.
func measureBeyondWorktree(t linkedWorktree, sessionHead string, registered []string) (BeyondWorktree, bool) {
	w := BeyondWorktree{Path: t.path, Branch: t.branch}
	ok := true
	root := resolvedPath(t.path)
	foreign := func(rel string) bool {
		abs := filepath.Join(root, strings.TrimSuffix(rel, "/"))
		for _, r := range registered {
			if r != root && (r == abs || strings.HasPrefix(r, abs+string(filepath.Separator))) {
				return true
			}
		}
		return false
	}
	if out, err := runWorkspaceGit(t.path, "status", "--porcelain", "-z", "--untracked-files=normal"); err != nil {
		ok = false
	} else {
		w.Changed = porcelainPaths(string(out), foreign)
	}
	if ignored, err := move.IgnoredPaths(context.Background(), t.path); err != nil {
		ok = false
	} else {
		w.Ignored = slices.DeleteFunc(ignored, foreign)
	}
	if t.head != "" && strings.Trim(t.head, "0") != "" {
		if out, err := runWorkspaceGit(t.path, "rev-list", t.head, "--not", sessionHead, "--remotes"); err != nil {
			ok = false
		} else {
			w.Commits = countLines(out)
		}
	}
	return w, ok
}

// porcelainPaths reads `git status --porcelain -z`: "XY path", and for a rename
// or copy the original path as the next field, which is not listed again.
func porcelainPaths(out string, skip func(string) bool) []string {
	var paths []string
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		if f[0] == 'R' || f[0] == 'C' {
			i++ // the original path
		}
		if p := f[3:]; !skip(p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// measureSubmodules notes each initialized submodule of the worktree at dir
// whose HEAD holds commits no remote-tracking ref of its own contains.
func (b *MoveBackBeyond) measureSubmodules(dir string) {
	out, err := runWorkspaceGit(dir, "submodule", "foreach", "--quiet", "--recursive",
		`printf '%s %s\n' "$(git rev-list -n1 HEAD --not --remotes)" "$displaypath"`)
	if err != nil {
		b.Unreadable = append(b.Unreadable, fmt.Sprintf("the submodules of %s", dir))
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		sha, path, found := strings.Cut(line, " ")
		if found && sha != "" {
			b.Submodules = append(b.Submodules, dir+": "+path)
		}
	}
}

// resolvedPath is path with its symlinks resolved, or cleaned when it cannot be.
func resolvedPath(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return filepath.Clean(path)
}

// moveBackBeyondRefusals is why what b names refuses a move back, one reason
// per kind, every sandbox-chosen name made safe to print.
func moveBackBeyondRefusals(b *MoveBackBeyond) []string {
	if b == nil {
		return []string{"the sandbox's af cannot say what it holds outside the session's checkout, which the move would delete; upgrade the sandbox's af and move again"}
	}
	var why []string
	if len(b.Unreadable) > 0 {
		why = append(why, fmt.Sprintf("af could not read %s in the sandbox, so it cannot say what the move would delete there", MoveSafeList(b.Unreadable)))
	}
	for _, w := range b.Worktrees {
		var held []string
		if w.Commits > 0 {
			held = append(held, fmt.Sprintf("%d commit(s) neither on the session's branch nor pushed", w.Commits))
		}
		if len(w.Changed) > 0 {
			held = append(held, "changed or untracked files: "+MoveSafeList(w.Changed))
		}
		if len(w.Ignored) > 0 {
			held = append(held, "ignored files: "+MoveSafeList(w.Ignored))
		}
		on := ""
		if w.Branch != "" {
			on = " (on " + printsafety.Field(w.Branch) + ")"
		}
		why = append(why, fmt.Sprintf("the sandbox's worktree %s%s holds %s, which do not move and would be deleted; deal with them there first",
			printsafety.Field(w.Path), on, strings.Join(held, "; ")))
	}
	if b.Commits > 0 {
		where := ""
		if len(b.Branches) > 0 {
			where = fmt.Sprintf(", on the branch(es) %s", MoveSafeList(b.Branches))
		}
		why = append(why, fmt.Sprintf("the sandbox holds %d commit(s) neither on the session's branch nor pushed%s, which do not move and would be deleted; push them first", b.Commits, where))
	} else if len(b.Branches) > 0 {
		why = append(why, fmt.Sprintf("the sandbox's branch(es) %s hold commits neither on the session's branch nor pushed; push them first", MoveSafeList(b.Branches)))
	}
	if len(b.Submodules) > 0 {
		why = append(why, fmt.Sprintf("submodule(s) %s hold commits no remote has, which do not move; push them first", MoveSafeList(b.Submodules)))
	}
	return why
}
