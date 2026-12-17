package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestSetAttentionSerializesWithTheRowWriteLock is the #5571 W11 finding on
// the metadata-writer side: the pause/resume checkpoints snapshot and persist
// under the repo row-write lock ALONE, so a SetAttention whose snapshot ran
// before a pause commit but persisted after it would overwrite the durable
// marker — a suspended host reloading as an unmarked Lost row nothing resumes.
//
// The fix must put the whole-row snapshot+persist under that same lock. The
// deterministic check is the blocking itself: hold the row lock and the
// mutation cannot reach its write.
//
// PRE-FIX BEHAVIOR THIS REPRODUCES: SetAttention took only opLock+startLock,
// so its persist completed while the row lock was held.
func TestSetAttentionSerializesWithTheRowWriteLock(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, _ := installRaceBackend(t, backend, "attn-rowlock")

	rowLock := manager.rowWriteLockForRepo(repoID)
	rowLock.Lock()

	done := make(chan error, 1)
	go func() {
		_, _, err := manager.SetAttention(SetAttentionRequest{
			Title: "attn-rowlock", RepoID: repoID, Reason: "needs you",
		})
		done <- err
	}()

	select {
	case err := <-done:
		rowLock.Unlock()
		t.Fatalf("SetAttention persisted while a pause checkpoint held the row lock (err=%v): "+
			"its whole-row write is not serialized against pause/resume checkpoints, so a stale "+
			"unpaused payload can land after the marker", err)
	case <-time.After(150 * time.Millisecond):
	}

	rowLock.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("SetAttention: %v", err)
	}
}

func TestIsTypedInputIgnoresTerminalReplies(t *testing.T) {
	cases := map[string]bool{
		"a":                        true,
		"\r":                       true,
		"\x03":                     true,
		"\x1b[I":                   false,
		"\x1b[O":                   false,
		"\x1b[12;1R":               false,
		"":                         false,
		"\x1b[200~yes\x1b[201~":    true,
		"\x1b[200~line one\nline ": true,
		"\x1b[200~":                false,
		"\x1b[200~\x1b[201~":       false,
	}
	for in, want := range cases {
		if got := isTypedInput([]byte(in)); got != want {
			t.Errorf("isTypedInput(%q) = %v, want %v", in, got, want)
		}
	}
}

// A bracketed paste can span input frames (the CLI attach reads stdin 32 bytes at
// a time), and its markers can be split across them: a newline inside the paste
// is not a submission (Codex P2 on #6300).
func TestSubmitDetectorFollowsAPasteAcrossFrames(t *testing.T) {
	frames := func(fs ...string) (got []bool) {
		d := &submitDetector{}
		for _, f := range fs {
			got = append(got, d.Submitted([]byte(f)))
		}
		return got
	}
	eq := func(got, want []bool) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	for name, tc := range map[string]struct {
		in   []string
		want []bool
	}{
		"paste start, then a continuation with a newline":          {[]string{"\x1b[200~line one", "\nline two"}, []bool{false, false}},
		"the full start marker is its own frame, then pasted text": {[]string{"\x1b[200~", "line one\nline two\n"}, []bool{false, false}},
		"the paste ends in a later frame, then Enter":              {[]string{"\x1b[200~a", "b\n", "c\x1b[201~", "\r"}, []bool{false, false, false, true}},
		"the end marker is split across frames":                    {[]string{"\x1b[200~a\n", "\x1b[20", "1~", "\n"}, []bool{false, false, false, true}},
		"the start marker is split across frames":                  {[]string{"\x1b[20", "0~x\ny", "\x1b[201~"}, []bool{false, false, false}},
		"typed text then Enter is a submission":                    {[]string{"hello", "\r"}, []bool{false, true}},
		"a terminal reply is not a submission":                     {[]string{"\x1b[I", "\r"}, []bool{false, true}},
	} {
		if got := frames(tc.in...); !eq(got, tc.want) {
			t.Errorf("%s: %q -> %v, want %v", name, tc.in, got, tc.want)
		}
	}
}

func fixturePane(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../task/testdata/" + name)
	require.NoError(t, err)
	return string(raw)
}

// The end-to-end shape of the rule, on real Claude Code captures. A session that
// asked for the user sits idle; the user types a draft, which repaints the
// composer. The poll reads that as churn and moves the session to Running, but
// the request must survive it: only Claude's own in-turn indicator answers it.
func TestAttentionSurvivesTypingADraftIntoClaudesComposer(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	inst := startedLocalTabInstance(t, manager, repo.ID, repoPath, "asker", "af_attention_draft")
	require.Equal(t, "claude", inst.ResolvedAgent(), "premise: the session runs Claude")

	var pending []func()
	prev := runAttentionClear
	runAttentionClear = func(clear func()) { pending = append(pending, clear) }
	t.Cleanup(func() { runAttentionClear = prev })

	// Waiting at Ready when it asks: the next Running edge would be its answer.
	inst.SetStatusForTest(session.Ready)
	_, err = inst.SetAttention("pick A or B", time.Unix(100, 0))
	require.NoError(t, err)
	require.True(t, inst.Attention().SeenIdle, "premise: the old churn rule would clear on the next edge")

	settle := func(frame string) {
		_, epoch := inst.InFlightOpAndEpoch()
		manager.settleChurnedLiveness(inst, true, frame, epoch, false)
	}

	settle(fixturePane(t, "claude_idle_draft.ansi"))
	require.Equal(t, session.LiveRunning, inst.GetLiveness(), "the typed draft churns the pane, so the poll reads Running")
	require.True(t, inst.HasAttention(), "typing a draft must not answer the request")
	require.Empty(t, pending, "and nothing is queued to clear it")

	// Control: Claude actually working on a turn is the answer.
	inst.SetStatusForTest(session.Ready)
	settle(fixturePane(t, "claude_working_tool.ansi"))
	require.Len(t, pending, 1, "the agent's own indicator queues the keyed clear")
	pending[0]()
	require.False(t, inst.HasAttention())
}

// TestSetAttentionClearRejectsAnUnkeyedClear pins the RPC boundary fix: a clear
// with no set_at (or a zero-valued one) is rejected, so a stale dismiss cannot
// reach ClearAttention as the zero time and erase whatever request is on the
// row — including a newer one the client never saw and a daemon-owned
// dialog-hold notice (#8449 TP-1 follow-on). Every legitimate caller (web chip
// ×, TUI `!`, `af sessions attention --clear`, keyed worker, dialog-hold
// resolve) sends a real key.
func TestSetAttentionClearRejectsAnUnkeyedClear(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "attn-unkeyed")
	_, err := inst.SetAttention("pick A or B", time.Unix(1_000, 0))
	require.NoError(t, err)
	require.NotNil(t, inst.Attention())

	for name, setAtField := range map[string]string{
		"empty": "",                                   // the hole the CLI's --clear used to open
		"zero":  time.Time{}.Format(time.RFC3339Nano), // parses to the "clear anything" primitive
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := manager.SetAttention(SetAttentionRequest{
				ID: inst.ID, Title: inst.Title, RepoID: repoID, Clear: true, SetAt: setAtField,
			})
			require.Error(t, err, "an unkeyed clear must be rejected at the RPC boundary")
			require.NotNil(t, inst.Attention(), "a rejected clear must leave the request standing")
			require.Equal(t, "pick A or B", inst.Attention().Reason)
		})
	}
}

// A keyed clear with a malformed set_at is rejected the way it was before, and
// the error names the bad value; the request stands.
func TestSetAttentionClearRejectsAMalformedSetAt(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "attn-malformed")
	_, err := inst.SetAttention("pick A or B", time.Unix(1_000, 0))
	require.NoError(t, err)

	_, _, err = manager.SetAttention(SetAttentionRequest{
		ID: inst.ID, Title: inst.Title, RepoID: repoID, Clear: true, SetAt: "not-a-time",
	})
	require.Error(t, err)
	require.NotNil(t, inst.Attention(), "a rejected clear must leave the request standing")
}

// TestSetAttentionClearIsKeyedAgainstANewerRequest: a stale key (naming an older
// request) is a no-op, so a newer request the client never saw survives, while
// the key the row now shows clears it — the contract the web chip ×, the TUI
// `!`, and `af sessions attention --clear` share. This is the regression that an
// unkeyed clear opened: a stale dismiss erased whatever was on the row.
func TestSetAttentionClearIsKeyedAgainstANewerRequest(t *testing.T) {
	backend := &raceBackend{}
	manager, repoID, inst := installRaceBackend(t, backend, "attn-keyed")
	old := time.Unix(1_000, 0).UTC()
	_, err := inst.SetAttention("old question", old)
	require.NoError(t, err)
	newer := time.Unix(2_000, 0).UTC()
	_, err = inst.SetAttention("new question", newer)
	require.NoError(t, err)

	// A stale key (the request the client saw before a newer one landed) is a
	// no-op, not an error: the newer request the row now shows survives.
	_, _, err = manager.SetAttention(SetAttentionRequest{
		ID: inst.ID, Title: inst.Title, RepoID: repoID, Clear: true,
		SetAt: old.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.NotNil(t, inst.Attention(), "a stale clear must not retire the newer request")
	require.Equal(t, "new question", inst.Attention().Reason)

	// Control: the key the row now shows clears it.
	_, _, err = manager.SetAttention(SetAttentionRequest{
		ID: inst.ID, Title: inst.Title, RepoID: repoID, Clear: true,
		SetAt: newer.Format(time.RFC3339Nano),
	})
	require.NoError(t, err)
	require.Nil(t, inst.Attention(), "the keyed clear retires the request it named")
}

// A poll captures a working frame and decides at an epoch; the agent raises a
// request before the poll settles it. The frame predates the request, so it must
// not queue a clear for it, even though a request raised at Ready inherits a
// satisfied idle spell. The settle runs the real call site (the transition
// rejects the stale observation and the attention check must too).
func TestStaleWorkingFrameCannotClearARequestRaisedAfterTheCapture(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	inst := startedLocalTabInstance(t, manager, repo.ID, repoPath, "asker", "af_attention_stale")
	require.Equal(t, "claude", inst.ResolvedAgent(), "premise: the session runs Claude")

	var pending []func()
	prev := runAttentionClear
	runAttentionClear = func(clear func()) { pending = append(pending, clear) }
	t.Cleanup(func() { runAttentionClear = prev })

	inst.SetStatusForTest(session.Ready)
	_, captureEpoch := inst.InFlightOpAndEpoch() // the poll captures the working frame here

	_, err = inst.SetAttention("pick A or B", time.Unix(100, 0)) // the agent asks after the capture
	require.NoError(t, err)
	require.True(t, inst.Attention().SeenIdle, "premise: the request inherits a satisfied idle spell")

	manager.settleChurnedLiveness(inst, true, fixturePane(t, "claude_working_tool.ansi"), captureEpoch, false)
	require.Empty(t, pending, "a frame from before the request queues no clear for it")
	require.True(t, inst.HasAttention())

	// Control: the same frame decided after the request answers it.
	inst.SetStatusForTest(session.Ready)
	_, epoch := inst.InFlightOpAndEpoch()
	manager.settleChurnedLiveness(inst, true, fixturePane(t, "claude_working_tool.ansi"), epoch, false)
	require.Len(t, pending, 1, "a frame observed after the request answers it")
	pending[0]()
	require.False(t, inst.HasAttention())
}

// attentionHTTPFixture builds a real manager with an instant-backed live session
// and binds the daemon's real HTTP route table (newHTTPMux), so a clear can be
// driven over the exact /v1/SetAttention route the web chip ×, the TUI `!`, the
// CLI, and a sandbox callback credential all use. Token auth is a listener-level
// concern; the boundary this test pins lives in the route handler.
func attentionHTTPFixture(t *testing.T, title string) (*Manager, *controlServer, *http.ServeMux, *session.Instance, string) {
	t.Helper()
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	installInstantBackend(t)
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	manager, err := NewManager(config.DefaultConfig())
	require.NoError(t, err)
	_, err = manager.CreateSession(context.Background(), CreateSessionRequest{
		Title: title, RepoPath: repoPath, Program: "claude",
	})
	require.NoError(t, err)
	manager.mu.Lock()
	inst := manager.instances[daemonInstanceKey(repo.ID, title)]
	manager.mu.Unlock()
	require.NotNil(t, inst)
	cs := &controlServer{manager: manager}
	return manager, cs, newHTTPMux(cs), inst, repo.ID
}

// postAttention POSTs body to /v1/SetAttention on mux and returns the status
// code and decoded SetAttentionResponse (when status is 200). The body is the
// raw JSON, the way a sandbox caller would send it, so a missing set_at field
// unmarshals to "" exactly as it does on the wire. The 200 envelope is
// {"data":<resp>,"error":null}, so the response is unwrapped from data.
func postAttention(t *testing.T, mux *http.ServeMux, body string) (int, SetAttentionResponse) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/SetAttention", strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var resp SetAttentionResponse
	if rec.Code == http.StatusOK {
		var env struct {
			Data  SetAttentionResponse `json:"data"`
			Error any                  `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		require.Nil(t, env.Error, "a 200 response must carry no error envelope")
		resp = env.Data
	}
	return rec.Code, resp
}

// TestSetAttention_HttpRejectsAnUnkeyedClear pins the bug's RPC-boundary fix on
// the real HTTP route: a POST /v1/SetAttention {"clear":true} with no set_at (and
// the zero-time variant a more careful caller could use) is rejected at the
// boundary, the error envelope names the missing key, and the standing request
// is left on the row. This is the path the sandbox exploit variant of the bug
// used: /v1/SetAttention is sandboxAllowed, so a zero set_at could previously
// erase a daemon-owned dialog-hold notice or a newer agent request over the wire.
func TestSetAttention_HttpRejectsAnUnkeyedClear(t *testing.T) {
	_, _, mux, inst, _ := attentionHTTPFixture(t, "attn-http-unkeyed")
	_, err := inst.SetAttention("pick A or B", time.Unix(1_000, 0))
	require.NoError(t, err)
	require.NotNil(t, inst.Attention())

	for name, body := range map[string]string{
		"empty set_at":  `{"id":"` + inst.ID + `","clear":true}`,
		"zero set_at":   `{"id":"` + inst.ID + `","clear":true,"set_at":"0001-01-01T00:00:00Z"}`,
		"malformed key": `{"id":"` + inst.ID + `","clear":true,"set_at":"not-a-time"}`,
	} {
		t.Run(name, func(t *testing.T) {
			code, _ := postAttention(t, mux, body)
			require.NotEqual(t, http.StatusOK, code, "an unkeyed/zero/malformed clear must not succeed over /v1/SetAttention")
			require.NotNil(t, inst.Attention(), "a rejected clear must leave the request standing on the row")
			require.Equal(t, "pick A or B", inst.Attention().Reason)
		})
	}
}

// TestSetAttention_HttpKeyedClearRetiresTheNamedRequest: a real keyed clear over
// /v1/SetAttention retires exactly the request it names, and a stale key naming an
// older request leaves the newer one on the row — the keyed-clear contract the
// web chip ×, the TUI `!`, and `af sessions attention --clear` share, proven on the
// HTTP plane (the surface the sandbox callback credential reaches too).
func TestSetAttention_HttpKeyedClearRetiresTheNamedRequest(t *testing.T) {
	_, _, mux, inst, _ := attentionHTTPFixture(t, "attn-http-keyed")
	old := time.Unix(1_000, 0).UTC()
	_, err := inst.SetAttention("old question", old)
	require.NoError(t, err)
	newer := time.Unix(2_000, 0).UTC()
	_, err = inst.SetAttention("new question", newer)
	require.NoError(t, err)

	// A stale key (the request a client saw before a newer one landed) is a
	// no-op: the daemon returns 200, the newer request survives.
	code, _ := postAttention(t, mux, `{"id":"`+inst.ID+`","clear":true,"set_at":"`+old.Format(time.RFC3339Nano)+`"}`)
	require.Equal(t, http.StatusOK, code, "a stale keyed clear is a clean no-op, not an error")
	require.NotNil(t, inst.Attention(), "a stale clear must not retire the newer request")
	require.Equal(t, "new question", inst.Attention().Reason)

	// The key the row now shows clears it.
	code, resp := postAttention(t, mux, `{"id":"`+inst.ID+`","clear":true,"set_at":"`+newer.Format(time.RFC3339Nano)+`"}`)
	require.Equal(t, http.StatusOK, code)
	require.True(t, resp.OK)
	require.Nil(t, inst.Attention(), "the keyed clear retires the request it named")
}

// TestSetAttention_HttpSetNeverRequiresAKey: a set (reason, no clear) succeeds
// without set_at — the key is clear-only, and the set path is unchanged by the
// boundary fix.
func TestSetAttention_HttpSetNeverRequiresAKey(t *testing.T) {
	_, _, mux, inst, _ := attentionHTTPFixture(t, "attn-http-set")
	code, resp := postAttention(t, mux, `{"id":"`+inst.ID+`","reason":"pick A or B"}`)
	require.Equal(t, http.StatusOK, code)
	require.True(t, resp.OK)
	require.NotNil(t, inst.Attention())
	require.Equal(t, "pick A or B", inst.Attention().Reason)
}
