package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/sockpath"
	"github.com/sachiniyer/agent-factory/log"
)

var ensureDaemonMu sync.Mutex

// daemonStartingErrText is the wire-visible text of the warm-up error. net/rpc
// flattens server-side errors into plain strings, so clients cannot errors.Is
// against a sentinel value; IsDaemonStartingErr matches this text instead.
const daemonStartingErrText = "agent-factory daemon is starting (restoring sessions); retry shortly"

// daemonUpgradeProbationErrText is the stable portion of the wire-visible
// probation refusal. The transaction ID follows it for diagnosis, so clients
// match the prefix rather than one complete dynamic string.
const daemonUpgradeProbationErrText = "agent-factory daemon is validating an upgrade"

// errDaemonStarting is returned by state-dependent RPC handlers in the window
// between the control-socket bind and the completion of the instance restore
// (#829). The socket now binds before the restore so this window is observable
// without admitting state-dependent work against a partial instance map.
func errDaemonStarting() error {
	return errors.New(daemonStartingErrText)
}

func errDaemonUpgradeProbation(transactionID string) error {
	return fmt.Errorf("%s (transaction %s); retry shortly", daemonUpgradeProbationErrText, transactionID)
}

// daemonQuiescingErrText is the stable wire prefix for a mutation refused because
// the daemon is quiescing to hand off to a validated upgrade candidate: it has
// stopped admitting new work and is about to exit so the candidate can bind the
// socket. Retryable — the client should reach the new daemon that takes over.
const daemonQuiescingErrText = "agent-factory daemon is handing off to an upgrade"

func errDaemonQuiescing() error {
	return errors.New(daemonQuiescingErrText + "; retry shortly")
}

// IsDaemonQuiescingErr reports whether a mutation was refused because the daemon is
// quiescing for an upgrade hand-off. net/rpc flattens the server error to text, so
// this matches the stable wire prefix like the other admission classifiers.
func IsDaemonQuiescingErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), daemonQuiescingErrText)
}

// IsDaemonStartingErr reports whether an RPC client error means the daemon is
// up but still restoring instances. Callers should treat it as retryable: the
// daemon is alive (EnsureDaemon's ping succeeds, so it must NOT spawn another)
// and the same request succeeds once the restore finishes.
func IsDaemonStartingErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), daemonStartingErrText)
}

// IsDaemonUpgradeProbationErr reports whether a daemon mutation was refused
// because a candidate is restored but its previous-binary supervisor has not
// released admission yet. Like the warm-up error, net/rpc flattens the server
// error to text, so this classifier matches the stable wire prefix.
func IsDaemonUpgradeProbationErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), daemonUpgradeProbationErrText)
}

// IsDaemonAdmissionRetryable reports whether err is a lifecycle admission
// refusal expected to clear without restarting the daemon. Both the net/rpc
// and HTTP/TUI transports use this predicate so a new admission phase cannot
// become retryable on one transport while failing immediately on the other.
func IsDaemonAdmissionRetryable(err error) bool {
	return IsDaemonStartingErr(err) || IsDaemonUpgradeProbationErr(err) || IsDaemonQuiescingErr(err) ||
		IsDaemonRestartingErr(err)
}

// DaemonSocketPath returns the Unix socket path used by the local control
// plane.
//
// The length check happens HERE, where the path is resolved, rather than at
// net.Listen: every client and the daemon itself route through this function,
// so one check covers dialling and binding, and it fires before a listener has
// half-started. An over-long path otherwise fails inside the kernel as a bare
// "bind: invalid argument" that names neither the path, the limit, nor
// AGENT_FACTORY_HOME — the knob that fixes it (#1940).
func DaemonSocketPath() (string, error) {
	dir, err := config.GetConfigDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, daemonSocketFileName)
	if err := sockpath.Check("daemon control socket", path); err != nil {
		return "", err
	}
	return path, nil
}

// EnsureDaemon starts the daemon if the control socket is not already serving.
func EnsureDaemon() error {
	return ensureDaemonWithLauncherUntil(launchDaemonProcessFn, time.Time{})
}

// EnsureDaemonUntil is EnsureDaemon with an admission deadline that bounds the
// WHOLE ensure phase — mutex acquisition, the initial control-socket ping, and
// any spawn-then-ready wait. The public zero-deadline EnsureDaemon relies on
// every inner dial being bounded by daemonDialTimeout, but the RPC read after a
// successful dial is unbounded without a non-zero deadline: pingDaemonUntil →
// callDaemonNoEnsureAttemptBefore gates conn.SetDeadline on !deadline.IsZero(),
// so against a control socket that accepts the connection and never services the
// RPC, client.Call blocks forever — and the unbounded lockEnsureDaemonUntil
// holds ensureDaemonMu against every later daemon operation in the process.
//
// The runtime-files probe floors its deadline for the same reason ("a wedged
// listener ... would make the dial succeed and client.Call block forever");
// callDaemon bounds its whole admission phase at daemonAdmissionRetryWait.
// EnsureDaemonUntil gives a caller that fronts a user-visible deadline of its
// own — the TUI's HTTP transport, whose conflict refresh promises its
// rebindConflictRefreshTimeout re-arms the form — the same bound, so a wedged
// control socket cannot leave the ensure phase parked on the ping or holding
// the mutex. A zero deadline is forwarded unchanged and keeps EnsureDaemon's
// historical unbounded behavior for the callers that still rely on it.
func EnsureDaemonUntil(deadline time.Time) error {
	return ensureDaemonWithLauncherUntil(launchDaemonProcessFn, deadline)
}

var launchDaemonProcessAtFn = launchDaemonProcessAt

// EnsureDaemonFromPath starts the daemon from execPath if the control socket is
// not already serving. It is used by post-upgrade restart paths after the
// current process's executable may have been replaced on disk: asking the
// still-running old process for os.Executable can resolve to a deleted inode,
// while execPath is the freshly written binary path the new daemon must run.
func EnsureDaemonFromPath(execPath string) error {
	return ensureDaemonWithPolicyUntil(func() error {
		return launchDaemonProcessAtFn(execPath)
	}, false, time.Time{})
}

func ensureDaemonWithLauncher(launch func() error) error {
	return ensureDaemonWithLauncherUntil(launch, time.Time{})
}

func ensureDaemonWithLauncherUntil(launch func() error, deadline time.Time) error {
	return ensureDaemonWithPolicyUntil(launch, true, deadline)
}

func ensureDaemonWithPolicyUntil(launch func() error, preferUnit bool, deadline time.Time) error {
	if !lockEnsureDaemonUntil(deadline) {
		return daemonAdmissionDeadlineError()
	}
	defer ensureDaemonMu.Unlock()

	if err := pingDaemonUntil(deadline); err == nil {
		return nil
	}
	// A daemon that is stopping or restarting never ensures a daemon from
	// inside itself (#7474): its unanswered socket is its own stop.
	if refusal := inProcessDaemonEnsureRefusal(); refusal != nil {
		return refusal
	}
	if admissionDeadlineExpired(deadline) {
		return daemonAdmissionDeadlineError()
	}
	// #2212 R1: before spawning a daemon, defer to an in-progress upgrade rather
	// than racing its recovery actor with a rival daemon. A client defers to BOTH
	// a forward upgrade and a rollback restoring the previous daemon — in the
	// latter it must not stop and replace the very daemon the actor is validating.
	// Fail-open — only a provably live upgrade stops the spawn, as a typed
	// retryable error; a stale, corrupt, or absent journal proceeds. The gate is
	// bounded, so a bad journal can never wedge this launch path (which fronts
	// every af invocation).
	if homeDir, ok := configHomeDir(); ok {
		switch decision, gateErr := checkUpgradeGateUntil(homeDir, false, deadline); decision {
		case upgradeGateInProgress, upgradeGateRestoringPrevious:
			return gateErr
		}
	}
	if admissionDeadlineExpired(deadline) {
		return daemonAdmissionDeadlineError()
	}
	if preferUnit {
		configDir, configErr := config.GetConfigDir()
		if configErr != nil {
			log.WarningLog.Printf("could not resolve AF home while choosing daemon supervisor; using ad-hoc launch: %v", configErr)
		} else {
			owner, ownerErr := ResolveSupervisionOwner(configDir)
			switch {
			case ownerErr != nil:
				log.WarningLog.Printf("could not determine daemon supervision owner; using ad-hoc launch: %v", ownerErr)
			case owner == OwnerUnit:
				return ensureDaemonThroughUnitUntil(launch, deadline)
			}
		}
	}
	return ensureDaemonAdHocUntil(launch, deadline)
}

func ensureDaemonThroughUnitUntil(launch func() error, deadline time.Time) error {
	// The ONLY condition under which an ad-hoc launch remains legitimate on a
	// unit-claimed home: the service manager the installed unit belongs to
	// provably cannot exist in this environment — no systemd/launchd as init,
	// or a platform with no autostart support. There is no supervision to
	// escape, and the fallback keeps af usable on systemd-less boxes and
	// containers (#2373). Every other outcome below — a refused, hung,
	// bus-unreachable, or UNINVOKABLE start — instead returns an error: a
	// manager that COULD run the unit makes an ad-hoc spawn an unsupervised
	// escapee that outlives the transient failure, greets the unit's next
	// start with an already-served socket (whose ExecStart exits 0 by
	// design), and leaves the daemon permanently outside Restart=on-failure
	// protection (#4470).
	presence, probeErr := probeUnitSupervisor(autostartGOOS)
	switch presence {
	case supervisorAbsent:
		if admissionDeadlineExpired(deadline) {
			return daemonAdmissionDeadlineError()
		}
		log.WarningLog.Printf("installed daemon service cannot run in this environment; falling back to an ad-hoc daemon: %v", probeErr)
		if err := ensureDaemonAdHocUntil(launch, deadline); err != nil {
			return fmt.Errorf("installed daemon service unavailable: %v; ad-hoc fallback failed: %w", probeErr, err)
		}
		// The ad-hoc fallback brought up a reachable daemon. EnsureDaemon's
		// contract is "daemon reachable when I return nil", and every caller
		// (callDaemon, withDaemonHTTP, attach) hard-returns on a non-nil
		// result and skips the RPC — so a non-nil supervision-degradation
		// return after a working fallback broke the first client action on
		// hosts without a systemd user bus, self-healing only on the second
		// call (#2373). The degradation is still surfaced where the user
		// looks: the warning above, and af doctor / af daemon status carry a
		// supervision-owner row. Report success.
		return nil
	case supervisorUnreachable:
		// The manager provably runs this system — only this process's ability
		// to invoke it failed (e.g. a PATH that omits the binary). `af daemon
		// adopt` would hit the same wall, so the remedy is an environment
		// that can reach the manager.
		return unreachableSupervisorRefusal(autostartGOOS, probeErr)
	}

	unitDeadline := admissionBoundedDeadline(deadline, ensureUnitStartTimeout)
	if startErr := runEnsureUnitStartCommand(unitDeadline); startErr != nil {
		return unitStartRefusal(autostartGOOS, startErr)
	}
	// The manager accepted the start — but "accepted" is not "serving":
	// after an on-failure kill the unit holds ExecStart for RestartSec, so a
	// serving socket can legitimately be several seconds out. Wait on the
	// whole readiness budget, not the bounded start share: an ad-hoc spawn
	// in this window races the pending ExecStart to the socket, wins it as
	// an unsupervised process, and is exactly the escape that left the unit
	// inactive while an impostor served the home for hours (#4470).
	if err := waitForUnitDaemonReady(deadline); err != nil {
		return unitReadinessRefusal(autostartGOOS, err)
	}
	return nil
}

func ensureDaemonAdHocUntil(launch func() error, deadline time.Time) error {
	if admissionDeadlineExpired(deadline) {
		return daemonAdmissionDeadlineError()
	}
	// A previous daemon version may have a PID file but no control socket. Stop
	// it before launching the control-plane daemon so we do not run duplicate
	// scheduler and session-monitor loops. StopDaemon is also how an
	// alive-but-unreachable daemon
	// (its control socket removed/corrupted) is reclaimed: it SIGTERMs the
	// holder, which releases the per-home lock on exit, so the launch below
	// acquires a free lock. That reclaim-then-respawn is what keeps auto-start
	// within the singleton invariant — the freshly spawned daemon binds only
	// once the previous one is gone. A spurious spawn that races a still-live
	// holder can never become a second daemon: the child fails fast on the
	// exclusive startup lock (see RunDaemon / acquireHomeLock).
	if _, err := stopDaemonUntil(deadline); err != nil {
		log.WarningLog.Printf("failed to stop stale daemon before launch: %v", err)
	}
	if admissionDeadlineExpired(deadline) {
		return daemonAdmissionDeadlineError()
	}

	// No auth-posture pre-flight here (#2168 Phase 0, kept through #5137). This
	// used to load the config and return the #2090 refusal before spawning,
	// because a spawned daemon's stderr is discarded (startDaemonChild) and the
	// refusal would otherwise reach the user only as the 5s "did not become
	// ready" timeout below. There is still nothing to pre-flight: #5137 scopes
	// the refusal to the TCP LISTENER — the daemon starts and its unix sockets
	// work under every config — so this path can no longer predict a startup
	// failure, and keeping the check would turn a listener posture into an `af`
	// that refuses to run at all.
	//
	// The posture is still reported, on surfaces the user is actually looking
	// at: `af config set` refuses the unsafe write outright (or warns when the
	// opt-in makes it a real exposure), the daemon logs the refused bind at
	// ERROR and reports the exposure notice when it binds an opted-in listener
	// (startHTTPServer), and `af doctor` / `af daemon status` carry a row for
	// each.

	// Scope the spawn marker to this launch before the launcher runs: a
	// stubbed or early-failing launcher must not let a marker from an earlier
	// spawn attribute someone else's exit to this attempt.
	lastDaemonSpawnPID = 0
	if err := launch(); err != nil {
		return err
	}
	if admissionDeadlineExpired(deadline) {
		return daemonAdmissionDeadlineError()
	}

	err := waitForDaemonReady(admissionBoundedDeadline(deadline, daemonReadyTimeout))
	if err != nil && lastDaemonSpawnPID != 0 && !pidLooksAlive(lastDaemonSpawnPID) {
		// The detached child already exited: the actionable cause is in the
		// daemon's own log — the fail-closed startup paths (an unwritable
		// daemon.pid, a refused bind) log at ERROR before exiting — not in
		// this process's stderr, which a detached child never had. Name the
		// resolved log path and quote its last ERROR line so the user is not
		// left with only "did not become ready" while #5196 (persisting the
		// startup error for status/doctor) is still pending. Pure diagnostic:
		// no persisted state, and nothing here mutates the outcome.
		err = describeExitedDaemonSpawn(err)
	}
	if err != nil && admissionDeadlineExpired(deadline) {
		// Same deadline-identity rule as the unit path: a readiness wait that
		// consumed the whole admission window must still read as a deadline to
		// callDaemon's lifecycle-fallback guard (Codex on #4475).
		return fmt.Errorf("%w: %w", err, context.DeadlineExceeded)
	}
	return err
}

// describeExitedDaemonSpawn points a readiness failure at the daemon log
// after the spawned child has already exited. The daemon's startup failure
// is recorded at ERROR level in its agent-factory.log (commands/root.go
// logs `failed to start daemon` before the process exits), so the returned
// error names the resolved log path and, when one was written since the
// spawn, quotes the last ERROR line.
func describeExitedDaemonSpawn(err error) error {
	logPath := daemonLogPathFn()
	if logPath == "" {
		return err
	}
	if line := lastDaemonLogErrorLine(logPath, lastDaemonSpawnLogOffset); line != "" {
		return fmt.Errorf("%w — the spawned daemon exited during startup; the startup failure is recorded in %s (last error logged: %q)", err, logPath, line)
	}
	// No new ERROR line since the spawn marker: the child either died
	// before logging or could not open the log at all — log.Initialize
	// falls back to stderr, which a detached spawn discards. Name the log
	// path as the diagnostic target without claiming a record exists there.
	return fmt.Errorf("%w — the spawned daemon exited during startup without logging a failure; its log would be at %s (child stderr is discarded, so check the home is writable and has free space)", err, logPath)
}

// daemonLogErrorQuoteCap bounds the quoted ERROR line so a long failure
// message does not flood the caller's error text.
const daemonLogErrorQuoteCap = 600

// lastDaemonLogErrorLine returns the last log line carrying the ERROR level
// marker written at or after offset — the spawn marker's log-size snapshot —
// so the quote is the failing daemon's own startup error, not a stale line
// from an earlier run. "" means nothing quotable (no log, no new content, or
// a file that shrank below the recorded offset).
func lastDaemonLogErrorLine(logPath string, offset int64) string {
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if offset < 0 || offset > info.Size() {
		offset = 0
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	const tailCap = 256 << 10
	data, err := io.ReadAll(io.LimitReader(f, tailCap))
	if err != nil || len(data) == 0 {
		return ""
	}
	if offset > 0 {
		// The offset can land mid-line (the log's last byte was not a
		// newline); drop the partial first line rather than quote a
		// fragment. A '\n' immediately before the offset means the first
		// line read is complete and must be kept.
		var prev [1]byte
		if _, err := f.ReadAt(prev[:], offset-1); err != nil || prev[0] != '\n' {
			i := strings.IndexByte(string(data), '\n')
			if i < 0 {
				return ""
			}
			data = data[i+1:]
		}
	}
	last := ""
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "] ERROR:") {
			last = strings.TrimSpace(line)
		}
	}
	if len(last) > daemonLogErrorQuoteCap {
		last = last[:daemonLogErrorQuoteCap] + "…"
	}
	return last
}

func waitForDaemonReady(deadline time.Time) error {
	var lastErr error
	for time.Now().Before(deadline) {
		if err := pingDaemonUntil(deadline); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if !waitUntilAdmissionDeadline(deadline, 50*time.Millisecond) {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("readiness deadline elapsed before the daemon could be probed")
	}
	return fmt.Errorf("daemon did not become ready: %w", lastErr)
}

// WaitForDaemonReady waits up to timeout for this home's daemon to answer a
// ping. It never ensures or restarts a daemon: the upgrade respawn uses it to
// learn whether the daemon it just restarted came up, and must not become one
// more client restarting it (#8664).
func WaitForDaemonReady(timeout time.Duration) error {
	return waitForDaemonReady(time.Now().Add(timeout))
}

func pingDaemon() error {
	_, err := pingDaemonResponse()
	return err
}

func pingDaemonUntil(deadline time.Time) error {
	var resp PingResponse
	return callDaemonNoEnsureBefore("Ping", PingRequest{}, &resp, deadline, true)
}

// pingDaemonResponse pings the daemon and returns its full reply, so callers
// that need the reported version (`af doctor`'s skew check) read it from the
// same probe that establishes liveness. Never ensures a daemon: doctor is
// read-only and must not spawn the thing it is diagnosing.
func pingDaemonResponse() (PingResponse, error) {
	var resp PingResponse
	err := callDaemonNoEnsure("Ping", PingRequest{}, &resp)
	return resp, err
}

func callDaemonNoEnsure(method string, req any, resp any) error {
	return callDaemonNoEnsureUntil(method, req, resp, time.Time{})
}

type daemonCallAttempt struct {
	err            error
	requestStarted bool
}

// callDaemonNoEnsureUntil bounds only the retry dial. Once a daemon accepts the
// RPC, handler execution keeps its historical method-specific lifetime: session
// creation and other legitimate operations may outlive the admission window.
func callDaemonNoEnsureUntil(method string, req any, resp any, deadline time.Time) error {
	return callDaemonNoEnsureAttemptBefore(method, req, resp, deadline, false).err
}

func callDaemonNoEnsureBefore(method string, req any, resp any, deadline time.Time, boundRPC bool) error {
	return callDaemonNoEnsureAttemptBefore(method, req, resp, deadline, boundRPC).err
}

// callDaemonNoEnsureAttemptUntil retains whether net/rpc started the request.
// A failed dial proves that the handler never ran and is therefore the only
// transport failure callDaemon may replay. Once Client.Call starts, a lost
// response is ambiguous: the handler may already have committed its mutation.
func callDaemonNoEnsureAttemptUntil(method string, req any, resp any, deadline time.Time) daemonCallAttempt {
	return callDaemonNoEnsureAttemptBefore(method, req, resp, deadline, false)
}

func callDaemonNoEnsureAttemptBefore(method string, req any, resp any, deadline time.Time, boundRPC bool) daemonCallAttempt {
	socketPath, err := DaemonSocketPath()
	if err != nil {
		return daemonCallAttempt{err: err}
	}
	dialTimeout := daemonDialTimeout
	if !deadline.IsZero() {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return daemonCallAttempt{err: daemonAdmissionDeadlineError()}
		}
		if remaining < dialTimeout {
			dialTimeout = remaining
		}
	}
	conn, err := net.DialTimeout("unix", socketPath, dialTimeout)
	if err != nil {
		return daemonCallAttempt{err: err}
	}
	if boundRPC && !deadline.IsZero() {
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return daemonCallAttempt{err: err}
		}
	}
	client := rpc.NewClient(conn)
	defer client.Close()
	if err := client.Call(controlServiceName+"."+method, req, resp); err != nil {
		// An erroring handler sends NO response body, so the envelope below
		// never runs for handlers that answer with an error -- the task
		// mutations do. Recognise an older daemon's committed marker here so a
		// new CLI does not read "failed" and retry a durable task change into a
		// duplicate. Skew-only; see committedFromLegacyRPCError.
		if committed := committedFromLegacyRPCError(err); committed != nil {
			return daemonCallAttempt{err: committed, requestStarted: true}
		}
		return daemonCallAttempt{err: lifecycleRefusalFromRPCError(err), requestStarted: true}
	}
	// A committed mutation answers OK and reports itself in the response
	// envelope: net/rpc reduces a concrete error to rpc.ServerError and keeps
	// only its string, so the marker cannot ride in the error. Read once,
	// generically, for any response embedding MutationOutcome — which replaced
	// reconstructing it from per-method message prefixes (#3036).
	if carrier, ok := resp.(interface {
		CommittedOutcome() (bool, string)
	}); ok {
		if committed, warning := carrier.CommittedOutcome(); committed {
			return daemonCallAttempt{
				err:            &rpcMutationCommittedError{err: errors.New(warning)},
				requestStarted: true,
			}
		}
	}
	return daemonCallAttempt{requestStarted: true}
}

// committedPrefixes are the wire strings a pre-#3036 daemon uses to mark a
// durable-but-incomplete task mutation. This is NOT the deleted per-method
// classifier: it is one shared, method-agnostic check over the SAME shared
// vocabulary, reached only when no response body exists to carry the envelope.
// Delete it once the oldest supported daemon reports through the envelope.
var committedPrefixes = []string{
	taskAddCommittedErrorPrefix,
	taskUpdateCommittedErrorPrefix,
	taskRemoveCommittedErrorPrefix,
}

// committedFromLegacyRPCError recognises an older daemon's committed outcome,
// which arrives as a flattened rpc.ServerError with no structure left (#2512).
func committedFromLegacyRPCError(err error) error {
	if err == nil {
		return nil
	}
	var srv rpc.ServerError
	if !errors.As(err, &srv) {
		return nil
	}
	for _, prefix := range committedPrefixes {
		if strings.HasPrefix(string(srv), prefix) {
			return &rpcMutationCommittedError{err: err}
		}
	}
	return nil
}

type rpcMutationCommittedError struct{ err error }

var _ apiproto.MutationCommittedError = (*rpcMutationCommittedError)(nil)

func (e *rpcMutationCommittedError) Error() string           { return e.err.Error() }
func (e *rpcMutationCommittedError) Unwrap() error           { return e.err }
func (e *rpcMutationCommittedError) MutationCommitted() bool { return true }
