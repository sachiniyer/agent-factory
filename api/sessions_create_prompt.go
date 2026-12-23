package api

import (
	"encoding/json"
	"fmt"

	"github.com/sachiniyer/agent-factory/session"
)

// continuedOriginBranchNote is the create's notice that the session continues
// an existing origin branch rather than starting from the default branch.
func continuedOriginBranchNote(branch string) string {
	return fmt.Sprintf("Note: branch %q already exists on origin with work its default branch does not contain; "+
		"this session continues that work rather than starting from the default branch.", branch)
}

// reportCreatedSession keeps creation and prompt observation distinct. The
// sender already records its verdict on the returned row, but its error-only
// startup wrapper accepts unverified sends. A created runtime is not evidence
// that --prompt started work (#4200). Never retry an ambiguous submission here.
func reportCreatedSession(data *session.InstanceData, prompt string) error {
	// A new session with an old name could otherwise start from old work
	// without anyone noticing (#5571 W8.7). The JSON row carries the same fact
	// as continued_origin_branch.
	if data.ContinuedOriginBranch && !envelopeOutput {
		fmt.Fprintln(warnWriter, continuedOriginBranchNote(data.Branch))
	}
	if prompt == "" || data.Liveness == session.LiveLimitReached || data.LastPromptDeliveryStatus == session.PromptDelivered {
		return jsonOut(data)
	}
	status := data.LastPromptDeliveryStatus
	if !status.Valid() {
		status = session.PromptCouldNotConfirm
	}
	warning := fmt.Sprintf("Session %q was created, but initial prompt submission is unconfirmed (delivery status: %s). Inspect its pane before retrying; the prompt may already have run or may still be in the composer. Do not recreate the session.", data.Title, status)
	if status == session.PromptNotDelivered {
		warning = fmt.Sprintf("Session %q was created, but its initial prompt was observed not fully delivered. Inspect its pane before retrying; Enter was sent best-effort. Do not recreate the session.", data.Title)
	}
	// Preserve InstanceData's public JSON projection (including named states),
	// and its exact numbers, while adding the warning to the existing flat row.
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	warningJSON, err := json.Marshal(warning)
	if err != nil {
		return err
	}
	result, err := session.AppendJSONMember(raw, "warning", warningJSON)
	if err != nil {
		return err
	}
	if !envelopeOutput {
		fmt.Fprintln(warnWriter, "Warning: "+warning)
	}
	return jsonOut(json.RawMessage(result))
}
