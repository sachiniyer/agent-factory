package app

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/projectclone"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/overlay"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// showProjectPickerOverlay opens the project switcher (#1461): every repo af has
// seen — the current project, repos with tracked sessions, and the root_agents
// opt-ins — each with its session count, plus a "+ Add project…" affordance for
// registering a new repo on the fly. The picker navigates like the instances
// rail (up/k, down/j over the full list); there is no search.
func (m *home) showProjectPickerOverlay() (tea.Model, tea.Cmd) {
	projects, registryDegraded, snapshotErr := m.buildProjectListWithSnapshotStatus()
	m.projectPickerOverlay = overlay.NewProjectPickerOverlay(projects, m.repoRoot)
	m.projectPickerOverlay.SetDegraded(registryDegraded)
	// Surface the snapshot-fetch failure as a first-class degraded state so
	// the destructive D path can gate on it: a fetch failure zeros every
	// project's live count, and the consent copy reads those counts, so the
	// dialog could otherwise claim "no live sessions" for a project whose
	// live sessions the daemon will still archive and tear down (#1973/#1985).
	m.projectPickerOverlay.SetSnapshotDegraded(snapshotErr != nil)
	if isRemoteTarget() {
		// The picker's registry rows come from the LOCAL config.ListProjects
		// and its path input resolves on THIS filesystem, but a rebind would
		// land on the REMOTE daemon's registry — where the prj_ id likely
		// does not exist, or worse, names a different record. Observation and
		// mutation must come from the same daemon (#3626's rule); until the
		// switcher reads the remote registry too, rebind stays local-only and
		// the remote repair is `af projects rebind` on the daemon host.
		m.projectPickerOverlay.SetRebindDenied("local registry — `af projects rebind` on daemon host")
	}
	m.projectPickerOverlay.SetWidth(60)
	m.layoutProjectPickerOverlay()
	m.state = stateSwitchProject
	return m, nil
}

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

// switchToProjectRoot resolves a Projects-section row's repo root and switches
// the rail to it, reusing the #1461 switchProject path. repoID and checkoutID
// are the row's recorded identity; in local mode repoContextForSelection
// refuses to switch when the checkout at root is not the one the row recorded
// (a stale row whose checkout was replaced, re-initialized in place, or absorbed
// by an enclosing repo), so the rail cannot be silently re-scoped onto a foreign
// checkout. A root that no longer resolves (repo moved/removed) surfaces an
// error rather than silently doing nothing. Switching to the already-active
// project is a no-op inside switchProject.
func (m *home) switchToProjectRoot(root, repoID, checkoutID string) (tea.Model, tea.Cmd) {
	repo, err := m.repoContextForSelection(root, repoID, checkoutID)
	if err != nil {
		return m, m.handleError(fmt.Errorf("cannot open project %q: %w", filepath.Base(root), err))
	}
	return m.switchProject(repo)
}

// handleStateSwitchProject routes key events to the project picker overlay and
// consumes its outcomes: an add request (validate + register + switch), a chosen
// existing project (switch), or a cancel (close).
func (m *home) handleStateSwitchProject(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// A pending rebind makes the picker's form consume every key so nothing can
	// race a second mutation — which would include the always-on Ctrl+C hard
	// exit, leaving a TUI whose daemon call has stalled impossible to quit.
	// Quitting is safe mid-flight: the daemon owns the write, not this process.
	if msg.String() == "ctrl+c" && m.projectPickerOverlay.RebindPending() {
		return m.handleQuit()
	}
	if msg.String() == "D" {
		if proj, ok := m.projectPickerOverlay.HighlightedProject(); ok {
			// The picker's session counts come from the cross-repo snapshot
			// buildProjectListWithSnapshotStatus fetches on Ctrl+P; a fetch
			// failure zeros every project's count, and
			// deleteProjectConfirmMessage's "total == 0" consent branch is "It
			// has no live sessions — it just leaves the projects list" — a
			// destructive action consented to on copy the
			// data behind it never confirmed while the daemon still archives
			// and tears down whatever live sessions actually exist (#1973/#1985).
			// Fail closed like switchProject does on its own snapshot fetch:
			// refuse the verb with a notice and keep the picker open. The user
			// re-opens it (a fresh Ctrl+P triggers a fresh fetch) to retry once
			// the daemon is healthy.
			if m.projectPickerOverlay.SnapshotDegraded() {
				return m, m.handleNotice(deleteProjectUncheckedError(proj.Name,
					"close the picker (Esc) and reopen it (Ctrl+P) to retry"))
			}
			model, cmd := m.handleDeleteProject(ui.SidebarProject{RepoID: proj.RepoID, Name: proj.Name, Root: proj.Root, SessionCount: proj.SessionCount, InPlaceCount: proj.InPlaceCount}, m.projectPickerOverlay.SnapshotDegraded())
			if m.state == stateConfirm && m.confirmationOverlay != nil {
				// Cancel returns to the picker underneath — while it IS still
				// the picker this dialog opened over. A delete completing
				// while the confirmation is open invalidates the retained
				// overlay (invalidateProjectPicker): its rows were captured
				// before that delete and cannot be shown again. The pointer
				// check is how cancel tells its own picker from one the
				// completion tore down; an invalidated one is replaced by a
				// fresh build — the same fetch Ctrl+P performs — so Esc still
				// returns to a picker, just one whose rows postdate the delete,
				// never the captured set that could re-enter the deleted
				// project.
				picker := m.projectPickerOverlay
				m.confirmationOverlay.OnCancel = func() {
					if m.projectPickerOverlay == picker {
						m.state = stateSwitchProject
					} else {
						m.showProjectPickerOverlay()
					}
				}
			}
			return model, cmd
		}
	}

	shouldClose := m.projectPickerOverlay.HandleKeyPress(msg)

	// Add-project submit: validate app-side (the overlay must not shell out to
	// git). An invalid path stays open with an inline error; a valid one is
	// registered and switched to.
	if path, ok := m.projectPickerOverlay.TakeAddRequest(); ok {
		return m.handleAddProject(path)
	}

	// Rebind submit: the overlay stays open while the daemon answers so a
	// rejection is corrected inline, mirroring the add flow's error handling.
	if req, ok := m.projectPickerOverlay.TakeRebindRequest(); ok {
		return m.handleRebindProject(req)
	}

	if !shouldClose {
		return m, nil
	}

	var target *config.RepoContext
	if proj, ok := m.projectPickerOverlay.SelectedProject(); ok {
		repo, err := m.repoContextForSelection(proj.Root, proj.RepoID, proj.RegistryCheckoutID)
		if err != nil {
			m.closeProjectPicker()
			return m, m.handleError(fmt.Errorf("cannot open project %q: %w", proj.Name, err))
		}
		target = repo
	}
	m.closeProjectPicker()
	if target != nil {
		return m.switchProject(target)
	}
	return m, nil
}

// handleAddProject validates a user-entered repo path, switches to it immediately,
// and registers it in the #2355 project registry through the daemon OFF the event
// loop. A path that is not a git repository keeps the overlay open with an inline
// error rather than dismissing the user's typing.
func (m *home) handleAddProject(path string) (tea.Model, tea.Cmd) {
	if projectclone.LooksLikeURL(path) {
		// A git URL (W9.10) is cloned by the DAEMON, on its host, so there is
		// nothing to probe or switch to here: the project appears in the list
		// when the registration lands.
		url := strings.TrimSpace(path)
		if err := projectclone.Validate(url); err != nil {
			m.projectPickerOverlay.SetAddError(err.Error())
			return m, nil
		}
		m.closeProjectPicker()
		return m, func() tea.Msg {
			return projectAddedMsg{root: url, byURL: true, err: registerProjectURLThroughDaemon(url)}
		}
	}
	if isRemoteTarget() {
		return m.handleRemoteAddProject(path)
	}
	repo, err := config.RepoFromPath(config.ExpandTilde(path))
	if err != nil {
		// A probe that never answered says nothing about what the user typed
		// (#3504): tell them it is worth retrying instead of rejecting the path.
		if config.RepoProbeUnanswered(err) {
			// The path the user typed is rendered on the line directly above
			// this one, and the overlay is narrow: repeating it here pushes the
			// actionable half off the end (play-tested — "try again" was the
			// part that truncated).
			m.projectPickerOverlay.SetAddError("could not check — git did not answer; try again")
			return m, nil
		}
		m.projectPickerOverlay.SetAddError(fmt.Sprintf("not a git repository: %s", path))
		return m, nil
	}
	m.closeProjectPicker()
	// Switch NOW (local + fast), and register through the daemon off the event loop —
	// mirroring deleteProjectCmd (#1735). RegisterProject is a daemon round-trip that
	// blocks on the admission-retry window while the daemon warms, so running it inline
	// (as the pre-#2456 root_agents file write did) would freeze the TUI on this
	// keystroke. The switch does not depend on the write: the active project already
	// shows (buildProjectListFrom seeds it from m.repoRoot); the registry write only
	// has to persist for the switcher union and the next launch, and handleProjectAdded
	// refreshes the section when it lands.
	model, switchCmd := m.switchProject(repo)
	return model, tea.Batch(switchCmd, m.addProjectCmd(repo.Root))
}

// addProjectCmd registers a project through the daemon — the single writer (#960) —
// off the event loop (#2456), mirroring deleteProjectCmd, and reports completion. It
// forwards the LOCALLY-resolved absolute root, not the raw input, so a relative path
// cannot re-resolve against the daemon's cwd (#2491). The receiver is unused (like
// deleteProjectCmd's), kept for symmetry with the sibling verb.
func (m *home) addProjectCmd(root string) tea.Cmd {
	return func() tea.Msg {
		return projectAddedMsg{root: root, err: registerProjectThroughDaemon(root)}
	}
}

// handleProjectAdded finalizes an async add-project (#2456). On success it refreshes
// the Projects section so the newly-registered project appears in the switcher union
// even when the repo has no sessions. A failure is NON-FATAL — the switch already
// happened; the registration just won't persist for the next launch — and is surfaced
// as a warning rather than an error box, matching the pre-#2456 best-effort write.
func (m *home) handleProjectAdded(msg projectAddedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil && msg.byURL && !mutationMayHaveLanded(msg.err) {
		// Nothing else on screen says the clone failed, and the user waited on it.
		return m, m.handleError(fmt.Errorf("could not add project %s: %w", msg.root, msg.err))
	}
	if msg.err != nil {
		// A registration that may have landed is re-read rather than assumed
		// either way (#4824): the Projects section shows it if the daemon
		// recorded it, and the message says the outcome is unknown instead of
		// staying silent the way a definite failure does.
		if mutationMayHaveLanded(msg.err) {
			log.WarningLog.Printf("project %s registration outcome unknown: %v", msg.root, msg.err)
			m.refreshSidebarProjects()
			return m, m.handleError(mutationOutcomeError(
				fmt.Sprintf("adding project %s", msg.root), "the projects list", msg.err))
		}
		log.WarningLog.Printf("failed to register project %s in the registry: %v", msg.root, msg.err)
		if isRemoteTarget() {
			// Nothing else happened for the user to see: the remote add does not
			// switch first, so a quiet log line would read as success.
			return m, m.handleError(fmt.Errorf("could not add project %s on the daemon: %w", msg.root, msg.err))
		}
		return m, nil
	}
	m.refreshSidebarProjects()
	return m, nil
}

func (m *home) closeProjectPicker() {
	m.projectPickerOverlay = nil
	m.state = stateDefault
}

// invalidateProjectPicker drops the retained project-picker overlay when an
// async delete completes. The overlay builds its row list once at open time
// (pre-selecting the active project), and nothing on the add/delete/rebind
// completion paths rebuilds it, so a project a mutation just removed would
// remain a selectable row; Enter would then re-commit a switch into the deleted
// project, reviving the zombie active scope the #4741 rescope had just cleared.
//
// "Retained" is broader than "open": a picker launched `D` stays live
// underneath its own delete confirmation (stateConfirm) so cancel can return
// to it — a state-scoped close would skip it there, and the confirmation's
// OnCancel would restore stateSwitchProject over the stale rows (#7525
// review). The overlay is therefore dropped whatever the model's state; the
// state reset fires only when the picker was the visible overlay, leaving a
// confirmation or any other view sitting over it alone. What replaces it — if
// anything — is not decided here: an open picker's user re-opens with Ctrl+P,
// and a cancelled picker-confirmation rebuilds through its OnCancel, both
// landing on rows built after the delete — exactly as the rebind flow's "the
// refreshed list is where the user sees what happened" convention prescribes.
//
// Used by handleProjectDeleted to mirror the rebind flow, which closes the
// picker on every owned async outcome. The delete flow carries no ownership
// token (the rebind flow does), so a delete dispatched from one picker
// invalidates one reopened mid-flight; the race rebuilds from the
// still-current registry and dismisses rather than re-enters, so it is a
// transient dismissal rather than the correctness hazard the invalidation
// prevents.
func (m *home) invalidateProjectPicker() {
	if m.projectPickerOverlay == nil {
		return
	}
	m.projectPickerOverlay = nil
	if m.state == stateSwitchProject {
		m.state = stateDefault
	}
}

// resolveSwitchProjectConfig is the incoming project's config read, a seam so
// tests can stand in a config that cannot be read in time.
var resolveSwitchProjectConfig = config.ResolveConfigForRepo

// commitProjectSwitch re-scopes the running TUI to repo in place (#1461) from
// the snapshot switchProject fetched for it: it flushes the outgoing project's
// view state, tears down its panes (and their live termpane PTYs), resets the
// projection, then re-primes everything — sidebar, tasks, hooks, view state —
// from the new project's snapshot, which the daemon already filters by repoID
// (so the sidebar shows ONLY the new project). New sessions/tabs then target the
// new repoRoot. Everything here is unconditional mutation with no way back, which
// is why it runs only once the fetch has succeeded (#1788).
func (m *home) commitProjectSwitch(repo *config.RepoContext, data []session.InstanceData, skipped []daemon.SkippedRepo) (tea.Model, tea.Cmd) {
	// Fold the incoming project's skipped set into the retained set before the
	// scope flips (#6986): rows and skip state came from the one response, and
	// a skipped project just entered must never look like a clean empty one.
	m.mergeSkippedReposFor(repo.ID, skipped)

	// Persist the OUTGOING project's pane/selection state under its still-current
	// repoID before anything changes.
	m.flushTUIViewStateBestEffort()

	// Close every open pane (releasing its live termpane attachment) so no stale
	// pane from the previous project can render against the new repo.
	for _, p := range append([]*store.OpenPane(nil), m.store.OpenPanes()...) {
		m.closePaneWindow(p)
	}
	m.store.ResetInstances()
	m.initialPaneOpened = false
	m.hasLastTUIViewState = false
	// Drop the outgoing project's visibility state so the incoming restore
	// consumes a fresh auto-hide baseline (#1535). closePaneWindow removes each
	// pane from the store but leaves m.visiblePanes pointing at the (now
	// closed) outgoing panes; on the switch path the restore-time relayout
	// runs at REAL terminal dimensions — not the (0,0)→fallback→nil the
	// cold-launch contract assumes — so a non-empty previousVisible keeps the
	// len(previousVisible)==0 gate in relayout() from firing. The baseline is
	// never consumed, restored panes that do not fit are silently auto-hidden,
	// and the lingering baseline can later raise a misattributed notice on an
	// unrelated fallback→recovery resize. Clearing both fields here makes the
	// switch-path restore behave exactly like cold launch: the first sized
	// relayout sees an empty previousVisible, consumes the baseline the
	// incoming restore seeds, and surfaces the "X hidden — too narrow" notice
	// for any restored pane the terminal cannot fit.
	m.visiblePanes = nil
	m.restoredPaneBaseline = nil

	m.repoID = repo.ID
	m.repoRoot = repo.Root
	m.repoIdentityRoot = repo.IdentityRoot
	m.sidebar.SetProjectName(filepath.Base(repo.Root))
	// The skipped-repo standing line was composed under the outgoing scope —
	// its labels resolve through m.repoID, which only now points at the
	// incoming project. Recompose so an incoming skipped repo names its root.
	m.applyStandingNotice()

	// Re-resolve the new project's default program for future sessions.
	// BranchPrefix and other machine preferences are global-only, so they do not
	// change on switch.
	//
	// m.program is PROJECT-scoped state, so every path out of this block must
	// land on a value derived from the INCOMING project: its own default_program
	// when it sets one, the global default otherwise. What none of them may do is
	// leave the OUTGOING project's program in place — task creation falls back to
	// m.program without re-resolving config and PERSISTS it into tasks.json, so a
	// carried-over value silently runs this project's tasks under the previous
	// project's agent (#2138). Session creation is separately covered:
	// preflightSessionCreate re-resolves and blocks.
	//
	// Every branch below derives the value from config, so it follows config from
	// here on (#4889): a launch --program flag scoped the launch project and is
	// replaced by the incoming project's resolution, exactly as it always was.
	m.programFollowsConfig = true
	if isRemoteTarget() {
		// The project's in-repo config is on the daemon's host. Resolving it
		// from THIS machine would read an unrelated (or absent) file, so the
		// program falls back to the global default and the hooks pane is empty
		// (a hooks save is refused in remote mode).
		if m.appConfig != nil {
			m.program = m.appConfig.DefaultProgram
		}
		m.programUnknown = false
		m.store.SetHookCount(0)
		m.hooksPane.SetCommands(nil)
		m.hooksPane.SetReadOnly(remoteHooksReadOnlyReason())
	} else if resolved, err := resolveSwitchProjectConfig(repo); err == nil {
		// A local project has an on-this-machine checkout, so the hooks pane is
		// editable again — clear any read-only reason registry mode (or, via the
		// remote branch above, a prior remote target) left on it. SetReadOnly("")
		// is a no-op when the pane is already editable, and does not discard.
		m.hooksPane.SetReadOnly("")
		m.programUnknown = false
		// A project that sets no default_program already arrives here as the
		// global default: ResolveConfig seeds DefaultProgram from the global
		// config and only overwrites it with a non-empty in-repo value, and a
		// global config that loaded successfully always carries a valid — hence
		// non-empty — default_program (validateConfig runs it through
		// ValidateProgramEnum, which rejects ""). The empty case is therefore
		// unreachable today; the else keeps the rule above true by construction
		// rather than by that chain of reasoning holding forever.
		if resolved.DefaultProgram != "" {
			m.program = resolved.DefaultProgram
		} else if m.appConfig != nil {
			m.program = m.appConfig.DefaultProgram
		}
		m.store.SetHookCount(len(resolved.PostWorktreeCommands))
		m.hooksPane.SetCommands(resolved.PostWorktreeCommands)
	} else {
		// Same: the incoming local project's checkout is on this machine even
		// though its config could not be read, so the pane is editable (an add
		// would save to the new m.repoRoot). Clear the registry/remote reason.
		m.hooksPane.SetReadOnly("")
		log.WarningLog.Printf("switch project: failed to resolve config for %s: %v", repo.Root, err)
		// Clear the hooks pane so the OUTGOING project's hooks cannot leak into
		// the new project. m.repoRoot already points at the new project, so a save
		// from a stale pane would write the previous project's hooks into this
		// project's in-repo config (#1686). At startup the pane starts empty, so
		// this only matters on an in-place switch.
		m.store.SetHookCount(0)
		m.hooksPane.SetCommands(nil)
		// Same reasoning for the program (#2138): a config we cannot parse tells
		// us nothing about this project's preference, so fall back to the global
		// default — the value a project that expresses no preference gets. This
		// branch is where the leak actually shipped, because it was the one path
		// that left m.program untouched.
		//
		// A config that could not be READ in time is different: the project may
		// well express a preference, and the global default is not it. Hold no
		// default at all, and mark it, so the form asks the daemon rather than
		// show — and, with an account chosen, pin — the global agent as this
		// project's (#7079).
		switch {
		case config.ResolveWentUnanswered(err):
			m.program = ""
			m.programUnknown = true
		case m.appConfig != nil:
			m.program = m.appConfig.DefaultProgram
			m.programUnknown = false
		}
	}

	// Re-prime the projection from the snapshot fetched above (scoped to the new
	// repoID by the daemon — no cross-repo bleed). Persisted remote-hook sessions
	// arrive on this snapshot too. Materializing cannot fail as a whole: an
	// unrestorable record is skipped, so the switch is committed from here on.
	m.materializeSnapshot(data)

	if tasks, err := m.activeTasks(repo.Root, repo.ID); err != nil {
		log.WarningLog.Printf("switch project: failed to load tasks for %s: %v", repo.Root, err)
		m.store.SetTasks(nil)
		m.automations.TaskPane().ResetTasks(nil)
	} else {
		m.store.SetTasks(tasks)
		// Reset, not reconcile: an edit held against the outgoing project's
		// list must not follow the user into this one.
		m.automations.TaskPane().ResetTasks(tasks)
	}
	// Re-seed the create form's default path from the incoming project's repo
	// root (a daemon-host path remotely); SetCreateDefaultPath also drops the
	// remembered createPath so the outgoing project's prefill cannot follow.
	m.automations.TaskPane().SetCreateDefaultPath(m.repoRoot)

	m.restoreTUIViewStateOnLaunch()
	// Re-derive the Projects section for the new scope so its active marker and
	// counts follow the switch.
	m.refreshSidebarProjects()
	m.focusTreeForNav()
	m.relayout()
	return m, tea.Sequence(tea.WindowSize(), m.selectionChanged())
}
