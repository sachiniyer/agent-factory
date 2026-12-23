package api

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// virtualClock is a deterministic clock for the watch loop: sleep() advances a
// monotonic virtual now, so timeout behavior is exact and tests never touch the
// wall clock.
type virtualClock struct{ now time.Time }

func newVirtualClock() *virtualClock          { return &virtualClock{now: time.Unix(0, 0)} }
func (c *virtualClock) Now() time.Time        { return c.now }
func (c *virtualClock) Sleep(d time.Duration) { c.now = c.now.Add(d) }

// seqGetter returns each supplied snapshot in turn, repeating the last one
// forever once the sequence is exhausted (so a pending-forever session drives
// the timeout path). A nil entry means "return errTitleNotFound".
func seqGetter(seq []*session.InstanceData) func(string) (*session.InstanceData, error) {
	i := 0
	return func(string) (*session.InstanceData, error) {
		var d *session.InstanceData
		if i < len(seq) {
			d = seq[i]
			i++
		} else if len(seq) > 0 {
			d = seq[len(seq)-1]
		}
		if d == nil {
			return nil, fmt.Errorf("instance %q %w", "x", errTitleNotFound)
		}
		return d, nil
	}
}

func running() *session.InstanceData {
	return &session.InstanceData{Title: "x", Liveness: session.LiveRunning, Status: session.Running}
}
func ready() *session.InstanceData {
	return &session.InstanceData{Title: "x", Liveness: session.LiveReady, Status: session.Ready}
}

func TestClassifyWatch(t *testing.T) {
	cases := []struct {
		name    string
		data    *session.InstanceData
		want    watchOutcome
		wantSub string // substring the reason must contain (terminal cases)
	}{
		{"ready", ready(), watchReady, "awaiting input"},
		{"running", running(), watchPending, ""},
		{"limit-reached", &session.InstanceData{Liveness: session.LiveLimitReached}, watchPending, ""},
		{"lost", &session.InstanceData{Liveness: session.LiveLost}, watchTerminal, "lost"},
		{"dead", &session.InstanceData{Liveness: session.LiveDead}, watchTerminal, "dead"},
		{"archived", &session.InstanceData{Liveness: session.LiveArchived}, watchTerminal, "archived"},
		// An in-flight op overlays the liveness: still settling, keep polling even
		// though the underlying liveness (Ready) would otherwise read as done.
		{"archiving-op", &session.InstanceData{Liveness: session.LiveReady, InFlightOp: session.OpArchiving}, watchPending, ""},
		{"creating-op", &session.InstanceData{Liveness: session.LivenessUnset, InFlightOp: session.OpCreating}, watchPending, ""},
		// Pre-#1195 record: no liveness axis, classify from the legacy Status.
		{"legacy-ready", &session.InstanceData{Liveness: session.LivenessUnset, Status: session.Ready}, watchReady, "awaiting input"},
		{"legacy-running", &session.InstanceData{Liveness: session.LivenessUnset, Status: session.Running}, watchPending, ""},
		{"legacy-lost", &session.InstanceData{Liveness: session.LivenessUnset, Status: session.Lost}, watchTerminal, "lost"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := classifyWatch(tc.data)
			if got != tc.want {
				t.Fatalf("classifyWatch = %v, want %v", got, tc.want)
			}
			if tc.wantSub != "" && !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason %q does not contain %q", reason, tc.wantSub)
			}
		})
	}
}

// TestValidateWatchFlags guards the duration-flag edge cases the parser accepts
// but the command must reject: a non-positive interval, and a negative timeout
// that would otherwise be indistinguishable from 0 ("wait forever") in the loop.
func TestValidateWatchFlags(t *testing.T) {
	cases := []struct {
		name     string
		interval time.Duration
		timeout  time.Duration
		wantErr  bool
	}{
		{"ok", 2 * time.Second, 30 * time.Minute, false},
		{"zero-timeout-waits-forever", 2 * time.Second, 0, false},
		{"zero-interval", 0, 30 * time.Minute, true},
		{"negative-interval", -1 * time.Second, 30 * time.Minute, true},
		{"negative-timeout", 2 * time.Second, -1 * time.Minute, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateWatchFlags(tc.interval, tc.timeout)
			if tc.wantErr != (err != nil) {
				t.Fatalf("validateWatchFlags(%s, %s) err=%v, wantErr=%v", tc.interval, tc.timeout, err, tc.wantErr)
			}
		})
	}
}

// TestWatchForReady_GreenTransition: a session that works for several polls then
// goes idle exits 0 and returns the final ready snapshot.
func TestWatchForReady_GreenTransition(t *testing.T) {
	clk := newVirtualClock()
	seq := []*session.InstanceData{running(), running(), running(), ready()}
	got, err := watchForReady(watchDeps{
		get:      seqGetter(seq),
		interval: 2 * time.Second,
		timeout:  30 * time.Minute,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err != nil {
		t.Fatalf("expected nil error on green transition, got: %v", err)
	}
	if got == nil || got.Liveness != session.LiveReady {
		t.Fatalf("expected final ready snapshot, got %+v", got)
	}
}

// TestWatchForReady_Terminal: lost/dead/archived each stop the watch immediately
// with a non-nil error naming the reason.
func TestWatchForReady_Terminal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lv      session.Liveness
		wantSub string
	}{
		{"lost", session.LiveLost, "lost"},
		{"dead", session.LiveDead, "dead"},
		{"archived", session.LiveArchived, "archived"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newVirtualClock()
			seq := []*session.InstanceData{running(), {Title: "x", Liveness: tc.lv}}
			_, err := watchForReady(watchDeps{
				get:      seqGetter(seq),
				interval: 2 * time.Second,
				timeout:  30 * time.Minute,
				now:      clk.Now,
				sleep:    clk.Sleep,
			}, "x")
			if err == nil {
				t.Fatalf("expected non-nil error for terminal %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.wantSub)
			}
		})
	}
}

// TestWatchForReady_Timeout: a session that never leaves Running exits non-zero
// once the window elapses, and does so in exactly timeout/interval polls (the
// virtual clock makes this exact).
func TestWatchForReady_Timeout(t *testing.T) {
	clk := newVirtualClock()
	polls := 0
	get := func(string) (*session.InstanceData, error) {
		polls++
		return running(), nil
	}
	_, err := watchForReady(watchDeps{
		get:      get,
		interval: 2 * time.Second,
		timeout:  10 * time.Second,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err == nil {
		t.Fatalf("expected timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "working") {
		t.Fatalf("expected a timeout-while-working error, got: %v", err)
	}
	// Polls at t=0,2,4,6,8,10s: the sixth poll sees elapsed==timeout and exits.
	if polls != 6 {
		t.Fatalf("expected 6 polls for a 10s/2s window, got %d", polls)
	}
}

// TestWatchForReady_UnknownTitle: a title that never resolves surfaces the plain
// not-found sentinel (never the "disappeared" variant).
func TestWatchForReady_UnknownTitle(t *testing.T) {
	clk := newVirtualClock()
	_, err := watchForReady(watchDeps{
		get:      seqGetter([]*session.InstanceData{nil}),
		interval: 2 * time.Second,
		timeout:  30 * time.Minute,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err == nil {
		t.Fatalf("expected not-found error for unknown title")
	}
	if !errors.Is(err, errTitleNotFound) {
		t.Fatalf("expected errTitleNotFound sentinel, got: %v", err)
	}
	if strings.Contains(err.Error(), "disappeared") {
		t.Fatalf("unknown title should not report 'disappeared', got: %v", err)
	}
}

// TestWatchForReady_DisappearsMidWatch: a session that existed and then vanishes
// (killed) reports a distinct "disappeared" error, not a bare not-found.
func TestWatchForReady_DisappearsMidWatch(t *testing.T) {
	clk := newVirtualClock()
	_, err := watchForReady(watchDeps{
		get:      seqGetter([]*session.InstanceData{running(), running(), nil}),
		interval: 2 * time.Second,
		timeout:  30 * time.Minute,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err == nil {
		t.Fatalf("expected error when session disappears mid-watch")
	}
	if !strings.Contains(err.Error(), "disappeared") {
		t.Fatalf("expected a 'disappeared' error, got: %v", err)
	}
}

// TestDescribeWatchState_InFlightOps pins the timeout-message labels for each
// in-flight op. #2530: OpReplacing (agent handoff) was missing, so it fell through
// to the liveness switch and rendered as "working" during a replacement — against
// master the OpReplacing case here reports "working".
func TestDescribeWatchState_InFlightOps(t *testing.T) {
	for _, tc := range []struct {
		op   session.InFlightOp
		want string
	}{
		{session.OpCreating, "being created"},
		{session.OpKilling, "being killed"},
		{session.OpArchiving, "being archived"},
		{session.OpRestoring, "being restored"},
		{session.OpReplacing, "being replaced"},
	} {
		// Liveness deliberately Running: without an explicit op case that would be
		// the "working" fallback, so this proves the op wins.
		d := &session.InstanceData{InFlightOp: tc.op, Liveness: session.LiveRunning}
		if got := describeWatchState(d); got != tc.want {
			t.Errorf("describeWatchState(op=%v) = %q, want %q", tc.op, got, tc.want)
		}
	}
}

// TestDescribeWatchState_UnknownInFlightOp: #3450 made an operation this build
// cannot name hold the session pending, so a client watching a NEWER daemon can
// now sit until --timeout with a perfectly healthy session in flight. The label
// has to say so. Against the liveness fallback alone this reads "working", which
// is both wrong (the agent may not be running at all) and useless — it hides the
// version skew that is the entire cause and names no remedy.
func TestDescribeWatchState_UnknownInFlightOp(t *testing.T) {
	// LiveReady is the case that matters: it is what a newer daemon leaves on the
	// liveness axis while an operation runs, and it is what made the old classifier
	// report `idle`.
	for _, lv := range []session.Liveness{session.LiveReady, session.LiveRunning, session.LivenessUnset} {
		d := &session.InstanceData{InFlightOp: session.InFlightOp(9999), Liveness: lv}
		got := describeWatchState(d)
		if !strings.Contains(got, "upgrade af") {
			t.Errorf("describeWatchState(unknown op, liveness=%v) = %q, want a version-skew label naming the upgrade", lv, got)
		}
	}
}

// TestClassifyWatch_UnknownInFlightOpKeepsPolling is the end-to-end half of
// #3450 on the CLI side: the watch state machine must stay in watchPending for an
// operation it cannot name. watchReady is the dangerous verdict — watchForReady
// returns a nil error there and `af sessions watch` exits 0, handing a
// mid-operation session to whatever automation was waiting on it.
func TestClassifyWatch_UnknownInFlightOpKeepsPolling(t *testing.T) {
	for _, lv := range []session.Liveness{
		session.LiveReady, session.LiveRunning, session.LiveLost, session.LiveArchived,
	} {
		d := &session.InstanceData{InFlightOp: session.InFlightOp(9999), Liveness: lv}
		if got, _ := classifyWatch(d); got != watchPending {
			t.Errorf("classifyWatch(unknown op, liveness=%v) = %v, want watchPending", lv, got)
		}
	}
}

// A session whose agent-server stopped answering (#8672) used to keep a
// watch waiting for ever behind its last-known "running". An unconfirmed blip
// still waits; a confirmed outage stops the watch, naming it.
func TestWatchForReady_ConfirmedOutageStopsTheWatch(t *testing.T) {
	blip := running()
	blip.Unreachable = &session.UnreachableData{Since: time.Unix(100, 0), Error: "connection reset by peer"}
	confirmed := *blip
	confirmed.UnreachableConfirmedAt = time.Unix(160, 0)

	clk := newVirtualClock()
	got, err := watchForReady(watchDeps{
		get:      seqGetter([]*session.InstanceData{blip, blip, ready()}),
		interval: 2 * time.Second,
		timeout:  30 * time.Minute,
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err != nil || got.Liveness != session.LiveReady {
		t.Fatalf("an unconfirmed blip must keep waiting: got %+v, %v", got, err)
	}

	clk = newVirtualClock()
	_, err = watchForReady(watchDeps{
		get:      seqGetter([]*session.InstanceData{blip, &confirmed}),
		interval: 2 * time.Second,
		timeout:  0, // wait for ever: the outage, not a timeout, must end it
		now:      clk.Now,
		sleep:    clk.Sleep,
	}, "x")
	if err == nil {
		t.Fatal("a confirmed outage must stop the watch")
	}
	for _, want := range []string{"is unreachable", "1970-01-01T00:01:40Z", "connection reset by peer", "running"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}
