package daemon

import (
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/stretchr/testify/require"
)

func TestDaemonLifecycleNormalReadinessBarrier(t *testing.T) {
	lifecycle, err := newDaemonLifecycle("", "127.0.0.1:8443", "")
	require.NoError(t, err)

	initial := lifecycle.snapshot()
	require.Equal(t, DaemonPhaseWarming, initial.phase)
	require.Len(t, initial.bootID, daemonBootIDBytes*2)
	require.Empty(t, initial.transactionID)
	require.True(t, initial.listeners.TCPConfigured)
	require.Equal(t, "127.0.0.1:8443", initial.listeners.TCPListenAddr)
	require.False(t, initial.listeners.PreviewConfigured, "an empty preview_listen_addr configures no preview listener")
	require.Error(t, lifecycle.markReady(), "liveness must not become readiness before restore")

	lifecycle.markRestoreComplete()
	require.Equal(t, DaemonPhaseWarming, lifecycle.snapshot().phase,
		"restore alone is not the daemon's full operational barrier")
	require.NoError(t, lifecycle.markReady())
	require.Equal(t, DaemonPhaseReady, lifecycle.snapshot().phase)
}

func TestUpgradeProbationErrorIsTypedAndRetryable(t *testing.T) {
	err := errDaemonUpgradeProbation("transaction-2212")
	require.True(t, IsDaemonUpgradeProbationErr(err))
	require.True(t, IsDaemonAdmissionRetryable(err))
	require.Contains(t, err.Error(), "transaction-2212")
	require.False(t, IsDaemonUpgradeProbationErr(errDaemonStarting()))
}

func TestDaemonLifecycleProbationCannotSelfAdmit(t *testing.T) {
	const transactionID = "transaction-2212"
	lifecycle, err := newDaemonLifecycle(transactionID, "", "")
	require.NoError(t, err)

	require.True(t, IsDaemonUpgradeProbationErr(lifecycle.mutationAdmissionError()))

	lifecycle.markRestoreComplete()
	require.Equal(t, DaemonPhaseUpgradeProbation, lifecycle.snapshot().phase)
	require.Error(t, lifecycle.markReady(),
		"a candidate must not grade itself ready while admission is closed")
	require.True(t, IsDaemonUpgradeProbationErr(lifecycle.mutationAdmissionError()))
	require.Equal(t, transactionID, lifecycle.snapshot().transactionID)
}

func TestRunDaemonReportsReadyAtOperationalBarrier(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	cfg := config.DefaultConfig()
	cfg.ListenAddr = ""

	runDone := make(chan error, 1)
	go func() { runDone <- RunDaemon(cfg) }()
	stopped := false
	defer func() {
		if stopped {
			return
		}
		var resp ShutdownResponse
		_ = callDaemonNoEnsure("Shutdown", ShutdownRequest{}, &resp)
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Errorf("daemon did not stop during cleanup")
		}
	}()

	ready := waitForDaemonPhase(t, DaemonPhaseReady)
	require.Empty(t, ready.TransactionID)
	require.NotEmpty(t, ready.BootID)
	require.True(t, ready.Listeners.HTTPUnixBound)
	require.False(t, ready.Listeners.TCPConfigured)

	var shutdown ShutdownResponse
	require.NoError(t, callDaemonNoEnsure("Shutdown", ShutdownRequest{}, &shutdown))
	select {
	case err := <-runDone:
		require.NoError(t, err)
		stopped = true
	case <-time.After(5 * time.Second):
		t.Fatal("ready daemon did not stop after Shutdown")
	}
}

func TestRunDaemonUpgradeProbationEndToEnd(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	cfg := config.DefaultConfig()
	cfg.ListenAddr = "" // keep this lifecycle test on AF-owned Unix sockets only
	const transactionID = "transaction-e2e-2212"

	runDone := make(chan error, 1)
	go func() { runDone <- runDaemon(cfg, transactionID) }()
	stopped := false
	defer func() {
		if stopped {
			return
		}
		var resp ShutdownResponse
		_ = callDaemonNoEnsure("Shutdown", ShutdownRequest{}, &resp)
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Errorf("probationary daemon did not stop during cleanup")
		}
	}()

	probation := waitForDaemonPhase(t, DaemonPhaseUpgradeProbation)
	require.Equal(t, transactionID, probation.TransactionID)
	require.NotEmpty(t, probation.BootID)
	require.True(t, probation.Listeners.HTTPUnixBound)
	require.False(t, probation.Listeners.TCPConfigured)

	// Read-only restored state remains available, while a mutation is rejected
	// before it can validate or touch its zero-valued request.
	var snapshot SnapshotResponse
	require.NoError(t, callDaemonNoEnsure("Snapshot", SnapshotRequest{}, &snapshot))
	var create CreateSessionResponse
	err := callDaemonNoEnsure("CreateSession", CreateSessionRequest{}, &create)
	require.True(t, IsDaemonUpgradeProbationErr(err), "mutation error = %v", err)

	health := Health()
	require.NoError(t, health.PingErr)
	require.Equal(t, DaemonPhaseUpgradeProbation, health.Phase)
	require.Equal(t, transactionID, health.TransactionID)

	var shutdown ShutdownResponse
	require.NoError(t, callDaemonNoEnsure("Shutdown", ShutdownRequest{}, &shutdown))
	select {
	case err := <-runDone:
		require.NoError(t, err)
		stopped = true
	case <-time.After(5 * time.Second):
		t.Fatal("probationary daemon did not stop after Shutdown")
	}
}

// tcpDisabledConfig is DefaultConfig with the TCP listener off. A test that runs
// a daemon without exercising the network listener must never bind the shipped
// 127.0.0.1:8443 default on a shared runner: a held port flakes the bind, and a
// free one squats the real daemon's address for the test's lifetime (#6625).
func tcpDisabledConfig() *config.Config {
	cfg := config.DefaultConfig()
	cfg.ListenAddr = ""
	return cfg
}

func waitForDaemonPhase(t *testing.T, want DaemonPhase) PingResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last PingResponse
	var lastErr error
	for time.Now().Before(deadline) {
		last, lastErr = pingDaemonResponse()
		if lastErr == nil && last.Phase == want {
			return last
		}
		select {
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("daemon never reached phase %q (last phase %q, error %v)", want, last.Phase, lastErr)
	return PingResponse{}
}

func TestDaemonListenerHealthRecordsBindOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		occupyTCP    bool
		wantTCPBound bool
	}{
		{name: "configured TCP binds", wantTCPBound: true},
		{name: "configured TCP bind fails", occupyTCP: true, wantTCPBound: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
			cfg := config.DefaultConfig()
			cfg.ListenAddr = "127.0.0.1:0"
			var occupied net.Listener
			if tc.occupyTCP {
				var err error
				occupied, err = net.Listen("tcp", cfg.ListenAddr)
				require.NoError(t, err)
				t.Cleanup(func() { _ = occupied.Close() })
				cfg.ListenAddr = occupied.Addr().String()
			}

			manager, err := NewManager(cfg)
			require.NoError(t, err)
			closeHTTP, err := startHTTPServer(manager, newTaskScheduler(), newWatcherSupervisor())
			require.NoError(t, err, "the Unix HTTP surface remains available when TCP fails")

			var ping PingResponse
			require.NoError(t, (&controlServer{manager: manager}).Ping(PingRequest{}, &ping))
			require.True(t, ping.Listeners.HTTPUnixBound)
			require.True(t, ping.Listeners.TCPConfigured)
			require.Equal(t, cfg.ListenAddr, ping.Listeners.TCPListenAddr)
			require.Equal(t, tc.wantTCPBound, ping.Listeners.TCPBound)
			if tc.wantTCPBound {
				require.NotEmpty(t, ping.Listeners.TCPBoundAddr)
			} else {
				require.Empty(t, ping.Listeners.TCPBoundAddr)
			}

			require.NoError(t, closeHTTP())
			require.NoError(t, (&controlServer{manager: manager}).Ping(PingRequest{}, &ping))
			require.False(t, ping.Listeners.HTTPUnixBound)
			require.False(t, ping.Listeners.TCPBound)
		})
	}
}

// controlMethodPolicies is an exhaustive parity ledger for the net/rpc method
// set. Reflection makes a newly exported handler fail this test until its
// admission class is chosen; the mutation loop then invokes every classified
// mutation under probation, so a handler that forgets the gate fails before it
// can become a production bypass.
type probationPolicy uint8

const (
	allowedDuringProbation probationPolicy = iota
	blockedDuringProbation
)

var controlMethodPolicies = map[string]probationPolicy{
	"AddTask":        blockedDuringProbation,
	"ArchiveSession": blockedDuringProbation,
	"CloseTab":       blockedDuringProbation,
	// Settles the replacement fence, lifts startup-unknown, and retires the
	// durable mission in one commit (#4429) — a mutation of the candidate under
	// validation like every other write.
	"ConfirmHandoffDelivery": blockedDuringProbation,
	"CreateSession":          blockedDuringProbation,
	// CheckHost looks read-only (it creates nothing on the host) and is NOT
	// admitted, unlike ListBackends and the other lookups. A lookup answers from
	// state the daemon already holds; this one acts on the outside world as the
	// operator: it opens ssh connections to their hosts, and under the accept-new
	// posture it appends the host's key to the af-owned known_hosts in the shared
	// home (prepareSSHHostKeyStore). A candidate under validation may be rolled
	// back, and a rolled-back daemon must not leave behind trust decisions or
	// readiness verdicts it learned while unproven. A refusal here costs a retry
	// once probation releases; the readiness cache is only advisory until then,
	// and the supervisor's refresh timer stands down for the same window.
	"CheckHost": blockedDuringProbation,
	// ResetPushTrust clears the operator's durable push-credential taints (#5571
	// W7.8): a trust decision a rolled-back candidate must not have made.
	"ResetPushTrust":           blockedDuringProbation,
	"CreateTab":                blockedDuringProbation,
	"DeleteProject":            blockedDuringProbation,
	"DeliverPrompt":            blockedDuringProbation,
	"ForgetSessionRecord":      blockedDuringProbation,
	"HandoffSession":           blockedDuringProbation,
	"HandoffSessionV2":         blockedDuringProbation,
	"HandoffSessionBackend":    blockedDuringProbation,
	"KillSession":              blockedDuringProbation,
	"PauseStatusPoll":          blockedDuringProbation,
	"ReapConfigAgent":          blockedDuringProbation,
	"RegisterProject":          blockedDuringProbation,
	"ReloadTasks":              blockedDuringProbation,
	"RemoveTask":               blockedDuringProbation,
	"RestartTask":              blockedDuringProbation,
	"RenameTab":                blockedDuringProbation,
	"ReorderTab":               blockedDuringProbation,
	"RestoreArchived":          blockedDuringProbation,
	"RestoreSession":           blockedDuringProbation,
	"ResumeFromLimit":          blockedDuringProbation,
	"ResumeStatusPoll":         blockedDuringProbation,
	"PasteImage":               blockedDuringProbation,
	"SendPrompt":               blockedDuringProbation,
	"SetAttention":             blockedDuringProbation,
	"ReparentSession":          blockedDuringProbation,
	"SetConfigValue":           blockedDuringProbation,
	"SetConversation":          blockedDuringProbation,
	"FollowClaudeConversation": blockedDuringProbation,
	"UnsetConfigValue":         blockedDuringProbation,
	"SpawnConfigAgent":         blockedDuringProbation,
	"RebindProject":            blockedDuringProbation,
	"SetProjectColor":          blockedDuringProbation,
	"RebindProjectGuarded":     blockedDuringProbation,
	// WorkspaceFacts is a read: it asks an already-bound session's agent-server (or
	// the local disk) to run git status, rev-list and for-each-ref over the
	// session's own workspace and reports what it counted. It opens no connection
	// the session does not already hold (unlike CheckHost), writes no state and
	// records no verdict, so there is nothing for a rolled-back daemon to leave
	// behind. A kill confirmation must not have to wait out a probation for the
	// facts it warns with; a refusal would read as "unmeasured", which is the
	// worse answer.
	"WorkspaceFacts": allowedDuringProbation,
	// AccountLogin registers a credential directory in the daemon host's
	// agent-factory home and starts a process on it (#3384). Both halves are
	// mutations of the very candidate an upgrade supervisor is mid-validation on,
	// and the second one is a process that outlives the RPC — so it is blocked
	// during probation like every other write, rather than admitted on the
	// reasoning that a login is "the user's own business". A refusal here costs a
	// retry; an admitted one leaves an interactive pane attached to a daemon that
	// may be about to be rolled back.
	"AccountLogin": blockedDuringProbation,
	// RegisterAccount writes a directory into the daemon host's agent-factory home
	// (#3385), which is a mutation of the candidate under validation like any other
	// write.
	"RegisterAccount": blockedDuringProbation,
	// ListAccounts is a read: a directory listing plus a stat per account, no
	// manager state and nothing an upgrade window is protecting. It sits with
	// ListProjects and ListDirectory for the same reason — the accounts section a
	// client builds out of it must not have to wait on a probation it has no stake
	// in, and a section that cannot read reports "af could not look", which is a
	// worse answer than the true one.
	"ListAccounts": allowedDuringProbation,
	// QuotaReport is a read of the daemon host's session records (#2983): no
	// manager state, nothing an upgrade window is protecting. It sits with
	// ListAccounts for the same reason — the usage section a client builds out
	// of it must not have to wait on a probation it has no stake in, and a
	// section that cannot read reports "af could not look", which is a worse
	// answer than the true one.
	"QuotaReport": allowedDuringProbation,
	// HandoffStatus is a read of the rails file plus resolved config (#6776
	// slice 5): no manager mutation, nothing an upgrade window is protecting —
	// same class as QuotaReport, whose vocabulary its halt state feeds. A
	// status that refuses during probation would read as "af could not look",
	// which is the worse answer.
	"HandoffStatus": allowedDuringProbation,
	// HandoffReset clears durable rail records — a mutation of the candidate
	// under validation like every other write. A refusal costs a retry.
	"HandoffReset": blockedDuringProbation,
	"TriggerTask":  blockedDuringProbation,
	"UpdateTask":   blockedDuringProbation,
	// ApplyConfig was allowed during probation on the reasoning that a blocked
	// SetConfigValue kept the file from changing, so an apply could only re-read
	// unchanged bytes. #3231 disproved the premise: pre-#3231 CLIs and hand-edits
	// write config.toml around the gate, and an apply is not inert — it swaps the
	// live config, rebinds listeners, and changes auth posture, mutating the very
	// daemon the supervisor is mid-validation on. Blocked, like the write itself.
	"ApplyConfig": blockedDuringProbation,
	"GetConfig":   allowedDuringProbation,
	// A read of the daemon host's on-disk config provenance (#4803): no
	// manager, no daemon state, nothing an upgrade window is protecting —
	// same class as GetConfig, whose rows it explains.
	"ExplainConfig": allowedDuringProbation,
	"ListBackends":  allowedDuringProbation,
	// CheckSessionMove reads a move's admission and writes nothing (#8656).
	"CheckSessionMove": allowedDuringProbation,
	// A read of the daemon host's directory names (#2788): no manager, no daemon
	// state, nothing an upgrade window is protecting. It sits with ListProjects
	// for the same reason — the Add-project view a client builds out of the two
	// must not have to wait on a probation it has no stake in.
	"ListDirectory":  allowedDuringProbation,
	"ListOnComplete": allowedDuringProbation, // Pure task constants; no manager or protected daemon state.
	"ListPrograms":   allowedDuringProbation,
	"ListProjects":   allowedDuringProbation,
	"ListTasks":      allowedDuringProbation,
	"Ping":           allowedDuringProbation,
	"Preview":        allowedDuringProbation,
	"PreviewSession": allowedDuringProbation,
	// Slice 1 (#5136) is a strictly read-only listing — the same admission
	// class as Snapshot and ListTasks; the mutating --apply lands in the
	// follow-up and must move this back.
	"PruneSessions": allowedDuringProbation,
	// The forget-record twin (#8286) shares PruneSessions' handler, which
	// keeps the same split: dry runs are reads and answer; applies re-enter
	// the mutation gate through requireStateMutationAdmission.
	"PruneSessionsForgetRecord": allowedDuringProbation,
	"ReleaseUpgradeProbation":   allowedDuringProbation,
	"Shutdown":                  allowedDuringProbation,
	"Snapshot":                  allowedDuringProbation,
	// A name suggestion is a best-effort read (no readiness gate), so it answers
	// during probation like the other read-only lookups (#2470).
	"SuggestSessionName": allowedDuringProbation,
	// Proposal reads answer during probation; every route that can commit to the
	// proposal store or change a tab waits like the other mutations.
	"ListProposals":       allowedDuringProbation,
	"GetProposal":         allowedDuringProbation,
	"StartProposal":       blockedDuringProbation,
	"AttachProposal":      blockedDuringProbation,
	"DetachProposal":      blockedDuringProbation,
	"AddProposalDoc":      blockedDuringProbation,
	"RemoveProposalDoc":   blockedDuringProbation,
	"ReadProposalDoc":     blockedDuringProbation,
	"SaveProposalDoc":     blockedDuringProbation,
	"WriteProposalDoc":    blockedDuringProbation,
	"PullProposalChanges": blockedDuringProbation,
	"CheckpointProposal":  blockedDuringProbation,
	// Mail reads answer during probation (same class as the proposal reads:
	// the store is on disk, not in the candidate's memory). SendMail and
	// CheckMail can both mutate the store — an append, and marking handled —
	// so they wait like the other mutations: a candidate under validation
	// must not leave behind mail its rolled-back predecessor never sent.
	"SendMail":  blockedDuringProbation,
	"CheckMail": blockedDuringProbation,
	"ListMail":  allowedDuringProbation,
	"GetMail":   allowedDuringProbation,
	// FinishDispatch mutates twice — the report append and the dispatch
	// close — so it waits like the other mutations (#8235 PR 4).
	"FinishDispatch": blockedDuringProbation,
	// af ask (#8448): asking and answering append to the store; reading a
	// question answers during probation like the other mail reads.
	"AskQuestion":    blockedDuringProbation,
	"AnswerQuestion": blockedDuringProbation,
	"GetQuestion":    allowedDuringProbation,
	"ListQuestions":  allowedDuringProbation,
}

func TestControlServerProbationAdmissionLedger(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	manager, err := newManagerShellForDaemon(config.DefaultConfig(), "ledger-transaction")
	require.NoError(t, err)
	require.NoError(t, manager.RestoreInstances())
	server := &controlServer{
		manager: manager, scheduler: newTaskScheduler(), watchers: newWatcherSupervisor(),
	}

	typ := reflect.TypeOf(server)
	seen := make(map[string]struct{}, typ.NumMethod())
	for i := 0; i < typ.NumMethod(); i++ {
		name := typ.Method(i).Name
		seen[name] = struct{}{}
		_, classified := controlMethodPolicies[name]
		require.Truef(t, classified, "control method %s has no probation admission policy", name)
	}
	for name := range controlMethodPolicies {
		_, exists := seen[name]
		require.Truef(t, exists, "stale probation admission policy for removed method %s", name)
	}

	value := reflect.ValueOf(server)
	for name, policy := range controlMethodPolicies {
		if policy != blockedDuringProbation {
			continue
		}
		t.Run(name, func(t *testing.T) {
			method := value.MethodByName(name)
			require.Equal(t, 2, method.Type().NumIn(), "control RPC signature changed")
			request := reflect.Zero(method.Type().In(0))
			response := reflect.New(method.Type().In(1).Elem())
			result := method.Call([]reflect.Value{request, response})
			require.Len(t, result, 1)
			callErr, _ := result[0].Interface().(error)
			require.True(t, IsDaemonUpgradeProbationErr(callErr),
				"%s reached handler logic instead of the probation gate: %v", name, callErr)
		})
	}
}

func TestHTTPMutationAndInteractiveStreamReturnRetryableProbation(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	manager, err := newManagerShellForDaemon(config.DefaultConfig(), "http-transaction")
	require.NoError(t, err)
	require.NoError(t, manager.RestoreInstances())
	server := &controlServer{manager: manager, scheduler: newTaskScheduler()}
	mux := newHTTPMux(server)

	request := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code)
	var health PingResponse
	dataInto(t, decodeEnvelope(t, recorder), &health)
	require.Equal(t, DaemonPhaseUpgradeProbation, health.Phase)
	require.Equal(t, "http-transaction", health.TransactionID)
	require.NotEmpty(t, health.BootID)

	request = httptest.NewRequest(http.MethodPost, "/v1/SetConfigValue",
		strings.NewReader(`{"key":"auto_update","value":"false"}`))
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Contains(t, recorder.Body.String(), daemonUpgradeProbationErrText)

	// Its unset counterpart, served over HTTP since #3679 so a CLI pointed at a
	// REMOTE daemon can clear a key there. 503 rather than 404 is the whole
	// assertion: 404 would say the route is not registered, and 200 would say the
	// new surface reached config.UnsetGlobalConfigValue around the admission gate
	// the RPC twin sits behind (see the probation ledger above).
	request = httptest.NewRequest(http.MethodPost, "/v1/UnsetConfigValue",
		strings.NewReader(`{"key":"sandbox.ssh"}`))
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Contains(t, recorder.Body.String(), daemonUpgradeProbationErrText)

	request = httptest.NewRequest(http.MethodGet, "/v1/sessions/session-id/stream", nil)
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Contains(t, recorder.Body.String(), daemonUpgradeProbationErrText)

	request = httptest.NewRequest(http.MethodGet, webtabPathPrefix+"session-id/tab-id/", nil)
	recorder = httptest.NewRecorder()
	mux.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Contains(t, recorder.Body.String(), "Validating upgrade")
}
