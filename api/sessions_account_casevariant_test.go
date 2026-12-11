package api

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
)

// TestLocalCreateInputs_RefusesACaseVariantAccount is the operator-facing surface
// of the case-variant bug: `af sessions create --agent codex --account Work` (or
// any other flow that resolves a create through localCreateInputs) feeds the
// raw, trimmed-but-uncanonicalized --account into agentaccount.Selected at
// sessions.go's pre-check. Before the fix, Selected on a case-insensitive
// filesystem accepted a case-variant of a registered name and returned it as a
// distinct identity, which then propagated into the daemon request's Account
// field. This test drives that exact pre-check (localCreateInputs) with a
// case-variant and asserts the request is refused — so the non-canonical
// spelling never reaches the daemon, the persisted instance, or the downstream
// byte-exact guards.
func TestLocalCreateInputs_RefusesACaseVariantAccount(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)

	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", repo).Run())

	// Register the canonical spelling "work" under the config home that
	// localCreateInputs consults (config.GetConfigDir() at sessions.go:965).
	cfgHome, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(cfgHome, "codex", "work")
	require.NoError(t, err)

	setSessionsCreateFlags(t, "case-variant-precheck", repo, false, false)
	prevProgram, prevAccount := createProgramFlag, createAccountFlag
	createProgramFlag, createAccountFlag = "codex", "Work"
	t.Cleanup(func() { createProgramFlag, createAccountFlag = prevProgram, prevAccount })

	_, _, err = localCreateInputs("case-variant-precheck", false)
	require.Error(t, err, "a case-variant of a registered account must be refused at the "+
		"create pre-check, not propagated into the daemon request")
	require.True(t, strings.Contains(err.Error(), "collides with existing account"),
		"the refusal must name the collision, got: %v", err)

	// The canonical spelling still passes the pre-check (happy-path regression).
	createProgramFlag, createAccountFlag = "codex", "work"
	_, _, err = localCreateInputs("case-variant-precheck", false)
	require.NoError(t, err, "the canonical spelling must still pass the pre-check")
}
