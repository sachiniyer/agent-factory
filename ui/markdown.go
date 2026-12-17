package ui

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"
)

// RenderMarkdown renders a proposal doc for the TUI's read-only Docs view
// (#8449 TP-9): headings, paragraphs, lists and task lists, block quotes, the
// proposal callouts (`> [!question]`, `> [!todo]`, `> [!decision]`, in the web
// editor's colours), fenced code, tables and rules, with **bold**, *emphasis*,
// `code` and links inline; an HTML comment (the templates' section guidance)
// reads as its text, dimmed. It returns display lines no wider than width.
//
// It is deliberately a small line-oriented renderer, not a CommonMark engine:
// proposal docs are the templates' plain markdown, and the repo carries no
// markdown library — the one future.md names (glamour) would bring goldmark,
// chroma and an HTML sanitizer into the binary for a read-only view. A
// construct it does not know reads as its source text, which is what the web
// editor shows for it too (a mermaid block, for one, stays its source).
func RenderMarkdown(src string, width int) []string {
	if width < 10 {
		width = 10
	}
	r := mdRenderer{width: width, styles: newMDStyles()}
	// The doc is untrusted (agents write it): no escape sequence or control
	// character in it may reach the terminal, whatever block it sits in.
	src = TerminalSafeText(strings.ReplaceAll(src, "\r\n", "\n"))
	r.render(strings.Split(src, "\n"))
	return r.out
}

type mdStyles struct {
	h1, h2, h3, bold, em, code, link, muted, rule lipgloss.Style
	callout                                       map[string]lipgloss.Style
}

func newMDStyles() mdStyles {
	t := CurrentTheme()
	return mdStyles{
		h1:    lipgloss.NewStyle().Bold(true).Foreground(t.Accent),
		h2:    lipgloss.NewStyle().Bold(true).Foreground(t.Ink),
		h3:    lipgloss.NewStyle().Bold(true).Foreground(t.InkMuted),
		bold:  lipgloss.NewStyle().Bold(true),
		em:    lipgloss.NewStyle().Italic(true),
		code:  lipgloss.NewStyle().Foreground(t.Accent),
		link:  lipgloss.NewStyle().Underline(true),
		muted: lipgloss.NewStyle().Foreground(t.InkMuted),
		rule:  lipgloss.NewStyle().Foreground(t.Border),
		callout: map[string]lipgloss.Style{
			"question": lipgloss.NewStyle().Foreground(t.CalloutQuestion),
			"todo":     lipgloss.NewStyle().Foreground(t.CalloutTodo),
			"decision": lipgloss.NewStyle().Foreground(t.CalloutDecision),
		},
	}
}

// calloutLabels are the web editor's callout names (web/src/callouts.ts).
var calloutLabels = map[string]string{"question": "Question", "todo": "To do", "decision": "Decision"}

var (
	mdFence    = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})[ \t]*([^`]*)$")
	mdHeading  = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*))?$`)
	mdQuote    = regexp.MustCompile(`^ {0,3}>[ \t]?(.*)$`)
	mdCallout  = regexp.MustCompile(`(?i)^\[!(question|todo|decision)\][ \t]*(.*)$`)
	mdBullet   = regexp.MustCompile(`^([ \t]*)([-*+])[ \t]+(.*)$`)
	mdOrdered  = regexp.MustCompile(`^([ \t]*)(\d{1,9})[.)][ \t]+(.*)$`)
	mdTask     = regexp.MustCompile(`^\[([ xX])\][ \t]+(.*)$`)
	mdTableSep = regexp.MustCompile(`^[ \t]*\|?[ \t]*:?-{1,}:?[ \t]*(\|[ \t]*:?-{1,}:?[ \t]*)*\|?[ \t]*$`)
)

type mdRenderer struct {
	width  int
	styles mdStyles
	out    []string
}

// blank adds one empty line, never two in a row and never at the top.
func (r *mdRenderer) blank() {
	if len(r.out) > 0 && r.out[len(r.out)-1] != "" {
		r.out = append(r.out, "")
	}
}

// wrap word-wraps styled text to the width left after prefix, hanging every
// continuation line under the first line's text.
func (r *mdRenderer) wrap(prefix, hang, text string) {
	avail := r.width - lipgloss.Width(prefix)
	if avail < 4 {
		avail = 4
	}
	lines := strings.Split(xansi.Wrap(text, avail, ""), "\n")
	for i, l := range lines {
		p := prefix
		if i > 0 {
			p = hang
		}
		r.out = append(r.out, p+l)
	}
}

func (r *mdRenderer) render(lines []string) {
	var para []string
	flush := func() {
		if len(para) == 0 {
			return
		}
		r.wrap("", "", r.inline(strings.Join(para, " ")))
		para = nil
		r.blank()
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			flush()
		case strings.HasPrefix(trimmed, "<!--"):
			flush()
			i = r.comment(lines, i)
		case mdFence.MatchString(line):
			flush()
			i = r.fence(lines, i)
		case mdHeading.MatchString(line):
			flush()
			r.heading(line)
		// A thematic break outranks a list item, as CommonMark orders them:
		// "- - -" and "* * *" are rules, not bullets (#8531 review).
		case isThematicBreak(line):
			flush()
			r.out = append(r.out, r.styles.rule.Render(strings.Repeat("─", r.width)))
			r.blank()
		case mdQuote.MatchString(line):
			flush()
			i = max(r.quote(lines, i), i)
		case mdBullet.MatchString(line) || mdOrdered.MatchString(line):
			flush()
			// max keeps the loop moving even if a block consumed nothing:
			// rendering runs on the UI's draw path, so a line revisited
			// forever would freeze the TUI.
			i = max(r.list(lines, i), i)
		case strings.HasPrefix(trimmed, "|") && i+1 < len(lines) && mdTableSep.MatchString(lines[i+1]):
			flush()
			i = max(r.table(lines, i), i)
		default:
			para = append(para, trimmed)
		}
	}
	flush()
	for len(r.out) > 0 && r.out[len(r.out)-1] == "" {
		r.out = r.out[:len(r.out)-1]
	}
}

// isThematicBreak reports a CommonMark thematic break: up to three spaces of
// indent, then three or more of one of -, * or _, with any spaces or tabs
// between them and nothing else. Go's regexp has no backreference to say "the
// same marker throughout", hence the loop.
func isThematicBreak(line string) bool {
	indent := len(line) - len(strings.TrimLeft(line, " "))
	if indent > 3 {
		return false
	}
	var marker rune
	n := 0
	for _, c := range line[indent:] {
		switch {
		case c == ' ' || c == '\t':
		case (c == '-' || c == '*' || c == '_') && (marker == 0 || c == marker):
			marker = c
			n++
		default:
			return false
		}
	}
	return n >= 3
}

// headingText is an ATX heading's content without its optional closing
// sequence. Per CommonMark the closing run of '#' counts only when it is the
// whole content or follows a space or tab, so "C#" keeps its '#' while
// "Title ##" drops the run (#8531 review). Backslash escapes are not handled:
// "foo \###" keeps its text as written.
func headingText(content string) string {
	content = strings.TrimRight(content, " \t")
	trimmed := strings.TrimRight(content, "#")
	switch {
	case trimmed == "":
		return ""
	case trimmed != content && (strings.HasSuffix(trimmed, " ") || strings.HasSuffix(trimmed, "\t")):
		return strings.TrimRight(trimmed, " \t")
	}
	return content
}

// comment renders an HTML comment — the templates' guidance for each section —
// as its text, dimmed, and returns the index of the line that closes it.
func (r *mdRenderer) comment(lines []string, start int) int {
	var text []string
	i := start
	for ; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if i == start {
			l = strings.TrimPrefix(l, "<!--")
		}
		end := strings.Contains(l, "-->")
		l, _, _ = strings.Cut(l, "-->")
		if l = strings.TrimSpace(l); l != "" {
			text = append(text, l)
		}
		if end {
			break
		}
	}
	if len(text) > 0 {
		r.wrap("", "", r.styles.muted.Render(strings.Join(text, " ")))
		r.blank()
	}
	return min(i, len(lines)-1)
}

func (r *mdRenderer) heading(line string) {
	m := mdHeading.FindStringSubmatch(line)
	m[2] = headingText(m[2])
	style := r.styles.h3
	switch len(m[1]) {
	case 1:
		style = r.styles.h1
	case 2:
		style = r.styles.h2
	}
	r.blank()
	r.wrap("", "", style.Render(stripInline(m[2])))
	if len(m[1]) == 1 {
		r.out = append(r.out, r.styles.rule.Render(strings.Repeat("─", min(r.width, max(lipgloss.Width(stripInline(m[2])), 3)))))
	}
	r.blank()
}

// fence renders a fenced code block verbatim, indented, and returns the index
// of its closing fence (or the last line, for an unclosed block).
func (r *mdRenderer) fence(lines []string, start int) int {
	m := mdFence.FindStringSubmatch(lines[start])
	marker, info := m[1], strings.TrimSpace(m[2])
	if info != "" {
		r.out = append(r.out, r.styles.muted.Render("  "+info))
	}
	i := start + 1
	for ; i < len(lines); i++ {
		if c := mdFence.FindStringSubmatch(lines[i]); c != nil && c[1][0] == marker[0] && len(c[1]) >= len(marker) && strings.TrimSpace(c[2]) == "" {
			break
		}
		code := strings.ReplaceAll(lines[i], "\t", "    ")
		for _, part := range strings.Split(xansi.Hardwrap(code, max(r.width-4, 4), true), "\n") {
			r.out = append(r.out, "  "+r.styles.code.Render("│ ")+part)
		}
	}
	r.blank()
	return i
}

// quote renders a block quote, or a proposal callout when its first line is
// `[!question]`, `[!todo]` or `[!decision]`. A callout ends where the quote
// ends or where another callout opens, as in the web editor.
func (r *mdRenderer) quote(lines []string, start int) int {
	first := mdQuote.FindStringSubmatch(lines[start])[1]
	kind, title := "", ""
	if c := mdCallout.FindStringSubmatch(strings.TrimSpace(first)); c != nil {
		kind, title = strings.ToLower(c[1]), c[2]
	}
	var body []string
	i := start
	if kind != "" {
		i++
	}
	for ; i < len(lines); i++ {
		q := mdQuote.FindStringSubmatch(lines[i])
		if q == nil {
			break
		}
		if i > start && mdCallout.MatchString(strings.TrimSpace(q[1])) {
			break
		}
		body = append(body, q[1])
	}
	bar := r.styles.muted.Render("│ ")
	if kind != "" {
		style := r.styles.callout[kind]
		bar = style.Render("│ ")
		head := style.Bold(true).Render(calloutLabels[kind])
		if t := strings.TrimSpace(title); t != "" {
			head += style.Render(" · ") + r.inline(t)
		}
		r.wrap(bar, bar, head)
	}
	sub := mdRenderer{width: max(r.width-2, 8), styles: r.styles}
	sub.render(body)
	for _, l := range sub.out {
		r.out = append(r.out, bar+l)
	}
	r.blank()
	return i - 1
}

// list renders consecutive list items, nesting by indent, and returns the index
// of the last line it consumed. A plain line right after an item continues it
// (a lazy continuation), as markdown reads it.
func (r *mdRenderer) list(lines []string, start int) int {
	type item struct{ prefix, text string }
	var items []item
	i := start
	for ; i < len(lines); i++ {
		line := lines[i]
		var indent, marker, text string
		if isThematicBreak(line) {
			break
		}
		if m := mdBullet.FindStringSubmatch(line); m != nil {
			indent, marker, text = m[1], "•", m[3]
		} else if m := mdOrdered.FindStringSubmatch(line); m != nil {
			indent, marker, text = m[1], m[2]+".", m[3]
		} else if strings.TrimSpace(line) != "" && len(items) > 0 && !mdHeading.MatchString(line) &&
			!mdQuote.MatchString(line) && !mdFence.MatchString(line) {
			items[len(items)-1].text += " " + strings.TrimSpace(line)
			continue
		} else {
			break
		}
		if t := mdTask.FindStringSubmatch(text); t != nil {
			marker, text = "☐", t[2]
			if t[1] != " " {
				marker = "☑"
			}
		}
		depth := len(strings.ReplaceAll(indent, "\t", "    ")) / 2
		items = append(items, item{prefix: strings.Repeat("  ", depth) + marker + " ", text: text})
	}
	for _, it := range items {
		r.wrap(it.prefix, strings.Repeat(" ", lipgloss.Width(it.prefix)), r.inline(it.text))
	}
	r.blank()
	return i - 1
}

func (r *mdRenderer) table(lines []string, start int) int {
	i := start
	for ; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "|") {
			break
		}
		if i == start+1 {
			r.out = append(r.out, r.styles.rule.Render(strings.Repeat("─", min(r.width, lipgloss.Width(lines[start])))))
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for k, c := range cells {
			cells[k] = r.inline(strings.TrimSpace(c))
			if i == start {
				cells[k] = r.styles.bold.Render(stripInline(strings.TrimSpace(c)))
			}
		}
		r.wrap("", "  ", strings.Join(cells, r.styles.muted.Render(" │ ")))
	}
	r.blank()
	return i - 1
}

var (
	mdInlineCode = regexp.MustCompile("`([^`]+)`")
	mdImage      = regexp.MustCompile(`!\[([^\]]*)\]\(([^)\s]*)[^)]*\)`)
	mdLink       = regexp.MustCompile(`\[([^\]]+)\]\(([^)\s]*)[^)]*\)`)
	mdBold       = regexp.MustCompile(`\*\*([^*]+)\*\*|__([^_]+)__`)
	mdEm         = regexp.MustCompile(`(^|[^*\w])\*([^*\s][^*]*)\*|(^|[^_\w])_([^_\s][^_]*)_`)
)

// inline styles one line of markdown text. Code spans are cut out first so
// their contents are never read as emphasis or links.
func (r *mdRenderer) inline(s string) string {
	var spans []string
	s = mdInlineCode.ReplaceAllStringFunc(s, func(m string) string {
		spans = append(spans, r.styles.code.Render(mdInlineCode.FindStringSubmatch(m)[1]))
		return fmt.Sprintf("\x00%d\x00", len(spans)-1)
	})
	s = mdImage.ReplaceAllStringFunc(s, func(m string) string {
		return r.styles.muted.Render("[image: " + mdImage.FindStringSubmatch(m)[1] + "]")
	})
	s = mdLink.ReplaceAllStringFunc(s, func(m string) string {
		p := mdLink.FindStringSubmatch(m)
		text := r.styles.link.Render(p[1])
		if p[2] != "" && p[2] != p[1] && !strings.HasPrefix(p[2], "#") {
			text += r.styles.muted.Render(" (" + p[2] + ")")
		}
		return text
	})
	s = mdBold.ReplaceAllStringFunc(s, func(m string) string {
		p := mdBold.FindStringSubmatch(m)
		return r.styles.bold.Render(p[1] + p[2])
	})
	s = mdEm.ReplaceAllStringFunc(s, func(m string) string {
		p := mdEm.FindStringSubmatch(m)
		if p[2] != "" {
			return p[1] + r.styles.em.Render(p[2])
		}
		return p[3] + r.styles.em.Render(p[4])
	})
	for k, span := range spans {
		s = strings.Replace(s, fmt.Sprintf("\x00%d\x00", k), span, 1)
	}
	return s
}

// stripInline drops inline markers from text that gets one style throughout,
// such as a heading.
func stripInline(s string) string {
	s = mdInlineCode.ReplaceAllString(s, "$1")
	s = mdLink.ReplaceAllString(s, "$1")
	s = mdBold.ReplaceAllString(s, "$1$2")
	return s
}
