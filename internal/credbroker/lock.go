package credbroker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/internal/agentaccount"
)

// Claude's refresh lock (#8340 design note §4).
//
// Claude Code 2.1.112 serializes refresh across processes with proper-lockfile
// on its config directory: lock(dir) makes the directory `<realpath(dir)>.lock`
// with mkdir — atomic, so exactly one creator wins — keeps it fresh by touching
// its mtime every 5s, treats one older than 10s as abandoned, and removes it
// with rmdir. Under the lock it re-reads the credential and skips the refresh
// if someone already did it. The 2.1.346 binary's strings show it takes both a
// new lock and this "legacy" one ("OAuth refresh legacy-lock acquire failed",
// "tengu_oauth_refresh_legacy_lock_contended"), so holding the legacy lock
// excludes both generations.
//
// The broker takes the same lock the same way, with one difference that only
// makes it more conservative: it breaks an abandoned lock only once it is
// claudeAbandonedLockAge old — six times claude's own threshold.
const (
	claudeLockTouchEvery   = 2 * time.Second
	claudeAbandonedLockAge = 60 * time.Second
)

// acquireAgentLock takes the agent's own cross-process refresh lock for acct and
// returns its release. held is true when another process holds it: the broker
// stands aside for the tick. Codex has no cross-process refresh lock (0.174's
// guard is an in-process semaphore; its auth.json.lock covers the commit only,
// "network requests never hold it"), so for codex this is a no-op and the
// commit takes codex's flock instead (lockCodexCommit).
func acquireAgentLock(acct Account, now func() time.Time) (release func(), held bool, err error) {
	if acct.Agent != Claude {
		return func() {}, false, nil
	}
	return acquireClaudeLock(acct.Dir, now)
}

func acquireClaudeLock(dir string, now func() time.Time) (func(), bool, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, false, err
	}
	lock := real + ".lock"
	for attempt := 0; attempt < 2; attempt++ {
		err := os.Mkdir(lock, 0o700)
		if err == nil {
			return startLockToucher(lock, now), false, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, false, err
		}
		if agentaccount.Registered(lock) {
			// An account registered under the lock's name: claude and the broker
			// can never take this lock, and reclaiming it would delete the
			// account. Say so instead of removing it.
			return nil, false, fmt.Errorf("%s is a registered claude account, and claude uses that path as %s's refresh lock; af will not remove it, so rename one of the two accounts", filepath.Base(lock), filepath.Base(real))
		}
		info, serr := os.Lstat(lock)
		if errors.Is(serr, fs.ErrNotExist) {
			continue // released between the mkdir and the stat
		}
		if serr != nil {
			return nil, false, serr
		}
		if !info.IsDir() || now().Sub(info.ModTime()) < claudeAbandonedLockAge {
			return nil, true, nil
		}
		// Abandoned: nobody has touched it for a minute. Re-check that it is
		// still the SAME stale lock right before removing it, so a holder that
		// just took it over (fresh mtime) is never removed. rmdir removes only
		// an empty directory, which is all proper-lockfile ever makes.
		again, aerr := os.Lstat(lock)
		if aerr != nil || !again.ModTime().Equal(info.ModTime()) {
			return nil, true, nil
		}
		if rerr := os.Remove(lock); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			return nil, true, nil
		}
	}
	return nil, true, nil
}

// startLockToucher keeps a held lock's mtime fresh, as proper-lockfile's own
// holder does, so no claude judges it abandoned mid-refresh; the returned
// release stops it and removes the lock.
func startLockToucher(lock string, now func() time.Time) func() {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(claudeLockTouchEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				ts := now()
				_ = os.Chtimes(lock, ts, ts)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			wg.Wait()
			_ = os.Remove(lock)
		})
	}
}

// codexCommitLockWait bounds the wait for codex's commit flock. Codex holds it
// only across one compare-and-save — milliseconds — and itself gives up after
// 5s; the broker has already spent the refresh token by the time it commits,
// so it waits longer rather than drop the new one.
const codexCommitLockWait = 30 * time.Second

// lockCodexCommit takes codex's own commit lock for auth.json: an exclusive
// flock on `auth.json.lock` beside the resolved file (0.174 storage_commit.rs:
// resolve_auth_file(...).with_extension("json.lock"), File::try_lock). Holding
// it while the broker compares and writes is codex's persist_tokens protocol,
// so a concurrent codex commit and the broker's never interleave.
func lockCodexCommit(authPath string) (func(), error) {
	resolved := authPath
	if r, err := filepath.EvalSymlinks(authPath); err == nil {
		resolved = r
	}
	lockPath := resolved + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(codexCommitLockWait)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) || time.Now().After(deadline) {
			_ = f.Close()
			if errors.Is(err, unix.EWOULDBLOCK) {
				return nil, errors.New("codex held its auth.json commit lock for longer than af waits")
			}
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
