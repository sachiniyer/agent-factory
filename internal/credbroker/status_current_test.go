package credbroker

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A surface shows a broker verdict only while it describes the login the
// account holds now.
func TestCurrent_FollowsTheCredentialFile(t *testing.T) {
	ep := newFakeTokenEndpoint(t, jsonReply(http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"}))
	h := newHarness(t, map[string]string{Claude: ep.srv.URL})
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))

	_, ok, err := Current(h.home, acct)
	require.NoError(t, err)
	require.False(t, ok, "no status before the broker has looked")

	res := h.broker.Tick(context.Background(), acct)
	require.Equal(t, OutcomeFailed, res.Outcome)
	st, ok, err := Current(h.home, acct)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StateRefreshFailed, st.State)
	require.Equal(t, "refresh failed: the token endpoint refused the refresh (HTTP 503, temporarily_unavailable)", st.Summary(), "the label is said once")

	// The agent refreshed the login itself since: the verdict is about bytes
	// the account no longer holds.
	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, ".credentials.json"),
		claudeCredentialJSON("SECRET-b", "SECRET-r2", h.clock.now().Add(time.Hour)), 0o600))
	_, ok, err = Current(h.home, acct)
	require.NoError(t, err)
	require.False(t, ok)
}

func TestCurrent_OKIsTiedToTheFileItSaw(t *testing.T) {
	h := newHarness(t, nil)
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(5*time.Hour)))
	require.Equal(t, OutcomeIdle, h.broker.Tick(context.Background(), acct).Outcome)
	st, ok, err := Current(h.home, acct)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "ok", st.Summary())

	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, ".credentials.json"),
		claudeCredentialJSON("SECRET-b", "SECRET-r", h.clock.now().Add(5*time.Hour)), 0o600))
	_, ok, err = Current(h.home, acct)
	require.NoError(t, err)
	require.False(t, ok, "an ok about an older file vouches for nothing")
}

func TestCurrent_MissingLoginHoldsWhileTheFileIsMissing(t *testing.T) {
	h := newHarness(t, nil)
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(5*time.Hour)))
	require.NoError(t, os.Remove(filepath.Join(acct.Dir, ".credentials.json")))
	h.broker.Tick(context.Background(), acct)
	st, ok, err := Current(h.home, acct)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StateLoginRequired, st.State)
	require.Contains(t, st.Summary(), "af accounts login claude work")

	require.NoError(t, os.WriteFile(filepath.Join(acct.Dir, ".credentials.json"),
		claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(5*time.Hour)), 0o600))
	_, ok, err = Current(h.home, acct)
	require.NoError(t, err)
	require.False(t, ok, "a fresh login ends it")
}

func TestCurrent_PlatformVerdictStaysCurrent(t *testing.T) {
	h := newHarness(t, nil)
	h.broker.goos = "darwin"
	acct := h.account(t, Claude, "work", claudeCredentialJSON("SECRET-a", "SECRET-r", h.clock.now().Add(time.Minute)))
	h.broker.Tick(context.Background(), acct)
	st, ok, err := Current(h.home, acct)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, StateUnsupported, st.State)
	require.Contains(t, st.Summary(), "refresh unsupported: claude on macOS")
	h.requireNoSecrets(t, acct, Result{Status: st})
}
