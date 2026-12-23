package task

import (
	"regexp"
	"strings"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// This file is the pane-content classification layer: the pure per-agent
// matchers — and the compiled patterns they share — that answer "what does
// this captured tmux pane say?" Ready-for-input frames (isReadyContent with
// its codex/amp/opencode arms and their frame predicates), positive
// turn-in-flight evidence (PublishesWorkingContent, IsWorkingContent), and the
// shared doc-trust dialog (isDocTrustPrompt) all live here, beside the sibling
// matchers that grew their own files: limit.go (usage-limit banners),
// claude_working.go (the claude working arm), agent_stopped.go, and
// submitted_turn.go. No I/O, no daemon/TUI wiring — the consumers
// (waitForReadyOn in runner.go, gemini_readiness.go, submitted_turn.go, the
// daemon's liveness poll) all match on the same pane bytes, which is why
// paneAnsiEscape and escToInterruptHint live here too even though some of
// their callers sit in the sibling files.

var (
	// paneAnsiEscape strips the ANSI CSI/OSC escape sequences tmux's capture
	// (capture-pane -e keeps them) leaves in the pane so an agent's prompt frame
	// can be matched on its plain-text skeleton. amp wraps the mode label in a
	// truecolor escape ("\x1b[38;2;61;255;166mmedium\x1b[39m") and the repo/branch
	// in a dim escape, both sitting *between* the box-drawing glyphs — which is
	// exactly why the old box regex never matched in the wild and amp creates spun
	// the full readiness timeout. Covers CSI (ESC [ … final byte) and OSC (ESC ] …
	// ST/BEL); amp's banner uses an OSC-8 hyperlink. CSI parameters are the
	// whole ECMA-48 range 0x30-0x3F, not just digits and ";": tmux writes
	// underline styles and overline in colon form ("4:3", "5:3", #8317).
	//
	// Shared by amp and opencode: opencode colorizes its status bar word-by-word
	// ("ctrl+p \x1b[38;2;128;128;128mcommands", "esc \x1b[…minterrupt"), so its
	// indicator strings are NOT contiguous in a raw capture either and must be
	// matched on the stripped skeleton for the same reason.
	paneAnsiEscape = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	// ampPromptFrameTop matches the invariant rendered prefix of amp's
	// input-prompt frame (after ANSI stripping): a top-left corner immediately
	// followed by its horizontal rule. Text embedded later in that rule is owned
	// by amp — mode names and decorations have both changed — so it is deliberately
	// NOT part of the protocol. The contiguous interior + bottom-rule walk below
	// supplies the strictness that excludes banners, loading panes, and stale
	// fragments.
	ampPromptFrameTop = regexp.MustCompile(`^\s*╭─`)
	// ampPromptFrameBottom matches the standalone bottom rule of the same frame,
	// which carries the repo/branch, e.g. "╰──── repo (branch) ────╯". Anchoring
	// it keeps identical glyphs in a user-authored interior row from closing the
	// frame. Requiring BOTH anchored borders confirms the input box fully rendered
	// and is accepting input — it excludes amp's blank loading pane and its
	// "Welcome to Amp" banner, neither of which draws the box.
	ampPromptFrameBottom = regexp.MustCompile(`^\s*╰[─ ].*[─ ]╯`)
	// ampWorkingIndicator matches the status segment amp draws into the LEFT end
	// of its prompt frame's bottom rule while a turn is in flight — a spinner
	// glyph plus a verb, e.g. "╰ ∼ Streaming ────…" or "╰ ∼ Thinking ────…". An
	// idle frame closes with the rule immediately after the corner ("╰────…"), so
	// the discriminator is: anything that is not the rule itself sitting between
	// the corner and the run of "─".
	//
	// It is deliberately blind to WHICH verb amp prints. The label vocabulary is
	// amp's private UI detail (Streaming/Thinking/… today, more tomorrow) and
	// enumerating it is how #1756's frame regex broke in the first place — a
	// version bump would silently reopen this bug. Presence of a status segment
	// AT ALL is the signal; its wording is not.
	ampWorkingIndicator = regexp.MustCompile(`╰ +[^─\s]`)
	// opencodeFrameBottomRule matches the bottom rule of opencode's composer:
	// a "╹" (U+2579) corner immediately followed by a run of "▀" (U+2580), e.g.
	// "╹▀▀▀▀▀▀▀▀…" (matched after ANSI stripping).
	//
	// "╹" is the load-bearing glyph. opencode's startup ASCII-art banner is drawn
	// out of "█"/"▀"/"▄" ("█▀▀█ █▀▀█ █▀▀█ …"), so a bare "▀" check false-positives
	// on the banner — and the banner is on screen while opencode is still booting,
	// which is precisely when a false ready signal does damage. "╹" appears
	// nowhere in the banner; it is drawn only as the composer's corner.
	opencodeFrameBottomRule = regexp.MustCompile(`╹▀▀+`)
	// opencodeWorkingIndicator matches the "esc interrupt" hint opencode prints
	// into its status bar while a turn is in flight, and removes when the turn
	// ends. Matched only against the status bar BELOW the composer (see
	// IsWorkingContent), never the whole pane.
	//
	// Deliberately NOT the braille spinner (⠋⠙⠹…): that is animated, so which
	// frame a capture lands on is timing-dependent. Deliberately NOT "▣"/"Build ·":
	// a FINISHED turn leaves a static "▣  Build · Claude Opus 4.5 (latest) · 30.2s"
	// line in the transcript forever, and "Build ·" also sits inside the live
	// composer — keying on either would pin an idle session at Running permanently.
	opencodeWorkingIndicator = regexp.MustCompile(`esc +interrupt`)
	// escToInterruptHint matches the interrupt-hint chrome several supported
	// agents draw only while a turn is in flight. devin reworded its hint in
	// 3000.11.x to "esc twice to interrupt" (captured: "⡎⢱ Thinking · 3s
	// (esc twice to interrupt) · (174c)") — the same class of hint-wording
	// drift as #6590, where claude moved its hint off the status row (#6879) —
	// so both phrasings count. It is matched on the ANSI-stripped pane and
	// always scoped per agent in submittedTurnContent — never trusted
	// whole-pane, where transcript prose could quote it.
	escToInterruptHint = regexp.MustCompile(`esc +(twice +)?to +interrupt`)
)

// isReadyContent reports whether the captured pane content indicates that the
// given agent is ready for input — or is showing a trust/confirmation prompt
// that downstream handlers know how to dismiss.
//
// The ready signals differ per agent, so callers resolve the canonical agent
// the pane actually runs (session.Instance.ResolvedAgent, which handles
// program_overrides and legacy free-form Program values) and pass it here. An
// empty agent means the resolved command runs no known agent — a
// program_overrides entry pointing at a plain shell or arbitrary tool
// (#1131) — so no agent's prompt glyph will ever appear; the generic signal
// is any non-blank pane output (the process launched and rendered something;
// WaitForReady separately fails fast if the session dies). This replaces the
// pre-#1131 behavior of falling through to the Claude signals, which spun the
// full 60s timeout for anything that never prints "❯". This is the single
// copy: the daemon reaches it via task.StartAndSendPromptWithConversationCapture
// (daemon imports task since #782 inverted the old task→daemon dependency).
// hasCodexComposerLine reports whether any line's first non-blank character
// is a Codex composer glyph — the composer is drawn at the START of its line,
// and a glyph anywhere else on a line is something else (#3085). The glyph
// set itself lives in tmux.IsCodexComposerLine ("›" at every effort, "»"
// under the Ultra tier — #5383).
//
// Deliberately NOT "on the last non-empty line", which was the first attempt and
// is false: real Codex draws a hint row BELOW the composer ("› [Pasted Content]"
// then "esc to interrupt" — daemon/configagent_delivery_test.go), so requiring
// the prompt to be last made a ready pane read as not-ready and spun the full
// 60s readiness budget.
//
// This rules out the MID-LINE class definitively — a path like /src/a›b, a glyph
// in prose — and nothing more. It cannot tell a live composer from a line-leading
// glyph left in scrollback, and claiming otherwise would be the same overreach in
// a new place: position answers "is this drawn as a prompt", not "is this prompt
// current".
func hasCodexComposerLine(content string) bool {
	// Strip ANSI first, with the same regex amp and opencode match on. A raw
	// capture carries escapes INSIDE the line — real Codex emits
	// "\x1b[2J\x1b[H› [Pasted Content]" — so a positional check against the raw
	// bytes finds a control sequence where the prompt is and reports not-ready.
	// This was caught by running the real fixtures, not by reading them.
	plain := paneAnsiEscape.ReplaceAllString(strings.ReplaceAll(content, "\r\n", "\n"), "")
	for _, line := range strings.Split(plain, "\n") {
		if tmux.IsCodexComposerLine(line) {
			return true
		}
	}
	return false
}

func isReadyContent(content, agent string) bool {
	switch agent {
	case tmux.ProgramCodex:
		// codex renders "›" (U+203A — distinct from claude's "❯" U+276F) as
		// its input-prompt glyph after the banner (#714), and "»" (U+00BB)
		// for the same prompt while the Ultra reasoning tier is active — the
		// only place Codex draws "»" upstream, so it adds no new
		// false-positive class (#5383).
		//
		// The older workspace-trust dialog ("Do you trust this folder") is
		// deliberately NOT a ready signal (#729): af has no observed, anchored
		// dismissal for it. Codex 0.144.6's newer directory-trust modal IS a
		// readiness stop because tmux.CodexTrustPromptPresent positively
		// identifies it and CheckAndHandleTrustPrompt dismisses it before any
		// prompt can be sent (#2220). Its selected option also contains `›`, so
		// name the handled case explicitly instead of pretending every glyph is
		// necessarily the composer.
		// The glyph must be LINE-LEADING, not loose in the buffer.
		//
		// `strings.Contains(content, "›")` asked a position-agnostic question, and
		// this same comment already records that the answer is ambiguous: the trust
		// modal's selected option is the literal line "› 1. Yes, continue", so the
		// glyph is not proof of a composer. Anything else carrying it — scrollback
		// from a previous program, a path, a branch name, an MOTD, or the OLDER
		// "Do you trust this folder" dialog that #729 says is explicitly NOT
		// ready — satisfied it too, and af then called a pane ready whose composer
		// did not exist yet.
		//
		// The composer is drawn at the START of a line, so its POSITION is the
		// invariant, and position is load-independent in the way #3050's tick
		// count was: a slow box changes WHEN the prompt is drawn, never WHETHER a
		// matched line is drawn as one. See hasCodexComposerLine for what this
		// deliberately does NOT claim.
		//
		// CodexTrustPromptPresent still runs FIRST and is unchanged: it positively
		// identifies the handled modal, whose selected option is line-leading too,
		// so the glyph alone must never be asked to distinguish the two.
		return tmux.CodexTrustPromptPresent(content) || hasCodexComposerLine(content)
	case tmux.ProgramAider:
		// aider prints an "Aider v…" banner, then a line-start "> " prompt.
		return strings.Contains(content, "\n> ") ||
			strings.Contains(content, "Aider v") ||
			isDocTrustPrompt(content)
	case tmux.ProgramGemini:
		return isGeminiReadyContent(content)
	case tmux.ProgramAmp:
		// Amp is ready when its input-prompt frame is visible. A bare
		// box-drawing character is too broad: loading frames, banners, and
		// stale scrollback can all contain the same glyphs before the prompt is
		// accepting input.
		return isAmpPromptFrame(content) ||
			isDocTrustPrompt(content)
	case tmux.ProgramOpencode:
		// opencode is ready when its composer frame is visible (see
		// isOpencodePromptFrame for why the escapes-only boot window makes this
		// case load-bearing rather than cosmetic).
		//
		// opencode has NO trust/onboarding gate — a fresh `git init` repo goes
		// straight to the composer (verified on 0.0.0-main-202604230742) — so the
		// isDocTrustPrompt arm never fires for it in practice. It is kept for
		// consistency with the other agents: it costs nothing and means a future
		// opencode doc-link dialog degrades the same way theirs does.
		return isOpencodePromptFrame(content) ||
			isDocTrustPrompt(content)
	case tmux.ProgramDevin:
		// devin renders "❭" (U+276D) as its composer prompt glyph once it is past
		// the boot splash and accepting input — distinct from codex's "›" (U+203A)
		// and claude's "❯" (U+276F). Matched on the raw pane like codex's glyph
		// (devin does not split the glyph with color escapes), so no ANSI strip.
		//
		// Deliberately NO isDocTrustPrompt arm (unlike the file-seam agents),
		// because af wires no devin trust dismissal: tmux.ProgramNeedsTrustDismissal
		// excludes devin, as DocTrustPromptPresent cannot match its modal wording.
		// Treating a trust/doc prompt as ready without an anchored way to clear it
		// is the #729 trap — af would type the first prompt into an undismissed
		// modal. The "❭" composer is the only ready signal.
		//
		// Note the modal CAN appear. af normally launches devin with
		// --respect-workspace-trust false, but that is injected by
		// injectSystemPrompt, which the config-agent spawn path does not call
		// (#2435), and a program_overrides.devin carrying the flag explicitly wins
		// over the injection. Omitting the arm is what keeps such a pane from being
		// called ready.
		return strings.Contains(content, "❭")
	case tmux.ProgramClaude:
		if strings.Contains(content, "❯") ||
			strings.Contains(content, "Do you trust") ||
			strings.Contains(content, "new MCP server") {
			return true
		}
		return isDocTrustPrompt(content)
	default:
		// No known agent in the resolved command (#1131): generic readiness —
		// the pane rendered any non-blank output.
		return strings.TrimSpace(content) != ""
	}
}

// isAmpPromptFrame reports whether content shows amp's input-prompt frame in its
// accepting-input state. amp colorizes the frame, so the ANSI escapes are stripped
// first (see ampAnsiEscape).
//
// Readiness requires a CONTIGUOUS frame: the anchored top rule, immediately followed
// by the box-interior rows (each a "│ … │" line) and then the closing bottom rule,
// with no other line in between. Matching the top and bottom rules independently
// anywhere in the pane would let an old top border in scrollback pair with a newer
// bottom border (or vice-versa) and read as ready before amp is accepting input
// (Greptile P2 on #1756). The capture is visible-only, so a single current box is
// what a real ready pane shows.
func isAmpPromptFrame(content string) bool {
	_, ok := ampFrameBottomRule(content)
	return ok
}

// ampFrameBottomRule locates the CURRENT amp prompt frame and returns its bottom
// rule line (ANSI already stripped), reporting false when the pane shows no such
// frame. Both amp pane questions reduce to it: "is amp accepting input?" is
// whether a frame exists at all (isAmpPromptFrame), and "is amp mid-turn?" is
// what that frame's bottom rule says (IsWorkingContent).
//
// Returning the LINE rather than a bool is what keeps the two answers on one
// contiguity walk. The walk is the load-bearing part: matching a bottom rule
// anywhere in the pane would pair an old border in scrollback with a newer one
// (Greptile P2 on #1756), and for the working check that is not just a stale
// ready signal but a permanent one — a "╰ ∼ Streaming" left above the live frame
// by a finished turn would hold the session at Running forever.
// opencodeFrameLines locates opencode's CURRENT composer frame and returns the
// ANSI-stripped pane lines alongside the index of the frame's bottom rule,
// reporting false when the pane shows no such frame. Both opencode pane
// questions reduce to it, the same way ampFrameBottomRule serves both amp
// questions: "is opencode accepting input?" is whether the frame exists at all,
// and "is opencode mid-turn?" is what the status bar BELOW that frame says.
//
// opencode's composer has no top rule (unlike amp's "╭──── medium ────╮"),
// so the walk anchors on the distinctive bottom rule and steps UP one line: a real
// composer always has a "┃" box-interior row directly above its rule. Requiring
// that pairing rather than matching a lone "╹" anywhere excludes stray glyphs.
// A transcript can still contain a complete copied frame, so the CURRENT frame
// is the bottom-most complete pairing in the visible pane, never the first.
func opencodeFrameLines(content string) (lines []string, ruleIdx int, ok bool) {
	plain := paneAnsiEscape.ReplaceAllString(content, "")
	lines = strings.Split(plain, "\n")
	lastRuleIdx := -1
	for i, line := range lines {
		if !opencodeFrameBottomRule.MatchString(line) {
			continue
		}
		if i > 0 && strings.Contains(lines[i-1], "┃") {
			lastRuleIdx = i
		}
	}
	if lastRuleIdx >= 0 {
		return lines, lastRuleIdx, true
	}
	return lines, -1, false
}

// isOpencodePromptFrame reports whether content shows opencode's composer, i.e.
// opencode has finished booting and is accepting input.
//
// This case is load-bearing rather than cosmetic. Without it opencode would fall
// to isReadyContent's default branch ("the pane printed anything non-blank"), and
// opencode's boot has a window — measured at ~2.8-3.2s on
// 0.0.0-main-202604230742 — where the pane holds ~3.9KB of pure colour-setup
// escapes and NOTHING else: no banner, no composer. strings.TrimSpace does not
// treat ESC as whitespace, so the default branch calls that pane ready roughly a
// third of a second before the composer paints, and af types the first prompt
// into a TUI that is not listening yet.
func isOpencodePromptFrame(content string) bool {
	_, _, ok := opencodeFrameLines(content)
	return ok
}

func ampFrameBottomRule(content string) (string, bool) {
	plain := paneAnsiEscape.ReplaceAllString(content, "")
	lines := strings.Split(plain, "\n")
	var lastBottomRule string
	found := false
	for i, line := range lines {
		if !ampPromptFrameTop.MatchString(line) {
			continue
		}
		// Walk downward from the anchored top rule: box-interior rows begin with
		// the "│" border, and a bottom rule closes a contiguous box. Any other line
		// before the bottom rule means these borders are not one box, so this top
		// rule is stale scrollback — keep scanning.
		//
		// Keep the LAST such frame, not the first: agent output can quote a
		// complete frame (top rule, "│" interior, bottom rule) above the
		// live one, so the CURRENT frame is the bottom-most complete pairing, never
		// the first — returning the first pinned an idle session at Running when the
		// quoted rule read as working (#2439). opencodeFrameLines tracks its last
		// rule for the same reason.
		for j := i + 1; j < len(lines); j++ {
			if ampPromptFrameBottom.MatchString(lines[j]) {
				lastBottomRule = lines[j]
				found = true
				break
			}
			if !strings.HasPrefix(strings.TrimSpace(lines[j]), "│") {
				break
			}
		}
	}
	return lastBottomRule, found
}

// PublishesWorkingContent reports whether IsWorkingContent can answer for agent:
// it publishes an in-turn indicator the daemon can read off the pane. Only for
// these agents is a changed pane NOT the evidence of work — a typed draft repaints
// the composer too — so a caller that needs "the agent is working" asks
// IsWorkingContent instead of the churn. Everything else has only the churn.
func PublishesWorkingContent(agent string) bool {
	switch agent {
	case tmux.ProgramAmp, tmux.ProgramOpencode, tmux.ProgramClaude:
		return true
	}
	return false
}

// IsWorkingContent reports whether the captured pane shows POSITIVE evidence
// that the given agent is mid-turn — the agent itself saying "I am busy", not an
// inference drawn from the pane changing.
//
// It exists because the daemon's liveness poll infers "working" from pane CHURN:
// content changed since the last tick → LiveRunning, unchanged → idle → LiveReady
// (the green dot). That inference silently assumes an agent REPAINTS CONTINUOUSLY
// while it works. codex animates a spinner plus an elapsed timer; claude does too,
// but live claude sessions still held a byte-identical pane for a full poll
// mid-turn and read Ready, so claude has a case here. amp does not repaint at
// all between bursts: it draws a static frame and repaints only when output actually
// arrives, so every quiet gap in a turn (between token bursts, during a tool call,
// while the model thinks) holds the pane byte-identical past the 1s poll and reads
// as idle. The dot then flips green mid-turn and back on the next burst: the #1766
// green-dot-means-waiting contract inverted into a flash (Sachin, live repro:
// three consecutive false-Ready ticks while amp displayed "Thinking").
//
// A stability debounce cannot fix this class — it only buys a longer quiet window
// before the same misread, and amp's quiet gaps are unbounded (a long tool call
// prints nothing for as long as it runs). Positive evidence is what closes it: an
// agent that says it is working is working, however still its pane sits.
//
// Only agents that actually publish an in-progress indicator can answer here.
// Everything else returns false and keeps the churn inference verbatim — this is
// purely an ADDITIONAL "definitely working" signal layered over the poll's idle
// branch, never a replacement for it, so no existing agent's behavior moves.
func IsWorkingContent(content, agent string) bool {
	switch agent {
	case tmux.ProgramAmp:
		// Ask the CURRENT frame's bottom rule only (see ampFrameBottomRule): a
		// stale "╰ ∼ Streaming" left in scrollback by a finished turn must not
		// pin a genuinely idle session at Running forever — the mirror-image bug
		// (a dot that never goes green) of the flash this fixes.
		//
		// No frame at all means amp is still booting or has died. Neither is
		// "working": the poll's own liveness probe owns those, and claiming
		// Running here would paper over a dead pane that must read Lost.
		rule, ok := ampFrameBottomRule(content)
		if !ok {
			return false
		}
		return ampWorkingIndicator.MatchString(rule)
	case tmux.ProgramOpencode:
		// opencode prints "esc interrupt" into the status bar for exactly the
		// duration of a turn, so unlike amp this is not repairing a broken churn
		// inference: opencode repaints continuously while working (its spinner
		// ticks ~600ms — a 25s silent tool call still changed the pane hash every
		// second in testing), so the poll's churn signal happens to be correct for
		// it. We read opencode's own indicator anyway because an agent stating
		// that it is busy is strictly better evidence than inferring it from
		// pixels moving, and it stays correct if opencode ever adds a quiet
		// render path — the #1890 trap amp fell into.
		//
		// Scope the match to the status bar BELOW the composer rather than the
		// whole pane. The transcript sits ABOVE the composer, so a whole-pane
		// substring check would read an agent that merely PRINTS the words "esc
		// interrupt" (entirely possible in a repo whose agents discuss af's own
		// key hints) as working forever — the same permanent-Running failure that
		// keying on the stale "▣ … 30.2s" line would cause.
		lines, ruleIdx, ok := opencodeFrameLines(content)
		if !ok {
			// No composer: opencode is still booting or has died. Neither is
			// "working" — the poll's own liveness probe owns those, and claiming
			// Running here would paper over a dead pane that must read Lost.
			return false
		}
		for _, line := range lines[ruleIdx+1:] {
			if opencodeWorkingIndicator.MatchString(line) {
				return true
			}
		}
		return false
	case tmux.ProgramClaude:
		// Claude Code does not always repaint while it works: live sessions
		// held a byte-identical pane for a full poll mid-turn and read Ready.
		// See isClaudeWorkingContent for how the read stays on the live frame.
		return isClaudeWorkingContent(content)
	default:
		return false
	}
}

// AwaitingInputContent reports whether the captured pane shows POSITIVE
// evidence that the given agent is between turns and blocked on input — the
// counterpart of IsWorkingContent for agents that draw no in-turn indicator
// (#5571 W11 lifecycle review). The idle-pause evaluator asks it of EVERY
// agent (#8317): the liveness verdict is a cached read that a capture race
// or an undrawn indicator can leave stale through a whole tool call, so the
// agent's own between-turns frame must be on screen for a pause to proceed —
// never pause on absence of evidence.
//
// aider's evidence is its input prompt at the pane tail: aider is a stdio
// REPL, so a bare "> " cursor line is drawn only while it blocks on input —
// mid-turn the tail is streamed output or tool text. Tailing the last
// non-blank line (not a whole-pane substring like isReadyContent's) is the
// strictness: scrollback above keeps its old prompts harmlessly, while an
// echo of the submitted prompt is never the LAST line once output follows.
//
// codex's and devin's evidence is subtler because their input frames are NOT
// turn-exclusive — the "›"/"❭" composer is drawn while a turn runs (queued
// input is accepted). What separates between-turns from mid-turn is the
// in-flight chrome that accompanies the composer only during a turn —
// codex's "• Working (Ns • esc to interrupt)" or older bare hint, devin's
// "Thinking · Ns (esc twice to interrupt)". So: the agent's ready frame AND
// no submitted-turn indicator on screen. A stale Working row still answers
// busy — the safe direction (#5571 W11 lifecycle review).
//
// claude, opencode and amp are the same shape: their composer/frame stays
// drawn while a turn runs, so presence alone cannot answer — between-turns
// is the frame PLUS the absence of the in-turn chrome isWorkingContent
// matches. An agent mid permission dialog replaces the composer outright —
// no frame pair, no provable idle frame, refuse (the turn is parked
// mid-flight, not awaiting the next prompt). Agents with no provable idle
// frame — gemini and every unknown program — answer false.
func AwaitingInputContent(content, agent string) bool {
	switch agent {
	case tmux.ProgramCodex, tmux.ProgramDevin:
		return isReadyContent(content, agent) && !submittedTurnContent(content, agent)
	case tmux.ProgramClaude:
		lines := strings.Split(paneAnsiEscape.ReplaceAllString(content, ""), "\n")
		if _, _, ok := claudeComposer(lines); !ok {
			return false
		}
		return !isClaudeWorkingContent(content)
	case tmux.ProgramOpencode:
		lines, ruleIdx, ok := opencodeFrameLines(content)
		if !ok {
			return false
		}
		for _, line := range lines[ruleIdx+1:] {
			if opencodeWorkingIndicator.MatchString(line) {
				return false
			}
		}
		return true
	case tmux.ProgramAmp:
		rule, ok := ampFrameBottomRule(content)
		if !ok {
			return false
		}
		return !ampWorkingIndicator.MatchString(rule)
	case tmux.ProgramAider:
	default:
		return false
	}
	plain := paneAnsiEscape.ReplaceAllString(content, "")
	lines := strings.Split(plain, "\n")
	for j := len(lines) - 1; j >= 0; j-- {
		line := strings.TrimRight(lines[j], " \t")
		if line == "" {
			continue
		}
		return line == ">"
	}
	return false
}

// isDocTrustPrompt reports whether content shows the documentation-link trust
// dialog shared by aider/gemini (and surfaced by claude).
//
// The predicate now lives in session/tmux (DocTrustPromptPresent) and is shared
// with the dismissal path that types 'D'+Enter into the pane. The two had drifted
// — the dismissal matched the prose alone and injected keystrokes into ordinary
// agent output (#1952) — so they are one copy now. See DocTrustPromptPresent for
// why both substrings are load-bearing.
//
// This TIGHTENED the local predicate: it required only the prefix "Open
// documentation url", the shared one requires the dialog's full prose. That is the
// safe direction here. Readiness gates prompt delivery (task/start.go SendPrompt),
// so a false positive types the user's prompt into whatever is actually on screen
// — the #729 hazard the codex branch of isReadyContent documents above. A miss
// only costs a wait, and the real dialog carries the full prose regardless.
func isDocTrustPrompt(content string) bool {
	return tmux.DocTrustPromptPresent(content)
}
