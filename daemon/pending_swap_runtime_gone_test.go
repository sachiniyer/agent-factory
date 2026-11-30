package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// pendingSwapReadyFixture stages the exact #8022 blind spot: a committed
// MANUAL account swap whose replacement delivery failed and left the durable
// pending record on a row that still projects Started + LiveRunning — the state
// a post-reboot row reloads to while its backing tmux session is gone. alive
// selects what the next probe answers: false is the conclusive-absence arm
// (probeAbsent) the fix acts on, true the answered-alive arm it must leave
// alone.
func pendingSwapReadyFixture(t *testing.T, alive bool) (*Manager, string, *session.Instance, *limitResumeBackend) {
	t.Helper()
	m, repo, inst, backend := newAutoResumeManager(t, "", alive, "continue", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "personal")
	inst.Account = "work"
	inst.ClearLimitReached()
	prepareHandoffTargetPreflight(t, inst)

	backend.sendPromptErr = errors.New("delivery interrupted")
	_, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.ErrorContains(t, err, "delivery interrupted")
	require.True(t, isMutationCommitted(err), "the swap's identity checkpoint must have committed")
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the stranded delivery must leave the committed swap pending")
	require.True(t, inst.Started())
	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"the fixture must project the blind live liveness the bug reports")

	backend.mu.Lock()
	backend.sendPromptErr = nil
	backend.mu.Unlock()
	return m, repo, inst, backend
}

// TestNotePendingSwapRuntimeGoneRecordsConclusiveDeath is the NOT-BLIND half
// of #8022: a conclusive absence answer is observed and recorded Lost by the
// same poll tick whose pending-swap skip used to hide it — and the record
// lands durably so a restart converges to Lost instead of reloading the
// fabricated Ready.
func TestNotePendingSwapRuntimeGoneRecordsConclusiveDeath(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, false)

	m.notePendingSwapRuntimeGone(repo, daemonInstanceKey(repo, inst.Title), inst)

	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"a conclusive absence must be recorded Lost under the pending swap")
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the committed swap record survives — its recovery owns the row now")
	saved := persistedInstanceByTitle(t, repo, inst.Title)
	require.Equal(t, session.LiveLost, saved.Liveness,
		"the durable record must carry the death so a restart cannot reload the blind Ready")
	require.NotNil(t, saved.PendingAccountSwap,
		"the durable record must keep the committed swap that owns recovery")
}

// TestNotePendingSwapRuntimeGoneKeepsALiveCheckpoint is the no-regression
// half: an answered-alive probe leaves the checkpointed liveness exactly where
// the skip kept it — the observation never rewrites what the swap recorded.
func TestNotePendingSwapRuntimeGoneKeepsALiveCheckpoint(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, true)

	m.notePendingSwapRuntimeGone(repo, daemonInstanceKey(repo, inst.Title), inst)

	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"a live answer must not disturb the checkpointed liveness")
	saved := persistedInstanceByTitle(t, repo, inst.Title)
	require.Equal(t, session.LiveRunning, saved.Liveness)
}

// TestNotePendingSwapRuntimeGoneDefersToTheScheduler pins the ownership gate
// (#8022 N1): a pending swap the scheduler itself re-admits — a retriable
// verdict on a live manual row, or any non-uncommitted limit-parked one — is
// mid-flight, not orphaned. The probe may still answer conclusive-absent, but
// ResumeLimitedSessions owns the retirement this tick; recording Lost first
// would steal the row from its automatic owner.
func TestNotePendingSwapRuntimeGoneDefersToTheScheduler(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, false)
	from, to, pending := inst.PendingAccountSwap()
	require.True(t, pending)
	// Retire the unconfirmed verdict for a positively-missed one: that is the
	// exact half of the durable record the scheduler's admission reads.
	require.NoError(t, inst.RecordPendingAccountSwapNoticeDelivery(from, to, session.PromptNotDelivered))

	m.notePendingSwapRuntimeGone(repo, daemonInstanceKey(repo, inst.Title), inst)

	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"a scheduler-owned row must not be moved even on conclusive absence — its owner retries it this tick")
}

// TestRefreshStatuses_AutomaticSwapRecordedDeadKeepsTheRecoveryDoor pins the
// #8022 review finding: a pending swap on a recorded-dead row is
// transaction-owned under ANY swap kind — an ordinary probe answering alive
// must not undo the recorded death and strand an AUTOMATIC swap on
// Running + pending (restore-ineligible, scheduler-ineligible, kill-only).
// The recovery door stays exactly where the strand-guard left it.
func TestRefreshStatuses_AutomaticSwapRecordedDeadKeepsTheRecoveryDoor(t *testing.T) {
	manager, repoID, inst, backend := deadCommittedSwapFixture(t)
	// The committed retry's respawn left a live replacement behind when its
	// notice failed — the strand-guard recorded Lost over it.
	backend.mu.Lock()
	backend.alive = true
	backend.mu.Unlock()
	persistedBefore := persistedInstanceByTitle(t, repoID, inst.Title).Liveness

	manager.refreshInstanceStatus(repoID, inst)

	require.Equal(t, session.LiveLost, inst.GetLiveness(),
		"a live answer must not undo the recorded death on a pending-swap row — only its own recovery door may")
	if _, _, pending := inst.PendingAccountSwap(); !pending {
		t.Fatal("the poll must not touch the committed obligation")
	}
	require.Equal(t, persistedBefore, persistedInstanceByTitle(t, repoID, inst.Title).Liveness,
		"no transition means no durable rewrite — a Running+pending write is the strand the guard removed")
}

// unknownAliveBackend turns the local probe's "no answer" into probeUnknown:
// an unreachable agent server is an error, never an absence — the arm the fix
// must keep silent (an ambiguous probe keeps today's behaviour).
type unknownAliveBackend struct {
	*limitResumeBackend
}

func (b *unknownAliveBackend) IsAlive(*session.Instance) (bool, error) {
	return false, errors.New("agent server unreachable")
}

// TestNotePendingSwapRuntimeGoneStaysSilentOnAmbiguousProbe pins the
// unanswered/ambiguous arm: probeUnknown and probeAlive both leave the row
// untouched — only a conclusive answer may move it.
func TestNotePendingSwapRuntimeGoneStaysSilentOnAmbiguousProbe(t *testing.T) {
	m, repo, inst, backend := pendingSwapReadyFixture(t, true)
	inst.SetBackend(&unknownAliveBackend{backend})

	m.notePendingSwapRuntimeGone(repo, daemonInstanceKey(repo, inst.Title), inst)

	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"an ambiguous probe must keep the checkpoint — never guess a death")
}

// TestNotePendingSwapRuntimeGoneYieldsToAFenceAndToItself pins the two
// cheap guards: a row under an in-flight op belongs to that op's writer, a
// not-started row is the wedge's own territory, and a row already recorded
// Lost has nothing left to converge.
func TestNotePendingSwapRuntimeGoneYieldsToAFenceAndToItself(t *testing.T) {
	m, repo, inst, _ := pendingSwapReadyFixture(t, false)
	inst.SetInFlightOpForTest(session.OpReplacing)
	m.notePendingSwapRuntimeGone(repo, daemonInstanceKey(repo, inst.Title), inst)
	require.Equal(t, session.LiveRunning, inst.GetLiveness(),
		"an in-flight op owns the row — the poll observation must not race it")

	m2, repo2, inst2, _ := pendingSwapReadyFixture(t, false)
	inst2.SetStartedForTest(false)
	m2.notePendingSwapRuntimeGone(repo2, daemonInstanceKey(repo2, inst2.Title), inst2)
	require.Equal(t, session.LiveRunning, inst2.GetLiveness(),
		"a not-started row is the wedge's own territory — untouched")

	m3, repo3, inst3, _ := pendingSwapReadyFixture(t, false)
	m3.notePendingSwapRuntimeGone(repo3, daemonInstanceKey(repo3, inst3.Title), inst3)
	require.Equal(t, session.LiveLost, inst3.GetLiveness())
	before := persistedInstanceByTitle(t, repo3, inst3.Title)
	m3.notePendingSwapRuntimeGone(repo3, daemonInstanceKey(repo3, inst3.Title), inst3)
	require.Equal(t, session.LiveLost, inst3.GetLiveness(),
		"a second observation on a converged row is a no-op")
	require.Equal(t, before.UpdatedAt, persistedInstanceByTitle(t, repo3, inst3.Title).UpdatedAt,
		"the no-op arm must not rewrite the durable record")
}
