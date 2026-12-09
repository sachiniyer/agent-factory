//go:build !windows

package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// The absent-root belonging probe resolves a session's identity root by reading
// its .git pointer and the pointed-at gitdir's commondir in-process. Those
// pointer files live under a workspace the daemon does not control, so the read
// must be bounded and non-following the way readManagedFileNoFollow (same
// package) and session/git's readBoundedPointerLine are. These tests pin the
// hardened reader directly and through identityRootCommonDir, guarding against a
// regression to plain os.ReadFile: a FIFO planted at .git parks the probe's
// worker forever (the 3s caller timeout abandons only the caller, not the worker
// — so the flight is never reclaimed and later deletes loop transient), and a
// commondir link to /dev/zero grows the heap without bound (OOM kills the
// daemon).

// assertReturnsShort fails the test if fn does not return within the bound — the
// signature of the bug is an open or read that never comes back (a writerless
// FIFO, a never-EOF special file). The bound is generous relative to the
// sub-millisecond a real pointer read takes, so a passing fix is never flaky and
// a hung reader is caught before the test runner's own deadline.
func assertReturnsShort(t *testing.T, what string, bound time.Duration, fn func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		if err != nil {
			t.Logf("%s returned error (expected for a refusal): %v", what, err)
		}
	case <-time.After(bound):
		t.Fatalf("%s did not return within %s — a special-file read held the probe", what, bound)
	}
}

// releaseWriterlessFIFO opens a FIFO for write (nonblocking) in cleanup so an
// abandoned reader — if a future change re-introduces a blocking open — is
// released rather than stranding a goroutine past the test. Mirrors
// session/git/bounded_fs_unix_test.go's cleanup.
func releaseWriterlessFIFO(t *testing.T, path string) {
	t.Helper()
	t.Cleanup(func() {
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
}

// A missing pointer must surface os.ErrNotExist so gitfileCommonDir can
// distinguish "no commondir" (part of the answer — a non-worktree gitdir is its
// own common dir) from "unreadable" (the real common dir is undetermined).
// Swallowing the error the way readManagedFileNoFollow does (returns (nil,false))
// would collapse the two and change verdicts — a footgun guard against
// "simplifying" the error path.
func TestReadGitPointerLine_MissingFileIsErrNotExist(t *testing.T) {
	dir := testguard.CanonicalTempDir(t)
	_, err := readGitPointerLine(filepath.Join(dir, "absent"))
	require.Error(t, err)
	assert.True(t, errors.Is(err, os.ErrNotExist),
		"a missing pointer must be distinguishable from an unreadable one: %v", err)
}

// A FIFO planted at the pointer path must not hold the open: os.ReadFile would
// block forever waiting for a writer that never comes, parking the probe's
// worker goroutine for the life of the daemon. O_NONBLOCK opens the FIFO
// immediately and the fstat rejects it as non-regular.
func TestReadGitPointerLine_FIFORefusedWithoutBlocking(t *testing.T) {
	dir := testguard.CanonicalTempDir(t)
	path := filepath.Join(dir, "pointer")
	require.NoError(t, syscall.Mkfifo(path, 0o644))
	releaseWriterlessFIFO(t, path)

	var got string
	var err error
	assertReturnsShort(t, "readGitPointerLine on a FIFO", 3*time.Second, func() error {
		got, err = readGitPointerLine(path)
		return err
	})
	require.Error(t, err, "a FIFO is not a regular pointer file")
	assert.Empty(t, got, "no line may be returned for a refused pointer")
	assert.False(t, errors.Is(err, os.ErrNotExist),
		"a FIFO exists; the error must not read as 'missing': %v", err)
}

// A symlink planted at the pointer path must fail the open atomically (ELOOP) —
// an Lstat-then-ReadFile pair could be swapped between the check and the open,
// and a commondir symlinked to /dev/zero is the unbounded-read exploit.
func TestReadGitPointerLine_SymlinkRefusedWithoutFollowing(t *testing.T) {
	dir := testguard.CanonicalTempDir(t)
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("gitdir: /anywhere\n"), 0o644))
	link := filepath.Join(dir, "pointer-link")
	require.NoError(t, os.Symlink(target, link))

	got, err := readGitPointerLine(link)
	require.Error(t, err, "a symlinked pointer must not be followed by the open")
	assert.Empty(t, got)
	assert.False(t, errors.Is(err, os.ErrNotExist), "a symlink exists: %v", err)
}

// An oversized regular pointer is rejected by the bounded read rather than
// allocating without limit — a pointer file is one short line, so anything
// larger is not one af wrote (and a never-EOF special file stands behind the
// regular-file check, but the size cap is the defense for a regular file that
// grows between the fstat and the read).
func TestReadGitPointerLine_OversizedRefused(t *testing.T) {
	dir := testguard.CanonicalTempDir(t)
	path := filepath.Join(dir, "pointer")
	huge := "gitdir: /x/" + strings.Repeat("a", gitPointerMaxBytes) + "\n"
	require.NoError(t, os.WriteFile(path, []byte(huge), 0o644))

	got, err := readGitPointerLine(path)
	require.Error(t, err, "an oversized pointer must be refused, not read in full")
	assert.Empty(t, got)
	assert.Contains(t, err.Error(), "too large")
}

// The end-to-end hazard: a FIFO named .git must not strand the probe. The probe
// runs in a parked worker goroutine whose 3s caller timeout abandons only the
// CALLER — the worker reads until it returns — so a blocking open here would
// park the worker forever and make every later delete retry join the same
// flight and fail as transient. identityRootCommonDir must fail closed
// (shapeUnproven) within a short bound.
func TestIdentityRootCommonDir_FIFOGitDoesNotBlock(t *testing.T) {
	parent := testguard.CanonicalTempDir(t)
	root := filepath.Join(parent, "root")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, ".git"), 0o644))
	releaseWriterlessFIFO(t, filepath.Join(root, ".git"))

	var shape identityRootShape
	var reason string
	assertReturnsShort(t, "identityRootCommonDir on a FIFO .git", 3*time.Second, func() error {
		_, shape, reason = identityRootCommonDir(root)
		return nil
	})
	assert.Equal(t, shapeUnproven, shape,
		"a FIFO .git is a repository af cannot describe — never plain, never cleared: reason=%q", reason)
}

// The unbounded-read exploit: a commondir symlinked to /dev/zero must not be
// followed into an endless read that grows the heap without bound (the daemon
// OOM-kills, taking every session — the report measured ~125 MB/s, 646 MB in
// <4 s). O_NOFOLLOW refuses the symlink at the open (ELOOP) before /dev/zero is
// ever opened; even a character device substituted directly at the path is
// rejected by the regular-file check before any byte is read. Pin that the call
// returns within a short bound AND the heap does not grow materially — the
// dispositive difference between the hardened reader and an unbounded read that
// returns "only" after the kernel kills the process.
func TestIdentityRootCommonDir_CommondirToDevZeroBounded(t *testing.T) {
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skipf("/dev/zero is not available on this sandbox: %v", err)
	}
	parent := testguard.CanonicalTempDir(t)
	root := filepath.Join(parent, "root")
	require.NoError(t, os.MkdirAll(root, 0o755))
	gitdir := filepath.Join(parent, "gitdir")
	fakeCommonDir(t, gitdir, "")
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"),
		[]byte("gitdir: "+gitdir+"\n"), 0o644))
	require.NoError(t, os.Symlink("/dev/zero", filepath.Join(gitdir, "commondir")))

	var shape identityRootShape
	var reason string
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	assertReturnsShort(t, "identityRootCommonDir on a commondir -> /dev/zero symlink", 3*time.Second, func() error {
		_, shape, reason = identityRootCommonDir(root)
		return nil
	})
	runtime.ReadMemStats(&after)
	assert.Equal(t, shapeUnproven, shape,
		"a commondir link to /dev/zero is undescribable — never cleared: reason=%q", reason)
	growth := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	assert.Less(t, growth, int64(64<<20),
		"the /dev/zero read must not allocate without bound: HeapAlloc grew %d bytes", growth)
}
