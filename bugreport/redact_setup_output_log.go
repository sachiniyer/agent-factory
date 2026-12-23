package bugreport

import "regexp"

// The daemon quotes output of commands the user configured — setup and archive
// hooks, setup_commands, a watch task's command — into agent-factory.log and a
// watch task's LastRunStatus, where it can hold private paths, hostnames and
// other free text no generic pass recognizes. Its structured counterparts
// (SetupRunning.Output, SetupHookFailed) are marked wholesale; these matchers
// do the same for the log tail and the task status (#8769). They key on the
// emitters' fixed prose, not on live session state, because the log outlives
// that state and a bundled tail can hold lines an older binary wrote. A quoted
// line runs to the newline: progress output keeps a "\r" mid-line.
var (
	// quotedOutputInline is output quoted on the line itself: the off-box
	// hung-setup warning ("; last output: ") and a failure note
	// (session/git.HookFailedOutputMarker, " — last output: ").
	quotedOutputInline = regexp.MustCompile(`((?:;| —) last output: )[^\n]*`)
	// quotedOutputBlock is output quoted on indented lines after a label:
	// hooklog.Excerpt ("; last output line:" or "; last N output lines:", each
	// line behind "  | ") and a watch task's tail ("; last output:", each line
	// behind "  "). A log entry never starts with spaces, so the indented run
	// ends at the next entry.
	quotedOutputBlock = regexp.MustCompile(`(; last (?:output|output line|\d+ output lines):)(?:\r?\n {2}[^\n]*)+`)
	// watchGiveUpOutput is a watch task's give-up status (daemon giveUpSummary):
	// "errored: gave up after N failures in W (last: <exit>): <output line>",
	// stored in LastRunStatus and quoted in the log when that write fails.
	watchGiveUpOutput = regexp.MustCompile(`(gave up after \d+ failures in \S+(?: \(last: [^\n]*?\))?: )[^\n]*`)
)

// markQuotedOutput replaces the quoted output in those shapes with
// redactedMarker and keeps the frame around it (the command, its exit status,
// the elapsed time, its log's path) for triage. scrubLog runs it before
// scrubRecognizedText, which could rewrite the anchoring prose.
func markQuotedOutput(s string) string {
	s = quotedOutputInline.ReplaceAllString(s, "${1}"+redactedMarker)
	s = watchGiveUpOutput.ReplaceAllString(s, "${1}"+redactedMarker)
	return quotedOutputBlock.ReplaceAllString(s, "${1} "+redactedMarker)
}
