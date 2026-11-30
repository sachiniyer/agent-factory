package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolvedBackendKind_NewInstanceUsesThreadedKindOverFreshDiskRead is the
// root-cause binding test: when the daemon threads the admission-time backend
// kind through opts.ResolvedBackendKind, NewInstance must use THAT answer for
// every kind-keyed gate and provisioning decision — not a second independent
// fresh os.ReadFile of the repo's .agent-factory/config. Without the binding, a
// config change landing in the window between admission's last read and
// NewInstance's re-read makes the two disagree, which is the exact drift the
// bug report describes (a create admission judged local that launches on hook,
// bypassing the global hook-slug namespace; or an in-place create accepted at
// admission that is refused at launch AFTER the archived session it collided
// with has already been irreversibly renamed).
//
// This test resolves the kind once (local), flips the repo config to hook, and
// calls NewInstance with ResolvedBackendKind pointing at the pre-flip answer.
// NewInstance must see local, not hook.
func TestResolvedBackendKind_NewInstanceUsesThreadedKindOverFreshDiskRead(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := initTempGitRepo(t)

	// No in-repo config: the default backend is local.
	kind, err := BackendKindFor(InstanceOptions{Path: repo, Program: "claude"}, repo)
	require.NoError(t, err, "pre-flip: a repo with no in-repo config resolves to local")
	require.Equal(t, BackendLocal, kind)

	// Flip the config to hook AFTER admission resolved local. Without the binding
	// NewInstance would re-read disk and see hook.
	writeInRepoConfig(t, repo, map[string]any{"backend": "hook"})

	// Thread the admission-time answer so NewInstance reuses it.
	threaded := BackendLocal
	opts := InstanceOptions{
		Title:               "bind-test",
		Path:                repo,
		Program:             "claude",
		ResolvedBackendKind: &threaded,
	}

	restore := SetBackendFactoryForTest(func(o InstanceOptions, absPath string) (Backend, error) {
		// The factory is handed the kind NewInstance resolved. With the binding in
		// place that kind is the threaded admission answer (local), not the fresh
		// disk read (hook). Asserting it here proves the threaded value reached the
		// factory unchanged.
		require.NotNil(t, o.ResolvedBackendKind, "the threaded kind must survive to the factory")
		assert.Equal(t, BackendLocal, *o.ResolvedBackendKind, "the factory sees the threaded admission kind, not the flipped config")
		return NewFakeBackend(), nil
	})
	t.Cleanup(restore)

	inst, err := NewInstance(opts)
	require.NoError(t, err, "NewInstance must use the threaded kind (local), not the flipped config (hook)")
	require.NotNil(t, inst)
	assert.Equal(t, "bind-test", inst.Title)
}

// TestResolvedBackendKind_NewInstanceInPlaceRespectsThreadedKind proves the
// in-place gate uses the threaded kind too — the exact half of the bug that
// produces the forbidden post-rename refusal: admission accepts an in-place
// create on local, the config flips to hook, and without the binding NewInstance
// re-resolves hook and refuses with ErrInPlaceRemoteBackend after the archived
// session has already been renamed. With the binding, NewInstance sees local
// (the admission answer) and the in-place create proceeds as admission accepted.
func TestResolvedBackendKind_NewInstanceInPlaceRespectsThreadedKind(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := initTempGitRepo(t)

	// Admission resolves local (no in-repo config).
	kind, err := BackendKindFor(InstanceOptions{Path: repo, Program: "claude", InPlace: true}, repo)
	require.NoError(t, err)
	require.Equal(t, BackendLocal, kind)

	// Flip to hook AFTER admission.
	writeInRepoConfig(t, repo, map[string]any{"backend": "hook"})

	// Contrast: without the binding, NewInstance re-reads and refuses.
	_, unboundErr := NewInstance(InstanceOptions{
		Title: "unbound", Path: repo, Program: "claude", InPlace: true,
	})
	require.ErrorIs(t, unboundErr, ErrInPlaceRemoteBackend,
		"without the threaded kind NewInstance re-reads the flipped config and refuses — the bug")

	// With the binding, NewInstance uses local and the in-place create is
	// admitted exactly as admission accepted it.
	threaded := BackendLocal
	restore := SetBackendFactoryForTest(func(o InstanceOptions, absPath string) (Backend, error) {
		return NewFakeBackend(), nil
	})
	t.Cleanup(restore)
	inst, err := NewInstance(InstanceOptions{
		Title: "bound", Path: repo, Program: "claude", InPlace: true,
		ResolvedBackendKind: &threaded,
	})
	require.NoError(t, err, "with the threaded kind NewInstance sees local — the admission answer — and the in-place create is admitted exactly as admission accepted")
	require.NotNil(t, inst)
	assert.True(t, inst.inPlace, "the in-place selection is honored under the admission-time kind")
}

// TestResolvedBackendKind_NilFallsBackToDiskRead is the no-regression direction
// for non-daemon callers: a nil ResolvedBackendKind preserves the direct-
// constructor behavior of resolving the kind from the repo's `backend` key,
// which every non-daemon caller (TUI, CLI, direct test constructor) relies on.
func TestResolvedBackendKind_NilFallsBackToDiskRead(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := initTempGitRepo(t)
	writeInRepoConfig(t, repo, map[string]any{"backend": "hook"})

	restore := SetBackendFactoryForTest(func(o InstanceOptions, absPath string) (Backend, error) {
		return NewFakeBackend(), nil
	})
	t.Cleanup(restore)

	// nil ResolvedBackendKind: NewInstance resolves from disk and sees hook.
	inst, err := NewInstance(InstanceOptions{Title: "fallback", Path: repo, Program: "claude"})
	require.NoError(t, err, "a nil ResolvedBackendKind resolves the kind from the on-disk config")
	require.NotNil(t, inst)
}

// TestInPlaceBackendConflictForKind_UsesPreResolvedKindNotDiskRead proves the
// admission-side half of the binding: InPlaceBackendConflictForKind judges the
// in-place/off-box contradiction against the pre-resolved kind rather than making
// its own fresh disk read. The daemon's admission resolutions (the archived
// rename, the hook-slug reservation) are all keyed off the same admission-time
// kind, so judging the in-place contradiction off that same answer is what keeps
// the daemon's own verdicts internally consistent and bound to the kind NewInstance
// will thread through.
func TestInPlaceBackendConflictForKind_UsesPreResolvedKindNotDiskRead(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	repo := initTempGitRepo(t)

	// No in-repo config: resolves to local.
	kind, err := BackendKindFor(InstanceOptions{Path: repo, Program: "claude"}, repo)
	require.NoError(t, err)
	require.Equal(t, BackendLocal, kind)

	opts := InstanceOptions{Path: repo, Program: "claude", InPlace: true}

	// Pre-flip: local kind, no in-place conflict — matches what admission sees.
	assert.Nil(t, InPlaceBackendConflictForKind(BackendLocal, opts),
		"a local backend has no in-place conflict")

	// Flip the config to hook. InPlaceBackendConflict (which re-reads disk) now
	// sees a conflict. InPlaceBackendConflictForKind, judged against the
	// pre-resolved local kind, still sees none — exactly the consistency the
	// binding provides.
	writeInRepoConfig(t, repo, map[string]any{"backend": "hook"})
	assert.ErrorIs(t, InPlaceBackendConflict(opts, repo), ErrInPlaceRemoteBackend,
		"the disk-read variant now sees the hook backend and reports the in-place contradiction")
	assert.Nil(t, InPlaceBackendConflictForKind(BackendLocal, opts),
		"the pre-resolved variant stays bound to the admission-time answer (local): no conflict")

	// And a pre-resolved hook kind DOES report the conflict, regardless of what
	// disk says now — proving the function answers from the kind, not the disk.
	assert.ErrorIs(t, InPlaceBackendConflictForKind(BackendHook, opts), ErrInPlaceRemoteBackend)
}

// TestInPlaceBackendConflictForKind_NilForNonInPlace is the trivial arm: a create
// that did not request in-place has no in-place conflict, regardless of the
// resolved kind.
func TestInPlaceBackendConflictForKind_NilForNonInPlace(t *testing.T) {
	repo := initTempGitRepo(t)
	opts := InstanceOptions{Path: repo, Program: "claude", InPlace: false}
	for _, kind := range []BackendKind{BackendLocal, BackendDocker, BackendSSH, BackendHook} {
		assert.Nil(t, InPlaceBackendConflictForKind(kind, opts),
			"kind=%s: a non-in-place create has no in-place conflict", kind)
	}
}

// TestInPlaceBackendConflictForKind_NilForLocal is the local arm: an in-place
// create on the local backend is exactly what in-place is for.
func TestInPlaceBackendConflictForKind_NilForLocal(t *testing.T) {
	repo := initTempGitRepo(t)
	opts := InstanceOptions{Path: repo, Program: "claude", InPlace: true}
	assert.Nil(t, InPlaceBackendConflictForKind(BackendLocal, opts),
		"in-place on local is the supported combination")
}
