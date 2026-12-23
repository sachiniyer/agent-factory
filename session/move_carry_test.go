package session

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/require"
)

const moveCarryTestID = "0b6f3c9e-6d2a-4c1e-9f7a-2b8d5e4a1c3f"

// carryFixture is a local claude store holding one conversation, and a sandbox
// session dir with a worktree, both on this machine.
type carryFixture struct {
	src, sessionDir, worktree, program string
	carry                              *MoveCarry
	recorder                           *seedRecordingShell
}

func newCarryFixture(t *testing.T, agent string) carryFixture {
	t.Helper()
	f := carryFixture{src: t.TempDir(), sessionDir: t.TempDir(), recorder: &seedRecordingShell{}}
	f.worktree = filepath.Join(f.sessionDir, moveWorktreeSubdir)
	require.NoError(t, os.MkdirAll(f.worktree, 0o755))
	c := &conversationCarry{agent: agent, id: moveCarryTestID, srcRoot: ambientCarryRoot(f.src)}
	if agent == tmux.ProgramClaude {
		c.transcript = "projects/-local-wt/" + moveCarryTestID + ".jsonl"
		c.aux = "projects/-local-wt/" + moveCarryTestID
		require.NoError(t, os.MkdirAll(filepath.Join(f.src, c.aux, "tool-results"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(f.src, c.aux, "tool-results", "r1.txt"), []byte("a tool result"), 0o600))
	} else {
		c.transcript = "sessions/2026/12/23/rollout-2026-12-23T01-02-03-" + moveCarryTestID + ".jsonl"
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(f.src, c.transcript)), 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(f.src, c.transcript), []byte(`{"secret":"the conversation itself"}`+"\n"), 0o600))
	f.carry = &MoveCarry{c: c, conv: AgentConversationData{Agent: agent, ID: moveCarryTestID}}
	return f
}

func (f carryFixture) sandbox(scoped bool) *MoveSandbox {
	return &MoveSandbox{shell: f.recorder, worktree: f.worktree, accountScoped: scoped, program: f.program}
}

// #8656 PR 3: a claude conversation lands in the sandbox's store under the
// project of the sandbox worktree's own path, with its per-session files, and
// only after each file is proven identical there; the conversation itself never
// appears in a script, only on stdin.
func TestCarryConversationInstallsAVerifiedCopy(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", store)
	f := newCarryFixture(t, tmux.ProgramClaude)

	conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
	require.NoError(t, err)
	require.Equal(t, moveCarryTestID, conv.ID)

	real, err := filepath.EvalSymlinks(f.worktree)
	require.NoError(t, err)
	project := filepath.Join(store, "projects", claudeProjectName(real))
	got, err := os.ReadFile(filepath.Join(project, moveCarryTestID+".jsonl"))
	require.NoError(t, err)
	require.Contains(t, string(got), "the conversation itself")
	require.FileExists(t, filepath.Join(project, moveCarryTestID, "tool-results", "r1.txt"))
	require.NoDirExists(t, filepath.Join(store, ".af-move-carry"), "the scratch directory is removed")
	for _, s := range f.recorder.scripts {
		require.NotContains(t, s, "the conversation itself", "the conversation travels on stdin only")
	}
}

// #8656 PR 3: a scoped session's agent reads the account scope under the
// session dir, so a codex rollout lands there, at the same relative path.
func TestCarryConversationIntoTheAccountScope(t *testing.T) {
	f := newCarryFixture(t, tmux.ProgramCodex)
	_, err := f.sandbox(true).CarryConversation(f.carry, t.TempDir())
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(f.sessionDir, sshAccountSubdir, f.carry.c.transcript))
}

// #8656 PR 3: a file that does not arrive identical installs nothing — never
// half a conversation — and the error says the copy failed.
func TestCarryConversationThatDiffersInstallsNothing(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", store)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\necho 0000000000000000000000000000000000000000\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := newCarryFixture(t, tmux.ProgramClaude)

	_, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
	require.ErrorContains(t, err, "differs on arrival")
	entries, rerr := os.ReadDir(store)
	require.NoError(t, rerr)
	require.Empty(t, entries, "nothing is installed and the scratch directory is gone")
}

// #8656 PR 3: only the carried conversation is pinned on the destination's
// agent tab, so the launch resumes it; an agent whose conversation af cannot
// carry gets a stated fresh start instead of a plan.
func TestMoveConversationPinAndUnsupportedAgent(t *testing.T) {
	src := InstanceData{Program: "claude", Tabs: []TabData{{ID: "agent", Kind: TabKindAgent}, {ID: "docs", Kind: TabKindWeb, URL: "https://example.com"}}}
	d := MoveDestinationData(src, nil, &MoveRecord{})
	require.Nil(t, d.AgentConversation, "fresh unless a carry was proven")
	conv := AgentConversationData{Agent: tmux.ProgramClaude, ID: moveCarryTestID}
	d = WithMoveConversation(d, conv)
	require.Equal(t, conv, *d.AgentConversation)
	require.Equal(t, conv, *d.Tabs[0].Conversation)
	require.Nil(t, d.Tabs[1].Conversation)

	inst, err := NewInstance(InstanceOptions{Title: "g", Path: t.TempDir(), Program: "gemini"})
	require.NoError(t, err)
	carry, reason := inst.PlanMoveCarry()
	require.Nil(t, carry)
	require.Contains(t, reason, "cannot be carried")
}

// #8656 PR 3 review: a store that already holds a different file at a carried
// path — the transcript or any per-session file — refuses the whole carry
// before anything is installed; an identical file is left as it is.
func TestCarryConversationNeverOverwrites(t *testing.T) {
	for name, rel := range map[string]string{"transcript": moveCarryTestID + ".jsonl", "aux": moveCarryTestID + "/tool-results/r1.txt"} {
		t.Run(name, func(t *testing.T) {
			store := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", store)
			f := newCarryFixture(t, tmux.ProgramClaude)
			real, err := filepath.EvalSymlinks(f.worktree)
			require.NoError(t, err)
			project := filepath.Join(store, "projects", claudeProjectName(real))
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(project, rel)), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(project, rel), []byte("another conversation"), 0o600))

			_, err = f.sandbox(false).CarryConversation(f.carry, t.TempDir())
			require.ErrorContains(t, err, "already holds a different")
			got, rerr := os.ReadFile(filepath.Join(project, rel))
			require.NoError(t, rerr)
			require.Equal(t, "another conversation", string(got), "nothing is overwritten")
			if name == "aux" {
				require.NoFileExists(t, filepath.Join(project, moveCarryTestID+".jsonl"), "nothing is installed")
			}
		})
	}
}

// #8656 PR 3 review: the install script's text is fixed — paths travel in the
// archive's manifest — so a long conversation with thousands of per-session
// files carries like a short one, and no argument grows with it.
func TestCarryConversationWithManyFiles(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", store)
	f := newCarryFixture(t, tmux.ProgramClaude)
	dir := filepath.Join(f.src, f.carry.c.aux, "subagents")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for n := range 2000 {
		require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("agent %04d.jsonl", n)), []byte(fmt.Sprint(n)), 0o600))
	}
	_, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
	require.NoError(t, err)
	real, err := filepath.EvalSymlinks(f.worktree)
	require.NoError(t, err)
	entries, err := os.ReadDir(filepath.Join(store, "projects", claudeProjectName(real), moveCarryTestID, "subagents"))
	require.NoError(t, err)
	require.Len(t, entries, 2000)
	for _, s := range f.recorder.scripts {
		require.Less(t, len(s), 4096, "the script does not grow with the conversation")
	}
}

// #8656 PR 3 review: blob ids are of raw bytes on both sides, so a sandbox git
// config that converts line endings does not refuse a carry of a CRLF file.
func TestCarryConversationKeepsCRLFFiles(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", store)
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(cfg, []byte("[core]\n\tautocrlf = input\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	f := newCarryFixture(t, tmux.ProgramClaude)
	require.NoError(t, os.WriteFile(filepath.Join(f.src, f.carry.c.aux, "file-history.txt"), []byte("line1\r\nline2\r\n"), 0o600))

	_, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
	require.NoError(t, err)
	real, err := filepath.EvalSymlinks(f.worktree)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(store, "projects", claudeProjectName(real), moveCarryTestID, "file-history.txt"))
	require.NoError(t, err)
	require.Equal(t, "line1\r\nline2\r\n", string(got))
}

// #8656: a fresh start resumes nothing, so it clears what an earlier launch
// resumed — the move's verdict reads only a positive statement.
func TestFreshLaunchResumesNothing(t *testing.T) {
	inst, err := NewInstance(InstanceOptions{Title: "f", Path: t.TempDir(), Program: "claude"})
	require.NoError(t, err)
	inst.setLaunchResumed(moveCarryTestID)
	prepareLaunchConversation(inst, "claude", "11111111-2222-4333-8444-555555555555")
	require.Empty(t, inst.LaunchResumedConversation())
}

// carryDestinationStore mirrors the source side's carrySourceHome: the
// destination program's command-local assignments determine the store the
// launched agent reads. This unit-tests the resolution logic directly.
func TestCarryDestinationStore(t *testing.T) {
	workDir := t.TempDir()
	other := t.TempDir()

	for _, tc := range []struct {
		name      string
		program   string
		agent     string
		wantStore string
		wantHome  string
		wantErr   string
	}{
		{name: "empty claude", program: "", agent: tmux.ProgramClaude},
		{name: "empty codex", program: "", agent: tmux.ProgramCodex},
		{name: "bare claude", program: "claude", agent: tmux.ProgramClaude},
		{name: "bare codex", program: "codex", agent: tmux.ProgramCodex},
		{name: "claude CLAUDE_CONFIG_DIR abs", program: "CLAUDE_CONFIG_DIR=" + other + " claude", agent: tmux.ProgramClaude, wantStore: other},
		{name: "claude CLAUDE_CONFIG_DIR rel", program: "CLAUDE_CONFIG_DIR=rel-store claude", agent: tmux.ProgramClaude, wantStore: filepath.Join(workDir, "rel-store")},
		{name: "codex CODEX_HOME abs", program: "CODEX_HOME=" + other + " codex", agent: tmux.ProgramCodex, wantStore: other},
		{name: "env CODEX_HOME abs", program: "env CODEX_HOME=" + other + " codex", agent: tmux.ProgramCodex, wantStore: other},
		{name: "claude HOME abs", program: "HOME=" + other + " claude", agent: tmux.ProgramClaude, wantHome: other},
		{name: "codex HOME abs", program: "HOME=" + other + " codex", agent: tmux.ProgramCodex, wantHome: other},
		{name: "env -i claude", program: "env -i claude", agent: tmux.ProgramClaude, wantErr: "unsets or clears"},
		{name: "env -u CLAUDE_CONFIG_DIR claude", program: "env -u CLAUDE_CONFIG_DIR claude", agent: tmux.ProgramClaude, wantErr: "unsets or clears"},
		{name: "env -u HOME codex", program: "env -u HOME codex", agent: tmux.ProgramCodex, wantErr: "unsets or clears"},
		{name: "non-literal claude", program: "CLAUDE_CONFIG_DIR=$foo claude", agent: tmux.ProgramClaude, wantErr: "could not be resolved"},
		{name: "empty value claude", program: "CLAUDE_CONFIG_DIR= claude", agent: tmux.ProgramClaude, wantErr: "unsets or clears"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, home, err := carryDestinationStore(tc.program, workDir, tc.agent)
			if tc.wantErr != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.wantErr)
				require.Empty(t, store)
				require.Empty(t, home)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantStore, store)
			require.Equal(t, tc.wantHome, home)
		})
	}
}

// A destination program that relocates the provider home via a command-local
// CLAUDE_CONFIG_DIR assignment installs the carried conversation there — not in
// the sandbox user's default store — matching the store the launched agent
// reads. The source side's carrySourceHome already honoured these overrides;
// the destination side now mirrors it.
func TestCarryConversationInstallsInDestinationProgramStore(t *testing.T) {
	t.Run("claude CLAUDE_CONFIG_DIR", func(t *testing.T) {
		store := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // would be the wrong store without the fix
		f := newCarryFixture(t, tmux.ProgramClaude)
		f.program = "CLAUDE_CONFIG_DIR=" + store + " claude"
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		real, err := filepath.EvalSymlinks(f.worktree)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(store, "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
	})
	t.Run("codex CODEX_HOME", func(t *testing.T) {
		store := t.TempDir()
		f := newCarryFixture(t, tmux.ProgramCodex)
		f.program = "CODEX_HOME=" + store + " codex"
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		require.FileExists(t, filepath.Join(store, f.carry.c.transcript))
	})
	t.Run("env CODEX_HOME", func(t *testing.T) {
		store := t.TempDir()
		f := newCarryFixture(t, tmux.ProgramCodex)
		f.program = "env CODEX_HOME=" + store + " codex"
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		require.FileExists(t, filepath.Join(store, f.carry.c.transcript))
	})
	t.Run("claude HOME", func(t *testing.T) {
		home := t.TempDir()
		f := newCarryFixture(t, tmux.ProgramClaude)
		f.program = "HOME=" + home + " claude"
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		real, err := filepath.EvalSymlinks(f.worktree)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(home, ".claude", "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
	})
}

// The operator's remote_env injection is sourced from af-remote.env before
// af-identity.env, matching the launch's ordering, so an injected
// CLAUDE_CONFIG_DIR is honoured when the destination program does not override
// it — and a command-local override still takes precedence.
func TestCarryConversationSourcesRemoteEnvForStore(t *testing.T) {
	t.Run("remote_env CLAUDE_CONFIG_DIR", func(t *testing.T) {
		store := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir()) // would be the wrong store without the fix
		f := newCarryFixture(t, tmux.ProgramClaude)
		require.NoError(t, os.WriteFile(filepath.Join(f.sessionDir, RemoteEnvFileName),
			[]byte("CLAUDE_CONFIG_DIR="+shellQuote(store)+"\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(f.sessionDir, sshIdentityEnvName),
			[]byte("AF_TOKEN_REF="+shellQuote("ref")+"\n"), 0o600))
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		real, err := filepath.EvalSymlinks(f.worktree)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(store, "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
	})
	t.Run("program overrides remote_env", func(t *testing.T) {
		store := t.TempDir()
		remote := t.TempDir()
		f := newCarryFixture(t, tmux.ProgramClaude)
		f.program = "CLAUDE_CONFIG_DIR=" + store + " claude"
		require.NoError(t, os.WriteFile(filepath.Join(f.sessionDir, RemoteEnvFileName),
			[]byte("CLAUDE_CONFIG_DIR="+shellQuote(remote)+"\n"), 0o600))
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		real, err := filepath.EvalSymlinks(f.worktree)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(store, "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
		require.NoFileExists(t, filepath.Join(remote, "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
	})
	// A command-local HOME moves only the $HOME/.claude fallback: the agent
	// still reads a CLAUDE_CONFIG_DIR its environment sets, as the launch's
	// does from af-remote.env.
	t.Run("program HOME under remote_env CLAUDE_CONFIG_DIR", func(t *testing.T) {
		store, home := t.TempDir(), t.TempDir()
		f := newCarryFixture(t, tmux.ProgramClaude)
		f.program = "HOME=" + home + " claude"
		require.NoError(t, os.WriteFile(filepath.Join(f.sessionDir, RemoteEnvFileName),
			[]byte("CLAUDE_CONFIG_DIR="+shellQuote(store)+"\n"), 0o600))
		_, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		real, err := filepath.EvalSymlinks(f.worktree)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(store, "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
		require.NoDirExists(t, filepath.Join(home, ".claude"))
	})
	t.Run("remote_env HOME", func(t *testing.T) {
		home := t.TempDir()
		f := newCarryFixture(t, tmux.ProgramClaude)
		require.NoError(t, os.WriteFile(filepath.Join(f.sessionDir, RemoteEnvFileName),
			[]byte("HOME="+shellQuote(home)+"\n"), 0o600))
		conv, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
		require.NoError(t, err)
		require.Equal(t, moveCarryTestID, conv.ID)
		real, err := filepath.EvalSymlinks(f.worktree)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(home, ".claude", "projects", claudeProjectName(real), moveCarryTestID+".jsonl"))
	})
}

// A destination program whose store af cannot resolve statically (env -i, a
// non-literal assignment) declines the carry rather than installing into a store
// the agent never reads.
func TestCarryConversationDeclinesUnresolvableDestinationProgram(t *testing.T) {
	for name, program := range map[string]string{
		"env -i":      "env -i claude",
		"non-literal": "CLAUDE_CONFIG_DIR=$foo claude",
		"env -u HOME": "env -u HOME claude",
	} {
		t.Run(name, func(t *testing.T) {
			f := newCarryFixture(t, tmux.ProgramClaude)
			f.program = program
			_, err := f.sandbox(false).CarryConversation(f.carry, t.TempDir())
			require.Error(t, err)
			require.Contains(t, err.Error(), "could not be located")
		})
	}
}

// #8765 review: the store follows the command the sandbox's launch runs, which
// is the hook's resolved program — a CLAUDE_CONFIG_DIR set in program_overrides
// included — not the session's bare program.
func TestMoveSandboxProgramIsTheLaunchedCommand(t *testing.T) {
	hb := &HookBackend{remoteAgentBackend: remoteAgentBackend{resolvedProgram: "CLAUDE_CONFIG_DIR=/x claude"}}
	require.Equal(t, "CLAUDE_CONFIG_DIR=/x claude", moveSandboxProgram(hb, "claude"))
	require.Equal(t, "claude", moveSandboxProgram(&HookBackend{}, "claude"), "no resolved command: the spec's")
}
