package daemon

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/sachiniyer/agent-factory/internal/pathutil"
)

// The on-disk shape vocabulary the absent-root belonging probe resolves: what
// a repository identity root's .git entry says the root is (a common dir, a
// plain directory, or unproven), how a .git file or symlink resolves to that
// common dir the way git resolves it, and whether a sweep child can hold a
// marker directory at all. Everything below is a pure filesystem predicate —
// nothing here knows a registry row, a Manager, or which verdict the caller
// is building.

// childResolvesToDir answers the one question the one-level-down sweep
// needs from a child entry: does it resolve to a DIRECTORY, so a bare clone
// could live under its name? The dirent byte alone is not that answer —
// os.ReadDir reports a symlink-to-directory child as IsDir()==false
// (#7989's hazard), and a filesystem that cannot type its dirents reports
// nothing at all — so a child earns its exemption only on positive evidence
// that it cannot hold the marker:
//
//   - a directory — dirent-typed, a link's target, or Lstat-confirmed —
//     stays a sweep candidate, and childPlainDir's own probes (which follow
//     intermediate symlinks) classify what it is;
//   - an entry that resolves to an EXISTING non-directory — a regular file,
//     a link to a file such as AGENTS.md -> CLAUDE.md, a pipe, a socket — is
//     determinately not a clone and is exempt, the verdict the
//     non-symlink-aware sweep already gave every non-directory;
//   - an entry af cannot answer — an indirection whose target does not
//     resolve (a dangling link, a loop, a path through a non-directory) or
//     an entry that cannot be inspected at all — returns the failure: an
//     unanswerable child is UNPROVEN, never exempted, because its
//     unresolvable target could be the clone that holds the row's marker
//     (the file's own rule, applied where the marker could sit behind a
//     link to an unmounted volume).
func childResolvesToDir(child fs.DirEntry, path string) (bool, error) {
	typ := child.Type()
	switch {
	case typ.IsDir():
		return true, nil
	case typ&fs.ModeSymlink != 0:
		// A symlink: the answer belongs to the target, resolved below.
	case typ != 0:
		// A typed non-directory — pipe, socket, device, irregular — can
		// never hold a marker directory.
		return false, nil
	default:
		// No dirent type: a regular file, or an entry the filesystem could
		// not type at all. Only the entry's own Lstat is positive evidence.
		info, err := child.Info()
		if err != nil {
			return false, fmt.Errorf("the entry could not be inspected: %w", err)
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			return info.IsDir(), nil
		}
		// An untyped dirent that proves to be a link resolves below.
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("the symlink could not be resolved: %w", err)
	}
	return info.IsDir(), nil
}

// childPlainDir reports whether a directory is DETERMINATELY not a
// repository: every shape probe — the .git entry and the bare-metadata
// triplet — answered "absent", not "unreadable". Any answer that failed
// leaves the child in the sweep, where its marker directory's own read
// decides.
func childPlainDir(dir string) bool {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil || !errors.Is(err, os.ErrNotExist) {
		return false
	}
	for _, name := range []string{"HEAD", "objects", "refs"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil || !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// identityRootShape is what an identity root's .git entry says the root is:
// a repository whose common directory could be named (shapeCommonDir), not a
// repository at all (shapePlain — sweep it and its children for marker
// directories), or a repository af cannot describe (shapeUnproven — never
// cleared, because a gitfile that does not resolve to an existing git-shaped
// common directory could still be the row's clone).
type identityRootShape int

const (
	shapeCommonDir identityRootShape = iota
	shapePlain
	shapeUnproven
)

// identityRootCommonDir locates the common directory an identity root's
// marker would live in, or classifies the root as plain (sweep it for marker
// dirs) or unproven (a repository whose metadata af cannot describe). The
// .git entry is read, never the worktree records inside the common directory
// itself.
func identityRootCommonDir(root string) (commonDir string, shape identityRootShape, reason string) {
	dotgit := filepath.Join(root, ".git")
	resolved := dotgit
	lst, lerr := os.Lstat(dotgit)
	switch {
	case lerr == nil && lst.Mode()&os.ModeSymlink != 0:
		// A .git symlink — to the metadata directory OR to a gitdir
		// redirect file — is a layout git accepts (#3278 review): resolve it
		// before classifying, or a metadata DIRECTORY reads as a redirect
		// file and the repository reports undescribable.
		r, evalErr := filepath.EvalSymlinks(dotgit)
		if evalErr != nil {
			return "", shapeUnproven, "the .git symlink could not be resolved: " + evalErr.Error()
		}
		resolved = r
	case lerr != nil && !errors.Is(lerr, os.ErrNotExist):
		return "", shapeUnproven, "the .git entry could not be inspected: " + lerr.Error()
	}
	info, err := os.Stat(resolved)
	switch {
	case err == nil && info.IsDir():
		return resolved, shapeCommonDir, ""
	case err == nil:
		if common, ok := gitfileCommonDir(resolved); ok {
			return common, shapeCommonDir, ""
		}
		// A .git file that does not resolve to an existing git-shaped
		// common directory is a repository af cannot describe — unproven,
		// never cleared: its real common dir could still hold the row's
		// marker where the sweep cannot see it (#7914 review).
		return "", shapeUnproven, "the .git file could not be resolved to a common directory that exists and is git-shaped"
	case errors.Is(err, os.ErrNotExist):
		if lerr == nil {
			// The entry was there a moment ago — it changed mid-probe.
			return "", shapeUnproven, "the .git entry changed while it was being inspected"
		}
		if identityRootBareShaped(root) {
			return root, shapeCommonDir, ""
		}
		return "", shapePlain, ""
	default:
		return "", shapeUnproven, "the .git entry could not be inspected: " + err.Error()
	}
}

// gitfileCommonDir resolves a .git file to the repository's real common
// directory the way git does — the same file `git rev-parse
// --git-common-dir` reads, durable under af's housekeeping (nothing in af
// rewrites a checkout's own pointer). The pointer names the per-worktree
// GITDIR; a linked worktree's gitdir then redirects through its `commondir`
// file, while every other gitdir (a submodule's module dir, a
// --separate-git-dir metadata tree) IS the common directory. The resolved
// directory counts only when it exists and is git-shaped: an answer that
// cannot be verified is no answer at all, so a moved, dangling or
// whitespace-truncated target never reads as a clone that holds no markers
// (#7914 review: clearing on an unverified resolution is a fail-open).
func gitfileCommonDir(dotgit string) (string, bool) {
	gitdir, ok := readGitdirPointer(dotgit)
	if !ok {
		return "", false
	}
	common := gitdir
	if cd, err := readGitPointerLine(filepath.Join(gitdir, "commondir")); err == nil {
		if filepath.IsAbs(cd) {
			common = filepath.Clean(cd)
		} else {
			// The same relative rule as the .git pointer: the commondir
			// resolves against the kernel spelling of the gitdir holding it
			// (#8003 F2); an unresolvable gitdir means no verifiable common
			// dir — undescribable, never a lexical guess.
			resolved, rerr := pathutil.ResolveRelativeTarget(gitdir, cd, filepath.EvalSymlinks)
			if rerr != nil {
				return "", false
			}
			common = resolved
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// commondir exists-or-not is part of the answer; a read that failed
		// for another reason leaves the real common dir undetermined.
		return "", false
	}
	if !identityRootBareShaped(common) {
		return "", false
	}
	return common, true
}

// gitPointerMaxBytes caps a .git/commondir pointer read. A worktree redirect
// or commondir file is one short line; anything larger — or a never-EOF
// special file such as a commondir link to /dev/zero — is not a pointer the
// daemon can trust, and the bounded read refuses it rather than exhausting
// the heap (the hazard session/git's readBoundedPointerLine documents and
// the same package's readManagedFileNoFollow guards for daemon.pid).
const gitPointerMaxBytes = 1 << 16

// readGitPointerLine reads the single line a git pointer file holds — a
// worktree's .git redirect or a gitdir's commondir — preserving the path
// bytes: only the trailing line ending is stripped, never whitespace inside
// the path (session/git's parseGitdirPointerLine, #3278 review — TrimSpace
// truncated real metadata directory names ending in a space).
//
// The read is bounded and non-following the way readManagedFileNoFollow
// (same package) and session/git's readBoundedPointerLine are: the file is
// opened O_NOFOLLOW|O_NONBLOCK and the descriptor fstat'd, so a symlink
// planted at the pointer path fails the open atomically (an Lstat-then-
// ReadFile pair could be swapped between the check and the open), a FIFO or
// character device substituted in cannot hold the open or the read (a FIFO
// named .git parks the absent-root belonging probe's worker forever, and a
// commondir link to /dev/zero grows the daemon heap without bound), and an
// oversized file reports as unreadable rather than allocating without limit.
// A genuinely missing file propagates os.ErrNotExist so gitfileCommonDir can
// distinguish "no commondir" (part of the answer) from "unreadable" (the real
// common dir is undetermined); every other failure is a distinct error so
// both callers fail closed — shapeUnproven, never a lexical guess.
func readGitPointerLine(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("read git pointer %s: not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, gitPointerMaxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > gitPointerMaxBytes {
		return "", fmt.Errorf("read git pointer %s: too large to be a pointer file", path)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	return strings.TrimSuffix(line, "\r"), nil
}

// readGitdirPointer parses a .git file's `gitdir:` line into an absolute
// path, relative targets resolving against the file's own directory. Only
// the format's single separator space is stripped: git writes the target
// literally, and a separate-git-dir name that genuinely ends in whitespace
// must survive the parse.
func readGitdirPointer(dotgit string) (string, bool) {
	line, err := readGitPointerLine(dotgit)
	if err != nil {
		return "", false
	}
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", false
	}
	gitdir := strings.TrimPrefix(target, " ")
	if gitdir == "" {
		return "", false
	}
	// A relative target resolves the way git resolves it on access — against
	// the kernel's spelling of the .git file's directory, never lexically
	// (#8003 F2): a `..` climbs the resolved ancestry, so a repository reached
	// through a symlinked parent resolves the gitdir git names. A directory
	// the kernel cannot spell is uninspectable — no resolution, no verdict.
	if !filepath.IsAbs(gitdir) {
		resolved, rerr := pathutil.ResolveRelativeTarget(filepath.Dir(dotgit), gitdir, filepath.EvalSymlinks)
		if rerr != nil {
			return "", false
		}
		gitdir = resolved
	}
	return filepath.Clean(gitdir), true
}

// identityRootBareShaped reports whether root has the directory shape of
// git metadata — HEAD next to objects/ and refs/: a bare repository's top
// level, or any resolved common directory. It is not ownership evidence
// (the ledger is never consulted); it only verifies that a candidate
// directory really is the metadata the marker sweep should read.
func identityRootBareShaped(root string) bool {
	head, err := os.Lstat(filepath.Join(root, "HEAD"))
	if err != nil || head.IsDir() {
		return false
	}
	objects, err := os.Stat(filepath.Join(root, "objects"))
	if err != nil || !objects.IsDir() {
		return false
	}
	refs, err := os.Stat(filepath.Join(root, "refs"))
	if err != nil || !refs.IsDir() {
		return false
	}
	return true
}
