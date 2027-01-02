package daemon

import (
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// resolveIdleLiveness settles a session whose pane DID NOT CHANGE this tick
// (#1146): it sets LimitReached when the captured content shows a usage-limit
// banner for the resolved agent (claude/codex/devin have matchers), else Running when
// the agent is visibly still mid-turn, else the plain Ready liveness. A limit
// session must never render Ready, which is why the detector runs before the
// Ready fallback. Self-recovery (the banner scrolls away) or resumed work (the
// `updated` branch → Running) clears the limit liveness on its own later tick, so
// no explicit clear is needed here. Split from refreshInstanceStatus so control.go
// stays under its length ceiling (#1145).
//
// "Did not change" is NOT the same as "is idle", which is the whole reason the
// working check sits here. The caller reaches this branch on pane STILLNESS, and
// stillness is only evidence of idleness for agents that repaint while they work
// (codex animates a spinner + elapsed timer; amp holds a static frame through
// every quiet gap in a turn; claude animates one but was still seen holding a
// still pane mid-turn). So before settling Ready, ask
// the agent: a pane that says it is working IS working, and stays Running. See
// task.IsWorkingContent for why a debounce cannot stand in for this.
//
// epoch is the instance's state epoch captured BEFORE the pane capture `content`
// came from, and every write below is scoped to it (#2135). This whole function
// is a conclusion about a session as it was when its pane was read, and between
// that read and here an authoritative transition can land — above all a resume
// (the manual `c` retry or the auto-resume scheduler) clearing the usage-limit
// block, re-delivering the prompt and persisting LiveRunning. Applying the
// detector's hit on top of that re-parked a session that was in fact working, and
// the persist gate then wrote the reverted state to disk. So the applies here
// carry the epoch: the state moved ⇒ this decision is about a state the session
// has already left, and it is dropped rather than clobbering the newer one. The
// next tick re-decides from content captured after the transition, which is why
// nothing is lost — see session/state_epoch.go.
func (m *Manager) resolveIdleLiveness(instance *session.Instance, content string, epoch uint64) {
	agent := instance.ResolvedAgent()
	// The detector resolves the reset phrase against nowFunc (the daemon's
	// injected clock) and also returns the phrase itself: an unchanged banner
	// re-parses to the same phrase every tick, so the session keeps its stored
	// reset rather than letting a time-only or relative form drift forward
	// forever (#6765). The sighting's banner anchor rides along so a parked row
	// can tell a clipped re-read of its recorded banner from a wall the pane
	// shows afterward (#6823) — the claim alone cannot make that distinction.
	// An off-box agent's zone is unknown: a reset clock with no zone is not
	// read in the daemon's (#8753).
	sight := m.limitDetector.Load().Sight
	if instance.StreamsViaAgentServer() {
		sight = m.limitDetector.Load().SightZoneUnknown
	}
	// A claude transcript showing a standing refusal for this run overrules a
	// screen that reads the message as history (#8890).
	if s := withClaudeTranscript(sight(content, agent, nowFunc()), instance, nowFunc()); s.Hit {
		// A Claude session's own transcript is the authoritative reset source
		// (#6944): its refusal record carries the wall's instant in epoch
		// seconds, so a banner whose pane parse resolved the wrong zone — or
		// could not parse at all — still records the wall's real instant. The
		// pane's evidence phrase is untouched: it is the wall's identity on
		// both sources, which is what keeps this sighting the same wall the
		// send-path park or a previous pane read recorded (#6959/#6960/#6972).
		// The authoritative flag rides beside it so a row already parked on
		// this wall takes the record's instant as a correction — the dedupe
		// that keeps a pane re-parse from moving the stored reset must not
		// also keep the record from fixing it.
		authoritative := false
		// The banner's own dated reset, read before a transcript record can
		// replace ResetAt: the residue verdict weighs what the banner says
		// against the recorded wall (#8634).
		datedReset := s.DatedReset()
		if agent == tmux.ProgramClaude {
			if resetAt, ok := instance.ClaudeActiveLimitReset(nowFunc(), s.BannerText); ok {
				s.ResetAt, authoritative = resetAt, true
			}
		}
		// A parked row reading a new phrase for its wall reads it as of the
		// sighting that parked it: a clock-only "resets 3pm" first read after
		// 3pm would otherwise roll forward a day, park until tomorrow, and
		// record that against the account (#8880 — rows parked on a zoneless
		// footer re-read after an upgrade makes the zoned message legible).
		if agent == tmux.ProgramClaude && !authoritative && s.HasResetTime &&
			instance.LimitReached() && s.Evidence != instance.LimitResetEvidence() {
			if at, ok := instance.LimitWallSightedAt(); ok {
				if r := sight(content, agent, at); r.HasResetTime && r.Evidence == s.Evidence {
					s.ResetAt = r.ResetAt
				}
			}
		}
		// The unchanged emission of a wall this row already recorded — reset
		// spent, resume send landed — is residue, not a wall (#6959 review):
		// a cleared row falls through to the ordinary liveness reads below
		// instead of stalling on the stale banner until it scrolls off the
		// capture. A still-parked row keeps the early return — the scheduler's
		// resume owns that transition. A banner Claude printed for a prompt
		// delivered after that wall is a fresh refusal, never residue (#8473),
		// and so is a banner naming a dated reset still ahead (#8634).
		var residue, freshRefusal bool
		if !instance.LimitReached() {
			residue, freshRefusal = instance.LimitSightingIsResidue(nowFunc(), s.BannerPrefix, s.BannerCount, s.Evidence, s.BannerText, datedReset, false)
		}
		if !residue { // false return: superseded; the next tick re-decides
			_ = m.setLimitReachedAtEpoch(instance, s.ResetAt, s.Evidence,
				session.LimitBanner{Prefix: s.BannerPrefix, Count: s.BannerCount}, epoch, authoritative, freshRefusal)
			return
		}
	}
	if task.IsWorkingContent(content, agent) {
		// Still mid-turn behind a still pane: hold Running so the #1766 status dot
		// stays dark. Settling Ready here is the green flash (#1766 says green ==
		// waiting for you), and it is not merely cosmetic — a Ready session is what
		// `af sessions watch` unblocks on and what tells a user their turn is done.
		_ = instance.Transition(session.ObserveLiveness(session.LiveRunning).AtEpoch(epoch))
		return
	}
	// Plain idle: settle to Ready. On the two-axis model (#1195) SetLiveness
	// writes only the liveness axis and never clobbers an in-flight op, so it
	// needs no "if not deleting" guard — this is exactly what the poll's Ready
	// fallback does inline in refreshInstanceStatus.
	_ = instance.Transition(session.ObserveLiveness(session.LiveReady).AtEpoch(epoch))
}
