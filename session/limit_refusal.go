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
// (RecordedLimitWallExpired), and nothing proves it a fresh emission. Two
// signals do: a refusal recorded since the last prompt
// (ClaudeRefusedSinceLastPrompt, #8473), and a banner that itself names a
// dated reset still ahead (bannerNamesStandingWall, #8634) — unless the
// session's own transcript shows a turn served after the refusal that printed
// it (claudeTurnServedSinceBanner): the wall ended early. freshRefusal
// reports either on its own, so a caller that goes on to park can tell the
// park the sighting is new evidence rather than a re-read — it parks on the
// sighting's own claim, never the expired one's spent reset or send
// tombstone. now is the caller's clock, the one its prompt sends are stamped
// with; it bounds which transcript records count (a record stamped later is
// not yet evidence), exactly as for ClaudeActiveLimitReset.
//
// datedReset is the pane parse's reset when the banner's phrase named an
// explicit calendar date (task.LimitSighting.DatedReset), zero otherwise.
func (i *Instance) LimitSightingIsResidue(now time.Time, prefix string, count int, evidence, bannerText string, datedReset time.Time, freshRuntime bool) (residue, freshRefusal bool) {
	if !i.RecordedLimitWallExpired(prefix, count, evidence, freshRuntime) {
		return false, false
	}
	if bannerNamesStandingWall(now, datedReset) && !i.claudeTurnServedSinceBanner(now, bannerText, evidence) {
		return false, true
	}
	if i.ClaudeRefusedSinceLastPrompt(now, bannerText) {
		return false, true
	}
	return true, false
}

// datedLimitResetHorizon is how far ahead a banner's dated reset may lie and
// still be a wall's: Claude's longest window is a week (task's
// claudeStaleResetWindow), so no fresh banner names a reset further out. A
// yearless date that passed more than a week ago resolves to next year's
// occurrence; this bound keeps such a stale banner from parking the row for a
// year.
const datedLimitResetHorizon = 7 * 24 * time.Hour

// bannerNamesStandingWall reports whether a sighting's own dated reset proves
// the wall it shows still stands (#8634). The residue verdict otherwise judges
// a sighting only against the recorded claim's reset, and a recorded claim
// can match a banner it did not produce: one with no phrase of its own (its
// clause clipped, a reset-less hold, the native wait status) admits any phrase
// at its position, and one carrying the same phrase may hold a different,
// spent instant (a transcript correction, a borrowed shadow). Once that claim
// expires, a live banner reading "resets Dec 23, 5am" at the recorded
// position is filed as residue — the row settles Ready and every delivery is
// typed into a quota-dead composer. Nothing else rescues it: no new turn
// starts, so the transcript records no fresh refusal.
//
// A dated phrase is the banner's own fact, not a reading-clock guess:
// re-parsing it later resolves to the same instant, and a date that just
// passed stays this year's. So a dated reset still ahead is a wall, and a
// dated reset already passed is the stale banner it always was — neither
// rolls forward, the property #6959 and #6765 protect. Time-only, weekday and
// relative phrases resolve against the reading clock and never qualify.
func bannerNamesStandingWall(now, datedReset time.Time) bool {
	return datedReset.After(now) && datedReset.Sub(now) <= datedLimitResetHorizon
}
