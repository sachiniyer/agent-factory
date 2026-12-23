package tree

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"
	"github.com/muesli/termenv"
	"github.com/sachiniyer/agent-factory/ui/theme"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// brailleFrame matches any Braille-pattern glyph — the shape the (now removed)
// bubbles spinner animated the status cell through. After #1766 no status cell
// may contain one: a working/busy row shows nothing, never an animated frame.
var brailleFrame = regexp.MustCompile(`[\x{2800}-\x{28FF}]`)

// TestInstanceRendererRemoteBadge pins the sidebar "[remote]" title badge to the
// backend's WorkspaceRemote capability rather than a Type()=="remote" check
// (#1592 Phase 1 PR2): a hook-backed (remote-workspace) instance is prefixed,
// a local one is not.
func TestInstanceRendererRemoteBadge(t *testing.T) {
	r := NewInstanceRenderer()
	r.SetWidth(60)

	render := func(t *testing.T, remote bool) string {
		t.Helper()
		inst, err := session.NewInstance(session.InstanceOptions{
			Title:   "feature",
			Path:    t.TempDir(),
			Program: "test",
		})
		require.NoError(t, err)
		if remote {
			inst.SetBackend(&session.HookBackend{})
			require.Equal(t, session.WorkspaceRemote, inst.Capabilities().Workspace)
		}
		return ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	}

	assert.Contains(t, render(t, true), "[remote] feature",
		"a remote-workspace instance must carry the [remote] title badge")
	assert.NotContains(t, render(t, false), "[remote]",
		"a local instance must not carry the [remote] badge")
}

func TestInstanceRendererShowsSnapshotArchiveWarning(t *testing.T) {
	const warning = "restore completed with an incomplete archive: complete original tree retained at /retained/source"
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "archive-warning", Title: "feature", Branch: "af-feature",
		Status: session.Archived, Liveness: session.LiveArchived,
		Program: "test", BackendType: "remote", ArchiveWarning: warning,
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(220)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "[archive incomplete] [remote] feature",
		"a recovered incomplete session must remain visibly exceptional in the TUI")
	assert.Contains(t, out, "/retained/source",
		"the persistent notice must keep the location of the complete retained source visible")
}

func TestInstanceRendererKeepsRetainedSourceAtNormalWidth(t *testing.T) {
	const warning = "restore completed with an incomplete archive: af skipped 1 unreadable file; complete original tree(s) were retained at \"/retained/source\"; skipped paths: \"private/credential\""
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "archive-warning-width", Title: "feature", Branch: "af-feature",
		Status: session.Lost, Liveness: session.LiveLost,
		Program: "test", BackendType: "remote", ArchiveWarning: warning,
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(100)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "/retained/source",
		"a normal-width rail must show where the complete source remains, not only the warning preamble")
}

// TestInstanceRendererShowsCallbackUnavailable is the TUI half of #5571 W3.1:
// a sandbox whose callback credential could not be minted still runs, but its
// row must carry the shared "af callback unavailable: …" phrase verbatim — the
// picker's JSON, the web banner and this row all name it identically so a user
// greps one string and finds every place af said it.
func TestInstanceRendererShowsCallbackUnavailable(t *testing.T) {
	const reason = "the listener moved while the sandbox was being provisioned"
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "callback-unavailable", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "test", BackendType: "sandbox",
		CallbackUnavailable: reason,
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(220)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, session.CallbackUnavailablePrefix+reason,
		"the callback notice must render under the cross-surface prefix")
}

// TestInstanceRendererShowsBothWarnings is the stacking case: a session can
// carry an incomplete archive AND a missing callback, and neither notice may
// eat the other.
func TestInstanceRendererShowsBothWarnings(t *testing.T) {
	const callbackReason = "the daemon attached no callback credential minter to this session"
	const archiveWarning = "restore completed with an incomplete archive: complete original tree retained at /retained/source"
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "both-warnings", Title: "feature", Branch: "af-feature",
		Status: session.Archived, Liveness: session.LiveArchived,
		Program: "test", BackendType: "sandbox",
		ArchiveWarning:      archiveWarning,
		CallbackUnavailable: callbackReason,
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(220)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "/retained/source")
	assert.Contains(t, out, session.CallbackUnavailablePrefix+callbackReason)
}

// TestInstanceRendererShowsAgentConfigSkipped is the TUI half of #6337: a
// sandbox whose declared agent-config file could not be placed still runs, but
// its row must carry the shared "af agent config skipped: …" phrase — the same
// cross-surface contract the callback notice holds (#5571 W3.1).
func TestInstanceRendererShowsAgentConfigSkipped(t *testing.T) {
	skipped := []string{
		"claude:CLAUDE.md: stat /home/op/.claude/CLAUDE.md: no such file or directory",
		"claude:.claude.json: /home/op/.claude.json is 99999999 bytes, over the 67108864-byte bound",
	}
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "agent-config-skipped", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "test", BackendType: "sandbox",
		AgentConfigSkipped: skipped,
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(220)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, session.AgentConfigSkippedPrefix+skipped[0],
		"the skip notice must render under the cross-surface prefix")
	assert.Contains(t, out, skipped[1], "every skipped entry renders, not only the first")
}

// TestInstanceRendererKeepsDescriptionWithAgentConfigSkipped is the
// description-clearing half of #6337: a collapsed row that carries ONLY the
// skip warning must still keep its branch/location description beside it —
// the same visibility rule archive and callback warnings already hold.
func TestInstanceRendererKeepsDescriptionWithAgentConfigSkipped(t *testing.T) {
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "agent-config-skipped-desc", Title: "feature", Branch: "af-feature",
		Status: session.Running, Liveness: session.LiveRunning,
		Program: "test", BackendType: "sandbox",
		AgentConfigSkipped: []string{"claude:CLAUDE.md: missing"},
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(220)
	out := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, false), "")
	assert.Contains(t, out, "af-feature",
		"a collapsed row warning about skipped config must keep its branch line")
	assert.Contains(t, out, session.AgentConfigSkippedPrefix,
		"and still carries the warning itself")
}

// TestInstanceRendererNamePlaceholder pins the autocreate-name shadow text
// (#2470): the row of the instance being named shows the suggested name while its
// title is empty, and only that row, and only while empty.
func TestInstanceRendererNamePlaceholder(t *testing.T) {
	mk := func(title string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
		require.NoError(t, err)
		return inst
	}
	naming := mk("")
	other := mk("beta")

	r := NewInstanceRenderer()
	r.SetWidth(60)
	r.SetNamePlaceholder(naming, "brave-otter")

	plain := func(inst *session.Instance) string {
		return ansiEscape.ReplaceAllString(r.Render(inst, 1, true, false, false), "")
	}

	// The empty-title naming row shows the placeholder.
	assert.Contains(t, plain(naming), "brave-otter",
		"the named row must show the suggested name as shadow text")

	// A different instance never borrows the placeholder.
	assert.NotContains(t, plain(other), "brave-otter",
		"only the named instance's row shows the placeholder")
	assert.Contains(t, plain(other), "beta")

	// The instant the title is non-empty the placeholder is gone — even a single
	// space counts as "the user typed".
	require.NoError(t, naming.SetTitle(" "))
	assert.NotContains(t, plain(naming), "brave-otter",
		"typing any character hides the placeholder")

	require.NoError(t, naming.SetTitle("typed"))
	out := plain(naming)
	assert.Contains(t, out, "typed")
	assert.NotContains(t, out, "brave-otter")

	// Cleared placeholder shows nothing special on the (re-emptied) row.
	require.NoError(t, naming.SetTitle(""))
	r.SetNamePlaceholder(nil, "")
	assert.NotContains(t, plain(naming), "brave-otter", "a cleared placeholder is not rendered")
}

// boldSeq matches an SGR sequence whose FIRST parameter is 1 — the bold
// attribute lipgloss emits ahead of its color parameters.
var boldSeq = regexp.MustCompile(`\x1b\[1;|\x1b\[1m`)

// TestInstanceRendererNamingTitleRejected pins the create form's refused-name
// mark (#8026): while the naming row's rejected title stays armed for
// replace-on-type, its title line renders bold on top of the selected-row
// treatment — "type to replace" rather than an ordinary selected title.
func TestInstanceRendererNamingTitleRejected(t *testing.T) {
	// Force a real color profile so lipgloss emits the SGR sequences the
	// assertions match on; the Ascii profile used by default in non-TTY test
	// runs strips all styling, bold included.
	prevProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prevProfile) })

	mk := func(title string) *session.Instance {
		inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
		require.NoError(t, err)
		return inst
	}
	naming := mk("alpha")
	other := mk("beta")

	r := NewInstanceRenderer()
	r.SetWidth(60)
	r.SetNamingTitleRejectedCheck(func(inst *session.Instance) bool {
		return inst == naming
	})

	render := func(inst *session.Instance) string {
		return r.Render(inst, 1, true, false, false)
	}

	armed := render(naming)
	assert.Regexp(t, boldSeq, armed,
		"the armed naming row's title must carry the bold mark")
	assert.NotRegexp(t, boldSeq, render(other),
		"an instance the check does not arm renders as a plain selected row")

	// Clearing the predicate renders the same row without the mark, so the
	// mark — not the row or its title — is what changed the render.
	r.SetNamingTitleRejectedCheck(nil)
	unarmed := render(naming)
	assert.NotRegexp(t, boldSeq, unarmed,
		"an unarmed naming row renders as a plain selected row")
	assert.NotEqual(t, armed, unarmed,
		"the mark must change the armed row's own render, not just the check")
}

// effectiveWidth models a sidebar-style content buffer (narrower than the
// allocation) so the renderer tests exercise an effective content width the
// way the sidebar passes one to SetWidth in production. Inlined rather than
// imported: these tests live in package tree, and importing ui (which imports
// tree) would cycle.
func effectiveWidth(width int) int {
	return int(float64(width) * 0.9)
}

// branchLineIndent renders an instance at the given 1-based display index and
// returns the number of leading whitespace cells in front of the branch icon.
// Instance indices are no longer rendered (#1494), so secondary-row indentation
// must not change as idx crosses power-of-10 boundaries.
func branchLineIndent(t *testing.T, idx int) int {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "feature",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)
	inst.Branch = "feature"

	r := NewInstanceRenderer()
	r.SetWidth(60) // wide enough to render the full branch line

	out := r.Render(inst, idx, false, false, true)
	for _, line := range strings.Split(out, "\n") {
		clean := ansiEscape.ReplaceAllString(line, "")
		if pos := strings.Index(clean, branchIcon); pos >= 0 {
			return len([]rune(clean[:pos]))
		}
	}
	t.Fatalf("no branch line found in rendered output for idx=%d:\n%s", idx, out)
	return -1
}

// TestInstanceRendererOmitsInstanceIndex guards #1494: the sidebar row may
// still carry tree arrows and state glyphs, but it must not render a leading
// "1. title" / "42. title" instance index.
func TestInstanceRendererOmitsInstanceIndex(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "feature",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(60)
	indexPrefix := regexp.MustCompile(`\b\d+\.\s+feature`)
	for _, idx := range []int{1, 9, 10, 99, 100, 10000} {
		out := r.Render(inst, idx, false, false, false)
		lines := strings.Split(ansiEscape.ReplaceAllString(out, ""), "\n")
		require.Len(t, lines, 1)
		assert.Contains(t, lines[0], "feature")
		assert.NotRegexp(t, indexPrefix, lines[0],
			"instance row rendered the display index at idx=%d", idx)
	}
}

// TestInstanceRendererSecondaryIndentIgnoresIndex keeps the branch-line
// indentation stable now that idx is display-only input rather than a rendered
// prefix component.
func TestInstanceRendererSecondaryIndentIgnoresIndex(t *testing.T) {

	base := branchLineIndent(t, 1)
	for _, idx := range []int{9, 10, 11, 99, 100, 101, 999, 1000, 1001, 9999, 10000} {
		got := branchLineIndent(t, idx)
		require.Equalf(t, base, got,
			"branch line indent at idx=%d (%d) must match idx=1 (%d); idx leaked into display",
			idx, got, base)
	}
}

// renderForTerminal renders an instance at the sidebar width app.go derives
// from the given terminal width, and returns the rendered title line. The
// renderer wraps each section in lipgloss padding, so the visible title
// content sits on line 1 (after the top-padding line).
func renderForTerminal(t *testing.T, terminalW int, inst *session.Instance) (titleLine string, sidebarW int) {
	t.Helper()
	sidebarW = int(float32(terminalW) * 0.3)
	r := NewInstanceRenderer()
	r.SetWidth(effectiveWidth(sidebarW))
	out := r.Render(inst, 1, false, false, false)
	lines := strings.Split(out, "\n")
	require.GreaterOrEqual(t, len(lines), 1, "renderer should emit at least a title row")
	titleLine = lines[0]
	return titleLine, sidebarW
}

// TestInstanceRendererNarrowTerminalNoOverflow guards against the regression
// reported in #466: at 40-43 column terminal widths the sidebar's instance
// row ended with a "..." artifact that pushed the rendered line one cell past
// the sidebar container width.
func TestInstanceRendererNarrowTerminalNoOverflow(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "long-feature",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)

	cases := []struct {
		name              string
		terminalW         int
		expectFullTitle   bool
		expectEllipsis    bool
		expectNoOverflow  bool
		expectNoTitleTail bool
	}{
		// Plenty of room — full title, no truncation. (Wider than the pre-tree
		// test's 80: the ▸/▾ arrow cell costs 2 prefix cells, #1024 PR 3.)
		{name: "width90", terminalW: 90, expectFullTitle: true, expectNoOverflow: true},
		// Some truncation, room for the ellipsis.
		{name: "width50", terminalW: 50, expectEllipsis: true, expectNoOverflow: true},
		// Bug range: widthAvail is positive but less than the 3-cell ellipsis.
		// The fix must drop the tail rather than render a "..." artifact.
		{name: "width43", terminalW: 43, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width42", terminalW: 42, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width41", terminalW: 41, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width40", terminalW: 40, expectNoOverflow: true, expectNoTitleTail: true},
		// Bug range from #646: widthAvail goes non-positive so the
		// truncation block used to be skipped entirely and the rendered
		// row spilled past sidebarW. Sweep 30..39 inclusive — every row
		// must fit within the sidebar container width and must not leave
		// a stray "..." artifact.
		{name: "width39", terminalW: 39, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width38", terminalW: 38, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width37", terminalW: 37, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width36", terminalW: 36, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width35", terminalW: 35, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width34", terminalW: 34, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width33", terminalW: 33, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width32", terminalW: 32, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width31", terminalW: 31, expectNoOverflow: true, expectNoTitleTail: true},
		{name: "width30", terminalW: 30, expectNoOverflow: true, expectNoTitleTail: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			titleLine, sidebarW := renderForTerminal(t, tc.terminalW, inst)
			w := lipgloss.Width(titleLine)

			if tc.expectFullTitle {
				assert.Contains(t, titleLine, inst.Title, "wide terminal should render the full title")
				assert.NotContains(t, titleLine, "…", "wide terminal should not truncate")
			}
			if tc.expectEllipsis {
				assert.Contains(t, titleLine, "…", "title should be truncated with ellipsis when there is room for it")
			}
			if tc.expectNoOverflow {
				assert.LessOrEqualf(t, w, sidebarW,
					"title line width (%d) must fit within sidebar container width (%d) at terminal=%d",
					w, sidebarW, tc.terminalW)
			}
			if tc.expectNoTitleTail {
				// Strip trailing padding, then the visible title text must
				// not end with a stray ellipsis from a negative-width
				// runewidth.Truncate call.
				trimmed := strings.TrimRight(titleLine, " ")
				assert.Falsef(t, strings.HasSuffix(trimmed, "..."),
					"narrow terminal must not produce a '...' artifact; got %q", titleLine)
			}
		})
	}
}

// branchLineForTerminal renders an instance at the sidebar width app.go
// derives from terminalW and returns the rendered secondary row — the one
// carrying the ⎇ branch glyph.
func branchLineForTerminal(t *testing.T, terminalW int, inst *session.Instance) (branchLine string, sidebarW int) {
	t.Helper()
	sidebarW = int(float32(terminalW) * 0.3)
	r := NewInstanceRenderer()
	r.SetWidth(effectiveWidth(sidebarW))
	out := r.Render(inst, 1, false, false, true)
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(ansiEscape.ReplaceAllString(line, ""), branchIcon) {
			return line, sidebarW
		}
	}
	t.Fatalf("no branch line found in rendered output:\n%s", out)
	return "", sidebarW
}

// TestInstanceRendererBranchLineNarrowWidth guards the #1772-review fix: the
// branch-name truncation must budget for the one-cell "…" tail (U+2026), not
// the old three-cell ASCII "..." reservation (remainingWidth-3), which
// over-reserved two cells and mis-truncated at narrow widths. Across a sweep of
// narrow-to-medium widths the rendered branch row must (a) stay within the
// sidebar container, (b) never emit an ASCII "..." artifact, and (c) truncate
// with a "…" tail where it doesn't fit.
func TestInstanceRendererBranchLineNarrowWidth(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "feature",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)
	// Single-goroutine test: set the branch directly (GetBranch reads this).
	inst.Branch = "very-long-feature-branch-name-that-must-truncate"

	sawEllipsis := false
	for terminalW := 30; terminalW <= 120; terminalW++ {
		branchLine, sidebarW := branchLineForTerminal(t, terminalW, inst)
		clean := ansiEscape.ReplaceAllString(branchLine, "")
		assert.LessOrEqualf(t, lipgloss.Width(branchLine), sidebarW,
			"branch line width (%d) must fit sidebar container (%d) at terminal=%d",
			lipgloss.Width(branchLine), sidebarW, terminalW)
		assert.NotContainsf(t, clean, "...",
			"branch line must not carry an ASCII '...' artifact at terminal=%d", terminalW)
		if strings.Contains(clean, "…") {
			sawEllipsis = true
		}
	}
	assert.True(t, sawEllipsis,
		"a long branch must truncate with a '…' tail at some swept width")
}

// TestInstanceRendererDeletingMarker pins the #844 sidebar treatment: a row
// whose teardown is running in the background must carry an explicit
// "[deleting]" marker (a bare working row shows no status glyph).
func TestInstanceRendererDeletingMarker(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "going-away",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)

	inst.SetStatusForTest(session.Ready)
	before, _ := renderForTerminal(t, 120, inst)
	assert.NotContains(t, before, "[deleting]")

	inst.SetStatusForTest(session.Deleting)
	after, _ := renderForTerminal(t, 120, inst)
	assert.Contains(t, after, "[deleting]", "deleting rows must be explicitly marked")
	assert.Contains(t, after, "going-away", "the title must remain visible while deleting")
}

// TestInstanceRendererLimitReachedMarker guards the #1195 exhaustive-render
// requirement for #1146: a LimitReached liveness renders its own explicit marker
// (no silent default / blank dot). #1204 refines the label + reset time on top.
func TestInstanceRendererLimitReachedMarker(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "throttled",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)

	_ = inst.Transition(session.ObserveLiveness(session.LiveLimitReached))
	out, _ := renderForTerminal(t, 120, inst)
	assert.Contains(t, out, "[limit]", "a usage-limit-reached row must be explicitly marked (#1146)")
	assert.Contains(t, out, "throttled", "the title must remain visible")
}

func TestInstanceRendererModelChangeMarker(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "security-review",
		Path:    t.TempDir(),
		Program: "codex",
	})
	require.NoError(t, err)
	require.True(t, inst.ReconcileAgentModelChange(session.NewAgentModelChange(
		"gpt-5.6-sol max",
		"gpt-5.6-luna low",
	)))

	out, _ := renderForTerminal(t, 160, inst)
	assert.Contains(t, ansiEscape.ReplaceAllString(out, ""), "[model changed] security-review",
		"a healthy-looking session must still surface its verified model change")

	inst.SetBackend(&session.HookBackend{})
	_ = inst.Transition(session.ObserveLiveness(session.LiveLost))
	out, _ = renderForTerminal(t, 160, inst)
	assert.Contains(t, ansiEscape.ReplaceAllString(out, ""), "[model changed] [lost] [remote]",
		"the diagnostic stays outermost when lower-priority row prefixes coexist")
}

// TestInstanceRendererStatusGlyphs pins the #1766 status-cell contract, the same
// (Liveness, InFlightOp)→glyph mapping the web mirrors (web/src/status.ts): only a
// waiting/Ready session shows the green ● dot; every working/busy state — LiveRunning
// or ANY in-flight op (create/restore/kill/archive) — shows NO status glyph and NO
// animated spinner frame; the terminal/error states keep their STATIC glyphs (◌/○/◆/▧).
// An in-flight create/restore is a LOADING state that draws a clean blank cell — no
// dot, no spinner, no stale glyph — and the op axis deliberately masks the liveness
// glyph so a restoring-but-still-Archived row never leaks the ▧ nor a premature dot.
func TestInstanceRendererStatusGlyphs(t *testing.T) {
	newInst := func(t *testing.T, title string) *session.Instance {
		t.Helper()
		inst, err := session.NewInstance(session.InstanceOptions{
			Title: title, Path: t.TempDir(), Program: "test",
		})
		require.NoError(t, err)
		return inst
	}
	// cell renders inst at a wide width and returns the ANSI-stripped title line —
	// the row's status glyph sits at its trailing edge.
	cell := func(t *testing.T, inst *session.Instance) string {
		t.Helper()
		title, _ := renderForTerminal(t, 120, inst)
		return ansiEscape.ReplaceAllString(title, "")
	}
	// allGlyphs is every positive/terminal status glyph; a working row must show none.
	allGlyphs := []string{"●", "○", "◌", "▧", "◆"}

	t.Run("ready shows the green dot", func(t *testing.T) {
		inst := newInst(t, "waiting")
		require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveReady)))
		clean := cell(t, inst)
		assert.Contains(t, clean, "●", "a waiting/Ready row must show the green ● dot")
		assert.NotRegexp(t, brailleFrame, clean, "the ready dot is static, never an animated frame")
	})

	t.Run("running shows no status glyph", func(t *testing.T) {
		inst := newInst(t, "busy")
		require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveRunning)))
		clean := cell(t, inst)
		assert.NotRegexp(t, brailleFrame, clean, "a working row must not render a spinner frame")
		for _, g := range allGlyphs {
			assert.NotContainsf(t, clean, g, "a working row must not show the %s status glyph", g)
		}
	})

	for _, op := range []session.InFlightOp{session.OpKilling, session.OpArchiving} {
		op := op
		t.Run(fmt.Sprintf("in-flight op %v shows no glyph but stays [deleting]", op), func(t *testing.T) {
			inst := newInst(t, "going")
			require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveRunning)))
			inst.SetInFlightOpForTest(op)
			clean := cell(t, inst)
			assert.Contains(t, clean, "[deleting]", "a kill/archive row keeps its [deleting] prefix")
			assert.NotRegexp(t, brailleFrame, clean, "an in-flight-op row must not render a spinner frame")
			for _, g := range allGlyphs {
				assert.NotContainsf(t, clean, g, "an in-flight-op row must not show the %s status glyph", g)
			}
		})
	}

	// An in-flight create is a LOADING state: no glyph, and (unlike kill/archive) NO
	// title prefix — a bare, clean loading row (#1766). The green dot appears only once
	// the op clears and the agent is Ready (the progression test below).
	t.Run("creating (OpCreating) shows no glyph and no prefix", func(t *testing.T) {
		inst := newInst(t, "spawning")
		inst.SetInFlightOpForTest(session.OpCreating)
		clean := cell(t, inst)
		assert.NotRegexp(t, brailleFrame, clean, "a creating row must not render a spinner frame")
		for _, g := range allGlyphs {
			assert.NotContainsf(t, clean, g, "a creating row must not show the %s status glyph", g)
		}
		assert.NotContains(t, clean, "[deleting]", "create adds no going-away prefix")
		assert.Contains(t, clean, "spawning", "a creating row still shows its name")
	})

	// An in-flight restore of an ARCHIVED instance is rehomed into the live section
	// (#1210) while its liveness is still LiveArchived. The op axis is checked FIRST, so
	// it must render a BLANK status cell — NOT the ▧ archived glyph and NOT the green
	// dot — until the restore completes (#1766).
	t.Run("restoring (OpRestoring) on an archived instance shows no glyph", func(t *testing.T) {
		inst := newInst(t, "coming-back")
		inst.SetArchived()
		inst.SetInFlightOpForTest(session.OpRestoring)
		require.False(t, inst.ShownArchived(), "a restoring instance is rehomed into the live section")
		clean := cell(t, inst)
		assert.NotRegexp(t, brailleFrame, clean, "a restoring row must not render a spinner frame")
		for _, g := range allGlyphs {
			assert.NotContainsf(t, clean, g, "a restoring row must not show the %s status glyph (not ▧, not ●)", g)
		}
	})

	// The loading → ready progression: a create shows nothing while in flight, then the
	// green dot appears the instant the op clears and the agent reaches Ready (#1766).
	t.Run("a cleared create at Ready shows the green dot", func(t *testing.T) {
		inst := newInst(t, "born")
		inst.SetInFlightOpForTest(session.OpCreating)
		for _, g := range allGlyphs {
			assert.NotContainsf(t, cell(t, inst), g, "while creating, no %s glyph", g)
		}
		inst.SetInFlightOpForTest(session.OpNone)
		require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveReady)))
		clean := cell(t, inst)
		assert.Contains(t, clean, "●", "once Ready with no op, the green dot appears")
		assert.NotRegexp(t, brailleFrame, clean, "the ready dot is static")
	})

	statics := []struct {
		name  string
		lv    session.Liveness
		glyph string
	}{
		{"lost", session.LiveLost, "◌"},
		{"dead", session.LiveDead, "○"},
		{"limit", session.LiveLimitReached, "◆"},
	}
	for _, tc := range statics {
		tc := tc
		t.Run(tc.name+" shows its static glyph", func(t *testing.T) {
			inst := newInst(t, "x")
			require.NoError(t, inst.Transition(session.ObserveLiveness(tc.lv)))
			clean := cell(t, inst)
			assert.Containsf(t, clean, tc.glyph, "%s row must show its static %s glyph", tc.name, tc.glyph)
			assert.NotRegexpf(t, brailleFrame, clean, "%s row must render a static glyph, no spinner", tc.name)
		})
	}

	t.Run("archived shows its static glyph", func(t *testing.T) {
		inst := newInst(t, "filed")
		inst.SetArchived()
		clean := cell(t, inst)
		assert.Contains(t, clean, "▧", "an archived row must show its static ▧ glyph")
		assert.NotRegexp(t, brailleFrame, clean, "an archived row must render a static glyph, no spinner")
	})
}

// TestInstanceRendererArchivedShowsName pins #1225: an archived row must show
// its NAME at the widths users actually run (100/80 cols), not a name-eating
// "[archived] " word prefix that clips every archived session to "[archived]...".
// The archived state is conveyed by the ▧ glyph + dimming + section header, so
// the title cell is spent on the identifier, exactly like a live row.
func TestInstanceRendererArchivedShowsName(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "one",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)
	inst.SetArchived()

	for _, terminalW := range []int{100, 80} {
		title, _ := renderForTerminal(t, terminalW, inst)
		clean := ansiEscape.ReplaceAllString(title, "")
		assert.Containsf(t, clean, "one",
			"archived row must show its name at %d cols; got %q", terminalW, clean)
		assert.NotContainsf(t, clean, "[archived]",
			"archived row must not carry the name-eating text prefix at %d cols; got %q", terminalW, clean)
	}
}

func TestInstanceRendererCreatingRowShowsBareName(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "alpha",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)
	require.NoError(t, inst.Transition(session.BeginCreate()))

	r := NewInstanceRenderer()
	r.SetWidth(40)

	title := strings.Split(ansiEscape.ReplaceAllString(r.Render(inst, 1, true, false, false), ""), "\n")[1]
	assert.Contains(t, title, "alpha", "creating rows must show the typed name")
	assert.NotContains(t, title, "Session name:", "creating rows must not prefix the input label")
}

// Selected deleting rows retain Ink on SurfaceRaised; the [deleting] label
// communicates lifecycle state without overriding selection contrast.
func TestInstanceRendererDeletingRetainsSelectionRoles(t *testing.T) {
	// Force a real color profile and a fixed background so lipgloss emits the
	// foreground escapes the assertions match on; the Ascii profile used by
	// default in non-TTY test runs strips all styling.
	prevProfile := lipgloss.ColorProfile()
	prevDark := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	lipgloss.SetHasDarkBackground(true)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(prevProfile)
		lipgloss.SetHasDarkBackground(prevDark)
	})

	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "going-away",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)
	inst.Branch = "feature"

	// SGR foreground params of the generated dark muted role.
	dimFG := termenv.RGBColor(theme.Colors()["ink-muted"].Dark).Sequence(false)

	r := NewInstanceRenderer()
	r.SetWidth(effectiveWidth(36))

	renderLines := func() []string {
		out := r.Render(inst, 1, true, false, false)
		lines := strings.Split(out, "\n")
		// [0] title top padding, [1] title, [2] branch line. A collapsed row
		// renders no bottom padding — it exists to separate the branch from
		// tab children, and there are none (#6612).
		require.GreaterOrEqual(t, len(lines), 3, "expected title and branch rows")
		return lines
	}

	inst.SetStatusForTest(session.Ready)
	before := renderLines()
	require.NotContains(t, before[1], dimFG, "selected title must not be dimmed before deletion")
	require.NotContains(t, before[2], dimFG, "selected branch line must not be dimmed before deletion")

	inst.SetStatusForTest(session.Deleting)
	after := renderLines()
	assert.NotContains(t, after[1], dimFG, "selected deleting title keeps ink")
	assert.NotContains(t, after[2], dimFG, "selected deleting branch keeps ink")
}

// TestInstanceRendererCollapsedRowDropsChildSeparator is the #6612 regression:
// the detail block's bottom padding exists to space the branch (or warning)
// line off the tab children below it — a collapsed row renders no children, so
// the pad dangled as an orphaned blank row. Collapsed blocks must end on their
// last content line, while expanded blocks keep the separator.
func TestInstanceRendererCollapsedRowDropsChildSeparator(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "folded",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)
	inst.Branch = "folded-branch"

	r := NewInstanceRenderer()
	r.SetWidth(60)

	cleanLines := func(out string) []string {
		var lines []string
		for _, line := range strings.Split(out, "\n") {
			lines = append(lines, ansiEscape.ReplaceAllString(line, ""))
		}
		return lines
	}

	// Selected + collapsed: pad, title, branch — and nothing else.
	collapsed := cleanLines(r.Render(inst, 1, true, false, false))
	require.Len(t, collapsed, 3,
		"a collapsed row must not trail a child separator: %q", collapsed)
	assert.Contains(t, collapsed[2], branchIcon,
		"the collapsed block still ends on its branch line")
	assert.NotEqual(t, "", strings.TrimSpace(collapsed[2]))

	// Selected + expanded: the separator stays — it spaces the branch off the
	// tab children rendered below by RenderTab.
	expanded := cleanLines(r.Render(inst, 1, true, false, true))
	require.Len(t, expanded, 4,
		"an expanded row keeps its child separator: %q", expanded)
	assert.Equal(t, "", strings.TrimSpace(expanded[3]))

	// Unselected + collapsed + warning: the warning row is the last line, not
	// another blank — the same orphan, on the warning path.
	warned, err := session.FromInstanceData(session.InstanceData{
		ID: "warned", Title: "warned", Branch: "warned-branch",
		Status: session.Archived, Liveness: session.LiveArchived,
		Program: "test", BackendType: "sandbox",
		ArchiveWarning: "restore completed with an incomplete archive",
	})
	require.NoError(t, err)
	warnedLines := cleanLines(r.Render(warned, 1, false, false, false))
	assert.NotEqual(t, "", strings.TrimSpace(warnedLines[len(warnedLines)-1]),
		"a collapsed warning row must not trail a blank separator either")
}

// TestInstanceRendererTreeArrow pins the tree affordance on instance rows
// (#1024 PR 3): an expandable instance carries ▸ collapsed / ▾ expanded, and a
// transient (Loading/Deleting) row — never expandable — renders neither.
func TestInstanceRendererTreeArrow(t *testing.T) {
	inst, err := session.NewInstance(session.InstanceOptions{
		Title:   "arrowed",
		Path:    t.TempDir(),
		Program: "test",
	})
	require.NoError(t, err)

	r := NewInstanceRenderer()
	r.SetWidth(40)

	collapsed := strings.Split(r.Render(inst, 1, false, false, false), "\n")[0]
	assert.Contains(t, collapsed, collapsedArrow, "collapsed expandable row must show ▸")

	expanded := strings.Split(r.Render(inst, 1, false, false, true), "\n")[1]
	assert.Contains(t, expanded, expandedArrow, "expanded row must show ▾")

	inst.SetStatusForTest(session.Loading)
	transient := strings.Split(r.Render(inst, 1, false, false, false), "\n")[0]
	assert.NotContains(t, transient, collapsedArrow, "transient rows are not expandable")
	assert.NotContains(t, transient, expandedArrow, "transient rows are not expandable")
	clean := ansiEscape.ReplaceAllString(transient, "")
	assert.Contains(t, clean, "arrowed")
	assert.NotRegexp(t, regexp.MustCompile(`\b\d+\.\s+arrowed`), clean)
}

// TestRenderTabRows pins the tab child row shape: ├/└ connectors, the 1-based
// slot number matching the 1-9 jump keys, the tmux-style " · open" marker on the
// active tab, and hard truncation at narrow widths.
func TestRenderTabRows(t *testing.T) {
	r := NewInstanceRenderer()
	r.SetWidth(30)

	mid := ansiEscape.ReplaceAllString(r.RenderTab("Agent", 1, false, false, true, false), "")
	assert.Contains(t, mid, "├ 1 Agent · open", "active non-last tab: ├ connector + slot number + · open marker")

	last := ansiEscape.ReplaceAllString(r.RenderTab("Terminal", 2, true, false, false, false), "")
	assert.Contains(t, last, "└ 2 Terminal", "last tab uses the └ connector")
	assert.NotContains(t, last, "open", "inactive tabs carry no active marker")

	// Rows must not exceed the container: effective width + the 2-cell padding
	// every sidebar row shares.
	r.SetWidth(12)
	narrow := r.RenderTab("a-very-long-process-tab-name", 3, true, true, true, false)
	assert.LessOrEqual(t, lipgloss.Width(narrow), 14, "tab rows must hard-truncate to the row width")
}

func TestTabRowForegroundMatchesAgentTab(t *testing.T) {
	assert.Equal(t, tabRowActiveStyle.GetForeground(), tabRowStyle.GetForeground(),
		"Terminal/default tab rows must use the same foreground as the Agent/active tab")
	assert.NotEqual(t, lipgloss.NoColor{}, tabRowSelectedStyle.GetBackground(),
		"selected tab rows keep their highlight background")
}

// TestRenderTab_DeadMarker is the #7944 row marker: a tab whose exit is
// recorded reads " · dead" instead of " · open" — the live-looking marker was
// the bug report's own example. Dead wins over open when both hold, since the
// open pane shows the dead screen and " · open" is the lie this removes.
func TestRenderTab_DeadMarker(t *testing.T) {
	r := NewInstanceRenderer()
	r.SetWidth(30)

	dead := ansiEscape.ReplaceAllString(r.RenderTab("Terminal", 2, true, false, false, true), "")
	assert.Contains(t, dead, "└ 2 Terminal · dead", "a dead tab row carries the dead marker")
	assert.NotContains(t, dead, "open", "a dead tab never reads open")

	deadOpen := ansiEscape.ReplaceAllString(r.RenderTab("Terminal", 2, true, false, true, true), "")
	assert.Contains(t, deadOpen, "· dead", "dead wins over open when the dead tab is also shown in a pane")
	assert.NotContains(t, deadOpen, "· open", "a dead tab open in a pane still does not read live")

	live := ansiEscape.ReplaceAllString(r.RenderTab("Terminal", 2, true, false, true, false), "")
	assert.Contains(t, live, "· open", "a live shown tab keeps its marker")
	assert.NotContains(t, live, "dead", "a live tab never reads dead")
}

// deadMarkerVisible is activeMarkerVisible's twin for the " · dead" marker,
// or its short form once the label needs the room (#8117).
func deadMarkerVisible(row string) bool {
	clean := strings.TrimRight(ansiEscape.ReplaceAllString(row, ""), " ")
	return strings.HasSuffix(clean, deadTabMarker) || strings.HasSuffix(clean, deadTabMarkerShort)
}

// TestRenderTab_DeadMarkerSurvivesTruncation reserves the dead marker the same
// way the active one is reserved (#1983's rule applies unchanged): a truncated
// tab name must lose characters, never the state cue.
func TestRenderTab_DeadMarkerSurvivesTruncation(t *testing.T) {
	r := NewInstanceRenderer()
	label := "› a-very-long-shell-tab-name-that-overflows"
	for _, width := range []int{20, 24, 30, 40} {
		r.SetWidth(width)
		assert.True(t, deadMarkerVisible(r.RenderTab(label, 2, false, false, false, true)),
			"width %d: the dead marker survives truncation", width)
	}
}

// activeMarkerVisible reports whether a rendered tab row still carries its " · open"
// active marker, or its short form once the label needs the room (#8117). The
// row is padded out to the full width, so the marker is the last NON-SPACE
// cell rather than the last cell.
func activeMarkerVisible(row string) bool {
	clean := strings.TrimRight(ansiEscape.ReplaceAllString(row, ""), " ")
	return strings.HasSuffix(clean, activeTabMarker) || strings.HasSuffix(clean, activeTabMarkerShort)
}

// TestRenderTab_ActiveMarkerSurvivesTruncation is the regression for #1983: a
// truncated tab name ate the active-tab marker.
//
// The " · open" marker is the ONLY active cue — tabRowActiveStyle is deliberately
// identical to tabRowStyle — but it was appended as the row's RIGHTMOST
// characters and the row was then truncated right-to-left, so the marker was the
// first thing dropped. An active tab whose name overflowed rendered with no
// marker anywhere while the tab bar's header still said it was active: the tree
// and the header disagreed about which tab you were looking at.
//
// The name must lose the characters, not the marker. Widths here bracket the
// real terminal sizes the sidebar renders at (the 80x24 case in the report).
func TestRenderTab_ActiveMarkerSurvivesTruncation(t *testing.T) {
	r := NewInstanceRenderer()
	// Labels carry a kind glyph since #1813 ("◱ name"), which is what the
	// renderer actually receives — and what pushed these rows 2 cells wider.
	label := WebTabGlyph + " a-very-long-web-tab-name-that-overflows"

	for _, width := range []int{20, 24, 30, 40} {
		r.SetWidth(width)
		row := r.RenderTab(label, 2, false, false, true, false)
		clean := ansiEscape.ReplaceAllString(row, "")

		require.Greater(t, runewidth.StringWidth(label), width,
			"the label must actually overflow for this case to test anything")
		assert.True(t, activeMarkerVisible(row),
			"width %d: the active tab lost its · open marker to truncation — no cue is left that it is active (row: %q)",
			width, clean)
		assert.LessOrEqual(t, lipgloss.Width(row), width+2,
			"width %d: reserving the marker must not push the row past the container", width)
	}
}

// TestRenderTab_ActiveMarkerSurvivesWideRuneTruncation covers the runewidth half
// of #1983. A tab name may hold double-width runes — a process tab takes its name
// from the command and a web tab from a session title, neither of which is
// guaranteed ASCII — so reserving the marker by COUNTING runes rather than
// measuring cells would still overflow and re-eat the marker.
func TestRenderTab_ActiveMarkerSurvivesWideRuneTruncation(t *testing.T) {
	r := NewInstanceRenderer()
	r.SetWidth(20)

	// Each CJK rune is 2 cells wide: 12 runes = 24 cells, past the 20-cell row.
	row := r.RenderTab(WebTabGlyph+" 日本語日本語日本語日本語", 2, false, false, true, false)
	assert.True(t, activeMarkerVisible(row),
		"a wide-rune tab name ate the active marker (row: %q)", ansiEscape.ReplaceAllString(row, ""))
	assert.LessOrEqual(t, lipgloss.Width(row), 22,
		"a wide-rune row must still fit the container")
}

// TestIndicatorsSurviveTruncation is the generalized #1983 lock: content elides,
// indicators don't. The sidebar's two RIGHT-anchored indicators are the tab row's
// active marker and the instance row's status glyph — right-anchored is what puts
// an indicator in front of right-to-left truncation, so these are the two that
// need an explicit width reservation. (Every other affordance — the ⎇ icon, the
// ▲/▼ arrow, the kind glyph, the slot number — is left-anchored and elides its
// content first by construction; the [limit] badge yields to the name, #6424.)
//
// Asserted on the RENDERED row: the model always knew which tab was active, and
// the rendering is what lied.
func TestIndicatorsSurviveTruncation(t *testing.T) {
	longTitle := "a-long-session-title-that-definitely-truncates"

	// The instance row's status glyph, reserved via Render's width-3 placement.
	inst, err := session.NewInstance(session.InstanceOptions{
		Title: longTitle, Path: t.TempDir(), Program: "test",
	})
	require.NoError(t, err)
	require.NoError(t, inst.Transition(session.ObserveLiveness(session.LiveLimitReached)))

	for _, width := range []int{14, 20, 30, 44} {
		r := NewInstanceRenderer()
		r.SetWidth(width)
		row := ansiEscape.ReplaceAllString(r.Render(inst, 1, false, false, true), "")
		assert.Contains(t, row, "◆",
			"width %d: the instance row's status glyph must survive a truncated title (row: %q)", width, row)

		// The tab row's active marker, reserved by RenderTab.
		tab := r.RenderTab(WebTabGlyph+" "+longTitle, 2, false, false, true, false)
		assert.True(t, activeMarkerVisible(tab),
			"width %d: the tab row's active marker must survive a truncated label", width)
	}
}

// nameShown returns the name region of a rendered tab row: the text after the
// slot number, minus the active marker and the row padding. Measured in CELLS,
// since the glyph and the "…" tail are multi-byte and byte length would compare
// encodings rather than what the user sees.
func nameShown(row string) string {
	clean := strings.TrimRight(ansiEscape.ReplaceAllString(row, ""), " ")
	clean = strings.TrimSuffix(strings.TrimSuffix(clean, activeTabMarker), activeTabMarkerShort)
	_, name, _ := strings.Cut(clean, "2 ")
	return name
}

// TestRenderTab_InactiveRowsUnaffected: reserving the marker's width must be a
// no-op for rows that have no marker, which are most of them. An inactive tab
// gives its full width to the name, and the active row buys its marker with
// exactly the marker's own cells of name — no more. At this width the label
// keeps its share, so the marker is the short form (#8117).
func TestRenderTab_InactiveRowsUnaffected(t *testing.T) {
	r := NewInstanceRenderer()
	r.SetWidth(24)
	label := WebTabGlyph + " a-very-long-web-tab-name-that-overflows"

	inactive := r.RenderTab(label, 2, false, false, false, false)
	assert.NotContains(t, ansiEscape.ReplaceAllString(inactive, ""), "open",
		"inactive tabs carry no active marker")

	active := r.RenderTab(label, 2, false, false, true, false)
	assert.Equal(t,
		runewidth.StringWidth(nameShown(inactive))-runewidth.StringWidth(activeTabMarkerShort),
		runewidth.StringWidth(nameShown(active)),
		"the active row must spend exactly the marker's width of name, and the inactive row none of it")
}

// TestFlatten pins the tree flattening order: each instance row immediately
// followed by its tab children when expanded.
func TestFlatten(t *testing.T) {
	rows := Flatten(3,
		func(i int) bool { return i == 1 },
		func(i int) int { return 2 })
	require.Equal(t, []Row{
		{InstanceIndex: 0, TabIndex: -1},
		{InstanceIndex: 1, TabIndex: -1},
		{InstanceIndex: 1, TabIndex: 0},
		{InstanceIndex: 1, TabIndex: 1},
		{InstanceIndex: 2, TabIndex: -1},
	}, rows)
	assert.False(t, rows[1].IsTab())
	assert.True(t, rows[2].IsTab())
}

// TestTabLabelsMirrorRealTabs pins TabLabels since #1100: once tabs have
// materialized the labels mirror the real tab list exactly — a fresh local
// instance has only its agent tab, so it renders exactly one slot; `t`
// (AddShellTab) grows it to two. Before tabs materialize (nil instance or
// mid-start) the placeholder is the single guaranteed slot, never a padded
// two-slot bar that would advertise a phantom Terminal target.
func TestTabLabelsMirrorRealTabs(t *testing.T) {
	assert.Equal(t, []string{"Agent"}, TabLabels(nil),
		"nil instance: single-slot placeholder, no phantom Terminal")

	inst, err := session.NewInstance(session.InstanceOptions{
		Title: "labeled", Path: t.TempDir(), Program: "test",
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"Agent"}, TabLabels(inst),
		"mid-start (no tabs yet): single-slot placeholder")

	inst.AddTabForTest("agent", session.TabKindAgent)
	assert.Equal(t, []string{"Agent"}, TabLabels(inst),
		"fresh instance (#1100): exactly one real slot, no padding to two")

	inst.AddTabForTest("shell", session.TabKindShell)
	assert.Equal(t, []string{"Agent", "› Terminal"}, TabLabels(inst),
		"after t: the on-demand terminal is the second slot")

	inst.AddTabForTest("btop", session.TabKindProcess)
	assert.Equal(t, []string{"Agent", "› Terminal", "› btop"}, TabLabels(inst),
		"process tabs extend the list under their own names")
}

// TestRenderTab_ActiveLabelKeepsItsShare is #8117: at the rail widths an 80
// and 100 column terminal give (content 20 and 23 cells), " · open" cut the
// active tab's label to "Ter…" and two tabs named npm-watch and npm-build read
// "npm…" alike. The label keeps its share and the marker takes its short form;
// with room to spare the full marker comes back.
func TestRenderTab_ActiveLabelKeepsItsShare(t *testing.T) {
	r := NewInstanceRenderer()
	for _, width := range []int{20, 23} {
		r.SetWidth(width)
		row := func(label string) string {
			return strings.TrimRight(ansiEscape.ReplaceAllString(r.RenderTab(label, 2, true, false, true, false), ""), " ")
		}
		assert.True(t, strings.HasSuffix(row(ShellTabGlyph+" Terminal"), "└ 2 › Terminal *"),
			"width %d: the active tab's label stays whole: %q", width, row(ShellTabGlyph+" Terminal"))
		assert.NotEqual(t, row(ProcessTabGlyph+" npm-watch"), row(ProcessTabGlyph+" npm-build"),
			"width %d: two active-tab labels must stay tellable apart", width)
	}
	r.SetWidth(28)
	assert.Contains(t, ansiEscape.ReplaceAllString(r.RenderTab(ShellTabGlyph+" Terminal", 2, true, false, true, false), ""),
		"└ 2 › Terminal · open", "with room, the full marker is kept")
}
