package task

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The delivery mode (task/deliver.go): no choice resolves per run to mail
// where af can wake the target and to prompt everywhere else, an explicit
// choice is stored and always wins, mail needs a deliverable target, and the
// field rides every write path canonically.

func TestCanonicalDeliver(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "  ": "", "prompt": DeliverPrompt, " Prompt ": DeliverPrompt,
		"Mail": DeliverMail, " mail ": DeliverMail, "pigeon": "pigeon",
	} {
		assert.Equal(t, want, CanonicalDeliver(in), "CanonicalDeliver(%q)", in)
	}
	assert.Empty(t, Task{}.DeliveryMode(), "a legacy row is no choice, not prompt")
	assert.False(t, Task{}.DeliversMail())
}

// TestResolveDelivery is the list of targets the mail default cannot serve:
// each one is typed into instead, so no run waits in a mailbox nothing will
// announce. An explicit choice is never second-guessed.
func TestResolveDelivery(t *testing.T) {
	big := mail.MaxBodyBytes + 1
	for _, tc := range []struct {
		name, stored, target, agent string
		bytes                       int
		want                        string
	}{
		{name: "no choice, claude target", target: "lane", agent: "claude", want: DeliverMail},
		{name: "no choice, codex target: not yet proven in every theme", target: "lane", agent: "codex", want: DeliverPrompt},
		{name: "no choice, no target", agent: "claude", want: DeliverPrompt},
		{name: "no choice, whitespace target", target: "  ", agent: "claude", want: DeliverPrompt},
		{name: "no choice, target is human", target: "human", agent: "claude", want: DeliverPrompt},
		{name: "no choice, target is a group address", target: "@idle", agent: "claude", want: DeliverPrompt},
		{name: "no choice, target is a sender-only address", target: "task:x", agent: "claude", want: DeliverPrompt},
		{name: "no choice, prompt over the mail body limit", target: "lane", agent: "claude", bytes: big, want: DeliverPrompt},
		{name: "no choice, gemini target", target: "lane", agent: "gemini", want: DeliverPrompt},
		{name: "no choice, aider target", target: "lane", agent: "aider", want: DeliverPrompt},
		{name: "no choice, amp target", target: "lane", agent: "amp", want: DeliverPrompt},
		{name: "no choice, opencode target", target: "lane", agent: "opencode", want: DeliverPrompt},
		{name: "no choice, devin target", target: "lane", agent: "devin", want: DeliverPrompt},
		{name: "no choice, unknown program", target: "lane", agent: "", want: DeliverPrompt},
		{name: "explicit prompt to claude", stored: "prompt", target: "lane", agent: "claude", want: DeliverPrompt},
		{name: "explicit mail to gemini", stored: " Mail ", target: "lane", agent: "gemini", want: DeliverMail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ResolveDelivery(tc.stored, tc.target, tc.agent, tc.bytes))
		})
	}
}

// TestMailNudgeProvenMatchesTheComposerProof holds MailNudgeProven to the
// pump's real rule on real captures (#8685 item 2, point 1). An agent is in
// the default only when, in every theme captured, each idle state nobody
// typed into (a fresh hint, a post-turn suggestion) reads as one the pump
// nudges on (empty, or text with the cursor at the input start), and a typed
// draft reads as a draft it holds. Every agent af supports is classified
// here, so a new one has to be decided, not defaulted.
func TestMailNudgeProvenMatchesTheComposerProof(t *testing.T) {
	type capture struct {
		file  string // session/tmux/testdata, without .ansi; a .cursor sidecar if captured
		ghost bool   // nobody typed: the pump must reach it
	}
	claude := []capture{
		{"claude_2_1_328_idle_composer_80x24", true},
		{"claude_2_1_358_fresh_try_hint_120_columns", true},
		{"claude_2_1_358_prompt_suggestion_one_shell_120_columns", true},
		{"claude_2_1_358_typed_draft_one_shell_120_columns", false},
	}
	for _, theme := range []string{"light", "light_daltonized", "light_ansi", "dark_no_color"} {
		claude = append(claude,
			capture{"claude_2_1_358_" + theme + "_fresh_try_hint_120x40", true},
			capture{"claude_2_1_358_" + theme + "_prompt_suggestion_120x40", true},
			capture{"claude_2_1_358_" + theme + "_typed_draft_120x40", false},
		)
	}
	proof := map[string][]capture{
		tmux.ProgramClaude: claude,
		// Only a dark idle capture: no theme, post-turn or typed matrix yet
		// (codex 0.177.1 needs a sign-in the capturing sandbox lacked).
		tmux.ProgramCodex: nil,
		// Its empty composer reads as a draft (gemini_0_51_0_trusted_folder_composer).
		tmux.ProgramGemini: nil,
		// No captured composer.
		tmux.ProgramAider: nil, tmux.ProgramAmp: nil, tmux.ProgramOpencode: nil, tmux.ProgramDevin: nil,
	}
	for _, agent := range tmux.SupportedPrograms {
		caps, classified := proof[agent]
		require.True(t, classified, "agent %q is not classified for the mail default", agent)
		proven := len(caps) > 0
		for _, c := range caps {
			base := filepath.Join("..", "session", "tmux", "testdata", c.file)
			raw, err := os.ReadFile(base + ".ansi")
			require.NoError(t, err)
			col, row, hasCursor := 0, 0, false
			if cur, err := os.ReadFile(base + ".cursor"); err == nil {
				_, err := fmt.Sscanf(strings.TrimSpace(string(cur)), "%d,%d", &col, &row)
				require.NoError(t, err)
				hasCursor = true
			}
			reading := tmux.ReadComposer(string(raw), col, row, hasCursor)
			ok := reading == tmux.ComposerDraft
			if c.ghost {
				ok = reading == tmux.ComposerEmpty || reading == tmux.ComposerAtInputStart
			}
			assert.True(t, ok, "%s: reading %v", c.file, reading)
			proven = proven && ok
		}
		assert.Equal(t, proven, MailNudgeProven(agent), "agent %q: the mail default must follow the composer proof", agent)
	}
}

func TestValidateTriggerDeliver(t *testing.T) {
	base := Task{ID: "t1", CronExpr: "0 3 * * *", Prompt: "p", Enabled: true}
	for _, tc := range []struct {
		name, deliver, target, prompt, wantErr string
	}{
		{name: "default", deliver: "", target: ""},
		{name: "explicit prompt without target", deliver: "prompt"},
		{name: "mail to a target", deliver: "mail", target: "lane"},
		{name: "mail without a target", deliver: "mail", wantErr: "without a target session"},
		{name: "mail to a whitespace target", deliver: "mail", target: "   ", wantErr: "without a target session"},
		{name: "mail to human", deliver: "mail", target: "human", wantErr: "operator's mail address"},
		{name: "mail to a group", deliver: "mail", target: "@idle", wantErr: "cannot receive af mail"},
		{name: "mail to a sender-only address", deliver: "mail", target: "task:x", wantErr: "cannot receive af mail"},
		{name: "unknown mode", deliver: "pigeon", target: "lane", wantErr: "unknown deliver mode"},
		{name: "mail prompt over the body cap", deliver: "mail", target: "lane", prompt: strings.Repeat("x", mail.MaxBodyBytes+1), wantErr: "af mail holds at most"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tk := base
			tk.Deliver, tk.TargetSession = tc.deliver, tc.target
			if tc.prompt != "" {
				tk.Prompt = tc.prompt
			}
			err := tk.ValidateTrigger()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestAddTaskStoresTheChoiceCanonically(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)

	created, err := AddTaskChecked(Task{
		ID: "p1", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane", Deliver: "prompt",
	}, ActorCLI, nil, "", "")
	require.NoError(t, err)
	assert.Equal(t, DeliverPrompt, created.Deliver, "an explicit prompt is kept, so it is never read as no choice")

	created, err = AddTaskChecked(Task{
		ID: "d1", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane", Deliver: "  ",
	}, ActorCLI, nil, "", "")
	require.NoError(t, err)
	assert.Empty(t, created.Deliver)
	raw, err := os.ReadFile(filepath.Join(dir, "tasks.json"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(raw), `"deliver"`), "only the explicit choice is on disk")

	created, err = AddTaskChecked(Task{
		ID: "m1", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane", Deliver: " MAIL ",
	}, ActorCLI, nil, "", "")
	require.NoError(t, err)
	assert.Equal(t, DeliverMail, created.Deliver)

	_, err = AddTaskChecked(Task{
		ID: "m2", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", Deliver: "mail",
	}, ActorCLI, nil, "", "")
	require.Error(t, err, "mail without a target is refused at create")
}

func TestUpdateTaskPatchesDeliver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENT_FACTORY_HOME", dir)
	require.NoError(t, AddTask(Task{
		ID: "abc", CronExpr: "0 3 * * *", Prompt: "p", ProjectPath: dir,
		Program: "claude", TargetSession: "lane",
	}))

	m := DeliverMail
	updated, err := UpdateTask("abc", TaskUpdate{Deliver: &m}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, DeliverMail, updated.Deliver)
	require.NotEmpty(t, updated.Audit)
	assert.Contains(t, updated.Audit[len(updated.Audit)-1].Fields, "deliver")

	// Clearing the target of a mail task is refused, not silently reverted
	// to typing.
	empty := ""
	_, err = UpdateTask("abc", TaskUpdate{TargetSession: &empty}, ProjectExpectation{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "without a target session")

	p := DeliverPrompt
	updated, err = UpdateTask("abc", TaskUpdate{Deliver: &p}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Equal(t, DeliverPrompt, updated.Deliver, "an explicit prompt is stored")

	updated, err = UpdateTask("abc", TaskUpdate{Deliver: &empty}, ProjectExpectation{})
	require.NoError(t, err)
	assert.Empty(t, updated.Deliver, "an empty value clears the choice back to the default")
	assert.Contains(t, updated.Audit[len(updated.Audit)-1].Fields, "deliver")

	assert.False(t, TaskUpdate{Deliver: &p}.IsEmpty())
	assert.Equal(t, &m, DiffTask(Task{}, Task{Deliver: m}).Deliver)
}

func TestMailSubject(t *testing.T) {
	assert.Equal(t, "nightly review", MailSubject(Task{ID: "a1", Name: " nightly\nreview "}))
	assert.Equal(t, "task a1", MailSubject(Task{ID: "a1"}))
}

// TestLegacyRowFollowsTheDefault: a row written before this default — by a
// daemon from before delivery modes, or sent by a client that never sends the
// field — has no deliver key, and is mailed to a claude target from now on,
// which is the owner's "existing tasks included". A row that chose prompt
// keeps typing.
func TestLegacyRowFollowsTheDefault(t *testing.T) {
	var legacy, chosen Task
	require.NoError(t, json.Unmarshal([]byte(`{"id":"l1","target_session":"lane","prompt":"p"}`), &legacy))
	require.NoError(t, json.Unmarshal([]byte(`{"id":"c1","target_session":"lane","prompt":"p","deliver":"prompt"}`), &chosen))
	assert.Equal(t, DeliverMail, ResolveDelivery(legacy.Deliver, legacy.TargetSession, tmux.ProgramClaude, len(legacy.Prompt)))
	assert.Equal(t, DeliverPrompt, ResolveDelivery(chosen.Deliver, chosen.TargetSession, tmux.ProgramClaude, len(chosen.Prompt)))
}
