package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// Tests for the backend-kind threading that binds admission's resolution to
// NewInstance's, closing the unbounded drift window between the two fresh disk
// reads of .agent-factory/config.toml. The bug: nothing stitched admission's
// runtime-kind resolution (which gates the hook-slug namespace reservation, the
// in-place refusal, and the irreversible archived-session rename) to NewInstance's
// independent re-read, so a config change in the window between them (widened by
// the repo start-lock wait behind a sibling create's provisioning) made admission
// and launch disagree. The fix: the daemon stamps the admission-resolved kind
// onto launchOpts.ResolvedBackendKind, and NewInstance uses it instead of
// re-resolving.

// TestReserveCreateForSession_ReturnsAdmissionResolvedBackendKind proves the
// threading itself: the kind reserveCreateForSession returns is the one
// createBackendKind resolved at admission, not a fresh re-read. createSession
// stamps that value onto launchOpts.ResolvedBackendKind, and NewInstance uses it
// — so every downstream test of the binding starts from this contract.
func TestReserveCreateForSession_ReturnsAdmissionResolvedBackendKind(t *testing.T) {
	// No in-repo config: resolves to local.
	manager, repoID, repoPath := newStatusTestManager(t)

	_, _, release, _, kind, err := manager.reserveCreateForSession(CreateSessionRequest{
		RepoPath: repoPath,
		Title:    "admission-kind-local",
		Program:  "claude",
	})
	require.NoError(t, err)
	require.NotNil(t, release)
	defer release()
	assert.Equal(t, session.BackendLocal, kind,
		"a repo with no in-repo config resolves to local at admission")

	// Flip to hook and reserve a different title: the returned kind is hook.
	writeRepoBackendConfig(t, repoPath, map[string]any{"backend": "hook"})
	_, _, release2, _, kind2, err := manager.reserveCreateForSession(CreateSessionRequest{
		RepoPath: repoPath,
		Title:    "admission-kind-hook",
		Program:  "claude",
	})
	require.NoError(t, err)
	require.NotNil(t, release2)
	defer release2()
	assert.Equal(t, session.BackendHook, kind2,
		"a repo config selecting hook resolves to hook at admission, not a stale local default")

	// And an explicit --backend docker overrides the repo's hook config, exactly
	// as resolveBackendKind's precedence requires — proving the returned kind is
	// the resolved answer, not just the repo config value.
	_, _, release3, _, kind3, err := manager.reserveCreateForSession(CreateSessionRequest{
		RepoPath: repoPath,
		Title:    "admission-kind-explicit",
		Program:  "claude",
		Backend:  "docker",
	})
	require.NoError(t, err)
	require.NotNil(t, release3)
	defer release3()
	assert.Equal(t, session.BackendDocker, kind3,
		"an explicit --backend docker overrides the repo's hook config in the returned admission kind")

	_ = repoID // referenced for clarity; this test does not need the repo ID
}

// TestReserveCreate_DiscardsAdmissionKindKeepsOldSignature proves the test seam
// absorbs the extra return value: the ~40 existing reserveCreate call sites in
// the suite still compile and work, so this fix is non-disruptive.
func TestReserveCreate_DiscardsAdmissionKindKeepsOldSignature(t *testing.T) {
	manager, _, repoPath := newStatusTestManager(t)
	_, title, release, renamed, err := manager.reserveCreate(CreateSessionRequest{
		RepoPath: repoPath,
		Title:    "seam-shape-unchanged",
		Program:  "claude",
	})
	require.NoError(t, err)
	require.NotNil(t, release)
	defer release()
	assert.Equal(t, "seam-shape-unchanged", title)
	assert.Nil(t, renamed)
}

// TestCreateSession_KindFlipBetweenAdmissionAndLaunchBindsToOneResolution is
// the end-to-end binding test. It reproduces the exact inter-create window the
// bug report names: reserveCreateForSession's admission resolves the backend
// kind once (local), the create then waits on the repo start lock behind a
// sibling create's provisioning, and a config flip to hook lands INSIDE that
// wait. Before the fix, NewInstance re-read the flipped config and launched on
// hook — after admission judged and reserved for local — so a create could
// bypass the global hook-slug namespace. With the fix, NewInstance uses the
// threaded admission kind (local) and the create launches on local, never
// provisioned hook, and never bypassed the slug namespace.
//
// The create succeeds (on local, as admission accepted) rather than failing:
// that is the correct outcome, because the archived rename and hook-slug
// reservation decisions were all made under the local verdict and the create
// honoring that same verdict is what keeps them consistent.
func TestCreateSession_KindFlipBetweenAdmissionAndLaunchBindsToOneResolution(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	installInstantBackend(t)

	// No in-repo config at admission: the create is admitted on local, so no
	// hook-slug reservation runs (and none is needed — the create is local).

	// Hold the repo start lock so the create parks on it after admission. This
	// is the exact inter-create window the bug widens — and the one the start
	// lock exists to serialize, behind another create's provisioning.
	startLock := manager.startLockForRepo(repoID)
	startLock.Lock()

	type result struct {
		data session.InstanceData
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := manager.CreateSession(context.Background(), CreateSessionRequest{
			RepoPath: repoPath,
			Title:    "kind-flip-bound",
			Program:  "claude",
		})
		done <- result{data: data, err: err}
	}()

	// Give the goroutine time to run admission (which resolves local), commit
	// the reservation, and park on the start lock. The admission type-marks the
	// title in reservedTitles; once it is there, admission has committed and the
	// create is waiting for the lock.
	require.Eventually(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, reserved := manager.reservedTitles[daemonInstanceKey(repoID, "kind-flip-bound")]
		return reserved
	}, 5*time.Second, 5*time.Millisecond,
		"the create must run admission and reserve the title before parking on the start lock")

	// Flip the config to hook INSIDE the wait — the exact mid-create config
	// change that would make admission and launch disagree without the binding.
	writeRepoBackendConfig(t, repoPath, map[string]any{"backend": "hook"})

	// Release the start lock so the create proceeds to NewInstance.
	startLock.Unlock()

	select {
	case got := <-done:
		// With the fix, the create succeeds: NewInstance used the threaded
		// admission kind (local), not the flipped config (hook), so it launched a
		// local session exactly as admission accepted. The hook-slug namespace is
		// not bypassed because the create never launched on hook.
		require.NoError(t, got.err, "the create must succeed on the admission-time kind (local), not fail or launch on the flipped hook config")
		assert.Equal(t, "kind-flip-bound", got.data.Title,
			"the title the create was admitted under is the one it committed")
		assert.NotEmpty(t, got.data.ID, "the create committed a session row")
	case <-time.After(30 * time.Second):
		t.Fatal("CreateSession never returned after the start lock was released")
	}

	// No hook slug was ever reserved for a create that launched on local: the
	// hook-slug namespace was not bypassed.
	manager.mu.Lock()
	_, hookReserved := manager.reservedRemoteNames[session.Slugify("kind-flip-bound")]
	manager.mu.Unlock()
	assert.False(t, hookReserved,
		"a local create must not reserve a global hook slug, even after a config flip to hook")
}

// TestCreateSession_InPlaceKindFlipBetweenAdmissionAndLaunchDoesNotRenameArchivedThenRefuse
// is the OTHER end of the bug: an in-place create whose admission accepted local
// (so no in-place contradiction, and the archived session holding the requested
// title was renamed to free it) is refused at launch with ErrInPlaceRemoteBackend
// AFTER the irreversible rename — the forbidden post-rename-refusal state the
// file's own comments promise never to produce.
//
// With the fix, NewInstance uses the threaded admission kind (local), so the
// in-place create proceeds on local as admission accepted: the archived session
// was renamed (correctly — admission accepted the reuse), and the new session
// runs on local, exactly as the rename was for.
func TestCreateSession_InPlaceKindFlipBetweenAdmissionAndLaunchDoesNotRefuseAfterRename(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	installInstantBackend(t)

	// Seed an archived session holding the requested title, with its branch
	// already freed so #2127's held-branch guard cannot refuse first: the only
	// thing between the create and the rename is the in-place/local verdict,
	// which admission must judge as accepted (local) for the rename to fire.
	archived, archivedID := seedArchivedSessionBranchFreed(t, manager, repoID, repoPath, "inplace-flip", "inplace-flip")

	// Hold the start lock so the create parks on it after admission.
	startLock := manager.startLockForRepo(repoID)
	startLock.Lock()

	type result struct {
		err error
	}
	done := make(chan result, 1)
	go func() {
		_, err := manager.CreateSession(context.Background(), CreateSessionRequest{
			RepoPath: repoPath,
			Title:    "inplace-flip",
			Program:  "claude",
			InPlace:  true,
		})
		done <- result{err: err}
	}()

	// Wait for the archived rename to be durably visible — admission has run,
	// judged local, and renamed the archived session to free the title. Under
	// the bug, the create then reaches NewInstance and refuses here.
	require.Eventually(t, func() bool {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		_, renamedKeyed := manager.instances[daemonInstanceKey(repoID, "inplace-flip (archived)")]
		return renamedKeyed
	}, 5*time.Second, 5*time.Millisecond,
		"the archived rename must be durable before the config flips — the rename is the irreversible step the post-rename refusal leaves standing")

	// Flip the config to hook inside the start-lock wait. Without the binding
	// NewInstance would re-read this and refuse with ErrInPlaceRemoteBackend
	// after the archived rename already ran.
	writeRepoBackendConfig(t, repoPath, map[string]any{"backend": "hook"})

	startLock.Unlock()

	select {
	case got := <-done:
		// With the fix the create succeeds: NewInstance used the threaded
		// admission kind (local), so the in-place create was admitted exactly as
		// admission accepted. The forbidden post-rename refusal did not fire.
		require.NoError(t, got.err,
			"the in-place create must succeed on the admission-time kind (local), not refuse with ErrInPlaceRemoteBackend after the archived rename already ran")
		// The archived session WAS renamed — correctly — because admission
		// accepted the reuse (the create was local-in-place). That is the
		// legitimate rename, not the bug; the bug was the refusal landing AFTER
		// it. Here the refusal never lands.
		assert.NotEqual(t, "inplace-flip", archived.Title,
			"the archived session was renamed to free the title — correctly, because admission accepted the reuse")
	case <-time.After(30 * time.Second):
		t.Fatal("in-place CreateSession never returned after the start lock was released")
	}

	// The archived session's new name is durable on disk, proving the rename
	// completed under the admission verdict (local) and the create honored it.
	renamedRec := recordFor(t, repoID, "inplace-flip (archived)")
	require.NotNil(t, renamedRec, "the renamed archived session is durable under its new name")
	assert.Equal(t, archivedID, renamedRec.ID, "the renamed archived session keeps its stable id")
}

// TestCreateSession_NoFlipSameKindIsBound is the no-regression baseline: a
// create whose config does NOT flip between admission and launch must behave
// exactly as before — the threaded kind is the same value the disk would have
// returned, so the binding changes nothing for the common case.
func TestCreateSession_NoFlipSameKindIsBound(t *testing.T) {
	manager, _, repoPath := newStatusTestManager(t)
	installInstantBackend(t)

	data, err := manager.CreateSession(context.Background(), CreateSessionRequest{
		RepoPath: repoPath,
		Title:    "no-flip-local",
		Program:  "claude",
	})
	require.NoError(t, err)
	assert.Equal(t, "no-flip-local", data.Title)
	assert.NotEmpty(t, data.ID)

	// A local create neither reserves a hook slug nor touches the archived
	// directory — unchanged by the binding.
	manager.mu.Lock()
	_, hookReserved := manager.reservedRemoteNames[session.Slugify("no-flip-local")]
	manager.mu.Unlock()
	assert.False(t, hookReserved, "a local create reserves no hook slug")

	_ = filepath.Join(repoPath, config.InRepoConfigDirName) // referenced: no in-repo config was written
}
