package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/execgroup"
	"github.com/sachiniyer/agent-factory/internal/hooklog"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// The archive cleanup hook (#6316). af deletes nothing on its own: once a
// session has been archived for archive_cleanup_after, the daemon runs the
// operator's archive_cleanup_command for it, and what that command removes is
// the operator's choice — the documented one is
// `af sessions prune --id "$AF_SESSION_ID" --older-than <age> --apply --yes`,
// which keeps every prune refusal. Both keys are global-only (manifest), so a
// repository can never make the daemon run a command.
//
// The pass runs on its own goroutine, one command at a time, holding no
// manager lock while a command runs, so a long first pass over a large backlog
// never stands between the daemon and creating, archiving or shutting down.

// Package vars so tests can drive the loop without the production clock.
var (
	archiveCleanupFirstDelay = 5 * time.Minute
	archiveCleanupInterval   = time.Hour
	archiveCleanupTimeout    = 30 * time.Minute
)

// archiveCleanupMaxAttempts bounds the retries for one session: a command that
// fails this many times is left alone until archive_cleanup_command changes.
const archiveCleanupMaxAttempts = 3

const archiveCleanupStateFile = "archive_cleanup.json"

// archiveCleanupStamp names one archive of a session: its archive time.
func archiveCleanupStamp(data session.InstanceData) string {
	return session.ArchiveTimeFor(data).UTC().Format(time.RFC3339Nano)
}

// entry returns the record for this archive of the session. A record left by
// an earlier archive of the same session (restored, then archived again) does
// not carry over: the new archive starts with no attempts and is not done.
func (st *archiveCleanupState) entry(data session.InstanceData) archiveCleanupEntry {
	stamp := archiveCleanupStamp(data)
	if e, ok := st.Sessions[data.ID]; ok && e.Archive == stamp {
		return e
	}
	return archiveCleanupEntry{Archive: stamp}
}

// pending reports whether the command still owes this archive a run.
func (st *archiveCleanupState) pending(data session.InstanceData) bool {
	e := st.entry(data)
	return !e.Done && e.Attempts < archiveCleanupMaxAttempts
}

// set records e, dropping an entry that holds nothing.
func (st *archiveCleanupState) set(id string, e archiveCleanupEntry) {
	if !e.Done && e.Attempts == 0 {
		delete(st.Sessions, id)
		return
	}
	st.Sessions[id] = e
}

// archiveCleanupBeforeClaim is a test seam fired between the pass's snapshot and
// each claim. Nil in production.
var archiveCleanupBeforeClaim func(id string)

// archiveCleanupRun runs the command for one session. A var so tests can stand
// in for the shell.
var archiveCleanupRun = runArchiveCleanupCommand

// archiveCleanupState is the durable record that keeps a restart from
// repeating finished runs or resetting the retry budget. It holds one entry per
// session the command has run for, for the archive it judged; an entry is
// dropped once its row is pruned, restored or gone, so the file stays the size
// of the work still owed or recently finished. Attempts belong to Command: a
// changed command starts every unfinished archive afresh. An attempt is counted
// before the command starts, so a run cut off by a crash still counts; one cut
// off by an orderly shutdown is handed back.
type archiveCleanupState struct {
	Command  string                         `json:"command"`
	Sessions map[string]archiveCleanupEntry `json:"sessions,omitempty"`
}

// archiveCleanupEntry is one session's record: Archive is the archive time it
// was made for (archiveCleanupStamp).
type archiveCleanupEntry struct {
	Archive  string `json:"archive"`
	Attempts int    `json:"attempts,omitempty"`
	Done     bool   `json:"done,omitempty"`
}

func archiveCleanupStatePath() (string, error) {
	home, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, archiveCleanupStateFile), nil
}

func loadArchiveCleanupState() (archiveCleanupState, error) {
	var st archiveCleanupState
	path, err := archiveCleanupStatePath()
	if err != nil {
		return st, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return st, fmt.Errorf("%s is corrupted: %w", path, err)
	}
	return st, nil
}

func saveArchiveCleanupState(st archiveCleanupState) error {
	path, err := archiveCleanupStatePath()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return config.AtomicWriteFile(path, raw, 0o600)
}

// archiveCleanupDue is the daemon's whole judgment: the row is archived, not
// already pruned or killed, has no operation in flight, and its archive time —
// measured exactly as prune measures it — is provably older than after.
// Everything else is the command's call.
func archiveCleanupDue(data session.InstanceData, after time.Duration, now time.Time) bool {
	if data.Liveness != session.LiveArchived || !data.PrunedAt.IsZero() || data.UserKilled ||
		data.InFlightOp != session.OpNone || !data.UsesLocalTmux() {
		return false // a remote or sandbox archive has no local worktree to clean up
	}
	if data.ArchivedAt.IsZero() && (data.UpdatedAt.IsZero() || data.UpdatedAt.Equal(data.CreatedAt)) {
		return false
	}
	return !session.ArchiveTimeFor(data).After(now.Add(-after))
}

func startArchiveCleanupLoop(m *Manager, stopCh <-chan struct{}, wg *sync.WaitGroup) {
	ctx, cancel := context.WithCancel(context.Background())
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer cancel()
		timer := time.NewTimer(archiveCleanupFirstDelay)
		defer timer.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-timer.C:
			}
			m.runArchiveCleanupPass(ctx)
			timer.Reset(archiveCleanupInterval)
		}
	}()
	// Shutdown cancels a running command (its process group is killed) instead
	// of waiting out its timeout.
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()
}

// archiveCleanupConfig reads the live keys. ok is false when the hook is off.
func (m *Manager) archiveCleanupConfig() (cfg *config.Config, command string, after time.Duration, ok bool) {
	cfg = m.Config()
	command = strings.TrimSpace(cfg.ArchiveCleanupCommand)
	after, err := cfg.ArchiveCleanupAfterDuration()
	if err != nil {
		if command != "" {
			log.WarningLog.Printf("archive cleanup: not running: %v", err)
		}
		return cfg, command, 0, false
	}
	return cfg, command, after, command != "" && after > 0
}

// runArchiveCleanupPass runs the command once for each due session, oldest
// archive first, until the list is done, the keys change, or ctx is cancelled.
func (m *Manager) runArchiveCleanupPass(ctx context.Context) {
	_, command, after, ok := m.archiveCleanupConfig()
	if !ok || !m.Ready() {
		return
	}
	st, err := loadArchiveCleanupState()
	if err != nil {
		// Never guess: without the record a pass could repeat finished runs.
		log.WarningLog.Printf("archive cleanup: not running: cannot read its state: %v", err)
		return
	}
	if st.Sessions == nil {
		st.Sessions = map[string]archiveCleanupEntry{}
	}
	if st.Command != command {
		st.Command = command
		for id, e := range st.Sessions {
			e.Attempts = 0
			st.set(id, e)
		}
	}

	m.mu.Lock()
	complete := len(m.skippedRepos) == 0
	m.mu.Unlock()
	instances := m.instanceList()
	now := time.Now()
	known := make(map[string]bool, len(instances))
	var due []session.InstanceData
	for _, inst := range instances {
		data := inst.ToInstanceData()
		known[data.ID] = true
		if _, ok := st.Sessions[data.ID]; ok &&
			(data.Liveness != session.LiveArchived || !data.PrunedAt.IsZero() ||
				st.Sessions[data.ID].Archive != archiveCleanupStamp(data)) {
			// Pruned, restored, or archived again: the record judged an archive
			// that is gone, and is never consulted again.
			delete(st.Sessions, data.ID)
		}
		if archiveCleanupDue(data, after, now) && st.pending(data) {
			due = append(due, data)
		}
	}
	// Forget sessions that no longer exist — but only when every repo loaded,
	// or an unreadable repo's finished sessions would run again once it loads.
	if complete {
		for id := range st.Sessions {
			if !known[id] {
				delete(st.Sessions, id)
			}
		}
	}
	if err := saveArchiveCleanupState(st); err != nil {
		log.WarningLog.Printf("archive cleanup: not running: cannot record its state: %v", err)
		return
	}
	sort.Slice(due, func(a, b int) bool {
		return session.ArchiveTimeFor(due[a]).Before(session.ArchiveTimeFor(due[b]))
	})
	if len(due) > 0 {
		log.InfoLog.Printf("archive cleanup: %d archived session(s) due", len(due))
	}
	for _, snapshot := range due {
		if ctx.Err() != nil {
			return
		}
		// The keys are re-read for every session: a long pass must not keep
		// running a command the operator has since changed or turned off.
		cfg, current, currentAfter, ok := m.archiveCleanupConfig()
		if !ok || current != command || currentAfter != after {
			return
		}
		if archiveCleanupBeforeClaim != nil {
			archiveCleanupBeforeClaim(snapshot.ID)
		}
		// Only the stable id carries over from the snapshot. Everything the
		// command and the log see comes from the row as read under the claim: a
		// rename-for-reuse since the snapshot moves the archive and changes the
		// title and branch, and the old path may now hold another session's work.
		key, data, ok := m.claimArchiveCleanup(snapshot.ID, after)
		if !ok {
			continue
		}
		if !st.pending(data) {
			m.releaseArchiveCleanup(key)
			continue
		}
		e := st.entry(data)
		e.Attempts++
		st.set(data.ID, e)
		if err := saveArchiveCleanupState(st); err != nil {
			m.releaseArchiveCleanup(key)
			log.WarningLog.Printf("archive cleanup: stopping: cannot record an attempt: %v", err)
			return
		}
		runErr := archiveCleanupRun(ctx, command, data, cfg.SessionEnvPassthrough)
		m.releaseArchiveCleanup(key)
		switch {
		case runErr != nil && ctx.Err() != nil:
			// An orderly shutdown interrupted it: hand the attempt back.
			e.Attempts--
			st.set(data.ID, e)
			_ = saveArchiveCleanupState(st)
			return
		case runErr == nil:
			st.set(data.ID, archiveCleanupEntry{Archive: e.Archive, Done: true})
			log.InfoLog.Printf("archive cleanup: ran for session %q (%s)", data.Title, data.ID)
		case e.Attempts >= archiveCleanupMaxAttempts:
			log.WarningLog.Printf("archive cleanup: giving up on session %q (%s) after %d attempts; its archive at %s is left as it is "+
				"(while the command runs, only af sessions prune may act on this session — other af lifecycle commands on it are refused): %v",
				data.Title, data.ID, e.Attempts, data.Worktree.WorktreePath, runErr)
		default:
			log.WarningLog.Printf("archive cleanup: attempt %d of %d for session %q (%s) failed, retrying at a later check: %v",
				e.Attempts, archiveCleanupMaxAttempts, data.Title, data.ID, runErr)
		}
		if err := saveArchiveCleanupState(st); err != nil {
			log.WarningLog.Printf("archive cleanup: stopping: cannot record a result: %v", err)
			return
		}
	}
}

// archiveCleanupClaim is the lifecycle claim a running cleanup command holds
// on its session (#6316): its killsInFlight entry fences restore, kill and
// archive for the command's whole run, so the path handed to the command stays
// that session's archive. prunes counts the `prune --id` runs admitted under it;
// the claim outlives the command until the last of them ends.
type archiveCleanupClaim struct {
	started  time.Time
	prunes   int
	released bool
}

// claimArchiveCleanup claims the session, then reads and re-judges it with the
// claim held: an operation that started earlier holds killsInFlight and is
// refused here, and one that finished since the snapshot is seen by the re-read
// — so a restored session is never handed to the command. The data it returns
// is the only data the command may be given: nothing can move the row while
// the claim is held (rename-for-reuse refuses a claimed row too).
func (m *Manager) claimArchiveCleanup(id string, after time.Duration) (string, session.InstanceData, bool) {
	var key string
	var inst *session.Instance
	m.mu.Lock()
	for k, candidate := range m.instances {
		if candidate.ID == id {
			key, inst = k, candidate
			break
		}
	}
	if inst == nil {
		m.mu.Unlock()
		return "", session.InstanceData{}, false
	}
	if _, busy := m.killsInFlight[key]; busy {
		m.mu.Unlock()
		return "", session.InstanceData{}, false
	}
	m.killsInFlight[key] = struct{}{}
	m.archiveCleanupClaims[key] = &archiveCleanupClaim{started: time.Now()}
	m.mu.Unlock()
	data := inst.ToInstanceData()
	if !archiveCleanupDue(data, after, time.Now()) {
		m.releaseArchiveCleanup(key)
		return "", session.InstanceData{}, false
	}
	return key, data, true
}

// releaseArchiveCleanup ends the command's hold on the claim — on success,
// failure, timeout and shutdown alike.
func (m *Manager) releaseArchiveCleanup(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.archiveCleanupClaims[key]; c != nil {
		c.released = true
		m.dropArchiveCleanupClaimLocked(key, c)
	}
}

func (m *Manager) dropArchiveCleanupClaimLocked(key string, c *archiveCleanupClaim) {
	if c.released && c.prunes == 0 {
		delete(m.archiveCleanupClaims, key)
		delete(m.killsInFlight, key)
	}
}

// archiveCleanupBusyLocked is the refusal restore, kill and archive give while
// a cleanup command holds the session: immediate and specific, since the
// command may run for up to archiveCleanupTimeout. Caller holds m.mu.
func (m *Manager) archiveCleanupBusyLocked(key, title string) error {
	c := m.archiveCleanupClaims[key]
	if c == nil {
		return nil
	}
	return fmt.Errorf("session %q: archive cleanup is running for this session (started %s); try again when it ends",
		title, c.started.Format(time.RFC3339))
}

// runArchiveCleanupCommand runs the operator's command for one session in an
// empty scratch directory — never the archived worktree, which the command may
// delete — with the hook environment and its output in a per-run hook log that
// is kept on failure.
func runArchiveCleanupCommand(parent context.Context, command string, data session.InstanceData, passthrough []string) error {
	ctx, cancel := context.WithTimeout(parent, archiveCleanupTimeout)
	defer cancel()
	scratch, err := os.MkdirTemp("", "af-archive-cleanup-")
	if err != nil {
		return fmt.Errorf("create a working directory: %w", err)
	}
	defer os.RemoveAll(scratch)
	outputFile, err := hooklog.Open(hooklog.ArchiveCleanup)
	if err != nil {
		return fmt.Errorf("create the output log: %w", err)
	}
	outputPath := outputFile.Name()

	branch := data.Branch
	if branch == "" {
		branch = data.Worktree.BranchName
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = scratch
	cmd.Env = append(
		sessionenv.Filter(os.Environ(), "", passthrough),
		"AF_SESSION_ID="+data.ID,
		"AF_SESSION_TITLE="+data.Title,
		"AF_REPO_ROOT="+data.Worktree.RepoPath,
		"AF_ARCHIVE_PATH="+data.Worktree.WorktreePath,
		"AF_BRANCH="+branch,
		"AF_ARCHIVED_AT="+session.ArchiveTimeFor(data).UTC().Format(time.RFC3339),
	)
	cmd.Stdout = outputFile
	cmd.Stderr = outputFile
	cmd.WaitDelay = onArchiveHookWaitDelay
	execgroup.Lead(cmd)
	if err = cmd.Start(); err == nil {
		err = cmd.Wait()
	}
	execgroup.Reap(cmd)
	tail, readErr := hooklog.CloseAndReadTail(outputFile)
	report := archiveHookReport(outputPath, tail, readErr)
	// A deadline that lands as the shell exits 0 can still surface as an error
	// from Wait; the shell's own clean exit is the outcome (see runOnArchiveHook).
	if err != nil && cmd.ProcessState != nil && cmd.ProcessState.Exited() && cmd.ProcessState.ExitCode() == 0 {
		err = nil
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("timed out after %s%s", archiveCleanupTimeout, report)
		}
		return fmt.Errorf("%w%s", err, report)
	}
	if readErr == nil {
		_ = hooklog.Remove(outputPath)
	}
	return nil
}
