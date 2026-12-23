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
	// git can list a wholly ignored directory and a file in it both
	// (node_modules/ and node_modules/x.log): keep the directory only. Sorted,
	// what a directory covers follows it ('/' sorts after '-' and '.').
	kept, dir := paths[:0], ""
	for _, p := range paths {
		if dir != "" && strings.HasPrefix(p, dir) {
			continue
		}
		kept = append(kept, p)
		if strings.HasSuffix(p, "/") {
			dir = p
		}
	}
	return kept, nil
}
