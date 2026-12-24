package tmux

import (
	"fmt"
	"strings"
	"unicode/utf8"

	xansi "github.com/charmbracelet/x/ansi"
)

// The composer reading with the cursor (#8685 item 2).
//
// ComposerDraftPresent judges a composer from its text alone, and text alone
// cannot tell Claude's ghost text from typing where Claude draws that text
// undimmed: the light themes draw the `Try "…"` hint and the post-turn prompt
// suggestion in a plain colour, and NO_COLOR draws them with no attribute at
// all, byte-identical to a typed draft. The cursor tells them apart in the
// common case: Claude parks it at the start of the input under ghost text,
// and typing leaves it at the end of what was typed. It cannot tell a ghost
// from a draft whose cursor a person moved back to the start (Home, Ctrl-A, a
// click), so that reading is its own outcome, and the caller decides what it
// may do there.

// ComposerReading is what a composer holds, judged from one frame and its
// cursor.
type ComposerReading int

const (
	// ComposerEmpty: provably empty (ComposerDraftPresent), dim ghost text
	// included.
	ComposerEmpty ComposerReading = iota
	// ComposerDraft: text in the input with the cursor past its start, or
	// text af cannot judge without a cursor. A person's typing.
	ComposerDraft
	// ComposerAtInputStart: text or a hint in the input with the cursor at
	// its very start. Claude's undimmed ghost text, or a draft whose cursor
	// was moved home.
	ComposerAtInputStart
	// ComposerUnreadable: no composer row, or a cursor outside the input.
	ComposerUnreadable
)

// ReadComposer judges grid — one capture-pane -p -e frame, rows not joined —
// with the cursor read in the same tmux command list (CaptureComposerFrame).
// hasCursor is false when the source cannot report a cursor (a remote
// preview); text is then a draft, never at-start.
func ReadComposer(grid string, col, row int, hasCursor bool) ComposerReading {
	draft, provable := ComposerDraftPresent(grid)
	if !draft && provable {
		return ComposerEmpty
	}
	rows := paneGridRows(xansi.Strip(grid))
	anchor := lastComposerGlyphRow(rows)
	if anchor < 0 {
		return ComposerUnreadable
	}
	if !hasCursor {
		if draft {
			return ComposerDraft
		}
		return ComposerUnreadable
	}
	if row == anchor {
		if start := composerInputStartCol(rows[anchor]); start >= 0 && col == start {
			return ComposerAtInputStart
		}
	}
	if row >= anchor && row < anchor+len(composerRegion(rows, anchor)) {
		return ComposerDraft
	}
	return ComposerUnreadable
}

// composerInputStartCol is the screen column where the input begins on a
// composer glyph row: past any leading blanks and one border column, the
// glyph, and the one space (or no-break space) after it. -1 when the row does
// not have that shape.
func composerInputStartCol(row string) int {
	col := 0
	rest := row
	for rest != "" {
		r, size := utf8.DecodeRuneInString(rest)
		if r != ' ' && r != ' ' && (r < 0x2500 || r > 0x259F) {
			break
		}
		col++
		rest = rest[size:]
	}
	r, size := utf8.DecodeRuneInString(rest)
	if r != '❯' && r != '›' && r != '❭' && r != '>' {
		return -1
	}
	col += xansi.StringWidth(string(r))
	rest = rest[size:]
	if sp, _ := utf8.DecodeRuneInString(rest); sp != ' ' && sp != ' ' {
		return -1
	}
	return col + 1
}

// ComposerFrame is a pane's visible grid and its cursor from one tmux command
// list: tmux finishes a client's command list before servicing pane output
// again, so the two describe the same instant (the Enter boundary capture's
// premise, submit_boundary.go).
type ComposerFrame struct {
	Grid      string
	CursorCol int
	CursorRow int
}

const composerFrameSentinel = "__af_composer_frame_v1__"

// CaptureComposerFrame reads the cursor and the visible grid (capture-pane -p
// -e, rows not joined, so a row index is the cursor's row) in one bounded tmux
// invocation. The nonce'd marker between them cannot be forged by pane text.
func (t *TmuxSession) CaptureComposerFrame() (ComposerFrame, error) {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	target := ExactTarget(t.sanitizedName)
	marker := composerFrameSentinel + "-" + newBoundaryNonce()
	out, err := t.outputTmuxBounded(ctx,
		"display-message", "-p", "-t", target, "#{cursor_x},#{cursor_y}", ";",
		"display-message", "-p", marker, ";",
		"capture-pane", "-p", "-e", "-t", target,
	)
	if err != nil {
		if ctx.Err() != nil {
			return ComposerFrame{}, fmt.Errorf("%w: composer frame after %s", ErrTmuxTimeout, tmuxCommandTimeout)
		}
		if !t.ExistsOrUnknown() {
			return ComposerFrame{}, t.sessionGoneError("capture-pane", err)
		}
		return ComposerFrame{}, fmt.Errorf("error capturing composer frame: %v", err)
	}
	return parseComposerFrame(string(out), marker)
}

func parseComposerFrame(out, marker string) (ComposerFrame, error) {
	cursorLine, rest, ok := strings.Cut(out, "\n")
	if !ok {
		return ComposerFrame{}, fmt.Errorf("composer frame: no cursor line")
	}
	markerLine, grid, ok := strings.Cut(rest, "\n")
	if !ok || markerLine != marker {
		return ComposerFrame{}, fmt.Errorf("composer frame: delimiter missing")
	}
	var f ComposerFrame
	if _, err := fmt.Sscanf(cursorLine, "%d,%d", &f.CursorCol, &f.CursorRow); err != nil {
		return ComposerFrame{}, fmt.Errorf("composer frame: cursor %q: %v", cursorLine, err)
	}
	f.Grid = grid
	return f, nil
}
