package daemon

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/session"
)

// KillSessionKept is KillSession that also reports the branch the kill left in
// place in the repo (#6233), kept on the committed path too, where KillSession
// drops the response payload.
func KillSessionKept(req KillSessionRequest) (session.KeptBranch, error) {
	var resp KillSessionResponse
	err := callDaemon("KillSession", req, &resp)
	if err != nil && !isMutationCommitted(err) {
		return session.KeptBranch{}, err // clean failure → caller hard-fails
	}
	return resp.KeptBranch, err // success (nil) OR committed path → caller classifies via IsMutationCommitted
}

// KillSessionForget is the local-socket half of `kill --forget-record`
// (#8265): the response's left-in-place report — workspace, occupant, note —
// kept on the committed path too.
//
// It is a DISTINCT method, not a flag on KillSession: the method name is the
// capability check. A daemon that predates the verb answers
// method-not-found — definitive proof it would have ignored the flag and run
// the real kill — and gets a loud refusal naming the upgrade remedy instead
// (#8286 Codex; the same argument as RebindProjectGuarded, #4822).
func KillSessionForget(req ForgetSessionRecordRequest) (*ForgetRecordInfo, error) {
	var resp ForgetSessionRecordResponse
	err := callDaemon("ForgetSessionRecord", req, &resp)
	if isRPCMethodMissing(err) {
		return nil, fmt.Errorf("this daemon does not support kill --forget-record (upgrade the daemon), so the request was not sent — the record was kept and nothing on disk was touched")
	}
	if err != nil && !isMutationCommitted(err) {
		return nil, err
	}
	return resp.ForgetRecord, err
}
