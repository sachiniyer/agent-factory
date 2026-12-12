package session

import "github.com/sachiniyer/agent-factory/session/tmux"

// tabDataLocked projects one roster tab into its serializable TabData — the row
// shape InstanceData.Tabs carries and the agent-server's /v1/agent/tabs roster
// shares (#5571 W4.3), so the snapshot projection and the wire roster cannot
// drift. Caller holds i.mu.
func (i *Instance) tabDataLocked(tab *Tab) TabData {
	td := TabData{ID: tab.ID, Gen: tab.gen, Name: tab.Name, Kind: tab.Kind, Command: tab.Command, URL: tab.URL, Proposal: tab.Proposal}
	if tab.tmux != nil {
		td.TmuxName = tab.tmux.SanitizedName()
	}
	td.SandboxTmux = tab.sandboxTmux
	td.RestoreState = tab.restoreState
	td.Conversation = conversationDataPtr(tab.Conversation)
	if len(tab.Handoffs) > 0 {
		td.Handoffs = append([]AgentHandoff(nil), tab.Handoffs...)
	}
	td.Exit = tab.Exit.data()
	td.AccountScope = tab.accountScope
	return td
}

// tabsIntoDataLocked projects the whole tab roster into data: the ordered tabs,
// the staged-but-undrained rows, and the cleanup handles of tabs already removed.
// Caller holds i.mu.
func (i *Instance) tabsIntoDataLocked(data *InstanceData) {
	// Persist each tab so the full local agent+shell tab list survives a restart
	// (Sachin's hard requirement for #930): on reload FromInstanceData restores
	// each local tab's tmux session by its exact persisted name. An off-box
	// session's fixed Agent tab has no daemon-side tmux, so it serializes with an
	// empty TmuxName and is re-seeded when the AgentServer is launched.
	// Staged-but-undrained rows are persisted in their OWN field. A sandbox recovery
	// that fails BEFORE Launch leaves them only in pendingMetadataTabs, and both
	// failure paths persist whatever this returns — so dropping them loses the tab
	// permanently. Appending them to Tabs is equally wrong: Tabs reserves index 0
	// for the agent, and a failed recovery leaves it empty, so a staged web tab
	// would land in that slot (#3062).
	data.PendingTabs = append(data.PendingTabs, i.pendingMetadataTabs...)
	for _, tab := range i.Tabs {
		data.Tabs = append(data.Tabs, i.tabDataLocked(tab))
	}
	// An archived off-box row is inert, but the web rail still renders its
	// metadata-only tabs as restore placeholders. After a daemon restart those
	// rows live in pendingMetadataTabs, outside the ordered roster by design; make
	// them visible only in the snapshot projection, behind an implicit agent row.
	// ForStorage restores snapshotStorageTabs before writing instances.json, so
	// durability keeps using PendingTabs and never reintroduces the index-0 bug.
	if len(i.pendingMetadataTabs) > 0 {
		data.snapshotTabsProjected = true
		data.snapshotStorageTabs = data.Tabs
		data.Tabs = append([]TabData(nil), data.Tabs...)
		if len(data.Tabs) == 0 {
			data.Tabs = append(data.Tabs, TabData{Name: "agent", Kind: TabKindAgent})
		}
		for _, td := range i.pendingMetadataTabs {
			if !isRestorableRow(td) {
				data.Tabs = append(data.Tabs, td)
			}
		}
	}

	// Cleanup handles for tabs whose roster removal is durable but whose tmux
	// teardown was never confirmed (#2669). Projected alongside Tabs, and from the
	// same critical section, so a snapshot can never show a tab as both gone and
	// untracked: whichever side of the close the read lands on, exactly one of the
	// two lists names the tmux session.
	if len(i.pendingTabCleanup) > 0 {
		data.PendingTabCleanup = append([]TabCleanupData(nil), i.pendingTabCleanup...)
	}
	data.PendingRemoteTabClose = i.remoteCloseDataLocked()
}

// TabsData projects the instance's tab roster as TabData rows — the same shape
// ToInstanceData serializes, agent tab at index 0 — so a peer can consume the
// roster without the rest of the instance record. It is the /v1/agent/tabs
// payload the in-sandbox agent-server reports to the driving daemon (#5571
// W4.3). It does NOT refresh process-exit evidence: stampTabExit runs on
// restore/attach paths, and the roster endpoint runs RecordTabExits
// first — the separation keeps a pure read a pure read.
func (i *Instance) TabsData() []TabData {
	i.mu.RLock()
	defer i.mu.RUnlock()
	out := make([]TabData, 0, len(i.Tabs))
	for _, tab := range i.Tabs {
		out = append(out, i.tabDataLocked(tab))
	}
	return out
}

// restoreLocalTabs rebuilds a local instance's tab list from persisted data.
//
//   - New format (data.Tabs present): each tab is reconstructed in order, and
//     any tab with a persisted tmux name is bound to that exact session so
//     LocalBackend.Start can reconnect it across a restart.
//   - Legacy format (no data.Tabs, written before #930 PR 2): synthesize the
//     single Agent tab from the legacy TmuxName/Program — keeping the EXACT
//     legacy tmux name so an existing live agent session survives the upgrade.
//     No shell tab is synthesized: terminal tabs are on-demand only (#1100).
func restoreLocalTabs(instance *Instance, data InstanceData) {
	if len(data.Tabs) > 0 {
		for idx, td := range data.Tabs {
			kind := tabKindForData(td.Kind)
			var ts *tmux.TmuxSession
			if td.TmuxName != "" {
				ts = restoreTmuxSession(td.TmuxName, tabProgram(kind, td.Command, data.Program))
				// Keep the restored handle consistent with a fresh process
				// tab's: the flag only matters if Start is ever invoked, and
				// after #4479 nothing invokes it — but the invariant costs
				// nothing and keeps a future Start caller honest.
				if ts != nil && kind == TabKindProcess {
					ts.SetRemainOnExit()
				}
				// Anchor coverage (#7435 R6): the persisted runtime pair names
				// the AGENT pane root (the tab at index 0 is the agent's), so
				// it seeds that tab's evidence — a session whose pane vanishes
				// before any live resolution still proves its cohort instead
				// of wedging the sweep on no evidence.
				if ts != nil && idx == 0 && kind == TabKindAgent {
					ts.SeedPaneRootEvidence(data.RuntimePID, data.RuntimeStartID)
					ts.SeedServerEvidence(data.RuntimeServerSocket, data.RuntimeServerPID,
						data.RuntimeServerStartID, data.RuntimeServerSessionID, data.RuntimeServerPIDNS)
				}
			}
			var conversation AgentConversationData
			if td.Conversation != nil {
				conversation = *td.Conversation
			} else if idx == 0 && data.AgentConversation != nil {
				conversation = *data.AgentConversation
			}
			// Backfill a stable id for a legacy tab persisted before #1738 (no id):
			// mint one now so the restored tab is addressable by a stable id from
			// this load forward (rollforward, mirroring the InstanceData.ID backfill).
			id := td.ID
			if id == "" {
				id = newTabID()
			}
			var handoffs []AgentHandoff
			if len(td.Handoffs) > 0 {
				handoffs = append([]AgentHandoff(nil), td.Handoffs...)
			}
			instance.Tabs = append(instance.Tabs, &Tab{
				ID:                            id,
				Name:                          td.Name,
				Kind:                          kind,
				Command:                       td.Command,
				URL:                           td.URL,
				Proposal:                      td.Proposal,
				Conversation:                  conversation,
				Handoffs:                      handoffs,
				Exit:                          tabExitFromData(td.Exit),
				gen:                           td.Gen,
				tmux:                          ts,
				accountScope:                  td.AccountScope,
				accountScopeProvenanceUnknown: idx > 0 && kind.HasTmux() && ts != nil && siblingScopeUnknown(data.Account, td.AccountScope),
			})
		}
		return
	}

	// Legacy single-session format: the agent tab keeps its exact legacy name.
	// Reconstruction is not new activity. Build the unpublished instance directly,
	// just as the current-format loop above does, without invoking mutators.
	var ts *tmux.TmuxSession
	if data.TmuxName != "" {
		ts = restoreTmuxSession(data.TmuxName, data.Program)
		// Same seed as the new-format agent tab (#7435 R6): the persisted
		// runtime pair is this exact legacy session's recorded pane root.
		if ts != nil {
			ts.SeedPaneRootEvidence(data.RuntimePID, data.RuntimeStartID)
			ts.SeedServerEvidence(data.RuntimeServerSocket, data.RuntimeServerPID,
				data.RuntimeServerStartID, data.RuntimeServerSessionID, data.RuntimeServerPIDNS)
		}
	} else {
		ts = tmux.NewTmuxSession(data.Title, data.Program)
	}
	instance.Tabs = []*Tab{newAgentTab(ts)}
	if data.AgentConversation != nil {
		instance.Tabs[0].Conversation = *data.AgentConversation
	}
}

// metadataTabsFrom selects the persisted rows whose kind needs nothing from the
// workspace, for a backend whose workspace did not survive the restart.
//
// The agent row is excluded: the backend seeds its own on Launch, bound to the
// live runtime, and a copied record would be a second one with no runtime behind
// it. Every other kind is dropped as before — they describe a worktree and a PTY
// that no longer exist, so a row for them would be an entry every later operation
// fails on.
//
// A VS Code tab is the exception when the runtime's host runs the editor itself
// (caps.RemoteEditor, W5.4): it names no worktree path and binds no PTY, so it is
// metadata off-box and must survive the restart like the other off-box tabs (#6090).
func metadataTabsFrom(data InstanceData, caps Capabilities) []TabData {
	var out []TabData
	for _, td := range data.Tabs {
		kind := tabKindForData(td.Kind)
		if kind == TabKindAgent {
			continue
		}
		// A sandbox's shell/process row with a recorded session is kept so a
		// reattach can hand it back to a restarted agent-server (#6162).
		restorable := (kind == TabKindShell || kind == TabKindProcess) && td.SandboxTmux != "" && td.ID != "" && caps.Workspace == WorkspaceRemote
		if TabKindRequires(kind) != TabNeedsMetadataOnly && !(kind == TabKindVSCode && caps.RemoteEditor) && !restorable {
			continue
		}
		out = append(out, td)
	}
	return out
}
