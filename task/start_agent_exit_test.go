package task

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// exitAfterSendBackend is an agent that quits as its prompt is sent: the next
// capture shows its last words, and every one after that finds its session
// gone — Claude Code 2.1.353 when the prompt's Enter answered its folder-trust
// dialog with the preselected "No, exit" (#8801).
type exitAfterSendBackend struct {
	startBackend
	status   session.PromptDeliveryStatus
	sent     atomic.Bool
	captures atomic.Int32
}

const exitAfterSendLastWords = "Claude Code didn't start because this folder isn't trusted."

func (b *exitAfterSendBackend) Preview(*session.Instance) (string, error) {
	if !b.sent.Load() {
		return claudeIdlePane(), nil
	}
	if b.captures.Add(1) == 1 {
		return "Trust this repository?\n\n" + exitAfterSendLastWords + "\nRun claude again and choose Yes, or run it in another folder.\n", nil
	}
	return "", tmux.ErrSessionGone
}

func (b *exitAfterSendBackend) SendPromptCommand(i *session.Instance, prompt string) error {
	_, err := b.SendPromptCommandWithStatus(i, prompt)
	return err
}

func (b *exitAfterSendBackend) SendPromptCommandWithStatus(_ *session.Instance, prompt string) (session.PromptDeliveryStatus, error) {
	b.sentPrompt = prompt
	b.sent.Store(true)
	return b.status, nil
}

// TestWaitForReadyFailsWhenTheAgentExitsAsItsPromptIsSent pins that a create
// whose agent quit as its prompt was sent fails as a start that did not come
// up, naming the agent's last lines, instead of succeeding with an
// "unconfirmed" warning for an agent that is gone.
func TestWaitForReadyFailsWhenTheAgentExitsAsItsPromptIsSent(t *testing.T) {
	for _, unproven := range []session.PromptDeliveryStatus{session.PromptSentUnverified, session.PromptCouldNotConfirm} {
		t.Run(string(unproven), func(t *testing.T) {
			compressSubmitWindows(t)
			backend := &exitAfterSendBackend{status: unproven}
			inst := newStartTestInstance(t, &backend.startBackend)
			inst.SetBackend(backend)

			_, err := WaitForReadyAndSendPromptWithStatus(context.Background(), inst, "do work", true)
			if err == nil {
				t.Fatal("a create whose agent exited must fail")
			}
			if !errors.Is(err, ErrAgentReadiness) {
				t.Fatalf("error = %v, want it to wrap ErrAgentReadiness, as a start that did not come up", err)
			}
			for _, want := range []string{"the agent exited as its prompt was sent", "last pane content:", exitAfterSendLastWords} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}

// An agent still on screen after an unconfirmed send keeps today's verdict:
// the create succeeds with its warning.
func TestWaitForReadyKeepsAnUnprovenSendWhoseAgentStays(t *testing.T) {
	compressSubmitWindows(t)
	backend := &turnStartBackend{status: session.PromptSentUnverified}
	inst := newStartTestInstance(t, &backend.startBackend)
	inst.SetBackend(backend)
	status, err := WaitForReadyAndSendPromptWithStatus(context.Background(), inst, "do work", true)
	if err != nil || status != session.PromptSentUnverified {
		t.Fatalf("got (%q, %v), want (%q, nil)", status, err, session.PromptSentUnverified)
	}
}

// An agent gone before af looks again: the error shows the pane the prompt was
// sent into, which is the screen the agent was on.
func TestWaitForReadyNamesThePanePromptedWhenTheAgentIsGoneAtOnce(t *testing.T) {
	compressSubmitWindows(t)
	backend := &exitAfterSendBackend{status: session.PromptSentUnverified}
	backend.captures.Store(1) // the first capture after the send already finds it gone
	inst := newStartTestInstance(t, &backend.startBackend)
	inst.SetBackend(backend)
	_, err := WaitForReadyAndSendPromptWithStatus(context.Background(), inst, "do work", true)
	if err == nil || !errors.Is(err, ErrAgentReadiness) || !strings.Contains(err.Error(), "pane the prompt was sent into:") {
		t.Fatalf("error = %v, want a failed start naming the pane the prompt was sent into", err)
	}
}
