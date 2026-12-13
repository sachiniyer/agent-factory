package session

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The off-box shell/process tab create and sweep-adoption paths (addOffBoxTab
// and applyOffBoxRoster) must enforce the same "index 0 is reserved for the
// agent tab" invariant that every metadata-tab path (AddWebTab/AddVSCodeTab/
// AddDocsTab) already enforces. A failed off-box restore leaves started=true
// with an empty roster — exactly the window in which remote Launch's
// len(i.Tabs)==0 seeding must still run. A shell or process tab admitted into
// that empty slot would permanently take index 0 and suppress agent seeding.

// offBoxFailedRestoreInstance builds the exact failed-restore state that
// TestAddWebTab_RejectsFailedRestoreBeforeAgentTab uses — started=true with an
// empty roster and LiveLost — then attaches the fake tab-API sandbox so the
// off-box create path is reachable. rc and sb are the fake sandbox halves.
func offBoxFailedRestoreInstance(t *testing.T, rc *remoteAgentClient) *Instance {
	t.Helper()
	inst, err := FromInstanceData(InstanceData{
		Title:       "failed-restore",
		BackendType: "ssh",
		Status:      Archived,
	})
	require.NoError(t, err)
	require.NoError(t, inst.Transition(BeginRestore()))
	require.NoError(t, inst.Transition(AbortRestoreToLost()))
	require.True(t, inst.Started(), "Lost restore retries require started=true")
	require.Empty(t, inst.GetTabs(), "remote Launch has not seeded the agent tab")

	// Attach the live tab-API sandbox: without this, AddShellTabWithID would
	// fall through to the local path (no worktree) rather than dispatching to
	// addOffBoxTab. Clearing agentSrv forces AgentServer() to rebuild from the
	// live remoteClient instead of a cached deadRemoteAgentServer.
	inst.mu.Lock()
	inst.remoteClient = rc
	inst.agentSrv = nil
	inst.mu.Unlock()
	require.True(t, inst.AgentServer().(*remoteAgentServer).idNative(), "sandbox answered health")
	require.True(t, inst.offBoxTabAPI(), "sandbox advertises tab-api")
	return inst
}

// A shell tab created on a failed-restore row (started=true, empty roster) must
// be refused: index 0 is reserved for the agent, and admitting the shell there
// would permanently suppress remote Launch's len(i.Tabs)==0 seeding.
func TestAddOffBoxShellTab_RefusesBeforeAgentTabSeeded(t *testing.T) {
	rc, sb := newFakeTabSandbox(t, []string{"tab-api", tabIDAddressingFeature})
	inst := offBoxFailedRestoreInstance(t, rc)

	_, err := inst.AddShellTabWithID("shell-id-1")
	require.Error(t, err, "a shell tab must not take the reserved agent slot")
	assert.Contains(t, strings.ToLower(err.Error()), "agent tab")
	require.Empty(t, inst.GetTabs(), "a refused create must leave slot 0 empty for remote Launch")

	sb.mu.Lock()
	assert.Empty(t, sb.creates, "the guard fires before the sandbox create, so nothing was spawned")
	sb.mu.Unlock()
}

// The same guard covers a process tab: it carries a command, so spawning it
// into the agent slot would not only corrupt the roster but also run a command.
func TestAddOffBoxProcessTab_RefusesBeforeAgentTabSeeded(t *testing.T) {
	rc, sb := newFakeTabSandbox(t, []string{"tab-api", tabIDAddressingFeature})
	inst := offBoxFailedRestoreInstance(t, rc)

	_, err := inst.AddProcessTabWithID("proc-id-1", "echo hi", "")
	require.Error(t, err, "a process tab must not take the reserved agent slot")
	assert.Contains(t, strings.ToLower(err.Error()), "agent tab")
	require.Empty(t, inst.GetTabs(), "a refused create must leave slot 0 empty for remote Launch")

	sb.mu.Lock()
	assert.Empty(t, sb.creates, "the guard fires before the sandbox create, so nothing was spawned")
	sb.mu.Unlock()
}

// Once remote Launch has seeded the agent tab into slot 0, the off-box create
// path must admit a shell tab after it — no regression in the happy path.
func TestAddOffBoxShellTab_AdmittedAfterAgentTabSeeded(t *testing.T) {
	rc, _ := newFakeTabSandbox(t, []string{"tab-api", tabIDAddressingFeature})
	inst := offBoxFailedRestoreInstance(t, rc)

	// Simulate remote Launch seeding the agent tab.
	inst.mu.Lock()
	inst.Tabs = []*Tab{newRemoteAgentTab()}
	inst.mu.Unlock()

	tab, err := inst.AddShellTabWithID("shell-id-1")
	require.NoError(t, err)
	assert.Equal(t, "shell-id-1", tab.ID)

	tabs := inst.GetTabs()
	require.Len(t, tabs, 2)
	assert.Equal(t, TabKindAgent, tabs[0].Kind, "the agent tab stays pinned at slot 0")
	assert.Equal(t, TabKindShell, tabs[1].Kind, "the shell tab sits after the agent")
	assert.Equal(t, "shell-id-1", tabs[1].ID)
}

// The sweep-side adoption path (applyOffBoxRoster) must refuse to adopt a tab
// when the agent slot is empty — the same invariant as the create path. The
// sweep must NOT latch the intent as adopted, so a later sweep retries once the
// agent tab has been seeded.
func TestApplyOffBoxRoster_RefusesBeforeAgentTabSeeded(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)

	// An uncertain create leaves an intent; the sandbox tab exists but the
	// daemon roster does not carry it yet.
	sb.mu.Lock()
	sb.dropCreate = true
	sb.mu.Unlock()
	_, err := inst.AddProcessTabWithID("", "deploy.sh", "")
	require.Error(t, err)
	require.Equal(t, 1, sb.execs("deploy.sh"), "the sandbox did start it")
	require.Empty(t, rosterIDs(inst), "nothing is claimed while the outcome is unknown")

	// Simulate the failed-restore state: the agent tab has not been seeded, so
	// the roster is empty while started stays true.
	inst.mu.Lock()
	inst.Tabs = nil // drop the seeded agent tab; slot 0 is empty
	inst.mu.Unlock()
	require.True(t, inst.Started())

	require.False(t, inst.ReconcileOffBoxTabs(), "an adoption before the agent tab is seeded changes nothing")
	require.Empty(t, inst.GetTabs(), "the sandbox tab is not spliced into the reserved slot")

	present, adopted := intentAdopted(inst, "deploy.sh")
	require.True(t, present, "the intent stays so a later sweep can retry")
	require.False(t, adopted, "a refused adoption must not latch the intent")
	// The sandbox still holds the tab: nothing was closed or preempted.
	assert.Len(t, sb.ids(), 1, "the sandbox tab survives the refused adoption")

	// remote Launch seeds the agent tab; the next sweep adopts the pending tab
	// AFTER it, not into slot 0.
	inst.mu.Lock()
	inst.Tabs = []*Tab{newRemoteAgentTab()}
	inst.mu.Unlock()
	require.True(t, inst.ReconcileOffBoxTabs(), "the un-latched intent is adopted once the agent tab is seeded")

	tabs := inst.GetTabs()
	require.Len(t, tabs, 2)
	assert.Equal(t, TabKindAgent, tabs[0].Kind, "the agent tab stays pinned at slot 0")
	assert.Equal(t, TabKindProcess, tabs[1].Kind, "the process tab sits after the agent")
	assert.Equal(t, sb.ids(), rosterIDs(inst), "daemon and sandbox rosters agree")

	// Idempotent: a second sweep finds the tab already on the roster.
	inst.ReconcileOffBoxTabs()
	assert.Len(t, rosterIDs(inst), 1, "adoption is idempotent")
}

// A shell tab's adoption by the sweep is also refused before the agent tab is
// seeded, mirroring the create path.
func TestApplyOffBoxRoster_ShellTabRefusesBeforeAgentTabSeeded(t *testing.T) {
	sb, inst := newLifecycleSandbox(t)

	// An uncertain shell-tab create leaves an intent and a sandbox tab.
	sb.mu.Lock()
	sb.dropCreate = true
	sb.mu.Unlock()
	_, err := inst.AddShellTabWithID("shell-sweep")
	require.Error(t, err)
	require.Equal(t, 1, sb.execs(""), "the sandbox did start the shell")
	require.Empty(t, rosterIDs(inst))

	// Empty roster: the agent tab has not been seeded.
	inst.mu.Lock()
	inst.Tabs = nil
	inst.mu.Unlock()

	require.False(t, inst.ReconcileOffBoxTabs(), "a shell adoption before the agent tab is seeded changes nothing")
	require.Empty(t, inst.GetTabs(), "the shell tab is not spliced into the reserved slot")
	present, adopted := intentAdopted(inst, "")
	require.True(t, present, "the intent stays for a retry")
	require.False(t, adopted, "a refused adoption must not latch the intent")

	// Once the agent tab is seeded, the sweep adopts the shell.
	inst.mu.Lock()
	inst.Tabs = []*Tab{newRemoteAgentTab()}
	inst.mu.Unlock()
	require.True(t, inst.ReconcileOffBoxTabs(), "the shell is adopted after the agent tab seeds")
	tabs := inst.GetTabs()
	require.Len(t, tabs, 2)
	assert.Equal(t, TabKindAgent, tabs[0].Kind)
	assert.Equal(t, TabKindShell, tabs[1].Kind)
	assert.Equal(t, "shell-sweep", tabs[1].ID)
}
