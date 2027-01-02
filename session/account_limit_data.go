package session

import "time"

// AccountSwapData is the durable identity boundary for an automatic swap.
// From may be empty for the ambient identity; the pointer's presence, rather
// than either string, is the recovery obligation.
type AccountSwapData struct {
	Manual  bool   `json:"manual,omitempty"`
	Mission string `json:"mission,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to"`
	// AccountAgent is the agent namespace the To account was selected in — the
	// credential-boundary agent of the command frozen at commit (#4430 review).
	// It must be durable because the post-commit recovery otherwise re-derives
	// the namespace from CURRENT configuration: a program_overrides flip plus a
	// daemon restart would resolve the same account name in a different
	// registry, and even ResolvedPaneProgram cannot arbitrate that — the attach
	// path rewrites the tmux program metadata from current config before any
	// retry reads it. Empty on automatic swaps (their namespace is the session's
	// agent) and on records written before the field existed, where recovery
	// falls back to the old derivation.
	AccountAgent string `json:"account_agent,omitempty"`
	// CrossAgent is the frozen admission verdict on whether the swap changes
	// the agent — pinned at commit beside AccountAgent and Program so the
	// recorded mission's RE-render (a /clear re-mint, a carry demotion)
	// threads the same #4778 CrossAgent the daemon's commit-time build does
	// rather than re-deriving it post-commit from CurrentAgentName(). At
	// refresh time the live identity may already answer the INCOMING runtime
	// the checkpoint installed (a committed codex->claude swap that re-plans
	// its committed Claude conversation after a /clear has the new agent
	// bound) or be empty after teardown, so a re-derivation either collapses
	// From == To onto Render's same-agent branch — and lies a carry was
	// attempted across the agent boundary (agent-handoff D2) — or falls off
	// the same-agent gate (From == ""). It is a pointer because the field's
	// PRESENCE is the verdict's provenance (#7632 review R1): a recorded
	// false — the same-agent commit whose account namespace drifted off the
	// outgoing agent — must read as a recorded verdict, which a
	// bool+omitempty pair cannot tell from a record older than the field.
	// Nil only on records written before the field existed: refresh derives
	// their branch from the recovered From vs AccountAgent comparison
	// ManualAccountSwapProgram ran at commit — which agrees with admission's
	// HandoffTargetIsCurrent refusal for every record the field could have
	// been written for — and never lets one narrate a carry attempt.
	CrossAgent *bool `json:"cross_agent,omitempty"`
	// Program is the incoming launch command frozen at commit — the resolved
	// base before conversation injection. A committed cross-agent swap can be
	// recovered after the identity checkpoint but before the replacement
	// starts, when pane and runtime evidence still describe the OUTGOING
	// agent: without this record the retry would freeze the predecessor's
	// command, and the drift check would then refuse it against the committed
	// AccountAgent namespace on every attempt, stranding the session (#4430
	// review round 7). Empty on records written before the field existed —
	// recovery then falls back to the runtime/pane chain, guarded by
	// AccountAgent so a predecessor's evidence is never mistaken for the
	// committed incoming command.
	Program string `json:"program,omitempty"`
	// ConversationID is a freshly injected Claude id the replacement starts
	// with. It never names a carried conversation: restart recovery re-injects
	// it with --session-id while no transcript in the target account's store
	// holds it, which would fork a carried one. Once Claude has filed it there,
	// recovery resumes it instead, or, when a newer conversation shows the user
	// moved on, starts fresh and records that id here in its place (#7214).
	ConversationID string `json:"conversation_id,omitempty"`
	// CarriedConversationID is the outgoing conversation a same-agent swap
	// copied into the incoming account and resumes (#4367). The checkpoint
	// records it only after the copy landed, and a restart re-plans a resume
	// plus an idempotent re-copy from it. At most one of it and ConversationID
	// is set.
	CarriedConversationID string `json:"carried_conversation_id,omitempty"`
	// CarrySourceAccount is the account whose home held the carried
	// conversation. Empty beside a carried id means the ambient identity.
	CarrySourceAccount string `json:"carry_source_account,omitempty"`
	// CarryFallback says why a same-agent swap that should have carried its
	// conversation starts a fresh one instead; the replacement's notice
	// repeats it.
	CarryFallback string `json:"carry_fallback,omitempty"`
	// CarriedLaunchStarted records that a replacement was launched to resume
	// the carried conversation. A committed carry whose replacement then has
	// to be launched again gives up on the resume rather than retrying it
	// forever: the new account may be unable to run it.
	CarriedLaunchStarted bool `json:"carried_launch_started,omitempty"`
	// RequireCarry marks a swap made under require_carry (#6776) and records
	// the identity and conversation it left. Every path after the checkpoint
	// that would start the replacement on a fresh conversation — a copy that
	// can no longer land, a carried launch that died — returns the session to
	// this origin instead (RevertRequiredCarry). Durable, so a daemon restart
	// honours it. Nil on every other swap and on records older than the
	// field, which keep the stated fresh start.
	RequireCarry *AccountSwapOrigin `json:"require_carry,omitempty"`
	// LaunchedConversationID binds the replacement's started-panes proof to
	// the id the panes started on: markAccountSwapReplacementPanesStarted
	// stamps ConversationID there when they spawn (CarriedConversationID for
	// a carried swap). It proves the launch ran, never that Claude took an
	// entry on id — a pane that died before its first prompt filed nothing —
	// so a committed re-launch's blind store verdict may resume id only when
	// MissionDeliveryStatus also proves a prompt landed on it
	// (committedConversationFiled, #7602 review). A committed id reminted
	// after the launch carries no such proof. Empty on records written
	// before the field; those keep the as-before start on the id.
	LaunchedConversationID  string               `json:"launched_conversation_id,omitempty"`
	ReplacementPanesStarted bool                 `json:"replacement_panes_started,omitempty"`
	MissionDeliveryStatus   PromptDeliveryStatus `json:"mission_delivery_status,omitempty"`
	// ResumeUnverifiedReason says why a committed re-launch resumed its id
	// without the store listing's proof (committedConversationFiled): the
	// transcript store could not be listed, so the resume is unverified. It
	// is the pending record's own channel (#7602 review): never
	// CarryFallback, whose readers render it as a carry failure — a fresh
	// conversation — where a resume keeps the earlier turns.
	ResumeUnverifiedReason string `json:"resume_unverified_reason,omitempty"`
	// MissionDeliveryAttemptAt is the send-attempt instant that produced
	// MissionDeliveryStatus — the durable boundary the daemon's re-verification
	// watch binds pane turn evidence to, so a turn the agent began after the
	// send can retire an ambiguous notice verdict without an operator
	// attestation (#6767). Zero beside an ambiguous verdict means the evidence
	// predates this field and cannot be re-verified; the operator exits still
	// apply.
	MissionDeliveryAttemptAt time.Time `json:"mission_delivery_attempt_at,omitempty"`
	// RecoveryFailures counts the committed swap's retries that started from a
	// recorded death and failed with the runtime still gone (#8498). Durable
	// so a daemon restart cannot grant a fresh budget: at the daemon's budget
	// the swap fails terminally instead of sitting Lost with nothing retrying.
	RecoveryFailures int `json:"recovery_failures,omitempty"`
	// ReplacementStartedAt is when the replacement's panes first started
	// (#8999): the clock the daemon's undelivered-handoff notice runs from.
	// Zero on records written before the field existed; the daemon stamps
	// the first time it looks at one.
	ReplacementStartedAt time.Time `json:"replacement_started_at,omitzero"`
	// UndeliveredNoticeRaised records that the daemon raised its one notice
	// for this swap's undelivered message (#8999). It lives on the swap
	// record, so it is durable across a restart and goes away with the swap:
	// a dismissed notice is never raised again for the same swap.
	UndeliveredNoticeRaised bool `json:"undelivered_notice_raised,omitempty"`
	// OriginalStartupStateUnknown preserves the real lifecycle value while
	// ForStorage projects a pending replacement through the startup-unknown
	// fence understood by the immediately previous release. A current reader
	// restores the value and clears this compatibility-only marker.
	OriginalStartupStateUnknown *bool `json:"original_startup_state_unknown,omitempty"`
}

// AccountLimitObservationData is durable evidence that one named identity hit
// a provider quota wall. Agent is part of the key because equal account labels
// name unrelated credential stores for different providers.
type AccountLimitObservationData struct {
	Agent   string    `json:"agent"`
	Account string    `json:"account"`
	ResetAt time.Time `json:"reset_at,omitzero"`
	// Evidence is the reset phrase whose parse produced ResetAt — the wall
	// claim's durable identity (#6959). A time-only or relative phrase
	// resolves against the READING clock, so a stale banner re-parsed on
	// every retry mints a later instant each time; the phrase is what proves
	// a sighting is that same wall's re-read and not a new claim, and the
	// first parse — the one nearest the wall the provider printed — stays.
	// Empty on rows written before the field existed and on walls whose
	// sighting carried no parseable phrase.
	Evidence string `json:"evidence,omitempty"`
	// ObservedAt is the instant af first observed THIS wall fact — or last
	// observed it as a new wall event, after the session left its parked
	// state. Re-seeing the unchanged banner still displayed advances nothing
	// (#6802 review). It is the fact's own event time, which is what a
	// retraction is ordered against; ResetAt is the provider's claimed
	// boundary and can be far from when the banner appeared (a lagging banner
	// may claim a reset already past), so it cannot stand in for the
	// sighting. Zero on rows written before the field existed — or dropped by
	// an older binary's rewrite — and a sighting-less observation orders
	// against no retraction at all: see AccountLimitObservationRetracted.
	ObservedAt time.Time `json:"observed_at,omitzero"`
}

// AccountLimitRetractionData is durable positive proof that an account was
// serving traffic at ProvenAt — the record timestamp of a usage reading the
// account's own store shows below the wall (#4404, epic #6776). It never
// rewrites the observation: both facts are kept, and admission decides which
// is newer by the time each happened. That ordering is what makes a
// retraction safe against a fresh wall — the wall's own ObservedAt outranks
// an older proof — and it is why a retraction is written only on positive
// proof, never on absence of evidence, a timeout, an unknown reading, or a
// busy pane (#6802 review: pane frames are not accepted-request evidence).
type AccountLimitRetractionData struct {
	Agent   string `json:"agent"`
	Account string `json:"account"`
	// ProvenAt is the usage record's own timestamp: ordering runs on when the
	// provider made the claim, never on when af happened to read it. A
	// reading recorded before the wall's last sighting is the older fact and
	// retracts nothing.
	ProvenAt time.Time `json:"proven_at"`
}

// AccountLimitObservationRetracted reports whether the retraction defeats the
// observation: the newer fact wins by when it happened, never by write order.
// The proof must postdate every time the observation claims:
//   - ObservedAt — a wall sighted after the proof lands is the newer fact and
//     survives;
//   - ResetAt — a wall whose claimed reset is still in the future at proof
//     time survives, because the proof did not happen "after the wall's
//     reset" (#4404's condition); and a reset claimed in the past at sighting
//     time is still ordered, since a wall observed after the proof may be
//     reporting a window that lags.
//
// An observation with no recorded sighting time orders against NOTHING and
// can never lose to a retraction: a row that lost ObservedAt to an older
// binary's rewrite could have been sighted after the proof, and there is no
// way to order them — the untimed wall stands until it expires or a fresher
// sighting stamps it. A zero ProvenAt defeats nothing either: a retraction
// with no event time orders against nothing.
func AccountLimitObservationRetracted(observation AccountLimitObservationData, retraction AccountLimitRetractionData) bool {
	if retraction.ProvenAt.IsZero() {
		return false
	}
	if observation.Agent != retraction.Agent || observation.Account != retraction.Account {
		return false
	}
	if observation.ObservedAt.IsZero() {
		return false
	}
	if !retraction.ProvenAt.After(observation.ObservedAt) {
		return false
	}
	if !observation.ResetAt.IsZero() && !retraction.ProvenAt.After(observation.ResetAt) {
		return false
	}
	return true
}

// LimitWallClaimData is the durable shape of the "last wall" shadow — the
// claim the row last parked on, kept past ClearLimitReached so a re-read of
// the unchanged banner is recognized as the same observation (#6959). In
// memory it lives only for the process's life; serializing it is what keeps
// the stale-read and residue decisions identical across a daemon restart: a
// restarted row must recognize the banner it parked on rather than treating
// the missing in-memory anchor as evidence of a new one. Unlike the
// LiveLimitReached-gated claim fields it is written in every liveness —
// a cleared row's shadow is exactly what the residue check needs.
type LimitWallClaimData struct {
	Agent   string    `json:"agent,omitempty"`
	Account string    `json:"account,omitempty"`
	ResetAt time.Time `json:"reset_at,omitzero"`
	// Evidence is the reset phrase whose parse produced ResetAt — the same
	// provider free text as LimitResetEvidence, and the durable identity a
	// record with no banner anchor still recognizes its wall by.
	Evidence string `json:"evidence,omitempty"`
	// BannerPrefix is the tail of the pane bytes that sat immediately above
	// the last banner match — bounded by limitWallPrefixPersistMax, not the
	// full capture the in-memory sighting carried.
	BannerPrefix string `json:"banner_prefix,omitempty"`
	BannerCount  int    `json:"banner_count,omitempty"`
	// RuntimePID and RuntimeStartID pin the claim to the concrete pane-root
	// process the wall was sighted on — the same launch evidence the row's
	// RuntimePID/RuntimeStartID carry for the launch itself. A residue check
	// judged against a claim from a replaced process must fail: the pane it
	// describes is gone, so a matching sighting is a different emission.
	RuntimePID     int    `json:"runtime_pid,omitempty"`
	RuntimeStartID uint64 `json:"runtime_start_id,omitempty"`
	// RuntimeGen pins the claim to the agent runtime generation that sighted
	// it — the binding that still holds when no concrete process resolves
	// (RuntimePID 0). A residue or stale-read check judged across a
	// replacement must fail (#6972).
	RuntimeGen uint64 `json:"runtime_gen,omitempty"`
	// PromptSent is the tombstone ClearLimitReachedSent writes: this wall's
	// resume prompt already landed. A re-park borrowing the claim keeps it so
	// the scheduler never re-sends for a wall the row already answered (#6972).
	PromptSent bool `json:"prompt_sent,omitempty"`
	// Retired marks the claim as a wall the row genuinely moved past — a
	// send-landed, manual, or swap-commit clear — versus the standing-claim
	// mirror every park writes. A churned row serializes no live claim
	// fields, so the distinction must ride on the shadow itself: after a
	// restart, Retired is what keeps an unsent wall's mirror from reading as
	// residue (#6972). It is a pointer because the bit's PRESENCE is itself
	// evidence: a shadow serialized before the field existed (v1.0.347)
	// carries nil, and the restore verdict for an unrecorded retirement is
	// the writer's own — retired — rather than the false a plain bool would
	// mint (#6972, Codex upgrade path).
	Retired *bool `json:"retired,omitempty"`
	// ParkedAt is when the row parked on this wall (#8880): the reading clock
	// a phrase first legible while parked resolves against. Absent on records
	// written before it; readers then fall back to the account observation.
	ParkedAt time.Time `json:"parked_at,omitzero"`
}

// IsZero reports whether the claim carries no recorded wall fact — the
// serialize side omits the shadow pointer for one rather than writing an
// empty object onto every row.
func (d LimitWallClaimData) IsZero() bool {
	return d == LimitWallClaimData{}
}
