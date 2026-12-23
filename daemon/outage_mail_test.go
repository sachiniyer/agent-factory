package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// #8672: a hook session whose agent-server died kept reading "running", and
// nobody was told. A confirmed outage now mails report_to once, and once more
// when the session answers again.

func (fx *hostWakeFixture) daemonMail(t *testing.T) []mail.Message {
	t.Helper()
	box, err := fx.m.mailStoreFor(fx.repoID)
	require.NoError(t, err)
	return box.store.List(mail.ListFilter{From: "daemon"})
}

func (fx *hostWakeFixture) storedRow(t *testing.T, title string) session.InstanceData {
	t.Helper()
	raw, err := config.LoadRepoInstances(fx.repoID)
	require.NoError(t, err)
	var rows []session.InstanceData
	require.NoError(t, json.Unmarshal(raw, &rows))
	for _, r := range rows {
		if r.Title == title {
			return r
		}
	}
	t.Fatalf("no stored row %q", title)
	return session.InstanceData{}
}

func TestConfirmedOutageMailsReportToOnceAndAgainWhenItEnds(t *testing.T) {
	withRemoteLossThresholds(t, 2, time.Second, time.Second)
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "silent")

	fx.m.RefreshStatuses()
	require.NotNil(t, inst.UnreachableSnapshot(), "premise: the unanswered probe raises the flag")
	require.Empty(t, fx.daemonMail(t), "a blip the debounce has not confirmed sends nothing")

	driveDurableRemoteLoss(fx.m, fx.advance)
	fx.m.backgroundMutationWG.Wait()
	msgs := fx.daemonMail(t)
	require.Len(t, msgs, 1)
	assert.Equal(t, "session silent is unreachable", msgs[0].Subject)
	assert.Equal(t, []string{"human"}, msgs[0].Recipients, "a session with no report_to or parent reports to human")
	assert.Contains(t, msgs[0].Body, "af sessions restore")
	assert.False(t, fx.storedRow(t, "silent").UnreachableConfirmedAt.IsZero(), "the mark is durable, so a restart does not mail again")
	assert.Equal(t, session.LiveReady, inst.GetLiveness(), "the last-known status stays")

	fx.advance(hostWakeBackoffCap)
	driveDurableRemoteLoss(fx.m, fx.advance)
	fx.m.backgroundMutationWG.Wait()
	require.Len(t, fx.daemonMail(t), 1, "one outage, one mail")

	require.NoError(t, os.WriteFile(fx.log("awake"), nil, 0o644))
	fx.m.RefreshStatuses()
	msgs = fx.daemonMail(t)
	require.Len(t, msgs, 2)
	assert.Equal(t, "session silent is reachable again", msgs[1].Subject)
	assert.Nil(t, inst.UnreachableSnapshot())
	assert.True(t, fx.storedRow(t, "silent").UnreachableConfirmedAt.IsZero())

	fx.m.RefreshStatuses()
	require.Len(t, fx.daemonMail(t), 2, "an outage ends once")
	assert.Zero(t, reaps.Load())
}

// restore on a live hook row whose agent-server stopped answering no longer
// refuses outright: it tries to recover it in place, and when that is not
// possible it says why, without touching the session.
func TestRestoreOfALiveUnreachableHookRowSaysWhyItWasNotRecoveredInPlace(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "dead-server")
	inst.SetUnreachable(errors.New("connection reset by peer"))

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "dead-server", RepoID: fx.repoID})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "af could not recover it in place")
	assert.Contains(t, err.Error(), "no ssh transport of its own")
	assert.Contains(t, err.Error(), "connection reset by peer")
	assert.Contains(t, err.Error(), "sessions kill", "the escape it names is one that works on a live row")
	assert.NotContains(t, err.Error(), "force-reap", "restore ignores --force-reap on a live row, so advising it would loop")
	assert.Equal(t, session.LiveReady, inst.GetLiveness())
	assert.NotNil(t, inst.UnreachableSnapshot())
	assert.Zero(t, reaps.Load())
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

// A restore whose host answers once resume_cmd has run only reconnected: the
// agent that was prompted is still running, so its prompt evidence stands. A
// replacement's reset here would let an idle tick finish a task run whose turn
// was never seen (#8672, Codex on #8679).
func TestRestoreThatOnlyReconnectsKeepsThePromptedAgentsEvidence(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "back-again")
	fx.allow(t)
	inst.SetUnreachable(errors.New("connection reset by peer"))
	sentAt := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
	require.True(t, inst.RecordPromptAttempt(session.PromptDelivered, sentAt))

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "back-again", RepoID: fx.repoID})

	require.NoError(t, err)
	assert.Equal(t, 1, fx.resumes(t))
	assert.Nil(t, inst.UnreachableSnapshot())
	data := inst.ToInstanceData()
	assert.True(t, data.LastPromptAttemptAt.Equal(sentAt), "a reconnect is not a replacement")
	assert.Equal(t, session.PromptDelivered, data.LastPromptDeliveryStatus)
	assert.Zero(t, reaps.Load())
}

// An outage that ends while a client holds the status-poll pause is still an
// answered probe: the recovery mail goes out then, not at detach, and the
// confirmed mark is retired so a later outage is confirmed afresh.
func TestConfirmedOutageEndsWhileAClientIsAttached(t *testing.T) {
	withRemoteLossThresholds(t, 2, time.Second, time.Second)
	fx := newHostWakeFixture(t)
	inst, _ := fx.track(t, "attached")
	driveDurableRemoteLoss(fx.m, fx.advance)
	fx.m.backgroundMutationWG.Wait()
	require.Len(t, fx.daemonMail(t), 1, "premise: the outage was confirmed and mailed")

	fx.m.PauseStatusPollFor(fx.repoID, inst.Title, inst.ID, "tui")
	require.True(t, fx.m.isPollPaused(fx.repoID, inst.Title, inst.ID))
	require.NoError(t, os.WriteFile(fx.log("awake"), nil, 0o644))
	fx.m.RefreshStatuses()

	msgs := fx.daemonMail(t)
	require.Len(t, msgs, 2)
	assert.Equal(t, "session attached is reachable again", msgs[1].Subject)
	assert.True(t, inst.ToInstanceData().UnreachableConfirmedAt.IsZero())
	assert.True(t, fx.storedRow(t, "attached").UnreachableConfirmedAt.IsZero())
}
