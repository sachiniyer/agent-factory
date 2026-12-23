package daemon

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// withFrozenClock swaps the pause-poll clock (#1160) for a deterministic one so
// lease-expiry assertions never race real time. It returns a setter to advance
// the fake now, and registers cleanup.
func withFrozenClock(t *testing.T) func(d time.Duration) {
	t.Helper()
	// A fixed, non-zero base — time.Now()'s actual value is irrelevant to the
	// lease math, only deltas are.
	base := time.Unix(1_700_000_000, 0)
	cur := base
	prev := nowFunc
	nowFunc = func() time.Time { return cur }
	t.Cleanup(func() { joinIdlePauseSweep(); nowFunc = prev })
	return func(d time.Duration) { cur = cur.Add(d) }
}

// TestRefreshStatuses_PausedInstanceSkipsProbe is the #1160 scope guard: while
// instance X's poll is paused (a TUI attached full-screen), a RefreshStatuses
// pass must NOT run the full snapshot probe or transition X, while an unpaused
// sibling Y in the same manager IS refreshed as normal. X carries a LIVE
// backend so the conclusive-absence observation the pause still permits
// (#8024) answers alive and leaves it untouched.
func TestRefreshStatuses_PausedInstanceSkipsProbe(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	// attached-x answers the liveness probe alive; sibling-y's backend is dead,
	// so an unpaused refresh marks it Lost. seedDiskInstance overwrites the
	// per-repo file, so only the last seed persists — we assert in-memory
	// status, which holds both instances independently.
	registerStarted(t, manager, repoID, repoPath, "attached-x", session.NewFakeBackend(), true, session.Running)
	registerStarted(t, manager, repoID, repoPath, "sibling-y", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)

	manager.PauseStatusPollFor(repoID, "attached-x", "", "")

	manager.RefreshStatuses()

	x := manager.instances[daemonInstanceKey(repoID, "attached-x")]
	if got := x.GetStatus(); got != session.Running {
		t.Fatalf("paused live instance status = %v, want Running untouched (its full probe must be skipped)", got)
	}
	y := manager.instances[daemonInstanceKey(repoID, "sibling-y")]
	if got := y.GetStatus(); got != session.Lost {
		t.Fatalf("unpaused sibling status = %v, want Lost — the pause must affect ONLY the attached instance", got)
	}
}

// TestRefreshStatuses_PausedDeadInstanceMarkedLost is the #8024 contract: a
// paused instance whose tmux is provably DEAD is marked Lost even while
// attached — the pause suppresses capture-pane traffic, not the conclusive
// absence observation. The record leaves the row's live projection and opens
// the lost-restore door in the same tick (see the lease test for the
// ambiguous-probe arm, which stays unchanged).
func TestRefreshStatuses_PausedDeadInstanceMarkedLost(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	registerStarted(t, manager, repoID, repoPath, "dead-but-paused", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)

	manager.PauseStatusPollFor(repoID, "dead-but-paused", "", "")

	manager.RefreshStatuses()

	inst := manager.instances[daemonInstanceKey(repoID, "dead-but-paused")]
	if got := inst.GetStatus(); got != session.Lost {
		t.Fatalf("paused dead instance status = %v, want Lost — a conclusive absence must be observed under the pause (#8024)", got)
	}
	if !lostSessionWantsRestore(inst.LifecycleView()) {
		t.Fatal("the recorded Lost row must open the ordinary lost-restore door")
	}
}

// TestRefreshStatuses_IDPauseDoesNotTransferToSameTitleReplacement is the
// daemon half of #2358. A heartbeat retained by an old attached session must
// not blind a different session that later reuses its title. The replacement's
// dead backend is therefore probed and marked Lost immediately, while the old
// ID-keyed lease remains independently resumable.
func TestRefreshStatuses_IDPauseDoesNotTransferToSameTitleReplacement(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	original := registerStarted(t, manager, repoID, repoPath, "reused", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)
	manager.PauseStatusPollFor(repoID, original.Title, original.ID, "")

	replacement := registerStarted(t, manager, repoID, repoPath, "reused", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)
	if original.ID == replacement.ID {
		t.Fatal("replacement must have a distinct stable ID")
	}

	if manager.isPollPaused(repoID, replacement.Title, replacement.ID) {
		t.Fatal("same-title replacement inherited the original session's pause lease")
	}
	manager.RefreshStatuses()
	if got := replacement.GetStatus(); got != session.Lost {
		t.Fatalf("replacement status = %v, want Lost — the old ID's lease must not suppress its probe", got)
	}

	manager.ResumeStatusPollFor(repoID, original.Title, original.ID, "")
	if manager.isPollPaused(repoID, original.Title, original.ID) {
		t.Fatal("the original ID-keyed lease must remain independently resumable")
	}
}

// TestResumeStatusPoll_StaleIDKeepsReplacementLease proves a late detach from
// the old session cannot clear a newer same-title session's lease. Both IDs may
// coexist briefly while attach goroutines settle, so resume deletes exactly one
// stable key rather than the reusable title.
func TestResumeStatusPoll_StaleIDKeepsReplacementLease(t *testing.T) {
	manager, repoID, _ := newStatusTestManager(t)
	manager.PauseStatusPollFor(repoID, "reused", "old-id", "")
	manager.PauseStatusPollFor(repoID, "reused", "new-id", "")

	manager.ResumeStatusPollFor(repoID, "reused", "old-id", "")
	if !manager.isPollPaused(repoID, "reused", "new-id") {
		t.Fatal("stale resume cleared the replacement session's independent lease")
	}
}

// TestRefreshStatuses_ReclaimsExpiredIDLeaseAfterSessionGone pins the bounded
// storage side of ID-keyed leases. A deleted session is never polled again, so
// lazy cleanup in isPollPaused cannot see its key; the refresh sweep must still
// remove the entry once the server-side lease expires.
func TestRefreshStatuses_ReclaimsExpiredIDLeaseAfterSessionGone(t *testing.T) {
	advance := withFrozenClock(t)
	manager, repoID, _ := newStatusTestManager(t)
	manager.PauseStatusPollFor(repoID, "gone", "gone-id", "")
	advance(statusPollLease + time.Second)

	manager.RefreshStatuses()
	manager.pausedMu.Lock()
	_, retained := manager.pausedPolls[statusPollIDKey("gone-id")]
	manager.pausedMu.Unlock()
	if retained {
		t.Fatal("expired stable-ID pause lease was retained after its session disappeared")
	}
}

// TestRefreshStatuses_LeaseExpiryDetectsRealDeath is the crash-safety property:
// a pause is lease-bounded, so a crashed TUI that never sent Resume auto-resumes
// once statusPollLease elapses. Since #8024 a CONCLUSIVE tmux death is detected
// even INSIDE the lease — the conclusive-absence observation is the one probe
// the pause still runs — so the dead instance is marked Lost on the first pass;
// the lease bound still guarantees the pause itself cannot outlive a crashed
// client. The clock is advanced past the lease deterministically instead of
// sleeping.
func TestRefreshStatuses_LeaseExpiryDetectsRealDeath(t *testing.T) {
	advance := withFrozenClock(t)
	manager, repoID, repoPath := newStatusTestManager(t)
	registerStarted(t, manager, repoID, repoPath, "crashed-tui", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)

	manager.PauseStatusPollFor(repoID, "crashed-tui", "", "")

	// Still within the lease: the pause holds, but the conclusive absence is
	// observed anyway — death is no longer hidden until detach or expiry.
	if !manager.isPollPaused(repoID, "crashed-tui", "") {
		t.Fatal("instance should be paused immediately after PauseStatusPoll")
	}
	manager.RefreshStatuses()
	inst := manager.instances[daemonInstanceKey(repoID, "crashed-tui")]
	if got := inst.GetStatus(); got != session.Lost {
		t.Fatalf("within-lease status = %v, want Lost — a conclusive absence must be observed under the pause (#8024)", got)
	}

	// Advance past the lease: the crashed TUI never renewed, so the pause must
	// have lapsed — the crash-safety bound itself is unchanged.
	advance(statusPollLease + time.Second)
	if manager.isPollPaused(repoID, "crashed-tui", "") {
		t.Fatal("pause must auto-expire after statusPollLease — a crashed TUI can never permanently blind the daemon")
	}
	manager.RefreshStatuses()
	if got := inst.GetStatus(); got != session.Lost {
		t.Fatalf("post-lease status = %v, want Lost", got)
	}
}

// TestResumeStatusPoll_ClearsPauseImmediately proves a clean detach resumes
// polling without waiting out the lease: right after Resume, isPollPaused is
// false and a subsequent RefreshStatuses probes the (dead) instance and marks
// it Lost.
func TestResumeStatusPoll_ClearsPauseImmediately(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	registerStarted(t, manager, repoID, repoPath, "detached", deadTmuxBackend{session.NewFakeBackend()}, true, session.Running)

	manager.PauseStatusPollFor(repoID, "detached", "", "")
	if !manager.isPollPaused(repoID, "detached", "") {
		t.Fatal("instance should be paused after PauseStatusPoll")
	}

	manager.ResumeStatusPollFor(repoID, "detached", "", "")
	if manager.isPollPaused(repoID, "detached", "") {
		t.Fatal("ResumeStatusPoll must clear the pause immediately, not wait out the lease")
	}

	manager.RefreshStatuses()
	inst := manager.instances[daemonInstanceKey(repoID, "detached")]
	if got := inst.GetStatus(); got != session.Lost {
		t.Fatalf("status after resume = %v, want Lost — polling must resume immediately on a clean detach", got)
	}
}

// TestControlServer_PauseResumeStatusPoll exercises the RPC handlers directly
// (the reflection-registered surface the TUI calls), proving they delegate to
// the manager: Pause makes isPollPaused true, Resume makes it false, both ack.
func TestControlServer_PauseResumeStatusPoll(t *testing.T) {
	manager, repoID, _ := newStatusTestManager(t)
	server := &controlServer{manager: manager}

	var pauseResp PauseStatusPollResponse
	if err := server.PauseStatusPoll(PauseStatusPollRequest{Title: "s", RepoID: repoID}, &pauseResp); err != nil {
		t.Fatalf("PauseStatusPoll RPC: %v", err)
	}
	if !pauseResp.OK {
		t.Fatal("PauseStatusPoll must ack OK")
	}
	if !manager.isPollPaused(repoID, "s", "") {
		t.Fatal("PauseStatusPoll RPC must pause the instance via the manager")
	}

	var resumeResp ResumeStatusPollResponse
	if err := server.ResumeStatusPoll(ResumeStatusPollRequest{Title: "s", RepoID: repoID}, &resumeResp); err != nil {
		t.Fatalf("ResumeStatusPoll RPC: %v", err)
	}
	if !resumeResp.OK {
		t.Fatal("ResumeStatusPoll must ack OK")
	}
	if manager.isPollPaused(repoID, "s", "") {
		t.Fatal("ResumeStatusPoll RPC must clear the pause via the manager")
	}
}
