package session

import (
	"fmt"
	"sync"
)

// Closing one tab: the destructive tab verb. Where tab_arrange.go's rename and
// reorder never touch tmux, a close ends a real process — and, since #1592 Phase
// 2 PR6, a real PTY STREAM. Both halves live here so neither can be updated
// without the other in view: killing the tmux session while leaving that tab's
// broker open is exactly the bug #2136 reported (a PTY-only subscriber blocked
// until its 15s keepalive gave up, with nothing on the wire to say the tab went
// away).

// CloseTabByID removes the tab with stable id, selecting and removing it in the
// same critical section. An ordinal resolved from an earlier snapshot is never
// applied to the live roster (#2200).
func (i *Instance) CloseTabByID(tabID string) error {
	return i.closeTabByID(tabID, "", "")
}

// CloseTabByIDIfGen is CloseTabByID that closes only the INCARNATION gen names:
// the generation is compared in the same critical section that removes the row,
// so a close retried against a reused id can never take down a newer tab
// between a check and the act (#5996). A mismatch is ErrTabGone — the
// incarnation asked about no longer exists. An empty gen is an unconditional
// close.
func (i *Instance) CloseTabByIDIfGen(tabID, gen string) error {
	return i.closeTabByID(tabID, gen, "")
}

// CloseTabByIDWithTmuxName is CloseTabByIDIfGen that also carries the sandbox
// tmux session name the daemon's durable record holds for an off-box tab. A
// restarted sandbox has no roster row and no in-memory teardown handle for the
// id; the name lets the close path kill the surviving session by name the way
// settleRetainedTeardown/killTabCleanupSession already do, so "no record of the
// id" no longer false-confirms "gone".
func (i *Instance) CloseTabByIDWithTmuxName(tabID, gen, tmuxName string) error {
	return i.closeTabByID(tabID, gen, tmuxName)
}

func (i *Instance) closeTabByID(tabID, gen, tmuxName string) error {
	i.mu.Lock()
	idx, exists := i.tabIndexByIDLocked(tabID)
	if exists && gen != "" && i.Tabs[idx].gen != gen {
		exists = false
	}
	if !exists {
		// Fence the name-based kill against tmux name reuse. The daemon-side
		// durable record's TmuxName is safe to kill only when no live tab owns
		// it: uniqueTabTmuxNameReserving reserves current tabs, pending local
		// cleanup, and in-flight spawns, but not a name the sandbox already
		// retired the handle for (a close whose response was lost). A newer tab
		// can then reuse the freed name, and a retried close would terminate
		// that newer tab's session — even on a generation mismatch, which also
		// reaches this branch. A current roster tab holding the name means the
		// original session is already gone and the live name belongs to a
		// different tab we must not touch. An in-flight spawn that already
		// claimed the name (tabSpawnClaims) has a session started but no roster
		// row yet — AddShellTabWithID appends only after Start — so the roster
		// scan alone would miss it. The name is also reserved in
		// tabSpawnClaims for the span of the kill so a spawn cannot claim and
		// start it between this scan (under i.mu) and the kill (outside i.mu);
		// uniqueTabTmuxNameReserving consults tabSpawnClaims, so the reservation
		// blocks exactly the reuse the scan would otherwise race.
		//
		// A concurrent retry whose RPC dropped while the sandbox handler kept
		// running the first kill would see that reservation in tabSpawnClaims
		// and mistake it for a spawn claim — answering ErrTabGone and causing
		// the daemon to retire the durable record while the first kill is still
		// unconfirmed. tabTeardownReservations distinguishes the teardown's own
		// reservation from a spawn claim: the retry sees it and returns a
		// retryable error so the daemon keeps the record until the first kill's
		// result is known.
		nameHeldByLiveTab := false
		reservedName := false
		if tmuxName != "" {
			if i.tabTeardownReservations[tmuxName] {
				i.mu.Unlock()
				return fmt.Errorf("session %q tab id %q: teardown of the surviving tmux session %q is already in progress", i.Title, tabID, tmuxName)
			}
			if i.tabSpawnClaims[tmuxName] {
				nameHeldByLiveTab = true
			}
			for _, t := range i.Tabs {
				if t != nil && t.tmux != nil && t.tmux.SanitizedName() == tmuxName {
					nameHeldByLiveTab = true
					break
				}
			}
			if !nameHeldByLiveTab {
				if i.tabSpawnClaims == nil {
					i.tabSpawnClaims = map[string]bool{}
				}
				i.tabSpawnClaims[tmuxName] = true
				if i.tabTeardownReservations == nil {
					i.tabTeardownReservations = map[string]bool{}
				}
				i.tabTeardownReservations[tmuxName] = true
				reservedName = true
			}
		}
		i.mu.Unlock()
		defer func() {
			if reservedName {
				i.mu.Lock()
				delete(i.tabSpawnClaims, tmuxName)
				delete(i.tabTeardownReservations, tmuxName)
				i.mu.Unlock()
			}
		}()
		if gen != "" {
			// A conditional close is the daemon's retry of an unconfirmed one.
			// The row may be gone — or held by a newer incarnation under the
			// same id — only because an earlier close removed it and then
			// failed its teardown, leaving a retained handle: "gone" is not the
			// truth until that handle is spent (#6022). The settle targets
			// handles by their own tmux session name, which
			// uniqueTabTmuxNameReserving reserves against reuse, so a newer
			// incarnation under the same id holds a different session and is
			// never touched (#6030).
			if err := i.settleRetainedTeardown(tabID); err != nil {
				return err
			}
		}
		// A restarted sandbox has no in-memory handle (and no roster row) for a
		// tab whose close was unconfirmed before the restart. The daemon's
		// durable record carries the sandbox tmux session name so the fresh
		// instance can still kill the survivor by name — the same exact-name
		// binding settleRetainedTeardown/killTabCleanupSession spend for the
		// in-memory handle. Killing an already-absent session succeeds (tmux
		// Close is idempotent, #967), so a stale name is safe; a name that
		// cannot be killed returns an error so the daemon keeps retrying
		// instead of false-confirming the tab gone. The fence above skips the
		// kill when a live roster tab owns the name, so a reused session is
		// never terminated by a retried close.
		if tmuxName != "" && !nameHeldByLiveTab {
			if _, err := killTabCleanupSession(TabCleanupData{TmuxName: tmuxName}, false); err != nil {
				return fmt.Errorf("session %q tab id %q: teardown of the surviving tmux session %q is still unconfirmed: %w", i.Title, tabID, tmuxName, err)
			}
		}
		return fmt.Errorf("session %q tab id %q: %w", i.Title, tabID, ErrTabGone)
	}
	if idx == 0 {
		i.mu.Unlock()
		return fmt.Errorf("the agent tab of session %q can't be closed: it is the session's own agent, pinned to the first slot — archive or kill the session instead", i.Title)
	}
	tab := i.removeTabLocked(idx)
	handle, rh := i.stageCleanupLocked(tab)
	i.dropAdoptedIntentsLocked(tabID)
	i.mu.Unlock()
	return i.settleRemovedTab(tab, handle, rh)
}

// teardownGate serializes teardown attempts for one tab id.
type teardownGate struct {
	mu   sync.Mutex
	refs int
}

// lockTeardown serializes teardown attempts for one tab: the close that removed
// it, a conditional close retrying a failed teardown, and the startup sweep.
// The reserved name and the pending-close record are released only by the
// attempt that confirms the teardown, and only while it holds this gate, so a
// slower or superseded attempt is never still running against a name another
// attempt already freed for a new tab (#6030). Callers must not hold i.mu. The
// returned func releases the gate; an empty id is not serialized.
func (i *Instance) lockTeardown(tabID string) (unlock func()) {
	if tabID == "" {
		return func() {}
	}
	i.mu.Lock()
	if i.tabTeardown == nil {
		i.tabTeardown = map[string]*teardownGate{}
	}
	g := i.tabTeardown[tabID]
	if g == nil {
		g = &teardownGate{}
		i.tabTeardown[tabID] = g
	}
	g.refs++
	i.mu.Unlock()
	g.mu.Lock()
	return func() {
		g.mu.Unlock()
		i.mu.Lock()
		if g.refs--; g.refs == 0 {
			delete(i.tabTeardown, tabID)
		}
		i.mu.Unlock()
	}
}

// settleRetainedTeardown re-attempts the teardown of every cleanup handle a
// closed tab id still holds and retires the ones now confirmed. A nil return
// means nothing for tabID remains; a non-nil one means a command may still be
// running, so the caller must not report the tab as gone.
func (i *Instance) settleRetainedTeardown(tabID string) error {
	defer i.lockTeardown(tabID)()
	var first error
	for _, h := range i.PendingTabCleanup() {
		if h.TabID != tabID {
			continue
		}
		if _, err := killTabCleanupSession(h, false); err != nil {
			if first == nil {
				first = fmt.Errorf("session %q tab id %q: teardown of the closed tab is still unconfirmed: %w", i.Title, tabID, err)
			}
			continue
		}
		i.mu.Lock()
		i.pendingTabCleanup = dropTabCleanup(i.pendingTabCleanup, &h)
		i.touchLocked()
		i.mu.Unlock()
	}
	return first
}

// stageCleanupLocked records, in the SAME critical section that removes the tab,
// the handle teardown will spend: the tmux session name for a local tab, the
// stable id plus incarnation for an off-box one. Staging before teardown rather
// than after its failure closes #5961: a create overlapping the close would
// otherwise find the closing tab's still-live tmux name free and collide with it
// (uniqueTabTmuxNameReserving reserves pending tokens). Caller holds i.mu.
func (i *Instance) stageCleanupLocked(tab *Tab) (*TabCleanupData, *RemoteTabCleanupData) {
	handle, staged := stageTabCleanup(i.pendingTabCleanup, tab)
	i.pendingTabCleanup = staged
	return handle, i.stageRemoteCloseLocked(tab)
}

// settleRemovedTab tears the removed tab down and retires its staged handles on
// CONFIRMED teardown only. These variants cannot pre-persist the handle the way
// CloseTabByIDWithCommit does (CreateTab's rollback reaches CloseTabByID
// precisely BECAUSE its write failed), so the handle lives in memory until the
// next successful persist carries it to disk.
func (i *Instance) settleRemovedTab(tab *Tab, handle *TabCleanupData, rh *RemoteTabCleanupData) error {
	defer i.lockTeardown(tab.ID)()
	err := i.closeRemovedTab(tab)
	if err != nil {
		return err
	}
	i.mu.Lock()
	i.retireCleanupLocked(handle, rh)
	i.mu.Unlock()
	return nil
}

// retireCleanupLocked drops confirmed-teardown handles. Caller holds i.mu.
func (i *Instance) retireCleanupLocked(handle *TabCleanupData, rh *RemoteTabCleanupData) {
	if handle != nil {
		before := len(i.pendingTabCleanup)
		i.pendingTabCleanup = dropTabCleanup(i.pendingTabCleanup, handle)
		if len(i.pendingTabCleanup) != before {
			i.touchLocked()
		}
	}
	i.retireRemoteCloseLocked(rh)
}

// CommittedTabClose separates the durable roster decision from the best-effort
// runtime teardown that follows it. A nil TeardownErr confirms both the PTY
// stream and tmux close completed; a non-nil value means the tab is durably
// absent but runtime teardown could not be confirmed. Callers must not turn the
// latter into a failed commit and retry the state mutation as though it never
// happened.
//
// The unconfirmed case is not merely reported, it is RETAINED: the commit
// persists a TabCleanupData handle for the tab's tmux session, and only a
// confirmed teardown retires it. Settled is that retirement — the projection
// with the handle already dropped, which the caller should persist so the next
// daemon does not retry a kill that already succeeded. It is nil when there was
// nothing to retire (a tmux-less tab, or a teardown left unconfirmed), and
// persisting it is best-effort: losing that write only costs one idempotent
// re-kill of an absent session, whereas losing the handle itself is the leak
// this whole mechanism exists to prevent.
type CommittedTabClose struct {
	TeardownErr error
	Settled     *InstanceData
}

// CloseTabByIDWithCommit stages removal of the stable tab, calls commit with the
// resulting InstanceData, and only then performs irreversible stream/tmux
// teardown. If commit fails, the exact tab is restored at its original position
// before the error is returned, leaving both the roster and runtime available
// for a safe retry (#2669).
//
// The projection commit receives has the tab off Tabs AND its tmux identity on
// PendingTabCleanup, so the durable record never describes a state where the
// session is neither a tab nor a tracked cleanup. That handoff is the point: the
// roster shrinks irrevocably at the commit, but teardown runs afterwards and may
// time out, so something durable has to keep naming the tmux session until a
// kill is confirmed. A tombstone rather than a retained tab, because the tab is
// genuinely closed — it must not render, and a restore must not respawn it.
//
// Selection, staging, snapshotting, and commit run under the same instance lock.
// Besides keeping the rollback exact, this prevents another tab mutation from
// producing a projection between the staged roster and the one commit receives.
// commit must not call back into Instance: it receives the already-built
// projection for that reason.
func (i *Instance) CloseTabByIDWithCommit(
	tabID string,
	commit func(InstanceData) error,
) (CommittedTabClose, error) {
	i.mu.Lock()
	idx, exists := i.tabIndexByIDLocked(tabID)
	if !exists {
		i.mu.Unlock()
		return CommittedTabClose{}, fmt.Errorf("session %q tab id %q: %w", i.Title, tabID, ErrTabGone)
	}
	if idx == 0 {
		i.mu.Unlock()
		return CommittedTabClose{}, fmt.Errorf("tab cannot be closed")
	}

	updatedAt := i.UpdatedAt
	tab := i.removeTabLocked(idx)
	handle, rh := i.stageCleanupLocked(tab)
	data := i.toInstanceDataLocked()
	if err := commit(data); err != nil {
		// Nothing can change the roster while i.mu is held, so reinserting at idx
		// restores the precise pre-close order and the same live tab object. The
		// staged handle goes back too: the tab still owns its tmux session, so a
		// tombstone for it would double-count a live tab as awaiting cleanup and
		// could get its session killed under it by the startup sweep.
		i.Tabs = append(i.Tabs, nil)
		copy(i.Tabs[idx+1:], i.Tabs[idx:])
		i.Tabs[idx] = tab
		i.pendingTabCleanup = dropTabCleanup(i.pendingTabCleanup, handle)
		i.retireRemoteCloseLocked(rh)
		i.UpdatedAt = updatedAt
		i.mu.Unlock()
		return CommittedTabClose{}, err
	}
	i.dropAdoptedIntentsLocked(tabID)
	i.mu.Unlock()

	defer i.lockTeardown(tab.ID)()
	teardownErr := i.closeRemovedTab(tab)
	if teardownErr != nil || (handle == nil && rh == nil) {
		// Unconfirmed: the handle stays, and the daemon's startup sweep (tmux) or
		// status sweep (off-box) owns the retry. Nothing to settle for a tab that
		// staged no handle either.
		return CommittedTabClose{TeardownErr: teardownErr}, nil
	}
	// Confirmed dead. Retire the handle and hand the caller the projection that
	// records the retirement.
	i.mu.Lock()
	i.retireCleanupLocked(handle, rh)
	settled := i.toInstanceDataLocked()
	i.mu.Unlock()
	return CommittedTabClose{Settled: &settled}, nil
}

// stageTabCleanup returns the cleanup handle a just-removed tab needs, plus the
// pending list with it appended. The handle is nil — and the list unchanged —
// for a tab with no tmux session of its own (web, VS Code, or never started):
// there is no process to leak and no token a later spawn could collide with, so
// recording one would only manufacture a retry against a name that never
// existed.
func stageTabCleanup(pending []TabCleanupData, tab *Tab) (*TabCleanupData, []TabCleanupData) {
	if tab == nil || tab.tmux == nil {
		return nil, pending
	}
	name := tab.tmux.SanitizedName()
	if name == "" {
		return nil, pending
	}
	handle := TabCleanupData{TabID: tab.ID, TmuxName: name}
	return &handle, append(pending, handle)
}

// dropTabCleanup removes handle from pending, matching on the tmux name rather
// than the TabID. The name is what a retry actually targets, and it is the field
// guaranteed unique across the list: uniqueTabTmuxNameReserving reserves pending tokens,
// so no live tab and no other handle can hold the same session name. TabID is
// carried for diagnostics and can be empty on a hand-edited or pre-#1738 record,
// which would leave such an entry unretirable. Returns nil for an emptied list
// so the projection omits the field entirely rather than persisting an empty
// array.
func dropTabCleanup(pending []TabCleanupData, handle *TabCleanupData) []TabCleanupData {
	if handle == nil || len(pending) == 0 {
		return pending
	}
	// Build a fresh slice rather than filtering in place: the staged list can share
	// a backing array with the caller's, and a projection built between the two
	// points holds its own copy only because it was copied eagerly. Rewriting
	// shared storage here would be a silent aliasing bug for one allocation saved.
	var kept []TabCleanupData
	for _, entry := range pending {
		if entry.TmuxName == handle.TmuxName {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// restoredTabCleanup rebuilds the pending-cleanup list from a persisted record,
// dropping entries with no tmux name. Such an entry cannot be targeted by a
// retry or reserved against by a spawn, so keeping it would only make the
// session look permanently un-swept.
func restoredTabCleanup(data []TabCleanupData) []TabCleanupData {
	var pending []TabCleanupData
	for _, entry := range data {
		if entry.TmuxName == "" {
			continue
		}
		pending = append(pending, entry)
	}
	return pending
}

// removeTabLocked detaches idx from the roster and returns the exact tab object
// whose stream/process teardown must continue after i.mu is released.
func (i *Instance) removeTabLocked(idx int) *Tab {
	tab := i.Tabs[idx]
	i.Tabs = append(i.Tabs[:idx], i.Tabs[idx+1:]...)
	i.touchLocked()
	return tab
}

// closeRemovedTab finishes the irreversible half outside i.mu: stream shutdown
// and tmux teardown may block and both can acquire their own locks.
func (i *Instance) closeRemovedTab(tab *Tab) error {
	// End this tab's stream BEFORE its tmux dies — the same order localAgentServer
	// .Kill uses for the session-wide case (brokers first, then the backend), and
	// for the same reason: a subscriber should be told the stream is over rather
	// than left reading a pane that has just been killed out from under it. Run
	// unconditionally, including on the tmux-less paths below, so the notification
	// never depends on how far the teardown gets.
	i.endTabPTYStream(tab.ID)

	if tab.tmux == nil {
		return i.closeOffBoxTab(tab)
	}
	// Pane state deliberately ignored: closing ONE tab touches no worktree, so
	// nothing destructive follows an unknown here. (A Close that fails after the
	// tab was already dropped from i.Tabs above leaks the tmux session — true of
	// every Close failure, not just a timeout, and unchanged by #1917.)
	if _, err := tab.tmux.Close(); err != nil {
		return fmt.Errorf("failed to close tab %q: %w", tab.Name, err)
	}
	return nil
}

// endTabPTYStream shuts down the PTY broker serving the tab with this STABLE id
// (#1738), so its subscribers get a prompt end-of-stream (ErrTabClosed → an exit
// with reason "tab_closed" on the wire) instead of a silent socket that only the
// keepalive eventually reaps (#2136). Sibling tabs keep their own brokers and
// keep streaming.
//
// It reads the CACHED agent-server rather than calling AgentServer(): a session
// nobody has streamed has no cached server and therefore no brokers, so there is
// nothing to notify — and building one here purely to close nothing would be a
// side effect on a teardown path. The cached field is read under i.mu, then
// released before the call: closing a broker takes the agent-server's own lock,
// and the ordering rule is i.mu THEN s.mu, never nested the other way.
func (i *Instance) endTabPTYStream(tabID string) {
	i.mu.RLock()
	as := i.agentSrv
	i.mu.RUnlock()
	if c, ok := as.(tabStreamCloser); ok {
		c.closeTabStream(tabID)
	}
}
