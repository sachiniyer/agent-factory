package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pushcred"
	"github.com/sachiniyer/agent-factory/session"
)

// The configured token source for lent push credentials (#8655), through the
// two daemon entry points every path reaches:
//
//   - the GitCredential route, which the in-sandbox git credential helper
//     (`git push`, fetch) and the gh shim both relay — one request shape, so
//     one route test covers both;
//   - pushCredentialForProvision, the provision-time clone of a create, a
//     restore's re-provision and a seed adopt.
//
// Each is proven to answer with ONLY the source's token (the machine login's
// read, pf.tokenReads, never runs) and to fail closed on every failure class.
// Every token here is fake.

const testSourceToken = "github_pat_8655FAKEsourceTOKEN0000000000000"

// resolveTo makes every project config resolve to the given [hook_credentials]
// table, push licensed, so a test needs no config files.
func (pf *pushFixture) resolveTo(t *testing.T, hc config.HookCredentialsConfig) {
	t.Helper()
	hc.Push = true
	prev := repoConfigFor
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		return &config.ResolvedConfig{Config: config.Config{HookCredentials: hc}}, nil
	}
	t.Cleanup(func() { repoConfigFor = prev })
}

func writeSourceFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "push-token")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	require.NoError(t, os.Chmod(path, mode))
	return path
}

func requireAnsweredWith(t *testing.T, code int, got GitCredentialResponse, msg, want string) {
	t.Helper()
	require.Equalf(t, 200, code, "refused: %s", msg)
	assert.Equal(t, pushCredentialUsername, got.Username)
	assert.Equal(t, want, got.Password)
}

// placements are the three placements that lend push credentials. The source
// governs all of them: someone who names a narrow token for a project expects
// every sandbox of that project to carry only it.
var tokenSourcePlacements = map[string]func(pf *pushFixture){
	"provision_cmd hook": func(pf *pushFixture) { pf.placeHook("me", "ref-me") },
	"listed host":        func(*pushFixture) {}, // the fixture's own placement
	"sandbox.ssh": func(pf *pushFixture) {
		pf.backends["me"] = "sandbox"
		pf.placements["me"] = session.PushPlacement{FreeFormSandbox: true, SandboxSSH: "ssh freebox", CallbackRef: "ref-me",
			Machine: session.RuntimeMachine{SandboxSSH: "ssh freebox"}}
		pf.setConfig(func(c *config.Config) { c.SandboxSSH, c.SandboxPushCredentials = "ssh freebox", true })
	},
}

func TestPushTokenSource_RouteLendsOnlyTheSource(t *testing.T) {
	for name, place := range tokenSourcePlacements {
		t.Run(name, func(t *testing.T) {
			for kind, hc := range map[string]config.HookCredentialsConfig{
				"file":    {PushTokenFile: writeSourceFile(t, testSourceToken+"\n", 0o600)},
				"command": {PushTokenCommand: "printf '%s\\n' " + testSourceToken},
			} {
				t.Run(kind, func(t *testing.T) {
					pf := newPushFixture(t)
					place(pf)
					pf.resolveTo(t, hc)
					code, got, msg := pf.askOwn(t)
					requireAnsweredWith(t, code, got, msg, testSourceToken)
					assert.Zero(t, pf.tokenReads.Load(), "the daemon's own login must not even be read")
				})
			}
		})
	}
}

// With no source the route is exactly what it was: the daemon's login.
func TestPushTokenSource_NoSourceLendsTheDaemonLogin(t *testing.T) {
	for name, place := range tokenSourcePlacements {
		t.Run(name, func(t *testing.T) {
			pf := newPushFixture(t)
			place(pf)
			pf.resolveTo(t, config.HookCredentialsConfig{})
			code, got, msg := pf.askOwn(t)
			requireAnswered(t, code, got, msg)
			assert.Equal(t, int32(1), pf.tokenReads.Load())
		})
	}
}

// failingSources are real sources that can't be used, one per failure the
// brief names.
func failingSources(t *testing.T) map[string]struct {
	hc     config.HookCredentialsConfig
	reason string
} {
	return map[string]struct {
		hc     config.HookCredentialsConfig
		reason string
	}{
		"missing file":      {config.HookCredentialsConfig{PushTokenFile: filepath.Join(t.TempDir(), "absent")}, pushcred.ReasonFileMissing},
		"group-readable":    {config.HookCredentialsConfig{PushTokenFile: writeSourceFile(t, testSourceToken, 0o640)}, pushcred.ReasonFileMode},
		"empty file":        {config.HookCredentialsConfig{PushTokenFile: writeSourceFile(t, "\n", 0o600)}, pushcred.ReasonEmpty},
		"multi-line file":   {config.HookCredentialsConfig{PushTokenFile: writeSourceFile(t, testSourceToken+"\n"+testSourceToken+"\n", 0o600)}, pushcred.ReasonMultiLine},
		"non-zero exit":     {config.HookCredentialsConfig{PushTokenCommand: "echo " + testSourceToken + "; echo " + testSourceToken + " >&2; exit 4"}, pushcred.ReasonExited},
		"empty output":      {config.HookCredentialsConfig{PushTokenCommand: "true"}, pushcred.ReasonEmpty},
		"multi-line output": {config.HookCredentialsConfig{PushTokenCommand: "echo a" + testSourceToken + "; echo b" + testSourceToken}, pushcred.ReasonMultiLine},
		"timeout":           {config.HookCredentialsConfig{PushTokenCommand: "sleep 30"}, pushcred.ReasonTimedOut},
	}
}

func shortSourceTimeout(t *testing.T) {
	prev := pushcred.TokenSourceTimeout
	pushcred.TokenSourceTimeout = 300 * time.Millisecond
	t.Cleanup(func() { pushcred.TokenSourceTimeout = prev })
}

func settingOf(hc config.HookCredentialsConfig) string {
	setting, _, _ := hc.PushTokenSource()
	return setting
}

func TestPushTokenSource_RouteFailsClosed(t *testing.T) {
	shortSourceTimeout(t)
	for name, place := range tokenSourcePlacements {
		t.Run(name, func(t *testing.T) {
			for kind, tc := range failingSources(t) {
				t.Run(kind, func(t *testing.T) {
					pf := newPushFixture(t)
					place(pf)
					pf.resolveTo(t, tc.hc)
					code, got, msg := pf.askOwn(t)
					requireRefused(t, code, got, msg, settingOf(tc.hc))
					assert.Contains(t, msg, tc.reason, "the refusal names the reason")
					assert.Contains(t, msg, "never falls back")
					assert.NotContains(t, msg, testSourceToken, "the source's bytes never reach the refusal")
					assert.Zero(t, pf.tokenReads.Load(), "no fallback to the daemon's own login")
				})
			}
		})
	}
}

// Every reason the reader can give becomes a refusal naming the setting and
// the reason — and none of the log-only detail.
func TestPushTokenSource_EveryReasonIsARegisteredRefusal(t *testing.T) {
	prev := pushTokenSourceRead
	t.Cleanup(func() { pushTokenSourceRead = prev })
	for _, setting := range []string{config.PushTokenFileSetting, config.PushTokenCommandSetting} {
		for _, reason := range pushcred.TokenSourceReasons {
			pf := newPushFixture(t)
			pf.placeHook("me", "ref-me")
			pf.resolveTo(t, config.HookCredentialsConfig{PushTokenCommand: "unused"})
			pushTokenSourceRead = func(context.Context, pushcred.TokenSource) (string, error) {
				return "", &pushcred.TokenSourceError{Setting: setting, Reason: reason, Detail: "/private/detail/path"}
			}
			code, got, msg := pf.askOwn(t)
			requireRefused(t, code, got, msg, setting)
			assert.Contains(t, msg, reason)
			assert.NotContains(t, msg, "/private/detail/path", "the detail is for the daemon log only")
			assert.Zero(t, pf.tokenReads.Load())

			_, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
			require.Error(t, err)
			assert.True(t, errors.Is(err, pushcred.ErrTokenSource), "the provisioner must see a source failure as one")
			assert.Contains(t, err.Error(), reason)
		}
	}
}

// The provision-time clone of a create, a restore's re-provision (the
// OpRestoring row) and a pending create all carry only the source's token.
func TestPushTokenSource_ProvisionLendsOnlyTheSource(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	pf.resolveTo(t, config.HookCredentialsConfig{PushTokenFile: writeSourceFile(t, testSourceToken+"\n", 0o600)})

	token, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.NoError(t, err)
	assert.Equal(t, testSourceToken, token)

	pf.me.SetStatusForTest(session.Lost)
	pf.me.SetInFlightOpForTest(session.OpRestoring)
	token, err = pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
	require.NoError(t, err, "a restore's re-provision clones with the source too")
	assert.Equal(t, testSourceToken, token)

	const pendingID = "pending-source-id"
	pf.mgr.mu.Lock()
	pf.mgr.pendingCreates[daemonInstanceKey(pf.repoA, "newbie")] = session.InstanceData{
		ID: pendingID, Title: "newbie", Status: session.Loading, InFlightOp: session.OpCreating,
		CreatedByOperator: true,
		Worktree:          session.GitWorktreeData{RepoPath: pf.me.Path},
	}
	pf.mgr.mu.Unlock()
	_, err = pf.mgr.sandboxTokens.mint(pendingID)
	require.NoError(t, err)
	token, err = pf.fetch(t, pendingID, "https://github.com/owner/repo.git")
	require.NoError(t, err)
	assert.Equal(t, testSourceToken, token)
	assert.Zero(t, pf.tokenReads.Load(), "the daemon's own login is never read")
}

func TestPushTokenSource_ProvisionFailsClosed(t *testing.T) {
	shortSourceTimeout(t)
	for kind, tc := range failingSources(t) {
		t.Run(kind, func(t *testing.T) {
			pf := newPushFixture(t)
			pf.placeHook("me", "ref-me")
			pf.resolveTo(t, tc.hc)
			for _, restoring := range []bool{false, true} {
				if restoring {
					pf.me.SetStatusForTest(session.Lost)
					pf.me.SetInFlightOpForTest(session.OpRestoring)
				}
				token, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
				require.Error(t, err)
				assert.Empty(t, token)
				assert.True(t, errors.Is(err, pushcred.ErrTokenSource))
				assert.Contains(t, err.Error(), settingOf(tc.hc))
				assert.Contains(t, err.Error(), tc.reason)
				assert.NotContains(t, err.Error(), testSourceToken)
			}
			assert.Zero(t, pf.tokenReads.Load(), "no fallback to the daemon's own login")
		})
	}
}

// Read at the request: rotating the file is the next answer; removing the
// source returns to the daemon's login; setting it again never serves a
// machine token read before.
func TestPushTokenSource_ChangesReachTheNextRequest(t *testing.T) {
	pf := newPushFixture(t)
	pf.placeHook("me", "ref-me")
	path := writeSourceFile(t, testSourceToken+"\n", 0o600)
	pf.resolveTo(t, config.HookCredentialsConfig{PushTokenFile: path})
	code, got, msg := pf.askOwn(t)
	requireAnsweredWith(t, code, got, msg, testSourceToken)

	require.NoError(t, os.WriteFile(path, []byte("github_pat_8655FAKErotated\n"), 0o600))
	code, got, msg = pf.askOwn(t)
	requireAnsweredWith(t, code, got, msg, "github_pat_8655FAKErotated")

	pf.resolveTo(t, config.HookCredentialsConfig{})
	code, got, msg = pf.askOwn(t)
	requireAnswered(t, code, got, msg)
	require.Equal(t, int32(1), pf.tokenReads.Load())

	pf.resolveTo(t, config.HookCredentialsConfig{PushTokenCommand: "echo github_pat_8655FAKEcommand"})
	code, got, msg = pf.askOwn(t)
	requireAnsweredWith(t, code, got, msg, "github_pat_8655FAKEcommand")
	assert.Equal(t, int32(1), pf.tokenReads.Load(), "a source set after a machine read is used, not the machine token")
}

// A config edit racing a request: the answer is given only for the source
// still configured after the read.
func TestPushTokenSource_ASourceChangedDuringTheReadIsRefused(t *testing.T) {
	t.Run("a source set while the machine login was read", func(t *testing.T) {
		pf := newPushFixture(t)
		pf.placeHook("me", "ref-me")
		pf.resolveTo(t, config.HookCredentialsConfig{})
		pf.onTokenRead = func() {
			pf.resolveTo(t, config.HookCredentialsConfig{PushTokenFile: "/etc/af/token"})
		}
		code, got, msg := pf.askOwn(t)
		requireRefused(t, code, got, msg, refusePushSourceChanged)
	})
	t.Run("the source replaced while it was read", func(t *testing.T) {
		pf := newPushFixture(t)
		pf.placeHook("me", "ref-me")
		pf.resolveTo(t, config.HookCredentialsConfig{PushTokenCommand: "echo " + testSourceToken})
		prev := pushTokenSourceRead
		t.Cleanup(func() { pushTokenSourceRead = prev })
		reads := 0
		pushTokenSourceRead = func(ctx context.Context, src pushcred.TokenSource) (string, error) {
			// Each read swaps the configured command, as an edit landing
			// mid-request would.
			reads++
			next := "echo other"
			if reads%2 == 0 {
				next = "echo " + testSourceToken
			}
			pf.resolveTo(t, config.HookCredentialsConfig{PushTokenCommand: next})
			return prev(ctx, src)
		}
		code, got, msg := pf.askOwn(t)
		requireRefused(t, code, got, msg, refusePushSourceChanged)
		_, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
		require.Error(t, err)
		assert.Contains(t, err.Error(), refusePushSourceChanged)
	})
}

// A session whose project config can't be resolved at the request is lent the
// daemon's login only while no source is configured anywhere.
func TestPushTokenSource_AnUnresolvableProjectRefusesWhileASourceIsConfigured(t *testing.T) {
	prevPause := hookPushLicenceRetryPause
	hookPushLicenceRetryPause = 0
	t.Cleanup(func() { hookPushLicenceRetryPause = prevPause })
	prevResolve, prevAnywhere := repoConfigFor, pushConfiguredAnywhere
	t.Cleanup(func() { repoConfigFor, pushConfiguredAnywhere = prevResolve, prevAnywhere })
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		return nil, errors.New("config does not load")
	}

	configured := true
	pushConfiguredAnywhere = func(context.Context, *config.Config) bool { return configured }
	pf := newPushFixture(t) // the listed host: its licence needs no project config
	code, got, msg := pf.askOwn(t)
	requireRefused(t, code, got, msg, refusePushSourceUnresolved)
	assert.Zero(t, pf.tokenReads.Load())

	configured = false
	code, got, msg = pf.askOwn(t)
	requireAnswered(t, code, got, msg)

	// A row that names no checkout can't be tied to a project either.
	configured = true
	_, err := pf.mgr.pushTokenFor(context.Background(), pf.me.ID, "  ", ownOrigin)
	require.Error(t, err)
	assert.Contains(t, err.Error(), refusePushSourceUnresolved)
	assert.True(t, strings.Contains(err.Error(), "never falls back"))
}

// Codex P1 on #8662, through the REAL resolver: the project's narrow source
// lives in its personal file, and a registry or personal file that can't be
// read must refuse — the route and the provision-time fetch alike — never
// degrade to "no personal layer" and lend the daemon's login.
func TestPushTokenSource_AnUnreadablePersonalPolicyRefuses(t *testing.T) {
	prevPause := hookPushLicenceRetryPause
	hookPushLicenceRetryPause = 0
	t.Cleanup(func() { hookPushLicenceRetryPause = prevPause })

	setup := func(t *testing.T, hook bool) (*pushFixture, config.Project) {
		t.Helper()
		pf := newPushFixture(t) // its AF home is the test's own temp dir
		if hook {
			pf.placeHook("me", "ref-me")
		}
		home := os.Getenv("AGENT_FACTORY_HOME")
		require.NotEmpty(t, home)
		require.NoError(t, os.WriteFile(filepath.Join(home, config.TomlConfigFileName),
			[]byte("[hook_credentials]\npush = true\n"), 0o600))
		project, err := config.RegisterProject(pf.me.Path)
		require.NoError(t, err)
		path, err := config.ProjectConfigTomlPath(project.ID)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("[hook_credentials]\npush_token_file = \""+
			writeSourceFile(t, testSourceToken+"\n", 0o600)+"\"\n"), 0o600))
		// Control: the real resolve finds the project's source.
		code, got, msg := pf.askOwn(t)
		requireAnsweredWith(t, code, got, msg, testSourceToken)
		require.Zero(t, pf.tokenReads.Load())
		return pf, project
	}
	breakages := map[string]func(t *testing.T, project config.Project){
		"corrupt registry record": func(t *testing.T, _ config.Project) {
			dir := filepath.Join(os.Getenv("AGENT_FACTORY_HOME"), config.ProjectRegistryDirName, "prj_cccccccccccccccccccccccccccccccc")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "project.json"), []byte(`{"schema_version": 999,
  "id": "prj_cccccccccccccccccccccccccccccccc", "checkout_id": "chk_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "root": "/repo", "checkout_root": "/repo", "relative_root": "."}`), 0o644))
			_, err := config.ListProjects()
			require.Error(t, err, "the record must make the registry unreadable")
		},
		"unreadable personal file": func(t *testing.T, project config.Project) {
			path, err := config.ProjectConfigTomlPath(project.ID)
			require.NoError(t, err)
			// A directory in the file's place: unreadable whoever runs the
			// test, root included.
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Mkdir(path, 0o700))
		},
	}
	for name, breakIt := range breakages {
		for _, hook := range []bool{true, false} {
			placement := "listed host"
			if hook {
				placement = "hook"
			}
			t.Run(name+"/"+placement, func(t *testing.T) {
				pf, project := setup(t, hook)
				breakIt(t, project)
				code, got, msg := pf.askOwn(t)
				assert.NotEqual(t, 200, code, "refused: %s", msg)
				assert.Empty(t, got.Password)
				if hook {
					_, err := pf.fetch(t, pf.me.ID, "https://github.com/owner/repo.git")
					require.Error(t, err, "the provision-time fetch refuses too")
				}
				assert.Zero(t, pf.tokenReads.Load(), "the daemon's own login is never read")
			})
		}
	}
}
