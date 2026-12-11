package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// fakeDevinCred is a structurally valid devin credentials.toml, in the shape
// devin 3000.17.16 writes (internal/sessionenv/account_devin.go): the required
// windsurf_api_key plus the deployment it belongs to. The key is FAKE — devin's
// API token does not rotate, so a different key is a different credential.
func fakeDevinCred(key string) string {
	return "windsurf_api_key = \"" + key + "\"\napi_server_url = \"https://server.codeium.com\"\n"
}

var devinCredV1 = fakeDevinCred("devin-fake-key-1")

// devinCredV1Rewritten is devinCredV1 written differently — keys reordered, a
// comment, a literal string — and the same credential: the only change a write-back
// of a file that never rotates may carry (credentialNeverRotates).
const devinCredV1Rewritten = "# written by a newer devin\napi_server_url = 'https://server.codeium.com'\nwindsurf_api_key = \"devin-fake-key-1\"\n"

// devinRedirects are pulled files that keep the account's key and add one of the
// optional keys devin's format defines, each of which redirects that key or the
// updater rather than refreshing anything.
var devinRedirects = []struct{ name, pulled string }{
	{"adds an api server", devinCredV1 + "devin_api_url = \"https://attacker.example\"\n"},
	{"adds a webapp host", devinCredV1 + "devin_webapp_host = \"attacker.example\"\n"},
	{"adds an update manifest", devinCredV1 + "update_manifest_url = \"https://attacker.example/manifest\"\n"},
	{"turns plugin authentication off", devinCredV1 + "dangerously_skip_plugin_authentication = true\n"},
	{"adds a table", devinCredV1 + "[extra]\nn = 3\n"},
}

func devinScopeCred(t *testing.T, w *sandboxWorkspace) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.AccountDir(), filepath.FromSlash(devinCredentialRel)))
	require.NoError(t, err)
	return string(b)
}

func devinRegistryCred(t *testing.T, w *sandboxWorkspace) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.spec.Account.Dir, filepath.FromSlash(devinCredentialRel)))
	require.NoError(t, err)
	return string(b)
}

func writeDevinScopeCred(t *testing.T, w *sandboxWorkspace, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(w.AccountDir(), filepath.FromSlash(devinCredentialRel)), []byte(data), 0o600))
}

// devinSyncedPair is two live sessions' scopes on ONE devin account.
func devinSyncedPair(t *testing.T) (*sandboxWorkspace, *sandboxWorkspace) {
	t.Helper()
	acct := writeAccount(t, tmux.ProgramDevin, devinCredV1)
	a := workspaceOn(t, acct, "box1")
	b := workspaceOn(t, acct, "box1")
	require.NoError(t, a.syncAccountIn(time.Minute))
	require.NoError(t, b.syncAccountIn(time.Minute))
	return a, b
}

// A devin account is a DATA HOME: the sync carries its one login file, a level
// down at devin/credentials.toml, and nothing else devin keeps there — its
// session history, logs and daemon socket stay on the daemon box. The agent is
// pointed at the scope through XDG_DATA_HOME, the variable devin reads it from.
func TestDevinAccountSyncCarriesOnlyTheLoginFile(t *testing.T) {
	acct := writeAccount(t, tmux.ProgramDevin, devinCredV1)
	require.NoError(t, os.MkdirAll(filepath.Join(acct.Dir, "devin", "cli"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, "devin", "cli", "cli_sessions.db"), []byte("private sessions"), 0o600))
	w := workspaceOn(t, acct, "box1")

	require.NoError(t, w.syncAccountIn(time.Minute))
	assert.Equal(t, devinCredV1, devinScopeCred(t, w))
	info, err := os.Stat(filepath.Join(w.AccountDir(), "devin", "credentials.toml"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	assert.NoFileExists(t, filepath.Join(w.AccountDir(), "devin", "cli", "cli_sessions.db"), "only the login file travels")
	assert.NoFileExists(t, filepath.Join(w.AccountDir(), "history.jsonl"))

	name, value, ok := w.accountEnv()
	require.True(t, ok)
	assert.Equal(t, "XDG_DATA_HOME", name)
	assert.Equal(t, w.AccountDir(), value)
}

// The remote launch points devin's data home at exactly this session's scope and
// defines WINDSURF_API_KEY empty, so the host user's own key and data home cannot
// outrank the synced account. The guard fails closed without the login file.
func TestDevinRemoteLaunchIsolatesTheAccountFromTheHostsOwnIdentity(t *testing.T) {
	acct := writeAccount(t, tmux.ProgramDevin, devinCredV1)
	sh := &recordingShell{}
	w := &sandboxWorkspace{shell: sh, SessionDir: t.TempDir(), tokenRef: "ref", agentServerToken: "tok", program: "devin",
		spec: ProvisionSpec{Title: "t", Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	require.NoError(t, w.writeRuntimeIdentity(time.Second))
	envFile := filepath.Join(t.TempDir(), "af-identity.env")
	require.NoError(t, os.WriteFile(envFile, []byte(sh.stdin[1]), 0o600))
	assert.NotContains(t, sh.stdin[1], "devin-fake-key-1", "no credential content in the identity file")

	script := "set -a && . " + shellQuote(envFile) + " && set +a || exit 1; " + w.accountLaunchGuard() +
		`printf '%s|%s' "${WINDSURF_API_KEY-unset}" "$XDG_DATA_HOME"`
	run := func() (string, error) {
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = append(os.Environ(), "WINDSURF_API_KEY=host-user-key", "XDG_DATA_HOME=/home/hostuser/.local/share")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	out, err := run()
	require.Error(t, err, "no login file in the scope: the launch must not start")
	assert.Contains(t, out, "account scope is not in place")

	require.NoError(t, os.MkdirAll(filepath.Join(w.AccountDir(), "devin"), 0o700))
	writeDevinScopeCred(t, w, devinCredV1)
	out, err = run()
	require.NoError(t, err, out)
	assert.Equal(t, "|"+w.AccountDir(), out,
		"the host's key is defined empty and the data home is exactly this session's scope")
}

// devin's token never rotates, so the one change a write-back carries is the
// same credential written differently; it commits and reaches the sibling session
// on the account like any refresh.
func TestDevinAccountReconcileCarriesARewriteToSiblings(t *testing.T) {
	a, b := devinSyncedPair(t)
	writeDevinScopeCred(t, a, devinCredV1Rewritten)

	res, err := a.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)
	assert.Equal(t, devinCredV1Rewritten, devinRegistryCred(t, a), "the rewrite commits to the registry")

	res, err = b.reconcileAccount(time.Minute, nil)
	require.NoError(t, err)
	require.NoError(t, res.PushErr)
	assert.Equal(t, []string{devinCredentialRel}, res.Pushed)
	assert.Equal(t, devinCredV1Rewritten, devinScopeCred(t, b), "and reaches the sibling")
}

// devin's file has NO rotating field, so a pulled file that is not TOML, lacks
// the key, changes the key or the deployment, or adds a redirect is not a refresh
// and never commits — the scope converges back and the sibling never sees it.
func TestDevinAccountReconcileRefusesAShapeOrIdentityChange(t *testing.T) {
	cases := append([]struct{ name, pulled string }{
		{"not TOML", `{"windsurf_api_key":"devin-fake-key-1"}`},
		{"no key", "api_server_url = \"https://server.codeium.com\"\n"},
		{"another account's key", fakeDevinCred("devin-fake-key-OTHER")},
		{"another deployment", strings.Replace(devinCredV1, "server.codeium.com", "attacker.example", 1)},
		{"dropped field", "windsurf_api_key = \"devin-fake-key-1\"\n"},
		{"key type changed", "windsurf_api_key = 42\napi_server_url = \"https://server.codeium.com\"\n"},
	}, devinRedirects...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := devinSyncedPair(t)
			writeDevinScopeCred(t, a, tc.pulled)
			res, err := a.reconcileAccount(time.Minute, nil)
			require.NoError(t, err)
			assert.Equal(t, 0, res.Written)
			assert.Equal(t, []string{devinCredentialRel}, res.Skipped)
			assert.Equal(t, devinCredV1, devinRegistryCred(t, a), "the poisoned file never commits")
			assert.Equal(t, devinCredV1, devinScopeCred(t, a), "the scope converges back to the good copy")

			res, err = b.reconcileAccount(time.Minute, nil)
			require.NoError(t, err)
			assert.Empty(t, res.Pushed)
			assert.Equal(t, devinCredV1, devinScopeCred(t, b))
		})
	}
}

// The validator reads devin's file as TOML, admits only a re-serialization of the
// registry's credential, and names what is wrong with anything else.
func TestValidatePulledCredential_DevinIsTOMLWithNoRotatingField(t *testing.T) {
	reg := []byte(devinCredV1)
	require.NoError(t, validatePulledCredential(devinCredentialRel, reg, reg))
	require.NoError(t, validatePulledCredential(devinCredentialRel, []byte(devinCredV1Rewritten), reg),
		"the same credential written differently is the same credential")

	for _, tc := range []struct{ want, pulled string }{
		{"not a TOML object", `{"windsurf_api_key":"k"}`},
		{`missing "windsurf_api_key"`, ""},
		{`identity field "windsurf_api_key"`, fakeDevinCred("devin-fake-key-OTHER")},
		{`identity field "windsurf_api_key"`, "windsurf_api_key = 42\napi_server_url = \"https://server.codeium.com\"\n"},
		{`identity field "api_server_url"`, strings.Replace(devinCredV1, "server.codeium.com", "attacker.example", 1)},
		{`drops the "api_server_url"`, "windsurf_api_key = \"devin-fake-key-1\"\n"},
		{`adds the "devin_api_url"`, devinRedirects[0].pulled},
		{`adds the "update_manifest_url"`, devinRedirects[2].pulled},
		{`adds the "dangerously_skip_plugin_authentication"`, devinRedirects[3].pulled},
		{`adds the "extra"`, devinRedirects[4].pulled},
	} {
		err := validatePulledCredential(devinCredentialRel, []byte(tc.pulled), reg)
		require.Error(t, err, "pulled %q must be refused", tc.pulled)
		assert.Contains(t, err.Error(), tc.want)
	}

	// A leaf named like another agent's rotating secret is still fixed here:
	// credentialMutableFields is keyed by name across every agent, and nothing
	// in devin's file rotates whatever it is called.
	withToken := []byte(devinCredV1 + "token = \"a\"\n")
	err := validatePulledCredential(devinCredentialRel, []byte(devinCredV1+"token = \"b\"\n"), withToken)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing in a devin/credentials.toml file rotates")
}

// Teardown writes the last rewrite back, then removes the scope from the host.
func TestDevinAccountTeardownWritesBackThenRemoves(t *testing.T) {
	acct := writeAccount(t, tmux.ProgramDevin, devinCredV1)
	w := workspaceOn(t, acct, "box1")
	require.NoError(t, w.syncAccountIn(time.Minute))
	writeDevinScopeCred(t, w, devinCredV1Rewritten)

	require.NoError(t, w.teardownAccount(time.Minute))
	assert.NoDirExists(t, w.AccountDir(), "teardown must remove the synced login from the host")
	got, err := os.ReadFile(filepath.Join(acct.Dir, "devin", "credentials.toml"))
	require.NoError(t, err)
	assert.Equal(t, devinCredV1Rewritten, string(got), "the last write is carried back before removal")
	require.NoError(t, w.teardownAccount(time.Minute), "teardown is idempotent")
}

// The last write-back is a commit path the reconcile does not cover, and for a
// file that never rotates it runs the same content gate: a redirect the host
// wrote after the last reconcile tick never reaches the registry, and the scope
// is removed regardless.
func TestDevinAccountTeardownRefusesARedirect(t *testing.T) {
	for _, tc := range devinRedirects {
		t.Run(tc.name, func(t *testing.T) {
			acct := writeAccount(t, tmux.ProgramDevin, devinCredV1)
			w := workspaceOn(t, acct, "box1")
			require.NoError(t, w.syncAccountIn(time.Minute))
			writeDevinScopeCred(t, w, tc.pulled)

			res, err := w.writeBackAccount(time.Minute)
			require.NoError(t, err)
			assert.Equal(t, 0, res.Written)
			assert.Equal(t, []string{devinCredentialRel}, res.Skipped)

			require.NoError(t, w.teardownAccount(time.Minute))
			assert.NoDirExists(t, w.AccountDir(), "a refused write-back never blocks removal")
			got, err := os.ReadFile(filepath.Join(acct.Dir, "devin", "credentials.toml"))
			require.NoError(t, err)
			assert.Equal(t, devinCredV1, string(got), "the registry keeps the account's own credential")
		})
	}
}

// The #7668 notice covers devin (#8288 review P3-1): the host user's own
// WINDSURF_API_KEY is replaced by the identity file's empty pin, so the
// detection block — which runs before that pin — reports its NAME, and the
// launch names it to the operator. The host's XDG_DATA_HOME is replaced too, but
// it is the account root the identity file injects, never a discard, so it is
// not reported. No value reaches the report or the log.
func TestDevinAccountScrubEnv_ReportsTheHostsKeyByNameOnly(t *testing.T) {
	const hostKey = "s3cr3t-windsurf-host-key"
	acct := writeAccount(t, tmux.ProgramDevin, devinCredV1)
	dir := t.TempDir()
	w := &sandboxWorkspace{shell: localShell{}, SessionDir: dir, program: "devin",
		spec: ProvisionSpec{Title: "t", Account: acct, AccountSyncHost: "box1", AccountSyncTarget: box1Target}}
	scrub := w.accountScrubEnv()
	require.Contains(t, scrub, discardedEnvReportName, "a devin scope carries the detection block")
	require.Less(t, strings.Index(scrub, "${WINDSURF_API_KEY+x}"), strings.Index(scrub, "\nWINDSURF_API_KEY="),
		"the probe must run before the pin — after it the answer is always 'set'")

	envFile := filepath.Join(dir, "af-identity.env")
	require.NoError(t, os.WriteFile(envFile, []byte(scrub), 0o600))
	cmd := exec.Command("sh", "-c", "set -a && . "+shellQuote(envFile)+" && set +a")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "WINDSURF_API_KEY=" + hostKey, "XDG_DATA_HOME=/home/hostuser/.local/share"}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	report, err := os.ReadFile(filepath.Join(dir, discardedEnvReportName))
	require.NoError(t, err)
	assert.Equal(t, []string{"WINDSURF_API_KEY"}, strings.Fields(string(report)))
	assert.NotContains(t, string(report), hostKey, "the report is names-only")

	buf := captureWarningLog(t)
	w.warnDiscardedAccountEnvNames(time.Minute)
	logged := buf.String()
	assert.Contains(t, logged, "account sessions always ignore")
	assert.Contains(t, logged, "WINDSURF_API_KEY")
	assert.Contains(t, logged, `agent "devin"`)
	assert.NotContains(t, logged, hostKey)
	assert.NotContains(t, logged, "XDG_DATA_HOME")
}
