package daemon

import (
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// TestCommittedSwapAccountWall_IgnoresTheSubjectRowsInheritedWall is the
// #6915-review wedge: a committed replacement parked at the incoming wall by
// an earlier refusal must not count its own live wall on the next
// re-admission. The live marker has no ordering clock — a no-reset window
// never expires and no retraction defeats it — so counting it makes the
// refusal permanent even after another runtime proves the account usable and
// retracts the stored observations. The retained observation is the fact the
// proof orders against; the live wall is only its projection.
func TestCommittedSwapAccountWall_IgnoresTheSubjectRowsInheritedWall(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "limited", session.NewFakeBackend(), true, session.Running)
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
	inst.ReconcileAccountHandoffSnapshot("work", "", true, &session.AccountSwapData{To: "work"})
	inst.SetInFlightOpForTest(session.OpRespawning)
	// Park at the incoming wall the way an earlier refusal did: no parsed
	// reset — the window that can never expire on its own.
	require.NoError(t, inst.ParkAutomaticAccountSwapAtLimit(time.Time{}, "", session.LimitBanner{}, false))
	swap := committedAccountSwap(inst)
	require.NotNil(t, swap, "the parked row carries a committed pending swap")

	// Sanity: the row really is parked at the incoming identity's wall.
	agent, account, limited := inst.LimitIdentity()
	require.True(t, limited)
	require.Equal(t, tmux.ProgramClaude, agent)
	require.Equal(t, "work", account)

	// A later runtime proved the account usable: the retraction defeats every
	// stored observation of this wall, including the park's own durable
	// record. ProvenAt must postdate the observation's ObservedAt — and must
	// be a timestamp production's usageReadingProof accepts, i.e. a record
	// time not ahead of the read: one nanosecond after the sighting is both
	// strictly newer than the wall and already in the past.
	var observedAt time.Time
	for _, observation := range inst.AccountLimitObservations() {
		if observation.Agent == tmux.ProgramClaude && observation.Account == "work" && observation.ResetAt.IsZero() {
			observedAt = observation.ObservedAt
		}
	}
	require.False(t, observedAt.IsZero(), "the park must have recorded the incoming wall's sighting")
	loadProof := func() (accountLimitEvidence, error) {
		return accountLimitEvidence{Retractions: []session.AccountLimitRetractionData{
			{Agent: tmux.ProgramClaude, Account: "work", ProvenAt: observedAt.Add(time.Nanosecond)},
		}}, nil
	}
	_, _, _, walled, err := manager.committedSwapAccountWall(swap, loadProof, 0, false)
	require.NoError(t, err)
	require.False(t, walled,
		"a committed replacement must not be walled by its own inherited live wall once the evidence is retracted")

	// Without the proof, the row's own stored observation — fail-closed
	// evidence a no-reset wall stands on — keeps it walled. The self-skip
	// removes the unorderable projection, not the durable fact.
	_, _, _, walled, err = manager.committedSwapAccountWall(swap, ledgerBackedEvidence(), 0, false)
	require.NoError(t, err)
	require.True(t, walled,
		"absent a retraction, the parked row's own durable observation still excludes the committed identity")
}

// TestParkCommittedSwapAtIncomingWall_FilesWallUnderCommittedNamespace is the
// #6915-review attribution fix at the daemon boundary: a cross-agent manual
// handoff parked BEFORE its replacement spawned must file the incoming
// account's wall under the committed namespace (codex), not the outgoing
// agent the pane still runs (claude). Pane-derived attribution would exclude
// an unrelated claude account and defeat incomingManualReset's namespace
// match.
func TestParkCommittedSwapAtIncomingWall_FilesWallUnderCommittedNamespace(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "limited", session.NewFakeBackend(), true, session.Running)
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
	swap := &autoAccountSwap{manual: true, agent: tmux.ProgramClaude, accountAgent: tmux.ProgramCodex, to: "work", alreadySet: true}
	inst.ReconcileAccountHandoffSnapshot("work", swap.accountAgent, false, &session.AccountSwapData{
		Manual: true, To: "work", AccountAgent: tmux.ProgramCodex,
		MissionDeliveryStatus: session.PromptCouldNotConfirm,
	})
	inst.SetInFlightOpForTest(session.OpRespawning)

	reset := time.Now().Add(2 * time.Hour)
	err := manager.parkCommittedSwapAtIncomingWall(repoID, daemonInstanceKey(repoID, inst.Title), inst.Title, inst, swap, reset, time.Now().UTC(), "")
	require.Error(t, err, "the park reports the launch refusal")

	agent, account, limited := inst.LimitIdentity()
	require.True(t, limited)
	require.Equal(t, tmux.ProgramCodex, agent,
		"the incoming wall must file under the committed namespace, not the pane's outgoing agent")
	require.Equal(t, "work", account)
	requireAccountLimitObservation(t, inst.AccountLimitObservations(), tmux.ProgramCodex, "work", reset)

	// The durable row the park's settlement wrote carries the same
	// attribution a restart must reload.
	record := recordFor(t, repoID, inst.Title)
	require.NotNil(t, record)
	require.Equal(t, tmux.ProgramCodex, record.LimitAgent)
	require.Equal(t, "work", record.LimitAccount)
}

// TestResumeFromLimit_CommittedSwapRetry_ProofBetweenParksFreesTheSession is
// the #6880 retained-observation wedge driven end-to-end through
// resumeFromLimitOutcome → resumeFromLimitLockedOutcome: a committed swap's
// refused retry re-parks on the incoming wall, and a usage proof recorded
// BETWEEN two refused parks must free the session. Master's park recorded the
// copy as a fresh sighting every refusal, so the second park re-stamped
// ObservedAt past the proof's ProvenAt and the copy could never be retracted —
// the session stayed walled by its own observation forever, and the committed
// identity stayed excluded from every admission.
//
// The evidence loader is stubbed the way the durable reconcile works in
// production: the proof lands between the two parks but only becomes visible
// to the re-admission when the next reconcile lands, one retry later.
func TestResumeFromLimit_CommittedSwapRetry_ProofBetweenParksFreesTheSession(t *testing.T) {
	manager, repoID, inst, backend := wedgedCommittedSwapFixture(t, false)

	// The committed transaction targets the claude "personal" identity. The
	// durable ledger's wall on it was sighted long before this retry — the
	// instant every copy of it must stay anchored to. It carries a reset time:
	// an operator's retry is not held by a wall without one (#8878). The reset
	// is just ahead, so the wall still excludes inside its grace window while
	// the proof below can postdate it, as a retraction must.
	wallSightedAt := time.Now().Add(-time.Hour)
	wallReset := time.Now().Add(20 * time.Millisecond)
	seeded := session.AccountLimitObservationData{
		Agent: tmux.ProgramClaude, Account: "personal", ResetAt: wallReset, ObservedAt: wallSightedAt,
	}
	previous := loadAccountLimitEvidenceForSwap
	t.Cleanup(func() { loadAccountLimitEvidenceForSwap = previous })
	staleEvidence := func() (accountLimitEvidence, error) {
		return accountLimitEvidence{Observations: []session.AccountLimitObservationData{seeded}}, nil
	}
	loadAccountLimitEvidenceForSwap = staleEvidence
	req := ResumeFromLimitRequest{Title: inst.Title, RepoID: repoID}

	// First refused retry: the pre-spawn re-admission walls on the seeded
	// observation and parks a copy of it on the subject row.
	outcome, err := manager.resumeFromLimitOutcome(req)
	require.Error(t, err)
	require.Equal(t, resumeNotPerformed, outcome)
	require.True(t, inst.LimitReached(), "the refused retry must leave the session parked at the incoming wall")

	// A sibling runtime then proves the account usable. The proof is not
	// future-dated — production's usageReadingProof only accepts record times
	// at or before the read — it sits between the two parks, after the reset.
	time.Sleep(time.Until(wallReset) + 5*time.Millisecond)
	provenAt := time.Now()
	time.Sleep(5 * time.Millisecond)

	// Second refused retry on the same stale evidence: the reconcile has not
	// landed the retraction yet, so the wall stands and the row re-parks.
	outcome, err = manager.resumeFromLimitOutcome(req)
	require.Error(t, err)
	require.Equal(t, resumeNotPerformed, outcome)

	// The reconcile lands the retraction. The next retry's re-admission must
	// order the proof against the parked copy's SOURCE instant — the wall's
	// own event time — not the instant this session last refused on it, so
	// the proof defeats every observation and the launch goes through.
	loadAccountLimitEvidenceForSwap = func() (accountLimitEvidence, error) {
		return accountLimitEvidence{
			Observations: []session.AccountLimitObservationData{seeded},
			Retractions: []session.AccountLimitRetractionData{
				{Agent: tmux.ProgramClaude, Account: "personal", ProvenAt: provenAt},
			},
		}, nil
	}
	_, respawnBefore, _ := backend.snapshot()
	outcome, err = manager.resumeFromLimitOutcome(req)
	require.NoError(t, err,
		"a proof dated between two refused parks must free the session: %v", err)
	require.Equal(t, resumePerformed, outcome)

	_, respawnCalls, prompts := backend.snapshot()
	require.Greater(t, respawnCalls, respawnBefore, "the freed retry must launch the committed replacement")
	require.NotEmpty(t, prompts, "the recovered swap must deliver its committed mission")
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending, "the completed retry must retire the committed swap")

	// The parked copy never postdated its source observation — the property
	// that let the proof reach it.
	var copySightedAt time.Time
	for _, observation := range inst.AccountLimitObservations() {
		if observation.Agent == tmux.ProgramClaude && observation.Account == "personal" && observation.ResetAt.Equal(wallReset) {
			copySightedAt = observation.ObservedAt
		}
	}
	require.True(t, copySightedAt.Equal(wallSightedAt),
		"a park's copy inherits its source observation's instant: got %v, want %v", copySightedAt, wallSightedAt)
}

// TestCommittedSwapAccountWall_UntimedWallHoldsForOneInterval pins #8878 at
// the re-admission itself: for an identity a swap already committed to, a wall
// without a reset time holds the scheduler's launch only until its sighting is
// one limit_retry_interval old (for a day, when the interval is 0), and never
// holds an operator's retry. A wall with a reset time still ahead holds both.
func TestCommittedSwapAccountWall_UntimedWallHoldsForOneInterval(t *testing.T) {
	now := time.Now().UTC()
	untimed := func(observedAt time.Time) session.AccountLimitObservationData {
		return session.AccountLimitObservationData{Agent: tmux.ProgramClaude, Account: "work", ObservedAt: observedAt}
	}
	cases := []struct {
		name        string
		observation session.AccountLimitObservationData
		interval    time.Duration
		operator    bool
		walled      bool
	}{
		{"old untimed wall lets the scheduler launch", untimed(now.Add(-31 * time.Minute)), 30 * time.Minute, false, false},
		{"young untimed wall holds the scheduler", untimed(now.Add(-5 * time.Minute)), 30 * time.Minute, false, true},
		{"young untimed wall never holds the operator", untimed(now.Add(-5 * time.Minute)), 30 * time.Minute, true, false},
		{"undated untimed wall counts as old", untimed(time.Time{}), 30 * time.Minute, false, false},
		{"without an interval the scheduler stays held", untimed(now.Add(-23 * time.Hour)), 0, false, true},
		{"a stored untimed wall a day old no longer holds (#8880)", untimed(now.Add(-24 * time.Hour)), 0, false, false},
		{"without an interval an undated wall still holds", untimed(time.Time{}), 0, false, true},
		{"without an interval the operator is not held", untimed(now.Add(-48 * time.Hour)), 0, true, false},
		{"future reset holds the scheduler", session.AccountLimitObservationData{
			Agent: tmux.ProgramClaude, Account: "work", ResetAt: now.Add(time.Hour), ObservedAt: now.Add(-48 * time.Hour),
		}, 30 * time.Minute, false, true},
		{"future reset holds the operator", session.AccountLimitObservationData{
			Agent: tmux.ProgramClaude, Account: "work", ResetAt: now.Add(time.Hour), ObservedAt: now.Add(-48 * time.Hour),
		}, 30 * time.Minute, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, repoID, repoPath := newStatusTestManager(t)
			inst := registerStarted(t, manager, repoID, repoPath, "committed", session.NewFakeBackend(), true, session.Running)
			inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
			inst.ReconcileAccountHandoffSnapshot("work", "", true, &session.AccountSwapData{To: "work"})
			swap := committedAccountSwap(inst)
			require.NotNil(t, swap)
			load := func() (accountLimitEvidence, error) {
				return accountLimitEvidence{Observations: []session.AccountLimitObservationData{tc.observation}}, nil
			}
			_, _, _, walled, err := manager.committedSwapAccountWall(swap, load, tc.interval, tc.operator)
			require.NoError(t, err)
			require.Equal(t, tc.walled, walled)
		})
	}

	// A sibling parked live at the same identity, sighted just now, holds the
	// scheduler like a stored wall does, and not the operator.
	manager, repoID, repoPath := newStatusTestManager(t)
	inst := registerStarted(t, manager, repoID, repoPath, "committed", session.NewFakeBackend(), true, session.Running)
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
	inst.ReconcileAccountHandoffSnapshot("work", "", true, &session.AccountSwapData{To: "work"})
	sibling := registerStarted(t, manager, repoID, repoPath, "sibling", session.NewFakeBackend(), true, session.Running)
	sibling.SetTmuxSession(tmux.NewTmuxSession(sibling.Title, tmux.ProgramClaude))
	sibling.ReconcileAccountHandoffSnapshot("work", "", true, &session.AccountSwapData{To: "work"})
	sibling.SetInFlightOpForTest(session.OpRespawning)
	require.NoError(t, sibling.ParkAutomaticAccountSwapAtLimit(time.Time{}, "", session.LimitBanner{}, false))
	swap := committedAccountSwap(inst)
	require.NotNil(t, swap)
	empty := func() (accountLimitEvidence, error) { return accountLimitEvidence{}, nil }
	_, _, _, walled, err := manager.committedSwapAccountWall(swap, empty, 30*time.Minute, false)
	require.NoError(t, err)
	require.True(t, walled, "a sibling's fresh wall holds the scheduler")
	_, _, _, walled, err = manager.committedSwapAccountWall(swap, empty, 30*time.Minute, true)
	require.NoError(t, err)
	require.False(t, walled, "a sibling's wall without a reset time does not hold the operator")

	// The same sibling as an older binary's rewrite leaves it: parked live at
	// the identity, its recorded sighting dropped. An undated live wall counts
	// as old, like an undated stored one, so it does not hold the scheduler
	// while the interval is above zero. Dating it "now" would renew it on
	// every check and hold the launch forever.
	data := sibling.ToInstanceData()
	require.NotEmpty(t, data.AccountLimitObservations)
	for idx := range data.AccountLimitObservations {
		data.AccountLimitObservations[idx].ObservedAt = time.Time{}
	}
	data.Worktree.RepoPath, data.Worktree.WorktreePath, data.Worktree.SessionName = repoPath, t.TempDir(), data.Title
	undated, err := session.FromInstanceData(data)
	require.NoError(t, err)
	agent, account, limited := undated.LimitIdentity()
	require.True(t, limited, "the reloaded sibling is still parked live")
	require.Equal(t, tmux.ProgramClaude, agent)
	require.Equal(t, "work", account)
	for _, observation := range undated.AccountLimitObservations() {
		require.True(t, observation.ObservedAt.IsZero(), "the reloaded sibling has no recorded sighting")
	}
	manager.mu.Lock()
	manager.instances[daemonInstanceKey(repoID, sibling.Title)] = undated
	manager.mu.Unlock()
	_, _, _, walled, err = manager.committedSwapAccountWall(swap, empty, 30*time.Minute, false)
	require.NoError(t, err)
	require.False(t, walled, "a sibling's undated live wall does not hold the scheduler while the interval is above zero")
	_, _, _, walled, err = manager.committedSwapAccountWall(swap, empty, 0, false)
	require.NoError(t, err)
	require.True(t, walled, "with the interval at 0 the undated live wall still holds the scheduler")
}
