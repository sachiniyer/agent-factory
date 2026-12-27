package heldlock

import (
	"strings"
	"sync"
	"testing"
	"time"
)

//go:noinline
func takeFromNamedCaller(m *Mutex) { m.Lock() }

//go:noinline
func tryFromNamedCaller(m *Mutex) bool { return m.TryLock() }

func TestReleaseNamesTheCallerOfLock(t *testing.T) {
	var m Mutex
	takeFromNamedCaller(&m)
	time.Sleep(5 * time.Millisecond)
	h := m.Release()
	if h.Held < 5*time.Millisecond {
		t.Fatalf("held %s, want at least 5ms", h.Held)
	}
	s := h.String()
	if !strings.HasPrefix(s, "heldlock.takeFromNamedCaller (heldlock_test.go:") {
		t.Fatalf("innermost frame must be Lock's caller, got %q", s)
	}
	if !strings.Contains(s, "TestReleaseNamesTheCallerOfLock") {
		t.Fatalf("the outer frames must be recorded too, got %q", s)
	}
	if n := strings.Count(s, " ← "); n > Frames-1 {
		t.Fatalf("at most %d frames, got %q", Frames, s)
	}
}

func TestTryLockRecordsOnlyWhenItSucceeds(t *testing.T) {
	var m Mutex
	if !tryFromNamedCaller(&m) {
		t.Fatal("TryLock on a free mutex must succeed")
	}
	h, ok := m.Holder()
	if !ok || !strings.HasPrefix(h.String(), "heldlock.tryFromNamedCaller ") {
		t.Fatalf("holder after TryLock: %v %q", ok, h)
	}
	if tryFromNamedCaller(&m) {
		t.Fatal("TryLock on a held mutex must fail")
	}
	if h2, _ := m.Holder(); h2.PCs != h.PCs {
		t.Fatal("a failed TryLock must not overwrite the holder")
	}
	m.Unlock()
}

func TestHolderWhileHeldAndAfterRelease(t *testing.T) {
	var m Mutex
	if _, ok := m.Holder(); ok {
		t.Fatal("a zero Mutex has no holder")
	}
	takeFromNamedCaller(&m)
	time.Sleep(2 * time.Millisecond)
	h, ok := m.Holder()
	if !ok || h.Held < 2*time.Millisecond || !strings.HasPrefix(h.String(), "heldlock.takeFromNamedCaller ") {
		t.Fatalf("holder while held: ok=%v held=%s %q", ok, h.Held, h)
	}
	m.Unlock()
	if _, ok := m.Holder(); ok {
		t.Fatal("a released Mutex has no holder")
	}
}

// TestHolderReadsRaceFree is for -race: Holder from other goroutines while
// the lock changes hands must be free of data races, and must not block.
func TestHolderReadsRaceFree(t *testing.T) {
	var m Mutex
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if h, ok := m.Holder(); ok && h.Held < 0 {
					t.Error("negative hold")
					return
				}
			}
		}()
	}
	for range 2000 {
		m.Lock()
		m.Unlock()
	}
	close(stop)
	wg.Wait()
}

func TestLimiterOncePerIntervalPerHolderWithCount(t *testing.T) {
	l := NewLimiter(time.Minute)
	a := Hold{PCs: [Frames]uintptr{1, 2}}
	b := Hold{PCs: [Frames]uintptr{1, 3}}
	t0 := time.Unix(1000, 0)
	if ok, n := l.Allow(a, t0); !ok || n != 0 {
		t.Fatalf("first report: %v %d", ok, n)
	}
	if ok, _ := l.Allow(b, t0); !ok {
		t.Fatal("another holder is limited on its own")
	}
	for i := 1; i <= 3; i++ {
		if ok, _ := l.Allow(a, t0.Add(time.Duration(i)*time.Second)); ok {
			t.Fatal("a second report inside the interval must be held back")
		}
	}
	if ok, n := l.Allow(a, t0.Add(time.Minute)); !ok || n != 3 {
		t.Fatalf("after the interval: ok=%v omitted=%d, want true 3", ok, n)
	}
	if ok, _ := l.Allow(a, t0.Add(time.Minute+time.Second)); ok {
		t.Fatal("the interval restarts at the last report")
	}
}

func BenchmarkLockUnlock(b *testing.B) {
	var m Mutex
	for b.Loop() {
		m.Lock()
		m.Unlock()
	}
}
