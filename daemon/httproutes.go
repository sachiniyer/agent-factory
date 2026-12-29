package daemon

import (
	"net/http"
	"reflect"
)

// The HTTP surface catalog (#1029 PR 5). httpRoutes is the SINGLE SOURCE OF
// TRUTH describing every route the daemon-hosted HTTP/JSON server serves. Two
// consumers read it and only it:
//
//   - newHTTPMux (daemon/httpserver.go) registers exactly these routes, so the
//     server serves the catalog and nothing else.
//   - HTTPRoutes() exports the same list to the `af api` discovery command, so
//     the printed/JSON catalog can never drift from what the server registers.
//
// A drift guard test (httproutes_test.go) proves the mux serves precisely this
// set, so adding a route means adding one entry here — the server and the
// catalog move together by construction.

// HTTPRoute describes one route of the daemon HTTP/JSON API: its verb, path, a
// one-line description, and the JSON request-body field names (derived from the
// RPC request struct, so they cannot drift from the wire shape). The exported
// fields serialize into the `af api --json` catalog; the unexported handler
// binds the route to a live controlServer at mux-build time and never
// serializes.
type HTTPRoute struct {
	Method      string `json:"method"`
	Path        string `json:"path"`
	Description string `json:"description"`
	// RequestFields is the JSON body field names accepted by this route, in
	// declaration order. Nil (omitted) for routes with no body (GET /v1/health)
	// and no-argument POSTs (ListTasks).
	RequestFields []string `json:"request_fields,omitempty"`
	// handler builds the http.HandlerFunc for this route against a controlServer.
	// Unexported: net/json skips it (so it never leaks into the catalog) and
	// importers cannot set it.
	handler func(*controlServer) http.HandlerFunc
	// sandboxAllowed opts this route into the SCOPED sandbox callback credential
	// (#2999). Zero value false means DENIED, deliberately: a route added later is
	// unreachable by a sandbox until someone consciously opts it in. A denylist
	// would grant every future route by default, which is the wrong direction for
	// a credential handed to a machine af provisioned but does not trust.
	//
	// THE RULE, since the parity revision of #5571's W3.5: a sandbox is
	// user-controlled compute, the same as the operator's own machine, so a route
	// is admitted when it is one an agent in a LOCAL session of a project may
	// call for that project — the session, tab and task families — and its
	// handler binds the request to the caller's project and identity
	// (sandbox_scope.go). What stays denied is what a route answers about the
	// OPERATOR rather than the project: fleet-wide reads (ListProjects,
	// QuotaReport, HandoffStatus, CheckHost), host-filesystem probes
	// (ListDirectory, ExplainConfig, ListAccounts and the login verbs), operator
	// config writes (GetConfig, SetConfigValue, UnsetConfigValue), host trust
	// administration (ResetPushTrust), project registry mutations
	// (RegisterProject, RebindProject, DeleteProject, SetProjectColor), the
	// proposal surface beyond the five verbs an off-box session's working copy
	// needs (#8654), and the attach-coordination internals parked in
	// internalHTTPRoutes.
	//
	// THE CONTRACT is two conditions, not one:
	//
	//  1. This flag admits a route to the SCOPE. It does not authorize a request.
	//  2. The route's HANDLER must enforce the identity and project bindings,
	//     reading sandboxOwner(ctx) — the session the presented credential
	//     belongs to, carried from the gate (see sandbox_owner.go).
	//
	// A route admitted under (1) without (2) is a boundary that reads as enforced
	// and is not. That is not left to a reader: sandboxConstrainedRoutes names every
	// route that has a constraint, and a test asserts it equals this table in both
	// directions, so opting a route in without giving it one FAILS. The rule used to
	// be prose here, and prose is exactly what the four rounds above drifted from.
	sandboxAllowed bool
	// requestType is the RPC request struct this route decodes, kept so a consumer
	// that needs the FULL body shape can reflect it rather than re-deriving a
	// second, driftable list. RequestFields above is computed FROM it (see
	// HTTPRoutes), so the published top-level names and the type can never
	// disagree. Unexported for the same reason as handler: it never serializes.
	requestType reflect.Type
}

// RequestFieldPaths returns the request body's JSON field paths, RECURSING into
// struct-typed fields as dotted paths ("update.enabled"), in declaration order.
//
// This exists because RequestFields stops at depth 1, which published a route
// whose body is a nested object as a single opaque key: `AddTask` advertised
// `task` and nothing more, so the reference could not be used to construct a
// valid request at all (#2918). A caller who read it and sent a flat payload got
// a confusing rejection.
//
// Deliberately a METHOD rather than a field: encoding/json ignores methods, so
// `af api --json` — a published contract — stays byte-identical while the
// generated reference gains the shape it was missing.
func (r HTTPRoute) RequestFieldPaths() []string {
	return jsonFieldPaths(r.requestType, 0)
}

// httpRoutes is the authoritative route table. Order here is the order the
// `af api` catalog prints; it does not affect ServeMux dispatch.
var httpRoutes = []HTTPRoute{
	// Liveness.
	{
		Method:      http.MethodGet,
		Path:        "/v1/health",
		Description: "Lifecycle health probe (alias for Ping): version, boot/transaction identity, phase, and bound listeners; answers before readiness.",
		handler:     func(cs *controlServer) http.HandlerFunc { return healthHandler(cs) },
	},

	// Sessions.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/CreateSession",
		Description:    "Create a new session (git worktree + agent) in a repo.",
		requestType:    reflect.TypeOf(CreateSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.createSessionScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ListBackends",
		Description:    "List the runtimes a session in this repo can be created on, whether the repo's config supports each, and the backend an unspecified create defaults to.",
		requestType:    reflect.TypeOf(ListBackendsRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.listBackendsScoped) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/CheckHost",
		Description: "Probe a listed host (or every listed host) for the tools a sandbox session needs and record its readiness. Refuses a name outside the global host list.",
		requestType: reflect.TypeOf(CheckHostRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.CheckHost) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/ResetPushTrust",
		Description: "Clear the push-credential taints on a listed host's machine and user (or every taint): the operator's attestation that the host user was recreated or wiped.",
		requestType: reflect.TypeOf(ResetPushTrustRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ResetPushTrust) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ListPrograms",
		Description:    "List the agent programs a session can be created with, and the program an unspecified create defaults to.",
		requestType:    reflect.TypeOf(ListProgramsRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.listProgramsScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/SuggestSessionName",
		Description:    "Suggest a random, readable session name (adjective-noun) not used by any live session, for the create form's autocreate placeholder.",
		requestType:    reflect.TypeOf(SuggestSessionNameRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.SuggestSessionName) },
	},
	{
		Method:         http.MethodPost,
		Path:           "/v1/Snapshot",
		sandboxAllowed: true,
		Description:    "List sessions from the daemon's authoritative in-memory state, with optional live/status, created-after, and limit filters applied before transfer (empty repo_id = all repos).",
		requestType:    reflect.TypeOf(SnapshotRequest{}),
		// rpcHandlerCtx, not rpcHandler: the handler needs the request context to
		// see whether the caller is a sandbox and narrow to its own session (#3056).
		handler: func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.snapshot) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/PreviewSession",
		Description:    "Read the last lines (1-40, default 40) of a session's agent tab, by stable id, as plain text with escapes and control characters removed; read only.",
		requestType:    reflect.TypeOf(PreviewSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.previewSessionScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/KillSession",
		Description:    "Tear down a session: kill its tmux/agent and remove its worktree and record.",
		requestType:    reflect.TypeOf(KillSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtxPtr(cs.killSessionScoped) },
	},
	// A distinct route, not a flag on KillSession (#8265): the route's
	// existence is the capability check, so a pre-flag daemon answers 404 —
	// definitive proof the escape hatch is unsupported — instead of ignoring
	// an unknown field and running the real kill the caller meant to avoid
	// (#8286 Codex).
	{
		Method:      http.MethodPost,
		Path:        "/v1/ForgetSessionRecord",
		Description: "`af sessions kill --forget-record`: drop af's session record for a row af cannot otherwise kill; touches nothing on disk — no delete, move, worktree removal, branch deletion or registration change.",
		requestType: reflect.TypeOf(ForgetSessionRecordRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ForgetSessionRecord) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ArchiveSession",
		Description:    "Archive a session: tear down tmux and relocate its worktree to the archive dir, keeping the record; refused before mutation when enabled tasks target it.",
		requestType:    reflect.TypeOf(ArchiveSessionRequest{}),
		// rpcHandlerCtx so the unix-socket peer pid ConnContext stamped reaches
		// the teardown-requester registry — the `archive --self` caller blocked
		// on this response is exempted from its own pane reap (#5182).
		handler: func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtxPtr(cs.archiveSessionScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/RestoreArchived",
		Description:    "Restore an archived session: move its worktree back next to the repo and re-spawn the agent.",
		requestType:    reflect.TypeOf(RestoreArchivedRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.restoreArchivedScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/PruneSessions",
		Description:    "`af sessions prune`: without apply, a strictly read-only listing of the old archived sessions a reclaim would remove and the allocated bytes each would free; with apply, deletes the worktrees that same verdict lists (optionally bound to a confirmed plan by session id), keeps each branch and leaves a pruned tombstone row.",
		requestType:    reflect.TypeOf(PruneSessionsRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.pruneSessionsScoped) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/PruneSessionsForgetRecord",
		Description: "Forget-record twin of PruneSessions (#8286): requires forget_record and exists only on daemons that honor forget_record/forget_only — a pre-flag daemon answers the marked 404, which clients map to an upgrade refusal rather than let a forget-only apply arrive with an empty only and read as unrestricted.",
		requestType: reflect.TypeOf(PruneSessionsRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.PruneSessionsForgetRecord) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/RestoreSession",
		Description:    "Restore an archived, Lost, or Dead session; an optional expected daemon boot ID refuses before admission if the process changed.",
		requestType:    reflect.TypeOf(RestoreSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.restoreSessionScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/SendPrompt",
		Description:    "Send a prompt to an existing session's agent.",
		requestType:    reflect.TypeOf(SendPromptRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.sendPromptScoped) },
	},
	// Not sandboxAllowed: the same operator-only authorization as the PTY stream
	// the browser types through (#8902).
	{
		Method:      http.MethodPost,
		Path:        "/v1/PasteImage",
		Description: "Save a PNG, JPEG, GIF or WebP image (base64 `data`, at most 10 MiB, checked by content) on the machine where the session's agent runs, outside its worktree, and answer the file's absolute path; types nothing.",
		requestType: reflect.TypeOf(PasteImageRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.PasteImage) },
	},
	// Promoted out of internalHTTPRoutes in #1934 — the follow-up promised in
	// #1592 Phase 2 PR3, which then sat unwritten while the state it exits stayed
	// visible on every surface. A client can only call what HTTPRoutes()
	// advertises, so the web rendered a session as limit-blocked — its own glyph,
	// label and title prefix — and offered no way out. The STATE was deliberately
	// surfaced on all three surfaces; the EXIT existed on one.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ResumeFromLimit",
		Description:    "Resume a usage-limit-blocked session, or explicitly retry an inspected handoff whose mission delivery was ambiguous.",
		requestType:    reflect.TypeOf(ResumeFromLimitRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.resumeFromLimitScoped) },
	},
	// The "it already landed" half of the ambiguous-delivery exit (#4429): the
	// operator inspected the pane and attests the mission arrived, so the
	// daemon retires the obligation WITHOUT resending. A separate verb rather
	// than a ResumeFromLimit flag so a pre-verb daemon refuses loudly instead
	// of silently resending.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ConfirmHandoffDelivery",
		Description:    "Retire a pending handoff mission on the operator's attestation that it already landed — settles the replacement fence and startup-unknown flag without resending.",
		requestType:    reflect.TypeOf(ConfirmHandoffDeliveryRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.confirmHandoffDeliveryScoped) },
	},
	// The operator repair for a conversation af never recorded or recorded
	// stale (#6769): validates the id against the session's own rollout store
	// before writing it to the Agent tab — strict correlation only, never a
	// guess. The running pane is untouched; the recorded id matters the next
	// time af builds a resume command. Admitted to the sandbox scope under
	// parity: the validator reads the rollout store from the daemon host's
	// filesystem, so a project session on a local backend validates exactly as
	// it does for a local agent's request; a target whose store lives off-box
	// fails the same validation whoever asks.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/SetConversation",
		Description:    "Record a provider conversation id on a session's Agent tab after proving it against the session's own conversation store — the repair for an unrecorded or stale recorded conversation.",
		requestType:    reflect.TypeOf(SetConversationRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.setConversationScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/HandoffSession",
		Description:    "Continue a session in place under a different agent (to), another account for the same agent (account), or both (to and account). Keep its worktree and branch, and deliver a mission brief with the goal and existing work to the replacement conversation. Omit to to keep the current agent. A request that sets backend is refused here: a backend move has its own version-bound route.",
		requestType:    reflect.TypeOf(HandoffSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.handoffSessionScoped) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/DeleteProject",
		Description: "Delete a project (a repo's session grouping): archive its live sessions (restorable) and tear down in-place ones — the real git repo is untouched.",
		requestType: reflect.TypeOf(DeleteProjectRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.DeleteProject) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/RegisterProject",
		Description: "Register a git checkout as a durable, sessionless project by path (expand ~, resolve the git root, validate, persist to the registry) — resolved on the daemon's filesystem, idempotent for a known checkout.",
		requestType: reflect.TypeOf(RegisterProjectRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.RegisterProject) },
	},
	// Not sandboxAllowed, like RegisterProject: it rewrites the daemon host's
	// registry and resolves a caller-supplied path against the host's
	// filesystem — both operator-authority operations, not capability discovery.
	{
		Method:      http.MethodPost,
		Path:        "/v1/RebindProject",
		Description: "Move a registered project's stable identity (id, a prj_… registry id) to the checkout at path — the repair after that checkout was moved or recloned elsewhere. Path resolves on the daemon's filesystem; the rebind refuses a root another project already owns. With expected_root and expected_checkout_id (the pair the caller last saw the project bound to — a same-path reclone changes the checkout half while the root spelling stays), it applies only if the registry still records both, and otherwise answers 409 project_rebound; omitted, last writer wins.",
		requestType: reflect.TypeOf(RebindProjectRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.RebindProject) },
	},
	{
		Method:         http.MethodPost,
		Path:           "/v1/SetAttention",
		sandboxAllowed: true,
		Description:    "Set (with an optional reason) or clear a session's attention request — the agent's explicit ask for the user. It clears when the user submits a line in the agent pane, presses ! on the row in the TUI, dismisses it in the web UI, or when the agent starts work again after it went idle.",
		requestType:    reflect.TypeOf(SetAttentionRequest{}),
		// rpcHandlerCtx, not rpcHandler: a sandbox caller is constrained to its
		// own session, like Snapshot's owner narrowing (#3056).
		handler: func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.setAttention) },
	},
	{
		Method:         http.MethodPost,
		Path:           "/v1/ReparentSession",
		sandboxAllowed: true,
		Description:    "Move a session, with everything below it, under another session of its project (parent_id, or parent by title) or to the top layer (top). Same refusals as create's parent: a cycle or another project's session is 409, no such session 404. report_to is not changed.",
		requestType:    reflect.TypeOf(ReparentSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.reparentSessionScoped) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/SetProjectColor",
		Description: "Set or clear (empty color) the display color of a registered project (id, a prj_… registry id) — a hex color such as #2f5fd8 that web clients use for the session frame and the favicon.",
		requestType: reflect.TypeOf(SetProjectColorRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.SetProjectColor) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/RebindProjectGuarded",
		Description: "Guarded twin of RebindProject: requires expected_root or expected_checkout_id and exists only on daemons that enforce the pair — a daemon predating it answers the marked 404, which clients map to an upgrade refusal rather than letting the precondition drop silently.",
		requestType: reflect.TypeOf(RebindProjectRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.RebindProjectGuarded) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/ListProjects",
		Description: "List every durable project in the daemon's registry (id, last-known root, path_exists) — the read a web/TUI client unions with its derived project list.",
		requestType: reflect.TypeOf(ListProjectsRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ListProjects) },
	},
	// The Add-project picker's read (#2788). PUBLIC, not internal: a client that
	// cannot see the daemon host's filesystem needs it to offer anything better
	// than "type an absolute path", so it is client-facing by definition — and
	// the internalHTTPRoutes note below is explicit that a verb a user could
	// reasonably want belongs here.
	{
		Method:      http.MethodPost,
		Path:        "/v1/ListDirectory",
		Description: "List the child DIRECTORIES of one directory on the daemon's filesystem, marking which are git checkouts — the read behind an Add-project picker. Resolves ~ and symlinks and answers with canonical paths; an unreadable directory is an error, never an empty list.",
		requestType: reflect.TypeOf(ListDirectoryRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ListDirectory) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/DeliverPrompt",
		Description:    "Deliver a prompt to a session, auto-creating it if it does not exist yet.",
		requestType:    reflect.TypeOf(DeliverPromptRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.deliverPromptScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/CreateTab",
		Description:    "Spawn a tab in a session: a process tab (command) or shell tab in the worktree, a web tab (kind=web) that iframes a url/port (localhost is daemon-proxied, external is direct), or a VS Code tab (kind=vscode) serving the session's worktree in a daemon-managed code-server (no url/port: the worktree is the target).",
		requestType:    reflect.TypeOf(CreateTabRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.createTabScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/CloseTab",
		Description:    "Close a non-agent tab of a session (the agent tab cannot be closed). Address the tab by tab_id (its stable id) when you have one: it wins over tab_name/tab_index, which name a tab that may since have been closed and had its name or slot reused. A tab_id that no longer resolves is refused rather than falling back — closing is destructive, so a misroute kills the wrong tab's session.",
		requestType:    reflect.TypeOf(CloseTabRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.closeTabScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/RenameTab",
		Description:    "Rename a tab of a session. Only web, process, VS Code and docs tabs can be renamed — agent and shell tabs render fixed labels. The name is sanitized and made unique, so the resolved name is returned. Address the tab by tab_id (its stable id) when you have one: it wins over tab_name/tab_index, which name a tab that may since have been closed and had its name or slot reused. A tab_id that no longer resolves is refused rather than falling back.",
		requestType:    reflect.TypeOf(RenameTabRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.renameTabScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ReorderTab",
		Description:    "Move a tab within a session's roster. Index 0 is reserved for the agent tab, so only slots 1..n-1 can be moved or targeted. Address the tab by tab_id (its stable id) when you have one — see RenameTab; it matters most here, since a reorder is what invalidates every other client's tab_index.",
		requestType:    reflect.TypeOf(ReorderTabRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.reorderTabScoped) },
	},

	// Accounts (#3384). The login verb the CLI, the TUI config tab and the web all
	// drive rather than each reimplementing an interactive flow (#3385). Not
	// sandboxAllowed: it registers a directory and starts a process on the daemon
	// host, which is exactly the authority the sandbox credential withholds.
	{
		Method:      http.MethodPost,
		Path:        "/v1/ListAccounts",
		Description: "List the agent accounts registered in the daemon host's agent-factory home, each with its logged-in state (read from the presence of the agent's own credential file, never its contents), plus the agents an account can be registered for.",
		requestType: reflect.TypeOf(ListAccountsRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ListAccounts) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/RegisterAccount",
		Description: "Create an agent account's credential directory on the daemon host without logging in — idempotent, and the register half of the accounts UI. Log in to it with AccountLogin.",
		requestType: reflect.TypeOf(RegisterAccountRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.RegisterAccount) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/AccountLogin",
		Description: "Open an agent's OWN login flow (claude auth login / codex login / gemini) in a bare tmux session scoped to one registered account: the account's credential directory injected, every ambient identity variable removed. Registers the account if it does not exist. Returns the tmux session and socket to attach to, and the account's logged-in state read from the agent's own credential file. The login itself never reads, stores, or forwards the credential.",
		requestType: reflect.TypeOf(AccountLoginRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.AccountLogin) },
	},
	// The quota/usage report (#2983 Part 1): the daemon serves the same
	// records→quota.Build read `af quota` makes, so the TUI, the web, and a
	// remote `af quota` all render one report. The served rows are pre-rendered
	// display rows — "not reported" is the daemon's own word, never a client
	// guessing what an empty cell means.
	//
	// Not sandboxAllowed: it reports the operator's fleet-wide session health
	// (which agents are running, which are parked at limits, when they reset)
	// with no per-session owner to narrow to, so a sandbox credential does not
	// earn it — the same class as ListTasks, not the owner-scoped Snapshot.
	{
		Method:      http.MethodPost,
		Path:        "/v1/QuotaReport",
		Description: "Report per-agent provider quota (what the provider exposes — today \"not reported\" everywhere) alongside what af's own sessions have observed: running counts, sessions parked at a usage limit, and the earliest recorded reset.",
		requestType: reflect.TypeOf(QuotaReportRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.QuotaReport) },
	},

	// The auto-handoff rails surface (#6776 slice 5): status reads the durable
	// halt/backoff/move records plus the daemon's engaged flag, and reset
	// clears the ONE record the operator names. Not sandboxAllowed, like
	// QuotaReport: status reports the operator's fleet state — stable session
	// identities, account names, a mover's halt — with no session owner to
	// narrow to, and reset is the operator's authority over the mover's rails
	// themselves. A sandbox credential earns neither.
	{
		Method:      http.MethodPost,
		Path:        "/v1/HandoffStatus",
		Description: "Report the auto-handoff rails: the resolved mode, whether the engine is observing, the durable halt record, refusal backoffs, the recent-move ledger the switch-loop rail and move credits count, and the carry quarantine.",
		requestType: reflect.TypeOf(HandoffStatusRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.HandoffStatus) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/HandoffReset",
		Description: "Clear one named auto-handoff rail record — halt, backoff, moves, or quarantine — optionally scoped to one stable session identity (backoff, moves) or one carried file or account home (quarantine).",
		requestType: reflect.TypeOf(HandoffResetRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.HandoffReset) },
	},

	// Config. The read/write pair behind the web config editor; both are thin
	// wrappers over the same config package calls the TUI and `af config set`
	// make in-process, so the three surfaces cannot validate or write differently.
	{
		Method:      http.MethodPost,
		Path:        "/v1/GetConfig",
		Description: "List every user-facing global config key with its purpose, type, default, and current value. Pass repo_path to show a project's effective values instead, with a scope marker and the global value on each overridden key.",
		requestType: reflect.TypeOf(GetConfigRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.GetConfig) },
	},
	// The explain read (#4803): the same ResolvedValue `af config get --explain`
	// prints, served so the UIs answer "which layer supplied this" through the
	// identical resolver. Not sandboxAllowed: candidate locations are absolute
	// host paths, and reading them hands a compromised sandbox the operator's
	// filesystem layout — the same reconnaissance ListProjects/ListDirectory
	// are denied for.
	{
		Method:      http.MethodPost,
		Path:        "/v1/ExplainConfig",
		Description: "Explain one config key's provenance: every source candidate with its value, location, and the reason it won, was shadowed, was absent, or is disallowed. Global by default; pass repo_path to explain it in a project.",
		requestType: reflect.TypeOf(ExplainConfigRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ExplainConfig) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/SetConfigValue",
		Description: "Set one global config key, exactly as `af config set` does (validated, locked, atomic).",
		requestType: reflect.TypeOf(SetConfigValueRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.SetConfigValue) },
	},
	// The unset counterpart (#3679). It is served for the same reason SetConfigValue
	// is: the write pair is what a CLI pointed at a REMOTE daemon calls, and only a
	// pair makes `--daemon-url` mean one thing across the `af config` group. Its
	// handler is already behind the same requireMutationAdmission gate, and it
	// answers through the same rpcHandler, so the admission predicate and the
	// {data,error} envelope are shared with `set` by construction rather than by
	// two handlers agreeing.
	//
	// Not sandboxAllowed, like SetConfigValue: rewriting the daemon host's global
	// config is the plainest possible host authority, which is what the sandbox
	// credential exists to withhold.
	{
		Method:      http.MethodPost,
		Path:        "/v1/UnsetConfigValue",
		Description: "Clear one migrated global setting — a `network.*` key (listen_addr, preview_listen_addr, tab_origin_ports, require_token, require_loopback_token, allow_unauthenticated_network, cors_allowed_origins, allowed_hosts) or a backend key (docker.mount_agent_credentials, ssh.host_key_verification, sandbox.ssh, sandbox.binary, sandbox.push_credentials) — exactly as `af config unset` does (every alias spelling, atomically).",
		requestType: reflect.TypeOf(UnsetConfigValueRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.UnsetConfigValue) },
	},
	// Proposals (docs/dev/proposals/proposal-mode/api.md).
	{
		Method:      http.MethodPost,
		Path:        "/v1/ListProposals",
		Description: "List a project's proposals, newest edit first. Name the project with exactly one of session_id, repo_id or repo_path (a path on the daemon host).",
		requestType: reflect.TypeOf(ListProposalsRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ListProposals) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/GetProposal",
		Description: "Describe one proposal for the Proposal tab: head commit, docs, unused templates, open question count, and attached sessions.",
		requestType: reflect.TypeOf(GetProposalRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.GetProposal) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/StartProposal",
		Description: "Create a proposal from templates, attach the session to it, open its Proposal tab, and return the rules for the agent. deliver_rules additionally delivers the rules to the agent as a prompt (reported in rules_delivery).",
		requestType: reflect.TypeOf(StartProposalRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.StartProposal) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/AttachProposal",
		Description:    "Attach the session to a proposal (or, with no slug, report its current one), open its Proposal tab, and return the rules. deliver_rules additionally delivers the rules to the agent as a prompt (reported in rules_delivery). A sandbox credential must set working_copy, and gets no path or rules back.",
		requestType:    reflect.TypeOf(AttachProposalRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.attachProposalScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/DetachProposal",
		Description:    "Remove the session's proposal attachment and cursor, and close its Proposal tab.",
		requestType:    reflect.TypeOf(DetachProposalRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.detachProposalScoped) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/AddProposalDoc",
		Description: "Add a doc to a proposal from a template, or blank, and commit it as the given author.",
		requestType: reflect.TypeOf(AddProposalDocRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.AddProposalDoc) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/RemoveProposalDoc",
		Description: "Remove a doc from a proposal and commit the deletion as the given author; the doc stays in the proposal's history.",
		requestType: reflect.TypeOf(RemoveProposalDocRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.RemoveProposalDoc) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ReadProposalDoc",
		Description:    "Read a proposal doc and the commit it is at, after committing its uncommitted edits as external.",
		requestType:    reflect.TypeOf(ReadProposalDocRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.readProposalDocScoped) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/SaveProposalDoc",
		Description: "Save a proposal doc as a human edit against a base commit; merges with git merge-file, and answers 409 proposal_conflict with ours/theirs/base when the edits conflict. A save with writer and seq is refused with 409 proposal_stale_save when the daemon has already seen that seq or a later one from the writer for the doc.",
		requestType: reflect.TypeOf(SaveProposalDocRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.SaveProposalDoc) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/WriteProposalDoc",
		Description: "Replace a proposal doc and commit it as the given author, with no merge.",
		requestType: reflect.TypeOf(WriteProposalDocRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.WriteProposalDoc) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/PullProposalChanges",
		Description:    "Return the edits to the session's proposal that it has not seen, then move its cursor.",
		requestType:    reflect.TypeOf(PullProposalChangesRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.pullProposalChangesScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/CheckpointProposal",
		Description:    "Commit the session's edits to its proposal as its own and move its cursor past them. With working_copy, an off-box session's working copy is checkpointed instead: only the docs sent are committed, each merged with others' edits since its base commit, and one whose edits overlap comes back as a conflict and is not committed. A sandbox credential must set working_copy.",
		requestType:    reflect.TypeOf(CheckpointProposalRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.checkpointProposalScoped) },
	},
	// Agent mailbox (epic #8235 PR 2; design docs in the agent-mailbox
	// proposal). Admitted to the sandbox scope in PR 7: a sandbox credential
	// carries the identity its bound session would have locally — the *Scoped
	// handlers replace the request's caller/scope fields with the owner and
	// then run the SAME check a local session's request gets, with no
	// sandbox-only narrowing beyond that. For a bound caller `from` is always
	// the bound session (naming a sender is refused) and the mailbox read is
	// that session's own.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/SendMail",
		Description:    "Store a mail message into the project's mailbox. The daemon stamps `from` from the caller's identity — a bound session's title, or human — never from the request. `to` is a session title, human, or a group (@idle, @program:<name>). A sandbox credential sends as its bound session, in that session's project.",
		requestType:    reflect.TypeOf(SendMailRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.sendMailScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/CheckMail",
		Description:    "Return the caller's own unhandled mail and mark it handled (peek leaves it unhandled). wait_ms long-polls, bounded, for the next matching message. Reads only the caller's own mailbox — for a sandbox credential, its bound session's.",
		requestType:    reflect.TypeOf(CheckMailRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.checkMailScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ListMail",
		Description:    "List the caller's own mail, oldest first; filters: from, unhandled, since, limit. Reads only the caller's own mailbox — for a sandbox credential, its bound session's.",
		requestType:    reflect.TypeOf(ListMailRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.listMailScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/GetMail",
		Description:    "Return one message by id — only if the caller sent it or is among its recipients. For a sandbox credential the caller is its bound session.",
		requestType:    reflect.TypeOf(GetMailRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.getMailScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/FinishDispatch",
		Description:    "Close the calling session's current dispatch and mail its finish type (done|failed|blocked), summary and payload to the session's effective report_to, reply_to naming the dispatch. A sessionless caller is refused — it has no report_to. For a sandbox credential the calling session is the bound one.",
		requestType:    reflect.TypeOf(FinishDispatchRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.finishDispatchScoped) },
	},
	// Structured questions (#8448, `af ask`): questions and answers are mail
	// messages, so they carry the mailbox's identity rules and its sandbox
	// admission — a bound credential asks, reads and answers as its bound
	// session, in that session's project, exactly as a local session does.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/AskQuestion",
		Description:    "Store a structured question (question, header, 1–8 options, multi, allow_other) and return its id at once — the asker polls GetQuestion. `to` is human (the default) or one session title; the asker is daemon-stamped from the caller. A question to human raises \"needs you\" on the asking session.",
		requestType:    reflect.TypeOf(AskQuestionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.askQuestionScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/GetQuestion",
		Description:    "Return one question with its state (open or answered) and answer. wait_ms holds the request, bounded, until it is answered. Only the asker and the addressee may read it.",
		requestType:    reflect.TypeOf(GetQuestionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.getQuestionScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ListQuestions",
		Description:    "List the questions the caller asked or must answer, oldest first (order newest reverses it); state is open (default), answered or all. from keeps one asker by title and from_session_id by session id (a question stored before ids were recorded falls back to from and since), since keeps questions asked at or after a time, and limit keeps the newest n (total counts every match). all_projects spans every project's mailbox and is for the human caller only.",
		requestType:    reflect.TypeOf(ListQuestionsRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.listQuestionsScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/AnswerQuestion",
		Description:    "Answer a question with choices (option labels) and/or free text. Only the addressee answers: a question to human only the human caller, never an agent session; no one answers their own. The first answer stands — a second is refused (409). Answering clears the \"needs you\" request that question raised, and only that one.",
		requestType:    reflect.TypeOf(AnswerQuestionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.answerQuestionScoped) },
	},
	// Web notifications (#8796). Not sandboxAllowed: a sandbox's callback
	// credential never reaches them.
	{
		Method:      http.MethodPost,
		Path:        "/v1/NotificationsKey",
		Description: "Return the daemon's VAPID public key (base64url) for a browser to subscribe to web notifications with. Generates the key on first use; contacts nothing.",
		requestType: reflect.TypeOf(NotificationsKeyRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.notificationsKey) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/NotificationsSubscribe",
		Description: "Turn web notifications on for one device: its PushSubscription endpoint (https, public address) and keys. Repeating it for the same endpoint refreshes the keys and keeps the opt-in time; requests already open then are not announced to it.",
		requestType: reflect.TypeOf(NotificationsSubscribeRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.notificationsSubscribe) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/NotificationsUnsubscribe",
		Description: "Turn web notifications off for the device with this endpoint. Unknown endpoints are ignored.",
		requestType: reflect.TypeOf(NotificationsUnsubscribeRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.notificationsUnsubscribe) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/NotificationsTest",
		Description: "Send one test notification to the device with this endpoint, and only to it. Reports whether the push service accepted it, and if not, a fixed error class.",
		requestType: reflect.TypeOf(NotificationsTestRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.notificationsTest) },
	},
	// Tasks.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ListOnComplete",
		Description:    "List task spawned-session lifecycle choices and consequences, least destructive first.",
		requestType:    reflect.TypeOf(ListOnCompleteRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ListOnComplete) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/ListTasks",
		Description:    "List every task across all repos.",
		requestType:    reflect.TypeOf(ListTasksRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.listTasksScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/AddTask",
		Description:    "Append a new task and re-arm the scheduler; an enabled archived/archiving target_session is refused before commit.",
		requestType:    reflect.TypeOf(AddTaskRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.addTaskScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/UpdateTask",
		Description:    "Apply a field-level patch to a task (only the fields in `update` are changed), preserving every unspecified field and the scheduler-owned fields; an enabled archived/archiving target_session is refused before commit.",
		requestType:    reflect.TypeOf(UpdateTaskRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.updateTaskScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/RemoveTask",
		Description:    "Remove a task by ID.",
		requestType:    reflect.TypeOf(RemoveTaskRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.removeTaskScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/RestartTask",
		Description:    "Stop and replace one enabled watch task without overlapping its process tree.",
		requestType:    reflect.TypeOf(RestartTaskRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.restartTaskScoped) },
	},
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/TriggerTask",
		Description:    "Fire a cron task now through the daemon's scheduler path (refuses disabled and watch tasks).",
		requestType:    reflect.TypeOf(TriggerTaskRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.triggerTaskScoped) },
	},
}

// internalHTTPRoutes are routes the daemon SERVES over HTTP but deliberately
// keeps OUT of the public `af api` catalog (#1592 Phase 2 PR3). They exist so
// the TUI can drop net/rpc entirely and reach every verb it drives over HTTP,
// without advertising daemon-internal coordination as public API. newHTTPMux
// registers these alongside httpRoutes, but HTTPRoutes() (the `af api` catalog)
// returns only httpRoutes, so the discovery surface stays exactly the
// client-facing session/task ops it promised.
//
// ResumeFromLimit USED to live here, parked with a note calling it "a genuine
// client-facing session verb" whose promotion was "a one-line follow-up". That
// follow-up went unwritten for long enough that the web shipped the limit state
// with no way out of it (#1934), so it is now in httpRoutes above. The lesson is
// worth leaving here: a client-facing verb parked in this table is invisible to
// every client that is not the TUI, and nothing fails when it stays parked.
//
// What remains belongs here PERMANENTLY, not provisionally:
//   - HandoffSessionV2 is the version-bound transport alias for the public
//     HandoffSession verb. Its route presence is an atomic protocol check, not
//     a second user-facing operation; first-party clients call it so an older
//     daemon refuses before its legacy mutation can run.
//   - Preview is the daemon-sole-capturer render path, an implementation detail of
//     how the TUI draws, not something a user scripts.
//   - WorkspaceFacts is the kill-confirmation workspace read for both the
//     off-box TUI (remote measurement of what a kill destroys) and the web
//     client's local-worktree kept-branch lookup (web/src/api.ts:620-626),
//     not something a user scripts.
//   - Pause/ResumeStatusPoll are attach-coordination infra (best-effort poll
//     leases, #1160) that no CLI user should call.
//
// Before adding to this table, ask whether the verb is infra or merely
// unfinished. If a user could reasonably want it, it goes above.
var internalHTTPRoutes = []HTTPRoute{
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/" + AccountAwareHandoffMethod,
		Description:    "Version-bound account-aware transport for HandoffSession.",
		requestType:    reflect.TypeOf(HandoffSessionRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.handoffSessionScoped) },
	},
	{
		// Not sandbox-allowed: a session inside a sandbox cannot move a session
		// between backends (#8656).
		Method:      http.MethodPost,
		Path:        "/v1/" + BackendMoveHandoffMethod,
		Description: "Version-bound transport for a backend move (HandoffSession with backend). Not served to sandbox callers.",
		requestType: reflect.TypeOf(HandoffSessionRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.HandoffSessionBackend) },
	},
	{
		// Not sandbox-allowed, like the move it previews (#8656).
		Method:      http.MethodPost,
		Path:        "/v1/" + CheckSessionMoveMethod,
		Description: "Check whether a session can move to a backend now, moving nothing: every refusal, and a move back's ignored files. Not served to sandbox callers.",
		requestType: reflect.TypeOf(HandoffSessionRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.CheckSessionMove) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/Preview",
		Description: "Capture a session tab's content (daemon-sole-capturer render path for the TUI: remote/scroll/preview).",
		requestType: reflect.TypeOf(PreviewRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.Preview) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/WorkspaceFacts",
		Description: "Measure an off-box session's workspace (dirty files, unpushed commits, extra branches, stashes, whether it exists) so a kill confirmation can state what it destroys. Unmeasurable workspaces answer measured=false with a reason.",
		requestType: reflect.TypeOf(WorkspaceFactsRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.WorkspaceFacts) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/PauseStatusPoll",
		Description: "Pause the daemon's liveness poll for one attached session (best-effort attach coordination).",
		requestType: reflect.TypeOf(PauseStatusPollRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.PauseStatusPoll) },
	},
	// The in-sandbox git credential helper's and gh shim's one call (#5571
	// W7.8): infra a user never scripts, so it stays out of the catalog. Admitted
	// to the sandbox scope, and its handler answers only the caller's own session,
	// only over the dedicated sandbox endpoint, and only for that session's own
	// origin (push_credential.go).
	// af's Claude SessionStart hook reports the conversation the agent tab is
	// on (#8670); internal, as af's own hook is the only caller. A sandbox
	// reports for its own session, forwarded to the agent-server owning the pane.
	{
		Method:         http.MethodPost,
		sandboxAllowed: true,
		Path:           "/v1/FollowClaudeConversation",
		Description:    "Record the conversation a Claude session's agent tab reports from af's SessionStart hook. The report must come from that tab's pane generation; a sandbox credential reports only for its own session. retry asks the hook to report again once an operation settles.",
		requestType:    reflect.TypeOf(FollowClaudeConversationRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.followClaudeConversationScoped) },
	},
	{
		Method:         http.MethodPost,
		Path:           "/v1/GitCredential",
		sandboxAllowed: true,
		Description:    "Answer a sandbox session's git credential request for its own origin with the daemon box's GitHub login (push credentials on listed hosts); sandbox callback only.",
		requestType:    reflect.TypeOf(GitCredentialRequest{}),
		handler:        func(cs *controlServer) http.HandlerFunc { return rpcHandlerCtx(cs.gitCredential) },
	},
	{
		Method:      http.MethodPost,
		Path:        "/v1/ResumeStatusPoll",
		Description: "Resume the daemon's liveness poll for a session on a clean detach.",
		requestType: reflect.TypeOf(ResumeStatusPollRequest{}),
		handler:     func(cs *controlServer) http.HandlerFunc { return rpcHandler(cs.ResumeStatusPoll) },
	},
}

// sandboxAllowedPath reports whether a sandbox callback credential may call the
// given request path (#2999).
//
// Derived from the served table rather than a second list: a route's capability
// is declared beside the route, so there is no separate inventory to fall out of
// step with it. Anything not in the table — the WS stream planes, the
// config-assistant, the webtab proxy, the catch-all — is denied by falling
// through, which is the same default the table itself applies.
func sandboxAllowedPath(path string) bool {
	return sandboxAllowedPaths[path]
}

// SandboxAllowedPath is sandboxAllowedPath for other packages' tests: the CLI's
// end-to-end scope test asks the real table, not a copy of it, whether each route
// a verb touches is one a sandbox credential is admitted to.
func SandboxAllowedPath(path string) bool { return sandboxAllowedPath(path) }

// sandboxAllowedPaths is the derived lookup, filled in init() rather than by a
// var initializer. That is not style: httpRoutes' initializer transitively
// references the auth gate, which references this, and Go rejects the resulting
// package-variable initialization cycle. Filling it in init() — which runs after
// variable initialization — keeps the capability declared beside its route while
// leaving the lookup a plain map read.
var sandboxAllowedPaths = map[string]bool{}

// servedHTTPRoutes is every route newHTTPMux registers: the public catalog plus
// the internal routes. The mux serves this union; HTTPRoutes() exposes only the
// public half. Keeping them as one concatenation here means "what is served" has
// a single definition the drift-guard test locks against.
func servedHTTPRoutes() []HTTPRoute {
	out := make([]HTTPRoute, 0, len(httpRoutes)+len(internalHTTPRoutes))
	out = append(out, httpRoutes...)
	out = append(out, internalHTTPRoutes...)
	return out
}

// init derives every route's published top-level field names from its
// requestType, IN PLACE in the authoritative tables.
//
// In place, not in the copies the accessors hand out (#2968 review): httpRoutes
// is documented as the single source of truth and is read directly — by
// TestHTTPRoutes_RequestFieldsMatchWireStruct among others — so populating only
// the copies would leave the authoritative table saying something different from
// what every consumer sees. Deriving here rather than writing the list into each
// entry keeps ONE statement of a route's request shape, which is its type, so
// the published names cannot drift from the wire struct.
func init() {
	fillRequestFields(httpRoutes)
	fillRequestFields(internalHTTPRoutes)
	for _, rt := range servedHTTPRoutes() {
		if rt.sandboxAllowed {
			sandboxAllowedPaths[rt.Path] = true
		}
	}
}

func fillRequestFields(routes []HTTPRoute) {
	for i := range routes {
		routes[i].RequestFields = jsonFields(routes[i].requestType)
	}
}

// HTTPRoutes returns a copy of the PUBLIC HTTP/JSON API catalog for discovery
// (`af api`). It is a pure, read-only description of the client-facing routes:
// it does NOT dial the socket or spawn the daemon, and it deliberately excludes
// internalHTTPRoutes so the advertised surface stays client-facing-only. The
// copy protects the internal table from mutation by callers.
func HTTPRoutes() []HTTPRoute {
	out := make([]HTTPRoute, len(httpRoutes))
	copy(out, httpRoutes)
	return out
}
