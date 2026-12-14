package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// Push credentials for provision_cmd hook sandboxes (#5571): the session half.
// The clone gets the credential through the provisioner's own ssh channel
// (stdin -> an exported variable a value-free helper reads), the live session
// gets it through the ordinary callback wiring, and a hook sandbox is exempt
// from the listed-host creator rule because its machine is per-session.

const stubCloneToken = "gho_cloneCREDENTIALfromTheDaemon0000000"

// fakePushSource is a SandboxCredentials that also answers the provision-time
// fetch, as the daemon's does.
type fakePushSource struct {
	fakeCreds
	pass    string
	passErr error
	asked   []string
}

func (f *fakePushSource) PushCredentialForProvision(_ context.Context, cloneURL string) (string, error) {
	f.asked = append(f.asked, cloneURL)
	return f.pass, f.passErr
}

// A provision_cmd hook mints a callback like ssh/sandbox; launch_cmd (or a
// repo config that cannot be resolved) gets nothing.
func TestMintForProvision_AProvisionCmdHookMints(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })

	src := &fakePushSource{}

	hookUsesProvisionCmd = func(string) (bool, error) { return true, nil }
	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, src)
	require.True(t, cred.Granted())
	assert.Equal(t, "secret", spec.CallbackToken, "a provision_cmd hook sandbox takes the ordinary callback")
	assert.Same(t, src, spec.PushCredentialSource,
		"the provision-time fetch seam rides the same minter when it offers one")

	// launch_cmd owns its transport and workspace: never injected.
	hookUsesProvisionCmd = func(string) (bool, error) { return false, nil }
	spec = ProvisionSpec{RepoRoot: "/repo"}
	cred = mintForProvision(&spec, BackendHook, src)
	assert.False(t, cred.Granted())
	assert.Empty(t, spec.CallbackToken)
	assert.Nil(t, spec.PushCredentialSource)

	// A minter that is not also a push source leaves the seam unset.
	spec = ProvisionSpec{RepoRoot: "/repo"}
	hookUsesProvisionCmd = func(string) (bool, error) { return true, nil }
	cred = mintForProvision(&spec, BackendHook, &fakeCreds{})
	assert.True(t, cred.Granted())
	assert.Nil(t, spec.PushCredentialSource)
}

// A refused mint must NOT drop the provision-time credential seam: the clone
// needs the GitHub token regardless of the callback's availability, and the
// degrade contract says a refused mint produces a callback-less session, not a
// failed provision (#8267). Before the fix the seam was attached only on the
// mint's success path, so a refused mint left it nil and the clone ran
// unauthenticated — failing on a private HTTPS origin the feature exists to
// serve.
func TestMintForProvision_PreservesThePushSeamOnARefusedMint(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	hookUsesProvisionCmd = func(string) (bool, error) { return true, nil }

	refusal := errors.New("refusing to give this sandbox a callback credential: the daemon's sandbox callback endpoint is not running")
	src := &fakePushSource{fakeCreds: fakeCreds{mintErr: refusal}}

	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, src)
	assert.False(t, cred.Granted())
	assert.Equal(t, refusal.Error(), cred.UnavailableReason,
		"the degraded reason must be the refusal's own text — surfaces render it verbatim")
	assert.Zero(t, src.skips, "a mint that ran and refused is the daemon's to record, not a skip")
	assert.Empty(t, spec.CallbackToken, "a refused mint leaves no callback")
	assert.Empty(t, spec.CallbackURL)
	assert.Same(t, src, spec.PushCredentialSource,
		"the provision-time fetch seam must survive a refused mint so the clone can still authenticate a private origin")
}

// End-to-end through the session half: a refused mint leaves the spec with the
// seam attached, so provisionCredential — which gates on the seam being non-nil —
// still runs the fetch and fills the clone credential. This is the path that
// was broken: the nil seam after a refusal meant the fetch never ran at all,
// and the clone proceeded unauthenticated against a private origin.
func TestProvisionCredential_FetchesAfterARefusedMint(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	hookUsesProvisionCmd = func(string) (bool, error) { return true, nil }

	// The daemon's shape: the callback mint refuses (endpoint down), but the
	// provision-time fetch still grants the GitHub token.
	src := &fakePushSource{
		fakeCreds: fakeCreds{mintErr: errors.New("endpoint down")},
		pass:      stubCloneToken,
	}
	spec := ProvisionSpec{
		RepoRoot:        "/repo",
		CloneURL:        "https://github.com/owner/repo.git",
		HookProvision:   true,
		PushCredentials: true,
	}
	cred := mintForProvision(&spec, BackendHook, src)
	require.False(t, cred.Granted(), "the mint refused")
	require.NotNil(t, spec.PushCredentialSource, "the seam survives the refusal")

	// The clone-time fetch runs despite the refused mint and fills its credential.
	w := &sandboxWorkspace{spec: spec}
	w.provisionCredential()
	assert.Equal(t, stubCloneToken, w.cloneCredential,
		"the clone credential must be fetched even when the callback mint refused so a private origin still clones")
	assert.Equal(t, []string{"https://github.com/owner/repo.git"}, src.asked,
		"the fetch is for the session's own origin, by construction")
}

// The fetch runs only for an opted-in hook provision, asks exactly once for the
// session's own clone URL, and degrades to the unauthenticated clone on a
// refusal.
func TestProvisionCredential_GatesOnTheHookOptIn(t *testing.T) {
	src := &fakePushSource{pass: stubCloneToken}

	w := &sandboxWorkspace{spec: ProvisionSpec{
		HookProvision: true, PushCredentials: true,
		PushCredentialSource: src, CloneURL: "https://github.com/owner/repo.git",
	}}
	w.provisionCredential()
	assert.Equal(t, stubCloneToken, w.cloneCredential)
	assert.Equal(t, []string{"https://github.com/owner/repo.git"}, src.asked,
		"the fetch is for the session's own origin, by construction")

	for name, mutate := range map[string]func(*sandboxWorkspace){
		"not a hook provision":  func(w *sandboxWorkspace) { w.spec.HookProvision = false },
		"licence off":           func(w *sandboxWorkspace) { w.spec.PushCredentials = false },
		"no source on the spec": func(w *sandboxWorkspace) { w.spec.PushCredentialSource = nil },
	} {
		w := &sandboxWorkspace{spec: ProvisionSpec{
			HookProvision: true, PushCredentials: true,
			PushCredentialSource: &fakePushSource{pass: stubCloneToken},
			CloneURL:             "https://github.com/owner/repo.git",
		}}
		mutate(w)
		w.provisionCredential()
		assert.Emptyf(t, w.cloneCredential, "%s", name)
	}

	// A refusal degrades rather than failing the provision.
	w = &sandboxWorkspace{spec: ProvisionSpec{
		HookProvision: true, PushCredentials: true,
		PushCredentialSource: &fakePushSource{passErr: errors.New("not licensed")},
		CloneURL:             "https://github.com/owner/repo.git",
	}}
	w.provisionCredential()
	assert.Empty(t, w.cloneCredential)
}

// The credential reaches the clone's helper through the step's environment,
// filled from stdin — never argv or a file.
func TestCredentialedGitScript_FeedsTheCredentialThroughStdin(t *testing.T) {
	w := &sandboxWorkspace{}
	script, stdin := w.credentialedGitScript("git clone x y")
	assert.Equal(t, "git clone x y", script)
	assert.Nil(t, stdin, "an uncredentialed step runs exactly as before")

	w.cloneCredential = stubCloneToken
	script, stdin = w.credentialedGitScript("git clone x y")
	assert.Contains(t, script, "export "+hookCloneCredentialVar+"=$(cat)")
	assert.Contains(t, script, "GIT_TERMINAL_PROMPT=0")
	require.NotNil(t, stdin)
	body, err := io.ReadAll(stdin)
	require.NoError(t, err)
	assert.Equal(t, stubCloneToken, string(body), "the token travels on stdin alone")
	assert.NotContains(t, script, stubCloneToken, "the script must never carry the value")
}

func TestHookCloneCredentialPair_ScopesTheValueFreeHelper(t *testing.T) {
	t.Setenv("GH_HOST", "")
	kv, ok := hookCloneCredentialPair("https://github.com/owner/repo.git")
	require.True(t, ok)
	assert.True(t, strings.HasPrefix(kv, "credential.https://github.com.helper="))
	assert.Contains(t, kv, "$"+hookCloneCredentialVar)
	assert.NotContains(t, kv, stubCloneToken, "the helper is value-free: it expands a variable name")

	for _, url := range []string{"git@github.com:owner/repo.git", "https://gitlab.com/owner/repo.git", "ssh://git@x/r"} {
		_, ok := hookCloneCredentialPair(url)
		assert.False(t, ok, url)
	}
}

// A credentialed hook provision persists a helper that reads the provision
// credential's variable, so remote git steps before the callback wiring
// (the restore-branch fetch) authenticate the same way.
func TestPersistCredentialCommand_ForACredentialedHookReadsTheCloneVariable(t *testing.T) {
	w := &sandboxWorkspace{SessionDir: "/s", spec: ProvisionSpec{CloneURL: "https://github.com/owner/repo.git"}}
	assert.Equal(t, gitPersistCredentialCommand(w.spec.CloneURL, w.WorkspacePath()), w.persistCredentialCommand(),
		"uncredentialed: the ordinary GH_TOKEN helper")

	w.cloneCredential = stubCloneToken
	cmd := w.persistCredentialCommand()
	assert.Contains(t, cmd, "credential.https://github.com.helper")
	assert.Contains(t, cmd, "$"+hookCloneCredentialVar)
	assert.NotContains(t, cmd, stubCloneToken)
}

// captureShell runs remote scripts locally (localShell's contract, stdin
// plumbed as remoteExecShell plumbs it through ssh) while recording them.
type captureShell struct {
	localShell
	scripts []string
	stdins  []string
}

func (r *captureShell) Run(timeout time.Duration, script string, stdin io.Reader, combined bool) ([]byte, error) {
	r.scripts = append(r.scripts, script)
	if stdin != nil {
		body, _ := io.ReadAll(stdin)
		r.stdins = append(r.stdins, string(body))
		stdin = strings.NewReader(string(body))
	}
	return r.localShell.Run(timeout, script, stdin, combined)
}

// The clone step, run end to end against a real git: the credential arrives on
// stdin into the exported variable the -c helper expands, and the persisted
// helper reads the same variable for the steps that follow.
func TestCloneWorkspace_LendsTheProvisionCredentialToARealGit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GH_HOST", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")

	dir := t.TempDir()
	// A bare repo standing in for the private origin: url.insteadOf rewrites the
	// https URL to it, so the real git clone succeeds with no server involved.
	fakeRemote := filepath.Join(dir, "remote.git")
	require.NoError(t, exec.Command("git", "init", "-q", "--bare", fakeRemote).Run())
	require.NoError(t, exec.Command("git", "config", "--global",
		"url."+fakeRemote+"/.insteadOf", "https://github.com/owner/repo.git").Run())

	shell := &captureShell{}
	src := &fakePushSource{pass: stubCloneToken}
	w := &sandboxWorkspace{
		shell:      shell,
		SessionDir: dir,
		spec: ProvisionSpec{
			Title: "t", CloneURL: "https://github.com/owner/repo.git",
			HookProvision: true, PushCredentials: true, PushCredentialSource: src,
		},
	}
	require.NoError(t, w.cloneWorkspace(time.Minute, time.Minute))

	require.NotEmpty(t, shell.scripts)
	assert.Equal(t, 3, strings.Count(shell.scripts[0], "credential.https://github.com.helper="),
		"the clone carries three -c entries: gitCloneCommand's GH_TOKEN helper, the empty reset, and the provision helper (the repo config does not exist yet)")
	assert.Contains(t, shell.scripts[0], "export "+hookCloneCredentialVar+"=$(cat)")
	require.NotEmpty(t, shell.stdins)
	assert.Equal(t, stubCloneToken, shell.stdins[0], "the credential crossed stdin")
	for _, s := range shell.scripts {
		assert.NotContains(t, s, stubCloneToken, "no remote script may carry the value")
	}
	persisted, err := exec.Command("git", "-C", w.WorkspacePath(), "config", "--local",
		"--get-all", "credential.https://github.com.helper").Output()
	require.NoError(t, err)
	assert.Contains(t, string(persisted), "$"+hookCloneCredentialVar,
		"the workspace's persisted helper reads the provision credential's variable")
	assert.NotContains(t, string(persisted), stubCloneToken)

	// Anti-vacuous: the clone really ran — the workspace holds the bare repo's
	// git directory.
	assert.DirExists(t, filepath.Join(w.WorkspacePath(), ".git"))
}

// The reconcile wires a hook-provisioned sandbox even when the session was NOT
// operator-created — provision_cmd made the machine for this session, so the
// listed-host creator rule does not apply.
func TestReconcilePushCredentials_WiresAnAgentCreatedHook(t *testing.T) {
	f := newPushWiringFixture(t, "https://github.com/owner/repo.git", true)
	f.w.spec.OperatorCreated = false // created by another session's af
	f.w.spec.HookProvision = true
	f.w.reconcilePushCredentials(time.Minute, false)

	assert.Equal(t, []string{"", f.w.pushHelperValue()}, f.localConfig(t, "credential.https://github.com.helper"),
		"an agent-created hook session is wired like the operator's own")
	assert.FileExists(t, f.w.PushShimPath())
	assert.FileExists(t, f.w.PushOriginPath())
}

// The same session on a LISTED host stays unwired — the creator rule is
// unchanged there.
func TestReconcilePushCredentials_StillSkipsAnAgentCreatedListedHost(t *testing.T) {
	f := newPushWiringFixture(t, "https://github.com/owner/repo.git", true)
	f.w.spec.OperatorCreated = false
	f.w.reconcilePushCredentials(time.Minute, false)
	assert.NoFileExists(t, f.w.PushShimPath())
	assert.NoFileExists(t, f.w.PushOriginPath())
}

// A provision_cmd hook placement carries its callback identity and no machine;
// a launch_cmd record (no HasKnownHostsDir) is no placement at all.
func TestPushCredentialPlacement_ReadsTheHookRuntime(t *testing.T) {
	hook := &HookBackend{cleanup: &HookRuntimeCleanupData{
		DeleteCmd: "x", Slug: "s", HasKnownHostsDir: true, CallbackRef: "ref-hook",
	}}
	got, ok := (&Instance{Title: "t", backend: hook}).PushCredentialPlacement()
	require.True(t, ok)
	assert.Equal(t, PushPlacement{Hook: true, CallbackRef: "ref-hook"}, got,
		"a hook placement names no machine — the taint model cannot see a per-session one")

	launch := &HookBackend{cleanup: &HookRuntimeCleanupData{DeleteCmd: "x", Slug: "s"}}
	_, ok = (&Instance{Title: "t", backend: launch}).PushCredentialPlacement()
	assert.False(t, ok, "launch_cmd records no provisioned workspace")
}

// The hook arm of Licensed is the per-project licence the daemon resolves —
// never a machine-level opt-in from the global file.
func TestPushPlacementLicensed_TheHookArmIsTheProjectLicence(t *testing.T) {
	p := PushPlacement{Hook: true, CallbackRef: "r"}
	assert.True(t, p.Licensed(&config.Config{}, "remote", true))
	assert.False(t, p.Licensed(&config.Config{}, "remote", false))
	assert.False(t, p.Licensed(&config.Config{}, "hook", true),
		"the persisted backend type is remote, not the kind's own string")
	assert.False(t, p.Licensed(nil, "remote", true))
}

// --- the transient resolve failure that must not be swallowed -----------------
//
// resolveHookProvisionCmd retries every resolve error within its budget and
// returns the last error so mintForProvision can degrade loudly. The previous
// implementation classified errors via config.ResolveWentUnanswered, treating
// any non-unanswered error as a final verdict about the path ("no
// provision_cmd"), but that "answered" class also held transient environmental
// failures — *fs.PathError reads (EMFILE/ENFILE/EIO), checkout-marker I/O
// errors, and git children that completed with a transient nonzero exit — which
// prove nothing about provision_cmd and were fabricated as "no provision_cmd"
// on the first try, routing the mint into the silent early return. These
// tests exercise the retry loop (resolveHookProvisionCmd) and the degrade
// (mintForProvision through the gate) for every error class.

// hookProbeUnanswered constructs the error shape the codebase classifies as
// "git never answered" — the same chain config.RepoFromPath produces when the
// child is killed or abandoned mid-read.
func hookProbeUnanswered(err string) error {
	return fmt.Errorf("%s: %w", err, config.ErrRepoProbeUnanswered)
}

// hookAnsweredFailure stands in for a resolved-but-invalid config: a real error
// that is NOT unanswered (config.ResolveWentUnanswered returns false for it).
// The fix retries every error class, so this is now retried and degraded on
// like any other.
func hookAnsweredFailure(err string) error {
	return errors.New(err)
}

// hookProbeTransientFsError constructs the raw *fs.PathError shape that escapes
// from the in-repo/global/legacy config readers and checkout-marker reads when
// the filesystem fails transiently (EMFILE/ENFILE/EIO). It does not carry
// config.ErrRepoProbeUnanswered, so the previous classification treated it as an
// answered verdict about the path — the bug.
func hookProbeTransientFsError(msg string) error {
	return fmt.Errorf("%s: %w", msg, &fs.PathError{
		Op: "read", Path: "/repo/.agent-factory/config.toml", Err: syscall.EIO,
	})
}

// hookProbeTransientGitExit constructs the shape a git child produces when it
// completes with a nonzero exit for a transient infrastructure reason (EIO
// inside git). config.probeWentUnanswered classifies a completed nonzero exit
// as "answered" (git ran, diagnosed, exited), so the error does not carry
// config.ErrRepoProbeUnanswered — but the exit proves nothing about the path
// if the failure was environmental.
func hookProbeTransientGitExit(msg string) error {
	err := exec.Command("false").Run()
	if err == nil {
		panic("false did not exit nonzero")
	}
	return fmt.Errorf("%s: %w", msg, err)
}

// TestResolveHookProvisionCmd_RetriesAnUnansweredProbeAndSucceeds: the first
// attempts go unanswered (transient load), the last succeeds — the retry loop
// must not fabricate false from the transient failures.
func TestResolveHookProvisionCmd_RetriesAnUnansweredProbeAndSucceeds(t *testing.T) {
	prevAttempts, prevPause := hookProbeAttempts, hookProbeRetryPause
	hookProbeAttempts, hookProbeRetryPause = 3, 0
	t.Cleanup(func() { hookProbeAttempts, hookProbeRetryPause = prevAttempts, prevPause })

	calls := 0
	resolve := func(string) (*config.ResolvedConfig, error) {
		calls++
		if calls < 3 {
			return nil, hookProbeUnanswered("git rev-parse timed out")
		}
		return &config.ResolvedConfig{RemoteHooks: &config.RemoteHooks{ProvisionCmd: "make-machine"}}, nil
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	require.NoError(t, err, "the retry must surface the eventual answer, not the transient failure")
	assert.True(t, got, "the repo uses provision_cmd")
	assert.Equal(t, 3, calls, "two unanswered attempts were retried before the third succeeded")
}

// TestResolveHookProvisionCmd_ReturnsErrorOnPersistentUnanswered: every attempt
// goes unanswered, so the function returns the error rather than fabricating
// false. mintForProvision turns this into a loud degrade.
func TestResolveHookProvisionCmd_ReturnsErrorOnPersistentUnanswered(t *testing.T) {
	prevAttempts, prevPause := hookProbeAttempts, hookProbeRetryPause
	hookProbeAttempts, hookProbeRetryPause = 3, 0
	t.Cleanup(func() { hookProbeAttempts, hookProbeRetryPause = prevAttempts, prevPause })

	probe := hookProbeUnanswered("git was killed")
	resolve := func(string) (*config.ResolvedConfig, error) { return nil, probe }
	got, err := resolveHookProvisionCmd("/repo", resolve)
	assert.False(t, got, "persistent unknown is not a verdict about provision_cmd")
	require.Error(t, err)
	assert.ErrorIs(t, err, config.ErrRepoProbeUnanswered, "the returned error must carry the unanswered sentinel")
}

// TestResolveHookProvisionCmd_RetriesEveryFailureBeforeDegrading: a resolve that
// fails with any error — including an "answered" failure shape like
// not-a-repo or invalid-config — is retried within the budget and the error is
// returned, so mintForProvision can degrade loudly. The previous implementation
// treated non-unanswered errors as final verdicts about the path (returning
// false, nil on attempt 1), but the "answered" class also holds transient
// environmental failures that prove nothing about provision_cmd.
func TestResolveHookProvisionCmd_RetriesEveryFailureBeforeDegrading(t *testing.T) {
	prevAttempts, prevPause := hookProbeAttempts, hookProbeRetryPause
	hookProbeAttempts, hookProbeRetryPause = 3, 0
	t.Cleanup(func() { hookProbeAttempts, hookProbeRetryPause = prevAttempts, prevPause })

	calls := 0
	probeErr := hookAnsweredFailure("not a git repository")
	resolve := func(string) (*config.ResolvedConfig, error) {
		calls++
		return nil, probeErr
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	assert.False(t, got, "a failure is not a verdict about provision_cmd")
	require.Error(t, err, "every failure must be returned as an error, never fabricated as (false, nil)")
	assert.Equal(t, probeErr, err, "the returned error must be the resolver's own error")
	assert.Equal(t, 3, calls, "every failure must be retried within the budget, not just unanswered")
}

// TestResolveHookProvisionCmd_AnsweredNoProvisionCmd: a resolved repo that does
// not use provision_cmd (launch_cmd only) returns false without error.
func TestResolveHookProvisionCmd_AnsweredNoProvisionCmd(t *testing.T) {
	resolve := func(string) (*config.ResolvedConfig, error) {
		return &config.ResolvedConfig{RemoteHooks: &config.RemoteHooks{LaunchCmd: "launch.sh"}}, nil
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	assert.False(t, got)
	assert.NoError(t, err)
}

// TestResolveHookProvisionCmd_NilRemoteHooks: a resolved repo with no
// remote_hooks at all returns false without error.
func TestResolveHookProvisionCmd_NilRemoteHooks(t *testing.T) {
	resolve := func(string) (*config.ResolvedConfig, error) {
		return &config.ResolvedConfig{}, nil
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	assert.False(t, got)
	assert.NoError(t, err)
}

// TestResolveHookProvisionCmd_RetriesAndErrorsOnATransientFsError: the core
// regression. A raw *fs.PathError (EIO reading the in-repo config) does NOT
// carry config.ErrRepoProbeUnanswered, so the previous classification treated
// it as an answered verdict about the path and fabricated (false, nil) on the
// first try. The fix retries every error, so a transient fs failure is retried
// within the budget and the error is returned for the loud degrade.
func TestResolveHookProvisionCmd_RetriesAndErrorsOnATransientFsError(t *testing.T) {
	prevAttempts, prevPause := hookProbeAttempts, hookProbeRetryPause
	hookProbeAttempts, hookProbeRetryPause = 3, 0
	t.Cleanup(func() { hookProbeAttempts, hookProbeRetryPause = prevAttempts, prevPause })

	calls := 0
	probeErr := hookProbeTransientFsError("failed to read in-repo config")
	resolve := func(string) (*config.ResolvedConfig, error) {
		calls++
		return nil, probeErr
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	assert.False(t, got, "a transient fs failure is not a verdict about provision_cmd")
	require.Error(t, err, "a transient fs failure must not be fabricated as (false, nil)")
	assert.Equal(t, probeErr, err, "the returned error must be the resolver's own fs error")
	assert.Equal(t, 3, calls, "a transient fs error must be retried within the budget, not treated as answered-final")
	assert.False(t, config.ResolveWentUnanswered(probeErr),
		"the probe error must NOT be classified unanswered — this is the gap the previous classification fell into")
}

// TestResolveHookProvisionCmd_RetriesAndErrorsOnATransientGitExit: a git child
// that completes with a nonzero exit (here standing in for a transient EIO
// inside git) is classified as "answered" by config.probeWentUnanswered, so it
// does NOT carry config.ErrRepoProbeUnanswered. The previous classification
// treated it as a final verdict, but a transient nonzero exit proves nothing
// about the path. The fix retries every error.
func TestResolveHookProvisionCmd_RetriesAndErrorsOnATransientGitExit(t *testing.T) {
	prevAttempts, prevPause := hookProbeAttempts, hookProbeRetryPause
	hookProbeAttempts, hookProbeRetryPause = 3, 0
	t.Cleanup(func() { hookProbeAttempts, hookProbeRetryPause = prevAttempts, prevPause })

	calls := 0
	probeErr := hookProbeTransientGitExit("failed to get git repo root")
	resolve := func(string) (*config.ResolvedConfig, error) {
		calls++
		return nil, probeErr
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	assert.False(t, got, "a transient git exit is not a verdict about provision_cmd")
	require.Error(t, err, "a transient git exit must not be fabricated as (false, nil)")
	assert.Equal(t, probeErr, err, "the returned error must be the resolver's own git exit error")
	assert.Equal(t, 3, calls, "a transient git exit must be retried within the budget, not treated as answered-final")
	assert.False(t, config.ResolveWentUnanswered(probeErr),
		"the probe error must NOT be classified unanswered — this is the gap the previous classification fell into")
}

// TestResolveHookProvisionCmd_RetriesATransientFsErrorAndSucceeds: the first
// attempts fail with a transient *fs.PathError, the last succeeds. The retry
// loop must surface the eventual answer rather than fabricating false from the
// transient failure on attempt 1.
func TestResolveHookProvisionCmd_RetriesATransientFsErrorAndSucceeds(t *testing.T) {
	prevAttempts, prevPause := hookProbeAttempts, hookProbeRetryPause
	hookProbeAttempts, hookProbeRetryPause = 3, 0
	t.Cleanup(func() { hookProbeAttempts, hookProbeRetryPause = prevAttempts, prevPause })

	calls := 0
	resolve := func(string) (*config.ResolvedConfig, error) {
		calls++
		if calls < 3 {
			return nil, hookProbeTransientFsError("failed to read in-repo config")
		}
		return &config.ResolvedConfig{RemoteHooks: &config.RemoteHooks{ProvisionCmd: "make-machine"}}, nil
	}
	got, err := resolveHookProvisionCmd("/repo", resolve)
	require.NoError(t, err, "the retry must surface the eventual answer, not the transient failure")
	assert.True(t, got, "the repo uses provision_cmd")
	assert.Equal(t, 3, calls, "two transient fs failures were retried before the third succeeded")
}

// TestMintForProvision_DegradesLoudlyOnAnUnansweredHookProbe: the core bug. A
// transient resolve failure must not take the "this kind never had a callback"
// silent early return. Instead, the push seam is attached (the clone needs the
// GitHub token regardless) and UnavailableReason records why no callback was
// granted — breaking the silence the feature exists to prevent.
func TestMintForProvision_DegradesLoudlyOnAnUnansweredHookProbe(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	probeErr := hookProbeUnanswered("git never answered")
	hookUsesProvisionCmd = func(string) (bool, error) { return false, probeErr }

	src := &fakePushSource{}
	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, src)

	assert.False(t, cred.Granted(), "no callback was minted")
	assert.NotEmpty(t, cred.UnavailableReason,
		"the degrade must be loud — a transient probe failure is not the silent 'never had a callback' arm")
	assert.Contains(t, cred.UnavailableReason, "could not resolve the repo config")
	assert.Contains(t, cred.UnavailableReason, "git repository probe did not complete",
		"the reason must carry the unanswered sentinel's text so surfaces can classify it")
	assert.Equal(t, 0, src.mints, "no mint must have run — the callback could not be delivered to a provision_cmd we could not confirm")
	assert.Equal(t, 1, src.skips,
		"the skipped mint must be recorded through the seam, or the daemon reads the empty registry as a revocation (#8438)")
	assert.Same(t, src, spec.PushCredentialSource,
		"the push seam must be attached so the clone can still authenticate a private origin — the #8267/#8327 contract")
	assert.Empty(t, spec.CallbackToken)
	assert.Empty(t, spec.CallbackURL)
}

// TestMintForProvision_AnUnansweredProbeWithNoMinterStillDegrades: even with no
// daemon behind the session (a test, the in-sandbox agent-server), the
// unanswered probe degrades loudly rather than silently — the silence is
// exactly the failure this file documents it exists to prevent.
func TestMintForProvision_AnUnansweredProbeWithNoMinterStillDegrades(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	probeErr := hookProbeUnanswered("git never answered")
	hookUsesProvisionCmd = func(string) (bool, error) { return false, probeErr }

	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, nil)

	assert.False(t, cred.Granted())
	assert.NotEmpty(t, cred.UnavailableReason,
		"no minter is no excuse for silence — the probe failure must still be recorded")
	assert.Nil(t, spec.PushCredentialSource, "no minter means no push seam to attach")
}

// TestMintForProvision_DegradesLoudlyOnATransientFsProbeError: the end-to-end
// regression for the classified-as-answered bug. A transient *fs.PathError
// (EIO reading the in-repo config) does NOT carry config.ErrRepoProbeUnanswered,
// so the previous gate fabricated (false, nil) and routed the mint into the
// silent "this kind never had a callback" early return — no callback env, no
// push-credential seam, no MarkMintSkipped, no UnavailableReason, no log — while
// the provision's independent resolve succeeded and ran the provision_cmd
// contract. The fix treats every probe error as retryable, so the transient fs
// failure now reaches the loud-degrade path: push seam attached, skip recorded,
// reason surfaced.
func TestMintForProvision_DegradesLoudlyOnATransientFsProbeError(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	probeErr := hookProbeTransientFsError("failed to read in-repo config")
	hookUsesProvisionCmd = func(string) (bool, error) { return false, probeErr }

	src := &fakePushSource{}
	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, src)

	assert.False(t, cred.Granted(), "no callback was minted")
	assert.NotEmpty(t, cred.UnavailableReason,
		"a transient fs error must degrade loudly — it is not the silent 'never had a callback' arm")
	assert.Contains(t, cred.UnavailableReason, "could not resolve the repo config")
	assert.Contains(t, cred.UnavailableReason, "failed to read in-repo config",
		"the reason must carry the resolver's own error text so surfaces can see what failed")
	assert.Equal(t, 0, src.mints, "no mint must have run — the callback could not be delivered to a provision_cmd we could not confirm")
	assert.Equal(t, 1, src.skips,
		"the skipped mint must be recorded, or the daemon reads the empty registry as a revocation (#8438)")
	assert.Same(t, src, spec.PushCredentialSource,
		"the push seam must be attached so the clone can still authenticate a private origin — the #8267/#8327 contract")
	assert.Empty(t, spec.CallbackToken)
	assert.Empty(t, spec.CallbackURL)
}

// TestMintForProvision_DegradesLoudlyOnATransientGitExitProbeError: the
// end-to-end regression for the git-exit variant. A git child that completes
// with a transient nonzero exit is classified as "answered" by
// config.probeWentUnanswered, so it was fabricated as (false, nil) by the
// previous gate. The fix treats it as retryable and degrades loudly.
func TestMintForProvision_DegradesLoudlyOnATransientGitExitProbeError(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	probeErr := hookProbeTransientGitExit("failed to get git repo root")
	hookUsesProvisionCmd = func(string) (bool, error) { return false, probeErr }

	src := &fakePushSource{}
	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, src)

	assert.False(t, cred.Granted(), "no callback was minted")
	assert.NotEmpty(t, cred.UnavailableReason,
		"a transient git exit must degrade loudly — it is not the silent 'never had a callback' arm")
	assert.Contains(t, cred.UnavailableReason, "could not resolve the repo config")
	assert.Equal(t, 0, src.mints)
	assert.Equal(t, 1, src.skips,
		"the skipped mint must be recorded, or the daemon reads the empty registry as a revocation (#8438)")
	assert.Same(t, src, spec.PushCredentialSource,
		"the push seam must be attached so the clone can still authenticate a private origin")
	assert.Empty(t, spec.CallbackToken)
	assert.Empty(t, spec.CallbackURL)
}

// TestMintForProvision_AnsweredNoProvisionCmdIsTheSilentEarlyReturn: a repo
// that resolves "I'm not provision_cmd" (launch_cmd) takes the ordinary silent
// early return — nothing was lost, so there is nothing to say. This is the
// control for the degrade tests above: the silence is correct for a RESOLVED
// false, wrong for every error the probe now retries (unanswered, transient fs,
// transient git exit).
func TestMintForProvision_AnsweredNoProvisionCmdIsTheSilentEarlyReturn(t *testing.T) {
	prev := hookUsesProvisionCmd
	t.Cleanup(func() { hookUsesProvisionCmd = prev })
	hookUsesProvisionCmd = func(string) (bool, error) { return false, nil }

	src := &fakePushSource{}
	spec := ProvisionSpec{RepoRoot: "/repo"}
	cred := mintForProvision(&spec, BackendHook, src)

	assert.False(t, cred.Granted())
	assert.Empty(t, cred.UnavailableReason,
		"an answered false is the 'never had a callback' arm — nothing was lost, nothing to say")
	assert.Equal(t, 0, src.mints)
	assert.Zero(t, src.skips, "an answered false skipped nothing — no marker")
	assert.Nil(t, spec.PushCredentialSource, "launch_cmd owns its own transport — no push seam")
}
