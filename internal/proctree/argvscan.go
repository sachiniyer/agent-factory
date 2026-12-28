package proctree

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"syscall"
	"time"
)

// ErrNoArgv reports that a process has no argument vector to classify RIGHT
// NOW. This is the one definition of an "unknown argv" in this package
// (#7238, #7239); every caller below points here.
//
// # What an empty read can be
//
//   - A kernel thread, which never has an argv. That is POSITIVE, but only by
//     the kernel's own flag (Process.KernelThread), never by the empty read.
//   - A live process mid-execve. Linux installs the new address space, and
//     closes the caller's CLOEXEC status pipe, before it lays out the new argv.
//     Measured straight after Go's cmd.Start returned: empty 1196 times in 2000.
//     The window is brief.
//   - A process mid-exit. exit_mm clears task->mm before the address space is
//     torn down, so a single-threaded process reads present, state R, same
//     start stamp and argv-less for the whole teardown: 114 ms at 1 GiB and
//     212 ms at 2 GiB, measured on the devbox. A multi-threaded process usually
//     does not show this on /proc/<tgid>. Its leader reads Z at once, and
//     another thread does the teardown. But whichever thread drops the last mm
//     reference does it, and sometimes that is the leader: 2 of 30 trials, for
//     67 ms at 1 GiB and 204 ms at 2 GiB (#7242 review).
//   - A process that blanked its own argv, or was exec'd with none. This one
//     persists.
//
// It is not a refusal: there is nothing to match, as opposed to something we
// were not allowed to look at. But apart from the kernel-thread flag, it is
// not proof that the process has no identity. It is UNKNOWN.
//
// # What each caller does with unknown, and why they differ
//
//   - TmuxIdentityOf (the reaper and the occupancy gate) reads once and
//     answers TmuxUnknown. Unknown is already each caller's safe answer: the
//     reaper spares the process, and the gate counts it in a retryable refusal.
//     Settling would only trade latency on a teardown path for fewer of those.
//     It does not consult the kernel-thread flag, because a kernel thread's
//     cwd is never inside a worktree, so its answer never reaches a decision.
//   - ProcessesMatchingArgv (the hook-launcher oracle) settles it like a
//     refusal, re-reading while the same instance stays present, because there
//     unknown blocks a lifecycle flow. That settle is short (about 20 ms) and
//     covers an exec, not an exit.
//   - Its callers in internal/systemdunit then decide. StopHookScopes waits out
//     an unknown within its 15 s settle budget, which covers an exit, and
//     RunningHookPrefixes, a fail-open reader, degrades to its units-only answer.
var ErrNoArgv = errors.New("proctree: process has no argv")

// scanSnapshot, scanArgv and scanUID are the reads ProcessesMatchingArgv makes,
// indirected so a test can reproduce the failures that matter and cannot
// otherwise be staged on a live /proc: a process table that cannot be READ, an
// argv the kernel refuses, and the ownership that decides whether that refusal
// is about us. A scan that got any of them wrong would be indistinguishable from
// a healthy one — the hidepid=1 case in particular looks perfectly fine on every
// machine that is not mounted that way.
var (
	scanSnapshot = Snapshot
	scanArgv     = readArgv
	scanUID      = readUID
	scanIdentity = SameIdentity
)

// ArgvScanScope, when set, limits ProcessesMatchingArgv to the processes it
// accepts. Production never sets it, and the scan covers every process. It is
// for tests in other packages that assert what the scan reports about their OWN
// processes. On a shared CI runner, another package's process caught mid-exec
// or mid-exit has no readable argv and is reported as unknown, in place of the
// fixture's (#8924). Set it before the first scan and leave it unchanged.
var ArgvScanScope func(Process) bool

// ArgvUnreadableError reports the one process whose argv could not be read and
// therefore failed a whole scan. The PID is carried rather than only formatted
// into the message so a caller — or a test asserting WHICH refusals are allowed
// to fail a scan — can ask about that process instead of parsing prose.
type ArgvUnreadableError struct {
	PID int
	Err error
	// OwnedByUs distinguishes the two ways a refusal reaches here, because they
	// are different situations and a reader cannot tell them apart from the
	// errno: true means the process positively runs under our uid and could be
	// something we spawned, false means its ownership could not be read at all
	// while the process was still present.
	OwnedByUs bool
}

func (e *ArgvUnreadableError) Error() string {
	whose := "and its owner could not be read either, so it cannot be ruled out as ours"
	if e.OwnedByUs {
		whose = "which runs as this user and so could be a process we spawned"
	}
	return fmt.Sprintf("cannot read the argv of pid %d, %s: %v", e.PID, whose, e.Err)
}

func (e *ArgvUnreadableError) Unwrap() error { return e.Err }

// ProcessArgv pairs a matched process with the argv it matched ON, so a caller
// can act on the arguments it recognised without a second read — which would
// race the very exec this is used to catch.
type ProcessArgv struct {
	Process Process
	Argv    []string
}

// isGone reports whether an error is a process saying it is not there any more,
// as opposed to a read that failed. ErrProcessExited is the answer both process
// oracles give for a corpse; a missing /proc entry and ESRCH are how Linux says
// the same thing when the entry is already unlinked.
func isGone(err error) bool {
	return errors.Is(err, ErrProcessExited) ||
		errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, syscall.ESRCH)
}

// ProcessesMatchingArgv returns every process in the live process table whose
// argument vector satisfies match, sorted by PID.
//
// It exists for identities that live in a command line and nowhere else. The
// motivating one is a `systemd-run` that has execve'd but has not yet had its
// StartTransientUnit call answered (#3667): for that interval the scope it is
// about to create does not exist, so the unit it names in its own argv is the
// only handle anything has on it — and its parent may already be gone, which
// rules out ancestry as an oracle.
//
// # Three answers, not two
//
// A process table that cannot be read is an ERROR, never an empty slice: the
// callers of this are deciding whether a tree is safe to modify, and "I could
// not look" must not arrive as "nothing is there" (#2874). The same rule governs
// each individual argv read, with two exceptions that are facts rather than
// guesses: a process that has EXITED between the snapshot and its argv read,
// and a KERNEL THREAD (the kernel's own PF_KTHREAD flag), which never has an
// argv. Both are skipped, because "it is gone" and "it can never match" are both
// answers. Anything else — a refusal, a malformed read — fails the whole scan.
//
// # An empty argv is not an answer on its own
//
// ErrNoArgv from any OTHER process is not "nothing to classify" (#7239). A live
// process in the middle of execve reads exactly that way: Linux installs the new
// address space before it lays out the new argv, so /proc/<pid>/cmdline is
// empty for that window. That window opens at a launcher's own execve, the
// moment this oracle exists for, so skipping it would report "no launcher"
// about one that is starting. It is handled like a refusal instead: subject to
// the ownership scope below, re-read while the same process stays present, and
// used once an argv appears, skipped once the process is gone, and reported as
// an *ArgvUnreadableError if it is present and argv-less throughout. That settle
// covers an exec. It does not outlast an EXIT, which reads the same way for the
// whole address-space teardown (see ErrNoArgv), so a caller that must not
// refuse over an ordinary exit waits the unknown out itself, as StopHookScopes
// does.
//
// # Whose refusal counts
//
// That refusal rule is scoped by OWNERSHIP, and the scoping is not a softening
// of it. A process owned by another uid cannot be a child this process spawned,
// so being refused its argv says nothing about anything we are looking for —
// while failing the scan on it would be catastrophic on the machines where it
// happens. A procfs mounted hidepid=1 refuses every OTHER user's
// /proc/<pid>/cmdline, so an unscoped rule would fail on the first foreign pid
// and make every caller refuse, permanently, on every retry, on a shared box
// that may hold no launcher at all. A guard whose failure mode is permanent is
// worse than the hazard it prevents.
//
// Darwin has the same shape with different spelling and needs no special mount:
// XNU answers kern.procargs2 for another user's process with EINVAL — not
// EPERM — so there this is the ordinary case rather than the exotic one. That is
// why the rule is written against OWNERSHIP and not against a list of errno
// values, which differ by platform and by kernel version.
//
// A refusal on a process running as US still fails the scan: that one could be
// the thing we are looking for. So does one whose owner cannot be read at all —
// "I could not tell whether it is ours" is a third answer, and it is not the
// negative.
//
// Before either of those becomes a failure, though, a second oracle is asked
// whether the snapshotted process is still THERE. Darwin needs it:
// kern.procargs2 answers EINVAL for a departed process exactly as it does for a
// foreign one, and kern.proc.pid then has no ownership to report either, so a
// process that merely exited mid-scan looks identical to one we are being
// refused. Its absence is a fact, and it is read as one rather than inferred
// from an errno — a process still present stays a failure (#3693).
//
// That question is asked about the process INSTANCE, not the number: a PID that
// has been recycled onto something else answers "gone" for the one we were
// refused, which is the truth about it (#3695 review).
//
// # Platforms
//
// On an ordinary Linux mount /proc/<pid>/cmdline is world-readable, so the only
// routine per-pid failure is the process exiting mid-scan and this returns a
// complete answer. Under hidepid=1, and on darwin — where XNU withholds
// KERN_PROCARGS2 from foreign uids as a matter of course — the answer is
// complete for everything this process could own and silent about the rest,
// which is the most that can honestly be said there.
//
// What remains reportable on both is a refusal about a process that COULD be
// ours: a same-uid target that darwin's code-signing restrictions cover, or one
// whose ownership could not be read. Those come back as *ArgvUnreadableError,
// and a caller must handle it rather than read a truncated list as complete.
//
// # An unknown never discards a match
//
// On *ArgvUnreadableError the returned slice is STILL every process this scan
// positively matched (#7242 review R2-1). An unknown about one process says the
// list may be incomplete. It says nothing about the matches found beside it, so
// it never erases them. A caller that has to act on "nothing matched" holds on
// the error. A caller that degrades on it uses the matches it has. The error
// names the lowest unclassifiable pid, so the report is stable across scans.
func ProcessesMatchingArgv(match func(argv []string) bool) ([]ProcessArgv, error) {
	if match == nil {
		return nil, errors.New("proctree: ProcessesMatchingArgv needs a match function")
	}
	snap, err := scanSnapshot()
	if err != nil {
		return nil, fmt.Errorf("cannot read the process table: %w", err)
	}
	var matched []ProcessArgv
	var unknown *ArgvUnreadableError
	for pid, process := range snap {
		if ArgvScanScope != nil && !ArgvScanScope(process) {
			continue
		}
		argv, err := scanArgv(pid)
		switch {
		case err == nil:
		case isGone(err):
			// Gone. Skipping can only omit a process that no longer exists; it
			// can never invent one.
			continue
		case errors.Is(err, ErrNoArgv) && process.KernelThread:
			// A kernel thread, by the kernel's own flag, which never has an argv
			// and so can never match. The flag is the evidence, not the empty
			// read: a live process mid-execve reads empty too (#7239), and it
			// falls through to be settled below.
			continue
		default:
			// Not ours, so its refusal (or its empty argv) is not evidence about
			// us. Ownership is read from /proc/<pid> itself, which hidepid=1
			// still discloses — it restricts the directory's CONTENTS, not who
			// owns it.
			uid, known := scanUID(pid)
			if known && uid != os.Getuid() {
				continue
			}
			// Ownership did not settle it. A refusal is only reportable for a
			// process that is provably still present, and a single read plus a
			// single liveness check cannot prove that (#6217): see settleRefusal.
			settled, outcome, refusal := settleRefusal(process, err)
			switch outcome {
			case refusalRecovered:
				argv = settled
			case refusalGone:
				continue
			default:
				// Keep scanning: the next process may be the match a caller is
				// looking for, and this unknown must not hide it.
				if unknown == nil || pid < unknown.PID {
					unknown = &ArgvUnreadableError{PID: pid, Err: refusal, OwnedByUs: known}
				}
				continue
			}
		}
		if match(argv) {
			matched = append(matched, ProcessArgv{Process: process, Argv: argv})
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].Process.PID < matched[j].Process.PID })
	if unknown != nil {
		return matched, unknown
	}
	return matched, nil
}

// refusalReads is how many times a refused argv is read before it is believed,
// and scanRefusalPause the gap between reads. A process on its way out answers
// kern.procargs2 with EINVAL — the foreign-process errno — from the moment its
// address space is torn down until the kernel marks it a zombie and then reaps
// it, and during that window the liveness oracle still calls it present. One
// read followed by one liveness check therefore reports a process that merely
// exited mid-scan as a refusal (#6217, after #3693). A process that is really
// restricted refuses every read for as long as it lives, so refusing repeatedly
// with the process present before, between and after the reads is the evidence
// that cannot be produced by an exit: a departing process stops being present
// within the window, and a read that begins to work is simply used.
const refusalReads = 3

var scanRefusalPause = 10 * time.Millisecond

type refusalOutcome int

const (
	// refusalStands: refused on every read, present throughout.
	refusalStands refusalOutcome = iota
	// refusalGone: the process exited (or its pid was recycled) while the
	// refusal was being settled. Skipped, like any exit mid-scan.
	refusalGone
	// refusalRecovered: a re-read succeeded; the argv is the second answer.
	refusalRecovered
)

// settleRefusal decides what a refused argv read means. first is the refusal
// the scan already has, or ErrNoArgv from a process that is not a kernel
// thread. Every read is bracketed by a presence check (scanIdentity, which
// treats a zombie, a reaped process and a recycled pid as departed), so a
// refusal stands only when the same process instance was present before the
// first re-read, between all reads and after the last one. An identity that
// cannot be revalidated counts as present: unknown never licenses a skip.
//
// A re-read that finds no argv is NOT a departure (#7239). An exiting process
// does read that way once its address space is gone, but so does one still
// mid-execve, and only the presence check can tell them apart. So an empty
// re-read keeps settling, and the process is skipped only once it is gone.
func settleRefusal(process Process, first error) ([]string, refusalOutcome, error) {
	gone := func() bool {
		same, err := scanIdentity(process)
		return err == nil && !same
	}
	last := first
	for read := 1; read < refusalReads; read++ {
		if gone() {
			return nil, refusalGone, nil
		}
		time.Sleep(scanRefusalPause)
		argv, err := scanArgv(process.PID)
		switch {
		case err == nil:
			return argv, refusalRecovered, nil
		case isGone(err):
			return nil, refusalGone, nil
		}
		last = err
	}
	if gone() {
		return nil, refusalGone, nil
	}
	return nil, refusalStands, last
}
