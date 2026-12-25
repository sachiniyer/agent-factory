package daemon

import (
	"encoding/json"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/require"
)

// storedRowByTitle decodes the repo's persisted rows and returns the one with
// title. Tests read rows this way rather than matching text in what
// LoadRepoInstances returns: the array's whitespace is not specified, so a
// compact-text match can stop matching, and a NotContains can pass without
// checking anything (#8861).
func storedRowByTitle(t *testing.T, repoID, title string) (session.InstanceData, bool) {
	t.Helper()
	raw, err := config.LoadRepoInstances(repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	for _, row := range rows {
		if row.Title == title {
			return row, true
		}
	}
	return session.InstanceData{}, false
}
