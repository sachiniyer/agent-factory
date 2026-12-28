package config

import (
	"encoding/json"
	"fmt"
)

// RepointRepoInstanceParents rewrites parent_id from fromID to toID on every
// stored row of one repo — the session tree's "a kill moves its children up
// one layer" (#8899). An empty toID removes the key, the top layer. Only the
// matched rows are re-encoded, and each keeps every other member it holds,
// including ones this binary does not know; every other row keeps its bytes.
func RepointRepoInstanceParents(repoID, fromID, toID string) (InstanceRowsWrite, error) {
	if fromID == "" {
		return InstanceRowsWrite{}, nil
	}
	return updateRepoInstanceRows(repoID, func(_ []InstanceRowKey, rows []json.RawMessage) (map[int]json.RawMessage, error) {
		replacements := make(map[int]json.RawMessage)
		for i, row := range rows {
			var members map[string]json.RawMessage
			if err := json.Unmarshal(row, &members); err != nil {
				return nil, fmt.Errorf("instance row %d: %w", i, err)
			}
			var parent string
			if raw, ok := members["parent_id"]; !ok || json.Unmarshal(raw, &parent) != nil || parent != fromID {
				continue
			}
			if toID == "" {
				delete(members, "parent_id")
			} else {
				members["parent_id"], _ = json.Marshal(toID)
			}
			out, err := json.Marshal(members)
			if err != nil {
				return nil, fmt.Errorf("instance row %d: %w", i, err)
			}
			replacements[i] = out
		}
		return replacements, nil
	})
}
