package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

// A kill-tombstoned row whose teardown keeps failing stays live-bind-eligible
// on the daemon's terms: the status poll short-circuits tombstoned rows and
// never rewrites liveness during the kill-pending period, and tombstone
// adoption clears the in-flight op. Without consulting the tombstone, the
// pane keeps (or re-binds) a live attachment and TabbedWindow renders the
// live grid instead of the TabPane that carries the #8381 fallback text.
// liveSessionName must therefore unbind a tombstoned row itself (#8383).
func TestLiveSessionNameRefusesATombstonedRow(t *testing.T) {
	inst := startedLocalInstance(t, "stuck")
	require.True(t, inst.Started())
	require.False(t, inst.HasInFlightOp())

	// Pre-kill: the pane is live-bind-eligible under its tmux session name.
	name := liveSessionName(inst, 0)
	require.NotEmpty(t, name, "a running local pane streams by its tmux name")

	// The kill is committed. Tombstone adoption clears the op (MarkUserKilled
	// sets inFlightOp = OpNone) and leaves liveness at its pre-kill value — the
	// daemon never rewrites liveness while the tombstone stands.
	inst.MarkUserKilled()
	require.False(t, inst.HasInFlightOp(), "the tombstone clears the in-flight op")
	require.NotEqual(t, session.LiveDead, inst.GetLiveness(),
		"liveness stays at its pre-kill value for a tombstoned row")
	require.NotNil(t, inst.KillPendingSnapshot(), "the row is kill-tombstoned")

	// The pane must NOT stay live-bind-eligible: nothing streams behind a row
	// that is on its way out, even though its liveness still says otherwise.
	assert.Empty(t, liveSessionName(inst, 0),
		"a tombstoned row must unbind so the pane falls back to the #8381 fallback")

	// The failing-pending state (the one the fallback was built for) is the
	// same: a real kill whose teardown keeps failing reconciles this shape
	// from the daemon, with pre-kill Running/Ready liveness.
	inst.ReconcileKillPending(&session.KillPendingData{
		Since: time.Now().Add(-12 * time.Hour), State: session.KillPendingFailing, Failures: 118,
		LastCause: "timed out", Remedy: "once you have confirmed its sandbox is gone, run `af x`",
	})
	assert.Empty(t, liveSessionName(inst, 0),
		"a failing-pending tombstone must unbind just the same")
}

// The full reconcile path closes the live attachment for a tombstoned pane so
// TabbedWindow renders the capture/TabPane path that carries the #8381
// fallback, instead of keeping a dead stream bound behind a frozen grid.
func TestSyncLiveTermPaneUnbindsOnTombstone(t *testing.T) {
	h, inst := liveTestHome(t)
	fakes, _ := stubLiveTermFactory(t)
	h.syncLiveTermPane()
	require.Len(t, *fakes, 1, "the eligible pane binds a live attachment")
	p := h.focusedOpenPane()
	require.NotNil(t, p)
	require.True(t, h.paneWindows[p.ID()].HasLive(), "precondition: the pane is live-bound")

	// A committed kill whose teardown is failing — the state the daemon keeps a
	// row in while it retries, with pre-kill liveness and a cleared op.
	inst.MarkUserKilled()
	inst.ReconcileKillPending(&session.KillPendingData{
		Since: time.Now().Add(-12 * time.Hour), State: session.KillPendingFailing, Failures: 118,
		LastCause: "timed out", Remedy: "once you have confirmed its sandbox is gone, run `af x`",
	})

	h.syncLiveTermPane()

	assert.True(t, (*fakes)[0].closed, "the tombstone must release the live attachment")
	assert.Empty(t, h.liveTerms, "no live attachment remains for a tombstoned row")
	assert.False(t, h.paneWindows[p.ID()].HasLive(),
		"the pane degrades to the capture/TabPane path that renders the #8381 fallback")
}
