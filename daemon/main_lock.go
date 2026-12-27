package daemon

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/internal/heldlock"
	"github.com/sachiniyer/agent-factory/log"
)

// mainLock is Manager.mu: a mutex that records who holds it (#8861). A stop
// once waited 3.35 s for it and nothing said who had it. Now a hold longer than
// mainLockSlowHold is logged by its holder when it lets go, and the final save,
// when it is abandoned, names whoever holds it at that moment.
type mainLock struct {
	heldlock.Mutex
}

// mainLockSlowHold is how long m.mu may be held before the release is logged.
// Nothing is logged for a shorter hold.
const mainLockSlowHold = time.Second

// mainLockSlowHoldAfter is mainLockSlowHold; only tests change it.
var mainLockSlowHoldAfter = mainLockSlowHold

// mainLockSlowLines lets through at most one line per minute for each holder
// (the same callers); the next line says how many were left out.
var mainLockSlowLines = heldlock.NewLimiter(time.Minute)

// Unlock releases the lock, then logs the hold if it was slow. The line is
// written after the release, so logging never lengthens the hold.
func (l *mainLock) Unlock() {
	h := l.Release()
	if h.Held < mainLockSlowHoldAfter {
		return
	}
	ok, omitted := mainLockSlowLines.Allow(h, time.Now())
	if !ok {
		return
	}
	more := ""
	if omitted > 0 {
		more = fmt.Sprintf(" (%d more %s by the same holder in the last minute not logged)", omitted, plural(omitted, "hold", "holds"))
	}
	log.WarningLog.Printf("daemon main lock (m.mu) was held for %s by %s%s (#8861)",
		h.Held.Round(time.Millisecond), h, more)
}

// holderNow describes who holds the lock now, or "" when nobody does. It only
// reads atomics: safe from any goroutine, and it never blocks.
func (l *mainLock) holderNow() string {
	h, ok := l.Holder()
	if !ok {
		return ""
	}
	return fmt.Sprintf("m.mu held for %s by %s", h.Held.Round(time.Millisecond), h)
}
