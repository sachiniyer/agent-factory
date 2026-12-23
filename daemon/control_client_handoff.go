package daemon

import (
	"errors"
	"fmt"
	"strings"
)

// ErrAccountHandoffUnsupported is returned before a handoff mutation is sent
// when the responding daemon does not affirm the account-aware protocol. The
// daemon, not the client, owns admission against live account-pin state; an
// older daemon cannot safely make that decision and must not receive the call.
var ErrAccountHandoffUnsupported = errors.New("daemon does not serve the version-bound account-aware handoff endpoint (likely an older daemon — upgrade it); the handoff was not sent")

// ResumeFromLimit asks the daemon to retry a session parked at a usage-limit
// wall. The TUI and web reach the identical controlServer handler over HTTP;
// this wrapper gives the CLI its existing gob-control-socket transport without
// duplicating the recovery action. The response is returned with the error so
// a caller can still read its conversation outcome (#6768) — including on the
// not-performed and committed paths, where the envelope still answers it.
func ResumeFromLimit(req ResumeFromLimitRequest) (ResumeFromLimitResponse, error) {
	var resp ResumeFromLimitResponse
	if err := callDaemon("ResumeFromLimit", req, &resp); err != nil {
		return resp, err
	}
	if !resp.OK {
		return resp, fmt.Errorf("resume was not performed: %s", resp.Reason)
	}
	return resp, nil
}

// ConfirmHandoffDelivery asks the daemon to retire a pending handoff mission
// on the operator's attestation that it already landed (#4429) — the "mark
// delivered" exit for a sent-unverified or could-not-confirm verdict. A
// pre-verb daemon cannot serve the method; isRPCMethodMissing surfaces that as
// a clean refusal rather than a silent retry.
func ConfirmHandoffDelivery(req ConfirmHandoffDeliveryRequest) (ConfirmHandoffDeliveryResponse, error) {
	var resp ConfirmHandoffDeliveryResponse
	err := callDaemon("ConfirmHandoffDelivery", req, &resp)
	if isRPCMethodMissing(err) {
		return resp, fmt.Errorf("this daemon does not support confirming a handoff delivery (upgrade the daemon), so the pending mission was left untouched")
	}
	if err != nil {
		return resp, err
	}
	if !resp.OK {
		return resp, fmt.Errorf("delivery was not confirmed: %s", resp.Reason)
	}
	return resp, nil
}

// SetConversation asks the daemon to validate and record a provider
// conversation id on a session's Agent tab (#6769) — the repair for a Codex
// conversation af never captured or recorded stale. The daemon refuses unless
// the session's own rollout store proves the id belongs to it, so a pre-verb
// daemon gets the same loud method-missing refusal rather than a silent write.
func SetConversation(req SetConversationRequest) error {
	var resp SetConversationResponse
	err := callDaemon("SetConversation", req, &resp)
	if isRPCMethodMissing(err) {
		return fmt.Errorf("this daemon does not support set-conversation (upgrade the daemon), so the session's recorded conversation was left untouched")
	}
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("the conversation was not recorded: %s", resp.Reason)
	}
	return nil
}

// ErrBackendMoveUnsupported is the refusal of a daemon that predates backend
// moves (#8656): it does not serve BackendMoveHandoffMethod, so nothing ran.
var ErrBackendMoveUnsupported = errors.New("this daemon predates moving a session between backends: upgrade af and restart the daemon (af daemon restart), then retry; nothing was changed")

// CheckSessionMove asks the daemon whether a session can move to req.Backend
// now, moving nothing (#8656).
func CheckSessionMove(req HandoffSessionRequest) (CheckSessionMoveResponse, error) {
	var resp CheckSessionMoveResponse
	err := callDaemon(CheckSessionMoveMethod, req, &resp)
	if isRPCMethodMissing(err) {
		return CheckSessionMoveResponse{}, ErrBackendMoveUnsupported
	}
	return resp, err
}

// HandoffSession asks the daemon to continue a session under a different agent,
// in place (#2013): swap the agent program, keep the worktree and branch, and
// deliver a mission brief to the incoming agent.
func HandoffSession(req HandoffSessionRequest) (HandoffSessionResponse, error) {
	var resp HandoffSessionResponse
	if strings.TrimSpace(req.Backend) != "" {
		err := callDaemon(BackendMoveHandoffMethod, req, &resp)
		if isRPCMethodMissing(err) {
			return HandoffSessionResponse{}, ErrBackendMoveUnsupported
		}
		return resp, err
	}
	err := callDaemon(AccountAwareHandoffMethod, req, &resp)
	if isRPCMethodMissing(err) {
		return HandoffSessionResponse{}, ErrAccountHandoffUnsupported
	}
	if err != nil && !isMutationCommitted(err) {
		return HandoffSessionResponse{}, err
	}
	requestedAccount := strings.TrimSpace(req.Account)
	// A response that names no swap (To empty) is the daemon asserting nothing:
	// the off-box indeterminate arm, whose host state is unknown, answers so
	// with its own committed warning. The missing account echo is not an older
	// daemon there, and saying so would contradict that warning (#8768).
	if requestedAccount != "" && resp.To != "" && resp.ToAccount != requestedAccount {
		mismatch := &rpcMutationCommittedError{err: fmt.Errorf("daemon did not honor the requested account %q (likely an older daemon — upgrade it); the runtime was already restarted, but the resulting credential identity is unknown because the source account label may have carried across agent namespaces", requestedAccount)}
		return resp, errors.Join(err, mismatch)
	}
	return resp, err
}

// HandoffStatus reads the daemon host's auto-handoff rails state (#6776
// slice 5) — the durable halt/backoff/move records plus whether the engine
// is engaged, served so `af accounts handoff status` on any transport paints
// the same answer.
func HandoffStatus(req HandoffStatusRequest) (HandoffStatusResponse, error) {
	var resp HandoffStatusResponse
	if err := callDaemon("HandoffStatus", req, &resp); err != nil {
		return HandoffStatusResponse{}, err
	}
	return resp, nil
}

// HandoffReset clears one named auto-handoff rail record through the daemon
// (#6776 slice 5). It is a single RPC — the uncertain-outcome rule is the
// caller's to honor: a client that never got an answer must not blindly
// retry a mutation it cannot prove failed.
func HandoffReset(req HandoffResetRequest) (HandoffResetResponse, error) {
	var resp HandoffResetResponse
	if err := callDaemon("HandoffReset", req, &resp); err != nil {
		return HandoffResetResponse{}, err
	}
	return resp, nil
}
