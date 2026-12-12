package session

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The broker's verdict is projection-only (#8340): it rides every client
// projection, an already-open client mirrors it in place, and storage never
// holds it — a verdict persisted and read back after a restart would claim a
// failure the account may long have recovered from.
func TestAccountRefresh_ProjectedButNeverStored(t *testing.T) {
	const verdict = "refresh failed: the token endpoint did not answer"
	inst := &Instance{Title: "s"}
	assert.Equal(t, "", inst.AccountRefresh())
	assert.True(t, inst.ReconcileAccountRefresh(verdict))
	assert.False(t, inst.ReconcileAccountRefresh(verdict), "no change reported for the same verdict")

	data := inst.ToInstanceData()
	assert.Equal(t, verdict, data.AccountRefresh)
	assert.Equal(t, verdict, data.ForClients().AccountRefresh)
	assert.Empty(t, data.ForStorage().AccountRefresh)
	stored, err := json.Marshal(data.ForStorage())
	require.NoError(t, err)
	assert.NotContains(t, string(stored), "account_refresh")

	client, err := json.Marshal(data.ForClients())
	require.NoError(t, err)
	assert.Contains(t, string(client), `"account_refresh":"refresh failed: the token endpoint did not answer"`)

	assert.True(t, inst.ReconcileAccountRefresh(""))
	client, err = json.Marshal(inst.ToInstanceData().ForClients())
	require.NoError(t, err)
	assert.NotContains(t, string(client), "account_refresh", "omitted when there is nothing to say")
}

// A verdict names the login it is about, so it lands only on a row that still
// records that account. A refresh can outlast a handoff.
func TestNoteAccountRefresh_OnlyWhileTheRowRecordsTheAccount(t *testing.T) {
	const verdict = "login required: log in again with af accounts login claude work"
	inst := &Instance{Title: "s", Account: "work", accountAgent: tmux.ProgramClaude}

	assert.False(t, inst.NoteAccountRefresh(tmux.ProgramClaude, "alt", verdict), "another account's verdict")
	assert.False(t, inst.NoteAccountRefresh(tmux.ProgramCodex, "work", verdict), "the same name under another agent")
	assert.Empty(t, inst.AccountRefresh())
	assert.True(t, inst.NoteAccountRefresh(tmux.ProgramClaude, "work", verdict))
	assert.Equal(t, verdict, inst.AccountRefresh())
	assert.False(t, inst.NoteAccountRefresh(tmux.ProgramClaude, "alt", ""), "another account's recovery clears nothing")
	assert.Equal(t, verdict, inst.AccountRefresh())

	legacy := &Instance{Title: "s", Account: "work", Program: tmux.ProgramClaude}
	assert.True(t, legacy.NoteAccountRefresh(tmux.ProgramClaude, "work", verdict),
		"a row older than the recorded namespace resolves it from its program")
}

// An off-box handoff takes the outgoing account's verdict off the row, and a
// refresh of that account that answers after the handoff puts nothing back.
func TestSwapOffBoxAccountRetiresTheOutgoingVerdict(t *testing.T) {
	const verdict = "login required: log in again with af accounts login claude work"
	wholeCopySync(t)
	f := newSwapFixture(t)
	require.True(t, f.inst.NoteAccountRefresh(tmux.ProgramClaude, "work", verdict))

	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)
	assert.Empty(t, f.inst.AccountRefresh(), "the row is on alt now")

	assert.False(t, f.inst.NoteAccountRefresh(tmux.ProgramClaude, "work", verdict), "a late verdict on work")
	assert.Empty(t, f.inst.AccountRefresh())
	assert.True(t, f.inst.NoteAccountRefresh(tmux.ProgramClaude, "alt", "refresh failed: HTTP 503"))
}

// A handoff to an agent with no accounts drops the scope, and its verdict too.
func TestHandoffThatDropsTheAccountDropsItsVerdict(t *testing.T) {
	const verdict = "login required: log in again with af accounts login claude work"
	inst := handoffTestInstance(t, tmux.ProgramClaude)
	inst.Account, inst.accountAgent = "work", tmux.ProgramClaude
	require.True(t, inst.NoteAccountRefresh(tmux.ProgramClaude, "work", verdict))

	_, err := inst.SwapAgentProgram(tmux.ProgramAider, HandoffReasonManual, "abc123", false)
	require.NoError(t, err)
	assert.Empty(t, inst.AccountRefresh())
	assert.False(t, inst.NoteAccountRefresh(tmux.ProgramClaude, "work", verdict))
}
