package ui

import (
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
)

func plainMD(src string, width int) []string {
	lines := RenderMarkdown(src, width)
	for i, l := range lines {
		lines[i] = xansi.Strip(l)
	}
	return lines
}

func TestRenderMarkdownBlocks(t *testing.T) {
	src := strings.Join([]string{
		"# auth rework: goals",
		"",
		"Why we are doing **this** now, with `code` and a [link](https://x.test).",
		"",
		"## Scope",
		"- first item",
		"  - nested item",
		"- [ ] open task",
		"- [x] done task",
		"1. one",
		"2. two",
		"",
		"> [!question] Which database?",
		"> Postgres or SQLite.",
		"> [!decision] Keep the API",
		"",
		"> plain quote",
		"",
		"```go",
		"func main() {}",
		"```",
		"",
		"---",
		"",
		"| a | b |",
		"|---|---|",
		"| 1 | 2 |",
	}, "\n")
	got := strings.Join(plainMD(src, 80), "\n")
	for _, want := range []string{
		"auth rework: goals",
		"Why we are doing this now, with code and a link (https://x.test).",
		"Scope",
		"• first item",
		"  • nested item",
		"☐ open task",
		"☑ done task",
		"1. one",
		"│ Question · Which database?",
		"│ Postgres or SQLite.",
		"│ Decision · Keep the API",
		"│ plain quote",
		"  go",
		"  │ func main() {}",
		"a │ b",
		"1 │ 2",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "**") || strings.Contains(got, "[!question]") || strings.Contains(got, "```") {
		t.Errorf("markers leaked into the render:\n%s", got)
	}
}

func TestRenderMarkdownWrapsToWidth(t *testing.T) {
	src := "- " + strings.Repeat("word ", 40) + "\n\n" + strings.Repeat("para ", 40) + "\n\n```\n" + strings.Repeat("x", 100) + "\n```"
	for _, l := range RenderMarkdown(src, 30) {
		if w := xansi.StringWidth(l); w > 30 {
			t.Fatalf("line %q is %d wide, want <= 30", xansi.Strip(l), w)
		}
	}
	lines := plainMD("- "+strings.Repeat("word ", 20), 30)
	if len(lines) < 2 || !strings.HasPrefix(lines[1], "  word") {
		t.Fatalf("continuation should hang under the item text: %q", lines)
	}
}

func TestRenderMarkdownCodeIsLiteral(t *testing.T) {
	got := strings.Join(plainMD("```\n> [!question] not a callout\n**not bold**\n```\nafter `*x*` text", 60), "\n")
	if !strings.Contains(got, "> [!question] not a callout") || !strings.Contains(got, "**not bold**") {
		t.Fatalf("code block must stay literal:\n%s", got)
	}
	if !strings.Contains(got, "after *x* text") {
		t.Fatalf("a code span must stay literal:\n%s", got)
	}
}

func TestRenderMarkdownLazyContinuationAndNoTrailingBlank(t *testing.T) {
	lines := plainMD("- item one\ncontinued here\n\ntext\n\n", 60)
	if lines[0] != "• item one continued here" {
		t.Fatalf("lines = %q", lines)
	}
	if lines[len(lines)-1] == "" {
		t.Fatalf("trailing blank line: %q", lines)
	}
}

func TestRenderMarkdownShowsCommentTextWithoutMarkers(t *testing.T) {
	got := strings.Join(plainMD("## Overview\n\n<!-- The approach in a\nfew sentences. -->\n\n## Design", 60), "\n")
	if !strings.Contains(got, "The approach in a few sentences.") || strings.Contains(got, "<!--") || strings.Contains(got, "-->") {
		t.Fatalf("comment render:\n%s", got)
	}
	if !strings.Contains(got, "Design") {
		t.Fatalf("the heading after the comment is kept:\n%s", got)
	}
}
