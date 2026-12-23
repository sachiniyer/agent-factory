package move

import (
	"context"
	"sort"
	"strings"
)

// IgnoredPaths lists the ignored, untracked paths in the worktree (#8656): what
// a snapshot does not carry, so a move that would leave them behind can name
// them. A directory whose whole content is ignored is one entry ending in "/"
// (git's --directory), so node_modules cannot bury a .env. It reads the tree as
// it is now; called again after the agent stopped, it sees what was written
// since. Paths are relative to the worktree root, sorted.
func IgnoredPaths(ctx context.Context, worktree string) ([]string, error) {
	out, err := gitRaw(ctx, worktree, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths, nil
}
