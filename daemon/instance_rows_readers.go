package daemon

import (
	"encoding/json"
	"sync/atomic"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// The account loops (account-limit evidence, wall-proof reconciliation, the
// account-handoff title claims) each read every repo's instances.json on
// their own timer and decoded every row — on a home with thousands of
// archived rows, most of their cost (#6976). They now read through the poll's
// file cache, which serves an unchanged file without touching it, and reuse
// the poll's parse of that same file when its signature and bytes still match.

// loadInstancesForReaders is config.LoadAllRepoInstancesReportingSkipDetails
// served from the poll's file cache: the same per-repo arrays and skip list,
// plus each file's signature where the cache could vouch for it. Any cache
// failure falls back to the uncached loader, so a reader's errors and skips
// are exactly what they were.
func loadInstancesForReaders() (map[string]json.RawMessage, map[string]config.RepoFileSignature, []config.RepoInstancesSkip, error) {
	res, err := refreshRepoFileCache.LoadAll()
	if err != nil {
		raw, skips, lerr := config.LoadAllRepoInstancesReportingSkipDetails()
		return raw, nil, skips, lerr
	}
	return res.Instances, res.Signatures, res.Skipped, nil
}

// freshInstanceRowDecodes counts the full decodes of a project's rows that the
// poll's parse did not serve: decodeInstanceRows' misses and every
// loadRepoInstanceData. Tests count them.
var freshInstanceRowDecodes atomic.Int64

// decodeInstanceRows calls fn with each row of repoID's array raw: the poll's
// already-decoded rows when its outcome for this signature describes exactly
// these bytes, else a fresh decode. The error is the decode's, so a corrupt
// file fails its reader as before.
//
// fn gets each row by value, but a reused row shares its slices, maps and
// pointers (tabs, observations, the worktree record…) with the poll's cache and
// every other reader: fn must only read them, and copy before changing one.
func decodeInstanceRows(repoID string, raw json.RawMessage, sig config.RepoFileSignature, fn func(session.InstanceData)) error {
	if outcome, ok := refreshRowOutcomes.get(repoID, sig); ok && outcome.replays(raw) {
		if outcome.corruptErr != nil {
			return outcome.corruptErr
		}
		for i, row := range outcome.rows {
			if w, ok := outcome.written[i]; ok {
				row = w
			}
			fn(row)
		}
		return nil
	}
	freshInstanceRowDecodes.Add(1)
	var rows []session.InstanceData
	if err := json.Unmarshal(raw, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		fn(row)
	}
	return nil
}

// repoRowsViaPoll is loadRepoInstanceData served from the poll's parse
// (#8861): the reservation under m.mu used to decode a project's file a
// second time right after its own refreshLocked had parsed it. The rows come
// back in a top-level slice of the caller's own, so replacing an element is
// safe, but each row shares its nested slices and maps with the poll's cache:
// read them, never write into them. Anything but a clean read — the file
// unread by the cache, or rows that do not decode — takes
// loadRepoInstanceData, so its errors are exactly the ones it gave before.
func repoRowsViaPoll(repoID string) ([]session.InstanceData, error) {
	raws, sigs, _, err := loadInstancesForReaders()
	raw, ok := raws[repoID]
	if err != nil || !ok {
		return loadRepoInstanceData(repoID)
	}
	rows, err := instanceRowsOf(repoID, raw, sigs[repoID])
	if err != nil {
		return loadRepoInstanceData(repoID)
	}
	return rows, nil
}

// instanceRowsOf is decodeInstanceRows collected into a new, preallocated
// slice.
func instanceRowsOf(repoID string, raw json.RawMessage, sig config.RepoFileSignature) ([]session.InstanceData, error) {
	if outcome, ok := refreshRowOutcomes.get(repoID, sig); ok && outcome.replays(raw) && outcome.corruptErr == nil {
		rows := make([]session.InstanceData, len(outcome.rows))
		for i, row := range outcome.rows {
			if w, ok := outcome.written[i]; ok {
				row = w
			}
			rows[i] = row
		}
		return rows, nil
	}
	var rows []session.InstanceData
	err := decodeInstanceRows(repoID, raw, sig, func(row session.InstanceData) { rows = append(rows, row) })
	return rows, err
}
