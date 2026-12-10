package tmux

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"time"

	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/log"
)

// pasteDeliveryMaxWait bounds how long the submit path waits for a pasted prompt
// to appear in the pane before sending Enter, and pasteDeliveryPollInterval is
// how often it re-checks. They are package vars so tests can tighten them. The
// defaults confirm an idle pane in a single poll (well under the old fixed
// 500ms) while still tolerating a pane that is mid-render and drains slower than
// 500ms — the exact case that stranded prompts (#1982).
var (
	pasteDeliveryMaxWait      = 2 * time.Second
	pasteDeliveryPollInterval = 50 * time.Millisecond
	// Indirected so tests can advance delivery polls without asking the scheduler
	// to fit several goroutine wakeups inside a compressed wall-clock window.
	pasteDeliveryNow   = time.Now
	pasteDeliverySleep = time.Sleep
	// emptyPromptDrain is the fallback for a prompt that normalizes to nothing,
	// where there is no text to positively confirm. It keeps the ORIGINAL 500ms
	// drain rather than silently shortening it.
	emptyPromptDrain = 500 * time.Millisecond
	// redeliverAfterAbsentDelay is how long SendKeysCommandObserved waits before
	// its one automatic redelivery of an observed-absent prompt (#3293).
	// Seconds-scale on purpose: observed-absent clusters on a pane that was busy
	// mid-render (#1982), so a millisecond-scale retry re-enters the very render
	// that just stranded the first paste. A package var so tests can tighten it.
	redeliverAfterAbsentDelay = 5 * time.Second
	// strandedSubmitGrace is how long the submit path waits after Enter before
	// checking whether the draft is still staged in the composer — the #4200
	// case, where a composer still rendering the paste absorbs Enter and the
	// prompt sits unsubmitted. Long enough for a healthy submit to clear the
	// composer on a busy render; short enough that a create barely notices it.
	strandedSubmitGrace = 800 * time.Millisecond
	// strandedSubmitSettle is the shorter wait after the one remedy Enter,
	// before deciding whether that keystroke submitted the staged draft.
	strandedSubmitSettle = 350 * time.Millisecond
)

// minDistinctiveFragment is the shortest payload fragment treated as
// self-evidently prompt-specific. A very short prompt ("ok", "y") yields text
// that unrelated pane churn could plausibly emit, so a single completion
// sighting is weak evidence and cannot serve as a render witness. Below this
// length the delivery check additionally requires the completion to be seen in
// TWO consecutive captures, so a one-frame coincidence cannot confirm delivery
// early and let Enter race the paste after all.
const minDistinctiveFragment = 8

// deliveryOutcome keeps two different kinds of uncertainty separate. "The pane
// did not show the prompt" is an observed absence only when the terminal capture
// proves THIS payload began rendering but its completion tail did not. A
// readable collapsed/composer frame means the paste command completed but its
// content was unverified; a failed capture means confirmation itself was
// unavailable.
// Neither may manufacture a negative or a delivered result.
type deliveryOutcome int

const (
	// deliveryObservedLanded: the pasted text was observed to arrive.
	deliveryObservedLanded deliveryOutcome = iota
	// deliveryObservedAbsent: capture succeeded at the deadline, a new prefix
	// from this exact prompt was rendered, and its completion tail was not. This
	// is the genuine #1982 signal and must stay loud.
	deliveryObservedAbsent
	// deliveryObservedUnverified: the terminal capture succeeded but never
	// rendered enough prompt-specific evidence to verify the paste. If the later
	// Enter command also succeeds, only those transport facts may be reported.
	deliveryObservedUnverified
	// deliveryCouldNotObserve: the terminal capture failed, so confirmation
	// itself was unavailable.
	deliveryCouldNotObserve
)

// deliveryObservation keeps the classification and the exact terminal pane
// frame together. An observed-absent diagnostic must print the same evidence
// that authorized the decision, not recapture after Enter and describe a newer,
// unrelated frame (#2255/#2266).
type deliveryObservation struct {
	outcome deliveryOutcome
	pane    string
}

// deliveryProbe binds every observation to one payload. completion is the
// suffix whose appearance proves the whole paste drained; renderWitness is a
// disjoint prefix whose appearance proves the pane DID render this payload and
// can therefore support a terminal negative when completion is still absent.
// payload is the whole normalized text and baselineText the normalized baseline
// frame; the positional newest-render check reads them (#4884), and the #4200
// staged-draft remedy reads baselineText to bind its evidence to this paste.
// Baselines
// prefer the capture after the pre-submit clear (and conservatively
// fall back to the pre-clear frame if that capture fails), so old prompt text
// in scrollback cannot be mistaken for evidence from this paste. If neither
// capture succeeds, baselineCaptured stays false and no count comparison may
// claim either positive delivery or terminal absence.
type deliveryProbe struct {
	baselineCaptured      bool
	completion            string
	completionBaseline    int
	renderWitness         string
	renderWitnessBaseline int
	payload               string
	baselineText          string
	// pasteRunes and pasteLines are this payload's own size in the units the
	// collapsed-paste chips declare ("[Pasted Content N chars]", "[Pasted text
	// #k +N lines]"). The #4200 remedy's chip binding uses them to exclude a
	// chip drawn by a concurrent user paste: a chip whose declared size is not
	// this payload's cannot be ours (#4530 review).
	pasteRunes int
	pasteLines int
}

// pasteBufferSeq makes each bracketed-paste buffer name unique per call so two
// concurrent deliveries to the same session can never race on a shared tmux
// buffer (load-buffer overwrite between another call's load and paste). The
// daemon op-lock usually serializes same-session deliveries, but the submit
// path releases the instance lock before these tmux calls, so it must not
// assume serialization.
var pasteBufferSeq atomic.Uint64

// pasteBufferProcessToken uniquely identifies THIS process within a tmux server.
// tmux buffers are server-scoped, and the seq counter above is process-local, so
// two af processes sharing a server and a session name would otherwise mint the
// SAME buffer name — letting one process's load-buffer clobber the other's
// pending buffer, or (with the #1536 failure cleanup) one process's delete-buffer
// remove the other's buffer and lose its prompt. The PID is unique among
// concurrently-live processes, which is exactly the collision window, so keying
// the name on it makes cross-process collision impossible. Resolved once at
// startup.
var pasteBufferProcessToken = fmt.Sprintf("%d", os.Getpid())

// pasteBufferName builds the per-call unique tmux paste-buffer name. It is keyed
// on the process token (cross-process uniqueness on a shared, server-scoped tmux
// buffer namespace), the sanitized session name, and a process-local sequence
// (intra-process uniqueness across concurrent deliveries to the same session).
func pasteBufferName(processToken, sanitizedName string, seq uint64) string {
	return fmt.Sprintf("af_paste_%s_%s_%d", processToken, sanitizedName, seq)
}

// sendKeysPasteBuffer delivers text to the pane through a BRACKETED tmux paste
// buffer (`load-buffer` + `paste-buffer -p`) and then sends Enter to submit.
// Text is streamed via stdin rather than an argv argument so arbitrarily large
// prompts are not bounded by ARG_MAX.
//
// The paste MUST be bracketed (`-p`), for every pane. A plain paste is delivered
// to the application as ordinary KEYSTROKES, indistinguishable from typing, so an
// agent whose composer is modal executes the prompt as EDITOR COMMANDS instead of
// inserting it as text (#1956). With claude's `editorMode: "vim"` the composer
// rests in NORMAL mode, where a prompt beginning "status check…" loses its leading
// `s` to the substitute command, and one beginning "deploy…" runs `d` as the delete
// operator — the prompt mangles the box rather than filling it. Bracketing tells the
// application the bytes are pasted data, not commands. It also stops every `\n` in a
// multi-line prompt from acting as its own Enter, which submitted long prompts in
// fragments.
//
// Unconditional is safe: tmux only emits the bracketed-paste markers when the
// application has itself requested the mode (DECSET 2004), so `-p` is a literal
// no-op for panes that never enabled it. Panes that DO enable it (bash/readline,
// and the agent composers) are precisely the ones that must not be typed at.
// Codex reached this path first for a different reason — its paste-burst detection
// needs an explicit end-of-paste marker before the trailing Enter counts as a
// submit (#1254/#1256) — and keeps working unchanged; it was never special, it was
// just the only agent whose breakage was loud enough to notice.
//
// The middle return value is the evidence an automatic redelivery needs
// (#3293). It is non-nil exactly when the status is PromptNotDelivered, which
// this path reports only when absence held through the post-Enter boundary
// frame; an observed-absent attempt whose boundary frame cannot prove absence
// is reported as sent-unverified instead (#4884).
//
// redelivery marks the one automatic retry (#3293): it additionally requires
// THIS attempt's own pre-paste clear to leave a provably empty composer
// (composerProvenEmpty) before the paste — the clear is the entire reason an
// automatic retry is safe by construction, and on a composer it cannot clear
// the second paste would land behind whatever draft or strand survived and
// fuse the prompt with it (#8216). A frame that cannot prove emptiness —
// leftover text, a composer that cannot be located, a failed post-clear
// capture — withholds the paste: the delivery reports sent-unverified and the
// first attempt's staged evidence is kept rather than doubled over. The first
// attempt is unaffected: its pre-paste clear stays unconditional best-effort,
// and a failed clear must never block a paste the user just asked for.
func (t *TmuxSession) sendKeysPasteBuffer(text string, redelivery bool) (PromptDeliveryStatus, *absenceProof, error) {
	// A per-call unique buffer name: two concurrent deliveries to the same
	// session must not share a buffer, or one call's load-buffer could overwrite
	// the other's content between its load and paste and corrupt the submit. The
	// process token additionally keeps two af processes on a shared tmux server
	// from colliding on the same server-scoped buffer name.
	//
	// The invariant is that EVERY exit path below disposes of this buffer, because
	// buffers are server-scoped and outlive the session: `paste-buffer -d` on the
	// success path, and an explicit best-effort `delete-buffer` on each of the two
	// failure paths. This comment used to say only that `-d` meant "buffers never
	// accumulate" — true of a successful paste and false of both failures, which is
	// how the load-side leak (#2958) stayed invisible after the paste-side one
	// (#1536) was fixed. State the property that has to hold on every path, not the
	// one mechanism that delivers it on one of them.
	buf := pasteBufferName(pasteBufferProcessToken, t.sanitizedName, pasteBufferSeq.Add(1))

	probe := newDeliveryProbe(text)

	// Load the payload BEFORE touching the live composer. A load failure means
	// there is nothing we can deliver, so clearing first would destroy a user's
	// draft and then return without replacing it (#2178 review). Streaming via
	// stdin also avoids ARG_MAX for arbitrarily large prompts.
	loadCtx, loadCancel := tmuxTimeoutContext()
	err := runTmuxBoundedStdin(loadCtx, t.cmdExec, strings.NewReader(text), "load-buffer", "-b", buf, "-")
	loadTimedOut := loadCtx.Err() != nil
	loadCancel()
	if err != nil {
		// A failed load can still have CREATED the buffer. `load-buffer -` consumes
		// stdin incrementally, so a read error part-way through — or a timeout that
		// kills the command mid-write — leaves a partially-filled buffer behind. Since
		// buffers are server-scoped they outlive the session, so every failed submit
		// strands another one: the same unbounded leak #1536 closed on the paste side,
		// reached through the other half of the two-step paste (#2958).
		//
		// Bounded, for the paste path's reason: the cleanup for a load that failed
		// against a WEDGED server must not itself wedge on that server and undo the
		// bound above.
		//
		// Deleting here is unconditionally safe. pasteBufferName mints a name unique to
		// this call (per-process token + atomic seq), so this can only ever remove the
		// buffer THIS call loaded — never a concurrent delivery's pending one.
		delCtx, delCancel := tmuxTimeoutContext()
		derr := t.runTmuxBounded(delCtx, "delete-buffer", "-b", buf)
		delCancel()
		if derr != nil {
			// WARNING, not the ERROR its paste-side twin uses, and the difference is
			// deliberate. After a SUCCESSFUL load the buffer certainly exists, so
			// failing to delete it is surprising. Here the load failed, so the buffer
			// may never have been created at all — tmux answers `no buffer <name>` and
			// exits non-zero — and that is the expected outcome, not a fault. Logging it
			// at ERROR would cry wolf on the common case of this very path.
			log.WarningLog.Printf("could not delete paste buffer %q after a failed load (it may never have been created): %v", buf, derr)
		}
		if loadTimedOut {
			return PromptCouldNotConfirm, nil, fmt.Errorf("%w: load-buffer after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		return PromptCouldNotConfirm, nil, t.submitCommandError("load-buffer", "error loading paste buffer", err)
	}

	// Clear any draft stranded in the composer BEFORE this paste (#2070/#1982
	// half b). A prior send whose Enter never took leaves its full text sitting in
	// the composer; without a clear, this paste appends to it and the receiver
	// gets STRANDED-DRAFTNEW-PROMPT — one lost Enter silently corrupts the NEXT
	// instruction. #2065 closed the pixel-inference routes as unsound (an agent
	// echoes its prompt, an echo-off pane writes to a file — "not on screen" is
	// not "not submitted"), so we do NOT try to detect whether a strand exists:
	// that check cannot be made soundly from pane content. We clear
	// unconditionally instead, which asserts nothing about the pane. The captures
	// around the clear are for the LOG only (noteClearedComposerContent) — nothing
	// is gated on them — and the post-clear pane doubles as the delivery baseline
	// below. The log itself requires an exact visible removal; an arbitrary pane
	// redraw is not evidence that the composer held a draft (#2225).
	//
	// Clearing unconditionally is only safe because the clear keystroke is inert
	// on a BUSY pane: see clearComposerDraft for why it is C-u and explicitly NOT
	// Escape, which is the agents' INTERRUPT key and would abort a running turn on
	// every scheduled delivery.
	//
	// Cost: this is one capture more than the single (tail-conditional) baseline
	// capture it replaces, and both are unconditional. Each is bounded by
	// tmuxCommandTimeout, so against a WEDGED server the delivery path can now
	// stall one extra bound before giving up. That is the price of recording a
	// demonstrably non-empty clear; if it ever matters, the `before` capture is
	// the droppable half (it feeds only the log, never the baseline).
	priorTail := t.lastPastedTail
	before, beforeOK := t.capturePaneForDelivery()
	beforeCursor, beforeCursorOK := paneCursorState{}, false
	if beforeOK {
		beforeCursor, beforeCursorOK = t.previousPasteCursor(before, priorTail)
	}
	t.clearComposerDraft()
	after, afterOK := t.capturePaneForDelivery()
	afterCursor, afterCursorOK := paneCursorState{}, false
	if beforeCursorOK && afterOK {
		var err error
		afterCursor, err = t.readPaneCursorState()
		afterCursorOK = err == nil
	}
	noteClearedComposerContent(
		t.sanitizedName,
		priorTail,
		composerClearObservation{pane: before, cursor: beforeCursor, cursorKnown: beforeCursorOK},
		composerClearObservation{pane: after, cursor: afterCursor, cursorKnown: afterCursorOK},
	)

	// Baseline the pane AFTER the clear but BEFORE the paste so the post-paste
	// check waits for the prompt's tail to newly APPEAR (a count increase), not
	// merely be present: the daemon re-delivers the same prompt after a limit
	// resume (#1146), so an identical tail could already be on screen. Baselining
	// post-clear is also what lets a re-delivery whose prior attempt stranded an
	// identical tail still confirm — the clear removed that copy, so the tail
	// genuinely re-appears.
	switch {
	case afterOK:
		probe = probe.withBaseline(after)
	case beforeOK:
		// A failed post-clear capture must not erase the usable pre-clear
		// baseline. Reusing it is conservative: content the clear removed can
		// only make confirmation harder, never create a false success.
		probe = probe.withBaseline(before)
	}

	// The redelivery pastes only into a composer THIS attempt's pre-paste
	// clear left provably empty (#8216): that clear is the entire reason an
	// automatic retry is safe by construction, and on a composer it cannot
	// clear — a vim-NORMAL composer resting where C-u is inert, a modal
	// picker — the second paste would land behind the surviving draft and
	// strand, fusing the prompt with them. The post-clear frame captured
	// above is what must carry the proof; a capture that failed, a composer
	// that cannot be located, and any leftover text all withhold the paste,
	// and the delivery reports sent-unverified while the first attempt's
	// staged evidence stays in place. This can only ever remove a
	// redelivery — the pre-clear fallback baseline keeps its conservative
	// role below, never authorizing a retry the composer did not clear.
	if redelivery {
		empty, why := false, "the post-clear pane could not be captured"
		if afterOK {
			empty, why = composerProvenEmpty(after)
		}
		if !empty {
			// The buffer loaded above is server-scoped, so free it exactly
			// as the paste-failure path does.
			delCtx, delCancel := tmuxTimeoutContext()
			derr := t.runTmuxBounded(delCtx, "delete-buffer", "-b", buf)
			delCancel()
			if derr != nil {
				log.ErrorLog.Printf("failed to delete paste buffer %q after the withheld redelivery: %v", buf, derr)
			}
			log.WarningLog.Printf("submit: withholding redelivery to session %q and reporting sent-unverified: its own pre-paste clear did not leave a provably empty composer — %s — so a second paste could fuse the prompt with uncleared text (#8216)",
				t.sanitizedName, why)
			return PromptSentUnverified, nil, nil
		}
		log.WarningLog.Printf("submit: redelivering prompt to session %q once after %s; delivery was observed absent through the submit boundary, the stranded render stood still through the wait, and the pre-paste clear makes redelivery safe (#3293)",
			t.sanitizedName, redeliverAfterAbsentDelay)
	}

	// `-d` deletes the buffer after pasting, `-p` brackets it (see the doc
	// comment: prompts are pasted DATA, never keystrokes), and `=` forces an
	// exact session match so input never reaches a prefix-matched sibling
	// session (#1006).
	pasteCtx, pasteCancel := tmuxTimeoutContext()
	pasteErr := t.runTmuxBounded(pasteCtx, "paste-buffer", "-d", "-p", "-b", buf, "-t", ExactTarget(t.sanitizedName))
	pasteTimedOut := pasteCtx.Err() != nil
	pasteCancel()
	if pasteErr != nil {
		// `-d` only deletes the buffer once the paste succeeds; a failed paste
		// would otherwise strand the named buffer, and tmux buffers are
		// server-scoped (they outlive the session), so each failed submit would
		// leak one buffer unbounded. Best-effort delete it before returning —
		// bounded too, or the cleanup for a wedge-failed paste would itself wedge
		// on the same server and undo the bound we just added.
		delCtx, delCancel := tmuxTimeoutContext()
		derr := t.runTmuxBounded(delCtx, "delete-buffer", "-b", buf)
		delCancel()
		if derr != nil {
			log.ErrorLog.Printf("failed to delete paste buffer %q after paste error: %v", buf, derr)
		}
		if pasteTimedOut {
			return PromptCouldNotConfirm, nil, fmt.Errorf("%w: paste-buffer after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		return PromptCouldNotConfirm, nil, t.submitCommandError("paste-buffer", "error pasting buffer", pasteErr)
	}
	// Remember only a payload tmux actually accepted. Reusing the delivery
	// probe's exact completion suffix keeps one source of truth for what tmux was
	// asked to render. On the next submit it is provenance that distinguishes
	// prior pasted input from a spinner, footer, or unrelated pane redraw.
	// inputMu owns the field.
	t.lastPastedTail = probe.completion

	// Confirm the paste actually LANDED in the pane before sending Enter, instead
	// of sleeping a fixed 500ms and hoping it drained. Enter is a separate
	// `send-keys`, and when it overtakes an as-yet-undrained paste it either
	// truncates the command or — on a bracketed-paste composer that has not yet
	// processed the `\x1b[201~` end-of-paste marker — is absorbed as a literal
	// newline, stranding the prompt in the composer unsubmitted while the send
	// still reports success (#1982). The fixed sleep undershot precisely when the
	// pane was mid-render (a spinner/animation shortly after a turn), which is
	// where the strands clustered. Waiting for the pasted tail to appear ties the
	// Enter to observed delivery: it returns as soon as the paste is visible
	// (usually well under the old 500ms) and, on the rare pane where capture
	// cannot confirm it, falls back to sending Enter after the cap so delivery is
	// never worse than the old blind sleep.
	observation := t.waitForPasteDelivered(probe)

	// Submit and capture the delivery boundary in one tmux command queue. tmux
	// executes the capture immediately after enqueueing Enter, before returning
	// to service pane output, so the captured frame includes delivery-driven
	// composer state but cannot swallow a response that completes before the next
	// daemon poll.
	boundary, boundaryGrid, boundaryOK, err := t.sendEnterAndCaptureBoundary()
	if err != nil {
		return PromptCouldNotConfirm, nil, err
	}
	if boundaryOK {
		t.seedDeliveryBaseline(boundary)
	} else {
		t.deferDeliveryBaseline()
	}

	// Enter is fire-and-forget: a composer still rendering the paste can absorb
	// it as a literal newline, leaving the whole prompt staged but unsubmitted
	// while the observation above already reads landed (#4200). The remedy looks
	// once more after a short grace and sends ONE more Enter — never a re-paste —
	// only when that Enter provably submits the same draft our first Enter was
	// sent to submit; remedyStrandedSubmit states the property.
	var boundaryText string
	var bound stagedEvidence
	if boundaryOK {
		boundaryText = normalizeDelivery(xansi.Strip(boundary))
		bound = probe.boundEvidence(boundaryText, boundaryGrid)
	}
	// Stash this attempt's bound evidence for the daemon's staged-draft
	// recheck (#7545). A send that reports sent-unverified may have left its
	// draft staged in an idle composer, and only evidence bound to THIS send
	// may later flag it — never a text match on arbitrary composer contents.
	// Stored on every attempt: a redelivery's own binding replaces it, and a
	// send that bound nothing records that too, so the recheck never matches
	// evidence against the wrong delivery.
	{
		ev := &stagedDraftEvidence{chip: bound.chipText}
		if bound.tail || bound.chip {
			// Echo baselines for the later recheck (#7547 independent
			// review): identical text already visible ABOVE the boundary's
			// composer predates this send, so only a count that GROWS past
			// it proves the send itself echoed — the recheck demotes a
			// composer match to Submitted or Unreadable otherwise. The
			// frame is scrollback-inclusive (`capture-pane -S`), matching
			// the recheck's own reach — a visible-only baseline would
			// under-count pre-existing echoes deep in history and the
			// later count could never honestly grow past it. A glyph-less
			// boundary counts its whole frame; the anchor is the recheck's
			// own set — stagedLastComposerAnchor also knows the Ultra » —
			// never the submit path's narrower set, which would count the
			// composer's own copy as a pre-existing echo and demote every
			// Ultra staged read to Unreadable. The mark records the
			// transcript's tail — the boundary's line — so the recheck can
			// prove its scrollback reach actually got back to it. A failed
			// history capture falls back to the visible boundary frame:
			// the baselines under-count against scrollback, which can only
			// ever RESOLVE a watch early, never raise one — and the mark
			// stays empty, leaving the recheck's history-start rule as the
			// only completeness proof.
			hist, ok := t.capturePaneForDeliveryHistory()
			if !ok {
				hist = boundaryGrid
			}
			brows := paneGridRows(xansi.Strip(hist))
			banchor := stagedLastComposerAnchor(brows)
			bupperRows := brows
			if banchor >= 0 {
				bupperRows = brows[:banchor]
			}
			bupper := normalizeDelivery(strings.Join(bupperRows, ""))
			if ok {
				ev.boundaryMark = stagedBoundaryMark(bupper)
			}
			if bound.tail {
				ev.tail = probe.completion
				ev.tailWhole = probe.completion == probe.payload
				ev.tailEcho = strings.Count(bupper, probe.completion)
			}
			if bound.chip {
				ev.chipEcho = strings.Count(bupper, bound.chipText)
			}
		}
		t.stagedDraft.Store(ev)
	}
	// Observed-absent is excluded only when the boundary cannot bind the
	// completed draft: the absent frame is pre-Enter evidence, and the boundary
	// is the pane as of the submit — if the remainder drained into the gap, the
	// bound draft the remedy reads IS the whole prompt, not the partial the
	// stale classification describes (#4530 review). A still-partial boundary
	// binds nothing and keeps the #3293 redelivery path.
	if observation.outcome != deliveryObservedAbsent || bound.any() {
		observation = t.remedyStrandedSubmit(probe, observation, bound, boundaryGrid, boundaryOK)
	}

	var proof *absenceProof
	if observation.outcome == deliveryObservedAbsent {
		// This is deliberately the only ERROR emitted by delivery observation:
		// unlike could-not-observe, the final capture contains a new prefix from
		// this prompt but not its completion tail. Keep the best-effort Enter, but
		// make this signal actionable and unhedged so genuine #1982 truncation is
		// not buried. The pane tail is load-bearing diagnostic evidence (#2266).
		log.ErrorLog.Printf("submit: prompt delivery observed absent for session %q after %s; the pane rendered this prompt's prefix but not its completion tail; "+
			"Enter sent best-effort. Pane tail: %s",
			t.sanitizedName, pasteDeliveryMaxWait, oneLineTail(observation.pane))

		// Authorize the #3293 automatic redelivery only if absence still held at
		// the submit itself. The absent classification is evidence from BEFORE
		// Enter; the boundary frame is captured in the same tmux command queue as
		// Enter, so it is the pane as of the submit. If this payload's completion
		// tail newly appears there, the paste visibly drained in the gap between
		// the last observation poll and Enter — the Enter may well have submitted
		// the full prompt, and a redelivery would be exactly the double prompt
		// the non-retryable statuses exist to prevent (#3170). A failed boundary
		// capture withholds too: a retry must be affirmatively authorized, never
		// defaulted from a frame that could not be read.
		//
		// This narrows the pre-Enter/post-Enter gap; it cannot close it. A pane
		// renders with lag behind the application's input queue, so no capture
		// can prove what the composer had RECEIVED when Enter arrived (#2065:
		// "not on screen" is not "not submitted"). The residual is the same
		// uncertainty a human retrying a not-delivered report has always
		// carried, which is the trade #3293 codified, and SendKeysCommandObserved
		// re-checks the pane once more before acting on it. The ERROR above
		// keeps printing the pre-Enter frame that authorized observed-absent
		// (#2255/#2266); a veto changes only the reported status, below.
		//
		// The boundary frame comes from `capture-pane -e` (the status monitor's
		// convention), so a colorized composer interleaves ANSI escapes through
		// the very tail being matched — the exact hazard that made
		// capturePaneForDelivery avoid -e. Strip them before comparing, or the
		// veto goes blind on styled composers and authorizes the retry against
		// a tail that HAS visibly drained.
		//
		// The comparison anchor is the ABSENT observation frame, not the
		// pre-paste baseline. An identical tail can already sit in the
		// transcript at baseline — the #1146 limit resume redelivers the SAME
		// prompt, so that is a designed-for case, not a corner — and if that
		// old copy scrolls off while the new tail drains, the total against the
		// baseline never increases and a <= baseline check would authorize the
		// retry against a visibly drained paste. The absent frame is
		// milliseconds from the boundary and is the frame in which the new
		// tail was PROVEN missing, so a count that grows from it is evidence
		// about this paste. Replacement within that ms window is still
		// invisible to any count comparison — narrower again, still not
		// closed, same residual honesty as above.
		//
		// The count comparison is necessary, not sufficient: on a history-less
		// pane an older identical copy can scroll off exactly as this one drains,
		// holding the count flat (#4884). So the boundary must also still show
		// this payload's NEWEST render cut short. And since the property is
		// "redeliver only on proven absence", an absent observation the boundary
		// cannot uphold is reported as sent-unverified, not not-delivered: every
		// caller that re-sends on not-delivered would otherwise re-open the same
		// double submit one layer up.
		if boundaryOK && probe.baselineCaptured {
			proof = probe.absenceAt(boundaryText)
			// bound evidence is the same veto generalized: the absent frame is
			// pre-Enter, so anything this delivery visibly introduced by the
			// Enter boundary — including a chip, which carries no literal tail —
			// means the prompt was whole at the submit and must never authorize
			// a redelivery (#4530 review).
			if proof != nil && (bound.any() ||
				strings.Count(boundaryText, probe.completion) >
					strings.Count(normalizeDelivery(observation.pane), probe.completion)) {
				proof = nil
			}
		}
		if proof == nil {
			log.WarningLog.Printf("submit: withholding redelivery to session %q and reporting sent-unverified: the Enter boundary frame does not prove the prompt absent, and it may have submitted (#4884)",
				t.sanitizedName)
			return PromptSentUnverified, nil, nil
		}
	}
	return observation.outcome.promptDeliveryStatus(), proof, nil
}

// clearComposerDraft best-effort removes any text stranded in the pane's
// composer before a new paste, so a draft whose Enter never took (#1982) cannot
// fuse with the next prompt into STRANDED-DRAFTNEW-PROMPT (#2070).
//
// It sends C-u as a KEYSTROKE — never a bracketed paste. A clear is by
// definition a command, which is exactly what `-p` exists to prevent for the
// PROMPT (#1956): the prompt is pasted DATA, the clear is typed control input.
//
// C-u ALONE, and deliberately NOT Escape. Escape looks like the natural way to
// resolve a modal composer to a known state, and it is disqualified three times
// over — measured against the real codex 0.144.6 binary in a container:
//
//   - Escape is the INTERRUPT key. Both codex and claude advertise "esc to
//     interrupt" in the footer of a working pane, and codex ships an
//     `interrupt_turn` action. Delivery to a busy agent is routine — cron and
//     watch tasks fire on schedule regardless of agent state, and the #1146
//     limit-resume re-delivery targets a session that may have resumed on its
//     own — so an Escape here would abort in-flight work on a scheduled
//     delivery. Killing a running turn is far worse than the fusion this fixes:
//     fusion corrupts one prompt, that would silently destroy real work.
//   - Escape does not even clear. Sent to a codex composer holding a stranded
//     draft, the draft was still there afterward. It buys nothing.
//   - Escape is destructive at a modal picker. Sent to codex's trust dialog it
//     dismissed the dialog and tore the session down, so a delivery arriving
//     while any picker is up would answer it by cancelling.
//
// Escape is also counterproductive for the modal case it was meant to serve: a
// vim composer rests in NORMAL mode (see sendKeysPasteBuffer on claude's
// `editorMode`), where C-u is half-page-scroll rather than kill-line. Escape
// forces the composer INTO that mode, making the clear strictly less likely to
// work. So it is pure downside on every axis.
//
// C-u carries none of that: it is not bound to interrupt in any supported agent,
// it is the POSIX tty KILL character (so readline/bash-class panes erase the
// pending line), and against real codex it cleared a stranded draft outright.
// A vim-NORMAL composer is still not cleared — that residual gap is unchanged
// from before this fix, and closing it would need the per-agent clear matrix
// #2070 warns against.
//
// Best-effort: a failed clear must NOT block delivery — the paste is what
// matters, and a session that could not be cleared is no worse off than before
// this fix — so the error is logged and swallowed. Bounded by tmuxCommandTimeout
// like every other tmux call on this path (#2099/#2105): it runs on the delivery
// path the daemon drives under the per-session op lock, so an unbounded stall
// against a wedged server would leave the session unpromptable rather than
// merely skipping one clear.
func (t *TmuxSession) clearComposerDraft() {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	// send-keys discards output, so runTmuxBounded (which normalizes
	// exec.ErrWaitDelay to success) is the right runner — the stdin-streaming
	// caveat that makes load-buffer use its own helper does not apply here.
	if err := t.runTmuxBounded(ctx, "send-keys", "-t", ExactTarget(t.sanitizedName), "C-u"); err != nil {
		if ctx.Err() != nil {
			log.ErrorLog.Printf("submit: clearing composer for session %q timed out after %s (continuing to deliver)",
				t.sanitizedName, tmuxCommandTimeout)
			return
		}
		log.ErrorLog.Printf("submit: could not clear composer for session %q before delivery (continuing): %v",
			t.sanitizedName, err)
	}
}

type composerClearObservation struct {
	pane        string
	cursor      paneCursorState
	cursorKnown bool
}

// noteClearedComposerContent records only content from the previous successful
// paste disappearing at the live input cursor. A whole-pane difference, a
// glyph-like row prefix, or text in a neighboring footer is not provenance for
// a discarded draft (#2225). Ambiguous and failed observations stay silent,
// following deliveryCouldNotObserve.
func noteClearedComposerContent(
	sessionName string,
	previousPasteTail string,
	before, after composerClearObservation,
) {
	if !paneShowsPreviousPasteRemoved(previousPasteTail, before, after) {
		return
	}
	log.ErrorLog.Printf("submit: pre-delivery clear removed visible previous-paste content at the input cursor "+
		"for session %q; this can indicate a stranded draft. Prior pane tail: %s",
		sessionName, oneLineTail(before.pane))
}

// previousPasteCursor returns a cursor observation only when a distinctive tail
// from this TmuxSession's previous paste ends on that exact cursor row. It is a
// cheap no-op unless the tail appears somewhere in the pane; the extra bounded
// tmux read is therefore reserved for a plausible stranded-paste candidate.
func (t *TmuxSession) previousPasteCursor(pane, previousPasteTail string) (paneCursorState, bool) {
	if !distinctivePreviousPasteTail(previousPasteTail) ||
		!strings.Contains(normalizeDelivery(pane), previousPasteTail) {
		return paneCursorState{}, false
	}
	cursor, err := t.readPaneCursorState()
	if err != nil || !cursor.Visible {
		return paneCursorState{}, false
	}
	row, ok := paneRowAt(pane, cursor.Row)
	if !ok || !strings.HasSuffix(normalizeDelivery(row), previousPasteTail) {
		return paneCursorState{}, false
	}
	return cursor, true
}

// paneShowsPreviousPasteRemoved recognizes one deliberately narrow transition:
// a distinctive tail that THIS session previously pasted ends on the visible
// cursor row; C-u leaves the cursor on that same row but moves it backward; and
// the row loses a suffix while retaining a non-text anchor above the same
// decorative composer boundary. Comparing only the cursor row makes neighboring
// redraw text impossible to absorb into the match, while the live cursor, paste
// provenance, and boundary prevent a glyph-prefixed status row from qualifying.
func paneShowsPreviousPasteRemoved(
	previousPasteTail string,
	before, after composerClearObservation,
) bool {
	if !distinctivePreviousPasteTail(previousPasteTail) ||
		!before.cursorKnown || !after.cursorKnown ||
		!before.cursor.Visible || !after.cursor.Visible ||
		before.cursor.Row != after.cursor.Row ||
		before.cursor.Col <= after.cursor.Col ||
		!sameComposerBoundaryBelow(before, after) {
		return false
	}

	beforeRow, beforeOK := paneRowAt(before.pane, before.cursor.Row)
	afterRow, afterOK := paneRowAt(after.pane, after.cursor.Row)
	if !beforeOK || !afterOK {
		return false
	}

	normalizedBefore := normalizeDelivery(beforeRow)
	normalizedAfter := normalizeDelivery(afterRow)
	if normalizedAfter == "" || hasLetterOrNumber(normalizedAfter) ||
		!strings.HasPrefix(normalizedBefore, normalizedAfter) {
		return false
	}

	removed := strings.TrimPrefix(normalizedBefore, normalizedAfter)
	return strings.HasSuffix(removed, previousPasteTail)
}

// sameComposerBoundaryBelow requires the cursor row to sit immediately above
// an unchanged, non-empty row made only of whitespace/box drawing. This is the
// generic structure of the supported agents' idle composer divider/bottom edge;
// a busy spinner or arbitrary symbol-prefixed status line has no such evidence.
// If an agent changes that geometry, the diagnostic goes silent rather than
// guessing from a prompt glyph.
func sameComposerBoundaryBelow(before, after composerClearObservation) bool {
	row := before.cursor.Row + 1
	beforeBoundary, beforeOK := paneRowAt(before.pane, row)
	afterBoundary, afterOK := paneRowAt(after.pane, row)
	if !beforeOK || !afterOK {
		return false
	}
	beforeBoundary = strings.TrimSpace(beforeBoundary)
	afterBoundary = strings.TrimSpace(afterBoundary)
	return beforeBoundary != "" &&
		beforeBoundary == afterBoundary &&
		normalizeDelivery(beforeBoundary) == ""
}

func distinctivePreviousPasteTail(tail string) bool {
	return len([]rune(tail)) >= minDistinctiveFragment && hasLetterOrNumber(tail)
}

// newDeliveryProbe derives two disjoint, payload-specific witnesses. The suffix
// confirms the WHOLE paste landed before submitting: a racing Enter drops the
// tail, so the tail is exactly what must be visible. A disjoint prefix can prove
// that this same payload began rendering even when the tail never arrived — the
// high-signal #1982 truncation case.
//
// Prefer a 32-rune completion and a 24-rune prefix. For prompts longer than the
// completion but shorter than the preferred pair, shorten the completion only
// enough to reserve a distinctive prefix: otherwise a 33–55-rune payload could
// visibly render prompt-specific text yet lose #1982's terminal negative merely
// because the preferred pair does not fit. Prompts of 32 runes or fewer keep
// their entire text as the completion and therefore cannot produce a terminal
// negative. The existing two-capture rule still protects weak short strings.
func newDeliveryProbe(text string) deliveryProbe {
	// Strip ANSI from the PAYLOAD before deriving witnesses. A prompt can carry
	// escape bytes of its own (colorized logs submitted through the API); the
	// pane interprets those as control sequences and renders only the clean
	// text, so witnesses that retained the raw bytes could never match any
	// capture — a fully drained paste would read as absent, and with #3293
	// that misread would authorize a redelivery of an instruction whose Enter
	// may already have submitted it.
	stripped := xansi.Strip(text)
	n := []rune(normalizeDelivery(stripped))
	const (
		completionRunes = 32
		witnessRunes    = 24
	)
	if len(n) == 0 {
		return deliveryProbe{}
	}

	completionLen := len(n)
	availablePrefix := 0
	if len(n) > completionRunes {
		completionLen = completionRunes
		availablePrefix = len(n) - completionLen
		if availablePrefix < minDistinctiveFragment {
			completionLen = len(n) - minDistinctiveFragment
			availablePrefix = minDistinctiveFragment
		}
	}

	probe := deliveryProbe{
		completion: string(n[len(n)-completionLen:]),
		payload:    string(n),
		pasteRunes: len([]rune(stripped)),
		pasteLines: strings.Count(stripped, "\n") + 1,
	}
	if availablePrefix >= minDistinctiveFragment {
		if availablePrefix > witnessRunes {
			availablePrefix = witnessRunes
		}
		probe.renderWitness = string(n[:availablePrefix])
	}
	return probe
}

// withBaseline records that the pane was actually measured and how many copies
// of each witness were already visible before this paste. A later observation
// is evidence only when its count grows from this captured baseline.
func (p deliveryProbe) withBaseline(content string) deliveryProbe {
	normalized := normalizeDelivery(content)
	p.baselineCaptured = true
	p.baselineText = normalized
	if p.completion != "" {
		p.completionBaseline = strings.Count(normalized, p.completion)
	}
	if p.renderWitness != "" {
		p.renderWitnessBaseline = strings.Count(normalized, p.renderWitness)
	}
	return p
}

// capturePaneForDelivery returns the pane's visible content, or "" if capture
// fails (a transient/headless miss just means "not confirmed yet" — the caller
// keeps polling and ultimately falls back to a best-effort Enter).
//
// It deliberately does NOT reuse CapturePaneContent, which is shaped for prompt
// detection rather than text matching: that helper passes `-e` to PRESERVE ANSI
// escapes, and a colourized composer would then interleave escape bytes through
// the very text being matched. It also probes ExistsOrUnknown() on failure,
// spawning a second tmux subprocess — wasted work inside the submit path, where
// a failed capture only ever means "not confirmed yet". The capture stays a
// GRID (no `-J`) so cursor_y can identify the one row eligible for the #2225
// cleared-content diagnostic. normalizeDelivery strips row breaks, so terminal
// and app-drawn wrapping remain irrelevant to the delivery-tail matcher.
// The bool reports whether the capture itself SUCCEEDED. Callers must keep that
// separate from "the text was not there": a failed capture means the pane could
// not be inspected at all, and collapsing that into a negative would let a
// blind probe condemn a perfectly good delivery. A capture killed on a deadline
// is exactly such a failure, so a wedged server yields false — never a negative.
//
// This form is for callers with no deadline of their own and takes the package's
// standard tmuxCommandTimeout; waitForPasteDelivered's poll loop uses
// capturePaneForDeliveryWithin instead. Both were unbounded before #2099.
func (t *TmuxSession) capturePaneForDelivery() (string, bool) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	return t.capturePaneForDeliveryContext(ctx)
}

// capturePaneForDeliveryWithin is capturePaneForDelivery bounded by a caller's
// own REMAINING budget rather than the flat tmuxCommandTimeout.
//
// This is what makes waitForPasteDelivered actually honor pasteDeliveryMaxWait
// (#2099). The loop's whole budget is 2s; bounding the capture inside it at
// tmuxCommandTimeout (10s) would let ONE stalled capture overshoot that budget 5x
// and leave the loop's own `time.Now().After(deadline)` check — the code that
// decides to stop waiting and send Enter best-effort — unreachable for the whole
// 10s. Fixing the hang without this would only half-fix the reported bug: the
// call would return eventually, but the deadline it is supposed to respect still
// would not hold.
func (t *TmuxSession) capturePaneForDeliveryWithin(budget time.Duration) (string, bool) {
	ctx, cancel := tmuxTimeoutContextWithin(budget)
	defer cancel()
	return t.capturePaneForDeliveryContext(ctx)
}

// capturePaneForDeliveryContext is the shared body: one bounded capture-pane,
// with any failure (including a tripped deadline) reported as "could not look".
func (t *TmuxSession) capturePaneForDeliveryContext(ctx context.Context) (string, bool) {
	out, err := t.outputTmuxBounded(ctx, "capture-pane", "-p", "-t", ExactTarget(t.sanitizedName))
	if err != nil {
		return "", false
	}
	return string(out), true
}

// capturePaneForDeliveryHistory is the staged-draft watch's capture
// (#7545): the visible grid PLUS up to stagedDraftHistoryBound scrollback
// rows. A staged verdict may stand on an absent echo only when everything
// printed since the boundary is in view — a -p read alone treats a
// scrolled-off echo as no echo, and a user's identical composer copy then
// flags an instruction that already ran (Codex #7547, fourth round). The
// bound keeps the read finite on deep-history panes.
func (t *TmuxSession) capturePaneForDeliveryHistory() (string, bool) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	out, err := t.outputTmuxBounded(ctx, "capture-pane", "-p",
		"-S", fmt.Sprintf("-%d", stagedDraftHistoryBound),
		"-t", ExactTarget(t.sanitizedName))
	if err != nil {
		return "", false
	}
	return string(out), true
}

// waitForPasteDelivered blocks until this payload's completion tail newly
// appears in the pane, or pasteDeliveryMaxWait elapses. A terminal negative
// requires a new, disjoint render witness from THIS payload in the final
// successful capture. Agent identity, earlier frames, generic composer chrome,
// and collapsed-paste placeholders cannot grant that authority (#2266).
//
// The caller always sends Enter afterward, so delivery is never worse than the
// fixed sleep this replaced (#1982).
func (t *TmuxSession) waitForPasteDelivered(probe deliveryProbe) deliveryObservation {
	if probe.completion == "" {
		// Nothing distinctive to confirm (empty/all-whitespace prompt). There is
		// no positive check to make, so keep the ORIGINAL 500ms drain rather than
		// quietly shortening it. Still inspect the pane afterward: a successful
		// capture distinguishes a readable-but-unverified send from an observer
		// failure even though neither can prove delivery.
		deadline := pasteDeliveryNow().Add(pasteDeliveryMaxWait)
		pasteDeliverySleep(emptyPromptDrain)
		if remaining := deadline.Sub(pasteDeliveryNow()); remaining > 0 {
			if content, ok := t.capturePaneForDeliveryWithin(remaining); ok {
				return deliveryObservation{outcome: deliveryObservedUnverified, pane: content}
			}
		}
		return deliveryObservation{outcome: deliveryCouldNotObserve}
	}
	deadline := pasteDeliveryNow().Add(pasteDeliveryMaxWait)
	streak := 0
	// A short tail is weak evidence, so require two consecutive sightings before
	// trusting it (see minDistinctiveFragment).
	needed := 1
	if len([]rune(probe.completion)) < minDistinctiveFragment {
		needed = 2
	}
	lastObservation := deliveryObservation{outcome: deliveryCouldNotObserve}
	for {
		// If the prior capture succeeded and the following poll interval carried
		// us across the deadline, that prior read is the terminal observation. Do
		// not launch an already-expired capture just to turn success into unknown.
		if deadline.Sub(pasteDeliveryNow()) <= 0 {
			return lastObservation
		}

		// Bound each capture by what is LEFT of this loop's budget, so a wedged
		// server cannot push a single capture past the deadline below (#2099).
		if content, ok := t.capturePaneForDeliveryWithin(deadline.Sub(pasteDeliveryNow())); ok {
			normalized := normalizeDelivery(content)
			// Counts alone cannot classify a history-less pane: the composer's
			// growth scrolls older rows off the top, so an older identical copy's
			// tail can leave the frame as this paste's tail enters it and the
			// completion count never grows (#4884). Once the render witness has
			// newly appeared, the NEWEST render decides: whole means landed,
			// cut short means absent.
			witnessNew := probe.baselineCaptured && probe.renderWitness != "" &&
				strings.Count(normalized, probe.renderWitness) > probe.renderWitnessBaseline
			_, newestWhole := probe.newestRender(normalized)
			if probe.baselineCaptured &&
				(strings.Count(normalized, probe.completion) > probe.completionBaseline ||
					witnessNew && newestWhole) {
				streak++
				if streak >= needed {
					return deliveryObservation{outcome: deliveryObservedLanded, pane: content}
				}
				// One weak short-tail sighting is neither confirmed delivery nor
				// absence. A later failure must not combine with it.
				lastObservation = deliveryObservation{outcome: deliveryObservedUnverified, pane: content}
			} else if witnessNew {
				streak = 0
				lastObservation = deliveryObservation{outcome: deliveryObservedAbsent, pane: content}
			} else {
				// A successful capture is not automatically a negative. Unless it
				// newly renders this prompt's prefix, it says only that the pane was
				// readable — a collapsed placeholder and an empty composer are both
				// deliberate examples of sent-but-unverified (#2266/#3162).
				streak = 0
				lastObservation = deliveryObservation{outcome: deliveryObservedUnverified, pane: content}
			}
		} else {
			// Observation continuity is load-bearing. The paste can land after an
			// earlier absent frame, and a failed frame can separate two coincidental
			// short-tail sightings, so unreadability invalidates both signals.
			streak = 0
			lastObservation = deliveryObservation{outcome: deliveryCouldNotObserve}
		}
		if pasteDeliveryNow().After(deadline) {
			// Only a terminal successful capture with this prompt's new render
			// witness supports a negative. Earlier evidence followed by an
			// unbound or unreadable frame is unknown: the pane may have elided or
			// drained the paste after that frame.
			return lastObservation
		}
		pasteDeliverySleep(pasteDeliveryPollInterval)
	}
}
