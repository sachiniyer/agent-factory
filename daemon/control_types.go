package daemon

import (
	"time"

	"github.com/sachiniyer/agent-factory/session"
)

// CreateSessionRequest is the daemon-owned session creation contract used by
// the TUI, CLI, and scheduled task runner.
//
// The json tags on this and the other RPC request/response structs are for the
// daemon-hosted HTTP server (#1029 PR 4): they define the HTTP JSON body shape.
// The existing net/rpc control socket is unaffected — gob encoding ignores json
// tags entirely and keys off the Go field names.
type CreateSessionRequest struct {
	Title     string `json:"title"`
	TitleBase string `json:"title_base"`
	RepoPath  string `json:"repo_path"`
	Program   string `json:"program"`
	// Account scopes the session to one of the agent's registered credential
	// accounts (#3051). Empty leaves it on the ambient identity.
	Account string `json:"account,omitempty"`
	// AccountSource explains where a NON-REQUESTED account came from — the
	// `default_accounts` key, the layer, the file, and how to clear it (#3386).
	// Empty when the client named the account itself.
	//
	// `json:"-"` for the reason the provenance fields below are: it is an
	// assertion the daemon makes about its OWN resolution, never a claim a client
	// gets to make. It exists so a refusal raised later in the create — an off-box
	// backend, a cross-agent program_overrides — can tell a user who never typed
	// --account which config key put an account on their session.
	AccountSource string `json:"-"`
	Prompt        string `json:"prompt"`
	// TaskID records which task's delivery spawned this session, and
	// MaxConcurrentRuns carries that task's cap so the manager can decide
	// admission under its own lock — the only place a burst cannot race the check
	// against the create (#1892). TaskID is persisted on the instance so the cap
	// counts a task's in-flight sessions by provenance rather than by a title
	// prefix, and so the count survives a daemon restart.
	//
	// These provenance fields are `json:"-"`: they ride the net/rpc GOB control
	// socket (which encodes
	// exported fields and ignores json tags), so the daemon's own task-delivery
	// loopback still carries them, while the HTTP/JSON plane — the user-facing
	// surface, reachable over TCP with a token since #1592 — cannot set them at
	// all. encoding/json drops a "-" field on decode, and jsonFields skips it, so
	// it is neither accepted nor advertised in the route catalog.
	//
	// TaskRepoID carries the same retained project binding used by targeted task
	// delivery, so reserveCreate can reject a path that was rebound between the
	// task runner and final create admission.
	//
	// That boundary is the point: provenance is an assertion the daemon makes
	// about its own delivery, never a claim a client gets to make. Were it
	// settable over HTTP, anyone could create an ordinary session tagged with a
	// capped task's id and have countTaskRunsLocked charge it against that task —
	// consuming its slots and parking its events, from a session that task never
	// spawned.
	TaskID     string `json:"-"`
	TaskRepoID string `json:"-"`
	// TaskTargetSession marks a reusable target_session the task may not reap
	// via on_complete (#7880). Daemon-internal like TaskID: gob loopback only.
	TaskTargetSession bool `json:"-"`
	// TaskOrigin marks every daemon-internal automated create, including a
	// legacy targeted task with neither retained RepoID nor per-run ownership.
	// Unlike TaskID it is not persisted on the session and never affects
	// concurrency accounting; it exists only to preserve the three-valued
	// not-attempted outcome across admission and net/rpc.
	TaskOrigin        bool `json:"-"`
	MaxConcurrentRuns int  `json:"-"`
	// InPlace attaches the session to the repo's existing working tree at its
	// current branch (`af sessions create --here`) instead of creating a new
	// git worktree+branch; kill/cleanup leaves the user's tree and branch
	// intact. Incompatible with ForceRemote.
	InPlace     bool `json:"in_place"`
	ForceRemote bool `json:"force_remote"`
	// ValidateFirst asks the daemon to run the create's host-owned checks —
	// the explicit account against ITS registry and the backend-aware local
	// prerequisites — before the title is reserved. A remote client cannot run
	// them (they are answers about the daemon's host), and reserving first can
	// rename an existing archive for a create that is then refused (#5744).
	ValidateFirst bool `json:"validate_first,omitempty"`
	// Backend explicitly selects the session's runtime (the `--backend` create
	// flag): one of local|docker|ssh|hook. Empty resolves from the repo's
	// `backend` config key, defaulting to local.
	Backend string `json:"backend,omitempty"`
	// Host picks a listed host (the global `hosts` table) for the session — the
	// `--host` create flag. It selects the ssh runtime; empty means no pick.
	Host string `json:"host,omitempty"`
	// SessionID is the caller's session claim: the stable id of the af session
	// whose pane the create ran inside (#8235 PR 3). The daemon resolves it
	// exactly like the mail sender (resolveActionSession, the same resolution
	// resolveMailCaller applies) and stamps the resolved session as the new
	// session's parent — an unresolved claim refuses the create rather than
	// silently landing it top-level. Exported and JSON-carried because it is a
	// CLAIM inside the local trust model: the daemon resolves it against its
	// own records, and the tree it feeds grants no authority (hierarchy.md) —
	// claiming another session only re-points provenance the caller could
	// name outright with Parent below.
	SessionID string `json:"session_id,omitempty"`
	// Parent overrides the identity-stamped parent — the `--parent` flag: the
	// title of a session in the new session's project, or "none" to force it
	// top-level. Empty means "stamp from the creator" — the SessionID claim,
	// the task's added_by for a TaskID spawn, the sandbox credential's owner.
	// Exported like SessionID: it names WHICH session should parent this one,
	// which is a request, not an identity — the daemon's checks (the named
	// session exists in this project, the link creates no cycle) are what make
	// it legal, and a same-project parent is the only shape it can produce.
	Parent string `json:"parent,omitempty"`
	// ReportTo overrides the stamped completion-mail address — the
	// `--report-to` flag: a concrete mail recipient under PR 2's rules
	// (mail.ValidateRecipient — a session title in this project, root, or
	// human). Empty defaults to the parent's title, or "human" when the
	// session is top-level.
	ReportTo string `json:"report_to,omitempty"`

	// CreatedBySandbox is the session whose sandbox callback credential asked
	// for this create (#5571 W7.8). json:"-" so an HTTP client cannot send or
	// forge it — the scoped create stamps it from the credential that admitted
	// the request — while gob still carries it across the control socket for
	// the daemon's own task-spawn create: a sandbox-owned task spawning its
	// target must keep the provenance on the wire, the same boundary TaskID
	// and TaskRepoID above already cross (gob encodes exported fields; the
	// socket caller holds operator authority either way).
	CreatedBySandbox string `json:"-"`
	// creatorAccountEligible is the create-time verdict on that creator's
	// account eligibility (#8272 credential review, P2-1): stamped on EVERY
	// sandbox hook create — whatever the licence read then — so a lane
	// dispatched while hook_credentials.agent was off stays refused if the
	// licence is later turned on. Unexported so it cannot ride either
	// transport: the create path derives it server-side from CreatedBySandbox
	// and the resolved backend, the same derivation creatorPushEligible below
	// follows — which is also how a gob-delivered request still gets stamped.
	creatorAccountEligible bool
	// creatorPushEligible is the create-time verdict on that creator's push
	// eligibility (#8267 review, P2-1): stamped on EVERY sandbox hook create —
	// whatever the licence read then — so a lane dispatched while push was off
	// stays refused if the licence is later turned on. Unexported so it cannot
	// ride either transport: the create path derives it server-side from
	// CreatedBySandbox and the resolved backend — which is also how a
	// gob-delivered request (where this field is dropped) still gets stamped.
	creatorPushEligible bool
}

type CreateSessionResponse struct {
	Instance session.InstanceData `json:"instance"`
	// BackendNote says the repo's checked-in `backend` overrode the caller's
	// default_backend (#5571 W10.6), so every create surface can tell the user
	// where the session actually runs. Empty otherwise; an older daemon never
	// sets it.
	BackendNote string `json:"backend_note,omitempty"`
	// The response stays successful on a committed failure — a create that
	// retained and durably recorded its session/workspace (#3233) — so every
	// transport keeps Instance and clients can address the retained row
	// instead of treating the create as an untouched, freely retryable
	// failure. VALUE embed, never a pointer: gob elides zero values.
	MutationOutcome
}

type KillSessionRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the session's stable id (session.InstanceData.ID). When non-empty it
	// is the PRIMARY lookup key: the daemon resolves the target by id first and
	// only falls back to {Title, RepoID} when it is empty. Web clients send it so
	// a duplicate title across repos can't target the wrong session on this
	// destructive action — the write-path analogue of the id-keyed read/stream
	// paths (#1592 Phase 5 PR5). Retained TUI actions send it; one-shot CLI
	// callers resolve by repo-scoped title.
	ID string `json:"id"`
	// No force field: kill always destroys the session since the unmerged-work
	// guard was dropped (#1579). The CLI `--force` flag is accepted as a no-op
	// but is never sent to the daemon, so the request shape exposes no
	// misleading "safer kill" knob. Use ArchiveSession to keep a session
	// restorable instead.
	//
	// The #8265 record-only escape hatch is deliberately NOT a flag on this
	// request: a flag is silently ignored by a daemon that predates it, and a
	// caller asking for "nothing on disk" would get a REAL kill — the exact
	// opposite of the contract. It is its own method, ForgetSessionRecord, so
	// a pre-flag daemon answers method-not-found instead of tearing the
	// session down (the same argument as RebindProjectGuarded, #4822).
}

// ForgetSessionRecordRequest is the `af sessions kill --forget-record` verb
// (#8265): drop af's session record — the instance row, tombstone, and the
// kill-retry/needs-operator bookkeeping — and NOTHING on disk (no delete, move
// or `git worktree remove`; no branch deletion; no registration change). Only
// rows af cannot otherwise kill are eligible: the needs-operator mark,
// tombstoned or archived rows whose kill refuses on worktree identity, and
// lost or dead rows. Live rows and rows a plain kill settles are refused —
// the verb is never a lazy kill. Only the CLI sends it.
type ForgetSessionRecordRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the session's stable id; see KillSessionRequest.ID. The ghost rows
	// this verb serves are reachable only by stable id — refresh refuses to
	// materialize them — so the daemon falls back to an on-disk scan.
	ID string `json:"id"`
}

// ForgetSessionRecordResponse reports the forget's left-in-place detail.
type ForgetSessionRecordResponse struct {
	OK bool `json:"ok"`
	// ForgetRecord carries the left-in-place report: the workspace the record
	// drop did not touch, the occupant observed there, and the contract note.
	ForgetRecord *ForgetRecordInfo `json:"forget_record,omitempty"`
	MutationOutcome
}

// ForgetRecordInfo reports what a `kill --forget-record` left behind: the
// workspace path it did not touch, the occupant the verdict observed there
// (a checked-out branch, or "unregistered"), and the note that states the
// contract. Detail carries the refusal that established eligibility. For an
// off-box row the workspace lives on its runtime: Host names the listed host
// it was placed on and Backend the runtime type, while WorkspacePath is the
// workspace directory ON THAT HOST (empty when the runtime keeps none af can
// name — a docker container's filesystem) — never the daemon's local project
// checkout (#8286 Codex). TmuxSessions lists the recorded tmux handles the
// drop probed before running — every one answered not-live, or the forget
// would have refused (#8286 review P2-2). A remote row's handles live on its
// host's tmux server, which af does not probe — they are not listed.
// SandboxLabel is the --name a hook session's scripts were given, which is how
// the provider knows the sandbox af could not verify (#8339).
type ForgetRecordInfo struct {
	WorkspacePath string   `json:"workspace_path"`
	Host          string   `json:"host,omitempty"`
	SandboxLabel  string   `json:"sandbox_label,omitempty"`
	Backend       string   `json:"backend,omitempty"`
	Occupant      string   `json:"occupant"`
	TmuxSessions  []string `json:"tmux_sessions,omitempty"`
	Note          string   `json:"note"`
	Detail        string   `json:"detail,omitempty"`
}

type KillSessionResponse struct {
	OK bool `json:"ok"`
	// KeptBranch is a branch af does not own that the worktree was on when the
	// kill ran; it and its commits are left in the repo (#6233).
	KeptBranch session.KeptBranch `json:"kept_branch,omitempty"`
	MutationOutcome
}

// ArchiveSessionRequest asks the daemon to archive a session (#1028): tear down
// its tmux, relocate its worktree to the global archive dir, and mark it
// Archived while preserving the record. The daemon refuses the archive before
// mutation when an enabled task targets the session and names every blocker.
type ArchiveSessionRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves the archive target by id first, so a web archive can't
	// hit the wrong session under a cross-repo title collision (#1592 Phase 5
	// follow-up). Retained TUI actions send it; one-shot CLI callers resolve by
	// {Title, RepoID}.
	ID string `json:"id"`
	// Push publishes an off-box session's branch to origin before its sandbox is
	// reaped. The default (false) publishes nothing: the agent stops and the
	// workspace stays on its host, owned by the archived row (#5571 W8.5).
	// docker and hook sessions keep no host directory to leave in place, so they
	// push whatever this says.
	Push bool `json:"push,omitempty"`
	// Force archives a session whose sandbox is removed even though its
	// proposal working copy holds text that was never checkpointed (#8654),
	// which the archive otherwise refuses.
	Force bool `json:"force,omitempty"`
}

type ArchiveSessionResponse struct {
	OK bool `json:"ok"`
	// ArchivedPath is the new on-disk location of the relocated worktree.
	ArchivedPath string `json:"archived_path"`
	// Instance is the committed post-archive row, the same projection a
	// Snapshot serves (#2680 already publishes it before the op lock releases).
	// `af sessions archive` prints it so scripts see status/liveness "archived"
	// without a second read (#8260). VALUE embed, never a pointer: gob elides
	// zero values — a daemon that predates the field leaves it zero and the
	// CLI falls back to its snapshot read-back.
	Instance session.InstanceData `json:"instance,omitzero"`
	// ArchivedWorkspace says where an off-box session's work lives after the
	// archive: the preserved directory on its host, or the pushed branch (#5571
	// W8.5). Absent for a local archive.
	ArchivedWorkspace *session.ArchivedWorkspaceData `json:"archived_workspace,omitempty"`
	// Warning is the FLAT, pre-#3036 wire field, retained for the one direction
	// the envelope structurally cannot serve: gob encodes the embedded
	// MutationOutcome as a NESTED field, so a NEWER daemon answering an OLDER
	// client would drop the warning and report clean success -- a committed hook
	// failure rendered as an ordinary one. Measured in both directions. The outer
	// field wins name resolution for gob and json alike, so the `warning` key is
	// byte-identical to what this response has always emitted.
	Warning string `json:"warning,omitempty"`
	// The response stays successful on a committed failure so every transport
	// retains ArchivedPath and clients reconcile the completed transition
	// without retrying.
	MutationOutcome
}

// RestoreArchivedRequest asks the daemon to restore an archived session (#1028):
// move its worktree back next to the repo, re-spawn the agent, and mark it
// Running.
type RestoreArchivedRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves the archived row by id first and never falls back to a
	// same-title replacement. Title+repo remains the one-shot CLI compatibility
	// path.
	ID string `json:"id"`
}

type RestoreArchivedResponse struct {
	OK bool `json:"ok"`
	// WorktreePath is the on-disk location the worktree was restored to.
	WorktreePath string `json:"worktree_path"`
	MutationOutcome
}

// RestoreSessionRequest asks the daemon to restore a restorable session:
// archived sessions are moved back from the archive, while Lost/Dead sessions
// are recovered in place.
type RestoreSessionRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the session's stable id; see KillSessionRequest.ID. Retained UI
	// actions send it so a restore queued for one row cannot resurrect a
	// different session that reuses the title before dispatch.
	ID string `json:"id"`
	// ExpectedDaemonBootID pins a browser request to the daemon incarnation in
	// the Snapshot that enabled it. A different process refuses before mutation,
	// so its first Snapshot can safely retire the previous process's client fence.
	// Empty preserves compatibility for the CLI and older browser clients.
	ExpectedDaemonBootID string `json:"expected_daemon_boot_id,omitempty"`
	// ForceReap replaces a REACHABLE sandbox without first pushing its work
	// (#2923). Recovery refuses that by default, because a sandbox that still
	// answers may hold commits nothing else has a copy of; this is the operator
	// saying they know it is expendable.
	//
	// Deliberately per-request, so it names one session and expires with the
	// command. There is no config key for it: a global switch would silently
	// restore the data-losing behaviour for every session at once, which is the
	// shape this repo does not ship.
	ForceReap bool `json:"force_reap,omitempty"`
}

type RestoreSessionResponse struct {
	OK bool `json:"ok"`
	// WorktreePath is the on-disk location of the restored/recovered worktree.
	WorktreePath string `json:"worktree_path"`
	MutationOutcome
}

type SendPromptRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	Prompt string `json:"prompt"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves the prompt target by id first, so a web send-prompt
	// can't land on the wrong session under a cross-repo title collision (#1592
	// Phase 5 follow-up). TUI/CLI/delivery callers omit it and resolve by title.
	ID string `json:"id"`
	// TaskOrigin is daemon-internal provenance. Automated task delivery sets it
	// so the final, op-lock-protected liveness check can park at a usage limit;
	// manual send-prompt leaves it false because an operator may need to answer a
	// limit or credits picker in that pane.
	TaskOrigin bool `json:"-"`
	// TaskID is daemon-internal provenance naming the task whose delivery this
	// send carried. A send that lands unproven — sent-unverified or
	// could-not-confirm — arms the daemon's re-verification feed against this
	// task's run status, so its positive turn evidence can later promote the
	// recorded verdict (#6590, #6819). Like TaskOrigin it rides the gob
	// loopback only — excluded from HTTP/JSON so a client cannot claim a
	// task's verdict.
	TaskID string `json:"-"`
	// SessionID is the caller's session claim, same shape and resolution as
	// DeliverPromptRequest.SessionID (#8235 PR 4): a send-prompt run inside
	// another session's pane opens a dispatch on its target — the completion
	// contract's send edge. Empty for the operator's own send.
	SessionID string `json:"session_id,omitempty"`
	// Automated is daemon-internal provenance for a prompt the daemon composes
	// and sends by itself, such as the proposal brief, that is neither a task
	// delivery nor TaskOrigin automation (TaskOrigin also changes the
	// usage-limit fence). Like TaskOrigin it rides the in-process call only, so
	// no client can set it. Such a prompt never answers an attention request
	// (#8926).
	Automated bool `json:"-"`
}

type SendPromptResponse struct {
	OK     bool                         `json:"ok"`
	Status session.PromptDeliveryStatus `json:"status"`
}

// DeliverPromptRequest asks the daemon to deliver a prompt to a target session,
// auto-creating that session when it does not exist yet. It is the race-safe
// successor to the deliverTaskPrompt "check existence, then create-or-send"
// sequence that dropped a prompt whenever two deliveries to the same missing
// target ran concurrently (#865). RepoPath (not RepoID) is required because a
// create needs the worktree root; the repo ID is resolved from it.
type DeliverPromptRequest struct {
	Title    string `json:"title"`
	RepoPath string `json:"repo_path"`
	Program  string `json:"program"`
	Prompt   string `json:"prompt"`
	// Host picks a listed host for the session this call CREATES when the target
	// does not exist (#5571 W6.3); ignored when the prompt lands in an existing
	// session. Same semantics and validation as CreateSessionRequest.Host.
	Host string `json:"host,omitempty"`
	// TaskRepoID is the task's retained project binding. Like CreateSession's
	// TaskID, it is daemon-internal provenance carried over GOB and excluded from
	// HTTP/JSON so a client cannot forge task authority. DeliverPrompt compares it
	// with RepoPath's current resolution at the final daemon boundary. TaskOrigin
	// is the identity-independent marker that lets a legacy targeted auto-create
	// retain a provable not-attempted outcome without claiming TaskID ownership.
	TaskRepoID string `json:"-"`
	TaskOrigin bool   `json:"-"`
	// TaskID is daemon-internal provenance naming the task whose delivery this
	// prompt is. DeliverPrompt copies it onto the send it builds so an
	// unproven verdict — sent-unverified or sent-unconfirmed — can arm the
	// daemon's re-verification feed for that task's run status (#6590, #6819).
	// Daemon-internal like TaskRepoID: it rides the gob loopback only.
	TaskID string `json:"-"`
	// SandboxOwner is the sandbox session that created the task being delivered
	// (task.Task.SandboxOwner, #5571 W3.5). Daemon-internal like TaskRepoID: it
	// rides the gob loopback only. It is provenance, not a constraint: when the
	// delivery auto-creates its target the row records the sandbox as creator,
	// exactly as a create through the sandbox credential would.
	SandboxOwner string `json:"-"`
	// DeferWhileAttached is set by the automated task-delivery path (cron +
	// watch) so DeliverPrompt holds the send when a TUI is attached full-screen
	// to an existing target session, rather than pasting a prompt + Enter into a
	// pane the user is actively typing in — which would append to and submit
	// their half-typed message (#1586). Manual sends (af sessions send-prompt)
	// leave it false so an explicit, user-initiated send always lands
	// immediately.
	DeferWhileAttached bool `json:"defer_while_attached,omitempty"`
	// SessionID is the caller's session claim, same shape and resolution as
	// CreateSessionRequest.SessionID (#8235 PR 3): when this call auto-creates
	// its target (af sessions send-prompt --create), the create hangs under the
	// claimed session rather than landing top-level. Ignored when the prompt
	// lands in an existing session.
	SessionID string `json:"session_id,omitempty"`
	// Deliver is the owning task's delivery mode (task.Task.Deliver). "mail"
	// stores Prompt as af mail from task:<TaskID> to Title with MailSubject as
	// its subject, instead of typing it (daemon/task_mail.go). Daemon-internal
	// like TaskID: gob loopback only, so no client can ask an ordinary
	// send-prompt to forge task mail.
	Deliver     string `json:"-"`
	MailSubject string `json:"-"`
	// deliverDefaulted records, inside the daemon, that Deliver was resolved
	// from no stored choice (#8685 item 2): mail stored that way carries the
	// default's payload. Unexported, so it never crosses the wire.
	deliverDefaulted bool
}

// DeliverPromptResponse reports how the prompt was handled. Status is "started"
// when this call created the target session, "sent" when it sent into an
// existing session, and "parked: usage limit" when task provenance made it skip
// a limit-reached target — the same vocabulary deliverTaskPrompt records.
//
// DeliverPrompt auto-creates its target through the same Manager.CreateSession
// the createSession handler reaches, so it inherits the same committed-outcome
// contract: a create that provisioned a sandbox but could not confirm its
// teardown/startup is a durable mutation, not a clean failure a caller may
// freely retry. The response stays successful on that committed path so the
// marker rides the envelope and callDaemon's CommittedOutcome() carrier check
// reconstructs it — mirroring CreateSession/KillSession/ArchiveSession and the
// other mutating handlers (#3357). VALUE embed, never a pointer: gob elides
// zero values (see control_expect_gob_test.go and #1700).
type DeliverPromptResponse struct {
	Status         string                       `json:"status"`
	DeliveryStatus session.PromptDeliveryStatus `json:"delivery_status"`
	// PromptRetained distinguishes a newly created limit-parked target, whose
	// initial prompt is already owned by resume, from an existing limited target
	// whose watch event still needs queue replay.
	PromptRetained bool `json:"prompt_retained,omitempty"`
	// SessionID is the stable identity of the session this call CREATED — empty
	// when it sent into an existing target — so the caller's task-status write
	// can be keyed to the run (#5661). Daemon-internal provenance like TaskID:
	// gob loopback only, never the public HTTP/JSON envelope (#7880). gob
	// encodes exported fields regardless of json tags and elides zero values,
	// so the identity travels intact while json drops it.
	SessionID string `json:"-"`
	// SessionCreatedAt is the creation time of the session this call CREATED,
	// ordering its run. Zero unless SessionID is set. Gob loopback only.
	SessionCreatedAt time.Time `json:"-"`
	// LastPromptDeliveryStatus is the created session's own verdict on its
	// initial prompt (#5278): PromptNotDelivered means the prompt provably never
	// landed, recorded as a failed run rather than "started". Gob loopback only.
	LastPromptDeliveryStatus session.PromptDeliveryStatus `json:"-"`
	MutationOutcome
}

// CreateTabRequest asks the daemon to spawn a tab in the target session's
// worktree. Title selects the session; RepoID scopes the lookup like the other
// sessions verbs (empty = all-repo).
//
// Four kinds of tab can be created:
//   - Process tab (Shell=false, the #930 PR 5 default): runs Command in the
//     worktree. Name is the optional display name (a default is derived from
//     Command's basename when empty). Command must be non-empty.
//   - Shell tab (Shell=true, with an empty Kind): runs $SHELL in the worktree,
//     exactly like the TUI's `t` key (Instance.AddShellTab). This legacy shape
//     remains permissive of unused fields for compatibility; the canonical
//     Kind="shell" shape rejects Command/Name/URL/Port instead of silently
//     discarding them. The name is the auto-derived unique
//     "shell"/"shell-2"/… The TUI routes its `t` mutation here so the daemon —
//     not the TUI — owns the tab write (#960 PR 2).
//   - Web tab (Kind="web"): an iframe/URL tab with no PTY. URL is the target
//     (or Port as a localhost:<port> convenience). See the Kind/URL/Port fields.
//   - VS Code tab (Kind="vscode"): a code-server editor on the session's
//     worktree, with no PTY and no target — URL/Port/Command are REJECTED, since
//     the worktree is always what it opens. The editor is daemon-managed (one per
//     session, spawned lazily on first render); creating the tab neither starts a
//     process nor requires code-server to be installed.
//
// Either way the resolved, collision-suffixed name is returned.
type CreateTabRequest struct {
	Title   string `json:"title"`
	RepoID  string `json:"repo_id"`
	Command string `json:"command"`
	Name    string `json:"name"`
	Shell   bool   `json:"shell"`
	// Kind selects the tab type. Empty (the default) means a process tab (or a
	// shell tab when Shell is set); "shell" is the canonical explicit spelling
	// for that same shell path and rejects fields AddShellTab cannot honor; "web"
	// creates a URL/iframe tab with no PTY,
	// targeting URL (or Port as a localhost:<port> convenience); "vscode" creates
	// a VS Code editor tab on the session's worktree, which takes no target. The
	// vocabulary is session.ParseTabKindName — shared with the CLI, so the two
	// can't drift. Value types so they travel over both the gob control socket
	// (CLI) and JSON (HTTP) without the zero-value pointer elision gob applies to
	// *T fields.
	Kind string `json:"kind,omitempty"`
	// URL is the target of a web tab (Kind=="web"): a loopback dev-server address
	// the daemon reverse-proxies or an external absolute URL the web UI iframes.
	URL string `json:"url,omitempty"`
	// Port is a convenience for a web tab: when set (and URL is empty) the target
	// becomes http://localhost:<port>.
	Port int `json:"port,omitempty"`
	// Proposal is the slug a docs tab (Kind=="docs") edits. It must exist in the
	// session's project, and it is refused for every other kind.
	Proposal string `json:"proposal,omitempty"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves the target session by id first, so web and retained TUI
	// tab-create actions cannot hit a same-title replacement (#1592 Phase 5 PR7,
	// #2358). One-shot CLI callers resolve by {Title, RepoID}.
	ID string `json:"id"`
}

type CreateTabResponse struct {
	// ID is the stable identity minted by the daemon in the same transaction
	// that creates and persists the tab. It is additive for mixed-version
	// clients: an older daemon omits it, yielding the explicit empty-id fallback.
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	// TmuxName is the tmux session the tab was actually spawned under, or empty
	// for a kind that owns no PTY (web, vscode — see session.TabKind.HasTmux).
	//
	// It is normally "<agent session>__<name>", but the two are independent
	// namespaces and diverge after a rename (#1957): a tab named "fresh" spawns
	// under "…__fresh-2" when an earlier tab that was renamed AWAY from "fresh"
	// still holds "…__fresh". Reporting it is what lets the TUI attach its
	// instant-display projection to the exact session (Instance.AttachShellTab)
	// instead of re-deriving one from the name and landing on the older tab's.
	// It also makes the reservation inspectable rather than invisible, which is
	// the complaint #1957 opened with.
	TmuxName string `json:"tmux_name,omitempty"`
	// The response stays successful on a committed failure — a spawned tab whose
	// roster write failed and whose rollback could not prove the tmux session
	// absent (#3237) — so every transport keeps the minted identity above and
	// clients can explain or target the surviving tab instead of treating the
	// create as an untouched, freely retryable failure. VALUE embed: gob elides
	// zero pointers.
	MutationOutcome
}

// CloseTabRequest asks the daemon to close a non-agent tab of a session and
// persist the shrunk tab list (#960 PR 1). Title selects the session; RepoID
// scopes the lookup like the other sessions verbs (empty = all-repo). The tab
// is identified by stable TabID when supplied, then TabName; when both are empty
// TabIndex selects the tab by its 0-based position. The agent tab (index 0)
// cannot be closed —
// use KillSession to tear down the whole session — and remote sessions' tabs
// are fixed by their hook config, so closing them is refused. This mirrors the
// TUI's `w` rule (handleCloseTab) and #930 PR 4/PR 6 semantics.
type CloseTabRequest struct {
	Title    string `json:"title"`
	RepoID   string `json:"repo_id"`
	TabName  string `json:"tab_name"`
	TabIndex int    `json:"tab_index"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves the target session by id first, so web and retained TUI
	// tab-close actions cannot hit a same-title replacement (#1592 Phase 5 PR7,
	// #2358). One-shot CLI callers resolve by {Title, RepoID}.
	ID string `json:"id"`
	// TabID is the TAB's stable id; see RenameTabRequest.TabID for the full
	// argument. Close is the verb that needs it MOST, because it is the only
	// destructive one: rename and reorder land a wrong-tab mutation the user can
	// undo, while a wrong-tab close kills that tab's tmux session and whatever was
	// running in it (#1971).
	//
	// The reuse it defends against is not theoretical. uniqueTabName
	// (session/tab_names.go) hands a freed name straight back to the next tab that
	// asks for it, so between a client resolving "the tab named preview" and the
	// daemon handling the close, another client can close that tab and have a NEW
	// tab reissued the freed name — and a name-keyed close then kills the new tab.
	//
	// Same contract as the siblings: non-empty WINS over TabName/TabIndex, an
	// unresolvable id is REFUSED rather than fallen back to the name (#1779), and
	// empty means "no id supplied" — the CLI and a freshly-created/legacy TUI tab
	// whose projection has not adopted its daemon ID yet fall back to
	// TabName/TabIndex exactly as before.
	TabID string `json:"tab_id"`
}

type CloseTabResponse struct {
	Name string `json:"name"`
}

// RenameTabRequest asks the daemon to relabel one tab of a session and persist
// the change (#1813). Title selects the session; RepoID scopes the lookup like
// the other sessions verbs (empty = all-repo). The tab is identified by TabName
// (preferred); when TabName is empty TabIndex selects it by 0-based position —
// the same resolution CloseTabRequest uses.
//
// NewName is sanitized to the tmux-safe token set and made unique within the
// session exactly as tab-create's --name is, so the resolved name may differ
// from the requested one ("dup" -> "dup-2"); RenameTabResponse carries what was
// actually applied. A NewName that sanitizes to nothing is an error, not a
// silent fall back to a default.
//
// Only tabs that display their name can be renamed — web, process, VS Code
// and docs tabs (session.TabKindRenameable). The agent and shell tabs render
// fixed labels
// ("Agent"/"Terminal") on every
// surface, so renaming them would be a no-op and is refused. Remote sessions'
// tabs are fixed by their hook config, and an archived session's tabs are inert
// (#1809), so both are refused.
//
// Every field is a value type, never a *T: this request travels the gob control
// socket as well as JSON, and gob elides zero-value pointers (a *string "" would
// arrive nil), so plain fields are what make the two transports agree (#1700).
type RenameTabRequest struct {
	Title    string `json:"title"`
	RepoID   string `json:"repo_id"`
	TabName  string `json:"tab_name"`
	TabIndex int    `json:"tab_index"`
	NewName  string `json:"new_name"`
	// ID is the session's stable id; see KillSessionRequest.ID. When non-empty
	// the daemon resolves the target session by id first, so a tab rename can't
	// hit the wrong session under a cross-repo title collision (#1592 Phase 5
	// PR7). TUI/CLI callers omit it and resolve by {Title, RepoID}.
	ID string `json:"id"`
	// TabID is the TAB's stable id (#1738) — the same protection ID gives the
	// session, applied one level down (#1929). TabName and TabIndex are both
	// REUSABLE: a name is freed by a close and handed to the next tab that asks
	// for it, and an index shifts on every close/reorder. So a client that
	// resolves a tab, then sends its name, addresses whatever tab answers to that
	// name by the time the daemon handles the request — which after a concurrent
	// close+create is a DIFFERENT tab. TabID is minted once and never reused, so
	// it names the tab the client actually meant.
	//
	// When non-empty it WINS: the name/index in the same request are ignored
	// rather than cross-checked, because the whole point is that the name may
	// have changed underneath the client. A non-empty id that no longer resolves
	// is REFUSED, never fallen back to the name — see resolveTabTarget (#1779).
	// Empty means "no id supplied", the CLI/TUI path, and resolution proceeds by
	// TabName/TabIndex exactly as before.
	TabID string `json:"tab_id"`
}

// RenameTabResponse carries the RESOLVED name — sanitized and collision-suffixed
// — which is what clients must render: it is the name the tab actually has, and
// the name every other tab verb now addresses it by.
type RenameTabResponse struct {
	Name string `json:"name"`
}

// ReorderTabRequest asks the daemon to move one tab within a session's roster
// and persist the new order (#1813). Title/RepoID/TabName/TabIndex resolve the
// session and the tab exactly as RenameTabRequest does.
//
// NewIndex is the tab's destination read in the FINAL roster, so moving tab 1 to
// index 3 of a 4-tab session leaves it last. Index 0 is rejected in both
// directions: it is reserved for the agent tab, which the rest of the session
// package identifies positionally (archive teardown, the agent conversation, the
// agent tmux session all read Tabs[0]), so only slots 1..n-1 may be permuted.
//
// Value types only, for the same gob reason as RenameTabRequest.
type ReorderTabRequest struct {
	Title    string `json:"title"`
	RepoID   string `json:"repo_id"`
	TabName  string `json:"tab_name"`
	TabIndex int    `json:"tab_index"`
	NewIndex int    `json:"new_index"`
	// ID is the session's stable id; see RenameTabRequest.ID.
	ID string `json:"id"`
	// TabID is the tab's stable id; see RenameTabRequest.TabID. Reorder needs it
	// at least as much as rename does: it is the verb that INVALIDATES every
	// other client's TabIndex, so two clients reordering the same roster are the
	// likeliest way to send a request whose index no longer means what the sender
	// meant (#1929).
	TabID string `json:"tab_id"`
}

// ReorderTabResponse carries the moved tab's name and its resolved final index.
type ReorderTabResponse struct {
	Name  string `json:"name"`
	Index int    `json:"index"`
}

// PauseStatusPollRequest asks the daemon to pause its per-instance capture-pane
// liveness poll for ONE session while a TUI is attached full-screen to it
// (#1160, Fix A follow-up to #1157). ID identifies the lease owner when
// present; legacy clients fall back to {Title, RepoID}. There is deliberately NO
// client-supplied duration: the daemon always applies its own fixed
// statusPollLease, so a misbehaving or crashed client can never silence an
// instance for an unbounded time. The TUI renews the lease with a heartbeat
// while attached and clears it with ResumeStatusPoll on detach.
type PauseStatusPollRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// Holder identifies WHICH client holds the pause, so a release only lifts it
	// when the last holder leaves (#3027). Empty means the legacy shared holder:
	// every client that omits it shares one slot, which is exactly the pre-#3027
	// behaviour, so an old client keeps working and only loses the protection
	// against a peer's release revoking its own claim.
	Holder string `json:"holder"`
	// ID is the attached session's stable id. Keying the lease by identity keeps
	// an old heartbeat from pausing a different session that reused the title.
	ID string `json:"id"`
}

type PauseStatusPollResponse struct {
	OK bool `json:"ok"`
}

// ResumeStatusPollRequest clears a pause set by PauseStatusPoll so the daemon's
// poll resumes immediately on a clean detach rather than waiting out the lease
// (#1160).
type ResumeStatusPollRequest struct {
	Title  string `json:"title"`
	RepoID string `json:"repo_id"`
	// ID is the stable lease key; see PauseStatusPollRequest.ID.
	ID string `json:"id"`
	// Holder must match the one that took the pause; see PauseStatusPollRequest.
	Holder string `json:"holder"`
}

type ResumeStatusPollResponse struct {
	OK bool `json:"ok"`
}

// SnapshotRequest, SnapshotResponse, and the DeliveryAlarm projection live in
// snapshot.go (extracted to keep control.go under its file-length ceiling,
// #1145).

type PingRequest struct{}

// DaemonBootConfig is the small immutable config posture a running daemon
// reports through Ping. It is deliberately narrower than config.Config: status
// only needs the listener/auth values that can differ after a supported
// hand-edit, and Ping must never become a general config or secret export.
// One overlay is not boot state: RequireToken also reads true while the #5183
// upgrade-probation token floor is armed, because that is what the control
// listener enforces.
type DaemonBootConfig struct {
	ListenAddr           string `json:"listen_addr"`
	RequireToken         bool   `json:"require_token"`
	RequireLoopbackToken bool   `json:"require_loopback_token"`
}

type PingResponse struct {
	OK bool `json:"ok"`
	// AccountHandoff is an affirmative protocol capability, not a version
	// guess. A new client must see true before it sends HandoffSession: only a
	// capable daemon can inspect the live session's account pin and apply the
	// safe account-aware admission rules. Older daemons omit the field, decode
	// as false, and therefore never receive the destructive mutation.
	AccountHandoff bool `json:"account_handoff,omitempty"`
	// HostPick is an affirmative capability: this daemon honors
	// CreateSessionRequest.Host (#5571 W6.3). A daemon that predates the field
	// decodes the request without it and silently creates the session on the repo's
	// default backend, so a client sending a host pick must see true here first.
	// Older daemons omit the field and decode as false.
	HostPick bool `json:"host_pick,omitempty"`
	// DeliverHostPick and TaskHost are the same capability for the other two wire
	// fields a pick rides on: DeliverPromptRequest.Host (send-prompt --create) and
	// Task.Host / TaskUpdate.Host. Separate bits because a daemon from between the
	// two releases honors one and silently drops the other.
	DeliverHostPick bool `json:"deliver_host_pick,omitempty"`
	TaskHost        bool `json:"task_host,omitempty"`
	// TaskDeliverMail: the daemon honors Task.Deliver / TaskUpdate.Deliver
	// (task/deliver.go). An older daemon drops the field and the task would
	// keep typing its prompt into the session, so a client setting "mail"
	// must see true here first.
	TaskDeliverMail bool `json:"task_deliver_mail,omitempty"`
	// TaskDeliverPrompt: the daemon keeps an explicit "prompt" and resolves
	// no choice per run (task.ResolveDelivery). An older daemon stores
	// "prompt" as no choice, which a later daemon mails, so a client setting
	// "prompt" must see true here first.
	TaskDeliverPrompt bool `json:"task_deliver_prompt,omitempty"`
	// ConfigHostsEdit: the daemon honors SetConfigValueRequest.HostsEdit. An older
	// daemon drops the field, so an edit must see true here first.
	ConfigHostsEdit bool `json:"config_hosts_edit,omitempty"`
	// (The guarded-rebind capability is its wire method instead of a Ping bit —
	// #4888 review: RebindProjectGuarded exists only on daemons that enforce
	// the expected_root/expected_checkout_id pair, so a guarded send is refused
	// by a pre-guard daemon rather than applied unconditionally, and no probe
	// is consulted since a Ping answered by one daemon can never vouch for
	// the one a proxy might route the mutation to.)
	// Version is the af build version the responding daemon is running, so a
	// client can compare it against its own and detect skew (#1044). It rides
	// Ping because Ping is the one RPC that answers throughout the daemon's
	// warm-up, and because Ping already backs GET /v1/health — one field
	// serves both the control socket and HTTP clients.
	//
	// A daemon built before this field existed simply omits it, so a newer
	// client decodes "". Empty from a *responding* daemon is therefore a
	// positive skew signal (the daemon predates version reporting, so it is
	// older than this client), not merely an unknown.
	Version string `json:"version"`
	// BootID is unique to this daemon process start. TransactionID is retained
	// for the full candidate boot, including after it reaches ready, so an
	// upgrade supervisor can reject a different daemon that happened to answer
	// the same socket (#1947).
	BootID        string `json:"boot_id,omitempty"`
	TransactionID string `json:"transaction_id,omitempty"`
	// Phase distinguishes liveness from operational readiness. Ping answers
	// while warming and in upgrade probation; only ready means daemon-owned work
	// and ordinary mutations have been admitted.
	Phase     DaemonPhase          `json:"phase,omitempty"`
	Listeners DaemonListenerStatus `json:"listeners"`
	// PID identifies the process which answered this Ping. daemon.pid is only a
	// disk record and can be stale, so it cannot prove that the service manager's
	// MainPID owns the responder (#2168 Phase 4).
	PID int `json:"pid,omitempty"`
	// BootConfig is nil only for a responder predating this additive field (or a
	// synthetic test server with no manager). A pointer preserves the difference
	// between an older daemon and the valid false value of RequireToken.
	BootConfig *DaemonBootConfig `json:"boot_config,omitempty"`
	// RefusedHosts lists the Host names the daemon's browser-facing listeners
	// have refused recently (hostguard.go), most recent first, so `af doctor` can
	// name the network.allowed_hosts line a proxied name needs. Additive: an older
	// daemon omits it and doctor reports nothing.
	RefusedHosts []RefusedHost `json:"refused_hosts,omitempty"`
}

type ShutdownRequest struct {
	// Restart says the stopper starts this daemon's successor itself, so
	// requests refused during the stop are retried into it (#7474). Additive:
	// an older client sends none and is a final stop, which is what a stop
	// without it has always meant since #7440; an older daemon ignores it.
	Restart bool `json:"restart,omitempty"`
}
type ShutdownResponse struct {
	OK bool `json:"ok"`
	// PID is the acknowledging daemon's process id (#5007). RequestRestartShutdown
	// cross-checks it against the PID the pre-shutdown Ping reported on the
	// same connection and drops the target on a mismatch; it never uses it
	// alone, because a PID learned only from the ack cannot be pinned before
	// the daemon may exit. Additive: a daemon built before this field decodes
	// as 0, which skips the cross-check.
	PID int `json:"pid,omitempty"`
}

// ReleaseUpgradeProbationRequest asks a probationary upgrade candidate to leave
// probation and admit ordinary daemon work (#2212 R2). TransactionID must match
// the probation the daemon is under, so a stale or misdirected release cannot arm
// the wrong daemon.
type ReleaseUpgradeProbationRequest struct {
	TransactionID string `json:"transaction_id"`
}
type ReleaseUpgradeProbationResponse struct {
	OK bool `json:"ok"`
}
