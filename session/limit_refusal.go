package session

import (
	"time"

	"github.com/sachiniyer/agent-factory/quota"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// ClaudeRefusedSinceLastPrompt reports whether the session's own Claude
// transcript recorded a NEW usage-limit refusal for the wall the pane shows —
// one the row has not already accounted for (#8473). Such a refusal is the
// provider turning down a prompt delivered after the recorded wall: the banner
// it printed is a fresh emission of the wall, whatever the pane anchor says.
//
// The pane anchor cannot say so on its own. A limited pane that keeps
// receiving the same prompt and printing the same banner settles into a
// periodic capture — prompt, banner, prompt, banner — in which each new
// banner sits at the "same position" as the last one with the same match
// count and the same reset phrase. The residue gate built for a banner left
// over after its wall ended (#6959) then reads every new refusal as that
// leftover, so the row settles Ready and every later delivery goes into the
// limited pane.
//
// A refusal counts as new only when all of these hold, so the verdict can
// never turn real residue into a park:
//   - it is in the session's OWN conversation file. A sibling session in the
//     same repo writes to the same project directory, and its refusal proves
//     nothing about this row's prompt; with no captured conversation id there
//     is no attributable transcript and the answer is false.
//   - it was recorded after the row's latest prompt attempt — a prompt the
//     provider accepted (a resume that landed, usage credits bought) leaves no
//     refusal behind it.
//   - it claims a reset still in the future AND later than the reset the
//     row's recorded wall carries. The refusal that caused the recorded wall
//     can itself postdate the last prompt (an incoming swap runtime refused
//     before its mission was delivered); once that wall's reset has passed,
//     its own refusal names a reset that has passed too, and the wall retires
//     instead of re-parking on its own evidence (#8473 review).
//
// banner is the sighting's matched banner text (LimitSighting.BannerText).
// now is the caller's clock: a record stamped after it is not yet evidence.
func (i *Instance) ClaudeRefusedSinceLastPrompt(now time.Time, banner string) bool {
	if i.ResolvedAgent() != tmux.ProgramClaude {
		return false
	}
	i.mu.RLock()
	attemptAt := i.lastPromptAttemptAt
	wallReset := i.lastLimitWall.resetAt
	if i.liveness == LiveLimitReached && i.limitResetAt.After(wallReset) {
		wallReset = i.limitResetAt
	}
	i.mu.RUnlock()
	if attemptAt.IsZero() {
		return false
	}
	claim, ok := i.claudeLimitClaimForBanner(now, banner, true)
	if !ok || claim.verdict != quota.ClaudeLimitParsed || claim.record.ResetsAt == nil {
		return false
	}
	resetsAt := *claim.record.ResetsAt
	return claim.record.RecordedAt.After(attemptAt) && resetsAt.After(now) && resetsAt.After(wallReset)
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
