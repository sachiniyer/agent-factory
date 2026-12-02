package app

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/overlay"
)

// The cross-repo project list the ctrl+p switcher and the sidebar Projects
// section share: the buildProjectList* derivation unions the daemon's session
// snapshot with the project registry and the root_agents opt-ins into ranked,
// counted overlay.Project rows, and the refreshSidebarProjects*/applySidebarProjects
// funnel installs (or merges, under a degraded read) the built list into the
// Projects section. The picker's verbs and the switch commit live in
// switch_project.go; the merge's row plumbing lives in sidebar_projects.go.
// projectSnapshotFetchTimeout bounds the cross-repo snapshot read the project
// picker and the Projects section make synchronously on the event loop. It is
// deliberately short — the loop is parked for up to this long — where
// rebindConflictRefreshTimeout bounds the same fetch off-loop and can afford
// ten seconds. A var so tests can shrink it.
var projectSnapshotFetchTimeout = 3 * time.Second

// buildProjectListWithSnapshotStatus derives the project list with zero
// config: it fetches the daemon's cross-repo session snapshot and groups it by
// repo root for the session counts, then unions in the root_agents opt-ins and
// the active project. Used where the list is wanted NOW — the ctrl+p picker
// and the Projects section's synchronous refresh (launch, project switch,
// add/delete/rebind completion); the background poll rebuilds the section from
// buildProjectListFrom on data it already fetched off-loop.
//
// The second return covers only the registry read. The third is the snapshot
// fetch's error, a first-class degraded state of its own: the union still
// renders (registry, active root, root_agents), but every project's
// SessionCount/InPlaceCount in it is silently zeroed, so a confirm dialog built
// from those counts can claim "It has no live sessions" for a project whose
// live sessions the daemon will still archive and tear down (#1973/#1985).
// Every caller feeds a destructive `D` — the picker's and the section's — so
// there is deliberately no variant that drops it (#7180: the one that did was
// how the section lost the gate).
func (m *home) buildProjectListWithSnapshotStatus() ([]overlay.Project, bool, error) {
	return m.buildProjectListWithSnapshotStatusResolving(nil)
}

// buildProjectListWithSnapshotStatusResolving is buildProjectListWithSnapshotStatus
// with extra paths resolved in the same phase as its registry read, for a caller
// that compares them right after (the rebind reply's follow).
func (m *home) buildProjectListWithSnapshotStatusResolving(extra []string) ([]overlay.Project, bool, error) {
	// This runs on the bubbletea event loop (Ctrl+P, launch, project switch,
	// add/delete/rebind completion), and the local daemon transport bounds only
	// the dial, so a daemon that accepts the connection and never answers would
	// park Update — key input, repaint and the Ctrl+C hard exit with it — until
	// the process is killed (#6045). The deadline rides the transport read, and
	// its expiry lands in the same degraded-snapshot path as any failed fetch.
	ctx, cancel := context.WithTimeout(context.Background(), projectSnapshotFetchTimeout)
	defer cancel()
	data, skipped, err := allReposSnapshotFetcher(ctx)
	if err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("no answer from the daemon within %s: %w", projectSnapshotFetchTimeout, err)
		}
		log.WarningLog.Printf("project list: failed to list cross-repo sessions: %v", err)
		data = nil
	} else {
		// The all-repos reply's skipped set is the completeness witness for the
		// very counts this list displays (#6986): carry it into the retained
		// set, from the same response the rows came from. A failed fetch keeps
		// the last set — over-cautious beats claiming a partial list is whole.
		m.applySkippedRepos(skipped)
	}
	projects, registryDegraded, _ := m.buildProjectListFromCountedResolving(data, extra)
	return projects, registryDegraded, err
}

// buildProjectListFrom derives the project list from an already-fetched cross-repo
// session snapshot: it groups the sessions by repo root for the counts, then
// unions in the root_agents opt-ins and the active project so repos with no live
// session still appear. Names are the repo basename; ties break by root. Split
// out from buildProjectListWithSnapshotStatus so the background poll can reuse
// the all-repos data it already fetched off-loop rather than issuing a second
// daemon RPC.
// The second return reports a DEGRADED registry read (#3298): the union can
// still render from the other sources, but presenting it as complete would be
// a failed read shown as an empty result — every registered sessionless
// project silently vanishes from the picker. Callers surface the degradation.
func (m *home) buildProjectListFrom(data []session.InstanceData) ([]overlay.Project, bool) {
	projects, registryDegraded, _ := m.buildProjectListFromCounted(data)
	return projects, registryDegraded
}

// buildProjectListFromCounted is buildProjectListFrom, also reporting the
// resolution budgets the poll opened — one per uncached path, in the order they
// were opened (#3710).
//
// The ledger is here rather than at resolveProjectPaths because the budgets are
// a property of the POLL: this is what reads the durable registry before it
// resolves anything, so that every candidate the registry names is uncached and
// budgeted in the same round as the snapshot's own paths. A test asserting that
// one stalled path did not spend a healthy one's opportunity has to see the
// round the poll actually opened, not one it assembled for itself.
func (m *home) buildProjectListFromCounted(data []session.InstanceData) ([]overlay.Project, bool, []projectPathProbeBudget) {
	return m.buildProjectListFromCountedResolving(data, nil)
}

// buildProjectListFromCountedResolving reads the registry ON the loop — with
// extra resolved in the same phase — and derives the list from that read. It is
// the read a refresh the user's own action triggers makes; the poll derives from
// the view it read off the loop instead (refreshSidebarProjectsFromPoll).
func (m *home) buildProjectListFromCountedResolving(data []session.InstanceData, extra []string) ([]overlay.Project, bool, []projectPathProbeBudget) {
	if isRemoteTarget() {
		projects, degraded := m.buildRemoteProjectList(data)
		return projects, degraded, nil
	}
	return m.buildProjectListFromView(data, m.readRegistryViewOnLoop(extra))
}

// buildProjectListFromView derives the project list from the session snapshot
// and one registry view: the registry's records, and the canonical spelling of
// every root and root_agents key, all read before anything here runs. It reads
// neither the registry nor any root's spelling itself (#7397 review R1).
func (m *home) buildProjectListFromView(data []session.InstanceData, view *projectRegistryView) ([]overlay.Project, bool, []projectPathProbeBudget) {
	type projectAggregate struct {
		root         string
		rootPriority int
		count        int
		inPlace      int
	}
	projectsByID := map[string]*projectAggregate{}

	// The durable registry was read before resolving any paths, so every
	// uncached candidate can start its bounded Git probe together. A single
	// stalled path must not consume the entire opportunity of an inactive
	// worktree that comes later in the snapshot or registry.
	registryDegraded := false
	registeredProjects := view.projects
	if view.err != nil {
		registryDegraded = true
		log.WarningLog.Printf("failed to read the project registry for the switcher: %v", view.err)
		registeredProjects = nil
	}
	paths := make([]string, 0, len(data)+len(registeredProjects)+1)
	for _, d := range data {
		if !session.IsArchivedData(d) && d.Worktree.RepoPath != "" {
			paths = append(paths, d.Path)
		}
	}
	for _, project := range registeredProjects {
		if !project.PathExists {
			// Absence is stronger than the short cache TTL: discard the cached
			// spelling immediately so it cannot override a surviving worktree.
			delete(m.projectPathResolutions, project.Root)
		}
		paths = append(paths, project.Root)
	}
	if m.appConfig != nil {
		for path := range m.appConfig.RootAgents {
			paths = append(paths, config.ExpandTilde(path))
		}
	}
	paths = append(paths, m.repoRoot)
	resolvedPaths, probeBudgets := m.resolveProjectPaths(paths)
	resolvePath := func(path string) projectPathResolution { return resolvedPaths[path] }
	ensure := func(resolved projectPathResolution, priority int) *projectAggregate {
		if resolved.id == "" || resolved.root == "" {
			return nil
		}
		aggregate := projectsByID[resolved.id]
		if aggregate == nil {
			aggregate = &projectAggregate{}
			projectsByID[resolved.id] = aggregate
		}
		if aggregate.root == "" || priority > aggregate.rootPriority {
			aggregate.root = resolved.root
			aggregate.rootPriority = priority
		}
		return aggregate
	}

	// inPlace counts the subset of each repo's live sessions that delete-project
	// tears down instead of archiving (#1973). Keyed off the SAME predicate the
	// daemon applies in deleteProject — Instance.IsExternalWorktree(), which is
	// exactly Worktree.ExternalWorktree on the wire (ToInstanceData sets it from
	// gitWorktree.IsExternalWorktree(), and both read false when no worktree is
	// attached). Deriving it here, from the snapshot that already yields the
	// total, keeps the dialog's split as faithful as the count beside it.
	for _, d := range data {
		// Only LIVE sessions define an "active project" (#1735): a repo whose
		// sessions are all archived is not an active project — its archived rows
		// live in the sidebar's Archived group and are restorable, which brings
		// the project back. This is what makes delete-project (archive every live
		// session) drop the repo from the list, and restore re-add it.
		if session.IsArchivedData(d) {
			continue
		}
		identityPath := d.Worktree.RepoPath
		if identityPath == "" {
			continue
		}
		// RepoPath is the durable recorded identity. Hash it without walking
		// through Git so a deliberately retained pre-#3358 row cannot be adopted
		// by an enclosing, unrelated repository merely because its old parent
		// path now resolves there.
		identity := projectPathResolution{
			id: config.RepoIDFromRoot(filepath.Clean(identityPath)), root: filepath.Clean(identityPath),
		}
		// Path is the requested operational workspace. Prefer it only when Git
		// proves it belongs to the session's recorded identity; this collapses a
		// bare.git identity and bare-wt workspace into one selectable project
		// without letting an unrelated stale path relabel the row (#3358).
		workspace := resolvePath(d.Path)
		if workspace.id != identity.id {
			workspace = identity
		}
		aggregate := ensure(workspace, 1)
		if aggregate == nil {
			continue
		}
		aggregate.count++
		if d.Worktree.ExternalWorktree {
			aggregate.inPlace++
		}
	}

	// The #2456 union: derived (live sessions above) ∪ registry ∪ root_agents. The
	// registry (config.ListProjects, the #2355 durable project store the daemon writes
	// via RegisterProject) is what NEW adds land in; the root_agents opt-in is kept in
	// the union for repos registered before the add-verb rewire, so an existing opt-in
	// keeps its switcher entry. Both are on-disk config read in-process here, exactly
	// as the counts above come from the daemon's session snapshot passed in.
	// A registration is a durable claim about a PATH, so it may only lend a
	// repository's identity to the union once Git vouches for that exact
	// workspace and its checkout marker (#3358 review). Without the proof a
	// registered nested checkout that lost its .git metadata, or a path taken
	// over by another checkout, resolves upward into an unrelated enclosing
	// repository and merges its row here — where switching opens that foreign
	// checkout and delete-project aims at its sessions and root-agent state.
	//
	// An unproven entry is not dropped: it falls back to the identity hashed
	// from its own recorded root, exactly as a retained session row does above,
	// so a registered project on a stalled or missing checkout keeps its own
	// row instead of vanishing or borrowing an ancestor's.
	provenRegistryIDs := m.resolveRegisteredProjectIdentities(registeredProjects)
	// registryRecordByRow maps each registry record to the row id the union
	// below assigns it — the resolved repo id when Git proves the recorded
	// root, else the reconciled recorded identity (the same split the union
	// makes). It is what lets a row carry the record's prj_… id — what `b`
	// rebinds — and its path_exists flag, so the picker can offer rebind only
	// where there is a registration to move and flag a checkout that is gone.
	registryRecordByRow := make(map[string]config.Project, len(registeredProjects))
	// recordedIdentities remembers which identity each registry row lent to a
	// path, so the root_agents union below can ask rather than re-hash.
	recordedIdentities := make(map[string]string, len(registeredProjects))
	for _, project := range registeredProjects {
		if project.Root == "" {
			continue
		}
		resolved := resolvePath(project.Root)
		provenID, proven := provenRegistryIDs[project.Root]
		rootPriority := 2
		switch {
		case proven:
			resolved.id = provenID
		default:
			// IDENTITY and ROOT SPELLING are separate decisions here, and an
			// unproven row answers them differently.
			//
			// Its identity is the one it RECORDED, never a hash of its path
			// (#3530 review id 3914971730): hashing splits the row from
			// sessions stored under the real id — most visibly once a bare
			// repository's linked worktree disappears — and for a legacy row
			// with nothing recorded it recreates the real/invented collision
			// this change removes.
			//
			// Its path, though, is exactly what could not be verified, so it
			// must not outrank a live workspace for the spelling the user is
			// shown: a vanished or replaced registry root would otherwise
			// relabel a project with a directory that is no longer there.
			// Below session priority, but still above nothing — a registered
			// project with no sessions is still named by its recorded root.
			resolved = projectPathResolution{
				id: config.ReconciledRepoIDForProject(project), root: filepath.Clean(project.Root),
			}
			rootPriority = 0
		}
		// Keyed by the CANONICAL spelling: a root_agents key is written by a
		// human, through whatever symlink they had, while a record stores the
		// path registration resolved (#2110's rule — macOS `/var` ->
		// `/private/var` makes the two unequal every time).
		//
		// The spelling was resolved with the registry read, through the BOUNDED
		// resolve (fsprobe.ResolveForCompare), so a project root on a stalled
		// mount (NFS/FUSE/dead sshfs) has already degraded to its cleaned
		// spelling instead of hanging the event loop this derivation runs on
		// (#7272).
		recordedIdentities[view.spellings.canonical(project.Root)] = resolved.id
		registryRecordByRow[resolved.id] = project
		ensure(resolved, rootPriority)
	}
	if m.appConfig != nil {
		for path := range m.appConfig.RootAgents {
			expanded := config.ExpandTilde(path)
			resolved := resolvePath(expanded)
			// A root_agents key is a PATH, and an unresolvable one falls back
			// to its own hash — which is no longer any project's identity now
			// that a registered project is addressed by the identity it
			// RECORDED (#3530 review id 3916912933). Unioned under that hash it
			// becomes a second row for one project: zero sessions, nothing to
			// open, and a delete that is refused because delete-project
			// normalizes the same path back to the recorded identity.
			//
			// Only the FALLBACK defers to the record. A key whose path Git
			// still resolves belongs to the repository actually there, exactly
			// as rootAgentKeyMatchesRepo reads it — availability is not
			// identity, and a stale row must not claim a live checkout.
			//
			// The active workspace is excluded explicitly: its resolution is
			// pre-seeded from the identity opening the home already
			// established, so it carries no probe timestamp and would
			// otherwise look like a fallback.
			priority := 2
			// Only a probe that ANSWERED "not a repository" may hand this key
			// to a registry row (#3530 review id 3918120760). A timed-out probe
			// leaves resolvedAt zero exactly as a genuinely absent path does,
			// and the daemon will apply this key to whatever repository is
			// actually there — so deferring on an unanswered probe hides a live
			// occupant behind a stale row and sends delete-project an
			// inconsistent id/path pair.
			if resolved.answeredNotARepo && expanded != m.repoRoot {
				if recorded, ok := recordedIdentities[view.spellings.canonical(expanded)]; ok && recorded != "" {
					resolved.id = recorded
					// Identity and root SPELLING are separate decisions, the
					// same split an unproven registry row makes above (#3530
					// review id 3917445677). This key's path is the one that
					// could not be resolved, so it must not outrank a live
					// session's workspace for what the user is shown and
					// switched to — the row would collapse correctly and then
					// name a directory that is not there.
					priority = 0
				}
			}
			ensure(resolved, priority)
		}
	}
	// The active workspace is the best selectable spelling and wins over a
	// registry or session snapshot that names another linked worktree.
	ensure(resolvePath(m.repoRoot), 3)

	projects := make([]overlay.Project, 0, len(projectsByID))
	for repoID, aggregate := range projectsByID {
		projects = append(projects, overlay.Project{
			RepoID:       repoID,
			Name:         filepath.Base(aggregate.root),
			Root:         aggregate.root,
			SessionCount: aggregate.count,
			InPlaceCount: aggregate.inPlace,
		})
	}
	sort.Slice(projects, func(i, j int) bool {
		if projects[i].Name != projects[j].Name {
			return projects[i].Name < projects[j].Name
		}
		return projects[i].Root < projects[j].Root
	})
	for i := range projects {
		if rec, ok := registryRecordByRow[projects[i].RepoID]; ok {
			projects[i].RegistryID = rec.ID
			projects[i].RegistryRoot = rec.Root
			projects[i].RegistryCheckoutID = rec.CheckoutID
			projects[i].MissingPath = !rec.PathExists
		}
	}
	return projects, registryDegraded, probeBudgets
}

// refreshSidebarProjects rebuilds the bottom Projects section from the same
// cross-repo discovery the ctrl+p picker uses
// (buildProjectListWithSnapshotStatus). Pushed at launch and on project switch
// (paths that fetch synchronously).
//
// A failed snapshot fetch takes the poll's error path (#7180): the list it
// built carries zeroed counts and none of the session-derived rows, and
// installing it wholesale would wipe the counts the section last observed and
// replace them with zeros nobody counted. The merge keeps the last-known rows,
// and the section is marked degraded so `D` does not consent on them either.
func (m *home) refreshSidebarProjects() {
	m.refreshSidebarProjectsResolving(nil)
}

// refreshSidebarProjectsResolving is refreshSidebarProjects with extra paths
// resolved in the same phase as its registry read (the rebind reply's follow).
//
// A failed snapshot fetch takes the poll's error path (#7180), and so does a
// LANDED snapshot whose registry read degraded: the fresh list then holds only
// live session rows (the registry union is empty), and installing it wholesale
// would drop every registered project with no live sessions — a read that
// cannot prove absence — and overwrite the merge shadow a later failed-snapshot
// poll reads from. The merge preserves the registry-backed rows instead, while
// the landed session snapshot still replaces the session half at once, so the
// synchronous path's "show that action's result at once" is preserved.
// TestSyncRefreshDegradedRegistryKeepsRegistryRows pins this funnel.
func (m *home) refreshSidebarProjectsResolving(extra []string) {
	projects, registryDegraded, snapshotErr := m.buildProjectListWithSnapshotStatusResolving(extra)
	if snapshotErr != nil || registryDegraded {
		// The on-loop refresh is by construction post-mutation — its fetch
		// began after any tombstone was recorded — so the current sequence is
		// its observation point.
		m.applySidebarProjects(projects, registryDegraded, snapshotErr, m.projectMutationSeq)
		return
	}
	m.setSidebarProjects(projects, registryDegraded)
}

// setSidebarProjects installs a row set whose session snapshot LANDED: it
// records the applied rows in sidebarProjects (the merge source a later
// session-snapshot failure reads) and clears the degraded-snapshot mark before
// rendering them. A row set built after a failed fetch goes through
// applySidebarProjects instead, which merges and sets the mark.
func (m *home) setSidebarProjects(projects []overlay.Project, registryDegraded bool) {
	m.sidebarProjects = projects
	m.sidebarSnapshotDegraded = false
	m.projects.SetProjects(m.projectRows(projects))
	m.projects.SetDegraded(registryDegraded)
	if !registryDegraded {
		// The on-loop sync refresh is by construction post-mutation — its fetch
		// began after any tombstone was recorded — so the current sequence is
		// its observation point. The seq comparison alone would clear every
		// tombstone; the in-flight gate retains any a pre-mutation poll still
		// in flight could re-introduce the deleted repo's pre-delete rows for
		// (#7522 review).
		m.clearGoneProjectRows(m.projectMutationSeq)
	}
	m.syncProjectsHint()
}

// refreshSidebarProjectsFromSnapshot rebuilds the Projects rows from the all-repos
// session snapshot the background poll already fetched off-loop, so the always-
// visible counts stay live when sessions change in ANOTHER repo — without a
// second on-loop daemon RPC. A fetch error leaves the last-known rows intact
// (like handleSnapshot/refreshTasks). The reply's skipped set rides the same
// response (#6986): on success it replaces the retained set — rows and their
// completeness verdict from one snapshot — and on error the last set stands,
// never cleared by a hiccup. Returns whether the visible rows changed.
func (m *home) refreshSidebarProjectsFromSnapshot(data []session.InstanceData, skipped []daemon.SkippedRepo, fetchErr error, observedAtSeq uint64) bool {
	return m.refreshSidebarProjectsFromPoll(data, skipped, fetchErr, nil, observedAtSeq)
}

// refreshSidebarProjectsFromPoll is refreshSidebarProjectsFromSnapshot for the
// poll, whose registry view was read off the loop with its snapshot
// (fetchSnapshotCmd): the rows are built from that view while it is current, so
// the poll touches neither the registry nor any root's spelling on the loop
// (#7397). A nil view — a message built without one — reads on the loop.
func (m *home) refreshSidebarProjectsFromPoll(data []session.InstanceData, skipped []daemon.SkippedRepo, fetchErr error, polled *projectRegistryView, observedAtSeq uint64) bool {
	changed := false
	if fetchErr == nil {
		changed = m.applySkippedRepos(skipped)
	}
	var projects []overlay.Project
	var registryDegraded bool
	if isRemoteTarget() {
		projects, registryDegraded = m.buildRemoteProjectList(data)
	} else {
		projects, registryDegraded, _ = m.buildProjectListFromView(data, m.registryViewForPoll(polled))
	}
	return m.applySidebarProjects(projects, registryDegraded, fetchErr, observedAtSeq) || changed
}

// applySidebarProjects pushes an already-built project list into the Projects
// section, for callers that built the list for another consumer too — the
// section and that consumer must describe the SAME registry read (#4888
// review). A fetch error means the SESSION half never answered; the registry
// half may still have read fine, so the section merges the fresh registry
// rows into its last-known set rather than discarding them — a rebind that
// moved a record between polls would otherwise leave the old root on screen
// indefinitely while the poll stays unhealthy (#4888 review). Returns whether
// the visible rows changed.
func (m *home) applySidebarProjects(projects []overlay.Project, registryDegraded bool, fetchErr error, observedAtSeq uint64) bool {
	if fetchErr == nil {
		// A landed snapshot that reports live work for a tombstoned repo
		// retires that repo's deletion tombstone: the session data itself
		// establishes the project is live again, and leaving the tombstone
		// in place would drop the revived row on the next failed snapshot
		// (#7522 review). The observation must POSTDATE the tombstone — a
		// poll created before the delete still carries the repo's pre-delete
		// sessions, which are not a revival (observedAtSeq, #7522 review).
		m.retireGoneProjectRowsForLiveSessions(projects, observedAtSeq)
	}
	// Tombstoned rows never land from the INCOMING set either: a degraded
	// remote registry read re-emits the record from its last-good cache, and
	// a poll created before a delete can still carry the repo's pre-delete
	// session rows (#7522 review).
	projects = m.dropSessionGoneRows(projects, registryDegraded)
	if fetchErr != nil || registryDegraded {
		if fetchErr != nil {
			log.WarningLog.Printf("failed to refresh projects section: %v", fetchErr)
		}
		old := m.sidebarProjects
		if len(old) == 0 {
			// The pane can already hold rows the shadow never recorded —
			// installed before the field existed, or by a direct SetProjects.
			// An unseeded shadow would merge from nil and empty the visible
			// list behind a warning it cannot confirm (#4888 review); the
			// pane's current rows are the last-known set either way.
			old = sidebarProjectRows(m.projects.Projects())
		}
		if fetchErr == nil {
			// The session snapshot landed — only the registry read degraded.
			// Old session rows are stale duplicates of the fresh live ones;
			// only registry-backed rows have absence left unproven.
			old = registryBackedRows(old)
		}
		// Rows this session itself just deleted or rebound ARE proven absent —
		// the session performed the mutations — so the merge's "cannot prove
		// absence" reasoning never applies to them (#7522 review). The rebind
		// tombstone applies only while the registry read cannot establish the
		// record's current binding; a healthy read replaces the row through
		// the merge instead.
		old = m.dropSessionGoneRows(old, registryDegraded)
		if !registryDegraded {
			// A row an earlier degraded apply stripped of its rebind
			// tombstone's identity has nothing left to merge the recovered
			// registration against — the coalesce would graft it on without
			// replacing the row's stale navigable Root. Re-attach the
			// provenance so the merge replaces the row wholesale (#7522).
			old = m.reconcileGoneRebindRows(old, projects)
		}
		projects = overlay.MergePreservingSessionRows(old, projects, registryDegraded)
	}
	if !registryDegraded {
		// A clean registry read states the truth itself; the recorded absences
		// have nothing left to defend and would filter re-registrations — once
		// the landing poll's own observation covers the tombstone AND no
		// pre-mutation fetch is still in flight. A poll that began before the
		// delete carries the deleted repo's pre-delete rows and never covers the
		// tombstone it predates; its tombstone stays to filter that landing
		// (#7522 review).
		m.clearGoneProjectRows(observedAtSeq)
	}
	changed := m.projects.SetProjects(m.projectRows(projects))
	m.sidebarProjects = projects
	// The rows just installed are last-known, not observed, whenever the
	// session half failed — whatever the merge kept, a count on them is no
	// longer one this fetch saw (#7180).
	m.sidebarSnapshotDegraded = fetchErr != nil
	if m.projects.SetDegraded(registryDegraded) {
		changed = true
	}
	m.syncProjectsHint()
	return changed
}
