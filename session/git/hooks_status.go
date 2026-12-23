package git

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/internal/hooklog"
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
	running   bool
	startedAt time.Time
	outputLog string
	failed    []string
}

// begin resets the status before a run's goroutine can report anything.
func (s *hookRunStatus) begin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running, s.startedAt, s.outputLog, s.failed = true, time.Now(), "", nil
}

// track marks the run finished once done closes — at once for a run that had
// nothing to do, so it never reads as running.
func (s *hookRunStatus) track(done <-chan struct{}) {
	finish := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.running, s.outputLog = false, ""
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
		st.Output = hooklog.LastLinesOf(outputLog)
	}
	return st
}

// HookFailedNotePrefix begins the note for a post_worktree_commands entry that
// failed.
const HookFailedNotePrefix = "post_worktree_commands entry "

// hookFailedNote is one line, and never contains the "; " a row joins its
// notes with: the log's last lines are joined by " | ".
func hookFailedNote(command, outputPath string, waitErr error, outputTail string) string {
	note := fmt.Sprintf("%s%q failed: %v (full output: %s)", HookFailedNotePrefix, command, waitErr, outputPath)
	if lines := hooklog.LastLines(outputTail); len(lines) > 0 {
		note += " — last output: " + strings.Join(lines, " | ")
	}
	return strings.ReplaceAll(note, "; ", ", ")
}
