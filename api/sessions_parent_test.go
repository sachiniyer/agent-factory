package api

// Tests for the create-tree flags' refusal mapping (#8235 PR 3): a --parent
// cycle or cross-project name, an unmatched --parent/--report-to, a bad
// --report-to grammar, and a dead session claim all exit 2 — the daemon's
// leads flattened over the socket and the locally-raised usage class map to
// the same code.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateExitCodeMapsRefusalsTo2(t *testing.T) {
	for _, lead := range []string{
		daemon.CreateParentCycleLead,
		daemon.CreateParentForeignLead,
		daemon.CreateParentMissLead,
		daemon.CreateCallerMissLead,
		daemon.CreateReportToLead,
	} {
		// The gob socket flattens the refusal to message text that merely
		// CONTAINS the lead, so match on a wrapped sentence, not a prefix.
		err := errors.New("create failed: " + lead + ": details here")
		assert.Equal(t, 2, createExitCode(err), "lead %q must exit 2", lead)
	}
}

// A remote create refusal arrives as an envelope code, not a message the
// leads can match — the sandbox scrub replaces daemon-composed error text
// with "the request was not accepted" while keeping error.code. The code
// still maps to the documented exit 2, so a sandbox caller can tell a
// refusal (never retry) from a transport failure (retry). Mirrors
// TestMailExitCode_MapsRemoteOutcomeCodes: the same envelope shape maps to
// 2 under both verbs.
func TestCreateExitCode_MapsRemoteOutcomeCodes(t *testing.T) {
	// The exact shape a sandbox-credentialed create refusal comes back as:
	// the scrubbed message plus the mail_refusal code.
	assert.Equal(t, 2, createExitCode(&apiclient.MailOutcomeError{
		Code: apiproto.ErrorCodeMailRefusal, Message: "the request was not accepted"}))
	// Wrapped the way remoteMutationError would leave it — errors.As must
	// see through the wrap.
	assert.Equal(t, 2, createExitCode(fmt.Errorf("af sessions create: %w", &apiclient.MailOutcomeError{
		Code: apiproto.ErrorCodeMailRefusal, Message: "the request was not accepted"})))
}

func TestCreateExitCodeMapsUsageErrorTo2(t *testing.T) {
	assert.Equal(t, 2, createExitCode(createUsage("--report-to: invalid mail address")))
}

func TestCreateExitCodeLeavesOrdinaryFailuresAt1(t *testing.T) {
	assert.Equal(t, 1, createExitCode(errors.New("daemon not running")))
	assert.Equal(t, 1, createExitCode(errors.New("failed to create instance: provision failed")))
}

// --report-to's grammar is checked before the request leaves, where a bad
// flag can still refuse cleanly; the trailing space case trims away.
func TestCreateDispatchFlagsValidatesReportTo(t *testing.T) {
	old := createReportToFlag
	t.Cleanup(func() { createReportToFlag = old })
	// No pane identity: the claim resolves empty, so this test never reaches
	// the daemon lookup regardless of where it runs.
	t.Setenv("TMUX", "")

	createReportToFlag = "task:abc" // sender-only: cannot receive mail
	_, _, _, err := createDispatchFlags()
	require.Error(t, err)
	assert.Equal(t, 2, createExitCode(err), "a bad --report-to is a create usage refusal")

	createReportToFlag = "  human  "
	reportTo, parent, _, err := createDispatchFlags()
	require.NoError(t, err)
	assert.Equal(t, "human", reportTo)
	assert.Empty(t, parent)
}

// --parent's help must render `--parent title`: pflag takes the first
// back-quoted word in the usage string as the metavar (ahead of
// Value.Type()), so `none` in backticks silently replaced the intended
// metavar and disagreed with generated docs (#8253 play-test F6). Keep
// `none` unquoted in the prose.
func TestCreateHelpRendersParentTitleMetavar(t *testing.T) {
	usage := sessionsCreateCmd.Flags().FlagUsages()
	assert.Contains(t, usage, "--parent title", "--help must show `--parent title`")
	assert.NotContains(t, usage, "--parent none", "the literal `none` belongs to the prose, not the metavar")
}

// The disk-fallback projection carries the same effective report_to the
// snapshot stamps (#8253 F4): a record written before the tree fields
// existed reads "human", a child without a stored value reads its parent's
// title, and a stored value is never shadowed.
func TestFillTreeFieldsDiskFallbackStampsEffectiveReportTo(t *testing.T) {
	siblings := []session.InstanceData{{ID: "parent-id", Title: "caller"}}

	old := session.InstanceData{ID: "lone-id", Title: "lone"} // a pre-field record
	fillTreeFields(&old, siblings)
	assert.Equal(t, "human", old.ReportTo)
	assert.Empty(t, old.Parent)

	child := session.InstanceData{ID: "child-id", Title: "child", ParentID: "parent-id"}
	fillTreeFields(&child, siblings)
	assert.Equal(t, "caller", child.Parent)
	assert.Equal(t, "caller", child.ReportTo)

	stored := session.InstanceData{ID: "s-id", Title: "s", ReportTo: "other"}
	fillTreeFields(&stored, siblings)
	assert.Equal(t, "other", stored.ReportTo)
}
