package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// goneSendBackend models the #8024/#8025 state as the send path sees it: the
// daemon row still projects Ready, the delivery attempt reaches the runtime,
// and tmux's own answer to THAT command comes back classified as ErrSessionGone
// — the verdict submitCommandError produces through tmuxProvedSessionAbsent,
// the conclusive classifier (can't-find-session, the no-server diagnostics, or
// an exit-1 corroborated by the server's own listing). sent records the
// attempt: the refusal must be produced FROM that attempt's own answer, which
// is the property that makes it structurally impossible to refuse a session
// that is still running.
type goneSendBackend struct {
	*session.FakeBackend
	sent int
}

func (b *goneSendBackend) SendPromptCommandWithStatus(*session.Instance, string) (session.PromptDeliveryStatus, error) {
	b.sent++
	return session.PromptCouldNotConfirm, fmt.Errorf("%w: paste-buffer: exit status 1", tmux.ErrSessionGone)
}

// wedgedSendBackend fails the send with an answer that is NOT conclusive
// absence. The ambiguous failure must keep its cause and stay charged rather
// than turn into the not-running refusal — the refusal exists only for the
// proven-gone shape (#8025 properties 2 and 3).
type wedgedSendBackend struct {
	*session.FakeBackend
	sent int
}

func (b *wedgedSendBackend) SendPromptCommandWithStatus(*session.Instance, string) (session.PromptDeliveryStatus, error) {
	b.sent++
	return session.PromptCouldNotConfirm, errors.New("tmux error: a wedged server answered nothing")
}

// TestSendPrompt_SessionGoneSurfacesNamedRefusal is the #8025 named refusal: a
// row that still projects Ready while its runtime is conclusively gone gets a
// message that names the session, says it is not running, says the prompt was
// NOT delivered, and names a way out — never the raw "exit status 1" paste
// error the send used to surface. The same refusal covers both arrival orders
// the tmux layer cannot distinguish: the session already dead when the send
// started, and the session dying mid-send (property 3's race).
func TestSendPrompt_SessionGoneSurfacesNamedRefusal(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &goneSendBackend{FakeBackend: session.NewFakeBackend()}
	registerStarted(t, manager, repoID, repoPath, "captain", backend, true, session.Ready)

	err := manager.SendPrompt(SendPromptRequest{
		Title:  "captain",
		RepoID: repoID,
		Prompt: "during-outage",
	})
	if err == nil {
		t.Fatal("expected the send to a session whose runtime tmux proved gone to fail")
	}
	if !strings.Contains(err.Error(), `target session "captain" is not running; prompt not delivered`) {
		t.Fatalf("expected the named not-running refusal, got: %v", err)
	}
	if !strings.Contains(err.Error(), "af sessions restore -- captain") {
		t.Fatalf("the refusal must name a way out that works on this state, got: %v", err)
	}
	if strings.Contains(err.Error(), "exit status") || strings.Contains(err.Error(), "paste-buffer") {
		t.Fatalf("the refusal must not leak the raw tmux answer, got: %v", err)
	}
	if backend.sent != 1 {
		t.Fatalf("the refusal must come from the send attempt's own conclusive answer, got %d send(s)", backend.sent)
	}
	assertNotAttempted(t, err, "is not running")
}

// TestSendPrompt_NonGoneFailureKeepsCauseAndCharge pins the conclusive-only
// edge of the refusal: a send failure that is not proven absence keeps its
// underlying cause AND stays charged — it is ambiguous ("never sent" vs "sent,
// reply lost"), so it must not acquire the refundable pre-flight tag the
// refusal carries.
func TestSendPrompt_NonGoneFailureKeepsCauseAndCharge(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &wedgedSendBackend{FakeBackend: session.NewFakeBackend()}
	registerStarted(t, manager, repoID, repoPath, "captain", backend, true, session.Ready)

	err := manager.SendPrompt(SendPromptRequest{
		Title:  "captain",
		RepoID: repoID,
		Prompt: "during-outage",
	})
	if err == nil {
		t.Fatal("expected the wedged send to fail")
	}
	if !strings.Contains(err.Error(), "a wedged server answered nothing") {
		t.Fatalf("a non-gone send failure must keep its underlying cause, got: %v", err)
	}
	if strings.Contains(err.Error(), "is not running") {
		t.Fatalf("an ambiguous send failure must not surface the not-running refusal, got: %v", err)
	}
	if isNotAttemptedErr(err) {
		t.Fatalf("an ambiguous send failure must stay charged, not refundable: %v", err)
	}
}

// TestSendPrompt_LiveTargetDeliversUnchanged is the no-regression pin: a send
// to a live session is untouched by the refusal path.
func TestSendPrompt_LiveTargetDeliversUnchanged(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	registerStarted(t, manager, repoID, repoPath, "captain", session.NewFakeBackend(), true, session.Ready)

	err := manager.SendPrompt(SendPromptRequest{
		Title:  "captain",
		RepoID: repoID,
		Prompt: "during-outage",
	})
	if err != nil {
		t.Fatalf("a send to a live session must deliver exactly as today, got: %v", err)
	}
}
