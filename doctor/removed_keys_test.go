package doctor

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCheckRemovedRootAgentKeys_WarnsPerFile pins the #8247 visibility
// property: a file that still holds inert root-agent keys gets its own WARN
// row naming the file and the remedy — a user who never edits config sees the
// notice where they look, not once in a log they never open. The rows are
// advisory: inert keys are not an unhealthy state, so they must not drive the
// exit code.
func TestCheckRemovedRootAgentKeys_WarnsPerFile(t *testing.T) {
	files := []string{
		"/home/x/.agent-factory/config.toml",
		"/home/x/.agent-factory/projects/prj_abc123/config.toml",
	}
	report := &Report{}
	ctx := &scanContext{opts: Options{removedRootAgentKeyFiles: func() ([]string, error) {
		return files, nil
	}}}
	checkRemovedRootAgentKeys(ctx, report)

	rows := findCheckRows(report, "removed root-agent keys")
	require.Len(t, rows, len(files), "every file still holding the keys gets its own row")
	for i, row := range rows {
		assert.Equal(t, StatusWarn, row.Status)
		assert.False(t, row.Problem, "inert keys are advisory — never an exit-1 problem")
		assert.Contains(t, row.Detail, files[i], "the row names the file that holds the keys")
		assert.Contains(t, row.Remediation, "af config migrate")
		assert.Equal(t, sectionConfig, row.Section)
	}
	assert.Equal(t, 0, report.UnresolvedCount())
}

// TestCheckRemovedRootAgentKeys_CleanIsSilent pins the other half: a machine
// with no stale keys gets no rows at all — the check never invents noise.
func TestCheckRemovedRootAgentKeys_CleanIsSilent(t *testing.T) {
	report := &Report{}
	ctx := &scanContext{opts: Options{removedRootAgentKeyFiles: func() ([]string, error) {
		return nil, nil
	}}}
	checkRemovedRootAgentKeys(ctx, report)

	assert.Empty(t, findCheckRows(report, "removed root-agent keys"))
}

// TestCheckRemovedRootAgentKeys_SweepErrorWarns makes an unsweepable registry
// a named row rather than silence — "no rows" must never mean "never looked".
func TestCheckRemovedRootAgentKeys_SweepErrorWarns(t *testing.T) {
	report := &Report{}
	ctx := &scanContext{opts: Options{removedRootAgentKeyFiles: func() ([]string, error) {
		return nil, errors.New("registry unreadable: permission denied")
	}}}
	checkRemovedRootAgentKeys(ctx, report)

	rows := findCheckRows(report, "removed root-agent keys")
	require.Len(t, rows, 1)
	assert.Equal(t, StatusWarn, rows[0].Status)
	assert.False(t, rows[0].Problem)
	assert.Contains(t, rows[0].Detail, "permission denied")
}
