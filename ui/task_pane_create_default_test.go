package ui

import (
	"os"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sachiniyer/agent-factory/schedule"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withRemoteTaskTarget swaps the ui's remote-target seam for the duration of
// the test, mirroring the seam ui/task_path_target_test.go already stubs so the
// remote create-form branch runs without a daemon URL in the environment.
func withRemoteTaskTarget(t *testing.T, remote bool) {
	t.Helper()
	prev := isRemoteTaskTarget
	isRemoteTaskTarget = func() bool { return remote }
	t.Cleanup(func() { isRemoteTaskTarget = prev })
}

// pressN routes the in-pane "n" key — the only production caller of
// EnterCreateMode — through the pane's own key loop, so a test exercises the
// default the user actually sees rather than calling EnterCreateMode directly.
func pressN(tp *TaskPane) {
	tp.SetFocus(true)
	tp.HandleKeyPress(keyRunes("n"))
}

// localCwd returns the test process's working directory, the value the
// pre-fix EnterCreateMode prefilled unconditionally — even in remote mode,
// where it names a checkout on the wrong host.
func localCwd(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err, "os.Getwd must succeed for the assertion baseline")
	require.NotEmpty(t, cwd, "the test cwd must be non-empty to prove the remote prefill is not it")
	return cwd
}

// TestEnterCreateModeRemoteSeedsFromCreateDefaultPath is the core regression:
// in remote mode the create form prefills with the app-seeded daemon-host repo
// root (m.repoRoot), not the local cwd. Before the fix EnterCreateMode fell
// back to os.Getwd() unconditionally, prefilling the form with the local
// machine's cwd — a path the daemon then rejects as not existing on its host.
func TestEnterCreateModeRemoteSeedsFromCreateDefaultPath(t *testing.T) {
	withRemoteTaskTarget(t, true)
	cwd := localCwd(t)

	tp := NewTaskPane()
	tp.SetCreateDefaultPath("/srv/daemon-host/alpha")

	pressN(tp)

	require.True(t, tp.IsCreating(), "n must open the create form")
	assert.Equal(t, "/srv/daemon-host/alpha", tp.editPath.Value(),
		"remote create form prefills with the daemon-host repo root, never the local cwd")
	assert.NotEqual(t, cwd, tp.editPath.Value(),
		"the local cwd must not leak into a remote create form's default path")
}

// TestEnterCreateModeRemoteWithoutSeedLeavesFieldEmpty covers the registry-mode
// / no-active-project case: there is no daemon-host repo root to seed, so the
// field is left empty for the user to type a checkout explicitly — honest,
// rather than a wrong-machine default presented as valid. The #924 "empty path
// rejected" concern does not apply remotely (the user is typing a daemon-side
// path), and validateForm surfaces "project path is required" on submit.
func TestEnterCreateModeRemoteWithoutSeedLeavesFieldEmpty(t *testing.T) {
	withRemoteTaskTarget(t, true)
	cwd := localCwd(t)

	tp := NewTaskPane()
	// No SetCreateDefaultPath: registry mode, no active project.

	pressN(tp)

	require.True(t, tp.IsCreating())
	assert.Empty(t, tp.editPath.Value(),
		"with no daemon-host seed the remote form opens empty, not with the local cwd")
	assert.NotEqual(t, cwd, tp.editPath.Value(),
		"the local cwd must never be the remote default, seed or no seed")
}

// TestEnterCreateModeRemoteNeverPrefillsLocalCwd sweeps the remote prefill
// across seeded and unseeded panes to pin the invariant: this machine's cwd
// is never the default in remote mode, regardless of how much of a seed is
// present. The pre-fix code path is the os.Getwd() fallback this replaces.
func TestEnterCreateModeRemoteNeverPrefillsLocalCwd(t *testing.T) {
	withRemoteTaskTarget(t, true)
	cwd := localCwd(t)

	for _, seed := range []string{"", "/srv/box/alpha", "~/daemon/checkout"} {
		tp := NewTaskPane()
		if seed != "" {
			tp.SetCreateDefaultPath(seed)
		}
		pressN(tp)
		assert.NotEqual(t, cwd, tp.editPath.Value(),
			"remote create form (seed=%q) must never prefill with the local cwd", seed)
		if seed != "" {
			assert.Equal(t, seed, tp.editPath.Value(),
				"remote create form (seed=%q) prefills with the daemon-host seed", seed)
		} else {
			assert.Empty(t, tp.editPath.Value(),
				"remote create form with no seed opens empty")
		}
	}
}

// TestEnterCreateModeLocalFallsBackToCwd is the local-mode control: the #924
// rationale for the os.Getwd() fallback still stands locally (the cwd is a
// usually-valid prefill save-time validation would otherwise reject as empty),
// so the fix must leave local behavior byte-for-byte unchanged.
func TestEnterCreateModeLocalFallsBackToCwd(t *testing.T) {
	withRemoteTaskTarget(t, false)
	cwd := localCwd(t)

	tp := NewTaskPane()
	// No explicit default, no app seed: the pre-fix and post-fix behavior
	// must both prefill with the local cwd.
	tp.EnterCreateMode("")

	require.True(t, tp.IsCreating())
	assert.Equal(t, cwd, tp.editPath.Value(),
		"local create form still prefills with this machine's cwd")
}

// TestEnterCreateModeLocalIgnoresCreateDefaultPath proves the app-seeded
// createDefaultPath is consulted only in remote mode: locally the cwd fallback
// wins, so wiring SetCreateDefaultPath from m.repoRoot in both modes changes
// nothing about local behavior. This keeps the local path (and every local
// test that presses n without a seed) untouched.
func TestEnterCreateModeLocalIgnoresCreateDefaultPath(t *testing.T) {
	withRemoteTaskTarget(t, false)
	cwd := localCwd(t)

	tp := NewTaskPane()
	tp.SetCreateDefaultPath("/some/local/repo")

	pressN(tp)

	require.True(t, tp.IsCreating())
	assert.Equal(t, cwd, tp.editPath.Value(),
		"local create form prefills with the cwd even when a default seed is set; the seed is remote-only")
}

// TestEnterCreateModeExplicitDefaultWinsOverSeed guards the explicit-path
// callers (and the comment in app/delete_project.go): an explicit defaultPath
// always takes precedence over the app-seeded default, so passing m.repoRoot
// at an entry point — or a test calling EnterCreateMode with a concrete path
// — is not silently overridden by the stored seed.
func TestEnterCreateModeExplicitDefaultWinsOverSeed(t *testing.T) {
	withRemoteTaskTarget(t, true)

	tp := NewTaskPane()
	tp.SetCreateDefaultPath("/srv/daemon/seeded")

	tp.EnterCreateMode("/srv/daemon/explicit")

	require.True(t, tp.IsCreating())
	assert.Equal(t, "/srv/daemon/explicit", tp.editPath.Value(),
		"an explicit defaultPath always wins over the seeded default")
}

// TestSetCreateDefaultPathDropsRememberedCreatePath pins the project-switch
// re-seed: a create captures its prefill, and without SetCreateDefaultPath
// dropping the remembered path the outgoing project's root would persist as
// the default across a project switch — re-binding a task to the previous
// project's daemon path. SetCreateDefaultPath clears the cache so the next n
// re-derives the default from the INCOMING project's seed.
func TestSetCreateDefaultPathDropsRememberedCreatePath(t *testing.T) {
	withRemoteTaskTarget(t, true)

	tp := NewTaskPane()
	tp.SetCreateDefaultPath("/srv/daemon/projectA")
	pressN(tp)
	require.Equal(t, "/srv/daemon/projectA", tp.editPath.Value(),
		"project A prefill")

	// Simulate a project switch: the app re-seeds from the new project's
	// m.repoRoot and the remembered createPath (project A's root) is dropped.
	tp.SetFocus(false) // close the form the way a real switch path does
	tp.SetCreateDefaultPath("/srv/daemon/projectB")

	pressN(tp)
	assert.Equal(t, "/srv/daemon/projectB", tp.editPath.Value(),
		"after a project switch the create form re-derives its prefill from the incoming project's root")
	assert.NotEqual(t, "/srv/daemon/projectA", tp.editPath.Value(),
		"the outgoing project's daemon path must not persist as the default across a switch")
}

// TestEnterCreateModeRemotePrefillSurvivesValidateForm proves the seeded
// daemon-host path flows through the save path unchanged: in remote mode
// validateForm keeps an absolute path as-typed (shape check only, no local
// git probe), so the prefilled default is accepted rather than rejected as a
// non-existent local repo. This is the end of the path the bug report traces
// (default → initForm → validateForm → ConsumePendingCreate).
func TestEnterCreateModeRemotePrefillSurvivesValidateForm(t *testing.T) {
	withRemoteTaskTarget(t, true)

	tp := NewTaskPane()
	tp.SetCreateDefaultPath("/srv/daemon/alpha")
	pressN(tp)
	require.Equal(t, "/srv/daemon/alpha", tp.editPath.Value())

	// Fill the other required fields (name + cron trigger + prompt) so only
	// the path field is under test, then validate.
	tp.editName.SetValue("remote task")
	sc, ok := schedule.ParseCron("0 9 * * *")
	require.True(t, ok)
	tp.schedule.seed(sc)
	tp.editPrompt.SetValue("run on the daemon host")

	msg, field := tp.validateForm()
	assert.Equal(t, "", msg, "a daemon-host absolute path passes remote shape validation")
	assert.Equal(t, -1, field, "no field is flagged")
	assert.Equal(t, "/srv/daemon/alpha", tp.editPath.Value(),
		"the validated path is kept as-typed, exactly what the daemon receives")
}

// TestEnterCreateModeRemotePrefilledDraftCarriesDaemonPath is the full
// end-to-end: submit the prefilled remote create form and confirm the draft
// the app layer would hand the daemon carries the daemon-host seed, not the
// local cwd. The daemon's validateTaskProjectPath would otherwise reject the
// local cwd with "does not exist on the daemon host".
func TestEnterCreateModeRemotePrefilledDraftCarriesDaemonPath(t *testing.T) {
	withRemoteTaskTarget(t, true)
	cwd := localCwd(t)

	tp := NewTaskPane()
	tp.SetCreateDefaultPath("/srv/daemon/alpha")
	pressN(tp)

	// Fill name + prompt and submit (the schedule picker defaults to a valid
	// daily cron), leaving the prefilled path field untouched.
	fillCreateForm(t, tp, "remote task")
	tabTo(tp, taskFocusSave)
	tp.HandleKeyPress(tea.KeyMsg{Type: tea.KeyEnter})

	require.True(t, tp.HasPendingCreate(), "the prefilled daemon path must let the form submit")
	draft := tp.ConsumePendingCreate()
	assert.Equal(t, "/srv/daemon/alpha", draft.Path,
		"the create draft carries the daemon-host seed to the daemon")
	assert.NotEqual(t, cwd, draft.Path,
		"the create draft must not carry this machine's cwd to the daemon")
}
