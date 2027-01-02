package daemon

import (
	"errors"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"

	"github.com/stretchr/testify/require"
)

// #8880: a stored limit with no reset time holds automatic choice for a day
// after it was last seen, then stops counting.
func TestLimitedAccountsForSwapUntimedStoredLimitAgesOutAfterADay(t *testing.T) {
	now := nowFunc()
	for _, tc := range []struct {
		name    string
		age     time.Duration
		limited bool
	}{
		{"seen 23 hours ago", 23 * time.Hour, true},
		{"seen 24 hours ago", untimedAccountLimitTTL, false},
		{"seen two days ago", 48 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubAccountLimitEvidence(t, accountLimitEvidence{
				Observations: []session.AccountLimitObservationData{
					{Agent: tmux.ProgramClaude, Account: "work", ObservedAt: now.Add(-tc.age)},
				},
			}, nil)
			limited, err := (&Manager{}).limitedAccountsForSwap(tmux.ProgramClaude, loadAccountLimitEvidenceForSwap)
			require.NoError(t, err)
			if tc.limited {
				require.Contains(t, limited, "work")
			} else {
				require.NotContains(t, limited, "work", "a stored limit with no reset time stops counting after a day")
			}
		})
	}
}

// A stored limit WITH a reset time is untouched by the day: it counts until
// its reset, however long ago it was seen.
func TestLimitedAccountsForSwapTimedStoredLimitIgnoresTheDay(t *testing.T) {
	now := nowFunc()
	stubAccountLimitEvidence(t, accountLimitEvidence{
		Observations: []session.AccountLimitObservationData{
			{Agent: tmux.ProgramClaude, Account: "work", ObservedAt: now.Add(-72 * time.Hour), ResetAt: now.Add(time.Hour)},
		},
	}, nil)
	for name, list := range map[string]func(*Manager, string, accountLimitEvidenceLoader) ([]string, error){
		"automatic":      (*Manager).limitedAccountsForSwap,
		"user requested": (*Manager).limitedAccountsForUserHandoff,
	} {
		limited, err := list(&Manager{}, tmux.ProgramClaude, loadAccountLimitEvidenceForSwap)
		require.NoError(t, err)
		require.Contains(t, limited, "work", name)
	}
}

// runUserHandoffToWork asks for a handoff of a claude session from "personal"
// to "work", after setup has put a limit on record for "work". It reports how
// often the pane respawned and the handoff's error. An admitted handoff halts
// at mission delivery, past every limit check.
func runUserHandoffToWork(t *testing.T, setup func(m *Manager, repo string, inst *session.Instance)) (int, error) {
	t.Helper()
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	prepareHandoffTargetPreflight(t, inst)
	configureLimitAccountCandidate(t, m, "work")
	inst.Account = "personal"
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramClaude))
	inst.ClearLimitReached()
	inst.SetLimitReached(time.Now().Add(time.Hour))
	backend.onRespawn = func(i *session.Instance) {
		i.SetTmuxSession(tmux.NewTmuxSession(i.Title, i.AgentProgram()))
	}
	backend.sendPromptErr = errors.New("delivery interrupted")
	setup(m, repo, inst)
	_, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "work"})
	_, respawns, _ := backend.snapshot()
	return respawns, err
}

// #8880: a handoff the user asks for is not held by a stored limit with no
// reset time, however fresh.
func TestUserHandoffAdmittedPastStoredUntimedLimit(t *testing.T) {
	respawns, err := runUserHandoffToWork(t, func(*Manager, string, *session.Instance) {
		stubAccountLimitEvidence(t, accountLimitEvidence{
			Observations: []session.AccountLimitObservationData{
				{Agent: tmux.ProgramClaude, Account: "work", ObservedAt: time.Now().Add(-time.Hour)},
			},
		}, nil)
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "is currently at its usage limit")
	require.ErrorContains(t, err, "delivery interrupted", "the handoff passed the limit check")
	require.Equal(t, 1, respawns)
}

// A session parked on the target account now is current evidence: it still
// refuses the handoff, reset time or not.
func TestUserHandoffRefusedBySessionParkedOnTargetNow(t *testing.T) {
	respawns, err := runUserHandoffToWork(t, func(m *Manager, repo string, inst *session.Instance) {
		sibling := registerStarted(t, m, repo, inst.Path, "parked", &limitResumeBackend{FakeBackend: session.NewFakeBackend(), alive: true}, true, session.Running)
		sibling.Program = tmux.ProgramClaude
		sibling.Account = "work"
		sibling.SetTmuxSession(tmux.NewTmuxSession(sibling.Title, tmux.ProgramClaude))
		sibling.SetLimitReached(time.Time{})
		// registerStarted rewrote the repo's instance file with the sibling
		// alone; put the subject back so HandoffSession finds it.
		require.NoError(t, appendInstanceData(repo, inst.ToInstanceData()))
	})
	require.ErrorContains(t, err, `claude account "work" is currently at its usage limit`)
	require.Zero(t, respawns)
}

// A stored limit whose reset is still ahead refuses the handoff as before.
func TestUserHandoffRefusedByStoredLimitWithResetAhead(t *testing.T) {
	respawns, err := runUserHandoffToWork(t, func(*Manager, string, *session.Instance) {
		stubAccountLimitEvidence(t, accountLimitEvidence{
			Observations: []session.AccountLimitObservationData{
				{Agent: tmux.ProgramClaude, Account: "work", ObservedAt: time.Now().Add(-time.Hour), ResetAt: time.Now().Add(time.Hour)},
			},
		}, nil)
	})
	require.ErrorContains(t, err, `claude account "work" is currently at its usage limit`)
	require.Zero(t, respawns)
}
