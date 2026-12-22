package session

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// The provisioner's half of the configured push token source (#8655): a
// source the operator named and the daemon could not use fails the provision
// — clone, restore re-provision and seed adopt alike — instead of degrading
// to an unauthenticated clone; and nothing a credentialed git step returns on
// failure carries the token it was lent.

// sourceRefusal is what the daemon's provision seam returns when the named
// source fails: a refusal that is also an ErrTokenSource.
var sourceRefusal = fmt.Errorf("push credentials are withheld: hook_credentials.push_token_file could not be used (the file does not exist): %w", pushcred.ErrTokenSource)

func TestProvisionCredential_ATokenSourceFailureFailsTheProvision(t *testing.T) {
	src := &fakePushSource{passErr: sourceRefusal}
	shell := &captureShell{}
	w := &sandboxWorkspace{shell: shell, SessionDir: t.TempDir(), spec: ProvisionSpec{
		Title: "t", CloneURL: "https://github.com/owner/repo.git",
		HookProvision: true, PushCredentials: true, PushCredentialSource: src,
	}}
	err := w.provisionCredential()
	require.Error(t, err)
	assert.True(t, errors.Is(err, pushcred.ErrTokenSource))
	assert.Empty(t, w.cloneCredential)

	// The clone (a create, or a restore's re-provision — both run
	// cloneWorkspace) stops before any remote git runs.
	err = w.cloneWorkspace(time.Minute, time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hook_credentials.push_token_file")
	assert.Empty(t, shell.scripts, "no clone runs without the operator's named credential")

	// Control: every other refusal still degrades to the unauthenticated clone.
	w.spec.PushCredentialSource = &fakePushSource{passErr: errors.New("not licensed")}
	require.NoError(t, w.provisionCredential())
	assert.Empty(t, w.cloneCredential)
}

func TestAdoptWorkspaceSeed_ATokenSourceFailureFailsTheAdopt(t *testing.T) {
	sh := &adoptCredShell{}
	w := &sandboxWorkspace{shell: sh, spec: ProvisionSpec{
		CloneURL:             "https://github.com/acme/widgets.git",
		WorkspaceSeed:        "/opt/seeds/widgets",
		Branch:               "siyer/w11-seed",
		HookProvision:        true,
		PushCredentials:      true,
		PushCredentialSource: &fakePushSource{passErr: sourceRefusal},
	}}
	err := w.adoptWorkspaceSeed(time.Minute, 10*time.Second)
	require.Error(t, err)
	assert.True(t, errors.Is(err, pushcred.ErrTokenSource))
	var fb *seedFallbackError
	assert.False(t, errors.As(err, &fb), "a source failure is not a seed fallback to an unauthenticated clone")
	require.Len(t, sh.scripts, 1, "the check ran; the adopt did not")
}

// leakyShell fails every step, echoing the credential it was fed on stdin into
// its output, its error text and the stderr the error carries — the worst a
// host's helper, proxy or trace setting could do.
type leakyShell struct{}

func (leakyShell) Run(_ time.Duration, _ string, stdin io.Reader, _ bool) ([]byte, error) {
	fed := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		fed = string(b)
	}
	return []byte("fatal: Authentication failed for password " + fed + "\n"),
		&capturedStderrError{err: errors.New("exit status 128: " + fed), stderr: []byte("trace: " + fed)}
}

func TestRunCredentialedGit_ScrubsTheLentToken(t *testing.T) {
	w := &sandboxWorkspace{shell: leakyShell{}, SessionDir: "/s", spec: ProvisionSpec{
		Title: "t", CloneURL: "https://github.com/owner/repo.git",
		HookProvision: true, PushCredentials: true,
		PushCredentialSource: &fakePushSource{pass: stubCloneToken},
	}}
	out, err := w.runCredentialedGit(time.Minute, "git fetch")
	require.Error(t, err, "control: the step fails")
	assert.True(t, strings.Contains(string(out), "Authentication failed"), "the diagnostic survives")
	assert.NotContains(t, string(out), stubCloneToken)
	w.cloneCredential = stubCloneToken
	out, err = w.runCredentialedGit(time.Minute, "git fetch")
	require.Error(t, err)
	assert.NotContains(t, string(out), stubCloneToken)
	assert.NotContains(t, err.Error(), stubCloneToken)
	var captured *capturedStderrError
	require.True(t, errors.As(err, &captured))
	assert.NotContains(t, string(captured.stderr), stubCloneToken)

	// End to end: the clone's and the restore fetch's errors carry no token.
	w.cloneCredential = ""
	err = w.cloneWorkspace(time.Minute, time.Minute)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Authentication failed")
	assert.NotContains(t, err.Error(), stubCloneToken)
	w.cloneCredential = stubCloneToken
	err = w.fetchRestoreBranch("b", time.Minute)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), stubCloneToken)
}
