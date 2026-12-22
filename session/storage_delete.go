package session

import (
	"encoding/json"
	"fmt"

	"github.com/sachiniyer/agent-factory/config"
)

// DeleteInstanceByStableID removes an instance from storage only when the
// record still matches the stable session identity captured by the caller. A
// false nil result means a same-titled record exists but belongs to a different
// instance, so the caller must treat the delete as stale and leave it alone.
//
// A caller with an EMPTY id is a legacy empty-ID ghost kill, and the only row
// it may delete is the ghost's own empty-ID row: a non-empty same-titled record
// is a successor a concurrent title-reuse create committed mid-kill, and
// matching it would delete the successor's fresh durable record and leave a
// running session with no row (#8396 follow-up to #8389/#8396). A non-empty id
// continues to be legacy-compatible in the back-compat direction — it still
// matches a same-titled empty-ID legacy row — so a live kill may reclaim a row
// that lost its durable ID.
//
// It takes the instances flock with a DEADLINE (config.WithFileLockTimeout), not
// the blocking WithFileLock every other Storage writer uses: a contended lock
// surfaces as a retryable config.ErrLockTimeout instead of parking the caller
// forever. See InstanceDeleteLockTimeout for why this writer in particular
// cannot afford an unbounded wait.
func (s *Storage) DeleteInstanceByStableID(title, id string) (bool, error) {
	path, pathErr := config.RepoInstancesPath(s.repoID)
	if pathErr != nil {
		return false, pathErr
	}
	deleted := false
	sameTitleDifferentID := false
	if err := config.WithFileLockTimeout(path, InstanceDeleteLockTimeout, func() error {
		raw, err := s.state.GetInstances(s.repoID)
		if err != nil {
			return err
		}
		if raw == nil || string(raw) == "[]" || string(raw) == "null" {
			return fmt.Errorf("instance not found: %s", title)
		}

		var data []InstanceData
		if err := json.Unmarshal(raw, &data); err != nil {
			return fmt.Errorf("failed to parse instances: %w", err)
		}

		filtered := make([]InstanceData, 0, len(data))
		found := false
		for _, d := range data {
			if d.Title == title {
				if stableIDMatches(d.ID, id) {
					found = true
					deleted = true
					continue
				}
				sameTitleDifferentID = true
			}
			filtered = append(filtered, d)
		}

		if !found {
			if sameTitleDifferentID {
				return nil
			}
			return fmt.Errorf("instance not found: %s", title)
		}

		out, err := json.Marshal(filtered)
		if err != nil {
			return fmt.Errorf("failed to marshal instances: %w", err)
		}
		return s.state.SaveInstances(s.repoID, out)
	}); err != nil {
		return false, err
	}
	return deleted, nil
}

func stableIDMatches(recordID, expectedID string) bool {
	// A caller with an EMPTY expected ID is a legacy empty-ID ghost kill. The
	// only row it may delete is the ghost's OWN empty-ID row: a non-empty
	// same-titled record is a successor a concurrent title-reuse create
	// committed mid-kill, and treating "" as a title wildcard would delete
	// the successor's fresh durable record along with the kill's "already
	// gone" report (#8396 follow-up to #8389/#8396). A non-empty caller ID
	// remains legacy-compatible and matches a same-titled empty-ID row, so
	// a live kill may still reclaim a row that lost its durable ID during
	// a pre-backfill lifetime. Deliberately stricter than daemon's
	// stableIDCompatible, where an empty expected ID is a wildcard — the
	// two are NOT interchangeable.
	if expectedID == "" {
		return recordID == ""
	}
	return recordID == "" || recordID == expectedID
}
