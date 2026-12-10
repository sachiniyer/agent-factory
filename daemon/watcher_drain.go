package daemon

import (
	"errors"
	"time"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/task"
)

// sleepStopAware waits d, or returns false immediately when a stop arrives:
// the drainer must never be the thing a stop/reload waits on (the same
// stop-awareness discipline as the run loop's backoff waits).
func (w *taskWatcher) sleepStopAware(d time.Duration) bool {
	select {
	case <-w.stopCh:
		return false
	case <-time.After(d):
		return true
	}
}

// watcherParkLogInterval bounds how often a drainer repeats an unchanged park
// notice. A park is a HOLD, not a failure: the drainer re-checks it every
// drainBaseBackoff (10s), so a watch task sitting at its cap — or held while a
// TUI stays attached — emitted ~360 identical lines an hour about a state that
// had not changed. That is the #1910 hot-loop shape (465 identical errors), and
// unbounded repetition of a known state is what trains people to scroll past the
// log. One line on entering the park, then a reminder at most this often for as
// long as it holds.
const watcherParkLogInterval = 5 * time.Minute

// parkLogThrottle bounds repeated notices about an unchanged park.
//
// Keyed on the park REASON, not the rendered message: the pending count moves
// while parked, so throttling on message text would let a busy queue defeat the
// throttle entirely. A change of reason logs immediately — at-cap and
// target-attached are different facts, and the transition between them is the
// interesting moment — and reset() re-arms after a delivery lands so the next
// episode is never swallowed by the previous one's window.
type parkLogThrottle struct {
	reason string
	at     time.Time
}

// allow reports whether a park notice for reason should be logged now, recording
// it when so. The first notice of an episode always logs.
func (p *parkLogThrottle) allow(reason string, now time.Time) bool {
	if reason == p.reason && now.Sub(p.at) < watcherParkLogInterval {
		return false
	}
	p.reason, p.at = reason, now
	return true
}

// reset re-arms the throttle: the park ended, so the next one is a new episode.
func (p *parkLogThrottle) reset() { p.reason = "" }

// drainLoop replays the backlog oldest-first through the same deliver hook as
// live events. Strictly FIFO: live events enqueue behind the backlog (see
// handleEvent), so emission order survives an outage. Every wait is
// stop-aware; a failed replay backs off from drainBaseBackoff to
// drainMaxBackoff and then holds that cadence for as long as the failure
// persists; never a
// permanent give-up (#1128 discipline), because an outage is indistinguishable
// from a broken target while it lasts. A corrupt queue parks the replay with
// an ERROR rather than guessing at record boundaries.
func (w *taskWatcher) drainLoop() {
	defer w.wg.Done()
	backoff := w.sup.drainBaseBackoff
	replayed, expired := 0, 0
	// Park-notice throttle. Local to this goroutine — the drain loop is the only
	// writer, so this needs no lock, and the live path (handleEvent) logs a park at
	// most once per episode anyway: its FIFO gate sends later events straight to
	// the queue without attempting a delivery.
	var parkLog parkLogThrottle
	// loadFailing remembers that the previous peek hit an unreadable queue, so
	// the first readable one can end the alarm run and shed the outage backoff.
	loadFailing := false
	// Account for the replay on EVERY exit, not just the drained-empty one
	// (#1789). Expiring advances the cursor irreversibly — the record is gone
	// and no later session can report it — so a stop landing in one of the
	// stop-aware waits, or a parked queue error, must still say what was
	// consumed. Deferred after wg.Done's registration, so it runs before it:
	// a stop's Wait cannot return until the summary is out.
	defer func() {
		if replayed > 0 || expired > 0 {
			log.InfoLog.Printf("watch task %s: replayed %d queued event(s), expired %d older than %s", w.taskID, replayed, expired, w.sup.queueMaxAge)
		}
	}()
	for {
		if w.stopRequested() {
			w.stopDraining()
			return
		}
		ev, cursor, ok, err := w.queue.peek()
		if err != nil {
			if errors.Is(err, errEventQueueLoadFailed) {
				// The queue's state is unknown, not corrupt (#3242): peek's
				// load retry could not read the file. Unlike corruption —
				// which survives every retry, so parking until reload is
				// honest — this is the transient-outage shape, and #1128's
				// never-a-permanent-give-up discipline applies: keep retrying
				// on the failure cadence so a backlog behind a healed
				// filesystem replays without waiting for a reload or a live
				// event. peek re-attempts the load each round. Classified from
				// the error value peek returned, never by re-reading queue
				// state here: a concurrent heal (a pendingCount or enqueue
				// retry landing between peek and this check) would flip a
				// stale loadFailed() read and misfile the outage as
				// corruption, parking the freshly recovered backlog.
				//
				// A parked replay IS an outage (#1238) — without an alarm, a
				// restart into an unreadable queue whose script stays quiet
				// never raises the pending-unknown banner built for exactly
				// this state. It gets its OWN run, never the delivery one: the
				// script may still be emitting, and each of those live events
				// delivering successfully would keep resetting the delivery
				// run's clock, holding a populated unreadable backlog under
				// the alarm threshold forever.
				w.noteQueueUnreadable(err)
				loadFailing = true
				if parkLog.allow("load-failed", time.Now()) {
					log.ErrorLog.Printf("watch task %s: cannot load the event queue; retrying while the storage failure lasts — repeats at most every %s while this holds: %v", w.taskID, watcherParkLogInterval, err)
				}
				if !w.sleepStopAware(backoff) {
					w.stopDraining()
					return
				}
				backoff *= 2
				if backoff > w.sup.drainMaxBackoff {
					backoff = w.sup.drainMaxBackoff
				}
				continue
			}
			log.ErrorLog.Printf("watch task %s: cannot read queued event; replay parked until the next reload: %v", w.taskID, err)
			w.stopDraining()
			return
		}
		aged := ok && w.sup.queueMaxAge > 0 && time.Since(ev.TS) > w.sup.queueMaxAge
		retainForLimit := w.queue.retainLimitParked()
		if aged && !retainForLimit && w.targetLimitRequiresRetention() {
			retainForLimit = true
			// The target entered a usage-limit episode while this ordinary backlog
			// waited. Protect it BEFORE the age policy can consume the head; the
			// delivery below will confirm the park and retry on the base cadence.
			if markErr := w.queue.markLimitParked(); markErr != nil {
				log.ErrorLog.Printf("watch task %s: failed to protect aged backlog at a usage limit: %v", w.taskID, markErr)
			}
		}
		if aged && !retainForLimit {
			// Retention (#1129): an event older than the age bound is expired
			// instead of delivered — a prompt about a days-old notification is
			// noise, and re-sweepable sources re-emit on their next poll.
			// Counted here and logged by the exit summary above, never silent.
			advanced, err := w.queue.advance(cursor)
			if err != nil {
				log.ErrorLog.Printf("watch task %s: failed to expire aged queued event; replay parked until the next reload: %v", w.taskID, err)
				w.stopDraining()
				return
			}
			if !advanced {
				continue
			}
			expired++
			// If the expired head was the announced park, its episode ends here
			// without a delivery verdict (#7843); a task with no mark is a no-op.
			taskParkedDeliveries.noteExit(w.taskID, "the queued event expired before delivery")
			continue
		}
		if loadFailing {
			// The backlog was enumerated again: end the unreadable-queue alarm
			// run (only that run — a concurrent delivery outage keeps its own
			// clock) and shed the outage backoff, so the first delivery failure
			// after recovery waits the base delay, not the outage cap.
			loadFailing = false
			backoff = w.sup.drainBaseBackoff
			w.clearQueueUnreadable()
		}
		if !ok {
			w.stopDraining()
			// Close the wake-up race: an event enqueued after the empty peek
			// but before draining cleared would otherwise strand until the
			// next enqueue. Our wg slot is still held, so the re-spawn's Add
			// can never race a stop's Wait.
			if w.queue.pendingCount() > 0 {
				w.ensureDrainer()
			}
			return
		}
		if !w.tryReserveEventSlot() {
			// The shared rate window is full (live deliveries count too);
			// wait for it to roll, stop-aware.
			if !w.sleepStopAware(w.sup.drainBaseBackoff) {
				w.stopDraining()
				return
			}
			continue
		}
		err, attempted := w.deliverQueuedEventPublishingLimit(ev, cursor)
		if !attempted {
			w.releaseEventSlot()
			w.stopDraining()
			return
		}
		if err != nil {
			w.recordDeliveryResult(time.Now(), err)
			if isMutationCommitted(err) {
				// The replay committed durable state before reporting its error;
				// retrying the same head could provision a second session or paste
				// the prompt twice. Consume it (the record is not re-deliverable)
				// and leave the follow-up to the operator, loudly.
				log.ErrorLog.Printf("watch task %s: queued event delivery committed but reported an error; dropping it from the replay queue rather than retrying — inspect the target session: %v", w.taskID, err)
				if _, aerr := w.queue.advance(cursor); aerr != nil {
					log.ErrorLog.Printf("watch task %s: failed to advance the event queue; replay parked until the next reload: %v", w.taskID, aerr)
					w.stopDraining()
					return
				}
				// The consumed head may have been the announced park; the drop
				// ends that episode without a verdict (#7843).
				taskParkedDeliveries.noteExit(w.taskID, "the queued event was dropped after committing a mutation that reported an error")
				continue
			}
			if errors.Is(err, errTargetLimitReached) {
				// A known limit park is not an outage and delivered nothing. Retain
				// the head past ordinary age/cap eviction, refund this attempt's rate
				// slot, and retry on the base cadence until liveness clears.
				w.releaseEventSlot()
				if parkLog.allow("usage-limit", time.Now()) {
					log.InfoLog.Printf("watch task %s: target session is at a usage limit; holding %d queued event(s) until the limit clears — repeats at most every %s while this holds", w.taskID, w.queue.pendingCount(), watcherParkLogInterval)
				}
				if !w.sleepStopAware(w.sup.drainBaseBackoff) {
					w.stopDraining()
					return
				}
				continue
			}
			if errors.Is(err, errAtConcurrencyLimit) {
				// The task is at its max_concurrent_runs cap (#1892): nothing was
				// created and nothing is wrong. Refund the rate slot this attempt
				// reserved (a refusal delivers nothing, and a long park would
				// otherwise burn the whole per-minute budget on retries), then poll at
				// the BASE cadence rather than the growing failure backoff so the
				// backlog starts moving promptly once a session finishes. The head
				// event stays at the head, so FIFO holds across the park.
				w.releaseEventSlot()
				if parkLog.allow("cap", time.Now()) {
					log.InfoLog.Printf("watch task %s: at its max_concurrent_runs limit; holding %d queued event(s) until a session finishes — repeats at most every %s while this holds (#1892)", w.taskID, w.queue.pendingCount(), watcherParkLogInterval)
				}
				if !w.sleepStopAware(w.sup.drainBaseBackoff) {
					w.stopDraining()
					return
				}
				continue
			}
			if errors.Is(err, errTargetBusy) {
				// Not a delivery failure: a TUI is attached to the target, so the
				// backlog is held until detach rather than pasted into live typing
				// (#1586). A deferral sends nothing, so refund the rate slot this
				// attempt reserved above — otherwise every retry during the attach
				// would burn the target's per-minute budget and could starve real
				// deliveries once the user detaches. Poll at the base cadence (never
				// the growing failure backoff) so delivery resumes promptly on
				// detach, and log quietly since a deferral is expected, not an outage.
				w.releaseEventSlot()
				if parkLog.allow("attached", time.Now()) {
					log.InfoLog.Printf("watch task %s: target session attached; holding %d queued event(s) until detach — repeats at most every %s while this holds (#1586)", w.taskID, w.queue.pendingCount(), watcherParkLogInterval)
				}
				if !w.sleepStopAware(w.sup.drainBaseBackoff) {
					w.stopDraining()
					return
				}
				continue
			}
			var backedOff *targetBackedOffError
			if errors.As(err, &backedOff) {
				// The task's target is marked lost (#8150): hold the head on the
				// refusal's own cadence — the window's end the error carries —
				// rather than the failure backoff, which would cap out retrying a
				// dead target every five minutes and burn the rate window against
				// it. The typed refusal delivered nothing, so the slot is
				// refunded, and the head stays so FIFO holds across the window.
				w.releaseEventSlot()
				if parkLog.allow("target-lost", time.Now()) {
					log.InfoLog.Printf("watch task %s: target session is marked lost; holding %d queued event(s) until %s — repeats at most every %s while this holds (#8150)", w.taskID, w.queue.pendingCount(), backedOff.next.Format(time.RFC3339), watcherParkLogInterval)
				}
				// Hold in slices capped at the base cadence, re-checking the row
				// between them: a retarget clears the refusal count on the store
				// (TaskUpdate.apply) while watcherSignature excludes
				// target_session, so no restart wakes this drainer — one unbroken
				// wait would sit out the old target's whole window with its
				// replacement starving behind the head.
				for {
					wait := time.Until(backedOff.next)
					if wait <= 0 {
						break
					}
					if !w.sleepStopAware(min(wait, w.sup.drainBaseBackoff)) {
						w.stopDraining()
						return
					}
					cur, gerr := task.GetTask(w.taskID)
					if gerr != nil {
						break
					}
					if _, gated := task.BackedOffToLostTarget(*cur, time.Now()); !gated {
						break
					}
				}
				continue
			}
			// Same refund rule as the live path (#2102): a replay that died on a
			// pre-flight check reached nothing, so it must not spend the target's
			// per-minute budget — a long outage retries many times, and charging
			// each one throttles the drain right when the backlog needs to move.
			// A failed create/send stays charged: it may have landed.
			if errors.Is(err, errNotAttempted) {
				w.releaseEventSlot()
			}
			log.WarningLog.Printf("watch task %s: replay delivery failed (%d event(s) pending); retrying in %s: %v", w.taskID, w.queue.pendingCount(), backoff, err)
			if !w.sleepStopAware(backoff) {
				w.stopDraining()
				return
			}
			backoff *= 2
			if backoff > w.sup.drainMaxBackoff {
				backoff = w.sup.drainMaxBackoff
			}
			continue
		}
		w.recordDeliveryResult(time.Now(), nil)
		// The park is over — re-arm the notice so the NEXT episode logs on entry
		// instead of being silently swallowed by the previous one's throttle window.
		parkLog.reset()
		// Backoff tracks consecutive delivery failures, not queue cursor ownership.
		// A successful delivery resets it even if a concurrent head move makes this
		// drainer's cursor stale and advance asks us to re-peek.
		backoff = w.sup.drainBaseBackoff
		advanced, err := w.queue.advance(cursor)
		if err != nil {
			log.ErrorLog.Printf("watch task %s: failed to advance the event queue; replay parked until the next reload: %v", w.taskID, err)
			w.stopDraining()
			return
		}
		if !advanced {
			continue
		}
		replayed++
	}
}
