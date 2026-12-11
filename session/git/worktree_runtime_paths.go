package git

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/runtimetoken"
)

// RuntimeSessionRootName is the directory, relative to the sandbox user's
// home, under which a provision mktemp's each per-session dir — the dir that
// holds af's runtime files for the session: the agent-server binary and its
// token, af-callback.env's callback token, the runtime identity, synced
// account state. The ssh/hook runtime names its default session root from it.
const RuntimeSessionRootName = ".af-sessions"

// RuntimeBinDirName is the shared per-host agent-server binary cache, a
// sibling of RuntimeSessionRootName under the same home.
const RuntimeBinDirName = ".af-bin"

// seedRuntimeRoots lists the host directories af itself writes at runtime —
// never session work. A seeded workspace whose worktree CONTAINS one of them
// (a home-directory or dotfiles checkout) would otherwise have archive's
// `add -Af` sweep stage them, publishing af's own callback tokens to origin
// (#8332). The adopt declines such a seed; this list is the archive-side
// belt for whatever slips past that check.
//
// The fixed names under $HOME cover the default layout. The agent-server's
// own session dir (the dir beside its provisioned binary) and that dir's
// parent — the session root, which a host's workspace_root may move off
// $HOME — are added only when the dir carries the provisioned token file:
// that file is what proves the binary was staged by a provision rather than
// installed by hand, where its dir would be an ordinary user directory.
func seedRuntimeRoots() []string {
	var roots []string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots,
			filepath.Join(home, RuntimeSessionRootName),
			filepath.Join(home, RuntimeBinDirName))
	}
	if dir, err := runtimetoken.SessionDir(); err == nil && dir != "" {
		if _, err := os.Lstat(filepath.Join(dir, runtimetoken.TokenFileName)); err == nil {
			roots = append(roots, dir, filepath.Dir(dir))
		}
	}
	return roots
}

// physicalPath resolves p's symlinks, so a root spelled through a symlinked
// $HOME compares against the worktree's physical path. A path that does not
// exist yet (a runtime dir af has not created) resolves its nearest existing
// ancestor and keeps the missing tail as spelled.
func physicalPath(p string) string {
	p = filepath.Clean(p)
	tail := ""
	for {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, tail)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return filepath.Join(p, tail)
		}
		tail = filepath.Join(filepath.Base(p), tail)
		p = parent
	}
}

// seedRuntimeExcludes returns the af runtime roots that lie STRICTLY inside
// worktree, each as a slash-separated path relative to it. A root that equals
// or contains the worktree is not an exclusion — it is a seed the adopt
// declines (the session root's own containment), and excluding "." would
// drop the whole snapshot. Duplicates collapse.
func seedRuntimeExcludes(worktree string, roots []string) []string {
	wt := physicalPath(worktree)
	seen := map[string]bool{}
	var rels []string
	for _, root := range roots {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		rel, err := filepath.Rel(wt, physicalPath(root))
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		rel = filepath.ToSlash(rel)
		if !seen[rel] {
			seen[rel] = true
			rels = append(rels, rel)
		}
	}
	return rels
}

// seedRuntimeAddArgs is the seeded archive's staging command: `add -Af` over
// the whole worktree, minus every af runtime root inside it. The exclusions
// are literal (a root's name is a filename, not a glob) and the positive
// pathspec is the top of the worktree, so the sweep still covers everything
// else exactly as a bare `add -Af` would.
func seedRuntimeAddArgs(excludes []string) []string {
	args := []string{"add", "-Af"}
	if len(excludes) == 0 {
		return args
	}
	args = append(args, "--", ":(top)")
	for _, rel := range excludes {
		args = append(args, ":(exclude,top,literal)"+rel)
	}
	return args
}
