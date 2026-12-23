package bugreport

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/internal/hooklog"
	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
	sessiongit "github.com/sachiniyer/agent-factory/session/git"
	"github.com/sachiniyer/agent-factory/task"
)

// Private text a setup hook might print: not a credential shape, not under
// $HOME, not a registered root. scrubRecognizedText cannot reach any of it.
// Before the fix, these survived scrubLog verbatim inside setup-output log
// lines — the exact leak class the structured-field redaction was written to
// prevent (#8692).
const (
	privateStagingPath = "/srv/private-staging"
	privateBackupPath  = "/mnt/secure-backup"
	internalHostname   = "build-internal.corp"
	privateConfigPath  = "/etc/caddy/Caddyfile"
	internalBucketName = "internal-corp-bucket"
	// hookLogPath names the retained hook output log file — part of the
	// diagnostic frame the fix keeps, so it is NOT in hookOutputLeaks. In
	// production it sits under $HOME or a registered root, which
	// scrubRecognizedText collapses; the fix's job is the hook OUTPUT, not
	// the log path beside it.
	hookLogPath = "/srv/sandbox-logs/hook.log"
)

// hookOutputLeaks is every private substring that appears in hook output (the
// text after "last output: ") and must not survive scrubLog. hookLogPath is
// excluded: it is diagnostic, not hook output.
var hookOutputLeaks = []string{
	privateStagingPath,
	privateBackupPath,
	internalHostname,
	privateConfigPath,
	internalBucketName,
}

// assertNoHookOutputLeaks fails the test if any hook-output private substring
// survives in got.
func assertNoHookOutputLeaks(t *testing.T, got string, label string) {
	t.Helper()
	for _, leak := range hookOutputLeaks {
		if strings.Contains(got, leak) {
			t.Errorf("%s: hook-output text %q survived scrubLog:\n%s", label, leak, got)
		}
	}
}

// setupHungRunLog builds the off-box hung-run daemon-log line from the real
// format string in session/setup_running.go's applyRemoteSetup, so a format
// change in the emitter drifts into a red test, not a silent leak.
func setupHungRunLog(title, elapsed string, output []string) string {
	return fmt.Sprintf(`session %q: post_worktree_commands still running after %s; the agent's readiness budget no longer waits for them; last output: %s`,
		title, elapsed, strings.Join(output, " | "))
}

// setupFailedNoteLog builds the off-box failure-note daemon-log line from the
// real format strings in session/setup_running.go's noteRemoteSetupFailuresLocked
// and session/git/hooks_status.go's hookFailedNote, using the exported
// HookFailedNotePrefix and HookFailedOutputMarker constants.
func setupFailedNoteLog(title, command, outputPath, waitErr, outputTail string) string {
	note := fmt.Sprintf(`%s%q failed: %s (full output: %s)`,
		sessiongit.HookFailedNotePrefix, command, waitErr, outputPath)
	note += sessiongit.HookFailedOutputMarker + outputTail
	return fmt.Sprintf(`session %q: %s`, title, note)
}

// setupExcerptLog builds the local-backend failure daemon-log line from the
// real format string in session/git/hooks.go, using hooklog.Excerpt for the
// output suffix so the Excerpt renderer and the matcher cannot drift apart.
func setupExcerptLog(command, outputPath, waitErr, outputTail string) string {
	return fmt.Sprintf(`post-worktree hook %q failed (full output: %s): %v%s`,
		command, outputPath, waitErr, hooklog.Excerpt(outputTail))
}

// setupCommandsExcerptLog builds the setup_commands failure daemon-log line
// from the real format string in session/setup_hook.go, using hooklog.Excerpt.
func setupCommandsExcerptLog(command, outputPath, waitErr, outputTail string) string {
	return fmt.Sprintf(`setup_commands %q failed (full output: %s): %v%s`,
		command, outputPath, waitErr, hooklog.Excerpt(outputTail))
}

// TestScrubLogRedactsHungRunSetupOutput is the primary regression: the off-box
// hung-run WarningLog line quotes hook output after "; last output: ". That
// output carries private paths and hostnames the structured field
// (SetupRunning.Output) wholesale-marks; scrubLog must do the same, replacing
// only the quoted output with redactedMarker while keeping the elapsed time and
// the fixed prose legible for triage.
func TestScrubLogRedactsHungRunSetupOutput(t *testing.T) {
	r := &redactor{}
	output := []string{
		"rsync -a " + privateStagingPath + "/ " + privateBackupPath + "/",
		"ssh deploy@" + internalHostname + " cat " + privateConfigPath,
	}
	line := setupHungRunLog("deploy", "10m0s", output)

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "hung-run line")
	if !strings.Contains(got, "post_worktree_commands still running after 10m0s") {
		t.Errorf("hung-run line lost its elapsed-time diagnostic:\n%s", got)
	}
	if !strings.Contains(got, "the agent's readiness budget no longer waits for them") {
		t.Errorf("hung-run line lost its fixed prose:\n%s", got)
	}
	if !strings.Contains(got, "last output: "+redactedMarker) {
		t.Errorf("hung-run line did not replace hook output with the marker:\n%s", got)
	}
}

// TestScrubLogRedactsFailedSetupNoteOutput is the failure-note regression: the
// off-box ErrorLog line logs the whole note, including the HookFailedOutputMarker
// (" — last output: ") excerpt. The note head (entry name, exit status, output
// log path) is diagnostic and kept; the text after the marker is hook output
// and is replaced with redactedMarker.
func TestScrubLogRedactsFailedSetupNoteOutput(t *testing.T) {
	r := &redactor{}
	line := setupFailedNoteLog("deploy", "sync", hookLogPath, "exit status 23",
		"aws s3 cp "+privateStagingPath+"/report.pdf s3://"+internalBucketName+"/")

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "failure-note line")
	if !strings.Contains(got, `post_worktree_commands entry "sync" failed: exit status 23`) {
		t.Errorf("failure-note line lost its note-head diagnostic:\n%s", got)
	}
	if !strings.Contains(got, "(full output: ") {
		t.Errorf("failure-note line lost its output-log-path diagnostic:\n%s", got)
	}
	if !strings.Contains(got, sessiongit.HookFailedOutputMarker+redactedMarker) {
		t.Errorf("failure-note line did not replace hook output with the marker:\n%s", got)
	}
}

// TestScrubLogRedactsExcerptSetupOutput is the local-backend regression: the
// post-worktree hook failure ErrorLog line ends with hooklog.Excerpt, which
// produces "; last output line:" or "; last N output lines:" followed by
// "  | "-prefixed lines. The label is kept; the quoted lines are replaced
// wholesale.
func TestScrubLogRedactsExcerptSetupOutput(t *testing.T) {
	r := &redactor{}
	outputTail := "aws s3 cp " + privateStagingPath + "/report.pdf s3://" + internalBucketName + "/"
	line := setupExcerptLog("make", hookLogPath, "exit status 2", outputTail)

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "excerpt line")
	if !strings.Contains(got, `post-worktree hook "make" failed`) {
		t.Errorf("excerpt line lost its failure diagnostic:\n%s", got)
	}
	if !strings.Contains(got, "exit status 2") {
		t.Errorf("excerpt line lost its exit status:\n%s", got)
	}
	if !strings.Contains(got, "(full output: ") {
		t.Errorf("excerpt line lost its output-log-path diagnostic:\n%s", got)
	}
	if !strings.Contains(got, redactedMarker) {
		t.Errorf("excerpt line did not replace hook output with the marker:\n%s", got)
	}
	if strings.Contains(got, hooklog.ExcerptPrefix) {
		t.Errorf("excerpt line still carries a quoted output line after scrubLog:\n%s", got)
	}
}

// TestScrubLogRedactsExcerptSetupOutputMultipleLines verifies the multi-line
// Excerpt shape: every "  | "-prefixed line is hook output and must be
// redacted, not just the first.
func TestScrubLogRedactsExcerptSetupOutputMultipleLines(t *testing.T) {
	r := &redactor{}
	outputTail := strings.Join([]string{
		"rsync -a " + privateStagingPath + "/ " + privateBackupPath + "/",
		"ssh deploy@" + internalHostname + " cat " + privateConfigPath,
		"aws s3 cp " + privateStagingPath + "/report.pdf s3://" + internalBucketName + "/",
	}, "\n")
	line := setupExcerptLog("deploy", hookLogPath, "exit status 23", outputTail)

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "multi-line excerpt")
	if strings.Contains(got, hooklog.ExcerptPrefix) {
		t.Errorf("multi-line excerpt still carries quoted output lines after scrubLog:\n%s", got)
	}
	if !strings.Contains(got, "output lines:") {
		t.Errorf("multi-line excerpt lost its label shape:\n%s", got)
	}
	if !strings.Contains(got, redactedMarker) {
		t.Errorf("multi-line excerpt did not replace hook output with the marker:\n%s", got)
	}
}

// TestScrubLogRedactsSetupCommandsExcerptOutput verifies the setup_commands
// failure line, which uses the same hooklog.Excerpt suffix as the local-backend
// post-worktree hook line.
func TestScrubLogRedactsSetupCommandsExcerptOutput(t *testing.T) {
	r := &redactor{}
	outputTail := "cloning " + privateStagingPath + " from " + internalHostname
	line := setupCommandsExcerptLog("clone-all", hookLogPath, "exit status 1", outputTail)

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "setup_commands excerpt")
	if !strings.Contains(got, `setup_commands "clone-all" failed`) {
		t.Errorf("setup_commands line lost its failure diagnostic:\n%s", got)
	}
	if strings.Contains(got, hooklog.ExcerptPrefix) {
		t.Errorf("setup_commands line still carries quoted output after scrubLog:\n%s", got)
	}
	if !strings.Contains(got, redactedMarker) {
		t.Errorf("setup_commands line did not replace hook output with the marker:\n%s", got)
	}
}

// TestScrubLogRedactsAllSetupOutputShapesTogether pushes all three line shapes
// through one scrubLog call, as they would appear together in a bundled log
// tail. Each shape's hook output must be redacted independently.
func TestScrubLogRedactsAllSetupOutputShapesTogether(t *testing.T) {
	r := &redactor{}
	hungRun := setupHungRunLog("deploy", "10m0s", []string{
		"rsync -a " + privateStagingPath + "/ " + privateBackupPath + "/",
	})
	failedNote := setupFailedNoteLog("deploy", "sync", hookLogPath, "exit status 23",
		"scp "+privateConfigPath+" deploy@"+internalHostname+":/etc/")
	excerptLine := setupExcerptLog("make", hookLogPath, "exit status 2",
		"aws s3 cp "+privateStagingPath+"/report.pdf s3://"+internalBucketName+"/")
	tail := strings.Join([]string{hungRun, failedNote, excerptLine}, "\n")

	got := r.scrubLog(tail)
	assertNoHookOutputLeaks(t, got, "combined tail")
	if !strings.Contains(got, "post_worktree_commands still running after 10m0s") {
		t.Errorf("combined tail lost the hung-run diagnostic:\n%s", got)
	}
	if !strings.Contains(got, `post_worktree_commands entry "sync" failed: exit status 23`) {
		t.Errorf("combined tail lost the failure-note diagnostic:\n%s", got)
	}
	if !strings.Contains(got, `post-worktree hook "make" failed`) {
		t.Errorf("combined tail lost the excerpt diagnostic:\n%s", got)
	}
}

// TestScrubLogKeepsSetupOutputDiagnosticFrame verifies that the diagnostic
// frame — entry name, exit status, elapsed time, output log path — survives
// redaction in all three line shapes. Triage needs these; only the hook output
// is dropped.
func TestScrubLogKeepsSetupOutputDiagnosticFrame(t *testing.T) {
	r := &redactor{}
	hungRun := setupHungRunLog("deploy", "10m0s", []string{privateStagingPath})
	failedNote := setupFailedNoteLog("deploy", "sync", hookLogPath, "exit status 23", privateBackupPath)
	excerptLine := setupExcerptLog("make", hookLogPath, "exit status 2", privateConfigPath)

	for _, tc := range []struct {
		name, line, want string
	}{
		{"hung-run", hungRun, "still running after 10m0s"},
		{"failure-note", failedNote, `entry "sync" failed: exit status 23`},
		{"excerpt", excerptLine, `hook "make" failed`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := r.scrubLog(tc.line)
			if !strings.Contains(got, tc.want) {
				t.Errorf("diagnostic frame %q did not survive:\n%s", tc.want, got)
			}
			if strings.Contains(got, privateStagingPath) ||
				strings.Contains(got, privateBackupPath) ||
				strings.Contains(got, privateConfigPath) {
				t.Errorf("hook output survived in the %s shape:\n%s", tc.name, got)
			}
		})
	}
}

// TestScrubLogDoesNotAffectUnrelatedLines verifies the new scrub only touches
// the setup-output line shapes. A log line that carries private paths outside
// those shapes is left for the generic scrub pass — which does not redact
// arbitrary paths under no known root — and is not accidentally mangled.
func TestScrubLogDoesNotAffectUnrelatedLines(t *testing.T) {
	r := &redactor{}
	unrelated := `session "deploy": restored lost session from ` + privateStagingPath + "/archive"

	got := r.scrubLog(unrelated)
	// The unrelated line is NOT a setup-output shape, so markQuotedOutput
	// does not touch it. scrubRecognizedText may or may not collapse the path
	// (it does not here, since no root is registered), but the line must not
	// contain a spurious redactedMarker from the setup-output scrub.
	if strings.Contains(got, "last output: "+redactedMarker) {
		t.Errorf("unrelated line gained a setup-output redaction marker:\n%s", got)
	}
	if strings.Contains(got, redactedMarker+" "+redactedMarker) {
		t.Errorf("unrelated line was mangled by the setup-output scrub:\n%s", got)
	}
}

// TestScrubLogSetupOutputConsistentWithStructuredField is the consistency
// guarantee the bug report's own evidence asserts: the SAME private text that
// survives scrubLog before the fix is wholesale-marked in the structured field.
// After the fix, both paths redact it. This test is the control: the structured
// field still marks hook output, and the log scrub now agrees.
func TestScrubLogSetupOutputConsistentWithStructuredField(t *testing.T) {
	const hookOutput = "rsync -a " + privateStagingPath + "/ " + privateBackupPath + "/"

	// Structured field: SetupRunning.Output is wholesale-marked.
	d := session.InstanceData{
		ID:           "inst-1",
		SetupRunning: &session.SetupRunningData{Output: []string{hookOutput}},
	}
	(&redactor{}).redactInstanceData(&d)
	for _, line := range d.SetupRunning.Output {
		if line != redactedMarker {
			t.Errorf("structured field did not mark hook output: %q", line)
		}
	}

	// Log line: the same hook output is now redacted by scrubLog too.
	r := &redactor{}
	logLine := setupHungRunLog("deploy", "10m0s", []string{hookOutput})
	got := r.scrubLog(logLine)
	if strings.Contains(got, privateStagingPath) || strings.Contains(got, privateBackupPath) {
		t.Errorf("log scrub leaked hook output that the structured field marks:\n%s", got)
	}
}

// TestScrubLogRedactsWatchTaskOutput covers the same leak through a watch
// task's failure line, whose tail (daemon/tailbuffer.go logSuffix) quotes the
// command's output as "; last output:" and one "  "-indented line each.
func TestScrubLogRedactsWatchTaskOutput(t *testing.T) {
	r := &redactor{}
	line := "WARNING: 2026/12/23 10:00:00 watcher.go:559: watch task t1: watch command failed (exit status 1); restarting in 5s; last output:\n  " +
		"rsync -a " + privateStagingPath + "/\n  ssh deploy@" + internalHostname + "\nINFO: 2026/12/23 10:00:05 watcher.go:1: next entry"

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "watch task tail")
	if !strings.Contains(got, "watch command failed (exit status 1); restarting in 5s; last output: "+redactedMarker+"\nINFO:") {
		t.Errorf("watch task line lost its frame or the next entry:\n%s", got)
	}
}

// A carriage return inside a quoted line (progress output: "50%\r100%") is part
// of that line, so neither the rest of it nor the lines after it survive.
func TestScrubLogRedactsWatchTaskOutputWithCarriageReturn(t *testing.T) {
	r := &redactor{}
	line := "WARNING: 2026/12/23 10:00:00 watcher.go:559: watch task t1: watch command failed (exit status 1); restarting in 5s; last output:\n" +
		"  downloading " + privateStagingPath + " 50%\r100% " + internalHostname + "\n  second " + privateBackupPath

	got := r.scrubLog(line)
	assertNoHookOutputLeaks(t, got, "watch tail with \\r")
	if !strings.HasSuffix(got, "; last output: "+redactedMarker) {
		t.Errorf("watch tail with \\r was not marked through its last line:\n%q", got)
	}
}

// A watch task's give-up status quotes its command's newest output line, in
// the task's LastRunStatus and in the log line a failed status write prints.
func TestRedactsWatchGiveUpOutput(t *testing.T) {
	r := &redactor{}
	status := "errored: gave up after 5 failures in 1m0s (last: exit status 1): rsync " + privateStagingPath + " to " + internalHostname
	want := "errored: gave up after 5 failures in 1m0s (last: exit status 1): " + redactedMarker

	if got := r.redactTask(task.Task{ID: "t1", LastRunStatus: status}).LastRunStatus; got != want {
		t.Errorf("LastRunStatus = %q, want %q", got, want)
	}
	logLine := fmt.Sprintf("WARNING: 2026/12/23 10:00:00 watcher_drop_visibility.go:22: failed to record watcher status %q on task t1: disk full", status)
	assertNoHookOutputLeaks(t, r.scrubLog(logLine), "give-up status in the log")
	// The cap can drop the "(last: …)" segment; the output is still marked.
	short := "errored: gave up after 5 failures in 1m0s: " + privateBackupPath
	if got := r.redactTask(task.Task{ID: "t1", LastRunStatus: short}).LastRunStatus; got != "errored: gave up after 5 failures in 1m0s: "+redactedMarker {
		t.Errorf("LastRunStatus without (last: …) = %q", got)
	}
}

// TestScrubLogRedactsMoveScriptOutput: a failed move_cmd's error quotes the
// script's output tail (move.RunScript), and the daemon logs it. The real
// error, from a real failing script, must lose every output line in a bug
// report and keep its frame.
func TestScrubLogRedactsMoveScriptOutput(t *testing.T) {
	script := "echo rsync to " + internalHostname + ":" + privateStagingPath + " >&2; echo " + internalBucketName + "; exit 7"
	err := move.RunScript(context.Background(), script, move.ScriptSpec{SourceWorktree: t.TempDir()}, move.Host{})
	if err == nil {
		t.Fatal("premise: the script fails")
	}
	line := fmt.Sprintf("2026/12/23 21:00:00 WARNING: move: session %q failed: %v", "s", err)

	got := (&redactor{}).scrubLog(line)
	assertNoHookOutputLeaks(t, got, "move script failure")
	if !strings.Contains(got, "move script failed (the session was not moved): exit status 7; last output: "+redactedMarker) {
		t.Errorf("the move script failure lost its frame or its marker:\n%s", got)
	}
}
