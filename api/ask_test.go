package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// stubMailRoute replaces the daemon call for one test.
func stubMailRoute(t *testing.T, fn func(method string, req, resp any) error) {
	t.Helper()
	prev := callMailRoute
	callMailRoute = fn
	t.Cleanup(func() { callMailRoute = prev })
}

// resetAskFlags zeroes every `af ask` flag variable for one test and restores
// the previous values after.
func resetAskFlags(t *testing.T) {
	t.Helper()
	q, o, m, h, n, to := askQuestionFlag, askOptionFlags, askMultiFlag, askHeaderFlag, askNoOtherFlag, askToFlag
	wt, la, ls := askWaitTimeoutFlag, askListAllFlag, askListStateFlag
	ac, at := askAnswerChoiceFlags, askAnswerTextFlag
	askQuestionFlag, askOptionFlags, askMultiFlag, askHeaderFlag, askNoOtherFlag, askToFlag = "", nil, false, "", false, ""
	askWaitTimeoutFlag, askListAllFlag, askListStateFlag = 30*time.Minute, false, daemon.QuestionStateOpen
	askAnswerChoiceFlags, askAnswerTextFlag = nil, ""
	t.Cleanup(func() {
		askQuestionFlag, askOptionFlags, askMultiFlag, askHeaderFlag, askNoOtherFlag, askToFlag = q, o, m, h, n, to
		askWaitTimeoutFlag, askListAllFlag, askListStateFlag = wt, la, ls
		askAnswerChoiceFlags, askAnswerTextFlag = ac, at
	})
}

func TestParseAskOptions(t *testing.T) {
	got, err := parseAskOptions([]string{"Postgres: the default, battle-tested", "SQLite", "12:30", " v1:beta : pre-release "})
	require.NoError(t, err)
	assert.Equal(t, []mail.QuestionOption{
		{Label: "Postgres", Description: "the default, battle-tested"},
		{Label: "SQLite"},
		{Label: "12:30"},
		{Label: "v1:beta", Description: "pre-release"},
	}, got)

	_, err = parseAskOptions(nil)
	require.Error(t, err)
	assert.Equal(t, 2, mailExitCode(err))
	_, err = parseAskOptions([]string{": only a description"})
	require.Error(t, err)
	assert.Equal(t, 2, mailExitCode(err))
}

// `af ask` sends the question with allow_other on unless --no-other, leaves
// `to` for the daemon to default, and prints the stored id at once.
func TestAsk_SendsQuestionAndPrintsID(t *testing.T) {
	repoID := setupRepoForCmd(t)
	t.Setenv("TMUX", "") // the human caller, hermetically
	resetAskFlags(t)
	askQuestionFlag = "Which database?"
	askOptionFlags = []string{"Postgres: default", "SQLite"}
	askHeaderFlag = "DB"

	var got daemon.AskQuestionRequest
	stubMailRoute(t, func(method string, req, resp any) error {
		require.Equal(t, "AskQuestion", method)
		got = req.(daemon.AskQuestionRequest)
		r := resp.(*daemon.AskQuestionResponse)
		r.ID, r.From, r.To = "01Q", "human", "peer"
		return nil
	})
	out, err := runCmdCaptureStdout(t, AskCmd, nil)
	require.NoError(t, err)
	assert.Equal(t, repoID, got.RepoID)
	assert.Empty(t, got.To, "the daemon defaults the addressee to human")
	assert.True(t, got.AllowOther, "free text is allowed unless --no-other")
	assert.Equal(t, "DB", got.Header)
	assert.Len(t, got.Options, 2)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, "01Q", parsed["id"])

	askNoOtherFlag = true
	_, err = runCmdCaptureStdout(t, AskCmd, nil)
	require.NoError(t, err)
	assert.False(t, got.AllowOther)
}

func TestAsk_RequiresQuestionAndOptions(t *testing.T) {
	resetAskFlags(t)
	_, err := askOptionsFromFlags()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--question is required")
	assert.Equal(t, 2, mailExitCode(err))

	askQuestionFlag = "Which?"
	_, err = askOptionsFromFlags()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--option is required")

	askOptionFlags = []string{"a"}
	opts, err := askOptionsFromFlags()
	require.NoError(t, err)
	assert.Equal(t, []mail.QuestionOption{{Label: "a"}}, opts)
}

// A human in a plain shell can answer a question found by `af ask list
// --all` from any directory: with no --repo the id is located across every
// project, and the answer is scoped to the project that holds it.
func TestAskAnswer_HumanLocatesTheQuestionsProject(t *testing.T) {
	setupRepoForCmd(t)
	repoFlag = "" // no --repo: the id decides the project
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	askAnswerChoiceFlags = []string{"SQLite"}

	var answered daemon.AnswerQuestionRequest
	stubMailRoute(t, func(method string, req, resp any) error {
		switch method {
		case "ListQuestions":
			r := req.(daemon.ListQuestionsRequest)
			assert.True(t, r.AllProjects)
			assert.Equal(t, "all", r.State)
			resp.(*daemon.ListQuestionsResponse).Questions = []daemon.QuestionView{
				{ID: "01OTHER", RepoID: "repo-x"}, {ID: "01Q", RepoID: "repo-elsewhere"},
			}
		case "AnswerQuestion":
			answered = req.(daemon.AnswerQuestionRequest)
			r := resp.(*daemon.AnswerQuestionResponse)
			r.ID, r.State = "01Q", daemon.QuestionStateAnswered
			r.Answer = &daemon.AnswerView{ID: "01A", From: "human", Choices: []string{"SQLite"}}
		default:
			t.Fatalf("unexpected %s", method)
		}
		return nil
	})
	out, err := runCmdCaptureStdout(t, askAnswerCmd, []string{"01Q"})
	require.NoError(t, err)
	assert.Equal(t, "repo-elsewhere", answered.RepoID)
	assert.Empty(t, answered.SessionID)
	assert.Equal(t, []string{"SQLite"}, answered.Choices)
	var parsed daemon.QuestionView
	require.NoError(t, json.Unmarshal(out, &parsed))
	assert.Equal(t, daemon.QuestionStateAnswered, parsed.State)
	assert.Equal(t, []mail.QuestionOption{}, parsed.Options, "lists print [] rather than null")
}

// `af ask get` never waits and prints the small poll shape.
func TestAskGet_PrintsPollShapeWithoutWaiting(t *testing.T) {
	setupRepoForCmd(t)
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	stubMailRoute(t, func(method string, req, resp any) error {
		require.Equal(t, "GetQuestion", method)
		assert.Zero(t, req.(daemon.GetQuestionRequest).WaitMs, "get must not hold the request")
		r := resp.(*daemon.GetQuestionResponse)
		r.ID, r.State, r.Question = "01Q", daemon.QuestionStateOpen, "Which?"
		return nil
	})
	out, err := runCmdCaptureStdout(t, askGetCmd, []string{"01Q"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"01Q","state":"open","answer":null}`, string(out))
}

// `af ask wait` holds bounded requests until the question is answered.
func TestAskWait_LoopsUntilAnswered(t *testing.T) {
	setupRepoForCmd(t)
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	askWaitTimeoutFlag = 0 // no limit
	calls := 0
	stubMailRoute(t, func(method string, req, resp any) error {
		require.Equal(t, "GetQuestion", method)
		r := req.(daemon.GetQuestionRequest)
		assert.Positive(t, r.WaitMs)
		assert.LessOrEqual(t, r.WaitMs, askWaitChunk.Milliseconds())
		assert.True(t, mailRouteWaits(method, r), "a waiting get must ride the cancellable socket")
		calls++
		v := resp.(*daemon.GetQuestionResponse)
		v.ID, v.State = "01Q", daemon.QuestionStateOpen
		if calls == 3 {
			v.State = daemon.QuestionStateAnswered
			v.Answer = &daemon.AnswerView{ID: "01A", Choices: []string{"x"}}
		}
		return nil
	})
	out, err := runCmdCaptureStdout(t, askWaitCmd, []string{"01Q"})
	require.NoError(t, err)
	assert.Equal(t, 3, calls)
	assert.Contains(t, string(out), `"answered"`)
}

func TestAskWait_TimeoutPrintsOpenState(t *testing.T) {
	setupRepoForCmd(t)
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	askWaitTimeoutFlag = 20 * time.Millisecond
	stubMailRoute(t, func(method string, req, resp any) error {
		time.Sleep(time.Duration(req.(daemon.GetQuestionRequest).WaitMs) * time.Millisecond)
		v := resp.(*daemon.GetQuestionResponse)
		v.ID, v.State = "01Q", daemon.QuestionStateOpen
		return nil
	})
	out, err := runCmdCaptureStdout(t, askWaitCmd, []string{"01Q"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"01Q","state":"open","answer":null}`, string(out))
}

func TestMailRouteWaits(t *testing.T) {
	assert.True(t, mailRouteWaits("CheckMail", daemon.CheckMailRequest{}))
	assert.True(t, mailRouteWaits("GetQuestion", daemon.GetQuestionRequest{WaitMs: 1}))
	assert.False(t, mailRouteWaits("GetQuestion", daemon.GetQuestionRequest{}))
	assert.False(t, mailRouteWaits("AskQuestion", daemon.AskQuestionRequest{}))
}

// The ask refusals exit 2 like every mail refusal: the leads the daemon puts
// on the wire, and the store's sentinels.
func TestAskExitCodes(t *testing.T) {
	for _, err := range []error{
		fmt.Errorf("%s: \"01Q\" is not a question the caller asked or was asked", daemon.AskNoSuchQuestionLead),
		fmt.Errorf("%s: \"w1\" asked question", daemon.AskOwnQuestionLead),
		fmt.Errorf("%s: \"@idle\" is a group", daemon.AskBadAddresseeLead),
		fmt.Errorf("%w: options \"a\" and \"A\" have the same label", mail.ErrInvalidQuestion),
		fmt.Errorf("%w: \"x\" is not one of the options", mail.ErrInvalidAnswer),
		fmt.Errorf("%w: 01Q was answered by human", mail.ErrAlreadyAnswered),
		mail.ErrNotQuestion,
	} {
		assert.Equalf(t, 2, mailExitCode(err), "%v", err)
	}
	assert.Equal(t, 1, mailExitCode(errors.New("dial unix: connection refused")))
}

func TestAskVerbsRegistered(t *testing.T) {
	for _, name := range []string{"get", "wait", "show", "list", "answer"} {
		cmd, _, err := AskCmd.Find([]string{name})
		require.NoError(t, err)
		assert.Equal(t, name, cmd.Name())
	}
	for _, flag := range []string{"question", "option", "multi", "header", "no-other", "to"} {
		assert.NotNilf(t, AskCmd.Flags().Lookup(flag), "af ask must take --%s", flag)
	}
}

// #8519: `af ask list --all` against a remote daemon resolves only whether the
// credential is bound. Unbound, it needs no --repo — the daemon's all-projects
// listing takes no scope; bound, it claims the session, and the daemon refuses
// --all for it.
func TestAskListCaller_AllAgainstARemoteDaemon(t *testing.T) {
	t.Setenv("AF_DAEMON_URL", "http://box.example:8443")
	prevAll, prevRepo, prevFn := askListAllFlag, repoFlag, callerSessionFn
	askListAllFlag, repoFlag = true, ""
	t.Cleanup(func() { askListAllFlag, repoFlag, callerSessionFn = prevAll, prevRepo, prevFn })

	callerSessionFn = func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{}, false, nil
	}
	got, err := askListCaller()
	require.NoError(t, err, "an unbound credential lists every project without --repo")
	assert.Equal(t, mailIdentity{}, got)

	callerSessionFn = func(context.Context) (session.InstanceData, bool, error) {
		return session.InstanceData{ID: "sess-bound"}, true, nil
	}
	got, err = askListCaller()
	require.NoError(t, err)
	assert.Equal(t, mailIdentity{sessionID: "sess-bound"}, got, "a bound credential claims its session")
}

// `af ask list --from-session` sends the session id the daemon matches a
// stamped question on (#8668), next to --from for older, unstamped ones.
func TestAskList_FromSessionReachesTheDaemon(t *testing.T) {
	setupRepoForCmd(t)
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	prevFrom, prevSession := askListFromFlag, askListFromSessionFlag
	askListFromFlag, askListFromSessionFlag = "worker-1", "sess-old"
	t.Cleanup(func() { askListFromFlag, askListFromSessionFlag = prevFrom, prevSession })

	var got daemon.ListQuestionsRequest
	stubMailRoute(t, func(method string, req, resp any) error {
		require.Equal(t, "ListQuestions", method)
		got = req.(daemon.ListQuestionsRequest)
		return nil
	})
	_, err := runCmdCaptureStdout(t, askListCmd, nil)
	require.NoError(t, err)
	assert.Equal(t, "worker-1", got.From)
	assert.Equal(t, "sess-old", got.FromSessionID)
}

// An older daemon ignores from_session_id and returns every asker's questions,
// none stamped. The CLI re-applies the asker rule, so --from-session alone
// lists nothing it cannot vouch for, and a stamped question from a current
// daemon passes through.
func TestAskList_FromSessionAgainstAnOlderDaemon(t *testing.T) {
	setupRepoForCmd(t)
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	prevFrom, prevSession := askListFromFlag, askListFromSessionFlag
	askListFromFlag, askListFromSessionFlag = "", "sess-old"
	t.Cleanup(func() { askListFromFlag, askListFromSessionFlag = prevFrom, prevSession })

	views := []daemon.QuestionView{{ID: "q-legacy", From: "worker"}, {ID: "q-other", From: "peer"}}
	stubMailRoute(t, func(_ string, _, resp any) error {
		resp.(*daemon.ListQuestionsResponse).Questions = slices.Clone(views)
		return nil
	})
	out, err := runCmdCaptureStdout(t, askListCmd, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `[]`, string(out))

	views = append(views, daemon.QuestionView{ID: "q-mine", From: "worker-1", FromSessionID: "sess-old"},
		daemon.QuestionView{ID: "q-theirs", From: "worker", FromSessionID: "sess-new"})
	out, err = runCmdCaptureStdout(t, askListCmd, nil)
	require.NoError(t, err)
	var got []daemon.QuestionView
	require.NoError(t, json.Unmarshal(out, &got))
	require.Len(t, got, 1)
	assert.Equal(t, "q-mine", got[0].ID)
}

// A daemon older than --limit and --newest ignores both and returns every
// match oldest first, with no total. The CLI applies them itself, so the
// command prints what it asked for; a current daemon's answer passes through.
func TestAskList_LimitAndNewestAgainstAnOlderDaemon(t *testing.T) {
	setupRepoForCmd(t)
	t.Setenv("TMUX", "")
	resetAskFlags(t)
	prevLimit, prevNewest := askListLimitFlag, askListNewestFlag
	askListLimitFlag, askListNewestFlag = 2, true
	t.Cleanup(func() { askListLimitFlag, askListNewestFlag = prevLimit, prevNewest })

	resp := daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{{ID: "q1"}, {ID: "q2"}, {ID: "q3"}}}
	stubMailRoute(t, func(_ string, _, out any) error {
		r := resp
		r.Questions = slices.Clone(resp.Questions)
		*out.(*daemon.ListQuestionsResponse) = r
		return nil
	})
	ids := func() []string {
		out, err := runCmdCaptureStdout(t, askListCmd, nil)
		require.NoError(t, err)
		var got []daemon.QuestionView
		require.NoError(t, json.Unmarshal(out, &got))
		var ids []string
		for _, q := range got {
			ids = append(ids, q.ID)
		}
		return ids
	}
	assert.Equal(t, []string{"q3", "q2"}, ids(), "an older daemon's list is cut and ordered by the CLI")

	resp = daemon.ListQuestionsResponse{Questions: []daemon.QuestionView{{ID: "q9"}, {ID: "q8"}}, Total: 5}
	assert.Equal(t, []string{"q9", "q8"}, ids(), "a current daemon's bounded list passes through")
}
