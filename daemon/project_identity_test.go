package daemon

import (
	"context"
	"errors"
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
	owed := reconcileProjectIdentities(warn, warn, nil)

	assert.Empty(t, onlyIdentityFor(t, project.ID),
		"a record whose root cannot resolve must not gain an identity")
	// ...but its unfinished work is latched, not dropped — see the retry pin
	// below for what the latch buys.
	assert.Contains(t, owed, project.ID,
		"a legacy record whose probe failed must be retained as owed work")
}

// TestReconcileProjectIdentities_RetriesAFailedStartupProbe pins the retry
// half of that latch (#8250 review): a legacy record whose startup probe
// fails — an absent mount, a stalled filesystem — is held as UNPROVEN owed
// work, and when the path answers again the retry re-proves the checkout and
// persists the identity. Dropping the entry instead leaves the record
// identity-less for the daemon's whole run, so a checkout that goes away
// later can only match provisionally — the stranding the pass exists to
// prevent.
func TestReconcileProjectIdentities_RetriesAFailedStartupProbe(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	project := registerTestProject(t, repoPath)
	clearRecordedRepoID(t, project.ID)

	// The startup probe fails outright while the checkout itself is fine —
	// the absent-mount shape.
	original := projectRootRepoFromPath
	projectRootRepoFromPath = func(context.Context, string) (*config.RepoContext, error) {
		return nil, errors.New("mount offline")
	}
	t.Cleanup(func() { projectRootRepoFromPath = original })

	warn := stdlog.New(os.Stderr, "", 0)
	owed := reconcileProjectIdentities(warn, warn, nil)

	entry, latched := owed[project.ID]
	require.True(t, latched, "a legacy record whose probe failed must be latched as owed work")
	assert.False(t, entry.proven, "a probe that never answered is unproven work — the retry must re-establish it")

	// The path answers again. The retry derives the identity from the fresh
	// proof — the latch carried no candidate — and writes it down.
	projectRootRepoFromPath = original
	m := &Manager{projectIdentityOwed: owed}
	assert.True(t, m.retryOwedProjectIdentities())

	assert.Equal(t, repoID(t, repoPath), onlyIdentityFor(t, project.ID),
		"the retried proof must persist the verified identity once the path answers")
	assert.Empty(t, m.projectIdentityOwed, "finished work leaves the latch")
}
