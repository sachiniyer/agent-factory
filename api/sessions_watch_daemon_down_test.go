package api

import (
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// #6976: with no daemon answering, watch reads on-disk records — the last
// status the daemon wrote, which nobody is observing. A stored idle must not
// complete the watch.

func TestWatchForReady_DiskIdleDoesNotCompleteUntilTheDaemonAnswers(t *testing.T) {
	clk := newVirtualClock()
	// Polls 1-3 come from disk while the daemon is down; poll 4 is the daemon.
	seq := []*session.InstanceData{ready(), ready(), ready(), ready()}
	polls := 0
	var notices []string
	got, err := watchForReady(watchDeps{
		get: func(string) (*session.InstanceData, error) {
			d := seq[polls]
			polls++
			return d, nil
		},
		fromDisk: func() bool { return polls <= 3 },
		notice:   func(line string) { notices = append(notices, line) },
		interval: 2 * time.Second,
		timeout:  30 * time.Minute,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err != nil || got == nil || got.Liveness != session.LiveReady {
		t.Fatalf("watch = %+v, %v; want ready once the daemon answers", got, err)
	}
	if polls != 4 {
		t.Fatalf("watch completed after %d polls; a stored idle read from disk must not complete it", polls)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "daemon is not running") {
		t.Fatalf("notices = %q; want one line saying the daemon is not running", notices)
	}
}

func TestWatchForReady_DiskTerminalStillEndsTheWatch(t *testing.T) {
	clk := newVirtualClock()
	_, err := watchForReady(watchDeps{
		get: func(string) (*session.InstanceData, error) {
			return &session.InstanceData{Title: "x", Liveness: session.LiveArchived}, nil
		},
		fromDisk: func() bool { return true },
		notice:   func(string) {},
		interval: 2 * time.Second,
		timeout:  30 * time.Minute,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err == nil || !strings.Contains(err.Error(), "will not become ready") {
		t.Fatalf("an archived record read from disk = %v; want the terminal error as before", err)
	}
}

func TestWatchForReady_DiskIdleTimesOutUnconfirmed(t *testing.T) {
	clk := newVirtualClock()
	_, err := watchForReady(watchDeps{
		get:      func(string) (*session.InstanceData, error) { return ready(), nil },
		fromDisk: func() bool { return true },
		notice:   func(string) {},
		interval: 2 * time.Second,
		timeout:  10 * time.Second,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "daemon is not running") {
		t.Fatalf("timeout = %v; want a timeout that says the status is unconfirmed", err)
	}
}

func TestWatchFleet_DiskSourceReportsNoIdle(t *testing.T) {
	var notices []string
	polls := 0
	events, err := watchFleet(fleetWatchDeps{
		list: func() ([]session.InstanceData, watchSource, error) {
			polls++
			if polls == 1 {
				return []session.InstanceData{fleetRunning("alpha"), fleetRunning("bravo")}, watchSourceDisk, nil
			}
			return []session.InstanceData{
				withLiveness("alpha", session.LiveReady),
				withLiveness("bravo", session.LiveArchived),
			}, watchSourceDisk, nil
		},
		notice:   func(line string) { notices = append(notices, line) },
		interval: time.Second,
		timeout:  time.Hour,
		now:      func() time.Time { return time.Unix(0, 0) },
		sleep:    func(time.Duration) {},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Title != "bravo" || events[0].Reason != watchStopArchived {
		t.Fatalf("events = %+v; want only bravo archived — alpha's stored idle is unobserved", events)
	}
	if len(notices) != 1 {
		t.Fatalf("notices = %q; want one", notices)
	}
}
