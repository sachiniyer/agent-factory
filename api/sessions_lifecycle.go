package api

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// The three session-lifecycle verbs — kill, archive, restore — moved out of
// api/sessions.go, which had grown to the file-length limit (#1145) as the
// package's residual grab-bag. This follows the split the rest of the package
// already uses (sessions_backends.go, sessions_handoff.go, sessions_watch.go):
// one file per command cluster. Their daemon seams stay in api/sessions.go with
// the other session verbs, so tests substitute them from one place.

var sessionsKillCmd = &cobra.Command{
	Use:   "kill [title]",
	Short: "Permanently delete a session and af-owned resources",
	Long: `Permanently delete the session record and stop its terminals. Remove only
worktrees and branches owned by af; user-owned resources stay.

For normal "done with this session" cleanup, prefer:
  af sessions archive <title>

Deletion is permanent. Uncommitted or unmerged work in af-owned resources may
be lost. Archive instead to keep the session restorable.
--force is accepted but has no effect (kept for backward compatibility).
--id targets a session by its stable id instead of <title>.

--forget-record drops ONLY af's session record — the instance row, tombstone
and kill-retry bookkeeping — and nothing on disk: no delete, no move, no
'git worktree remove', no branch deletion, no registration change. It is the
escape hatch for rows af cannot otherwise kill (a kill that refuses on
worktree identity, the needs-operator state, lost or dead sessions): a live
or cleanly killable session is refused, so the flag never becomes a lazy
kill. Before dropping the record af probes every recorded tmux handle — a
still-live session or a prune already in flight refuses the forget, since
dropping the record would strand them. The workspace path, its occupant, the
probed tmux handles and a left-in-place note are printed — inspect and remove
by hand. For an off-box session (ssh, sandbox, docker,
hook) the workspace lives on its runtime: the report names the host and the
directory on it, never the daemon's local checkout.

An ssh, sandbox or hook session whose kill is recorded but cannot finish is
eligible too: use it after destroying the sandbox through its provider. af
takes your word that it is gone, clears its own files for that session on this
machine, and logs the remote state it could not verify.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		title := ""
		if len(args) == 1 {
			title = args[0]
		}
		id, err := cmd.Flags().GetString("id")
		if err != nil {
			return jsonError(err)
		}
		forgetRecord, err := cmd.Flags().GetBool("forget-record")
		if err != nil {
			return jsonError(err)
		}
		// --id targets a session by its stable id instead of <title>; the two are
		// mutually exclusive, mirroring the archive command's --self/<title>
		// guard. The daemon's resolver treats a non-empty id as authoritative
		// and ignores the title, so forwarding both would silently destroy the
		// id-named session while the user named a different <title>.
		if title != "" && id != "" {
			return jsonError(fmt.Errorf("cannot combine --id with a <title> argument; --id targets the session by its stable id"))
		}
		display := title
		if display == "" {
			display = id
		}
		if display == "" {
			return jsonError(fmt.Errorf("a session <title> or --id is required"))
		}

		// Honor --repo scoping (#761). An empty repoID preserves the prior
		// all-repo search; a non-empty one confines the kill to that repo so a
		// same-titled session in a different repo is never destroyed by
		// mistake. Mirrors sessionsListCmd's resolveLookupScope() usage.
		scope, err := resolveLookupScope()
		if err != nil {
			return jsonError(err)
		}

		// --force is accepted for backward compatibility but
		// is a no-op: it is intentionally NOT forwarded to the daemon, whose
		// KillSessionRequest no longer carries a force field (#1579).
		//
		// A kill whose durable tombstone committed but whose post-commit
		// teardown/storage follow-up failed is reported as success-with-
		// warning, exactly as archive/restore do for the same committed-
		// mutation outcome. The tombstone is durable and the row is retained
		// for the asynchronous finishUserKill/ghost-worker reap, so a non-zero
		// exit would tell automation a committed kill "failed" and invite a
		// retry that races the in-flight guard or re-tombstones an already-
		// UserKilled row (#3252).
		// Ignore SIGHUP across the daemon call: a kill of the session this CLI
		// is running inside closes the pane's pty under it, and the kernel
		// hangup would otherwise kill the caller before the reply (#5182).
		defer ignoreTeardownHangup()()
		if forgetRecord {
			info, err := killSessionForgetViaDaemon(daemon.ForgetSessionRecordRequest{ID: id, Title: title, RepoID: scope.RepoID})
			warning := ""
			if err != nil && apiclient.IsMutationCommitted(err) {
				warning = err.Error()
			} else if err != nil {
				return jsonError(scope.nameMiss(display, err))
			}
			result := map[string]any{"ok": true}
			if warning != "" {
				result["warning"] = warning
			}
			if info != nil {
				result["workspace_path"] = info.WorkspacePath
				if info.Host != "" {
					result["host"] = info.Host
				}
				if info.SandboxLabel != "" {
					result["sandbox_label"] = info.SandboxLabel
				}
				if info.Backend != "" {
					result["backend"] = info.Backend
				}
				result["occupant"] = info.Occupant
				if len(info.TmuxSessions) > 0 {
					result["tmux_sessions"] = info.TmuxSessions
				}
				result["note"] = info.Note
				if info.Detail != "" {
					result["detail"] = info.Detail
				}
			}
			return jsonOut(result)
		}
		kept, err := killSessionViaDaemon(daemon.KillSessionRequest{ID: id, Title: title, RepoID: scope.RepoID})
		warning := ""
		if err != nil && apiclient.IsMutationCommitted(err) {
			warning = err.Error()
		} else if err != nil {
			return jsonError(scope.nameMiss(display, err))
		}

		result := map[string]any{"ok": true}
		if warning != "" {
			result["warning"] = warning
		}
		// A branch af does not own is left in the repo with its commits; say so
		// in the result rather than leaving a stray ref unexplained (#6233).
		if kept.Any() {
			result["kept_branch"] = kept.Name
			result["note"] = kept.Note()
		}
		return jsonOut(result)
	},
}

var sessionsArchiveCmd = &cobra.Command{
	Use:   "archive [title]",
	Short: "Finish with a session by archiving it for later restore",
	Long: `Archive keeps a session restorable. Locally, stop its terminals
and move its owned git worktree to the global archive directory
(<AGENT_FACTORY_HOME>/archived/<repoID>/<title>/), preserving the branch and any
uncommitted changes. The session is not deleted — it becomes a quiescent
"archived" row that survives restarts and can be brought back later with
'af sessions restore <title>'. Shell and process tabs are not restored —
restore brings back the agent tab and any web or VS Code tabs.

Archive is refused while any enabled task targets the session. The error names
every blocking task; disable or retarget them, then archive again. Agent Factory
never silently restores the target or disables its automation as a side effect.
While a session is archiving or archived, task writes that would newly enable it
as a target are likewise refused until the session is restored.

With --self, archive the current session (resolved via whoami) instead of a
named one — use it from inside a session when your work is done. --self and a
<title> argument are mutually exclusive.

An ssh or sandbox session publishes nothing by default: the agent stops and the
workspace stays on its host, owned by the archived row, and the output names where
(archived_workspace). Pass --push to push the branch to origin first; docker and
hook sessions always push. Restoring a session archived without a push
reattaches that workspace — the tree, index and ignored files come back exactly as
archived and the agent resumes its conversation; nothing is cloned, pushed or
re-hooked. A session run under a synced account starts a fresh conversation
on that restore instead, since that account directory is removed on archive.
If the host proves the workspace gone, restore re-provisions onto the
recorded branch or fails.

An archive that removes the sandbox (--push, or any docker or hook archive)
first asks it which files of the session's proposal working copy were never
checkpointed, and refuses while there are any, naming them: run af proposal
checkpoint in the session, or pass --force to drop them. A sandbox whose af
predates the check, or that cannot be asked, archives as before. The agent keeps
running until the teardown, so stop it first if it is still editing the proposal. In-place (--here) sessions cannot be archived because af does not own
their worktree.

On success the output is the archived session's record — the same JSON
'af sessions get <title>' prints (status_name/liveness_name read "archived") —
plus archived_path, the relocated worktree's location for a local archive.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		title := ""
		if len(args) == 1 {
			title = args[0]
		}

		// --self resolves the caller's own session the way whoami does; it is
		// mutually exclusive with a positional <title>. The remote/in-place
		// guard needs no special handling here: --self routes through the same
		// daemon RPC as the title path, so the daemon still rejects a
		// non-relocatable worktree.
		var repoID string
		var sessionID string
		// scope stays zero for --self: the session's own record chose the repo,
		// so a miss there is not a statement about a lookup scope.
		var scope lookupScope
		if sessionsArchiveSelf {
			if title != "" {
				return jsonError(fmt.Errorf("cannot combine --self with a <title> argument; --self archives the current session"))
			}
			// Against a remote daemon the caller is whoever the CREDENTIAL says it
			// is: a sandbox credential is bound to its own session, which the
			// daemon reports (and whose route admits this verb). This machine's
			// tmux name would be a guess about someone else's registry.
			var data *session.InstanceData
			var err error
			if apiclient.IsRemoteTarget() {
				data, err = resolveCredentialSelf()
			} else {
				data, err = resolveSelfSession()
			}
			if err != nil {
				return jsonError(fmt.Errorf("--self must be run from inside an af session: %w", err))
			}
			title = data.Title
			// The resolved row's STABLE ID is the identity to act on, so send it:
			// the daemon resolves by id first and reports the repo id from the
			// row's own storage key, which is the authoritative one. Deriving
			// identity from a path instead is unsound for a worktree-less row —
			// its Worktree is empty, so sessionRepoID falls back to the recorded
			// workspace Path, and that path is mutable. Remove the checkout and
			// --self can no longer find its own session; let another repository
			// reuse the path and a same-titled session THERE is archived instead.
			// Under #3358 the row is pinned under the bare repository's id while
			// no field of InstanceData carries it, so the path is not even a
			// lossy spelling of the right answer.
			sessionID = data.ID
			// Scope by the RESOLVED session's OWN repo, never cwd/--repo. An
			// agent that cd'd into another repo must still archive ITS OWN
			// session — scoping by cwd would archive a same-titled namesake in
			// the wrong repo, or fail "instance not found" while leaving the
			// caller's real session alive. Mirror Storage's root→repoID
			// derivation (#667), shared with whoami via sessionRepoID so the
			// two cannot drift.
			// A worktree-less session (remote backend) leaves repoID empty so
			// the resolved title is matched all-repo and the daemon's remote
			// guard still fires with its own clear message.
			// This stays the fallback for a pre-#1195 row that has no id at all;
			// when the id is present the daemon ignores it.
			repoID = sessionRepoID(data)
		} else {
			if title == "" {
				return jsonError(fmt.Errorf("a session <title> is required (or pass --self to archive the current session)"))
			}
			// Honor --repo scoping (#761 class), mirroring kill: an empty repoID
			// preserves the all-repo search; a non-empty one confines the archive
			// to that repo so a same-titled session in another repo is never
			// touched.
			var err error
			scope, err = resolveLookupScope()
			if err != nil {
				return jsonError(err)
			}
			repoID = scope.RepoID
		}

		// --self's reason for existing: same SIGHUP shield as kill (#5182).
		defer ignoreTeardownHangup()()
		archivedPath, workspace, instance, err := archiveSessionViaDaemon(daemon.ArchiveSessionRequest{ID: sessionID, Title: title, RepoID: repoID, Push: sessionsArchivePush, Force: sessionsArchiveForce})
		warning := ""
		if err != nil && apiclient.IsMutationCommitted(err) {
			warning = err.Error()
		} else if err != nil {
			return jsonError(scope.nameMiss(title, err))
		}

		// Print the archived session's record the way `af sessions get` does
		// (#8260): bare in text mode, envelope-wrapped under --json — so
		// status_name/liveness_name read "archived" without a follow-up get.
		// The daemon returns the committed row in the response — workspace and
		// all — so the read-back runs ONLY when the response predates the field
		// (an older daemon leaves it empty), and the fallback is the same
		// snapshot that resolves the get. For --self the pane is already torn
		// down by the time this prints: the read is a plain no-spawn snapshot
		// (the daemon is local or the credential stays valid), and a dead pty
		// merely drops the write.
		record := &instance
		if record.Title == "" {
			if rb := archivedRecordOf(repoID, sessionID, title); rb != nil {
				record = rb
				if workspace == nil {
					workspace = rb.ArchivedWorkspace
				}
			}
		}
		if record.Title == "" {
			// No record from either source (an old daemon plus an unreadable
			// snapshot): keep the pre-#8260 summary so success still reports.
			result := map[string]any{"ok": true, "title": title, "archived_path": archivedPath}
			if warning != "" {
				result["warning"] = warning
			}
			if workspace != nil {
				result["archived_workspace"] = archiveWorkspaceOutput(workspace)
			}
			return jsonOut(result)
		}
		return jsonOut(archiveRecordOutput{
			record:       record,
			archivedPath: archivedPath,
			workspace:    archiveWorkspaceMember(record, workspace),
			warning:      warning,
		})
	},
}

// archivedRecordOf reads back the archived session's row the way `af sessions
// get` resolves one — through the same snapshot the read path uses. It is the
// fallback for a daemon whose ArchiveSession response predates the record
// field, and doubles as the archived_workspace fallback for a response that
// omits it. Best-effort: any read failure returns nil.
func archivedRecordOf(repoID, sessionID, title string) *session.InstanceData {
	rows, _, err := snapshotViaDaemon(daemon.SnapshotRequest{RepoID: repoID})
	if err != nil {
		return nil
	}
	for i := range rows {
		d := &rows[i]
		if (sessionID != "" && d.ID == sessionID) || (sessionID == "" && d.Title == title) {
			return d
		}
	}
	return nil
}

// archiveWorkspaceMember decides which archived_workspace the output needs
// appended as a member beside the record — none when the record already
// carries a real one, otherwise the response's standalone field, and the
// withheld note whenever a boundary scrub hollowed the location out (#5804).
//
// A sandbox caller's ArchiveSession response passes through the sandbox
// response boundary (daemon/sandbox_scrub.go), which classifies
// ArchivedWorkspaceData.host and .dir as withheld and omits them
// (daemon/sandbox_classify.go): the sandbox must not learn the daemon host's
// layout. A non-push preserve then arrives as a non-nil workspace with only
// pushed:false — hollow, complete-looking, and naming no location — and the
// sandbox's projected row strips the field entirely (sandboxSafeInstanceData),
// leaving the response's own field the only reachable route. A pushed branch
// is the sandbox's own repo data, so a push archive still names it; an
// operator's values carry host and/or dir verbatim.
func archiveWorkspaceMember(record *session.InstanceData, workspace *session.ArchivedWorkspaceData) any {
	recordWS := record.ArchivedWorkspace
	ws := recordWS
	if ws == nil {
		ws = workspace
	}
	if hollowArchivedWorkspace(ws) {
		// Blank the record's hollowed copy so the appended note is the only
		// archived_workspace the printed record carries.
		record.ArchivedWorkspace = nil
		return withheldArchivedWorkspace
	}
	if recordWS == nil && ws != nil {
		// Appended only when the record lacks one — a typed nil must NOT go
		// out as a non-nil any or the member would marshal as null.
		return ws
	}
	return nil
}

// hollowArchivedWorkspace reports whether a boundary scrub left a workspace
// that looks complete but names no location: not pushed, and no host or dir.
func hollowArchivedWorkspace(ws *session.ArchivedWorkspaceData) bool {
	return ws != nil && !ws.Pushed && ws.Host == "" && ws.Dir == ""
}

// withheldArchivedWorkspace is the printed shape for a preserved workspace the
// caller is not allowed to locate (#5804).
var withheldArchivedWorkspace = map[string]any{
	"pushed":   false,
	"withheld": true,
	"note":     "the work was preserved on the session's host; its location is withheld from sandbox callers",
}

// archiveWorkspaceOutput renders one ArchivedWorkspaceData for the legacy
// summary fallback — the same hollow-vs-plain rule as archiveWorkspaceMember.
func archiveWorkspaceOutput(workspace *session.ArchivedWorkspaceData) any {
	if hollowArchivedWorkspace(workspace) {
		return withheldArchivedWorkspace
	}
	return workspace
}

// archiveRecordOutput is the archived session's JSON record plus the two
// members the record itself cannot carry verbatim: archived_path (the
// relocated worktree's new location, what the verb used to print) and
// warnings for the committed-with-warning case (the same additive-member
// convention sessionGetResult uses on `sessions get`, #3511).
//
// MarshalJSON exists for the same embedding hazard sessionGetResult's does:
// InstanceData has its own MarshalJSON, which is promoted and would emit only
// the record. Splicing the members in after the fact keeps the record's field
// order instead of alphabetizing through a map.
type archiveRecordOutput struct {
	record       *session.InstanceData
	archivedPath string
	workspace    any
	warning      string
}

func (o archiveRecordOutput) MarshalJSON() ([]byte, error) {
	object, err := json.Marshal(o.record)
	if err != nil {
		return nil, err
	}
	archivedPath, err := json.Marshal(o.archivedPath)
	if err != nil {
		return nil, err
	}
	if object, err = session.AppendJSONMember(object, "archived_path", archivedPath); err != nil {
		return nil, err
	}
	if o.workspace != nil {
		workspace, err := json.Marshal(o.workspace)
		if err != nil {
			return nil, err
		}
		if object, err = session.AppendJSONMember(object, "archived_workspace", workspace); err != nil {
			return nil, err
		}
	}
	if o.warning != "" {
		warnings, err := json.Marshal([]string{o.warning})
		if err != nil {
			return nil, err
		}
		if object, err = session.AppendJSONMember(object, "warnings", warnings); err != nil {
			return nil, err
		}
	}
	return object, nil
}

var sessionsRestoreCmd = &cobra.Command{
	Use:   "restore <title>",
	Short: "Restore an archived, lost, or dead session",
	Long: `Restore a session that is currently archived, lost, or dead.

Archived sessions are moved back next to the repository, re-registered,
re-spawned, and marked running. Lost/dead sessions are recovered in place,
rebuilding a missing worktree when possible and resuming the recorded agent
conversation when required.

Fails if the session is not restorable, or if its origin repository is gone.
The restored worktree path is printed on success.

For a sandbox session (docker/ssh/hook) whose sandbox still ANSWERS but whose
agent is gone, restore relaunches the agent in place: the sandbox's
agent-server stops the agent and starts it again in its existing workspace,
so the branch, the tree and any uncommitted work are untouched, and nothing
is pushed, reaped, re-cloned or re-provisioned. A sandbox whose agent-server
does not advertise the relaunch feature on /v1/health (an older build, before
the relaunch route existed) falls back to replacing the sandbox: that pushes
its work to origin first, because recovery re-clones from there and anything
unpushed would be destroyed. If that push fails, or if af cannot tell whether
the sandbox is gone or merely unreachable, the restore REFUSES and the session
stays recoverable.

A hook session whose agent-server has stopped answering, whether it is still
marked live (its row carries unreachable) or already marked lost and its probe
goes unanswered, is restored in place, never replaced:
af runs remote_hooks.resume_cmd if one is configured, and asks the host over ssh
whether the agent-server it recorded for the session is still running. If
the host proves it gone, af starts the agent-server again in the existing
workspace. That re-adopts the agent's tmux session if it survived, or
relaunches the agent on the same conversation. If the host proves it still
running, only af's connection to it is broken, so af re-dials it and starts
nothing beside it. If ssh does not answer or the check is not conclusive, the
restore is refused and says why.

An ssh or sandbox session whose host did not answer when the daemon started is
reconnected to the workspace it already has, never replaced; while that host
still does not answer, the restore refuses and the session stays as it was.
The daemon also retries that reconnect by itself, so the session comes back
without a restore once its host accepts the connection; until then the session
shows as unreachable with ssh's error from the last attempt.

--force-reap replaces the sandbox anyway, skipping the reconnect, the relaunch
and the push. It deletes the session's workspace on its host, discarding
everything there that is not on origin: uncommitted and untracked files,
commits that were never pushed, and proposal edits that were never checkpointed. So it is for a sandbox you know is expendable.
It applies to this one session and this one command; there
is no global equivalent.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		log.Initialize(false)
		defer log.Close()

		scope, err := resolveLookupScope()
		if err != nil {
			return jsonError(err)
		}

		forceReap, err := cmd.Flags().GetBool("force-reap")
		if err != nil {
			return jsonError(err)
		}

		// Same SIGHUP shield as kill/archive (#5182): restoring a session from
		// inside one of its surviving panes closes that pane's pty under the
		// caller — the rebuild teardown closes every bound name — and the
		// kernel hangup would otherwise kill the caller before the reply.
		defer ignoreTeardownHangup()()
		worktreePath, err := restoreSessionViaDaemon(daemon.RestoreSessionRequest{Title: args[0], RepoID: scope.RepoID, ForceReap: forceReap})
		warning := ""
		if err != nil && apiclient.IsMutationCommitted(err) {
			warning = err.Error()
		} else if err != nil {
			return jsonError(scope.nameMiss(args[0], err))
		}

		result := map[string]any{"ok": true, "title": args[0], "worktree_path": worktreePath}
		if warning != "" {
			result["warning"] = warning
		}
		return jsonOut(result)
	},
}
