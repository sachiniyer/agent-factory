package task

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// turnStartBackend reports a fixed delivery verdict for the send and, when
// chrome is set, renders claude's in-turn status row ticking once the send has
// happened — the agent demonstrably starting the submitted turn.
type turnStartBackend struct {
	startBackend
	status session.PromptDeliveryStatus
	chrome bool
	sent   atomic.Bool
	ticks  atomic.Int32
}

func (b *turnStartBackend) Preview(*session.Instance) (string, error) {
	if !b.sent.Load() || !b.chrome {
		return claudeIdlePane(), nil
	}
	return claudeWorkingPane(fmt.Sprintf("%ds", b.ticks.Add(1))), nil
}

func (b *turnStartBackend) SendPromptCommand(i *session.Instance, prompt string) error {
	_, err := b.SendPromptCommandWithStatus(i, prompt)
	return err
}

func (b *turnStartBackend) SendPromptCommandWithStatus(_ *session.Instance, prompt string) (session.PromptDeliveryStatus, error) {
	b.sentPrompt = prompt
	b.sent.Store(true)
	return b.status, nil
}

func compressSubmitWindows(t *testing.T) {
	t.Helper()
	oldBudget, oldPoll, oldReady := postSubmitDeliveredBudget, postSubmitDeliveredPoll, waitForReadyPollInterval
	postSubmitDeliveredBudget = 300 * time.Millisecond
	postSubmitDeliveredPoll = time.Millisecond
	waitForReadyPollInterval = time.Millisecond
	t.Cleanup(func() {
		postSubmitDeliveredBudget, postSubmitDeliveredPoll, waitForReadyPollInterval = oldBudget, oldPoll, oldReady
	})
}

// #8318: a remote runtime's in-sandbox observation can come back
// could-not-confirm for a prompt the agent then runs in full. The agent's own
// turn starting after the send is positive proof for that verdict exactly as it
// is for sent-unverified, and the proof must reach the session's record — that
// record is what `af sessions create` warns from and `whoami` reports.
func TestWaitForReadyPromotesUnprovenSendOnTurnEvidence(t *testing.T) {
	for _, unproven := range []session.PromptDeliveryStatus{session.PromptCouldNotConfirm, session.PromptSentUnverified} {
		t.Run(string(unproven), func(t *testing.T) {
			compressSubmitWindows(t)
			backend := &turnStartBackend{status: unproven, chrome: true}
			inst := newStartTestInstance(t, &backend.startBackend)
			inst.SetBackend(backend)

			status, err := WaitForReadyAndSendPromptWithStatus(context.Background(), inst, "do work", true)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != session.PromptDelivered {
				t.Fatalf("returned status = %q, want %q", status, session.PromptDelivered)
			}
			attemptedAt, recorded := inst.LastPromptDelivery()
			if attemptedAt.IsZero() || recorded != session.PromptDelivered {
				t.Fatalf("recorded evidence = (%v, %q), want the send's attempt promoted to %q",
					attemptedAt, recorded, session.PromptDelivered)
			}
		})
	}
}

// The mirror: without the agent's turn starting, nothing may upgrade the
// verdict — neither the return value nor the record.
func TestWaitForReadyKeepsUnprovenSendWithoutTurnEvidence(t *testing.T) {
	for _, unproven := range []session.PromptDeliveryStatus{session.PromptCouldNotConfirm, session.PromptSentUnverified} {
		t.Run(string(unproven), func(t *testing.T) {
			compressSubmitWindows(t)
			backend := &turnStartBackend{status: unproven}
			inst := newStartTestInstance(t, &backend.startBackend)
			inst.SetBackend(backend)

			status, err := WaitForReadyAndSendPromptWithStatus(context.Background(), inst, "do work", true)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status != unproven {
				t.Fatalf("returned status = %q, want %q kept", status, unproven)
			}
			if _, recorded := inst.LastPromptDelivery(); recorded != unproven {
				t.Fatalf("recorded status = %q, want %q kept", recorded, unproven)
			}
		})
	}
}

// A proven not-delivered verdict is settled: turn chrome cannot overturn it.
func TestWaitForReadyNeverPromotesProvenNotDelivered(t *testing.T) {
	compressSubmitWindows(t)
	backend := &turnStartBackend{status: session.PromptNotDelivered, chrome: true}
	inst := newStartTestInstance(t, &backend.startBackend)
	inst.SetBackend(backend)

	status, err := WaitForReadyAndSendPromptWithStatus(context.Background(), inst, "do work", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != session.PromptNotDelivered {
		t.Fatalf("returned status = %q, want %q", status, session.PromptNotDelivered)
	}
	if _, recorded := inst.LastPromptDelivery(); recorded != session.PromptNotDelivered {
		t.Fatalf("recorded status = %q, want %q", recorded, session.PromptNotDelivered)
	}
}
