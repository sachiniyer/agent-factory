package session

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// #8887: a reset that had already passed when this run of the agent started
// is a banner the run inherited (codex resume replays the old account's
// wall), never a new observation against the account the run uses now. A
// reset after the launch is recorded as before, and so is any reset on a
// run with no known spawn instant.
func TestAccountLimitObservationSkipsResetBeforeLaunch(t *testing.T) {
	launched := time.Date(2026, 12, 27, 14, 30, 0, 0, time.UTC)

	i := &Instance{Program: tmux.ProgramCodex, Account: "b", runtimeLaunchedAt: launched}
	i.SetLimitReached(time.Date(2026, 12, 21, 14, 56, 0, 0, time.UTC))
	require.Empty(t, i.AccountLimitObservations(),
		"a reset that passed before the run started is not evidence against its account")

	i = &Instance{Program: tmux.ProgramCodex, Account: "b", runtimeLaunchedAt: launched}
	after := launched.Add(time.Hour)
	i.SetLimitReached(after)
	require.Len(t, i.AccountLimitObservations(), 1)
	require.True(t, i.AccountLimitObservations()[0].ResetAt.Equal(after))

	i = &Instance{Program: tmux.ProgramCodex, Account: "b"}
	i.SetLimitReached(launched.Add(-time.Hour))
	require.Len(t, i.AccountLimitObservations(), 1, "no spawn instant known: record as before")
}

// The launch records its spawn instant, and a launch without one records
// zero; a dateless (zero) reset is never dropped by the guard.
func TestAccountLimitObservationLaunchInstant(t *testing.T) {
	spawned := time.Date(2026, 12, 27, 14, 30, 0, 0, time.UTC)
	i := &Instance{Program: tmux.ProgramCodex, Account: "b"}
	i.setRuntimeLaunch(tmux.ProgramCodex, nil, spawned)
	require.True(t, i.runtimeLaunchedAt.Equal(spawned))
	i.setRuntimeLaunch(tmux.ProgramCodex, nil, time.Time{})
	require.True(t, i.runtimeLaunchedAt.IsZero(), "a launch with no spawn instant must not keep the old one")

	i.runtimeLaunchedAt = spawned
	i.SetLimitReached(time.Time{})
	require.Len(t, i.AccountLimitObservations(), 1, "a dateless wall is recorded as before")
}
