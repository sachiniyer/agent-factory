package session

import (
	"strings"
	"testing"
)

// probeBackend records which Backend methods the local agent-server calls and
// returns recognizable values, so the tests below pin that localAgentServer
// routes each AgentServer method to the right underlying Backend call (#1592
// Phase 2 PR4). It embeds FakeBackend for the methods it does not care about.
type probeBackend struct {
	*FakeBackend

	trustChecked   bool
	trustHeld      bool
	provisionFirst *bool
	launchFirst    *bool
	sentPrompt     string
	deliveryStatus PromptDeliveryStatus
	killed         bool
	modelChange    *AgentModelChange
	diagnosticRead bool
}

func (b *probeBackend) CheckAndHandleTrustPrompt(*Instance) bool {
	b.trustChecked = true
	return b.trustHeld
}

func (b *probeBackend) AgentModelChange(*Instance) *AgentModelChange {
	b.diagnosticRead = true
	return b.modelChange
}

// HasUpdated returns a distinct triple so Snapshot's field mapping is verifiable.
func (b *probeBackend) HasUpdated(*Instance) (bool, bool, string) {
	return true, true, "captured-pane"
}

func (b *probeBackend) IsAlive(*Instance) (bool, error) { return false, nil }

func (b *probeBackend) Preview(*Instance) (string, error) { return "short", nil }

func (b *probeBackend) PreviewFullHistory(*Instance) (string, error) { return "full", nil }

func (b *probeBackend) SendPromptCommand(_ *Instance, prompt string) error {
	b.sentPrompt = prompt
	return nil
}

func (b *probeBackend) SendPromptCommandWithStatus(_ *Instance, prompt string) (PromptDeliveryStatus, error) {
	b.sentPrompt = prompt
	return b.deliveryStatus, nil
}

func (b *probeBackend) Provision(_ *Instance, firstTimeSetup bool) error {
	b.provisionFirst = &firstTimeSetup
	return nil
}

func (b *probeBackend) Launch(_ *Instance, firstTimeSetup bool) error {
	b.launchFirst = &firstTimeSetup
	return nil
}

func (b *probeBackend) Kill(*Instance, bool) error {
	b.killed = true
	return nil
}

func newProbeInstance(t *testing.T) (*Instance, *probeBackend) {
	t.Helper()
	inst, err := NewInstance(InstanceOptions{Title: "probe", Path: t.TempDir(), Program: "claude"})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	b := &probeBackend{FakeBackend: NewFakeBackend()}
	inst.SetBackend(b)
	return inst, b
}

func TestLocalAgentServerSnapshot(t *testing.T) {
	inst, b := newProbeInstance(t)
	b.modelChange = NewAgentModelChange("gpt-5.6-sol max", "gpt-5.6-luna low")
	obs, err := inst.AgentServer().Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if !b.trustChecked {
		t.Error("Snapshot must dismiss a pending trust prompt (CheckAndHandleTrustPrompt) first")
	}
	if !obs.Updated || !obs.HasPrompt || obs.Content != "captured-pane" {
		t.Errorf("Observation mismapped: got %+v", obs)
	}
	if !b.diagnosticRead || !sameAgentModelChange(obs.ModelChange, b.modelChange) {
		t.Errorf("Snapshot dropped the backend model diagnostic: got %+v", obs.ModelChange)
	}
}

func TestLocalAgentServerAlive(t *testing.T) {
	inst, _ := newProbeInstance(t)
	if alive, _ := inst.AgentServer().Alive(); alive {
		t.Error("Alive must route to Backend.IsAlive (probe returns false)")
	}
}

func TestLocalAgentServerPreview(t *testing.T) {
	inst, _ := newProbeInstance(t)
	as := inst.AgentServer()
	if got, _ := as.Preview(0, false); got.Content != "short" {
		t.Errorf("Preview(false) = %q, want the visible-pane capture", got.Content)
	}
	if got, _ := as.Preview(0, true); got.Content != "full" {
		t.Errorf("Preview(true) = %q, want the full scrollback", got.Content)
	}
}

func TestLocalAgentServerSendPrompt(t *testing.T) {
	inst, b := newProbeInstance(t)
	b.deliveryStatus = PromptNotDelivered
	if err := inst.AgentServer().SendPrompt("hello"); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	if b.sentPrompt != "hello" {
		t.Errorf("SendPrompt must route to the reliable command path; got %q", b.sentPrompt)
	}
	status, err := SendPromptWithStatus(inst.AgentServer(), "observe me")
	if err != nil {
		t.Fatalf("SendPromptWithStatus: %v", err)
	}
	if status != PromptNotDelivered {
		t.Errorf("delivery status = %q, want %q", status, PromptNotDelivered)
	}
}

// A held first-run or trust screen must refuse the send before a single byte
// is typed: the paste lands in the modal and its trailing Enter confirms
// whatever is preselected — "No, exit" on the bypass screen (#8296). The
// refusal names the hold so the operator knows where to answer.
func TestLocalAgentServerSendPromptRefusesIntoHeldDialog(t *testing.T) {
	inst, b := newProbeInstance(t)
	b.trustHeld = true

	// The in-sandbox wire endpoint reports the precise status…
	status, err := inst.AgentServer().(PromptDeliveryReporter).SendPromptWithStatus("into a held dialog")
	if err == nil {
		t.Fatal("a held dialog must refuse the send")
	}
	if status != PromptNotDelivered {
		t.Errorf("delivery status = %q, want %q", status, PromptNotDelivered)
	}
	// …while the package-level helper maps an errored send to
	// could-not-confirm, the honest wire answer for a failed call.
	status, err = SendPromptWithStatus(inst.AgentServer(), "into a held dialog")
	if err == nil {
		t.Fatal("a held dialog must refuse the send")
	}
	if status != PromptCouldNotConfirm {
		t.Errorf("wire delivery status = %q, want %q", status, PromptCouldNotConfirm)
	}
	if b.sentPrompt != "" {
		t.Errorf("nothing may be typed into a held pane; sent %q", b.sentPrompt)
	}
	if !strings.Contains(err.Error(), "holding") || !strings.Contains(err.Error(), "agent tab") {
		t.Errorf("refusal must name the hold and where to answer it: %v", err)
	}

	// The gate clearing releases delivery on the same path.
	b.trustHeld = false
	if err := inst.AgentServer().SendPrompt("after the answer"); err != nil {
		t.Fatalf("SendPrompt after the hold cleared: %v", err)
	}
	if b.sentPrompt != "after the answer" {
		t.Errorf("send must reach the reliable path once the pane is clear; got %q", b.sentPrompt)
	}
}

func TestLocalAgentServerLifecycle(t *testing.T) {
	inst, b := newProbeInstance(t)
	as := inst.AgentServer()
	if err := as.Provision(true); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if b.provisionFirst == nil || *b.provisionFirst != true {
		t.Error("Provision must forward firstTimeSetup to Backend.Provision")
	}
	if err := as.Launch(false); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if b.launchFirst == nil || *b.launchFirst != false {
		t.Error("Launch must forward firstTimeSetup to Backend.Launch")
	}
	if err := as.Kill(false); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if !b.killed {
		t.Error("Kill must route to Backend.Kill")
	}
}

func TestLocalAgentServerExpose(t *testing.T) {
	inst, _ := newProbeInstance(t)
	ep, err := inst.AgentServer().Expose()
	if err != nil {
		t.Fatalf("Expose: %v", err)
	}
	if !ep.Local || ep.URL != "" {
		t.Errorf("local endpoint = %+v, want {Local:true, URL:\"\"}", ep)
	}
}

// TestLocalAgentServerDataPlaneNoLocalPTY pins that the wired data plane
// (#1592 PR5) degrades gracefully when the instance has no live tmux pane to
// stream — a probe instance is never started — rather than panicking: every
// data-plane method returns a "no local PTY" error. The ring/fan-out behaviour
// with a live channel is covered by TestPTYBroker* in ptybroker_test.go.
func TestLocalAgentServerDataPlaneNoLocalPTY(t *testing.T) {
	inst, _ := newProbeInstance(t)
	as := inst.AgentServer()
	if _, err := as.Subscribe(0, 0); err == nil || !strings.Contains(err.Error(), "no local PTY") {
		t.Errorf("Subscribe err = %v, want a no-local-PTY error", err)
	}
	if err := as.Input(0, []byte("x")); err == nil || !strings.Contains(err.Error(), "no local PTY") {
		t.Errorf("Input err = %v, want a no-local-PTY error", err)
	}
	if err := as.Resize(0, 24, 80); err == nil || !strings.Contains(err.Error(), "no local PTY") {
		t.Errorf("Resize err = %v, want a no-local-PTY error", err)
	}
}

// TestLocalAgentServerCached pins the PR5 caching invariant: AgentServer returns
// the SAME instance each call so the data-plane ring buffer and subscribers
// persist (a fresh server per call would drop them).
func TestLocalAgentServerCached(t *testing.T) {
	inst, _ := newProbeInstance(t)
	if inst.AgentServer() != inst.AgentServer() {
		t.Error("AgentServer() must return the cached per-instance singleton")
	}
}
