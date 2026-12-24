package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// snapshotRead runs the non-spawning daemon snapshot and reports whether the
// caller may fall back to a local disk scan. It is the single seam every
// daemon→disk read path (listSessions, getSessionByTitle, whoamiSession,
// getSessionByTitleInScope) routes through so the "remote reads never fall back
// to disk" contract cannot be silently reintroduced at a new read site (#1679,
// #1681). On daemon success it returns (data, skipped, false, nil), where
// `skipped` carries repos the daemon dropped at startup due to a corrupted
// instances.json (#603) — the wire-side incompleteness channel the caller uses
// to refuse or caveat rather than silently serving a partial list as complete
// (#730's principle extended to the wire surface #1029 PR 2 introduced). On
// error it returns:
//   - remote target: (nil, nil, false, err) — surface the real error; a remote daemon
//     has no local disk to fall back to, and a bad token must not be masked by a
//     same-machine disk read (docs/remote-http-auth.md, #1592 Phase 3 PR4).
//   - local target:  (nil, nil, true, err)  — the caller runs its own disk scan.
//
// Callers switch on err == nil for the success path and, on error, consult the
// fallBackToDisk flag before touching disk. This keeps each caller's exact local
// disk-fallback behavior (diskListSessions / diskWhoami / findInstanceByTitle,
// including their distinct not-found and corrupt-repo errors) while centralizing
// the one decision that must never regress: whether disk may be read at all.
func snapshotRead(req daemon.SnapshotRequest) (data []session.InstanceData, skipped []daemon.SkippedRepo, fallBackToDisk bool, err error) {
	return snapshotReadScoped(req, true)
}

// snapshotReadScoped is snapshotRead with the all-projects refusal (#6503)
// switchable. A live daemon that did not answer (starting, timed out, undecodable)
// is not a daemon that is absent: its in-memory state is the truth and the disk
// may lag it, so for a request that spans every project (req.RepoID empty — the
// outside-a-repo scope of api/scope.go rule 3) a disk answer would be
// authoritative-looking `[]` or "not found" for a scope the disk cannot vouch
// for. Such a read reports the daemon as not ready instead. A repo-scoped read
// keeps its fallback: that repo's own instances.json is the complete record for
// that one scope. strict is false only for a lookup keyed on something the disk
// record answers by itself (whoami's tmux name).
func snapshotReadScoped(req daemon.SnapshotRequest, strict bool) (data []session.InstanceData, skipped []daemon.SkippedRepo, fallBackToDisk bool, err error) {
	data, skipped, err = snapshotViaDaemon(req)
	if err == nil {
		return data, skipped, false, nil
	}
	if apiclient.IsRemoteTarget() {
		return nil, nil, false, err
	}
	if strict && req.RepoID == "" && errors.Is(err, daemon.ErrDaemonNotAnswering) {
		return nil, nil, false, fmt.Errorf("the agent-factory daemon is running but not ready to answer (%w); "+
			"from outside a git repository this spans every project, which the on-disk records cannot answer for live sessions — retry in a moment, or scope it with --repo", err)
	}
	return nil, nil, true, err
}

// Shared flags
var (
	repoFlag string
	// envelopeOutput is set by the opt-in --json flag on the sessions/tasks
	// command groups. It defaults OFF so every existing invocation is
	// byte-identical to today (bare payload / {"error":"<msg>"}); when ON,
	// jsonOut/jsonError wrap output in the shared {data,error} Envelope (#1029).
	envelopeOutput bool
)

// warnWriter is where a command's own caveats go — the "this answer is
// INCOMPLETE" notices that accompany a successful result rather than replace it.
// A package var so tests can capture them; production never reassigns it.
//
// Callers must gate writes on !envelopeOutput. Under --json, stderr carries the
// {data,error} envelope, and a free-form line there hands automation invalid
// JSON on a SUCCESSFUL command (#3169). See #3511 for the missing structural
// channel that would let --json carry these too.
var warnWriter io.Writer = os.Stderr

// errTitleNotFound marks a definitive not-found from findInstanceByTitle: the
// title matched no instance and every repo's instances.json parsed cleanly. A
// corruption-tainted search returns a different (un-wrapped) error so callers
// like the send-prompt pre-check can tell "not present anywhere" apart from
// "may be hidden behind a corrupted instances.json" and surface the latter
// loudly instead of a misleading bare not-found (#861, follow-up to #730/#752).
var errTitleNotFound = errors.New("not found")

// findInstanceByTitle scans all repos for an instance matching the given title.
// Returns the InstanceData and the repoID it belongs to.
//
// Titles are unique per-repo, so an unscoped scan can match several sessions. A
// single match resolves (the bare-title convenience); several match returns
// ErrAmbiguousTitle naming each repo rather than picking one, since the map walk
// below makes "first match" nondeterministic across runs.
func findInstanceByTitle(title string) (*session.InstanceData, string, error) {
	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, "", fmt.Errorf("failed to load sessions: %w", err)
	}

	var corrupted []string
	var matches []session.InstanceData
	var matchRepoIDs []string
	var matchRepoRows []session.InstanceData
	for repoID, raw := range allInstances {
		var instances []session.InstanceData
		if err := json.Unmarshal(raw, &instances); err != nil {
			// Warn and record the corrupted repo rather than silently
			// skipping it (#730). If the target title lives in this repo we
			// would otherwise report a misleading "not found".
			log.WarningLog.Printf("skipping repo %s: corrupted instances.json: %v", repoID, err)
			corrupted = append(corrupted, repoID)
			continue
		}
		for i := range instances {
			if instances[i].Title == title {
				matches = append(matches, instances[i])
				matchRepoIDs = append(matchRepoIDs, repoID)
				matchRepoRows = instances
			}
		}
	}
	// Ambiguity is about distinct REPOS, not raw match count: duplicate rows
	// within one repo's instances.json are a corruption artifact, not a
	// cross-project collision, and must not be reported as one.
	if len(session.DedupeSorted(matchRepoIDs)) > 1 {
		return nil, "", session.AmbiguousTitleError(title, repoPathsOf(matches))
	}
	if len(matches) > 0 {
		projected := matches[0].ProjectIdleReason()
		// The parent is stored by id and shown by title, resolved against
		// the matched row's own repo — the same read the daemon's snapshot
		// does (#8235 PR 3).
		fillTreeFields(&projected, matchRepoRows)
		return &projected, matchRepoIDs[0], nil
	}
	// A repo whose file could not be READ is the same kind of gap as one whose
	// JSON would not parse (#3479): either could hold this session, so neither
	// leaves a definitive not-found behind. LoadAllRepoInstances dropped the
	// unreadable ones silently, so the miss came back looking clean.
	//
	// This sits AFTER the positive branches on purpose, preserving the pinned
	// contract that a session in a healthy repo stays findable while another
	// file is unusable: a PRESENCE this scan can see is not weakened by a file
	// it could not read. Only the ABSENCE below is.
	var gaps []string
	if len(unreadable) > 0 {
		gaps = append(gaps, config.DescribeRepoInstancesSkips(unreadable)+", and any of them may be hiding it")
	}
	if len(corrupted) > 0 {
		gaps = append(gaps, corruptedReposSuffix(corrupted))
	}
	if len(gaps) > 0 {
		return nil, "", fmt.Errorf("session %q not found; %s", title, strings.Join(gaps, "; "))
	}
	// The none-held half of the contract (#6882): this scan already spanned
	// every project, so the miss says no project holds the title and how to
	// scope the next lookup rather than a bare "not found" that reads as data
	// loss. Its Unwrap keeps the clean-miss sentinel distinguishable from an
	// under-read one (#861).
	return nil, "", unscopedTitleMiss(title)
}

// repoPathsOf lists the repo paths of matched sessions, for the ambiguous-title
// error. InstanceData.Path is the repo root, which is what the user passes to
// --repo — repoIDs are opaque hashes and would not help them disambiguate.
func repoPathsOf(matches []session.InstanceData) []string {
	paths := make([]string, 0, len(matches))
	for i := range matches {
		paths = append(paths, matches[i].Path)
	}
	return paths
}

// diskRepoPathsForTitle widens an unscoped title lookup from the daemon snapshot
// to the local disk, so a lone snapshot match cannot hide a second repo that also
// holds the title.
//
// It backstops the daemon-snapshot read path: the snapshot only mirrors the
// daemon's in-memory instances, and refresh skips rows it cannot restore, so a
// lone snapshot match can hide a second repo that also holds the title.
//
// The FIRST return counts distinct PROJECTS by repoID (the storage map key,
// never empty). The snapshot carries no repoID, so its own ambiguity check keys
// on Path; keying THIS widening on Path too would let DedupeSorted drop an empty
// value and collapse two repos into one — the asymmetry that left the disk twin
// (findInstanceByTitle, keys on repoID) robust while this backstop was not.
//
// The snapshot holder is folded into this count too: an in-flight pendingCreates
// row is exposed by daemon.SnapshotWithSkipped but not written to instances.json
// until creation completes (daemon/manager_create.go), so a lone snapshot match
// may be a project the disk widening cannot see. Its Path is the only handle;
// when non-empty and no disk row shares it, the holder is added as a synthetic id
// so the >1 count still flags the collision. An empty-Path holder is left to the
// disk repoID count (its Path can't be matched to a disk repo, and counting it
// would over-refuse a unique empty-Path match).
//
// The SECOND return keeps the human-readable repo Paths for the
// AmbiguousTitleError message: a repoID is an opaque hash, so the message names
// paths. When every holder has Path "" the path set is empty and
// AmbiguousTitleError falls back to its defensive wording.
//
// A per-repo file that could not be READ, or whose JSON could not be PARSED, is
// the same kind of gap either way (#3479): either could hold the title, so the
// widening's exhaustiveness claim must not survive either. Both are reported
// through the third and fourth returns rather than silently dropped, so the
// caller can say the widening was incomplete instead of implying it was
// exhaustive. Reported rather than refused — this is a best-effort widening of
// an already-successful lookup, so it must never turn a working read into an
// error. The daemon's twin of this guard (collectTitleRepoPathsOnDisk) gates the
// DESTRUCTIVE paths, which resolve through findSession, while this backstops a
// read where breaking a working lookup costs more than the wrong project name it
// would prevent.
//
// The two gap classes are returned SEPARATELY because they take different
// remedies: an unreadable file may be made readable again, but a parse-corrupted
// instances.json must not be advised to REMOVE — af keeps no backup, so deleting
// it discards the hidden sessions (#5530 review). The caller merges them for the
// notice but applies the corruption-safe hint to the corrupted class.
func diskRepoPathsForTitle(title string, known []string) (repoIDs, repoPaths []string, unreadable, corrupted []config.RepoInstancesSkip, err error) {
	var allInstances map[string]json.RawMessage
	allInstances, unreadable, err = config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, nil, nil, nil, err
	}
	ids := make([]string, 0, len(allInstances))
	paths := append([]string(nil), known...)
	for repoID, raw := range allInstances {
		var rows []session.InstanceData
		if err := json.Unmarshal(raw, &rows); err != nil {
			// A repo whose instances.json could not be PARSED is the same kind
			// of gap as one whose file could not be READ (#3479): either could
			// hold this title, so silently skipping it let the widening claim
			// exhaustiveness it did not have. Report it through the skip
			// channel rather than dropping it, mirroring findInstanceByTitle,
			// so warnIncompleteTitleWidening can caveat the result. The
			// widening stays best-effort: this adds a NOTICE, never an error.
			log.WarningLog.Printf("skipping repo %s while widening title: corrupted instances.json: %v", repoID, err)
			path, _ := config.RepoInstancesPath(repoID)
			corrupted = append(corrupted, config.RepoInstancesSkip{RepoID: repoID, Path: path, Err: err})
			continue
		}
		for i := range rows {
			if rows[i].Title == title {
				// Count the repo once by its storage key (never ""), and
				// collect its human-readable Path for the error message. A
				// per-repo file holds at most one row of a given title
				// (titles are unique per-repo), so the first match is the
				// whole story for this repo.
				ids = append(ids, repoID)
				paths = append(paths, rows[i].Path)
				break
			}
		}
	}
	// Retain the snapshot holder (known) in the project count: an in-flight
	// pendingCreates row is not on disk, so fold its non-empty Path in as a
	// synthetic id when no disk row shares it. An empty-Path holder is skipped
	// (can't be matched to a disk repo; would over-refuse a unique match).
	diskPaths := make(map[string]bool, len(paths)-len(known))
	for _, p := range paths[len(known):] {
		if p != "" {
			diskPaths[p] = true
		}
	}
	for _, p := range known {
		if p != "" && !diskPaths[p] {
			ids = append(ids, p)
		}
	}
	return session.DedupeSorted(ids), session.DedupeSorted(paths), unreadable, corrupted, nil
}

// corruptedRepoRepairHint is the one-line remedy appended to every corruption
// refusal/caveat. af stores per-repo state only in instances.json and keeps no
// backup of it, so the operator has to repair the file themselves (#4742).
const corruptedRepoRepairHint = "Stop the af daemon, copy the corrupt file(s) aside, fix the JSON or restore it from a backup, then start the daemon; af keeps no backup of these files."

// corruptedRepoPaths renders the full path of each corrupted repo's
// instances.json, resolved through the same home resolver the store uses
// (config.RepoInstancesPath honors AGENT_FACTORY_HOME rather than a hard-coded
// ~/.agent-factory). A bare repo id is the fallback only when the id is too
// malformed to resolve to a path, which the corrupted repos the daemon reports
// never are — they passed ValidateRepoID when first registered (#4742).
func corruptedRepoPaths(corrupted []string) string {
	sort.Strings(corrupted)
	paths := make([]string, 0, len(corrupted))
	for _, rid := range corrupted {
		if p, err := config.RepoInstancesPath(rid); err == nil && p != "" {
			paths = append(paths, p)
		} else {
			paths = append(paths, rid)
		}
	}
	return strings.Join(paths, ", ")
}

// corruptedReposSuffix builds a sorted, human-readable clause naming the repos
// whose instances.json failed to parse. Callers use it to surface corruption
// loudly instead of silently returning empty/partial results (#730). Each repo
// is named by its full instances.json path and the message carries the repair
// step, so a miss caveats with something the operator can act on (#4742).
func corruptedReposSuffix(corrupted []string) string {
	return fmt.Sprintf("%d repo(s) have a corrupted instances.json and may be hiding it: %s\n%s",
		len(corrupted), corruptedRepoPaths(corrupted), corruptedRepoRepairHint)
}

// corruptedReposError builds a structured error for aggregate queries (e.g.
// `sessions list`) that name the repos whose instances.json failed to parse.
// Returning this instead of a silently-truncated result lets users tell "no
// sessions exist" apart from "sessions exist but the file is corrupted" (#730).
// Each repo is named by its full instances.json path and the message carries the
// repair step, so a refusal is actionable rather than a dead end (#4742).
func corruptedReposError(corrupted []string) error {
	return fmt.Errorf("%d repo(s) have a corrupted instances.json and their sessions are hidden until it is repaired: %s\n%s",
		len(corrupted), corruptedRepoPaths(corrupted), corruptedRepoRepairHint)
}

// unconfirmedLiveProjection coerces a disk-only row's live-state claim into
// the verdict a LIVE daemon gives a record it could not materialize (#6882
// review): the persisted liveness is the last-saved value, not an observation,
// and the snapshot's silence on this row is exactly the daemon failing to
// confirm it. Reporting a live liveness as Lost keeps `sessions watch` from
// completing on a stale "ready" and `sessions get` from displaying confirmed
// idle — both consumers fail toward "cannot be proven", which is the truth.
// Terminal and unset liveness pass through: an archived or already-lost row is
// an honest record, and a liveness-less legacy row has no claim to retract.
//
// Deliberately applied only where a RUNNING daemon's snapshot missed the row —
// the daemon-down fallback still reports last-known state, since with nothing
// to contradict it the persisted value is the best answer there is.
func unconfirmedLiveProjection(d session.InstanceData) session.InstanceData {
	switch session.RecordedLiveness(d) {
	case session.LiveRunning, session.LiveReady, session.LiveLimitReached:
		d.Liveness = session.LiveLost
		d.IdleReason = session.IdleReasonFor(d)
	}
	return d
}

// diskListSessions is the disk-read fallback for `sessions list` when no daemon
// is reachable (#1029 PR 2). It reproduces the pre-daemon read behavior exactly
// — repo-scoped or all-repos, keeping the loud corrupt-file error on the
// all-repos path (#730) — and additionally sorts the result by the daemon's
// (repoID, title) key so the on-disk order matches the daemon Snapshot path,
// giving scripts a stable order from either source.
func diskListSessions(repoID string) ([]session.InstanceData, error) {
	if repoID != "" {
		raw, err := config.LoadRepoInstances(repoID)
		if err != nil {
			return nil, err
		}
		var data []session.InstanceData
		if err := json.Unmarshal(raw, &data); err != nil {
			return nil, fmt.Errorf("failed to parse sessions: %w", err)
		}
		for i := range data {
			data[i] = data[i].ForClientRead().ProjectIdleReason()
		}
		session.FillTreeFields(data, session.ParentTitleIndex(data))
		// Single repo: the (repoID, title) key reduces to title order.
		sort.Slice(data, func(i, j int) bool { return data[i].Title < data[j].Title })
		return data, nil
	}

	// Don't silently substitute an empty/partial list when a repo file is
	// corrupted (#730): warn naming each bad repo and fail loudly so users can
	// tell "no sessions" apart from "sessions hidden behind a corrupt file."
	//
	// A file that could not be READ hides sessions identically, so it gets the
	// same treatment rather than a softer one (#3479). This is the one listing
	// path that refuses instead of warning, and it is this function's OWN
	// precedent that decides it: #730 already chose loud-fail here, and the
	// alternative would mean corrupted and unreadable behaving differently in a
	// single list.
	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, err
	}
	if len(unreadable) > 0 {
		return nil, fmt.Errorf("cannot list sessions: %s, and any of them may hold sessions missing from this list; scope the list with --repo, or %s",
			config.DescribeRepoInstancesSkips(unreadable), config.RepoInstancesSkipRemedy(unreadable))
	}
	type keyedInstance struct {
		key  string
		data session.InstanceData
	}
	var rows []keyedInstance
	var allRepoRows []session.InstanceData
	var corrupted []string
	for rid, raw := range allInstances {
		var instances []session.InstanceData
		if err := json.Unmarshal(raw, &instances); err != nil {
			log.WarningLog.Printf("skipping repo %s: corrupted instances.json: %v", rid, err)
			corrupted = append(corrupted, rid)
			continue
		}
		allRepoRows = append(allRepoRows, instances...)
		for _, inst := range instances {
			inst = inst.ForClientRead()
			// Build the same composite key the daemon sorts by:
			// repoID + NUL + title (daemonInstanceKey). NUL sorts before any
			// printable byte, so this is exactly the daemon's (repoID, title)
			// order.
			rows = append(rows, keyedInstance{key: rid + "\x00" + inst.Title, data: inst.ProjectIdleReason()})
		}
	}
	if len(corrupted) > 0 {
		return nil, corruptedReposError(corrupted)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
	data := make([]session.InstanceData, 0, len(rows))
	for _, r := range rows {
		data = append(data, r.data)
	}
	// Parent resolves by stable id over every parsed row — ids are globally
	// unique, so one index is correct even though a same-project parent is
	// the only valid one (#8235 PR 3).
	session.FillTreeFields(data, session.ParentTitleIndex(allRepoRows))
	return data, nil
}

// diskWhoami is the disk-read fallback for `sessions whoami` when no daemon is
// reachable (#1029 PR 2). It scans every repo for an instance whose TmuxName
// matches the current tmux session, keeping the loud corrupt-file behavior
// (#730) so a hidden match is reported instead of a misleading "not found".
func diskWhoami(tmuxName string) (*session.InstanceData, error) {
	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, fmt.Errorf("failed to load sessions: %w", err)
	}
	var corrupted []string
	for repoID, raw := range allInstances {
		var instances []session.InstanceData
		if err := json.Unmarshal(raw, &instances); err != nil {
			log.WarningLog.Printf("skipping repo %s: corrupted instances.json: %v", repoID, err)
			corrupted = append(corrupted, repoID)
			continue
		}
		for i := range instances {
			if instances[i].TmuxName == tmuxName {
				view := instances[i].ForClientRead().ProjectIdleReason()
				fillTreeFields(&view, instances)
				return &view, nil
			}
		}
	}
	// A match SHORT-CIRCUITS above, so nothing here weakens a found session.
	// What is left is the absence claim, and a file that could not be read is
	// what would refute it — the same caveat corruption already earns (#3479).
	var gaps []string
	if len(unreadable) > 0 {
		gaps = append(gaps, config.DescribeRepoInstancesSkips(unreadable)+", and any of them may be hiding it")
	}
	if len(corrupted) > 0 {
		gaps = append(gaps, corruptedReposSuffix(corrupted))
	}
	if len(gaps) > 0 {
		return nil, fmt.Errorf("%w for tmux session %q; %s", errSelfNotFound, tmuxName, strings.Join(gaps, "; "))
	}
	return nil, fmt.Errorf("%w for tmux session %q", errSelfNotFound, tmuxName)
}

func repoHasInstanceTitle(repoID, title string) (bool, error) {
	instances, err := loadRepoInstanceData(repoID)
	if err != nil {
		return false, err
	}
	for i := range instances {
		if instances[i].Title == title {
			return true, nil
		}
	}
	return false, nil
}

// repoHasLiveInstanceTitle is like repoHasInstanceTitle but skips rows the
// daemon treats as non-reservations. Used by the sessions-create pre-check so
// a title the daemon would ALLOW reaches it instead of aborting client-side with
// the wrong error. RecordedLiveness resolves both the explicit Liveness field
// and the legacy Status fallback so a row persisted before the Liveness field
// existed is still detected and skipped.
//
// The skip-set mirrors the daemon's authoritative title scan,
// findTitleConflictLocked (plus its parallel scans in archive_names.go and
// manager_create_titles.go), exactly:
//
//   - Archived rows (RecordedLiveness == LiveArchived): the daemon reclaims the
//     title by renaming the archived record to "<title> (archived)" and
//     proceeding (renameArchivedForReuseLocked), so counting an archived row as
//     "already exists" would abort a create the daemon would allow.
//   - Status == Loading "ghost" rows: a legacy TUI binary (#551) could persist
//     a Loading-status row to disk on quit. The daemon treats such ghosts as
//     overwritable — appendInstanceData overwrites a same-titled Loading ghost
//     and findTitleConflictLocked skips them when deciding a title is free,
//     specifically so they do not "block title reuse forever" — so counting one
//     as a collision would block a create the daemon would allow. RecordedLiveness
//     resolves a Loading row to LivenessUnset, not LiveArchived, so the archived
//     skip above does NOT cover it; this carve-out is separate on purpose.
//
// Deleting is deliberately NOT skipped: a persisted Deleting row is a real
// titleConflictDisk collision to the daemon, so letting it through here would
// hand the daemon a create it would then refuse — aborting client-side is the
// correct, fail-fast behavior for a genuine live collision.
//
// The authoritative race-safe check still happens inside the daemon under the
// per-repo file lock, so letting these rows through is safe.
//
// NOTE: do NOT use this for the send-prompt existence pre-check
// (instanceTitleExistsInScope). Send-prompt to an archived session should fall
// through to the daemon, which returns the actionable "session is Archived;
// restore it first" error (promptTargetLivenessError). Using this filtered
// predicate there would return "not found" instead.
func repoHasLiveInstanceTitle(repoID, title string) (bool, error) {
	instances, err := loadRepoInstanceData(repoID)
	if err != nil {
		return false, err
	}
	for i := range instances {
		skip := session.RecordedLiveness(instances[i]) == session.LiveArchived ||
			instances[i].Status == session.Loading
		if instances[i].Title == title && !skip {
			return true, nil
		}
	}
	return false, nil
}

func loadRepoInstanceData(repoID string) ([]session.InstanceData, error) {
	raw, err := config.LoadRepoInstances(repoID)
	if err != nil {
		return nil, fmt.Errorf("failed to load sessions for repo %s: %w", repoID, err)
	}
	var instances []session.InstanceData
	if err := json.Unmarshal(raw, &instances); err != nil {
		return nil, fmt.Errorf("failed to parse sessions for repo %s: %w", repoID, err)
	}
	return instances, nil
}

// findInstanceByTitleInScope finds an instance by title within the resolved repo
// scope (#891). An empty repoID preserves the prior all-repo search; a non-empty
// one confines the lookup to that repo so a same-titled session in a different
// repo can never be selected. Mirrors how resolveRepoID() scopes the other
// sessions subcommands (list, kill, send-prompt).
func findInstanceByTitleInScope(repoID, title string) (*session.InstanceData, string, error) {
	if repoID == "" {
		return findInstanceByTitle(title)
	}
	instances, err := loadRepoInstanceData(repoID)
	if err != nil {
		return nil, "", err
	}
	for i := range instances {
		if instances[i].Title == title {
			projected := instances[i].ProjectIdleReason()
			fillTreeFields(&projected, instances)
			return &projected, repoID, nil
		}
	}
	// Wrap the sentinel so a scoped clean miss stays distinguishable from a
	// corruption-tainted miss, mirroring findInstanceByTitle (#861).
	return nil, "", fmt.Errorf("session %q %w", title, errTitleNotFound)
}

// findLiveInstanceByTitleInScope finds an instance by title within the resolved
// repo scope and restores it as a live *Instance (#891). Used by attach and
// preview so `--repo` confines them to that repo's session instead of acting on
// a same-titled session in another repo. With no repo scope it resolves a unique
// title and reports ErrAmbiguousTitle when several repos hold it.
func findLiveInstanceByTitleInScope(repoID, title string) (*session.Instance, string, error) {
	data, repoID, err := findInstanceByTitleInScope(repoID, title)
	if err != nil {
		return nil, "", err
	}
	instance, err := session.FromInstanceData(*data)
	if err != nil {
		return nil, "", fmt.Errorf("failed to restore session %q: %w", title, err)
	}
	return instance, repoID, nil
}

// instanceTitleExistsInScope reports whether a session with the given title
// exists within the resolved repo scope (#776). An empty repoID preserves the
// prior all-repo search; a non-empty one confines the check to that repo so a
// same-titled session in a different repo can never satisfy the pre-check.
// Mirrors how resolveRepoID() scopes the other sessions subcommands (list,
// kill). This is a pure existence check: unlike findLiveInstanceByTitleInScope it
// does not restore (and Start) the instance, since callers only need to know whether
// the title is taken in scope and the daemon does its own session restore on
// delivery.
func instanceTitleExistsInScope(repoID, title string) (bool, error) {
	if repoID != "" {
		return repoHasInstanceTitle(repoID, title)
	}
	_, _, err := findInstanceByTitle(title)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errTitleNotFound) {
		// Definitive not-found with no corruption: report "not present" so the
		// caller drives the create-vs-friendly-error branch as before.
		return false, nil
	}
	// Corruption (or a load failure): propagate so send-prompt surfaces the
	// corruption-aware message naming the bad repo instead of a misleading bare
	// not-found (#861). The session may be hidden behind the unreadable file, so
	// even --create must not silently make a duplicate.
	return false, err
}

// scopedInstance is a persisted session paired with the repo ID it belongs to,
// which the broadcast delivery path needs to address the daemon SendPrompt RPC.
// ID is the row's stable identity: the broadcast enumerates its targets before
// dispatching, so the send must carry it or a killed-and-recreated row could
// inherit a prompt meant for the session the user actually listed.
type scopedInstance struct {
	ID     string
	RepoID string
	Title  string
	Status session.Status
}

// scopedInstancesForRepo lists one repo's persisted sessions with their repo ID
// attached. Used by the broadcast path (send-prompt --all) to enumerate the
// current/--repo scope's targets. Mirrors repoHasInstanceTitle's load+parse but
// returns every entry rather than a single existence bit.
func scopedInstancesForRepo(repoID string) ([]scopedInstance, error) {
	instances, err := loadRepoInstanceData(repoID)
	if err != nil {
		return nil, err
	}
	out := make([]scopedInstance, 0, len(instances))
	for i := range instances {
		out = append(out, scopedInstance{ID: instances[i].ID, RepoID: repoID, Title: instances[i].Title, Status: instances[i].Status})
	}
	return out, nil
}

// allScopedInstances lists every repo's persisted sessions, preserving the repo
// ID association each broadcast delivery needs (loadAllInstancesAggregate drops
// it). Corrupted repos are logged (naming the repo) and returned via the second
// value so the caller fails loudly instead of broadcasting to a truncated set
// (#730) — the same contract as loadAllInstancesAggregate.
func allScopedInstances() ([]scopedInstance, []string, error) {
	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, nil, err
	}
	// The target set IS the answer here, so a partial read is not a smaller
	// answer — it is a wrong one. The caller already refuses to broadcast when a
	// repo's JSON is corrupted, on the stated grounds that a hidden session
	// which never receives the prompt is worse than an error; a file that could
	// not be read truncates the set identically and was not covered (#3479).
	if len(unreadable) > 0 {
		return nil, nil, fmt.Errorf("cannot enumerate broadcast targets: %s, so sessions in them would silently miss the prompt; scope the broadcast with --repo, or %s",
			config.DescribeRepoInstancesSkips(unreadable), config.RepoInstancesSkipRemedy(unreadable))
	}
	var out []scopedInstance
	var corrupted []string
	for repoID, raw := range allInstances {
		var instances []session.InstanceData
		if err := json.Unmarshal(raw, &instances); err != nil {
			log.WarningLog.Printf("skipping repo %s: corrupted instances.json: %v", repoID, err)
			corrupted = append(corrupted, repoID)
			continue
		}
		for i := range instances {
			out = append(out, scopedInstance{ID: instances[i].ID, RepoID: repoID, Title: instances[i].Title, Status: instances[i].Status})
		}
	}
	return out, corrupted, nil
}

// jsonOut marshals v to JSON and writes to stdout. By default it prints the
// bare payload (byte-identical to before #1029). With the opt-in --json flag it
// wraps the payload in the shared success Envelope.
func jsonOut(v any) error {
	if envelopeOutput {
		// close quietly so a dirty --json success leaves stderr empty, matching jsonError (#3169);
		// only close after the envelope is written so a write failure retains the dirty-log diagnostic
		if err := apiproto.WriteEnvelope(os.Stdout, apiproto.Success(v)); err != nil {
			return err
		}
		log.CloseQuiet()
		return nil
	}
	data, err := marshalHuman(v, "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(os.Stdout, string(data))
	return err
}

// marshalHuman is json.Marshal(Indent) without HTML escaping. The default
// encoder rewrites <, > and & as \u003c, \u003e and \u0026, so a hint such as
// "run: af sessions create --name x --prompt <prompt>" reached the terminal as
// "--prompt \u003cprompt\u003e" — valid JSON, but not something a person can
// paste. Bare (non---json) output is read by people, so it keeps those bytes
// literal; a JSON parser decodes both spellings to the same string.
func marshalHuman(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// jsonError writes a JSON error to stderr and returns the error. By default it
// prints the bare {"error":"<msg>"} form (byte-identical to before #1029). With
// the opt-in --json flag it emits the shared failure Envelope instead. The
// original error is always returned so exit codes are unchanged.
func jsonError(err error) error {
	// jsonError always prints the error itself — the bare {"error":...} or the
	// envelope — so tell cobra not to re-print it (as "Error: ...") or dump
	// usage. Without this a single runtime error prints two or three times
	// (#1749). Flag-parse errors never reach here, so their usage help is
	// unaffected.
	silenceCobraOutput()
	if envelopeOutput {
		log.CloseQuiet()
		_ = apiproto.WriteEnvelope(os.Stderr, apiproto.Failure(err.Error()))
		return err
	}
	msg, _ := marshalHuman(map[string]string{"error": err.Error()}, "")
	fmt.Fprintln(os.Stderr, string(msg))
	return err
}

// silenceCobraOutput suppresses cobra's own error line and usage dump on the
// sessions/tasks command trees (and their shared root) so a command that has
// already reported its failure does not have it re-printed (#1749).
func silenceCobraOutput() {
	SessionsCmd.SilenceUsage = true
	SessionsCmd.SilenceErrors = true
	TasksCmd.SilenceUsage = true
	TasksCmd.SilenceErrors = true
	ProjectsCmd.SilenceUsage = true
	ProjectsCmd.SilenceErrors = true
	ProposalCmd.SilenceUsage = true
	ProposalCmd.SilenceErrors = true
	MailCmd.SilenceUsage = true
	MailCmd.SilenceErrors = true
	AskCmd.SilenceUsage = true
	AskCmd.SilenceErrors = true
	if root := SessionsCmd.Root(); root != nil {
		root.SilenceUsage = true
		root.SilenceErrors = true
	}
	if root := TasksCmd.Root(); root != nil {
		root.SilenceUsage = true
		root.SilenceErrors = true
	}
	if root := ProjectsCmd.Root(); root != nil {
		root.SilenceUsage = true
		root.SilenceErrors = true
	}
	if root := MailCmd.Root(); root != nil {
		root.SilenceUsage = true
		root.SilenceErrors = true
	}
	if root := AskCmd.Root(); root != nil {
		root.SilenceUsage = true
		root.SilenceErrors = true
	}
}

func init() {
	// --repo flag on each top-level subcommand. The flag name stays --repo (a
	// technical git term), but the help reads "project" — the user-facing noun
	// the TUI and web share for a repo's session grouping (#1749).
	//
	// The usage states the DEFAULT, not just the flag: every session and task
	// command resolves the current directory's project unless --repo names one
	// (#1893), and that default is the thing a reader needs to know before
	// deciding whether they need the flag at all.
	const repoFlagUsage = "Path to the project's git repository (default: the current directory's project)"
	SessionsCmd.PersistentFlags().StringVar(&repoFlag, "repo", "", repoFlagUsage)
	TasksCmd.PersistentFlags().StringVar(&repoFlag, "repo", "", repoFlagUsage)

	// Opt-in envelope output. Defaults OFF so existing scripts keep parsing the
	// bare payload; --json wraps stdout/stderr in the {data,error} Envelope that
	// the CLI and the later HTTP server share (#1029). Bound to both groups'
	// PersistentFlags (like --repo) so it works on every subcommand.
	const jsonFlagUsage = "Wrap output in the {data,error} JSON envelope (default: bare payload)"
	SessionsCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, jsonFlagUsage)
	TasksCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, jsonFlagUsage)

	// Sessions
	sessionsCreateCmd.Flags().StringVar(&createNameFlag, "name", "", "Session title (alternative to positional <title>)")
	sessionsCreateCmd.Flags().StringVar(&createPromptFlag, "prompt", "", "Initial prompt to send")
	sessionsCreateCmd.Flags().StringVar(&createProgramFlag, "program", "", "Program to run (one of: "+tmux.SupportedProgramsString()+"; defaults to config default)")
	sessionsCreateCmd.Flags().StringVar(&createAccountFlag, "account", "", "Credential account `name` to run the agent as (register it with af accounts add; defaults to this project's default_accounts entry for the agent, else the ambient identity)")
	sessionsCreateCmd.Flags().BoolVar(&createHereFlag, "here", false, "Run in the repo's existing working tree at its current branch (no new worktree/branch; kill preserves both)")
	sessionsCreateCmd.Flags().BoolVar(&createInPlaceFlag, "in-place", false, "Alias for --here")
	// The enum comes from config.SupportedBackendsString() so the help can never
	// advertise a stale set — but knowing a backend EXISTS is not knowing this
	// project can use it, which is what "af sessions backends" answers (#1933).
	// Naming that verb here is the only place a --backend reader will look.
	sessionsCreateCmd.Flags().StringVar(&createHostFlag, "host", "", "Listed host to run the session on, by name from the global host list (af config set hosts …); implies --backend ssh. Run \"af sessions backends\" to see each host and whether it is usable")
	sessionsCreateCmd.Flags().StringVar(&createBackendFlag, "backend", "", "Runtime to run the session on (one of: "+config.SupportedBackendsString()+"; defaults to the repo's backend config, then your default_backend setting, then local). docker runs the session in a container (set docker.image in the repo config); ssh runs it on a remote host (set ssh.host in the repo config). Run \"af sessions backends\" for which of these this project can actually use, and why not")
	// The tree's create overrides (#8235 PR 3): absent, the daemon stamps the
	// parent from WHO created the session — the session whose pane this ran
	// in, or nothing for an operator create.
	sessionsCreateCmd.Flags().Var(&titleFlag{target: &createParentFlag}, "parent", "Parent session for the tree, by title in the same project — pass none to force a top-level session (defaults to the session this was created from, else none)")
	sessionsCreateCmd.Flags().StringVar(&createReportToFlag, "report-to", "", "Mail address this session's completion traffic reports to (a session title in this project, or human; defaults to the parent, else human)")

	// Tab addressing for `sessions preview` (#1948). The daemon's PreviewRequest
	// always carried Tab/TabID/Full and the CLI sent none of them, so `af sessions
	// preview` could only ever capture tab 0's visible screen — it could CREATE a
	// tab it had no way to read. --tab-name is the handle a person actually has;
	// --tab-id is for scripts that must not follow a reused name.
	sessionsPreviewCmd.Flags().IntVar(&previewTabFlag, "tab", 0, "Tab slot to capture, 0-based as the tab bar reads left to right (slot 0 is the agent tab)")
	sessionsPreviewCmd.Flags().StringVar(&previewTabNameFlag, "tab-name", "", "Name of the tab to capture, as reported by \"af sessions get\" (not the TUI's \"Agent\"/\"Terminal\" label); wins over --tab")
	sessionsPreviewCmd.Flags().StringVar(&previewTabIDFlag, "tab-id", "", "Stable id of the tab to capture (#1738); wins over --tab-name and --tab")
	sessionsPreviewCmd.Flags().BoolVar(&previewFullFlag, "full", false, "Capture the entire scrollback instead of the visible screen")
	sessionsPreviewCmd.Flags().BoolVar(&previewPlainFlag, "plain", false, "Strip ANSI escape sequences from the captured content")

	// --prompt is an ALIAS for the positional <prompt>, mirroring `sessions
	// create --prompt` so the two sibling verbs take the same concept the same
	// way. The positional stays supported: this is additive, not a migration.
	sessionsSendPromptCmd.Flags().StringVar(&sendPromptPromptFlag, "prompt", "", "The prompt to send (alias for the positional <prompt>, matching 'sessions create --prompt')")
	sessionsSendPromptCmd.Flags().BoolVar(&sendPromptCreateFlag, "create", false, "Auto-create the session if it doesn't exist (run from inside another session, the new session is placed under it in the tree)")
	sessionsSendPromptCmd.Flags().StringVar(&sendPromptHostFlag, "host", "", "With --create: place a NEWLY created session on a host from your global `hosts` list, over ssh (see `af sessions backends`). If the session already exists the prompt is sent to it unchanged. Without it a new session follows the repo's backend, then your default_backend")
	sessionsSendPromptCmd.Flags().StringVar(&sendPromptProgramFlag, "program", "", "Program to run when creating a new session (one of: "+tmux.SupportedProgramsString()+"; defaults to config default)")
	sessionsSendPromptCmd.Flags().BoolVar(&sendPromptAllFlag, "all", false, "Broadcast the prompt to every live session in scope (current repo by default)")
	sessionsSendPromptCmd.Flags().BoolVar(&sendPromptAllReposFlag, "all-repos", false, "With --all, broadcast across every repo instead of only the current/--repo one")
	// --include-root is a deprecated no-op, accepted for compatibility: the
	// reserved root session no longer exists (#8247), so a broadcast covers it
	// like every other session and the flag changes nothing.
	sessionsSendPromptCmd.Flags().Bool("include-root", false, "Deprecated no-op, accepted for compatibility: every session is included")
	// --force is a deprecated no-op. Register it without binding a package
	// variable: Cobra still accepts existing scripts' flag, but no mutable state
	// can imply that it affects the always-destructive kill operation.
	sessionsKillCmd.Flags().Bool("force", false, "Deprecated no-op, accepted for compatibility: kill always destroys the session (use 'af sessions archive' to keep it restorable)")
	sessionsKillCmd.Flags().String("id", "", "Target the session by its stable id instead of <title>")
	sessionsKillCmd.Flags().Bool("forget-record", false, "Drop ONLY af's session record for a session af cannot otherwise kill — nothing on disk is deleted, moved or deregistered; the workspace is left in place to inspect and remove by hand")
	sessionsArchiveCmd.Flags().BoolVar(&sessionsArchiveSelf, "self", false, "Archive the current session (resolved via whoami); use from inside a session when your work is done")
	sessionsArchiveCmd.Flags().BoolVar(&sessionsArchivePush, "push", false, "Push an ssh/sandbox session's branch to origin before archiving. Without it nothing is published: the agent stops and the workspace stays on its host (docker and hook sessions always push)")
	sessionsArchiveCmd.Flags().BoolVar(&sessionsArchiveForce, "force", false, "Archive even though it drops proposal edits a sandbox session never checkpointed; without it such an archive is refused and names them")

	sessionsHandoffCmd.Flags().StringVar(&sessionsHandoffTo, "to", "", "Agent to hand the session off to (one of "+tmux.SupportedProgramsString()+")")
	sessionsHandoffCmd.Flags().StringVar(&sessionsHandoffBrief, "brief", "", "Mission for the incoming agent, replacing the session's stored prompt")

	sessionsWatchCmd.Flags().DurationVar(&watchTimeoutFlag, "timeout", 30*time.Minute, "Give up and exit non-zero if the session is not idle within this window (0 = wait forever)")
	sessionsWatchCmd.Flags().DurationVar(&watchIntervalFlag, "interval", 2*time.Second, "How often to poll the session's status")
	sessionsWatchCmd.Flags().BoolVar(&watchAllFlag, "all", false, "Watch every session in scope and return when the first one changes state (the default when no title is given)")
	sessionsWatchCmd.Flags().BoolVar(&watchIncludeCurrentFlag, "include-current", false, "Fleet form: also report sessions that are already stopped at the first poll, instead of only transitions")

	// The tab-* verbs and their tabs {create,delete,rename,reorder} aliases
	// (#1192) share the same flag globals via these binders, so the two spellings
	// stay in lockstep.
	bindTabCreateFlags(sessionsTabCreateCmd)
	bindTabCreateFlags(sessionsTabsCreateCmd)
	bindTabDeleteFlags(sessionsTabDeleteCmd)
	bindTabDeleteFlags(sessionsTabsDeleteCmd)
	bindTabRenameFlags(sessionsTabRenameCmd)
	bindTabRenameFlags(sessionsTabsRenameCmd)
	bindTabReorderFlags(sessionsTabReorderCmd)
	bindTabReorderFlags(sessionsTabsReorderCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsCreateCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsDeleteCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsRenameCmd)
	sessionsTabsCmd.AddCommand(sessionsTabsReorderCmd)

	// Listing is project-scoped by default; --all is the explicit read-only
	// opt-in to global breadth, matching `tasks list` (#2089).
	sessionsListCmd.Flags().BoolVar(&sessionsListAllFlag, "all", false, "List sessions across every project instead of only the current one")
	sessionsListCmd.Flags().BoolVar(&sessionsListLiveFlag, "live", false, "Exclude archived sessions")
	// The vocabulary comes from session's canonical Liveness ↔ name table, which
	// is also what every row's `liveness_name` is spelled from (#3631) — so the
	// help can never advertise a word the payload does not report, or miss one it
	// does. It names liveness_name and NOT status_name deliberately: status_name
	// spells the legacy axis, which has no word for loading/deleting and reads
	// `ready` for a limit-reached row, so pointing users at it here would send
	// them to a filter value that selects a different set of rows than they read.
	sessionsListCmd.Flags().StringArrayVar(&sessionsListStatusesFlag, "status", nil,
		fmt.Sprintf("Filter by lifecycle status; repeat for more than one (%s). Matches each row's liveness_name; status_name names the legacy status integer and is not a filter value",
			strings.Join(session.LivenessNameList(), ", ")))
	sessionsListCmd.Flags().Var(ageDurationFlag{&sessionsListMaxAgeFlag}, "max-age", "Only list sessions created within this duration (for example 24h or 7d)")
	sessionsListCmd.Flags().IntVar(&sessionsListLimitFlag, "limit", 0, "Return at most N sessions after filtering (must be greater than 0 when set; omitted is unbounded)")

	SessionsCmd.AddCommand(sessionsListCmd)
	SessionsCmd.AddCommand(sessionsGetCmd)
	SessionsCmd.AddCommand(sessionsCreateCmd)
	SessionsCmd.AddCommand(sessionsBackendsCmd)
	SessionsCmd.AddCommand(sessionsSendPromptCmd)
	SessionsCmd.AddCommand(sessionsTabCreateCmd)
	SessionsCmd.AddCommand(sessionsTabDeleteCmd)
	SessionsCmd.AddCommand(sessionsTabRenameCmd)
	SessionsCmd.AddCommand(sessionsTabReorderCmd)
	SessionsCmd.AddCommand(sessionsTabsCmd)
	SessionsCmd.AddCommand(sessionsPreviewCmd)
	SessionsCmd.AddCommand(sessionsWatchCmd)
	SessionsCmd.AddCommand(sessionsKillCmd)
	SessionsCmd.AddCommand(sessionsArchiveCmd)
	SessionsCmd.AddCommand(newSessionsAttentionCmd())
	SessionsCmd.AddCommand(sessionsHandoffCmd)
	SessionsCmd.AddCommand(sessionsRetryLimitCmd)
	SessionsCmd.AddCommand(sessionsSetConversationCmd)
	// The escape hatch for recovery's refusal to reap a reachable sandbox without
	// pushing it first (#2923). Per-command and per-session on purpose — the
	// refusal names this exact invocation, and no config key restores the
	// data-losing behaviour globally.
	sessionsRestoreCmd.Flags().Bool("force-reap", false,
		"replace the sandbox without reconnecting to it or pushing its work first (deletes its workspace: uncommitted files, unpushed commits and uncheckpointed proposal edits are lost)")
	SessionsCmd.AddCommand(sessionsRestoreCmd)

	sessionsPruneCmd.Flags().StringVar(&sessionsPruneOlderThanStr, "older-than", "",
		"Report sessions archived longer than this duration ago (required, for example 30d or 720h for thirty days)")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneApplyFlag, "apply", false,
		"Delete the archived worktrees the dry run lists (the branch is kept; the row stays as a pruned tombstone)")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneYesFlag, "yes", false,
		"With --apply: skip the confirmation prompt (required when stdin is not a terminal)")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneAllFlag, "all", false,
		"Span every project instead of only the current/--repo one")
	sessionsPruneCmd.Flags().StringVar(&sessionsPruneIDFlag, "id", "",
		"Limit the run to the session with this stable id; exits non-zero, naming the reason, when that session is skipped")
	sessionsPruneCmd.Flags().BoolVar(&sessionsPruneForgetRecordFlag, "forget-record", false,
		"Mark skips taken on identity grounds; with --apply, drop those rows' af records while leaving their directories in place")
	SessionsCmd.AddCommand(sessionsPruneCmd)
	SessionsCmd.AddCommand(sessionsAttachCmd)
	SessionsCmd.AddCommand(sessionsWhoamiCmd)

	// Projects (repo groupings, #1735)
	ProjectsCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, jsonFlagUsage)
	ProjectsCmd.AddCommand(projectsListCmd)
	ProjectsCmd.AddCommand(newProjectsAddCmd())
	ProjectsCmd.AddCommand(projectsRebindCmd)
	ProjectsCmd.AddCommand(projectsColorCmd)
	ProjectsCmd.AddCommand(projectsDeleteCmd)

	// Tasks
	tasksAddCmd.Flags().StringVar(&taskAddNameFlag, "name", "", "Task name (required)")
	tasksAddCmd.Flags().StringVar(&taskAddPromptFlag, "prompt", "", "Prompt to send (required for --cron tasks; --watch-cmd tasks default to the emitted line, with {{line}} substituted when present)")
	tasksAddCmd.Flags().StringVar(&taskAddCronFlag, "cron", "", "Cron expression (exactly one of --cron / --watch-cmd)")
	tasksAddCmd.Flags().StringVar(&taskAddWatchCmdFlag, "watch-cmd", "", "Long-running watch command; each stdout line triggers the task (exactly one of --cron / --watch-cmd)")
	tasksAddCmd.Flags().StringVar(&taskAddTargetSessionFlag, "target-session", "", "Deliver the prompt into this session (auto-created if missing); empty creates a new session per run")
	tasksAddCmd.Flags().StringVar(&taskAddHostFlag, "host", "", "Place each session this task creates on a host from your global `hosts` list, over ssh (see `af sessions backends`); empty uses the repo's backend, then local — task sessions never follow default_backend. A name that is not in the list is refused")
	tasksAddCmd.Flags().IntVar(&taskAddMaxConcurrentRunsFlag, "max-concurrent-runs", 0, "Cap how many sessions this watch task may have in flight at once; excess events are queued in order instead of spawning runs, subject to the durable queue's retention limits (0 = unlimited; --watch-cmd tasks without --target-session only)")
	tasksAddCmd.Flags().StringVar(&taskAddDeliverFlag, "deliver", "", "How each run reaches --target-session: mail (stores the prompt as af mail from task:<id>; the session is told to run af mail check once it is idle) or prompt (types the prompt into the session). Omitted, each run is mailed when the target runs claude or codex on this machine or with a live af callback, and typed into any other target. mail requires --target-session")
	tasksAddCmd.Flags().StringVar(&taskAddOnCompleteFlag, "on-complete", "", "What happens to the session a run spawns once it finishes: keep (default, leaves it in place), archive (restorable, but retains its whole worktree), or kill (reclaims the worktree and prunes the session's branch). Not for --target-session tasks, whose session is meant to be reused")
	tasksAddCmd.Flags().StringVar(&taskAddProgramFlag, "program", "", "Program to run (one of: "+tmux.SupportedProgramsString()+"; defaults to config default)")
	tasksAddCmd.MarkFlagRequired("name")

	// --all is the explicit opt-in to cross-project breadth for the one
	// read-only listing command that has a project default (#1893). It is
	// deliberately NOT offered on the id-taking commands: widening a mutation
	// to "every project" is never what a caller means — they mean one other
	// project, which --repo names precisely.
	tasksListCmd.Flags().BoolVar(&tasksListAllFlag, "all", false, "List tasks across every project instead of only the current one")

	tasksUpdateCmd.Flags().StringVar(&taskUpdateNameFlag, "name", "", "New task name")
	tasksUpdateCmd.Flags().StringVar(&taskUpdatePromptFlag, "prompt", "", "New prompt")
	tasksUpdateCmd.Flags().StringVar(&taskUpdatePromptFileFlag, "prompt-file", "", "Read the new prompt verbatim from a local file (mutually exclusive with --prompt)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateCronFlag, "cron", "", "New cron expression (clears watch-cmd)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateWatchCmdFlag, "watch-cmd", "", "New watch command (clears cron)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateTargetSessionFlag, "target-session", "", "New target session; pass an empty value to revert to a new session per run")
	tasksUpdateCmd.Flags().IntVar(&taskUpdateMaxConcurrentRunsFlag, "max-concurrent-runs", 0, "New in-flight session cap for this watch task; pass 0 to revert to unlimited")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateHostFlag, "host", "", "New host for the sessions this task creates (a name from your global `hosts` list); pass an empty value (--host \"\") to clear it")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateDeliverFlag, "deliver", "", "New delivery mode: mail (stores af mail for the target session), prompt (types into it), or \"\" for the default (mail when the target runs claude or codex, otherwise typed); mail requires a target session")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateOnCompleteFlag, "on-complete", "", "New spawned-session lifecycle: keep, archive, or kill; pass keep to revert to leaving sessions in place")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateProjectPathFlag, "project-path", "", "Move the task to this git repository (distinct from --repo, which scopes its current project)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateEnabledFlag, "enabled", "", "Enable or disable the task (true/false)")
	tasksUpdateCmd.Flags().StringVar(&taskUpdateProgramFlag, "program", "", "New program to run (one of: "+tmux.SupportedProgramsString()+"; leave unset to keep the current one)")

	TasksCmd.AddCommand(tasksListCmd)
	TasksCmd.AddCommand(tasksGetCmd)
	TasksCmd.AddCommand(tasksShowCmd)
	TasksCmd.AddCommand(tasksAddCmd)
	TasksCmd.AddCommand(tasksUpdateCmd)
	TasksCmd.AddCommand(tasksRemoveCmd)
	TasksCmd.AddCommand(tasksRestartCmd)
	TasksCmd.AddCommand(tasksRunCmd)
}
