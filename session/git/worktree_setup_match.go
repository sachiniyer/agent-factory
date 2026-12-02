package git

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
)

// Which registrations `git worktree remove -f <path>` can land on (#8082).
//
// git picks the registration itself (find_worktree in git's worktree.c), and
// it does not compare the way a lexical listing scan does:
//
//  1. Suffix: a registration whose listed path ends with the argument at a
//     directory boundary. With an absolute argument that is the listed path
//     itself. It wins when exactly one registration matches.
//  2. Otherwise realpath: the first registration whose fully resolved path
//     equals the argument's fully resolved path. A registration whose own
//     path is a symlink onto the argument's directory matches here (S2).
//
// Both compare with fspathcmp: strcmp, or strcasecmp when core.ignorecase is
// true, so on a case-sensitive filesystem `remove -f repo-A-B` removes a
// registration at repo-a-b (S1).
//
// setupRemovalMatches over-approximates that choice: it returns every
// registration either rule could pick, whichever of them git would reach
// first. A caller that requires all of them to be this create's own therefore
// holds whatever git picks. Where the answer cannot be determined — a path
// that does not resolve, an unreadable core.ignorecase — it returns an error,
// and the caller refuses.

// setupRemovalMatches returns every registration in porcelain that git could
// select for `git worktree remove -f selected`. The resolutions are bounded
// (fsprobe), and none of their errors is dropped: a resolution that did not
// happen cannot rule a registration out (S5). A deadline stays in the chain.
func setupRemovalMatches(porcelain, selected string, ignoreCase bool) ([]WorktreeBranchBinding, error) {
	registrations, err := parseWorktreeBranchBindings(porcelain)
	if err != nil {
		return nil, err
	}
	target, err := fsprobe.ResolveForCompare(selected)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %s the way git will: %w", selected, err)
	}
	var matches []WorktreeBranchBinding
	for _, registration := range registrations {
		if gitSuffixMatches(registration.Path, selected, ignoreCase) {
			matches = append(matches, registration)
			continue
		}
		resolved, err := fsprobe.ResolveForCompare(registration.Path)
		if err != nil {
			return nil, fmt.Errorf(
				"cannot resolve registered worktree %s, so cannot rule out that git's removal of %s lands on it: %w",
				registration.Path, selected, err)
		}
		if gitPathsMayEqual(resolved, target, ignoreCase) {
			matches = append(matches, registration)
		}
	}
	return matches, nil
}

// gitSelectsOnlyBySuffix reports whether `git worktree remove -f
// registration.Path` can select no registration but this one: its own
// spelling is a suffix match for itself, so git's suffix rule selects it
// whenever no other registration matches too. Removing a proven registration
// by that spelling keeps a link planted at the selected path afterwards from
// re-aiming the removal: git validates the registration's own .git
// back-pointer before deleting anything, and a swapped-in directory fails it
// (S3).
func gitSelectsOnlyBySuffix(porcelain string, registration WorktreeBranchBinding, ignoreCase bool) (bool, error) {
	registrations, err := parseWorktreeBranchBindings(porcelain)
	if err != nil {
		return false, err
	}
	matches := 0
	for _, other := range registrations {
		if gitSuffixMatches(other.Path, registration.Path, ignoreCase) {
			matches++
		}
	}
	return matches == 1, nil
}

// gitSuffixMatches is find_worktree_by_suffix's test for one registration:
// arg must end listed at a directory boundary, compared by fspathcmp.
func gitSuffixMatches(listed, arg string, ignoreCase bool) bool {
	if arg == "" {
		return false
	}
	start := len(listed) - len(arg)
	if start < 0 || (start > 0 && listed[start-1] != '/') {
		return false
	}
	return gitPathsMayEqual(listed[start:], arg, ignoreCase)
}

// gitPathsMayEqual reports whether git's fspathcmp calls a and b equal:
// strcmp, or strcasecmp under core.ignorecase. af runs every setup git
// command with LC_ALL=C (gitCommandEnvironment), and strcasecmp in the C
// locale folds the ASCII letters A-Z and nothing else.
func gitPathsMayEqual(a, b string, ignoreCase bool) bool {
	if !ignoreCase {
		return a == b
	}
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

func asciiLower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// setupGitIgnoresCase reads core.ignorecase the way the following `git
// worktree remove` will: same repository, same scoped environment. Unset is
// git's default, false. Any answer other than true, false or a silent exit 1
// (unset) is an error: git's own matching cannot be predicted without it.
func (g *GitWorktree) setupGitIgnoresCase() (bool, error) {
	out, err := g.runGitLocalCommand(g.repoPath, "config", "--bool", "--get", "core.ignorecase")
	if err == nil {
		switch strings.TrimSpace(out) {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return false, fmt.Errorf("git config --bool --get core.ignorecase answered %q", strings.TrimSpace(out))
	}
	var exitErr *exec.ExitError
	if !errors.Is(err, context.DeadlineExceeded) && errors.As(err, &exitErr) &&
		exitErr.ExitCode() == 1 && len(exitErr.Stderr) == 0 {
		return false, nil
	}
	return false, err
}
