package task

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8808: an open Claude Code menu holds the trust gate under claude-menu,
// which raises no notice, so Instance.DialogHold is nil for it. A create,
// relaunch or restore with a prompt that spends its budget on one must still
// say what af was waiting on, from the gate's last check, not the bare
// "trust prompt did not dismiss after 20 attempts".
func TestIssue8808SpentBudgetOnAnOpenMenuNamesIt(t *testing.T) {
	menu, err := os.ReadFile("../session/tmux/testdata/claude_2_1_357_live_model.ansi")
	if err != nil {
		t.Fatal(err)
	}
	inst, err := session.NewInstance(session.InstanceOptions{Title: "menu", Path: t.TempDir(), Program: "claude"})
	if err != nil {
		t.Fatal(err)
	}
	// A pane af did not launch, showing the real /model menu: no tmux runs.
	ts := tmux.NewTmuxSessionWithDeps(inst.Title, tmux.ProgramClaude, nil, cmd_test.MockCmdExec{
		RunFunc: func(*exec.Cmd) error { return nil },
		OutputFunc: func(c *exec.Cmd) ([]byte, error) {
			if strings.Contains(strings.Join(c.Args, " "), "display-message") {
				return []byte("4242 120 40 1700000000"), nil
			}
			return menu, nil
		},
	})
	inst.SetTmuxSession(ts)
	if !ts.CheckAndHandleTrustPrompt() {
		t.Fatal("the gate must hold an open /model menu")
	}
	if inst.DialogHold() != nil {
		t.Fatal("a menu raises no notice; this test is about the fallback")
	}

	err = trustPromptBudgetError(instanceTrustTarget{instanceReadinessTarget{inst}})
	want := "af was waiting on " + tmux.DialogHoldSubject(tmux.DialogHoldClaudeMenu, 0, 0) +
		" — " + tmux.DialogHoldCreateRemedy(tmux.DialogHoldClaudeMenu, "")
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("spent budget on an open menu must name it:\n got: %v\nwant: …%s", err, want)
	}
}
