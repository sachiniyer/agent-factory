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
		wantAction MoveAction
		wantReason string
	}{
		{"no error records nothing", nil, config.AccountHandoffOnFailureHalt, MoveNone, ""},
		{"a deferral records nothing", fixedOutcome{action: MoveNone}, config.AccountHandoffOnFailureHalt, MoveNone, ""},
		{"a fixed backoff ignores on_failure=halt", fmt.Errorf("resume: %w", backoff), config.AccountHandoffOnFailureHalt, MoveBackoff, ""},
		{"a fixed halt ignores on_failure=skip", fmt.Errorf("resume: %w", halt), config.AccountHandoffOnFailureSkip, MoveHalt, HaltCarriedLaunchUnverifiable},
		{"another failure halts under halt", plain, config.AccountHandoffOnFailureHalt, MoveHalt, HaltMoveFailed},
		{"another failure halts under the default", plain, "", MoveHalt, HaltMoveFailed},
		{"another failure backs off under skip", plain, config.AccountHandoffOnFailureSkip, MoveBackoff, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action, reason := ClassifyMoveFailure(tc.err, tc.onFailure)
			if action != tc.wantAction || reason != tc.wantReason {
				t.Fatalf("ClassifyMoveFailure = (%v, %q), want (%v, %q)", action, reason, tc.wantAction, tc.wantReason)
			}
		})
	}
}
