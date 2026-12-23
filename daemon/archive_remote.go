package daemon

import (
	"errors"
	"fmt"

	"github.com/sachiniyer/agent-factory/session"
)

// archiveRemoteSession archives an off-box session (docker/ssh/hook) by pushing
// its branch to origin then reaping the sandbox (#1592 Phase 4 PR6) — the remote
// analogue of ArchiveSession's worktree-move body, sharing its guards, locks, and
// archive fence. GitHub holds the durable branch, so unlike the local path there
// is no worktree to move and no rollback-home on a persist failure: an archived
// remote record is already recoverable from origin.
func (m *Manager) archiveRemoteSession(repoID string, instance *session.Instance, title string, push, force bool) (string, error) {
	// Raise the archive fence (OpArchiving) so the status poll skips this instance
	// while its sandbox is torn down, exactly as the local path does.
	if err := instance.Transition(session.BeginArchive()); err != nil {
		return "", fmt.Errorf("cannot archive session %q: %w", title, err)
	}
	// Resume a paused row before anything reaches the transport (#5571 W11):
	// both arms below — the push and the preserve — talk to the agent-server,
	// and archive's contract is to wake the host, not refuse. The fence is up,
	// so the evaluator can no longer re-pause it mid-op.
	if err := m.ensureRemoteAwake(repoID, instance); err != nil {
		_ = instance.Transition(session.CancelArchive())
		return "", fmt.Errorf("cannot archive session %q: %w", title, err)
	}
	// Archive publishes nothing the user did not push (#5571 W8.5): unless push was
	// asked for, an ssh/sandbox session stops where it is and keeps its workspace.
	// A backend with no host directory to leave in place (docker, hook) cannot, and
	// keeps the push.
	if !push && instance.CanPreserveWorkspace() {
		return m.archiveRemotePreserving(repoID, instance, title)
	}
	// This archive removes the session directory, and with it any proposal
	// working copy there (#8654): refuse while it holds uncheckpointed text,
	// before anything is pushed or torn down, unless force says to drop it.
	if !force {
		if err := instance.RefuseDroppingProposalEdits(push); err != nil {
			_ = instance.Transition(session.CancelArchive())
			return "", err
		}
	}

	branch, err := instance.ArchiveSandbox()
	if err != nil {
		// Push and/or teardown failed. Roll the fence back to Lost so the session
		// stays recoverable by an explicit restore or archive retry — fenced off
		// the automatic loop, which must not re-provision a sandbox the user
		// asked to archive (#7752) — persist that, and surface the failure.
		//
		// The durable write IS the mitigation here, exactly as the local route's
		// rollback treats it (the archiveTeardown failure path below):
		// ArchiveSandbox records the pushed branch only in memory, so a swallowed
		// persist failure leaves the on-disk row with an empty branch — and a
		// restart's Lost re-provision then clones the repo's default branch,
		// stranding the pushed work (#1781/#3335). Surface the persist failure so
		// the operator knows the recovery record (including the pushed branch)
		// may not survive a restart.
		m.abortRequestedArchiveToLost(instance, err)
		if perr := m.persistInstanceErr(repoID, instance); perr != nil {
			// Only name and recommend inspecting the pushed branch when one
			// actually reached origin: ArchiveSandbox returns an empty branch
			// when it fails before completing the push (no live client, push
			// error), and claiming an empty branch is on origin gives wrong
			// recovery guidance during exactly the incident this diagnostic
			// clarifies.
			branchClause := ""
			if branch != "" {
				branchClause = fmt.Sprintf("; pushed branch %q is on origin but the session record may not name it — inspect the repo on origin before restarting the daemon", branch)
			}
			return "", fmt.Errorf("failed to archive session %q AND could not record its recovered state on disk (%v)%s: %w", title, perr, branchClause, err)
		}
		return "", fmt.Errorf("failed to archive session %q: %w", title, err)
	}

	// Success: branch is durable on origin, sandbox reaped. Commit the inert
	// Archived state (started=false, op cleared) and persist it durably.
	_ = instance.Transition(session.CommitArchive())
	// THIS is the archive path that matters for the sandbox callback credential
	// (#2999), and the one the first fix missed. BackendKind.InjectsSandboxCallback
	// is ssh and sandbox only, and both are WorkspaceRemote — so every session that
	// can hold a credential archives through HERE, while the revocation added for
	// the earlier review round sat in the local-worktree body, past a branch that
	// returns at the call site above. It never fired for a single credential-holding
	// session.
	//
	// Armed at the commit, with no disarm: unlike the local body there is nothing to
	// roll back here — the sandbox is already reaped and the branch is already on
	// origin — so every return below this line leaves the session committed and
	// inert, including the durability failure. The rollback that keeps a credential
	// is the ArchiveSandbox failure above, which aborts to Lost before this point
	// and so never arms.
	defer m.sandboxTokens.revoke(instance.ID)
	if perr := archivePersist(m, repoID, instance); perr != nil {
		// The sandbox is already reaped and the branch is on origin, so there is
		// nothing to undo — the Archived record is recoverable from origin either
		// way. Persist best-effort and surface the durability failure; even a lost
		// best-effort write leaves the on-disk record naming the pushed branch, so a
		// restart loads the session Lost and an explicit restore re-provisions it.
		m.err().Printf("archive of remote session %q: failed to durably record the Archived state (%v); branch %q is on origin, so the session stays restorable", title, perr, branch)
		// The committed claim must itself be durable before it is made (#3335
		// review), exactly as keepUnrollableArchiveCommitted enforces for the
		// local body: ArchiveSandbox records the pushed branch only in memory, so
		// if no write ever lands, a restart loads a row with an empty or stale
		// branch — the Lost re-provision then clones the repo's default branch and
		// strands the pushed work — and DeleteProject would convert the committed
		// marker to a warning and deregister the project over that row. Retry the
		// durable write; only its success claims committed, with the pushed
		// branch preserved (#3235). A second failure keeps the plain shape whose
		// message still names the branch for manual recovery.
		if retryErr := archivePersist(m, repoID, instance); retryErr != nil {
			return "", fmt.Errorf("archived remote session %q (branch %q pushed to origin) but failed to record it durably: %w", title, branch, errors.Join(perr, retryErr))
		}
		return branch, &mutationCommittedError{err: fmt.Errorf("archived remote session %q (branch %q pushed to origin) but its durable record initially failed to write: %w", title, branch, perr)}
	}
	m.info().Printf("archived remote session %q (repo %s): branch %q pushed to origin, sandbox reaped", title, repoID, branch)
	if hookErr := runRemoteArchiveHook(instance, title); hookErr != nil {
		return branch, archiveCommittedWarning(instance, hookErr)
	}
	return branch, nil
}

// archiveRemotePreserving is the no-push remote archive (#5571 W8.5): the agent
// stops, the callback credential is revoked, and the workspace stays on its host
// under the archived row. On a stop failure the fence rolls back to Lost, exactly
// as a failed push-archive does.
func (m *Manager) archiveRemotePreserving(repoID string, instance *session.Instance, title string) (string, error) {
	loc, err := instance.ArchiveSandboxPreserving()
	if err != nil {
		// Stop failed. Roll the fence back to Lost — fenced off the automatic
		// restore loop exactly as the push route above is (#7752) — persist
		// that, and surface the failure. The durable write IS the mitigation
		// here, exactly as the push route above and the local route treat it: a
		// swallowed persist failure leaves the on-disk row without the Lost
		// rollback, so a restart may re-provision against a stale record.
		// Surface the persist failure so the operator knows the recovery record
		// may not survive a restart.
		m.abortRequestedArchiveToLost(instance, err)
		if perr := m.persistInstanceErr(repoID, instance); perr != nil {
			return "", fmt.Errorf("failed to archive session %q AND could not record its recovered state on disk (%v); the session record may not reflect its Lost rollback — inspect it before restarting the daemon: %w", title, perr, err)
		}
		return "", fmt.Errorf("failed to archive session %q: %w", title, err)
	}
	_ = instance.Transition(session.CommitArchive())
	defer m.sandboxTokens.revoke(instance.ID)
	where := loc.Dir
	if loc.Host != "" {
		where = loc.Host + ":" + loc.Dir
	}
	if perr := archivePersist(m, repoID, instance); perr != nil {
		if retryErr := archivePersist(m, repoID, instance); retryErr != nil {
			return "", fmt.Errorf("archived remote session %q (workspace preserved at %s) but failed to record it durably: %w", title, where, errors.Join(perr, retryErr))
		}
		return where, &mutationCommittedError{err: fmt.Errorf("archived remote session %q (workspace preserved at %s) but its durable record initially failed to write: %w", title, where, perr)}
	}
	m.info().Printf("archived remote session %q (repo %s): agent stopped, workspace preserved at %s, nothing pushed", title, repoID, where)
	if hookErr := runRemoteArchiveHook(instance, title); hookErr != nil {
		return where, archiveCommittedWarning(instance, hookErr)
	}
	return where, nil
}

// runRemoteArchiveHook runs on_archive_command for an off-box archive (#5571
// W8.5). The hook has always run for local archives only. A remote session has no
// checkout on this machine, so it runs the way a missing-worktree archive does: in
// an empty scratch directory, with AF_SESSION_ID to act on and no worktree path.
var runRemoteArchiveHook = func(instance *session.Instance, title string) error {
	return runOnArchiveHook(onArchiveHookContext{
		sessionID:    instance.ID,
		title:        title,
		repoRoot:     instance.Path,
		worktreeGone: true,
	})
}
