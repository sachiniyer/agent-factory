package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

func TestSnapshotReconcilesModelChangeWithoutLivenessChange(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "model-change")
	data := inst.ToInstanceData()
	data.ModelChange = session.NewAgentModelChange("gpt-5.6-sol max", "gpt-5.6-luna low")

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	require.Equal(t, data.ModelChange, inst.AgentModelChange())

	data.ModelChange = nil
	require.True(t, h.updateInstanceFromSnapshot(inst, data), "clearing the live diagnostic is itself a visible change")
	require.Nil(t, inst.AgentModelChange())
}

func TestSnapshotReconcilesLostRestoreFailureWithoutLivenessChange(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "restore-gave-up")
	inst.SetStatusForTest(session.Lost)
	data := inst.ToInstanceData()
	data.LostRestoreFailure = &session.LostRestoreFailure{Attempts: 6, Error: "agent exited at startup"}

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	failure := inst.LostRestoreFailureSnapshot()
	require.Equal(t, data.LostRestoreFailure, failure)
	reason, _ := inst.IdleReasonSnapshot()
	require.Equal(t, session.IdleReasonRestoreGaveUp, reason)

	data.LostRestoreFailure = nil
	require.True(t, h.updateInstanceFromSnapshot(inst, data), "clearing a recovered terminal state is a row change")
	require.Nil(t, inst.LostRestoreFailureSnapshot())
}

func TestSnapshotReconcilesArchiveWarningWithoutLivenessChange(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "archive-warning")
	data := inst.ToInstanceData()
	data.ArchiveWarning = "complete source retained at /retained/source; incomplete archive"

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	require.Equal(t, data.ArchiveWarning, inst.ArchiveWarning())

	data.ArchiveWarning = ""
	require.True(t, h.updateInstanceFromSnapshot(inst, data),
		"clearing a repaired archive warning is itself a visible change")
	require.Empty(t, inst.ArchiveWarning())
}

func TestSnapshotReconcilesIdleEvidenceWithoutLivenessChange(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "idle-evidence")
	inst.SetStatusForTest(session.Ready)
	data := inst.ToInstanceData()
	data.LastPromptAttemptAt = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)
	data.LastPromptDeliveryStatus = session.PromptDelivered

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	reason, _ := inst.IdleReasonSnapshot()
	require.Equal(t, session.IdleReasonNoPaneChangeSinceDelivery, reason)

	data.LastPromptAttemptAt = time.Time{}
	data.LastPromptDeliveryStatus = ""
	require.True(t, h.updateInstanceFromSnapshot(inst, data), "clearing daemon evidence is itself a row change")
	reason, _ = inst.IdleReasonSnapshot()
	require.Equal(t, session.IdleReasonNone, reason)
}

func TestSnapshotReconcilesAccountHandoffBeforeRetryGate(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "account-handoff")
	data := inst.ToInstanceData()
	data.Account = "personal"
	data.PendingAccountSwap = &session.AccountSwapData{
		Manual: true, Mission: "continue", From: "work", To: "personal",
		ReplacementPanesStarted: true, MissionDeliveryStatus: session.PromptCouldNotConfirm,
	}

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	account, _ := inst.AccountSelection()
	require.Equal(t, "personal", account)
	require.True(t, inst.CanRetryPendingManualAccountSwapDelivery(),
		"the same-session projection must expose the daemon's pending inspected retry")
}

func TestSnapshotReconcilesAgentHandoffBeforeRetryGate(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "agent-handoff")
	data := inst.ToInstanceData()
	data.Liveness = session.LiveRunning
	data.Status = session.Running
	data.InFlightOp = session.OpReplacing
	data.PendingHandoffMission = "continue the inherited work"
	data.HandoffDeliveryStatus = session.PromptCouldNotConfirm

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	require.Equal(t, data.PendingHandoffMission, inst.PendingHandoffMission())
	require.True(t, inst.CanRetryPendingHandoffMissionDelivery(),
		"the same-session projection must expose the daemon's pending inspected retry")
}

func TestSnapshotReconcilesReplacementAgentRuntime(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "replacement-agent")
	inst.SetTmuxSession(tmux.NewTmuxSession("replacement-agent", tmux.ProgramClaude))
	require.True(t, inst.SetAgentConversation(session.AgentConversationData{
		Agent: tmux.ProgramClaude, ID: "outgoing-conversation",
	}))
	data := inst.ToInstanceData()
	data.Program = tmux.ProgramCodex
	data.CurrentAgent = tmux.ProgramCodex
	data.AgentConversation = &session.AgentConversationData{
		Agent: tmux.ProgramCodex, ID: "incoming-conversation",
	}
	data.Tabs[0].Conversation = data.AgentConversation

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	require.Equal(t, tmux.ProgramCodex, inst.AgentProgram())
	require.Equal(t, tmux.ProgramCodex, inst.ResolvedPaneProgram())
	require.Equal(t, tmux.ProgramCodex, inst.CurrentAgentName(),
		"the next handoff picker must query and exclude the replacement agent")
	require.Equal(t, *data.AgentConversation, inst.AgentConversation())
}

// TestSnapshotReconcilesUserKilledTombstone pins the same-session half of the
// durable precedence rule. Cold materialization already goes through
// FromInstanceData; an open TUI instead mutates its existing row in place and
// must not leave a killed handoff behind a stale replacement fence or expose a
// restore action after the daemon has scrubbed that transient op.
func TestSnapshotReconcilesUserKilledTombstone(t *testing.T) {
	for _, tc := range []struct {
		name           string
		liveness       session.Liveness
		localKilled    bool
		snapshotKilled bool
		snapshotOp     session.InFlightOp
	}{
		{name: "live snapshot carrying replacement op", liveness: session.LiveRunning, snapshotKilled: true, snapshotOp: session.OpReplacing},
		{name: "post-restart snapshot with scrubbed op", liveness: session.LiveLost, snapshotKilled: true, snapshotOp: session.OpNone},
		{name: "older snapshot cannot rearm an adopted tombstone", liveness: session.LiveRunning, localKilled: true, snapshotOp: session.OpReplacing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHome(t)
			inst := instanceWithFakeBackend(t, "killed-handoff")
			if tc.localKilled {
				inst.MarkUserKilled()
			}
			inst.SetInFlightOpForTest(tc.snapshotOp)
			data := inst.ToInstanceData()
			data.Liveness = tc.liveness
			data.InFlightOp = tc.snapshotOp
			data.UserKilled = tc.snapshotKilled

			require.True(t, h.updateInstanceFromSnapshot(inst, data))
			require.True(t, inst.UserKilled(), "same-session reconcile lost the daemon's durable tombstone")
			require.Equal(t, session.OpNone, inst.GetInFlightOp(), "durable tombstone must clear every process-local operation")
			require.True(t, inst.CanKill(), "tombstone lost its explicit teardown handle")
			require.Equal(t, session.LifecycleActionNone, inst.LifecycleAction(), "tombstone exposed a competing archive/restore action")
		})
	}
}

// TestSnapshotPreservesOptimisticKillForAdoptedTombstone distinguishes an old
// daemon operation from the TUI's current retry. Once the row has adopted the
// tombstone, its local OpKilling is still the only fence preventing a second
// delete request while the first RPC is in flight.
func TestSnapshotPreservesOptimisticKillForAdoptedTombstone(t *testing.T) {
	for _, tc := range []struct {
		name        string
		localKilled bool
		liveness    session.Liveness
	}{
		{name: "first adoption running", liveness: session.LiveRunning},
		{name: "first adoption lost", liveness: session.LiveLost},
		{name: "first adoption archived", liveness: session.LiveArchived},
		{name: "already adopted running", localKilled: true, liveness: session.LiveRunning},
		{name: "already adopted lost", localKilled: true, liveness: session.LiveLost},
		{name: "already adopted archived", localKilled: true, liveness: session.LiveArchived},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHome(t)
			inst := instanceWithFakeBackend(t, "killed-retry")
			if tc.localKilled {
				inst.MarkUserKilled()
			}
			inst.SetInFlightOpForTest(session.OpKilling)

			data := inst.ToInstanceData()
			data.UserKilled = true
			data.InFlightOp = session.OpReplacing
			data.Liveness = tc.liveness

			h.updateInstanceFromSnapshot(inst, data)

			require.Equal(t, session.OpKilling, inst.GetInFlightOp(),
				"a tombstone poll must preserve the retry's optimistic kill fence")
			require.False(t, inst.CanKill(), "the active retry must not expose a duplicate kill action")
		})
	}
}

// instanceWithFakeBackend builds an instance backed by FakeBackend, marked
// Started and Running. Used by metadata-tick tests to exercise the loop body
// without spinning up real tmux sessions.
func instanceWithFakeBackend(t *testing.T, title string) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   title,
		Path:    t.TempDir(),
		Program: "claude",
	})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Running)
	return inst
}

// TestReconcileSnapshot_MirrorsStatusOntoExistingRow is the TUI half of the
// #960 PR 5 move: the TUI no longer computes status (runMetadataTick is gone) —
// it renders the daemon's authoritative status straight from the Snapshot. A row
// whose live status differs from the snapshot's must be updated in place to the
// snapshot value, with no tmux probe of its own.
func TestReconcileSnapshot_MirrorsStatusOntoExistingRow(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "a") // starts Running, started=true
	h.store.AddInstance(inst)

	// The daemon's snapshot reports this session is now Lost. The TUI must adopt
	// the daemon's liveness verbatim — it does not re-derive it from a local probe.
	data := inst.ToInstanceData()
	data.Liveness = session.LiveLost

	changed := h.reconcileSnapshot([]session.InstanceData{data})

	assert.True(t, changed, "mirroring a new liveness must report a change so the sidebar repaints")
	assert.Equal(t, session.Lost, inst.GetStatus(),
		"the TUI must render the daemon's snapshot liveness, not compute its own")
}

// TestReconcileSnapshot_LeavesTransientOpAlone guards the #1195 structural
// property: a row the TUI owns mid-kill (local OpKilling) keeps its op through a
// reconcile even though the daemon liveness is applied. A terminal snapshot
// clears kill by removing the row; a non-terminal liveness write can't touch the
// separate local op axis, so the composed status stays Deleting — replacing the
// old isTransientStatus skip.
func TestReconcileSnapshot_LeavesTransientOpAlone(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "a")
	inst.SetInFlightOpForTest(session.OpKilling)
	h.store.AddInstance(inst)

	data := inst.ToInstanceData()
	data.Liveness = session.LiveReady // daemon doesn't know about the in-flight kill
	data.InFlightOp = session.OpNone

	h.reconcileSnapshot([]session.InstanceData{data})

	assert.Equal(t, session.OpKilling, inst.GetInFlightOp(),
		"a reconcile liveness write must not touch the local kill op")
	assert.Equal(t, session.Deleting, inst.GetStatus(),
		"a mid-teardown row must keep its Deleting marker through a reconcile")
}

// TestReconcileSnapshot_IdentityUsesStableID guards the #1195 identity fix: the
// reconcile decides "same session" vs "title reused" (#765) by the stable
// per-session ID, not CreatedAt equality (the audit's identity-by-circumstance
// gotcha). It also verifies the legacy fallback: records without an ID still use
// CreatedAt, exactly as before, so mixed old/new records reconcile correctly.
func TestReconcileSnapshot_IdentityUsesStableID(t *testing.T) {
	t1 := time.Date(2026, 7, 4, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 7, 4, 11, 0, 0, 0, time.UTC)

	// stubBuilder records swap builds and returns a fresh fake-backed instance
	// carrying the snapshot record's identity (no real tmux/worktree — the #961
	// reattach-flake lesson).
	stubBuilder := func(t *testing.T, built *[]session.InstanceData) func() {
		return SetInstanceBuilderForTest(func(d session.InstanceData) (*session.Instance, error) {
			*built = append(*built, d)
			inst, err := session.NewInstance(session.InstanceOptions{Title: d.Title, Path: t.TempDir(), Program: "test"})
			require.NoError(t, err)
			inst.SetBackend(session.NewFakeBackend())
			inst.SetStartedForTest(true)
			inst.ID = d.ID
			inst.CreatedAt = d.CreatedAt
			return inst, nil
		})
	}
	makeStored := func(t *testing.T, h *home, id, title string, created time.Time) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
		require.NoError(t, err)
		inst.SetBackend(session.NewFakeBackend())
		inst.SetStartedForTest(true)
		inst.SetStatusForTest(session.Running)
		inst.ID = id
		inst.CreatedAt = created
		h.store.AddInstance(inst)
		return inst
	}

	cases := []struct {
		name        string
		storedID    string
		storedAt    time.Time
		snapID      string
		snapAt      time.Time
		wantSwapped bool
	}{
		// ID authoritative: different ID is a title reuse even when CreatedAt matches.
		{"different id -> swap despite equal CreatedAt", "id-A", t1, "id-B", t1, true},
		// ID authoritative: same ID is the same session even when CreatedAt drifted.
		{"same id -> no swap despite differing CreatedAt", "id-A", t1, "id-A", t2, false},
		// Legacy fallback: no IDs on either side -> CreatedAt decides (prior behavior).
		{"legacy no ids, differing CreatedAt -> swap", "", t1, "", t2, true},
		{"legacy no ids, equal CreatedAt -> no swap", "", t1, "", t1, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHome(t)
			var built []session.InstanceData
			restore := stubBuilder(t, &built)
			defer restore()

			stored := makeStored(t, h, tc.storedID, "worker", tc.storedAt)
			h.reconcileSnapshot([]session.InstanceData{
				{ID: tc.snapID, Title: "worker", CreatedAt: tc.snapAt, Status: session.Ready},
			})

			got := h.store.GetInstanceByTitle("worker")
			require.NotNil(t, got)
			if tc.wantSwapped {
				require.Len(t, built, 1, "a title reuse must rebuild (swap) the row")
				require.NotSame(t, stored, got, "swap must replace the stale pointer")
			} else {
				require.Empty(t, built, "same session must update in place, not swap")
				require.Same(t, stored, got, "same session must keep its pointer")
			}
		})
	}
}

// TestImportRemoteHookSessionsAddsListCmdSessions removed — the remote-hook
// enumeration/import path (list_cmd, SetRemoteImporterForTest,
// ListRemoteHookInstanceData, importRemoteHookSessions, RemoteMeta) was deleted
// in the provision-and-expose migration. // #1592 Phase 4 PR7

// #5803: the daemon publishes a pending create before its worktree exists.
// That empty path is an expected transient and must not warn; the same empty
// path on a record with no create in flight is a real fault and still does.
func TestAddInstanceFromSnapshot_EmptyWorktreePath(t *testing.T) {
	pending := session.InstanceData{
		ID: session.NewInstanceID(), Title: "hello", Path: "/repo", Program: "claude",
		Status: session.Loading, Liveness: session.LiveReady, InFlightOp: session.OpCreating,
		Worktree: session.GitWorktreeData{RepoPath: "/repo"},
	}
	require.True(t, snapshotAwaitingWorktree(pending))

	h := newTestHome(t)
	require.False(t, h.addInstanceFromSnapshot(pending), "deferred, not added")
	require.Nil(t, h.store.GetInstanceByTitle("hello"))

	for _, live := range []session.Liveness{session.LiveReady, session.LiveRunning} {
		fault := pending
		fault.InFlightOp = session.OpNone
		fault.Liveness = live
		require.False(t, snapshotAwaitingWorktree(fault), "liveness %v with no create in flight is a fault", live)
	}

	withPath := pending
	withPath.Worktree.WorktreePath = "/repo/wt"
	require.False(t, snapshotAwaitingWorktree(withPath))
}

// An already-open row follows how its kill is going (#8381): only a rebuild used
// to pick the daemon's account of it up.
func TestSnapshotReconcilesPendingKill(t *testing.T) {
	h := newTestHome(t)
	inst := instanceWithFakeBackend(t, "stuck")
	data := inst.ToInstanceData()
	data.UserKilled = true
	data.KillPending = &session.KillPendingData{
		State: session.KillPendingFailing, Failures: 7, LastCause: "timed out", Remedy: "run `af x`",
	}

	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	require.Equal(t, data.KillPending, inst.KillPendingSnapshot())
	require.False(t, h.updateInstanceFromSnapshot(inst, data), "an unchanged kill is not a repaint")
	require.ErrorContains(t, interactiveGuard(inst), "pending deletion — run `af x`")

	data.KillPending = &session.KillPendingData{State: session.KillPendingFailing, Failures: 8}
	require.True(t, h.updateInstanceFromSnapshot(inst, data))
	require.Equal(t, 8, inst.KillPendingSnapshot().Failures)
}
