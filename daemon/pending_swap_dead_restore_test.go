package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// deadCommittedSwapFixture builds the #8022 shape: a pending account swap the
// scheduler itself committed — incoming account already the session's Account,
// replacement panes launched, delivery verdict could-not-confirm — on a row
// whose runtime is now provably gone and whose liveness record says so
// (LiveLost). The first scheduler pass commits the transaction against a live
// backend and fails its send; the fixture then flips the row dead so the retry
// must prove absence rather than trust the record.
func deadCommittedSwapFixture(t *testing.T) (*Manager, string, *session.Instance, *limitResumeBackend) {
	t.Helper()
	manager, repoID, inst, backend := newAutoResumeManager(t, "", true, "finish the migration", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, manager, "work")
	backend.mu.Lock()
	backend.sendPromptErr = errors.New("delivery interrupted")
	backend.mu.Unlock()
	manager.ResumeLimitedSessions()
	from, to, pending := inst.PendingAccountSwap()
	if !pending || to != "work" || inst.Account != to {
		t.Fatalf("fixture must hold a committed pending swap to work, got (%q,%q,%v) account=%q",
			from, to, pending, inst.Account)
	}
	// The runtime dies AFTER the transaction commits — the wedge #8022 names.
	backend.mu.Lock()
	backend.alive = false
	backend.sendPromptErr = nil
	backend.mu.Unlock()
	inst.SetStatusForTest(session.Lost)
	if got := inst.GetLiveness(); got != session.LiveLost {
		t.Fatalf("fixture liveness = %v, want Lost", got)
	}
	return manager, repoID, inst, backend
}

// TestResumeFromLimit_CommittedSwapOnDeadRowRetriesSwap pins the alreadySet
// admission (#8022): a committed swap whose recorded liveness is Lost/Dead no
// longer passes !LimitReached && !manual, but the transaction — not the limit
// — owns the retry, so a conclusive absence must still reach the respawn arm.
// On master the gate returns resumeNotPerformed before probing: no respawn,
// no delivery, pending record intact.
func TestResumeFromLimit_CommittedSwapOnDeadRowRetriesSwap(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	key := daemonInstanceKey(repoID, inst.Title)
	swap := committedAccountSwap(inst)
	require.NotNil(t, swap, "committed swap must be visible to the retry gate")

	unlock := manager.lockTarget(repoID, inst.Title)
	defer unlock()
	opLock := manager.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	outcome, _, err := manager.resumeFromLimitLockedOutcome(repoID, key, inst, inst.Title, swap, false)
	require.NoError(t, err)
	require.Equal(t, resumePerformed, outcome,
		"a committed swap on a recorded-dead row must reach its own retry, not the !LimitReached refusal")

	_, respawns, prompts := backend.snapshot()
	require.Equal(t, 2, respawns, "one launch respawn plus one retry respawn")
	require.Len(t, prompts, 1, "the committed swap's notice delivered exactly once")
	require.Contains(t, prompts[0], `claude account "work"`)
	if _, _, pending := inst.PendingAccountSwap(); pending {
		t.Fatal("successful committed retry retained the pending swap")
	}
}

// TestResumeFromLimit_CommittedSwapDeadRowRespawnFailureRestoresLost pins the
// dead arm of restorePendingLiveness (#8022): when the committed retry's
// respawn fails, the row must get back the liveness it recorded — LiveLost —
// never a fabricated LimitReached wall that would make the scheduler
// re-admit a swap whose runtime is gone.
func TestResumeFromLimit_CommittedSwapDeadRowRespawnFailureRestoresLost(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	key := daemonInstanceKey(repoID, inst.Title)
	backend.mu.Lock()
	backend.respawnErr = errors.New("tmux spawn failed")
	backend.mu.Unlock()

	swap := committedAccountSwap(inst)
	require.NotNil(t, swap)

	unlock := manager.lockTarget(repoID, inst.Title)
	defer unlock()
	opLock := manager.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	outcome, _, err := manager.resumeFromLimitLockedOutcome(repoID, key, inst, inst.Title, swap, false)
	require.Error(t, err, "a failed committed respawn must surface, not settle")
	require.Equal(t, resumeNotPerformed, outcome)

	_, respawns, _ := backend.snapshot()
	require.Equal(t, 2, respawns, "the committed retry must attempt its respawn")
	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"a failed committed retry restores the recorded death, not a fabricated wall")
	require.False(t, inst.LimitReached(),
		"reparkLimitUnderResumeFence must not manufacture quota evidence for a dead row")
	if _, to, pending := inst.PendingAccountSwap(); !pending || to != "work" {
		t.Fatalf("failed retry must retain the committed obligation, got (%q,%v)", to, pending)
	}
}

// TestRestoreSession_PendingSwapCommittedDeadRowRetries pins the committed arm
// of restorePendingSwapLostSession (#8022): `af sessions restore` on a row
// whose runtime died mid-transaction converges through the committed swap's
// own retry — re-spawn under the COMMITTED account — never the plain Lost
// restore that would rebuild under the swapped-away identity.
func TestRestoreSession_PendingSwapCommittedDeadRowRetries(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err)

	_, respawns, prompts := backend.snapshot()
	require.Equal(t, 2, respawns, "restore must drive the committed swap's respawn")
	require.Len(t, prompts, 1, "the committed notice delivered exactly once")
	if _, _, pending := inst.PendingAccountSwap(); pending {
		t.Fatal("committed restore left the pending swap pending")
	}
}

// TestRestoreSession_PendingSwapUncommittedDeadRowRefuses pins the uncommitted
// arm (#8022): a record whose To never became the session's Account cannot say
// which side owns recovery, so restore refuses and names ONLY the exits this
// row admits — the --delivered attestation while its verdict is confirmable,
// and kill — never a retry for a swap it cannot prove committed.
func TestRestoreSession_PendingSwapUncommittedDeadRowRefuses(t *testing.T) {
	manager, repoID, inst, _ := deadCommittedSwapFixture(t)
	from, to, _ := inst.PendingAccountSwap()
	// Break the commitment invariant: the record's To never landed as Account.
	inst.Account = "stale-" + to

	_, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.Error(t, err)
	msg := err.Error()
	require.Contains(t, msg, "never committed")
	require.Contains(t, msg, "retry-limit --delivered",
		"a confirmable verdict still admits the --delivered attestation")
	require.Contains(t, msg, "sessions kill")
	require.NotContains(t, msg, "handoff --account",
		"must not advertise a retry the row cannot prove is committed")

	// A verdict the row can no longer confirm retires --delivered too.
	require.NoError(t, inst.RecordPendingAccountSwapNoticeDelivery(from, to, session.PromptNotDelivered))
	_, _, err = manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "--delivered")
	require.Contains(t, err.Error(), "sessions kill",
		"kill is the exit every uncommitted record still admits")
	require.False(t, strings.Contains(err.Error(), "never committed") && inst.Account == to,
		"the refusal must not call a landed commitment uncommitted")
}

// TestConfirmHandoffDelivery_DeadSwapRowRetiresDeliveryOnly pins the confirm
// probe bypass and its bound (#8022 N3): --delivered on a row already recorded
// Lost/Dead retires ONLY the delivery obligation — the recorded liveness and
// the startup-unknown marker stand, gated on runtime proof nothing else can
// supply. On master the probe refuses outright: a dead runtime "could not be
// confirmed live".
func TestConfirmHandoffDelivery_DeadSwapRowRetiresDeliveryOnly(t *testing.T) {
	manager, repoID, inst, _ := deadCommittedSwapFixture(t)
	inst.MarkStartupStateUnknown()

	performed, err := manager.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err)
	require.True(t, performed, "--delivered must retire the delivery obligation on a recorded-dead row")

	if _, _, pending := inst.PendingAccountSwap(); pending {
		t.Fatal("--delivered left the delivery obligation pending")
	}
	require.True(t, inst.StartupStateUnknown(),
		"--delivered may not clear startup-unknown on a dead row — only runtime proof may")
	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"--delivered may not repaint the recorded death")
}

// TestResumeFromLimit_DeadOriginSwapNoticeFailurePersistsLost pins the
// strand-guard's durability (#8022 review): an automatic committed swap
// retried from a recorded death whose respawn succeeds but whose notice send
// fails must persist the restored Lost — the respawn arm already wrote
// LiveRunning, so an in-memory-only restore reloads as Running+pending after
// a restart, the exact strand the guard removes.
func TestResumeFromLimit_DeadOriginSwapNoticeFailurePersistsLost(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	key := daemonInstanceKey(repoID, inst.Title)
	backend.mu.Lock()
	backend.sendPromptErr = errors.New("notice send failed")
	backend.mu.Unlock()

	swap := committedAccountSwap(inst)
	require.NotNil(t, swap)

	unlock := manager.lockTarget(repoID, inst.Title)
	defer unlock()
	opLock := manager.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	outcome, _, err := manager.resumeFromLimitLockedOutcome(repoID, key, inst, inst.Title, swap, false)
	require.Error(t, err, "a failed notice delivery must surface")
	require.Equal(t, resumeNotPerformed, outcome)

	_, respawns, _ := backend.snapshot()
	require.Equal(t, 2, respawns, "the dead row's retry respawned before its notice failed")
	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"the strand-guard restores the recorded death on a post-respawn failure")
	if _, to, pending := inst.PendingAccountSwap(); !pending || to != "work" {
		t.Fatalf("failed retry must retain the committed obligation, got (%q,%v)", to, pending)
	}
	saved := persistedInstanceByTitle(t, repoID, inst.Title)
	require.Equal(t, session.LiveLost, saved.Liveness,
		"the restored death must be durable before the fence drops — else restart reloads Running+pending, the strand this guard removes")
	require.NotNil(t, saved.PendingAccountSwap,
		"the committed obligation must survive on disk too")
}

// TestResumeFromLimit_DeadOriginSwapProbeAliveSettlesRunning pins the
// already-live arm (#8022 review): a dead-origin automatic retry whose probe
// answers alive runs no respawn, so restorePendingLiveness never settles —
// after the notice delivers, the row must publish the live answer both the
// probe and the delivery proved, not persist a dead row with its pending
// swap already cleared.
func TestResumeFromLimit_DeadOriginSwapProbeAliveSettlesRunning(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	key := daemonInstanceKey(repoID, inst.Title)
	// The recorded death lied — the runtime answers alive.
	backend.mu.Lock()
	backend.alive = true
	backend.mu.Unlock()

	swap := committedAccountSwap(inst)
	require.NotNil(t, swap)

	unlock := manager.lockTarget(repoID, inst.Title)
	defer unlock()
	opLock := manager.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	outcome, _, err := manager.resumeFromLimitLockedOutcome(repoID, key, inst, inst.Title, swap, false)
	require.NoError(t, err)
	require.Equal(t, resumePerformed, outcome)

	_, respawns, prompts := backend.snapshot()
	require.Equal(t, 1, respawns, "a probe-alive retry delivers without respawning")
	require.Len(t, prompts, 1, "the committed swap's notice delivered exactly once")
	if _, _, pending := inst.PendingAccountSwap(); pending {
		t.Fatal("successful delivery retained the pending swap")
	}
	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"a delivered dead-origin retry publishes the live answer, not the stale recorded death")
	require.Equal(t, session.LiveRunning, persistedInstanceByTitle(t, repoID, inst.Title).Liveness,
		"the settled live answer must be durable")
}

// TestRestoreSession_StartupUnknownDeadRowProbe pins the explicit recovery
// door (#8022 review): after --delivered retires a dead row's pending swap
// under the startup-unknown marker, restore is the inspection the marker
// waits for — a probe-alive answer resolves the marker and heals the row,
// while any other answer refuses honestly and leaves kill as the exit.
func TestRestoreSession_StartupUnknownDeadRowProbe(t *testing.T) {
	t.Run("probe alive heals", func(t *testing.T) {
		manager, repoID, inst, backend := deadCommittedSwapFixture(t)
		inst.MarkStartupStateUnknown()
		// Retire the delivery obligation the way --delivered does on a dead row.
		performed, err := manager.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
			Title: inst.Title, RepoID: repoID, ID: inst.ID,
		})
		require.NoError(t, err)
		require.True(t, performed)
		// The runtime answers after all — the recorded death and the marker
		// both stood only for want of a probe.
		backend.mu.Lock()
		backend.alive = true
		backend.mu.Unlock()

		_, _, err = manager.RestoreSession(RestoreSessionRequest{
			Title: inst.Title, RepoID: repoID, ID: inst.ID,
		})
		require.NoError(t, err)
		require.False(t, inst.StartupStateUnknown(),
			"a live probe answer is the proof the marker waits for")
		require.Equal(t, session.LiveRunning, inst.GetLiveness(),
			"the probe-backed restore heals the recorded death")
		saved := persistedInstanceByTitle(t, repoID, inst.Title)
		require.Equal(t, session.LiveRunning, saved.Liveness)
		require.False(t, saved.StartupStateUnknown)
	})

	t.Run("probe absent refuses honestly", func(t *testing.T) {
		manager, repoID, inst, _ := deadCommittedSwapFixture(t)
		inst.MarkStartupStateUnknown()
		performed, err := manager.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
			Title: inst.Title, RepoID: repoID, ID: inst.ID,
		})
		require.NoError(t, err)
		require.True(t, performed)

		_, _, err = manager.RestoreSession(RestoreSessionRequest{
			Title: inst.Title, RepoID: repoID, ID: inst.ID,
		})
		require.Error(t, err, "silence under the recorded name cannot prove the runtime is gone")
		require.Contains(t, err.Error(), "inspect",
			"the refusal names the inspection the marker waits for")
		require.True(t, inst.StartupStateUnknown(),
			"the marker stands while no proof exists")
		require.Equal(t, session.LiveLost, inst.GetLiveness())
	})
}

// TestRestoreSession_StartupUnknownRebuildTeardownPendingRefusesHeal pins the
// collision the heal arm introduced with the session layer's rebuild-teardown
// coercion (#5371 review): a row stacked with both StartupStateUnknown and
// RebuildTeardownPending answers the operator probe alive (a stale pane bound
// to the deleted inode the rebuild replaced can answer), but the session layer
// silently holds that positive observation as LiveLost. Pre-fix the heal
// discarded the coerced transition's nil error, cleared all loss/startup
// bookkeeping, persisted {LiveLost, Started=true, StartupStateUnknown=false},
// and reported success on a row that was still Lost with an undischarged
// teardown obligation. The heal must refuse — naming the pending teardown the
// way RuntimeActionHandoff does — and leave the row's bookkeeping intact for
// recover/resume, the teardown's owner.
func TestRestoreSession_StartupUnknownRebuildTeardownPendingRefusesHeal(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	inst.MarkStartupStateUnknown()
	// Retire the delivery obligation the way --delivered does on a dead row, so
	// restore routes past restorePendingSwapLostSession to the heal arm.
	performed, err := manager.confirmHandoffDelivery(ConfirmHandoffDeliveryRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err)
	require.True(t, performed)

	// Arm the committed stale-pane teardown obligation the way a failed
	// committed-swap restore retry does (daemon/limit.go stacks this exact row
	// shape on ErrAccountSwapAgentTeardownBlind): the rebuild's discharge never
	// landed, so the flag stays set and the session layer coerces any positive
	// liveness observation back to LiveLost (session/transition.go).
	inst.SetRebuildTeardownNotify(manager.rebuildTeardownNotify(repoID))
	require.NoError(t, inst.SetRebuildTeardownPending(true))

	// The recorded binding answers alive — the trap. A pane bound to the DELETED
	// inode the rebuild replaced still answers as.Alive() (the operator probe is
	// in-process), so probeLivenessForOperator returns probeAlive on evidence
	// the session layer rules inadmissible.
	backend.mu.Lock()
	backend.alive = true
	backend.mu.Unlock()

	_, _, err = manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.Error(t, err, "the heal must refuse, not report success on a still-Lost row")
	require.Contains(t, err.Error(), "teardown",
		"the refusal names the pending teardown obligation, as RuntimeActionHandoff does")
	require.Contains(t, err.Error(), "recovery finish",
		"the refusal points at recover/resume, the teardown's owner")

	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"the row stays Lost — the heal did not land a liveness it cannot prove")
	require.True(t, inst.RebuildTeardownPending(),
		"the teardown obligation stays armed — the heal did not discharge it")
	require.True(t, inst.StartupStateUnknown(),
		"the marker stands — the heal refused before resolving startup state, so the row keeps its suppress-retries door")
}
