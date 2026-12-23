package pushcred

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// GHProgramName is the executable name LookGH resolves.
const GHProgramName = "gh"

// ErrGHNotFound means no absolute PATH entry holds an executable named gh.
var ErrGHNotFound = errors.New("gh is not installed in any absolute PATH directory")

// LookGH finds the gh executable on pathList the way af attributes an agent's
// executable (session.RequireAttributedAccountProgram): only ABSOLUTE PATH
// entries are searched, so an empty entry or a relative one (".", "bin", a
// repository's own tools directory) can never make the caller run a gh its
// working directory chose. Directories named in skip are passed over too, which
// is how the in-sandbox gh shim avoids resolving to itself. The result is the
// first regular file named gh that this process may execute.
//
// exec.LookPath is deliberately not used: it searches relative PATH entries
// (refusing only the implicit current directory), and the daemon's and a
// pane's PATH are both inputs af does not control.
func LookGH(pathList string, skip ...string) (string, error) {
	skipped := make(map[string]bool, len(skip))
	for _, dir := range skip {
		if dir != "" {
			skipped[filepath.Clean(dir)] = true
			skipped[resolvedDir(dir)] = true
		}
	}
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		dir = filepath.Clean(dir)
		// The comparison must hold for a PATH entry that only LINKS to a
		// skipped directory: a colon-bearing session dir puts a colon-free
		// symlink to itself on the pane PATH (session.ensurePanePathDir), and a
		// lexical match alone would let the shim resolve to itself.
		if skipped[dir] || skipped[resolvedDir(dir)] {
			continue
		}
		candidate := filepath.Join(dir, GHProgramName)
		if ExecutableFile(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w (relative PATH entries are never searched)", ErrGHNotFound)
}

// resolvedDir is dir's physical spelling — what LookGH's skip comparison needs
// for a PATH entry that is a symlink to a skipped directory. dir itself when
// the resolution fails (a directory that does not exist cannot hold a gh
// anyway).
func resolvedDir(dir string) string {
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Clean(resolved)
	}
	return dir
}

// ExecutableFile reports whether path is a regular file (symlinks followed)
// this process may execute, judged with the effective ids as execve would.
func ExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return unix.Faccessat(unix.AT_FDCWD, path, unix.X_OK, unix.AT_EACCESS) == nil
}
