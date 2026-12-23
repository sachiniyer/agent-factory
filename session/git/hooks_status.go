package git

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/internal/hooklog"
	"github.com/sachiniyer/agent-factory/log"
)

// HookRunStatus is the live state of a worktree's post_worktree_commands run.
// An off-box agent-server reports it to the daemon, which holds the session's
// readiness budget until the run ends and shows it on the row (#5571 W2.6).
type HookRunStatus struct {
	// Running is true from the run's start until its last entry ends.
	Running bool
	// StartedAt is when the run started. Zero when no run has started.
	StartedAt time.Time
	// Output is the last lines of the running entry's output log.
	Output []string
	// Failed holds one note per entry that failed, in order. Each note names
	// the entry, its exit status and its log, and quotes the log's last lines.
	Failed []string
}

// hookRunStatus records HookRunStatus for the runs this process starts. A run
// adopted from an earlier process is not recorded, and reads as not running.
type hookRunStatus struct {
	mu        sync.Mutex
	run       uint64 // numbers each begin, so a late finish cannot end a later run
	running   bool
	startedAt time.Time
	outputLog string
	failed    []string
}

// begin resets the status before a run's goroutine can report anything, and
// returns the run's number for track.
func (s *hookRunStatus) begin() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run++
	s.running, s.startedAt, s.outputLog, s.failed = true, time.Now(), "", nil
	return s.run
}

// track marks run finished once done closes — at once for a run that had
// nothing to do, so it never reads as running. A rebuild joins the runner but
// not this tracker, so a finish that lands after the next begin leaves that
// run alone (#8721).
func (s *hookRunStatus) track(run uint64, done <-chan struct{}) {
	finish := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.run == run {
			s.running, s.outputLog = false, ""
		}
	}
	select {
	case <-done:
		finish()
	default:
		go func() {
			<-done
			finish()
		}()
	}
}

func (s *hookRunStatus) entryStarted(outputPath string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outputLog = outputPath
}

func (s *hookRunStatus) entryFailed(note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failed = append(s.failed, note)
}

// HookRunStatus reports the most recent run this process started.
func (g *GitWorktree) HookRunStatus() HookRunStatus {
	s := &g.hookStatus
	s.mu.Lock()
	st := HookRunStatus{
		Running:   s.running,
		StartedAt: s.startedAt,
		Failed:    append([]string(nil), s.failed...),
	}
	outputLog := s.outputLog
	s.mu.Unlock()
	if st.Running && outputLog != "" {
		st.Output = redactedLines(hooklog.LastLinesOf(outputLog))
	}
	return st
}

// HookFailedNotePrefix begins the note for a post_worktree_commands entry that
// failed.
const HookFailedNotePrefix = "post_worktree_commands entry "

// HookFailedOutputMarker separates a failure note's head — the entry, its
// status and its log — from the quoted output, which a size-capped surface
// may drop while keeping the head.
const HookFailedOutputMarker = " — last output: "

// hookFailedCommandBytes bounds the command a note quotes.
const hookFailedCommandBytes = 200

// hookFailedNote is one line, and never contains the "; " a row joins its
// notes with: the log's last lines are joined by " | ".
func hookFailedNote(command, outputPath string, waitErr error, outputTail string) string {
	if len(command) > hookFailedCommandBytes {
		command = strings.ToValidUTF8(command[:hookFailedCommandBytes], "") + "…"
	}
	note := fmt.Sprintf("%s%q failed: %v (full output: %s)", HookFailedNotePrefix, command, waitErr, outputPath)
	if lines := redactedLines(hooklog.LastLines(outputTail)); len(lines) > 0 {
		note += HookFailedOutputMarker + strings.Join(lines, " | ")
	}
	return strings.ReplaceAll(note, "; ", ", ")
}

// redactedLines runs hook output through the credential redactor before it
// leaves this process: a hook that prints a token must not put it on a row
// (#5571 W2.6). The daemon log's writer redacts on its own; these lines do not
// pass through it.
func redactedLines(lines []string) []string {
	for n, line := range lines {
		lines[n] = log.RedactCredentials(line)
	}
	return lines
}
