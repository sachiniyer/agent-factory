package ui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/proposal"
)

// hostile carries what an agent-written doc could try to send the terminal:
// an OSC 52 clipboard write (BEL- and ST-terminated), a clear screen, an OSC 8
// hyperlink, an 8-bit CSI, a bare BEL and backspace, and DEL.
const hostile = "\x1b]52;c;cHduZWQ=\x07\x1b[2J\x1b]8;;https://evil.test\x1b\\click\x1b]8;;\x1b\\\x1b]52;c;eA==\x1b\\\x9b31m\x07\x08\x7f"

// sgr matches the renderer's own styling sequences (SGR only).
var sgr = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

func requireNoControls(t *testing.T, where, s string) {
	t.Helper()
	for _, bad := range []string{"]52;", "[2J", "]8;", "evil.test"} {
		if strings.Contains(s, bad) {
			t.Fatalf("%s: %q survived in %q", where, bad, s)
		}
	}
	for _, r := range s {
		if (r < 0x20 && r != '\n' && r != '\t' && r != 0x1b) || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			t.Fatalf("%s: control %U survived in %q", where, r, s)
		}
	}
}

func TestTerminalSafeTextStripsSequencesAndControls(t *testing.T) {
	got := TerminalSafeText("a" + hostile + "b\tc\nd")
	if got != "aclickb\tc\nd" {
		t.Fatalf("got %q", got)
	}
}

// TestRenderMarkdownDropsEmbeddedTerminalControl puts the hostile sequences in
// every block the renderer draws. The rendered output may carry only the
// renderer's own SGR styling, never an escape from the doc.
func TestRenderMarkdownDropsEmbeddedTerminalControl(t *testing.T) {
	src := strings.Join([]string{
		"# Title " + hostile,
		"para " + hostile + " **bold" + hostile + "** `code" + hostile + "` [link" + hostile + "](https://x.test/" + hostile + ")",
		"",
		"- item " + hostile,
		"> [!question] q " + hostile,
		"> body " + hostile,
		"",
		"```" + hostile,
		"code " + hostile,
		"```",
		"",
		"| a" + hostile + " | b |",
		"|---|---|",
		"| 1 | 2" + hostile + " |",
		"<!-- note " + hostile + " -->",
	}, "\n")
	for _, line := range RenderMarkdown(src, 200) {
		// Only the renderer's own SGR may remain: drop it, then nothing else
		// may be an escape.
		requireNoControls(t, "render", sgr.ReplaceAllString(line, ""))
		if strings.ContainsRune(sgr.ReplaceAllString(line, ""), 0x1b) {
			t.Fatalf("an escape survived: %q", line)
		}
	}
}

func TestDocsViewDropsTerminalControlFromNamesAndErrors(t *testing.T) {
	v := NewDocsView("auth" + hostile)
	v.SetSize(200, 12)
	v.SetProposal(proposal.Detail{Docs: []proposal.DocRef{{Name: "goals" + hostile, File: "goals.md"}}})
	v.SetDocError("goals.md", errString("boom"+hostile))
	out := sgr.ReplaceAllString(v.String(), "")
	requireNoControls(t, "view", out)
	if strings.ContainsRune(out, 0x1b) {
		t.Fatalf("an escape survived: %q", out)
	}
	if v.Slug() != "auth"+hostile {
		t.Fatal("the slug sent to the daemon is the tab's own, unchanged")
	}
}
