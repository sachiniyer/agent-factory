package daemon

import "context"

// The sandbox callback credential's OWNER binding (#3056).
//
// #3012 spent nine review rounds establishing that a route-level allowlist
// cannot carry this credential, and the reason generalises: every route worth
// giving a sandbox is parameterised by a host path or a session id, so what the
// scope needs to express is "the caller's OWN repo/session" — and a bool on a
// route table cannot say that. The routes that take no parameter fail from the
// other side: they answer from global state, because that is the only state they
// have. The table ended EMPTY, which is what this file exists to change.
//
// The registry has always known the answer — sandboxTokenRegistry.sessionFor
// returns the session that owns a presented credential — and the gate threw it
// away after converting it to a bool. This carries it through to the handler.
//
// THE RULE, and every part of this file serves it:
//
//	The flag on the route table admits a route to the SCOPE. It does not
//	authorize a request. A route in the scope must ALSO enforce its own owner
//	constraint. A route admitted before its own constraint exists is a boundary
//	that reads as enforced and is not.
//
// That rule was previously prose in a doc comment, which is how it got broken
// repeatedly. sandboxConstrainedRoutes below makes it a test failure instead.

// sandboxOwnerKey is the context key carrying the owning session id. An
// unexported zero-size struct type, so no other package can collide with it or
// forge a value into a context.
type sandboxOwnerKey struct{}

// withSandboxOwner marks ctx as a request that authenticated with the sandbox
// callback credential belonging to sessionID.
func withSandboxOwner(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sandboxOwnerKey{}, sessionID)
}

// admittedSandboxCredentialKey carries the sandbox credential a request was admitted with.
type admittedSandboxCredentialKey struct{}

// withAdmittedSandboxCredential records the credential the gate admitted,
// beside its owner.
func withAdmittedSandboxCredential(ctx context.Context, secret string) context.Context {
	return context.WithValue(ctx, admittedSandboxCredentialKey{}, secret)
}

// admittedSandboxCredential returns the credential the request was admitted
// with, "" for the operator's authority.
func admittedSandboxCredential(ctx context.Context) string {
	secret, _ := ctx.Value(admittedSandboxCredentialKey{}).(string)
	return secret
}

// sandboxOwner returns the session owning the credential this request
// authenticated with, and whether the request came from a sandbox at all.
//
// THE BOOL IS THE SAFETY-CRITICAL HALF, not the string. false means the request
// carried the OPERATOR's authority — the trusted unix socket, or the operator's
// own token — which is deliberately unconstrained. So a handler must branch on
// the bool and narrow only when it is true; a handler that instead filtered by
// "whatever id is in the context, empty means match nothing" would invert the
// two and hand a sandbox everything.
//
// The residual risk is the mirror image: a sandbox request that lost its context
// value would read as the operator. Nothing in the gate can lose it — servePosture
// attaches it at the single point where authorize admits a credential — but
// "structurally cannot happen" is what a test is for, so the binding is proved by
// driving a real credentialed request through the real mux rather than by
// inspecting this function.
func sandboxOwner(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(sandboxOwnerKey{}).(string)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

// sandboxConstrainedRoutes names every route whose handler enforces an owner
// constraint, and says what the constraint IS. It is the machine-checkable half
// of the rule at the top of this file: a test asserts this set and the scope
// table (HTTPRoute.sandboxAllowed) are EQUAL in both directions, so
//
//   - opting a route into the scope without giving it a constraint fails, and
//   - deleting a constraint while leaving the route admitted fails.
//
// Prose in a comment could not do that. #3012's scope was governed by a written
// rule and drifted from it in four separate rounds — CreateSession, the repo-path
// oracles, the path enumerations, and finally the parameterless collision oracle
// — each time because a route was judged against the rule by a reader rather than
// by a check.
//
// The value is documentation for the reviewer, not something the code branches
// on: the constraint itself lives in the handler, which is the only place that
// knows what "the caller's own" means for that route.
var sandboxConstrainedRoutes = map[string]string{
	"/v1/Snapshot":                 "rows of the caller's own project only, sandbox-safe projection, no delivery alarms or repo ids",
	"/v1/SendPrompt":               "target must be a session in the caller's project (id or title, resolved then checked); the sender claim is the caller",
	"/v1/ArchiveSession":           "target must be a session in the caller's project (naming nothing means the caller)",
	"/v1/KillSession":              "target must be a session in the caller's project (naming nothing means the caller)",
	"/v1/RestoreArchived":          "target must be a session in the caller's project",
	"/v1/RestoreSession":           "target must be a session in the caller's project",
	"/v1/PreviewSession":           "target must be a session in the caller's project",
	"/v1/ResumeFromLimit":          "target must be a session in the caller's project",
	"/v1/ConfirmHandoffDelivery":   "target must be a session in the caller's project",
	"/v1/SetConversation":          "target must be a session in the caller's project",
	"/v1/FollowClaudeConversation": "target must be the caller's own bound session",
	"/v1/HandoffSession":           "target must be a session in the caller's project",
	"/v1/HandoffSessionV2":         "target must be a session in the caller's project",
	"/v1/PruneSessions":            "the caller's own project only; `all` is ignored",
	"/v1/DeliverPrompt":            "the caller's project path is the repo; the session claim is the caller; an auto-created target records the caller as its creator",
	"/v1/CreateTab":                "the session must be in the caller's project",
	"/v1/CloseTab":                 "the session must be in the caller's project",
	"/v1/RenameTab":                "the session must be in the caller's project",
	"/v1/ReorderTab":               "the session must be in the caller's project",
	"/v1/CreateSession":            "repo is the caller's project; the child records the caller as its creator; a hook create still carries the credential licence and the creator-eligibility stamp",
	"/v1/ListBackends":             "the repo answered for is the caller's project",
	"/v1/ListPrograms":             "the repo answered for is the caller's project; its not_found marks (which agents resolve on the daemon host's PATH) are intended, since the caller may create a local session in that project",
	"/v1/SuggestSessionName":       "none beyond the credential: the answer is a generated name, as for a local caller",
	"/v1/ListTasks":                "tasks of the caller's own project only, sandbox-safe projection",
	"/v1/AddTask":                  "the task is stamped to the caller's project and records the caller as its owner; the rest is the caller's record",
	"/v1/UpdateTask":               "task must be in the caller's project (checked then pinned); a project_path patch is ignored — a sandbox cannot name a daemon host path",
	"/v1/RemoveTask":               "task must be in the caller's project, checked under the store lock",
	"/v1/TriggerTask":              "task must be in the caller's project (checked then pinned)",
	"/v1/RestartTask":              "task must be in the caller's project (checked then pinned)",
	"/v1/ListOnComplete":           "none beyond the credential: the answer is the shared enum",
	"/v1/SetAttention":             "target must be a session in the caller's project (naming nothing means the caller)",
	"/v1/ReparentSession":          "the moved session and its new parent must both be sessions in the caller's project",
	"/v1/GitCredential":            "the caller's own live session only, over the dedicated sandbox endpoint only, on a host the operator opted in, for exactly that session's own https GitHub origin",
	// Mail: the bound credential IS the caller (#8235 PR 7) — the same
	// identity a local session of the project holds, with no further
	// narrowing: the owner replaces the request's session/repo scope fields
	// and the shared handler rules apply unchanged.
	"/v1/SendMail":       "from is the bound session's title (a request `from` is refused); the project is the bound session's own; `to` resolves in it like a local session's send — titles, human, and groups alike",
	"/v1/CheckMail":      "reads only the bound session's own mailbox; wait_ms stays bounded as for a local caller",
	"/v1/ListMail":       "lists only the bound session's own mailbox; `to` may name only the caller",
	"/v1/GetMail":        "only messages the bound session sent or received",
	"/v1/FinishDispatch": "closes only the bound session's own dispatch and reports to that session's effective report_to",
	// Questions (#8448): the same bound-caller rule as mail. A bound session
	// can never answer a question to human — only the sessionless operator can.
	"/v1/AskQuestion":    "the asker is the bound session, in its own project; `to` is human or a session title in that project",
	"/v1/GetQuestion":    "only questions the bound session asked or was asked",
	"/v1/ListQuestions":  "only the bound session's own questions in its own project; all_projects is refused",
	"/v1/AnswerQuestion": "only a question put to the bound session by title — never a question to human, never its own",
	// Proposals (#8654): the five verbs an off-box session's working copy
	// needs, each acting as the bound session in its own project.
	"/v1/AttachProposal":      "attaches the bound session only, to a slug in its own project (any other slug gets one refusal); working_copy is required; no host path or rules come back",
	"/v1/DetachProposal":      "detaches the bound session only",
	"/v1/ReadProposalDoc":     "only the proposal the bound session is attached to; any other slug, here or in another project, gets one refusal",
	"/v1/PullProposalChanges": "the bound session's own attachment and cursor only",
	"/v1/CheckpointProposal":  "commits only the docs sent, to the bound session's attached proposal, stamped with the bound session; working_copy is required, so the store's files on disk are never committed under its name",
}
