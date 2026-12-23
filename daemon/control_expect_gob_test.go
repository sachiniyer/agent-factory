package daemon

import (
	"bytes"
	"encoding/gob"
	"errors"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/task"
)

type committedTaskRPC struct{}

func (committedTaskRPC) AddTask(_ AddTaskRequest, resp *AddTaskResponse) error {
	resp.OK = true
	// Mirrors the real handler since #3036: a committed mutation answers OK and
	// reports itself in the response envelope, because net/rpc would strip a
	// concrete error down to its string.
	resp.record(&mutationCommittedError{err: errors.New(taskAddCommittedErrorPrefix + " simulated")})
	return nil
}

// cleanTaskRPC is the negative control: a server that fails with NOTHING
// committed. The client must not promote it.
type cleanTaskRPC struct{}

func (cleanTaskRPC) AddTask(_ AddTaskRequest, _ *AddTaskResponse) error {
	return errors.New("task add failed before commit")
}

// legacyCommittedTaskRPC is a pre-#3036 daemon: it reports a committed outcome
// by returning an ERROR carrying the shared prefix, with no envelope at all.
type legacyCommittedTaskRPC struct{}

func (legacyCommittedTaskRPC) AddTask(_ AddTaskRequest, _ *AddTaskResponse) error {
	return errors.New(taskAddCommittedErrorPrefix + " simulated reload failure")
}

type accountIgnoringHandoffRPC struct{}

// offBoxIndeterminateHandoffRPC models the daemon's committed off-box
// indeterminate swap (#5945): the host's account could not be established, so
// the daemon asserts NEITHER account (ToAccount stays empty), leaves the row
// fenced, and reports its own accurate warning as a committed outcome — the
// exact wire shape a current daemon produces, and the one the client's
// "older daemon" echo check must not misread.
type offBoxIndeterminateHandoffRPC struct{}

type unsupportedAccountHandoffRPC struct {
	handoffCalls int
}

type committedResumeRPC struct{}

func (committedResumeRPC) ResumeFromLimit(_ ResumeFromLimitRequest, resp *ResumeFromLimitResponse) error {
	resp.OK = true
	resp.MutationOutcome.record(&mutationCommittedError{err: errors.New("mission delivered; settlement pending")})
	return nil
}

func (accountIgnoringHandoffRPC) Ping(_ PingRequest, resp *PingResponse) error {
	resp.OK = true
	resp.AccountHandoff = true
	return nil
}

func (accountIgnoringHandoffRPC) HandoffSessionV2(_ HandoffSessionRequest, resp *HandoffSessionResponse) error {
	*resp = HandoffSessionResponse{OK: true, From: "claude", To: "codex"}
	return nil
}

func (offBoxIndeterminateHandoffRPC) Ping(_ PingRequest, resp *PingResponse) error {
	resp.OK = true
	resp.AccountHandoff = true
	return nil
}

func (offBoxIndeterminateHandoffRPC) HandoffSessionV2(_ HandoffSessionRequest, resp *HandoffSessionResponse) error {
	// Mirrors handoffAccountOffBox's indeterminate arm: a zero response (no
	// ToAccount) whose committed outcome carries the daemon's warning.
	resp.MutationOutcome.record(&mutationCommittedError{err: errors.New("the host's account could not be established after the swap; the row stays fenced until a daemon restart reconciles the swap or `af sessions kill` removes it")})
	return nil
}

func (s *unsupportedAccountHandoffRPC) Ping(_ PingRequest, resp *PingResponse) error {
	resp.OK = true
	resp.AccountHandoff = true
	return nil
}

func (s *unsupportedAccountHandoffRPC) HandoffSession(_ HandoffSessionRequest, resp *HandoffSessionResponse) error {
	s.handoffCalls++
	*resp = HandoffSessionResponse{OK: true, From: "claude", To: "codex"}
	return nil
}

// TestControlClientPreservesMutationCommittedOutcome crosses a real isolated
// net/rpc socket. net/rpc normally flattens the server error to rpc.ServerError;
// the client must restore the definite committed outcome without classifying
// unrelated transport or application failures as committed.
// serveControlRPC points the control client at a private socket under its own
// AGENT_FACTORY_HOME and serves handler on it. The accept loop is a LOOP on
// purpose: a single-shot Accept leaves the socket dialable but unattended, so a
// second call blocks on read until the package-wide test timeout instead of
// failing — which is exactly how the first version of this test hung CI.
func serveControlRPC(t *testing.T, handler any) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	socketPath, err := DaemonSocketPath()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(socketPath), 0o755))

	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	server := rpc.NewServer()
	require.NoError(t, server.RegisterName(controlServiceName, handler))
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go server.ServeConn(conn)
		}
	}()
}

func TestControlClientPreservesMutationCommittedOutcome(t *testing.T) {
	serveControlRPC(t, committedTaskRPC{})

	err := callDaemonNoEnsure("AddTask", AddTaskRequest{}, &AddTaskResponse{})
	require.Error(t, err)
	type committedOutcome interface{ MutationCommitted() bool }
	var outcome committedOutcome
	require.True(t, errors.As(err, &outcome) && outcome.MutationCommitted(),
		"the control client must preserve the server's definite committed outcome: %T: %v", err, err)
}

func TestControlClientPreservesCommittedResumeWarning(t *testing.T) {
	serveControlRPC(t, committedResumeRPC{})

	var resp ResumeFromLimitResponse
	err := callDaemonNoEnsure("ResumeFromLimit", ResumeFromLimitRequest{Title: "worker"}, &resp)
	require.Error(t, err)
	require.True(t, isMutationCommitted(err), "delivered retry must remain classified across net/rpc: %T: %v", err, err)
	require.Contains(t, err.Error(), "settlement pending")
	require.True(t, resp.OK)
}

// TestControlClientDoesNotInventCommittedOutcome is the negative control, and it
// runs as its OWN test rather than a subtest: it needs a different
// AGENT_FACTORY_HOME, and the earlier version set an env var
// (`AF_DAEMON_SOCKET`) that NOTHING in the tree reads, so it silently dialled the
// other test's socket and hung rather than asserting anything.
func TestControlClientDoesNotInventCommittedOutcome(t *testing.T) {
	serveControlRPC(t, cleanTaskRPC{})

	cleanErr := callDaemonNoEnsure("AddTask", AddTaskRequest{}, &AddTaskResponse{})
	require.Error(t, cleanErr)
	require.Contains(t, cleanErr.Error(), "task add failed before commit",
		"the test must reach the clean-failure handler, not some other socket")
	type committedOutcome interface{ MutationCommitted() bool }
	var promoted committedOutcome
	assert.False(t, errors.As(cleanErr, &promoted),
		"an outcome with nothing committed must not be promoted: %T: %v", cleanErr, cleanErr)
}

// TestControlClientClassifiesLegacyCommittedRPCError pins the skew path: the
// task handlers answer with an ERROR, so net/rpc sends no body and an OLDER
// daemon's committed marker survives only as a flattened rpc.ServerError.
func TestControlClientClassifiesLegacyCommittedRPCError(t *testing.T) {
	serveControlRPC(t, legacyCommittedTaskRPC{})

	err := callDaemonNoEnsure("AddTask", AddTaskRequest{}, &AddTaskResponse{})
	require.Error(t, err)
	require.True(t, isMutationCommitted(err),
		"an older daemon's committed task failure read as an ordinary one; a retry would duplicate the task: %T: %v", err, err)
}

func TestControlClientClassifiesIgnoredHandoffAccountAsCommitted(t *testing.T) {
	serveControlRPC(t, accountIgnoringHandoffRPC{})

	resp, err := HandoffSession(HandoffSessionRequest{To: "codex", Account: "personal"})
	require.Equal(t, "codex", resp.To)
	require.ErrorContains(t, err, "did not honor")
	require.ErrorContains(t, err, "credential identity is unknown")
	require.NotContains(t, err.Error(), "ambient identity")
	require.True(t, isMutationCommitted(err),
		"an older daemon already restarted the runtime, so the compatibility mismatch is committed: %T: %v", err, err)
}

// TestControlClientSurfacesOffBoxIndeterminateSwapWarningAlone pins the
// committed off-box indeterminate shape (#5945): a current daemon that tried
// the requested account but could not establish the host's state answers with
// a committed outcome carrying its accurate warning and NO to_account echo. The
// client must surface that warning alone — not append the "older daemon did not
// honor the requested account" mismatch, which is false here (the daemon served
// HandoffSessionV2 and attempted the account; the outcome is unknown, not
// refused) and contradicts the daemon's own warning in the same message.
func TestControlClientSurfacesOffBoxIndeterminateSwapWarningAlone(t *testing.T) {
	serveControlRPC(t, offBoxIndeterminateHandoffRPC{})

	resp, err := HandoffSession(HandoffSessionRequest{To: "claude", Account: "personal"})
	require.Error(t, err)
	require.True(t, isMutationCommitted(err),
		"a committed off-box indeterminate swap must remain classified committed: %T: %v", err, err)
	require.Contains(t, err.Error(), "host's account could not be established")
	require.NotContains(t, err.Error(), "did not honor")
	require.NotContains(t, err.Error(), "older daemon")
	require.NotContains(t, err.Error(), "credential identity is unknown")
	require.Empty(t, resp.ToAccount, "the indeterminate swap asserts neither account")
}

func TestControlClientRefusesTargetOnlyHandoffBeforeUnsupportedDaemonMutates(t *testing.T) {
	handler := &unsupportedAccountHandoffRPC{}
	serveControlRPC(t, handler)

	_, err := HandoffSession(HandoffSessionRequest{To: "codex"})
	require.ErrorContains(t, err, "account-aware handoff")
	require.Zero(t, handler.handoffCalls,
		"a legacy mutation must stay untouched even when that daemon's health response advertised support")
}

// The control socket is net/rpc with gob encoding, and gob ELIDES zero-valued
// fields. That is what made *T optional fields silently arrive as nil in #1700,
// so any new optional RPC field has to be shown surviving the round trip rather
// than assumed to.
//
// The load-bearing case is {Enforce: true, ProjectPath: ""} — "I authorized this
// task while it was unbound". ProjectPath is the zero string and gets elided on
// the wire, so the receiver reconstructs it from ITS zero value. That is only
// safe because the field is a plain string whose zero value is the value sent;
// a *string would have arrived nil and turned the check off silently.
func TestProjectExpectationSurvivesGob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		expect task.ProjectExpectation
	}{
		{"no expectation", task.ProjectExpectation{}},
		{"bound project", task.ProjectExpectation{Enforce: true, ProjectPath: "/repos/alpha"}},
		{"enforced but unbound", task.ProjectExpectation{Enforce: true, ProjectPath: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			require.NoError(t, gob.NewEncoder(&buf).Encode(RemoveTaskRequest{ID: "a1b2c3d4", Expect: tc.expect}))

			var got RemoveTaskRequest
			require.NoError(t, gob.NewDecoder(&buf).Decode(&got))
			assert.Equal(t, tc.expect, got.Expect, "the expectation must survive the control socket intact")
		})
	}
}

// TestProjectExpectationGobSkewDefaultsToNoCheck pins the version-skew shape: a
// NEW client sending Expect to an OLD daemon that has no such field, and an OLD
// client sending none to a new daemon. The latter must decode as "no
// expectation" rather than as an enforced empty one, which would refuse every
// bound task.
func TestProjectExpectationGobSkewDefaultsToNoCheck(t *testing.T) {
	type oldRemoveTaskRequest struct{ ID string }

	var buf bytes.Buffer
	require.NoError(t, gob.NewEncoder(&buf).Encode(oldRemoveTaskRequest{ID: "a1b2c3d4"}))

	var got RemoveTaskRequest
	require.NoError(t, gob.NewDecoder(&buf).Decode(&got))
	assert.Equal(t, "a1b2c3d4", got.ID)
	assert.False(t, got.Expect.Enforce, "an older client's request must decode as no expectation, not an enforced empty one")
	require.NoError(t, got.Expect.Verify(task.Task{ID: "a1b2c3d4", ProjectPath: "/repos/alpha"}),
		"no expectation must not refuse a bound task")
}
