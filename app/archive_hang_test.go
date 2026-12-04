package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
)

// TestArchiveSessionThroughDaemon_WedgedDaemon_ReturnsActionableError is the
// regression lock for the reported symptom: pressing `a` on a session hung
// forever instead of doing anything, because archiveSessionThroughDaemon dialed
// the local daemon with no deadline.
//
// It drives the REAL archiveSessionThroughDaemon — the seam archiveInstanceCmd
// calls — so the production bound is what's under test, not a helper. Only
// withDaemonHTTPMutation is faked, and only to skip EnsureDaemon and point the
// client at a wedged socket; the ctx the fix threads still has to survive that
// closure for the bound to fire.
//
// Against master this test HANGS (archiveSessionThroughDaemon passed no deadline
// and nothing else bounded a local call), so it fails on the 10s guard below.
// The hang mattered because only this call's return emits instanceArchivedMsg, the
// sole clearer of the row's OpArchiving fence — so the row sat in `archiving`
// forever with no error, the snapshot reconcile could not clear it behind the
// same wedge, and `a` refused to retry it.
func TestArchiveSessionThroughDaemon_WedgedDaemon_ReturnsActionableError(t *testing.T) {
	sock := wedgedDaemonSocket(t)

	origWith := withDaemonHTTPMutation
	origTimeout := archiveRPCTimeout
	t.Cleanup(func() { withDaemonHTTPMutation = origWith; archiveRPCTimeout = origTimeout })

	withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
		return fn(apiclient.NewWithSocket(sock))
	}
	archiveRPCTimeout = 250 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		_, _, err := archiveSessionThroughDaemon(daemon.ArchiveSessionRequest{ID: "alpha-id", Title: "alpha", RepoID: "repo-1"})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want an error when the daemon never answers, got nil — the TUI would report a successful archive that never happened")
		}
		// The error must say what happened — a bare "context deadline exceeded" is
		// the unactionable text this fix exists to replace — but it must NOT
		// prescribe a shell command: the recovery is the existing uncertain-outcome
		// notice the handler already renders (#4824), not a shell instruction.
		if !errors.Is(err, errDaemonUnresponsive) {
			t.Fatalf("error %q must wrap errDaemonUnresponsive so it reads as a bounded daemon timeout, not a bare deadline", err.Error())
		}
		if strings.Contains(err.Error(), "af daemon restart") || strings.Contains(err.Error(), "af sessions list") {
			t.Fatalf("error %q must not prescribe a shell command; the uncertain-outcome notice handles recovery (#4824)", err.Error())
		}
		// The daemon may still be archiving the session; claiming the archive
		// failed outright would be a lie the next snapshot contradicts.
		if !strings.Contains(err.Error(), "may still finish") {
			t.Fatalf("error %q must admit the archive may still complete", err.Error())
		}
		// The archive/restore handlers classify the outcome via mutationOutcomeUnknown,
		// which keys on context.DeadlineExceeded — so the deadline MUST survive the
		// rewrap in the chain. A single-%w rewrap (kill's shape) would drop it and
		// route the timeout to the definitive "session is retained" recovery instead
		// of the honest "could not be confirmed — the daemon may have done it".
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error %q must preserve context.DeadlineExceeded in the chain so the handler classifies the timeout as an uncertain outcome", err.Error())
		}
		if !mutationOutcomeUnknown(err) {
			t.Fatalf("error %q must classify as an uncertain mutation outcome so handleInstanceArchived clears the fence with the 'could not be confirmed' notice", err.Error())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("HUNG: archiveSessionThroughDaemon never returned against a wedged daemon — this is the reported `a`-key hang; the row stays in archiving forever")
	}
}

// TestRestoreSessionThroughDaemon_WedgedDaemon_ReturnsActionableError is the
// restore twin of the archive regression above. restoreSessionThroughDaemon held
// the same unbounded read and the same kind of fence (OpRestoring, cleared only
// by instanceRestoredMsg), so a wedged daemon stranded the row in `restoring`
// forever with no error.
func TestRestoreSessionThroughDaemon_WedgedDaemon_ReturnsActionableError(t *testing.T) {
	sock := wedgedDaemonSocket(t)

	origWith := withDaemonHTTPMutation
	origTimeout := restoreRPCTimeout
	t.Cleanup(func() { withDaemonHTTPMutation = origWith; restoreRPCTimeout = origTimeout })

	withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
		return fn(apiclient.NewWithSocket(sock))
	}
	restoreRPCTimeout = 250 * time.Millisecond

	done := make(chan error, 1)
	go func() {
		_, err := restoreSessionThroughDaemon(daemon.RestoreSessionRequest{ID: "alpha-id", Title: "alpha", RepoID: "repo-1"})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want an error when the daemon never answers, got nil — the TUI would report a successful restore that never happened")
		}
		if !errors.Is(err, errDaemonUnresponsive) {
			t.Fatalf("error %q must wrap errDaemonUnresponsive so it reads as a bounded daemon timeout", err.Error())
		}
		if strings.Contains(err.Error(), "af daemon restart") || strings.Contains(err.Error(), "af sessions list") {
			t.Fatalf("error %q must not prescribe a shell command; the uncertain-outcome notice handles recovery (#4824)", err.Error())
		}
		if !strings.Contains(err.Error(), "may still finish") {
			t.Fatalf("error %q must admit the restore may still complete", err.Error())
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error %q must preserve context.DeadlineExceeded in the chain so the handler classifies the timeout as uncertain", err.Error())
		}
		if !mutationOutcomeUnknown(err) {
			t.Fatalf("error %q must classify as an uncertain mutation outcome so handleInstanceRestored clears the overlay with the 'could not be confirmed' notice", err.Error())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("HUNG: restoreSessionThroughDaemon never returned against a wedged daemon — this is the reported `r`-key hang; the row stays in restoring forever")
	}
}

// TestArchiveSessionThroughDaemon_EnsurePhaseTimeout_NoFalseArchive is the
// archive arm of the ensure-phase (never-sent) contract: when the ensure phase
// fails with an admission deadline BEFORE the archive request was ever
// dispatched, the seam must NOT rewrap it as errDaemonUnresponsive / "may still
// finish in the background" — there is no in-flight archive to still finish, and
// mutationOutcomeUnknown must classify it as definitive so the handler reports the
// row retained rather than uncertain. This mirrors the kill precedent
// (killSessionThroughDaemon's admission-deadline branch).
func TestArchiveSessionThroughDaemon_EnsurePhaseTimeout_NoFalseArchive(t *testing.T) {
	origWith := withDaemonHTTPMutation
	t.Cleanup(func() { withDaemonHTTPMutation = origWith })
	withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
		return admissionDeadlineErr()
	}

	_, _, err := archiveSessionThroughDaemon(daemon.ArchiveSessionRequest{ID: "x", Title: "x", RepoID: "r"})
	if err == nil {
		t.Fatal("want an error when the ensure phase times out, got nil")
	}
	// The request was never dispatched, so this must not read as a post-send
	// timeout: no errDaemonUnresponsive sentinel, no fabricated "may still finish".
	if errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("ensure-phase timeout must not wrap errDaemonUnresponsive (the archive was never sent): %q", err.Error())
	}
	if strings.Contains(err.Error(), "may still finish") {
		t.Fatalf("ensure-phase timeout must not claim the archive may still finish (no request was sent): %q", err.Error())
	}
	// Must be recognized as the admission deadline and say so honestly.
	if !errors.Is(err, daemon.ErrAdmissionDeadline) {
		t.Fatalf("ensure-phase timeout must wrap daemon.ErrAdmissionDeadline so callers tell a never-sent request from a post-send timeout: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "no archive was started") {
		t.Fatalf("error must say no archive was started for a never-sent request: %q", err.Error())
	}
	// A never-sent request is definitive, not an uncertain outcome — the daemon
	// provably did not act.
	if mutationOutcomeUnknown(err) {
		t.Fatalf("ensure-phase timeout must not read as an uncertain mutation outcome (no request was sent, the daemon did not act): %q", err.Error())
	}
}

// TestRestoreSessionThroughDaemon_EnsurePhaseTimeout_NoFalseRestore is the
// restore twin of the archive ensure-phase contract above.
func TestRestoreSessionThroughDaemon_EnsurePhaseTimeout_NoFalseRestore(t *testing.T) {
	origWith := withDaemonHTTPMutation
	t.Cleanup(func() { withDaemonHTTPMutation = origWith })
	withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
		return admissionDeadlineErr()
	}

	_, err := restoreSessionThroughDaemon(daemon.RestoreSessionRequest{ID: "x", Title: "x", RepoID: "r"})
	if err == nil {
		t.Fatal("want an error when the ensure phase times out, got nil")
	}
	if errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("ensure-phase timeout must not wrap errDaemonUnresponsive (the restore was never sent): %q", err.Error())
	}
	if strings.Contains(err.Error(), "may still finish") {
		t.Fatalf("ensure-phase timeout must not claim the restore may still finish (no request was sent): %q", err.Error())
	}
	if !errors.Is(err, daemon.ErrAdmissionDeadline) {
		t.Fatalf("ensure-phase timeout must wrap daemon.ErrAdmissionDeadline: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "no restore was started") {
		t.Fatalf("error must say no restore was started for a never-sent request: %q", err.Error())
	}
	if mutationOutcomeUnknown(err) {
		t.Fatalf("ensure-phase timeout must not read as an uncertain mutation outcome: %q", err.Error())
	}
}

// TestArchiveSessionThroughDaemon_NeverSentDeadline_NoFalseArchive is the never-sent
// twin of the ensure-phase contract above. When the archive ctx expires BEFORE the
// transport obtains a connection — a remote HTTPS endpoint that accepts TCP but
// stalls during its unbounded TLS handshake — roundTrip returns a
// TransportError{NotSent: true} wrapping context.DeadlineExceeded. No request byte
// reached the daemon, so there is no in-flight archive to "still finish in the
// background": this must route to the same definitive "no archive was started"
// branch as the admission deadline, not the post-send errDaemonUnresponsive rewrap.
// Without the apiclient.IsTransportErrorNotSent check the context.DeadlineExceeded
// rewrap would label it unresponsive and say "may still finish" for a request that
// provably never left the process, contradicting the handler, which classifies a
// NotSent failure as definitive.
func TestArchiveSessionThroughDaemon_NeverSentDeadline_NoFalseArchive(t *testing.T) {
	origWith := withDaemonHTTPMutation
	t.Cleanup(func() { withDaemonHTTPMutation = origWith })
	// The shape roundTrip produces when the ctx expires before GotConn fires: a
	// TransportError whose Err carries context.DeadlineExceeded, flagged NotSent.
	withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
		return &apiclient.TransportError{Err: context.DeadlineExceeded, NotSent: true}
	}

	_, _, err := archiveSessionThroughDaemon(daemon.ArchiveSessionRequest{ID: "x", Title: "x", RepoID: "r"})
	if err == nil {
		t.Fatal("want an error when the archive never reached the daemon, got nil")
	}
	// A never-sent request must not read as a post-send timeout.
	if errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("never-sent deadline must not wrap errDaemonUnresponsive (no request reached the daemon): %q", err.Error())
	}
	if strings.Contains(err.Error(), "may still finish") {
		t.Fatalf("never-sent deadline must not claim the archive may still finish (no request was sent): %q", err.Error())
	}
	if !apiclient.IsTransportErrorNotSent(err) {
		t.Fatalf("never-sent deadline must keep its NotSent classification in the chain: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "no archive was started") {
		t.Fatalf("error must say no archive was started for a never-sent request: %q", err.Error())
	}
	// A never-sent request is definitive, not an uncertain outcome — the daemon
	// provably did not act.
	if mutationOutcomeUnknown(err) {
		t.Fatalf("never-sent deadline must not read as an uncertain mutation outcome (no request was sent): %q", err.Error())
	}
}

// TestRestoreSessionThroughDaemon_NeverSentDeadline_NoFalseRestore is the restore
// twin of the never-sent contract above.
func TestRestoreSessionThroughDaemon_NeverSentDeadline_NoFalseRestore(t *testing.T) {
	origWith := withDaemonHTTPMutation
	t.Cleanup(func() { withDaemonHTTPMutation = origWith })
	withDaemonHTTPMutation = func(fn func(*apiclient.Client) error) error {
		return &apiclient.TransportError{Err: context.DeadlineExceeded, NotSent: true}
	}

	_, err := restoreSessionThroughDaemon(daemon.RestoreSessionRequest{ID: "x", Title: "x", RepoID: "r"})
	if err == nil {
		t.Fatal("want an error when the restore never reached the daemon, got nil")
	}
	if errors.Is(err, errDaemonUnresponsive) {
		t.Fatalf("never-sent deadline must not wrap errDaemonUnresponsive (no request reached the daemon): %q", err.Error())
	}
	if strings.Contains(err.Error(), "may still finish") {
		t.Fatalf("never-sent deadline must not claim the restore may still finish (no request was sent): %q", err.Error())
	}
	if !apiclient.IsTransportErrorNotSent(err) {
		t.Fatalf("never-sent deadline must keep its NotSent classification in the chain: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "no restore was started") {
		t.Fatalf("error must say no restore was started for a never-sent request: %q", err.Error())
	}
	if mutationOutcomeUnknown(err) {
		t.Fatalf("never-sent deadline must not read as an uncertain mutation outcome: %q", err.Error())
	}
}
