package daemon

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

// TestHandoffAccountAliasSpelledNoOpRefuses pins the regression at the heart of
// the alias-spelled no-op. The daemon's no-op guard — "session already uses ...
// account" — used to be reachable only when the request's target matched one of
// three RAW spellings of the running identity (CurrentAgentName, AgentProgram,
// the committed ledger target). A request whose target was a DIFFERENT supported
// enum whose program_overrides resolution is the running agent (e.g. `--to
// claude` when `program_overrides.claude = "codex"` on a codex pane, with the
// same account) never entered the guard, fell through to admission as a
// same-agent manual swap, stopped the healthy pane, relaunched the identical
// command under the identical account, re-delivered the prompt, and answered
// OK:true, From:codex, To:claude. The identical request spelled `--to codex` (or
// account-only) was refused as a no-op. The guard's own comment promises the
// refusal "when the request's RESOLVED target is the running identity" — this
// pins that the promise holds regardless of how the target is spelled.
func TestHandoffAccountAliasSpelledNoOpRefuses(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	// "work" is registered in the codex namespace, the identity the pane runs
	// and the one the alias resolves to. It must already be live so the unfixed
	// path reaches admission and respawns (proving the test observes the bug
	// before the fix) and the fixed path has nothing to admit.
	_, err = agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	// program_overrides redirects claude at codex: `--to claude` resolves to
	// the running identity.
	writeLimitAccountCandidates(t, "[program_overrides]\nclaude = \"codex\"\n")
	// The session runs codex directly: Program, pane, and CurrentAgentName are
	// all codex, and the account "work" is pinned in codex's namespace.
	inst.SetBackend(&handoffRealPlanBackend{backend})
	inst.Program = tmux.ProgramCodex
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramCodex))
	inst.ReconcileAccountHandoffSnapshot("work", tmux.ProgramCodex, false, nil)
	inst.ClearLimitReached()
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	// A codex shim on PATH for the launch preflight any path that proceeds this
	// far would run (the unfixed path's same-agent respawn included).
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramCodex), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// Preconditions: claude's resolution lands on codex, the running identity is
	// codex, the recorded program is codex, and the account is "work" — the
	// alias the guard must classify as a no-op.
	effective, err := session.HandoffEffectiveAgentForPath(inst.Path, tmux.ProgramClaude)
	require.NoError(t, err)
	require.Equal(t, tmux.ProgramCodex, effective,
		"precondition: program_overrides.claude resolves to codex")
	require.Equal(t, tmux.ProgramCodex, inst.CurrentAgentName(),
		"precondition: the pane runs codex")
	require.Equal(t, tmux.ProgramCodex, inst.AgentProgram(),
		"precondition: the recorded program is codex")
	account, _ := inst.AccountSelection()
	require.Equal(t, "work", account, "precondition: the account is work")

	// Control B — raw spelling: `--to codex --account work` is the no-op the
	// guard already refused by raw match. The pane must not be touched.
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, To: tmux.ProgramCodex, Account: "work"})
	require.ErrorContains(t, err, "already uses")
	require.False(t, isMutationCommitted(err))
	_, respawns, prompts := backend.snapshot()
	require.Zero(t, respawns, "a raw-spelled no-op must not respawn the pane")
	require.Empty(t, prompts, "a raw-spelled no-op must not re-deliver the prompt")
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap,
		"a refused no-op must not record a pending account swap")
	require.Empty(t, inst.Tabs[0].Handoffs,
		"a refused no-op must not append a handoff to the ledger")

	// Control A — account-only: `--account work` defaults the target to the
	// running codex, the same no-op. The pane must not be touched either.
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, Account: "work"})
	require.ErrorContains(t, err, "already uses")
	require.False(t, isMutationCommitted(err))
	_, respawns, prompts = backend.snapshot()
	require.Zero(t, respawns)
	require.Empty(t, prompts)
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap)
	require.Empty(t, inst.Tabs[0].Handoffs)

	// Alias — a DIFFERENT enum whose resolution is the running identity, with
	// the same account: `--to claude` when claude launches codex. This is the
	// bug. Before the fix the raw-spelling gate did not match claude (Program,
	// pane, and ledger-spelling are all codex), so the resolved-sameness
	// refusal was unreachable and a fresh manual swap stopped the healthy pane,
	// relaunched the identical command under the identical account, re-delivered
	// the prompt, and recorded a `codex → claude` handoff that never happened.
	// It must refuse with the same "already uses ..." the raw spellings earn.
	_, err = m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, To: tmux.ProgramClaude, Account: "work"})
	require.ErrorContains(t, err, "already uses")
	require.False(t, isMutationCommitted(err))
	_, respawns, prompts = backend.snapshot()
	require.Zero(t, respawns, "an alias-spelled no-op must not respawn the pane")
	require.Empty(t, prompts, "an alias-spelled no-op must not re-deliver the prompt")
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap,
		"a refused alias no-op must not record a pending account swap")
	require.Empty(t, inst.Tabs[0].Handoffs,
		"a refused alias no-op must not append a handoff to the ledger")
}

// TestHandoffAccountFreshAliasResolvingElsewhereStillSwaps is the over-refusal
// canary for the fix above: widening the no-op refusal to act on RESOLVED
// sameness regardless of spelling must not swallow a same-account request whose
// fresh alias resolves to a DIFFERENT agent. Here Program and the pane are
// codex and `program_overrides.claude = "gemini"`, so `--to claude --account
// work` resolves to gemini — a real cross-agent handoff from codex — even
// though no raw spelling of claude matches the codex identity. The pre-existing
// canary (TestHandoffAccountEnumMatchWithoutPendingSwapIsANewHandoff) pins the
// raw-matched version of this; this pins the fresh-alias version that shares the
// bug scenario's Program/override shape and differs only in resolution target.
func TestHandoffAccountFreshAliasResolvingElsewhereStillSwaps(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	// "work" lives in BOTH namespaces: the codex account the pane already holds
	// (so from == req.Account) and the gemini account the cross-agent swap
	// moves it to.
	_, err = agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramGemini, "work")
	require.NoError(t, err)
	// claude resolves to gemini — a different agent than the running codex.
	writeLimitAccountCandidates(t, "[program_overrides]\nclaude = \"gemini\"\n")
	inst.SetBackend(&handoffRealPlanBackend{backend})
	inst.Program = tmux.ProgramCodex
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramCodex))
	inst.ReconcileAccountHandoffSnapshot("work", tmux.ProgramCodex, false, nil)
	inst.ClearLimitReached()
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	// A gemini shim on PATH for the cross-agent launch preflight.
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramGemini), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramCodex), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// Preconditions: claude resolves to gemini (NOT the running codex), so the
	// widened no-op check must decline to refuse and let a real cross-agent
	// handoff through admission.
	effective, err := session.HandoffEffectiveAgentForPath(inst.Path, tmux.ProgramClaude)
	require.NoError(t, err)
	require.Equal(t, tmux.ProgramGemini, effective,
		"precondition: program_overrides.claude resolves to gemini, not codex")
	require.Equal(t, tmux.ProgramCodex, inst.CurrentAgentName(),
		"precondition: the pane runs codex")

	resp, err := m.HandoffSession(HandoffSessionRequest{Title: inst.Title, RepoID: repo, To: tmux.ProgramClaude, Account: "work"})
	require.NoError(t, err, "a same-account request whose alias resolves to another agent is a real cross-agent swap, not a no-op")
	require.True(t, resp.OK)
	require.Equal(t, tmux.ProgramCodex, resp.From, "the outgoing identity is the running codex")
	require.Equal(t, tmux.ProgramClaude, resp.To, "the ledger keeps the requested enum spelling")
	require.Equal(t, "work", resp.FromAccount)
	require.Equal(t, "work", resp.ToAccount)
	require.Equal(t, tmux.ProgramGemini, inst.AccountAgent(),
		"the account must move to the namespace the resolved claude command belongs to")
	_, respawns, prompts := backend.snapshot()
	require.Equal(t, 1, respawns, "a real cross-agent swap respawns the pane once")
	require.Len(t, prompts, 1, "a real cross-agent swap delivers the takeover brief once")
	require.Len(t, inst.Tabs[0].Handoffs, 1, "the cross-agent swap records exactly one ledger entry")
}

// TestHandoffAccountAliasNoOpRefusesUnderConfigRace pins the fenced-admission
// no-op refusal for the race the request-time guard cannot cover. At request
// time the alias resolves to a DIFFERENT agent, so the unlocked no-op check (and
// the unlocked admission precheck) permit the swap and a liveness probe runs. If
// program_overrides is then rewritten so the alias resolves to the RUNNING
// identity before the fenced admission freezes it, the request is the same
// destructive no-op the request-time guard refuses — the frozen launch command
// would relaunch the identical pane under the identical account, stopping a
// healthy agent and recording a handoff that never happened. The fenced
// admission must re-apply the no-op decision to the frozen resolution, not only
// the request-time one (#8164 review).
func TestHandoffAccountAliasNoOpRefusesUnderConfigRace(t *testing.T) {
	m, repo, inst, backend := newAutoResumeManager(t, "", true, "continue", time.Now().Add(time.Hour))
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	// "work" lives in BOTH namespaces: the codex account the pane already holds
	// (so from == req.Account) and the gemini account the cross-agent resolution
	// at request time admits against.
	_, err = agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	_, err = agentaccount.Register(home, tmux.ProgramGemini, "work")
	require.NoError(t, err)
	// claude initially resolves to gemini — a different agent than the running
	// codex — so the request-time no-op check permits the swap and admission
	// reaches its liveness probe. Flip it to codex mid-flight below.
	project, err := config.RegisterProject(inst.Path)
	require.NoError(t, err)
	_, err = config.SetProjectConfigValue(project.ID, "program_overrides.claude", "gemini")
	require.NoError(t, err)
	inst.SetBackend(&handoffRealPlanBackend{backend})
	inst.Program = tmux.ProgramCodex
	inst.SetTmuxSession(tmux.NewTmuxSession(inst.Title, tmux.ProgramCodex))
	inst.ReconcileAccountHandoffSnapshot("work", tmux.ProgramCodex, false, nil)
	inst.ClearLimitReached()
	gw, err := sessiongit.NewGitWorktreeFromStorage(inst.Path, inst.Path, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.SetGitWorktreeForTest(gw)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramGemini), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(bin, tmux.ProgramCodex), []byte("#!/bin/sh\nexit 0\n"), 0o700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	// Precondition: at request time claude resolves to gemini (NOT the running
	// codex), so the unlocked no-op guard permits and reaches admission.
	effective, err := session.HandoffEffectiveAgentForPath(inst.Path, tmux.ProgramClaude)
	require.NoError(t, err)
	require.Equal(t, tmux.ProgramGemini, effective,
		"precondition: program_overrides.claude initially resolves to gemini")
	require.Equal(t, tmux.ProgramCodex, inst.CurrentAgentName(),
		"precondition: the pane runs codex")

	// Pause the swap after its unlocked precheck, inside the config-apply fence
	// window but before the fenced admission. This is the race window the
	// request-time resolution cannot cover: a rewrite of program_overrides here
	// is invisible to the unlocked check that already passed.
	precheckDone := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releasePrecheck := func() { releaseOnce.Do(func() { close(release) }) }
	m.accountSwapAfterManualPrecheckForTest = func() {
		close(precheckDone)
		<-release
	}
	t.Cleanup(func() {
		releasePrecheck()
		m.accountSwapAfterManualPrecheckForTest = nil
	})

	handoffDone := make(chan error, 1)
	go func() {
		_, err := m.HandoffSession(HandoffSessionRequest{
			Title: inst.Title, RepoID: repo, To: tmux.ProgramClaude, Account: "work",
		})
		handoffDone <- err
	}()
	select {
	case <-precheckDone:
	case <-time.After(5 * time.Second):
		t.Fatal("manual handoff did not reach the precheck-to-admission window")
	}
	// Flip claude to resolve to the running codex WHILE the swap sits in the
	// fenced window. The request-time check saw gemini; the frozen admission now
	// sees codex — the running identity under the same account.
	_, err = config.SetProjectConfigValue(project.ID, "program_overrides.claude", "codex")
	require.NoError(t, err)
	releasePrecheck()
	select {
	case err := <-handoffDone:
		require.ErrorContains(t, err, "already uses",
			"a same-account request whose alias resolves to the running identity at fenced admission is the destructive no-op this change refuses")
		require.False(t, isMutationCommitted(err), "the no-op refusal runs before any identity is committed")
	case <-time.After(10 * time.Second):
		t.Fatal("manual handoff did not finish")
	}
	_, respawns, prompts := backend.snapshot()
	require.Zero(t, respawns, "a refused no-op must not respawn the pane")
	require.Empty(t, prompts, "a refused no-op must not re-deliver the prompt")
	require.Nil(t, inst.ToInstanceData().PendingAccountSwap, "a refused no-op must not record a pending account swap")
	require.Empty(t, inst.Tabs[0].Handoffs, "a refused no-op must not append a handoff to the ledger")
}
