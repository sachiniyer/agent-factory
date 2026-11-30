package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// goneRuntimeBackend models the #8024/#8025 state: the daemon row still
// projects Ready while the runtime underneath is conclusively gone. IsAlive
// reports the answered-absence verdict the status poll would publish as Lost
// on its next pass; sent counts how far a send actually got so the refusal can
// be pinned to BEFORE any byte reaches the backend.
type goneRuntimeBackend struct {
	*session.FakeBackend
	sent int
}

func (b *goneRuntimeBackend) IsAlive(*session.Instance) (bool, error) { return false, nil }
func (b *goneRuntimeBackend) SendPromptCommand(*session.Instance, string) error {
	b.sent++
	return fmt.Errorf("tmux error: session not found")
}
func (b *goneRuntimeBackend) SendPromptCommandWithStatus(*session.Instance, string) (session.PromptDeliveryStatus, error) {
	b.sent++
	return session.PromptCouldNotConfirm, fmt.Errorf("tmux error: session not found")
}

// midSendGoneBackend's probe still answers live — the send then fails with the
// tmux-layer ErrSessionGone the vanished-session race produces (#8025 property
// 3). The probe pass and the send failure are both recorded.
type midSendGoneBackend struct {
	*session.FakeBackend
	sent int
}

func (b *midSendGoneBackend) IsAlive(*session.Instance) (bool, error) { return true, nil }
func (b *midSendGoneBackend) SendPromptCommandWithStatus(*session.Instance, string) (session.PromptDeliveryStatus, error) {
	b.sent++
	return session.PromptCouldNotConfirm, fmt.Errorf("%w: paste-buffer: exit status 1", tmux.ErrSessionGone)
}

// unknownProbeBackend cannot answer the liveness probe at all — the send must
// keep today's behavior and attempt delivery rather than refuse a session that
// may be live (#8025 property 2).
type unknownProbeBackend struct {
	*session.FakeBackend
	sent int
}

func (b *unknownProbeBackend) IsAlive(*session.Instance) (bool, error) {
	return false, errors.New("has-session timed out")
}
func (b *unknownProbeBackend) SendPromptCommand(*session.Instance, string) error {
	b.sent++
	return nil
}
func (b *unknownProbeBackend) SendPromptCommandWithStatus(*session.Instance, string) (session.PromptDeliveryStatus, error) {
	b.sent++
	return session.PromptCouldNotConfirm, nil
}

// TestSendPrompt_RefusesProvenAbsentRuntime is the #8025 named refusal: a row
// that still projects Ready while its runtime is conclusively gone must be
// refused with a named reason and a way out, BEFORE any byte reaches tmux —
// never the raw "exit status 1" paste error the send used to surface.
func TestSendPrompt_RefusesProvenAbsentRuntime(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &goneRuntimeBackend{FakeBackend: session.NewFakeBackend()}
	registerStarted(t, manager, repoID, repoPath, "captain", backend, true, session.Ready)

	err := manager.SendPrompt(SendPromptRequest{
		Title:  "captain",
		RepoID: repoID,
		Prompt: "during-outage",
	})
	if err == nil {
		t.Fatal("expected the send to a session with no running runtime to fail")
	}
	want := `target session "captain" is not running; prompt not delivered`
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("expected the named not-running refusal, got: %v", err)
	}
	if !strings.Contains(err.Error(), "af sessions restore -- captain") {
		t.Fatalf("the refusal must name a way out that works on this state, got: %v", err)
	}
	if strings.Contains(err.Error(), "exit status") || strings.Contains(err.Error(), "session not found") {
		t.Fatalf("the refusal must not leak the raw tmux answer, got: %v", err)
	}
	if backend.sent != 0 {
		t.Fatalf("a proven-absent target must be refused before the send, reached backend %d time(s)", backend.sent)
	}
	assertNotAttempted(t, err, "is not running")
}

// TestSendPrompt_SessionGoneMidSendTranslates covers the race half of #8025:
// the liveness check passes (the probe answers live, or the row is stale) and
// the session vanishes under the send — tmux's own absence answer surfaces as
// the same named refusal rather than a bare exit status.
func TestSendPrompt_SessionGoneMidSendTranslates(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &midSendGoneBackend{FakeBackend: session.NewFakeBackend()}
	registerStarted(t, manager, repoID, repoPath, "captain", backend, true, session.Ready)

	err := manager.SendPrompt(SendPromptRequest{
		Title:  "captain",
		RepoID: repoID,
		Prompt: "during-outage",
	})
	if err == nil {
		t.Fatal("expected a send whose paste raced the session's death to fail")
	}
	if !strings.Contains(err.Error(), `target session "captain" is not running; prompt not delivered`) {
		t.Fatalf("the mid-send death must surface the same named refusal, got: %v", err)
	}
	if !strings.Contains(err.Error(), "af sessions restore -- captain") {
		t.Fatalf("the refusal must name a way out that works on this state, got: %v", err)
	}
	if strings.Contains(err.Error(), "exit status") {
		t.Fatalf("the refusal must not leak the bare tmux exit status, got: %v", err)
	}
}

// TestSendPrompt_UnknownProbeKeepsDelivery pins #8025 property 2: a probe that
// cannot answer is not evidence of death. The send proceeds exactly as today —
// only a conclusive absence may refuse.
func TestSendPrompt_UnknownProbeKeepsDelivery(t *testing.T) {
	manager, repoID, repoPath := newStatusTestManager(t)
	backend := &unknownProbeBackend{FakeBackend: session.NewFakeBackend()}
	registerStarted(t, manager, repoID, repoPath, "captain", backend, true, session.Ready)

	err := manager.SendPrompt(SendPromptRequest{
		Title:  "captain",
		RepoID: repoID,
		Prompt: "during-outage",
	})
	if err != nil {
		t.Fatalf("an unanswered probe must keep today's delivery attempt, got refusal: %v", err)
	}
	if backend.sent != 1 {
		t.Fatalf("the send must still reach the backend on an unanswered probe, got %d send(s)", backend.sent)
	}
}
