package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/internal/remoteenv"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// The hook-script runner — the shared exec.CommandContext machinery every hook
// script (launch_cmd, provision_cmd, pause_cmd, resume_cmd, delete_cmd) runs
// under, plus its captured-output type, its output-file helper, and the test
// seams that arrange os/exec's exit-vs-deadline splice deterministically.
// Extracted from backend_hook_backend.go when the group-aware Cancel grew the
// runner past that file's line limit (see runHookScriptUnder). The provisioner,
// reap, and group-teardown logic that CALL this runner stay there.

// The three seams below are how a test arranges os/exec's exit-vs-deadline
// splice deterministically rather than on a wall-clock race; production always
// leaves them nil. They mirror the archive hook's set (#4284), which guards the
// same defect the guard in runHookScriptWithResolvedEnvironment fixes (#4411).

// hookScriptMakeContext, if non-nil, supplies the run context for one hook
// script. Tests inject a deadline that fires on demand — after the script's
// own exit is kernel-observed — so the error watchCtx splices is
// context.DeadlineExceeded rather than whatever a wall clock produced.
var hookScriptMakeContext func(timeout time.Duration) (context.Context, context.CancelFunc)

// hookScriptBeforeStart, if non-nil, is called with the fully configured hook
// command immediately before cmd.Start(). Tests use it to attach an
// exit-observation pipe through cmd.ExtraFiles: the hook shell inherits the
// write end and the kernel closes it only when the process image is destroyed,
// so an EOF on the read side proves the shell terminated rather than guessing
// it has had time to.
var hookScriptBeforeStart func(cmd *exec.Cmd)

// hookScriptAfterStart, if non-nil, is called after cmd.Start() succeeds and
// before cmd.Wait() is called. Tests use it to observe the script's exit, to
// wrap cmd.Cancel — whose run is what proves os/exec's watchCtx took its
// ctx.Done() arm — and to fire the injected deadline between the two.
var hookScriptAfterStart func(cmd *exec.Cmd, cancel context.CancelFunc)

// hookScriptOutput is one hook script's captured output, kept per-stream because
// the endpoint contract is a STDOUT contract (docs/remote-hooks.md). Combined is
// only for diagnostics, where both streams are worth showing — and where the
// injected set must be scrubbed: Stdout/Stderr stay RAW for protocol parsing
// (an injected PORT=8080 must not corrupt the echoed http://…:8080 endpoint
// that launch() parses), so diagnostics go through CombinedDiagnostic, which
// removes exactly the values this run overlaid (#8236, Codex review).
type hookScriptOutput struct {
	Stdout []byte
	Stderr []byte
	// injected is the remote_env set this run overlaid into the hook's
	// environment — kept so every diagnostic copy can scrub exactly the
	// values af put there rather than guessing at credential shapes.
	injected []remoteenv.Var
}

// Combined renders both streams for an error message. Interleaving is not
// recoverable from two files and is not worth a pipe to regain: stderr carries
// the script's narrative and stdout carries at most the endpoint line, so
// concatenating them loses nothing a reader was relying on.
func (o hookScriptOutput) Combined() []byte {
	switch {
	case len(o.Stderr) == 0:
		return o.Stdout
	case len(o.Stdout) == 0:
		return o.Stderr
	}
	combined := make([]byte, 0, len(o.Stderr)+len(o.Stdout)+1)
	combined = append(combined, bytes.TrimRight(o.Stderr, "\n")...)
	combined = append(combined, '\n')
	return append(combined, o.Stdout...)
}

// CombinedDiagnostic is the combined output scrubbed of this run's injected
// values — the only copy error strings and logs may use. The raw Combined is
// protocol data: a value the hook legitimately echoed inside its endpoint
// (an injected PORT inside a URL) must survive there or the parse fails and
// the freshly provisioned resource is reaped as a "failure" (#8236, Codex).
func (o hookScriptOutput) CombinedDiagnostic() []byte {
	return redactHookInjectedValues(o.Combined(), o.injected)
}

// DiagnosticSlice scrubs the same injected values out of a slice of the raw
// streams — the contract violation's offending excerpt, which error strings
// show but parseHookEndpoint extracted from the raw stdout.
func (o hookScriptOutput) DiagnosticSlice(raw string) string {
	return string(redactHookInjectedValues([]byte(raw), o.injected))
}

// runHookScriptWithResolvedEnvironment runs one hook script under a timeout and
// returns its combined output. It exists to answer a question the obvious
// CombinedOutput() gets wrong: WHICH CHILDREN ARE OURS TO KILL?
//
// Answer: only the script itself. A launch_cmd is DOCUMENTED to leave a tunnel or
// port-forward running — that background process is not a leak, it is the product,
// the very thing making the endpoint we just captured reachable. Reaping it would
// destroy what the launch just built and leave a session that exists and cannot
// be dialled, with nothing saying why.
//
// The pipe is what conflates the two. CombinedOutput gives the script a PIPE, and
// then:
//   - anything the script leaves behind inherits that pipe and holds it open, so
//     Wait blocks on EOF and the timeout above bounds nothing (#1943's class); and
//   - the cure for that, cmd.WaitDelay, KILLS the pipe-holder. But "still holds
//     the pipe" is not a criterion for garbage, it is a coincidence — it is
//     equally true of a stalled child and of a healthy tunnel. Measured: with
//     WaitDelay, a successful launch_cmd's tunnel is dead within the grace.
//
// So do not use a pipe. The script's stdout and stderr go to a real FILE, whose
// fd exec hands to the child directly — no pipe, no copier goroutine, nothing for
// a survivor to hold open. Wait returns the moment the SCRIPT exits, the context
// still kills the script if it hangs (verified: a hanging launch_cmd returns at
// the deadline with no WaitDelay at all), and a tunnel that outlives it keeps
// writing to a file nobody is reading. We stop listening; we kill nothing.
//
// Reaping a FAILED launch's sandbox is a separate act with a real criterion, and
// it is delete_cmd's job, not a side effect of how we captured output: see reap.
//
// The two streams go to two SEPARATE files. That is not a detail: docs/remote-hooks.md
// has always said "only launch_cmd's JSON on stdout matters" and "keep non-JSON
// output on stderr", but a single shared file threw that contract away before the
// parser ever saw it. A launch_cmd logging JSON to stderr could then win the
// endpoint (#2637). Two regular files keep every property the comment above is
// about — still no pipe, still nothing a surviving tunnel can hold open — while
// letting launch read the stream the docs actually promise.
// injected carries the operator's resolved remote_env pairs (#8236) into the
// script's environment — overlaid AFTER the policy filter so a file-sourced
// name (absent from the daemon's environment) still arrives, and an
// env-sourced one re-states itself identically. The values sit in the
// process's environment block: in argv they would be visible to `ps`, which
// is exactly the leak class this feature exists under. Every environment-
// contract hook receives them — launch_cmd, provision_cmd, and delete_cmd
// alike, because the provider credentials a launch authenticates with are
// the same ones its delete must authenticate with (Codex round-7 #8236:
// file-sourced tokens used to vanish on the reap path and leak the sandbox).
func runHookScriptWithResolvedEnvironment(timeout time.Duration, killGroupOnCancel bool, name, agent string, authSelectors, passthrough []string, injected []remoteenv.Var, args ...string) (hookScriptOutput, *exec.Cmd, error) {
	return runHookScriptUnder(context.Background(), timeout, killGroupOnCancel, name, agent, authSelectors, passthrough, injected, args...)
}

// runHookScriptUnder is runHookScriptWithResolvedEnvironment whose script also
// stops when parent does, for a caller that can be superseded before the bound.
func runHookScriptUnder(parent context.Context, timeout time.Duration, killGroupOnCancel bool, name, agent string, authSelectors, passthrough []string, injected []remoteenv.Var, args ...string) (hookScriptOutput, *exec.Cmd, error) {
	makeContext := hookScriptMakeContext
	if makeContext == nil {
		makeContext = func(timeout time.Duration) (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), timeout)
		}
	}
	ctx, cancel := makeContext(timeout)
	defer cancel()
	defer context.AfterFunc(parent, cancel)()

	// Regular files, not pipes: see the doc comment. Unlinked immediately on
	// return — a lingering writer keeps its fd valid and simply writes into an
	// unlinked inode that disappears when it exits.
	stdoutFile, stderrFile, cleanup, err := createHookOutputFiles()
	if err != nil {
		return hookScriptOutput{}, nil, err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, name, args...)
	filtered, err := sessionenv.FilterWithAuthSelectors(os.Environ(), agent, authSelectors, passthrough)
	if err != nil {
		return hookScriptOutput{}, nil, fmt.Errorf("resolving the hook environment policy failed: %w", err)
	}
	cmd.Env = remoteenv.Overlay(filtered, injected)
	cmd.Stdout = stdoutFile
	cmd.Stderr = stderrFile
	// Lead a process group so the whole script's tree can be torn down as a
	// unit — by quiesceLaunchGroup on launch-failure, killHookScriptGroup on
	// pause/resume-failure, or the group-aware Cancel below at the deadline.
	// Setting the group signals nothing by itself: a successful launch_cmd's
	// tunnel is never group-killed, because launch does not arm the group-aware
	// Cancel (killGroupOnCancel=false) — the default Cancel reaches only the
	// leader, so a survivor in the group is immune.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The group-aware Cancel SIGKILLs the WHOLE group at the deadline, not just
	// the leader os/exec's default Cancel (Process.Kill) reaches — a hook killed
	// at its deadline (delete_cmd under hookDeleteTimeout being the case this
	// exists for) leaves its forked descendants — curl, terraform, a provider CLI
	// — surviving in the group forever, and the no-latch reap loop re-spawns
	// delete_cmd on each retry and stacks a fresh set on the last. This mirrors
	// quiesceLaunchGroup (launch-failure) and killHookScriptGroup (pause/resume)
	// at the deadline.
	//
	// Only hooks whose descendants must NEVER survive the deadline arm this.
	// launch_cmd does not: a successful launch_cmd backgrounds a tunnel that is
	// the endpoint's transport, and a deadline that fires in the same instant the
	// script exits (watchCtx's ctx.Done() arm racing Wait) would group-kill the
	// tunnel before the exit-zero guard below could clear the error — launch()
	// would accept an endpoint whose transport was already dead. The default
	// Cancel (Process.Kill, leader-only) leaves group descendants alone, so
	// launch_cmd stays on it (#8491 review).
	//
	// ESRCH means the group is already empty — a clean exit raced with the
	// deadline (the #4411 splice the guard below handles) or a concurrent
	// quiesce got there first. os.Process.Kill surfaces that as os.ErrProcessDone,
	// which watchCtx treats as "already finished; don't inject a spurious error"
	// (a wrapped ESRCH would defeat the guard and a clean exit-at-deadline would
	// report failure). Mirror it exactly so this Cancel survives every arm of the
	// same race the default does. Safe because the group is FRESH — the script led
	// it this attempt, and a member (alive, or the zombie Wait has not reaped)
	// pins the id against recycling; the stale-pgid concern that keeps
	// quiesceLaunchGroup off the kill/archive paths does not reach here.
	if killGroupOnCancel {
		cmd.Cancel = func() error {
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
				if errors.Is(err, syscall.ESRCH) {
					return os.ErrProcessDone
				}
				return err
			}
			return nil
		}
		cmd.WaitDelay = hookScriptWaitDelay
	}
	if hookScriptBeforeStart != nil {
		hookScriptBeforeStart(cmd)
	}
	// Start and Wait stay separate only so the afterStart seam can sit between
	// them — cmd.Run() is exactly this pair with no seam.
	runErr := cmd.Start()
	if runErr == nil {
		if hookScriptAfterStart != nil {
			hookScriptAfterStart(cmd, cancel)
		}
		runErr = cmd.Wait()
	}
	// A process that exited 0 exited 0, whatever the context did afterwards.
	// os/exec's watchCtx can splice ctx.Err() over a nil exit-0 result when the
	// deadline fires in the same instant the script exits on its own — the
	// <-ctx.Done() arm runs Cancel (Process.Kill answers nil on a zombie),
	// records watch.err, and Wait returns it in place of the nil result
	// (#4411 — the same splice #4284 fixed for the archive hook). Each clause
	// of the guard is load-bearing: runErr must BE the context error, so an
	// unrelated non-nil error beside a clean exit still surfaces; and
	// Exited()+ExitCode()==0 is the kernel's proof the script terminated on its
	// own terms — a SIGKILL'd script reports "signal: killed" with Exited()
	// false and still takes the timeout wrap below. A real nonzero *ExitError
	// does NOT take it: the script answered, so the wrap is gated on
	// !Exited() below and the failure surfaces as itself (#4411 review).
	if runErr != nil && cmd.ProcessState != nil && cmd.ProcessState.Exited() &&
		cmd.ProcessState.ExitCode() == 0 &&
		(errors.Is(runErr, context.DeadlineExceeded) || errors.Is(runErr, context.Canceled)) {
		runErr = nil
	}
	// The context deadline killing a STILL-RUNNING script is a timeout:
	// whatever it was doing to the remote workspace is UNKNOWN. exec surfaces
	// this as a bare "signal: killed" that does NOT wrap context.DeadlineExceeded,
	// so wrap it here — that is the only place the ctx is in scope — letting
	// callers (reap in particular) tell a timeout from a script that answered,
	// and retain the record instead of trusting a success that never happened
	// (#2529). ProcessState gates the wrap: a script that reached its own exit
	// ANSWERED, deadline or no — a clean exit was cleared above, and a nonzero
	// one is a real failure to report, not an unproven timeout (#4411: an
	// exit-23 wrapped here would route a clean answered reap into
	// ErrWorkspaceStateUnknown, retaining the record and re-running delete_cmd).
	if runErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) &&
		(cmd.ProcessState == nil || !cmd.ProcessState.Exited()) {
		runErr = fmt.Errorf("%w: %w", context.DeadlineExceeded, runErr)
	}

	stdout, readErr := os.ReadFile(stdoutFile.Name())
	if readErr != nil && runErr == nil {
		return hookScriptOutput{}, cmd, fmt.Errorf("reading the hook output failed: %w", readErr)
	}
	stderr, readErr := os.ReadFile(stderrFile.Name())
	if readErr != nil && runErr == nil {
		return hookScriptOutput{}, cmd, fmt.Errorf("reading the hook output failed: %w", readErr)
	}
	// The streams stay raw — Stdout is protocol data for the endpoint parse.
	// The injected set rides the struct so every DIAGNOSTIC copy
	// (CombinedDiagnostic, DiagnosticSlice) scrubs exactly those values
	// (#8236, Codex review).
	return hookScriptOutput{Stdout: stdout, Stderr: stderr, injected: injected}, cmd, runErr
}

func createHookOutputFiles() (*os.File, *os.File, func(), error) {
	stdoutFile, err := os.CreateTemp("", "af-hook-stdout-*")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("creating the hook output file failed: %w", err)
	}
	stderrFile, err := os.CreateTemp("", "af-hook-stderr-*")
	if err != nil {
		_ = stdoutFile.Close()
		_ = os.Remove(stdoutFile.Name())
		return nil, nil, nil, fmt.Errorf("creating the hook output file failed: %w", err)
	}
	return stdoutFile, stderrFile, func() {
		_ = stdoutFile.Close()
		_ = os.Remove(stdoutFile.Name())
		_ = stderrFile.Close()
		_ = os.Remove(stderrFile.Name())
	}, nil
}
