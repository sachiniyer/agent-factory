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

	path, _, err := manager.RestoreSession(RestoreSessionRequest{
		Title: inst.Title, RepoID: repoID, ID: inst.ID,
	})
	require.NoError(t, err)
	require.NotEmpty(t, path)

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
