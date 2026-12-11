package session

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The hook lane's licence (#5571): a project's [hook_credentials] agent opts
// its provision_cmd hook sandboxes into the same per-session account sync a
// listed host carries — resolved live, at every send, for the session's own
// project. These tests pin the licence's shape: WHICH projects carry, what the
// spec records, what a revoked opt-in refuses, and that the workspace the sync
// lives on stays reachable for the reconcile sweep and teardown.

// hookRepo registers an in-repo remote_hooks table for the test repo — the
// contract half of the licence (provision_cmd vs launch_cmd). The opt-in half
// is written by optInHookAgent, through the real config save path.
func hookRepo(t *testing.T, fields map[string]any) string {
	t.Helper()
	repo := initTempGitRepo(t)
	writeInRepoConfig(t, repo, fields)
	return repo
}

// optInHookAgent writes the global config with hook_credentials.agent set to
// on — the same file `af config set hook_credentials.agent` maintains.
func optInHookAgent(t *testing.T, on bool) {
	t.Helper()
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	cfg.HookCredentials.Agent = on
	require.NoError(t, config.SaveConfig(cfg))
}

// The licence is the project opt-in AND the provision_cmd contract, read
// together: an opted-in provision_cmd project carries; an opted-out one and a
// launch_cmd-only one do not — a launch_cmd project has no af-made synced scope
// to put an account in.
func TestHookAccountCarriedIsTheOptInAndTheContract(t *testing.T) {
	listBox1(t)
	prov := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	launch := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"launch_cmd": "/bin/true", "delete_cmd": "/bin/true"}})

	optInHookAgent(t, true)
	carried, err := hookAccountCarried(prov)
	require.NoError(t, err)
	assert.True(t, carried, "an opted-in provision_cmd project carries the account")

	carried, err = hookAccountCarried(launch)
	require.NoError(t, err)
	assert.False(t, carried, "a launch_cmd project is never carried — af provisions nothing on its behalf")

	optInHookAgent(t, false)
	carried, err = hookAccountCarried(prov)
	require.NoError(t, err)
	assert.False(t, carried, "the opt-in off is a determined no, not an error")
}

// A personal project layer narrows the global opt-in per project — the licence
// is the session's OWN project's answer, so global on + project off is off.
func TestHookAccountCarriedFollowsThePersonalProjectLayer(t *testing.T) {
	listBox1(t)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)

	p, err := config.RegisterProject(repo)
	require.NoError(t, err)
	path, err := config.ProjectConfigTomlPath(p.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte("[hook_credentials]\nagent = false\n"), 0o600))

	carried, err := hookAccountCarried(repo)
	require.NoError(t, err)
	assert.False(t, carried, "a personal project layer that says agent = false narrows the global opt-in")
}

// accountCarriedHost's hook arm: the admission gate's single licence read lands
// the hook answer, and it names no host — a hook session's machine is named by
// provision_cmd, never by a host list.
func TestAccountCarriedHostAnswersForTheHookKind(t *testing.T) {
	listBox1(t)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)

	host, carried, err := accountCarriedHost(BackendHook, repo, "")
	require.NoError(t, err)
	assert.True(t, carried)
	assert.Empty(t, host, "a hook placement records no listed host — there is none")
}

// The spec's own record of the licence: the workspace answers
// accountSyncApplies on AccountSyncHook alone — no listed name — while an
// unflagged workspace still refuses without a listed host.
func TestAccountSyncAppliesReadsTheHookLicence(t *testing.T) {
	acct := writeAccount(t, "claude", testSecretA)
	w := &sandboxWorkspace{shell: localShell{}, SessionDir: t.TempDir(),
		spec: ProvisionSpec{Account: acct, AccountSyncHook: true, OperatorCreated: true,
			AccountSyncTarget: accountSyncTarget{Host: "made.example", Port: 22, User: "dev"}}}
	ok, err := w.accountSyncApplies()
	require.NoError(t, err)
	assert.True(t, ok, "AccountSyncHook is the licence a provision_cmd sandbox carries")

	plain := &sandboxWorkspace{spec: ProvisionSpec{Account: acct}}
	ok, err = plain.accountSyncApplies()
	assert.False(t, ok)
	require.ErrorContains(t, err, "not in the global host list",
		"without the hook record or a listed name there is no licence")
}

// A send over the hook licence re-reads the project's opt-in at the send — the
// same refuse-at-the-send rule the listed arm keeps (#7342): a revoked opt-in
// stops the next send while the read-back stays licensed for the recorded
// machine, so the credentials already placed can still leave it.
func TestHookSendLicenceIsReReadAtEverySend(t *testing.T) {
	acct := writeAccount(t, "claude", testSecretA)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)
	sh := &recordingShell{}
	w := &sandboxWorkspace{shell: sh, SessionDir: t.TempDir(), spec: ProvisionSpec{
		RepoRoot: repo, Account: acct, AccountSyncHook: true, OperatorCreated: true,
		AccountSyncTarget: accountSyncTarget{Host: "made.example", Port: 22, User: "dev"}}}

	require.NoError(t, w.syncAccountIn(time.Second))
	assert.Len(t, sh.scripts, 1, "control: the opted-in send lands")

	// The opt-in is revoked. Read-back/removal stay licensed — they are how
	// the placed credentials come home — but the next send is refused, and
	// nothing reaches the transport for it.
	optInHookAgent(t, false)
	sh.scripts, sh.stdin = nil, nil
	ok, err := w.accountSendApplies()
	assert.False(t, ok)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hook_credentials.agent")
	assert.Contains(t, err.Error(), "Nothing was sent")
	ok, err = w.accountSyncApplies()
	require.NoError(t, err)
	assert.True(t, ok, "the read-back stays licensed — the credentials must be able to leave")
}

// A hook spec that recorded no machine answers for nothing — the same
// did-record-the-transport invariant the listed arm's zero-target case holds.
func TestHookSendLicenceRequiresARecordedTarget(t *testing.T) {
	acct := writeAccount(t, "claude", testSecretA)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)
	sh := &recordingShell{}
	w := &sandboxWorkspace{shell: sh, SessionDir: t.TempDir(), spec: ProvisionSpec{
		RepoRoot: repo, Account: acct, AccountSyncHook: true, OperatorCreated: true}}
	err := w.syncAccountIn(time.Second)
	require.Error(t, err)
	assert.Empty(t, sh.scripts, "nothing is sent before the refusal")
	assert.Contains(t, err.Error(), "did not record where its transport connects")
	assert.Contains(t, err.Error(), "bug in af")
}

// The admission gate to the provision: a --account create on the hook backend
// is carried when the project opts in AND is on the provision_cmd contract —
// the spec the runtime provisions with then records the licence
// (AccountSyncHook) and the machine provision_cmd returned
// (AccountSyncTarget), the two facts every later send re-checks. The create
// stops at the ssh transport (made.example dials nothing) — after the spec is
// captured, so what it proves is what the provision was HANDED.
func TestHookProvisionArmsTheSpecWithTheSyncLicence(t *testing.T) {
	listBox1(t)
	dir := t.TempDir()
	provPath := filepath.Join(dir, "provision.sh")
	delPath := filepath.Join(dir, "delete.sh")
	record := `{"host":"made.example","port":2222,"user":"dev","host_key":"ssh-ed25519 AAAAZmFrZS1rZXktdGhhdC1pcy1ub3QtcmVhbA=="}`
	require.NoError(t, os.WriteFile(provPath, []byte("#!/bin/sh\nprintf '%s' '"+record+"'\n"), 0o755))
	require.NoError(t, os.WriteFile(delPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	repo := initTempGitRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://example.invalid/fixture.git")
	writeInRepoConfig(t, repo, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": provPath, "delete_cmd": delPath}})
	optInHookAgent(t, true)
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, "claude", "work")
	require.NoError(t, err)
	// af's own binary is the test binary — provision never streams it, the
	// transport refuses first.
	prevBin := sshSelfBinary
	sshSelfBinary = func() (string, error) { return "/bin/true", nil }
	t.Cleanup(func() { sshSelfBinary = prevBin })
	var captured ProvisionSpec
	prevProv := newHookSandboxProvisioner
	newHookSandboxProvisioner = func(spec ProvisionSpec, sshCmd, afBin, program string) *sandboxProvisioner {
		captured = spec
		return prevProv(spec, sshCmd, afBin, program)
	}
	t.Cleanup(func() { newHookSandboxProvisioner = prevProv })

	_, err = NewInstance(InstanceOptions{Title: "hooked", Path: repo, Program: tmux.ProgramClaude,
		Backend: BackendHook, Account: "work", SandboxCredentials: &recorder{}})
	require.Error(t, err, "the transport to made.example cannot come up — the create stops there, not at the licence")
	require.NotEmpty(t, captured.Account.Dir, "the account was resolved onto the spec — admission carried it")
	assert.True(t, captured.AccountSyncHook, "the licence the runtime resolved is on the spec")
	assert.Equal(t, "made.example", captured.AccountSyncTarget.Host)
	assert.Equal(t, 2222, captured.AccountSyncTarget.Port)
	assert.Equal(t, "dev", captured.AccountSyncTarget.User,
		"the provision record's machine is the send target — there is no listed name to re-resolve")

	// And the NEGATIVE half of admission: the same create without the opt-in is
	// refused before any hook script runs — the account has nowhere licensed
	// to go.
	optInHookAgent(t, false)
	provRan := filepath.Join(dir, "provision-ran.log")
	require.NoError(t, os.WriteFile(provPath, []byte("#!/bin/sh\ntouch '"+provRan+"'\nprintf '%s' '"+record+"'\n"), 0o755))
	_, err = NewInstance(InstanceOptions{Title: "hooked2", Path: repo, Program: tmux.ProgramClaude,
		Backend: BackendHook, Account: "work", SandboxCredentials: &recorder{}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hook_credentials.agent",
		"the refusal names the opt-in the project must set")
	assert.NoFileExists(t, provRan, "and provision_cmd never ran for it")
}

// A provision_cmd session's teardown honors the hook licence in the final
// write-back: the pull that lands the agent's last rotation in the registry
// runs before the scope is removed — the same order the listed arm keeps —
// instead of deleting the refreshed credentials with the scope.
func TestHookTeardownPullsTheLastRotationBeforeRemoving(t *testing.T) {
	acct := writeAccount(t, "claude", testSecretA)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)
	sh := &recordingShell{}
	w := &sandboxWorkspace{shell: sh, SessionDir: t.TempDir(), spec: ProvisionSpec{
		RepoRoot: repo, Account: acct, AccountSyncHook: true, OperatorCreated: true,
		AccountSyncTarget: accountSyncTarget{Host: "made.example", Port: 22, User: "dev"}}}

	require.NoError(t, w.teardownAccount(time.Second))
	require.NotEmpty(t, sh.scripts, "the teardown ran the pull — the agent's last rotation comes home")
}

// A hook session that outlives its daemon rebuilds the whole account
// workspace from the cleanup record — the transport, the licence and the
// repo root the send re-reads — the same obligation the ssh arm of
// restoreRuntimeCleanupWithAccount meets for a listed host.
func TestRestoredHookSessionRebuildsItsAccountWorkspace(t *testing.T) {
	listBox1(t)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, "claude", "work")
	require.NoError(t, err)

	data := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
		DeleteCmd: "/bin/true", Slug: "restored", HasKnownHostsDir: true,
		// The transport spelling is verbatim — a case-sensitive Host block in
		// the operator's ssh_config resolved on exactly this name (#8272
		// review): the record restores what the command dialled, and the
		// licence's comparison target re-derives its normalized form.
		AccountSync: true, Host: "Made.Example", Port: 2222, User: "dev",
		SessionDir: "/remote/sessions/restored", RepoRoot: repo,
		TokenRef: "tok-ref", RemoteAddr: "127.0.0.1:41000",
		RemotePID: "4242", AgentServerVersion: "1.2.3",
		OperatorCreated: true, CreatorAccountEligible: true,
	}}
	backend, teardown, err := restoreRuntimeCleanupWithAccount("restored", "remote", data,
		restoredAccount{Name: "work", Agent: "claude", Program: "claude"})
	require.NoError(t, err)
	require.NotNil(t, teardown)
	hook, ok := backend.(*HookBackend)
	require.True(t, ok)
	require.NotNil(t, hook.sandbox, "the workspace the record named is rebuilt")
	require.NotNil(t, hook.sandbox.account, "and its synced account scope with it")
	spec := hook.sandbox.account.spec
	assert.True(t, spec.AccountSyncHook, "the hook licence is what was persisted — never a listed name")
	assert.Empty(t, spec.AccountSyncHost)
	assert.Equal(t, accountSyncTarget{Host: "made.example", Port: 2222, User: "dev"}, spec.AccountSyncTarget,
		"the licence compare re-normalizes what the record persisted verbatim")
	assert.Equal(t, repo, spec.RepoRoot, "every send re-reads the opt-in against the session's own project")
	assert.True(t, spec.OperatorCreated, "the create-time provenance rides the record back")
	assert.True(t, spec.CreatorAccountEligible,
		"and the stamped creator verdict with it — a restart must not un-veto an ineligible lane")
	assert.True(t, hook.sandbox.account.restored,
		"no sync-in baseline: a write-back can never replace the registry's copy")
	assert.Contains(t, hook.sandbox.sshCmd, "StrictHostKeyChecking=yes",
		"the rebuilt transport verifies the pin the record still owns")
	assert.Contains(t, hook.sandbox.sshCmd, "dev@Made.Example",
		"and dials the verbatim spelling a case-sensitive Host block resolved")

	// The W1.1 identity rides the record back too — the surviving agent-server
	// can answer for the row (and settle an in-flight swap) instead of the
	// session fencing forever behind ErrReattachIneligible.
	assert.Same(t, hook.sandbox, reattachProvisioner(backend),
		"an account-bearing hook session reattaches the way an ssh one does")
	assert.Equal(t, "tok-ref", hook.sandbox.tokenRef)
	assert.Equal(t, "127.0.0.1:41000", hook.sandbox.remoteAddr)
}

// And the tombstone edge: a record with no account-sync half restores the
// same inert hook backend it always did — no workspace, no sends, no crash.
func TestRestoredHookSessionWithoutAccountSyncStaysInert(t *testing.T) {
	data := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
		DeleteCmd: "/bin/true", Slug: "plain", HasKnownHostsDir: true}}
	backend, teardown, err := restoreRuntimeCleanupWithAccount("plain", "remote", data, restoredAccount{})
	require.NoError(t, err)
	require.NotNil(t, teardown)
	hook, ok := backend.(*HookBackend)
	require.True(t, ok)
	assert.Nil(t, hook.sandbox)
}

// The ACCOUNTLess provision_cmd tombstone is different: the record still
// carried the transport identity (#5571 W11) — the machine, its remote
// session dir, the reattach fields — so a restart rebuilds the inner
// provisioner WITHOUT an account workspace. A paused row's resume re-dials
// through it; without the record its wake failed forever behind "no agent-
// server endpoint" (there is no launch_cmd endpoint to fall back to either).
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: the record's transport fields persisted
// only under the AccountSync gate and the restore built the provisioner only
// for AccountSync rows, so an accountless paused session reloaded with
// sandbox=nil and could never resume.
func TestRestoredHookSessionWithoutAccountRebuildsItsTransport(t *testing.T) {
	listBox1(t)
	data := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
		DeleteCmd: "/bin/true", Slug: "plain-remote", HasKnownHostsDir: true,
		Host: "Made.Example", Port: 2222, User: "dev",
		SessionDir: "/remote/sessions/plain-remote",
		TokenRef:   "tok-ref", RemoteAddr: "127.0.0.1:41001",
		RemotePID: "4343", AgentServerVersion: "1.2.3",
	}}
	backend, teardown, err := restoreRuntimeCleanupWithAccount("plain-remote", "remote", data, restoredAccount{})
	require.NoError(t, err)
	require.NotNil(t, teardown)
	hook, ok := backend.(*HookBackend)
	require.True(t, ok)
	require.NotNil(t, hook.sandbox, "the transport identity alone rebuilds the provisioner")
	assert.Nil(t, hook.sandbox.account, "no AccountSync record — no workspace and no sends")
	assert.Same(t, hook.sandbox, reattachProvisioner(backend),
		"a paused accountless row resumes by re-dialling through it")
	assert.Equal(t, "tok-ref", hook.sandbox.tokenRef)
	assert.Equal(t, "127.0.0.1:41001", hook.sandbox.remoteAddr)
	assert.Equal(t, "/remote/sessions/plain-remote", hook.sandbox.sessionDir)
	assert.Contains(t, hook.sandbox.sshCmd, "dev@Made.Example",
		"the rebuilt transport dials the record's verbatim spelling")
}

// A provision that would carry an account runs the SAME command-shape proof
// the ssh runtime does: a program_overrides command that sets the agent's own
// identity variable is refused before provision_cmd runs — the account never
// reaches a machine whose launch would replace the scoped credentials.
func TestHookProvisionRefusesAnIdentitySettingOverride(t *testing.T) {
	listBox1(t)
	dir := t.TempDir()
	provPath := filepath.Join(dir, "provision.sh")
	provRan := filepath.Join(dir, "provision-ran.log")
	record := `{"host":"made.example","port":2222,"user":"dev","host_key":"ssh-ed25519 AAAAZmFrZS1rZXktdGhhdC1pcy1ub3QtcmVhbA=="}`
	require.NoError(t, os.WriteFile(provPath, []byte("#!/bin/sh\ntouch '"+provRan+"'\nprintf '%s' '"+record+"'\n"), 0o755))
	delPath := filepath.Join(dir, "delete.sh")
	require.NoError(t, os.WriteFile(delPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": provPath, "delete_cmd": delPath}})
	optInHookAgent(t, true)
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, "claude", "work")
	require.NoError(t, err)
	// The override claude's shape check must refuse: it sets the agent's own
	// identity directory, so the launched agent would read credentials the
	// account scope never placed.
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	cfg.ProgramOverrides = map[string]string{"claude": "CLAUDE_CONFIG_DIR=/other claude"}
	require.NoError(t, config.SaveConfig(cfg))

	_, err = NewInstance(InstanceOptions{Title: "hooked", Path: repo, Program: tmux.ProgramClaude,
		Backend: BackendHook, Account: "work", SandboxCredentials: &recorder{}})
	require.Error(t, err, "the command-shape proof refuses before any hook script runs")
	assert.Contains(t, err.Error(), "backend=hook", "the refusal names THIS backend, not ssh's")
	assert.NoFileExists(t, provRan, "and provision_cmd never ran for it")
}

func TestProvisionedHookSessionKeepsItsWorkspaceProvisioner(t *testing.T) {
	sp := &sandboxProvisioner{spec: ProvisionSpec{Title: "hooked"}}
	p := newHookProvisioner(hookState{}, "hooked")
	p.hooks.DeleteCmd = "/bin/true"
	p.hooks.ProvisionCmd = "/bin/true"
	b := p.provisionedBackend(sp)
	hook, ok := b.(*HookBackend)
	require.True(t, ok)
	assert.Same(t, sp, hook.sandbox, "the backend retains the workspace provisioner")
	inst := &Instance{backend: b}
	assert.Same(t, sp, inst.sandboxProvisioner(),
		"the account paths reach the session's workspace through it")

	inert := &Instance{backend: newHookProvisioner(hookState{}, "idle").provisionedBackend(nil)}
	assert.Nil(t, inert.sandboxProvisioner(),
		"a hook backend without a workspace answers nil — the unprovisioned-hook answer")
}

// hookRestoredFrom is restartedFrom's provision_cmd arm: a hook row reloaded
// after a daemon restart gets its account workspace — and its W1.1 identity —
// rebuilt from the persisted record alone (#5571 hook lane). The record's own
// machine is the dialled target; the licence that provision set under is the
// opt-in, so spec.AccountSyncHost stays empty.
func hookRestoredFrom(t *testing.T, f *swapFixture) *Instance {
	t.Helper()
	data := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
		DeleteCmd: "/bin/true", Slug: "hooked", HasKnownHostsDir: true,
		AccountSync: true, Host: "made.example", Port: 2222, User: "dev",
		SessionDir: f.dir, RepoRoot: f.inst.Path,
		OperatorCreated: true,
	}}
	backend, _, err := restoreRuntimeCleanupWithAccount("swap", "remote", data,
		restoredAccount{Name: "work", Agent: tmux.ProgramClaude, Program: tmux.ProgramClaude})
	require.NoError(t, err)
	p := backend.(*HookBackend).sandbox
	require.NotNil(t, p, "the account-sync half of the record rebuilds the workspace provisioner")
	p.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		return localShell{}.Run(d, script, stdin, combined)
	}
	inst := &Instance{
		Title: "swap", Path: f.inst.Path, Program: tmux.ProgramClaude,
		Account: "work", accountAgent: tmux.ProgramClaude,
		backend: backend, started: true, Tabs: []*Tab{newRemoteAgentTab()},
	}
	inst.agentSrv = f.srv
	inst.SetOffBoxSwapPersist(func(*Instance) error { return nil })
	return inst
}

// The reattached hook session re-derives the operator's sandbox_agent_config at
// swap admission under its own licence (AccountSyncHook), the same rule the
// listed-host arm keeps (#5571 hook lane): a record with no repo config to copy
// from would otherwise stage a bare agent and the rotation would delete the
// scope that held the provision-time copy.
func TestAgentConfigSurvivesAnOffBoxAccountSwapOnARestoredHookSession(t *testing.T) {
	wholeCopySync(t)
	f := newSwapFixture(t)
	cfg, err := config.LoadConfig()
	require.NoError(t, err)
	cfg.SandboxAgentConfig = []string{"claude:settings.json", "claude:CLAUDE.md"}
	require.NoError(t, config.SaveConfig(cfg))
	optInHookAgent(t, true)

	opHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(opHome, "settings.json"), []byte(`{"model":"opus"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(opHome, "CLAUDE.md"), []byte("be terse"), 0o600))

	inst := hookRestoredFrom(t, f)
	w := inst.sandboxProvisioner().account
	require.NotNil(t, w)
	require.True(t, w.spec.AccountSyncHook)
	require.Empty(t, w.spec.AccountSyncHost, "a hook session names no listed host — the opt-in is its licence")
	require.Empty(t, w.spec.AgentConfigFiles, "the rebuild carries no provision-time selection")

	hostScope := os.Getenv("CLAUDE_CONFIG_DIR")
	t.Setenv("CLAUDE_CONFIG_DIR", opHome)
	inst.agentSrv = hostEnvServer{f.srv, t, hostScope}

	_, err = inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)

	assert.Equal(t, secretAlt, f.hostCred(t, "account"), "the new account is live")
	assert.Equal(t, `{"model":"opus"}`, readOrEmpty(filepath.Join(f.dir, "account", "settings.json")),
		"the operator's model settings were re-derived and staged for the swapped-in account")
	assert.Equal(t, "be terse", readOrEmpty(filepath.Join(f.dir, "account", "CLAUDE.md")))
	assert.Equal(t, []string{"claude:settings.json", "claude:CLAUDE.md"},
		inst.sandboxProvisioner().account.spec.AgentConfigFiles,
		"the re-derived selection is retained on the workspace for any later swap")
}

// The other half of the same finding: a restored hook session whose opt-in was
// revoked while the daemon was down refuses the swap at the send licence — the
// same refuse-at-the-send rule the listed arm keeps, and the swap's staging
// never touches the machine.
func TestRestoredHookSessionSwapRefusesARevokedOptIn(t *testing.T) {
	wholeCopySync(t)
	f := newSwapFixture(t)
	inst := hookRestoredFrom(t, f)
	optInHookAgent(t, false)

	_, err := inst.SwapOffBoxAccount("alt", false, "")
	require.ErrorContains(t, err, "hook_credentials.agent is off")
	assert.Equal(t, secretWork, readOrEmpty(f.workReg), "A's registry copy is untouched")
	assert.Equal(t, secretWork, f.hostCred(t, "account"), "and the scope still runs A")
}

// The composite teardown a restored account-bearing hook session returns is the
// same order the live provision composes: the workspace first (its write-back
// pull runs before the scope is removed), then the machine — and it is what a
// reattach re-binds, never the workspace reaper alone.
func TestRestoredHookTeardownReapsWorkspaceThenMachine(t *testing.T) {
	listBox1(t)
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, "claude", "work")
	require.NoError(t, err)
	repo := initTempGitRepo(t)
	sessionDir := t.TempDir()
	order := filepath.Join(t.TempDir(), "order.log")
	delScript := filepath.Join(t.TempDir(), "delete.sh")
	require.NoError(t, os.WriteFile(delScript,
		[]byte("#!/bin/sh\nprintf machine >> '"+order+"'\n"), 0o755))

	data := &RuntimeCleanupData{Hook: &HookRuntimeCleanupData{
		DeleteCmd: delScript, Slug: "reaped", HasKnownHostsDir: true,
		AccountSync: true, Host: "made.example", Port: 2222, User: "dev",
		SessionDir: sessionDir, RepoRoot: repo, OperatorCreated: true,
	}}
	backend, teardown, err := restoreRuntimeCleanupWithAccount("reaped", "remote", data,
		restoredAccount{Name: "work", Agent: tmux.ProgramClaude, Program: tmux.ProgramClaude})
	require.NoError(t, err)
	require.NotNil(t, teardown)
	sp := backend.(*HookBackend).sandbox
	require.NotNil(t, sp)
	var ran []string
	sp.runCommandFn = func(d time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
		ran = append(ran, script)
		f, ferr := os.OpenFile(order, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		require.NoError(t, ferr)
		_, _ = f.WriteString("workspace\n")
		require.NoError(t, f.Close())
		return localShell{}.Run(d, script, stdin, combined)
	}

	require.NoError(t, teardown())

	assert.NotEmpty(t, ran, "the workspace half ran — its pull/reap scripts")
	log, err := os.ReadFile(order)
	require.NoError(t, err)
	assert.Equal(t, "machine", lastToken(string(log)),
		"the machine teardown ran LAST — delete_cmd stays conclusive after the workspace")
}

func lastToken(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// handoffInPlaceBackend admits the hook backend's "remote" discriminator, so an
// account-bearing provision_cmd session is a swap candidate for limit failover
// and the committed-swap recovery — while launch_cmd and accountless hook
// sessions stay excluded by the availability layer (Codex P2 on this lane).
func TestAutomaticAccountSwapAdmitsAnAccountBearingHookSession(t *testing.T) {
	acct := writeAccount(t, "claude", testSecretA)

	// The predicate itself: the backend kind, nothing about the account.
	assert.True(t, handoffInPlaceBackend("remote"))
	assert.False(t, handoffInPlaceBackend("docker"),
		"docker stays a non-goal — its embedded remote backend is not a parity target")

	hookWith := func(accountDir bool) *Instance {
		inst := &Instance{Title: "hooked"}
		p := &sandboxProvisioner{spec: ProvisionSpec{Title: "hooked"}}
		if accountDir {
			p.account = &sandboxWorkspace{shell: p, spec: ProvisionSpec{
				Account:           acct,
				AccountSyncHook:   true,
				OperatorCreated:   true,
				AccountSyncTarget: accountSyncTarget{Host: "made.example", Port: 22, User: "dev"}}}
		}
		inst.SetBackend(&HookBackend{provisioner: newHookProvisioner(hookState{}, "hooked"), sandbox: p})
		inst.agentSrv = &remoteAgentServer{idPlaneKnown: true, features: []string{accountSwapFeature}}
		return inst
	}

	assert.True(t, hookWith(true).SupportsAutomaticAccountSwap(),
		"an account-bearing provision_cmd session is an automatic-swap candidate")

	// The availability layer still fences the two hook shapes that have no
	// synced scope: a launch_cmd backend (no workspace) and a provision_cmd
	// session the opt-in never licensed (workspace, no account).
	launchOnly := &Instance{Title: "idle"}
	launchOnly.SetBackend(newHookProvisioner(hookState{}, "idle").provisionedBackend(nil))
	launchOnly.agentSrv = &remoteAgentServer{idPlaneKnown: true, features: []string{accountSwapFeature}}
	assert.False(t, launchOnly.SupportsAutomaticAccountSwap(),
		"a launch_cmd hook session has no workspace — nothing to swap")

	accountless := hookWith(false)
	assert.False(t, accountless.SupportsAutomaticAccountSwap(),
		"an accountless provision_cmd session has no synced scope — nothing to swap")
}

// The durable creator verdict (#8272 credential review, P2-1): a hook lane a
// sandbox session dispatched is licensed for the account only when the
// verdict its create stamped says the creator could itself have held one. It
// rides the spec beside OperatorCreated and is honoured on every send AFTER
// the live licence read — so a lane dispatched while the opt-in was off never
// gains the account when the operator turns it on, and an operator-created
// row carries no verdict to honour.
func TestHookSendLicenceHonoursTheStampedCreatorVerdict(t *testing.T) {
	listBox1(t)
	acct := writeAccount(t, "claude", testSecretA)
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	optInHookAgent(t, true)
	spec := func() ProvisionSpec {
		return ProvisionSpec{RepoRoot: repo, Account: acct, AccountSyncHook: true,
			AccountSyncTarget: accountSyncTarget{Host: "made.example", Port: 22, User: "dev"}}
	}

	operator := spec()
	operator.OperatorCreated = true
	require.NoError(t, accountSendLicence(operator),
		"an operator-created row carries no verdict — the live licence decides")

	eligible := spec()
	eligible.CreatorAccountEligible = true
	require.NoError(t, accountSendLicence(eligible),
		"a creator stamped eligible at the create may send under the live licence")

	// The veto: CreatorAccountEligible=false on a sandbox-dispatched spec is a
	// determined no, independent of what the licence reads NOW.
	stampedOut := spec()
	err := accountSendLicence(stampedOut)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not itself hold an account")
	assert.Contains(t, err.Error(), "Nothing was sent")

	// And the licence still gates FIRST — a revoked opt-in answers its own
	// refusal for the stamped-out lane too, never the verdict's.
	optInHookAgent(t, false)
	err = accountSendLicence(stampedOut)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hook_credentials.agent")
}

// The verdict at the provision itself: a create the daemon stamped ineligible
// (dispatched by a session that could not hold an account) is refused at the
// send-licence check after provision_cmd has named the machine — the account
// never reaches the transport. A lane stamped eligible is handed the account
// exactly as an operator's create is: provision_cmd's record is the target,
// and only the dial stops it.
func TestHookProvisionHonoursTheStampedCreatorVerdict(t *testing.T) {
	listBox1(t)
	dir := t.TempDir()
	provPath := filepath.Join(dir, "provision.sh")
	delPath := filepath.Join(dir, "delete.sh")
	record := `{"host":"made.example","port":2222,"user":"dev","host_key":"ssh-ed25519 AAAAZmFrZS1rZXktdGhhdC1pcy1ub3QtcmVhbA=="}`
	provRan := filepath.Join(dir, "provision-ran.log")
	require.NoError(t, os.WriteFile(provPath,
		[]byte("#!/bin/sh\ntouch '"+provRan+"'\nprintf '%s' '"+record+"'\n"), 0o755))
	require.NoError(t, os.WriteFile(delPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	repo := initTempGitRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://example.invalid/fixture.git")
	writeInRepoConfig(t, repo, map[string]any{"remote_hooks": map[string]any{
		"provision_cmd": provPath, "delete_cmd": delPath}})
	optInHookAgent(t, true)
	home, err := config.GetConfigDir()
	require.NoError(t, err)
	_, err = agentaccount.Register(home, "claude", "work")
	require.NoError(t, err)
	prevBin := sshSelfBinary
	sshSelfBinary = func() (string, error) { return "/bin/true", nil }
	t.Cleanup(func() { sshSelfBinary = prevBin })
	var captured ProvisionSpec
	prevProv := newHookSandboxProvisioner
	newHookSandboxProvisioner = func(spec ProvisionSpec, sshCmd, afBin, program string) *sandboxProvisioner {
		captured = spec
		return prevProv(spec, sshCmd, afBin, program)
	}
	t.Cleanup(func() { newHookSandboxProvisioner = prevProv })

	// The lane dispatched by a session that could not hold an account: the
	// verdict was stamped at its create — when the licence may have been off —
	// and it is honoured now that the licence reads on.
	_, err = NewInstance(InstanceOptions{Title: "stamped-out", Path: repo, Program: tmux.ProgramClaude,
		Backend: BackendHook, Account: "work", SandboxCredentials: &recorder{},
		CreatedBySandbox: "caller-1", CreatorAccountEligible: false})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not itself hold an account")
	assert.FileExists(t, provRan, "provision_cmd ran — the machine was named before the verdict refused the account")
	assert.Empty(t, captured.Account.Dir, "the account never reaches the workspace provisioner")

	// The eligible stamp is handed the same account an operator's create is.
	_, err = NewInstance(InstanceOptions{Title: "stamped-in", Path: repo, Program: tmux.ProgramClaude,
		Backend: BackendHook, Account: "work", SandboxCredentials: &recorder{},
		CreatedBySandbox: "caller-1", CreatorAccountEligible: true})
	require.Error(t, err, "the create proceeds to the transport — made.example dials nothing")
	assert.NotEmpty(t, captured.Account.Dir,
		"the stamped-eligible lane carries its account through to the workspace spec")
	assert.True(t, captured.AccountSyncHook)
}

// provision_cmd picks the machine — the operator's ssh-agent must never be
// forwarded to it (#8272 credential review, P3-2). The pin is deliberate:
// af's remote scripts never need agent forwarding, while a broad Host block
// in the operator's ssh_config would otherwise hand a signing oracle to a
// machine the repository's own script chose.
func TestHookProvisionSSHCommandNeverForwardsTheOperatorsAgent(t *testing.T) {
	cmd := hookProvisionSSHCommand("/tmp/known_hosts.test",
		&hookProvisionRecord{Host: "made.example", Port: 2222, User: "dev"})
	assert.Contains(t, cmd, "-o ForwardAgent=no",
		"the operator's ssh-agent is never forwarded to a machine provision_cmd chose")
}

// The contract-drift guard (#8272 review): accountCarriedHost admitted the
// spec while the project offered provision_cmd, but the runtime resolves the
// contract FRESH at Provision — a repo that became launch_cmd in between can
// no longer carry the account it was admitted with. launch_cmd supplies the
// sandbox's own credentials and never consumes spec.Account, so the session
// would run accountless while its row reports the selected account; the
// provision must refuse instead of misreporting.
func TestHookProvisionRefusesAnAccountWhenTheContractBecameLaunchCmd(t *testing.T) {
	repo := hookRepo(t, map[string]any{"remote_hooks": map[string]any{
		"launch_cmd": "/bin/true", "delete_cmd": "/bin/true"}})
	acct := writeAccount(t, "claude", testSecretA)

	_, err := hookRuntime{}.Provision(ProvisionSpec{RepoRoot: repo, Account: acct})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "launch_cmd")
	assert.Contains(t, err.Error(), "provision_cmd")
}
