package daemon

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/proposal"
	"github.com/sachiniyer/agent-factory/session"
)

// CreateTab spawns the requested tab kind in the target session's worktree,
// persists the grown tab list, and returns the resolved tab name plus the tmux
// session it was spawned under (#930 PR 5). The two are
// independent namespaces and diverge after a rename (#1957), so the caller is
// told BOTH rather than left to re-derive the second from the first — see
// CreateTabResponse.TmuxName.
//
// It mirrors CreateSession's discipline: the find+spawn+persist
// runs under the per-repo start lock so a concurrent CreateSession/CreateTab on
// the same repo can't race the tab list or derive a duplicate name. The new tab
// is persisted immediately (ToInstanceData serializes its command + tmux name,
// and restoreLocalTabs reconnects it by exact name on reload) so it survives a
// daemon/af restart — Sachin's hard #930 requirement. Off-box
// instances have no daemon-side worktree from which to spawn a process, shell
// or vscode tab, so admission there follows the instance's capabilities
// (Instance.Capabilities / Capabilities.RefuseTabKind), not a fixed roster:
// docs tabs are always admitted; web tabs on an external target are admitted,
// and on a loopback target only where the runtime has LoopbackRelay (current
// off-box runtimes do); shell and process tabs are admitted only when
// TabManagement is on, which an agent-server lifts by advertising "tab-api"
// (#5571 W4.5) — otherwise they are refused. Also
// rejected for an empty command; there has been no tab-count cap since #3023.
func (m *Manager) CreateTab(req CreateTabRequest) (CreateTabResponse, error) {
	// An empty kind is the default (shell-or-process, per req.Shell), not a kind;
	// every explicit kind resolves through session.ParseTabKindName, the shared
	// vocabulary the CLI validates against, so the two can't drift.
	kind, explicitKind := session.ParseTabKindName(req.Kind)
	if !explicitKind && req.Kind != "" {
		return CreateTabResponse{}, fmt.Errorf("unknown tab kind %q (expected one of %s, or empty)",
			req.Kind, strings.Join(session.TabKindNameList(), ", "))
	}
	isExplicitShell := explicitKind && kind == session.TabKindShell
	if req.Shell && explicitKind && !isExplicitShell {
		return CreateTabResponse{}, fmt.Errorf("shell=true conflicts with explicit tab kind %q", req.Kind)
	}
	// Kind=shell is the strict daemon/API spelling. AddShellTab cannot consume
	// any of these fields, so reject them before session lookup rather than
	// returning success after silently discarding part of the request. Keep the
	// historical empty-Kind + Shell=true shape permissive for compatibility.
	if isExplicitShell {
		if strings.TrimSpace(req.Command) != "" {
			return CreateTabResponse{}, fmt.Errorf("--command is not valid for a shell tab (--kind shell): it runs $SHELL")
		}
		if strings.TrimSpace(req.Name) != "" {
			return CreateTabResponse{}, fmt.Errorf("--name is not valid for a shell tab (--kind shell): its canonical name is \"shell\"")
		}
		if strings.TrimSpace(req.URL) != "" || req.Port != 0 {
			return CreateTabResponse{}, fmt.Errorf("--url/--port are not valid for a shell tab (--kind shell)")
		}
	}
	isShell := req.Shell || isExplicitShell
	isWeb := explicitKind && kind == session.TabKindWeb
	isVSCode := explicitKind && kind == session.TabKindVSCode
	isDocs := explicitKind && kind == session.TabKindDocs
	if isDocs {
		if err := validateDocsTabRequest(req); err != nil {
			return CreateTabResponse{}, err
		}
	} else if strings.TrimSpace(req.Proposal) != "" {
		return CreateTabResponse{}, fmt.Errorf("--proposal is only valid for a docs tab (--kind docs)")
	}
	if !explicitKind && !isShell && strings.TrimSpace(req.Command) == "" {
		return CreateTabResponse{}, fmt.Errorf("a process tab requires a non-empty command (--command)")
	}
	// A vscode tab always edits the session's own worktree, so a target is not
	// just unnecessary but meaningless — reject one rather than silently ignoring
	// it and leaving the caller thinking it took effect.
	if isVSCode {
		if strings.TrimSpace(req.URL) != "" || req.Port != 0 {
			return CreateTabResponse{}, fmt.Errorf("--url/--port are not valid for a vscode tab (--kind vscode): it always opens the session's worktree")
		}
		if strings.TrimSpace(req.Command) != "" {
			return CreateTabResponse{}, fmt.Errorf("--command is not valid for a vscode tab (--kind vscode)")
		}
	}
	// Resolve the web target up front so an invalid URL/port fails fast, before
	// any session lookup or lock. Only loopback targets are reverse-proxied
	// (webtab_proxy.go); an external URL is iframed directly by the web UI.
	var webURL string
	if isWeb {
		target := strings.TrimSpace(req.URL)
		if target == "" {
			if req.Port == 0 {
				return CreateTabResponse{}, fmt.Errorf("a web tab requires a target (--url or --port)")
			}
			portURL, perr := session.WebTabURLForPort(req.Port)
			if perr != nil {
				return CreateTabResponse{}, perr
			}
			target = portURL
		}
		if strings.TrimSpace(req.Command) != "" {
			return CreateTabResponse{}, fmt.Errorf("--command is not valid for a web tab (--kind web); use --url or --port")
		}
		normalized, nerr := session.NormalizeWebTabURL(target)
		if nerr != nil {
			return CreateTabResponse{}, nerr
		}
		webURL = normalized
	}

	// Resolve by stable id first (req.ID), falling back to {Title, RepoID} — the
	// same id-preferring resolution kill/archive/prompt use, so a web tab-create
	// under a cross-repo title collision can't hit the wrong session (#1592 Phase
	// 5 PR7 / the #1678 class). All downstream lock keys and messages use the
	// RESOLVED title, not the (possibly ambiguous) request title.
	instance, repoID, title, _, _, err := m.resolveActionSession(req.ID, req.Title, req.RepoID)
	if err != nil {
		return CreateTabResponse{}, err
	}
	if instance == nil {
		return CreateTabResponse{}, fmt.Errorf("failed to restore instance %q", title)
	}
	// Ask what THIS KIND needs, not whether the session is off-box (#3053). The
	// blanket form refused all four kinds and explained every refusal as a
	// missing worktree, so a web tab — a name and a URL, spawning nothing — was
	// turned away for a requirement it does not have. RefuseTabKind names the
	// requirement that is actually unmet, or admits the tab.
	//
	// The message still names the real reason rather than the old
	// remote_hooks.terminal_cmd knob, which #1592 Phase 4 PR7 deleted — pointing a
	// user at a setting that no longer exists is worse than no advice (#1874).
	effectiveKind := session.TabKindProcess
	switch {
	case isWeb:
		effectiveKind = session.TabKindWeb
	case isVSCode:
		effectiveKind = session.TabKindVSCode
	case isDocs:
		effectiveKind = session.TabKindDocs
	case isShell:
		effectiveKind = session.TabKindShell
	}
	// A paused row carries no capability evidence after a restart: ForStorage
	// scrubs the derived advertisement the suspend projected, and startup
	// reattach deliberately skips paused rows, so nothing re-warms it —
	// refusing a dynamically-gated kind on that blank slate would also block
	// the wake gate below forever. Wake first: the rebind refreshes the
	// bound server's real advertisement, and the refuse then answers
	// honestly. A NON-paused row keeps refuse-first: a refused kind must
	// never pay for a wake it cannot use.
	if instance.IsPaused() {
		if err := m.ensureRemoteAwake(repoID, instance); err != nil {
			return CreateTabResponse{}, err
		}
	}
	if err := instance.Capabilities().RefuseTabKind(effectiveKind, webURL); err != nil {
		return CreateTabResponse{}, fmt.Errorf("cannot create a tab on session %q: %w", title, err)
	}
	if isDocs {
		if err := requireProposal(repoID, req.Proposal); err != nil {
			return CreateTabResponse{}, err
		}
	}
	// Resume a paused row before the spawn reaches its remote (#5571 W11): the
	// kind refusals above are answered from capabilities alone, so a refused
	// kind never wakes the host — an admitted one must. A row woken above is
	// already awake, so this is a no-op on that path.
	if err := m.ensureRemoteAwake(repoID, instance); err != nil {
		return CreateTabResponse{}, err
	}

	// Serialize the tab spawn against an archive/kill/restore teardown+move for
	// this session and reject if it is archived/mid-archive (#1195); see
	// archiveExclusiveTabLock for the op-lock ordering and orphan rationale.
	opLock, instance, err := m.archiveExclusiveTabLock(daemonInstanceKey(repoID, title), instance)
	if err != nil {
		return CreateTabResponse{}, err
	}
	defer opLock.Unlock()

	// Serialize against other create/tab mutations on this repo, mirroring
	// CreateSession, so two concurrent CreateTab calls never derive the same name
	// or interleave a spawn-then-persist with another save.
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()

	// A web tab is pure metadata (a URL, no PTY); a vscode tab is pure metadata
	// too (not even a URL — its code-server is resolved lazily at proxy time); a
	// shell tab runs $SHELL (the TUI `t` mutation, #960 PR 2); a process tab runs
	// the requested command (the CLI/API path, #930 PR 5).
	var tab *session.Tab
	switch {
	case isWeb:
		tab, err = instance.AddWebTab(webURL, req.Name)
	case isVSCode:
		tab, err = instance.AddVSCodeTab(req.Name)
	case isDocs:
		tab, err = instance.AddDocsTab(req.Proposal, req.Name)
	case isShell:
		tab, err = instance.AddShellTab()
	default:
		tab, err = instance.AddProcessTab(req.Command, req.Name)
	}
	if err != nil {
		return CreateTabResponse{}, err
	}

	// Persist through the targeted per-repo writer (persistInstanceData) — the
	// clobber-safe single-writer direction of #960 — rather than a whole-list
	// SaveInstances, which would re-serialize the manager's entire view and was
	// the dual-writer clobber surface PR 4 retires. Mirrors CloseTab.
	data, err := m.persistRow(repoID, instance.ToInstanceData)
	if err != nil {
		// Roll back the just-spawned tab so a persist failure does not leave a
		// live tmux session that vanishes from the tab list on restart. Carry the
		// new tab's ID into rollback rather than assuming it is still the last slot.
		if closeErr := instance.CloseTabByID(tab.ID); closeErr != nil {
			m.warn().Printf("CreateTab %q: rolling back unpersisted tab failed: %v", title, closeErr)
			// The rollback could not prove the spawned tmux session absent, so a
			// live tab may survive with a cleanup handle retained in memory. That
			// is a landed side effect, not an untouched failure (#3237): report it
			// committed and hand back the minted identity so the caller can
			// explain or target the survivor. Only a CONFIRMED rollback below
			// keeps the clean, freely retryable shape. The tmux name rides the
			// MESSAGE too, not just the response: the interactive clients render
			// only the warning text, and that name is what an operator targets
			// (#3359 review).
			tmuxName := tabTmuxNameByID(data.Tabs, tab.ID)
			return CreateTabResponse{
					ID: tab.ID, Name: tab.Name, TmuxName: tmuxName,
				}, &mutationCommittedError{err: fmt.Errorf(
					"failed to persist new tab %q, and rolling back its just-spawned tmux session %q could not confirm it closed (%v); the tab may still be live and its cleanup is retained for retry: %w",
					tab.Name, tmuxName, closeErr, err)}
		}
		return CreateTabResponse{}, fmt.Errorf("failed to persist new tab: %w", err)
	}

	// Announce the grown roster (#1812). A tab created by an agent, the CLI, the
	// TUI, or another browser window is a state change like any other, and
	// without this an already-open web client never learns of it: it only
	// re-Snapshots after its OWN mutation, so a quiet session's tab bar stays
	// stale indefinitely. That silently broke the web tab's stated purpose —
	// letting an agent inject a live browser view into the user's screen.
	//
	// The refreshed InstanceData rides on session.updated rather than a new tab.*
	// event: it already carries the full Tabs roster, and every client re-projects
	// the whole session from it (web's upsertSession, the TUI's
	// ReconcileTabsFromData), so this needs no client change. Published after the
	// persist so no client can observe a tab that isn't durable yet, and while
	// still holding the repo start lock so concurrent tab mutations announce in
	// the same order they persisted. publishEvent is non-blocking (disconnect-slow), so
	// a wedged subscriber can't stall the mutation.
	m.publishEvent(agentproto.EventSessionUpdated, data)
	// Report the tmux session the tab actually spawned under, read out of the very
	// snapshot that was just persisted and keyed on the tab's STABLE ID — not on
	// its ordinal (which any concurrent close shifts) and not by re-deriving
	// "<agent>__<name>", which is the assumption #1957 retired. Empty for a
	// tmux-less kind (web, vscode), which is the honest answer for them.
	return CreateTabResponse{
		ID: tab.ID, Name: tab.Name, TmuxName: tabTmuxNameByID(data.Tabs, tab.ID),
	}, nil
}

// publishShellExitEdge is KickShellExitProbe's onChanged for a local instance:
// a probe pass that stamped (or un-stamped) a shell row publishes the refreshed
// projection under the repo ordering lock the other roster publishers hold
// (repoStartLock, CreateTab's ordering contract) and the row-write lock the
// admission-class whole-row writers hold — the row-write protocol of #6210/#6211
// — so the event announces in the same order the roster mutations persisted and
// a late pass can never regress a fresher admission write
// (restore/recover/limit-resume/settlement) with its older snapshot. The tracked
// check, taken inside the same hold, keeps a pass that outlived its session from
// re-adding a killed row: m.instances maps a key to THE instance object, so
// identity decides "still tracked", never a surviving title (#7944 review).
//
// The row-write lock is held from the fence re-check through the write, mirroring
// persistPollChangeWithIdleEvidence: the admission writers
// (persistUnderAdmission, persistSettlementUnderAdmission, rebuildTeardownNotify)
// deliberately bypass repoStartLock (#6197), so without the row lock a restore's
// targeted write could land between this snapshot and the persist and this older
// whole-row snapshot (persistInstanceData replaces the matched row wholesale)
// would then overwrite it. The fence re-check cedes to an in-flight op the same
// way the poll does — the op's executor owns the durable row, and ForStorage
// strips the transient op axis, so persisting here would store a pre-/mid-op
// snapshot and regress the op's checkpoints across a daemon exit. Ceding only
// defers the roster announcement; the next poll or snapshot re-projects the
// stamp.
//
// The callback runs on the probe goroutine, so a blocked repoStartLock stalls
// a background pass, never the poll loop or a snapshot. Persist-then-publish
// mirrors CreateTab's order so no client reads a stamp that isn't durable.
func (m *Manager) publishShellExitEdge(key string, inst *session.Instance) {
	repoID, _ := splitDaemonInstanceKey(key)
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()

	m.mu.Lock()
	tracked := m.instances[key] == inst
	m.mu.Unlock()
	if !tracked {
		return
	}

	// Hold the row-write lock from the snapshot through the write, the same span
	// as persistPollChangeWithIdleEvidence, so an admission writer that bypasses
	// repoStartLock cannot land a fresher row between this snapshot and the
	// persist (#6210).
	rowLock := m.rowWriteLockForRepo(repoID)
	rowLock.Lock()
	data := inst.ToInstanceData()
	// Cede to an in-flight op: the op's executor owns the durable row, and
	// persisting a pre-/mid-op snapshot could regress the op's checkpoints.
	if data.InFlightOp != session.OpNone {
		rowLock.Unlock()
		return
	}
	err := persistInstanceData(repoID, data)
	rowLock.Unlock()
	if err != nil {
		m.warn().Printf("shell-exit edge for %q could not persist (%v); publishing the in-memory roster anyway", inst.Title, err)
	}
	m.publishEvent(agentproto.EventSessionUpdated, data)
}

// tabTmuxNameByID returns the persisted tmux session name of the tab with this
// stable id, or "" when it has none (a web/vscode tab) or the id is absent.
func tabTmuxNameByID(tabs []session.TabData, id string) string {
	if id == "" {
		return ""
	}
	for _, td := range tabs {
		if td.ID == id {
			return td.TmuxName
		}
	}
	return ""
}

// closeTabRequestedBy closes a non-agent tab of the target session, kills its
// tmux session, and persists the shrunk tab list (#960 PR 1). It is the
// close-side counterpart of CreateTab. Session resolution, the
// remote/archived/stale-instance guards and the op + repo start locks are
// tabMutationTarget's — the sequence shared with RenameTab/ReorderTab; the
// persist goes through the targeted per-repo writer (persistInstanceData)
// rather than a whole-list SaveInstances, the clobber-safe single-writer
// direction of #960.
//
// Two of those shared steps carry weight specific to closing. The op-lock:
// archive/kill/restore hold it while closing every tab's tmux session, so
// without it closeTabRequestedBy can call TmuxSession.Close on the same object
// concurrently (#1434). The archived guard: archive preserves web tabs so a
// restore can render them again, and a tab-delete against an archived session
// would strip that URL out of the record BEFORE the restore meant to bring it
// back — the very loss the preservation exists to prevent, just moved later
// (#1809).
//
// The tab is resolved by resolveTabTarget, the same precedence every tab verb
// uses: the stable TabID first, then TabName, then TabIndex (#1971). Close is
// where that id earns the most — it is the only DESTRUCTIVE tab verb, so a
// resolve onto a reused name doesn't mislabel a tab, it kills the wrong tmux
// session. The agent tab (index 0) is unclosable — KillSession tears down the
// whole session instead — matching the TUI's `w` rule (handleCloseTab).
// Returns the resolved name of the closed tab. The roster removal is
// committed to disk before irreversible stream/tmux teardown. A persist
// failure restores the exact live tab for retry; otherwise stale disk state
// could respawn a killed tab on a daemon restart (#2669).
//
// requester is the provenance string written to the audit log as who asked to
// close the tab: an HTTP principal and peer for the HTTP surface, "control
// socket" for the net/rpc control surface, or "internal daemon caller" for an
// in-process call. Threaded here from the old CloseTab wrapper by #3337 so the
// close verb stays attributable no matter which surface reaches it.
func (m *Manager) closeTabRequestedBy(req CloseTabRequest, requester string) (string, error) {
	instance, repoID, title, release, err := m.tabMutationTarget(req.ID, req.Title, req.RepoID,
		tabMutationLabels{action: "close a tab", op: "tab close"})
	if err != nil {
		return "", err
	}
	defer release()

	tabs := instance.GetTabs()
	idx, name, err := resolveTabTarget(tabs, title, req.TabID, req.TabName, req.TabIndex)
	if err != nil {
		return "", err
	}
	if idx == 0 {
		return "", fmt.Errorf("the agent tab of session %q can't be closed; kill the session instead", title)
	}

	closedVSCode := tabs[idx].Kind == session.TabKindVSCode
	lastVSCode := closedVSCode
	if closedVSCode {
		for otherIdx, tab := range tabs {
			if otherIdx != idx && tab.Kind == session.TabKindVSCode {
				lastVSCode = false
				break
			}
		}
	}
	targetID, err := stableTabTargetID(tabs[idx], title)
	if err != nil {
		return "", err
	}
	m.info().Printf("CloseTab requested for tab %q (id %s) in session %q (id %s, repo %s) by %s", name, targetID, title, instance.ID, repoID, requester)
	var vscodeKey string
	if lastVSCode {
		// Stop before removing the last durable UI retry handle. An unknown result
		// leaves the tab intact so the user can retry instead of orphaning an editor.
		vscodeKey = daemonInstanceKey(repoID, title)
		m.stopRemoteEditor(instance)
		if err := m.stopVSCodeForInstance(vscodeKey, instance.ID); err != nil {
			return "", fmt.Errorf("cannot close the last VS Code tab because editor teardown could not be confirmed: %w", err)
		}
	}

	// Nothing below may call a locking Instance method from inside the commit
	// callback (it runs under instance.mu), so the remote stop is resolved here.
	stopRemote := func() {}
	if lastVSCode {
		stopRemote = m.remoteEditorStopper(instance)
	}
	committed, err := instance.CloseTabByIDWithCommit(targetID, func(staged session.InstanceData) error {
		// A proxy that resolved the tab before the first stop can still reach
		// editor admission without the session op-lock. Sweep again while the
		// roster is staged but before committing it. An unknown result makes the
		// transaction restore the exact tab, preserving its durable retry handle.
		if lastVSCode {
			// A remote start in flight when the first stop ran can have finished
			// since (#6089); stop it again before the tab is gone for good.
			// Resolved before this callback: it runs under instance.mu.
			stopRemote()
			if err := m.stopVSCodeForInstance(vscodeKey, instance.ID); err != nil {
				return fmt.Errorf("final editor teardown stayed unknown: %w", err)
			}
		}
		if err := persistInstanceData(repoID, staged); err != nil {
			return fmt.Errorf("failed to persist tab close: %w", err)
		}
		// Announce the shrunk roster (#1812) as soon as it is durable. Runtime
		// stream/tmux teardown follows the commit and may block or remain unknown;
		// neither changes the committed roster clients should render.
		m.publishEvent(agentproto.EventSessionUpdated, staged)
		return nil
	})
	if err != nil {
		return "", err
	}
	switch {
	case committed.TeardownErr != nil:
		// The durable decision succeeded, but teardown did not provide evidence
		// that the tmux process is gone. Report that third state in diagnostics
		// without presenting the committed close as retryable: a restart reads the
		// shrunken roster and will not resurrect this tab. The tmux session is not
		// abandoned either — the commit persisted a cleanup handle for it, which the
		// next daemon start sweeps and which reserves its name against a colliding
		// spawn in the meantime (#2669).
		m.warn().Printf("CloseTab %q committed, but runtime teardown could not be confirmed; its cleanup handle (tmux session or sandbox tab) is retained and retried: %v", name, committed.TeardownErr)
	case committed.Settled != nil:
		// Teardown confirmed the session is gone, so retire its cleanup handle on
		// disk. Best-effort by design: a failed write only leaves a handle whose
		// retry harmlessly re-kills an absent session, and turning that into a
		// CloseTab error would report a fully completed close as failed.
		// The parent link is read again under the row-write lock, so a kill
		// that re-pointed it since the commit is not undone (#8914).
		if _, err := m.persistRow(repoID, func() session.InstanceData {
			settled := *committed.Settled
			settled.ParentID = instance.TreeNode().ParentID
			return settled
		}); err != nil {
			m.warn().Printf("CloseTab %q completed, but clearing its tmux cleanup handle failed; the next daemon start will retry the (already finished) teardown: %v", name, err)
		}
	}
	return name, nil
}

// credentialBearingHandoffSiblings names the sibling tabs a descoping handoff
// would leave running under the dropped account's environment: every
// tmux-backed tab spawned with the scoped environment, and the VS Code editor,
// which the same account injection launches. The agent tab is excluded — the
// swap restarts it under the new environment — and web tabs carry no process
// environment at all. Used by the handoff admission that refuses to split one
// session's identity across two account environments (#4430 review round 2).
func credentialBearingHandoffSiblings(instance *session.Instance) []string {
	var names []string
	for idx, tab := range instance.GetTabs() {
		if idx == 0 {
			continue
		}
		if tab.Kind.HasTmux() || tab.Kind == session.TabKindVSCode {
			names = append(names, tab.Name)
		}
	}
	return names
}

// instanceHasVSCodeTab reports whether any of instance's tabs is still a VS Code
// tab, i.e. whether its editor is still needed.
func instanceHasVSCodeTab(instance *session.Instance) bool {
	for _, tab := range instance.GetTabs() {
		if tab.Kind == session.TabKindVSCode {
			return true
		}
	}
	return false
}

// validateDocsTabRequest refuses the fields a docs tab cannot use, before any
// session lookup.
func validateDocsTabRequest(req CreateTabRequest) error {
	if strings.TrimSpace(req.Proposal) == "" {
		return fmt.Errorf("a docs tab requires a proposal (--proposal <slug>)")
	}
	if err := proposal.ValidateSlug(req.Proposal); err != nil {
		return err
	}
	if strings.TrimSpace(req.URL) != "" || req.Port != 0 {
		return fmt.Errorf("--url/--port are not valid for a docs tab (--kind docs)")
	}
	if strings.TrimSpace(req.Command) != "" {
		return fmt.Errorf("--command is not valid for a docs tab (--kind docs)")
	}
	return nil
}

func requireProposal(repoID, slug string) error {
	store, err := proposal.Open(repoID)
	if err != nil {
		return err
	}
	return store.RequireSlug(slug)
}
