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

	"github.com/sachiniyer/agent-factory/session/git"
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
			saved, why, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), saveDir)
			require.NoError(t, err)
			require.Empty(t, saved, "installed, not saved")
			require.Empty(t, why)
			got, err := os.ReadFile(filepath.Join(rt.store, rt.rel))
			require.NoError(t, err)
			require.Equal(t, "turn 1\nturn 2 in the sandbox\n", string(got))
			require.NoDirExists(t, saveDir)
			want := []string{rt.rel}
			if agent == tmux.ProgramClaude {
				want = append(want, filepath.Join(strings.TrimSuffix(rt.rel, ".jsonl"), "tool-results", "r1.txt"))
			}
			// The review's second scratch case: the replace left its .bak.
			require.ElementsMatch(t, want, storeFiles(t, rt.store), "the store holds nothing extra")
		})
	}
}

// A local transcript that is not an older copy of the incoming one — longer,
// or different — is left as it is, and the sandbox's conversation is saved in
// a directory of its own below the named one (0700), with that reason. A
// second move back saves beside the first, which stays untouched.
func TestCarryBackSavesWhatItWillNotReplace(t *testing.T) {
	for name, c := range map[string]struct{ local, why string }{
		"longer":    {"turn 1\nturn 2 in the sandbox\nturn 3 here\n", "is longer than the sandbox's"},
		"different": {"another turn 1\n", "differs from the sandbox's"},
	} {
		local := c.local
		t.Run(name, func(t *testing.T) {
			rt := newRoundTrip(t, tmux.ProgramClaude)
			require.NoError(t, os.WriteFile(filepath.Join(rt.store, rt.rel), []byte(local), 0o600))
			require.NoError(t, os.RemoveAll(filepath.Join(rt.store, strings.TrimSuffix(rt.rel, ".jsonl"))))
			saveDir := filepath.Join(t.TempDir(), "moved-conversations", "id")
			saved, why, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), saveDir)
			require.NoError(t, err)
			require.Equal(t, saveDir, filepath.Dir(saved))
			require.Contains(t, why, c.why)
			got, _ := os.ReadFile(filepath.Join(rt.store, rt.rel))
			require.Equal(t, local, string(got), "the local copy is untouched")
			require.NoDirExists(t, filepath.Join(rt.store, strings.TrimSuffix(rt.rel, ".jsonl")),
				"and nothing is left behind: the per-session files are not copied")
			st, err := os.Stat(saved)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o700), st.Mode().Perm())
			kept, err := os.ReadFile(filepath.Join(saved, rt.rel))
			require.NoError(t, err)
			require.Equal(t, "turn 1\nturn 2 in the sandbox\n", string(kept))

			second := newRoundTrip(t, tmux.ProgramClaude)
			require.NoError(t, os.WriteFile(filepath.Join(second.store, second.rel), []byte(local), 0o600))
			again, _, err := InstallMoveCarryBack(second.archive, second.conv, second.local, ambientCarryRoot(second.store), saveDir)
			require.NoError(t, err, "a second save for the same session succeeds")
			require.NotEqual(t, saved, again)
			still, err := os.ReadFile(filepath.Join(saved, rt.rel))
			require.NoError(t, err)
			require.Equal(t, kept, still, "the first save is untouched")
		})
	}
}

// A failed install is saved with its own reason, not a comparison's: here
// a file stands where claude's per-session directory goes.
func TestCarryBackNamesWhyTheInstallFailed(t *testing.T) {
	rt := newRoundTrip(t, tmux.ProgramClaude)
	require.NoError(t, os.Remove(filepath.Join(rt.store, rt.rel)))
	aux := filepath.Join(rt.store, strings.TrimSuffix(rt.rel, ".jsonl"))
	require.NoError(t, os.RemoveAll(aux))
	require.NoError(t, os.WriteFile(aux, []byte("in the way"), 0o600))
	saved, why, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), filepath.Join(t.TempDir(), "s"))
	require.NoError(t, err)
	require.NotEmpty(t, saved)
	require.Contains(t, why, "installing the conversation here failed")
	require.NoFileExists(t, filepath.Join(rt.store, rt.rel), "no transcript without its files")
}

// #8656 PR 6 review: a session whose conversation af did not record may still
// have one in the sandbox, and a fresh start would delete it with the sandbox.
// Only a confirmed "none" passes; a conversation found refuses, naming it.
func TestNoConversationHere(t *testing.T) {
	store := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", store)
	inst := accountSwapTestInstance("claude")
	repo := initTempGitRepo(t)
	gw, err := git.NewGitWorktreeFromStorage(repo, repo, inst.Title, "main", "", false, true)
	require.NoError(t, err)
	inst.gitWorktree = gw
	require.NoError(t, inst.noConversationHere(), "an empty store is a confirmed none")

	real, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	project := filepath.Join(store, "projects", claudeProjectName(real))
	require.NoError(t, os.MkdirAll(project, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, "unrecorded-1.jsonl"), []byte("x\n"), 0o600))
	err = inst.noConversationHere()
	require.ErrorContains(t, err, "unrecorded-1")
	require.ErrorContains(t, err, "did not record it")

	resp, err := inst.TakeMoveConversation(&MoveSnapshotServer{}, "", "", true)
	require.Error(t, err, "the route refuses the survey too")
	require.Empty(t, resp.ID)
}

func storeFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	require.NoError(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return err
	}))
	return out
}

// #8656 PR 6 review P2: the transcript is the entry at the path this side
// expects, whatever the manifest lists last.
func TestCarryBackTakesTheTranscriptByPath(t *testing.T) {
	id := moveCarryTestID
	tr := "projects/-sandbox-wt/" + id + ".jsonl"
	aux := "projects/-sandbox-wt/" + id + "/subagents/a.jsonl"
	hs := []tar.Header{
		{Name: "files/" + tr, Mode: 0o600, Typeflag: tar.TypeReg},
		{Name: "files/" + aux, Mode: 0o600, Typeflag: tar.TypeReg},
	}
	manifest := gitBlob("t") + " " + tr + "\n" + gitBlob("a") + " " + aux + "\n" // aux last
	store, local := t.TempDir(), t.TempDir()
	saved, _, err := InstallMoveCarryBack(hostileCarryArchive(t, hs, []string{"t", "a"}, manifest),
		AgentConversationData{Agent: tmux.ProgramClaude, ID: id}, local, ambientCarryRoot(store), filepath.Join(t.TempDir(), "s"))
	require.NoError(t, err)
	require.Empty(t, saved)
	real, err := filepath.EvalSymlinks(local)
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(store, "projects", claudeProjectName(real), id+".jsonl"))
	require.NoError(t, err)
	require.Equal(t, "t", string(got))

	t.Run("codex: exactly one rollout", func(t *testing.T) {
		r := func(day string) string {
			return "sessions/2026/12/" + day + "/rollout-2026-12-" + day + "T01-02-03-" + id + ".jsonl"
		}
		hs := []tar.Header{{Name: "files/" + r("22"), Mode: 0o600, Typeflag: tar.TypeReg}, {Name: "files/" + r("23"), Mode: 0o600, Typeflag: tar.TypeReg}}
		_, _, err := InstallMoveCarryBack(hostileCarryArchive(t, hs, []string{"x", "y"}, ""),
			AgentConversationData{Agent: tmux.ProgramCodex, ID: id}, t.TempDir(), ambientCarryRoot(t.TempDir()), filepath.Join(t.TempDir(), "s"))
		require.ErrorContains(t, err, "more than one transcript")
	})
}

// #8656 PR 6 review P3 2: a codex rollout for the id already in the local store
// under another date is a conflict — saved, not a second copy beside it.
func TestCarryBackSavesACodexRolloutStoredElsewhere(t *testing.T) {
	rt := newRoundTrip(t, tmux.ProgramCodex)
	other := filepath.Join(rt.store, "sessions/2026/12/22", "rollout-2026-12-22T09-09-09-"+moveCarryTestID+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o700))
	require.NoError(t, os.Rename(filepath.Join(rt.store, rt.rel), other))
	saved, why, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), filepath.Join(t.TempDir(), "s"))
	require.NoError(t, err)
	require.NotEmpty(t, saved)
	require.Contains(t, why, "already holds this conversation at "+other)
	require.NoFileExists(t, filepath.Join(rt.store, rt.rel), "no second rollout")
}

// hostileCarryArchive writes an archive in the carry's format whose files and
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
// absolute path, "..", a link, a device, a duplicate, a missing transcript or
// a per-session file named like one — is refused, and nothing is installed or
// saved.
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
		// The review's scratch case: a per-session file named like the
		// transcript, listed last, was taken as the transcript.
		"a transcript-like per-session file": func() ([]tar.Header, []string, string) {
			return ok(tr, "projects/-sandbox-wt/"+id+"/x"+id+".jsonl")
		},
		"no transcript": func() ([]tar.Header, []string, string) { return ok("projects/-sandbox-wt/" + id + "/r1.txt") },
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			store, local := t.TempDir(), t.TempDir()
			hs, bodies, manifest := build()
			saveDir := filepath.Join(t.TempDir(), "saved")
			_, _, err := InstallMoveCarryBack(hostileCarryArchive(t, hs, bodies, manifest),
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
		_, _, err := InstallMoveCarryBack(hostileCarryArchive(t, hs, bodies, manifest),
			AgentConversationData{Agent: tmux.ProgramClaude, ID: id}, t.TempDir(), ambientCarryRoot(t.TempDir()), filepath.Join(t.TempDir(), "s"))
		require.ErrorContains(t, err, "bounds")
	})
}

// Staged files are written 0600, whatever mode the archive claims.
func TestCarryBackWritesPrivateFiles(t *testing.T) {
	rt := newRoundTrip(t, tmux.ProgramCodex)
	_, _, err := InstallMoveCarryBack(rt.archive, rt.conv, rt.local, ambientCarryRoot(rt.store), filepath.Join(t.TempDir(), "s"))
	require.NoError(t, err)
	st, err := os.Stat(filepath.Join(rt.store, rt.rel))
	require.NoError(t, err)
	require.Zero(t, st.Mode().Perm()&0o077)
}
