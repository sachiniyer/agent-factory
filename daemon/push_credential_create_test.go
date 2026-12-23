package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
)

// #8673: a create delivers the first prompt BEFORE it commits the row to the
// roster (manager_create.go: StartAndSendPrompt, then the persist section), so
// an agent that runs gh at once asks while only the pending projection exists.
// Its request is answered on the same terms as a later one: it waits, bounded,
// for its own create to commit, then runs every rule on the committed row.

// startingCreate puts the fixture's own session back into the state the create
// holds between prompt delivery and commit: the callback is minted and carried
// by its forward, the pending projection is published, and the row is not yet
// tracked. commit lands the row the way the create's persist section does —
// inserted before the pending entry is dropped — and fail drops the pending
// entry with no row, as an abandoned create does.
func (pf *pushFixture) startingCreate(t *testing.T) (commit, fail func()) {
	t.Helper()
	key := daemonInstanceKey(pf.repoA, "me")
	pf.mgr.mu.Lock()
	delete(pf.mgr.instances, key)
	pf.mgr.pendingCreates[key] = session.InstanceData{ID: pf.me.ID, Title: "me", CreatedByOperator: true}
	pf.mgr.mu.Unlock()
	commit = func() {
		pf.mgr.mu.Lock()
		pf.mgr.instances[key] = pf.me
		delete(pf.mgr.pendingCreates, key)
		pf.mgr.mu.Unlock()
	}
	fail = func() {
		pf.mgr.mu.Lock()
		delete(pf.mgr.pendingCreates, key)
		pf.mgr.mu.Unlock()
	}
	return commit, fail
}

func shortenCreateSettleWait(t *testing.T, wait time.Duration) {
	t.Helper()
	prev := pushCreateSettleWait
	pushCreateSettleWait = wait
	t.Cleanup(func() { pushCreateSettleWait = prev })
}

// The reproduction: the agent asks between prompt delivery and the end of the
// create. Before the fix this was refused at once as "not live"; now it waits
// for the commit, and the token is read only once the row is on the roster.
func TestGitCredential_AnAskDuringItsOwnCreateIsAnsweredOnceItCommits(t *testing.T) {
	for name, place := range map[string]func(t *testing.T, pf *pushFixture){
		"hook sandbox": func(t *testing.T, pf *pushFixture) { pf.placeHook("me", "ref-me"); pf.licenseHooks(t, true) },
		"listed host":  func(*testing.T, *pushFixture) {},
	} {
		t.Run(name, func(t *testing.T) {
			pf := newPushFixture(t)
			place(t, pf)
			commit, _ := pf.startingCreate(t)
			var committed, readBeforeCommit atomic.Bool
			pf.onTokenRead = func() {
				if !committed.Load() {
					readBeforeCommit.Store(true)
				}
			}
			go func() {
				time.Sleep(200 * time.Millisecond)
				committed.Store(true)
				commit()
			}()

			code, got, msg := pf.askOwn(t)
			requireAnswered(t, code, got, msg)
			assert.False(t, readBeforeCommit.Load(), "nothing is read for a row that is not yet committed")
		})
	}
}

// A create that does not finish leaves no row, and the ask is refused as not
// live — the wait ends with the create, not at its bound.
func TestGitCredential_AnAskDuringACreateThatFailsIsRefused(t *testing.T) {
	pf := newPushFixture(t)
	_, fail := pf.startingCreate(t)
	go func() {
		time.Sleep(100 * time.Millisecond)
		fail()
	}()
	start := time.Now()
	code, got, msg := pf.askOwn(t)
	requireRefused(t, code, got, msg, refusePushNotLive)
	assert.Less(t, time.Since(start), pushCreateSettleWait, "the wait ends when the create does")
	assert.Zero(t, pf.tokenReads.Load())
}

// A create still in flight at the bound is refused with a text that says the
// refusal may pass by itself — distinct from a real denial.
func TestGitCredential_ACreateStillInFlightAtTheBoundSaysItIsStarting(t *testing.T) {
	pf := newPushFixture(t)
	shortenCreateSettleWait(t, 150*time.Millisecond)
	pf.startingCreate(t)

	code, got, msg := pf.askOwn(t)
	requireRefused(t, code, got, msg, refusePushStillStarting)
	assert.NotContains(t, msg, refusePushNotLive)
	assert.Zero(t, pf.tokenReads.Load())
}

// The wait authorizes nothing: the row the create commits meets every rule a
// later request meets, so one that commits unlicensed, already being killed,
// with its credential revoked, or created by another session on a listed host
// is refused exactly as it would be afterwards.
func TestGitCredential_TheWaitLendsNothingTheCommittedRowIsNotAllowed(t *testing.T) {
	for name, tc := range map[string]struct {
		place  func(t *testing.T, pf *pushFixture)
		change func(t *testing.T, pf *pushFixture)
		want   string
	}{
		"unlicensed": {
			place:  func(t *testing.T, pf *pushFixture) { pf.placeHook("me", "ref-me"); pf.licenseHooks(t, false) },
			change: func(*testing.T, *pushFixture) {},
			want:   refusePushNotLicensed,
		},
		"licence turned off during the wait": {
			place:  func(t *testing.T, pf *pushFixture) { pf.placeHook("me", "ref-me"); pf.licenseHooks(t, true) },
			change: func(t *testing.T, pf *pushFixture) { pf.licenseHooks(t, false) },
			want:   refusePushNotLicensed,
		},
		"killed during the wait": {
			place:  func(*testing.T, *pushFixture) {},
			change: func(_ *testing.T, pf *pushFixture) { pf.me.SetStatusForTest(session.Deleting) },
			want:   refusePushNotLive,
		},
		"credential revoked during the wait": {
			place:  func(*testing.T, *pushFixture) {},
			change: func(_ *testing.T, pf *pushFixture) { pf.mgr.sandboxTokens.revoke(pf.me.ID) },
			want:   refusePushNotLive,
		},
		"listed host off": {
			place: func(*testing.T, *pushFixture) {},
			change: func(_ *testing.T, pf *pushFixture) {
				pf.setConfig(func(c *config.Config) {
					c.Hosts = map[string]config.HostConfig{"box1": {Host: "box1.example"}}
				})
			},
			want: refusePushNotLicensed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			pf := newPushFixture(t)
			tc.place(t, pf)
			commit, _ := pf.startingCreate(t)
			go func() {
				time.Sleep(100 * time.Millisecond)
				tc.change(t, pf)
				commit()
			}()
			code, got, msg := pf.askOwn(t)
			requireRefused(t, code, got, msg, tc.want)
			assert.Zero(t, pf.tokenReads.Load())
		})
	}
}

// A caller that hangs up during the wait gets nothing and holds nothing: the
// wait ends with its request.
func TestPushCredentialFor_ACallerThatHangsUpStopsTheWait(t *testing.T) {
	pf := newPushFixture(t)
	pf.startingCreate(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	token, err := pf.mgr.pushCredentialFor(ctx, pushAsk{owner: pf.me.ID})
	assert.Empty(t, token)
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	assert.Zero(t, pf.tokenReads.Load())
}

// The second symptom of #8673: "could not resolve the project config … after 3
// attempts … context canceled". The route's context ends only when its client
// closes the connection, so the warning was logging a request nobody was
// waiting for as a refusal, after retrying a call that could only fail the
// same way. A hung-up caller is now asked once and noted at info.
func TestHookPushLicence_ACallerThatHungUpIsNotAWarnedRefusal(t *testing.T) {
	warnings := captureWarnings(t)
	info := captureInfo(t)
	var calls atomic.Int32
	prev := repoConfigFor
	repoConfigFor = func(ctx context.Context, _ string) (*config.ResolvedConfig, error) {
		calls.Add(1)
		return nil, ctx.Err()
	}
	t.Cleanup(func() { repoConfigFor = prev })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, hookPushLicenceForRoot(ctx, "/repo/gone"), "nothing is licensed for a caller that is gone")
	assert.Equal(t, int32(1), calls.Load(), "a cancelled request is not retried")
	assert.NotContains(t, warnings.String(), "/repo/gone")
	assert.Contains(t, info.String(), "abandoned by its caller")

	// Control: a live caller's persistent failure is still retried and warned.
	repoConfigFor = func(context.Context, string) (*config.ResolvedConfig, error) {
		calls.Add(1)
		return nil, errors.New("boom")
	}
	calls.Store(0)
	assert.False(t, hookPushLicenceForRoot(context.Background(), "/repo/broken"))
	assert.Equal(t, int32(hookPushLicenceAttempts), calls.Load())
	assert.Contains(t, warnings.String(), "/repo/broken")
}
