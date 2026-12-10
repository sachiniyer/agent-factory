package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeTmuxOnPath puts a tmux that answers "no such session" ahead of the real
// one, so admission's existence probe is decided rather than wedged and no test
// here can touch a live tmux server.
func fakeTmuxOnPath(t *testing.T) {
	t.Helper()
	fakeBin := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBin, "tmux"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write fake tmux: %v", err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func newTitleAdmissionManager() *Manager {
	return &Manager{
		cfg:               config.DefaultConfig(),
		instances:         make(map[string]*session.Instance),
		reservedTitles:    make(map[string]struct{}),
		reservedTmuxNames: make(map[string]string),
	}
}

// TestValidateTitleRefusesWhitespaceDerivedCollisionWithLiveSession covers the
// general half of #3732 — two ORDINARY titles that derive one tmux name. The
// record scan already compared derived names for punctuation variants ("a/b" vs
// "a_b"); this pins the whitespace flavour, which is the one that reaches a pair
// whose git branches stay distinct ("a b" -> "a-b", "ab" -> "ab").
func TestValidateTitleRefusesWhitespaceDerivedCollisionWithLiveSession(t *testing.T) {
	fakeTmuxOnPath(t)
	const (
		repoID    = "repo-id"
		existing  = "a b"
		candidate = "ab"
	)
	repoPath := t.TempDir()

	m := newTitleAdmissionManager()
	if got, want := tmux.SanitizedNameForRepo(existing, repoPath), tmux.SanitizedNameForRepo(candidate, repoPath); got != want {
		t.Fatalf("premise gone: %q derives %q, %q derives %q", existing, got, candidate, want)
	}
	m.instances[daemonInstanceKey(repoID, existing)] = &session.Instance{Title: existing}

	err := m.validateTitleAvailableLocked(repoID, repoPath, candidate, "claude", runtimeNamespaceLocalTmux, nil, false)
	if err == nil {
		t.Fatalf("create admitted %q beside live session %q; both derive tmux session %q", candidate, existing, tmux.SanitizedNameForRepo(candidate, repoPath))
	}
	for _, want := range []string{existing, candidate, "tmux"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("collision error %q does not name %q", err, want)
		}
	}
}

func TestTitleAdmissionUsesIdentityRootForLinkedWorktreeNamespace(t *testing.T) {
	m := newTitleAdmissionManager()
	identityRoot := filepath.Join(t.TempDir(), "repo.git")
	workspace := filepath.Join(t.TempDir(), "worktree")
	m.reservedTmuxNames[daemonInstanceKey("repo", tmux.SanitizedNameForRepo("a b", identityRoot))] = "a b"

	err := m.validateTitleAvailableLocked("repo", identityRoot, "ab", "claude", runtimeNamespaceLocalTmux, nil, false, workspace)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a b")
}
