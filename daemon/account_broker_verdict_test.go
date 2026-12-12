package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// A row shows the broker's verdict only when it needs attention (#8340): a
// healthy or never-looked-at account adds nothing to the row.
func TestBrokerVerdictNote(t *testing.T) {
	for _, tc := range []struct {
		st   credbroker.Status
		want string
	}{
		{credbroker.Status{}, ""},
		{credbroker.Status{State: credbroker.StateOK, Message: "fresh"}, ""},
		{credbroker.Status{State: credbroker.StateRefreshFailed, Message: "the token endpoint did not answer"}, "refresh failed: the token endpoint did not answer"},
		{credbroker.Status{State: credbroker.StateLoginRequired, Message: "log in again with af accounts login claude work"}, "login required: log in again with af accounts login claude work"},
		{credbroker.Status{State: credbroker.StateUnsupported, Message: "refresh unsupported: claude on macOS keeps its login in the Keychain"}, "refresh unsupported: claude on macOS keeps its login in the Keychain"},
	} {
		if got := brokerVerdictNote(tc.st); got != tc.want {
			t.Errorf("brokerVerdictNote(%q, %q) = %q, want %q", tc.st.State, tc.st.Message, got, tc.want)
		}
	}
}

const deadLoginVerdict = "login required: log in again with af accounts login claude work"

// drainedEvents returns what the subscriber has been sent so far. Publishing is
// synchronous, so nothing is still on its way once the publisher returned.
func drainedEvents(events <-chan agentproto.Event) []agentproto.Event {
	var got []agentproto.Event
	for {
		select {
		case ev := <-events:
			got = append(got, ev)
		default:
			return got
		}
	}
}

// A changed verdict reaches event-driven clients once, and a verdict on an
// account the row no longer carries reaches neither the row nor them.
func TestBrokerVerdictIsPublishedForTheRowsCurrentAccount(t *testing.T) {
	m, repoID, _, inst, _ := newOffBoxLimitedFixture(t)
	rows := []brokerRow{{key: daemonInstanceKey(repoID, "offbox"), inst: inst}}
	_, events := m.events.subscribe()

	m.noteBrokerVerdict(rows, credbroker.Account{Agent: tmux.ProgramClaude, Name: "alt"}, deadLoginVerdict)
	require.Empty(t, inst.AccountRefresh())
	require.Empty(t, drainedEvents(events))

	work := credbroker.Account{Agent: tmux.ProgramClaude, Name: "work"}
	m.noteBrokerVerdict(rows, work, deadLoginVerdict)
	m.noteBrokerVerdict(rows, work, deadLoginVerdict)
	got := drainedEvents(events)
	require.Len(t, got, 1, "an unchanged verdict is not news")
	require.Equal(t, agentproto.EventSessionUpdated, got[0].Type)
	var row session.InstanceData
	require.NoError(t, json.Unmarshal(got[0].Data, &row))
	require.Equal(t, deadLoginVerdict, row.AccountRefresh)
}

// session.updated carries a whole row, so a client upserts it. One published
// after session.killed brings the killed session back until a resync. The kill
// lands here while the verdict waits for the repository's start lock.
func TestBrokerVerdictNeverRevivesAKilledRow(t *testing.T) {
	m, repoID, _, inst, _ := newOffBoxLimitedFixture(t)
	key := daemonInstanceKey(repoID, "offbox")
	_, events := m.events.subscribe()

	startLock := m.startLockForRepo(repoID)
	startLock.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.noteBrokerVerdict([]brokerRow{{key: key, inst: inst}},
			credbroker.Account{Agent: tmux.ProgramClaude, Name: "work"}, deadLoginVerdict)
	}()
	require.Eventually(t, func() bool { return inst.AccountRefresh() != "" }, 10*time.Second, time.Millisecond)
	// Long enough for a check made before the wait to have seen the row tracked.
	time.Sleep(100 * time.Millisecond)

	m.mu.Lock()
	delete(m.instances, key)
	m.mu.Unlock()
	m.publishEvent(agentproto.EventSessionKilled, session.InstanceData{ID: inst.ID, Title: inst.Title})
	startLock.Unlock()
	<-done

	got := drainedEvents(events)
	require.Len(t, got, 1, "nothing may follow the kill")
	require.Equal(t, agentproto.EventSessionKilled, got[0].Type)
}
