package session

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/fsprobe"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Reasons CarriedTranscriptHolds gives when the target's copy does not hold.
const (
	carryVerifyShortReason     = "the new account's copy lacks part of the conversation"
	carryVerifyUnplannedReason = "af could not find the carried conversation in both accounts"
)

// CarriedTranscriptHolds is the verify pass's transcript check (#6776 PR 6):
// after a move, the target account's copy of the carried conversation id must
// start with every byte of the source account's copy. It re-plans the carry
// as a committed one, as recovery does, and asks the copy's own decision
// (judgeCarryFile), writing nothing. reason is "" when it holds. grew reports
// that the target's copy is longer than the source's: the new account ran a
// turn in the conversation (#8758 review).
func (i *Instance) CarriedTranscriptHolds(sourceAccount, targetAccount, id string) (reason string, grew bool) {
	i.mu.RLock()
	program := strings.TrimSpace(i.runtimeProgram)
	ts := i.tmuxLocked()
	i.mu.RUnlock()
	if program == "" && ts != nil {
		program = strings.TrimSpace(ts.Program())
	}
	agent := tmux.DetectAgentFromCommand(program)
	carry, reason := planAccountSwapCarry(accountSwapCarryRequest{
		agent: agent, current: sourceAccount, target: targetAccount, program: program,
		outgoing: AgentConversationData{Agent: agent, ID: id},
		pending: &AccountSwapData{To: targetAccount, CarriedConversationID: id,
			CarrySourceAccount: sourceAccount},
		workDir:         i.GetWorktreePath(),
		newerIsEvidence: i.newerConversationCountsAgainstCarry,
	})
	if carry == nil {
		if reason == "" {
			reason = carryVerifyUnplannedReason
		}
		return reason, false
	}
	srcRoot, dstRoot, rel := carry.srcRoot, carry.dstRoot, carry.transcript
	type judged struct {
		verdict carryVerdict
		grew    bool
	}
	got, err := fsprobe.Paced("carry verify judgement", srcRoot.key()+"\x00"+dstRoot.key()+"\x00"+rel,
		func(step func(), stat fsprobe.RegularStatFunc) (judged, error) {
			p := pacedCarryWalk(step, stat)
			src, srcInfo, err := openCarryArtifact(p, srcRoot, rel)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				src = nil
			case err != nil:
				return judged{}, err
			default:
				defer src.Close()
			}
			dst, dstInfo, err := openCarryArtifact(p, dstRoot, rel)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				dst = nil
			case err != nil:
				return judged{}, err
			default:
				defer dst.Close()
			}
			verdict, err := judgeCarryFile(p, src, srcInfo, dst, dstInfo, carryNewTranscript)
			return judged{verdict, verdict == carryKeepVerified && dstInfo.Size() > srcInfo.Size()}, err
		})
	switch {
	case err != nil:
		return carry.copyRefusal(err), false
	case got.verdict != carryKeepVerified && got.verdict != carryKeepSameFile:
		return carryVerifyShortReason, false
	}
	return "", got.grew
}

// CarryFailureCode is the stable code of a move's carry failure, "" for none:
// rows carry codes, never this prose (#8758 review).
func CarryFailureCode(reason string) string { return carryRefusalCode(reason) }
