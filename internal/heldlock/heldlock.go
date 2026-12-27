// Package heldlock is a sync.Mutex that remembers who holds it and since when,
// so a lock held for seconds can be named: by its holder when it lets go, and
// by anyone else while it is still held (#8861).
//
// Recording costs one runtime.Callers of Frames frames and a clock read per
// acquisition, about 0.3 µs; the frames are resolved to names only when a hold
// is reported.
package heldlock

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Frames is how many callers a hold records: enough to tell apart two paths
// that reach the lock through the same function.
const Frames = 4

// epoch makes hold times monotonic: a wall-clock step cannot fake a long hold.
var epoch = time.Now()

// Mutex is a sync.Mutex that records its holder. The zero value is unlocked.
//
// The record is written only by the goroutine that holds the lock, and read
// through atomics alone, so Holder never blocks and never races the writer.
// seq is odd while the record is being written; a reader that sees it change
// retries.
type Mutex struct {
	mu    sync.Mutex
	seq   atomic.Uint64
	since atomic.Int64 // nanoseconds after epoch, plus one; 0 while unlocked
	pcs   [Frames]atomic.Uintptr
}

// Hold is one holding of a Mutex: who took it and for how long.
type Hold struct {
	Held time.Duration
	// PCs are the callers of Lock, innermost first; trailing zeros when the
	// stack was shallower.
	PCs [Frames]uintptr
}

// Lock locks m and records the caller.
func (m *Mutex) Lock() {
	m.mu.Lock()
	m.record()
}

// TryLock is sync.Mutex.TryLock, recording the caller when it succeeds.
func (m *Mutex) TryLock() bool {
	if !m.mu.TryLock() {
		return false
	}
	m.record()
	return true
}

// Unlock unlocks m.
func (m *Mutex) Unlock() { m.Release() }

// Release unlocks m and returns the hold it ends.
func (m *Mutex) Release() Hold {
	h := Hold{Held: time.Duration(int64(time.Since(epoch)) + 1 - m.since.Load())}
	for i := range h.PCs {
		h.PCs[i] = m.pcs[i].Load()
	}
	m.seq.Add(1)
	m.since.Store(0)
	m.seq.Add(1)
	m.mu.Unlock()
	return h
}

// record runs in the holder, under the lock. Skipping 3 frames drops
// runtime.Callers, record and Lock (or TryLock), so PCs[0] is Lock's caller.
//
//go:noinline
func (m *Mutex) record() {
	var pcs [Frames]uintptr
	runtime.Callers(3, pcs[:])
	m.seq.Add(1)
	for i := range pcs {
		m.pcs[i].Store(pcs[i])
	}
	m.since.Store(int64(time.Since(epoch)) + 1)
	m.seq.Add(1)
}

// Holder reports who holds m now and for how long. It only reads atomics, so
// it may be called from any goroutine, with m held by another, and never
// blocks. ok is false when m is free, or when the record kept changing under
// the read (the lock is being handed from one holder to the next).
func (m *Mutex) Holder() (h Hold, ok bool) {
	for range 8 {
		before := m.seq.Load()
		if before&1 == 1 {
			continue
		}
		since := m.since.Load()
		for i := range h.PCs {
			h.PCs[i] = m.pcs[i].Load()
		}
		if m.seq.Load() != before {
			continue
		}
		if since == 0 {
			return Hold{}, false
		}
		h.Held = time.Duration(int64(time.Since(epoch)) + 1 - since)
		return h, true
	}
	return Hold{}, false
}

// String names the hold's callers, innermost first:
// "daemon.(*Manager).InstancesSnapshot (manager_storage.go:17) ← …".
func (h Hold) String() string {
	pcs := h.PCs[:]
	for len(pcs) > 0 && pcs[len(pcs)-1] == 0 {
		pcs = pcs[:len(pcs)-1]
	}
	if len(pcs) == 0 {
		return "an unknown caller"
	}
	var parts []string
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		name := f.Function
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		parts = append(parts, fmt.Sprintf("%s (%s:%d)", name, filepath.Base(f.File), f.Line))
		if !more || len(parts) == Frames {
			break
		}
	}
	return strings.Join(parts, " ← ")
}

// Limiter lets a report through at most once per interval for each holder
// (the same callers), and counts the ones it held back.
type Limiter struct {
	every time.Duration
	mu    sync.Mutex
	last  map[[Frames]uintptr]*limitState
}

type limitState struct {
	at      time.Time
	omitted int
}

// NewLimiter returns a Limiter that allows one report per holder per every.
func NewLimiter(every time.Duration) *Limiter {
	return &Limiter{every: every, last: make(map[[Frames]uintptr]*limitState)}
}

// Allow reports whether h may be reported at now, and how many reports of the
// same holder were held back since the last one allowed.
func (l *Limiter) Allow(h Hold, now time.Time) (ok bool, omitted int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.last[h.PCs]
	if st == nil {
		l.last[h.PCs] = &limitState{at: now}
		return true, 0
	}
	if now.Sub(st.at) < l.every {
		st.omitted++
		return false, 0
	}
	omitted = st.omitted
	st.at, st.omitted = now, 0
	return true, omitted
}
