package session

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/quota"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// claudeTurnServedSinceBanner reports whether the session's own Claude
// transcript proves the wall a dated banner names already ended: a successful
// assistant turn recorded AFTER the refusal that printed that banner (#8634
// review). The banner's date is the provider's statement at refusal time, and
// the wall can end before it — an in-pane /login to another account, a plan
// upgrade, an early provider reset. The banner stays on the visible pane while
// the agent works below it, at the same anchor, so the pane alone cannot tell
// a standing wall from a spent one; the transcript can.
//
// The refusal is the banner's own: a parsed refusal record in the session's
// own conversation file whose display text carries the sighting's reset
// phrase. Ordering against any other refusal would let a turn served after an
// EARLIER wall clear a later one. Every record stamped after now is skipped —
// it is not yet evidence.
//
// false means "not proven", never "the wall stands": no conversation id, a
// transcript af cannot trust (an untrusted carry, an unreadable dir), no
// refusal record carrying the phrase, or no turn after it. The caller parks
// on the date in all of those — the safe default when the end of the wall
// cannot be shown.
func (i *Instance) claudeTurnServedSinceBanner(now time.Time, banner, evidence string) bool {
	if evidence == "" || i.ResolvedAgent() != tmux.ProgramClaude {
		return false
	}
	// Refreshes the memoized scan of the session's own conversation file —
	// and answers ok=false whenever that file cannot be trusted or read, so
	// a stale memo is never consulted below.
	if _, ok := i.claudeLimitClaimForBanner(now, banner, true); !ok {
		return false
	}
	conv := i.AgentConversation()
	if conv.ID == "" {
		return false
	}
	own := conv.ID + ".jsonl"
	phrase := claudeLimitNormText(evidence)

	i.claudeLimitScanMu.Lock()
	defer i.claudeLimitScanMu.Unlock()
	var refusedAt, servedAt time.Time
	for path, entry := range i.claudeLimitScan {
		if filepath.Base(path) != own {
			continue
		}
		for _, claim := range entry.claims {
			if claim.verdict != quota.ClaudeLimitParsed || claim.sortAt.After(now) ||
				!strings.Contains(claudeLimitNormText(claim.record.Text), phrase) {
				continue
			}
			if claim.sortAt.After(refusedAt) {
				refusedAt = claim.sortAt
			}
		}
		for _, at := range entry.turns {
			if !at.After(now) && at.After(servedAt) {
				servedAt = at
			}
		}
	}
	return !refusedAt.IsZero() && servedAt.After(refusedAt)
}
