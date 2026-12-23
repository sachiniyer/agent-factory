package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// writerLockFixture is a codex home whose thread-writer-locks directory holds
// the lock file of carryTestID, as a codex writer leaves it (#6774).
func writerLockFixture(t *testing.T) (home, lockPath string) {
	t.Helper()
	home = t.TempDir()
	dir := filepath.Join(home, codexWriterLockDir)
	require.NoError(t, os.Mkdir(dir, 0o700))
	lockPath = filepath.Join(dir, carryTestID+".lock")
	require.NoError(t, os.WriteFile(lockPath, nil, 0o600))
	return home, lockPath
}

// holdWriterLock takes the lock the way codex's writer does — its own open
// file description, a non-blocking flock — and keeps it until the test ends.
func holdWriterLock(t *testing.T, path string, how int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	require.NoError(t, unix.Flock(int(f.Fd()), how|unix.LOCK_NB))
}

// dirListing is every name under dir, to prove the probe created nothing.
func dirListing(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, _ os.DirEntry, err error) error {
		names = append(names, path)
		return err
	}))
	return names
}

func TestProbeCodexWriterLockAnswers(t *testing.T) {
	t.Run("held exclusively, as codex's writer holds it", func(t *testing.T) {
		home, lock := writerLockFixture(t)
		holdWriterLock(t, lock, unix.LOCK_EX)
		got := probeCodexWriterLock(home, carryTestID)
		require.Equal(t, OrphanTurnHeld, got.State, got.Reason)
		require.Contains(t, got.Reason, lock)
	})
	t.Run("held shared still counts", func(t *testing.T) {
		home, lock := writerLockFixture(t)
		holdWriterLock(t, lock, unix.LOCK_SH)
		require.Equal(t, OrphanTurnHeld, probeCodexWriterLock(home, carryTestID).State)
	})
	t.Run("a lock file nobody holds is free", func(t *testing.T) {
		home, _ := writerLockFixture(t)
		got := probeCodexWriterLock(home, carryTestID)
		require.Equal(t, OrphanTurnFree, got.State, got.Reason)
	})
	t.Run("no lock file in the directory is free", func(t *testing.T) {
		home, lock := writerLockFixture(t)
		require.NoError(t, os.Remove(lock))
		got := probeCodexWriterLock(home, carryTestID)
		require.Equal(t, OrphanTurnFree, got.State, got.Reason)
	})
	t.Run("another thread's held lock is not this one's", func(t *testing.T) {
		home, _ := writerLockFixture(t)
		other := filepath.Join(home, codexWriterLockDir, carryOtherThreadID+".lock")
		require.NoError(t, os.WriteFile(other, nil, 0o600))
		holdWriterLock(t, other, unix.LOCK_EX)
		require.Equal(t, OrphanTurnFree, probeCodexWriterLock(home, carryTestID).State)
	})
}

// A missing or different layout is never read as free: af says it could not
// establish the answer, and why.
func TestProbeCodexWriterLockUnestablished(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) (home, id string)
	}{
		{"no outgoing home", func(t *testing.T) (string, string) { return "", carryTestID }},
		{"an id that is not a thread id", func(t *testing.T) (string, string) {
			home, _ := writerLockFixture(t)
			return home, "../" + carryTestID
		}},
		{"a codex without the lock directory", func(t *testing.T) (string, string) {
			return t.TempDir(), carryTestID
		}},
		{"the lock directory is a file", func(t *testing.T) (string, string) {
			home := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(home, codexWriterLockDir), nil, 0o600))
			return home, carryTestID
		}},
		{"the lock directory is a symlink", func(t *testing.T) (string, string) {
			realHome, _ := writerLockFixture(t)
			home := t.TempDir()
			require.NoError(t, os.Symlink(filepath.Join(realHome, codexWriterLockDir), filepath.Join(home, codexWriterLockDir)))
			return home, carryTestID
		}},
		{"the lock file is a symlink", func(t *testing.T) (string, string) {
			home, lock := writerLockFixture(t)
			require.NoError(t, os.Remove(lock))
			require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), lock))
			return home, carryTestID
		}},
		{"the lock file is a directory", func(t *testing.T) (string, string) {
			home, lock := writerLockFixture(t)
			require.NoError(t, os.Remove(lock))
			require.NoError(t, os.Mkdir(lock, 0o700))
			return home, carryTestID
		}},
		{"the lock file is a fifo, which must not block the probe", func(t *testing.T) (string, string) {
			home, lock := writerLockFixture(t)
			require.NoError(t, os.Remove(lock))
			require.NoError(t, unix.Mkfifo(lock, 0o600))
			return home, carryTestID
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, id := tc.setup(t)
			done := make(chan OrphanTurnCheck, 1)
			go func() { done <- probeCodexWriterLock(home, id) }()
			select {
			case got := <-done:
				require.Equal(t, OrphanTurnUnestablished, got.State, got.Reason)
				require.NotEmpty(t, got.Reason)
			case <-time.After(5 * time.Second):
				t.Fatal("the probe blocked")
			}
		})
	}
}

// The probe is read-only: it creates no directory or lock file, leaves an
// existing file in place, and does not take a held lock away from its holder.
func TestProbeCodexWriterLockChangesNothing(t *testing.T) {
	bare := t.TempDir()
	probeCodexWriterLock(bare, carryTestID)
	require.Equal(t, []string{bare}, dirListing(t, bare), "a missing layout must stay missing")

	home, lock := writerLockFixture(t)
	require.NoError(t, os.Remove(lock))
	probeCodexWriterLock(home, carryTestID)
	require.NoFileExists(t, lock, "the probe must not create the lock file")

	home, lock = writerLockFixture(t)
	require.NoError(t, os.WriteFile(lock, []byte("kept"), 0o600))
	before := dirListing(t, home)
	require.Equal(t, OrphanTurnFree, probeCodexWriterLock(home, carryTestID).State)
	require.Equal(t, before, dirListing(t, home))
	content, err := os.ReadFile(lock)
	require.NoError(t, err)
	require.Equal(t, "kept", string(content), "the probe must not truncate the lock file")

	holdWriterLock(t, lock, unix.LOCK_EX)
	require.Equal(t, OrphanTurnHeld, probeCodexWriterLock(home, carryTestID).State)
	require.Equal(t, OrphanTurnHeld, probeCodexWriterLock(home, carryTestID).State,
		"the holder still holds the lock after a probe")
}

// AccountSwapOrphanTurn probes the outgoing home of the carry the swap plan
// recorded — the source account's, never the target's.
func TestAccountSwapOrphanTurnProbesTheOutgoingHome(t *testing.T) {
	carryAmbientProviderHomes(t)
	inst, target := carrySwapInstance(t, tmux.ProgramCodex)
	source := registerAccount(t, tmux.ProgramCodex, "old")
	inst.Account, inst.accountAutoSelected = "old", true
	recordOutgoingConversation(t, inst, tmux.ProgramCodex, carryTestID)
	writeCarryFile(t, source, codexRolloutRel(carryTestID), codexRollout(inst.GetWorktreePath()))
	require.NoError(t, inst.ValidateAccountSwap("work"))
	require.NotNil(t, inst.accountSwapLaunch.carry, "fallback %q", inst.accountSwapLaunch.carryFallback)

	require.Equal(t, OrphanTurnUnestablished, inst.AccountSwapOrphanTurn().State,
		"a source home without the lock directory cannot be established")

	sourceLock := writeCarryFile(t, source, filepath.Join(codexWriterLockDir, carryTestID+".lock"), "")
	targetLock := writeCarryFile(t, target, filepath.Join(codexWriterLockDir, carryTestID+".lock"), "")
	holdWriterLock(t, targetLock, unix.LOCK_EX)
	require.Equal(t, OrphanTurnFree, inst.AccountSwapOrphanTurn().State,
		"a lock in the target home says nothing about the outgoing turn")

	holdWriterLock(t, sourceLock, unix.LOCK_EX)
	got := inst.AccountSwapOrphanTurn()
	require.Equal(t, OrphanTurnHeld, got.State, got.Reason)
}

func TestAccountSwapOrphanTurnWithoutACodexCarry(t *testing.T) {
	require.Equal(t, OrphanTurnUnestablished, (&Instance{}).AccountSwapOrphanTurn().State,
		"no plan carries nothing")
	claude := &Instance{accountSwapLaunch: &accountSwapLaunchPlan{
		carry: &conversationCarry{agent: tmux.ProgramClaude, id: carryTestID, srcHome: t.TempDir()},
	}}
	got := claude.AccountSwapOrphanTurn()
	require.Equal(t, OrphanTurnUnestablished, got.State)
	require.Contains(t, got.Reason, "claude")
}
