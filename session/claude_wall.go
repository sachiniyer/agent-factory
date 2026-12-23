package session

import (
	"os"
	"path/filepath"
	"time"

	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/quota"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// ClaudeTranscriptWall reports what the session's own Claude transcript
// proves about its wall, for the account-handoff engine (#6776 phase 3).
// Claude writes no usage reading, so this is its only evidence beyond the
// pane banner, and a banner alone never confirms.
//
// Confirmed needs the freshest refusal record in the session's OWN
// conversation file to be well formed, to name a reset still ahead of now,
// and to have no successful turn recorded after it. The reader is the one the
// limit poll uses (claudeLimitClaimForBanner), so it answers only for the
// account the session runs on now: the transcript dirs are that account's,
// bytes carried in from another account sit below the carry watermark and are
// skipped, and a home whose carry quarantine overflowed proves nothing. Every
// limit kind counts — five-hour and weekly alike.
//
// Each unconfirmed answer names why, as a stable code for the shadow row.
func (i *Instance) ClaudeTranscriptWall(now time.Time) handoff.TranscriptWall {
	unconfirmed := func(reason string) handoff.TranscriptWall { return handoff.TranscriptWall{Reason: reason} }
	if i.ResolvedAgent() != tmux.ProgramClaude {
		return unconfirmed("not-claude")
	}
	conv := i.AgentConversation()
	if conv.Agent != tmux.ProgramClaude || !claudeConversationFileRE.MatchString(conv.ID+".jsonl") {
		return unconfirmed("no-conversation")
	}
	claim, ok := i.claudeLimitClaimForBanner(now, "", true)
	switch {
	case !ok:
		return unconfirmed(i.claudeNoRefusalReason(conv.ID + ".jsonl"))
	case claim.verdict != quota.ClaudeLimitParsed:
		return unconfirmed("refusal-malformed")
	case claim.record.SessionID != "" && claim.record.SessionID != conv.ID:
		return unconfirmed("refusal-other-conversation")
	case claim.record.ResetsAt == nil:
		return unconfirmed("refusal-no-reset")
	}
	out := handoff.TranscriptWall{
		Reason:   handoff.TranscriptRefusal,
		Kind:     claudeLimitRecordKind(claim.record),
		ResetsAt: *claim.record.ResetsAt,
	}
	if !out.ResetsAt.After(now) {
		out.Reason = "refusal-expired"
		return out
	}
	if i.claudeTurnServedAfter(conv.ID+".jsonl", claim.sortAt, now) {
		out.Reason = "turn-served"
		return out
	}
	out.Confirmed = true
	return out
}

// claudeNoRefusalReason names why the transcript scan found no refusal. The
// scan skips every I/O failure and answers only "none", so an unreadable
// store, an untrusted carry, or a conversation file that can't be listed or
// opened must not read as a transcript inspected clean on the shadow row.
// own is the session's conversation file name.
func (i *Instance) claudeNoRefusalReason(own string) string {
	configDir, dirs, err := i.ClaudeRunTranscriptDirs()
	if err != nil {
		return "transcript-unreadable"
	}
	snap, err := claudeLimitSnapshot()
	switch {
	case err != nil:
		return "carry-state-unreadable"
	case configDir != "" && snap.AccountUntrusted(configDir):
		return "carry-untrusted"
	}
	found := false
	for _, dir := range dirs {
		transcripts, err := claudeProjectTranscripts(dir)
		if err != nil {
			return "transcript-unreadable"
		}
		for _, transcript := range transcripts {
			if transcript.name != own {
				continue
			}
			f, err := os.Open(filepath.Join(dir, own))
			if err != nil {
				return "transcript-unreadable"
			}
			f.Close()
			found = true
		}
	}
	if !found {
		return "no-transcript"
	}
	return "no-refusal"
}

// claudeTurnServedAfter reports whether the memoized scan of the session's
// own transcript file holds a successful turn recorded after refusedAt and no
// later than now. The caller has just refreshed that scan.
func (i *Instance) claudeTurnServedAfter(own string, refusedAt, now time.Time) bool {
	i.claudeLimitScanMu.Lock()
	defer i.claudeLimitScanMu.Unlock()
	for path, entry := range i.claudeLimitScan {
		if filepath.Base(path) != own {
			continue
		}
		for _, at := range entry.turns {
			if at.After(refusedAt) && !at.After(now) {
				return true
			}
		}
	}
	return false
}
