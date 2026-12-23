package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// possible it says why, without touching the session. resume_cmd runs first,
// and this fixture's fails until the host is allowed to wake, so that failure
// is the reason given.
func TestRestoreOfALiveUnreachableHookRowSaysWhyItWasNotRecoveredInPlace(t *testing.T) {
	fx := newHostWakeFixture(t)
	inst, reaps := fx.track(t, "dead-server")
	inst.SetUnreachable(errors.New("connection reset by peer"))

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "dead-server", RepoID: fx.repoID})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "af could not recover it in place")
	assert.Contains(t, err.Error(), "resume_cmd failed")
	assert.Equal(t, 1, fx.resumes(t))
	assert.Contains(t, err.Error(), "is not answering (connection reset by peer)", "a flag raised a moment ago has no span worth printing")
	assert.NotContains(t, err.Error(), "for 0s")
	assert.Contains(t, err.Error(), "sessions kill", "the escape it names is one that works on a live row")
	assert.NotContains(t, err.Error(), "force-reap", "restore ignores --force-reap on a live row, so advising it would loop")
	assert.Equal(t, session.LiveReady, inst.GetLiveness())
	assert.NotNil(t, inst.UnreachableSnapshot())
	assert.Zero(t, reaps.Load())
	assert.False(t, fx.ran(t, "delete-ran.log"))
}

// With no resume_cmd and a host that still does not answer, a launch_cmd row has
// no transport of af's own to restart an agent-server over: that is the reason
// given, and the outage's span is named once it has one.
func TestRestoreOfALiveUnreachableLaunchRowNamesTheMissingTransport(t *testing.T) {
	fx := newHostWakeFixture(t)
	fx.withoutResumeCmd(t)
	inst, reaps := fx.track(t, "no-transport")
	// The outage began two minutes ago; the refusal's age reads the wall clock.
	inst.ReconcileUnreachable(&session.UnreachableData{Since: time.Now().Add(-2 * time.Minute), Error: "connection reset by peer"})

	_, _, err := fx.m.RestoreSession(RestoreSessionRequest{Title: "no-transport", RepoID: fx.repoID})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "af could not recover it in place")
	assert.Contains(t, err.Error(), "no ssh transport of its own")
	// The span is read off the wall clock after the setup above, so a slow run
	// can print 2m1s or more: any whole second within the third minute is right.
	assert.Regexp(t, `has not answered for 2m([0-9]|[1-5][0-9])s`, err.Error())
	assert.Zero(t, fx.resumes(t), "there is no resume_cmd to run")
	assert.Equal(t, session.LiveReady, inst.GetLiveness())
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

// withoutResumeCmd rewrites the fixture project's hooks to the reporter's
// setup in #8672: a provision host af never pauses, so no pause_cmd and no
// resume_cmd.
func (fx *hostWakeFixture) withoutResumeCmd(t *testing.T) {
	t.Helper()
	body := fmt.Sprintf("backend = \"hook\"\n\n[remote_hooks]\nlaunch_cmd = %q\ndelete_cmd = %q\n",
		filepath.Join(fx.dir, "launch.sh"), filepath.Join(fx.dir, "delete.sh"))
	require.NoError(t, os.WriteFile(filepath.Join(fx.repo, config.InRepoConfigDirName, config.TomlConfigFileName), []byte(body), 0o644))
}

// A rebuild whose rebind failed leaves the row paused with ReconnectOwed. With
// no resume_cmd configured, the owed reconnect retries the rebind alone, after
// a daemon restart too, and the session comes back once its host answers,
// without anyone acting (#8672, Codex on #8679).
func TestOwedReconnectWithoutResumeCmdBringsTheSessionBackByItself(t *testing.T) {
	fx := newHostWakeFixture(t)
	fx.withoutResumeCmd(t)
	inst, err := session.FromInstanceData(session.InstanceData{
		ID: "id-stranded", Title: "stranded", Path: fx.repo, Program: "claude",
		BackendType: "remote", Liveness: session.LiveReady,
		Paused: &session.PausedData{
			Since: time.Now(), Reason: "reconnecting to a host that was paused or stopped outside af",
			ReconnectOwed: true,
		},
		RuntimeCleanup: &session.RuntimeCleanupData{Hook: &session.HookRuntimeCleanupData{
			DeleteCmd: filepath.Join(fx.dir, "delete.sh"), Slug: "stranded", Agent: "claude",
			Endpoint: &session.HookEndpointData{URL: fx.srv.srv.URL, Token: "test-token"},
		}},
	})
	require.NoError(t, err)
	fx.seedStorage(t, inst)
	fx.m.mu.Lock()
	fx.m.instances[daemonInstanceKey(fx.repoID, "stranded")] = inst
	fx.m.mu.Unlock()

	// The daemon restarts while the host is still down: the owed reconnect is
	// re-armed from the durable flag, and its attempt fails on the transport,
	// not on the missing resume_cmd.
	fx.m.reattachRestoredRuntimes()
	fx.m.reattachRuns.wg.Wait()
	fx.m.backgroundMutationWG.Wait()
	require.True(t, inst.IsPaused(), "premise: the host is not answering yet")
	assert.NotContains(t, fx.logs.warnings.String(), "resume_cmd is no longer configured")
	assert.Contains(t, fx.logs.warnings.String(), "is still unreachable")

	require.NoError(t, os.WriteFile(fx.log("awake"), nil, 0o644))
	fx.advance(hostWakeBackoffCap + time.Second)
	fx.m.sweepHostWakes()
	fx.m.backgroundMutationWG.Wait()

	assert.False(t, inst.IsPaused(), "the reconnect sweep brought it back")
	assert.Nil(t, fx.storedRow(t, "stranded").Paused, "and the marker clear is durable")
	assert.Zero(t, fx.resumes(t), "no resume_cmd exists to run")
	assert.False(t, fx.ran(t, "delete-ran.log"))
}
