package handoff

import (
	"errors"
	"fmt"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
)

type fixedOutcome struct {
	action MoveAction
	reason string
}

func (f fixedOutcome) Error() string { return "fixed" }

func (f fixedOutcome) HandoffMoveAction() (MoveAction, string) { return f.action, f.reason }

// An engine move that did not land is recorded on the rails (#6776 phase 3,
// R6/R16): an error that fixes its own action keeps it whatever on_failure
// says, even wrapped; any other failure follows on_failure.
func TestClassifyMoveFailure(t *testing.T) {
	backoff := fixedOutcome{action: MoveBackoff}
	halt := fixedOutcome{action: MoveHalt, reason: HaltCarriedLaunchUnverifiable}
	plain := errors.New("the replacement never became ready")
	cases := []struct {
		name       string
		err        error
		onFailure  string
		notStarted bool
		wantAction MoveAction
		wantReason string
	}{
		{"no error records nothing", nil, config.AccountHandoffOnFailureHalt, false, MoveNone, ""},
		{"a deferral records nothing", fixedOutcome{action: MoveNone}, config.AccountHandoffOnFailureHalt, false, MoveNone, ""},
		{"a fixed backoff ignores on_failure=halt", fmt.Errorf("resume: %w", backoff), config.AccountHandoffOnFailureHalt, false, MoveBackoff, ""},
		{"a fixed halt ignores on_failure=skip", fmt.Errorf("resume: %w", halt), config.AccountHandoffOnFailureSkip, false, MoveHalt, HaltCarriedLaunchUnverifiable},
		{"another failure halts under halt", plain, config.AccountHandoffOnFailureHalt, false, MoveHalt, HaltMoveFailed},
		{"another failure halts under the default", plain, "", false, MoveHalt, HaltMoveFailed},
		{"another failure backs off under skip", plain, config.AccountHandoffOnFailureSkip, false, MoveBackoff, ""},
		{"another failure of a move that never started records nothing", plain, config.AccountHandoffOnFailureHalt, true, MoveNone, ""},
		{"a fixed action stands for a move that never started", backoff, config.AccountHandoffOnFailureHalt, true, MoveBackoff, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, reason := ClassifyMoveFailure(tc.err, tc.onFailure, !tc.notStarted)
			if action != tc.wantAction || reason != tc.wantReason {
				t.Fatalf("ClassifyMoveFailure = (%v, %q), want (%v, %q)", action, reason, tc.wantAction, tc.wantReason)
			}
		})
	}
}
