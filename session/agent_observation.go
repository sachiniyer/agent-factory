package session

import (
	"context"
	"sync"
	"time"
)

type agentObservationRuntime struct {
	mu         sync.Mutex
	generation AgentObservationGeneration
}

// AgentObservationGeneration identifies the concrete runtime that answered a
// SnapshotAgent call. Its value is deliberately opaque outside session;
// daemon-owned liveness bookkeeping may compare it through Instance, but cannot
// manufacture or advance it.
type AgentObservationGeneration struct {
	value uint64
}

type agentObservationTarget struct {
	server  AgentServer
	runtime *agentObservationRuntime
}

// HoldAgentObservationSettlement makes a daemon observation's transport read
// and every state conclusion derived from it one boundary. Automated prompt
// delivery takes the same per-instance fence around its final liveness check and
// submission, so it runs wholly before the snapshot or wholly after its apply.
// Manual delivery intentionally does not use this task-safety boundary.
func (i *Instance) HoldAgentObservationSettlement() func() {
	i.agentObservationSettlementMu.Lock()
	var once sync.Once
	return func() { once.Do(i.agentObservationSettlementMu.Unlock) }
}

// agentObservationTarget binds the server and its observation lock in the same
// i.mu section. Runtime replacement clears i.agentObservation alongside the
// derived server cache, so predecessor I/O and replacement I/O never share a
// lock merely because the Instance pointer survived the swap.
func (i *Instance) agentObservationTarget() agentObservationTarget {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.agentObservation == nil {
		i.agentObservation = &agentObservationRuntime{
			generation: AgentObservationGeneration{value: i.agentObservationGeneration.Add(1)},
		}
	}
	return agentObservationTarget{
		server:  i.agentServerLocked(),
		runtime: i.agentObservation,
	}
}

// SnapshotAgent serializes pane observation with prompt delivery for one
// concrete runtime. It samples the operation axis and state epoch only AFTER it
// owns that runtime's observation lock, so a delivery that won the lock cannot
// advance the epoch and then have its post-delivery snapshot rejected with the
// older one. A target retired while this call waited is retried against its
// successor. A replacement during Snapshot is revalidated after transport I/O
// and retried too: callers perform transport-liveness side effects before some
// epoch-scoped applies, so returning a retired observation is not safe merely
// because its later state mutation would be rejected.
func (i *Instance) SnapshotAgent() (
	Observation,
	AgentServer,
	AgentObservationGeneration,
	InFlightOp,
	uint64,
	error,
) {
	for {
		target := i.agentObservationTarget()
		target.runtime.mu.Lock()
		i.mu.RLock()
		current := i.agentObservation == target.runtime
		op, epoch := i.inFlightOp, i.stateEpoch
		i.mu.RUnlock()
		if !current {
			target.runtime.mu.Unlock()
			continue
		}
		if op != OpNone {
			target.runtime.mu.Unlock()
			return Observation{}, target.server, target.runtime.generation, op, epoch, nil
		}
		obs, err := target.server.Snapshot()
		i.mu.RLock()
		current = i.agentObservation == target.runtime
		i.mu.RUnlock()
		target.runtime.mu.Unlock()
		if !current {
			continue
		}
		return obs, target.server, target.runtime.generation, op, epoch, err
	}
}

// AgentObservationCurrent reports whether generation still names the runtime
// whose transport produced an observation. Callers that use the result to
// mutate separately locked state must perform this comparison inside that
// state's critical section: replacement invalidates the generation before its
// own later bookkeeping reaches the same lock.
func (i *Instance) AgentObservationCurrent(generation AgentObservationGeneration) bool {
	return generation.value != 0 && i.agentObservationGeneration.Load() == generation.value
}

// SendPromptWithEvidence starts the attempt timestamp only after any pane
// snapshot already in flight has completed, then records the delivery verdict
// before another snapshot can begin.
func (i *Instance) SendPromptWithEvidence(prompt string, now func() time.Time) (PromptDeliveryStatus, error) {
	return i.SendPromptWithEvidenceCtx(context.Background(), prompt, now)
}

// SendPromptWithEvidenceCtx is SendPromptWithEvidence for a send that is
// withdrawn when ctx ends before transport: ctx is checked last, under the
// runtime lock, immediately before the prompt is handed to the transport. A
// withdrawn send returns ctx's error without calling now or recording an
// attempt, so nothing was sent (#8669). Once transport began, ctx no longer
// matters: the verdict is the transport's.
func (i *Instance) SendPromptWithEvidenceCtx(ctx context.Context, prompt string, now func() time.Time) (PromptDeliveryStatus, error) {
	for {
		target := i.agentObservationTarget()
		target.runtime.mu.Lock()
		i.mu.RLock()
		current := i.agentObservation == target.runtime
		i.mu.RUnlock()
		if !current {
			target.runtime.mu.Unlock()
			continue
		}
		if err := ctx.Err(); err != nil {
			target.runtime.mu.Unlock()
			return PromptNotDelivered, err
		}
		attemptedAt := now()
		status, err := sendPromptWithStatusCtx(ctx, target.server, prompt)
		i.recordPromptAttemptForObservation(status, attemptedAt, target.runtime)
		target.runtime.mu.Unlock()
		return status, err
	}
}

// paneObservationMinGap floors the continuity horizon: two successful
// captures further apart than this AND than thrice the caller's declared
// cadence mark the interval between them unobserved — a hole (failed probes,
// a stalled serial walk) in which churn could hide. The floor keeps a
// sub-second tick from declaring a hole on ordinary scheduler jitter.
const paneObservationMinGap = 10 * time.Second

// NotePaneCaptureObserved stamps pane evidence at the completion of a
// successful pane capture (#5221 review). expectedInterval is the cadence the
// CALLER's observation schedule intends — the live poll passes its configured
// tick, the paused backstop passes its probe period — so captures arriving on
// schedule keep the observation streak while a hole rebases it: an unobserved
// interval is not silence, however short the wall-clock hole. A starved
// streak merely holds the run until observation resumes; the release arms
// measure observed silence, never elapsed wall time.
func (i *Instance) NotePaneCaptureObserved(at time.Time, expectedInterval time.Duration) {
	if at.IsZero() {
		return
	}
	maxGap := 3 * expectedInterval
	if maxGap < paneObservationMinGap {
		maxGap = paneObservationMinGap
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.lastPaneCaptureAt.IsZero() || at.Sub(i.lastPaneCaptureAt) > maxGap {
		i.paneObservationStreakAt = at
	}
	i.lastPaneCaptureAt = at
	i.paneObservationExpiresAt = at.Add(maxGap)
}

// PaneCaptured reports whether this instance's most recent status probe
// captured its pane. The instance is built fresh at every daemon start and a
// failed probe clears the stamp, so true also proves a capture since the
// daemon started: the stored liveness a row was loaded with has been
// re-derived from a real frame (#6976).
func (i *Instance) PaneCaptured() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return !i.lastPaneCaptureAt.IsZero()
}

// NotePaneCaptureFailed breaks the observation streak on a probe the daemon
// attempted and lost — a confirmed failed capture, or a snapshot whose
// transport errored before any frame could answer. Skipping the stamp is not
// enough: two successful captures straddling one failure can sit inside the
// gap horizon (60s apart under the paused path's 90s slack), leaving the old
// streak intact while the failed frame in between could have hidden active
// churn (#5221 review). Clearing lastPaneCaptureAt makes the next success
// re-anchor a fresh streak from its own instant; clearing the expiry keeps a
// stale streak from staying live through the blind window.
func (i *Instance) NotePaneCaptureFailed() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.lastPaneCaptureAt = time.Time{}
	i.paneObservationStreakAt = time.Time{}
	i.paneObservationExpiresAt = time.Time{}
}
