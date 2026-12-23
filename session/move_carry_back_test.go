package session

import (
	"archive/tar"
	"crypto/sha1" //nolint:gosec // git's blob id
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// roundTrip is a conversation that lives in a local store for the worktree
// local, travels to a sandbox with the move there (PR 3's CarryConversation),
// grows there, and is archived back by the sandbox's agent-server (the same
// MoveCarry.stage).
type roundTrip struct {
	store, local, rel string
	conv              AgentConversationData
	archive           string
}

func newRoundTrip(t *testing.T, agent string) *roundTrip {
	t.Helper()
	rt := &roundTrip{store: t.TempDir(), local: t.TempDir(), conv: AgentConversationData{Agent: agent, ID: moveCarryTestID}}
	real, err := filepath.EvalSymlinks(rt.local)
	require.NoError(t, err)
	if agent == tmux.ProgramClaude {
		rt.rel = filepath.Join("projects", claudeProjectName(real), moveCarryTestID+".jsonl")
	} else {
		rt.rel = filepath.Join("sessions/2026/12/23", "rollout-2026-12-23T01-02-03-"+moveCarryTestID+".jsonl")
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(rt.store, rt.rel)), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(rt.store, rt.rel), []byte("turn 1\n"), 0o600))
	c := &conversationCarry{agent: agent, id: moveCarryTestID, srcRoot: ambientCarryRoot(rt.store), transcript: rt.rel}
	if agent == tmux.ProgramClaude {
		c.aux = strings.TrimSuffix(rt.rel, ".jsonl")
		require.NoError(t, os.MkdirAll(filepath.Join(rt.store, c.aux, "tool-results"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(rt.store, c.aux, "tool-results", "r1.txt"), []byte("result"), 0o600))
	}

	// There: the move to the sandbox carries it into the account scope.
	sessionDir := t.TempDir()
	wt := filepath.Join(sessionDir, moveWorktreeSubdir)
	require.NoError(t, os.MkdirAll(wt, 0o755))
	sb := &MoveSandbox{shell: &seedRecordingShell{}, worktree: wt, accountScoped: true}
	_, err = sb.CarryConversation(&MoveCarry{c: c, conv: rt.conv}, t.TempDir())
	require.NoError(t, err)
	sandboxStore := filepath.Join(sessionDir, sshAccountSubdir)
	sandboxRel := rt.rel
	if agent == tmux.ProgramClaude {
		realWT, err := filepath.EvalSymlinks(wt)
		require.NoError(t, err)
		sandboxRel = filepath.Join("projects", claudeProjectName(realWT), moveCarryTestID+".jsonl")
	}
	// The agent goes on in the sandbox.
	f, err := os.OpenFile(filepath.Join(sandboxStore, sandboxRel), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, _ = f.WriteString("turn 2 in the sandbox\n")
	require.NoError(t, f.Close())

	// And back: the sandbox's agent-server archives it.
	back := &conversationCarry{agent: agent, id: moveCarryTestID, srcRoot: ambientCarryRoot(sandboxStore), transcript: sandboxRel}
	if agent == tmux.ProgramClaude {
		back.aux = strings.TrimSuffix(sandboxRel, ".jsonl")
	}
	rt.archive, err = (&MoveCarry{c: back, conv: rt.conv}).stage(t.TempDir(), func(rel string) string { return rel })
	require.NoError(t, err)
	return rt
}

// #8656 PR 6 (review point 1): the round trip — local, sandbox, local — is the
// common case, and the worktree comes back to the same path, so this machine
// still holds the older copy in the same place. An exact byte prefix of the
// incoming transcript is replaced by it, for claude and codex alike.
func TestCarryBackRoundTrip(t *testing.T) {
	for _, agent := range []string{tmux.ProgramClaude, tmux.ProgramCodex} {
		t.Run(agent, func(t *testing.T) {
			rt := newRoundTrip(t, agent)
			saveDir := filepath.Join(t.TempDir(), "saved")
			saved, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), saveDir)
			require.NoError(t, err)
			require.Empty(t, saved, "installed, not saved")
			got, err := os.ReadFile(filepath.Join(rt.store, rt.rel))
			require.NoError(t, err)
			require.Equal(t, "turn 1\nturn 2 in the sandbox\n", string(got))
			require.NoDirExists(t, saveDir)
			if agent == tmux.ProgramClaude {
				require.FileExists(t, filepath.Join(rt.store, strings.TrimSuffix(rt.rel, ".jsonl"), "tool-results", "r1.txt"))
			}
		})
	}
}

// A local transcript that is not an older copy of the incoming one — longer,
// or different — is left as it is, and the sandbox's conversation is saved in
// the named directory (0700) instead.
func TestCarryBackSavesWhatItWillNotReplace(t *testing.T) {
	for name, local := range map[string]string{"longer": "turn 1\nturn 2 in the sandbox\nturn 3 here\n", "different": "another turn 1\n"} {
		t.Run(name, func(t *testing.T) {
			rt := newRoundTrip(t, tmux.ProgramClaude)
			require.NoError(t, os.WriteFile(filepath.Join(rt.store, rt.rel), []byte(local), 0o600))
			saveDir := filepath.Join(t.TempDir(), "moved-conversations", "id")
			saved, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), saveDir)
			require.NoError(t, err)
			require.Equal(t, saveDir, saved)
			got, _ := os.ReadFile(filepath.Join(rt.store, rt.rel))
			require.Equal(t, local, string(got), "the local copy is untouched")
			st, err := os.Stat(saveDir)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o700), st.Mode().Perm())
			kept, err := os.ReadFile(filepath.Join(saveDir, rt.rel))
			require.NoError(t, err)
			require.Equal(t, "turn 1\nturn 2 in the sandbox\n", string(kept))
		})
	}
}

// hostileArchive writes an archive in the carry's format whose files and
// manifest the test chooses.
func hostileCarryArchive(t *testing.T, entries []tar.Header, bodies []string, manifest string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "carry.tar")
	f, err := os.Create(p)
	require.NoError(t, err)
	tw := tar.NewWriter(f)
	for i, h := range entries {
		h.Size = int64(len(bodies[i]))
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		require.NoError(t, tw.WriteHeader(&h))
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(bodies[i]))
		}
	}
	if manifest != "" {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "manifest", Mode: 0o600, Size: int64(len(manifest)), Typeflag: tar.TypeReg}))
		_, _ = tw.Write([]byte(manifest))
	}
	require.NoError(t, tw.Close())
	require.NoError(t, f.Close())
	return p
}

func gitBlob(body string) string {
	h := sha1.New() //nolint:gosec // git's blob id
	fmt.Fprintf(h, "blob %d\x00%s", len(body), body)
	return hex.EncodeToString(h.Sum(nil))
}

// #8656 PR 6 (review point 2): the sandbox does not choose paths in the
// user's store. Every name is mapped to one this side builds from the row's
// own agent and id; anything else — settings, hooks, another conversation, an
// absolute path, "..", a link, a device, a duplicate, a lying manifest — is
// refused, and nothing is installed or saved.
func TestCarryBackRefusesAHostileArchive(t *testing.T) {
	id := moveCarryTestID
	tr := "projects/-sandbox-wt/" + id + ".jsonl"
	reg := func(name string) tar.Header { return tar.Header{Name: name, Mode: 0o600, Typeflag: tar.TypeReg} }
	ok := func(names ...string) (hs []tar.Header, bodies []string, manifest string) {
		for _, n := range names {
			hs = append(hs, reg("files/"+n))
			bodies = append(bodies, "x")
		}
		for _, n := range names {
			manifest += gitBlob("x") + " " + n + "\n"
		}
		return
	}
	cases := map[string]func() ([]tar.Header, []string, string){
		"settings":             func() ([]tar.Header, []string, string) { return ok("settings.json", tr) },
		"hooks":                func() ([]tar.Header, []string, string) { return ok("hooks/pre.sh", tr) },
		"another conversation": func() ([]tar.Header, []string, string) { return ok("projects/-sandbox-wt/other.jsonl", tr) },
		"absolute":             func() ([]tar.Header, []string, string) { return ok("/etc/cron.d/x", tr) },
		"dot-dot":              func() ([]tar.Header, []string, string) { return ok("projects/-sandbox-wt/"+id+"/../../../.bashrc", tr) },
		"symlink": func() ([]tar.Header, []string, string) {
			hs, b, m := ok(tr)
			return append([]tar.Header{{Name: "files/projects/-sandbox-wt/" + id + "/l", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}}, hs...), append([]string{""}, b...), m
		},
		"device": func() ([]tar.Header, []string, string) {
			hs, b, m := ok(tr)
			return append([]tar.Header{{Name: "files/projects/-sandbox-wt/" + id + "/d", Typeflag: tar.TypeChar}}, hs...), append([]string{""}, b...), m
		},
		"duplicate": func() ([]tar.Header, []string, string) { return ok(tr, tr) },
		"lying manifest": func() ([]tar.Header, []string, string) {
			hs, b, _ := ok(tr)
			return hs, b, gitBlob("y") + " " + tr + "\n"
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			store, local := t.TempDir(), t.TempDir()
			hs, bodies, manifest := build()
			saveDir := filepath.Join(t.TempDir(), "saved")
			_, err := InstallMoveCarryBack(hostileCarryArchive(t, hs, bodies, manifest),
				AgentConversationData{Agent: tmux.ProgramClaude, ID: id}, local, ambientCarryRoot(store), saveDir)
			require.Error(t, err)
			left, _ := os.ReadDir(store)
			require.Empty(t, left, "nothing is installed")
			require.NoDirExists(t, saveDir, "nor saved")
		})
	}

	t.Run("too many entries", func(t *testing.T) {
		var names []string
		for i := 0; i <= carryBackMaxEntries; i++ {
			names = append(names, fmt.Sprintf("projects/-sandbox-wt/%s/f%d", id, i))
		}
		hs, bodies, manifest := ok(append(names, tr)...)
		_, err := InstallMoveCarryBack(hostileCarryArchive(t, hs, bodies, manifest),
			AgentConversationData{Agent: tmux.ProgramClaude, ID: id}, t.TempDir(), ambientCarryRoot(t.TempDir()), filepath.Join(t.TempDir(), "s"))
		require.ErrorContains(t, err, "bounds")
	})
}

// Staged files are written 0600, whatever mode the archive claims.
func TestCarryBackWritesPrivateFiles(t *testing.T) {
	rt := newRoundTrip(t, tmux.ProgramCodex)
	_, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), filepath.Join(t.TempDir(), "s"))
	require.NoError(t, err)
	st, err := os.Stat(filepath.Join(rt.store, rt.rel))
	require.NoError(t, err)
	require.Zero(t, st.Mode().Perm()&0o077)
}
