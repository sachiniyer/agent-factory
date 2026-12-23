package git

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/hooklog"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/systemdunit"
	"github.com/sachiniyer/agent-factory/log"
)

// hookRun is one post-worktree hook run's inputs. ScopeSessionID is empty for
// every TUI- and CLI-initiated worktree, which is what keeps that path
// byte-for-byte as it was: no scope name is derived, no systemd-run is spawned,
// and no durable handle is recorded.
type hookRun struct {
	// leaseProgress protects a newly published list until its local runner exits.
	leaseProgress bool
	progress      *hookProgress
	repoPath      string
	worktreePath  string
	passthrough   []string
	// scopeSessionID is the session identity a daemon-owned scope is named
	// after. Only the daemon's own spawn is relocated (see RunningDaemonProcess
	// below); this merely says which name to use when it is.
	scopeSessionID string
	// onScopeLaunched is invoked with the scope prefix the first time a command
	// actually enters a scope, so the session can persist the durable handle a
	// later daemon generation needs to find a survivor.
	onScopeLaunched func(prefix string)
	// onProgressPublished lets the daemon create path retain the runner lease
	// until its owner row is durably committed or the create aborts.
	onProgressPublished func(*hookProgress)
	// onNotRun receives the note a run that did not start its
	// post_worktree_commands records for the row — a project config that could
	// not be read (#7079) or resolved, or a run list that could not be persisted
	// (#7084). It is called before runPostWorktreeHooks returns.
	onNotRun func(note string)
	// onEntryStarted and onEntryFailed feed the worktree's live run status
	// (#5571 W2.6): the output log of the entry now running, and the note for
	// an entry that failed. Nil for a run nobody reports.
	onEntryStarted func(outputPath string)
	onEntryFailed  func(note string)
}

// HookNotRunNotePrefix begins every note a hook run records when it did not
// start the project's post_worktree_commands. A later run replaces such a note
// rather than leaving it beside an outcome that no longer holds (#7084).
const HookNotRunNotePrefix = "post_worktree_commands did not run: "

// hookNotRunNote builds that note. It never contains the "; " the row joins its
// notes with, so a later run can drop exactly this note and nothing else.
func hookNotRunNote(format string, args ...any) string {
	return strings.ReplaceAll(HookNotRunNotePrefix+fmt.Sprintf(format, args...), "; ", ", ")
}

// hookConfigNotRunNote is the note for a run whose project config read failed,
// worded by what happened: a read that ran out of time, one that was cancelled
// or that git did not answer, and a config the repository answered as invalid.
func hookConfigNotRunNote(repoPath string, attempts int, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return hookNotRunNote("couldn't read the project config for %s in time (%d attempts) — the machine may be under heavy load, or its filesystem may not be responding — run them in the worktree yourself, or recreate the session once it recovers: %v",
			repoPath, attempts, err)
	case config.ResolveWentUnanswered(err):
		return hookNotRunNote("couldn't read the project config for %s (%d attempts): the read was cancelled or git did not answer — run them in the worktree yourself, or recreate the session once git answers: %v",
			repoPath, attempts, err)
	default:
		return hookNotRunNote("the project config for %s could not be resolved — fix it, then run them in the worktree yourself or recreate the session: %v",
			repoPath, err)
	}
}

// reportHookNotRun logs why a run did not start its commands and hands the
// row its note.
func reportHookNotRun(run hookRun, note string) {
	log.WarningLog.Print(note)
	if run.onNotRun != nil {
		run.onNotRun(note)
	}
}

// The patience a hook run's project-config read gets before the run records
// that its commands did not run (#7079): the same three attempts a launch
// spends (session's launchConfigResolveAttempts), since a worktree created
// without its setup commands is as wrong as an agent started on the wrong
// config. Vars so tests can drive the loop without sleeping.
var (
	hookConfigResolveAttempts = 3
	hookConfigRetryWait       = func() { time.Sleep(250 * time.Millisecond) }
)

// resolveHookConfig resolves the config whose post_worktree_commands a run
// executes, retrying only reads that went unanswered (config.ResolveWentUnanswered).
// An answer — including "this config is invalid" — is final on the first try.
func resolveHookConfig(run hookRun) (*config.ResolvedConfig, int, error) {
	for attempt := 1; ; attempt++ {
		// A bare repository's identity path contains no checked-out config. Once a
		// worktree has been provisioned, resolve through it to keep identity-keyed
		// legacy config on the bare directory and checked-in config on the checkout.
		// Retain the raw-path fallback for recovery and callers whose recorded repo is
		// temporarily unavailable. The probe resolves the worktree path against
		// daemonLaunchCwd so it observes the same checkout the Setup/rebuild sequence
		// created — the same frame cmd.Dir and the identity probe resolve to.
		var repoCfg *config.ResolvedConfig
		var err error
		if repo, repoErr := config.RepoFromPath(resolveAgainstDaemonLaunchCwd(run.worktreePath)); repoErr == nil {
			repoCfg, err = config.ResolveConfigForRepo(repo)
		} else {
			repoCfg, err = config.ResolveConfig(run.repoPath)
		}
		if err == nil || !config.ResolveWentUnanswered(err) || attempt >= hookConfigResolveAttempts {
			return repoCfg, attempt, err
		}
		hookConfigRetryWait()
	}
}

func runPostWorktreeHooks(ctx context.Context, run hookRun) <-chan struct{} {
	done := make(chan struct{})
	var cmds []string
	if run.progress != nil {
		cmds = run.progress.Commands
	} else {
		repoCfg, attempts, err := resolveHookConfig(run)
		if err != nil {
			// Not reading the project config is not the same as it listing no
			// commands: the worktree is about to be used without its setup, so
			// the row says so instead of a log line alone (#7079).
			// A config the repo answered as invalid gets the same visible note
			// (#7084): either way the commands did not run, and the row says so.
			reportHookNotRun(run, hookConfigNotRunNote(run.repoPath, attempts, err))
			close(done)
			return done
		}
		if len(repoCfg.PostWorktreeCommands) == 0 {
			close(done)
			return done
		}

		cmds = repoCfg.PostWorktreeCommands
	}
	// Derived once per RUN, so every command of this run shares a generation and
	// the recorded prefix names all of them. Being the process systemd started is
	// the WHOLE gate: a TUI or CLI that creates the worktree itself spawns exactly
	// what it spawns today.
	scopePrefix := ""
	if systemdunit.RunningDaemonProcess() {
		// And a missing session id must not quietly put the hook back in the
		// daemon's cgroup, so the worktree path stands in as the identity — stable
		// for the same tree, and still a durable handle because the prefix that is
		// used is the prefix that gets recorded. Without this, any future call path
		// that forgets to plumb the id fails open into exactly the defect #3650
		// fixes, and nothing would say so.
		identity := run.scopeSessionID
		if strings.TrimSpace(identity) == "" {
			identity = worktreePathScopeIdentity(run.worktreePath)
		}
		scopePrefix = systemdunit.HookScopeUnitPrefix(identity)
	}
	generation := systemdunit.NewHookScopeGeneration()
	if run.progress != nil {
		scopePrefix = run.progress.Prefix
		generation = run.progress.Generation
	} else if scopePrefix != "" {
		var progressErr error
		run.leaseProgress = true
		run.progress, progressErr = newHookProgress(run, cmds, scopePrefix, generation)
		if progressErr != nil {
			log.ErrorLog.Printf("post-worktree hooks not started: persist list: %v", progressErr)
			if run.onNotRun != nil {
				run.onNotRun(hookNotRunNote("their run could not be recorded before starting (%v) — run them in the worktree yourself, or recreate the session", progressErr))
			}
			close(done)
			return done
		}
		if run.onProgressPublished != nil {
			run.onProgressPublished(run.progress)
		}
	}
	// Seams read at spawn: the runner can outlive its caller, and a test restoring
	// them must not race a runner still working through its commands.
	openLog, stopScopeUnits := openHookLog, stopHookScopeUnits
	go func() {
		journalTerminal := false
		defer close(done)
		if run.progress != nil {
			defer func() {
				if journalTerminal {
					if err := run.progress.markFinished(); err != nil {
						log.ErrorLog.Printf("cannot record post-worktree hook completion: %v", err)
					}
				}
				run.progress.releaseLease()
			}()
		}
		scopeRecorded := false
		for index := 0; index < len(cmds); {
			cmdStr := cmds[index]
			if run.progress != nil {
				state, err := run.progress.entryState(index)
				if err != nil {
					log.WarningLog.Printf("cannot determine post-worktree hook entry %d state: %v; waiting to recover the ordered suffix", index, err)
					if waitForHookEntryRecovery(ctx, run.progress, index) {
						continue
					}
					return
				}
				if state == hookEntryFinished {
					index++
					continue
				}
				if state == hookEntryStarted {
					if waitForHookEntryRecovery(ctx, run.progress, index) {
						continue
					}
					return
				}
			}
			// Preserve the command's shell-value structure for credential matching.
			// Every log spelling below applies %q only to this already-safe copy;
			// execution continues to receive the original command.
			commandForLog := log.RedactCredentials(cmdStr)
			select {
			case <-ctx.Done():
				journalTerminal = true
				log.InfoLog.Printf("post-worktree hooks cancelled for %s", run.worktreePath)
				return
			default:
			}
			outputFile, outputErr := openLog(hooklog.PostWorktree)
			if outputErr != nil {
				log.ErrorLog.Printf("post-worktree hook %q was not started: create daemon-independent output log: %v", commandForLog, outputErr)
				if !run.progress.recordLaunchFailure(ctx, index, outputErr) {
					if waitForHookEntryRecovery(ctx, run.progress, index) {
						continue
					}
					return
				}
				index++
				continue
			}
			outputPath := outputFile.Name()
			if run.onEntryStarted != nil {
				run.onEntryStarted(outputPath)
			}
			// Keep an arbitrary multiline command in one grammar-delimited log field;
			// bug-report redaction also recognizes the legacy raw %s spelling.
			log.InfoLog.Print(postWorktreeHookStartMessage(run.worktreePath, outputPath, commandForLog))

			// The daemon-spawned hook enters a transient scope with NO edge to the
			// daemon unit, so the operator's build is charged to its own cgroup and
			// survives a daemon restart or auto-upgrade (#3650). Its stdout and stderr
			// are the *os.File above rather than an in-memory writer: os/exec therefore
			// gives the child the descriptor directly, with no capture-pipe reader in
			// the daemon whose exit could SIGPIPE the surviving hook (#4010).
			// systemd-run --scope EXECs the command rather than forking it — measured:
			// the pid the caller started is the pid of the hook shell — so Setpgid
			// below still makes the shell its own process-group leader and the group
			// teardown further down keeps meaning exactly what it meant before. The
			// scope is a strictly wider net over the same tree, not a replacement.
			scopeUnit := systemdunit.HookScopeUnit(scopePrefix, generation, index)
			cmd := exec.Command("sh", "-c", cmdStr)
			if scopeUnit != "" {
				cmd = systemdunit.NewUnboundScopeCommand(scopeUnit, "sh", run.progress.command(index, cmdStr)...)
			}
			cmd.Env = sessionenv.Filter(os.Environ(), "", run.passthrough)
			// Resolve against daemonLaunchCwd here, not in hookRun.worktreePath, so
			// the journal name and its recorded Worktree field keep the persisted
			// spelling restore/teardown read with while the hook child still starts
			// at the checkout's daemonLaunchCwd-resolved location. A relative path
			// resolves beneath the post-chdir AF home otherwise (chdir ENOENT or a
			// decoy directory). No-op for an absolute path or an empty
			// daemonLaunchCwd (non-daemon callers, tests, agent-server).
			cmd.Dir = resolveAgainstDaemonLaunchCwd(run.worktreePath)
			cmd.Stdout = outputFile
			cmd.Stderr = outputFile
			// Place sh in its own process group so we can signal the whole
			// tree on cancellation. exec.CommandContext only kills the
			// immediate shell, leaving grandchildren the script backgrounded
			// with `&` or `disown` alive — they get reparented to init and
			// outlive the session (see #610).
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				_ = outputFile.Close()
				log.ErrorLog.Printf("post-worktree hook %q failed to start (full output: %s): %v", commandForLog, outputPath, err)
				if !run.progress.recordLaunchFailure(ctx, index, err) {
					if waitForHookEntryRecovery(ctx, run.progress, index) {
						continue
					}
					return
				}
				index++
				continue
			}
			// Record the durable handle as soon as one scope exists, not when the
			// run ends: a daemon that dies mid-build is exactly the case the handle
			// is for, and a handle written only on completion would never be written
			// in it.
			if scopeUnit != "" && !scopeRecorded {
				scopeRecorded = true
				if run.onScopeLaunched != nil {
					run.onScopeLaunched(scopePrefix)
				}
			}

			// While the hook is running, a watchdog SIGKILLs the whole process
			// group on cancellation (negative pid targets the group led by
			// cmd.Process.Pid) so a long-running hook is torn down promptly.
			// doneCh stops the watchdog once cmd.Wait() returns so it does not
			// leak across loop iterations.
			doneCh := make(chan struct{})
			go func(pgid int) {
				select {
				case <-ctx.Done():
					_ = syscall.Kill(-pgid, syscall.SIGKILL)
				case <-doneCh:
				}
			}(cmd.Process.Pid)

			waitErr := cmd.Wait()
			close(doneCh)

			// Always SIGKILL the process group once the shell has exited, not
			// just on cancellation. If the script backgrounded a process with
			// `&` or `disown` and the shell exited immediately (no `wait`), that
			// grandchild keeps running in the worktree's process group; the
			// watchdog above only fires on cancellation and may already have
			// exited via doneCh. Signalling the group here reaps any survivors
			// on every exit path — normal completion or a cancellation that
			// raced ahead of doneCh — so no grandchild outlives its parent hook
			// (see #610, #769).
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			state := hookEntryUnknown
			var stateErr error
			if run.progress != nil {
				state, stateErr = run.progress.entryState(index)
			}
			// A successful wait proves this launcher owned the scope. A terminal
			// receipt proves the operator command is done even if this process was
			// the loser in a same-unit collision. Cancellation authorizes teardown.
			// Without one of those positive facts, stopping the shared unit name
			// could kill the competing claimant whose receipt we must wait for.
			scopeCanStop := ctx.Err() != nil || waitErr == nil || state == hookEntryFinished
			var scopeStopErr error
			if scopeUnit != "" && scopeCanStop {
				if err := stopScopeUnits(scopeUnit); err != nil {
					scopeStopErr = err
					log.WarningLog.Printf("post-worktree hook scope %s did not stop (full output: %s): %v", scopeUnit, outputPath, err)
				}
			}
			if run.progress != nil {
				if stateErr != nil {
					log.WarningLog.Printf("cannot verify post-worktree hook entry %d completion: %v; waiting to recover the ordered suffix", index, stateErr)
					_ = outputFile.Close()
					if waitForHookEntryRecovery(ctx, run.progress, index) {
						continue
					}
					return
				}
				if scopeUnit != "" && waitErr != nil && ctx.Err() == nil && state != hookEntryFinished {
					log.WarningLog.Printf("post-worktree hook launcher for entry %d exited without proving scope ownership; waiting for a competing claim or positive absence", index)
					_ = outputFile.Close()
					outcome, recovered := waitForHookEntryRecoveryOutcome(ctx, run.progress, index)
					if !recovered {
						return
					}
					if outcome != hookEntryUnclaimed {
						continue
					}
					// No durable claim and no live launcher remain. This launcher's
					// error is now the terminal outcome; publishing it once lets the
					// ordered suffix advance without relaunching the failed entry.
				}
				if state == hookEntryStarted {
					if !run.progress.terminalizeInactiveClaim(ctx, index, waitErr) {
						log.WarningLog.Printf("post-worktree hook entry %d has no terminal outcome; waiting to recover the ordered suffix", index)
						_ = outputFile.Close()
						if waitForHookEntryRecovery(ctx, run.progress, index) {
							continue
						}
						return
					}
				}
				if state == hookEntryUnclaimed {
					if waitErr == nil {
						waitErr = fmt.Errorf("hook launcher exited before claiming entry %d", index)
					}
					if scopeStopErr != nil || !run.progress.recordLaunchFailure(ctx, index, waitErr) {
						_ = outputFile.Close()
						if waitForHookEntryRecovery(ctx, run.progress, index) {
							continue
						}
						return
					}
				}
			}
			outputTail, outputReadErr := hooklog.CloseAndReadTail(outputFile)
			if outputReadErr != nil {
				log.WarningLog.Printf("post-worktree hook %q output tail could not be read from %s: %v", commandForLog, outputPath, outputReadErr)
			}

			if ctx.Err() != nil {
				journalTerminal = true
				if scopeStopErr == nil {
					removeCompletedHookLog(commandForLog, outputPath, outputReadErr)
				}
				log.InfoLog.Printf("post-worktree hooks cancelled for %s", run.worktreePath)
				return
			}
			if waitErr == nil {
				if scopeStopErr == nil {
					removeCompletedHookLog(commandForLog, outputPath, outputReadErr)
				}
				log.InfoLog.Printf("post-worktree hook %q completed successfully", commandForLog)
			} else {
				// One entry, not the hook's whole output: the full output is in the
				// file this names, and a dump of it reads as log entries (#4853).
				log.ErrorLog.Printf("post-worktree hook %q failed (full output: %s): %v%s", commandForLog, outputPath, waitErr, hooklog.Excerpt(outputTail))
				if run.onEntryFailed != nil {
					run.onEntryFailed(hookFailedNote(commandForLog, outputPath, waitErr, outputTail))
				}
			}
			index++
		}
		journalTerminal = true
	}()
	return done
}

func postWorktreeHookStartMessage(worktreePath, outputPath, command string) string {
	return fmt.Sprintf("running post-worktree hook in %s (output: %s): %q", worktreePath, outputPath, command)
}

var stopHookScopeUnits = systemdunit.StopScopeUnits

var openHookLog = hooklog.Open

// Successful and deliberately cancelled hooks historically retained no output.
// Keep that contract (and avoid an unbounded success-log collection), while a
// failed run, an unconfirmed scope teardown, or one whose daemon disappeared
// before cleanup leaves the full file named in its diagnostic.
func removeCompletedHookLog(cmdStr, path string, readErr error) {
	if readErr != nil {
		return
	}
	if err := hooklog.Remove(path); err != nil && !os.IsNotExist(err) {
		log.WarningLog.Printf("post-worktree hook %q completed but its output log %s could not be removed: %v", cmdStr, path, err)
	}
}

// worktreePathScopeIdentity is the fallback scope identity for a hook run with
// no session id. It is a digest rather than the path itself because a unit name
// is a flat, sanitized namespace: two different paths must not collide into one
// name, and a sanitized path would.
func worktreePathScopeIdentity(worktreePath string) string {
	sum := sha256.Sum256([]byte(worktreePath))
	return "wt" + hex.EncodeToString(sum[:8])
}
