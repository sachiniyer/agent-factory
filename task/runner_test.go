package task

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestMain initializes the logger so that functions under test that write
// WarningLog/ErrorLog messages do not nil-deref.
func TestMain(m *testing.M) {
	// #837: fail the package loudly if any test touches the real config.json.
	verifyRealConfig := testguard.ConfigTripwire()
	// #1056: default the whole package into a sandboxed AGENT_FACTORY_HOME so
	// stray config/state/log writes land in a temp dir instead of the
	// developer's real one. Sandbox AFTER the tripwire snapshots the real
	// environment, BEFORE logging resolves its file path.
	restoreHome := testguard.SandboxHome()
	log.Initialize(false)
	code := m.Run()
	log.Close()
	restoreHome()
	if err := verifyRealConfig(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

// codexYOLOBanner is the actual codex startup pane from
// sachiniyer/agent-factory#714 — codex rendered its banner, the YOLO-mode
// header, and the "›" (U+203A) input prompt, but the claude-only
// isReadyContent never matched it, so waitForReady spun for the full 60s.
const codexYOLOBanner = "╭───────────────────────────────────────────────╮\n" +
	"│ >_ OpenAI Codex (v0.135.0)                    │\n" +
	"│ permissions: YOLO mode                        │\n" +
	"╰───────────────────────────────────────────────╯\n" +
	"› Use /skills to list available skills"

func TestIsReadyContent(t *testing.T) {
	tests := []struct {
		name    string
		agent   string
		content string
		want    bool
	}{
		// claude
		{"empty", "claude", "", false},
		{"claude input prompt", "claude", "some output\n\n❯ ", true},
		{"claude trust prompt", "claude", "Do you trust the files in this folder?\n1. Yes\n2. No", true},
		{"claude mcp trust prompt", "claude", "Claude Code detected a new MCP server from `.mcp.json`.\n1. Use this MCP server", true},
		{
			name:  "claude doc trust prompt",
			agent: "claude",
			content: "\x1b[7mhttps://docs/\x1b[0m\n" +
				"Review docs? (Y)es/(N)o/(D)on't ask again [Yes]:",
			want: true,
		},
		{"claude not ready", "claude", "installing dependencies...\nready soon", false},

		// No known agent in the resolved command (ResolvedAgent returned "",
		// e.g. program_overrides pointing "claude" at bash, #1131): there is
		// no prompt glyph to wait for, so any non-blank pane output counts as
		// ready. Before #1131 this fell through to the claude signals and a
		// bare shell spun out the full 60s timeout.
		{"non-agent ready on shell prompt (#1131)", "", "sandbox$ ", true},
		{"non-agent ready on any output", "", "hello from some tool", true},
		{"non-agent empty pane not ready", "", "", false},
		{"non-agent blank pane not ready", "", "\n   \n\n", false},

		// codex — regression case from #714.
		{"codex YOLO banner with prompt (#714)", "codex", codexYOLOBanner, true},
		{"codex bare prompt glyph", "codex", "some output\n› ", true},
		// #729: the workspace-trust dialog must NOT be treated as ready —
		// no codex dismissal exists for it, so the prompt would be typed into
		// the dialog. Wait for the real "›" prompt. Regression from #714/#715.
		{"codex trust folder prompt is not ready (#729)", "codex", "Do you trust this folder?\n> Yes", false},
		{"codex trust dialog with later prompt is ready (#729)", "codex", "Do you trust this folder?\n› ", true},
		// #3085: the glyph is meaningful because of WHERE it is drawn. A buffer-wide
		// match accepted it mid-line, in a path or in prose, where it is not a prompt.
		{
			name:    "codex glyph mid-line in a path is NOT a composer (#3085)",
			agent:   "codex",
			content: "cloning into /src/a›b/repo\nchecking out main",
			want:    false,
		},
		// The REAL pane shapes, lifted from fixtures elsewhere in the tree rather than
		// invented. The first attempt required the prompt on the LAST non-empty line
		// and hung two daemon tests for the full 60s budget: Codex draws a hint row
		// BELOW the composer, and ANSI sits INSIDE the prompt line.
		{
			name:    "codex composer with a hint row below it is ready (#3085)",
			agent:   "codex",
			content: "\x1b[2J\x1b[H› [Pasted Content]\r\n\r\n  esc to interrupt\r\n",
			want:    true,
		},
		{
			name:    "codex composer mid-pane among other agents' glyphs is ready (#3085)",
			agent:   "codex",
			content: "ready\n❯\n›\n> \n╰",
			want:    true,
		},
		{
			name:    "codex directory trust modal is ready for anchored dismissal (#2220)",
			agent:   "codex",
			content: "Do you trust the contents of this directory?\n› 1. Yes, continue\n2. No, quit\nPress enter to continue",
			want:    true,
		},
		// #5383: Codex draws "»" (U+00BB) as the composer prompt while the Ultra
		// reasoning tier is active — the ONLY place "»" is rendered upstream
		// (codex-rs/tui effort_ignition.rs EffortTier::prompt_glyph at
		// rust-v0.163.0). The real 0.163.0 capture from the issue:
		{
			name:  "codex Ultra-tier composer is ready (#5383)",
			agent: "codex",
			content: "\x1b[38;5;141m»\x1b[0m \x1b[2mAsk Codex to do anything\r\n" +
				"  \x1b[1m←\x1b[0m for agents · \x1b[1m?\x1b[0m for shortcuts",
			want: true,
		},
		{"codex bare Ultra-tier prompt glyph", "codex", "some output\n» ", true},
		{
			name:    "codex Ultra-tier composer with a hint row below it is ready (#5383)",
			agent:   "codex",
			content: "\x1b[2J\x1b[H» [Pasted Content]\r\n\r\n  esc to interrupt\r\n",
			want:    true,
		},
		{"codex trust dialog with later Ultra-tier prompt is ready (#5383)", "codex", "Do you trust this folder?\n» ", true},
		// The same positional strictness "›" carries: a "»" anywhere but the
		// start of a line is prose, not the composer.
		{
			name:    "codex Ultra glyph mid-line in a path is NOT a composer (#5383)",
			agent:   "codex",
			content: "cloning into /src/a»b/repo\nchecking out main",
			want:    false,
		},
		{
			name:    "codex Ultra glyph inside prose is NOT a composer (#5383)",
			agent:   "codex",
			content: "the agent wrote «quoted » text» in its reply",
			want:    false,
		},
		// Codex must NOT be considered ready on claude's "❯" alone, and the
		// banner box border ("╰") is not a codex ready signal by itself.
		{"codex not ready on claude glyph", "codex", "rendering\n❯ ", false},
		{"codex not ready on box border alone", "codex", "╭──╮\n│ x │\n╰──╯", false},

		// aider
		{"aider banner", "aider", "Aider v0.74.0\nMain model: ...", true},
		{"aider input prompt", "aider", "some output\n> ", true},
		{
			name:  "aider doc trust prompt",
			agent: "aider",
			content: "\x1b[7mhttps://aider.chat/docs/\x1b[0m\n" +
				"Review docs? (Y)es/(N)o/(D)on't ask again [Yes]:",
			want: true,
		},
		{"aider not ready", "aider", "loading model weights…", false},

		// gemini (best-guess box-border signal — see #714)
		{"gemini box frame", "gemini", "╭──╮\n│ Gemini │\n╰──╯", true},
		{
			name:  "gemini doc trust prompt",
			agent: "gemini",
			content: "Gemini CLI\n\x1b[7mhttps://docs.example.test/\x1b[0m\n" +
				"Review docs? (Y)es/(N)o/(D)on't ask again [Yes]:",
			want: true,
		},
		{"gemini not ready", "gemini", "starting gemini-cli…", false},

		// amp
		{"amp welcome before prompt", "amp", "Welcome to Amp\nctrl+o for commands", false},
		{"amp input box", "amp", "╭──────── medium ────────╮\n│  \n╰──────── /tmp/repo ─────╯", true},
		{"amp high-mode input box", "amp", "╭──────── high ────────╮\n│ > \n╰──────── /tmp/repo ─────╯", true},
		{"amp box without prompt anchor", "amp", "╭ downloading tools ╮\n╰ please wait ─────╯", false},
		{"amp prompt top without input line", "amp", "╭──────── medium ────────╮\nloading plugins", false},
		{"amp doc trust prompt", "amp", "\x1b[7mhttps://docs.example.test/\x1b[0m\nReview docs? (Y)es/(N)o/(D)on't ask again [Yes]:", true},
		{"amp not ready on arbitrary output", "amp", "loading settings", false},

		// opencode — the composer frame is the ready signal. The real-capture
		// coverage lives in opencode_ready_test.go; these rows pin the
		// isReadyContent branch itself, and in particular that no other agent's
		// prompt glyph leaks into it.
		{"opencode empty", "opencode", "", false},
		{"opencode blank pane", "opencode", "\n   \n\n", false},
		{"opencode composer frame", "opencode", "┃  Ask anything…\n╹▀▀▀▀▀▀▀▀▀▀", true},
		// opencode's startup banner is ASCII art drawn from "█"/"▀", and it is on
		// screen while opencode is still booting — a bare "▀" check would call that
		// pane ready and af would type into a TUI that is not listening.
		{"opencode banner art is not a composer", "opencode", "█▀▀█ █▀▀█ █▀▀█\n▀▀▀▀ ▀▀▀▀ ▀▀▀▀", false},
		{"opencode not ready on claude glyph", "opencode", "rendering\n❯ ", false},
		{"opencode not ready on codex glyph", "opencode", "rendering\n› ", false},
		{"opencode not ready on codex Ultra glyph (#5383)", "opencode", "rendering\n» ", false},

		// shared doc-trust guard: both substrings required.
		{"only open documentation url without confirm", "claude", "See Open documentation url for details.", false},
		{"only dont ask again without doc url", "aider", "Some prompt asking (D)on't ask again", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReadyContent(tc.content, tc.agent); got != tc.want {
				t.Errorf("isReadyContent(%q, %q) = %v, want %v", tc.content, tc.agent, got, tc.want)
			}
		})
	}
}

func TestTaskRunBaseTitleFallsBackToTaskID(t *testing.T) {
	got := TaskRunBaseTitle(Task{ID: "abc123"})
	if got != "task-abc123" {
		t.Fatalf("unexpected fallback title: %q", got)
	}
}

// TestFormatWaitForReadyTimeoutError covers the UX half of
// sachiniyer/agent-factory#502: when WaitForReady gives up, the returned
// error must carry a trimmed snippet of the captured pane content so the
// user-facing TUI shows what the agent was doing — not just "timed out".
// Empty captured content collapses back to the bare timeout message so
// users don't see a dangling "last pane content:" header.
func TestFormatWaitForReadyTimeoutError(t *testing.T) {
	timeout := 60 * time.Second

	t.Run("happy case appends trimmed snippet", func(t *testing.T) {
		// >5 lines and well under 400 bytes — should keep only the last 5.
		content := "boot 1\nboot 2\nboot 3\nLoading config...\nConnecting to MCP server...\nStill waiting on handshake\nAlmost there..."
		got := formatWaitForReadyTimeoutError(timeout, content).Error()

		wantHeader := "timed out waiting for program to start (1m0s)\nlast pane content:"
		if !strings.HasPrefix(got, wantHeader) {
			t.Fatalf("missing header.\n got=%q\nwant prefix=%q", got, wantHeader)
		}
		if !strings.Contains(got, "  Almost there...") {
			t.Errorf("expected indented snippet line in error, got %q", got)
		}
		if !strings.Contains(got, "  Loading config...") {
			t.Errorf("expected last-5-lines window to include 'Loading config...', got %q", got)
		}
		if strings.Contains(got, "boot 1") || strings.Contains(got, "boot 2") {
			t.Errorf("expected oldest lines to be trimmed off, got %q", got)
		}
	})

	t.Run("empty content omits header entirely", func(t *testing.T) {
		got := formatWaitForReadyTimeoutError(timeout, "").Error()
		want := "timed out waiting for program to start (1m0s)"
		if got != want {
			t.Fatalf("empty content error mismatch.\n got=%q\nwant=%q", got, want)
		}
	})

	t.Run("whitespace-only content treated as empty", func(t *testing.T) {
		got := formatWaitForReadyTimeoutError(timeout, "\n\n   \n\n").Error()
		want := "timed out waiting for program to start (1m0s)"
		if got != want {
			t.Fatalf("whitespace-only content error mismatch.\n got=%q\nwant=%q", got, want)
		}
	})

	t.Run("long content is byte-capped", func(t *testing.T) {
		// One huge line well over the 400-byte cap.
		long := strings.Repeat("x", 1200)
		got := formatWaitForReadyTimeoutError(timeout, long).Error()
		// Header + "\n  " + at most 400 bytes of snippet.
		header := "timed out waiting for program to start (1m0s)\nlast pane content:\n  "
		if !strings.HasPrefix(got, header) {
			t.Fatalf("missing header prefix, got %q", got)
		}
		snippet := strings.TrimPrefix(got, header)
		if len(snippet) > 400 {
			t.Errorf("snippet not capped: len=%d, want <=400", len(snippet))
		}
	})
}

// fakePreviewBackend embeds the package FakeBackend and overrides only
// Preview so WaitForReady tests can drive the captured pane content (and the
// error returned for it) without any real tmux session.
type fakePreviewBackend struct {
	*session.FakeBackend
	previewFn func() (string, error)
}

func (b *fakePreviewBackend) Preview(*session.Instance) (string, error) {
	return b.previewFn()
}

// newPreviewInstance returns an instance whose Preview() is driven by
// previewFn, backed by a FakeBackend so no tmux/git resources are touched.
func newPreviewInstance(t *testing.T, previewFn func() (string, error)) *session.Instance {
	t.Helper()
	return newPreviewInstanceWithProgram(t, "claude", previewFn)
}

// newPreviewInstanceWithProgram is newPreviewInstance with an explicit
// program, so tests can drive the non-agent readiness path (#1131).
func newPreviewInstanceWithProgram(t *testing.T, program string, previewFn func() (string, error)) *session.Instance {
	t.Helper()
	restore := session.SetBackendFactoryForTest(func(opts session.InstanceOptions, _ string) (session.Backend, error) {
		return &fakePreviewBackend{FakeBackend: session.NewFakeBackend(), previewFn: previewFn}, nil
	})
	defer restore()
	inst, err := session.NewInstance(session.InstanceOptions{Title: "wait-ready", Path: t.TempDir(), Program: program})
	if err != nil {
		t.Fatalf("NewInstance: %v", err)
	}
	return inst
}

type observedReadinessTimer struct {
	duration time.Duration
}

type observedReadinessClock struct {
	timers        chan observedReadinessTimer
	ticks         chan time.Time
	tickerStarted chan time.Duration
}

func newObservedReadinessClock() *observedReadinessClock {
	return &observedReadinessClock{
		timers:        make(chan observedReadinessTimer, 4),
		ticks:         make(chan time.Time, 1),
		tickerStarted: make(chan time.Duration, 1),
	}
}

func (c *observedReadinessClock) clock() readinessClock {
	return readinessClock{
		after: func(d time.Duration) <-chan time.Time {
			fired := make(chan time.Time, 1)
			c.timers <- observedReadinessTimer{duration: d}
			return fired
		},
		newTicker: func(d time.Duration) (<-chan time.Time, func()) {
			c.tickerStarted <- d
			return c.ticks, func() {}
		},
	}
}

func receiveReadinessEvent[T any](t *testing.T, events <-chan T, description string) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
		var zero T
		return zero
	}
}

// TestWaitForReadyNonAgentBecomesReadyOnAnyOutput pins the #1131 fix at the
// WaitForReady level: an instance whose program runs no known agent (e.g. the
// play-test sandbox's "claude"→"bash" override) must become ready as soon as
// the pane shows any non-blank content — not spin the full timeout waiting
// for a claude prompt glyph. A virtual ticker makes readiness depend on one
// observed poll rather than how many polls a loaded host fits into a watchdog.
func TestWaitForReadyNonAgentBecomesReadyOnAnyOutput(t *testing.T) {
	clock := newObservedReadinessClock()
	var captures atomic.Int32
	inst := newPreviewInstanceWithProgram(t, "bash", func() (string, error) {
		captures.Add(1)
		return "sandbox$ ", nil
	})

	done := make(chan error, 1)
	go func() {
		done <- waitForReadyOn(context.Background(), instanceReadinessTarget{inst: inst}, clock.clock(), false)
	}()

	timer := receiveReadinessEvent(t, clock.timers, "initial readiness timer")
	if timer.duration != waitForReadyTimeout {
		t.Fatalf("initial timer = %s, want readiness timeout %s", timer.duration, waitForReadyTimeout)
	}
	pollInterval := receiveReadinessEvent(t, clock.tickerStarted, "readiness ticker")
	if pollInterval != waitForReadyPollInterval {
		t.Fatalf("poll interval = %s, want %s", pollInterval, waitForReadyPollInterval)
	}
	clock.ticks <- time.Time{}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected non-agent pane with output to be ready, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WaitForReady did not finish after observing a non-agent pane with output")
	}
	if got := captures.Load(); got != 1 {
		t.Fatalf("pane captures = %d, want exactly one observed readiness poll", got)
	}
}

// TestWaitForReadyReadyAtTimeoutBoundaryIsReady pins #1783: an agent whose ready
// prompt is on the pane when the readiness deadline fires must be reported READY,
// not timed out. The timeout branch captures the pane just like the ticker branch
// does, so it must honor the same readiness signal — otherwise a session that IS
// ready gets a timeout error, and the create path reacts by killing it (data loss).
//
// The window is real at production timings: the pane is only sampled every
// waitForReadyPollInterval (500ms), so an agent that renders its prompt during the
// final poll gap is first observed by the timeout branch. Pinning poll > timeout
// makes that ordering deterministic instead of racing the boundary: the ticker can
// never fire, so after the look before the first tick (#4464) the timeout branch is
// the only branch that ever sees the pane — and it sees a pane that is
// unambiguously ready. That first look must find the agent still booting, or it
// would answer READY itself and the timeout branch would go untested.
func TestWaitForReadyReadyAtTimeoutBoundaryIsReady(t *testing.T) {
	defer setWaitForReadyTimingForTest(50*time.Millisecond, time.Hour)()
	defer setWaitLimitForTest(NewLimitDetector(nil), time.Now)()

	var captures atomic.Int32
	inst := newPreviewInstance(t, func() (string, error) {
		if captures.Add(1) == 1 {
			return "booting…\n", nil // the look before the first tick
		}
		return "claude ready\n❯ ", nil // on the pane when the deadline fires
	})

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a pane showing the ready prompt when the deadline fires must be READY, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitForReady never returned")
	}
	if got := captures.Load(); got != 2 {
		t.Fatalf("pane captures = %d, want the first look plus the timeout branch's", got)
	}
}

// setWaitForReadyTimingForTest shrinks the poll/timeout knobs so the polling
// loop runs in milliseconds, and returns a restore func.
func setWaitForReadyTimingForTest(timeout, poll time.Duration) func() {
	prevTimeout, prevPoll := waitForReadyTimeout, waitForReadyPollInterval
	waitForReadyTimeout, waitForReadyPollInterval = timeout, poll
	return func() {
		waitForReadyTimeout, waitForReadyPollInterval = prevTimeout, prevPoll
	}
}

// setWaitForReadyHookGraceForTest shrinks the hook-grace valve so a
// non-terminating hook is bounded in milliseconds, and returns a restore func.
func setWaitForReadyHookGraceForTest(grace time.Duration) func() {
	prev := waitForReadyHookGrace
	waitForReadyHookGrace = grace
	return func() { waitForReadyHookGrace = prev }
}

// setPostWorktreeHooksDoneForWait injects the hook-completion channel
// WaitForReady observes, so a test can drive hook-aware readiness timing
// without standing up a real worktree and hook run. Returns a restore func.
func setPostWorktreeHooksDoneForWait(fn func(*session.Instance) <-chan struct{}) func() {
	prev := postWorktreeHooksDoneForWait
	postWorktreeHooksDoneForWait = fn
	return func() { postWorktreeHooksDoneForWait = prev }
}

// TestWaitForReadySlowHookDoesNotTimeOutHealthyAgent is the core fix for the
// amp "does-amp-work" timeout: a slow post-worktree hook (e.g. a `make`
// build) runs concurrently with the agent and its runtime must NOT be charged
// against the agent's readiness budget. Here the agent stays not-ready for far
// longer than the (tiny) base timeout while the hook runs; readiness must be
// deferred until the hook drains, so the healthy agent is not spuriously failed.
func TestWaitForReadySlowHookDoesNotTimeOutHealthyAgent(t *testing.T) {
	hookDone := make(chan struct{})
	defer setPostWorktreeHooksDoneForWait(func(*session.Instance) <-chan struct{} { return hookDone })()

	clock := newObservedReadinessClock()
	var ready atomic.Bool
	var captures atomic.Int32
	polls := make(chan struct{})
	inst := newPreviewInstance(t, func() (string, error) {
		captures.Add(1)
		isReady := ready.Load()
		polls <- struct{}{}
		if isReady {
			return "ready now\n❯ ", nil
		}
		return "still building the worktree...\n", nil
	})

	done := make(chan error, 1)
	go func() {
		done <- waitForReadyOn(context.Background(), instanceReadinessTarget{inst: inst}, clock.clock(), false)
	}()

	graceTimer := receiveReadinessEvent(t, clock.timers, "hook grace timer")
	if graceTimer.duration != waitForReadyHookGrace {
		t.Fatalf("timer while hooks run = %s, want hook grace %s", graceTimer.duration, waitForReadyHookGrace)
	}
	receiveReadinessEvent(t, clock.tickerStarted, "readiness ticker")
	// The look before the first tick (#4464) is the first not-ready poll. Take it
	// before sending any tick, so no tick is left buffered to race the hook
	// completion below.
	receiveReadinessEvent(t, polls, "first-look pane capture")
	select {
	case timer := <-clock.timers:
		t.Fatalf("readiness timeout %s was armed while hooks were still running", timer.duration)
	default:
	}

	// Drive several observed not-ready polls with hooks in flight. Their count,
	// not elapsed wall time, proves that hook runtime is excluded from the budget.
	for range 3 {
		clock.ticks <- time.Time{}
		receiveReadinessEvent(t, polls, "not-ready pane capture")
		select {
		case err := <-done:
			t.Fatalf("WaitForReady returned while hooks were still running: %v", err)
		default:
		}
	}

	ready.Store(true)
	close(hookDone)
	readyTimer := receiveReadinessEvent(t, clock.timers, "post-hook readiness timer")
	if readyTimer.duration != waitForReadyTimeout {
		t.Fatalf("timer after hooks drained = %s, want fresh readiness timeout %s", readyTimer.duration, waitForReadyTimeout)
	}
	clock.ticks <- time.Time{}
	receiveReadinessEvent(t, polls, "ready pane capture")

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a slow post-worktree hook must not time out a healthy agent, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WaitForReady did not return after the post-hook poll observed a healthy agent")
	}
	if got := captures.Load(); got != 5 {
		t.Fatalf("pane captures = %d, want the first look, three in-hook polls, and one ready poll", got)
	}
}

// TestWaitForReadyHookGraceBoundsNonTerminatingHook guards the safety valve: a
// misconfigured post_worktree_command that never terminates (so its completion
// channel never closes) must not hang startup forever. Once the hook grace
// elapses the readiness budget is armed, so a never-ready agent still times out.
func TestWaitForReadyHookGraceBoundsNonTerminatingHook(t *testing.T) {
	defer setWaitForReadyTimingForTest(20*time.Millisecond, time.Millisecond)()
	defer setWaitForReadyHookGraceForTest(30 * time.Millisecond)()

	neverDone := make(chan struct{}) // never closed: models a stuck hook
	defer setPostWorktreeHooksDoneForWait(func(*session.Instance) <-chan struct{} { return neverDone })()

	inst := newPreviewInstance(t, func() (string, error) {
		return "still building forever...\n", nil
	})

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a timeout error once the hook grace elapses, got nil")
		}
		if !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected a timeout error after the grace valve fires, got %q", err.Error())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForReady hung on a non-terminating hook; grace valve did not fire")
	}
}

// TestWaitForReadyFailsFastWhenSessionGone is the core #976 fix: when
// Preview() reports tmux.ErrSessionGone (a definitive, non-retryable death),
// WaitForReady must return immediately with a clear "session died" error —
// not poll the full timeout and return a misleading "timed out" message. The
// 2s watchdog (well under the 10s timeout) fails the test if the loop is
// still spinning, which is exactly the pre-fix behavior.
func TestWaitForReadyFailsFastWhenSessionGone(t *testing.T) {
	defer setWaitForReadyTimingForTest(10*time.Second, time.Millisecond)()

	inst := newPreviewInstance(t, func() (string, error) {
		return "", tmux.ErrSessionGone
	})

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when the session is gone, got nil")
		}
		if !errors.Is(err, tmux.ErrSessionGone) {
			t.Fatalf("error must wrap tmux.ErrSessionGone, got %v", err)
		}
		if !strings.Contains(err.Error(), "session died while waiting for agent to start") {
			t.Fatalf("error must explain the session died, got %q", err.Error())
		}
		if strings.Contains(err.Error(), "timed out") {
			t.Fatalf("must not be a misleading timeout error, got %q", err.Error())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForReady did not fail fast on ErrSessionGone; it is still polling")
	}
}

// TestWaitForReadyTimeoutCaseChecksErrSessionGone guards the second Preview()
// call site (#989): if the session dies right at the timeout boundary so the
// timeout case observes ErrSessionGone, WaitForReady must surface the same
// actionable "session died" error (wrapping the sentinel) as the ticker case —
// not a misleading generic timeout. Timing is set so the timeout (50ms) fires
// before the first ticker tick (1h), forcing the timeout branch. The look before
// the first tick (#4464) must see a live pane, or it would report the death
// itself and the timeout branch would go untested.
func TestWaitForReadyTimeoutCaseChecksErrSessionGone(t *testing.T) {
	defer setWaitForReadyTimingForTest(50*time.Millisecond, time.Hour)()

	var captures atomic.Int32
	inst := newPreviewInstance(t, func() (string, error) {
		if captures.Add(1) == 1 {
			return "booting…\n", nil
		}
		return "", tmux.ErrSessionGone
	})
	t.Cleanup(func() {
		if got := captures.Load(); got != 2 {
			t.Errorf("pane captures = %d, want the first look plus the timeout branch's", got)
		}
	})

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when the session is gone, got nil")
		}
		if !errors.Is(err, tmux.ErrSessionGone) {
			t.Fatalf("error must wrap tmux.ErrSessionGone, got %v", err)
		}
		if !strings.Contains(err.Error(), "session died while waiting for agent to start") {
			t.Fatalf("error must explain the session died, got %q", err.Error())
		}
		if strings.Contains(err.Error(), "timed out") {
			t.Fatalf("must not be a misleading timeout error, got %q", err.Error())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForReady did not return on ErrSessionGone in the timeout case")
	}
}

// TestWaitForReadyKeepsPollingThroughTransientErrors guards the other half of
// the fix: a transient (non-ErrSessionGone) Preview error must NOT abort the
// loop — it keeps polling until the agent becomes ready.
func TestWaitForReadyKeepsPollingThroughTransientErrors(t *testing.T) {
	defer setWaitForReadyTimingForTest(10*time.Second, time.Millisecond)()

	var calls int32
	inst := newPreviewInstance(t, func() (string, error) {
		if atomic.AddInt32(&calls, 1) < 5 {
			return "", errors.New("transient capture failure")
		}
		return "ready now\n❯ ", nil
	})

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil once the agent is ready, got %v", err)
		}
		if got := atomic.LoadInt32(&calls); got < 5 {
			t.Fatalf("expected polling to continue through transient errors (>=5 previews), got %d", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForReady never became ready despite transient-then-ready previews")
	}
}

// TestWaitForReadyTimesOutOnPersistentTransientErrors confirms a persistent
// transient error still falls through to the normal timeout path — it is not
// misclassified as session death.
func TestWaitForReadyTimesOutOnPersistentTransientErrors(t *testing.T) {
	defer setWaitForReadyTimingForTest(50*time.Millisecond, time.Millisecond)()

	inst := newPreviewInstance(t, func() (string, error) {
		return "", errors.New("transient capture failure")
	})

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a timeout error, got nil")
		}
		if errors.Is(err, tmux.ErrSessionGone) {
			t.Fatalf("a transient error must not be reported as session-gone, got %v", err)
		}
		if !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected a timeout error, got %q", err.Error())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForReady never timed out on persistent transient errors")
	}
}

// setWaitLimitForTest pins WaitForReady's usage-limit detector and clock so a
// park test resolves a deterministic reset time without loading config or
// touching the wall clock (#1146 PR4). Returns a restore func.
func setWaitLimitForTest(detector LimitDetector, now func() time.Time) func() {
	prevDet, prevNow := newLimitDetectorForWait, waitLimitNow
	newLimitDetectorForWait = func() LimitDetector { return detector }
	waitLimitNow = now
	return func() {
		newLimitDetectorForWait, waitLimitNow = prevDet, prevNow
	}
}

// TestWaitForReadyParksOnUsageLimit is the core PR4 change (#1146): when the
// agent shows a usage-limit banner during startup instead of its ready prompt,
// WaitForReady must STOP waiting and return a *LimitReachedError carrying the
// parsed reset time — a distinct, NON-failure outcome the create path parks on —
// rather than spinning the full timeout and returning a failure. The 2s watchdog
// (well under the 10s test timeout) fails the test on the pre-fix spin-to-timeout
// behavior.
func TestWaitForReadyParksOnUsageLimit(t *testing.T) {
	defer setWaitForReadyTimingForTest(10*time.Second, time.Millisecond)()
	fixed := time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC)
	defer setWaitLimitForTest(NewLimitDetector(nil), func() time.Time { return fixed })()

	cases := []struct {
		name    string
		program string
		banner  string
		wantUTC time.Time
	}{
		{
			name:    "claude",
			program: "claude",
			banner:  "Claude usage limit reached. Your limit will reset at 2pm (America/New_York)",
			// 2pm America/New_York (EDT, UTC-4) on 2026-07-04 = 18:00 UTC.
			wantUTC: time.Date(2026, 7, 4, 18, 0, 0, 0, time.UTC),
		},
		{
			name:    "codex",
			program: "codex",
			banner:  "You've hit your usage limit. Try again at Jul 25th, 2026 5:55 PM.",
			// codex renders local time; the fixed clock's zone is UTC, so 5:55 PM UTC.
			wantUTC: time.Date(2026, 7, 25, 17, 55, 0, 0, time.UTC),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := newPreviewInstanceWithProgram(t, tc.program, func() (string, error) {
				return tc.banner, nil
			})
			done := make(chan error, 1)
			go func() { done <- WaitForReady(context.Background(), inst) }()

			select {
			case err := <-done:
				var limitErr *LimitReachedError
				if !errors.As(err, &limitErr) {
					t.Fatalf("expected *LimitReachedError, got %v", err)
				}
				if !errors.Is(err, ErrLimitReached) {
					t.Fatalf("park error must wrap ErrLimitReached, got %v", err)
				}
				if strings.Contains(err.Error(), "timed out") {
					t.Fatalf("a park must not be a timeout/failure error, got %q", err.Error())
				}
				if got := limitErr.ResetAt.UTC(); !got.Equal(tc.wantUTC) {
					t.Fatalf("ResetAt = %v, want %v", got, tc.wantUTC)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("WaitForReady did not park on a usage-limit banner; still polling")
			}
		})
	}
}

// limitResetStubTarget is a ReadinessTarget test double carrying the
// transcript-reset capability instanceReadinessTarget forwards (#6944): the
// session's own Claude transcript proves the wall's instant in epoch seconds.
type limitResetStubTarget struct {
	agent     string
	content   string
	resetAt   time.Time
	hasReset  bool
	consulted bool
	banner    string
}

func (s *limitResetStubTarget) ResolvedAgent() string { return s.agent }

func (s *limitResetStubTarget) PreviewContent(context.Context) (string, error) {
	return s.content, nil
}

func (s *limitResetStubTarget) HooksDone() <-chan struct{} { return nil }

func (s *limitResetStubTarget) ClaudeActiveLimitReset(_ time.Time, banner string) (time.Time, bool) {
	s.consulted = true
	s.banner = banner
	return s.resetAt, s.hasReset
}

// TestWaitForReadyParksOnTranscriptReset pins #6944's structural fix: when a
// claude session's transcript carries the refusal record, the parked
// LimitReachedError takes its reset from the record's epoch instant — never
// from the wrapped banner's pane parse, which is the bug's wrong-instant path.
// The evidence phrase and banner anchor are unchanged either way: they are
// the wall's identity on both sources, which is what keeps the park the same
// wall across the switch (#6959/#6960/#6972).
func TestWaitForReadyParksOnTranscriptReset(t *testing.T) {
	fixed := time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC)
	defer setWaitLimitForTest(NewLimitDetector(nil), func() time.Time { return fixed })()

	// The pane's own parse of this banner resolves 2pm in the fixed clock's
	// zone (UTC) — the bug's shape when the real zone was lost to a wrap.
	banner := "Claude usage limit reached. Your limit will reset at 2pm"
	paneReset := time.Date(2026, 7, 4, 14, 0, 0, 0, time.UTC)
	transcriptReset := time.Date(2026, 7, 4, 21, 0, 0, 0, time.UTC)

	t.Run("the transcript instant supersedes the pane parse", func(t *testing.T) {
		target := &limitResetStubTarget{
			agent:    "claude",
			content:  banner,
			resetAt:  transcriptReset,
			hasReset: true,
		}
		err := WaitForReadyOn(context.Background(), target)
		var limitErr *LimitReachedError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected *LimitReachedError, got %v", err)
		}
		if !target.consulted {
			t.Fatal("a claude wall must consult the transcript source")
		}
		if target.banner != "Claude usage limit reached." {
			t.Fatalf("the consult must carry the pane's matched banner, got %q", target.banner)
		}
		if !limitErr.ResetAt.Equal(transcriptReset) {
			t.Fatalf("ResetAt = %v, want the transcript's %v", limitErr.ResetAt, transcriptReset)
		}
	})

	t.Run("the pane parse stands when the transcript proves nothing", func(t *testing.T) {
		target := &limitResetStubTarget{
			agent:    "claude",
			content:  banner,
			hasReset: false,
		}
		err := WaitForReadyOn(context.Background(), target)
		var limitErr *LimitReachedError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected *LimitReachedError, got %v", err)
		}
		if !limitErr.ResetAt.Equal(paneReset) {
			t.Fatalf("ResetAt = %v, want the pane parse's %v", limitErr.ResetAt, paneReset)
		}
	})

	t.Run("same wall across the source switch: evidence and anchor identical", func(t *testing.T) {
		withTranscript := &limitResetStubTarget{
			agent: "claude", content: banner, resetAt: transcriptReset, hasReset: true,
		}
		var err1 *LimitReachedError
		if !errors.As(WaitForReadyOn(context.Background(), withTranscript), &err1) {
			t.Fatal("expected *LimitReachedError")
		}
		without := &limitResetStubTarget{
			agent: "claude", content: banner, hasReset: false,
		}
		var err2 *LimitReachedError
		if !errors.As(WaitForReadyOn(context.Background(), without), &err2) {
			t.Fatal("expected *LimitReachedError")
		}
		if err1.Evidence != err2.Evidence || err1.BannerPrefix != err2.BannerPrefix || err1.BannerCount != err2.BannerCount {
			t.Fatalf("the wall's identity must not move with its reset source: (%q,%d) vs (%q,%d)",
				err1.Evidence, err1.BannerCount, err2.Evidence, err2.BannerCount)
		}
	})

	t.Run("a non-claude agent is never consulted", func(t *testing.T) {
		target := &limitResetStubTarget{
			agent:    "codex",
			content:  "You've hit your usage limit. Try again at Jul 25th, 2026 5:55 PM.",
			resetAt:  transcriptReset,
			hasReset: true,
		}
		err := WaitForReadyOn(context.Background(), target)
		var limitErr *LimitReachedError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected *LimitReachedError, got %v", err)
		}
		if target.consulted {
			t.Fatal("the transcript source is claude-only — a codex wall must not consult it")
		}
	})
}

// TestWaitForReadyDoesNotParkNonLimitAgent guards the scope boundary (#1146): a
// A non-limit-matched agent pane must not park on a limit-looking banner —
// WaitForReady keeps polling and times out as before. gemini's readiness glyph
// never appears here, so it hits the (shortened) timeout.
func TestWaitForReadyDoesNotParkNonLimitAgent(t *testing.T) {
	defer setWaitForReadyTimingForTest(200*time.Millisecond, time.Millisecond)()
	defer setWaitLimitForTest(NewLimitDetector(nil), time.Now)()

	inst := newPreviewInstanceWithProgram(t, "gemini", func() (string, error) {
		return "Claude usage limit reached. Your limit will reset at 2pm (America/New_York)", nil
	})
	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()

	select {
	case err := <-done:
		if errors.Is(err, ErrLimitReached) {
			t.Fatalf("gemini has no limit matcher and must not park, got %v", err)
		}
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected a plain timeout for a non-limit agent, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForReady never returned for a non-limit agent")
	}
}

// TestSubmittedTurnContent pins the per-agent scoping of the post-submit
// upgrade signal (#4429): each arm matches the agent's own in-turn chrome where
// the agent actually draws it, so transcript prose quoting the hint cannot
// upgrade a sent-unverified verdict to delivered.
func TestSubmittedTurnContent(t *testing.T) {
	tests := []struct {
		name    string
		agent   string
		content string
		want    bool
	}{
		{
			name:  "codex working hint below the composer",
			agent: "codex",
			// The daemon/configagent_delivery_test.go pane shape: the collapsed
			// paste sits on the "›" composer line with the interrupt hint below.
			content: "\x1b[2J\x1b[H› [Pasted Content]\r\n\r\n  esc to interrupt\r\n",
			want:    true,
		},
		{
			name:    "codex hint in transcript without a composer is not proof",
			agent:   "codex",
			content: "earlier output mentioned esc to interrupt\nplain text",
			want:    false,
		},
		{
			name:    "codex hint above the composer is transcript prose",
			agent:   "codex",
			content: "the agent wrote esc to interrupt in prose\n› ",
			want:    false,
		},
		{
			name:    "codex idle composer has no hint",
			agent:   "codex",
			content: "some output\n› ",
			want:    false,
		},
		{
			name:  "codex Ultra-tier composer scopes the hint (#5383)",
			agent: "codex",
			// The same daemon/configagent_delivery_test.go pane shape drawn by a
			// Codex in the Ultra reasoning tier: the composer glyph is "»", and
			// the anchor must find it all the same.
			content: "\x1b[2J\x1b[H» [Pasted Content]\r\n\r\n  esc to interrupt\r\n",
			want:    true,
		},
		{
			name:    "codex hint above an Ultra-tier composer is transcript prose (#5383)",
			agent:   "codex",
			content: "the agent wrote esc to interrupt in prose\n» ",
			want:    false,
		},
		{
			name:    "codex idle Ultra-tier composer has no hint (#5383)",
			agent:   "codex",
			content: "some output\n» ",
			want:    false,
		},
		{
			name:    "claude timed status row",
			agent:   "claude",
			content: claudeWorkingPane("12s"),
			want:    true,
		},
		{
			name:    "claude hint without the running timer is prose",
			agent:   "claude",
			content: claudeFrame("the agent printed press esc to interrupt in prose\n", "❯ \n", ""),
			want:    false,
		},
		{
			name:    "claude idle composer is not working",
			agent:   "claude",
			content: claudeIdlePane(),
			want:    false,
		},
		{
			name:  "devin timed thinking row, legacy wording",
			agent: "devin",
			// The pre-3000.11.x phrasing — still matched, so an older devin
			// keeps working (#6879).
			content: "⠀⡆ Thinking · 3s (esc to interrupt) · (425c · ctrl+o for details)\n",
			want:    true,
		},
		{
			name:  "devin timed thinking row, current wording (#6879)",
			agent: "devin",
			// Captured from devin 3000.11.234 mid-turn.
			content: "⡎⢱ Thinking · 3s (esc twice to interrupt) · (174c)\n",
			want:    true,
		},
		{
			name:  "devin running-tools row, #6879's captured shape",
			agent: "devin",
			// The row quoted in #6879 from a production task run.
			content: "⣄⠀ Running tools · 5m 52s (esc twice to interrupt)\n",
			want:    true,
		},
		{
			name:  "codex working row above the composer (#6879)",
			agent: "codex",
			// Codex 0.163.0's in-turn row: the hint rides a timed Working row
			// drawn ABOVE the composer, not a bare hint row below it.
			content: "› earlier prompt\n\n• Working (2s • esc to interrupt)\n\n› Ask Codex to do anything\n",
			want:    true,
		},
		{
			name:  "codex working row, long status form (#6879)",
			agent: "codex",
			// The same row carrying codex's background-terminal segment.
			content: "• Working (18s • esc to interrupt) · 1 background terminal running · /ps to view · /stop to close\n\n› Ask Codex to do anything\n",
			want:    true,
		},
		{
			name:    "devin hint without timer is prose",
			agent:   "devin",
			content: "docs say esc to interrupt\n❭ ",
			want:    false,
		},
		{
			name:    "amp working bottom rule",
			agent:   "amp",
			content: "╭──────── medium ────────╮\n│ > \n╰ ∼ Streaming ── repo (main) ─╯",
			want:    true,
		},
		{
			name:    "amp idle frame is not working",
			agent:   "amp",
			content: "╭──────── medium ────────╮\n│ > \n╰──────── /tmp/repo ─────╯",
			want:    false,
		},
		{
			name:    "opencode interrupt hint below composer",
			agent:   "opencode",
			content: "┃  Ask anything…\n╹▀▀▀▀▀▀▀▀▀▀\nesc  interrupt\n",
			want:    true,
		},
		{
			name:    "opencode hint above composer is transcript prose",
			agent:   "opencode",
			content: "esc  interrupt\n┃  Ask anything…\n╹▀▀▀▀▀▀▀▀▀▀\n",
			want:    false,
		},
		{
			name:    "no resolved agent never upgrades",
			agent:   "",
			content: "✻ Whirring… (12s · esc to interrupt)",
			want:    false,
		},
		{
			name:    "unmatched agent never upgrades",
			agent:   "aider",
			content: "esc to interrupt\n> ",
			want:    false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := submittedTurnContent(tc.content, tc.agent); got != tc.want {
				t.Errorf("submittedTurnContent(%q, %q) = %v, want %v", tc.content, tc.agent, got, tc.want)
			}
		})
	}
}

// TestSubmittedTurnVisible polls until the agent's in-turn chrome renders and
// stops claiming anything when the budget expires (#4429).
func TestSubmittedTurnVisible(t *testing.T) {
	oldBudget, oldPoll := postSubmitDeliveredBudget, postSubmitDeliveredPoll
	postSubmitDeliveredBudget = 300 * time.Millisecond
	postSubmitDeliveredPoll = time.Millisecond
	t.Cleanup(func() { postSubmitDeliveredBudget, postSubmitDeliveredPoll = oldBudget, oldPoll })

	t.Run("chrome appearing mid-window upgrades", func(t *testing.T) {
		var calls atomic.Int32
		inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
			if n := calls.Add(1); n >= 3 {
				return claudeWorkingPane(fmt.Sprintf("%ds", n)), nil
			}
			return claudeIdlePane(), nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("in-turn chrome inside the budget must upgrade the verdict")
		}
	})

	t.Run("idle pane keeps the ambiguous verdict", func(t *testing.T) {
		inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
			return claudeIdlePane(), nil
		})
		if watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("a merely readable pane must never upgrade sent-unverified")
		}
	})

	// #4528 (Codex): a timed row that never changes is text, not chrome. Claude
	// scopes its timed row to the live-composer status slot — a quote sitting
	// in the transcript above it never even becomes a row — while devin's arm
	// still cannot scope its match to a live region, so prose holding both
	// fragments matches, and this repository's own source quotes the chrome
	// verbatim. Upgrading on it would retire a mission that never landed.
	t.Run("static timed row in the transcript never upgrades", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			agent   string
			content string
		}{
			{
				name:  "prose quoting the chrome with a duration",
				agent: "claude",
				content: claudeFrame("after 12s press esc to interrupt\n",
					"❯ \n", ""),
			},
			{
				name:  "a verbatim quote of the status row",
				agent: "claude",
				content: claudeFrame("src: \"* Bloviating… (12s · ↓ 108 tokens)\"\n✻ Cogitated for 26s · done 11:09 PM\n",
					"❯ \n", ""),
			},
			{
				name:  "two quoted rows in the opening capture",
				agent: "claude",
				content: claudeFrame("* Bloviating… (12s · ↓ 108 tokens)\n* Bloviating… (30s · ↓ 108 tokens)\n✻ Cogitated for 26s · done 11:09 PM\n",
					"❯ \n", ""),
			},
			{
				name:    "devin prose with a duration",
				agent:   "devin",
				content: "the doc says 3s (esc twice to interrupt)\n❭ ",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inst := newPreviewInstanceWithProgram(t, tc.agent, func() (string, error) {
					return tc.content, nil
				})
				if watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
					t.Fatal("a row that never ticks is transcript text, not a running turn")
				}
			})
		}
	})

	// The mirror case: the same row with an advancing timer IS the agent working.
	t.Run("a ticking timer upgrades", func(t *testing.T) {
		var calls atomic.Int32
		inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
			return claudeWorkingPane(fmt.Sprintf("%ds", calls.Add(1))), nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("an advancing timer is the agent's own proof that a turn is running")
		}
	})

	// #4528 (Codex, second round): a row that is merely NEW is not a tick. A paste
	// that fails to submit pushes the view up and can scroll an old status line
	// into frame; it then stands still, and it has no earlier self in the window
	// to have ticked from. For claude the transcript is not even the slot its
	// timed row lives in, so a quote there can never become a row. Neither shape
	// may retire a mission that never landed.
	t.Run("a static row scrolled into view never upgrades", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			agent  string
			frames []string
		}{
			{
				name:  "an old status line enters after the opening capture",
				agent: "claude",
				frames: []string{
					claudeIdlePane(),
					claudeFrame("* Bloviating… (12s · ↓ 108 tokens)\n✻ Cogitated for 26s · done 11:09 PM\n",
						"❯ [Pasted text]\n", ""),
				},
			},
			{
				name:  "one quoted row scrolls out as a later one scrolls in",
				agent: "claude",
				frames: []string{
					claudeFrame("* Bloviating… (12s · ↓ 108 tokens)\nline a\n✻ Cogitated for 26s · done 11:09 PM\n",
						"❯ \n", ""),
					claudeFrame("line a\n* Bloviating… (30s · ↓ 108 tokens)\n✻ Cogitated for 26s · done 11:09 PM\n",
						"❯ [Pasted text]\n", ""),
				},
			},
			{
				name:  "two matching rows, one of them larger later",
				agent: "claude",
				frames: []string{
					claudeFrame("* Bloviating… (12s · ↓ 108 tokens)\n* Bloviating… (12s · ↓ 108 tokens)\n✻ Cogitated for 26s · done 11:09 PM\n",
						"❯ \n", ""),
					claudeFrame("* Bloviating… (12s · ↓ 108 tokens)\n* Bloviating… (13s · ↓ 108 tokens)\n✻ Cogitated for 26s · done 11:09 PM\n",
						"❯ \n", ""),
				},
			},
			{
				name:  "devin line scrolled into view",
				agent: "devin",
				frames: []string{
					"❭ ",
					"⠀⡆ Thinking · 3s (esc twice to interrupt)\n❭ [Pasted text]",
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				inst := newPreviewInstanceWithProgram(t, tc.agent, func() (string, error) {
					n := int(calls.Add(1))
					if n > len(tc.frames) {
						n = len(tc.frames)
					}
					return tc.frames[n-1], nil
				})
				if watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
					t.Fatal("a row with no earlier self that ticked is transcript text, not a running turn")
				}
			})
		}
	})

	// The same row is recognised across its own repaint: the spinner frame, the
	// token count and claude's long-form timer all change as it ticks.
	t.Run("a long-running row ticks through its repaint", func(t *testing.T) {
		var calls atomic.Int32
		spinner := []string{"✻", "✶", "✳", "✢"}
		inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
			n := int(calls.Add(1))
			return claudeFrame(
				fmt.Sprintf("%s Whirring… (1m %ds · ↑ %d.%dk tokens)\n",
					spinner[n%len(spinner)], 5+n, 1+n, n%10),
				"❯ \n", "  ⏸ manual mode on · esc to interrupt · ← 2 agents\n"), nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("a row whose timer advances is the same row, whatever else repaints on it")
		}
	})

	// A turn already in flight at the opening capture still upgrades, on its
	// next tick rather than on the first frame.
	t.Run("a turn already running upgrades on its next tick", func(t *testing.T) {
		var calls atomic.Int32
		inst := newPreviewInstanceWithProgram(t, "devin", func() (string, error) {
			n := calls.Add(1)
			if n == 1 {
				return "⠀⡆ Thinking · 3s (esc twice to interrupt)\n", nil
			}
			return "⠀⡆ Thinking · 4s (esc twice to interrupt)\n", nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("a running turn repaints its timer inside the window")
		}
	})

	// #6879: devin's current status row says "esc twice to interrupt"; the tick
	// contract is unchanged.
	t.Run("devin row ticking under the current wording upgrades", func(t *testing.T) {
		var calls atomic.Int32
		inst := newPreviewInstanceWithProgram(t, "devin", func() (string, error) {
			n := calls.Add(1)
			return fmt.Sprintf("⡎⢱ Thinking · %ds (esc twice to interrupt) · (17%dc)\n❭ \n", n+2, n), nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("the current devin status row ticking is the agent's own in-turn proof")
		}
	})

	// #6879: codex 0.163.0 draws "• Working (Ns • esc to interrupt)" ABOVE the
	// composer — a timed row, so it upgrades on its tick like devin's.
	t.Run("codex working row ticking upgrades", func(t *testing.T) {
		var calls atomic.Int32
		inst := newPreviewInstanceWithProgram(t, "codex", func() (string, error) {
			n := calls.Add(1)
			return fmt.Sprintf("• Working (%ds • esc to interrupt)\n\n› Ask Codex to do anything\n", n+1), nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("codex's Working row ticking is its in-turn chrome")
		}
	})

	// codex/amp/opencode keep presence-in-a-scoped-region as their proof: their
	// indicators carry no timer, so a change requirement would reject them.
	t.Run("a static scoped indicator still upgrades for codex", func(t *testing.T) {
		inst := newPreviewInstanceWithProgram(t, "codex", func() (string, error) {
			return "\x1b[2J\x1b[H› [Pasted Content]\r\n\r\n  esc to interrupt\r\n", nil
		})
		if !watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("codex draws its hint below the composer, where prose cannot reach")
		}
	})

	t.Run("non-agent pane never upgrades", func(t *testing.T) {
		inst := newPreviewInstanceWithProgram(t, "bash", func() (string, error) {
			return "✻ Whirring… (2s · esc to interrupt)", nil
		})
		if watchSubmittedTurn(context.Background(), instanceReadinessTarget{inst: inst}).visible {
			t.Fatal("a runtime with no resolved agent has no working signature")
		}
	})
}

// TestWaitForReadySendsPastExpiredRecordedWall is the readiness arm of #6959:
// a row parked at a usage-limit wall whose claimed reset has passed must send
// PAST its own still-visible parked banner — that sighting is residue, not a
// wall. Before the fix the wait returned the LimitReachedError at reset+grace,
// readiness re-parked the row onto the expired claim, and the retry's prompt
// replayed on every idle poll: the session never resumed.
func TestWaitForReadySendsPastExpiredRecordedWall(t *testing.T) {
	defer setWaitForReadyTimingForTest(2*time.Second, time.Millisecond)()
	defer setWaitLimitForTest(NewLimitDetector(nil), time.Now)()

	const banner = "Claude usage limit reached. Your limit will reset at 2pm (America/New_York)"
	const ready = "transcript above\n❯ "

	// Park the row on this banner's own anchor with an already-past reset —
	// the state a retry finds at reset+grace.
	sighting := NewLimitDetector(nil).Sight(banner, "claude", time.Now())
	if !sighting.Hit {
		t.Fatal("the fixture banner must hit the claude limit matcher")
	}
	anchor := session.LimitBanner{Prefix: sighting.BannerPrefix, Count: sighting.BannerCount}

	calls := 0
	inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
		calls++
		if calls == 1 {
			return banner, nil
		}
		return ready, nil
	})
	inst.SetLimitReachedAtEvidence(time.Now().Add(-time.Hour), sighting.Evidence, anchor, false)

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()
	select {
	case err := <-done:
		var limitErr *LimitReachedError
		if errors.As(err, &limitErr) {
			t.Fatalf("the row's own expired parked banner is residue, not a wall: %v", err)
		}
		if err != nil {
			t.Fatalf("the retry must proceed past the residue banner, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitForReady never proceeded past the residue banner")
	}

	// A banner the row never recorded remains a live wall: same sighting,
	// different parked anchor — the wait must park on it.
	calls = 0
	other := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
		return banner, nil
	})
	other.SetLimitReachedAtEvidence(time.Now().Add(-time.Hour), sighting.Evidence,
		session.LimitBanner{Prefix: "a different transcript entirely\n", Count: 1}, false)
	done2 := make(chan error, 1)
	go func() { done2 <- WaitForReady(context.Background(), other) }()
	select {
	case err := <-done2:
		var limitErr *LimitReachedError
		if !errors.As(err, &limitErr) {
			t.Fatalf("an unrecorded banner is still a live wall, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitForReady did not park on the unrecorded banner")
	}
}

// TestWaitForReadyResiduePaneWithoutComposerTimesOut pins the #6972 item-2
// verdict: a pane still showing the row's own expired wall — residue, so the
// wait must not park on it — but with NO composer in view is not ready, and
// the residue verdict does not manufacture readiness. The wait holds to its
// deadline and reports a timeout: the prompt is never typed into a pane
// whose composer is not visible, and the row never re-parks on the expired
// claim either.
func TestWaitForReadyResiduePaneWithoutComposerTimesOut(t *testing.T) {
	defer setWaitForReadyTimingForTest(time.Second, time.Millisecond)()
	defer setWaitLimitForTest(NewLimitDetector(nil), time.Now)()

	const banner = "Claude usage limit reached. Your limit will reset at 2pm (America/New_York)"

	sighting := NewLimitDetector(nil).Sight(banner, "claude", time.Now())
	if !sighting.Hit {
		t.Fatal("the fixture banner must hit the claude limit matcher")
	}
	anchor := session.LimitBanner{Prefix: sighting.BannerPrefix, Count: sighting.BannerCount}

	// The pane shows ONLY the residue banner — no composer glyph, nothing a
	// ready match could take: isReadyContent misses under a limit banner.
	inst := newPreviewInstanceWithProgram(t, "claude", func() (string, error) {
		return banner, nil
	})
	inst.SetLimitReachedAtEvidence(time.Now().Add(-time.Hour), sighting.Evidence, anchor, false)

	done := make(chan error, 1)
	go func() { done <- WaitForReady(context.Background(), inst) }()
	select {
	case err := <-done:
		var limitErr *LimitReachedError
		if errors.As(err, &limitErr) {
			t.Fatalf("the row's own expired banner is residue, not a wall: %v", err)
		}
		if err == nil {
			t.Fatal("a composer-less residue pane is not ready — the wait must not send past it")
		}
		// The readiness timeout is the honest answer: the wait declined the
		// park and declined to call the pane ready.
	case <-time.After(3 * time.Second):
		t.Fatal("WaitForReady hung on a residue pane with no composer")
	}
}
