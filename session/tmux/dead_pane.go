package tmux

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/shellquote"
	"github.com/sachiniyer/agent-factory/log"
)

// Held dead panes (#4479, #4506 review). A process tab runs under
// remain-on-exit, so when its command finishes tmux keeps the pane, and keeps
// reporting its pane_pid. Measured on tmux 3.4:
//
//	command                                   pane_dead  status  signal  time  pane_pid
//	sh -c 'exit 7'                            1          7               set   absent from the process table
//	sh -c 'kill -9 $$'                        1                  9       set   absent
//	root closes its tty, keeps running        1                                alive, child of the tmux server
//	sh -c 'bg-child & exit 3'                 1          3               set   absent; the child keeps the root's SID
//
// So pane_dead alone does not prove the command exited: tmux marks a pane dead
// when its terminal closes, and reports a status, a signal or a death time only
// after it has reaped the root. Every reader below keys on that second fact.
//
// The "root closes its tty, keeps running" row was measured on tmux 3.4 and no
// longer holds on ≥3.7: tmux 3.7 gated pane_dead on PANE_STATUSREADY (5865001e,
// set only in the SIGCHLD reap), so a pane whose pty EOF'd but whose root has
// not exited — and so was never reaped — reports pane_dead=0; tmux 3.8
// additionally gates pane_pid on a non-closed fd (e03a937c), so it also reports
// pane_pid empty. That live row is the "closed its tty, keeps running" shape
// parsePaneRow's live-stamp arm exists to read (see paneRow.go).
//
// Once tmux has reaped the root, the kernel may hand its pid to an unrelated
// process. That is why a reaped pane's pid is never waited on or signalled. Its
// kernel session is still usable, though: a pid stays reserved while any process
// still has it as a session id, so while the pid is not a live process, every
// process whose SID equals it was started inside that pane.

// errDeadPaneOwnershipAmbiguous marks the refusal a held dead pane's live pid
// gets when neither the marker nor the row can prove the pid is still this
// session's own pane root (#7988): the answering server cannot report the
// death fields that would prove tmux still holds it (tmux <3.3, or a reply
// that cannot name its server), and the pid carries no AF_SESSION marker. It
// is a sentinel because the ownership decision must OUTLIVE the attempt that
// found it: every kill-session path — close, the verified-incarnation reap,
// the failed-start cleanup — refuses to run on this signal, exactly the rule
// CleanupSessions already follows for an incompletely captured session. The
// row and the session stay, so the next teardown attempt re-decides the same
// evidence instead of dropping the record over a live process, and a
// non-waiting Close() keeps the refusal in its returned error rather than
// discarding it with the other capture failures.
var errDeadPaneOwnershipAmbiguous = errors.New("a dead pane's live pid cannot be proven to be the session's own pane root")

// deadPaneProcesses resolves one held dead pane for the process capture.
//
// asLive is true when the pid should be handled exactly like a live pane root:
// tmux has not reaped it, so it is still the pane's process. procs are the
// processes that outlived a root that is gone. A nil procs with asLive false
// means nothing of this pane can still be running. An error means the pane's
// process set could not be established, and the capture reports it as such.
//
// prove is the capture's lazy server-identity corroboration (#8032): every
// verdict that reads "the pid is not the named server's child" as a
// determinate reuse or foreign process requires the named server proven the
// same live instance first — tied to the snapshot's own record of that pid
// by StartID, so a pid reissued to a new server cannot stand in for the
// instance that produced the row — because a server that died without
// reaping orphans its still-running pane root to init, which reads
// identically.
func deadPaneProcesses(snap map[int]proctree.Process, sanitizedName string, row paneRow, prove deadPaneServerProof) (procs []proctree.Process, asLive bool, err error) {
	_, present := snap[row.pid]
	switch {
	case present && row.reaped:
		// Reaped, and the pid is live again: the kernel reused it. A process of
		// this pane would still hold the pid as its session id, which would have
		// kept it from being reused, so nothing of the pane survives.
		log.InfoLog.Printf("tmux session %s: dead pane pid %d now names another process; not capturing it",
			sanitizedName, row.pid)
		return nil, false, nil
	case present:
		// Not reaped. Where the answering server reports the death fields
		// (tmux ≥3.3 — row.deathFields, read off the same row), an unreaped
		// row PROVES tmux still holds the pid as this pane's child: the kernel
		// cannot have reissued it, so the live pid is still this pane's root
		// and needs no marker. Where the row cannot prove that (tmux older
		// than 3.3 never reports a signal death, so an unreaped row there
		// cannot tell "root still running" from "reaped and reused", and a
		// reply that cannot name its server reads the same way), the live pid
		// may instead be a reuse — including the unmarked pane root of another
		// session on the same server, which the live-root checks in reap.go
		// cannot tell from this session's own pane root (both are direct
		// children of a tmux server). The fail-closed direction the sibling
		// row.reaped arm already takes applies to that second kind: a launch
		// marker naming THIS session is the only positive proof the live pid
		// could still be ours — and even it must be re-proven against the
		// launch identity, because the name alone is reusable by a
		// same-titled session from another AF home (#8007). A marker naming
		// ANOTHER session is a determinate
		// foreign process — the pane is not captured and the teardown
		// proceeds with an empty capture. One more shape is determinate
		// before the marker ever matters: an unreaped pane root stays a
		// DIRECT CHILD of its tmux server until tmux reaps it — but only
		// while that server still runs. A server that dies without
		// reaping orphans its still-running pane root to init, which
		// reads identically to a kernel reissue (#8032). So a live pid
		// the snapshot shows is not such a child is a determinate reuse
		// — the same empty capture the reaped arm returns, never the
		// ambiguity sentinel (#8010) — only when the server the row names
		// is corroborated as the same live instance: its socket bound to
		// the pid, and the resolve's StartID matching the snapshot's own
		// record of that pid — the instance fields a pid reissued to a
		// new server cannot fake (#8040).
		// Anything less — no server named, a server gone, an instance the
		// resolve cannot prove — is the ambiguous refusal, never the
		// empty capture. An ABSENT or unreadable marker
		// on a pid that IS still a tmux child is ambiguous — a pre-marker
		// session, a root that exec'd under env -i, a setuid root, or a
		// transient env-read failure all leave this session's own pane
		// root unmarked — so unlike a mismatched marker it surfaces as a
		// capture error carrying errDeadPaneOwnershipAmbiguous:
		// kill-session then does not run at all (close, the verified-
		// incarnation reap, and the failed-start cleanup all refuse on that
		// signal — the rule CleanupSessions already follows), so the row and
		// the session outlive the attempt and every retry re-decides the same
		// evidence while that process lives. The markerless-occupant backstop
		// — the vanished-session marker scan in closeAndWaitForPaneExit — is
		// the retry's check for a session that disappears anyway; it does not
		// engage on this call.
		marker, status := proctree.LookupEnv(row.pid, EnvMarkerSession)
		switch {
		case status == proctree.EnvFound && marker == sanitizedName:
			if row.deathFields {
				// The answering server reports the death fields (tmux
				// ≥3.3), so an unreaped row already proves tmux still
				// holds the pid as THIS pane's child — reuse is
				// impossible, so the pid IS this pane's root whatever
				// its environment says, and the launch identity is not
				// needed (#8008). The proof below gates only the rows
				// that cannot prove the hold.
				return nil, true, nil
			}
			// The name marker alone does not make the pid this pane's
			// root: it carries only the reusable session name, so a pid
			// reused by a same-titled session from ANOTHER AF home — on
			// another tmux server — matches it too (#8007). Its launch
			// identity must prove it is this launch's own root.
			own, err := deadPaneOwnRootProof(snap, sanitizedName, row, prove)
			return nil, own, err
		case status == proctree.EnvFound:
			log.InfoLog.Printf("tmux session %s: dead pane pid %d belongs to session %s; not capturing it",
				sanitizedName, row.pid, marker)
			return nil, false, nil
		case row.deathFields:
			// tmux still holds the pid: it is this pane's root, no reuse
			// possible, so no marker is needed to accept it.
			return nil, true, nil
		case !paneRootStillServerChild(snap, row) && deadPaneServerStillSameInstance(snap, prove, row):
			// An unreaped pane root stays a direct child of its tmux
			// server until tmux reaps it — while that server still runs.
			// Under a corroborated live server a live pid that is not
			// such a child is a determinate reuse — the same empty
			// capture the reaped arm returns, never the ambiguity
			// sentinel (#8010's speed-up, kept where it is sound).
			log.InfoLog.Printf("tmux session %s: dead pane pid %d is no longer a tmux server's child; not capturing it",
				sanitizedName, row.pid)
			return nil, false, nil
		case !paneRootStillServerChild(snap, row):
			// Not a server child, and the server the row names cannot be
			// corroborated as the same live instance — gone, reissued,
			// unprovable, or never named at all. A server that dies
			// without reaping orphans its still-running pane root to
			// init, which reads identically to a kernel reissue (#8032),
			// so the empty capture is not determinate: the row is kept
			// and kill-session does not run.
			log.InfoLog.Printf("tmux session %s: dead pane pid %d is not a tmux server's child and its named server cannot be corroborated; keeping the session",
				sanitizedName, row.pid)
			return nil, false, deadPaneUnprovenServerRefusal(sanitizedName, row)
		default:
			log.InfoLog.Printf("tmux session %s: dead pane pid %d does not carry this session's marker; not capturing it",
				sanitizedName, row.pid)
			return nil, false, fmt.Errorf("tmux session %s: dead pane pid %d carries no %s marker, so af cannot tell whether it belongs to this session — the workspace is left intact and the session was not killed, so the ownership decision survives for the retry; if pid %d does belong to this session, stop it, then re-run `af sessions kill`: %w",
				sanitizedName, row.pid, EnvMarkerSession, row.pid, errDeadPaneOwnershipAmbiguous)
		}
	}
	members := proctree.SessionMembers(snap, row.pid)
	if len(members) == 0 || pidGone(row.pid) {
		return members, false, nil
	}
	// The snapshot did not list the pid, but something holds it now.
	_, lookupErr := proctree.Lookup(row.pid)
	switch {
	case errors.Is(lookupErr, proctree.ErrProcessExited) && !row.reaped:
		// The snapshot leaves out zombies. tmux has not collected the root yet,
		// so the zombie is the root, and it still reserves the pid.
		return members, false, nil
	case lookupErr == nil || errors.Is(lookupErr, proctree.ErrProcessExited):
		// The pid was reused after the snapshot, so the pane's own session
		// members were already gone by then. The captured set can only hold
		// exited processes or the new owner's session, and neither is ours.
		log.InfoLog.Printf("tmux session %s: dead pane pid %d was reused during capture; not capturing its session",
			sanitizedName, row.pid)
		return nil, false, nil
	case pidGone(row.pid):
		return members, false, nil
	default:
		return nil, false, fmt.Errorf("cannot tell whether dead pane pid %d was reused: %w", row.pid, lookupErr)
	}
}

// paneRootStillServerChild reports whether the live pid could still be the
// held pane's root: an unreaped pane root stays a direct child of its tmux
// server until tmux reaps it, so the snapshot's parent link decides. Where
// the row names its server (row.server.PID, the #{pid} the answering server
// evaluated) the parent must be that pid. Where it cannot, the parent must
// still read as A tmux server — the same identification the live-root check
// in reap.go makes — because a pane root's parent is never anything else,
// and a parent the snapshot cannot show at all cannot be a live server.
// Reading the pid as not-such-a-child is what makes the reuse determinate
// (#8010): a kernel reissue under a non-tmux parent (or under a DIFFERENT
// tmux server, which a session-row server pin already rules out) can never
// have been this pane's still-held root.
func paneRootStillServerChild(snap map[int]proctree.Process, row paneRow) bool {
	ppid := snap[row.pid].PPID
	if row.server.PID > 0 {
		return ppid == row.server.PID
	}
	parent, ok := snap[ppid]
	return ok && strings.HasPrefix(parent.Comm, "tmux")
}

// deadPaneUnprovenServerRefusal is the ambiguous refusal a not-a-server-child
// verdict fails closed to when the row's named server cannot be corroborated
// as the same live instance: an unreaped pane root that outlived its server
// orphans to init and reads identically to a kernel reissue (#8032). Every
// refusal names the session, the suspect pid, and the operator's way out.
// It does NOT promise the retry re-decides: once the server is gone the row
// is gone, and the vanished-session sweep seeds candidates only from the
// marker scan, so an UNMARKED pid — this arm's shape — is invisible to a
// later attempt (#8032 stays open on that shape). Stopping the pid is the
// way out that holds either way.
func deadPaneUnprovenServerRefusal(sanitizedName string, row paneRow) error {
	link := fmt.Sprintf("the tmux server %d its row names cannot be proven still alive as the same instance", row.server.PID)
	if row.server.PID <= 0 {
		link = "its row names no answering tmux server to corroborate"
	}
	return fmt.Errorf("tmux session %s: dead pane pid %d carries no %s marker and is not a tmux server's child, but %s — a server that dies without reaping orphans its still-running pane root to init, which reads identically — so af cannot tell whether the pid belongs to this session; the workspace is left intact and the session was not killed. If pid %d does belong to this session, stop it, then re-run `af sessions kill` — an unmarked pid cannot be re-decided by a later attempt once its server is gone: %w",
		sanitizedName, row.pid, EnvMarkerSession, link, row.pid, errDeadPaneOwnershipAmbiguous)
}

// pidGone reports whether no process has this pid. EPERM means one does.
func pidGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

// paneRootGone is pidGone as readPaneExit asks it, a variable so a test can decide
// what happens between the probe's format read and this check.
var paneRootGone = pidGone

// paneRowHasNoPane recognizes the reply a missing session produces on this
// multi-field format: every pane-sourced field empty. Field 1 — pane_dead —
// is the discriminator because it is a boolean tmux always answers for a real
// pane, while on an empty target it stays empty; the non-empty fields in the
// missing-session reply are only the command-equality digit, which is "1"
// even there (empty == empty), and the server-global trailing fields that
// answer without a session. Measured on tmux 3.8: `||||||1||3.8`. A bare
// pane_pid reply has no separator at all and is not this shape.
func paneRowHasNoPane(trimmed string) bool {
	parts := strings.Split(trimmed, paneFieldSeparator)
	return len(parts) > 1 && strings.TrimSpace(parts[1]) == ""
}

// panePID reads the session's pane pid and whether that pane is held dead. It
// must run before kill-session, because afterwards there is nothing to ask.
//
// A stamped dead pane whose freshness inputs all match but whose deaths gap
// is 0 is re-read until the pane-died hook lands — tmux reports pane_dead
// before the queued hook increments the counter (#5335), so a gap of 0 is a
// hook still running, never a stale stamp. The re-read is bounded by
// paneDeathsWait, and each read inside it by what is left of that wait, so a
// hook that never runs converts back into the same bounded refusal a stale
// stamp gets rather than holding the teardown.
//
// The wait also nudges the server, because pane-died fires when the exit
// status is collected, not when pane_dead is marked: on an Ubuntu-class
// tmux the root's own SIGCHLD can be lost in utempter's SIG_DFL window
// (#4682), which leaves pane_dead set forever with no collection and no
// hook — measured ~1/4 of held deaths on a loaded 3.4. On a server that
// merely queued the hook the nudge is a harmless trivial job.
func (t *TmuxSession) panePID() (paneRow, error) {
	row, err := t.readPaneRow(tmuxCommandTimeout)
	deadline := time.Now().Add(paneDeathsWait)
	pause := 5 * time.Millisecond
	nudges := 0
	for errors.Is(err, errPaneStampPending) {
		budget := time.Until(deadline)
		if budget <= 0 {
			break
		}
		if nudges < maxReapNudges {
			nudges++
			t.nudgeReap(budget)
		}
		time.Sleep(min(pause, budget))
		pause = min(2*pause, 50*time.Millisecond)
		if budget = time.Until(deadline); budget <= 0 {
			// The sleep consumed what was left of the wait: keep the
			// pending verdict — an expired read would swap it for
			// ErrTmuxTimeout and misreport a healthy server as wedged.
			break
		}
		row, err = t.readPaneRow(budget)
	}
	return row, err
}

// readPaneRow performs one panePID read within budget.
func (t *TmuxSession) readPaneRow(budget time.Duration) (paneRow, error) {
	// ExactTarget forces an exact session match, mirroring ExistsOrUnknown.
	// (The bare `=name` form returns an empty pane_pid for display-message —
	// the trailing `:` in ExactTarget is what makes the pid resolve. See #1006.)
	//
	// Bounded by tmuxCommandTimeout (#1917): this is the FIRST tmux command on
	// the kill teardown, so an unbounded stall here wedges the kill before
	// kill-session is even attempted.
	ctx, cancel := tmuxTimeoutContextWithin(budget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	output, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), paneRowFormat)
	if err != nil {
		if ctx.Err() != nil {
			return paneRow{}, fmt.Errorf("%w: display-message pane_pid after %s", ErrTmuxTimeout, min(budget, tmuxCommandTimeout))
		}
		// Diagnostic-only, deliberately: this is the half of
		// sessionGoneWithNoPaneObserved that gates a worktree deletion, and
		// display-message has no `no current target` gap to close. Measured on a
		// server holding no sessions, it answers exit 0 with EMPTY output — the
		// branch below — rather than the exit 1 that made has-session and
		// list-panes need tmuxProvedSessionAbsent (#3469).
		if missingTmuxSession(err, t.sanitizedName) {
			return paneRow{}, errPaneQueryFoundNoPane
		}
		return paneRow{}, fmt.Errorf("failed to query pane pid: %w", err)
	}
	trimmed := strings.TrimSpace(string(output))
	if trimmed == "" || paneRowHasNoPane(trimmed) {
		// tmux answered and named no pane. Measured: this is what a missing
		// session produces — exit 0, empty output — so it is the one pane-query
		// failure that is evidence of ABSENCE rather than of an unreadable answer.
		return paneRow{}, errPaneQueryFoundNoPane
	}
	row, err := parsePaneRow(trimmed)
	if err != nil {
		return paneRow{}, err
	}
	if row.pid <= 0 {
		return paneRow{}, fmt.Errorf("unexpected pane pid output %q", string(output))
	}
	// The pane query answered — stamp the server it answered from (#7469)
	// here, while the row is in hand: callers that return early because the
	// root is already gone or uninspectable would otherwise leave a stale
	// record standing, and a replacement server's own survivors would then
	// be judged foreign against the old identity (Codex on #7469). The
	// socket is no row field (R5): merge the corroborated single-value read
	// so the stamped record is complete, or stays incomplete — never wrong.
	// That read spends only what this row's budget has LEFT — it is part of
	// this bounded read, never a fresh deadline stacked after it (#7581
	// item 4); an exhausted budget leaves the record incomplete.
	row.server = corroboratedServerSocket(row.server, func() (int, string, error) {
		return readSocketPIDWithin(t, time.Until(deadline))
	})
	t.noteServerIdentity(row.server, time.Until(deadline))
	return row, nil
}

// PaneRootProcess resolves the pane root's process identity — the (PID,
// StartID) pair proctree treats as one process instance — so a launch can
// record what it started and a later reattach can prove whether the same
// process still stands behind the reused session name (#5066). A held dead
// pane, an unanswerable query, or an uninspectable pid each return an error:
// "cannot prove" must never masquerade as an identity.
func (t *TmuxSession) PaneRootProcess() (proctree.Process, error) {
	row, err := t.panePID()
	if err != nil {
		if errors.Is(err, errPaneQueryFoundNoPane) {
			// tmux ANSWERED — the session reports no pane, so no live
			// root. That is the same class as a held dead pane: answered,
			// no live root (#7491 item 4).
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepExited})
		} else {
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
		}
		return proctree.Process{}, err
	}
	if row.dead {
		// tmux answered that the pane's root already exited — answered,
		// no live root — not an unanswerable query (#7491 item 4).
		t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepExited})
		return proctree.Process{}, fmt.Errorf("tmux session %s: pane root is a held dead pane", t.sanitizedName)
	}
	proc, err := proctree.Lookup(row.pid)
	if err != nil {
		if proctreeErrIsGone(err) {
			// The pid tmux named is absent from the process table —
			// answered, no live root (#7491 item 4).
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepExited})
		} else {
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
		}
		return proctree.Process{}, fmt.Errorf("cannot inspect pane root pid %d: %w", row.pid, err)
	}
	// Stamp the resolved root as this session's membership evidence (#7435
	// item 5): every launch/reattach boundary resolves through here, so the
	// vanished-session sweep can admit only what the recorded root's kernel
	// session still leads — never an env-marker scan's unverifiable finds.
	t.reconcilePaneRootEvidence(paneRootAnswer{resolved: proc})
	return proc, nil
}

// PaneRootProcessMatches reports whether SOME pane of this session is rooted
// at the recorded (pid, start-time) identity — not only the active one, which
// is what panePID resolves: between launch and a daemon restart the user can
// split the window or focus a shell tab, moving the active-pane pointer while
// the launched agent keeps running in its own pane. The recorded pair names
// exactly one kernel process, so a session-wide scan cannot attribute it to a
// wrong pane (#5066 review). A reaped row carrying the pid means the kernel
// handed it elsewhere — no match. An unanswerable list or a vanished session
// returns an error: "cannot prove" must never masquerade as either verdict.
func (t *TmuxSession) PaneRootProcessMatches(pid int, startID uint64) (bool, error) {
	// A restore pass primes one server-wide listing (#6423): a session that is in
	// it answers from there, in place of its own list-panes.
	if snap := currentSnapshot(); snap != nil {
		if rows, ok := snap.paneRows(t.sanitizedName); ok {
			holds, err := paneRowsHoldRoot(rows, pid, startID)
			if err == nil && holds {
				// The same confirmed match the list-panes path stamps
				// below — the funnel takes the verdict, not the transport
				// (#7484 item 3). The socket corroboration comes from the
				// snapshot's own once-per-capture read, so the restore
				// batch spends zero subprocesses per session (Codex on
				// #7469).
				t.reconcilePaneRootEvidence(paneRootAnswer{
					resolved: proctree.Process{PID: pid, StartID: startID},
				})
				// The snapshot carries no caller deadline — the proof's
				// bound is the flat command timeout (#7581 item 4).
				t.noteServerIdentity(corroboratedServerSocket(
					serverFromPaneRows(rows), snap.serverSocketPID), tmuxCommandTimeout)
			}
			return holds, err
		}
	}
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	output, err := t.outputTmuxBounded(ctx, "list-panes", "-s", "-t", ExactTarget(t.sanitizedName), "-F", paneRowFormat)
	if err != nil {
		if ctx.Err() != nil {
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
			return false, fmt.Errorf("%w: list-panes for %s after %s", ErrTmuxTimeout, t.sanitizedName, tmuxCommandTimeout)
		}
		if missingTmuxSession(err, t.sanitizedName) {
			// tmux ANSWERED — this session is absent, so no live root
			// (#7491 item 4).
			t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepExited})
			return false, errPaneQueryFoundNoPane
		}
		t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
		return false, fmt.Errorf("failed to list session panes: %w", err)
	}
	if strings.TrimSpace(string(output)) == "" {
		t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepExited})
		return false, errPaneQueryFoundNoPane
	}
	holds, err := paneRowsHoldRoot(splitPaneRows(string(output)), pid, startID)
	if err != nil {
		t.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
	}
	if err == nil && holds {
		// A confirmed match re-proves the recorded root on THIS session —
		// the same kernel identity PaneRootProcess stamps, so a reattach
		// leaves the vanished-session sweep its evidence too (#7435 R2).
		t.reconcilePaneRootEvidence(paneRootAnswer{
			resolved: proctree.Process{PID: pid, StartID: startID},
		})
		// The socket corroboration spends what the list-panes ctx had LEFT
		// — part of this bounded read, never a fresh deadline after it
		// (#7581 item 4).
		deadline, _ := ctx.Deadline()
		t.noteServerIdentity(corroboratedServerSocket(
			serverFromPaneRows(splitPaneRows(string(output))),
			func() (int, string, error) {
				return readSocketPIDWithin(t, time.Until(deadline))
			}), time.Until(deadline))
	}
	return holds, err
}

// PaneQueryFoundNoPane reports whether err is a pane query that tmux ANSWERED
// with no pane at all — a session that no longer exists. Unlike every other
// pane-query failure it is an answer, not an unanswerable probe, so a caller
// settling "is the recorded process still here?" may treat it as "no" (#7123).
func PaneQueryFoundNoPane(err error) bool {
	return errors.Is(err, errPaneQueryFoundNoPane)
}

// paneRowsHoldRoot is PaneRootProcessMatches' verdict over a session's pane rows,
// whether they came from its own list-panes or from a primed SessionSnapshot.
func paneRowsHoldRoot(fields []string, pid int, startID uint64) (bool, error) {
	for _, field := range fields {
		row, err := parsePaneRow(field)
		if err != nil {
			return false, fmt.Errorf("%w (list-panes row %q)", err, field)
		}
		if row.pid != pid || row.reaped {
			continue
		}
		proc, err := proctree.Lookup(pid)
		if err != nil {
			return false, fmt.Errorf("cannot inspect pane root pid %d: %w", pid, err)
		}
		if proc.StartID == startID {
			return true, nil
		}
	}
	// No pane carries the recorded identity: the launched root was killed, its
	// pane closed, or the pid reused — not the recorded launch.
	return false, nil
}

// ProbePaneExit reports whether the command in the session's pane has finished,
// and, when it has, the exit status and death time tmux recorded. It is how a
// process tab's completion is observed rather than inferred from absence
// (#4479): remain-on-exit keeps the pane around precisely so this probe can
// answer.
//
// dead means the root process is gone, not merely that tmux marked the pane
// dead: a root that closed its terminal is still running, and reports as not
// dead. When tmux reports none of status, signal or death time, the pane pid
// decides.
//
// The reading comes from the session's active pane, but under remain-on-exit a
// user who attaches can split the window and end up focused on a pane af did
// not launch. Only a pane whose recorded start command carries af's launch
// marker — and whose stamp, when it exists, still names the current
// incarnation — is the recorded command's pane; a foreign pane's death is not
// the command's exit and reports not-dead, so a split pane the user killed can
// never be stamped as how the command ended (readPaneExit).
//
// A root that has exited but that tmux has not collected yet is dead, and tmux
// will report how it ended as soon as it collects it: tmux marks the pane dead
// when its terminal closes, which can come first (#4682). The probe waits for
// that report, up to paneStatusWait, rather than answer a plain `exit 7` with
// an unknown status. A process tab's immediate-failure check and its durable
// exit record both read this answer.
//
// It also asks the server to collect the root (nudgeReap), because the root's
// own SIGCHLD may never reach tmux. tmux before 3.6 built with utempter (Ubuntu
// and Debian) loses it: closing the pane's terminal runs libutempter's helper
// with SIGCHLD set to SIG_DFL, and a root that exits in that window stays a
// zombie, with no status, until the server's next SIGCHLD, which on a quiet
// server never comes. Measured on Ubuntu 24.04's tmux 3.4: 25 of 400 held
// `exit 7` panes, and 0 of 400 with utempter stubbed out. Upstream fixed it in
// fa5f3cef3d (tmux/tmux#4559, released in 3.6); the nudge can go once 3.6 is
// the oldest tmux af supports.
//
// The known contract matches ProbeSession: known=false means tmux could not
// name a live pane — a timeout, a socket-policy failure, or the
// answered-but-pane-less reply a KILLED SESSION produces while the tmux server
// stays alive (readPaneExit) — never that the pane is alive. status is
// meaningful only when statusKnown: a signal death, a tmux too old to report
// the field, or a root tmux did not collect within paneStatusWait leaves it
// unknown.
func (t *TmuxSession) ProbePaneExit() (dead bool, status int, statusKnown bool, at time.Time, known bool) {
	exit, uncollected := t.readPaneExit(tmuxCommandTimeout)
	// A dead pane whose root is still running is either a root that closed its
	// terminal and carries on, or one that is exiting right now: tmux marks the pane
	// dead when the pty hits EOF, and the kernel closes a dying process's
	// descriptors before it becomes a zombie. One read cannot tell them apart, so
	// give the second kind a short grace to become collectable (#6439) before
	// answering that the root is alive.
	if exit.rootRunning {
		graceEnd := time.Now().Add(paneRootGrace)
		for pause := 5 * time.Millisecond; exit.rootRunning && time.Now().Before(graceEnd); pause = min(2*pause, 25*time.Millisecond) {
			time.Sleep(pause)
			budget := time.Until(graceEnd)
			if budget <= 0 {
				break
			}
			next, nextUncollected := t.readPaneExit(budget)
			if !next.known {
				// A re-read that cannot answer, including one cut off by the end of
				// the grace, must not undo the reading that did.
				break
			}
			exit, uncollected = next, nextUncollected
		}
	}
	// Every re-read is bounded by what is left of the wait, so a tmux that
	// stalls mid-wait cannot hold the caller for a whole command timeout.
	deadline := time.Now().Add(paneStatusWait)
	pause := 5 * time.Millisecond
	nudges := 0
	for uncollected {
		if nudges < maxReapNudges {
			nudges++
			t.nudgeReap(time.Until(deadline))
		}
		time.Sleep(pause)
		pause = min(2*pause, 50*time.Millisecond)
		budget := time.Until(deadline)
		if budget <= 0 {
			break
		}
		next, stillUncollected := t.readPaneExit(budget)
		if !next.dead && exit.known {
			// The root's exit is already established; a re-read that cannot
			// confirm it (tmux failed, the session went away) must not undo
			// it. A provisional pending reading — known=false — is no such
			// established exit: a resolving re-read that reports the stamped
			// pid still running answers live, and replaces it.
			break
		}
		exit, uncollected = next, stillUncollected
	}
	// The status fields and the root's liveness are two reads, not one: tmux can
	// collect the root between the format read (status still empty) and the
	// pidGone check, which then answers "gone" with a status the next read has. A
	// pane that took that path settles for a short bounded time rather than
	// reporting a finished command whose status is unknown (#6439).
	if exit.reapedNoStatus {
		settleEnd := time.Now().Add(paneRootGrace)
		for pause := 5 * time.Millisecond; exit.reapedNoStatus && time.Now().Before(settleEnd); pause = min(2*pause, 25*time.Millisecond) {
			time.Sleep(pause)
			budget := time.Until(settleEnd)
			if budget <= 0 {
				break
			}
			next, _ := t.readPaneExit(budget)
			if !next.known || !next.dead {
				break
			}
			exit = next
		}
	}
	if nudges > 0 {
		version := exit.version
		if version == "" {
			version = "an unknown version"
		}
		log.InfoLog.Printf("tmux session %s: pane root exited but its tmux server (tmux %s) had not collected it; nudged the server %d time(s), status known after: %t",
			t.sanitizedName, version, nudges, exit.statusKnown)
	}
	return exit.dead, exit.status, exit.statusKnown, exit.at, exit.known
}

// paneStatusWait bounds how long ProbePaneExit waits for tmux to collect a pane
// root that has already exited. tmux collects it from its event loop, so this is
// normally milliseconds; the bound only matters when tmux is stalled. var, not
// const, so tests can lower it.
var paneStatusWait = 2 * time.Second

// paneRootGrace bounds how long ProbePaneExit waits for the running root of a dead
// pane to finish exiting before it concludes the root is alive. It is paid only by
// a pane that is held dead with its root running, which is rare. var, not const,
// so tests can widen it.
var paneRootGrace = 200 * time.Millisecond

// paneDeathsWait bounds how long panePID re-reads a row whose stamp is pending
// — dead on every freshness input but the deaths counter. The pane-died hook
// runs on tmux's command queue and pane_dead is observable first (#5335), so a
// gap of 0 resolves to 1 within milliseconds on a healthy server; the bound
// only matters when the hook is gone entirely — including the Ubuntu-class
// build that loses the root's SIGCHLD and never collects the death the hook
// fires on (#4682), which panePID nudges the server out of first. var, not
// const, so tests can lower it.
var paneDeathsWait = 2 * time.Second

// maxReapNudges caps how many times one probe nudges the server. One is enough
// unless the nudge's own SIGCHLD lands in another pane's utempter window.
const maxReapNudges = 3

// nudgeReap makes the pane's tmux server run a trivial job. The job's exit
// delivers a SIGCHLD, and tmux's handler collects every exited child with
// waitpid(WAIT_ANY), so it collects the stranded pane root too and records its
// status. On a tmux that lost nothing, the job just runs and exits. It goes
// through the same executor as the probe's reads, so it reaches the same
// server. A failure is ignored, and the probe falls back to waiting.
func (t *TmuxSession) nudgeReap(budget time.Duration) {
	ctx, cancel := tmuxTimeoutContextWithin(budget)
	defer cancel()
	_ = t.runTmuxBounded(ctx, "run-shell", "-b", "true")
}

// paneExit is one reading of ProbePaneExit's answer.
type paneExit struct {
	dead, statusKnown, known bool
	// rootRunning marks a dead pane whose root is neither collected nor a zombie.
	rootRunning bool
	// reapedNoStatus marks a dead pane whose root is gone but whose status the read
	// did not carry: tmux may have recorded it after the read.
	reapedNoStatus bool
	status         int
	at             time.Time
	// version is the tmux SERVER's own version, for the nudge's log line: the
	// installed client can be newer than a server started before an upgrade.
	version string
}

// readPaneExit reads the pane once, within budget. uncollected reports a pane
// whose root has exited but that tmux has not collected, so it has reported
// nothing about how the root ended yet.
func (t *TmuxSession) readPaneExit(budget time.Duration) (exit paneExit, uncollected bool) {
	ctx, cancel := tmuxTimeoutContextWithin(budget)
	defer cancel()
	out, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), paneExitFormat)
	if err != nil {
		return paneExit{}, false
	}
	// Split, not Fields: an empty field is information (#4506 review).
	fields := strings.Split(strings.TrimSpace(string(out)), paneFieldSeparator)
	field := func(i int) string {
		if i < len(fields) {
			return strings.TrimSpace(fields[i])
		}
		return ""
	}
	if field(0) != "1" {
		// pane_dead != "1" is a LIVE pane ("0") — unless tmux answered with
		// no pane at all. That is the shape a KILLED SESSION produces while the
		// tmux server stays alive: display-message answers exit 0 with every
		// pane-sourced field empty (only the server-global fields — version,
		// the command-equality digit "1" from empty==empty — fill). readPaneRow
		// classifies the identical reply as errPaneQueryFoundNoPane (#7469);
		// folding it into known:true (alive) here made a vanished-session
		// process tab read as a still-running command forever, so its Tab.Exit
		// was never recorded while the daemon stayed live. pane_dead (field 0)
		// is the discriminator: tmux always answers "0" or "1" for a real
		// pane, and "" for an answered-but-pane-less reply. pane_pid can no
		// longer discriminate on tmux ≥3.8, where a real live pane whose root
		// closed its tty but keeps running reports pane_dead=0 with an EMPTY
		// pane_pid (e03a937c gates it on a non-closed fd) — so keying "is there
		// a live pane" on pane_pid would read that supported shape as the
		// answered-but-pane-less reply and answer known:false forever.
		alive := field(0) == "0"
		return paneExit{known: alive}, false
	}
	// The reading comes from the session's ACTIVE pane — what `=name:`
	// resolves to (see ExactTarget) — and under remain-on-exit a user who
	// attaches can split the window and end up focused on a pane af did not
	// launch. That pane inherits remain-on-exit, exits, and is held dead as
	// the active pane, so tmux reports its death — collected status or bare
	// pid — on the very target the recorded command never ran on. What proves
	// the recorded command ran there is pane_start_command (the last field):
	// af's launch wrapper leaves a sessionenv exec marker AND the recorded
	// command as its last argument, immutable across respawn and older than
	// the stamp. The marker alone does not suffice — an account-scoped
	// session's default-command wraps an interactive account shell through
	// the same sessionenv marker, so a user's split pane can carry a genuine
	// af marker without ever having run the recorded command — and the stamp
	// alone cannot prove launch either, because restoreProcessTab's
	// remain-on-exit heal (ApplyRemainOnExit) stamps whatever pane is ACTIVE,
	// which under a user split is the foreign pane, and once the hook counts
	// that death the healed stamp reads stampFresh. The first-wins guard on
	// Tab.Exit makes a wrongly attributed exit permanent — the same
	// active-pane hazard the session-wide scan PaneRootProcessMatches exists
	// to reject (#5066 review: "the user can split the window or focus a
	// shell tab, moving the active-pane pointer") — so a pane whose recorded
	// launch is not this session's command never supplies a Tab.Exit at all.
	if !t.paneLaunchIsRecorded(fields[10:]) {
		return paneExit{known: true}, false
	}
	exit = paneExit{dead: true, known: true, version: field(5)}
	if code, perr := strconv.Atoi(field(1)); perr == nil {
		exit.status, exit.statusKnown = code, true
	}
	if unix, perr := strconv.ParseInt(field(2), 10, 64); perr == nil && unix > 0 {
		exit.at = time.Unix(unix, 0)
	}
	if field(1) == "" && field(2) == "" && field(3) == "" {
		// tmux has not reaped the root, or is too old to say it did. On tmux
		// ≥3.8 pane_pid is already empty for a dead pane (#5319); the stamped
		// fallback names the same root while it was alive — but only while the
		// stamp still names the pane's current incarnation (paneStampPID).
		// The fallback engages only on an EMPTY pane_pid: a populated one is
		// tmux's maintained value and wins, and a malformed one is itself the
		// failure.
		pid, perr := strconv.Atoi(field(4))
		if perr != nil && field(4) == "" {
			switch stamped, verdict := paneStampPID(field(6), field(7), field(8), field(9)); verdict {
			case stampFresh:
				pid, perr = stamped, nil
			case stampPending:
				// pane_dead is visible before the queued pane-died hook
				// increments the counter (#5335): the stamp cannot name the
				// root yet, so keep probing inside the same uncollected wait
				// the root's own reap races — dead:true is what keeps the
				// wait alive. But pane_dead only says tmux MARKED the pane
				// dead; the pid checks below are what prove the root is gone
				// ("closed its terminal but still running" reads dead only
				// when pidGone/exitedUncollected agree). Leaving known unset
				// makes a hook that never lands answer unknown rather than a
				// conclusively dead root — the difference between not stamping
				// a TabExit and recording one a live root never earned.
				return paneExit{dead: true, version: exit.version}, true
			}
		}
		if perr != nil || pid <= 0 {
			return paneExit{}, false
		}
		if paneRootGone(pid) {
			exit.reapedNoStatus = true
			return exit, false
		}
		if !exitedUncollected(pid) {
			return paneExit{known: true, rootRunning: true}, false
		}
		return exit, true
	}
	// pane_start_command already proved this pane ran the recorded command,
	// so tmux's collected status is the recorded command's exit — it is this
	// pane's own last death — UNLESS the stamp positively names an earlier
	// incarnation: a respawn that moved past the stamp's pins died under a
	// command the row cannot attribute. A fresh stamp, a pending counter
	// (#5335), no stamp at all, or a bare-pid stamp written before the
	// incarnation fields existed (stampLegacy — unprovable, but contradicting
	// nothing) all keep the exit tmux already collected, and a pane that died
	// before its heal must not wait out a deaths hook that can never land.
	if _, verdict := paneStampPID(field(6), field(7), field(8), field(9)); verdict == stampStale {
		return paneExit{known: true}, false
	}
	return exit, false
}

// paneLaunchIsRecorded reports whether the pane's recorded pane_start_command
// is THIS session's recorded launch — the pane the recorded process belongs
// to, not merely a pane running under an af environment wrapper. af wraps
// every pane it launches in a sessionenv exec marker and leaves the recorded
// command as the wrapper's last argument, so the binding is marker AND the
// recorded program's quoted form at the tail. The marker alone is not launch
// provenance: an account-scoped session's default-command wraps an
// interactive account shell through the same marker (prepareLaunchEnvironment),
// so a split pane created from that default carries it without ever having
// run the recorded command. startFields is the raw tail of the probe's reply
// split on the field separator, joined so a command containing the separator
// still reads whole.
// unquotePaneStartCommand undoes the quoting tmux applies when it records
// pane_start_command: a command containing spaces or quote characters is
// stored as "…" with \, ", $ and ` escaped. The launch marker and the
// program tail must be matched on the command as af wrote it, so the wrap
// comes off first; a verbatim recording passes through unchanged.
func unquotePaneStartCommand(s string) string {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) - 2)
	for i := 1; i < len(s)-1; i++ {
		if s[i] == '\\' && i+1 < len(s)-1 {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func (t *TmuxSession) paneLaunchIsRecorded(startFields []string) bool {
	start := unquotePaneStartCommand(strings.Join(startFields, paneFieldSeparator))
	program := t.Program()
	if program == "" {
		return false
	}
	for _, marker := range []string{
		sessionenv.ExecMarker,
		sessionenv.AccountExecMarker,
		sessionenv.AccountEnvironmentExecMarker,
		sessionenv.AgentServerExecMarker,
		sessionenv.AgentServerAccountExecMarker,
	} {
		if strings.Contains(start, marker) {
			return strings.HasSuffix(start, " "+shellquote.Quote(program))
		}
	}
	return false
}

// exitedUncollected reports whether pid is a process that has exited and waits
// for its parent to collect it. A pane root in that state has finished, even
// though tmux has not reported how yet.
func exitedUncollected(pid int) bool {
	_, err := proctree.Lookup(pid)
	return errors.Is(err, proctree.ErrProcessExited)
}

// paneExitFormat keeps the probe's fields positional: tmux leaves
// pane_dead_status EMPTY for a command killed by a signal while still filling
// pane_dead_time, so a whitespace-separated answer collapses and reads the death
// time as the exit status (#4506 review). The last fields are the server's
// version, for the nudge's log line, and the pane's @af_pane_pid stamp plus
// its incarnation proof (deaths counter, pty name, command pin — see
// paneStampPID): tmux ≥3.8 empties pane_pid on death (#5319), the
// uncollected-root check below needs a pid to test either way, and the stamp
// is trusted only while it still names the pane's current incarnation.
const paneExitFormat = "#{pane_dead}" + paneFieldSeparator + "#{pane_dead_status}" + paneFieldSeparator +
	"#{pane_dead_time}" + paneFieldSeparator + "#{pane_dead_signal}" + paneFieldSeparator + "#{pane_pid}" +
	paneFieldSeparator + "#{version}" + paneFieldSeparator + "#{" + PanePidMarker + "}" +
	paneFieldSeparator + "#{" + paneDeathsMarker + "}" + paneFieldSeparator + "#{pane_tty}" +
	paneFieldSeparator + paneCommandMatchField + paneFieldSeparator + "#{pane_start_command}"

// LaunchPending reports whether the pane's root is still af's launch shim, the
// environment filter that execs the pane command, so the command itself has
// not started yet. It covers both stages: the default shell running the shim's
// command line, and the shim. Any doubt answers false.
func (t *TmuxSession) LaunchPending() bool {
	row, err := t.panePID()
	if err != nil || row.dead {
		return false
	}
	return argvIsLaunchShim(proctree.Argv(row.pid))
}

func argvIsLaunchShim(argv []string) bool {
	isMarker := func(word string) bool {
		switch word {
		case sessionenv.ExecMarker, sessionenv.AccountExecMarker, sessionenv.AccountEnvironmentExecMarker:
			return true
		}
		return false
	}
	switch {
	case len(argv) >= 2 && isMarker(argv[1]):
		return true
	case len(argv) >= 3 && argv[1] == "-c":
		for _, word := range strings.Fields(argv[2]) {
			if isMarker(word) {
				return true
			}
		}
	}
	return false
}

// PaneDead reports tmux's pane_dead flag: the pane's terminal is gone, which
// is the condition pipe-pane refuses — whether or not the pane's root still
// runs (#5330). ProbePaneExit's stricter "the root is gone" answer would miss
// the closed-terminal-but-alive shape, so this reads the flag directly and
// cheaply: one bounded display-message, no reap wait or nudge — a stream
// subscribe only needs to know whether the pane can still produce. Any
// unreadable answer is false: the ordinary capture path then gets its usual
// error instead of a guessed dead verdict.
func (t *TmuxSession) PaneDead() bool {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	out, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), "#{pane_dead}")
	return err == nil && strings.TrimSpace(string(out)) == "1"
}

// FinishedAndQuiet reports whether the session holds only a finished command
// with nothing of it still running: the pane's root has exited, and its kernel
// session has no surviving member. Such a pane carries no process to stop, so a
// caller can keep its output instead of killing it. Any doubt answers false.
func (t *TmuxSession) FinishedAndQuiet() bool {
	dead, _, _, _, known := t.ProbePaneExit()
	if !known || !dead {
		return false
	}
	procs, err := CaptureSessionProcessTrees(t.cmdExec, t.sanitizedName)
	return err == nil && len(procs) == 0
}

// FinishedPaneOutput returns the last lines a finished command printed, as
// plain text, for an error message. tmux's own "Pane is dead" banner is left
// out. It is best-effort: any failure returns "".
func (t *TmuxSession) FinishedPaneOutput(maxLines int) string {
	ctx, cancel := tmuxTimeoutContext()
	defer cancel()
	out, err := t.outputTmuxBounded(ctx, "capture-pane", "-p", "-J", "-S", "-200", "-t", ExactTarget(t.sanitizedName))
	if err != nil {
		return ""
	}
	var kept []string
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Pane is dead") {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) > maxLines {
		kept = kept[len(kept)-maxLines:]
	}
	return strings.Join(kept, "\n")
}
