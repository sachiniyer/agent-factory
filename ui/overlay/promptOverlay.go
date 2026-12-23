package overlay

import (
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/sachiniyer/agent-factory/ui/layout"

	"github.com/sachiniyer/agent-factory/ui"
)

// promptOverlayChrome is the number of content rows Render spends on anything
// that is not the textarea: the title, the blank under it, the blank above the
// hint, and the hint. The textarea gets whatever is left.
const promptOverlayChrome = 4

// promptOverlayDefaultHeight is the textarea height used when the overlay has
// no height budget yet (SetMaxSize not called, e.g. before the first
// WindowSizeMsg). Big enough for a paragraph without dominating the screen.
const promptOverlayDefaultHeight = 6

// PromptOverlay is the free-text entry overlay used for a new session's
// initial prompt (#1936). It is textarea-backed rather than hand-rolled like
// SearchOverlay's query string because a prompt is multi-line prose: the CLI's
// --prompt and the web's promptArea both take newlines, so the TUI field that
// closes that gap has to as well. A single-string buffer would have to spend
// Enter on submit and could never hold a hand-typed second line.
//
// So Enter inserts a newline here and does NOT submit, matching the task form's
// prompt field (ui/task_pane_edit.go), the other multi-line prompt input in the
// TUI. Tab and Esc both close the overlay KEEPING the text: this is a field of
// the create form, not a dialog, so backing out of it must not destroy what was
// typed. Ctrl+C cancels this field edit; the enclosing form decides where to
// return and retains its previously saved value.
//
// Switching on msg.Type (not msg.String()) is load-bearing for paste: Bubble
// Tea delivers a bracketed paste as one KeyRunes message whose contents are
// "not to be interpreted further", so a pasted tab or newline reaches the
// textarea as text instead of tripping the Tab/Enter cases above.
type PromptOverlay struct {
	textarea  textarea.Model
	title     string
	canceled  bool
	width     int
	maxWidth  int
	maxHeight int
	// hint/shortHint let a caller that re-owns this overlay's keys describe its
	// OWN semantics. Empty means the composer's, which is what the naming form
	// wants; handleStateJumpTab does not, and inherited a hint that told the
	// operator enter made a newline while it actually submitted (#4172).
	hint      string
	shortHint string
	// compact keeps the textarea at the height of its content instead of
	// filling the frame the fit gives it. The naming form wants a big box for
	// prose; a one-line prompt (the jump field, #5587) rendered at that size
	// is a screen of blank lines around a single input row.
	compact bool
	// status is a one-line live answer to what the current input would do —
	// for the jump field, the tab it would land on or "no match" (#5587).
	// Rendered between the field and the hint, only when set.
	status string
	// statusIsError renders status as a refusal (SetError), not a hint.
	statusIsError bool
	// selected marks the seeded value as selected, the web's input.select()
	// (#8645): the first typed character replaces it, a delete clears it, and
	// any other key just drops the selection and edits from the end.
	selected bool
}

// NewPromptOverlay creates a prompt overlay seeded with value, so reopening it
// shows what is already attached to the pending session rather than a blank
// box.
func NewPromptOverlay(title, value string) *PromptOverlay {
	ta := textarea.New()
	ta.ShowLineNumbers = false
	ta.Prompt = ""
	ta.Placeholder = "Prompt for the agent…"
	// No cap: the daemon delivers this verbatim to the agent, and an initial
	// prompt is legitimately a paragraph or a pasted spec.
	ta.CharLimit = 0
	ta.MaxHeight = 0
	// The cursor-line highlight spans the full textarea width, which reads as a
	// selection bar inside a bordered box. Drop it (the task form does the same).
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.SetValue(value)
	// Land the cursor after the seeded text so reopening resumes typing rather
	// than inserting at the top.
	ta.CursorEnd()
	ta.Focus()

	return &PromptOverlay{
		textarea: ta,
		title:    title,
		width:    60,
	}
}

// HandleKeyPress processes a key press. Returns true if the overlay should
// close.
func (p *PromptOverlay) HandleKeyPress(msg tea.KeyMsg) bool {
	switch msg.Type {
	case tea.KeyCtrlC:
		p.canceled = true
		return true
	case tea.KeyTab, tea.KeyEsc:
		return true
	}
	if p.selected {
		p.selected = false
		// Only real text replaces the selection: Alt+B/Alt+F arrive as runes
		// with Alt set and are word motions, not input. ^H is the Backspace
		// some terminals send.
		switch msg.Type {
		case tea.KeyRunes, tea.KeySpace:
			if !msg.Alt {
				p.textarea.Reset()
			}
		case tea.KeyBackspace, tea.KeyDelete, tea.KeyCtrlH:
			p.textarea.Reset()
			return false
		}
	}
	// Everything else — including Enter — is text. The blink cmd is dropped
	// deliberately: this repo has no animated indicators (#1766).
	p.textarea, _ = p.textarea.Update(msg)
	return false
}

// IsCanceled reports whether Ctrl+C discarded this field edit.
func (p *PromptOverlay) IsCanceled() bool {
	return p.canceled
}

// Value returns the text typed so far.
func (p *PromptOverlay) Value() string {
	return p.textarea.Value()
}

// SetWidth sets the preferred overlay width.
func (p *PromptOverlay) SetWidth(width int) {
	p.width = width
}

// SetMaxSize sets the maximum outer size the rendered overlay may occupy.
func (p *PromptOverlay) SetMaxSize(width, height int) {
	p.maxWidth = width
	p.maxHeight = height
}

// Render renders the prompt overlay.
func (p *PromptOverlay) Render() string {
	t := ui.CurrentTheme()
	titleStyle := ui.DialogTitleStyle()
	// Themed styles are resolved per render, like every sibling overlay, so a
	// theme change lands without rebuilding the overlay.
	placeholder := lipgloss.NewStyle().Foreground(t.InkMuted)
	p.textarea.FocusedStyle.Placeholder = placeholder
	p.textarea.BlurredStyle.Placeholder = placeholder

	style := ui.DialogStyle()
	fit := fitOverlayContent(p.width, 0, p.maxWidth, p.maxHeight, style)
	if fit.W <= 0 {
		fit.W = p.width
	}
	if fit.W <= 0 {
		fit.W = 1
	}
	textRect := overlayTextRect(fit, style)

	rows := promptOverlayDefaultHeight
	chrome := promptOverlayChrome
	if p.status != "" {
		chrome++ // the status line is a content row of its own
	}
	if p.compact {
		if n := p.textarea.LineCount(); n > 0 {
			rows = n
		}
		// Compact still answers to the frame: a pasted multi-line blob sizes
		// the textarea to its content and would otherwise push the dialog
		// past maxHeight — the fit's leftover after chrome is the cap.
		if textRect.H > 0 {
			if budget := textRect.H - chrome; rows > budget {
				rows = budget
			}
			if rows < 1 {
				rows = 1
			}
		}
	} else if textRect.H > 0 {
		rows = textRect.H - chrome
		if rows < 1 {
			rows = 1
		}
	}
	p.textarea.SetWidth(textRect.W)
	p.textarea.SetHeight(rows)

	lines := []string{truncateOverlayLine(titleStyle.Render(p.title), textRect.W), ""}
	if p.selected {
		for _, line := range strings.Split(p.textarea.Value(), "\n") {
			lines = append(lines, truncateOverlayLine(lipgloss.NewStyle().Reverse(true).Render(line), textRect.W))
		}
	} else {
		lines = append(lines, strings.Split(p.textarea.View(), "\n")...)
	}
	if p.status != "" {
		statusStyle := lipgloss.NewStyle().Foreground(t.InkMuted)
		if p.statusIsError {
			statusStyle = lipgloss.NewStyle().Foreground(t.Dead).Bold(true)
		}
		lines = append(lines, truncateOverlayLine(statusStyle.Render(p.status), textRect.W))
	}
	lines = append(lines, "")

	hint, shortHint := p.hint, p.shortHint
	if hint == "" {
		hint, shortHint = "enter newline · tab done · ctrl+c cancel", "tab done · ctrl+c cancel"
	}
	if shortHint != "" && layout.Cells(hint) > textRect.W {
		hint = shortHint
	}
	lines = append(lines, truncateOverlayLine(ui.ActionHint(hint), textRect.W))

	style = style.Width(fit.W)
	if fit.H > 0 && len(lines) >= textRect.H {
		style = style.Height(fit.H)
	}
	return ui.RenderDialog(style, strings.Join(lines, "\n"))
}

// SetPlaceholder replaces the empty-state text. The default invites a prompt
// for the agent, which is wrong for any caller that is not the naming form.
func (p *PromptOverlay) SetPlaceholder(placeholder string) {
	p.textarea.Placeholder = placeholder
}

// SetHints replaces the key hints. full is shown when it fits the overlay,
// short is the narrow fallback; pass short == full when there is nothing to
// shed. A caller that re-owns Enter/Esc/Tab must call this — the default
// describes the naming form's semantics, not its own.
func (p *PromptOverlay) SetHints(full, short string) {
	p.hint, p.shortHint = full, short
}

// SelectAll selects the seeded value, so typing replaces it rather than
// appending to it (#8645). For a field whose usual edit is a retype — the
// rename prompt — where the naming form's resume-at-the-end seed is wrong.
func (p *PromptOverlay) SelectAll() {
	p.selected = p.textarea.Value() != ""
}

// SetCompact makes the textarea take only the rows its content needs, so the
// dialog sizes to a short answer instead of filling the screen around it
// (#5587). The naming form leaves this off: a prompt is prose and earns the
// big box.
func (p *PromptOverlay) SetCompact() {
	p.compact = true
}

// SetStatus sets the live status line rendered between the field and the hint
// (#5587). The caller owns the text — for the jump field it is the tab the
// current query would land on, or why it lands nowhere. Empty clears it.
func (p *PromptOverlay) SetStatus(status string) {
	p.status, p.statusIsError = status, false
}

// SetError sets the status line to a refused submit, in the error colour the
// task form's own refusals use, so it reads as the web modal's error line
// rather than another muted hint (#8570).
func (p *PromptOverlay) SetError(msg string) {
	p.status, p.statusIsError = msg, true
}
