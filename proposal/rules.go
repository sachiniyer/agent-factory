package proposal

import "fmt"

// Rules is the working contract that start and attach print for the agent.
func Rules(slug, path string) string {
	return rules(slug, path, `
3. After each round of edits, run "af proposal checkpoint".`, `run "af proposal add-doc %[1]s <name>"`)
}

// WorkingCopyRules is Rules for a sandbox session, whose docs are a working
// copy in its own sandbox (#8654): checkpoint can report a conflict, and the
// sandbox cannot add a doc.
func WorkingCopyRules(slug, path string) string {
	return rules(slug, path, `
3. After each round of edits, run "af proposal checkpoint". Edits you have not checkpointed live only in this sandbox: an archive that removes the sandbox refuses while any are left, but recovering a lost session onto a new sandbox, or killing it, drops them. If it reports a conflict, the doc holds both versions between a "<<<<<<< af: your edit" line and a ">>>>>>> af: proposal at <commit>" line: merge them, delete the marker lines, and checkpoint again.`, "ask the user to add it")
}

func rules(slug, path, checkpoint, addDoc string) string {
	return fmt.Sprintf(`You are working on proposal %[1]s. Follow these rules until the user tells you to stop:
1. The docs are at %[2]s. Edit them with your normal file tools.
2. Before you edit, run "af proposal changes" and read what the user changed.`+checkpoint+`
4. Put questions for the user in "> [!question]" callouts, in the doc they belong to. Then stop and tell the user.
5. Do each "> [!todo]" callout, then delete it.
6. Do not change a "> [!decision]" callout without asking the user.
7. To add a doc, `+addDoc+`.
8. If you lose track of the proposal, run "af proposal attach".
9. A fenced code block whose info string is mermaid renders as a diagram in the user's web proposal view (the terminal shows the source), so keep the source valid mermaid.`, slug, path)
}
