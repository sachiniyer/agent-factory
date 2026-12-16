package ui

import (
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/tree"
)

// attentionHintKeys are the footer hints a row's attention mark earns: `!`
// wherever the mark paints (#8449 TP-1), and the answer key beside it when
// the mark stands for an open `af ask` question to the human (#8448). Both
// read the same predicates the row renders from, so a hint never outlives
// the mark it explains. The answer key still works on a row without the
// hint — a question outlives a dismissed mark — but it is advertised only
// where the row says there is something to answer.
func attentionHintKeys(inst *session.Instance) []keys.KeyName {
	if inst == nil || !tree.AttentionShown(inst) {
		return nil
	}
	if tree.QuestionShown(inst) {
		return []keys.KeyName{keys.KeyAnswerQuestion, keys.KeyDismissAttention}
	}
	return []keys.KeyName{keys.KeyDismissAttention}
}
