package session

import (
	"time"

	"github.com/sachiniyer/agent-factory/quota"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// ClaudeRefusedSinceLastPrompt reports whether the session's Claude transcript
// recorded a usage-limit refusal for the wall the pane shows AFTER the row's
// latest prompt attempt (#8473). Such a refusal is the provider turning down
// the prompt af just delivered: the banner it printed is a fresh emission of
// the wall, whatever the pane anchor says.
//
// The pane anchor cannot say so on its own. A limited pane that keeps
// receiving the same prompt and printing the same banner settles into a
// periodic capture — prompt, banner, prompt, banner — in which each new
// banner sits at the "same position" as the last one with the same match
// count and the same reset phrase. The residue gate built for a banner left
// over after its wall ended (#6959) then reads every new refusal as that
// leftover, so the row settles Ready and every later delivery goes into the
// limited pane. The transcript tells the two apart: a leftover banner gained
// no refusal record after the send that moved past it (a resume that landed,
// or usage credits the user bought), while a refused prompt always leaves
// one behind.
//
// banner is the sighting's matched banner text (LimitSighting.BannerText); it
// scopes the record the same way ClaudeActiveLimitReset does. Returns false
// for a row that has never attempted a prompt, a non-claude session, or no
// transcript access at all — the pane-only verdict then stands unchanged.
func (i *Instance) ClaudeRefusedSinceLastPrompt(now time.Time, banner string) bool {
	if i.ResolvedAgent() != tmux.ProgramClaude {
		return false
	}
	i.mu.RLock()
	attemptAt := i.lastPromptAttemptAt
	i.mu.RUnlock()
	if attemptAt.IsZero() {
		return false
	}
	claim, ok := i.claudeLimitClaimForBanner(now, banner)
	return ok && claim.verdict == quota.ClaudeLimitParsed && claim.record.RecordedAt.After(attemptAt)
}

// LimitSightingIsResidue is the residue verdict the daemon poll and the
// readiness wait consult before honouring a usage-limit sighting: the pane's
// banner is the row's own recorded wall left over after that wall ended
// (RecordedLimitWallExpired), and no refusal was recorded since the last
// prompt that could make it a fresh one (ClaudeRefusedSinceLastPrompt, #8473).
// freshRefusal reports the second half on its own, so a caller that goes on to
// park can tell the park the sighting is new evidence rather than a re-read.
// now is the caller's clock, the one its prompt sends are stamped with; it
// bounds which transcript records count (a record stamped later is not yet
// evidence), exactly as for ClaudeActiveLimitReset.
func (i *Instance) LimitSightingIsResidue(now time.Time, prefix string, count int, evidence, bannerText string, freshRuntime bool) (residue, freshRefusal bool) {
	if !i.RecordedLimitWallExpired(prefix, count, evidence, freshRuntime) {
		return false, false
	}
	if i.ClaudeRefusedSinceLastPrompt(now, bannerText) {
		return false, true
	}
	return true, false
}
