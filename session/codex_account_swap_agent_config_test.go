package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/agentaccount"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// codexCredFile is codex's credential file (accountCredentialRel[codex]).
const codexCredFile = "auth.json"

// The two codex accounts' auth.json contents — structurally valid OAuth
// fixtures (fakeCodexAuth lives in sandbox_account_test.go): the claude
// fixture's shape would be refused by auth.json's own gate on any write-back.
var (
	codexSecretWork = fakeCodexAuth("tok-work", "acct-work")
	codexSecretAlt  = fakeCodexAuth("tok-alt", "acct-alt")
)

// codexSwapServer is the codex analogue of acctSwapServer: it runs the REAL
// scope rotation for codex (newScopeRotation(ProgramCodex) reads CODEX_HOME) on
// the host directory. acctSwapServer.swap() is hardcoded to claude, so a codex
// E2E swap needs this bespoke helper. scope is the host's live account scope,
// restored for the rotation (newScopeRotation derives the live scope from
// CODEX_HOME and requires it to be a session ".../account" path).
type codexSwapServer struct {
	AgentServer
	live, scope string
	can         bool
	rec         accountSwapRecorder
}

func (s *codexSwapServer) CanSwapAccount() (bool, error) { return s.can, nil }
func (s *codexSwapServer) AccountSwapStatus() (string, string, string, error) {
	o, p, id := s.rec.status()
	return o, p, id, nil
}
func (s *codexSwapServer) ScopedStageAccountSwap() (bool, error) { return true, nil }
func (s *codexSwapServer) SwapAccountInPlace(swapID string, scopedStage bool) (string, error) {
	return s.rec.run(swapID, func() (string, error) {
		os.Setenv("CODEX_HOME", s.scope) // rotate reads the host's live account scope
		rot, err := newScopeRotation(tmux.ProgramCodex, swapID, scopedStage)
		if err != nil {
			return "", err
		}
		if err := rot.rotate(); err != nil {
			return "", err
		}
		return "codex", nil
	})
}

func (s *codexSwapServer) DiscardAccountNext(swapID string) error {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	if swapID != "" {
		s.rec.cancelled = swapID
	}
	// The same binding rule production applies (#7788): only the stage bound
	// to this swap is removed, and a marker that cannot be read is a failure
	// rather than a silent "not mine". Both spellings are probed — the
	// discard cannot see which staging protocol the pair negotiated (#7793).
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
	return nil
}

// A fresh codex swap stages the operator's config.toml (with the forced file
// credential store) into the incoming scope, so the live scope carries it after
// the rotation. The control for the restored-path regression below.
func TestCodexAgentConfigSurvivesFreshSwap(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.Hosts = oneListedHost
	cfg.SandboxAgentConfig = []string{"codex:config.toml"}
	require.NoError(t, config.SaveConfig(cfg))

	workDir, err := agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	altDir, err := agentaccount.Register(home, tmux.ProgramCodex, "alt")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, codexCredFile), []byte(codexSecretWork), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(altDir, codexCredFile), []byte(codexSecretAlt), 0o600))

	repo := initTempGitRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://example.invalid/fixture.git")

	dir := t.TempDir()
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = localShell{}.Run
	acct := sessionenv.Account{Agent: tmux.ProgramCodex, Name: "work", Dir: workDir}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{
		Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target, Program: tmux.ProgramCodex,
		// Provision records the operator's selection on the spec; the swap
		// stages it from there, never by re-reading the global config.
		AgentConfigFiles: []string{"codex:config.toml"},
		// And the consent snapshot it shipped beside the session — the answer
		// the swap's staging and the in-sandbox relaunch both act on (#7644).
		AgentPolicy: swapPolicyBytes(t, false),
	}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w

	srv := &codexSwapServer{live: w.AccountDir(), scope: w.AccountDir(), can: true}
	t.Setenv("CODEX_HOME", w.AccountDir())
	inst := &Instance{
		Title: "codexswap", Path: repo, Program: tmux.ProgramCodex, Host: "box1",
		Account: "work", accountAgent: tmux.ProgramCodex,
		backend: &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir, HostName: "box1"}},
		started: true, Tabs: []*Tab{newRemoteAgentTab()},
	}
	inst.agentSrv = srv
	inst.SetOffBoxSwapPersist(func(*Instance) error { return nil })

	opHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(opHome, "config.toml"),
		[]byte(`model = "o3"`+"\n"+`cli_auth_credentials_store = "keyring"`+"\n"), 0o600))
	t.Setenv("CODEX_HOME", opHome)

	_, err = inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)

	got := readOrEmpty(filepath.Join(dir, "account", "config.toml"))
	assert.Contains(t, got, "cli_auth_credentials_store = 'file'", "file credential store forced through the swap")
	assert.NotContains(t, got, "keyring")
	assert.Equal(t, accessOnly(t, "codex", codexSecretAlt), readOrEmpty(filepath.Join(dir, "account", codexCredFile)), "codex credential swapped in, access-only (#8340)")
}

// The other half of the restored-workspace gate (Codex P2): a session that was
// provisioned with an EMPTY sandbox_agent_config selection is not a restored
// workspace — its spec legitimately carries no files. Enabling the global
// setting afterwards must not push newly selected files onto that old host at
// swap time: the provision-time selection is authoritative for the session's
// life.
func TestCodexFreshSwapKeepsAnEmptyProvisionSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.Hosts = oneListedHost
	cfg.SandboxAgentConfig = []string{"codex:config.toml"} // enabled AFTER provision
	require.NoError(t, config.SaveConfig(cfg))

	workDir, err := agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	altDir, err := agentaccount.Register(home, tmux.ProgramCodex, "alt")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, codexCredFile), []byte(codexSecretWork), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(altDir, codexCredFile), []byte(codexSecretAlt), 0o600))

	repo := initTempGitRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://example.invalid/fixture.git")

	dir := t.TempDir()
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = localShell{}.Run
	acct := sessionenv.Account{Agent: tmux.ProgramCodex, Name: "work", Dir: workDir}
	// Provision ran while the global selection was empty: no files on the spec
	// and restored=false — indistinguishable from a restored workspace before
	// the restored flag existed, which is the conflation being tested here.
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{
		Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target, Program: tmux.ProgramCodex,
		AgentPolicy: swapPolicyBytes(t, false), // the snapshot provision shipped (#7644)
	}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w

	srv := &codexSwapServer{live: w.AccountDir(), scope: w.AccountDir(), can: true}
	t.Setenv("CODEX_HOME", w.AccountDir())
	inst := &Instance{
		Title: "codexswap", Path: repo, Program: tmux.ProgramCodex, Host: "box1",
		Account: "work", accountAgent: tmux.ProgramCodex,
		backend: &sshBackend{provisioner: p, cleanup: &SSHRuntimeCleanupData{SessionDir: dir, HostName: "box1"}},
		started: true, Tabs: []*Tab{newRemoteAgentTab()},
	}
	inst.agentSrv = srv
	inst.SetOffBoxSwapPersist(func(*Instance) error { return nil })

	opHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(opHome, "config.toml"),
		[]byte(`model = "o3"`+"\n"+`cli_auth_credentials_store = "keyring"`+"\n"), 0o600))
	t.Setenv("CODEX_HOME", opHome)

	_, err = inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)

	assert.Empty(t, readOrEmpty(filepath.Join(dir, "account", "config.toml")),
		"a fresh workspace with an empty provision-time selection gains no files from a later global setting")
	assert.Empty(t, p.account.spec.AgentConfigFiles, "the provision-time selection stays empty")
	assert.Equal(t, accessOnly(t, "codex", codexSecretAlt), readOrEmpty(filepath.Join(dir, "account", codexCredFile)), "codex credential still swapped in, access-only (#8340)")
}

// The restore-then-swap regression for codex: a reattached session re-derives
// the operator's config.toml at swap admission, so the swapped-in codex gets the
// forced file credential store (not the keyring default the bug would leave) and
// the rest of the operator's config. The bug report's codex variant: a missing
// config.toml removes the cli_auth_credentials_store = "file" rewrite, leaving
// the swapped-in codex with its built-in default credential-store behaviour
// instead of the pinned file store in the account scope.
func TestCodexAgentConfigSurvivesSwapOnAReattachedSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", home)
	cfg := config.DefaultConfig()
	cfg.Hosts = oneListedHost
	cfg.SandboxAgentConfig = []string{"codex:config.toml"}
	require.NoError(t, config.SaveConfig(cfg))

	workDir, err := agentaccount.Register(home, tmux.ProgramCodex, "work")
	require.NoError(t, err)
	altDir, err := agentaccount.Register(home, tmux.ProgramCodex, "alt")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(workDir, codexCredFile), []byte(codexSecretWork), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(altDir, codexCredFile), []byte(codexSecretAlt), 0o600))

	repo := initTempGitRepo(t)
	runGit(t, repo, "remote", "add", "origin", "https://example.invalid/fixture.git")

	dir := t.TempDir()
	p := &sandboxProvisioner{sessionDir: dir}
	p.runCommandFn = localShell{}.Run
	acct := sessionenv.Account{Agent: tmux.ProgramCodex, Name: "work", Dir: workDir}
	w := &sandboxWorkspace{shell: p, SessionDir: dir, spec: ProvisionSpec{Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target, Program: tmux.ProgramCodex}}
	require.NoError(t, w.syncAccountIn(time.Minute))
	p.account = w

	// Simulate the daemon restart: rebuild the provisioner from the persisted
	// cleanup handle + the row's account, exactly as restoreAccountWorkspace does.
	data := &RuntimeCleanupData{SSH: &SSHRuntimeCleanupData{
		Config: config.SSHConfig{Host: "box1.example", User: "dev"}, SessionDir: dir, HostName: "box1",
	}}
	backend, _, err := restoreRuntimeCleanupWithAccount("codexswap", "ssh", data,
		restoredAccount{Name: "work", Agent: tmux.ProgramCodex, Program: tmux.ProgramCodex})
	require.NoError(t, err)
	rp := backend.(*sshBackend).provisioner
	rp.runCommandFn = localShell{}.Run
	rw := rp.account
	require.NotNil(t, rw)
	require.Empty(t, rw.spec.AgentConfigFiles, "restore repopulates no AgentConfigFiles (#5948)")
	// The row keeps no copy of the shipped policy either; the file provision
	// left beside the session is what the swap reads the consent from (#7644).
	require.NoError(t, os.WriteFile(rw.PolicyPath(), swapPolicyBytes(t, false), 0o600))

	srv := &codexSwapServer{live: rw.AccountDir(), scope: rw.AccountDir(), can: true}
	t.Setenv("CODEX_HOME", rw.AccountDir())
	inst := &Instance{
		Title: "codexswap", Path: repo, Program: tmux.ProgramCodex, Host: "box1",
		Account: "work", accountAgent: tmux.ProgramCodex,
		backend: backend, started: true, Tabs: []*Tab{newRemoteAgentTab()},
	}
	inst.agentSrv = srv
	inst.SetOffBoxSwapPersist(func(*Instance) error { return nil })

	opHome := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(opHome, "config.toml"),
		[]byte(`model = "o3"`+"\n"+`cli_auth_credentials_store = "keyring"`+"\n"), 0o600))
	t.Setenv("CODEX_HOME", opHome)

	_, err = inst.SwapOffBoxAccount("alt", false, "")
	require.NoError(t, err)

	got := readOrEmpty(filepath.Join(dir, "account", "config.toml"))
	require.NotEmpty(t, got, "config.toml was re-derived and staged for the restored swap (bug would leave it empty)")
	tree := map[string]any{}
	require.NoError(t, toml.Unmarshal([]byte(got), &tree), got)
	assert.Equal(t, "file", tree[codexCredStoreKey], "file credential store forced (keyring would re-expose the machine-wide identity)")
	assert.Equal(t, "o3", tree["model"], "the rest of the operator's config is kept")
	assert.NotContains(t, got, "keyring")
	assert.Equal(t, accessOnly(t, "codex", codexSecretAlt), readOrEmpty(filepath.Join(dir, "account", codexCredFile)), "codex credential swapped in, access-only (#8340)")
	assert.Equal(t, []string{"codex:config.toml"}, rp.account.spec.AgentConfigFiles,
		"the re-derived selection is retained on the restored workspace for any later swap")
}
