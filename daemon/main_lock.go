package daemon

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// mainLock is Manager.mu: a mutex that records who holds it (#8861). A stop once
// waited 3.35 s for it and nothing said who had it. A hold longer than
// mainLockSlowHold is now logged when it ends, and an abandoned final save names
// the holder of the moment. Since #8899 a row event published under it also
// takes the read lock of each ancestor its tree projection walks
// (fillTreeProjection), so a slow hold that names publishEvent may be waiting
// on a parent session's own lock.
type mainLock struct {
	sync.Mutex
	// holder is set right after the lock is taken and cleared right before it
	// is released. The record is never modified, so a reader on any goroutine
	// loads it once: no torn read, no wait.
	holder atomic.Pointer[mainLockHold]
	// slowAfter is how long a hold may last before its release is logged;
	// zero, as in production, means mainLockSlowHold. A test sets it on its
	// own manager before anything uses the lock.
	slowAfter time.Duration
}

// mainLockHold is one holding: when it began and Lock's four innermost callers.
type mainLockHold struct {
	since time.Time
	pcs   [4]uintptr
}

// mainLockSlowHold is how long m.mu may be held before its release is logged.
const mainLockSlowHold = time.Second

func (l *mainLock) Lock() {
	l.Mutex.Lock()
	l.record()
}

func (l *mainLock) TryLock() bool {
	if !l.Mutex.TryLock() {
		return false
	}
	l.record()
	return true
}

// record skips runtime.Callers, record and Lock, so pcs[0] is Lock's caller.
//
//go:noinline
func (l *mainLock) record() {
	h := &mainLockHold{since: time.Now()}
	runtime.Callers(3, h.pcs[:])
	l.holder.Store(h)
}

// Unlock releases the lock, then logs the hold if it was slow, so the line
// never lengthens the hold.
func (l *mainLock) Unlock() {
	h := l.holder.Swap(nil)
	l.Mutex.Unlock()
	slow := l.slowAfter
	if slow == 0 {
		slow = mainLockSlowHold
	}
	if h != nil && time.Since(h.since) >= slow {
		log.WarningLog.Printf("daemon main lock (m.mu) was held for %s (#8861)", h)
	}
}

// holderNow describes who holds the lock now, or "" when nobody does. One
// atomic load: safe from any goroutine, and it never blocks.
func (l *mainLock) holderNow() string {
	if h := l.holder.Load(); h != nil {
		return "m.mu held for " + h.String()
	}
	return ""
}

// String reads "1.2s by daemon.(*Manager).X (file.go:12) ← …".
func (h *mainLockHold) String() string {
	pcs := h.pcs[:]
	for len(pcs) > 0 && pcs[len(pcs)-1] == 0 {
		pcs = pcs[:len(pcs)-1]
	}
	var by []string
	frames := runtime.CallersFrames(pcs)
	for f, more := frames.Next(); f.PC != 0; f, more = frames.Next() {
		by = append(by, fmt.Sprintf("%s (%s:%d)", f.Function[strings.LastIndex(f.Function, "/")+1:], filepath.Base(f.File), f.Line))
		if !more || len(by) == len(h.pcs) {
			break
		}
	}
	return fmt.Sprintf("%s by %s", time.Since(h.since).Round(time.Millisecond), strings.Join(by, " ← "))
}
