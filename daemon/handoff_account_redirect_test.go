package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// TestHandoffSession_RedirectAfterFailedReplacementStart is the #8145
// regression end to end: a committed manual account swap whose replacement's
// mission delivery could not be confirmed — the reported shape where the
// replacement agent exited at start before the send could land — no longer
// strands the session behind the pending-swap fence with `retry-limit
// --delivered` as the only way out. A handoff naming a DIFFERENT account is
// the honest abandon: it is admitted as a new transaction, its own commit
// proves the failed replacement ended through the same conclusive teardown
// every swap runs before the identity checkpoint, and the superseded
// transaction's ledger entry retires FAILED — never delivered — while the
// redirect delivers its own mission under the new account.
func TestHandoffSession_RedirectAfterFailedReplacementStart(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "personal")
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)
	inst.Account = "work"
	inst.ClearLimitReached()
	prepareHandoffTargetPreflight(t, inst)

	// Commit the manual swap and strand it at delivery — the could-not-confirm
	// verdict is the last durable word, leaving the committed pending swap
	// fencing every other lifecycle action.
	backend.sendPromptErr = errors.New("delivery interrupted")
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.ErrorContains(t, err, "delivery interrupted")
	require.True(t, isMutationCommitted(err), "the handoff must have committed the identity checkpoint")
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the committed swap must survive the failed delivery")

	// Before the fix this second handoff was refused — "has a committed
	// account swap … retry it" — and retry-limit --delivered was the only way
	// out, falsely recording the failure as delivered. Now it is the admitted
	// abandon: a new transaction whose commit proves the stranded replacement
	// ended before the pending record is released.
	backend.mu.Lock()
	backend.sendPromptErr = nil
	backend.mu.Unlock()
	resp, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "work"})
	require.NoError(t, err, "a handoff to a different account is the abandon #8145 admits")
	require.True(t, resp.OK)
	require.Equal(t, "work", resp.ToAccount)

	// The redirect's own delivery retired its transaction — no pending swap
	// remains — and the superseded swap's ledger entry records the failure.
	_, _, pending = inst.PendingAccountSwap()
	require.False(t, pending, "the redirect's delivered mission retires its own transaction")
	handoffs := inst.Tabs[0].Handoffs
	require.Len(t, handoffs, 2)
	require.Equal(t, "personal", handoffs[0].ToAccount)
	require.NotEmpty(t, handoffs[0].Failed,
		"the superseded swap retires failed — never delivered")
	require.Contains(t, handoffs[0].Failed, `"work"`,
		"the failed verdict names the handoff that superseded it")
	require.Equal(t, "work", handoffs[1].ToAccount)
	require.Empty(t, handoffs[1].Failed, "the redirect's own entry is not failed")

	// The durable record agrees: a restart must not reload a stranded swap or
	// an unmarked failure.
	saved := persistedInstanceByTitle(t, repo, inst.Title)
	require.Nil(t, saved.PendingAccountSwap)
	require.NotEmpty(t, saved.Tabs[0].Handoffs[0].Failed)

	_, _, prompts := backend.snapshot()
	require.Len(t, prompts, 1)
	require.Contains(t, prompts[0], `claude account "work"`,
		"the redirect delivers its own mission under the new account")
}

// TestHandoffSession_CrossAgentRedirectAfterFailedReplacementStart is the
// reported shape itself (#8145): a cross-agent handoff whose replacement
// exited at start is stranded behind the pending swap — a handoff back to a
// different agent under a different account is the redirect the stranded
// transaction admits, and the abandoned cross-agent swap's ledger entry
// retires failed.
func TestHandoffSession_CrossAgentRedirectAfterFailedReplacementStart(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "work")
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramCodex, "codex4")
	require.NoError(t, err)
	inst.Account = "work"
	inst.ClearLimitReached()
	prepareHandoffTargetPreflight(t, inst)
	pathEntries := filepath.SplitList(os.Getenv("PATH"))
	require.NotEmpty(t, pathEntries)
	require.NoError(t, os.WriteFile(filepath.Join(pathEntries[0], tmux.ProgramCodex), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	// The respawn's program rewrite is what a real replacement pane records:
	// after the codex commit the pane's frozen program is codex, so the
	// redirect's same-agent check sees the incoming agent, not the enum.
	backend.onRespawn = func(i *session.Instance) {
		i.SetTmuxSession(tmux.NewTmuxSession(i.Title, i.AgentProgram()))
	}

	// Commit the cross-agent swap and strand it at delivery — the reported
	// unsupported-model exit leaves the send's verdict could-not-confirm.
	backend.sendPromptErr = errors.New("delivery interrupted")
	_, err = m.HandoffSession(HandoffSessionRequest{
		Title: inst.Title, RepoID: repo, To: tmux.ProgramCodex, Account: "codex4",
	})
	require.ErrorContains(t, err, "delivery interrupted")
	require.True(t, isMutationCommitted(err))
	_, _, pending := inst.PendingAccountSwap()
	require.True(t, pending, "the committed cross-agent swap must survive the failed delivery")

	// The abandon back to claude under a different account: admitted as a new
	// transaction over the stranded codex4 swap.
	backend.mu.Lock()
	backend.sendPromptErr = nil
	backend.mu.Unlock()
	resp, err := m.HandoffSession(HandoffSessionRequest{
		Title: inst.Title, RepoID: repo, To: tmux.ProgramClaude, Account: "work",
	})
	require.NoError(t, err, "a handoff to a different agent and account is the abandon #8145 admits")
	require.True(t, resp.OK)
	require.Equal(t, "work", resp.ToAccount)

	handoffs := inst.Tabs[0].Handoffs
	require.Len(t, handoffs, 2)
	require.Equal(t, tmux.ProgramCodex, handoffs[0].To)
	require.Equal(t, "codex4", handoffs[0].ToAccount)
	require.NotEmpty(t, handoffs[0].Failed,
		"the superseded cross-agent swap retires failed — never delivered")
	require.Contains(t, handoffs[0].Failed, `"work"`)
	require.Equal(t, tmux.ProgramClaude, handoffs[1].To)
	require.Equal(t, "work", handoffs[1].ToAccount)
	require.Empty(t, handoffs[1].Failed)
	require.Equal(t, tmux.ProgramClaude, inst.AgentProgram(),
		"the redirect's commit moves the recorded program to the new agent")
	_, _, pending = inst.PendingAccountSwap()
	require.False(t, pending)
}

// TestHandoffSession_SameLabelCrossAgentRedirect pins the namespace-discriminator
// half of #8145 (Codex review): a redirect to a DIFFERENT agent may reuse the
// superseded swap's account label. Before the fix, validateAccountSwapPlan
// forced the pending record's namespace (claude) over the resolved launch's
// (codex) whenever pending.To == name, and refuseAccountAgentDrift refused the
// codex launch — re-wedging the very escape the redirect arm admits. The same
// label under a different agent must resolve in the incoming agent's registry.
func TestHandoffSession_SameLabelCrossAgentRedirect(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "work")
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	inst.Account = "work"
	inst.ClearLimitReached()
	prepareHandoffTargetPreflight(t, inst)
	pathEntries := filepath.SplitList(os.Getenv("PATH"))
	require.NotEmpty(t, pathEntries)
	require.NoError(t, os.WriteFile(filepath.Join(pathEntries[0], tmux.ProgramCodex), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	backend.onRespawn = func(i *session.Instance) {
		i.SetTmuxSession(tmux.NewTmuxSession(i.Title, i.AgentProgram()))
	}

	// Strand a same-agent work->work... no — strand a claude->work swap first:
	// commit work->personal? The stranded record must be claude-namespace with
	// To == "work" to reproduce the same-label collision. Commit work->work is
	// impossible (no-op), so strand a claude swap INTO work from ambient.
	inst.Account = ""
	backend.sendPromptErr = errors.New("delivery interrupted")
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "work"})
	require.ErrorContains(t, err, "delivery interrupted")
	require.True(t, isMutationCommitted(err))
	_, to, pending := inst.PendingAccountSwap()
	require.True(t, pending)
	require.Equal(t, "work", to, "stranded swap is claude->work")

	// The abandon: --to codex --account work — same label, different agent.
	backend.mu.Lock()
	backend.sendPromptErr = nil
	backend.mu.Unlock()
	resp, err := m.HandoffSession(HandoffSessionRequest{
		Title: inst.Title, RepoID: repo, To: tmux.ProgramCodex, Account: "work",
	})
	require.NoError(t, err,
		"a same-label cross-agent redirect must launch codex, not refuse on the superseded claude namespace")
	require.True(t, resp.OK)
	require.Equal(t, tmux.ProgramCodex, inst.AgentProgram())
	handoffs := inst.Tabs[0].Handoffs
	require.Len(t, handoffs, 2)
	require.NotEmpty(t, handoffs[0].Failed)
	require.Equal(t, tmux.ProgramCodex, handoffs[1].To)
	require.Equal(t, "work", handoffs[1].ToAccount)
	_, _, pending = inst.PendingAccountSwap()
	require.False(t, pending)
}

// TestHandoffSession_RedirectRefusedWhileReplacementDelivered pins the race
// guard half of #8145: a committed swap whose mission DID reach a delivered
// verdict belongs to the confirm path, never the abandon — a redirect naming
// a different account must not overwrite that answer with "failed".
func TestHandoffSession_RedirectRefusedWhileReplacementDelivered(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	configureLimitAccountCandidate(t, m, "personal")
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramClaude, "work")
	require.NoError(t, err)
	inst.Account = "work"
	inst.ClearLimitReached()
	prepareHandoffTargetPreflight(t, inst)

	// Commit the manual swap and strand it at delivery, then record the
	// delivered verdict the confirm path retires on.
	backend.sendPromptErr = errors.New("delivery interrupted")
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.ErrorContains(t, err, "delivery interrupted")
	require.True(t, isMutationCommitted(err))
	require.NoError(t, inst.RecordPendingManualAccountSwapMissionDelivery(
		"work", "personal", session.PromptDelivered))

	// A redirect to a different account must still be refused: the delivered
	// transaction can only retire delivered.
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "work"})
	require.ErrorContains(t, err, "account swap",
		"a delivered committed swap is never abandoned — the confirm path owns it")

	// The retry — naming the committed account — remains admitted.
	backend.mu.Lock()
	backend.sendPromptErr = nil
	backend.mu.Unlock()
	resp, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "personal"})
	require.NoError(t, err, "the committed swap's own retry still converges")
	require.True(t, resp.OK)
}
