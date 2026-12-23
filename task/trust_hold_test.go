package task

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// heldTrustTarget is a pane whose trust gate holds a dialog on every check.
// held is what its gate reports once the hold has settled; empty means the
// target reports none.
type heldTrustTarget struct {
	held   string
	checks int
}

func (t *heldTrustTarget) ResolvedAgent() string                          { return "claude" }
func (t *heldTrustTarget) PreviewContent(context.Context) (string, error) { return "❯", nil }
func (t *heldTrustTarget) HooksDone() <-chan struct{}                     { return nil }
func (t *heldTrustTarget) CheckAndHandleTrustPrompt() bool                { t.checks++; return true }
func (t *heldTrustTarget) TrustPromptHold() string                        { return t.held }

// plainTrustTarget is the same pane behind a target that cannot report a hold.
type plainTrustTarget struct{ inner *heldTrustTarget }

func (t plainTrustTarget) ResolvedAgent() string { return t.inner.ResolvedAgent() }
func (t plainTrustTarget) PreviewContent(ctx context.Context) (string, error) {
	return t.inner.PreviewContent(ctx)
}
func (t plainTrustTarget) HooksDone() <-chan struct{} { return nil }
func (t plainTrustTarget) CheckAndHandleTrustPrompt() bool {
	return t.inner.CheckAndHandleTrustPrompt()
}

func compressTrustTiming(t *testing.T) {
	t.Helper()
	oldDelay, oldPoll := trustPromptRetryDelay, waitForReadyPollInterval
	trustPromptRetryDelay, waitForReadyPollInterval = 0, time.Nanosecond
	t.Cleanup(func() { trustPromptRetryDelay, waitForReadyPollInterval = oldDelay, oldPoll })
}

// #7635: a create that spends its trust-prompt budget on a dialog the gate
// holds says what af was waiting on. The budget and the failure are master's;
// only the error's text changes. The pane is torn down on this error, so it
// never says to answer a dialog that is gone, only to retry wider or after
// answering it once by hand (#8801).
func TestIssue7635SpentTrustBudgetNamesTheHeldDialog(t *testing.T) {
	compressTrustTiming(t)
	target := &heldTrustTarget{held: "a folder-trust dialog it can't read (pane 60×12)"}

	err := DismissTrustPrompt(context.Background(), target)
	if err == nil {
		t.Fatal("a dialog held on every check must still fail the dismissal")
	}
	if target.checks != MaxTrustPromptAttempts {
		t.Fatalf("checks = %d, want the unchanged budget of %d", target.checks, MaxTrustPromptAttempts)
	}
	const want = "trust prompt did not dismiss after 20 attempts: af was waiting on a folder-trust dialog it can't read (pane 60×12) — start the agent once in the repository yourself, answer the screen there, and retry"
	if err.Error() != want {
		t.Fatalf("error = %q\n want   %q", err, want)
	}
	if strings.Contains(err.Error(), "agent tab") {
		t.Fatalf("a failed create has no pane left to answer in: %q", err)
	}
}

// With no settled hold to report — the gate reports none, or the target cannot
// report one — the error is exactly master's.
func TestIssue7635SpentTrustBudgetWithoutAHoldKeepsItsMessage(t *testing.T) {
	compressTrustTiming(t)
	const want = "trust prompt did not dismiss after 20 attempts"

	if err := DismissTrustPrompt(context.Background(), &heldTrustTarget{}); err == nil || err.Error() != want {
		t.Fatalf("no settled hold: error = %v, want %q", err, want)
	}
	if err := DismissTrustPrompt(context.Background(), plainTrustTarget{inner: &heldTrustTarget{held: "ignored"}}); err == nil || err.Error() != want {
		t.Fatalf("a target that cannot report a hold: error = %v, want %q", err, want)
	}
}

// kindTrustTarget is a heldTrustTarget whose gate also names the kind of what
// it holds, as a live instance's does.
type kindTrustTarget struct {
	*heldTrustTarget
	kind tmux.DialogHoldKind
}

func (t kindTrustTarget) TrustPromptHoldKind() tmux.DialogHoldKind { return t.kind }

// #8341: codex's hooks review is a screen only the user — or the launch
// command's own --dangerously-bypass-hook-trust — answers. A launch with
// nothing to deliver hands it over at first sight instead of failing a
// create whose pane was fine; a launch with a prompt still holds the whole
// budget and fails with advice that fits a screen no width clears.
func TestIssue8341ScreenOnlyTheUserAnswersEndsANoPromptLaunch(t *testing.T) {
	compressTrustTiming(t)
	hooks := kindTrustTarget{&heldTrustTarget{held: "a Codex hooks review it won't answer on its own (pane 100×32)"}, tmux.DialogHoldCodexHooks}

	if err := dismissTrustPrompt(context.Background(), hooks, false); err != nil {
		t.Fatalf("nothing to deliver: the hooks review is handed over, got %v", err)
	}
	if hooks.checks != 1 {
		t.Fatalf("checks = %d, want 1: no budget is spent on a screen only the user answers", hooks.checks)
	}

	hooks.checks = 0
	err := dismissTrustPrompt(context.Background(), hooks, true)
	if err == nil {
		t.Fatal("a prompt to deliver must never be typed into the hooks review")
	}
	if hooks.checks != MaxTrustPromptAttempts {
		t.Fatalf("checks = %d, want the unchanged budget of %d", hooks.checks, MaxTrustPromptAttempts)
	}
	const want = "trust prompt did not dismiss after 20 attempts: af was waiting on a Codex hooks review it won't answer on its own (pane 100×32) — " +
		"create the session without a prompt and answer the review in its agent tab, or start codex with --dangerously-bypass-hook-trust, and retry"
	if err.Error() != want {
		t.Fatalf("error = %q\n want   %q", err, want)
	}
	if err := DismissTrustPrompt(context.Background(), hooks); err == nil {
		t.Fatal("the exported loop is the delivering one")
	}
}

// Every other hold keeps master's loop with or without a prompt: a folder-
// trust dialog may still clear, or be answered, within the budget.
func TestIssue8341OtherHoldsStillSpendTheBudgetWithoutAPrompt(t *testing.T) {
	compressTrustTiming(t)
	for _, kind := range []tmux.DialogHoldKind{"", tmux.DialogHoldFolderUnreadable, tmux.DialogHoldFirstRun, tmux.DialogHoldBypass, tmux.DialogHoldCodexTrust, tmux.DialogHoldCodexOther} {
		target := kindTrustTarget{&heldTrustTarget{held: "a folder-trust dialog it can't read (pane 60×12)"}, kind}
		err := dismissTrustPrompt(context.Background(), target, false)
		if err == nil || target.checks != MaxTrustPromptAttempts {
			t.Fatalf("kind %q: err = %v after %d checks, want the budget spent and a failure", kind, err, target.checks)
		}
		if !strings.HasSuffix(err.Error(), "— "+tmux.DialogHoldCreateRemedy(kind, "")) {
			t.Fatalf("kind %q keeps master's advice: %q", kind, err)
		}
	}
}

// repoKindTrustTarget is kindTrustTarget that also names its repository.
type repoKindTrustTarget struct {
	kindTrustTarget
	repo string
}

func (t repoKindTrustTarget) TrustPromptRepoPath() string { return t.repo }

// #8801 review, P3: a create that spent its budget on a folder-trust dialog
// says how to get past it in the repository it names, not in "that folder",
// the worktree the failed create already removed.
func TestIssue8801SpentBudgetOnAFolderDialogNamesTheRepository(t *testing.T) {
	compressTrustTiming(t)
	target := repoKindTrustTarget{kindTrustTarget{&heldTrustTarget{held: "a folder-trust dialog it can't read (pane 120×40)"}, tmux.DialogHoldFolderUnreadable}, "/home/u/repo"}
	err := DismissTrustPrompt(context.Background(), target)
	const want = "trust prompt did not dismiss after 20 attempts: af was waiting on a folder-trust dialog it can't read (pane 120×40) — widen the pane or window if it cuts the dialog off; otherwise run claude once in /home/u/repo, trust it there, and retry"
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v\n want   %q", err, want)
	}
}
