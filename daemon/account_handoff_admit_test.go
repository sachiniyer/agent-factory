package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// handoffAdmitFixture is a limit-parked claude session with the named
// accounts registered and configured, in that order, as
// limit_account_candidates. limit_auto_resume is off: the engine's admission
// must not depend on it.
func handoffAdmitFixture(t *testing.T, extra string, accounts ...string) (*Manager, string, *session.Instance) {
	t.Helper()
	manager, repoID, inst, _ := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	manager.cfg.LimitAutoResume = false
	home, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	quoted := make([]string, len(accounts))
	for i, name := range accounts {
		if _, err := agentaccount.Register(home, tmux.ProgramClaude, name); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		quoted[i] = `"` + name + `"`
	}
	writeLimitAccountCandidates(t, "limit_account_candidates = ["+strings.Join(quoted, ", ")+"]\n"+extra)
	manager.Config().LimitAccountCandidates = accounts
	if err := inst.BeginLimitResume(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inst.EndLimitResume() })
	return manager, repoID, inst
}

// Admission keeps the engine's order, drops what the project does not
// configure, and never adds a configured account the engine did not choose.
// Every candidate here is refused for carry (no recorded conversation), so the
// joined refusal lists exactly the candidates tried, in the order tried.
func TestAdmitHandoffSwapKeepsTheEngineOrderAndNeverAdds(t *testing.T) {
	manager, _, inst := handoffAdmitFixture(t, "", "a", "b", "c")

	swap, err := manager.admitHandoffSwap(inst, manager.Config(), []string{"c", "unconfigured", "a"})
	if err == nil {
		t.Fatalf("a session with no recorded conversation was admitted under require_carry: %+v", swap)
	}
	msg := err.Error()
	ic, ia := strings.Index(msg, `account "c"`), strings.Index(msg, `account "a"`)
	if ic < 0 || ia < 0 || ic > ia {
		t.Fatalf("admission did not try c then a, the engine's order: %v", err)
	}
	for _, never := range []string{`account "b"`, `"unconfigured"`} {
		if strings.Contains(msg, never) {
			t.Fatalf("admission tried %s, which the engine did not choose or the project does not configure: %v", never, err)
		}
	}
	var required *session.CarryRequiredError
	if !errors.As(err, &required) {
		t.Fatalf("refusal is not require_carry's: %v", err)
	}
}

// A pin holds unless the session's project resolves include_pinned = true;
// then the pin is consumed and the only refusal left is the carry's own
// (#6776, comment of 11-14 item 1).
func TestAdmitHandoffSwapConsumesAPinOnlyUnderIncludePinned(t *testing.T) {
	t.Run("pin holds", func(t *testing.T) {
		manager, _, inst := handoffAdmitFixture(t, "", "work")
		inst.Account = "old"
		_, err := manager.admitHandoffSwap(inst, manager.Config(), []string{"work"})
		if err == nil || !strings.Contains(err.Error(), "no account the engine chose") {
			t.Fatalf("a pinned session was admitted without include_pinned: %v", err)
		}
	})
	t.Run("include_pinned consumes it", func(t *testing.T) {
		manager, _, inst := handoffAdmitFixture(t, "[account_handoff]\ninclude_pinned = true\n", "work")
		manager.Config().AccountHandoff.IncludePinned = true
		inst.Account = "old"
		_, err := manager.admitHandoffSwap(inst, manager.Config(), []string{"work"})
		if err == nil {
			t.Fatal("a session with no recorded conversation was admitted under require_carry")
		}
		if strings.Contains(err.Error(), "explicitly pinned") {
			t.Fatalf("include_pinned did not let the mover consume the pin: %v", err)
		}
		var required *session.CarryRequiredError
		if !errors.As(err, &required) {
			t.Fatalf("with the pin consumed, only a carry refusal may remain: %v", err)
		}
	})
}

// One move at a time: while another session holds the respawn fence, or any
// session holds a pending account swap, nothing is admitted.
func TestAdmitHandoffSwapRefusesWhileAnotherMoveIsInFlight(t *testing.T) {
	manager, repoID, inst := handoffAdmitFixture(t, "", "work")
	other := registerStarted(t, manager, repoID, inst.Path, "other", session.NewFakeBackend(), true, session.Running)
	// BeginLimitResume admits only a session parked at a limit — park it the
	// way the main fixture does, so it can take the respawn fence.
	other.SetLimitReached(time.Now().Add(time.Hour))
	if err := other.BeginLimitResume(); err != nil {
		t.Fatal(err)
	}
	_, err := manager.admitHandoffSwap(inst, manager.Config(), []string{"work"})
	other.EndLimitResume()
	if err == nil || !strings.Contains(err.Error(), `"other"`) || !strings.Contains(err.Error(), "one at a time") {
		t.Fatalf("admitted while %q was mid-move: %v", other.Title, err)
	}
	if busy := manager.accountMoveInFlight(inst); busy != "" {
		t.Fatalf("own respawn fence counted as another move in flight: %q", busy)
	}
}
