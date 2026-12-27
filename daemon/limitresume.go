package daemon

import (
	"errors"
	"sort"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// The usage-limit auto-resume scheduler (#1146 PR3): the opt-in daemon loop that
// re-prompts a session parked at a usage-limit wall once its limit window has
// elapsed. It is the automated sibling of the PR2 manual `c` retry and the
// Lost-session restore loop (lostrestore.go) — same poll-goroutine discipline
// (TryLock the per-session op lock, re-verify under it, back off on repeat) —
// and it reuses the exact resumeFromLimitOutcome action the manual retry uses, so the
// resume mechanics (re-spawn if the agent exited, re-deliver the stored prompt,
// clear the limit) live in one place.
//
// Gated by config.LimitAutoResume (default OFF): when off, ordinary limits stay
// surface-only (badge + manual retry). A previously committed account move is a
// delivery obligation, not a new choice, and is completed even after opt-out.
// When on, a LiveLimitReached row is resumed at limitResumeAt = its parsed reset
// time + limitResumeGrace; a row whose banner carried NO parseable reset time is
// retried on the fixed config.LimitRetryInterval fallback, or left surface-only
// when that fallback is unset. A resume that itself re-hits the wall (the row
// re-enters LiveLimitReached) is re-scheduled under exponential backoff so the
// daemon never hammers a genuinely-exhausted plan. All comparisons are in UTC —
// limitResetAt is stored UTC by the detector.

// limitResumeGrace is added to a parsed reset time before a session is
// auto-resumed (#1146). Usage-limit windows are rolling and approximate and the
// banner's stated reset time is a lower bound, so a small buffer avoids resuming
// straight back into a still-limited wall and immediately re-parking.
const limitResumeGrace = 2 * time.Minute

// Backoff between repeat auto-resume attempts for one session — a resume that
// re-hits the wall, or a resumeFromLimitOutcome that errors. Package vars so tests can
// shorten them (same pattern as lostRestoreBackoff*). Mirrors the lostrestore
// discipline: exponential from base, settling at max, never a permanent
// give-up. The no-parseable-reset-time fallback uses the fixed configured
// interval instead of this backoff (see limitResumeAttempted).
var (
	limitResumeBackoffBase = 10 * time.Second
	limitResumeBackoffMax  = 5 * time.Minute
)

// limitResumeBlindRefusalBudget is how many consecutive attempts may refuse on
// a gone agent pane whose worktree could not be proven empty before automatic
// resume stops (#8567). One reading is not enough: the occupant may be a child
// that exits seconds later, or the process table may be briefly unreadable.
const limitResumeBlindRefusalBudget = 3

// limitResumeState is the per-session auto-resume retry state, keyed by
// stableSessionKey — the stable instance id, NOT the repo/title daemon key
// (#2876) — and guarded by Manager.mu (the loop runs on the poll goroutine;
// tests drive ResumeLimitedSessions directly).
//
// Every field below describes ONE runtime: when THIS session was first seen
// parked, how many times IT has been resumed, when ITS next attempt is allowed.
// A title is a slot that outlives its occupant, so filing the episode under one
// handed it to the next session to take that name — and here that is worse than
// an inflated counter, because nextAttempt is a GATE. A successor moving into a
// title whose predecessor was mid-backoff was not resumed at all until the
// discarded session's backoff expired, with nothing logged. Same rule and same
// reason as lostRestoreState (#2868); see stableSessionKey.
//
// parkedAt anchors the
// no-parseable-reset-time fallback interval (the first tick the session was seen
// parked); nextAttempt is the backoff gate that ALSO survives the brief non-limit
// window between resumeFromLimitOutcome clearing the limit and the next poll re-detecting
// the banner, so an immediate re-limit continues the backoff instead of hammering.
// ordinaryAttemptedFor records which independently computed ordinary deadline
// has actually fired; a candidate-only retry gate may be capped by an unfired
// deadline, while a failed ordinary attempt must keep its own backoff.
type limitResumeState struct {
	attempts             int
	nextAttempt          time.Time
	ordinaryAttemptedFor time.Time
	parkedAt             time.Time
	// blindRefusals counts consecutive attempts the stop refused on a gone
	// agent pane (ErrAccountSwapAgentTeardownBlind); any other outcome resets it.
	blindRefusals int
	// selfResumeLooks counts due-time looks at a Claude wall still promising to
	// continue by itself, and selfResumeWall names the wall they were spent on
	// (#8753, limit_self_resume.go).
	selfResumeLooks int
	selfResumeWall  string
}

// ResumeLimitedSessions runs one auto-resume pass over every LiveLimitReached
// session the manager owns (#1146 PR3). A no-op while the manager is warming up;
// with limit_auto_resume off it schedules only a durable account swap already
// committed under an earlier opt-in. Called from the daemon poll loop after
// RestoreLostSessions. Mirrors RestoreLostSessions: snapshot under m.mu, prune
// dead/resolved retry state, then attempt each session in a stable order so the
// logs read coherently.
func (m *Manager) ResumeLimitedSessions() {
	// One config snapshot per pass (#2480): limit_auto_resume and the retry
	// interval read the same generation, so a save mid-pass cannot toggle the
	// feature between the guard and the interval read.
	cfg := m.Config()
	if !m.Ready() {
		return
	}
	retryInterval := cfg.LimitRetryIntervalDuration()

	type entry struct {
		key      string
		repoID   string
		instance *session.Instance
	}
	now := nowFunc()
	m.mu.Lock()
	entries := make([]entry, 0, len(m.instances))
	// live is the set of stable identities whose episode still describes a
	// resumable runtime. Built here rather than indexing m.instances directly
	// because the state is keyed by stable id, not by the repo/title map key
	// (#2876) — and because presence in that map is not the same question: an
	// ARCHIVED or never-started row is still in it under the same id while being
	// permanently ineligible for resume (resumeLimitedSession requires started +
	// LiveLimitReached), so its episode describes something that will never run
	// again. Same rule as RestoreLostSessions and sweepRemoteLossStates.
	live := make(map[string]struct{}, len(m.instances))
	for key, inst := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		entries = append(entries, entry{key: key, repoID: repoID, instance: inst})
		if inst.Started() && inst.GetLiveness() != session.LiveArchived {
			live[stableSessionKey(repoID, inst)] = struct{}{}
		}
	}
	// Drop retry state for sessions that are gone, or that have stayed outside
	// resume eligibility past their backoff window (the episode is over). A
	// healthy pending manual swap still owns an unfinished recovery episode.
	// State is deliberately KEPT for a row that is momentarily
	// non-limit within its backoff window: that window is the gap between
	// resumeFromLimitOutcome clearing the limit and the next poll re-detecting the
	// banner, and keeping the state there is what throttles an immediate
	// re-limit instead of restarting it at attempt zero.
	//
	// That retention is exactly why the identity keying below is load-bearing
	// rather than tidy (#2876). "Inside its backoff window" is the one state this
	// sweep will not clear, so a title freed mid-backoff — the common case, since
	// a user kills a session precisely when its agent is stuck at a wall — handed
	// the next session to take that name a gate it could not see or clear.
	for key, inst := range m.instances {
		repoID, _ := splitDaemonInstanceKey(key)
		stateKey := stableSessionKey(repoID, inst)
		st := m.limitResumeStates[stateKey]
		if st == nil {
			continue
		}
		if !accountSwapScheduledResumeEligible(inst) && !now.Before(st.nextAttempt) {
			delete(m.limitResumeStates, stateKey)
		}
	}
	for key := range m.limitResumeStates {
		if _, ok := live[key]; !ok {
			delete(m.limitResumeStates, key)
		}
	}
	m.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	evidence := &accountLimitEvidencePass{}
	for _, e := range entries {
		m.resumeLimitedSession(e.key, e.repoID, e.instance, cfg, retryInterval, evidence.load)
	}
}

// resumeLimitedSession auto-resumes one eligible session when its ordinary retry
// is due or an account swap permits an earlier attempt. Eligibility mirrors
// restoreLostSession: started, LiveLimitReached, not tombstoned, not the reserved
// root (the manual retry and the poll own those), and no kill in flight. It takes
// the per-target lock and then the per-session op lock in that canonical order
// (#2006) before invoking resumeFromLimitLockedWithAccount; the op lock is only
// TryLock'd so the poll goroutine never stalls behind a kill teardown, and
// everything is re-verified under the locks because the checks above are
// point-in-time.
func (m *Manager) resumeLimitedSession(
	key, repoID string,
	inst *session.Instance,
	cfg *config.Config,
	retryInterval time.Duration,
	loadEvidence accountLimitEvidenceLoader,
) {
	if inst == nil || !inst.Started() || !accountSwapScheduledResumeEligible(inst) {
		return
	}
	if !cfg.LimitAutoResume {
		if _, _, pending := inst.PendingAccountSwap(); !pending {
			return
		}
	}
	if inst.UserKilled() {
		return
	}
	// Two keys, deliberately, exactly as restoreLostSession carries them. `key`
	// (repo/title) addresses the SLOT — killsInFlight, the per-session op lock, the
	// m.instances re-read below. stateKey addresses this SESSION's stable identity,
	// which is what a resume episode is about (#2876).
	now := nowFunc()
	stateKey := stableSessionKey(repoID, inst)
	accountSwap, swapErr := m.accountSwapOpportunityFromFactsWithEvidence(inst, cfg, loadEvidence)
	if swapErr != nil {
		m.warn().Printf("account-swap check for limit-blocked session %q failed; retaining the existing wait: %v", inst.Title, swapErr)
	}
	// A still-owed handoff mission withholds a NEW swap opportunity (#7871):
	// every swap admission refuses the row while it is owed
	// (ErrOffBoxAccountSwapOwesMission), so the hint is dropped here — before
	// the fence raise, the in-flight record, the host's swap routes, or the
	// config lock — and only the mission's own recovery (settle, resubmit, or
	// the at-the-wall transfer into the stored prompt) makes the row a swap
	// candidate again. A committed replacement is recovery, not a new
	// opportunity, and still runs; the same-account resume is unaffected —
	// it never depended on a swap candidate existing.
	if accountSwap != nil && !accountSwap.alreadySet && inst.PendingHandoffMission() != "" {
		accountSwap = nil
	}
	m.mu.Lock()
	if _, killing := m.killsInFlight[key]; killing {
		m.mu.Unlock()
		return
	}
	resetAt, hasReset := inst.LimitResetAt()
	ordinarySchedulable := hasReset || retryInterval > 0
	if !ordinarySchedulable && accountSwap == nil {
		// No parseable reset time and no fallback interval: the session is
		// surface-only. Return WITHOUT creating retry state so unschedulable
		// parks never accumulate a map entry.
		m.mu.Unlock()
		return
	}
	st := m.limitResumeStates[stateKey]
	if st == nil {
		st = &limitResumeState{parkedAt: now}
		m.limitResumeStates[stateKey] = st
	}
	// due = when this session first becomes eligible. With a parsed reset time it
	// is reset + grace (a reset already in the past yields a due in the past →
	// resume promptly); with no reset time it is the fixed fallback interval
	// measured from when the session was first seen parked. All in UTC.
	ordinaryDue := st.parkedAt.Add(retryInterval)
	if hasReset {
		ordinaryDue = resetAt.Add(limitResumeGrace)
	}
	incomingManualReset := false
	if accountSwap != nil && hasReset {
		limitedAgent, limitedAccount, limited := inst.LimitIdentity()
		incomingManualReset = limited && limitedAgent == accountSwap.accountNamespace() && limitedAccount == accountSwap.to
	}
	due := ordinaryDue
	if accountSwap != nil && !incomingManualReset {
		// Account labels are agent-scoped. The ordinary reset belongs to the
		// outgoing agent/account, so it cannot delay candidate preflight for a
		// different identity. A parked committed transaction is different: only
		// when both its agent and label name the incoming identity is ordinaryDue
		// exactly when that same identity may be contacted again. This holds for
		// both manual and automatic swaps — the incoming-wall park attributes the
		// limit to the incoming identity either way — so the daemon never hammers a
		// genuinely-exhausted plan.
		due = now
	}
	// The per-attempt backoff/interval gate sits on top of the due time, so the
	// first fire lands at due and repeats are throttled.
	if st.nextAttempt.After(due) {
		due = st.nextAttempt
	}
	// Candidate preflight retries are independent of the original account's
	// reset. Throttle those retries, but never let their gate move an ordinary
	// deadline that has not fired yet. Once that deadline has fired, its own
	// failure/re-limit backoff remains authoritative and prevents a hot loop.
	if accountSwap != nil && ordinarySchedulable &&
		!st.ordinaryAttemptedFor.Equal(ordinaryDue) && ordinaryDue.Before(due) {
		due = ordinaryDue
	}
	skip := now.Before(due)
	m.mu.Unlock()
	if skip {
		return
	}

	// Canonical lock order is target-before-op (#2006); see resumeFromLimitOutcome. This
	// runs on the poll goroutine, so it can briefly block here on a DeliverPrompt
	// in flight to the same session — bounded and correct, exactly where taking the
	// op lock first used to deadlock the whole daemon. The op lock is still only
	// TryLock'd, so the poll never stalls behind a kill teardown that holds it.
	unlockTarget := m.lockTarget(repoID, inst.Title)
	defer unlockTarget()

	opLock := m.opLockFor(key)
	if !opLock.TryLock() {
		// A kill (or its finish pass) holds the session; retry next tick.
		return
	}
	defer opLock.Unlock()
	// Limit/account recovery reaches the same LocalBackend respawn choke point as
	// Lost recovery and can rebuild a missing worktree. The shared resume body
	// now takes this admission itself, held only around that rebuild — holding
	// it across the whole pass would sit it LEFT of the start lock its own
	// persists take, the inversion #6198 forbids (#6880). The TryLock here keeps
	// the poll's documented shape instead: skip a contended repo BEFORE
	// recording an attempt, so a create's admission never burns this session's
	// backoff step. It releases at once; the bounded or TryLock'd acquisition
	// that actually guards the respawn happens inside the body.
	worktreeAdmission, acquired := m.tryLocalWorktreeAdmission(repoID, inst)
	if !acquired {
		return
	}
	unlockWorktreeAdmission(worktreeAdmission)

	// Re-verify under the lock: a kill may have torn the session down, a
	// self-recovery or the manual retry may have cleared the limit, or the map
	// entry may have been replaced since the point-in-time checks above. Resume
	// only what is still provably a wanted, limit-blocked session.
	m.mu.Lock()
	current := m.instances[key]
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing || current != inst || inst.UserKilled() || !accountSwapScheduledResumeEligible(inst) {
		return
	}
	settleAnswered := func() {
		before := inst.GetLiveness()
		beforeReset, _ := inst.LimitResetAt()
		beforeEvidence := inst.LimitResetEvidence()
		inst.ClearLimitReached()
		m.persistPollChangeWithIdleEvidence(repoID, inst, before, beforeReset, beforeEvidence, false, true)
	}
	if inst.LimitWallPromptSent() {
		// The parked wall's resume prompt already landed — an explicit retry
		// sent past it before the reset, the unchanged banner re-parked the
		// same claim, and a send here would be the replay (#6972 item 4). At
		// due the wall's wait is over whether the banner scrolled off or not:
		// settle the answered claim back to ordinary classification — the
		// tombstoned shadow stays, so a lingering banner still reads as
		// residue — rather than parking the row on a wall it already answered
		// forever (#6972, Codex). The settle routes through the same
		// persist-and-publish path every poll transition takes: an in-memory
		// clear alone leaves the stored row parked and clients displaying a
		// limit block that no longer exists (#6972, Codex).
		// The settle is a one-shot settlement checkpoint: a transient write
		// failure must enroll the obligation so FlushOwedSettlements retires
		// the durable limit block instead of leaving the row parked on disk
		// forever (#6972, Codex).
		settleAnswered()
		return
	}
	// A codex or claude wall behind a later turn on screen is over (#8887,
	// #8890): settle it before either a plain resume or a new swap reaches a
	// session that has finished. A committed swap is recovery of its own and
	// still runs. A plain claude resume is settled by selfResumeCheck instead,
	// on its one capture of the screen.
	if (accountSwap == nil || !accountSwap.alreadySet) && m.wallBehindLaterTurn(inst, accountSwap != nil, now) {
		m.info().Printf("limit-blocked %s session %q shows a later turn below its wall; settled, af sent nothing", inst.ResolvedAgent(), inst.Title)
		settleAnswered()
		return
	}
	// A TUI attached to this session holds the attach pause lease, and the resume
	// pastes a prompt and presses Enter (or tears the pane down for a swap) — into
	// a pane the user may be typing in. Every DeliverPrompt path defers on the
	// same lease (#1586, #1638); the scheduler must too (#5412). Return BEFORE
	// limitResumeAttempted records an attempt, so a deferral burns no backoff
	// step and the resume fires on the first tick after detach. The explicit
	// ResumeFromLimit RPC is an operator action and stays exempt.
	if m.isPollPaused(repoID, inst.Title, inst.ID) {
		return
	}
	if accountSwap != nil {
		// This value only schedules the attempt. admitAccountSwap rebuilds all facts
		// after the limit-resume fence is raised and is the only result allowed to
		// reach teardown.
		accountSwap.fallbackDue = ordinarySchedulable && !now.Before(ordinaryDue)
	}

	// Whether this episode carried a parseable reset time, captured BEFORE the
	// resume: resumeFromLimitOutcome clears the limit (and the reset time) on success,
	// so it cannot be read back afterwards. It selects the re-schedule cadence.
	_, hadReset := inst.LimitResetAt()

	// Record the attempt and set the backoff/interval gate BEFORE firing, so a
	// resume that re-hits the wall on the very next tick is already throttled —
	// never a hot re-limit loop.
	//
	// A candidate's preflight retries are throttled independently of the
	// original wall, and a committed swap that is not at a wall retries its
	// delivery on the ladder. A committed swap parked at its incoming identity's
	// wall is retrying the identity that wall belongs to, so a reset-less wall
	// keeps the configured interval (#8770). The wall's live attribution decides,
	// as for incomingManualReset above: a failed respawn re-parks the outgoing
	// wall under its own attribution, but stamps the wall shadow with the
	// already-committed account. An empty account is the ambient identity, and
	// a committed swap's target never is.
	ordinaryAttempt := ordinarySchedulable && !now.Before(ordinaryDue)
	committedAtWall := false
	if accountSwap != nil && accountSwap.alreadySet {
		limitedAgent, limitedAccount, limited := inst.LimitIdentity()
		committedAtWall = limited && limitedAgent == accountSwap.accountNamespace() && limitedAccount == accountSwap.to
	}
	attempts, wait := m.limitResumeAttempted(
		st, now, hadReset || (accountSwap != nil && !committedAtWall), retryInterval, ordinaryDue, ordinaryAttempt)

	outcome, _, resumeErr := m.resumeFromLimitLockedWithAccount(repoID, key, inst, inst.Title, accountSwap)
	// A Claude that resumes by itself got nothing from af (#8753): settle the
	// park, or look again one grace period later. Neither is an attempt, so the
	// one just recorded is taken back and no backoff step is spent.
	if resumeErr == nil && (outcome == resumeSelfResumed || outcome == resumeSelfResumeWait) {
		m.mu.Lock()
		st.attempts--
		st.nextAttempt = now.Add(limitResumeGrace)
		m.mu.Unlock()
		if outcome == resumeSelfResumed {
			m.info().Printf("limit-blocked session %q resumed by itself; af sent nothing", inst.Title)
			settleAnswered()
		}
		return
	}
	if accountSwap != nil && accountSwap.fellBack && !hadReset && retryInterval > 0 {
		wait = m.limitResumeFixedFallbackScheduled(st, now, retryInterval)
	}
	blind := errors.Is(resumeErr, session.ErrAccountSwapAgentTeardownBlind) && !inst.StartupStateUnknown()
	if refusals := m.limitResumeBlindRefused(st, blind); refusals >= limitResumeBlindRefusalBudget {
		m.fenceBlindLimitResume(repoID, key, inst, refusals, resumeErr)
		return
	}
	if resumeErr != nil {
		m.warn().Printf("auto-resume of limit-blocked session %q failed (attempt %d), backing off %s: %v", inst.Title, attempts, wait, resumeErr)
		return
	}
	// resumeFromLimitLockedOutcome returns (resumeNotPerformed, nil) for several
	// mid-pass aborts — above all a LimitAutoResume opt-out observed at the
	// final-fence config recheck after the pass-start snapshot saw it enabled.
	// Such a no-op performed no resume and committed no swap, so it must not log
	// success. Gate the success log on the actual outcome, not on resumeErr ==
	// nil (which is true for both resumePerformed and resumeNotPerformed).
	if outcome != resumePerformed {
		return
	}
	if accountSwap != nil && !accountSwap.fellBack {
		m.info().Printf("auto-resumed limit-blocked session %q (repo %s) on %s account %q (attempt %d)", inst.Title, repoID, accountSwap.accountNamespace(), accountSwap.to, attempts)
	} else {
		// State the trigger that was actually observed (#3240): with a parsed
		// reset time the daemon scheduled against it; otherwise only the fallback
		// interval firing is known.
		trigger := "after the limit_retry_interval fallback elapsed (no reset time was parsed)"
		if hadReset {
			trigger = "after its parsed usage-limit reset time passed"
		}
		m.info().Printf("auto-resumed limit-blocked session %q (repo %s) %s (attempt %d)", inst.Title, repoID, trigger, attempts)
	}
}

// limitResumeBlindRefused records whether this attempt was a blind refusal and
// returns the consecutive count. Guarded by m.mu, like the rest of st.
func (m *Manager) limitResumeBlindRefused(st *limitResumeState, blind bool) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !blind {
		st.blindRefusals = 0
		return 0
	}
	st.blindRefusals++
	return st.blindRefusals
}

// fenceBlindLimitResume ends automatic resume for a session whose agent pane
// is gone while af cannot prove nothing else is still working in its worktree
// (#8567). The stop step re-checks that on every attempt and refuses the same
// way while an occupant stays, so after limitResumeBlindRefusalBudget
// consecutive refusals retrying would only loop at the backoff cap forever.
// The row takes the startup-unknown fence the account handoff's own
// blind teardown already uses: the scheduler skips it, the row says its
// runtime could not be confirmed, and an explicit retry — the operator's
// statement that the worktree was inspected — runs the same check again.
func (m *Manager) fenceBlindLimitResume(repoID, key string, inst *session.Instance, refusals int, resumeErr error) {
	inst.MarkStartupStateUnknown()
	retry := shellsuggest.PositionalCommand("af", append([]string{"sessions", "retry-limit"}, sessionRepoScope(inst)...), inst.Title)
	m.warn().Printf("auto-resume of limit-blocked session %q stopped after %d attempts in a row: its agent pane is gone and af could not prove nothing is still working in worktree %q, so it will not start a second agent beside one that may still be running; inspect the worktree, stop anything left there, then run `%s`, or remove the session: %v",
		inst.Title, refusals, inst.GetWorktreePath(), retry, resumeErr)
	if err := m.persistSettlement(repoID, key, inst); err != nil {
		m.warn().Printf("auto-resume of limit-blocked session %q could not persist its stop: %v", inst.Title, err)
	}
}

// limitResumeFixedFallbackScheduled corrects the provisional candidate backoff
// after replacement admission yields to an already-due ordinary retry. A limit
// with no parsed reset time repeats on the configured fixed interval regardless
// of whether the same scheduler fire first explored an account replacement.
func (m *Manager) limitResumeFixedFallbackScheduled(
	st *limitResumeState, now time.Time, retryInterval time.Duration,
) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	st.nextAttempt = now.Add(retryInterval)
	return retryInterval
}

// limitResumeAttempted records one auto-resume attempt and sets the gate for the
// next one, returning the new attempt count and the wait applied (#1146). With a
// parsed reset time (or when no fixed fallback interval applies) repeats back off
// exponentially — doubling from base, settling at max, never a permanent
// give-up, mirroring lostRestoreFailed. With no reset time and a configured
// interval, repeats use that fixed interval (§4: "retry on that fixed
// interval"). Must be called with attempts reflecting THIS fire, so it increments
// first. Guarded by m.mu.
func (m *Manager) limitResumeAttempted(st *limitResumeState, now time.Time, hadReset bool,
	retryInterval time.Duration, ordinaryDue time.Time, ordinaryAttempt bool,
) (int, time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st.attempts++
	if ordinaryAttempt {
		st.ordinaryAttemptedFor = ordinaryDue
	}
	wait := retryInterval
	if hadReset || retryInterval <= 0 {
		wait = limitResumeBackoffFor(st.attempts)
	}
	st.nextAttempt = now.Add(wait)
	return st.attempts, wait
}

// limitResumeBackoffFor is the exponential backoff for the nth attempt (n>=1):
// base<<(n-1), capped at max. The shift is guarded like lostRestoreFailed's —
// past ~16 doublings the exponential form is meaningless and would overflow.
func limitResumeBackoffFor(attempts int) time.Duration {
	backoff := limitResumeBackoffMax
	if shift := attempts - 1; shift >= 0 && shift < 16 {
		if b := limitResumeBackoffBase << shift; b < backoff {
			backoff = b
		}
	}
	return backoff
}
