package bugreport

import "regexp"

// The daemon quotes setup-hook output into agent-factory.log in fixed-prose
// line shapes whose structured counterparts (SetupRunning.Output,
// SetupHookFailed) are wholesale-marked. scrubLog is the only pass over the
// bundled daemon-log tail, and its generic credential-shape scrubbing cannot
// redact arbitrary paths, hostnames or free text that hook output carries — so
// the same data the structured redaction drops re-enters the shared bundle
// through the log tail (#8692). The matchers below key on the emitters' fixed
// prose, not on live session state, for the same reason scrubArchiveWarningPaths
// does: the log outlives the state that produced it, and a bundled tail can
// hold lines an older binary wrote.
//
// Three line shapes quote hook output into the daemon log:
//
//   - The off-box hung-run WarningLog (session/setup_running.go): the format is
//     `session %q: post_worktree_commands still running after %s; the agent's
//     readiness budget no longer waits for them; last output: %s`, where the
//     final %s is strings.Join of the running entry's last output lines.
//   - The off-box failure-note ErrorLog (session/setup_running.go): the format is
//     `session %q: %s`, where %s is a note built by hookFailedNote that ends with
//     HookFailedOutputMarker (" — last output: ") followed by the quoted output.
//   - The local-backend and setup_commands failure ErrorLogs (session/git/hooks.go,
//     session/setup_hook.go): the format ends with hooklog.Excerpt(outputTail),
//     which produces `; last output line:\n  | <line>` or
//     `; last N output lines:\n  | <line1>\n  | <line2>`.
//
// Each matcher keeps the diagnostic frame (entry name, exit status, elapsed
// time, output log path) and replaces only the quoted hook output with
// redactedMarker, mirroring how redactSetupRunning marks each output line and
// how redactInstanceData marks SetupHookFailed.

var (
	// setupHungOutputRe matches the off-box hung-run line. The elapsed time
	// and the fixed prose before "last output: " are diagnostic; the text
	// after "last output: " is hook output. The format string is in
	// session/setup_running.go's applyRemoteSetup.
	setupHungOutputRe = regexp.MustCompile(
		`(post_worktree_commands still running after [^\r\n]*; the agent's readiness budget no longer waits for them; last output: )[^\r\n]*`)

	// setupFailedOutputRe matches the HookFailedOutputMarker
	// (" — last output: ", session/git.HookFailedOutputMarker) that separates a
	// failure note's head from its quoted output. The head names the entry, its
	// status and its log; the text after the marker is hook output. The em-dash
	// makes the marker specific to hookFailedNote's output.
	setupFailedOutputRe = regexp.MustCompile(`( — last output: )[^\r\n]*`)

	// setupExcerptRe matches the hooklog.Excerpt suffix appended to a
	// local-backend or setup_commands failure line. Excerpt produces a label
	// ("; last output line:" or "; last N output lines:") then one or more lines
	// behind hooklog.ExcerptPrefix ("  | "). The label is kept; the quoted
	// lines are replaced wholesale. The label always sits at the end of the
	// failure diagnostic line, and collectLog drops the partial first line of a
	// truncated tail, so a bundled Excerpt is never half a suffix.
	setupExcerptRe = regexp.MustCompile(
		`(; last (?:output line|(?:\d+ )?output lines):)\r?\n(?: {2}\| [^\r\n]*(?:\r?\n {2}\| [^\r\n]*)*)`)
)

// scrubSetupOutputExcerpts takes the quoted hook output out of every
// setup-output daemon-log line in the text it is given. It runs before the
// generic scrubRecognizedText pass, alongside scrubArchiveWarningPaths, because
// it reads the emitters' literal prose — prose the generic pass could rewrite
// (a session title named "last output:" would move the anchor before this pass
// looked for it, the same way a title "paths" breaks scrubArchiveWarningPaths).
//
// The replacement keeps the diagnostic frame (entry name, exit status, elapsed
// time, output log path) legible for triage and drops only the hook output —
// the same data the structured redactor marks. A line shape this pass does not
// recognize is left for scrubRecognizedText, which still applies credential
// shapes, $HOME, usernames and registered roots.
func (r *redactor) scrubSetupOutputExcerpts(s string) string {
	s = setupHungOutputRe.ReplaceAllString(s, "${1}"+redactedMarker)
	s = setupFailedOutputRe.ReplaceAllString(s, "${1}"+redactedMarker)
	s = setupExcerptRe.ReplaceAllString(s, "${1} "+redactedMarker)
	return s
}
