package bugreport

import "regexp"

// The daemon quotes output of commands the user configured — setup and archive
// hooks, setup_commands, a watch task's command — into agent-factory.log, where
// it can hold private paths, hostnames and other free text no generic pass
// recognizes. Its structured counterparts (SetupRunning.Output,
// SetupHookFailed) are marked wholesale; these matchers do the same for the
// log tail (#8769). They key on the emitters' fixed prose, not on live session
// state, because the log outlives that state and a bundled tail can hold lines
// an older binary wrote.
var (
	// quotedOutputInline is output quoted on the line itself: the off-box
	// hung-setup warning ("; last output: ") and a failure note
	// (session/git.HookFailedOutputMarker, " — last output: ").
	quotedOutputInline = regexp.MustCompile(`((?:;| —) last output: )[^\r\n]*`)
	// quotedOutputBlock is output quoted on indented lines after a label:
	// hooklog.Excerpt ("; last output line:" or "; last N output lines:", each
	// line behind "  | ") and a watch task's tail ("; last output:", each line
	// behind "  "). A log entry never starts with spaces, so the indented run
	// ends at the next entry.
	quotedOutputBlock = regexp.MustCompile(`(; last (?:output|output line|\d+ output lines):)(?:\r?\n {2}[^\r\n]*)+`)
)

// scrubSetupOutputExcerpts replaces the quoted output in those lines with
// redactedMarker and keeps the frame around it (the command, its exit status,
// the elapsed time, its log's path) for triage. It runs before
// scrubRecognizedText, which could rewrite the anchoring prose.
func (r *redactor) scrubSetupOutputExcerpts(s string) string {
	s = quotedOutputInline.ReplaceAllString(s, "${1}"+redactedMarker)
	return quotedOutputBlock.ReplaceAllString(s, "${1} "+redactedMarker)
}
