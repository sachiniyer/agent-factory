package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The sticky-baseline suite for the in-sandbox agent-server's Codex capture loop
// (#8341/#8374). A single pre-spawn scan of the Codex rollout store can fail
// transiently (EMFILE, EIO, an unreadable directory), latching its error into
// the snapshot's codexBeforeErr; the snapshot is reused for the runtime's whole
// life, and the loop's diff (newCodexRolloutFiles) refuses on a latched error,
// so without remedy the conversation id is never recorded for that session —
// restoring it after an archive starts a fresh conversation, the exact symptom
// #8341 was written to fix.
//
// The daemon's own loop escaped this with a baseline retake and a baseline-free
// held query (#7123/#7127/#7131); these tests pin that the agent-server — the
// only capture path for a remote/sandbox Codex session — now ports both. The
// transient store failure is injected through the same fsprobe.ReadDir seam the
// production walk reads (fsprobe.SetReadDirForTest), so the suite needs no
// permission bits and runs under any uid — unlike the daemon-loop analog, which
// chmods a day directory and skips root.

// stuckBaselineID is the Codex conversation id these fixtures' minted rollout
// names. A valid UUID — capture extracts the id from the rollout filename, so a
// made-up id that is not one would extract as empty.
const stuckBaselineID = "019f386f-7206-7fc2-803b-f7045e07a242"

// stuckBaselineRollout names the rollout file a fresh Codex conversation mints,
// in the day directory the recorder writes it to.
const stuckBaselineRollout = "rollout-2026-12-11T10-17-35-" + stuckBaselineID + ".jsonl"

// agentServerStickyBaselineFixture stands up an in-sandbox agent-server over a
// tracked Codex instance whose program resolves the test's CODEX_HOME (so the
// loop's retake can rebuild the snapshot sandbox-local, the way launchWorkspace
// arms it) and whose pane is a name-only handle backed by a held-override that
// attributes every rollout in that store. It returns the server, the Codex store
// root, and the working directory a rollout's session_meta must name.
func agentServerStickyBaselineFixture(t *testing.T) (hs *headlessServer, codexHome, workDir string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	codexHome = t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	// The sessions root must exist as a real directory so the baseline scan's
	// Lstat reports a directory and reaches the ReadDir the wedge fails; the
	// scan treats an absent root as an empty store rather than a failure.
	require.NoError(t, os.MkdirAll(filepath.Join(codexHome, "sessions"), 0o755))
	repoPath := setupControlRepo(t)
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "codex-worker",
		Path:    repoPath,
		Program: tmux.ProgramCodex,
	})
	require.NoError(t, err)
	inst.SetTmuxSession(tmux.NewTmuxSession("codex-worker", tmux.ProgramCodex))
	// Attribution needs a runtime holding the rollout open; the fixture's pane
	// is a name-only handle, so the test hands the walk its store — exactly as
	// the daemon-loop and adopted-launch capture fixtures do.
	inst.SetCodexRuntimeHeldOverrideForTest(heldAllCodexRollouts(codexHome))
	gw, err := sessiongit.NewGitWorktreeFromStorage(repoPath, repoPath, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	inst.SetStatusForTest(session.Running)
	workDir = inst.GetWorktreePath()
	require.NotEmpty(t, workDir, "fixture: the Codex capture correlates against the worktree path")
	require.Equal(t, tmux.ProgramCodex, inst.AgentRuntimeToken().Agent(),
		"fixture: the instance resolves to a Codex runtime")
	hs = &headlessServer{
		as:      &launchStub{},
		inst:    inst,
		program: tmux.ProgramCodex,
		title:   inst.Title,
		// captureStop ends the loop the way the production server's shutdown does.
		captureStop: make(chan struct{}),
	}
	t.Cleanup(hs.stopConversationCaptures)
	return hs, codexHome, workDir
}

// transientStoreWedge makes the Codex rollout store's directory listings fail
// until the returned release is called, modeling the transient pre-spawn scan
// failure (EMFILE, EIO) that latches codexBeforeErr — the bug's trigger —
// through the same fsprobe.ReadDir seam the production walk reads. Listings
// outside the store pass through to os.ReadDir, and release restores the seam.
func transientStoreWedge(t *testing.T, codexHome string) (release func()) {
	t.Helper()
	var failed atomic.Bool
	failed.Store(true)
	root := codexHome + string(filepath.Separator)
	restore := fsprobe.SetReadDirForTest(func(dir string) ([]os.DirEntry, error) {
		if failed.Load() && (dir == codexHome || strings.HasPrefix(dir, root)) {
			return nil, errors.New("transient: the Codex rollout store could not be scanned")
		}
		return os.ReadDir(dir)
	})
	release = func() { failed.Store(false) }
	t.Cleanup(func() {
		failed.Store(false)
		restore()
	})
	return release
}

// wedgedBaselineSnapshot builds the snapshot the way launchWorkspace arms it,
// while the store's listings are transiently failing, so the pre-spawn baseline
// scan latches codexBeforeErr — the bug's trigger. The caller heals the store
// (via the returned release) before the capture attempt runs.
func wedgedBaselineSnapshot(t *testing.T, hs *headlessServer, codexHome string) session.ConversationCaptureSnapshot {
	t.Helper()
	snap := session.BeginConversationCaptureAtCodexHomeAndWorkingDir(
		codexHomeFor(hs.program, hs.inst.GetWorktreePath()),
		session.LaunchCaptureWorkingDir(hs.program, hs.inst.GetWorktreePath()))
	require.Error(t, snap.CodexBaselineErr(), "fixture: the pre-spawn baseline scan fails (transient)")
	require.True(t, snap.CapturesCodex(), "fixture: the snapshot still binds the Codex store")
	return snap
}

// TestAgentServerStickyBaselineRecordsThroughTheHeldQuery is remedy B in
// isolation: the held query — baseline-free — records the conversation id on
// the very snapshot whose diff is permanently wedged, with no retake taken. This
// is the reproduction's point 6: HeldAgentConversation answers on the wedged
// snapshot itself. Before the fix the loop only ever called the diff, which
// refused on the latched error forever.
func TestAgentServerStickyBaselineRecordsThroughTheHeldQuery(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	shrinkAgentServerCaptureForTest(t)
	hs, codexHome, workDir := agentServerStickyBaselineFixture(t)

	release := transientStoreWedge(t, codexHome)
	snap := wedgedBaselineSnapshot(t, hs, codexHome)

	// The store heals while the runtime lives.
	release()
	// The runtime mints its rollout (the first prompt landed); the held-override
	// makes the process walk attribute it to this session.
	writeDaemonCodexRolloutFileWithCwd(t, codexHome, stuckBaselineRollout, workDir)

	// No retake: the snapshot stays wedged, proving the held query alone recovers.
	conv, err := hs.codexAgentServerCaptureAttempt(&snap, hs.inst.AgentRuntimeToken(), conversationCaptureTimeout, false)
	require.NoError(t, err, "the held query records without needing a sound baseline")
	require.True(t, conv.HasID(), "the wedged snapshot's held query still records the id")
	require.Equal(t, stuckBaselineID, conv.ID)
	require.Error(t, snap.CodexBaselineErr(), "no retake: the snapshot's baseline stays wedged")
}

// TestAgentServerStickyBaselineRetakeClearsAFailedBaseline is remedy A: a
// retake re-runs the sandbox-local scan, and once the store has healed the
// retaken snapshot's baseline error is gone — so later attempts diff against a
// sound before-image instead of the latched failure. Mirrors the daemon's
// TestAFailedBaselineIsRetakenOnlyByAnAttemptThatCanAttribute.
func TestAgentServerStickyBaselineRetakeClearsAFailedBaseline(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	shrinkAgentServerCaptureForTest(t)
	hs, codexHome, workDir := agentServerStickyBaselineFixture(t)

	release := transientStoreWedge(t, codexHome)
	snap := wedgedBaselineSnapshot(t, hs, codexHome)

	release()
	writeDaemonCodexRolloutFileWithCwd(t, codexHome, stuckBaselineRollout, workDir)

	homeBefore, dirBefore := snap.CodexScope()
	conv, err := hs.codexAgentServerCaptureAttempt(&snap, hs.inst.AgentRuntimeToken(), conversationCaptureTimeout, true)
	require.NoError(t, err, "the retake heals the baseline and the held query records")
	require.True(t, conv.HasID())
	require.Equal(t, stuckBaselineID, conv.ID)
	// Remedy A: the failed baseline was replaced by a sound one.
	require.NoError(t, snap.CodexBaselineErr(), "the retake cleared the latched baseline error")
	// The retake never swaps store or working directory.
	homeAfter, dirAfter := snap.CodexScope()
	require.Equal(t, homeBefore, homeAfter, "a retake keeps the armed store")
	require.Equal(t, dirBefore, dirAfter, "a retake keeps the armed working directory")
}

// TestAgentServerRetakeRefusesAScopeChange pins that a retake resolving a
// different Codex store than the loop was armed for does not replace the loop's
// snapshot — the daemon's sameCaptureScope guard, ported to the agent-server.
// A project config that turned invalid and degraded to another store would
// otherwise drop the runtime's real rollout as "another store" (#7160).
func TestAgentServerRetakeRefusesAScopeChange(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	shrinkAgentServerCaptureForTest(t)
	hs, codexHome, _ := agentServerStickyBaselineFixture(t)

	release := transientStoreWedge(t, codexHome)
	snap := wedgedBaselineSnapshot(t, hs, codexHome)
	release()

	// The retake now resolves a different store than the armed snapshot.
	otherHome := t.TempDir()
	t.Setenv("CODEX_HOME", otherHome)

	homeBefore, _ := snap.CodexScope()
	_, err := hs.codexAgentServerCaptureAttempt(&snap, hs.inst.AgentRuntimeToken(), conversationCaptureTimeout, true)
	// The held query finds nothing (the override still watches the original,
	// rollout-less store), and the diff's baseline stayed failed, so the
	// attempt names why rather than record or wedge.
	require.Error(t, err, "a retake that would swap scope is refused; nothing records")

	homeAfter, _ := snap.CodexScope()
	require.Equal(t, homeBefore, homeAfter, "the loop's store is unchanged")
	require.NotEqual(t, otherHome, homeAfter, "the retake's foreign store did not replace the armed one")
	require.Error(t, snap.CodexBaselineErr(), "a scope change is not a heal: the failed baseline stays")
}

// TestAgentServerStickyBaselineLoopRecordsALateRollout is the end-to-end
// headline: the loop is started over a wedged snapshot (the pre-spawn scan
// failed), the store heals, and a rollout minted after the first window — the
// #8341 late-prompt case, now over a failed baseline — is still recorded. Before
// the fix every attempt returned the latched ErrCodexCaptureChannelUnavailable
// forever, and the id was never recorded.
func TestAgentServerStickyBaselineLoopRecordsALateRollout(t *testing.T) {
	shrinkConversationCaptureForTest(t)
	shrinkAgentServerCaptureForTest(t)
	hs, codexHome, workDir := agentServerStickyBaselineFixture(t)

	release := transientStoreWedge(t, codexHome)
	snap := wedgedBaselineSnapshot(t, hs, codexHome)

	// The store heals while the runtime lives, but the snapshot's baseline
	// error stays latched — the bug's wedge.
	release()
	// Start the loop with the wedged snapshot.
	hs.captureCodexConversation(snap)

	// Give the first (retake=false, wedged) attempt a chance: the held query
	// finds no rollout yet, and the loop re-arms.
	time.Sleep(2 * agentServerCaptureRearm)

	// The first prompt lands minutes later; codex mints its rollout.
	writeDaemonCodexRolloutFileWithCwd(t, codexHome, stuckBaselineRollout, workDir)

	// The loop must recover: the retake clears the wedged baseline on the next
	// rearm, and the held query records the rollout the runtime holds open.
	require.Eventually(t, func() bool {
		return hs.inst.AgentConversation().ID == stuckBaselineID
	}, 5*time.Second, 10*time.Millisecond,
		"a sticky baseline must not permanently prevent recording a late rollout")
}
