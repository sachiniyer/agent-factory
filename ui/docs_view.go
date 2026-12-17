package ui

import (
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/proposal"
)

// DocsView is the TUI's read-only Docs tab (#8449 TP-9): a proposal's docs,
// rendered as markdown, one at a time, with the web Docs tab's doc strip and
// open-question count above them. It edits nothing — the agent edits the
// docs, and the human edits them in the web UI. The app fetches; this only
// holds what was fetched and draws it.
type DocsView struct {
	slug          string
	docs          []proposal.DocRef
	openQuestions int
	loaded        bool
	cur           int
	texts         map[string]string
	docErrs       map[string]string
	err           string
	scroll        int
	width, height int
	// rendered caches the current doc's lines at renderedWidth.
	rendered      []string
	renderedKey   string
	renderedWidth int
}

// DocsKey is what a key asked of the app.
type DocsKey struct {
	// Close shuts the view.
	Close bool
	// Load names a doc file whose text the view does not hold yet.
	Load string
	// Reload asks for the proposal and the current doc again.
	Reload bool
}

// NewDocsView starts an empty view of proposal slug; it reads "Loading…"
// until SetProposal lands.
func NewDocsView(slug string) *DocsView {
	return &DocsView{slug: slug, texts: map[string]string{}, docErrs: map[string]string{}}
}

// Slug is the proposal the view shows.
func (v *DocsView) Slug() string { return v.slug }

// OrderDocs puts docs in template order, then by name — the web doc strip's
// order, read from the store's own template list.
func OrderDocs(docs []proposal.DocRef) []proposal.DocRef {
	rank := func(name string) int {
		if i := slices.Index(proposal.BuiltinTemplates, name); i >= 0 {
			return i
		}
		return len(proposal.BuiltinTemplates)
	}
	out := slices.Clone(docs)
	slices.SortStableFunc(out, func(a, b proposal.DocRef) int {
		if ra, rb := rank(a.Name), rank(b.Name); ra != rb {
			return ra - rb
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

// SetProposal installs the proposal's docs and question count. The doc the
// view was on stays current when it still exists; a reload drops every text,
// so each doc is read again when shown.
func (v *DocsView) SetProposal(d proposal.Detail) {
	current := v.Current()
	v.docs = OrderDocs(d.Docs)
	v.openQuestions = d.OpenQuestions
	v.loaded = true
	v.err = ""
	v.texts = map[string]string{}
	v.docErrs = map[string]string{}
	v.rendered = nil
	v.cur = 0
	for i, doc := range v.docs {
		if doc.File == current {
			v.cur = i
		}
	}
}

// SetError reports why the proposal itself could not be read.
func (v *DocsView) SetError(err error) {
	v.err = TerminalSafeText(err.Error())
}

// Current is the file of the doc on screen, or "" before the docs load.
func (v *DocsView) Current() string {
	if v.cur < 0 || v.cur >= len(v.docs) {
		return ""
	}
	return v.docs[v.cur].File
}

// NeedsCurrent reports whether the doc on screen has neither text nor error.
func (v *DocsView) NeedsCurrent() bool {
	file := v.Current()
	if file == "" {
		return false
	}
	_, ok := v.texts[file]
	_, bad := v.docErrs[file]
	return !ok && !bad
}

// SetDoc installs one doc's text. A reply for a doc the view no longer lists
// is dropped.
func (v *DocsView) SetDoc(file, text string) {
	if !v.lists(file) {
		return
	}
	v.texts[file] = text
	delete(v.docErrs, file)
	if file == v.Current() {
		v.rendered = nil
	}
}

// SetDocError reports why one doc could not be read.
func (v *DocsView) SetDocError(file string, err error) {
	if !v.lists(file) {
		return
	}
	v.docErrs[file] = TerminalSafeText(err.Error())
}

func (v *DocsView) lists(file string) bool {
	return slices.ContainsFunc(v.docs, func(d proposal.DocRef) bool { return d.File == file })
}

// SetSize sets the view's outer size in cells.
func (v *DocsView) SetSize(width, height int) {
	v.width, v.height = max(width, 1), max(height, 1)
}

// HandleKey moves through the docs and scrolls the current one.
func (v *DocsView) HandleKey(msg tea.KeyMsg) DocsKey {
	switch msg.String() {
	case "esc", "q", "ctrl+c":
		return DocsKey{Close: true}
	case "r":
		return DocsKey{Reload: true}
	case "left", "h", "shift+tab":
		return v.move(-1)
	case "right", "l", "tab":
		return v.move(1)
	case "up", "k":
		v.scroll--
	case "down", "j":
		v.scroll++
	case "pgup", "ctrl+u", "b":
		v.scroll -= v.page()
	case "pgdown", "ctrl+d", " ", "space", "f":
		v.scroll += v.page()
	case "home", "g":
		v.scroll = 0
	case "end", "G":
		v.scroll = len(v.lines())
	}
	v.clamp()
	return DocsKey{}
}

func (v *DocsView) move(delta int) DocsKey {
	if len(v.docs) == 0 {
		return DocsKey{}
	}
	v.cur = (v.cur + delta + len(v.docs)) % len(v.docs)
	v.scroll = 0
	v.rendered = nil
	if v.NeedsCurrent() {
		return DocsKey{Load: v.Current()}
	}
	return DocsKey{}
}

// The view's rows: a header, the doc strip, a rule, the body, and the hint.
const docsViewChrome = 4

func (v *DocsView) bodyHeight() int { return max(v.height-docsViewChrome, 1) }

func (v *DocsView) page() int { return max(v.bodyHeight()-1, 1) }

func (v *DocsView) clamp() {
	v.scroll = min(v.scroll, len(v.lines())-v.bodyHeight())
	v.scroll = max(v.scroll, 0)
}

// lines is the body: the current doc rendered, or the state that stands in
// for it.
func (v *DocsView) lines() []string {
	muted := lipgloss.NewStyle().Foreground(CurrentTheme().InkMuted)
	switch {
	case v.err != "":
		return []string{"Could not read proposal " + TerminalSafeText(v.slug) + ": " + v.err}
	case !v.loaded:
		return []string{muted.Render("Loading…")}
	case len(v.docs) == 0:
		return []string{muted.Render("This proposal has no docs yet.")}
	}
	file := v.Current()
	if e, ok := v.docErrs[file]; ok {
		return []string{"Could not read " + TerminalSafeText(file) + ": " + e}
	}
	text, ok := v.texts[file]
	if !ok {
		return []string{muted.Render("Loading…")}
	}
	if v.rendered == nil || v.renderedKey != file || v.renderedWidth != v.width {
		v.rendered = RenderMarkdown(text, v.width)
		if len(v.rendered) == 0 {
			v.rendered = []string{muted.Render("This doc is empty.")}
		}
		v.renderedKey, v.renderedWidth = file, v.width
	}
	return v.rendered
}

// QuestionCountLabel is the web Docs tab's open-question count.
func QuestionCountLabel(n int) string {
	if n == 1 {
		return "1 open question"
	}
	return fmt.Sprintf("%d open questions", n)
}

// String draws the view at its size.
func (v *DocsView) String() string {
	t := CurrentTheme()
	muted := lipgloss.NewStyle().Foreground(t.InkMuted)
	header := DialogTitleStyle().Render("Proposal · " + TerminalSafeText(v.slug))
	if v.openQuestions > 0 {
		header += muted.Render(" · ") + lipgloss.NewStyle().Foreground(t.CalloutQuestion).Render(QuestionCountLabel(v.openQuestions))
	}
	header += muted.Render(" · read-only")
	out := []string{xansi.Truncate(header, v.width, "…"), v.strip(), lipgloss.NewStyle().Foreground(t.Border).Render(strings.Repeat("─", v.width))}

	v.clamp()
	body := v.lines()
	end := min(v.scroll+v.bodyHeight(), len(body))
	shown := body[v.scroll:end]
	out = append(out, shown...)
	for i := len(shown); i < v.bodyHeight(); i++ {
		out = append(out, "")
	}
	hint := "←/→ doc · ↑/↓ scroll · r reload · esc close"
	if len(body) > v.bodyHeight() {
		hint = fmt.Sprintf("%d–%d of %d · ", v.scroll+1, end, len(body)) + hint
	}
	out = append(out, muted.Render(xansi.Truncate(hint, v.width, "…")))
	return strings.Join(out, "\n")
}

// strip is the doc strip: every doc's name, the current one marked, windowed
// around the current one when the names overflow the width.
func (v *DocsView) strip() string {
	if len(v.docs) == 0 {
		return ""
	}
	t := CurrentTheme()
	on := lipgloss.NewStyle().Bold(true).Underline(true).Foreground(t.Accent)
	off := lipgloss.NewStyle().Foreground(t.InkMuted)
	sep := off.Render(" · ")
	names := make([]string, len(v.docs))
	for i, d := range v.docs {
		if i == v.cur {
			names[i] = on.Render(TerminalSafeText(d.Name))
		} else {
			names[i] = off.Render(TerminalSafeText(d.Name))
		}
	}
	// Drop names from the far side of the current one until the strip fits.
	lo, hi := 0, len(names)
	for lipgloss.Width(stripJoin(names[lo:hi], sep, lo > 0, hi < len(names))) > v.width && hi-lo > 1 {
		if v.cur-lo > hi-1-v.cur {
			lo++
		} else {
			hi--
		}
	}
	return xansi.Truncate(stripJoin(names[lo:hi], sep, lo > 0, hi < len(names)), v.width, "…")
}

func stripJoin(names []string, sep string, before, after bool) string {
	s := strings.Join(names, sep)
	if before {
		s = "…" + sep + s
	}
	if after {
		s += sep + "…"
	}
	return s
}
