package session

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Account handoff for a session on a listed host (#5571 W7.6).

const credFile = ".credentials.json"

// workCred/altCred mint structurally valid .credentials.json refreshes of the
// fixture's two claude accounts — the same account identity each time,
// rotating token — so the write-back's content gate passes exactly what a real
// refresh carries and refuses everything else (fakeClaudeCred lives in
// sandbox_account_test.go).
func workCred(token string) string { return fakeClaudeCred(token, "acct-work") }
func altCred(token string) string  { return fakeClaudeCred(token, "acct-alt") }

var (
	secretWork = workCred("tok-work")
	secretAlt  = altCred("tok-alt")
)

// acctSwapServer is the sandbox's agent-server, as far as the rotation goes: it
// runs the REAL scope rotation (newScopeRotation / rotate) on the host directory,
// and records what the host looked like at the moment the agent would have been
// stopped.
type acctSwapServer struct {
	AgentServer
	live   string
	can    bool
	canErr error
	// scoped advertises "account-swap-scoped-stage" on /v1/health (#7793): a
	// server that speaks the scoped staging protocol. A request's scoped_stage
	// flag is honored only when the server itself advertises the protocol —
	// an old server ignores it and always rotates the shared .next. scopedErr
	// is the health read failing: the daemon must not mistake it for a
	// missing feature.
	scoped     bool
	scopedErr  error
	lastScoped bool
	// atSend runs when a swap request arrives — before it is held, lost, or
	// run — so a test can assert what was durably true before the request
	// crossed (#7793: the in-flight record is written first).
	atSend    func(swapID string)
	failAfter error // returned after a successful rotation, to exercise restore
	// loseResponse is a transport failure AFTER the host rotated: the work is done
	// and the answer is lost. loseBefore is one before anything ran. afterRotate
	// lets a test damage the host between the two.
	loseResponse, loseBefore error
	afterRotate              func()
	statusErr                error
	// wrapAnswered wraps an error the swap itself returned (an agent-server
	// answer, not a lost transport) as *agentAnsweredError, the way the real
	// remote transport does, so swapOutcomeIndeterminate resolves it on the
	// marker rather than treating it as a lost call.
	wrapAnswered bool
	// anonymous drops the id from every status answer: the shape a pre-identity
	// agent-server speaks, whose outcomes can never be attributed to a swap
	// (#7773).
	anonymous bool
	// delayedAtStatusCall is the reconcile's status read after which the lost
	// request lands late — run under the same id the daemon sent, inside the
	// recorder exactly as the late arrival would be (#7773).
	delayedAtStatusCall int
	// holdNext keeps the next N swap requests parked without running them —
	// the shape of a POST still in transit or queued on the agent-server's
	// operation lock across the reconcile's reads (#7773 R1). runHeldSwap
	// lands one later, against whatever scope is staged then.
	holdNext int
	held     []string
	// rotateGate, when non-nil, holds a running swap open between the staged
	// scope's checks and the rotation itself: the seam for a discard arriving
	// while a rotation is in flight (#7773 R2). rotateWaiting signals the
	// swap is parked there.
	rotateGate    chan struct{}
	rotateWaiting chan struct{}
	// discardWaiting is closed when a discard call arrives — before it takes
	// the lock — and beforeDiscard, when non-nil, holds the call outside the
	// lock: the seams that let a test decide which of a rotation and a
	// discard reaches the serialization first (#7773 R2).
	discardWaiting, beforeDiscard chan struct{}
	// discardGate, when non-nil, holds the serialized discard open inside its
	// lock: the seam for a rotation arriving while the discard runs.
	discardGate    chan struct{}
	discardStarted chan struct{}
	// delayedInBackground makes the delayed request land in its own goroutine
	// rather than inside the status call — the late arrival contends for the
	// lock exactly as a real one would.
	delayedInBackground bool
	statusCalls         int
	rec                 accountSwapRecorder
	calls               int
	lastID              string
	atCall              struct{ live, next string }
}

func (s *acctSwapServer) CanSwapAccount() (bool, error) { return s.can, s.canErr }

// ScopedStageAccountSwap is the server's /v1/health answer for the scoped
// staging protocol (#7793): definite answers only — an error is the read
// failing, never a missing feature.
func (s *acctSwapServer) ScopedStageAccountSwap() (bool, error) {
	// A pre-identity server predates the protocol: it answers every
	// feature the same way — with nothing.
	return s.scoped && !s.anonymous, s.scopedErr
}

// stagedDir is where THIS request's stage landed: the scoped path when the
// negotiated protocol says so, the shared .next spelling otherwise. An old
// server ignores the request flag, so it applies only on a server that
// advertises the protocol.
func (s *acctSwapServer) stagedDir(id string) string {
	if s.scoped && !s.anonymous && s.lastScoped {
		return stagedScopeDir(s.live, id)
	}
	return s.live + accountNextSuffix
}

func (s *acctSwapServer) AccountSwapStatus() (string, string, string, error) {
	s.statusCalls++
	if s.statusErr != nil {
		return "", "", "", s.statusErr
	}
	o, p, id := s.rec.status()
	if s.anonymous {
		id = "" // a pre-identity server answers with no id
	}
	if s.delayedAtStatusCall == s.statusCalls {
		if s.delayedInBackground {
			go s.runDelayedSwap()
		} else {
			s.runDelayedSwap()
		}
	}
	return o, p, id, nil
}

// runDelayedSwap is the lost request landing late: the same id the daemon sent,
// run against the host now — inside the recorder, exactly as the late arrival
// would be.
func (s *acctSwapServer) runDelayedSwap() {
	_, _ = s.rec.run(s.lastID, func() (string, error) { return s.swap(s.lastID) })
}

// runHeldSwap lands a request that stayed queued through the reconcile — under
// its own id, against whatever scope is staged on the host NOW (#7773 R1).
func (s *acctSwapServer) runHeldSwap(i int) (string, error) {
	return s.rec.run(s.held[i], func() (string, error) { return s.swap(s.held[i]) })
}

// DiscardAccountNext is the serialized staged-scope discard of #7773 R2: on a
// pre-identity server the route does not exist; on this one it removes the
// staged scope under the swap's own lock and tombstones the swap's id, so a
// request still queued can never commit.
func (s *acctSwapServer) DiscardAccountNext(swapID string) error {
	if s.anonymous {
		// The bare-404 route absence a pre-identity server answers, the same
		// shape errAgentRouteMissing classifies on the wire.
		return fmt.Errorf("remote agent-server: POST /v1/agent/swap-account-discard: %w", errAgentRouteMissing)
	}
	if s.discardWaiting != nil {
		close(s.discardWaiting)
		s.discardWaiting = nil
	}
	if s.beforeDiscard != nil {
		<-s.beforeDiscard
	}
	// rec.mu plays both the recorder's own lock and the server's operation
	// lock here: the swap holds it for its whole run, so the discard can never
	// interleave with a rotation — it runs strictly before or after one.
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if swapID != "" {
		s.rec.cancelled = swapID
	}
	if s.discardStarted != nil {
		close(s.discardStarted)
		s.discardStarted = nil
	}
	if s.discardGate != nil {
		<-s.discardGate
	}
	// The same binding rule production applies (#7788): only the stage bound
	// to THIS swap is removed, an unreadable marker is a failure, and an
	// anonymous stage is removable — never silently left. And like the real
	// server's serialized discard (#7793) it probes both spellings: the
	// request cannot say which staging protocol the pair negotiated, and the
	// marker is what keeps another swap's stage safe.
	paths := []string{s.live + accountNextSuffix}
	if swapID != "" {
		paths = append(paths, stagedScopeDir(s.live, swapID))
	}
	for _, next := range paths {
		if _, statErr := os.Lstat(next); errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if dErr := discardAccountNextBound(next, swapID); dErr != nil {
			return dErr
		}
	}
	// The stage is provably gone, so the tombstone publishes as this swap's
	// own terminal verdict — replayable by a daemon whose record clear was
	// lost (#7793), exactly like the real server's noteStagedDiscarded.
	s.rec.refuseLocked(swapID)
	// The real server's discardStaged + noteStagedDiscarded persist the
	// tombstone when a store is installed (#7793): mirror that here so a
	// fixture whose recorder is backed by a store survives its own restart
	// the way the real agent-server does. A no-op when no store is set.
	s.rec.persistLocked()
	return nil
}

// SwapAccountInPlace records the terminal outcome the way the real server does,
// under the swap's own identity, and may then lose the response. scopedStage is
// the request's staging-protocol flag: a server that advertises the protocol
// honors it; one that does not ignores it and always rotates .next.
func (s *acctSwapServer) SwapAccountInPlace(swapID string, scopedStage bool) (string, error) {
	s.lastScoped = scopedStage
	s.lastID = swapID
	if s.atSend != nil {
		s.atSend(swapID)
	}
	if s.holdNext > 0 {
		s.holdNext--
		s.held = append(s.held, swapID)
		s.calls++
		return "", errors.New("remote agent-server: POST /v1/agent/swap-account: the request never completed")
	}
	if s.loseBefore != nil {
		s.calls++
		return "", s.loseBefore
	}
	prog, err := s.rec.run(swapID, func() (string, error) { return s.swap(swapID) })
	if err == nil && s.loseResponse != nil {
		return "", s.loseResponse
	}
	if err != nil && s.wrapAnswered {
		return "", &agentAnsweredError{err: err}
	}
	return prog, err
}

func (s *acctSwapServer) swap(id string) (string, error) {
	s.calls++
	s.atCall.live = readOrEmpty(filepath.Join(s.live, credFile))
	s.atCall.next = readOrEmpty(filepath.Join(s.stagedDir(id), credFile))
	rot, err := newScopeRotation(tmux.ProgramClaude, id, s.scoped && !s.anonymous && s.lastScoped)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errStageNotMine, err)
	}
	if s.rotateWaiting != nil {
		close(s.rotateWaiting)
		s.rotateWaiting = nil
	}
	if s.rotateGate != nil {
		<-s.rotateGate
	}
	if err := rot.rotate(); err != nil {
		return "", err
	}
	if s.afterRotate != nil {
		s.afterRotate()
	}
	if s.failAfter != nil {
		if rbErr := rot.restore(); rbErr != nil {
			return "", errors.Join(s.failAfter, rbErr)
		}
		return "", s.failAfter
	}
	return "claude", nil
}

func readOrEmpty(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

type swapFixture struct {
	inst             *Instance
	w                *sandboxWorkspace
	srv              *acctSwapServer
	dir              string // the session dir on the "host"
	workReg, altReg  string // registry credential files
	shellCalls       *[]string
	stagedSecretSeen *string
	// persisted is the sequence of in-flight records the fixture's durable
	// write captured — the proof a record was written, and when (#7793).
	persisted *[]*InFlightOffBoxSwapData
}

// stubAccountSwapID makes the fixture's minted swap ids deterministic —
// "test-swap-1", "test-swap-2", ... per fixture — so a test can name the
// per-swap path its stage lives at (#7793): staging writes account.next.<id>,
// and the anonymous account.next is never produced by an identified swap.
func stubAccountSwapID(t *testing.T) {
	t.Helper()
	n := 0
	old := accountSwapID
	accountSwapID = func() (string, error) {
		n++
		return fmt.Sprintf("test-swap-%d", n), nil
	}
	t.Cleanup(func() { accountSwapID = old })
}

func newSwapFixture(t *testing.T) *swapFixture {
	t.Helper()
	f := newListedFixture(t, oneListedHost)
	home := os.Getenv("AGENT_FACTORY_HOME")
	altDir, err := agentaccount.Register(home, tmux.ProgramClaude, "alt")
	require.NoError(t, err)
	workReg, altReg := filepath.Join(f.accountDir, credFile), filepath.Join(altDir, credFile)
	require.NoError(t, os.WriteFile(workReg, []byte(secretWork), 0o600))
	require.NoError(t, os.WriteFile(altReg, []byte(secretAlt), 0o600))

	dir := t.TempDir()
	var calls []string
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		calls = append(calls, script)
		return localShell{}.Run(d, script, stdin, combined)
	}
	acct := sessionenv.Account{Agent: tmux.ProgramClaude, Name: "work", Dir: f.accountDir}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target, Program: tmux.ProgramClaude}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w
	calls = nil

	srv := &acctSwapServer{live: w.AccountDir(), can: true, scoped: true}
	t.Setenv("CLAUDE_CONFIG_DIR", w.AccountDir())
	stubAccountSwapID(t)
	inst := &Instance{
		Title: "swap", Path: f.repo, Program: tmux.ProgramClaude, Host: "box1",
		Account: "work", accountAgent: tmux.ProgramClaude,
		backend: &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir}},
		started: true, Tabs: []*Tab{newRemoteAgentTab()},
	}
	inst.agentSrv = srv
	var persisted []*InFlightOffBoxSwapData
	inst.SetOffBoxSwapPersist(func(ii *Instance) error {
		persisted = append(persisted, ii.InFlightOffBoxSwap())
		return nil
	})
	return &swapFixture{inst: inst, w: w, srv: srv, dir: dir, workReg: workReg, altReg: altReg, shellCalls: &calls, persisted: &persisted}
}

// stagedDir is the path the fixture's first minted swap staged at — the only
// place an identified swap's stage ever appears (#7793); stagedDirFor names
// any swap's own path.
func (f *swapFixture) stagedDir() string { return f.stagedDirFor("test-swap-1") }

func (f *swapFixture) stagedDirFor(id string) string {
	// The path the negotiated protocol will stage at — deterministic before
	// or after the request crosses.
	return f.w.nextAccountDirFor(id, f.srv.scoped && !f.srv.anonymous)
}

func (f *swapFixture) hostCred(t *testing.T, scope string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, scope, credFile))
	require.NoError(t, err)
	return string(b)
}

// refreshOnHost is the agent rotating its token inside the live scope: a real
// refresh of whichever account the scope carries NOW — the accountUuid of the
// credential already there, so a refresh minted after a swap (whose spec may
// live on a different workspace than f.w) is still of the account the host
// runs.
func (f *swapFixture) refreshOnHost(t *testing.T, token string) {
	t.Helper()
	cur := f.hostCred(t, "account")
	var cred string
	switch {
	case containsStr(cur, "acct-work"):
		cred = workCred(token)
	case containsStr(cur, "acct-alt"):
		cred = altCred(token)
	default:
		t.Fatalf("refreshOnHost: the live scope's credential carries no fixture account: %q", cur)
	}
	require.NoError(t, os.WriteFile(filepath.Join(f.w.AccountDir(), credFile), []byte(cred), 0o600))
}

func TestSwapOffBoxAccountRotatesTheScopeAndWritesTheOldAccountBack(t *testing.T) {
	wholeCopySync(t)
	f := newSwapFixture(t)
	f.refreshOnHost(t, "work-refreshed-on-host") // the agent rotated A's token before the swap

	res, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)

	// B was staged beside the live scope while A was still the live one: the agent
	// is stopped between the two, never with B under it.
	assert.Equal(t, workCred("work-refreshed-on-host"), f.srv.atCall.live, "A is still live when the agent-server is asked")
	assert.Equal(t, secretAlt, f.srv.atCall.next, "B is staged before the agent is stopped")

	assert.Equal(t, secretAlt, f.hostCred(t, "account"), "the live scope now holds B")
	assert.NoDirExists(t, f.stagedDir())
	assert.NoDirExists(t, f.w.PrevAccountDir(), "nothing of A is left on the host")
	assert.Equal(t, workCred("work-refreshed-on-host"), readOrEmpty(f.workReg), "A's refresh came home before A was removed")
	assert.Equal(t, 1, res.WrittenBack)
	assert.NoError(t, res.CleanupErr)

	acct, auto := f.inst.AccountSelection()
	assert.Equal(t, "alt", acct)
	assert.False(t, auto)
	assert.Equal(t, "alt", f.w.spec.Account.Name)
	assert.Equal(t, "alt", f.inst.currentBackend().(*sshBackend).provisioner.spec.Account.Name)

	// The baseline is now B's: a refresh of B writes back, an unchanged B does not.
	f.refreshOnHost(t, "alt-refreshed")
	back, err := f.w.writeBackAccount(time.Minute)
	require.NoError(t, err)
	assert.Equal(t, 1, back.Written)
	assert.Equal(t, altCred("alt-refreshed"), readOrEmpty(f.altReg))
	assert.Equal(t, workCred("work-refreshed-on-host"), readOrEmpty(f.workReg), "and A's registry copy is untouched by B's session")
}

// The handoff's OUTGOING write-back rides the same content gate as the
// reconcile and the teardown (#8287): whatever A's scope carries when the
// agent is stopped is offered to A's registry copy — a real refresh commits,
// another account's credential or garbage is refused with a named warning, and
// the refusal never blocks the swap itself.
func TestSwapOffBoxAccountGatesTheOutgoingWriteBack(t *testing.T) {
	wholeCopySync(t)
	for _, tc := range []struct {
		name      string
		outgoing  string
		committed bool
	}{
		{"a legitimate refresh commits", workCred("work-refreshed-on-host"), true},
		{"another account's credential is refused", altCred("moved-token"), false},
		{"garbage is refused", "definitely not a credential", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t)
			writeScopeCred(t, f.w, tc.outgoing)

			buf := captureWarningLog(t)
			res, err := f.inst.SwapOffBoxAccount("alt", false, "")
			require.NoError(t, err, "a refused outgoing write-back never blocks the swap")

			assert.Equal(t, secretAlt, f.hostCred(t, "account"), "the swap itself still lands")
			if tc.committed {
				assert.Equal(t, tc.outgoing, readOrEmpty(f.workReg))
				assert.Equal(t, 1, res.WrittenBack)
				assert.NotContains(t, buf.String(), "not a refresh")
			} else {
				assert.Equal(t, 0, res.WrittenBack)
				assert.Equal(t, secretWork, readOrEmpty(f.workReg),
					"the registry keeps A's copy — the refused file dies with the rotated scope")
				out := buf.String()
				assert.Contains(t, out, `"work"`, "the warning names the account")
				assert.Contains(t, out, "not a refresh", "and the reason")
				assert.NotContains(t, out, tc.outgoing, "never the refused bytes")
			}
		})
	}
}

func TestSwapOffBoxAccountAutomaticSelectionIsRecorded(t *testing.T) {
	f := newSwapFixture(t)
	_, err := f.inst.SwapOffBoxAccount("alt", true, "")
	require.NoError(t, err)
	_, auto := f.inst.AccountSelection()
	assert.True(t, auto, "a scheduler choice stays distinguishable from an operator's pin")
}

// Every refusal is decided before anything is staged or stopped, and each leaves
// the session exactly as it was.
func TestSwapOffBoxAccountRefusalsCostNothing(t *testing.T) {
	wholeCopySync(t)
	for _, tc := range []struct {
		name string
		to   string
		prep func(t *testing.T, f *swapFixture)
		want string
	}{
		{"the same account", "work", nil, "already uses"},
		{"an unregistered account", "ghost", nil, "ghost"},
		{"no account named", "", nil, "needs the account"},
		{"a host that is not listed", "alt", func(t *testing.T, f *swapFixture) { f.w.spec.AccountSyncHost = "" }, "global host list"},
		{"a command that sets its own identity", "alt", func(t *testing.T, f *swapFixture) {
			f.w.spec.Program = "CLAUDE_CONFIG_DIR=/elsewhere claude"
		}, "sets an identity variable itself"},
		{"an account of another agent", "other", func(t *testing.T, f *swapFixture) {
			home := os.Getenv("AGENT_FACTORY_HOME")
			dir, err := agentaccount.Register(home, tmux.ProgramCodex, "other")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "auth.json"), []byte("x"), 0o600))
		}, "other"},
		{"an agent-server that cannot rotate", "alt", func(t *testing.T, f *swapFixture) { f.srv.can = false }, "cannot swap accounts"},
		{"an agent-server that cannot be asked", "alt", func(t *testing.T, f *swapFixture) { f.srv.canErr = errors.New("unreachable") }, "unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t)
			if tc.prep != nil {
				tc.prep(t, f)
			}
			_, err := f.inst.SwapOffBoxAccount(tc.to, false, "")
			require.ErrorContains(t, err, tc.want)
			assert.Zero(t, f.srv.calls, "the agent-server is never asked to stop anything")
			assert.Empty(t, *f.shellCalls, "and nothing is sent to the host")
			assert.NoDirExists(t, f.stagedDir())
			assert.Equal(t, secretWork, f.hostCred(t, "account"))
			acct, _ := f.inst.AccountSelection()
			assert.Equal(t, "work", acct)
		})
	}
}

func TestSwapOffBoxAccountFailureInsideTheHostLeavesTheOldAccount(t *testing.T) {
	wholeCopySync(t)
	f := newSwapFixture(t)
	f.srv.failAfter = errors.New("the new agent did not start")

	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.ErrorContains(t, err, "did not start")

	assert.Equal(t, secretWork, f.hostCred(t, "account"), "the scope is put back as A")
	assert.NoDirExists(t, f.stagedDir(), "B's credentials do not stay on the host")
	assert.NoDirExists(t, f.w.PrevAccountDir())
	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "work", acct, "the row names an account the host still holds")
	assert.Equal(t, "work", f.w.spec.Account.Name)
}

func TestSwapOffBoxAccountStageFailureStopsNothing(t *testing.T) {
	f := newSwapFixture(t)
	p := f.inst.currentBackend().(*sshBackend).provisioner
	p.runCommandFn = func(time.Duration, string, io.Reader, bool) ([]byte, error) {
		return nil, errors.New("ssh: connection refused")
	}
	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.ErrorContains(t, err, "staging account")
	assert.Zero(t, f.srv.calls, "an account that did not arrive is never swapped to")
	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "work", acct)
}

// A failed cleanup of the outgoing account is reported, never swallowed — the
// credentials are still on the host — and does not undo the completed swap.
func TestSwapOffBoxAccountReportsCredentialsLeftOnTheHost(t *testing.T) {
	f := newSwapFixture(t)
	p := f.inst.currentBackend().(*sshBackend).provisioner
	real := p.runCommandFn
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		if stdin == nil && len(script) > 5 && script[:5] == "rm -r" && containsStr(script, accountPrevSuffix) {
			return []byte("busy"), errors.New("rm failed")
		}
		return real(d, script, stdin, combined)
	}
	res, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err, "the swap itself completed")
	require.Error(t, res.CleanupErr)
	assert.Contains(t, res.CleanupErr.Error(), "previous account")
	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "alt", acct)
}

func containsStr(s, sub string) bool {
	return len(sub) > 0 && (len(s) >= len(sub)) && indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestOffBoxAccountHandoffAppliesOnlyToASyncedAccountOnAHost(t *testing.T) {
	f := newSwapFixture(t)
	assert.True(t, f.inst.OffBoxAccountHandoffApplies())
	assert.False(t, (&Instance{Title: "local"}).OffBoxAccountHandoffApplies(), "a local session keeps its own path")
	f.inst.currentBackend().(*sshBackend).provisioner.account = nil
	assert.False(t, f.inst.OffBoxAccountHandoffApplies(), "a sandbox session without an account has nothing to rotate")
}

// --- the host-side rotation ---

func rotationHost(t *testing.T) (live string) {
	t.Helper()
	root := t.TempDir()
	live = filepath.Join(root, "account")
	for dir, secret := range map[string]string{live: "A", live + accountNextSuffix: "B"} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, credFile), []byte(secret), 0o600))
	}
	t.Setenv("CLAUDE_CONFIG_DIR", live)
	return live
}

func TestScopeRotationRoundTrip(t *testing.T) {
	live := rotationHost(t)
	rot, err := newScopeRotation(tmux.ProgramClaude, "", false)
	require.NoError(t, err)

	require.NoError(t, rot.rotate())
	assert.Equal(t, "B", readOrEmpty(filepath.Join(live, credFile)))
	assert.Equal(t, "A", readOrEmpty(filepath.Join(live+accountPrevSuffix, credFile)))
	assert.NoDirExists(t, live+accountNextSuffix)

	require.NoError(t, rot.restore())
	assert.Equal(t, "A", readOrEmpty(filepath.Join(live, credFile)))
	assert.Equal(t, "B", readOrEmpty(filepath.Join(live+accountNextSuffix, credFile)))
	assert.NoDirExists(t, live+accountPrevSuffix)
	assert.NoError(t, rot.restore(), "restoring what was not rotated is a no-op")
}

// The scope is derived from the agent-server's own environment, and only a path
// af made (".../account") is ever touched, so a request cannot redirect it.
func TestScopeRotationRefusesAScopeAfDidNotMake(t *testing.T) {
	t.Run("not named account", func(t *testing.T) {
		rotationHost(t)
		other := filepath.Join(t.TempDir(), "home-dot-claude")
		require.NoError(t, os.MkdirAll(other+accountNextSuffix, 0o700))
		t.Setenv("CLAUDE_CONFIG_DIR", other)
		_, err := newScopeRotation(tmux.ProgramClaude, "", false)
		require.ErrorContains(t, err, "not a session account scope")
	})
	t.Run("unset", func(t *testing.T) {
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		_, err := newScopeRotation(tmux.ProgramClaude, "", false)
		require.Error(t, err)
	})
	t.Run("nothing staged", func(t *testing.T) {
		live := rotationHost(t)
		require.NoError(t, os.RemoveAll(live+accountNextSuffix))
		_, err := newScopeRotation(tmux.ProgramClaude, "", false)
		require.ErrorContains(t, err, "no staged account")
	})
	t.Run("staged scope holds no credential", func(t *testing.T) {
		live := rotationHost(t)
		require.NoError(t, os.Remove(filepath.Join(live+accountNextSuffix, credFile)))
		_, err := newScopeRotation(tmux.ProgramClaude, "", false)
		require.ErrorContains(t, err, "no credential file")
	})
	t.Run("staged scope is a symlink", func(t *testing.T) {
		live := rotationHost(t)
		require.NoError(t, os.RemoveAll(live+accountNextSuffix))
		require.NoError(t, os.Symlink(t.TempDir(), live+accountNextSuffix))
		_, err := newScopeRotation(tmux.ProgramClaude, "", false)
		require.Error(t, err)
	})
	t.Run("an agent with no scope variable", func(t *testing.T) {
		_, err := newScopeRotation("aider", "", false)
		require.Error(t, err)
	})
}

// --- transport failure mid-swap (reconciliation) ---

// The call's response is lost AFTER the host rotated. The session must come to
// record the account the host actually runs, not "still the old one".
func TestSwapOffBoxAccountLostResponseAfterRotationRecordsTheNewAccount(t *testing.T) {
	wholeCopySync(t)
	f := newSwapFixture(t)
	f.refreshOnHost(t, "work-refreshed-on-host")
	f.srv.loseResponse = errors.New("remote agent-server: POST /v1/agent/swap-account: context deadline exceeded")

	res, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)
	assert.True(t, res.Reconciled, "the outcome was learned from the host, not assumed")

	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "alt", acct, "recorded identity matches the running one")
	assert.Equal(t, secretAlt, f.hostCred(t, "account"))
	assert.NoDirExists(t, f.w.PrevAccountDir())
	assert.Equal(t, workCred("work-refreshed-on-host"), readOrEmpty(f.workReg), "A's refresh still came home")

	// Teardown must not push B's credentials over A's registry copy.
	require.NoError(t, f.w.teardownAccount(time.Minute))
	assert.Equal(t, workCred("work-refreshed-on-host"), readOrEmpty(f.workReg))
}

func TestSwapOffBoxAccountLostResponseBeforeRotationKeepsTheOldAccount(t *testing.T) {
	wholeCopySync(t)
	f := newSwapFixture(t)
	f.srv.loseBefore = errors.New("remote agent-server: POST /v1/agent/swap-account: connection reset")

	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrAccountSwapIndeterminate, "the host showed the old account live: that is a fact, not a guess")
	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "work", acct)
	assert.Equal(t, secretWork, f.hostCred(t, "account"))
	assert.NoDirExists(t, f.stagedDir())
	assert.False(t, f.inst.StartupStateUnknown())
}

// When the host cannot say which account it runs, none is asserted: the session is
// fenced, and nothing is written back from a scope of unknown identity.
func TestSwapOffBoxAccountUnknownHostStateAssertsNeitherAccount(t *testing.T) {
	f := newSwapFixture(t)
	f.refreshOnHost(t, "work-refreshed-on-host")
	f.srv.loseResponse = errors.New("transport: connection reset")
	f.srv.statusErr = errors.New("transport: connection reset") // the terminal record cannot be read either

	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.ErrorIs(t, err, ErrAccountSwapIndeterminate)
	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "work", acct, "the row is not moved to an account the host was not shown to run")
	assert.True(t, f.inst.StartupStateUnknown(), "and it is not presented as healthy on the old one")
	require.NoError(t, f.w.teardownAccount(time.Minute))
	assert.Equal(t, secretWork, readOrEmpty(f.workReg), "no write-back from an unknown scope")
}

// A server that never ran the request vouches for nothing by itself: the host's
// markers must agree, or the state is unknown.
func TestSwapOffBoxAccountNoRecordNeedsTheHostToAgree(t *testing.T) {
	f := newSwapFixture(t)
	f.srv.loseBefore = errors.New("transport: connection reset")
	require.NoError(t, os.RemoveAll(f.stagedDir())) // contradicts "never ran, staged"
	// stageAccountNext re-stages, so damage the probe instead.
	p := f.inst.currentBackend().(*sshBackend).provisioner
	real := p.runCommandFn
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, c bool) ([]byte, error) {
		if indexOf(script, "echo outgoing") >= 0 {
			return nil, errors.New("ssh: connection refused")
		}
		return real(d, script, stdin, c)
	}
	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.ErrorIs(t, err, ErrAccountSwapIndeterminate)
	assert.True(t, f.inst.StartupStateUnknown())
}

// The server's own record can say it could not restore the scope, but a
// terminal `unknown` means swap() ran and its scope could not be put back, so
// the record alone cannot settle it and the discard must NOT upgrade it to
// rolled_back — a straggler that took the lock between the read and the
// discard can leave the host with neither account in place. The reconcile
// fences and leaves the staged scope untouched, as on master (#7862 review
// P2).
func TestSwapOffBoxAccountServerThatCouldNotRestoreIsUnknown(t *testing.T) {
	f := newSwapFixture(t)
	// failAfter fires AFTER a successful rotation: restore() puts the scope
	// back to the old account, leaving the host at scopeOutgoing, and the
	// error carries the indeterminate marker so the recorder records a
	// terminal `unknown`.
	f.srv.failAfter = errors.New("start failed (" + accountScopeIndeterminate + ")")
	_, err := f.inst.SwapOffBoxAccount("alt", false, "")
	require.ErrorIs(t, err, ErrAccountSwapIndeterminate,
		"a terminal unknown fences — the rotation ran and its scope could not be put back, so the record alone cannot settle it and the discard must not upgrade it to rolled_back (#7862 review P2)")
	assert.True(t, f.inst.StartupStateUnknown(), "the row fences on a terminal unknown, as on master")
	assert.NotNil(t, f.inst.InFlightOffBoxSwap(), "the in-flight record is kept for the next reconcile")
	acct, _ := f.inst.AccountSelection()
	assert.Equal(t, "work", acct, "the old account is the row's recorded account")
	assert.DirExists(t, f.stagedDir(), "the staged scope is left in place while the row fences — the discard does not run against a terminal unknown")
}

// A status request made while the swap is mid-flight waits for its terminal
// result: it can never observe the intermediate layout and let the daemon delete
// the rollback state under a swap that may still fail.
func TestAccountSwapStatusWaitsForTheRunningSwap(t *testing.T) {
	var r accountSwapRecorder
	started, release, got := make(chan struct{}), make(chan struct{}), make(chan [3]string, 1)
	go func() {
		_, _ = r.run("swap-1", func() (string, error) {
			close(started)
			<-release
			return "claude", nil
		})
	}()
	<-started
	go func() { o, p, id := r.status(); got <- [3]string{o, p, id} }()
	select {
	case v := <-got:
		t.Fatalf("status answered %v while the swap was still running", v)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	assert.Equal(t, [3]string{swapOutcomeCommitted, "claude", "swap-1"}, <-got)

	var fresh accountSwapRecorder
	o, _, id := fresh.status()
	assert.Equal(t, swapOutcomeNone, o)
	assert.Empty(t, id)
	_, _ = fresh.run("swap-2", func() (string, error) { return "", errors.New("refused") })
	o, _, id = fresh.status()
	assert.Equal(t, swapOutcomeRolledBack, o)
	assert.Equal(t, "swap-2", id)
	_, _ = fresh.run("swap-3", func() (string, error) { return "", errors.New(accountScopeIndeterminate) })
	o, _, id = fresh.status()
	assert.Equal(t, swapOutcomeUnknown, o)
	assert.Equal(t, "swap-3", id)
}

// Siblings are stopped before the scope moves, and one that cannot be confirmed
// stopped aborts the rotation untouched.
func TestScopeRotationStopsSiblingsFirst(t *testing.T) {
	live := rotationHost(t)
	rot, err := newScopeRotation(tmux.ProgramClaude, "", false)
	require.NoError(t, err)

	var order []string
	require.NoError(t, rot.rotateAfter(func() error {
		order = append(order, "siblings")
		assert.Equal(t, "A", readOrEmpty(filepath.Join(live, credFile)), "the scope has not moved yet")
		return nil
	})())
	assert.Equal(t, []string{"siblings"}, order)
	assert.Equal(t, "B", readOrEmpty(filepath.Join(live, credFile)))

	live = rotationHost(t)
	rot, err = newScopeRotation(tmux.ProgramClaude, "", false)
	require.NoError(t, err)
	err = rot.rotateAfter(func() error { return errors.New("cannot confirm tab \"shell\" stopped") })()
	require.ErrorContains(t, err, "cannot confirm")
	assert.Equal(t, "A", readOrEmpty(filepath.Join(live, credFile)), "no rotation under a live sibling")
	assert.DirExists(t, live+accountNextSuffix)
}

// The restart re-executes the recorded, attributed launch command — never a
// re-resolution of the agent's name, and never a command af cannot attribute.
func TestProvenRestartCommand(t *testing.T) {
	bin := t.TempDir()
	claude := filepath.Join(bin, "claude")
	require.NoError(t, os.WriteFile(claude, []byte("#!/bin/sh\n"), 0o755))
	notClaude := filepath.Join(bin, "codex")
	require.NoError(t, os.WriteFile(notClaude, []byte("#!/bin/sh\n"), 0o755))

	inst := &Instance{Title: "s"}
	_, err := inst.provenRestartCommand("claude")
	require.ErrorContains(t, err, "no recorded launch command")

	inst.runtimeProgram = claude
	got, err := inst.provenRestartCommand("claude")
	require.NoError(t, err)
	assert.Equal(t, claude, got, "exactly the recorded absolute command")

	inst.runtimeProgram = "claude" // bare: a PATH lookup the workspace could answer
	_, err = inst.provenRestartCommand("claude")
	require.Error(t, err, "a bare command is not attributable")

	inst.runtimeProgram = notClaude // overrides pointed claude's slot at codex
	_, err = inst.provenRestartCommand("claude")
	require.ErrorContains(t, err, "refusing to restart a different agent")
}

// A refusal the agent-server itself returned is a definite answer; one that says
// it could not restore the scope is not.
func TestSwapOffBoxAccountServerAnswersAreClassified(t *testing.T) {
	assert.False(t, swapOutcomeIndeterminate(&agentAnsweredError{err: errors.New("no staged account")}))
	assert.True(t, swapOutcomeIndeterminate(&agentAnsweredError{err: errors.New("x; " + accountScopeIndeterminate)}))
	assert.True(t, swapOutcomeIndeterminate(errors.New("context deadline exceeded")))
}

// The in-sandbox swap restarts the SAME agent, which the handoff validation
// refuses everywhere unless the account swap says that is what it is doing.
func TestSameAgentRestartIsAdmittedOnlyForTheAccountSwap(t *testing.T) {
	inst := &Instance{Title: "s", Program: tmux.ProgramClaude}
	require.ErrorContains(t, inst.ValidateHandoffTarget(tmux.ProgramClaude), "already running")
	inst.restartingSameAgent = true
	assert.NoError(t, inst.ValidateHandoffTarget(tmux.ProgramClaude))
	assert.NoError(t, func() error {
		inst.mu.RLock()
		defer inst.mu.RUnlock()
		return inst.validateHandoffTargetLocked(tmux.ProgramClaude, tmux.ProgramClaude)
	}(), "the record and swap boundaries read the same allowance")
	inst.restartingSameAgent = false
	require.ErrorContains(t, inst.ValidateHandoffTarget(tmux.ProgramClaude), "already running", "and it is not left open")
}

// A scheduled usage-limit failover (or a manual handoff --account) reaches the
// off-box swap through admitOffBoxAccountSwap, whose commit stamps the takeover
// brief as the pending handoff mission via SetPendingHandoffMission. An
// unresolved mission from a PRIOR handoff must not be silently overwritten —
// the #4429 invariant the manual RuntimeActionHandoff admission already
// carries. The off-box admission must refuse the same way, or the failover's
// commit discards an obligation (mission text AND delivery verdict) nothing
// else records.
func TestOffBoxAccountSwapRefusedWhileAMissionIsOwed(t *testing.T) {
	wholeCopySync(t)
	t.Run("admission refuses and preserves the owed mission and verdict", func(t *testing.T) {
		f := newSwapFixture(t)
		const mission = "ORIGINAL MISSION BRIEF"
		f.inst.SetPendingHandoffMission(mission)
		require.NoError(t, f.inst.RecordPendingHandoffMissionDelivery(mission, PromptCouldNotConfirm))
		// The scheduled failover reaches this admission at LiveLimitReached
		// once the startup-unknown fence is past; set the row there so the
		// refusal's remedies match the shape that actually fires.
		f.inst.SetLimitReached(time.Time{})

		// The scheduler's per-candidate admission (ValidateOffBoxAccountSwap)
		// refuses, the same way the manual RuntimeActionHandoff admission does.
		err := f.inst.ValidateOffBoxAccountSwap("alt")
		require.Error(t, err)
		require.ErrorIs(t, err, ErrOffBoxAccountSwapOwesMission,
			"the sentinel the daemon routes on to block the same-account fallback wraps the refusal")
		require.ErrorContains(t, err, "still owes the mission from its last handoff")
		require.ErrorContains(t, err, "retry-limit", "the refusal names the verb that resolves it")

		// The manual handoff admission refuses the same row, so the two
		// admissions a row faces cannot disagree.
		require.ErrorContains(t, f.inst.ValidateRuntimeAction(RuntimeActionHandoff),
			"still owes the mission from its last handoff")

		// The full swap refuses too: nothing is staged, stopped, or sent.
		_, err = f.inst.SwapOffBoxAccount("alt", true, "NEW FAILOVER NOTICE")
		require.ErrorContains(t, err, "still owes the mission from its last handoff")
		assert.Zero(t, f.srv.calls, "the agent-server is never asked to stop anything")
		assert.Empty(t, *f.shellCalls, "and nothing is sent to the host")
		assert.NoDirExists(t, f.stagedDir())

		// The owed mission and its ambiguous verdict survive the refusal —
		// the exact state the overwrite would have discarded.
		assert.Equal(t, mission, f.inst.PendingHandoffMission(), "the mission survives the refused swap")
		assert.Equal(t, PromptCouldNotConfirm, f.inst.PendingHandoffDeliveryStatus(),
			"the ambiguous verdict survives the refused swap")
		assert.Equal(t, "work", func() string { a, _ := f.inst.AccountSelection(); return a }(),
			"the row keeps the account it held")
		assert.Equal(t, secretWork, f.hostCred(t, "account"), "and the host is untouched")
	})

	t.Run("a not-delivered verdict is preserved too", func(t *testing.T) {
		f := newSwapFixture(t)
		const mission = "ORIGINAL MISSION BRIEF"
		f.inst.SetPendingHandoffMission(mission)
		require.NoError(t, f.inst.RecordPendingHandoffMissionDelivery(mission, PromptNotDelivered))

		require.Error(t, f.inst.ValidateOffBoxAccountSwap("alt"))
		_, err := f.inst.SwapOffBoxAccount("alt", true, "NEW FAILOVER NOTICE")
		require.Error(t, err)

		assert.Equal(t, mission, f.inst.PendingHandoffMission())
		assert.Equal(t, PromptNotDelivered, f.inst.PendingHandoffDeliveryStatus())
	})

	t.Run("resolving the mission re-admits the swap", func(t *testing.T) {
		f := newSwapFixture(t)
		const mission = "ORIGINAL MISSION BRIEF"
		f.inst.SetPendingHandoffMission(mission)
		require.NoError(t, f.inst.RecordPendingHandoffMissionDelivery(mission, PromptCouldNotConfirm))

		// Refused while owed.
		require.Error(t, f.inst.ValidateOffBoxAccountSwap("alt"))

		// Once resolved, the swap proceeds and stamps its own notice.
		require.True(t, f.inst.ClearPendingHandoffMission(mission))
		require.NoError(t, f.inst.ValidateOffBoxAccountSwap("alt"))
		res, err := f.inst.SwapOffBoxAccount("alt", true, "NEW FAILOVER NOTICE")
		require.NoError(t, err)
		assert.Equal(t, "alt", res.To)
		assert.Equal(t, "NEW FAILOVER NOTICE", f.inst.PendingHandoffMission(),
			"a fresh swap stamps its own notice once no mission is owed")
		assert.Equal(t, PromptNotDelivered, f.inst.PendingHandoffDeliveryStatus())
	})

	t.Run("a swap with no notice does not stamp a mission", func(t *testing.T) {
		// A swap whose caller owes no notice (empty notice) commits without
		// touching the pending mission — the stamp is guarded by notice != "".
		f := newSwapFixture(t)
		_, err := f.inst.SwapOffBoxAccount("alt", false, "")
		require.NoError(t, err)
		assert.Empty(t, f.inst.PendingHandoffMission(), "no notice means no pending mission")
	})
}

// TestOffBoxAccountSwapRefusalRemediesFollowRoutingPredicates pins that the
// owed-mission refusal's remedy text comes from the same predicates the daemon
// routes on (CanRetryPendingHandoffMissionDelivery, CanConfirmPendingHandoffDelivery
// and PendingHandoffMissionAutoRetryable), so the operator is never sent to a verb
// the daemon would refuse on exactly the row the refusal fires on. The scheduled
// failover reaches the off-box admission at LiveLimitReached once the
// startup-unknown fence is past; there CanRetryPendingHandoffMissionDelivery is
// false (it needs Running, Ready or startup-unknown), so retry-limit runs the
// plain limit resume and is named only as an un-stall, never a resend. A
// positively not-delivered mission belongs to automatic recovery, which
// transfers it into the stored prompt (limit_auto_resume defaults OFF, so the
// operator sends it with retry-limit); neither a resend nor --delivered admits
// it.
//
// Each row fails on 98add920c, which printed "retry-limit resends it,
// retry-limit --delivered retires it" for every verdict and liveness.
func TestOffBoxAccountSwapRefusalRemediesFollowRoutingPredicates(t *testing.T) {
	const mission = "ORIGINAL MISSION BRIEF"
	for _, tc := range []struct {
		name     string
		verdict  PromptDeliveryStatus
		liveness Liveness
		// The predicate routing this row advertises, asserted first so the
		// remedy below is tested against the branch the daemon would take.
		autoRetryable   bool
		canRetry        bool
		canConfirm      bool
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:            "not-delivered at the limit wall names the transfer and the manual resume, no resend",
			verdict:         PromptNotDelivered,
			liveness:        LiveLimitReached,
			autoRetryable:   true,
			canRetry:        false,
			canConfirm:      false,
			wantContains:    []string{"handoff recovery transfers the mission", "send it with", "retry-limit", "automatic retry is off by default"},
			wantNotContains: []string{"resends it", "retires it", "--delivered"},
		},
		{
			name: "not-delivered on a running row names automatic resubmit, no operator verb",
			// ResumePendingHandoffs resubmits a not-delivered mission on a
			// running/ready row directly (it transfers only at the limit wall),
			// so the remedy names no operator verb and must not promise the
			// limit-wall transfer or a resend.
			verdict:         PromptNotDelivered,
			liveness:        LiveRunning,
			autoRetryable:   true,
			canRetry:        false,
			canConfirm:      false,
			wantContains:    []string{"resubmits the mission automatically", "no operator action is needed"},
			wantNotContains: []string{"transfers the mission", "send it with", "retry-limit", "--delivered", "resends it", "retires it"},
		},
		{
			name:            "ambiguous at the limit wall names --delivered and un-stall, not resend",
			verdict:         PromptCouldNotConfirm,
			liveness:        LiveLimitReached,
			autoRetryable:   false,
			canRetry:        false,
			canConfirm:      true,
			wantContains:    []string{"retires it if it already landed", "only un-stalls the agent", "leaves the mission owed"},
			wantNotContains: []string{"resends it"},
		},
		{
			name:            "ambiguous on a running row names resend and retire",
			verdict:         PromptCouldNotConfirm,
			liveness:        LiveRunning,
			autoRetryable:   false,
			canRetry:        true,
			canConfirm:      true,
			wantContains:    []string{"resends it", "retires it"},
			wantNotContains: []string{"only un-stalls the agent"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSwapFixture(t)
			f.inst.SetPendingHandoffMission(mission)
			require.NoError(t, f.inst.RecordPendingHandoffMissionDelivery(mission, tc.verdict))
			require.NoError(t, f.inst.Transition(ObserveLiveness(tc.liveness)))

			// The predicates the daemon routes on must read what this row
			// advertises, or the remedy text below would be testing the wrong
			// branch.
			require.Equal(t, tc.autoRetryable, f.inst.PendingHandoffMissionAutoRetryable(),
				"PendingHandoffMissionAutoRetryable")
			require.Equal(t, tc.canRetry, f.inst.CanRetryPendingHandoffMissionDelivery(),
				"CanRetryPendingHandoffMissionDelivery")
			require.Equal(t, tc.canConfirm, f.inst.CanConfirmPendingHandoffDelivery(),
				"CanConfirmPendingHandoffDelivery")

			err := f.inst.ValidateOffBoxAccountSwap("alt")
			require.Error(t, err)
			require.ErrorIs(t, err, ErrOffBoxAccountSwapOwesMission)
			msg := err.Error()
			require.Contains(t, msg, "still owes the mission from its last handoff")
			for _, want := range tc.wantContains {
				require.Contains(t, msg, want)
			}
			for _, notWant := range tc.wantNotContains {
				require.NotContains(t, msg, notWant)
			}

			// The shared formatter produces the same remedy the runtime-action
			// refusal would on this row, so the off-box swap refusal and
			// RuntimeActionHandoff's refusal cannot drift.
			runtimeActionErr := f.inst.ValidateRuntimeAction(RuntimeActionHandoff)
			require.Error(t, runtimeActionErr)
			require.Contains(t, runtimeActionErr.Error(), pendingHandoffMissionRemedy(f.inst.LifecycleView()),
				"the runtime-action refusal uses the same shared remedy as the off-box swap refusal")
		})
	}
}

// TestPendingHandoffMissionRemedyDescribesEveryReachableState pins that
// pendingHandoffMissionRemedy describes what actually happens to THIS row for
// every state the owed-mission refusal can fire on, naming only the verbs the
// daemon would admit there. The states are the property from the independent
// review (PR #7864): not-delivered at the limit wall transfers; not-delivered on
// a running/ready row resubmits automatically; ambiguous on a running row
// resends and retires; ambiguous at the limit wall retires or only un-stalls;
// a live row whose delivery is still being verified (no verdict, or an op in
// flight) names no verb; a dead row names restore/kill. Rows 2 and 5 fail on
// 9e295c227: state 2 printed the limit-wall transfer text on a running row, and
// state 5 printed the dead-row "restore" text on a live row.
func TestPendingHandoffMissionRemedyDescribesEveryReachableState(t *testing.T) {
	for _, tc := range []struct {
		name            string
		view            LifecycleView
		autoRetryable   bool
		canRetry        bool
		canConfirm      bool
		wantContains    []string
		wantNotContains []string
	}{
		{
			name: "not-delivered at the limit wall names the transfer and the manual resume",
			view: LifecycleView{Title: "s", Liveness: LiveLimitReached, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptNotDelivered},
			autoRetryable: true, canRetry: false, canConfirm: false,
			wantContains:    []string{"handoff recovery transfers the mission", "send it with", "retry-limit", "automatic retry is off by default"},
			wantNotContains: []string{"resends it", "retires it", "--delivered"},
		},
		{
			name: "not-delivered on a running row names automatic resubmit, no operator verb",
			view: LifecycleView{Title: "s", Liveness: LiveRunning, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptNotDelivered},
			autoRetryable: true, canRetry: false, canConfirm: false,
			wantContains:    []string{"resubmits the mission automatically", "no operator action is needed"},
			wantNotContains: []string{"transfers the mission", "send it with", "retry-limit", "--delivered", "resends it", "retires it"},
		},
		{
			name: "ambiguous on a running row names resend and retire",
			view: LifecycleView{Title: "s", Liveness: LiveRunning, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptCouldNotConfirm},
			autoRetryable: false, canRetry: true, canConfirm: true,
			wantContains:    []string{"resends it", "retires it"},
			wantNotContains: []string{"only un-stalls the agent"},
		},
		{
			name: "ambiguous at the limit wall names retire and un-stall, not resend",
			view: LifecycleView{Title: "s", Liveness: LiveLimitReached, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptCouldNotConfirm},
			autoRetryable: false, canRetry: false, canConfirm: true,
			wantContains:    []string{"retires it if it already landed", "only un-stalls the agent", "leaves the mission owed"},
			wantNotContains: []string{"resends it"},
		},
		{
			name: "live row with no recorded verdict names no verb, not restore",
			view: LifecycleView{Title: "s", Liveness: LiveRunning, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: ""},
			autoRetryable: false, canRetry: false, canConfirm: false,
			wantContains:    []string{"still being verified", "clears once it settles"},
			wantNotContains: []string{"retry-limit", "--delivered", "restore", "resends it", "retires it", "transfers the mission"},
		},
		{
			name: "live row with an op in flight names no verb, not restore",
			view: LifecycleView{Title: "s", Liveness: LiveRunning, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptCouldNotConfirm,
				InFlightOp: OpKilling},
			autoRetryable: false, canRetry: false, canConfirm: false,
			wantContains:    []string{"still being verified", "clears once it settles"},
			wantNotContains: []string{"retry-limit", "--delivered", "restore", "resends it", "retires it", "transfers the mission"},
		},
		{
			name: "delivered verdict on a running row names recovery's settle, no limit wall",
			view: LifecycleView{Title: "s", Liveness: LiveRunning, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptDelivered},
			autoRetryable: false, canRetry: false, canConfirm: true,
			wantContains:    []string{"handoff recovery retires the recorded delivery", "settles it by hand"},
			wantNotContains: []string{"only un-stalls the agent", "resends it", "transfers the mission"},
		},
		{
			name: "delivered verdict at the limit wall names recovery's settle too",
			view: LifecycleView{Title: "s", Liveness: LiveLimitReached, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptDelivered},
			autoRetryable: false, canRetry: false, canConfirm: true,
			wantContains:    []string{"handoff recovery retires the recorded delivery", "settles it by hand"},
			wantNotContains: []string{"only un-stalls the agent", "resends it", "transfers the mission"},
		},
		{
			name: "dead row names restore, no resend",
			view: LifecycleView{Title: "s", Liveness: LiveLost, Started: true,
				PendingHandoffMission: true, HandoffDeliveryStatus: PromptCouldNotConfirm},
			autoRetryable: false, canRetry: false, canConfirm: false,
			wantContains:    []string{"restore"},
			wantNotContains: []string{"retry-limit", "--delivered", "resends it", "still being verified"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.autoRetryable, tc.view.pendingHandoffMissionAutoRetryableView(),
				"PendingHandoffMissionAutoRetryable")
			require.Equal(t, tc.canRetry, tc.view.canRetryPendingHandoffMissionDeliveryView(),
				"CanRetryPendingHandoffMissionDelivery")
			require.Equal(t, tc.canConfirm, tc.view.canConfirmPendingHandoffDeliveryView(),
				"CanConfirmPendingHandoffDelivery")

			got := pendingHandoffMissionRemedy(tc.view)
			for _, want := range tc.wantContains {
				require.Contains(t, got, want)
			}
			for _, notWant := range tc.wantNotContains {
				require.NotContains(t, got, notWant)
			}
		})
	}
}

// The same guard on the live commit (#7871): a mission that lands between the
// admission and the swap's own checkpoint — the only window the admission's
// owed-mission refusal cannot cover — is the obligation the commit retires
// with the runtime it was owed to. The swap's own notice wins, and the
// displaced mission's verdict and size are logged rather than dropped silently.
func TestCommittedSwapPrefersTheSwapNoticeOverAMissionThatLandedMidSwap(t *testing.T) {
	f := newSwapFixture(t)
	const notice = "[Agent Factory] This session switched accounts. Continue the same task.\n\ncontinue"

	var warnings bytes.Buffer
	oldWarn := log.WarningLog.Writer()
	log.WarningLog.SetOutput(&warnings)
	t.Cleanup(func() { log.WarningLog.SetOutput(oldWarn) })

	// The persist hook's first call is the in-flight record's durable write —
	// the last point a mission can land and still precede the commit's
	// checkpoint.
	var planted bool
	f.inst.SetOffBoxSwapPersist(func(ii *Instance) error {
		if !planted {
			planted = true
			ii.SetPendingHandoffMission("PRIOR MISSION")
		}
		return nil
	})

	_, err := f.inst.SwapOffBoxAccount("alt", false, notice)
	require.NoError(t, err)
	assert.Equal(t, notice, f.inst.PendingHandoffMission(),
		"the swap's own notice is the obligation the replacement is owed")
	assert.Equal(t, PromptNotDelivered, f.inst.PendingHandoffDeliveryStatus())
	assert.Contains(t, warnings.String(), "replaces a handoff mission still owed",
		"the displaced mission's verdict is logged in the warning — never dropped silently")
}
