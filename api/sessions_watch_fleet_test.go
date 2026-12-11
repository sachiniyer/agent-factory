package api

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

func fleetRunning(title string) session.InstanceData {
	return session.InstanceData{ID: "id-" + title, Title: title, Path: "/w/" + title, Liveness: session.LiveRunning}
}

func withLiveness(title string, l session.Liveness) session.InstanceData {
	d := fleetRunning(title)
	d.Liveness = l
	return d
}

func reasons(events []watchEvent) map[string]watchStopReason {
	out := map[string]watchStopReason{}
	for _, e := range events {
		out[e.Title] = e.Reason
	}
	return out
}

// The defect the whole feature exists for. Arming watchers over already-idle
// sessions returned all of them instantly, so "block until something finishes"
// and "tell me what is finished now" were the same call and a driver re-triggered
// on the same session forever (#3009).
func TestFleetWatcher_FirstSnapshotIsABaselineNotAnAlert(t *testing.T) {
	w := newFleetWatcher(false)

	events := w.observe([]session.InstanceData{
		withLiveness("alpha", session.LiveReady),
		withLiveness("bravo", session.LiveReady),
		withLiveness("charlie", session.LiveReady),
	})
	require.Empty(t, events,
		"three sessions that were ALREADY idle are not three transitions — that is the level-triggered bug")

	// Still nothing while they stay idle: a level would re-fire on every poll.
	require.Empty(t, w.observe([]session.InstanceData{
		withLiveness("alpha", session.LiveReady),
		withLiveness("bravo", session.LiveReady),
		withLiveness("charlie", session.LiveReady),
	}))
}

func TestFleetWatcher_ReportsTheEdgeIntoIdle(t *testing.T) {
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha"), fleetRunning("bravo")}))

	events := w.observe([]session.InstanceData{
		withLiveness("alpha", session.LiveReady),
		fleetRunning("bravo"),
	})
	require.Len(t, events, 1, "only the session that changed is reported")
	require.Equal(t, "alpha", events[0].Title)
	require.Equal(t, watchStopIdle, events[0].Reason)
	require.NotNil(t, events[0].Session, "the record rides along so a driver acts without a second call")

	// The same idle state on the next poll is not a new edge.
	require.Empty(t, w.observe([]session.InstanceData{
		withLiveness("alpha", session.LiveReady),
		fleetRunning("bravo"),
	}))

	// Going back to work and finishing again IS a new edge.
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha"), fleetRunning("bravo")}))
	again := w.observe([]session.InstanceData{withLiveness("alpha", session.LiveReady), fleetRunning("bravo")})
	require.Len(t, again, 1)
	require.Equal(t, watchStopIdle, again[0].Reason)
}

// --include-current is the level query, kept available for a driver that wants a
// starting picture — but it must be asked for.
func TestFleetWatcher_IncludeCurrentReportsTheStartingSnapshot(t *testing.T) {
	w := newFleetWatcher(true)
	events := w.observe([]session.InstanceData{
		withLiveness("alpha", session.LiveReady),
		fleetRunning("bravo"),
		withLiveness("charlie", session.LiveLost),
	})
	require.Equal(t, map[string]watchStopReason{
		"alpha":   watchStopIdle,
		"charlie": watchStopLost,
	}, reasons(events), "the working session is not a stop and is never reported")
}

// A driver responds differently to each of these; without them it must preview the
// pane and read terminal text to guess, which is what #3009 was filed about.
func TestClassifyWatchStop_SaysWhy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		data   session.InstanceData
		reason watchStopReason
	}{
		{"idle", withLiveness("s", session.LiveReady), watchStopIdle},
		{"usage limit auto-resumes", withLiveness("s", session.LiveLimitReached), watchStopUsageLimited},
		{"lost needs restore", withLiveness("s", session.LiveLost), watchStopLost},
		{"dead", withLiveness("s", session.LiveDead), watchStopDead},
		{"archived", withLiveness("s", session.LiveArchived), watchStopArchived},
		{"working is not a stop", fleetRunning("s"), watchWorking},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, detail := classifyWatchStop(tc.data)
			require.Equal(t, tc.reason, reason)
			if tc.reason.stopped() {
				require.NotEmpty(t, detail, "every stop must carry a reason a driver can act on")
			}
		})
	}
}

// The rule that matters most: an idle report tells a driver to ACT, so a
// fabricated one makes it interrupt a working session.
func TestClassifyWatchStop_UnknownIsNeverIdle(t *testing.T) {
	t.Run("unconfirmed startup", func(t *testing.T) {
		d := withLiveness("s", session.LiveReady) // a liveness value that describes nothing
		d.StartupStateUnknown = true
		reason, detail := classifyWatchStop(d)
		require.Equal(t, watchStopUnknown, reason,
			"a record whose startup could not be confirmed must not be read as idle, whatever its liveness says")
		require.NotEmpty(t, detail)
	})

	t.Run("no liveness axis at all", func(t *testing.T) {
		d := session.InstanceData{ID: "x", Title: "s", Path: "/w/s"} // LivenessUnset, zero Status
		reason, _ := classifyWatchStop(d)
		require.Equal(t, watchStopUnknown, reason,
			"a record af cannot classify reports unknown; the single-title path's legacy-status fallback is deliberately not used here")
	})

	t.Run("legacy Status cannot rescue it either", func(t *testing.T) {
		// Running is Status's ZERO VALUE, so "Status == Running" is also true of a
		// record that never had a status set. An earlier version of this code read it
		// as "working"; that was inventing an answer from an unset field rather than
		// falling back to a legacy one, and this case is what caught it.
		explicit := session.InstanceData{ID: "x", Title: "s", Path: "/w/s", Status: session.Running}
		empty := session.InstanceData{ID: "y", Title: "t", Path: "/w/t"}
		require.Equal(t, explicit.Status, empty.Status,
			"premise: an explicit Running is byte-identical to an unset status, so it carries no information")

		reason, _ := classifyWatchStop(explicit)
		require.Equal(t, watchStopUnknown, reason,
			"af cannot tell these apart, so it must not claim to")
	})
}

// A create/kill/archive/restore/handoff in flight is a session in motion. Waking a
// driver for it would report a state that is about to change on its own.
func TestClassifyWatchStop_InFlightOperationsAreNotStops(t *testing.T) {
	for _, op := range []session.InFlightOp{
		session.OpCreating, session.OpKilling, session.OpArchiving,
		session.OpRestoring, session.OpReplacing, session.OpRespawning,
	} {
		d := withLiveness("s", session.LiveReady)
		d.InFlightOp = op
		reason, _ := classifyWatchStop(d)
		require.Equalf(t, watchWorking, reason, "op %v is mid-transition, not a stop", op)
	}
}

// Titles are reused. A kill-and-recreate under the same name is a DIFFERENT
// session, and carrying the dead one's phase onto it would either suppress the new
// session's first real transition or report it the instant it was created.
func TestFleetWatcher_KeysBySessionIdNotTitle(t *testing.T) {
	w := newFleetWatcher(false)
	old := withLiveness("worker", session.LiveReady)
	old.ID = "id-old"
	require.Empty(t, w.observe([]session.InstanceData{old}))

	// Same title, new session, already idle. It is not the session we baselined.
	fresh := withLiveness("worker", session.LiveReady)
	fresh.ID = "id-new"
	events := w.observe([]session.InstanceData{fresh})

	// TWO events, not one, and asserting on a title-keyed map would hide that: the
	// old session is gone and a different session now holds the name. Keying by
	// title anywhere — here or in the watcher — loses exactly this.
	require.Len(t, events, 2, "a recycled title is two facts: one session ended, another arrived")
	byID := map[string]watchStopReason{}
	for _, e := range events {
		byID[e.ID] = e.Reason
	}
	require.Equal(t, watchStopIdle, byID["id-new"],
		"the new session is reported on its own merits rather than inheriting the old one's phase")
	require.Equal(t, watchStopGone, byID["id-old"],
		"and the session that vanished is reported as gone, named by ITS id — a driver seeing only the "+
			"shared title could not tell which of the two records disappeared")
}

func TestFleetWatcher_ReportsASessionThatDisappears(t *testing.T) {
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha"), fleetRunning("bravo")}))

	events := w.observe([]session.InstanceData{fleetRunning("bravo")})
	require.Len(t, events, 1)
	require.Equal(t, "alpha", events[0].Title)
	require.Equal(t, watchStopGone, events[0].Reason)
	require.Nil(t, events[0].Session, "there is no record left to hand a driver")

	// And it is reported once, not on every later poll.
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("bravo")}))
}

// A session created after priming is not news while it works; its stop is reported
// when it happens.
func TestFleetWatcher_SessionAppearingAfterPriming(t *testing.T) {
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha")}))
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha"), fleetRunning("bravo")}),
		"a new session that is working is not a transition")

	events := w.observe([]session.InstanceData{fleetRunning("alpha"), withLiveness("bravo", session.LiveReady)})
	require.Equal(t, map[string]watchStopReason{"bravo": watchStopIdle}, reasons(events))
}

// Several transitions in one poll must come out in a stable order, or a driver
// reading the first line gets whatever the map iteration happened to yield.
func TestFleetWatcher_MultipleTransitionsAreOrdered(t *testing.T) {
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("zulu"), fleetRunning("alpha"), fleetRunning("mike")}))

	events := w.observe([]session.InstanceData{
		withLiveness("zulu", session.LiveReady),
		withLiveness("alpha", session.LiveLost),
		withLiveness("mike", session.LiveReady),
	})
	require.Len(t, events, 3)
	require.Equal(t, []string{"alpha", "mike", "zulu"},
		[]string{events[0].Title, events[1].Title, events[2].Title})
}

// The loop blocks while nothing changes, then returns the transition. This is the
// property the issue asked for in one sentence: "block until any session needs me".
func TestWatchFleet_BlocksUntilSomethingChanges(t *testing.T) {
	polls := 0
	deps := fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			polls++
			if polls < 4 {
				return []session.InstanceData{fleetRunning("alpha"), withLiveness("bravo", session.LiveReady)}, watchSourceDaemon, nil
			}
			return []session.InstanceData{withLiveness("alpha", session.LiveReady), withLiveness("bravo", session.LiveReady)}, watchSourceDaemon, nil
		},
		interval: time.Second,
		timeout:  time.Hour,
		now:      func() time.Time { return time.Unix(0, 0) },
		sleep:    func(time.Duration) {},
	}

	events, err := watchFleet(deps, false)
	require.NoError(t, err)
	require.Len(t, events, 1, "bravo was already idle at the baseline and is not a transition")
	require.Equal(t, "alpha", events[0].Title)
	require.Equal(t, watchStopIdle, events[0].Reason)
	require.Equal(t, 4, polls, "it kept polling while nothing changed")
}

// Several sessions finishing inside one interval is the normal case for a fleet.
// Reporting one and dropping the rest would lose them permanently — the next call
// re-baselines, so the dropped transitions are never reported at all.
func TestWatchFleet_ReturnsEveryEventFromThePollThatFired(t *testing.T) {
	polls := 0
	deps := fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			polls++
			if polls == 1 {
				return []session.InstanceData{fleetRunning("alpha"), fleetRunning("bravo"), fleetRunning("charlie")}, watchSourceDaemon, nil
			}
			return []session.InstanceData{
				withLiveness("alpha", session.LiveReady),
				withLiveness("bravo", session.LiveLimitReached),
				fleetRunning("charlie"),
			}, watchSourceDaemon, nil
		},
		interval: time.Second, timeout: time.Hour,
		now:   func() time.Time { return time.Unix(0, 0) },
		sleep: func(time.Duration) {},
	}

	events, err := watchFleet(deps, false)
	require.NoError(t, err)
	require.Equal(t, map[string]watchStopReason{
		"alpha": watchStopIdle,
		"bravo": watchStopUsageLimited,
	}, reasons(events), "both transitions come back; charlie is still working and is not one")
}

func TestWatchFleet_TimesOutRatherThanBlockingForever(t *testing.T) {
	clock := time.Unix(0, 0)
	deps := fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			return []session.InstanceData{fleetRunning("alpha")}, watchSourceDaemon, nil
		},
		interval: time.Second,
		timeout:  10 * time.Second,
		now:      func() time.Time { return clock },
		sleep:    func(d time.Duration) { clock = clock.Add(d) },
	}
	_, err := watchFleet(deps, false)
	require.Error(t, err)
	require.Contains(t, err.Error(), "timed out")
	require.Contains(t, err.Error(), "1 watched", "the message says how many sessions were being watched")
}

// A read failure must surface, not read as an empty fleet: an empty fleet looks
// like "nothing is happening" and parks a driver until its timeout.
func TestWatchFleet_SurfacesAReadFailure(t *testing.T) {
	deps := fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			return nil, watchSourceNone, errors.New("daemon unreachable")
		},
		interval: time.Second, timeout: time.Hour,
		now:   func() time.Time { return time.Unix(0, 0) },
		sleep: func(time.Duration) {},
	}
	_, err := watchFleet(deps, false)
	require.ErrorContains(t, err, "daemon unreachable")
}

// Measured on the box this was built against: --include-current reported 440
// archived sessions and 6 idle ones. A starting picture is "what needs me now",
// and an archived session is inert by construction — it cannot change on its own
// and a driver cannot act on it. Burying the actionable lines is the "loop with
// extra steps" outcome the feature exists to avoid.
func TestFleetWatcher_IncludeCurrentOmitsTheArchivedShelf(t *testing.T) {
	w := newFleetWatcher(true)
	snapshot := []session.InstanceData{withLiveness("live-idle", session.LiveReady)}
	for _, name := range []string{"shelf-a", "shelf-b", "shelf-c"} {
		snapshot = append(snapshot, withLiveness(name, session.LiveArchived))
	}

	events := w.observe(snapshot)
	require.Equal(t, map[string]watchStopReason{"live-idle": watchStopIdle}, reasons(events),
		"the shelf is not a starting picture of what needs attention")
}

// But being archived WHILE a driver is watching is news — something shelved a
// session out from under it.
func TestFleetWatcher_ReportsATransitionIntoArchived(t *testing.T) {
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha")}))

	events := w.observe([]session.InstanceData{withLiveness("alpha", session.LiveArchived)})
	require.Equal(t, map[string]watchStopReason{"alpha": watchStopArchived}, reasons(events))
}

// A `gone` event must still identify WHICH session went. In the kill-and-recreate
// case the same poll emits a gone and an arrival under one title, so a driver that
// only has the title cannot tell them apart.
func TestFleetWatcher_GoneEventKeepsSessionIdentity(t *testing.T) {
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("alpha")}))

	events := w.observe(nil)
	require.Len(t, events, 1)
	require.Equal(t, watchStopGone, events[0].Reason)
	require.Equal(t, "id-alpha", events[0].ID, "the vanished session is named by its stable id")
	require.Equal(t, "/w/alpha", events[0].Path)
}

// Version skew: a newer daemon can send an InFlightOp this build has no name for.
// Matching only the known ops would fall through to a liveness field that is stale
// BECAUSE an operation is running, and report a mid-transition session as idle.
func TestClassifyWatchStop_UnknownInFlightOpIsNotIdle(t *testing.T) {
	d := withLiveness("s", session.LiveReady)
	d.InFlightOp = session.InFlightOp(9999) // from a future daemon
	reason, _ := classifyWatchStop(d)
	require.Equal(t, watchWorking, reason,
		"an operation this build cannot name is still an operation in flight")
}

// MarkUserKilled does not clear StartupStateUnknown, so both are legitimately true
// during teardown. Telling a driver to "inspect it and remove it explicitly" there
// is advice to do what is already happening.
func TestClassifyWatchStop_KillIntentOutranksStartupUncertainty(t *testing.T) {
	d := withLiveness("s", session.LiveReady)
	d.StartupStateUnknown = true
	d.UserKilled = true
	reason, detail := classifyWatchStop(d)
	require.Equal(t, watchStopKilled, reason)
	require.Contains(t, detail, "teardown")
}

// A pre-#1195 record read off disk has no liveness axis, but its non-zero legacy
// Status values are unambiguous and should be used rather than discarded.
func TestClassifyWatchStop_LegacyStatusIsUsedWhereItIsUnambiguous(t *testing.T) {
	legacy := func(st session.Status) session.InstanceData {
		return session.InstanceData{ID: "x", Title: "s", Path: "/w/s", Status: st}
	}
	idle, _ := classifyWatchStop(legacy(session.Ready))
	require.Equal(t, watchStopIdle, idle, "legacy Ready is unambiguous")

	loading, _ := classifyWatchStop(legacy(session.Loading))
	require.Equal(t, watchWorking, loading)

	// Running is the ZERO value, so it cannot be told from a record that never had
	// a status set — the one legacy value that must stay unknown.
	ambiguous, _ := classifyWatchStop(legacy(session.Running))
	require.Equal(t, watchStopUnknown, ambiguous,
		"Running is Status's zero value and carries no information")
}

// --interval and --timeout are validated independently, so an interval longer than
// the timeout is accepted. An unconditional sleep would make the advertised bound a
// fiction: poll once, block for the interval, then report the short timeout.
func TestWatchFleet_NeverSleepsPastTheDeadline(t *testing.T) {
	clock := time.Unix(0, 0)
	var slept []time.Duration
	deps := fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			return []session.InstanceData{fleetRunning("alpha")}, watchSourceDaemon, nil
		},
		interval: time.Hour,
		timeout:  5 * time.Second,
		now:      func() time.Time { return clock },
		sleep:    func(d time.Duration) { slept = append(slept, d); clock = clock.Add(d) },
	}
	_, err := watchFleet(deps, false)
	require.ErrorContains(t, err, "timed out")
	require.Equal(t, []time.Duration{5 * time.Second}, slept,
		"the wait is clamped to the remaining timeout, not the full hour")
}

func TestDescribeWatchEvent_QualifiesOnlyWhenTitlesCanCollide(t *testing.T) {
	e := watchEvent{Title: "worker", Path: "/w/proj-a/worker", Reason: watchStopIdle, Detail: "d"}
	require.Equal(t, "worker\tidle\td", describeWatchEvent(e, false),
		"a single-project fleet has unique titles and stays short")
	require.Equal(t, "worker\t/w/proj-a/worker\tidle\td", describeWatchEvent(e, true),
		"an all-project fleet can hold two 'worker's, so the path says which")
}

// A newer daemon's Liveness value must fail closed, not fall through to the legacy
// Status axis. That fallback is only valid for a record with NO liveness axis; a
// record that HAS one this build cannot read is not a legacy record, and reading
// its compatibility status could emit `idle` for a state the client does not
// understand.
func TestClassifyWatchStop_UnknownLivenessDoesNotUseTheLegacyFallback(t *testing.T) {
	d := session.InstanceData{ID: "x", Title: "s", Path: "/w/s",
		Liveness: session.Liveness(9999), // from a future daemon
		Status:   session.Ready,          // compatibility value that would say "idle"
	}
	reason, detail := classifyWatchStop(d)
	require.Equal(t, watchStopUnknown, reason,
		"an unreadable liveness must not be rescued by a Status field that says idle")
	require.Contains(t, detail, "upgrade af")
}

// A pre-#1195 record read off disk can carry its terminal state only on the legacy
// axis. Reporting those as `unknown` loses an answer af actually has.
func TestClassifyWatchStop_LegacyTerminalStatuses(t *testing.T) {
	legacy := func(st session.Status) session.InstanceData {
		return session.InstanceData{ID: "x", Title: "s", Path: "/w/s", Status: st}
	}
	lost, _ := classifyWatchStop(legacy(session.Lost))
	require.Equal(t, watchStopLost, lost)

	// Dead rolls forward to lost: deaths have recorded as Lost since #1108, and
	// `lost` is the reason carrying the recovery instruction.
	dead, detail := classifyWatchStop(legacy(session.Dead))
	require.Equal(t, watchStopLost, dead)
	require.Contains(t, detail, "restore")

	archived, _ := classifyWatchStop(legacy(session.Archived))
	require.Equal(t, watchStopArchived, archived)

	// A delete in progress is motion, matching classifyActivityByStatus; its
	// outcome arrives as a `gone` event.
	deleting, _ := classifyWatchStop(legacy(session.Deleting))
	require.Equal(t, watchWorking, deleting)
}

// Switching projections mid-watch would manufacture transitions: a pending create
// lives in the daemon's memory and not on disk, so a daemon->disk fallback reads as
// every such session vanishing, and the return trip as them arriving.
func TestWatchFleet_RefusesToCompareTwoSnapshotSources(t *testing.T) {
	polls := 0
	deps := fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			polls++
			if polls == 1 {
				return []session.InstanceData{fleetRunning("alpha"), fleetRunning("mid-create")}, watchSourceDaemon, nil
			}
			// The daemon read failed and the disk projection does not know about the
			// in-memory create.
			return []session.InstanceData{fleetRunning("alpha")}, watchSourceDisk, nil
		},
		interval: time.Second, timeout: time.Hour,
		now:   func() time.Time { return time.Unix(0, 0) },
		sleep: func(time.Duration) {},
	}

	events, err := watchFleet(deps, false)
	require.Error(t, err, "it must stop rather than report a create-in-flight as gone")
	require.Empty(t, events)
	require.Contains(t, err.Error(), "switched from")
	require.Contains(t, err.Error(), "re-run")
}

// Same-titled sessions in different projects vanishing in one poll are appended
// while ranging a MAP, so title alone leaves their order randomised.
func TestFleetWatcher_OrderingBreaksTiesOnIdentity(t *testing.T) {
	first := session.InstanceData{ID: "id-a", Title: "worker", Path: "/w/proj-a", Liveness: session.LiveRunning}
	second := session.InstanceData{ID: "id-b", Title: "worker", Path: "/w/proj-b", Liveness: session.LiveRunning}

	// Run it repeatedly: a title-only comparator passes this by luck roughly half
	// the time, so one iteration would not catch the regression.
	for attempt := 0; attempt < 50; attempt++ {
		w := newFleetWatcher(false)
		require.Empty(t, w.observe([]session.InstanceData{first, second}))
		events := w.observe(nil)
		require.Len(t, events, 2)
		require.Equalf(t, []string{"id-a", "id-b"}, []string{events[0].ID, events[1].ID},
			"attempt %d: same-titled sessions must order deterministically", attempt)
	}
}

// A session committed to an account swap whose replacement has reached LiveReady
// before the swap's mission delivery settles is still IN MOTION. The shared
// classifier session.ClassifyActivity gates on PendingAccountSwap before the
// liveness axis (TestPendingAccountSwapActivityRemainsPending, #4027), and the
// fleet form is the half an unattended driver consumes — an `idle` there is an
// instruction to act, and acting on it interrupts the swap mid-transaction. This
// pair of tests (the fleet classifier and the watcher) regression-guards the
// agreement that was lost when PendingAccountSwap became *AccountSwapData and the
// fleet classifier was not updated alongside ClassifyActivity.
func TestClassifyWatchStop_PendingAccountSwapMustNotBeIdle(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	data := session.InstanceData{Liveness: session.LiveReady, PendingAccountSwap: pending}

	activity, _ := session.ClassifyActivity(data)
	reason, _ := classifyWatchStop(data)
	require.Equal(t, session.ActivityPending, activity,
		"sanity: the shared classifier holds the slot for a mid-swap LiveReady record")
	require.Equal(t, watchWorking, reason,
		"classifyWatchStop=%s; the fleet form must report working for a mid-swap session, not idle (the one verdict it must not fabricate). ClassifyActivity=%s", reason, activity)
}

// The watcher itself — not just the classifier — must keep a mid-swap session out
// of any event: neither the --include-current baseline nor an edge transition into
// a mid-swap LiveReady row may emit, because both carry an `idle` that a driver acts
// on. The record is reachable populated: the daemon's manual delivery path drops
// the OpRespawning fence before ClearPendingAccountSwap on an unconfirmed prompt
// (CanRetryPendingManualAccountSwapDelivery documents the exact
// LiveReady/OpNone/PendingAccountSwap!=nil combination).
func TestFleetWatcher_EmitsIdleForPendingAccountSwapRepro(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}

	t.Run("include-current baseline omits a mid-swap session", func(t *testing.T) {
		midSwap := fleetRunning("alpha")
		midSwap.Liveness = session.LiveReady
		midSwap.PendingAccountSwap = pending
		w := newFleetWatcher(true)
		require.Empty(t, w.observe([]session.InstanceData{midSwap}),
			"a starting snapshot must not report a mid-swap session as a stop")
	})

	t.Run("edge transition into a mid-swap session is omitted", func(t *testing.T) {
		w2 := newFleetWatcher(false)
		require.Empty(t, w2.observe([]session.InstanceData{fleetRunning("alpha")}),
			"the baseline working session establishes no transition")

		transitioned := fleetRunning("alpha")
		transitioned.Liveness = session.LiveReady
		transitioned.PendingAccountSwap = pending
		require.Empty(t, w2.observe([]session.InstanceData{transitioned}),
			"a session crossing into a mid-swap LiveReady row is not a stop edge")
	})
}

// A committed kill is terminal even while a swap is pending: MarkUserKilled does
// not clear the swap, and "finish-this-kill" outranks "resume the replacement". This
// matches the order in ClassifyActivity, where UserKilled is checked before
// PendingAccountSwap.
func TestClassifyWatchStop_UserKilledOutranksPendingAccountSwap(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	data := withLiveness("s", session.LiveReady)
	data.PendingAccountSwap = pending
	data.UserKilled = true

	activity, _ := session.ClassifyActivity(data)
	reason, detail := classifyWatchStop(data)
	require.Equal(t, session.ActivityTerminal, activity,
		"sanity: a kill is terminal even when a swap is pending")
	require.Equal(t, watchStopKilled, reason,
		"the fleet classifier reports killed, not working, when both are set")
	require.Contains(t, detail, "teardown")
}

// No regression: once the swap settles (PendingAccountSwap cleared), a LiveReady
// row returns to idle on both paths. The gate must not swallow the normal finished
// case that --include-current and the edge path exist to report.
func TestClassifyWatchStop_PendingAccountSwapClearReleasesToIdle(t *testing.T) {
	// Mid-swap: working.
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	midSwap := withLiveness("s", session.LiveReady)
	midSwap.PendingAccountSwap = pending
	require.Equal(t, watchWorking, mustReason(classifyWatchStop(midSwap)))

	// Settled: nil pointer, and the same LiveReady row reports idle again.
	settled := withLiveness("s", session.LiveReady)
	settled.PendingAccountSwap = nil
	require.Equal(t, watchStopIdle, mustReason(classifyWatchStop(settled)),
		"once the swap clears, a LiveReady row returns to idle on both paths")

	// And the watcher reports the working -> idle edge once it clears.
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{midSwap})) // working baseline
	events := w.observe([]session.InstanceData{settled})
	require.Equal(t, map[string]watchStopReason{"s": watchStopIdle}, reasons(events),
		"clearing the swap produces the working -> idle edge a driver has been waiting for")
}

// A pending swap does not mask a terminal backing runtime. Once the status
// loop has probed an automatic swap to LiveLost while the marker still sits on
// the row (TestRefreshStatuses_PendingAccountSwapDoesNotSuppressNonLimitRows),
// fleet watch must report `lost` so a driver gets the restore instruction
// rather than holding the row as working until --timeout. The same outranks
// dead and archived, which carry their own actionable instructions.
func TestClassifyWatchStop_TerminalLivenessOutranksPendingAccountSwap(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	for _, liveness := range []session.Liveness{session.LiveLost, session.LiveDead, session.LiveArchived} {
		data := withLiveness("s", liveness)
		data.PendingAccountSwap = pending
		data.InFlightOp = session.OpNone
		reason, _ := classifyWatchStop(data)
		require.NotEqual(t, watchWorking, reason,
			"liveness=%v: a terminal backing runtime must not be masked as working by a pending swap", liveness)
	}

	// The reachable case from the daemon: an automatic swap probed to LiveLost
	// while PendingAccountSwap is still set. The fleet classifier reports lost,
	// and the watcher emits the lost edge a driver needs to restore from.
	lost := withLiveness("s", session.LiveLost)
	lost.PendingAccountSwap = pending
	require.Equal(t, watchStopLost, mustReason(classifyWatchStop(lost)))

	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("s")}),
		"the working baseline establishes no transition")
	// Probe lands LiveLost under the still-pending swap: the working -> lost
	// edge is reported, not swallowed by the pending-swap gate.
	transitioned := fleetRunning("s")
	transitioned.Liveness = session.LiveLost
	transitioned.PendingAccountSwap = pending
	events := w.observe([]session.InstanceData{transitioned})
	require.Equal(t, map[string]watchStopReason{"s": watchStopLost}, reasons(events),
		"a mid-swap session going lost is reported as lost, not held as working")
}

// A pending swap parked at a usage limit on the incoming identity outranks the
// swap. ParkManualAccountSwapAtLimit keeps PendingAccountSwap populated while
// setting Liveness to LiveLimitReached, and it does NOT release the respawn
// fence (the settle path lowers it only on success), so the row reaches the
// watch path with OpRespawning still up. The InFlightOp axis below would
// otherwise hold that row as in motion and suppress the `usage-limited` edge a
// driver needs to leave the session alone through its reset window; the gate
// reports the stop ahead of that axis instead.
func TestClassifyWatchStop_UsageLimitOutranksPendingAccountSwap(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	// The daemon snapshot of a parked swap carries the respawn fence the park
	// kept: ParkManualAccountSwapAtLimit requires OpRespawning and does not clear
	// it, so the InFlightOp axis would mask the stop without the gate reporting it.
	parked := withLiveness("s", session.LiveLimitReached)
	parked.PendingAccountSwap = pending
	parked.InFlightOp = session.OpRespawning
	reason, detail := classifyWatchStop(parked)
	require.Equal(t, watchStopUsageLimited, reason,
		"a mid-swap row parked at a usage limit reports the stop, not working")
	require.Contains(t, detail, "usage limit")

	// A parked row with the fence released (the disk-scrubbed view, or after the
	// limit lifts) still reports usage-limited rather than working: the swap gate
	// lets LiveLimitReached fall through to the liveness axis below.
	released := withLiveness("s", session.LiveLimitReached)
	released.PendingAccountSwap = pending
	released.InFlightOp = session.OpNone
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(released)),
		"a mid-swap row parked at a usage limit with no in-flight op reports usage-limited")

	// The watcher emits the working -> usage-limited edge, not silence.
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("s")}),
		"the working baseline establishes no transition")
	transitioned := fleetRunning("s")
	transitioned.Liveness = session.LiveLimitReached
	transitioned.PendingAccountSwap = pending
	transitioned.InFlightOp = session.OpRespawning
	events := w.observe([]session.InstanceData{transitioned})
	require.Equal(t, map[string]watchStopReason{"s": watchStopUsageLimited}, reasons(events),
		"a mid-swap session parked at a usage limit is reported as usage-limited, not held as working")
}

// A pending swap whose replacement vanished before readiness outranks the swap:
// the delivery path marks the row StartupStateUnknown while keeping
// PendingAccountSwap (TestHandoffAccountReadinessFailureBecomesInert), so the
// row is inert and operator-action-required. Holding it as `working` would mask
// the `unknown` a driver needs to inspect and remove the runtime, leaving fleet
// watch to time out instead. StartupStateUnknown outranks the swap the way a
// terminal runtime does, and the gate lets it fall through to its own axis.
func TestClassifyWatchStop_StartupUnknownOutranksPendingAccountSwap(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	// MarkStartupStateUnknown clears the in-flight op (the create attempt has
	// settled into an explicit blocked outcome), so the row reaches the watch
	// path as inert; the gate must still let it fall through to the unknown axis
	// ahead of the in-flight-op axis below.
	inert := withLiveness("s", session.LiveReady)
	inert.PendingAccountSwap = pending
	inert.StartupStateUnknown = true
	inert.InFlightOp = session.OpNone
	reason, detail := classifyWatchStop(inert)
	require.Equal(t, watchStopUnknown, reason,
		"a mid-swap row marked startup-unknown reports unknown, not working")
	require.Contains(t, detail, "inspect it and remove it")

	// StartupStateUnknown outranks the swap even when the liveness axis is also a
	// stop: the inert row is operator-action-required, not parked at a limit.
	limitAndUnknown := withLiveness("s", session.LiveLimitReached)
	limitAndUnknown.PendingAccountSwap = pending
	limitAndUnknown.StartupStateUnknown = true
	limitAndUnknown.InFlightOp = session.OpNone
	require.Equal(t, watchStopUnknown, mustReason(classifyWatchStop(limitAndUnknown)),
		"startup-unknown outranks a usage limit on a mid-swap row")

	// The watcher emits the working -> unknown edge, not silence.
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("s")}),
		"the working baseline establishes no transition")
	transitioned := fleetRunning("s")
	transitioned.Liveness = session.LiveReady
	transitioned.PendingAccountSwap = pending
	transitioned.StartupStateUnknown = true
	events := w.observe([]session.InstanceData{transitioned})
	require.Equal(t, map[string]watchStopReason{"s": watchStopUnknown}, reasons(events),
		"a mid-swap session that went startup-unknown is reported as unknown, not held as working")
}

// An actively executing AUTOMATIC account-swap resume must stay `working`, not
// report `usage-limited`. resumeFromLimitLockedOutcome raises OpRespawning,
// then SelectAccountAutomatically installs PendingAccountSwap while the
// ORIGINAL account's LiveLimitReached is still present, before
// RespawnForAccountSwapWithLiveBoundary clears it. A daemon snapshot in that
// window carries all three fields, but the replacement has not settled: the
// limit is the outgoing identity's stale value, and the gate above is scoped
// to a MANUAL parked swap (ParkManualAccountSwapAtLimit requires Manual), so
// the automatic row falls through to the InFlightOp axis and is held as in
// motion — the verdict a driver needs while the replacement delivers, instead
// of fleet watch returning early with a usage-limited edge.
func TestClassifyWatchStop_ActiveAutomaticAccountSwapResumeStaysWorking(t *testing.T) {
	// SelectAccountAutomatically builds PendingAccountSwap without setting
	// Manual: an automatic swap, not an operator-initiated one.
	pending := &session.AccountSwapData{
		From:                  "ambient",
		To:                    "work",
		Mission:               "continue under the new account",
		MissionDeliveryStatus: session.PromptCouldNotConfirm,
	}
	// The active-resume snapshot: OpRespawning raised, PendingAccountSwap
	// installed, original LiveLimitReached still present.
	active := withLiveness("s", session.LiveLimitReached)
	active.PendingAccountSwap = pending
	active.InFlightOp = session.OpRespawning
	reason, detail := classifyWatchStop(active)
	require.Equal(t, watchWorking, reason,
		"an actively executing automatic account-swap resume is in motion, not parked at a limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the mid-replacement row emits.
	midSwap := fleetRunning("s")
	midSwap.Liveness = session.LiveLimitReached
	midSwap.PendingAccountSwap = pending
	midSwap.InFlightOp = session.OpRespawning
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{midSwap}),
		"a session mid-automatic-swap resume must not be reported as a stop")

	// Sanity: once the swap settles (PendingAccountSwap cleared) a LiveLimitReached
	// row with OpNone falls through to the liveness switch and reports the limit
	// the way a non-swap row does — the gate does not swallow a settled row
	// forever. The crash-recovered pre-respawn shape (PendingAccountSwap still
	// populated with OpNone) is held as `working` by its own gate below, covered
	// by TestClassifyWatchStop_CrashRecoveredAutomaticAccountSwapPreRespawnStaysWorking.
	settled := withLiveness("s", session.LiveLimitReached)
	settled.InFlightOp = session.OpNone
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(settled)),
		"once the swap clears, a LiveLimitReached row reports usage-limited via the liveness switch")
}

// A crash-recovered AUTOMATIC swap at the original account's limit must stay
// `working`, not report `usage-limited`. A daemon restart immediately after
// the swap's identity checkpoint strips OpRespawning on the way to disk, and
// FromInstanceData does not rebuild an operation fence for an unresolved
// PendingAccountSwap, so the restored row carries PendingAccountSwap
// (automatic, so the manual-only override above did not match) with the
// ORIGINAL account's stale LiveLimitReached and OpNone until the first
// ResumeLimitedSessions pass re-raises the fence and continues the
// replacement. Reporting `usage-limited` for that row would make fleet watch
// return early and tell the driver the session is parked at a quota wall when
// it is not — the replacement is about to resume — so the gate holds it as
// `working` the way the active-resume path does, scoped to a pending
// automatic swap because a genuine re-park at the incoming identity's limit
// has already cleared the swap marker (the swap settled) and reports the
// limit via the liveness switch.
func TestClassifyWatchStop_CrashRecoveredAutomaticAccountSwapPreRespawnStaysWorking(t *testing.T) {
	// SelectAccountAutomatically builds PendingAccountSwap without setting
	// Manual: an automatic swap, not an operator-initiated one.
	pending := &session.AccountSwapData{
		From:                  "ambient",
		To:                    "work",
		Mission:               "continue under the new account",
		MissionDeliveryStatus: session.PromptCouldNotConfirm,
	}
	// The crash-recovered snapshot: persistence stripped OpRespawning after
	// the swap's identity checkpoint, FromInstanceData did not rebuild the
	// fence for the unresolved PendingAccountSwap, and the ORIGINAL account's
	// stale LiveLimitReached is still on the row.
	crashed := withLiveness("s", session.LiveLimitReached)
	crashed.PendingAccountSwap = pending
	crashed.InFlightOp = session.OpNone
	reason, detail := classifyWatchStop(crashed)
	require.Equal(t, watchWorking, reason,
		"a crash-recovered automatic swap mid-replacement is in motion, not parked at a limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the crash-recovered pre-respawn row emits.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{crashed}),
		"a session crash-recovered mid-automatic-swap must not be reported as a stop")

	// Sanity: a manual swap parked at a usage limit with OpNone still reports
	// usage-limited (ParkManualAccountSwapAtLimit is the one shape the manual
	// override exists for), so the crash-recovery gate does not swallow it.
	parkedManual := withLiveness("s", session.LiveLimitReached)
	parkedManual.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	parkedManual.InFlightOp = session.OpNone
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(parkedManual)),
		"a manual swap parked at a usage limit still reports usage-limited, not working")
}

// A pending swap does not license an unrecognized liveness value to read as
// `working`. A newer daemon may persist a Liveness this build has no constant for
// alongside PendingAccountSwap; the gate above holds only the recognized in-motion
// values, so the unknown value falls through to the unknown-liveness branch —
// failure-closed, the same guarantee TestClassifyWatchStop_UnknownLivenessDoesNotUseTheLegacyFallback
// makes for a non-swap row. Holding it as `working` would make fleet watch time
// out without telling the driver to upgrade, regressing that fail-closed behaviour.
func TestClassifyWatchStop_UnknownLivenessOutranksPendingAccountSwap(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	// A liveness value from a future daemon, with the swap marker a newer daemon
	// can persist alongside it and no in-flight op to mask the stop.
	data := withLiveness("s", session.Liveness(9999))
	data.PendingAccountSwap = pending
	data.InFlightOp = session.OpNone
	reason, detail := classifyWatchStop(data)
	require.Equal(t, watchStopUnknown, reason,
		"a mid-swap row with an unreadable liveness reports unknown, not working")
	require.Contains(t, detail, "upgrade af")

	// The watcher emits the working -> unknown edge, not silence.
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("s")}),
		"the working baseline establishes no transition")
	transitioned := fleetRunning("s")
	transitioned.Liveness = session.Liveness(9999)
	transitioned.PendingAccountSwap = pending
	events := w.observe([]session.InstanceData{transitioned})
	require.Equal(t, map[string]watchStopReason{"s": watchStopUnknown}, reasons(events),
		"a mid-swap session carrying an unreadable liveness is reported as unknown, not held as working")
}

// A manual pending swap parked at a usage limit must not be reported as
// `usage-limited` when its InFlightOp is a value this build does not recognise.
// A newer daemon can persist PendingAccountSwap.Manual at LiveLimitReached with
// an InFlightOp this client has no constant for; the override reports
// `usage-limited` ahead of the InFlightOp axis, so fleet watch would return
// early on a stale limit while an operation it cannot read is still running —
// the fail-closed guarantee that axis makes, inverted. The override is gated
// on the two values a parked swap actually carries (OpRespawning, the fence
// the park keeps; and OpNone, the disk-scrubbed view or the fence released), so
// any other operation falls through to the InFlightOp axis and is held as
// working, the version-skew-safe verdict.
func TestClassifyWatchStop_UnknownInFlightOpOutranksManualSwapUsageLimit(t *testing.T) {
	pending := &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}

	// The recognized parked values still report the usage-limited stop.
	for _, op := range []session.InFlightOp{session.OpRespawning, session.OpNone} {
		parked := withLiveness("s", session.LiveLimitReached)
		parked.PendingAccountSwap = pending
		parked.InFlightOp = op
		require.Equalf(t, watchStopUsageLimited, mustReason(classifyWatchStop(parked)),
			"op %v: a parked manual swap reports usage-limited, not working", op)
	}

	// A newer daemon's unrecognised InFlightOp value falls through to the
	// InFlightOp axis and is held as working instead of returning early on the
	// stale limit.
	unknown := withLiveness("s", session.LiveLimitReached)
	unknown.PendingAccountSwap = pending
	unknown.InFlightOp = session.InFlightOp(9999)
	reason, detail := classifyWatchStop(unknown)
	require.Equal(t, watchWorking, reason,
		"a parked manual swap carrying an unrecognised in-flight op is held as working, not reported usage-limited")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the unrecognised-op row emits a stop.
	midSwap := fleetRunning("s")
	midSwap.Liveness = session.LiveLimitReached
	midSwap.PendingAccountSwap = pending
	midSwap.InFlightOp = session.InFlightOp(9999)
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{midSwap}),
		"a parked manual swap with an unrecognised in-flight op must not be reported as a stop")
}

// A MANUAL account swap that has committed its incoming identity but not yet
// started its replacement must stay `working`, not report `usage-limited`.
// handoffAccount on a session already at LiveLimitReached builds a manual swap
// with reason HandoffReasonUsageLimit and runs it through
// resumeFromLimitLockedOutcome: after commitNewAccountSwapIdentity but before
// RespawnForAccountSwapWithLiveBoundary clears the outgoing account's stale
// liveness, the snapshot carries PendingAccountSwap.Manual, the OUTGOING
// identity's stale LiveLimitReached, OpRespawning, and
// ReplacementPanesStarted=false. The parked-swap override above requires
// ReplacementPanesStarted (a genuine ParkManualAccountSwapAtLimit park always
// has it set), so this active-resume row falls through to the InFlightOp axis
// and is held as `working` — the verdict a driver needs while the requested
// replacement executes, instead of fleet watch returning early on the
// outgoing account's stale limit.
func TestClassifyWatchStop_ManualSwapActiveResumeStaysWorking(t *testing.T) {
	// handoffAccount's swap commits the incoming identity, but the replacement
	// panes have not started: ReplacementPanesStarted is false.
	pending := &session.AccountSwapData{
		Manual:  true,
		From:    "ambient",
		To:      "work",
		Mission: "continue under the new account",
	}
	active := withLiveness("s", session.LiveLimitReached)
	active.PendingAccountSwap = pending
	active.InFlightOp = session.OpRespawning
	reason, detail := classifyWatchStop(active)
	require.Equal(t, watchWorking, reason,
		"a manual swap whose replacement has not started is in motion, not parked at the incoming identity's limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the active-resume row emits a stop.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{active}),
		"a session mid-manual-swap active resume must not be reported as a stop")

	// Sanity: once the replacement starts and the incoming identity itself
	// parks at a limit (ParkManualAccountSwapAtLimit, reached only after the
	// respawn marked ReplacementPanesStarted), the override fires and reports
	// usage-limited — the active-resume gate does not swallow the genuine
	// parked row.
	parked := withLiveness("s", session.LiveLimitReached)
	parked.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		ReplacementPanesStarted: true,
		Mission:                 "continue under the new account",
		MissionDeliveryStatus:   session.PromptCouldNotConfirm,
	}
	parked.InFlightOp = session.OpRespawning
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(parked)),
		"a manual swap parked at the incoming identity's limit reports usage-limited")
}

// An AUTOMATIC swap whose replacement itself reached the INCOMING identity's
// usage wall must report `usage-limited`, not be held as `working`.
// settleReplacementRuntime re-parks an automatic replacement at
// LiveLimitReached while retaining PendingAccountSwap (it does NOT clear the
// swap marker the way a settled swap does), and the error path's
// EndLimitResume then lowers the fence to OpNone — a row genuinely parked at
// the incoming identity's limit. It carries ReplacementPanesStarted=true
// (RespawnForAccountSwapWithLiveBoundary completed before settle), which
// distinguishes it from the crash-recovered pre-respawn row above. The
// crash-recovery gate is scoped to !ReplacementPanesStarted, so this genuine
// incoming-limit park falls through to the liveness switch and reports
// `usage-limited` — the edge a driver is owed while the scheduler waits out
// the incoming identity's reset window.
func TestClassifyWatchStop_AutomaticSwapIncomingLimitParkReportsUsageLimited(t *testing.T) {
	// SelectAccountAutomatically builds PendingAccountSwap without Manual; the
	// replacement started (ReplacementPanesStarted=true) and then hit its own
	// limit, so the fence was lowered to OpNone.
	pending := &session.AccountSwapData{
		From:                    "ambient",
		To:                      "work",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
	}
	parked := withLiveness("s", session.LiveLimitReached)
	parked.PendingAccountSwap = pending
	parked.InFlightOp = session.OpNone
	reason, detail := classifyWatchStop(parked)
	require.Equal(t, watchStopUsageLimited, reason,
		"an automatic swap parked at the incoming identity's limit reports usage-limited, not working")
	require.Contains(t, detail, "usage limit",
		"the stop carries the liveness axis's usage-limit reason")

	// The watcher emits the working -> usage-limited edge, not silence.
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("s")}),
		"the working baseline establishes no transition")
	transitioned := fleetRunning("s")
	transitioned.Liveness = session.LiveLimitReached
	transitioned.PendingAccountSwap = pending
	transitioned.InFlightOp = session.OpNone
	events := w.observe([]session.InstanceData{transitioned})
	require.Equal(t, map[string]watchStopReason{"s": watchStopUsageLimited}, reasons(events),
		"a session that parks at the incoming identity's limit mid-automatic-swap is reported as usage-limited, not held as working")

	// Sanity: the crash-recovered pre-respawn shape (ReplacementPanesStarted
	// false) is still held as working by its gate above.
	crashed := withLiveness("s", session.LiveLimitReached)
	crashed.PendingAccountSwap = &session.AccountSwapData{
		From:    "ambient",
		To:      "work",
		Mission: "continue under the new account",
	}
	crashed.InFlightOp = session.OpNone
	require.Equal(t, watchWorking, mustReason(classifyWatchStop(crashed)),
		"a crash-recovered automatic swap mid-replacement is still held as working")
}

// A MANUAL account swap that has started its replacement but is still
// actively delivering must stay `working`, not report `usage-limited`, when
// the row still carries the OUTGOING account's stale limit.
// RespawnForAccountSwapWithLiveBoundary sets ReplacementPanesStarted, then
// resumeFromLimitLockedOutcome's restorePendingLiveness re-parks the limit
// under the resume fence before settleReplacementRuntime has checked or
// delivered to the incoming runtime, so the post-respawn snapshot carries
// PendingAccountSwap.Manual, the outgoing identity's stale LiveLimitReached,
// OpRespawning, and ReplacementPanesStarted=true. The limit is attributed to
// the OUTGOING identity (limitAccount/limitAgent), while the committed
// incoming identity is the current account/agent, so the parked-swap
// override's identity gate does not match and the row falls through to the
// InFlightOp axis, which holds OpRespawning as working — the verdict a driver
// needs while the replacement executes, instead of fleet watch returning
// early on the outgoing account's stale limit.
func TestClassifyWatchStop_ManualSwapPostRespawnStaleLimitStaysWorking(t *testing.T) {
	// The replacement started, but the outgoing account's stale limit is still
	// on the row: limitAccount/limitAgent name the OUTGOING identity, while
	// Account/CurrentAgent name the committed incoming identity.
	active := withLiveness("s", session.LiveLimitReached)
	active.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
	}
	active.InFlightOp = session.OpRespawning
	active.Account = "personal"
	active.CurrentAgent = "codex"
	active.LimitAccount = "work"
	active.LimitAgent = "aider"
	reason, detail := classifyWatchStop(active)
	require.Equal(t, watchWorking, reason,
		"a manual swap mid-post-respawn delivery carrying the outgoing account's stale limit stays working, not parked at the incoming identity's limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the post-respawn active-resume row emits a stop.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{active}),
		"a session mid-post-swap active resume must not be reported as a stop")

	// Sanity: the same row with the limit attributed to the INCOMING identity
	// (ParkManualAccountSwapAtLimit sets limitAccount/limitAgent to the current
	// account/agent) reports usage-limited — the identity gate does not swallow
	// the genuine parked row.
	parked := withLiveness("s", session.LiveLimitReached)
	parked.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
		MissionDeliveryStatus:   session.PromptNotDelivered,
	}
	parked.InFlightOp = session.OpRespawning
	parked.Account = "personal"
	parked.CurrentAgent = "codex"
	parked.LimitAccount = "personal"
	parked.LimitAgent = "codex"
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(parked)),
		"a manual swap parked at the incoming identity's limit still reports usage-limited")
}

// A genuine manual park read off DISK (the daemon-unavailable fallback) must
// still report `usage-limited`, not be held as `working` by the crash-recovery
// gate. ForStorage scrubs the projection-only CurrentAgent to "" and the
// in-flight op to OpNone before persistence (session/storage.go), while
// retaining the persisted LimitAgent/LimitAccount/Account.
// diskListSessions → ForClientRead does not rebuild CurrentAgent, so a
// disk-fallback row of a ParkManualAccountSwapAtLimit park carries a nonempty
// LimitAgent (the incoming agent, persisted) and LimitAccount == Account (both
// the incoming identity) but CurrentAgent == "". The crash-recovery gate must
// not let the LimitAgent != CurrentAgent mismatch fire on that empty
// CurrentAgent — it would hold the genuine park as `working` and make
// `sessions watch --include-current` time out instead of reporting the
// incoming account's quota wall whenever the daemon is unreachable.
func TestClassifyWatchStop_DiskFallbackManualParkReportsUsageLimited(t *testing.T) {
	// The on-disk shape of a genuine ParkManualAccountSwapAtLimit park: the
	// respawn marked ReplacementPanesStarted, the park attributed the wall to
	// the incoming identity (LimitAccount == Account, LimitAgent = incoming
	// agent), and ForStorage scrubbed CurrentAgent to "" and InFlightOp to
	// OpNone.
	diskParked := withLiveness("s", session.LiveLimitReached)
	diskParked.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
		MissionDeliveryStatus:   session.PromptNotDelivered,
	}
	diskParked.InFlightOp = session.OpNone
	diskParked.Account = "personal"
	diskParked.CurrentAgent = "" // scrubbed by ForStorage; not rebuilt on disk read
	diskParked.LimitAccount = "personal"
	diskParked.LimitAgent = "codex" // persisted; nonempty while CurrentAgent is empty
	reason, detail := classifyWatchStop(diskParked)
	require.Equal(t, watchStopUsageLimited, reason,
		"a genuine manual park read off disk reports usage-limited, not working — the crash-recovery gate must not fire on the scrubbed CurrentAgent")
	require.Contains(t, detail, "usage limit",
		"the stop carries the liveness axis's usage-limit reason")

	// The watcher reports the working -> usage-limited edge on the disk
	// fallback, not silence.
	w := newFleetWatcher(false)
	require.Empty(t, w.observe([]session.InstanceData{fleetRunning("s")}),
		"the working baseline establishes no transition")
	events := w.observe([]session.InstanceData{diskParked})
	require.Equal(t, map[string]watchStopReason{"s": watchStopUsageLimited}, reasons(events),
		"a session that parks at the incoming identity's limit reports usage-limited even when read off disk")

	// Sanity: the disk-fallback view of a post-respawn CRASH (the outgoing
	// identity's limit, both persisted) is still held as `working`. The
	// LimitAccount != Account disjunct survives the disk fallback because both
	// are persisted, so the crash does not need the agent comparison.
	crashedDisk := withLiveness("s", session.LiveLimitReached)
	crashedDisk.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
	}
	crashedDisk.InFlightOp = session.OpNone
	crashedDisk.Account = "personal"
	crashedDisk.CurrentAgent = ""     // scrubbed by ForStorage
	crashedDisk.LimitAccount = "work" // OUTGOING identity, persisted
	crashedDisk.LimitAgent = "aider"  // OUTGOING identity, persisted
	require.Equal(t, watchWorking, mustReason(classifyWatchStop(crashedDisk)),
		"a post-respawn crash read off disk, carrying the outgoing identity's limit, is still held as working")
}

// A cross-AGENT manual swap that KEEPS the account label (e.g. claude/work →
// codex/work) and crashes after the post-respawn checkpoint must stay `working`
// in the disk-fallback view, not report `usage-limited`. ForStorage scrubs
// CurrentAgent (session/storage.go) and the disk-fallback read path does not
// rebuild it, so the agent mismatch disjunct above cannot fire; and because the
// incoming identity kept the account label, LimitAccount == Account even though
// the limit is the OUTGOING agent's, so the LimitAccount != Account disjunct
// cannot fire either. Without this gate the row falls through to the liveness
// switch and reports `usage-limited`, ending daemon-unavailable
// `sessions watch --all --include-current` early while ResumeLimitedSessions
// still owes the replacement's mission delivery. The committed incoming agent
// is durable on the pending swap (PendingAccountSwap.AccountAgent, set by
// SelectAccountForHandoff and not scrubbed by ForStorage), so the gate
// compares the persisted outgoing limit's agent against it: a mismatch is the
// cross-agent crash-recovery row and stays `working`.
func TestClassifyWatchStop_DiskFallbackCrossAgentSwapCrashStaysWorking(t *testing.T) {
	// The replacement started, but a crash after the post-respawn checkpoint
	// stripped OpRespawning; the incoming identity kept the account label, so
	// the outgoing agent's stale limit shares LimitAccount with the incoming
	// account. CurrentAgent is scrubbed by ForStorage and not rebuilt on the
	// disk-fallback read path; the persisted PendingAccountSwap.AccountAgent
	// carries the committed incoming agent.
	crashedDisk := withLiveness("s", session.LiveLimitReached)
	crashedDisk.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "work",
		Mission:                 "continue under the new agent",
		AccountAgent:            "codex",
		ReplacementPanesStarted: true,
	}
	crashedDisk.InFlightOp = session.OpNone
	crashedDisk.Account = "work"      // incoming identity kept the label
	crashedDisk.CurrentAgent = ""     // scrubbed by ForStorage; not rebuilt on disk read
	crashedDisk.LimitAccount = "work" // OUTGOING identity's stale limit; same label
	crashedDisk.LimitAgent = "claude" // OUTGOING identity's stale limit's agent
	reason, detail := classifyWatchStop(crashedDisk)
	require.Equal(t, watchWorking, reason,
		"a cross-agent manual swap that keeps the account label, crash-recovered and read off disk, stays working rather than reporting usage-limited on the outgoing agent's stale limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working on the disk fallback: neither the
	// --include-current baseline nor an edge into the crash-recovered row emits
	// a stop.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{crashedDisk}),
		"a cross-agent crash-recovered manual swap read off disk must not be reported as a stop")

	// Sanity: the same cross-agent shape parked at the INCOMING identity's
	// limit (ParkManualAccountSwapAtLimit sets limitAccount/limitAgent to the
	// current account/agent, so LimitAgent == the committed incoming agent)
	// still reports `usage-limited` — the gate must not swallow the genuine
	// cross-agent park read off disk.
	parkedDisk := withLiveness("s", session.LiveLimitReached)
	parkedDisk.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "work",
		Mission:                 "continue under the new agent",
		AccountAgent:            "codex",
		ReplacementPanesStarted: true,
		MissionDeliveryStatus:   session.PromptNotDelivered,
	}
	parkedDisk.InFlightOp = session.OpNone
	parkedDisk.Account = "work"      // incoming identity kept the label
	parkedDisk.CurrentAgent = ""     // scrubbed by ForStorage
	parkedDisk.LimitAccount = "work" // incoming identity's limit; same label as Account
	parkedDisk.LimitAgent = "codex"  // incoming identity's limit's agent == AccountAgent
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(parkedDisk)),
		"a cross-agent manual swap genuinely parked at the incoming identity's limit still reports usage-limited when read off disk")
}

// A crash-recovered MANUAL swap whose replacement HAD started (the post-respawn
// checkpoint landed) must stay `working`, not report `usage-limited`, when the
// row still carries the OUTGOING account's stale limit. RespawnForAccountSwapWithLiveBoundary
// sets ReplacementPanesStarted, then a daemon crash after the post-respawn
// checkpoint (daemon/limit.go) strips OpRespawning on the way to disk, and
// restorePendingLiveness re-parks the outgoing account's stale LiveLimitReached
// via ReparkLimitUnderResumeFence (session/liveness.go), which restores the
// liveness without touching limitAccount/limitAgent. The row therefore carries
// PendingAccountSwap.Manual, the OUTGOING identity's stale LiveLimitReached,
// OpNone, and ReplacementPanesStarted=true — every field the InFlightOp axis
// does NOT gate on (OpNone), so without this gate it would fall through to the
// liveness switch and report `usage-limited`, ending fleet watch early while
// ResumeLimitedSessions still owes the replacement's mission delivery. The
// limit is attributed to the OUTGOING identity (limitAccount/limitAgent) while
// the committed incoming identity is the current account/agent, which
// distinguishes this crash-recovery row from the genuine ParkManualAccountSwapAtLimit
// park (the override above requires the incoming identity); the gate holds it
// as `working` instead.
func TestClassifyWatchStop_ManualSwapPostRespawnCrashStaysWorking(t *testing.T) {
	// The replacement started, but a crash after the post-respawn checkpoint
	// stripped OpRespawning: OpNone, ReplacementPanesStarted=true, and the
	// outgoing identity's stale limit is still on the row.
	crashed := withLiveness("s", session.LiveLimitReached)
	crashed.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
	}
	crashed.InFlightOp = session.OpNone
	crashed.Account = "personal"
	crashed.CurrentAgent = "codex"
	crashed.LimitAccount = "work"
	crashed.LimitAgent = "aider"
	reason, detail := classifyWatchStop(crashed)
	require.Equal(t, watchWorking, reason,
		"a crash-recovered manual swap mid-post-respawn delivery carrying the outgoing account's stale limit stays working, not parked at the incoming identity's limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the crash-recovered row emits a stop.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{crashed}),
		"a session crash-recovered mid-manual-swap must not be reported as a stop")

	// Sanity: the same row with the limit attributed to the INCOMING identity
	// (ParkManualAccountSwapAtLimit sets limitAccount/limitAgent to the current
	// account/agent) reports usage-limited — the gate does not swallow the
	// genuine parked row.
	parked := withLiveness("s", session.LiveLimitReached)
	parked.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
		MissionDeliveryStatus:   session.PromptNotDelivered,
	}
	parked.InFlightOp = session.OpNone
	parked.Account = "personal"
	parked.CurrentAgent = "codex"
	parked.LimitAccount = "personal"
	parked.LimitAgent = "codex"
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(parked)),
		"a manual swap parked at the incoming identity's limit still reports usage-limited")
}

// A crash-recovered MANUAL swap whose replacement had NOT started yet must stay
// `working`, not report `usage-limited`. A manual handoff that begins at
// LiveLimitReached durably commits PendingAccountSwap before its replacement
// panes start (daemon/account_swap.go): commitNewAccountSwapIdentity commits
// the incoming identity, and if the daemon crashes before
// RespawnForAccountSwapWithLiveBoundary, storage strips OpRespawning on the
// way to disk. The restored row carries PendingAccountSwap.Manual, the OUTGOING
// identity's stale LiveLimitReached, OpNone, and ReplacementPanesStarted=false.
// The parked-swap override above requires ReplacementPanesStarted (a genuine
// ParkManualAccountSwapAtLimit park always has it set), and the automatic-only
// crash-recovery gate above requires !Manual, so without this gate the row
// falls through to the liveness switch and reports `usage-limited`, ending
// fleet watch early when the scheduler in fact recognises the retained wall as
// the outgoing identity's and resumes the pending swap immediately. The gate
// holds it as `working` — the verdict a driver needs while the replacement
// restarts.
func TestClassifyWatchStop_ManualSwapPreRespawnCrashStaysWorking(t *testing.T) {
	// The swap's identity checkpoint landed but the replacement never started:
	// OpNone, ReplacementPanesStarted=false, and the outgoing identity's stale
	// limit is still on the row.
	crashed := withLiveness("s", session.LiveLimitReached)
	crashed.PendingAccountSwap = &session.AccountSwapData{
		Manual:  true,
		From:    "work",
		To:      "personal",
		Mission: "continue under the new account",
	}
	crashed.InFlightOp = session.OpNone
	crashed.Account = "personal"
	crashed.CurrentAgent = "codex"
	crashed.LimitAccount = "work"
	crashed.LimitAgent = "aider"
	reason, detail := classifyWatchStop(crashed)
	require.Equal(t, watchWorking, reason,
		"a crash-recovered manual swap whose replacement never started stays working, not parked at the incoming identity's limit")
	require.Empty(t, detail,
		"a working row carries no stop detail")

	// The watcher holds the slot as working: neither the --include-current
	// baseline nor an edge into the crash-recovered row emits a stop.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{crashed}),
		"a session crash-recovered mid-manual-swap must not be reported as a stop")

	// Sanity: a manual swap parked at the incoming identity's limit
	// (ReplacementPanesStarted, incoming identity) still reports usage-limited,
	// so the gate does not swallow the genuine parked row.
	parked := withLiveness("s", session.LiveLimitReached)
	parked.PendingAccountSwap = &session.AccountSwapData{
		Manual:                  true,
		From:                    "work",
		To:                      "personal",
		Mission:                 "continue under the new account",
		ReplacementPanesStarted: true,
		MissionDeliveryStatus:   session.PromptNotDelivered,
	}
	parked.InFlightOp = session.OpNone
	parked.Account = "personal"
	parked.CurrentAgent = "codex"
	parked.LimitAccount = "personal"
	parked.LimitAgent = "codex"
	require.Equal(t, watchStopUsageLimited, mustReason(classifyWatchStop(parked)),
		"a manual swap parked at the incoming identity's limit still reports usage-limited")
}

// An in-flight off-box swap record (#7793) marks a row whose swap request crossed
// to the host but whose verdict was never reconciled — the daemon-died-mid-swap
// case the durable record exists for. The fence restore forces StartupStateUnknown
// on the storage-backed read paths, so fleet watch gets a row with both
// OffBoxSwapInFlight!=nil and StartupStateUnknown=true. Without an explicit arm
// the row fell into the generic startup-unknown branch and was reported as a
// terminal `unknown` with "remove it explicitly" advice — telling a driver to
// kill a session whose swap may still commit, the precise outcome the durable
// record exists to prevent. Match session.ClassifyActivity, which checks the
// record ahead of its own startup-unknown arm: a settling row reports pending,
// not the terminal verdict an unrelated startup-unknown row gets.
func TestClassifyWatchStop_OffBoxSwapInFlightIsWorkingNotUnknown(t *testing.T) {
	// The row shape a daemon restart mid-swap produces: the durable record is
	// present and the fence has forced StartupStateUnknown up. LiveLost is the
	// liveness the daemon reload restore leaves on an unresolved sandbox row.
	fenced := withLiveness("s", session.LiveLost)
	fenced.StartupStateUnknown = true
	fenced.OffBoxSwapInFlight = &session.InFlightOffBoxSwapData{SwapID: "swap-1"}

	activity, _ := session.ClassifyActivity(fenced)
	reason, detail := classifyWatchStop(fenced)
	require.Equal(t, session.ActivityPending, activity,
		"sanity: the shared classifier holds the slot pending for a settling off-box swap")
	require.Equal(t, watchWorking, reason,
		"classifyWatchStop=%s; a settling off-box swap row must report working, not the terminal unknown a startup-unknown row gets (ClassifyActivity=%s)", reason, activity)
	require.Empty(t, detail, "a working row carries no stop detail — no remove-it advice")

	// The watcher holds it as working: neither the --include-current baseline
	// nor an edge into the fenced row emits a stop event a driver might act on.
	w := newFleetWatcher(true)
	require.Empty(t, w.observe([]session.InstanceData{fenced}),
		"a fenced off-box swap row must not be reported as a stop in the starting snapshot")

	// A daemon restart mid-watch flips working -> fenced: the watcher must keep
	// polling rather than exiting with a terminal `unknown` stop event.
	w2 := newFleetWatcher(false)
	require.Empty(t, w2.observe([]session.InstanceData{fleetRunning("s")}),
		"the baseline working session establishes no transition")
	restarted := fleetRunning("s")
	restarted.StartupStateUnknown = true
	restarted.OffBoxSwapInFlight = &session.InFlightOffBoxSwapData{SwapID: "swap-2"}
	require.Empty(t, w2.observe([]session.InstanceData{restarted}),
		"a session going fenced mid-swap must not be reported as a stop edge")

	// A committed kill still outranks the in-flight swap record, matching
	// ClassifyActivity's ordering (UserKilled is checked before OffBoxSwapInFlight).
	killed := withLiveness("s", session.LiveReady)
	killed.OffBoxSwapInFlight = &session.InFlightOffBoxSwapData{SwapID: "swap-3"}
	killed.UserKilled = true
	require.Equal(t, watchStopKilled, mustReason(classifyWatchStop(killed)),
		"a kill is terminal even while an off-box swap is in flight")
	activityK, _ := session.ClassifyActivity(killed)
	require.Equal(t, session.ActivityTerminal, activityK,
		"sanity: ClassifyActivity agrees a kill is terminal over an in-flight swap")
}

func mustReason(r watchStopReason, _ string) watchStopReason { return r }
