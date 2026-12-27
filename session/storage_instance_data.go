package session

import (
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/session/git"
)

// PendingOnCompleteData is the durable record of a declared on_complete
// teardown owed to a finished task run (#4162). It carries only WHAT is owed
// and when the obligation was taken: the verb is deliberately absent — it is
// re-resolved at drain time, so a deleted task still yields keep and an edited
// policy applies to whichever decision the drain reaches.
//
// FiledAt doubles as the adoption watermark: pane churn recorded after it is
// evidence that someone touched the session after the decision was owed, which
// the delivery counter cannot see when the input arrived through an attached
// tmux rather than an agent-server entry point.
type PendingOnCompleteData struct {
	TaskID  string    `json:"task_id"`
	FiledAt time.Time `json:"filed_at"`
}

// InstanceData represents the serializable data of an Instance
type InstanceData struct {
	// ID is the instance's stable identity (#1195), minted at NewInstance and
	// used as the reconcile identity key. omitempty + additive: records written
	// before #1195 simply have no id, and the reconcile falls back to
	// title+CreatedAt for them (rollforward, mirroring the BranchCreatedByUs
	// precedent).
	ID string `json:"id,omitempty"`
	// TaskID is the id of the task whose delivery spawned this session, empty for
	// a user-created one (#1892). It is the daemon-owned association between a
	// task delivery and its session: the watch-task concurrency limit counts a
	// task's in-flight sessions by this field, never by a title prefix. A prefix
	// scan cannot do the job — nextAvailableTitleLocked auto-suffixes a taken base
	// to "<base>-2", which is indistinguishable from a session a user named
	// "<base>-2" themselves, and from a task whose name is another's prefix.
	// omitempty + additive: records written before #1892 simply have no task_id
	// and count against no limit (rollforward, mirroring the ID precedent above).
	TaskID string `json:"task_id,omitempty"`
	// BacklogItem is the backlog item the removed Backlog feature (#6662)
	// started this session for. Kept so records written by it still load and
	// round-trip; nothing reads it now. omitempty + additive as always.
	BacklogItem int `json:"backlog_item,omitempty"`
	// CreatedBySandbox is the id of the session whose sandbox callback credential
	// created this one (#5571 W7.8), empty for a session the operator created. It
	// is durable provenance: such a session never receives push credentials,
	// because eligibility comes only from an operator decision, never from an
	// action a sandbox initiated. omitempty + additive.
	CreatedBySandbox string `json:"created_by_sandbox,omitempty"`
	// CreatedByOperator is the positive half of that provenance: set when the
	// operator's own authority created the session — every create no sandbox
	// credential asked for, since the daemon stamps CreatedBySandbox at the one
	// route a sandbox can create through (createSessionScoped) and a
	// sandbox-created task never spawns a session. A row with neither set has
	// UNKNOWN provenance (written before af recorded it, or by a release that
	// drops these fields) and is treated like a sandbox-created one, failing
	// closed: an operator re-creates it to make it eligible (security review of
	// #6433, N1). omitempty + additive.
	CreatedByOperator bool `json:"created_by_operator,omitempty"`
	// CreatorAccountEligible is the create-time verdict on a sandbox creator's
	// account eligibility (#8272 credential review, P2-1): stamped at EVERY
	// sandbox hook create — whatever the licence read then — so a lane
	// dispatched while hook_credentials.agent was off cannot gain the account
	// when it is turned on. Only ever set with CreatedBySandbox; a record
	// without it fails closed alongside the licence. omitempty + additive.
	CreatorAccountEligible bool `json:"creator_account_eligible,omitempty"`
	// CreatorPushEligible is the create-time verdict on a sandbox creator's
	// push eligibility (#8267 review, P2-1): stamped at EVERY sandbox hook
	// create — whatever the licence read then — so a lane dispatched while
	// hook_credentials.push was off cannot gain credentials when it is turned
	// on. Only ever set with CreatedBySandbox. omitempty + additive.
	CreatorPushEligible bool   `json:"creator_push_eligible,omitempty"`
	Title               string `json:"title"`
	Path                string `json:"path"`
	Branch              string `json:"branch"`
	// Status is the legacy single-axis status int (#1195). Still written for one
	// release for rollback safety and read as the fallback source for records
	// that predate the `liveness` field. New code should read Liveness.
	// The wire names its integer as `status_name` (session/state_names.go).
	Status Status `json:"status"`
	// Liveness is the daemon-owned health axis (#1195), the new canonical
	// persisted state. omitempty + additive: records written before #1195 have
	// no `liveness` key and decode to LivenessUnset, signaling FromInstanceData
	// to fall back to the legacy `status` int (rollforward). The wire names it as
	// `liveness_name`, applying that same fallback (session/state_names.go).
	Liveness Liveness `json:"liveness,omitempty"`
	// InFlightOp is the transient operation axis (#1195/#1436) carried by the
	// daemon Snapshot so secondary TUIs can reconstruct non-round-trippable ops
	// exactly (OpArchiving vs OpKilling; OpRestoring vs plain Lost). It is scrubbed
	// at disk write/load boundaries: in-flight operations are process-local and
	// must not be resurrected after a daemon restart.
	InFlightOp InFlightOp `json:"in_flight_op,omitempty"`
	// LifecycleAction is a projection-only capability shared by the TUI and web
	// (#2234): "archive", "restore", or omitted when the row has no safe
	// lifecycle target (creating or id-less). It is derived from live state by
	// ToInstanceData and scrubbed by ForStorage; instances.json must not preserve
	// a UI decision that can go stale across restart.
	LifecycleAction LifecycleAction `json:"lifecycle_action,omitempty"`
	// CanKill is the independent projection-only teardown capability. It is true
	// for any stable, non-creating row, including StartupStateUnknown: that state
	// vetoes runtime reuse but must remain explicitly removable. Like
	// LifecycleAction, this is derived live and scrubbed before disk persistence.
	CanKill bool `json:"can_kill,omitempty"`
	// CanHandoff is the projection-only agent-swap capability shared by the TUI and
	// web (#2013): true when this session's agent can be handed off in place — a
	// local-worktree backend, or an ssh/sandbox one whose agent-server advertises
	// agent-swap (Capabilities().Handoff), in a runtime state that admits
	// the swap (ValidateRuntimeAction(RuntimeActionHandoff)). It is derived live by
	// ToInstanceData from the SAME two predicates the TUI's handoff gate reads
	// (app/handle_handoff.go), so a browser — which cannot run those Go predicates —
	// renders the daemon's decision instead of re-deriving the rule. Scrubbed before
	// disk persistence like LifecycleAction/CanKill.
	CanHandoff bool `json:"can_handoff,omitempty"`
	// MoveTo is the projection-only move back this session admits now (#8656):
	// "local" for a hook sandbox row the move-back gate admits on its own
	// cleanup record, in a runtime state that admits a handoff; else empty. It
	// is never "hook": a local row's move to a hook sandbox is the backend
	// catalog's answer (BackendOption.MoveTarget), asked when a dialog opens.
	// The move's own admission (and CheckSessionMove) still decides. Derived
	// from memory only, and scrubbed before disk persistence like CanHandoff.
	MoveTo string `json:"move_to,omitempty"`
	// CurrentAgent is the agent enum this session is treated AS
	// (session.CurrentAgentName). Projection-only, carried so a client's handoff
	// picker can exclude the running agent exactly as the daemon's same-agent guard
	// does (session/handoff.go) — filtering on Program instead would drift from the
	// guard on a wrapper-script session. Derived live and scrubbed before disk.
	CurrentAgent string `json:"current_agent,omitempty"`
	// IsRoot was the reserved-root decision (#2513, removed with the root agent
	// in #8247). The field stays in the record type so an older instances.json's
	// `is_root` decodes somewhere explicit instead of as an unexamined unknown
	// key; nothing derives or reads it, and ForStorage keeps scrubbing it.
	IsRoot bool `json:"is_root,omitempty"`
	// ModelChange is the projection-only agent diagnostic carried to the CLI,
	// TUI, and web row. It is derived from the live runtime's Observation and
	// scrubbed by ForStorage so a resolved or replaced process cannot inherit a
	// stale warning after daemon restart.
	ModelChange *AgentModelChange `json:"model_change,omitempty"`
	// IdleReason is the smallest mechanically established explanation for a
	// non-working row (#3168). It is derived from the evidence fields below and
	// never from pane wording. Projection-only: ForStorage scrubs it, while live
	// snapshots and daemonless list fallback recompute it with IdleReasonFor.
	IdleReason IdleReason `json:"idle_reason,omitempty"`
	// LostRestoreFailure persists why automatic recovery stopped across daemon
	// restarts until an explicit runtime replacement succeeds.
	LostRestoreFailure *LostRestoreFailure `json:"lost_restore_failure,omitempty"`
	// LostRestoreWait persists that automatic recovery is waiting on the
	// environment — the last failure was a resource limit external to the
	// session — across daemon restarts until a restore attempt succeeds, a
	// structural failure retires the wait, or a replacement lands (#5295). A
	// row that reloads INERT drops it on load instead: no automatic retry can
	// reach that row, so the record would report an armed retry forever.
	LostRestoreWait *LostRestoreWait `json:"lost_restore_wait,omitempty"`
	// LostAgentGone records that the loader parked this row Lost after tmux
	// confirmed the AGENT's own session absent and the respawn was then refused:
	// its worktree was gone (tmux.ErrSpawnDirMissing), or the replacement for a
	// refused conversation could not be made durable (ErrReplacementNotDurable).
	// The process the row's prompt went to is proven gone. Every other Lost
	// leaves it false, because nothing proves that: a socket that could not be
	// verified under a possibly-live server, a sibling tab's refusal beside a
	// reattached agent, a provisional sandbox Lost, a poll's observation. Written
	// only while Liveness is LiveLost; leaving Lost drops it. The daemon's pending
	// cron fire reconcile reads it (#7518): only a proven-gone agent lets the
	// occurrence deliver fresh. omitempty + additive: an older record decodes to
	// false, which holds the fire rather than deliver it twice.
	LostAgentGone bool `json:"lost_agent_gone,omitempty"`
	// Unreachable projects a live remote-probe outage (#5571 W1.3): the
	// daemon's observation stopped being answered at Since, and Error is the
	// last transport failure — collapsed, bounded, and token-redacted before it
	// was stored on the record, so it is safe to ride every client surface. It
	// is an observation flag, not a liveness: it coexists with Running/Ready/
	// Lost and suppresses the destructive lifecycle verbs for the flag's
	// duration. Projection-only like IdleReason above: ForStorage scrubs it so
	// a restarted daemon re-derives the claim from its own probes rather than
	// inheriting an outage it never observed.
	Unreachable *UnreachableData `json:"unreachable,omitempty"`
	// UnreachableConfirmedAt is when af confirmed the current outage (#8672):
	// the probes stayed unanswered past the remote-loss debounce and its
	// confirmation probe got no answer either, so report_to was mailed. Unlike
	// Unreachable it IS persisted, so a restarted daemon neither mails the same
	// outage again nor forgets to say when it ends. Cleared by the next answered
	// probe. Like Unreachable it is an observation beside the last-known
	// liveness, never a liveness of its own.
	UnreachableConfirmedAt time.Time `json:"unreachable_confirmed_at,omitzero"`
	// Paused projects the durable idle-pause marker (#5571 W11): this remote
	// hook session's sandbox was deliberately suspended at Since, Reason is the
	// one-line cause, and its transport was quiesced — the row answers nothing
	// and must never be read as an outage or reported lost. Unlike Unreachable
	// it IS persisted: the pause is durable state, and only the marker
	// separates a suspended host from a dead one after a daemon restart.
	Paused *PausedData `json:"paused,omitempty"`
	// Resuming projects an in-flight resume of a paused session (#5571 W11) —
	// the state surfaces show while an operation waits out a cold worker.
	// Transition state, projection-only: ForStorage scrubs it, so a restarted
	// daemon reloads the row paused (waiting for its first op to resume it).
	Resuming bool `json:"resuming,omitempty"`

	// LastPromptAttemptAt orders the most recent actual prompt send against later
	// pane churn. Callers capture it before sending so churn racing the delivery is
	// still known to be later. Persisted across daemon restarts.
	LastPromptAttemptAt time.Time `json:"last_prompt_attempt_at,omitzero"`
	// LastPromptDeliveryStatus is the closed observation returned by the delivery
	// path. sent-unverified and could-not-confirm remain uncertainty (#3162), never
	// failed delivery.
	LastPromptDeliveryStatus PromptDeliveryStatus `json:"last_prompt_delivery_status,omitempty"`
	// LastPromptDeliveryNote says what the caller should do about a verdict the
	// daemon settled after the send returned (#8417): today only a prompt sent
	// while its remote host was unreachable whose turn never began once the host
	// reconnected, which reads not-delivered with a request to send it again.
	// Empty for every verdict the send itself produced. Cleared by the next send.
	LastPromptDeliveryNote string `json:"last_prompt_delivery_note,omitempty"`
	// LastPaneChurnAt is when the daemon most recently observed Observation.Updated.
	// It proves bytes changed, not who produced them or what they meant.
	LastPaneChurnAt time.Time `json:"last_pane_churn_at,omitzero"`
	// TaskRunActive records whether this session's task run is still in flight
	// (#1892) — true from creation, false once the agent goes idle or startup
	// settles terminal-unknown. It is the one fact the watch-task concurrency cap
	// counts, and it is stored rather than
	// re-derived because every neighbouring signal answers a different question:
	// Lost cannot tell a finished run from an interrupted one, and an in-flight op
	// means the DAEMON is busy (archiving a completed session is teardown, not
	// work). Both of those, read as "is the run in flight", let a run that already
	// finished reclaim a cap slot and park a task's events behind it.
	//
	// Persisted because an outage that loses sessions is the same event that
	// restarts the daemon, so an in-memory answer would be gone exactly when it is
	// needed. omitempty + additive: a record written without it decodes to false —
	// the session is treated as finished and holds no slot. That is the safe
	// direction for the one-time upgrade window (a daemon replaced mid-run reads its
	// in-flight sessions as done and may admit one extra event, which self-heals as
	// they finish); defaulting true would let a fleet of completed sessions load as
	// active and wedge a capped task permanently.
	TaskRunActive bool `json:"task_run_active,omitempty"`
	// TaskRunInterrupted records that the run ended interrupted by a runtime
	// replacement — Lost-restore respawn or load-time re-spawn — rather than on
	// an agent-idle completion edge (#4222). Persisted because the daemon's
	// startup reconcile must recognize the row: a pending fire marker that
	// still names it describes an occurrence that was never delivered to the
	// replacement runtime, so adopting the row as the fire's product would
	// misreport the interrupted run as started and discharge a prompt that was
	// never replayed. omitempty + additive: an older record decodes to false —
	// indistinguishable from a normally-ended run (the pre-fix reading).
	TaskRunInterrupted   bool      `json:"task_run_interrupted,omitempty"`
	TaskRunInterruptedAt time.Time `json:"task_run_interrupted_at,omitzero"` // #6223 re-arm window
	// TaskRunInterruptedByRespawn records that the interrupt came from a
	// respawn: tmux confirmed the agent's session absent before af started its
	// replacement, so the process the prompt went to is proven gone. Every other
	// interrupt leaves it false: a reattach whose pane identity could not be
	// verified (a timed-out query, or no recorded pid), an adopted restart, an
	// off-box relaunch or re-provision. Those prove nothing about the prompted
	// process. Only the daemon's pending cron fire reconcile reads it (#7518): a
	// TaskRunInterrupted row delivers its occurrence fresh only with this set.
	// Written only alongside TaskRunInterrupted. omitempty + additive: an older
	// record decodes to false, unknown, which adopts a live row rather than run
	// the occurrence twice.
	TaskRunInterruptedByRespawn bool `json:"task_run_interrupted_by_respawn,omitempty"`
	// TaskRunFailurePending records that the run ended failed (initial prompt
	// proven undelivered, #5278) and the task's errored status has not yet been
	// acknowledged as written (#5646). omitempty + additive: an older record
	// decodes to false, the pre-fix behaviour.
	TaskRunFailurePending bool `json:"task_run_failure_pending,omitempty"`
	// TaskRunPromptBound records that the run's prompt boundary was bound at
	// least once (#5644). A cleared task_run_prompt_attempt_at can mean "never
	// bound" or "bound then retired by a runtime replacement" (handoff); only
	// the former may end the run failed on a PromptNotDelivered verdict.
	// Persisted while the run is in flight, same as the boundary it qualifies.
	TaskRunPromptBound bool `json:"task_run_prompt_bound,omitempty"`
	// TaskRunIdleEdgeHeld records that the run's idle edge was held open because
	// a handoff mission was still owed (#4429), so the next idle observation
	// after the mission is retired ends the run.
	// Persisted for the same reason as TaskRunActive: the held edge is already
	// spent and nothing re-derives it. omitempty + additive: an older record
	// decodes to false, which holds nothing.
	//
	// This key keeps ONLY its original meaning (#5221 review): a daemon rolled
	// back to a release that knows just the mission hold reads it exactly as it
	// wrote it. The turn-gate hold lives in TaskRunTurnGateHeld so the older
	// binary drops — rather than releases — a marker it cannot evaluate.
	TaskRunIdleEdgeHeld bool `json:"task_run_idle_edge_held,omitempty"`
	// TaskRunTurnGateHeld records that the run's idle edge was held open because
	// the prompt had been attempted without turn evidence (#5219). Stored under
	// its own key for rollback safety: a previous release would misread a
	// turn-gate hold written into task_run_idle_edge_held as a resolved mission
	// hold and end the run on the next Ready → Ready tick. An old binary drops
	// this field and keeps the run open instead — the safe direction.
	TaskRunTurnGateHeld bool `json:"task_run_turn_gate_held,omitempty"`
	// TaskRunPromptAttemptAt is the run's OWN prompt boundary (#5221 review),
	// scoped apart from LastPromptAttemptAt so an interactive send cannot
	// re-arm a delivery window the agent already satisfied. The boundary moves
	// only while the window is unsatisfied. Persisted while the run is in
	// flight for the same reason as TaskRunTurnObservedAt: a restart must not
	// reopen — or wrongly satisfy — a window the daemon was still holding.
	TaskRunPromptAttemptAt time.Time `json:"task_run_prompt_attempt_at,omitzero"`
	// TaskRunTurnObservedAt is when the agent's own in-turn chrome was observed
	// for the run in flight (#5219) — the one pane signal a still-booting agent
	// cannot produce: its elapsed-timer status row had to tick, not just render.
	// Pane churn stays a weaker fact and cannot release the held edge alone.
	// Persisted for the same reason as TaskRunIdleEdgeHeld: a restart must not
	// reopen the delivery window an observation already closed. omitempty +
	// additive: an older record decodes to zero, which releases nothing.
	TaskRunTurnObservedAt time.Time `json:"task_run_turn_observed_at,omitzero"`
	// TaskTargetSession records that this session was created as a task's
	// reusable target_session (#7880), not as a per-fire spawn the task owns
	// and may reap. The on_complete lifecycle reads it to keep a target
	// session in place even when the task's policy is edited mid-run to drop
	// the target and set archive/kill — task.onCompleteApplies already says a
	// target session is not the task's to reap, but the lifecycle decision
	// reloads the task's CURRENT policy, so this sticky fact recorded at
	// creation is what carries that intent across a mid-run edit.
	// omitempty + additive: an older record decodes to false, the pre-fix
	// reading in which a create-per-run spawn is the only task-spawned shape —
	// so a legacy row is treated as a reapable spawn, exactly as before. The
	// reverse direction (a row written by this release, loaded by a binary
	// that does not know the field) decodes to false too: that binary erases
	// the key on its next durable write and, having no instance-level target
	// check, reaps the protected target once the task is edited off it. The
	// daemon's startup reconcile therefore re-derives the flag from task-side
	// evidence (the task's canonical target_session naming this row's title)
	// before any completion drain runs and persists the restored row, so a
	// flag erased by a one-release rollback is restored while the task-side
	// evidence still exists — the same load-time re-derivation the other
	// rollback fences perform (RestoreRuntimeCleanupRollbackFence et al.).
	TaskTargetSession bool `json:"task_target_session,omitempty"`
	// ParentID is the stable session id of the session whose identity created
	// this one — the tree half of the dispatch record (#8235 PR 3). The daemon
	// stamps it at create: the claimed session for a create run inside an af
	// pane, the task's added_by for a task-spawned session, the credential's
	// owning session for a sandbox create, or the --parent override's resolved
	// title — always another session in the same project. Empty makes the
	// session top-level (an operator's own create). Stored by id rather than
	// title because titles are reused after a kill: the read-time `parent`
	// projection resolves it and reports empty once the parent is gone.
	// omitempty + additive: a record written before the field decodes to
	// top-level, exactly the pre-field reading; a binary that predates it
	// ignores the key and erases it on its next durable write, which the
	// tree's read-time resolution absorbs (the row reads parentless until a
	// newer daemon re-stamps on a future write — there is no re-derivation,
	// the stamp is provenance, not derivable fact).
	ParentID string `json:"parent_id,omitempty"`
	// ReportTo is the concrete mail address this session's completion traffic
	// reports to — the report half of the dispatch record (#8235 PR 3): the
	// --report-to override, else the parent's title, else "human" for a
	// top-level session. Written once at create under PR 2's recipient rules
	// (mail.ValidateRecipient); a send into a title that has since died waits
	// for a recipient that may return, and re-pointing an orphaned report_to
	// is a later PR (hierarchy.md "When a parent ends"). omitempty +
	// additive: a pre-field record decodes empty, which the completion
	// contract reads as "no address recorded".
	ReportTo string `json:"report_to,omitempty"`
	// Parent is ParentID resolved to the parent's TITLE at read time — what
	// `af sessions get`/`list` show — empty when the parent is gone (killed,
	// or its row unreadable). Projection-only like IsRoot: derived on each
	// read against the same sibling row set and scrubbed by ForStorage so a
	// stale title can never persist and be mistaken for the truth.
	Parent string `json:"parent,omitempty"`
	// ShownUnder is the stable id of the row this session is displayed under
	// in the session tree (#8899): the nearest ancestor along ParentID that
	// is not archived, empty at the top layer — so an archived parent's
	// children show under its parent while it rests, and under it again once
	// restored. Projection-only like Parent, resolved on each read against
	// the reader's own rows (archived ones included) and scrubbed by
	// ForStorage.
	ShownUnder string `json:"shown_under,omitempty"`
	// PendingOnComplete records an on_complete teardown owed to this session's
	// finished task run (#4162). The daemon files it BEFORE waiting on
	// post-worktree hooks, so a shutdown that drops the in-flight lifecycle
	// goroutine cannot lose the obligation the way that goroutine's knowledge
	// could: the completion edge spends task_run_active permanently, so nothing
	// re-derives it, and a row without the marker simply owes nothing.
	//
	// The marker is discharged — cleared and persisted — only by a decision:
	// the teardown committed, the session was adopted or replaced, the resolved
	// verb was keep, or the daemon deliberately left the session in place. A
	// teardown that merely FAILED keeps it; the next daemon generation retries.
	// omitempty + additive + rollforward, mirroring the TaskRunActive precedent.
	PendingOnComplete *PendingOnCompleteData `json:"pending_on_complete,omitempty"`
	// The removed Backlog feature's run markers — backlog_run_active,
	// backlog_run_ended_at, backlog_archive (#6662) — are not fields: records
	// that carry them still load, with the stale keys ignored and dropped on
	// the next write.
	// LimitResetAt is the parsed usage-limit reset time (#1146), display-only:
	// written (and carried in the daemon snapshot to the read-only TUI) only for a
	// LiveLimitReached row so the sidebar [limit] badge can show "resets <t>" and
	// survive a restart, and so PR3's auto-resume scheduler can read it. omitzero
	// drops it for every normal session (and for a limit row whose banner carried
	// no parseable reset time): omitempty never omits a struct, and a zero
	// time.Time would otherwise serialize as "0001-01-01T00:00:00Z" on every row,
	// inventing a reset date the web would render (#4506 review, mirroring the
	// TabExitData.At precedent); additive + rollforward, mirroring the Liveness
	// precedent.
	LimitResetAt time.Time `json:"limit_reset_at,omitzero"`
	// LimitAgent is the provider namespace for LimitAccount. It is always a
	// tmux.SupportedPrograms enum or empty; account labels are agent-scoped, so a
	// pending cross-agent replacement must retain both values.
	LimitAgent string `json:"limit_agent,omitempty"`
	// LimitAccount is the identity that produced this limit observation. It may
	// differ from Account while a durably selected replacement is still starting.
	LimitAccount string `json:"limit_account,omitempty"`
	// LimitResetEvidence is the reset phrase whose parse produced LimitResetAt
	// (#6765). It rides the same LiveLimitReached gate as the fields above: a
	// poll that re-reads an unchanged banner re-derives this phrase verbatim,
	// so the row's stored reset stays put instead of drifting on every tick —
	// including the first poll after a daemon restart. Empty when the stored
	// reset came from a path that observed no phrase.
	LimitResetEvidence string `json:"limit_reset_evidence,omitempty"`
	// LimitBannerPrefix and LimitBannerCount are the detector's anchor for the
	// banner the LiveLimitReached claim parked on (#6823) — the tail of the
	// pane bytes above the last match and the match count — durable since
	// #6959 so a restart's first same-pane re-read still proves the banner is
	// the recorded one. Prefix is bounded by limitWallPrefixPersistMax: the
	// position compare only consumes the bytes immediately above the banner.
	LimitBannerPrefix string `json:"limit_banner_prefix,omitempty"`
	LimitBannerCount  int    `json:"limit_banner_count,omitempty"`
	// LimitWallRuntimePID and LimitWallRuntimeStartID pin the live claim to
	// the concrete pane-root process the wall was sighted on (#6959 review)
	// — durable because the residue check must know after a restart whether
	// the process that displayed the claim's banner is still the one up: a
	// replaced runtime's matching sighting is a different emission, never
	// the recorded wall's re-read.
	LimitWallRuntimePID     int    `json:"limit_wall_runtime_pid,omitempty"`
	LimitWallRuntimeStartID uint64 `json:"limit_wall_runtime_start_id,omitempty"`
	// LimitWallRuntimeGen is the agent runtime generation the live wall claim
	// was sighted on — the pin that binds the claim when no concrete process
	// resolves (LimitWallRuntimePID 0), durable for the same reason the PID
	// pin is (#6972).
	LimitWallRuntimeGen uint64 `json:"limit_wall_runtime_gen,omitempty"`
	// LimitPromptSent is the live claim's send tombstone — the parked wall's
	// resume prompt already landed — so a re-park after a restart keeps the
	// scheduler's never-replay property (#6972).
	LimitPromptSent bool `json:"limit_prompt_sent,omitempty"`
	// AgentRuntimeGeneration is the row's durable runtime-replacement counter:
	// wall claims pin the generation that sighted them, so the counter must
	// survive the restart that would otherwise read every recorded claim as
	// a foreign-runtime emission (#6972). In-memory captures still restart
	// at zero — no goroutine survives — but the counter itself is evidence.
	AgentRuntimeGeneration uint64 `json:"agent_runtime_generation,omitempty"`
	// LastLimitWall is the durable "last wall" shadow — the claim the row
	// last parked on, kept in every liveness past ClearLimitReached (#6959).
	// It is what makes the stale-read and residue decisions identical across
	// a daemon restart: a restarted row recognizes the banner it parked on
	// rather than minting a new wall from a missing in-memory anchor.
	LastLimitWall *LimitWallClaimData `json:"last_limit_wall,omitempty"`
	// AccountLimitObservations retain quota walls after a successful identity
	// replacement clears the session's current limit liveness. Candidate
	// selection uses these per agent/account observations until a known reset
	// window expires; an unknown reset stays conservatively active.
	AccountLimitObservations []AccountLimitObservationData `json:"account_limit_observations,omitempty"`
	Height                   int                           `json:"height"`
	Width                    int                           `json:"width"`
	CreatedAt                time.Time                     `json:"created_at"`
	// UpdatedAt is the last session state mutation, preserved across saves and loads.
	UpdatedAt time.Time `json:"updated_at"`
	// ArchivedAt is when this session's archive committed — the durable anchor
	// `af sessions prune --older-than` measures from (#5136). It is a separate
	// field rather than UpdatedAt reused, because a record can keep mutating
	// after it is shelved (prune itself is one such mutation). omitempty +
	// additive: rows archived before this field existed carry no value and the
	// prune cutoff falls back to UpdatedAt, which only ever moves FORWARD —
	// never to a time before the real archive — so the fallback can only make a
	// legacy row look younger and therefore under-delete, never over-delete.
	ArchivedAt time.Time `json:"archived_at,omitzero"`
	// ArchiveNonce is the occupant nonce stamped into the archived worktree's registration leaf (#5189).
	ArchiveNonce string `json:"archive_nonce,omitempty"`
	// PrunedAt marks a prune tombstone: the worktree was deleted, the branch kept (#5189).
	PrunedAt time.Time `json:"pruned_at,omitzero"`
	// PruneIntent is the durable record written before prune's first irreversible step (#5189).
	PruneIntent *PruneIntentData `json:"prune_intent,omitempty"`
	Prompt      string           `json:"prompt,omitempty"`
	// PendingHandoffMission is a rendered takeover brief whose incoming runtime
	// has been established but whose delivery has not been durably confirmed.
	// Unlike Prompt, it is cleared only after the exact mission lands (or is
	// transferred to the usage-limit retry path). Automatic recovery also requires
	// the mission-scoped status below to prove that redelivery is safe.
	PendingHandoffMission string `json:"pending_handoff_mission,omitempty"`
	// HandoffDeliveryStatus belongs only to PendingHandoffMission. Missing
	// or ambiguous evidence fails closed; only not-delivered permits an automatic
	// retry because it proves this exact mission did not land.
	HandoffDeliveryStatus PromptDeliveryStatus `json:"pending_handoff_delivery_status,omitempty"`
	// HandoffOriginalStartupStateUnknown is a storage-only rollback fence. A
	// current reader removes it before interpreting the row; the previous release
	// ignores it and sees StartupStateUnknown, which prevents replaying an
	// ambiguous pending mission after a binary rollback.
	HandoffOriginalStartupStateUnknown *bool `json:"pending_handoff_original_startup_state_unknown,omitempty"`
	// PendingAccountSwap is the committed identity change whose replacement
	// runtime still needs the in-session notice and stored task delivered.
	PendingAccountSwap *AccountSwapData `json:"pending_account_swap,omitempty"`
	// OffBoxSwapInFlight is the durable record of an off-box account swap
	// whose request crossed before its verdict was reconciled (#7793): the
	// row fences admission while it exists, and the next daemon reconciles
	// it for the recorded id before anything is admitted. ForStorage
	// projects StartupStateUnknown over it so a previous release loads the
	// row inert and fenced rather than silently unfenced.
	OffBoxSwapInFlight *InFlightOffBoxSwapData `json:"off_box_swap_in_flight,omitempty"`

	Program string `json:"program"`
	// RuntimeProgram is the override-resolved base command of the last agent
	// runtime whose launch positively succeeded. Empty on records written before
	// this evidence existed; callers must treat absence as unknown, never infer it
	// from Program's requested label.
	RuntimeProgram string `json:"runtime_program,omitempty"`
	// RuntimePID and RuntimeStartID are the pane-root process identity captured
	// at the same boundary that recorded RuntimeProgram (#5066): the pair
	// proctree.SameIdentity treats as one process instance (PID plus the
	// kernel's start stamp, which defeats pid reuse). On reattach a matching
	// pair proves the pane is still the launch af made, so the claim survives a
	// daemon restart; a mismatch or an unanswerable probe retires it. Zero on
	// records predating the evidence.
	RuntimePID     int    `json:"runtime_pid,omitempty"`
	RuntimeStartID uint64 `json:"runtime_start_id,omitempty"`
	// RuntimeServer* record the tmux server the session's pane belonged to at
	// the last launch boundary (#7469): the socket the server answered on, the
	// server's process instance (pid + kernel start stamp, defeating pid
	// reuse), and the tmux session id. The vanished-session sweep attributes a
	// detached marked carrier to a server through its TMUX environment and
	// held ptys, and judges the attribution against this record — provably
	// another server is foreign, refused and named, never signalled. Zero on
	// records written before the evidence existed. Daemon-side identity, so
	// ForClients withholds it.
	RuntimeServerSocket    string `json:"runtime_server_socket,omitempty"`
	RuntimeServerPID       int    `json:"runtime_server_pid,omitempty"`
	RuntimeServerStartID   uint64 `json:"runtime_server_start_id,omitempty"`
	RuntimeServerSessionID string `json:"runtime_server_session_id,omitempty"`
	RuntimeServerPIDNS     string `json:"runtime_server_pidns,omitempty"`
	// CaptureRuntimePID/CaptureRuntimeStartID: the RuntimePID pair a reattach
	// probe could not answer about, kept for conversation capture alone and
	// re-verified before use (#7123; see keptCaptureEvidence). Additive: an
	// older binary ignores it, and dropping it leaves capture failing closed.
	// Daemon-side process identity, so ForClients withholds it.
	CaptureRuntimePID     int    `json:"capture_runtime_pid,omitempty"`
	CaptureRuntimeStartID uint64 `json:"capture_runtime_start_id,omitempty"`
	// Account is the credential account this session's provider panes use (#3051).
	// Persisted because the identity a session runs as must survive a daemon
	// restart and an archive/restore: a session that silently reverted to the
	// ambient account would spend the wrong quota while still displaying the
	// account it was created with.
	Account string `json:"account,omitempty"`
	// Host is the listed host the session was placed on (#5571 W6.3); additive.
	Host string `json:"host,omitempty"`
	// BranchUnpushed is true only for a branch af named at create and has not
	// seen pushed (#5972). It marks the exception rather than the proof so every
	// row an older af wrote — where a recorded branch could only have come from
	// a push — stays restorable: absent means "pushed", as it always did.
	BranchUnpushed bool `json:"branch_unpushed,omitempty"`
	// ArchivedWorkspace says where an archived off-box session's work lives
	// (#5571 W8.5): the preserved directory on its host, or the pushed branch.
	// Absent on every row archived before the field, and on live rows.
	ArchivedWorkspace *ArchivedWorkspaceData `json:"archived_workspace,omitempty"`
	// Move is a backend move in progress (#8656); absent on every other row.
	// move.Phase documents what an older af, which drops it, does with the row.
	Move *MoveRecord `json:"move,omitempty"`
	// AccountAutoSelected is true only when af's opt-in limit scheduler chose the
	// account. Missing/false preserves every pre-#3127 account as an explicit pin.
	AccountAutoSelected bool `json:"account_auto_selected,omitempty"`
	// AccountAgent is the agent namespace Account was selected in (#4430). It is
	// durable because program_overrides can later resolve Program's enum to a
	// different agent's command: re-deriving the namespace from that new command
	// would look the same label up in another agent's registry. Empty on records
	// older than the field — their selections could only have used the Program
	// enum's namespace, which is the reader-side fallback.
	AccountAgent string `json:"account_agent,omitempty"`
	// UserKilled is the kill-intent tombstone (#1108): persisted by
	// Manager.KillSession before teardown begins. Present only in the crash
	// window between tombstone write and record deletion — a surviving
	// tombstoned record means "finish this kill", never "restore this".
	UserKilled bool `json:"user_killed,omitempty"`
	// StartupStateUnknown retains a create that crossed the launch boundary but
	// whose runtime could not be confirmed. Unlike UserKilled, it does NOT commit
	// an automatic teardown: retrying the same uncertain binding could mistake a
	// differently stored tmux name for absence and delete a live workspace
	// (#2207). Additive + omitempty keeps older records unchanged.
	StartupStateUnknown bool      `json:"startup_state_unknown,omitempty"`
	TmuxName            string    `json:"tmux_name,omitempty"`
	Tabs                []TabData `json:"tabs,omitempty"`
	// PendingTabCleanup retains the tmux identity of tabs whose removal from Tabs
	// is already durable but whose teardown could not be confirmed (#2669). It is
	// the tab-scoped analogue of RuntimeCleanup, and it exists because CloseTab
	// commits the shrunken roster BEFORE killing tmux: without it, a kill-session
	// that times out (or answers while the session still exists) would drop the
	// closed tab's only tmux identity, leaking that process untracked forever and
	// letting a later same-named tab derive the same tmux name and collide with
	// the survivor. Entries are cleanup handles, never tabs — nothing renders or
	// respawns from them. Additive + omitempty on the TabData.ID rollforward
	// precedent: records written before this field simply have none.
	PendingTabCleanup []TabCleanupData `json:"pending_tab_cleanup,omitempty"`
	// PendingRemoteTabClose is PendingTabCleanup for off-box tabs: closes the
	// sandbox never confirmed (#5571, #5957). The roster row is gone, so this
	// record is the only handle on a command that may still be running there.
	PendingRemoteTabClose []RemoteTabCleanupData `json:"pending_remote_tab_close,omitempty"`
	// RebuildTeardownPending records that a recovery rebuilt this worktree at a
	// new identity while sessions bound to it still answered has-session, and
	// the teardown of those stale panes is unconfirmed. The next attempt cannot
	// re-derive a committed rebuild from os.Stat (the rebuilt directory
	// exists), so the obligation to remove the pre-rebuild panes — whose cwd is
	// the deleted inode — persists (#5370, #5371 review). Set at rebuild commit,
	// cleared only once every bound name and cleanup handle is confirmed gone.
	RebuildTeardownPending bool `json:"rebuild_teardown_pending,omitempty"`
	// RebuildTeardownOriginalStartupStateUnknown is a storage-only rollback
	// fence: a current reader removes it before interpreting the row, while the
	// previous release sees StartupStateUnknown and leaves the row undriven —
	// it would otherwise find the rebuilt worktree present, skip the rebuild,
	// reattach the deleted-inode pane, and mark it Running (#5370, #5371 review).
	RebuildTeardownOriginalStartupStateUnknown *bool `json:"rebuild_teardown_original_startup_state_unknown,omitempty"`
	// AgentConversation mirrors the Agent tab's provider conversation id for
	// API/CLI consumers. The per-tab source of truth is TabData.Conversation.
	AgentConversation *AgentConversationData `json:"agent_conversation,omitempty"`
	// RootRecreateContext was the re-created root's one-shot note (#2629,
	// removed with the root agent in #8247). It stays in the record type so an
	// older instances.json's `root_recreate_context` decodes somewhere explicit;
	// nothing derives or reads it.
	RootRecreateContext string `json:"root_recreate_context,omitempty"`
	// Attention is the agent's own request for the user (`af sessions
	// attention`). Persisted: a restart does not answer the question the agent
	// asked.
	Attention *Attention `json:"attention,omitempty"`
	// DialogHoldFlagged is the key of the held launch-dialog pane this session
	// was last flagged for (#7635). Daemon bookkeeping, persisted so a restart
	// keeps a dismissal; clients have no use for it. Additive + omitempty: a
	// record written before the field decodes to "not flagged".
	DialogHoldFlagged string          `json:"dialog_hold_flagged,omitempty"`
	Worktree          GitWorktreeData `json:"worktree"`
	// pr_info was removed; encoding/json ignores the extra key in old records.
	BackendType string `json:"backend_type,omitempty"`
	// TabKinds is the daemon's own answer, per tab kind, to "may this session gain
	// one of these" — Capabilities.RefuseTabKind projected onto the snapshot.
	//
	// It exists so a CLIENT never re-derives that rule. The web UI used to compute
	// it in TypeScript from BackendType, which agreed with the daemon only by
	// coincidence and would disagree the moment a refusal lifted (#3060). Projecting
	// the verdict means an affordance and the call behind it cannot drift: whatever
	// RefuseTabKind decides is what the UI offers, and a kind that becomes available
	// off-box (#3062, #3054) needs no client change at all.
	//
	// Each entry carries the daemon's OWN refusal text rather than a client-invented
	// one, because a user told "not supported" cannot tell a kind that could work
	// from one that genuinely cannot.
	// PendingTabs are rows restored from this record whose workspace did not
	// survive and which have not been drained onto the roster yet. They are a
	// SEPARATE field, not folded into Tabs, because Tabs has an ordering contract:
	// index 0 is the agent. A recovery that fails before Launch leaves Tabs empty,
	// so emitting a staged web tab there would put it in the agent's slot — clients
	// would render it as the unclosable agent, and daemon mutations would report it
	// missing because the row lives only in the staging area (#3062).
	PendingTabs []TabData          `json:"pending_tabs,omitempty"`
	TabKinds    []TabKindAllowance `json:"tab_kinds,omitempty"`
	// snapshotTabsProjected marks an archived snapshot whose visible Tabs roster
	// was synthesized from PendingTabs. The private storage copy lets ForStorage
	// restore the ordered durable roster exactly, so a UI projection can never put
	// a staged web row back into the agent's index-0 persistence contract.
	snapshotTabsProjected bool
	snapshotStorageTabs   []TabData
	// TabRosterMutable is Capabilities.TabManagement projected: whether this
	// session's tab ROSTER may be mutated (rename, reorder). It is a different
	// question from either creating a kind or closing a tab, and it has a different
	// answer — tabMutationTarget still gates on TabManagement — so a client that
	// reuses a create-or-close verdict for it offers controls the daemon refuses.
	// A POINTER so that false survives the wire. With a plain bool, omitempty
	// erased exactly the verdict that matters: a backend allowing a metadata-only
	// kind while keeping TabManagement false — the forward-compatibility case this
	// projection exists for (#3062) — serialized to nothing, and a client cannot
	// tell "the daemon said no" from "the daemon is too old to say", so it falls
	// back to the create verdict and offers a rename tabMutationTarget rejects.
	// nil therefore means only "not projected", and ForStorage sets it back to nil
	// so a derived verdict still never reaches instances.json.
	TabRosterMutable *bool `json:"tab_roster_mutable,omitempty"`
	// Placement is where the session runs (#5571 W6.4): derived on every snapshot
	// so each surface can show host, local-versus-off-box and workspace location.
	// ForStorage sets it back to nil, so a derived fact never reaches
	// instances.json.
	Placement *PlacementData `json:"placement,omitempty"`
	// TabManagement is Capabilities.TabManagement projected (#5953): whether this
	// session may gain shell and process tabs. For an off-box row the daemon lifts
	// it from the agent-server's advertisement, which a client's snapshot row
	// cannot read, so without the projection the TUI refuses new remote tabs.
	// A pointer so that false survives the wire; ForStorage clears it.
	TabManagement *bool `json:"tab_management,omitempty"`
	// RuntimeCleanupStateUnknown is the independent retention marker for a sandbox
	// teardown whose completion could not be determined. The next restore must
	// retry RuntimeCleanup before it can safely provision a replacement. It is not
	// a UserKilled tombstone: the session remains wanted after cleanup is settled.
	RuntimeCleanupStateUnknown bool `json:"runtime_cleanup_state_unknown,omitempty"`
	// RuntimeCleanup is written for a committed UserKilled tombstone or the
	// unknown-cleanup state above. It is the durable identity needed to resume
	// off-box teardown after a daemon restart; ordinary snapshots keep it nil and
	// stage the live handle in the private field below until ForStorage reaches a
	// retention boundary.
	RuntimeCleanup *RuntimeCleanupData `json:"runtime_cleanup,omitempty"`
	// OriginalRuntimeCleanupStateUnknown is a storage-only rollback fence for the
	// ordinary-sandbox RuntimeCleanup projection ForStorage writes so a binary
	// rolled back to the immediately preceding release does not load the row inert
	// and orphan its off-box runtime. That release's FromInstanceData only
	// restores a cleanup handle for a UserKilled tombstone or an unknown-cleanup
	// row, and its ForStorage clears RuntimeCleanup on the ordinary branch — so a
	// handle this release persists on an ordinary sandbox row would be erased on
	// the next checkpoint or staged as a nothing-owed kill. ForStorage therefore
	// publishes the handle on a row the previous release already treats as a
	// retention row (RuntimeCleanupStateUnknown=true), and carries the real false
	// here so a current reader restores it before interpreting the row. A previous
	// release ignores this additive field and keeps the projected value, which is
	// the safe direction: its FromInstanceData rebuilds the teardown and its
	// ForStorage default branch preserves the handle on reload. A current reader
	// removes it via RestoreRuntimeCleanupRollbackFence before any decision; the
	// private staging field below is never serialized.
	OriginalRuntimeCleanupStateUnknown *bool `json:"original_runtime_cleanup_state_unknown,omitempty"`
	runtimeCleanup                     *RuntimeCleanupData
	// KillNeedsOperator is the durable mark left when an interrupted kill's
	// cleanup refuses in a way that cannot complete without operator action
	// (#8265): the occupant at the recorded worktree path is not provably this
	// session's, or its cleanup handle cannot be rebuilt at all. Persisted like
	// the LostRestoreFailure durability class — the refusal is still true after
	// a restart, so the row keeps saying so until a successful finish deletes
	// the row or a transient-failure retry clears it. The daemon stops
	// auto-retrying a marked row; an explicit `af sessions kill` or a daemon
	// restart retries it once. `af doctor` lists marked rows.
	KillNeedsOperator *KillNeedsOperatorData `json:"kill_needs_operator,omitempty"`
	// KillPending is how a tombstoned row's kill is going (#8381): its age, the
	// failed attempts, the last cause, and the way out once retrying looks
	// hopeless. Present exactly while UserKilled is set, and persisted with it.
	KillPending *KillPendingData `json:"kill_pending,omitempty"`
	// KilledWithoutLiveRuntime is the inert-at-kill admission marker for a
	// sandbox kill tombstone (docker/ssh/hook/remote) whose commit found no live
	// off-box runtime to reap: the kill ran against an inert rebuild (nil
	// runtimeTeardown), so the tombstone carries no RuntimeCleanup handle on
	// purpose — "nothing on-box to reap", the sandbox analog of the local
	// branch's worktreeReaped admission (#2691).
	//
	// A current-binary inert-at-kill tombstone and a legacy pre-#2265 tombstone
	// are indistinguishable on disk without this marker: both persist a nil
	// RuntimeCleanup, and the load path could not tell "the kill owed nothing"
	// from "the binary could not store the handle it owed". The distinction is
	// therefore WRITTEN at commit time — toInstanceDataLocked sets the private
	// marker below when a sandbox backend owes no teardown — and READ at load
	// time by FromInstanceData, which admits the marker the way worktreeReaped
	// does and lets the pending record delete proceed instead of installing a
	// permanent fail-closed teardown no retry, re-kill, or restart can clear.
	//
	// Additive + omitempty + rollforward on the same precedent as UserKilled: a
	// record written before this field simply has no marker and fails closed,
	// which is the safe legacy direction (a wedge an older binary already
	// cannot unwedge). Published only for UserKilled tombstones by ForStorage,
	// so it never reaches an ordinary snapshot or disk row.
	KilledWithoutLiveRuntime bool `json:"killed_without_live_runtime,omitempty"`
	killedWithoutLiveRuntime *bool
	// archivePushCompleted is process-local evidence that the push belonging to
	// the CURRENT OpArchiving generation returned successfully. Branch cannot be
	// that evidence: restore deliberately preserves the previous archive branch.
	archivePushCompleted bool
	// ArchiveWarning is the bounded live projection of an incomplete archive. It
	// may ride snapshots and lifecycle events; the full report is storage-only so
	// a large unreadable tree cannot turn every status response into megabytes.
	ArchiveWarning string `json:"archive_warning,omitempty"`
	// CallbackUnavailable is the reason this session has no af callback (#5571
	// W3.1) — the mint refusal recorded when its sandbox provisioned without one,
	// or the in-sandbox agent-server's undelivered-credential notice. Persisted
	// like the LostRestoreFailure durability class: it survives restarts so the
	// surfaces never silently drop the explanation, and it is additive +
	// omitempty so older binaries read and rewrite the row untouched.
	CallbackUnavailable string `json:"callback_unavailable,omitempty"`
	// AgentConfigSkipped is one "agent:file: <reason>" entry per declared
	// sandbox_agent_config file the account-scope placement refused (#6337,
	// #5571 W7.7) — recorded at provision and refreshed by every reprovision and
	// account swap that stages a scope. Persisted in the same durability class
	// as CallbackUnavailable: the skip is still true after a restart, so the
	// row must keep saying so until positive evidence (a placement that copies
	// everything) clears it. Additive + omitempty for the same reason.
	AgentConfigSkipped []string `json:"agent_config_skipped,omitempty"`
	// SetupHookFailed records why this session's daemon-side setup_commands
	// hook failed (#6667): entry, exit status or timeout, retained output log.
	// Persisted in the same durability class as CallbackUnavailable — the
	// failure is still true after a restart, so the row keeps saying so until
	// a later provision replaces the note. Additive + omitempty.
	SetupHookFailed string `json:"setup_hook_failed,omitempty"`
	// ContinuedOriginBranch is true when create made the session branch from
	// an existing origin/<branch> holding work origin's default branch does
	// not contain, instead of from the default branch (#5571 W8.7). It is set
	// once at create, so the create output and `af sessions get` can say the
	// session continues work already on origin. Additive + omitempty.
	ContinuedOriginBranch bool `json:"continued_origin_branch,omitempty"`
	// SetupRunning projects an off-box session's in-sandbox
	// post_worktree_commands while they run (#5571 W2.6): since when, and the
	// running entry's last output lines. Projection-only like Unreachable:
	// ForStorage scrubs it, and a restarted daemon follows no run.
	SetupRunning *SetupRunningData `json:"setup_running,omitempty"`
	// AccountRefresh is the daemon credential broker's verdict on the
	// session's synced claude or codex account when it needs attention
	// (#8340) — "refresh failed: …", "login required: …" or "refresh
	// unsupported: …" — and empty while the account refreshes cleanly, or the
	// session is not an off-box scope of a rotating account. Projection-only
	// like Parent: derived by the broker loop every minute and scrubbed by
	// ForStorage, so a verdict the account has since recovered from can never
	// persist and read back as current. Additive + omitempty.
	AccountRefresh string `json:"account_refresh,omitempty"`
	// RemoteEnv is the name+source record of the operator env variables this
	// session's provision injected (#8236) — `af sessions get` and `af doctor`
	// show exactly this: a name and whether its value came from the daemon's
	// environment or the env file. The Entry type has no value field at all,
	// so persisting and serializing it can never leak a value. Refreshed by
	// every reprovision like AgentConfigSkipped.
	RemoteEnv []remoteenv.Entry `json:"remote_env,omitempty"`
	// ArchiveReport makes a deliberately incomplete archive discoverable across
	// daemon restarts and at restore time. It lives beside the session record,
	// never inside the copied tree where a user path could collide with it. Live
	// projections stage only the source below until ForStorage requests a clone.
	ArchiveReport *git.ArchiveReport `json:"archive_report,omitempty"`
	// archiveReportSource stages the live worktree, not its unbounded report.
	// ForStorage asks it for one atomic path/recovery/report snapshot only when a
	// durable write is actually requested; ordinary JSON projections ignore it.
	archiveReportSource  *git.GitWorktree
	archiveReportPending bool
}

// IsRemoteHook reports whether this serialized record is a remote hook session,
// reading the persisted BackendType discriminator. It centralizes the raw-data
// remote check (#1592 Phase 1 PR3) so daemon logic that iterates []InstanceData
// — where no backend is reconstructed and Capabilities() is unavailable — never
// hard-codes the "remote" magic string. The load-time factory
// (NewInstanceFromData) remains the one place that maps the discriminator to a
// concrete backend.
func (d InstanceData) IsRemoteHook() bool {
	return d.BackendType == "remote"
}

// UsesLocalTmux reports whether this persisted row belongs to the in-process
// local backend and therefore claims a repo-scoped tmux name. Empty is the
// pre-backend-discriminator legacy encoding and also means local. Keeping this
// decoding beside BackendType prevents daemon admission from growing its own
// backend-name list.
func (d InstanceData) UsesLocalTmux() bool {
	return d.BackendType == "" || d.BackendType == "local"
}

// ForClientRead converts a storage row into the same bounded shape emitted by a
// live daemon snapshot. Disk fallback callers must not expose the complete
// report or the compatibility-only ownership flags merely because the daemon is
// unavailable.
//
// It replays FromInstanceData's full fence-restoration order — archive, then
// relocation recovery, then handoff and account-swap — so the rollback-safe
// ownership projection ForStorage writes for any row carrying an unresolved
// worktree relocation recovery cannot survive into the disk-fallback client
// view. A recovery row whose safety metadata is missing or undecodable is
// corrupt; ForClientRead cannot drop the row, so it leaves the ForStorage
// projection in place and the row reads as the conservative unknown-ownership
// verdict rather than fabricating confidence — the same fail-closed direction
// every other reader takes (the loader refuses such a row outright).
func (d InstanceData) ForClientRead() InstanceData {
	d = d.RestoreArchiveRollbackFence()
	// Mirror FromInstanceData's fence order so a disk-fallback client does not
	// see the projected RuntimeCleanupStateUnknown a previous release needs.
	d = d.RestoreRuntimeCleanupRollbackFence()
	restored, err := d.RestoreRelocationRecoveryOriginals()
	if err == nil {
		d = restored
	}
	// Reverse projection order — see FromInstanceData: the rebuild-teardown
	// projector runs last of the pending projections in ForStorage (after
	// relocation), so its restore runs here, ahead of the handoff and
	// account-swap restores.
	d = d.RestoreRebuildTeardownRollbackFence()
	d = d.RestoreHandoffRollbackFence()
	d = d.RestoreAccountSwapRollbackFence()
	d = d.RestoreOffBoxSwapInFlightRollbackFence()
	d = d.restoreMissingHandoffMissionEvidence()
	d = d.restoreMissingAccountSwapMissionEvidence()
	// ForStorage persists RuntimeCleanup on ordinary sandbox rows so a daemon
	// restart can rebuild the off-box teardown handle, but that handle is
	// operator-private (a container id, an ssh host/identity-file path, a hook
	// delete command). The live-daemon snapshot never publishes it — ToInstanceData
	// stages it only in the private field ForStorage consumes — so a disk-fallback
	// client reading instances.json directly must not either: scrub it here so the
	// daemonless `sessions list`/`get` path exposes the same shape the live path
	// does, not the cleanup identity an ordinary row now carries on disk.
	d.RuntimeCleanup = nil
	if d.ArchiveReport != nil && !d.ArchiveReport.Empty() {
		d.ArchiveWarning = d.ArchiveReport.Warning(archiveWarningOperation(livenessFromData(d)))
	}
	d.ArchiveReport = nil
	d.archiveReportSource = nil
	d.archiveReportPending = false
	// The daemon-only limit-wall machinery rides on the same record: the banner
	// anchor is raw pane text and the runtime pins/shadow/tombstone exist solely
	// for the daemon's own matching. A daemonless `sessions list`/`get --json`
	// must emit the same shape the live RPC path does (#6972 item 5).
	return d.ForClients()
}
