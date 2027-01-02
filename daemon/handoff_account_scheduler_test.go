package daemon

import (
	"strconv"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
	"github.com/stretchr/testify/require"
)

func parkManualHandoffOnIncomingLimit(
	t *testing.T, resetAfter time.Duration,
) (*Manager, string, *session.Instance, *accountReadinessBackend, func(time.Duration)) {
	t.Helper()
	t.Cleanup(task.SetTrustPromptTimingForTest(time.Millisecond))
	advance := withFrozenClock(t)
	m, repo, inst, base := newAutoResumeManager(t, "", true, "continue", nowFunc().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "personal")
	inst.ClearLimitReached()
	b := &accountReadinessBackend{
		limitResumeBackend: base,
		previewed:          make(chan struct{}),
		release:            make(chan struct{}),
		limited:            true,
	}
	close(b.release)
	inst.SetBackend(b)

	resp, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.Error(t, err)
	require.True(t, isMutationCommitted(err))
	require.Equal(t, "personal", resp.ToAccount)
	require.True(t, inst.LimitReached())
	limitedAccount, limited := inst.LimitAccount()
	require.True(t, limited)
	require.Equal(t, "personal", limitedAccount)
	resetAt := time.Time{}
	if resetAfter > 0 {
		resetAt = nowFunc().Add(resetAfter)
	}
	inst.SetLimitResetAt(resetAt)
	m.cfg.LimitAutoResume = false
	return m, repo, inst, b, advance
}

// parkManualHandoffOnResetlessIncomingLimit is the reset-less-banner twin of
// parkManualHandoffOnIncomingLimit: the replacement runtime's readiness wait
// hits a usage-limit banner with NO parseable reset time, so every park — the
// initial handoff's and every committedSwapAccountWall refusal's — carries a
// zero reset. This is the fixture shape the cadence bug hides behind: a
// committed swap parked at a wall whose banner parsed no reset, with
// limit_retry_interval configured.
func parkManualHandoffOnResetlessIncomingLimit(
	t *testing.T, retryInterval string,
) (*Manager, string, *session.Instance, *accountReadinessBackend, func(time.Duration)) {
	t.Helper()
	t.Cleanup(task.SetTrustPromptTimingForTest(time.Millisecond))
	advance := withFrozenClock(t)
	m, repo, inst, base := newAutoResumeManager(t, retryInterval, true, "continue", nowFunc().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "personal")
	inst.ClearLimitReached()
	b := &accountReadinessBackend{
		limitResumeBackend: base,
		previewed:          make(chan struct{}),
		release:            make(chan struct{}),
		limited:            true,
		banner:             "Claude usage limit reached. Try again later.",
	}
	close(b.release)
	inst.SetBackend(b)

	resp, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.Error(t, err)
	require.True(t, isMutationCommitted(err))
	require.Equal(t, "personal", resp.ToAccount)
	require.True(t, inst.LimitReached())
	limitedAccount, limited := inst.LimitAccount()
	require.True(t, limited)
	require.Equal(t, "personal", limitedAccount)
	_, hasReset := inst.LimitResetAt()
	require.False(t, hasReset, "the reset-less banner must leave a zero reset time")
	m.cfg.LimitAutoResume = false
	return m, repo, inst, b, advance
}

func TestResumeLimitedSessions_ParkedManualIncomingResetWaits(t *testing.T) {
	m, repo, inst, backend, _ := parkManualHandoffOnIncomingLimit(t, time.Hour)
	stateKey := stableSessionKey(repo, inst)
	_, beforeRespawns, beforePrompts := backend.snapshot()

	m.ResumeLimitedSessions()

	_, afterRespawns, afterPrompts := backend.snapshot()
	require.Equal(t, beforeRespawns, afterRespawns)
	require.Equal(t, beforePrompts, afterPrompts)
	require.Zero(t, m.limitResumeStates[stateKey].attempts,
		"the scheduler must wait for the incoming account's reset plus grace")
}

func TestResumeLimitedSessions_ParkedManualIncomingResetFiresAfterGrace(t *testing.T) {
	m, repo, inst, _, advance := parkManualHandoffOnIncomingLimit(t, time.Hour)
	stateKey := stableSessionKey(repo, inst)
	advance(time.Hour + limitResumeGrace + time.Second)

	m.ResumeLimitedSessions()

	require.Equal(t, 1, m.limitResumeStates[stateKey].attempts)
}

func TestResumeLimitedSessions_PendingSwapWithoutResetRetriesImmediately(t *testing.T) {
	m, repo, inst, _, _ := parkManualHandoffOnIncomingLimit(t, 0)
	stateKey := stableSessionKey(repo, inst)

	m.ResumeLimitedSessions()

	require.Equal(t, 1, m.limitResumeStates[stateKey].attempts,
		"a pending swap without an incoming reset must retain immediate candidate retry")
}

func TestResumeFromLimit_ParkedManualIncomingResetAllowsExplicitRetry(t *testing.T) {
	m, repo, inst, backend, _ := parkManualHandoffOnIncomingLimit(t, time.Hour)
	backend.limited = false

	_, err := m.resumeFromLimitOutcome(ResumeFromLimitRequest{Title: inst.Title, RepoID: repo})
	require.NoError(t, err)
	_, _, prompts := backend.snapshot()
	require.Len(t, prompts, 1)
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending)
}

// TestResumeLimitedSessions_CommittedSwapResetlessWallKeepsConfiguredCadence is
// the committed-swap twin of FixedRetryFallbackKeepsConfiguredCadence for a wall
// whose banner carried no parseable reset time. A committed account swap parked
// at a zero-reset wall with limit_retry_interval configured must repeat on the
// fixed interval — not the exponential backoff ladder (10s doubling to a 5m
// cap). Before the fix the attempt recorder was told a reset existed whenever
// any swap candidate was present (hadReset || accountSwap != nil), and the only
// correction back to the fixed interval was gated on fellBack, which committed
// swaps can never set (fallBackFromUncommittedAccountSwap hard-returns on
// alreadySet). The first candidate attempt still fires immediately (due = now),
// preserving PendingSwapWithoutResetRetriesImmediately.
func TestResumeLimitedSessions_CommittedSwapResetlessWallKeepsConfiguredCadence(t *testing.T) {
	m, repo, inst, backend, advance := parkManualHandoffOnResetlessIncomingLimit(t, "30m")
	base := nowFunc()
	stateKey := stableSessionKey(repo, inst)

	// The first scheduler pass fires the committed swap's delivery obligation
	// immediately (due = now for a committed swap at a no-reset wall).
	_, beforeRespawns, beforePrompts := backend.snapshot()
	m.ResumeLimitedSessions()
	require.Equal(t, 1, m.limitResumeStates[stateKey].attempts,
		"the first committed-swap attempt must fire immediately")
	_, afterRespawns, afterPrompts := backend.snapshot()
	require.Equal(t, beforeRespawns, afterRespawns, "the wall refusal must not respawn")
	require.Equal(t, beforePrompts, afterPrompts, "the wall refusal must not deliver a prompt")

	// With the bug the next attempt would fire on exponential backoff (10s).
	// With the fix it waits for the configured fixed interval (30m).
	advance(10 * time.Second)
	m.ResumeLimitedSessions()
	require.Equal(t, 1, m.limitResumeStates[stateKey].attempts,
		"a committed swap at a no-reset wall must not retry on exponential backoff; the configured fixed interval governs")

	// The configured fixed interval (30m) is when the next attempt fires.
	advance(30*time.Minute - 10*time.Second)
	m.ResumeLimitedSessions()
	require.Equal(t, 2, m.limitResumeStates[stateKey].attempts,
		"the committed swap must retry on the configured fixed interval, not exponential backoff")

	// The next retry is another fixed interval later, not another backoff step.
	m.mu.Lock()
	nextAttempt := m.limitResumeStates[stateKey].nextAttempt
	m.mu.Unlock()
	want := base.Add(60 * time.Minute)
	require.True(t, nextAttempt.Equal(want),
		"next retry after fixed-interval attempt = %v, want configured cadence at %v", nextAttempt, want)
}

// A committed swap whose row is re-parked on the OUTGOING identity's reset-less
// wall (a failed post-commit respawn restores that wall under its own
// attribution) is not at the incoming identity's wall: its healthy replacement
// keeps the backoff ladder, not limit_retry_interval (#8778 review). The wall
// shadow is stamped with the committed account, so only the live attribution
// tells the two apart. "" is the ambient default login.
func TestResumeLimitedSessions_CommittedSwapOnOutgoingWallKeepsTheLadder(t *testing.T) {
	for _, from := range []string{"", "old"} {
		t.Run("from "+strconv.Quote(from), func(t *testing.T) {
			withFrozenClock(t)
			m, repo, inst, _ := newAutoResumeManager(t, "30m", true, "continue", time.Time{})
			configureLimitAccountCandidate(t, m, "work")
			inst.ClearLimitReached()
			inst.Account = from
			inst.SetLimitReached(time.Time{})
			require.NoError(t, inst.BeginLimitResume())
			_, err := inst.SelectAccountAutomatically(from, "work")
			require.NoError(t, err)
			inst.EndLimitResume()
			_, limitedAccount, limited := inst.LimitIdentity()
			require.True(t, limited)
			require.Equal(t, from, limitedAccount, "the wall stays the outgoing identity's")
			_, to, pending := inst.PendingAccountSwap()
			require.True(t, pending)
			require.Equal(t, "work", to)

			m.ResumeLimitedSessions()
			key := stableSessionKey(repo, inst)
			m.mu.Lock()
			st := m.limitResumeStates[key]
			m.mu.Unlock()
			require.NotNil(t, st)
			require.Equal(t, 1, st.attempts)
			require.Equal(t, nowFunc().Add(limitResumeBackoffBase), st.nextAttempt,
				"a committed swap on the outgoing wall retries on the ladder")
		})
	}
}

// parkCommittedSwapOnUntimedIncomingWall is the #8878 fixture: a manual
// handoff to "personal" committed, its replacement met a usage limit with no
// reset time while starting, and the agent is gone since — so the next resume
// launches the replacement through the respawn arm, where the pre-spawn
// re-admission (committedSwapAccountWall) runs. The session clock follows the
// daemon's frozen clock, so a wall's sighting and the scheduler read the same
// time; the wall was sighted at the returned instant. The backend keeps
// showing the limit until the caller sets limited to false.
func parkCommittedSwapOnUntimedIncomingWall(
	t *testing.T, retryInterval string,
) (*Manager, string, *session.Instance, *accountReadinessBackend, func(time.Duration), time.Time) {
	t.Helper()
	t.Cleanup(task.SetTrustPromptTimingForTest(time.Millisecond))
	advance := withFrozenClock(t)
	t.Cleanup(session.SetInstanceClockForTest(func() time.Time { return nowFunc() }))
	m, repo, inst, base := newAutoResumeManager(t, retryInterval, true, "continue", nowFunc().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "personal")
	inst.ClearLimitReached()
	b := &accountReadinessBackend{
		limitResumeBackend: base,
		previewed:          make(chan struct{}),
		release:            make(chan struct{}),
		limited:            true,
		banner:             "Claude usage limit reached. Try again later.",
	}
	close(b.release)
	inst.SetBackend(b)

	sightedAt := nowFunc()
	_, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.Error(t, err)
	require.True(t, isMutationCommitted(err))
	require.True(t, inst.LimitReached())
	_, limitedAccount, limited := inst.LimitIdentity()
	require.True(t, limited)
	require.Equal(t, "personal", limitedAccount)
	require.True(t, untimedSighting(t, inst, "personal").Equal(sightedAt),
		"the wall's sighting must be stamped on the shared clock")
	m.cfg.LimitAutoResume = false
	b.mu.Lock()
	b.alive = false
	b.mu.Unlock()
	return m, repo, inst, b, advance, sightedAt
}

// untimedSighting is the recorded sighting of the row's no-reset wall on a
// claude account.
func untimedSighting(t *testing.T, inst *session.Instance, account string) time.Time {
	t.Helper()
	for _, observation := range inst.AccountLimitObservations() {
		if observation.Agent == "claude" && observation.Account == account && observation.ResetAt.IsZero() {
			return observation.ObservedAt
		}
	}
	t.Fatalf("no wall without a reset time recorded for %q: %+v", account, inst.AccountLimitObservations())
	return time.Time{}
}

// stubSwapEvidence replaces the durable evidence the pre-spawn re-admission
// reads for the rest of the test.
func stubSwapEvidence(t *testing.T, observations ...session.AccountLimitObservationData) {
	t.Helper()
	previous := loadAccountLimitEvidenceForSwap
	t.Cleanup(func() { loadAccountLimitEvidenceForSwap = previous })
	loadAccountLimitEvidenceForSwap = func() (accountLimitEvidence, error) {
		return accountLimitEvidence{Observations: append([]session.AccountLimitObservationData(nil), observations...)}, nil
	}
}

// requireLaunched reports whether the replacement launched and delivered its
// mission since the snapshot.
func requireCommittedSwapLaunched(t *testing.T, inst *session.Instance, b *accountReadinessBackend, respawnsBefore, promptsBefore int) {
	t.Helper()
	_, respawns, prompts := b.snapshot()
	require.Equal(t, respawnsBefore+1, respawns, "the committed replacement must launch")
	require.Len(t, prompts, promptsBefore+1, "the launch must deliver the committed mission once")
	_, _, pending := inst.PendingAccountSwap()
	require.False(t, pending, "the delivered mission retires the committed swap")
}

func requireCommittedSwapRefused(t *testing.T, b *accountReadinessBackend, respawnsBefore, promptsBefore int, msg string) {
	t.Helper()
	_, respawns, prompts := b.snapshot()
	require.Equal(t, respawnsBefore, respawns, msg)
	require.Len(t, prompts, promptsBefore, msg)
}

// TestResumeLimitedSessions_CommittedSwapExpiredTimedAndOldUntimedWallStarts
// is #8878 as reported: the committed account has two limits on record — one
// whose reset time has passed, and one with no reset time sighted two days
// ago — and nothing retracted either. When the timed wall's reset passes, the
// scheduled resume must start the replacement. On master the untimed wall
// refused it on every attempt, forever: only a usage reading of the account
// retires such a wall, and this session is the only runtime that could
// produce one.
func TestResumeLimitedSessions_CommittedSwapExpiredTimedAndOldUntimedWallStarts(t *testing.T) {
	m, _, inst, b, advance, sightedAt := parkCommittedSwapOnUntimedIncomingWall(t, "30m")
	b.limited = false
	advance(48 * time.Hour)
	timedReset := nowFunc().Add(-time.Hour)
	stubSwapEvidence(t,
		session.AccountLimitObservationData{Agent: "claude", Account: "personal", ResetAt: timedReset, ObservedAt: timedReset.Add(-time.Hour)},
		session.AccountLimitObservationData{Agent: "claude", Account: "personal", ObservedAt: sightedAt},
	)
	// The row is parked on the timed wall, so the scheduler fires after its
	// reset plus grace — on schedule.
	inst.SetLimitResetAt(timedReset)
	_, respawns, prompts := b.snapshot()

	m.ResumeLimitedSessions()

	requireCommittedSwapLaunched(t, inst, b, respawns, len(prompts))
}

// A wall without a reset time sighted less than one limit_retry_interval ago
// still holds the scheduled launch; once the interval has passed since the
// sighting, the next attempt starts the replacement (#8878).
func TestResumeLimitedSessions_CommittedSwapYoungUntimedWallWaitsOneInterval(t *testing.T) {
	m, _, inst, b, advance, _ := parkCommittedSwapOnUntimedIncomingWall(t, "30m")
	b.limited = false
	_, respawns, prompts := b.snapshot()

	m.ResumeLimitedSessions()
	requireCommittedSwapRefused(t, b, respawns, len(prompts),
		"a wall without a reset time sighted just now must hold the launch")

	advance(30*time.Minute + time.Second)
	m.ResumeLimitedSessions()
	requireCommittedSwapLaunched(t, inst, b, respawns, len(prompts))
}

// When the account is still limited, the launched replacement meets the wall,
// and the row parks again with a fresh sighting: the next launch waits at
// least one interval (up to two in production, where the sighting lands after
// the attempt's clock was read; the frozen clock here makes it exactly one),
// and a limit that shows before the send gets no prompt (#8878).
func TestResumeLimitedSessions_CommittedSwapStillLimitedParksFreshAndWaits(t *testing.T) {
	m, repo, inst, b, advance, sightedAt := parkCommittedSwapOnUntimedIncomingWall(t, "30m")
	stateKey := stableSessionKey(repo, inst)
	_, respawns, prompts := b.snapshot()

	advance(30*time.Minute + time.Second)
	launchedAt := nowFunc()
	m.ResumeLimitedSessions()
	_, afterRespawns, afterPrompts := b.snapshot()
	require.Equal(t, respawns+1, afterRespawns, "the wall is one interval old, so the replacement launches")
	require.Len(t, afterPrompts, len(prompts), "a replacement at the wall gets no prompt")
	require.True(t, inst.LimitReached(), "the replacement met the limit, so the row parks again")
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the mission stays owed")
	require.True(t, untimedSighting(t, inst, "personal").Equal(launchedAt),
		"the new park records a fresh sighting, not the one from %v", sightedAt)

	advance(29 * time.Minute)
	m.ResumeLimitedSessions()
	requireCommittedSwapRefused(t, b, afterRespawns, len(afterPrompts),
		"the next launch waits at least one interval after the fresh sighting")

	advance(time.Minute + time.Second)
	m.ResumeLimitedSessions()
	_, finalRespawns, finalPrompts := b.snapshot()
	require.Equal(t, afterRespawns+1, finalRespawns, "one interval after the fresh sighting, the next launch runs")
	require.Len(t, finalPrompts, len(prompts), "still at the wall: still no prompt")
	require.Equal(t, 2, m.limitResumeStates[stateKey].attempts, "one attempt per interval, no fast loop")
}

// With limit_retry_interval empty, a limit without a reset time holds the
// scheduler's launch of a committed swap until its record is a day old
// (untimedAccountLimitTTL, #8880), then the launch runs. An operator's retry
// is never held by it (#8878).
func TestResumeLimitedSessions_CommittedSwapUntimedWallWithoutIntervalWaitsForOperator(t *testing.T) {
	m, repo, inst, b, advance, sightedAt := parkCommittedSwapOnUntimedIncomingWall(t, "")
	b.limited = false
	_, respawns, prompts := b.snapshot()

	m.ResumeLimitedSessions()
	advance(sightedAt.Add(untimedAccountLimitTTL - time.Minute).Sub(nowFunc()))
	m.ResumeLimitedSessions()
	requireCommittedSwapRefused(t, b, respawns, len(prompts),
		"with no retry interval the scheduler holds the launch for a day")

	_, err := m.resumeFromLimitOutcome(ResumeFromLimitRequest{Title: inst.Title, RepoID: repo})
	require.NoError(t, err, "an operator's retry is not held by a wall without a reset time")
	requireCommittedSwapLaunched(t, inst, b, respawns, len(prompts))
}

// The same committed swap, left to the scheduler: a day after the record, the
// wall without a reset time stops holding it and the launch runs (#8880).
func TestResumeLimitedSessions_CommittedSwapUntimedWallWithoutIntervalLaunchesAfterADay(t *testing.T) {
	m, _, inst, b, advance, sightedAt := parkCommittedSwapOnUntimedIncomingWall(t, "")
	b.limited = false
	_, respawns, prompts := b.snapshot()

	advance(sightedAt.Add(untimedAccountLimitTTL - time.Minute).Sub(nowFunc()))
	m.ResumeLimitedSessions()
	requireCommittedSwapRefused(t, b, respawns, len(prompts), "just under a day: still held")

	// Past the day, and past the refused attempt's retry backoff.
	advance(limitResumeBackoffMax + time.Second)
	m.ResumeLimitedSessions()
	requireCommittedSwapLaunched(t, inst, b, respawns, len(prompts))
}

// A wall WITH a reset time still ahead keeps holding the launch for both the
// scheduler and the operator: only walls without one changed (#8878).
func TestResumeLimitedSessions_CommittedSwapFutureTimedWallBlocksBoth(t *testing.T) {
	m, repo, inst, b, advance, _ := parkCommittedSwapOnUntimedIncomingWall(t, "30m")
	b.limited = false
	advance(31 * time.Minute)
	stubSwapEvidence(t, session.AccountLimitObservationData{
		Agent: "claude", Account: "personal", ResetAt: nowFunc().Add(3 * time.Hour), ObservedAt: nowFunc(),
	})
	_, respawns, prompts := b.snapshot()

	m.ResumeLimitedSessions()
	requireCommittedSwapRefused(t, b, respawns, len(prompts), "a future reset holds the scheduled launch")

	_, err := m.resumeFromLimitOutcome(ResumeFromLimitRequest{Title: inst.Title, RepoID: repo})
	require.ErrorContains(t, err, "at a usage limit before launch")
	requireCommittedSwapRefused(t, b, respawns, len(prompts), "a future reset holds the operator's retry too")
}
