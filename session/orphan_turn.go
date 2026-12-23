package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// OrphanTurnState is what af could establish about whether another process
// still writes the conversation an account swap is about to carry (#6776,
// amendment after #6774).
type OrphanTurnState string

const (
	// OrphanTurnFree: nothing holds the conversation's writer lock.
	OrphanTurnFree OrphanTurnState = "free"
	// OrphanTurnHeld: another process holds it — a turn is still running under
	// the outgoing home, so carrying would fork the conversation.
	OrphanTurnHeld OrphanTurnState = "held"
	// OrphanTurnUnestablished: af cannot tell, and says so rather than claim
	// either answer.
	OrphanTurnUnestablished OrphanTurnState = "unestablished"
)

// OrphanTurnCheck is an OrphanTurnState and the reason for it.
type OrphanTurnCheck struct {
	State  OrphanTurnState
	Reason string
}

// codexWriterLockDir is the directory under CODEX_HOME where Codex keeps one
// lock file per thread, named <thread-id>.lock. A writer opens the file and
// takes an exclusive flock (std File::try_lock) for as long as it holds the
// thread, and removes the file on release when it can (codex-rs
// rollout/src/writer_lock.rs, verified on codex-cli 0.163.0 in #6774).
const codexWriterLockDir = "thread-writer-locks"

func orphanTurnUnestablished(format string, args ...any) OrphanTurnCheck {
	return OrphanTurnCheck{State: OrphanTurnUnestablished, Reason: fmt.Sprintf(format, args...)}
}

// orphanTurnRefusal is require_carry's orphan-turn guard (#6776, amendment
// after #6774): before a Codex conversation is carried, af proves that no
// other process still writes the thread under the outgoing home. A turn that
// runs in Codex's per-home shared daemon outlives af's pane, so carrying it
// would leave two writers of one conversation. When the writer lock is held,
// or af cannot tell, the move is refused (*CarryRequiredError), nothing is
// copied, and the caller sends the session back to its own account and
// conversation. Only a plan made under require_carry is guarded: the limit
// watcher's swaps keep carrying as before. A Claude carry needs no guard: its
// turn runs inside the pane's process tree, which teardown has stopped.
func orphanTurnRefusal(plan *accountSwapLaunchPlan) error {
	carry := plan.carry
	if !plan.requireCarry || carry == nil || carry.committed || carry.agent != tmux.ProgramCodex {
		return nil
	}
	switch check := probeCodexWriterLock(carry.srcHome, carry.id); check.State {
	case OrphanTurnFree:
		return nil
	case OrphanTurnHeld:
		return &CarryRequiredError{Reason: "a turn is still running on it outside af's pane (" + check.Reason + ")"}
	default:
		return &CarryRequiredError{Reason: "af could not establish that nothing else is still writing it (" + check.Reason + ")"}
	}
}

// probeCodexWriterLock asks whether any process holds the writer lock of
// thread id under codexHome. It never blocks, and never creates, truncates or
// removes anything: the lock file is opened read-only without O_CREAT, and the
// probe's own flock is non-blocking and released at once. A layout that is
// missing or not what Codex writes is unestablished, never free.
func probeCodexWriterLock(codexHome, id string) OrphanTurnCheck {
	if codexHome == "" {
		return orphanTurnUnestablished("the outgoing codex home is unknown")
	}
	if !providerConversationIDRE.MatchString(id) {
		return orphanTurnUnestablished("%q is not a codex thread id", id)
	}
	dir := filepath.Join(codexHome, codexWriterLockDir)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return orphanTurnUnestablished("%s does not exist; this codex keeps no writer locks there", dir)
	}
	if err != nil {
		return orphanTurnUnestablished("cannot read %s: %v", dir, err)
	}
	if !info.IsDir() {
		return orphanTurnUnestablished("%s is not a directory", dir)
	}
	path := filepath.Join(dir, id+".lock")
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		// A writer holds the lock through this very path, so no file means no
		// holder.
		return OrphanTurnCheck{State: OrphanTurnFree, Reason: "no writer lock file for this thread"}
	}
	if err != nil {
		return orphanTurnUnestablished("cannot open %s: %v", path, err)
	}
	defer unix.Close(fd)
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return orphanTurnUnestablished("cannot stat %s: %v", path, err)
	}
	if opened.Mode&unix.S_IFMT != unix.S_IFREG {
		return orphanTurnUnestablished("%s is not a regular file", path)
	}
	// Exclusive, so a holder in either flock mode conflicts.
	switch err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); {
	case errors.Is(err, unix.EWOULDBLOCK):
		return OrphanTurnCheck{State: OrphanTurnHeld, Reason: "another process holds " + path}
	case err != nil:
		return orphanTurnUnestablished("cannot test the lock on %s: %v", path, err)
	}
	_ = unix.Flock(fd, unix.LOCK_UN)
	// A releasing writer may remove the file while a new one recreates it, so
	// the inode just tested must still be the one at the path.
	var now unix.Stat_t
	switch err := unix.Lstat(path, &now); {
	case errors.Is(err, unix.ENOENT):
	case err != nil:
		return orphanTurnUnestablished("cannot stat %s: %v", path, err)
	case now.Dev != opened.Dev || now.Ino != opened.Ino:
		return orphanTurnUnestablished("%s was replaced while it was tested", path)
	}
	return OrphanTurnCheck{State: OrphanTurnFree, Reason: "nothing holds " + path}
}
