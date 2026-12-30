// Title admission for session creation: what names a create may claim, and the
// refusals that decide it. Split out of manager_create.go, which holds the
// creation FLOW; this file holds the naming RULES that flow consults.

package daemon

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// runtimeNameNamespace is the extra (non-title) name a backend claims during
// create admission. The enum makes the alternatives exclusive: a create cannot
// accidentally be treated as both a local tmux runtime and a remote hook, which
// two independent booleans would permit.
type runtimeNameNamespace uint8

const (
	runtimeNamespaceSandbox runtimeNameNamespace = iota
	runtimeNamespaceLocalTmux
	runtimeNamespaceRemoteHook
)

func runtimeNamespaceForKind(kind session.BackendKind) runtimeNameNamespace {
	switch kind {
	case session.BackendLocal:
		return runtimeNamespaceLocalTmux
	case session.BackendHook:
		return runtimeNamespaceRemoteHook
	default:
		return runtimeNamespaceSandbox
	}
}

type titleConflictKind int

const (
	titleConflictNone titleConflictKind = iota
	titleConflictReserved
	titleConflictLive
	titleConflictDisk
)

type titleNamespace int

const (
	titleNamespaceNone titleNamespace = iota
	titleNamespaceBranch
	titleNamespaceTmux
)

// titleCollisionNamespace asks every name encoder a pair of local sessions will
// actually claim. Git and tmux intentionally have different grammars, so either
// one may collide while the other does not. The tmux half is enabled only when
// both records use the host-local runtime.
func (m *Manager) titleCollisionNamespace(repoPath, a, b string, bothUseLocalTmux bool) titleNamespace {
	if m.titlesCollide(a, b) {
		return titleNamespaceBranch
	}
	if bothUseLocalTmux && tmux.SanitizedNameForRepo(a, repoPath) == tmux.SanitizedNameForRepo(b, repoPath) {
		return titleNamespaceTmux
	}
	return titleNamespaceNone
}

// findTitleConflictLocked returns the existing title that conflicts with the
// given candidate, along with the source and namespace of the conflict. An empty
// result means the title is available. Local sessions claim both a git branch and
// a tmux session name; admission rejects either collision before creating a
// worktree or launching a runtime.
func (m *Manager) findTitleConflictLocked(repoID, repoPath, title string, localTmux bool, diskData []session.InstanceData) (string, titleConflictKind, titleNamespace) {
	for key := range m.reservedTitles {
		rid, existing := splitDaemonInstanceKey(key)
		if rid == repoID && m.titlesCollide(existing, title) {
			return existing, titleConflictReserved, titleNamespaceBranch
		}
	}
	if localTmux {
		nameKey := daemonInstanceKey(repoID, tmux.SanitizedNameForRepo(title, repoPath))
		if existing, reserved := m.reservedTmuxNames[nameKey]; reserved {
			return existing, titleConflictReserved, titleNamespaceTmux
		}
	}
	for key, inst := range m.instances {
		rid, _ := splitDaemonInstanceKey(key)
		if rid != repoID || inst == nil {
			continue
		}
		bothUseLocalTmux := localTmux && inst.Capabilities().Workspace == session.WorkspaceLocalWorktree
		if namespace := m.titleCollisionNamespace(repoPath, inst.Title, title, bothUseLocalTmux); namespace != titleNamespaceNone {
			return inst.Title, titleConflictLive, namespace
		}
	}
	for _, data := range diskData {
		bothUseLocalTmux := localTmux && data.UsesLocalTmux()
		namespace := m.titleCollisionNamespace(repoPath, data.Title, title, bothUseLocalTmux)
		if namespace == titleNamespaceNone {
			continue
		}
		// Loading entries are transient TUI state with an empty worktree
		// path and cannot be restored. Older TUI binaries (#551) could
		// persist them to disk on quit, where they would block title
		// reuse forever. Treat them as ghosts that the next save will
		// reap rather than as live reservations.
		if data.Status == session.Loading {
			continue
		}
		return data.Title, titleConflictDisk, namespace
	}
	return "", titleConflictNone, titleNamespaceNone
}

// titlesCollide reports whether two session titles cannot coexist in the same
// repo because they would derive the same git branch. It delegates to the shared
// git.TitlesCollide helper so the daemon's authoritative validation and the
// TUI's naming pre-check stay in lockstep (#936).
func (m *Manager) titlesCollide(a, b string) bool {
	return titlesCollideFn(a, b, m.cfg.BranchPrefix)
}

// titlesCollideFn is a seam so a test can count pairwise title comparisons
// alongside branchForTitleFn's derivations (#8917).
var titlesCollideFn = git.TitlesCollide

// validateTitleAvailableLocked refuses a title the create cannot have. It is
// composed of three groups, kept in this order because their error precedence is
// observable: the title's own SHAPE, then a collision with an af record, then the
// EXTERNAL namespaces (hook slugs, a live tmux session) the title would claim.
//
// The shape and namespace halves are separately callable as
// validateTitleClaimableLocked, which is what lets reserveCreate run every
// record-independent refusal BEFORE the archived-name-reuse rename mutates
// anything (#2415). Any new check belongs in one of the two halves rather than
// inline here, so the pre-rename path picks it up automatically — a check added
// only to this function is exactly how #2415 happened.
func (m *Manager) validateTitleAvailableLocked(repoID, repoPath, title, program string, namespace runtimeNameNamespace, diskData []session.InstanceData, inPlace bool, remedyPath ...string) error {
	refusalPath := repoPath
	if len(remedyPath) > 0 {
		refusalPath = remedyPath[0]
	}
	if err := m.validateTitleShapeLocked(refusalPath, title, namespace); err != nil {
		return err
	}
	if err := m.findTitleRecordConflictLocked(repoID, repoPath, title, namespace, diskData); err != nil {
		return err
	}
	return m.validateTitleNamespacesLocked(repoID, repoPath, title, program, namespace, diskData, nil, inPlace)
}

// validateTitleClaimableLocked is every refusal that does NOT depend on af's own
// record for this title — the ones an archived-name-reuse rename cannot clear, so
// a create that trips one is doomed no matter what the rename does.
//
// ignore is the archived instance the caller is about to rename out of the way.
// It is excluded from the archive-directory and hook-slug scans, which would
// otherwise report the row being freed and refuse a valid reuse.
// It is not excluded from the tmux probe: archiving kills the session's pane, so
// an archived row never owns a live tmux name, and anything the probe finds is a
// genuine orphan the rename has no effect on.
func (m *Manager) validateTitleClaimableLocked(repoID, repoPath, title, program string, namespace runtimeNameNamespace, diskData []session.InstanceData, ignore *session.Instance, inPlace bool, remedyPath ...string) error {
	refusalPath := repoPath
	if len(remedyPath) > 0 {
		refusalPath = remedyPath[0]
	}
	if err := m.validateTitleShapeLocked(refusalPath, title, namespace); err != nil {
		return err
	}
	return m.validateTitleNamespacesLocked(repoID, repoPath, title, program, namespace, diskData, ignore, inPlace)
}

// validateTitleShapeLocked rejects titles that are malformed for the selected
// runtime namespace or reserved, independent of any existing session.
func (m *Manager) validateTitleShapeLocked(repoPath, title string, namespace runtimeNameNamespace) error {
	// Whitespace-only titles (e.g. "   ") are non-empty and so slip past a bare
	// == "" check, creating sessions with effectively blank names (#973). Trim
	// before the emptiness gate; the TUI naming flow applies the same check.
	if strings.TrimSpace(title) == "" {
		return fmt.Errorf("session title is required")
	}
	// Titles render as one sidebar row in every TUI client. Reject control
	// characters at the authoritative create boundary so CLI/API callers cannot
	// bypass the TUI's pasted-rune sanitization and create multi-line rows (#2640).
	if strings.IndexFunc(title, unicode.IsControl) >= 0 {
		return fmt.Errorf("session title must be a single line and contain no control characters")
	}
	// Hook scripts receive one globally shared --name derived by Slugify. A title
	// whose bounded sanitized form retains no ASCII alphanumeric content collapses
	// to the generic "session" fallback, so reject it before collision checks or
	// provisioning. Docker and SSH may use the same slug helper for repo-scoped
	// paths or labels, but do not claim this global hook namespace and therefore
	// keep accepting Unicode titles.
	if namespace == runtimeNamespaceRemoteHook && !session.RemoteHookTitleHasSpecificSlug(title) {
		return fmt.Errorf("remote hook session title %q must retain at least one ASCII letter or digit after hook-name sanitization and truncation; add an ASCII component so it derives a specific hook name", title)
	}
	return nil
}

// findTitleRecordConflictLocked reports a collision with an existing af record —
// a reservation, a loaded instance, or a durable row. This is the ONE group the
// archived-name-reuse rename clears, which is why it is not part of
// validateTitleClaimableLocked.
func (m *Manager) findTitleRecordConflictLocked(repoID, repoPath, title string, namespace runtimeNameNamespace, diskData []session.InstanceData) error {
	// Titles are sanitized into git branch names (git.SanitizeBranchName
	// lowercases, turns spaces into dashes, strips unsafe chars, and collapses
	// dashes), so distinct titles can map to the same branch: "MyApp"/"myapp"
	// (#605) or "A B"/"a-b" (#741) both collide. The second worktree create
	// would otherwise fail with a cryptic git error, so reject the conflict
	// here, before any worktree or tmux setup runs.
	if existing, kind, collisionNamespace := m.findTitleConflictLocked(repoID, repoPath, title, namespace == runtimeNamespaceLocalTmux, diskData); existing != "" {
		switch {
		case existing == title:
			if kind == titleConflictReserved {
				return fmt.Errorf("session with title %q is already reserved: %w", title, errConcurrentCreate)
			}
			return fmt.Errorf("session with title %q already exists: %w", title, errConcurrentCreate)
		case collisionNamespace == titleNamespaceTmux:
			return fmt.Errorf("session titled %q conflicts with existing session %q: both map to tmux session %q", title, existing, tmux.SanitizedNameForRepo(title, repoPath))
		default:
			return fmt.Errorf("session titled %q conflicts with existing session %q: both sanitize to the same git branch %q", title, existing, m.branchForTitle(title))
		}
	}
	return nil
}

// validateTitleNamespacesLocked refuses a title whose EXTERNAL name claims are
// already taken: the per-repo archive directory, the global hook-slug namespace
// external provisioners key on, and a live tmux session of the same name.
// See validateTitleClaimableLocked for what ignore excludes and why.
func (m *Manager) validateTitleNamespacesLocked(repoID, repoPath, title, program string, namespace runtimeNameNamespace, diskData []session.InstanceData, ignore *session.Instance, inPlace bool) error {
	if namespace == runtimeNamespaceRemoteHook {
		candidate := session.Slugify(title)
		var ignoreTitle string
		if ignore != nil {
			ignoreTitle = ignore.Title
		}
		// Hook names are the ONE namespace that stays global while titles go
		// per-repo: launch_cmd/delete_cmd receive `--name <slug>` verbatim, with
		// no repo component, and external provisioners tag and reap real
		// VMs/containers by it. Two repos handing scripts the same name would
		// clobber one sandbox and let either delete reap the other's. So every
		// check below spans ALL repos, unlike the per-repo title rules above.
		if _, ok := m.reservedRemoteNames[candidate]; ok {
			return fmt.Errorf("remote hook name %q is already reserved", candidate)
		}
		// Guard against in-memory remote sessions that are not (yet) on disk.
		// refreshDaemonInstances preserves a running remote instance in
		// m.instances even after its repo directory is deleted externally (a
		// recoverable inconsistency), yet loadRepoInstanceData returns nothing
		// for it — so a disk-only slug check would let a second title that
		// slugifies to the same hook name through. The branch-collision check
		// above misses this pair because Slugify drops underscores while branch
		// sanitization keeps them as dashes ("My_App"->branch "my-app"/slug
		// "myapp" vs "MyApp"->branch "myapp"/slug "myapp"). The TUI pre-check
		// (FindSlugCollision over Snapshot()) catches it, but the HTTP
		// CreateSession path bypasses that, so the daemon-side check must be
		// complete (#1636).
		for _, inst := range m.instances {
			// Pointer identity, not title: this scan spans every repo, and two
			// repos may legitimately hold the same title. Ignoring by name would
			// suppress a real cross-repo hook collision.
			if inst == nil || inst == ignore {
				continue
			}
			data := inst.ToInstanceData()
			if !data.IsRemoteHook() {
				continue
			}
			if session.Slugify(data.Title) == candidate {
				return fmt.Errorf("remote session titled %q already maps to hook name %q", data.Title, candidate)
			}
		}
		for _, data := range diskData {
			// diskData is this repo's rows only, where a title is unique, so the
			// name identifies the row being renamed unambiguously.
			if ignoreTitle != "" && data.Title == ignoreTitle {
				continue
			}
			if !data.IsRemoteHook() {
				continue
			}
			if session.Slugify(data.Title) == candidate {
				return fmt.Errorf("remote session titled %q already maps to hook name %q", data.Title, candidate)
			}
		}
		// diskData holds only THIS repo's rows, so a settled hook session in
		// another repo would otherwise slip through — the hole that let two repos
		// create the same hook name sequentially (they just could not race).
		resume := m.mu.subStep("other projects' hook names")
		owner, ownerRepo, err := hookSlugOwnerInOtherRepos(candidate, repoID)
		resume()
		if err != nil {
			return err
		}
		if owner != "" {
			return fmt.Errorf("remote session titled %q in project %s already maps to hook name %q; remote hook names are shared across projects because the hook scripts receive them verbatim as --name — pick another title for this remote session", owner, ownerRepo, candidate)
		}
	}
	if namespace != runtimeNamespaceLocalTmux {
		return nil
	}
	if err := m.validateArchiveTitleLocked(repoID, title, diskData, ignore, inPlace); err != nil {
		return err
	}
	tmuxSession := tmux.NewTmuxSessionForRepo(title, repoPath, program)
	// Existence gates the create here, so read the tri-state, not the lossy bool
	// (#1962): only a CONFIRMED existing session (known && exists) blocks. A
	// wedged/timed-out has-session is NOT proof of a name collision — reporting
	// "exists" through ExistsOrUnknown would refuse a legitimate create against a
	// merely-wedged server. An unanswered probe (!known) falls through and lets the
	// create proceed. That never silently clobbers a real orphan: the create's own
	// `tmux new-session -s <name>` fails on a duplicate name, and Start's existence
	// check (now ProbeSession too) surfaces it as "already exists" once the server
	// answers, or as ErrTmuxTimeout while it stays wedged — either way non-
	// destructive. Blocking here on a guess is the only unsafe option.
	resume := m.mu.subStep("tmux has-session")
	exists, known := tmuxSession.ProbeSession()
	resume()
	if known && exists {
		// A tmux session exists with no daemon reservation, in-memory instance,
		// or disk record — an orphan left by a crash or an external process.
		// No creator will ever finish it, so this stays a plain error (not
		// errConcurrentCreate): DeliverPrompt must fail fast with cleanup
		// guidance rather than wait out waitForTargetSession's timeout (#916).
		tmuxName := tmuxSession.SanitizedName()
		return fmt.Errorf("conflicting tmux session %q is already running; no agent-factory session owns it. Clean it up with: %s", tmuxName, shellsuggest.Command("tmux", "kill-session", "-t", tmuxName))
	}
	return nil
}

// hookSlugOwnerInOtherRepos reports the title (and repo path) of a persisted
// remote-hook session in ANY repo other than repoID whose slug equals candidate,
// or "" when the hook name is free.
//
// The caller already scans this repo's rows and every in-memory instance; this
// covers the remaining case — a settled hook session in a different repo, whose
// rows loadRepoInstanceData(repoID) never returns. Without it the global
// hook-name namespace is only enforced against concurrent creates (the in-flight
// reservation), so two repos could take the same name sequentially and hand both
// sandboxes the identical --name.
//
// Per-repo files this cannot READ and per-repo files it cannot PARSE are both
// surfaced rather than skipped: a hidden hook session would otherwise let a
// colliding name through, and the cost of a false refusal here is a clear error,
// while the cost of a miss is two provisioned sandboxes fighting over one name.
//
// The two are the same epistemic state (#3476). This function exists to prove a
// name is FREE, and neither a file it could not parse nor one it could not open
// is evidence of that — so it takes the loader form that REPORTS unread repos.
// config.LoadAllRepoInstances drops them silently, which made one unreadable
// file in an unrelated project answer "no collision" and admit the duplicate.
//
// Two things keep the fail-closed cost bounded. A collision found in a repo that
// DID load short-circuits above, so an unrelated unread file never downgrades a
// specific "taken by X in Y" into a generic refusal. And only the remote-hook
// namespace consults this scan at all — local titles are per-repo — so a stale
// unreadable project file cannot block ordinary session creation. What is left
// is a refusal that names the file and the I/O error, which is repairable.
//
// It reads through the poll's file cache and parse (#8861), as the account
// loops do (#6976): every file is still stat-checked, so a file another process
// rewrote since the last poll is read as it is now, but an unchanged one is
// neither read nor decoded again. Decoding every project's file here, under
// m.mu, held the lock for about a third of a second on a large home. Any
// failure of the cache falls back to the uncached loader, whose skips are the
// ones reported below.
func hookSlugOwnerInOtherRepos(candidate, repoID string) (string, string, error) {
	allInstances, sigs, skipped, err := loadInstancesForReaders()
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", errTitleCheckFatal, err)
	}
	var corrupted []string
	for rid, raw := range allInstances {
		if rid == repoID {
			continue
		}
		var owner, ownerPath string
		err := decodeInstanceRows(rid, raw, sigs[rid], func(row session.InstanceData) {
			if owner == "" && row.IsRemoteHook() && session.Slugify(row.Title) == candidate {
				owner, ownerPath = row.Title, row.Path
			}
		})
		if err != nil {
			corrupted = append(corrupted, rid)
			continue
		}
		if owner != "" {
			return owner, ownerPath, nil
		}
	}
	// Past the scan, so nothing that loaded holds the name. Everything below is a
	// hole in the evidence, not an answer.
	var unreadable []config.RepoInstancesSkip
	for _, skip := range skipped {
		// This repo's own rows are the caller's job — the create path loads them
		// via loadRepoInstanceData, which propagates its read error — and this
		// scan excludes them by contract, so refusing on them here would be a
		// second, differently-worded refusal for a case already covered.
		if skip.RepoID == repoID {
			continue
		}
		unreadable = append(unreadable, skip)
	}
	var problems []string
	if len(unreadable) > 0 {
		problems = append(problems, config.DescribeRepoInstancesSkips(unreadable))
	}
	if len(corrupted) > 0 {
		sort.Strings(corrupted)
		problems = append(problems, fmt.Sprintf("%d repo(s) have a corrupted instances.json: %s",
			len(corrupted), strings.Join(corrupted, ", ")))
	}
	if len(problems) > 0 {
		return "", "", fmt.Errorf("%w: cannot verify remote hook name %q is free — %s; any of them may be hiding a session already using it, so %s",
			errTitleCheckFatal, candidate, strings.Join(problems, "; "), config.RepoInstancesSkipRemedy(unreadable))
	}
	return "", "", nil
}

// titleClaims is findTitleConflictLocked answered for many candidates at once
// (#8917). nextAvailableTitleLocked asks the same question for every rung of a
// suffix walk, and the per-rung scan re-derived every tracked title's branch and
// tmux name each time — rungs × sessions under m.mu, 33 s on a real install. The
// index derives each existing claim once, so a walk costs rungs + sessions.
//
// It must answer exactly what findTitleConflictLocked answers about whether a
// conflict exists; the comparison test pins that. Which conflict, and its
// wording, stay with findTitleConflictLocked, which the explicit-title path
// still uses.
type titleClaims struct {
	repoID    string
	repoPath  string
	localTmux bool
	folds     map[string]struct{} // git.TitlesCollide's EqualFold half
	branches  map[string]struct{} // and its derived-branch half
	tmuxNames map[string]struct{} // local-tmux claims; consulted only when localTmux
}

// titleClaimsLocked indexes the same claims findTitleConflictLocked scans:
// this repo's reservations, its tracked instances, and its non-Loading disk rows.
func (m *Manager) titleClaimsLocked(repoID, repoPath string, localTmux bool, diskData []session.InstanceData) *titleClaims {
	c := &titleClaims{
		repoID:    repoID,
		repoPath:  repoPath,
		localTmux: localTmux,
		folds:     make(map[string]struct{}),
		branches:  make(map[string]struct{}),
		tmuxNames: make(map[string]struct{}),
	}
	add := func(title string, usesLocalTmux bool) {
		// An empty-titled record never refuses a candidate: findTitleConflictLocked
		// reports it as existing == "", which its callers read as "no conflict".
		if title == "" {
			return
		}
		c.folds[titleFoldKey(title)] = struct{}{}
		c.branches[m.branchForTitle(title)] = struct{}{}
		if localTmux && usesLocalTmux {
			c.tmuxNames[tmux.SanitizedNameForRepo(title, repoPath)] = struct{}{}
		}
	}
	// A reservation claims only the branch namespace here; its tmux name is
	// looked up in m.reservedTmuxNames, as findTitleConflictLocked does.
	for key := range m.reservedTitles {
		if rid, existing := splitDaemonInstanceKey(key); rid == repoID {
			add(existing, false)
		}
	}
	for key, inst := range m.instances {
		if rid, _ := splitDaemonInstanceKey(key); rid != repoID || inst == nil {
			continue
		}
		add(inst.Title, localTmux && inst.Capabilities().Workspace == session.WorkspaceLocalWorktree)
	}
	for _, data := range diskData {
		// Loading rows are ghosts; see findTitleConflictLocked.
		if data.Status == session.Loading {
			continue
		}
		add(data.Title, data.UsesLocalTmux())
	}
	return c
}

// conflicts reports whether findTitleConflictLocked would find any conflict for
// title, with m's reservations and instances unchanged since the index was built.
func (c *titleClaims) conflicts(m *Manager, title string) bool {
	if _, ok := c.folds[titleFoldKey(title)]; ok {
		return true
	}
	if _, ok := c.branches[m.branchForTitle(title)]; ok {
		return true
	}
	if !c.localTmux {
		return false
	}
	name := tmux.SanitizedNameForRepo(title, c.repoPath)
	if existing, reserved := m.reservedTmuxNames[daemonInstanceKey(c.repoID, name)]; reserved && existing != "" {
		return true
	}
	_, ok := c.tmuxNames[name]
	return ok
}

// titleFoldKey maps two strings to the same key exactly when strings.EqualFold
// holds between them: each rune (invalid bytes decode to RuneError, as EqualFold
// decodes them) becomes the smallest rune of its simple-fold orbit.
func titleFoldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < least {
				least = f
			}
		}
		b.WriteRune(least)
	}
	return b.String()
}

// errTitleCheckFatal marks a title-availability failure that is NOT "this
// candidate is taken" but "the check itself could not be completed" — today, a
// per-repo instances.json that is corrupted, or that could not be read at all
// (#3476), and might be hiding a hook session using the name.
//
// The distinction is load-bearing for nextAvailableTitleLocked, which walks
// candidates (base, base-2, base-3 …) and reads ANY error as "taken, try the
// next". Without the marker a fatal error makes it burn all 10,000 candidates
// while holding the manager lock and then report a misleading "could not find an
// available title", swallowing the actionable corruption message. Callers check
// errors.Is and surface it instead of suffixing around it.
var errTitleCheckFatal = errors.New("cannot verify title availability")
