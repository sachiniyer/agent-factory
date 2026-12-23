package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestCheckAgentPrograms_MissingDefaultNamesInstalledAgents pins #6427: with
// only codex installed, `af doctor --setup` says codex was found and how to make
// it the default, instead of only that claude is missing. It writes nothing.
func TestCheckAgentPrograms_MissingDefaultNamesInstalledAgents(t *testing.T) {
	chdir(t, t.TempDir()) // outside a repo: a bare name is checked from here
	bin := t.TempDir()
	writeExecutable(t, bin, tmux.ProgramCodex, "#!/bin/sh\nexit 0\n")
	git, err := exec.LookPath("git") // the repo probe needs it
	require.NoError(t, err)
	require.NoError(t, os.Symlink(git, filepath.Join(bin, "git")))
	t.Setenv("PATH", bin)

	cfg := &config.Config{DefaultProgram: tmux.ProgramClaude}
	rep := &Report{}
	checkAgentPrograms(cfg, rep)

	findings := findByCheck(rep, "agent-program")
	require.Len(t, findings, 1, "%+v", findings)
	detail := findings[0].Detail
	require.Contains(t, detail, "Claude Code is not installed or not on PATH")
	require.Contains(t, detail, "Installed: codex.")
	require.Contains(t, detail, "af config set default_program codex")
	require.Equal(t, tmux.ProgramClaude, cfg.DefaultProgram, "the doctor suggests; it does not switch")
	require.False(t, strings.Contains(detail, "Installed: claude"))
}
