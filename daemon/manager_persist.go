package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// appendInstanceData adds a create's row. A current file takes the row writer
// (#8861): only the new row is encoded, every stored row keeps its bytes, and
// the poll's caches are told about the write, so neither this append (under
// m.mu, in the create's commit) nor the next poll decodes every row of a large
// file. A file the row writer will not append to, or one already holding a row
// with this title (a Loading ghost to replace, or a conflict to report), takes
// the whole-file path below, which decides as it always has.
func appendInstanceData(repoID string, data session.InstanceData) error {
	data = data.ForStorage()
	row, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to encode instance %q: %w", data.Title, err)
	}
	sameTitle := false
	written, err := config.AppendRepoInstanceRow(repoID, func(keys []config.InstanceRowKey) (json.RawMessage, error) {
		for _, key := range keys {
			if key.Title == data.Title {
				sameTitle = true
				return nil, nil
			}
		}
		return row, nil
	})
	switch {
	case err == nil && !sameTitle:
		refreshRepoFileCache.NoteWrite(repoID, written)
		refreshRowOutcomes.noteWrite(repoID, written)
		return nil
	case err != nil && !errors.Is(err, config.ErrInstanceRowsNotCurrent):
		return err
	}
	return appendInstanceDataWholeFile(repoID, data)
}

// appendInstanceDataWholeFile is the append that decodes and re-encodes every
// stored row; appendInstanceData's fallback.
func appendInstanceDataWholeFile(repoID string, data session.InstanceData) error {
	return config.UpdateRepoInstances(repoID, func(raw json.RawMessage) (json.RawMessage, error) {
		var existing []session.InstanceData
		if err := json.Unmarshal(raw, &existing); err != nil {
			return nil, fmt.Errorf("failed to parse existing instances: %w", err)
		}
		for i := range existing {
			if existing[i].Title != data.Title {
				continue
			}
			// A Loading ghost left by an older TUI binary (#551) should
			// be overwritten rather than blocking the new session.
			// validateTitleAvailableLocked already cleared this title,
			// so reaching here under a same-titled non-Loading entry
			// is a real conflict.
			if existing[i].Status == session.Loading {
				existing[i] = data
				return json.MarshalIndent(existing, "", "  ")
			}
			return nil, fmt.Errorf("session with title %q already exists: %w", data.Title, errConcurrentCreate)
		}
		existing = append(existing, data)
		return json.MarshalIndent(existing, "", "  ")
	})
}

// testHookPersistInstanceData runs on every targeted record write, after the
// storage projection is applied and before any disk I/O, so a test can fail one
// exact write in isolation. The #2781 duplicate-delivery repro needs the handoff
// settlement's persist — and only that one — to fail while every other write in
// the same session stays real. Returns nil in production, and for any write a
// test does not target.
var testHookPersistInstanceData = func(string, session.InstanceData) error { return nil }

// persistInstanceData replaces the on-disk record for data.Title in repoID's
// instances file with data, under the per-repo file lock, leaving every other
// record untouched. It is the targeted, clobber-safe persist primitive for
// in-place mutations of an existing session (CloseTab, status/limit
// polls, archive) — the single-writer direction of #960 — analogous to
// appendInstanceData for creates and DeleteInstanceByStableID for kills. It
// deliberately does NOT use a whole-list SaveInstances, which would re-serialize
// the manager's entire view and reintroduce the dual-writer clobber surface #960
// is retiring.
//
// It matches the row to overwrite by title AND stable id (#1723, the same
// "key by stable id, not title/ordinal" class as #1678/#1738): if a record with
// the same title carries a DIFFERENT stable id, a kill/recreate has replaced the
// session out from under this writer, so it REFUSES to write rather than clobber
// the new instance's identity with the caller's stale data. stableIDCompatible
// treats an empty id on either side as a match, so legacy records without a
// stored id, and callers whose in-memory instance predates the id, still persist.
// Errors when no record with that title exists (the caller already resolved a
// live instance, so a missing disk record means storage drifted out from under
// us).
// errStorageIdentityChanged marks the same-title/different-id refusal: the
// durable row's stable id belongs to a different (newer) instance, so no
// retry of the write or delete can succeed against it — a permanent
// condition the kill retry classifies as needs-operator (#8265).
var errStorageIdentityChanged = errors.New("identity changed in storage")

func persistInstanceData(repoID string, data session.InstanceData) error {
	errs, fileErr := persistInstancesData(repoID, []session.InstanceData{data})
	if fileErr != nil {
		return fileErr
	}
	return errs[0]
}

// persistInstancesData is persistInstanceData for several rows of one repo in
// ONE read-modify-write of its instances file. errs holds each row's own
// outcome, in order; fileErr is a failure of the file itself, which no row
// reached, and is returned with errs nil. Every row is matched and refused
// exactly as persistInstanceData matches and refuses it, and a refused or
// hook-failed row leaves the others to land. One write matters on a large
// home: a write re-reads and re-serializes every stored row, so a pass that
// flags thousands of rows one write at a time cost thousands of whole-file
// rewrites (#6976).
func persistInstancesData(repoID string, rows []session.InstanceData) (errs []error, fileErr error) {
	errs = make([]error, len(rows))
	pending := make(map[int]session.InstanceData, len(rows))
	for i, data := range rows {
		data = data.ForStorage()
		if err := testHookPersistInstanceData(repoID, data); err != nil {
			errs[i] = err
			continue
		}
		pending[i] = data
	}
	if len(pending) == 0 {
		return errs, nil
	}
	found := make(map[int]bool, len(pending))
	sameTitleDifferentID := make(map[int]bool)
	// Only the matched rows are encoded; every other stored row keeps its bytes
	// (config.UpdateRepoInstanceRows, #6976).
	written, err := config.UpdateRepoInstanceRows(repoID, func(keys []config.InstanceRowKey) (map[int]json.RawMessage, error) {
		byTitle := make(map[string][]int, len(keys))
		for j, key := range keys {
			byTitle[key.Title] = append(byTitle[key.Title], j)
		}
		replacements := make(map[int]json.RawMessage, len(pending))
		for i, data := range pending {
			// Prefer the row whose stable id matches; only if NO same-titled row
			// shares this id do we treat it as an identity change. Scanning every
			// same-titled row (rather than deciding on the first) keeps a stray
			// duplicate-title row — a foreign id ordered before the real one —
			// from masking the legitimate write and failing a live caller
			// (Greptile P1).
			for _, j := range byTitle[data.Title] {
				if stableIDCompatible(keys[j].ID, data.ID) {
					row, err := json.Marshal(data)
					if err != nil {
						return nil, fmt.Errorf("failed to encode instance %q: %w", data.Title, err)
					}
					replacements[j] = row
					keys[j].ID = data.ID
					found[i] = true
					break
				}
				// A same-titled record with a different stable id belongs to a
				// different (newer) session; never overwrite its identity.
				sameTitleDifferentID[i] = true
			}
		}
		// No replacement leaves the file unchanged; the caller turns !found /
		// sameTitleDifferentID into an error below.
		return replacements, nil
	})
	if err != nil {
		return nil, err
	}
	// This process's own write is read back by the next poll as a cache hit
	// rather than a re-parse of every stored row (#6976).
	refreshRepoFileCache.NoteWrite(repoID, written)
	refreshRowOutcomes.noteWrite(repoID, written)
	for i, data := range pending {
		switch {
		case found[i]:
		case sameTitleDifferentID[i]:
			errs[i] = fmt.Errorf("instance %q %w", data.Title, errStorageIdentityChanged)
		default:
			errs[i] = fmt.Errorf("instance %q not found in storage", data.Title)
		}
	}
	return errs, nil
}

// renameInstanceDataTitle rewrites the on-disk record currently stored under
// oldTitle to newData, which carries the session's NEW title and relocated
// worktree path (feat: reuse archived name). It matches the record by oldTitle and
// — when both records carry one — the stable ID, so a title reused elsewhere can't
// misdirect the rewrite. It refuses to proceed if newData.Title already names a
// DIFFERENT record, keeping the rename from clobbering an unrelated session. Errors
// when no record under oldTitle exists (the caller resolved a live archived
// instance, so a missing disk record means storage drifted out from under us).
//
// It runs under m.mu in a create's reservation, so a current file takes the
// row writer (#8861): only the renamed row is encoded, every other row keeps
// its bytes, and the poll's caches are told about the write. A file the row
// writer refuses, or one where a row already holds newData.Title (a Loading
// ghost to drop, or a conflict to report), takes the whole-file path below,
// which decides as it always has.
func renameInstanceDataTitle(repoID, oldTitle string, newData session.InstanceData) error {
	newData = newData.ForStorage()
	row, err := json.Marshal(newData)
	if err != nil {
		return fmt.Errorf("failed to encode instance %q: %w", newData.Title, err)
	}
	newTitleHeld, found := false, false
	written, err := config.ReplaceCurrentRepoInstanceRows(repoID, func(keys []config.InstanceRowKey) (map[int]json.RawMessage, error) {
		for _, key := range keys {
			if key.Title == newData.Title {
				newTitleHeld = true
				return nil, nil
			}
		}
		for j, key := range keys {
			if key.Title == oldTitle && stableIDCompatible(key.ID, newData.ID) {
				found = true
				return map[int]json.RawMessage{j: row}, nil
			}
		}
		return nil, nil
	})
	switch {
	case err == nil && !newTitleHeld:
		if !found {
			return fmt.Errorf("archived instance %q not found in storage", oldTitle)
		}
		refreshRepoFileCache.NoteWrite(repoID, written)
		refreshRowOutcomes.noteWrite(repoID, written)
		return nil
	case err != nil && !errors.Is(err, config.ErrInstanceRowsNotCurrent):
		return err
	}
	return renameInstanceDataTitleWholeFile(repoID, oldTitle, newData)
}

// renameInstanceDataTitleWholeFile is the rename that decodes and re-encodes
// every stored row; renameInstanceDataTitle's fallback.
func renameInstanceDataTitleWholeFile(repoID, oldTitle string, newData session.InstanceData) error {
	found := false
	if err := config.UpdateRepoInstances(repoID, func(raw json.RawMessage) (json.RawMessage, error) {
		var existing []session.InstanceData
		if err := json.Unmarshal(raw, &existing); err != nil {
			return nil, fmt.Errorf("failed to parse existing instances: %w", err)
		}
		// A Loading ghost left by an older TUI binary (#551) does NOT reserve a
		// title: appendInstanceData overwrites a same-titled Loading ghost rather
		// than treating it as a conflict, and findTitleConflictLocked skips Loading
		// rows when deciding a title is free — which is exactly why
		// uniqueArchivedTitleLocked could hand us a newData.Title a ghost still
		// holds. Drop any such ghost before the collision check so the rename
		// REPLACES the ghost instead of writing a second same-titled record beside
		// it (#1951). Without this the ghost's empty ID also makes
		// stableIDCompatible report a match, so the collision guard below
		// never fires and the duplicate persists silently — two rows sharing one
		// title, i.e. instances.json corruption.
		kept := existing[:0]
		for i := range existing {
			if existing[i].Title == newData.Title && existing[i].Status == session.Loading {
				continue
			}
			kept = append(kept, existing[i])
		}
		existing = kept
		for i := range existing {
			if existing[i].Title == newData.Title && !stableIDCompatible(existing[i].ID, newData.ID) {
				return nil, fmt.Errorf("cannot rename archived session to %q: another session already holds that title", newData.Title)
			}
		}
		for i := range existing {
			if existing[i].Title != oldTitle {
				continue
			}
			if !stableIDCompatible(existing[i].ID, newData.ID) {
				continue
			}
			existing[i] = newData
			found = true
			return json.MarshalIndent(existing, "", "  ")
		}
		return raw, nil
	}); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("archived instance %q not found in storage", oldTitle)
	}
	return nil
}

func loadRepoInstanceData(repoID string) ([]session.InstanceData, error) {
	raw, err := config.LoadRepoInstances(repoID)
	if err != nil {
		return nil, err
	}
	freshInstanceRowDecodes.Add(1)
	var data []session.InstanceData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("failed to parse existing instances: %w", err)
	}
	return data, nil
}

// collectTitleRepoPathsOnDisk returns repoID -> repo path for every PERSISTED row
// holding the title, across all repos.
//
// It exists because the in-memory instance map is not proof of uniqueness: a
// repo's row is skipped during refresh when it cannot be restored (its worktree
// or tmux session is gone), so a single in-memory match can hide a second repo
// that also holds the title. Callers union this with their in-memory matches
// before concluding a title is unambiguous — otherwise a daemon-up unscoped
// kill/archive would act on the restored session while the daemon-down disk path
// would correctly refuse to guess.
//
// Corrupted per-repo files are skipped (mirroring findInstanceDataByTitle); a
// failure to enumerate repos at all, or a per-repo file that could not be READ,
// is returned as an error.
//
// The second return names the repos whose file could not be READ. It is not
// optional detail: the caller unions this set with its live match and reads a
// short set as "no other project holds this title", which is the one conclusion
// a partial read cannot support (#3479).
//
// It is a second RETURN rather than an early error on purpose. A gap must be
// reported ALONGSIDE the evidence, never instead of it: refusing here would
// discard the matches the readable repos did yield, and those matches are
// positive findings that settle the ambiguity question on their own. Returning
// them empty made the caller — which resolves its live match when this errors —
// miss a readable second project it used to catch, i.e. strictly worse than the
// fail-open being fixed. Caught in review of #3479 bucket 1.
//
// Defence in depth today: refreshDaemonInstances runs the per-repo file cache
// (config.RepoInstancesFileCache.LoadAll) first, whose loadRepoFile refuses hard
// on an unreadable per-repo file, so findSession never reaches here in that
// state (pinned by TestDaemonLoadGateRefusesUnreadableRepoBeforeAnyTitleResolution).
// Correct on its own terms anyway: an identity guard should not depend on an
// upstream gate nobody thinks of as part of it.
func collectTitleRepoPathsOnDisk(title string) (map[string]string, []config.RepoInstancesSkip, error) {
	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load instances: %w", err)
	}
	found := make(map[string]string)
	for rid, raw := range allInstances {
		var data []session.InstanceData
		if err := json.Unmarshal(raw, &data); err != nil {
			log.WarningLog.Printf("daemon skipping repo %s while checking title ambiguity: corrupted instances.json: %v", rid, err)
			continue
		}
		for i := range data {
			if data[i].Title == title {
				found[rid] = data[i].Path
				break
			}
		}
	}
	return found, unreadable, nil
}

func findInstanceDataByTitle(title, repoID string) (*session.InstanceData, string, error) {
	if repoID != "" {
		data, err := loadRepoInstanceData(repoID)
		if err != nil {
			return nil, "", err
		}
		for i := range data {
			if data[i].Title == title {
				return &data[i], repoID, nil
			}
		}
		return nil, "", scopedInstanceMissError{title: title}
	}

	allInstances, unreadable, err := config.LoadAllRepoInstancesReportingSkipDetails()
	if err != nil {
		return nil, "", fmt.Errorf("failed to load instances: %w", err)
	}
	// Unscoped, so the answer is "(row, repoID)" AND the claim that no other
	// project holds the title — the caller treats that repoID as THE project.
	// A file this could not read is exactly the evidence that would refute the
	// claim, so unlike the corrupted case below there is no answer left worth
	// giving: refuse before scanning rather than resolve a match whose
	// uniqueness is unproven (#3479). The scoped branch above never gets here,
	// so a project scope remains the escape.
	if len(unreadable) > 0 {
		return nil, "", fmt.Errorf("cannot resolve instance %q without a project scope: %s, and any of them may hold this title too; scope the lookup to a project, or %s",
			title, config.DescribeRepoInstancesSkips(unreadable), config.RepoInstancesSkipRemedy(unreadable))
	}
	var corrupted []string
	// Titles are unique per-repo: collect all matches so an unscoped lookup
	// reports ambiguity instead of resolving whichever repo the map walk reached
	// first (the disk mirror of findSession's unscoped branch).
	var matches []session.InstanceData
	var matchRepoIDs []string
	for rid, raw := range allInstances {
		var data []session.InstanceData
		if err := json.Unmarshal(raw, &data); err != nil {
			// Warn and record the corrupted repo rather than silently
			// skipping it (#730). If the target title lives in this repo we
			// would otherwise report a misleading "not found".
			log.WarningLog.Printf("daemon skipping repo %s: corrupted instances.json: %v", rid, err)
			corrupted = append(corrupted, rid)
			continue
		}
		for i := range data {
			if data[i].Title == title {
				matches = append(matches, data[i])
				matchRepoIDs = append(matchRepoIDs, rid)
			}
		}
	}
	// Only a title held by distinct REPOS is ambiguous; duplicate rows inside one
	// repo's instances.json are a corruption artifact, not a cross-project clash.
	if len(session.DedupeSorted(matchRepoIDs)) > 1 {
		paths := make([]string, 0, len(matches))
		for i := range matches {
			paths = append(paths, matches[i].Path)
		}
		return nil, "", session.AmbiguousTitleError(title, paths)
	}
	if len(matches) > 0 {
		return &matches[0], matchRepoIDs[0], nil
	}
	if len(corrupted) > 0 {
		sort.Strings(corrupted)
		return nil, "", fmt.Errorf("instance %q not found; %d repo(s) have a corrupted instances.json that may be hiding it: %s", title, len(corrupted), strings.Join(corrupted, ", "))
	}
	// The none-held half of the contract (#6882): the scan just covered every
	// project, so the miss says no project holds the title and how to scope
	// the next request rather than a bare "not found" that reads as data
	// loss. Its Unwrap keeps the clean-miss sentinel reachable.
	return nil, "", unscopedInstanceMissError{title: title}
}
