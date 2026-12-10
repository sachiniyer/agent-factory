package daemon

import (
	stdlog "log"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
)

// TestNewManager_BackfillsProjectRepoIDAtStart pins the generic half of what
// the deleted root-agent snapshot did at daemon start (#3530, kept in #8247):
// a project record written before Project.RepoID existed — and whose recorded
// root resolves and verifies — gets its repository identity persisted when the
// Manager is constructed. Without the startup pass the record keeps no
// identity until something else resolves it, which is what strands sessions
// and personal layers keyed under the real id when the path later goes away.
func TestNewManager_BackfillsProjectRepoIDAtStart(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID) // the pre-repo_id shape
	require.Empty(t, onlyIdentityFor(t, project.ID))

	_, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)

	assert.Equal(t, repoID(t, repoPath), onlyIdentityFor(t, project.ID),
		"daemon start must persist the verified identity for a pre-repo_id record")
}

// TestReconcileProjectIdentities_UnresolvableRootBindsNothing covers the
// fail-closed arm: a record whose recorded root no longer resolves must NOT
// gain an identity — availability is not identity, and binding a project to
// whatever occupies a stale path is the permanent-binding defect the pass
// exists to prevent.
func TestReconcileProjectIdentities_UnresolvableRootBindsNothing(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID)

	require.NoError(t, os.RemoveAll(repoPath)) // the registered checkout is gone

	warn := stdlog.New(os.Stderr, "", 0)
	_ = reconcileProjectIdentities(warn, warn, nil)

	assert.Empty(t, onlyIdentityFor(t, project.ID),
		"a record whose root cannot resolve must not gain an identity")
}
