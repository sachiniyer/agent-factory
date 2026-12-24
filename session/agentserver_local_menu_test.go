package session

import (
	"strings"
	"testing"
)

// #8808: while Claude Code shows one of its own menus, the trust gate holds,
// and only af's own sends are refused. The user's keys never pass the gate:
// the browser terminal, its key bar and dictation write through
// InputTab (daemon/ws_pty.go), the legacy ordinal path through Input, and an
// attached terminal writes to tmux directly with af not in the byte path at
// all. So a held menu still takes every key the user presses.
func TestLocalAgentServerUserInputNeverConsultsTheTrustGate(t *testing.T) {
	inst, b := newProbeInstance(t)
	b.trustHeld = true
	server := inst.AgentServer()

	// There is no pane behind the probe backend, so the write itself fails
	// past the gate's place — what matters is that the gate was never asked.
	_ = server.Input(0, []byte("1\r"))
	tabbed, ok := server.(TabAddressableServer)
	if !ok {
		t.Fatal("the local agent-server addresses tabs by id")
	}
	_ = tabbed.InputTab("agent", []byte("\x1b"))
	if b.trustChecked {
		t.Fatal("typed input consulted the trust gate; the user's keys must reach the menu as before")
	}

	if err := server.SendPrompt("an af send"); err == nil {
		t.Fatal("an af send into a held pane must be refused")
	}
	if !b.trustChecked {
		t.Fatal("an af send must run the trust gate before it types")
	}
	if b.sentPrompt != "" {
		t.Fatalf("nothing may be typed into a held pane; sent %q", b.sentPrompt)
	}
}

// The refusal carries "prompt not delivered", the phrase the daemon reads as
// "nothing was typed" across its own RPC (daemon/delivery.go
// notDeliveredMarker): the mail nudge marks nothing nudged and tries again
// on its next poll, and a watch task re-queues the event and refunds its slot.
func TestHeldDialogRefusalIsProvablyUndelivered(t *testing.T) {
	inst, b := newProbeInstance(t)
	b.trustHeld = true
	_, err := inst.AgentServer().(PromptDeliveryReporter).SendPromptWithStatus("x")
	if err == nil || !strings.Contains(err.Error(), "prompt not delivered") {
		t.Fatalf("refusal must carry the not-delivered phrase: %v", err)
	}
}
