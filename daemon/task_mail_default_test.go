package daemon

// The mail default's two facts about the receiving session (#8235 review on
// PR #8685): it can read its mail — a local session, or one off this machine
// holding a live callback af recorded — and the agent it runs, with
// program_overrides applied, is one the pump can wake. Each is pinned for an
// existing target and a missing one, and an explicit mail choice to a session
// that cannot read is refused at run time and at write time.

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// offBox moves a fixture session off this machine. ref is the callback ref af
// recorded for its runtime ("" records none, as docker and launch_cmd hooks
// do); registered says whether the daemon's credential registry still holds
// it; endpoint whether the callback endpoint is up.
func (f *mailFixture) offBox(t *testing.T, inst *session.Instance, ref string, registered, endpoint bool) {
	t.Helper()
	inst.SetBackend(remoteTypeBackend{&session.FakeBackend{}})
	orig := instancePushPlacement
	instancePushPlacement = func(i *session.Instance) (session.PushPlacement, bool) {
		if i == inst {
			return session.PushPlacement{FreeFormSandbox: true, CallbackRef: ref}, ref != ""
		}
		return orig(i)
	}
	t.Cleanup(func() { instancePushPlacement = orig })
	if registered {
		f.mgr.sandboxTokens.setRefForTest(inst.ID, ref)
	}
	if endpoint {
		f.mgr.setSandboxEndpointSocket("/af-home/sandbox-callback.sock")
		t.Cleanup(func() { f.mgr.setSandboxEndpointSocket("") })
	}
}

func TestTaskMailUnreadable_OffBoxNeedsALiveRecordedCallback(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		ref                  string
		registered, endpoint bool
		readable             bool
	}{
		{"sandbox with a live callback", "ref-1", true, true, true},
		{"sandbox with no callback recorded (docker, launch_cmd hook, refused mint)", "", false, true, false},
		{"sandbox whose callback the daemon no longer holds", "ref-1", false, true, false},
		{"sandbox whose callback endpoint is down", "ref-1", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRealDeliveryDefault(t)
			f := newMailFixture(t)
			assert.Empty(t, f.mgr.taskMailUnreadable(f.me), "a local session reads through the daemon's socket")
			f.offBox(t, f.me, tc.ref, tc.registered, tc.endpoint)
			why := f.mgr.taskMailUnreadable(f.me)
			assert.Equal(t, tc.readable, why == "", why)

			// No stored choice: an off-box target whose agent-server does not
			// serve composer frames is typed into whatever its callback, because
			// the default's wake needs the cursor (sandbox_wake_test.go covers
			// one that does). An explicit mail still
			// needs the callback (TestExplicitTaskMailToAnUnreadableTargetIsRefused).
			def := f.mailReq("me", "p")
			def.Deliver = ""
			assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, def, true))
		})
	}
}

// TestResolveTaskDelivery_OverrideDecidesTheAgent: the agent is the one the
// launch command really starts. An override that turns claude into gemini is
// typed into. Codex is typed by default for now (task.MailNudgeProven), and a
// missing target is created with the prompt whatever it would run.
func TestResolveTaskDelivery_OverrideDecidesTheAgent(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t) // "me" runs claude
	f.mkAgentSession(t, "on-codex", "codex")
	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{"claude": "gemini", "codex": "codex --full-auto"}
	require.NoError(t, config.SaveConfig(cfg))

	req := func(title, program string) DeliverPromptRequest {
		r := f.mailReq(title, "p")
		r.Deliver, r.Program = "", program
		return r
	}
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, req("me", ""), true),
		"a claude session whose relaunch would start gemini is not mailed")
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, req("new-lane", "claude"), false))
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, req("on-codex", ""), true))
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, req("new-lane", "codex"), false))
}

// TestResolveTaskDelivery_MissingTargetIsCreatedWithThePrompt: with no stored
// choice, a missing target is created with its prompt, on this machine or off
// it, as before the default (#8685 review, P1): a session created without one
// waits on a nudge a light-theme or NO_COLOR composer can never prove empty.
func TestResolveTaskDelivery_MissingTargetIsCreatedWithThePrompt(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	r := f.mailReq("new-lane", "p")
	r.Deliver, r.Program = "", "claude"
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, r, false))
	r.Host = "build-box"
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, r, false))
}

// The off-box check for an explicit mail task's missing target trims the
// host as the real create does (#8685 review, P3): a whitespace-only host is
// no host, so the create is local and the mail is not refused.
func TestTaskCreateLandsOffBox_TrimsTheHost(t *testing.T) {
	f := newMailFixture(t)
	r := f.mailReq("new-lane", "p")
	r.Host = "   "
	assert.False(t, taskCreateLandsOffBox(r, f.repoPath))
	r.Host = "build-box"
	assert.True(t, taskCreateLandsOffBox(r, f.repoPath))
}

// An explicit mail choice to a session that cannot read it is refused with
// the reason: at run time nothing is stored and the run fails visibly, and a
// task write naming such a target is refused before it is stored.
func TestExplicitTaskMailToAnUnreadableTargetIsRefused(t *testing.T) {
	f := newMailFixture(t)
	f.offBox(t, f.me, "", false, true)

	_, _, _, _, err := f.mgr.deliverPromptWithOutcome(f.mailReq("me", "p"))
	require.Error(t, err)
	assert.True(t, isTaskMailRefusal(err), "the refusal carries its wire lead: %v", err)
	assert.Contains(t, err.Error(), "cannot read af mail")
	assert.Empty(t, f.mailTo(t, f.repoA, "me"))

	write := task.Task{ID: "w1", Enabled: true, TargetSession: "me", RepoID: f.repoA, Deliver: task.DeliverMail}
	err = f.mgr.validateEnabledTaskTarget(write)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot read af mail")
	write.Deliver = task.DeliverPrompt
	assert.NoError(t, f.mgr.validateEnabledTaskTarget(write), "prompt needs no callback")
}

// TestResolveTaskDelivery_StoredProgramWithFlags: a long-lived session's
// stored program often carries flags (claude --resume <id> --model x). Its
// agent is still provable, so it is mailed. An override applies only to a bare
// enum, exactly as the launch resolves it (config.ResolveProgram), so
// program_overrides.claude does not re-point a flagged claude command.
func TestResolveTaskDelivery_StoredProgramWithFlags(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	f.mkAgentSession(t, "resumed-claude", "claude --resume 0b1c2d --model opus")
	f.mkAgentSession(t, "resumed-codex", "codex resume 019a --model gpt-5")
	f.mkAgentSession(t, "flagged-gemini", "gemini --model pro")
	req := func(title string) DeliverPromptRequest {
		r := f.mailReq(title, "p")
		r.Deliver = ""
		return r
	}
	assert.Equal(t, "claude", launchAgent(f.repoPath, "claude --resume 0b1c2d --model opus"))
	assert.Equal(t, task.DeliverMail, f.mgr.resolveTaskDelivery(f.repoA, req("resumed-claude"), true))
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, req("resumed-codex"), true), "codex is typed by default for now")
	assert.Equal(t, task.DeliverPrompt, f.mgr.resolveTaskDelivery(f.repoA, req("flagged-gemini"), true))

	cfg := config.DefaultConfig()
	cfg.ProgramOverrides = map[string]string{"claude": "gemini"}
	require.NoError(t, config.SaveConfig(cfg))
	assert.Equal(t, task.DeliverMail, f.mgr.resolveTaskDelivery(f.repoA, req("resumed-claude"), true),
		"a flagged command launches as stored; the claude override names the bare enum only")
}

// TestExplicitTaskMailToAMissingOffBoxTargetCreatesNothing: an explicit mail
// task whose missing target would be created off this machine is refused
// before the create, so no prompt-less session is left behind for every later
// run to refuse (#8685 independent review, P3).
func TestExplicitTaskMailToAMissingOffBoxTargetCreatesNothing(t *testing.T) {
	f := newMailFixture(t)
	r := f.mailReq("new-lane", "p") // explicit mail
	r.Program, r.Host = "claude", "build-box"
	_, _, _, created, err := f.mgr.deliverPromptWithOutcome(r)
	require.Error(t, err)
	assert.True(t, isTaskMailRefusal(err), "the refusal carries its wire lead: %v", err)
	assert.True(t, isNotAttemptedErr(err), "nothing was attempted")
	assert.Contains(t, err.Error(), "created off this machine")
	assert.Empty(t, created.ID, "no session was created")
	f.mgr.mu.Lock()
	_, tracked := f.mgr.instances[daemonInstanceKey(f.repoA, "new-lane")]
	f.mgr.mu.Unlock()
	assert.False(t, tracked, "no session was created")
	assert.Empty(t, f.mailTo(t, f.repoA, "new-lane"))
}

// TestTaskMailDefault_RemoteDefaultBackendStillMailsAHostlessTask: on a
// machine whose default_backend is remote, a task with no --host still
// creates its missing target locally — task creates never follow
// default_backend (#8698) — so an explicit mail choice is not refused as
// "created off this machine" (a --host still is), and an existing local
// target is still mailed by default.
func TestTaskMailDefault_RemoteDefaultBackendStillMailsAHostlessTask(t *testing.T) {
	useRealDeliveryDefault(t)
	f := newMailFixture(t)
	_, err := config.SetGlobalConfigValue("sandbox.ssh", "ssh sandbox-host")
	require.NoError(t, err)
	_, err = config.SetGlobalConfigValue("default_backend", "sandbox")
	require.NoError(t, err)
	kind, err := createBackendKind(CreateSessionRequest{RepoPath: f.repoPath}, f.repoPath)
	require.NoError(t, err)
	require.Equal(t, "sandbox", string(kind), "the machine's own creates do go remote")

	r := f.mailReq("new-lane", "p")
	r.Deliver, r.Program = "", "claude"
	assert.False(t, taskCreateLandsOffBox(r, f.repoPath), "a host-less task's create stays on this machine")
	assert.Equal(t, task.DeliverMail, f.mgr.resolveTaskDelivery(f.repoA, f.mailReq("me", "p"), true))
	def := f.mailReq("me", "p")
	def.Deliver = ""
	assert.Equal(t, task.DeliverMail, f.mgr.resolveTaskDelivery(f.repoA, def, true),
		"an existing local target is mailed whatever default_backend says")

	// The whole run for the existing target: stored as mail, nothing typed.
	status, _, _, _, err := f.mgr.deliverPromptWithOutcome(def)
	require.NoError(t, err)
	assert.Equal(t, TaskStatusMailed, status)
	require.Len(t, f.mailTo(t, f.repoA, "me"), 1)

	r.Host = "build-box"
	assert.True(t, taskCreateLandsOffBox(r, f.repoPath), "a --host create is off this machine")
}
