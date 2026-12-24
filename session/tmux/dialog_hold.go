package tmux

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// claudeDialogHoldSettle is how long a Claude Code pane must show the same
// held dialog, byte for byte, before af says so (#7635). It is measured from
// the pane's last change.
//
// It is not a paint budget: the gate's own readers already tell a dialog still
// painting from a settled one. It is how long af stays quiet about a hold that
// may still resolve by itself. Every supported build measured paints its
// folder-trust dialog inside one 10ms capture sample (#7635's table), so ten
// seconds is hundreds of paints of headroom on a loaded box, ten of the
// daemon's one-second polls, and half the create path's attempt budget — a
// create that ends on a held dialog has had the notice for the second half of
// its wait.
const claudeDialogHoldSettle = 10 * time.Second

// DialogHoldKind is what kind of hold the gate is in, from a closed set. The
// text af shows for a hold is built from the kind and the pane's size and
// from nothing else, so no pane content and no peer's free text reaches it.
type DialogHoldKind string

const (
	// DialogHoldFolderUnreadable: the folder-trust dialog, in a shape af
	// cannot read as rows — a pane too small wraps or scrolls it.
	DialogHoldFolderUnreadable DialogHoldKind = "folder-unreadable"
	// DialogHoldFolderPartial: the folder-trust dialog, not provably whole —
	// a footer no supported build paints, or one only begun.
	DialogHoldFolderPartial DialogHoldKind = "folder-partial"
	// DialogHoldMCPUnreadable and DialogHoldMCPPartial: the same two holds on
	// one of the MCP server dialogs.
	DialogHoldMCPUnreadable DialogHoldKind = "mcp-unreadable"
	DialogHoldMCPPartial    DialogHoldKind = "mcp-partial"
	// DialogHoldRefused: a dialog af reads whole and still will not answer.
	DialogHoldRefused DialogHoldKind = "refused"
	// DialogHoldFirstRun: a first-run setup screen (theme picker, login
	// method, security notes) — af never answers it, whole or mid-paint.
	DialogHoldFirstRun DialogHoldKind = "first-run"
	// DialogHoldBypass: the bypass-permissions acceptance — its preselected
	// "No, exit" means an automated Enter must never confirm it.
	DialogHoldBypass DialogHoldKind = "bypass"
	// DialogHoldOther: any other hold, and any kind this build does not know.
	DialogHoldOther DialogHoldKind = "other"
	// The codex holds (#8341). DialogHoldCodexTrust: codex's folder-trust
	// screen in a shape af does not answer — still painting, cut short by
	// the pane, or a restricted variant with no row that grants trust.
	DialogHoldCodexTrust DialogHoldKind = "codex-trust"
	// DialogHoldCodexHooks: codex's startup review of the repository's
	// hooks. af never answers it: trusting hooks lets them run outside the
	// sandbox, which is the user's call or the launch command's
	// --dangerously-bypass-hook-trust.
	DialogHoldCodexHooks DialogHoldKind = "codex-hooks"
	// DialogHoldCodexApproval: codex asking to approve a command, an edit or
	// a permission mid-run. af never answers it and raises no notice for it
	// — it is the agent's ordinary question, not a launch dialog — but a
	// send refused into it names it.
	DialogHoldCodexApproval DialogHoldKind = "codex-approval"
	// DialogHoldClaudeMenu: a working Claude Code agent showing one of its
	// own pickers — its multiple-choice question, a permission prompt,
	// /model, /config (#8808). af never answers it and raises no notice for
	// it: the menu is the user's, often opened by them while attached. A
	// send refused into it names it, and the hold ends when the menu closes.
	DialogHoldClaudeMenu DialogHoldKind = "claude-menu"
	// DialogHoldCodexOther: any other codex screen the gate holds.
	DialogHoldCodexOther DialogHoldKind = "codex-other"
)

// dialogHoldSubjects is the whole vocabulary of a hold's subject.
var dialogHoldSubjects = map[DialogHoldKind]string{
	DialogHoldFolderUnreadable: "a folder-trust dialog it can't read",
	DialogHoldFolderPartial:    "a folder-trust dialog it can't prove whole",
	DialogHoldMCPUnreadable:    "an MCP server dialog it can't read",
	DialogHoldMCPPartial:       "an MCP server dialog it can't prove whole",
	DialogHoldRefused:          "a Claude Code dialog it won't answer on its own",
	DialogHoldFirstRun:         "a first-run setup screen it won't answer on its own",
	DialogHoldBypass:           "a bypass-permissions acceptance it won't answer on its own",
	DialogHoldOther:            "a Claude Code dialog it can't read",
	DialogHoldClaudeMenu:       "an open Claude Code menu or question it won't type into",
	DialogHoldCodexTrust:       "a Codex folder-trust screen it can't answer",
	DialogHoldCodexHooks:       "a Codex hooks review it won't answer on its own",
	DialogHoldCodexApproval:    "a Codex approval prompt it won't answer on its own",
	DialogHoldCodexOther:       "a Codex screen it can't read",
}

// DialogHoldAwaitsUser reports whether kind is a screen only a person (or the
// launch command's own opt-in) answers, which neither waiting nor a wider pane
// clears: codex's hooks review and approval prompt. A launch with nothing to
// deliver can leave one on screen for the user instead of spending its
// dismissal budget on it (#8341).
func DialogHoldAwaitsUser(kind DialogHoldKind) bool {
	return kind == DialogHoldCodexHooks || kind == DialogHoldCodexApproval || kind == DialogHoldClaudeMenu
}

// dialogHoldRaisesNotice reports whether a settled hold of kind becomes a
// notice. A codex approval prompt is the agent's ordinary mid-run question,
// which the session's own status already shows. A Claude Code menu is the
// user's own, or the agent's question to them (#8808).
func dialogHoldRaisesNotice(kind DialogHoldKind) bool {
	return kind != DialogHoldCodexApproval && kind != DialogHoldClaudeMenu
}

// KnownDialogHoldKind returns kind when it is one of the set, and
// DialogHoldOther for anything else — a kind from a newer peer included.
func KnownDialogHoldKind(kind DialogHoldKind) DialogHoldKind {
	if _, ok := dialogHoldSubjects[kind]; ok {
		return kind
	}
	return DialogHoldOther
}

// maxDialogHoldPaneSide bounds a pane dimension af will print.
const maxDialogHoldPaneSide = 9999

// DialogHoldSubject is what af is waiting on, built from the closed set: the
// kind's words and, when both dimensions are plausible, the pane size — "a
// folder-trust dialog it can't read (pane 60×12)".
func DialogHoldSubject(kind DialogHoldKind, width, height int) string {
	subject := dialogHoldSubjects[KnownDialogHoldKind(kind)]
	if width < 1 || height < 1 || width > maxDialogHoldPaneSide || height > maxDialogHoldPaneSide {
		return subject
	}
	return fmt.Sprintf("%s (pane %d×%d)", subject, width, height)
}

// dialogHoldLiveRemedy is the advice for a session that is still running, so
// its pane is there to answer. A failed create's pane is gone, and its error
// gives its own advice. A screen that awaits the user is not one a wider pane
// clears, so its advice is only to answer it.
const (
	dialogHoldLiveRemedy       = "Widen the pane, or answer it in the session's agent tab."
	dialogHoldLiveAnswerRemedy = "Answer it in the session's agent tab."
)

// DialogHoldReason is the hold as one line for a live session's attention
// signal, built from the same closed set.
func DialogHoldReason(kind DialogHoldKind, width, height int) string {
	remedy := dialogHoldLiveRemedy
	if DialogHoldAwaitsUser(KnownDialogHoldKind(kind)) {
		remedy = dialogHoldLiveAnswerRemedy
	}
	return "af is waiting on " + DialogHoldSubject(kind, width, height) + ". " + remedy
}

// DialogHoldCreateRemedy is the advice a create gives when its dismissal
// budget ran out on a hold of kind, in the repository repo ("" when unknown).
// The pane is torn down on that error, so it never says to answer the screen
// there. A wider pane is the remedy only when the pane cut the screen off: a
// screen of a shape af does not know yet holds at any size (#8801), and the
// worktree the create made is gone with the pane, so the way past it is the
// repository itself.
//
//   - A folder-trust dialog: trusting the repository once by hand clears it
//     for every worktree of it, as Claude Code 2.1.341 and later ask about
//     the repository from a worktree.
//   - An MCP server dialog: Claude Code records that answer for the folder it
//     was given in, which a later create's worktree is not, so only a pane
//     that cut the dialog off has a remedy.
//   - Any other screen: answer it once in the repository.
func DialogHoldCreateRemedy(kind DialogHoldKind, repo string) string {
	where := "the repository"
	if repo != "" {
		where = repo
	}
	switch KnownDialogHoldKind(kind) {
	case DialogHoldCodexHooks:
		return "create the session without a prompt and answer the review in its agent tab, or start codex with --dangerously-bypass-hook-trust, and retry"
	case DialogHoldCodexApproval, DialogHoldClaudeMenu:
		return "answer it in the session's agent tab and retry"
	case DialogHoldFolderPartial, DialogHoldFolderUnreadable:
		return "widen the pane or window if it cuts the dialog off; otherwise run claude once in " + where + ", trust it there, and retry"
	case DialogHoldMCPPartial, DialogHoldMCPUnreadable, DialogHoldCodexTrust:
		return "widen the pane or window if it cuts the dialog off, and retry"
	}
	return "start the agent once in " + where + " yourself, answer the screen there, and retry"
}

// DialogHoldSendHint is what a send refused into a hold of kind adds to "answer
// it in the session's agent tab, then resend", or "": the launch command's own
// opt-in for a screen a sandbox would otherwise stop on at every start.
func DialogHoldSendHint(kind DialogHoldKind) string {
	if KnownDialogHoldKind(kind) == DialogHoldCodexHooks {
		return "codex skips this review only when its command carries --dangerously-bypass-hook-trust"
	}
	return ""
}

// DialogHoldNotice says the trust gate has held a dialog it will not answer,
// on a pane that has not changed for claudeDialogHoldSettle. The gate still
// holds and still sends no key; the notice only makes the hold visible.
type DialogHoldNotice struct {
	Kind DialogHoldKind
	// Width and Height are the pane's size, zero when tmux did not report it.
	Width, Height int
	// Since is when the pane last changed.
	Since time.Time
	// Key names the held pane: its incarnation — the pane's process and the
	// moment its tmux session was created — and the hash and length of what
	// it shows. The same pane showing the same bytes has the same key in any
	// process that computes it, so a consumer that persists it can tell "the
	// hold I already flagged" from a new one across its own restart. A pane
	// started again, in this namespace or a fresh one where process ids
	// repeat, has another creation time and so another key. A notice is only
	// raised with the incarnation known, so the key is never empty.
	Key string
}

// Subject is what af is waiting on, with the pane size when known.
func (n DialogHoldNotice) Subject() string { return DialogHoldSubject(n.Kind, n.Width, n.Height) }

// Reason is the notice as one line for a live session's attention signal.
func (n DialogHoldNotice) Reason() string { return DialogHoldReason(n.Kind, n.Width, n.Height) }

// dialogHoldKey derives a held pane's key from its incarnation and what the
// recorder keeps of its capture.
func dialogHoldKey(incarnation string, sum [sha256.Size]byte, size int) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%d\x00", incarnation, size)
	h.Write(sum[:])
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// dialogHoldRecorder times one held pane. It keeps a hash and length of the
// last held capture, never the capture, and the pane incarnation a raised
// notice is bound to. The incarnation is read lazily — once, when the notice
// is raised, and once per settle time while the notice is up (#7648): a hold
// whose capture keeps changing costs no tmux call until it settles.
//
// mu is a leaf: every method takes it for a few assignments and returns. No
// tmux call and no gate decision runs under it.
type dialogHoldRecorder struct {
	mu     sync.Mutex
	sum    [sha256.Size]byte
	size   int
	pane   string // the incarnation the notice is bound to; "" until the pane is read
	since  time.Time
	notice *DialogHoldNotice
	// checked is when the pane's incarnation was last confirmed for a raised
	// notice. See recheckDue.
	checked time.Time
	// lastKind is the gate-clause kind of the currently held capture, kept on
	// every held poll — not only after settle — so a send that runs into the
	// hold can name what refused it without re-reading the pane (#8296).
	lastKind DialogHoldKind
}

// clear forgets the hold: the pane read clear, af sent a key, or a new pane
// process started.
func (r *dialogHoldRecorder) clear() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sum, r.size, r.pane = [sha256.Size]byte{}, 0, ""
	r.since, r.notice, r.checked = time.Time{}, nil, time.Time{}
	r.lastKind = ""
}

// holdKind returns the kind of the currently held capture, "" when the pane
// is not held (or the agent is not claude — see recordDialogHold).
func (r *dialogHoldRecorder) holdKind() DialogHoldKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastKind
}

// observe notes one held capture taken at now. A capture that differs from the
// last held one restarts the clock and withdraws any notice and any pane it
// was bound to. It returns when the pane last changed, whether this capture
// started the clock, and whether the notice is already raised.
func (r *dialogHoldRecorder) observe(now time.Time, sum [sha256.Size]byte, size int) (since time.Time, started, raised bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.since.IsZero() || r.sum != sum || r.size != size {
		r.sum, r.size, r.pane = sum, size, ""
		r.since, r.notice, r.checked = now, nil, time.Time{}
		return now, true, false
	}
	return r.since, false, r.notice != nil
}

// raise publishes the notice for the clock started at since, bound to the
// pane it was just read from. A pane already bound — by a recheck that found
// the pane replaced under an identical capture — that this read contradicts
// restarts the clock at now against what is there: its hold is a new one,
// with its own settle and its own key. An unknown incarnation raises nothing
// and binds nothing, so no notice ever carries a key that does not name a
// pane. It reports whether the notice went up.
func (r *dialogHoldRecorder) raise(now, since time.Time, pane paneIdentity, kind DialogHoldKind) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	incarnation := pane.incarnation()
	if !r.since.Equal(since) || r.notice != nil || incarnation == "" {
		return false
	}
	if r.pane != "" && r.pane != incarnation {
		r.pane, r.since = incarnation, now
		return false
	}
	r.pane = incarnation
	r.notice = &DialogHoldNotice{
		Kind: kind, Width: pane.width, Height: pane.height,
		Since: since, Key: dialogHoldKey(incarnation, r.sum, r.size),
	}
	r.checked = now
	return true
}

// recheckDue reports whether a raised notice's pane is due to be identified
// again: once per settle time. The capture's hash cannot tell a pane from
// another one respawned outside af that shows the same bytes, and a notice
// that outlived its pane would hand its key, and any dismissal made on it, to
// the replacement. Checking once per settle time bounds that to one settle,
// for one tmux call in ten of the daemon's polls.
func (r *dialogHoldRecorder) recheckDue(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.notice != nil && now.Sub(r.checked) >= claudeDialogHoldSettle
}

// recheck applies a fresh reading of the pane to a raised notice. The same
// incarnation confirms it. Another one withdraws the notice and restarts the
// clock at now against the pane that is there: its hold is a new one, with
// its own settle and its own key. An unknown incarnation proves nothing
// either way, so the notice stands and the next recheck asks again.
func (r *dialogHoldRecorder) recheck(now time.Time, pane paneIdentity) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.notice == nil {
		return
	}
	r.checked = now
	if incarnation := pane.incarnation(); incarnation != "" && incarnation != r.pane {
		r.pane, r.since, r.notice, r.checked = incarnation, now, nil, time.Time{}
	}
}

// current returns the raised notice, if any.
func (r *dialogHoldRecorder) current() (DialogHoldNotice, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.notice == nil {
		return DialogHoldNotice{}, false
	}
	return *r.notice, true
}

// DialogHoldNotice returns the notice for a dialog the trust gate has held on
// an unchanged pane past the settle time, or false. It takes only the
// recorder's own lock, so a reader never waits on pane input.
func (t *TmuxSession) DialogHoldNotice() (DialogHoldNotice, bool) {
	return t.dialogHold.current()
}

// HeldTrustSubject names what the trust gate is holding RIGHT NOW, from the
// last held poll's own reading — a capture-free lookup for a send that just
// refused into the hold and needs the reason without another tmux call
// (#8296). Empty when the pane is not held or the hold is not a claude or
// codex screen the readers named.
func (t *TmuxSession) HeldTrustSubject() string {
	kind := t.HeldDialogKind()
	if kind == "" {
		return ""
	}
	return DialogHoldSubject(kind, 0, 0)
}

// HeldDialogKind is the kind of what the trust gate is holding RIGHT NOW, ""
// when the pane is not held or the agent is not one whose holds are named.
func (t *TmuxSession) HeldDialogKind() DialogHoldKind {
	switch DetectAgentFromCommand(t.programCmd()) {
	case ProgramClaude, ProgramCodex:
		return t.dialogHold.holdKind()
	}
	return ""
}

// recordDialogHold runs after CheckAndHandleTrustPrompt has decided, with the
// capture it decided on. It never changes that decision and sends no key: it
// only times a hold. held is the gate's answer; keysBefore is dialogKeysSent
// from before the decision, so a poll in which af pressed a key counts as
// progress, not as a hold. Caller holds inputMu.
//
// The pane is identified lazily — once when a settled hold is raised, and
// once per settle time while a notice is up: a hold whose capture keeps
// changing costs no tmux call beyond the gate's own capture (#7648).
//
// liveMenu says the gate held through its live-menu clause (#8808), which
// claudeDialogHoldKind cannot tell from a launch dialog by the screen alone.
func (t *TmuxSession) recordDialogHold(content string, keysBefore uint64, held, liveMenu bool) {
	program := DetectAgentFromCommand(t.programCmd())
	if program != ProgramClaude && program != ProgramCodex {
		return
	}
	if !held || t.dialogKeysSent() != keysBefore {
		t.dialogHold.clear()
		return
	}
	now := claudeTrustNow()
	var kind DialogHoldKind
	switch {
	case program == ProgramCodex:
		kind = codexDialogHoldKind(content)
	case liveMenu:
		kind = DialogHoldClaudeMenu
	default:
		kind = claudeDialogHoldKind(claudeScreenOf(content))
	}
	if !dialogHoldRaisesNotice(kind) {
		// Named for a refused send, never timed: a notice another screen
		// raised before this one is withdrawn with the clock.
		t.dialogHold.clear()
		t.dialogHold.mu.Lock()
		t.dialogHold.lastKind = kind
		t.dialogHold.mu.Unlock()
		return
	}
	t.dialogHold.mu.Lock()
	t.dialogHold.lastKind = kind
	t.dialogHold.mu.Unlock()
	since, _, raised := t.dialogHold.observe(now, sha256.Sum256([]byte(content)), len(content))
	if raised {
		if t.dialogHold.recheckDue(now) {
			pane, _ := t.readPaneIdentity()
			t.dialogHold.recheck(now, pane)
		}
		return
	}
	if now.Sub(since) < claudeDialogHoldSettle {
		return
	}
	// The pane is read for the first time here: its incarnation goes into the
	// notice's key and its size into the notice. A failed read leaves the
	// incarnation unknown, and an unknown pane is never flagged: the next poll
	// reads again.
	pane, _ := t.readPaneIdentity()
	if !t.dialogHold.raise(now, since, pane, kind) {
		return
	}
	log.WarningLog.Printf(
		"session %q: af is waiting on %s, unchanged for %s; af holds and sends no key, and the session is flagged so someone can answer it (#7635)",
		t.sanitizedName, DialogHoldSubject(kind, pane.width, pane.height), now.Sub(since).Round(time.Second))
}

// claudeDialogHoldKind names the clause of CheckAndHandleTrustPrompt's Claude
// branch that held this screen. It asks the gate's own readers in the gate's
// own order, top to bottom, so the first clause that holds here is the one
// that held there. It reads; it decides nothing and sends nothing.
//
// Keep it in step with that branch: a clause added there belongs here, at the
// same position. A screen no clause claims reads DialogHoldOther.
func claudeDialogHoldKind(screen visibleText) DialogHoldKind {
	// First-run screens hold before every answerable dialog (#8296).
	switch claudeFirstRunScreenOf(screen) {
	case claudeFirstRunBypass:
		return DialogHoldBypass
	case claudeFirstRunSetup:
		return DialogHoldFirstRun
	}
	// A dialog af reads whole. It reached answerClaudeTrustPrompt and that
	// still held: a draft's rule under it, a refusal, a key still pending.
	if claudeTrustPromptPresent(screen) {
		return DialogHoldRefused
	}
	if claudeMCPDialogPartiallyRendered(screen) {
		return DialogHoldMCPPartial
	}
	switch claudeMCPServersPickerOf(screen) {
	case claudeMCPServersPartial:
		return DialogHoldMCPPartial
	case claudeMCPServersUnreadable:
		return DialogHoldMCPUnreadable
	}
	switch claudeMCPServerDialogOf(screen).verdict {
	case claudeMCPServerPartial:
		return DialogHoldMCPPartial
	case claudeMCPServerUnreadable:
		return DialogHoldMCPUnreadable
	}
	switch claudeFolderTrustDialogOf(screen) {
	case claudeFolderTrustPartial:
		return DialogHoldFolderPartial
	case claudeFolderTrustUnreadable:
		return DialogHoldFolderUnreadable
	}
	if claudeLegacyTrustDialogOf(screen) == claudeLegacyTrustPartial {
		return DialogHoldFolderPartial
	}
	if _, held := claudeMCPTrustTailOf(screen); held {
		return DialogHoldMCPUnreadable
	}
	if claudeMCPTrustPaintingOf(screen) {
		return DialogHoldMCPPartial
	}
	if match, held := claudeLaunchDialogRewrapOf(screen); held {
		switch match.kind {
		case claudeLaunchDialogReworded, claudeLaunchDialogLegacy:
			return DialogHoldFolderUnreadable
		case claudeLaunchDialogMCPServer:
			return DialogHoldMCPUnreadable
		}
		return DialogHoldOther // words the folder and MCP questions share
	}
	tail := claudeMCPServersTailOf(screen)
	switch tail {
	case claudeMCPServersTailWhole:
		return DialogHoldMCPUnreadable
	case claudeMCPServersTailBegun:
		// The footer still painting is a partial hold, the kind the
		// painting reader gives a begun row it can see (#7872 review, R2).
		return DialogHoldMCPPartial
	}
	if claudeMCPServersPaintingOf(screen) {
		return DialogHoldMCPPartial
	}
	if claudeFolderTrustPaintingOf(screen) || claudeLegacyTrustPaintingOf(screen) ||
		claudeFolderTrustQuestionPaintingOf(screen) {
		return DialogHoldFolderPartial
	}
	// A remnant names the folder-trust dialog only when the pane proves it is
	// that one. The end of a footer the MCP server dialog paints too falls
	// through to the generic subject (#7663).
	remnant := claudeLaunchDialogRemnantRead(screen)
	if remnant.folder {
		switch remnant.kind {
		case claudeLaunchDialogRemnantUnderGuide, claudeLaunchDialogRemnantFooterTail:
			return DialogHoldFolderUnreadable
		case claudeLaunchDialogRemnantPendingExit:
			// A footer row no supported build paints as the dialog's own.
			return DialogHoldFolderPartial
		}
	}
	if remnant.kind != claudeLaunchDialogRemnantNone {
		// A remnant the gate holds that af cannot name as the folder-trust
		// dialog's keeps the generic subject — the submit read below is the
		// gate's last of all (#7876 review, R2).
		return DialogHoldOther
	}
	if tail == claudeMCPServersTailSubmit {
		// The footer not yet begun is a partial hold — asked last, as the
		// gate asks it (#7873, #7876 review R2).
		return DialogHoldMCPPartial
	}
	return DialogHoldOther
}

// codexDialogHoldKind names what CheckAndHandleTrustPrompt's codex branch
// held on this capture, from the same readers. The screens are each the
// pane's last content, so at most one of them reads true; anything else the
// branch holds — the safety-buffering or update picker mid-answer, or a
// failed read — is DialogHoldCodexOther.
func codexDialogHoldKind(content string) DialogHoldKind {
	switch {
	case codexHooksReviewOf(content):
		return DialogHoldCodexHooks
	case codexApprovalOverlayOf(content):
		return DialogHoldCodexApproval
	case codexDirectoryTrustCompleteModal(content) != nil,
		codexDirectoryTrustTrailingRows(content),
		codexDirectoryTrustQuestionTail(content):
		return DialogHoldCodexTrust
	}
	return DialogHoldCodexOther
}

// paneIdentity is the pane's process, size, and its tmux session's creation
// time, as tmux reports them.
type paneIdentity struct {
	pid           string
	created       string
	width, height int
}

// incarnation names this run of the pane: its process and the moment its tmux
// session was created. A process id alone can recur — a re-provisioned
// sandbox starts a fresh PID namespace — and the creation time cannot recur
// with it. It is "" unless both are known.
func (p paneIdentity) incarnation() string {
	if p.pid == "" || p.created == "" {
		return ""
	}
	return p.pid + "@" + p.created
}

const paneIdentityFormat = "#{pane_pid} #{pane_width} #{pane_height} #{session_created}"

// readPaneIdentity asks tmux for the pane's process id, size and session
// creation time. On any failure it returns the zero identity: an unknown
// incarnation and no size.
func (t *TmuxSession) readPaneIdentity() (paneIdentity, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	output, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), paneIdentityFormat)
	if err != nil {
		return paneIdentity{}, err
	}
	fields := strings.Fields(string(output))
	if len(fields) != 4 {
		return paneIdentity{}, fmt.Errorf("unexpected pane identity %q", string(output))
	}
	var p paneIdentity
	if _, err := fmt.Sscanf(fields[1]+" "+fields[2], "%d %d", &p.width, &p.height); err != nil {
		return paneIdentity{}, fmt.Errorf("unexpected pane size %q", string(output))
	}
	p.pid, p.created = fields[0], fields[3]
	return p, nil
}
