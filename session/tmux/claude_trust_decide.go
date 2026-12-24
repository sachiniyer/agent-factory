package tmux

// claudeTrustAction is what the Claude branch of the trust-prompt handler
// does with one capture.
type claudeTrustAction int

const (
	// claudeTrustClear: no dialog af recognizes owns the pane.
	claudeTrustClear claudeTrustAction = iota
	// claudeTrustHold: a dialog is, or may be, on screen; af sends no key.
	claudeTrustHold
	// claudeTrustAnswer: a dialog af answers; answerClaudeTrustPrompt decides
	// which key, if any, after its own look-then-act checks.
	claudeTrustAnswer
)

// claudeTrustDecision is claudeTrustDecide's verdict. refuse, set only on a
// hold, writes the refusal the hold logs once; it sends no key.
type claudeTrustDecision struct {
	action   claudeTrustAction
	refuse   func(*TmuxSession)
	liveMenu bool
}

func claudeTrustHoldRefusing(refuse func(*TmuxSession)) claudeTrustDecision {
	return claudeTrustDecision{action: claudeTrustHold, refuse: refuse}
}

// claudeTrustDecide is the Claude branch's decision on one capture, as a pure
// function of the screen, the raw content and whether af is still launching
// the agent (#8671 survey, entry 3). handleTrustPromptLocked runs it on every
// poll and only then acts: a hold logs its refusal and sends nothing, an
// answer goes to answerClaudeTrustPrompt, and a clear resets the session's
// dialog memory. Being pure, it lets the tests sweep thousands of enumerated
// frames through the exact decision the handler makes, once each, instead of
// driving the whole handler over several polls per frame.
func claudeTrustDecide(screen visibleText, content string, launching bool) claudeTrustDecision {
	// First-run screens hold before every answerable dialog: a fresh config
	// dir's theme/login/security screens and the bypass-permissions
	// acceptance are all screens af never answers — "No, exit" is the
	// bypass dialog's preselected row, and an automated Enter must never
	// confirm it (#8296). The scope seed prevents them; this clause is the
	// fail-closed net when the seed missed or the flow changed.
	if verdict := claudeFirstRunScreenOf(screen); verdict != claudeFirstRunNone {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	if claudeTrustPromptPresent(screen) {
		// A composer's closing rule under the dialog's footer: the dialog
		// is in a draft whose prompt the pane is too short to show. Hold,
		// and send nothing (#7464).
		if claudeComposerRuleUnderDialog(screen) {
			return claudeTrustHoldRefusing(func(t *TmuxSession) { t.refuseClaudeDialogInADraft() })
		}
		// NOT a bare Enter. Claude Code 2.1.257 made "No, exit" the
		// preselected option of the folder-trust dialog, so the Enter this
		// branch used to send chose to QUIT the agent (#3579).
		// answerClaudeTrustPrompt reads the pane, moves the cursor onto the
		// affirmative row by label, and confirms only what it has seen
		// selected — the same look-then-act contract the codex branch below
		// already keeps.
		return claudeTrustDecision{action: claudeTrustAnswer}
	}
	// The MCP trust modal is NOT atomic: Claude Code paints the question and
	// options before it paints the "Enter to confirm" footer, so a capture
	// taken mid-paint shows the question without the footer.
	// claudeTrustPromptPresent requires the complete modal structure, so it
	// returns false for a partially rendered frame. Without this guard, that
	// false falls through to the return false below, and
	// task.DismissTrustPrompt treats it as "pane is clear" — the prompt is
	// delivered directly into the live but partially painted MCP picker.
	//
	// Requiring the confirmed structure to send a key is correct. Requiring
	// the confirmed structure to PROCEED is not: "I could not confirm a trust
	// prompt" and "there is definitely no trust prompt" are different answers
	// and must not map to the same return value. The MCP question appearing
	// on screen is enough to hold; the folder-trust handler already has
	// settling logic for the same reason.
	if claudeMCPDialogPartiallyRendered(screen) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// The 2.1.322 MCP-server dialog is painted top-down too. A frame that is
	// a proper prefix of it — preamble, body, some of the options, no footer
	// yet — holds the same way (#7163). So does the dialog in a shape af
	// cannot read, such as a pane narrow enough that Claude Code wraps its
	// rows: hold, say why once, and send nothing.
	// The multi-server picker (#7166) holds the same way while painting,
	// and when it is plainly on screen but af cannot read it.
	switch claudeMCPServersPickerOf(screen) {
	case claudeMCPServersPartial:
		return claudeTrustDecision{action: claudeTrustHold}
	case claudeMCPServersUnreadable:
		return claudeTrustHoldRefusing(func(t *TmuxSession) {
			t.refuseClaudeMCPServers("its rows do not read as the picker af knows (a pane too narrow, or a server name too long, wraps them)")
		})
	}
	switch claudeMCPServerDialogOf(screen).verdict {
	case claudeMCPServerPartial:
		return claudeTrustDecision{action: claudeTrustHold}
	case claudeMCPServerUnreadable:
		return claudeTrustHoldRefusing(func(t *TmuxSession) {
			t.refuseClaudeMCPServer("its rows do not read as the dialog af knows (a pane too narrow for them wraps them)")
		})
	}
	// The reworded folder-trust dialog holds the same two ways (#7271):
	// while Claude Code paints it, and when af cannot read it as rows —
	// a pane narrow enough that Claude Code wraps its question. Before,
	// either one matched no clause, the pane read clear, and the create
	// typed its prompt into the modal. It also holds while it shows a row
	// it does not paint, such as a footer swapped by one Ctrl-C, unless the
	// agent's composer below it shows the dialog is only quoted (#7275
	// review).
	switch claudeFolderTrustDialogOf(screen) {
	case claudeFolderTrustPartial:
		return claudeTrustDecision{action: claudeTrustHold}
	case claudeFolderTrustUnreadable:
		return claudeTrustHoldRefusing(func(t *TmuxSession) { t.refuseTrustPicker(claudeFolderTrustUnreadablePicker(screen)) })
	}
	// The legacy folder-trust dialog is not atomic either: Claude Code
	// paints its question, then its body, then its options one row at a
	// time. claudeLegacyTrustDialogOf reports a frame that is a proper
	// prefix of the dialog — or a complete one whose cursor is not on Yes —
	// as partial: hold without a key, never report the pane clear.
	if claudeLegacyTrustDialogOf(screen) == claudeLegacyTrustPartial {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// The old single-server MCP modal, in a shape no clause above reads:
	// its footer under one of its own option rows, and no composer below.
	// A pane too short scrolls its question off, one too narrow wraps it,
	// and either way Enter would land on its preselected Yes (#7306). Asked
	// last, so it turns a clear pane into a hold and changes nothing else.
	if tail, held := claudeMCPTrustTailOf(screen); held {
		return claudeTrustHoldRefusing(func(t *TmuxSession) { t.refuseClaudeMCPTrustTail(tail) })
	}
	// The same modal while Claude Code is still painting it, on a pane
	// narrow enough to wrap its preamble or question (#7330). Asked last
	// too: it only turns a clear pane into a hold.
	if claudeMCPTrustPaintingOf(screen) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// A folder-trust dialog, reworded or legacy, or the 2.1.322 MCP server
	// dialog (#7364), that the pane ends with a part of, read with its
	// whitespace removed so that no wrap point matters (#7346). Asked last
	// of all: it only turns a clear pane into a hold.
	if match, held := claudeLaunchDialogRewrapOf(screen); held {
		return claudeTrustHoldRefusing(func(t *TmuxSession) { t.refuseClaudeLaunchDialog(match) })
	}
	// The multi-server picker by its own trailing rows: its footer the
	// last content, whole or only begun, under its "Enable selected" row,
	// with or without its header (#7463, #7870). A pane too short scrolls
	// the header off, and one too narrow wraps the footer; either way the
	// picker clauses above, which read it from its header down, declined
	// it. Asked last too: it only turns a clear pane into a hold. A begun
	// footer holds silently, as painting, the way the painting reader
	// below holds a begun row — the refusal is for the whole-footer read,
	// where the pane may stay (#7872 review, R2).
	tail := claudeMCPServersTailOf(screen)
	switch tail {
	case claudeMCPServersTailWhole:
		return claudeTrustHoldRefusing(func(t *TmuxSession) {
			t.refuseClaudeMCPServers("the pane shows its footer under its \"Enable selected\" row, but not the picker whole (a pane too short scrolls its header off, one too narrow wraps its footer)")
		})
	case claudeMCPServersTailBegun:
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// The multi-server picker while Claude Code paints it, read from its
	// header down (#7504): under a composer an earlier Claude left above
	// it, with a row only begun, or with its header or a server name
	// wrapped. The grammar above declined each one. Asked last too: it
	// only turns a clear pane into a hold.
	if claudeMCPServersPaintingOf(screen) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// The reworded folder-trust dialog while Claude Code paints it, read
	// from its head down (#7505): its title and path before the question
	// is whole, or an option row begun, or cut short by a narrow pane, that
	// the grammar above took for a composer. Asked last too: it only turns
	// a clear pane into a hold.
	if claudeFolderTrustPaintingOf(screen) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// The legacy folder-trust dialog while Claude Code paints its option
	// rows (#7584): the cursor row or the No row only begun, which the
	// grammar above took for a draft or for rows the dialog never paints.
	// Asked last too: it only turns a clear pane into a hold.
	if claudeLegacyTrustPaintingOf(screen) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// The reworded folder-trust dialog's question while Claude Code
	// paints it with no title above it (#7585): a pane too short scrolls
	// the title off, and nothing above anchored the sentence begun. Asked
	// last too: it only turns a clear pane into a hold.
	if claudeFolderTrustQuestionPaintingOf(screen) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// A folder-trust dialog, reworded or legacy, that a pane shows only a
	// remnant of (#7618): its guide row, what a pane too narrow or too
	// short leaves of its option rows, and its footer; or the dialog with
	// an exit notice where its footer was. Asked last of all: it only
	// turns a clear pane into a hold.
	if remnant := claudeLaunchDialogRemnantRead(screen); remnant.kind != claudeLaunchDialogRemnantNone {
		return claudeTrustHoldRefusing(func(t *TmuxSession) { t.refuseClaudeLaunchDialogRemnant(remnant) })
	}
	// One paint instant before the picker's footer begins: the pane's
	// last content is the "Enable selected" row itself — whole, begun, or
	// begun only as far as its ❯ cursor — under the picker's own rows or
	// the pane's top edge (#7873, #7876 review R1). Asked last of all, so
	// a frame a clause above already holds — a folder-trust remnant among
	// them — keeps that clause's own kind and refusal (#7876 review, R2).
	// Held silently, as painting, the way the begun-footer read is.
	if tail == claudeMCPServersTailSubmit {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	// Any other dialog with a picker footer under a ❯ option block: a
	// rewording no reader above knows (#8801), or, once the launch is
	// over, the agent's own question, a permission prompt, /model,
	// /config or another menu (#8808). Either way it holds and sends no
	// key, so no send types into it and no Enter picks its highlighted
	// row. Asked last of all: it only turns a clear pane into a hold.
	//
	// While af launches the agent it is a launch dialog af cannot read,
	// refused once in the log and, settled, raised as a notice. After the
	// input box has been seen, or on a pane af did not launch, it is the
	// menu the user or the agent opened: held under DialogHoldClaudeMenu,
	// which logs nothing and raises no notice, so a menu the user opened
	// never marks the session as needing them. Each check reads a fresh
	// capture, so the hold ends with the menu.
	if launching {
		if title, held := claudeUnknownDialogOf(screen); held {
			return claudeTrustHoldRefusing(func(t *TmuxSession) { t.refuseClaudeUnknownDialog(title) })
		}
	} else if claudeLiveMenuOf(screen) {
		return claudeTrustDecision{action: claudeTrustHold, liveMenu: true}
	}
	// The folder-trust dialog on a pane too small for more than its
	// footer's end and the "Trusting:" row under it, which only 2.1.353
	// and later paint there. Read from the pane as painted, before that
	// row is set aside for the footer readers.
	if claudeTrustingUnderFooterEnd(visibleTextOf(content)) {
		return claudeTrustDecision{action: claudeTrustHold}
	}
	return claudeTrustDecision{action: claudeTrustClear}
}
