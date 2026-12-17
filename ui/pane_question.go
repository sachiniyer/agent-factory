package ui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// paneQuestionStyle colours the pane's open-question row in the attention role
// the row's mark uses; applyThemeStyles sets it.
var paneQuestionStyle = lipgloss.NewStyle()

// questionBanner is the pane's row for an open `af ask` question to the human
// (#8448): "? <header or first line>", in the attention colour, leading the
// warning banner the way the row's "?" detail leads its line. The rail
// truncates the question to one line. The row itself reads the same predicate
// the row and the footer hint do, so it leaves with the mark — when the
// question is answered, or `!` dismissed it.
//
// answerKey gates the key advertisement ("· i answer"): the answer key resolves
// its target from the sidebar cursor (RowVerbTarget), not from the pane showing
// the question, so a pane whose effective instance is not the cursor's session
// must not name a key that would open a different session's question. The
// advertisement is offered only when the pane's effective instance is the
// session the key acts on — mirroring the footer hint, which is offered only on
// the row it acts on. The "? <question>" row is unchanged either way.
func questionBanner(instance *session.Instance, width int, answerKey bool) []string {
	if !tree.QuestionShown(instance) {
		return nil
	}
	reason := strings.TrimSpace(instance.Attention().Reason)
	if reason == "" {
		reason = "An agent asked you a question"
	}
	line := strings.TrimSpace(tree.QuestionMark) + " " + reason
	if answerKey {
		if key := keys.GlobalKeyBindings[keys.KeyAnswerQuestion].Help().Key; key != "" {
			line += " · " + key + " answer"
		}
	}
	wrap := paneQuestionStyle.Width(max(width-2, 1))
	var rows []string
	for n, row := range strings.Split(wrap.Render(line), "\n") {
		if n > 0 {
			row = "  " + row
		}
		rows = append(rows, paneQuestionStyle.Render(row))
	}
	return rows
}
