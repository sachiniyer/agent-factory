package integration_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// TestSandboxHookPauseE2E is the W11 (sandbox parity #5571) proof that a
// hook-provisioned session pauses on continuous idle and resumes before the
// next operation that needs the remote.
//
// The remote is the same mock TestRemoteHookRoundTripMockRemote uses —
// launch_cmd clones repo@origin and starts a REAL `af agent-server`, recording
// its PID — so pause_cmd and resume_cmd can stand in for a provider's
// pause/resume API with ordinary signals: pause_cmd SIGSTOPs the agent-server
// (the sandbox frozen), resume_cmd SIGCONTs it and, per the resume contract,
// refuses exit 0 until the server answers HTTP again ("the host is reachable").
// Both scripts write one line per invocation to log files, which is how the
// test proves pause ran exactly once and resume ran exactly once.
//
// The daemon harness supplies the idle-pause evaluator (it lives in
// Manager.RefreshStatuses, not the session package), drives the status sweep
// at 100ms ticks, and answers `af sessions` CLI calls against the same
// instanceData rows the surfaces project. pause_after is a short "10s" window
// so the whole test fits the suite's budget.
//
// The pausing session runs as AIDER via a program_overrides entry pointing at
// a fake `aider` binary — a recognised built-in with a provable awaiting-input
// frame (a bare "> " tail), which is the positive evidence the evaluator's
// no-matcher leg requires. A second session runs the shared claude→fake-agent
// override, which resolves to no known agent: the test asserts it is never
// auto-paused, pinning "no provable idle frame ⇒ conservative-off".
//
// CI only — runs in the Sandbox end-to-end workflow; the container image
// carries curl and /proc (linux), which the resume contract and the STOP
// assertion need.
func TestSandboxHookPauseE2E(t *testing.T) {
	testguard.SkipDarwinPTYStream(t)
	if runtime.GOOS != "linux" {
		t.Skip("the fake pause_cmd uses SIGSTOP/SIGCONT and /proc state — linux only")
	}
	h := newHarness(t)

	// The next failure should name its culprit: arm the daemon's debug
	// channel (it inherits this environment) so an idle-pause window reset
	// logs the per-process CPU breakdown that kept the rate up.
	t.Setenv("AF_DEBUG_LOG", "1")

	// Same origin trick as the hook round-trip: launch_cmd clones --repo,
	// which resolves from this repo's origin remote.
	bare := filepath.Join(t.TempDir(), "repo.git")
	runExternal(t, "", "git", "clone", "--bare", h.repo, bare)
	runExternal(t, h.repo, "git", "remote", "add", "origin", bare)

	state := t.TempDir()
	launch := writeMockHookLaunch(t, filepath.Join(h.repo, "launch.sh"), h.bin, state)
	del := writeMockHookDelete(t, filepath.Join(h.repo, "delete.sh"), state)
	pause := writeMockHookPause(t, filepath.Join(h.repo, "pause.sh"), state)
	resume := writeMockHookResume(t, filepath.Join(h.repo, "resume.sh"), state)
	writeFile(t, filepath.Join(h.repo, ".agent-factory", "config.json"),
		fmt.Sprintf(`{"backend":"hook","remote_hooks":{"launch_cmd":%q,"delete_cmd":%q,"pause_cmd":%q,"resume_cmd":%q,"pause_after":"10s"}}`,
			launch, del, pause, resume), 0644)

	// The pausing session runs as AIDER — a real built-in program with a
	// provable awaiting-input frame, not a test-only evaluator bypass. The
	// override's resolved command is what runtimeProgram records and
	// DetectAgentFromCommand reads, so the fake's basename must be the agent
	// name; the pane it paints is aider's real idle shape — the version banner
	// plus a bare "> " input line at the tail, which is exactly the positive
	// evidence task.AwaitingInputContent requires of a matcherless agent.
	aiderFake := filepath.Join(h.home, "fakebin", "aider")
	writeFile(t, aiderFake, "#!/bin/sh\nprintf 'Aider v0.0.0\\n> '\nexec cat\n", 0755)
	cfgRaw, err := os.ReadFile(filepath.Join(h.home, config.ConfigFileName))
	if err != nil {
		t.Fatalf("read harness config: %v", err)
	}
	var cfg config.Config
	if err := json.Unmarshal(cfgRaw, &cfg); err != nil {
		t.Fatalf("parse harness config: %v", err)
	}
	cfg.ProgramOverrides[tmux.ProgramAider] = aiderFake
	cfgOut, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	writeFile(t, filepath.Join(h.home, config.ConfigFileName), string(cfgOut), 0644)

	h.startDaemon()

	created := h.createSessionWithProgram("pauseme", tmux.ProgramAider)
	title, slug := created.Title, session.Slugify(created.Title)
	if title == "" || !mockHookServerAlive(state, slug) {
		t.Fatalf("hook session did not provision an agent-server: %+v", created)
	}
	t.Logf("STEP 1: hook session %q up — launch_cmd provisioned an af agent-server", title)

	// The contrast case: a session whose program resolves to no known agent
	// (claude → fake-agent.sh, so ResolvedAgent is "") has no provable idle
	// evidence at all — the evaluator must NEVER auto-pause it, however quiet
	// and uncontacted it stays. Absence of evidence is not evidence.
	custom := h.createSessionWithProgram("pauseme-custom", tmux.ProgramClaude)
	customTitle := custom.Title
	if customTitle == "" {
		t.Fatalf("custom hook session did not provision: %+v", custom)
	}

	// --- idle window elapses → the daemon pauses the session -----------------
	// Every leg holds: the fake aider sits at its "> " prompt (the awaiting-
	// input frame isReadyContent and the evaluator's no-matcher leg both
	// prove), no client is attached, no op has targeted the session since
	// create, and the remote's process tree is a parked `cat` — measurable
	// and quiet.
	waitUntil(t, 90*time.Second, "session reports paused in sessions list", func() bool {
		for _, item := range h.listSessions() {
			if item.Title == title && item.Paused != nil && item.Paused.Since != "" {
				return true
			}
		}
		return false
	}, func() { t.Log(h.daemonLogTail()) })
	t.Log("STEP 2: sessions list reports paused after the 10s idle window")

	// The aider session is already paused — the evaluator is running and
	// verdicts land — so holding the custom session unpaused across another
	// full pause_after window proves the conservative-off rule, not merely a
	// slow evaluator.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, item := range h.listSessions() {
			if item.Title == customTitle && item.Paused != nil {
				t.Fatalf("custom-program session %q was auto-paused — no provable idle frame exists for it", customTitle)
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Log("STEP 2b: custom-program session never auto-paused across the window")

	pid := mockHookServerPID(t, state, slug)
	waitUntil(t, 10*time.Second, "pause_cmd stopped the agent-server", func() bool {
		return procStopped(pid)
	})
	if got := countFileLines(t, filepath.Join(state, slug, "pause-ran.log")); got != 1 {
		t.Fatalf("pause_cmd ran %d times, want exactly 1", got)
	}
	t.Log("STEP 3: pause_cmd ran exactly once — the agent-server is SIGSTOP'd")

	// --- send-prompt resumes the sandbox, then delivers ----------------------
	// The op gate must run resume_cmd before the remote call, exactly once even
	// though list/preview checks poll around it.
	h.run("sessions", "send-prompt", title, "post-pause-ping")
	waitUntil(t, 30*time.Second, "preview echoes the prompt after resume", func() bool {
		return strings.Contains(h.preview(title), "post-pause-ping")
	}, func() { t.Log(h.daemonLogTail()) })
	if got := countFileLines(t, filepath.Join(state, slug, "resume-ran.log")); got != 1 {
		t.Fatalf("resume_cmd ran %d times, want exactly 1", got)
	}
	t.Log("STEP 4: send-prompt ran resume_cmd once; the prompt reached the resumed remote")

	// --- the session is fully working again ----------------------------------
	waitUntil(t, 10*time.Second, "paused flag clears after resume", func() bool {
		for _, item := range h.listSessions() {
			if item.Title == title {
				return item.Paused == nil
			}
		}
		return false
	})
	if procStopped(pid) {
		t.Fatal("agent-server still stopped after resume_cmd")
	}

	// A second op rides the already-awake remote — no second resume.
	h.run("sessions", "send-prompt", title, "still-awake-ping")
	waitUntil(t, 15*time.Second, "preview echoes a second prompt on the awake remote", func() bool {
		return strings.Contains(h.preview(title), "still-awake-ping")
	})
	if got := countFileLines(t, filepath.Join(state, slug, "resume-ran.log")); got != 1 {
		t.Fatalf("resume_cmd ran %d times after the session was awake, want still 1", got)
	}
	t.Log("STEP 5: second op reused the resumed remote — no duplicate resume_cmd")

	// --- teardown: kill reaps through delete_cmd -----------------------------
	h.run("sessions", "kill", title)
	waitUntil(t, 30*time.Second, "delete_cmd reaps the agent-server after kill", func() bool {
		return !mockHookServerAlive(state, slug)
	})
	t.Log("STEP 6: delete_cmd reaped the agent-server — pause/resume round-trip complete")
}

// writeMockHookPause writes a pause_cmd that freezes the agent-server the
// launch_cmd started — the SIGSTOP stand-in for a provider pause API — and
// records the invocation for the test's run-count assertions.
func writeMockHookPause(t *testing.T, path, state string) string {
	t.Helper()
	body := fmt.Sprintf(`
STATE=%q
NAME=""
while [ $# -gt 0 ]; do
  case "$1" in
    --name) NAME="$2"; shift 2;;
    *) shift;;
  esac
done
[ -n "$NAME" ] || { echo "pause: --name required" >&2; exit 64; }
PID="$(cat "$STATE/$NAME/pid")"
kill -STOP "$PID"
echo "$(date +%%s) stopped $PID" >> "$STATE/$NAME/pause-ran.log"
`, state)
	return writeScript(t, path, body)
}

// writeMockHookResume writes a resume_cmd honouring the contract — SIGCONT the
// agent-server, then refuse exit 0 until its HTTP port answers ("the host is
// reachable again"), so a cold-provider resume is modelled honestly rather
// than reported done the instant the signal lands.
func writeMockHookResume(t *testing.T, path, state string) string {
	t.Helper()
	body := fmt.Sprintf(`
STATE=%q
NAME=""
while [ $# -gt 0 ]; do
  case "$1" in
    --name) NAME="$2"; shift 2;;
    *) shift;;
  esac
done
[ -n "$NAME" ] || { echo "resume: --name required" >&2; exit 64; }
DIR="$STATE/$NAME"
PID="$(cat "$DIR/pid")"
kill -CONT "$PID"
ADDR=$(sed -n 's/.*"addr":"\([^"]*\)".*/\1/p' "$DIR/banner.json")
i=0
while [ $i -lt 300 ]; do
  curl -s --max-time 2 -o /dev/null "http://$ADDR/" && break
  i=$((i + 1)); sleep 0.1
done
[ $i -lt 300 ] || { echo "resume: agent-server did not answer after SIGCONT" >&2; exit 1; }
echo "$(date +%%s) resumed $PID" >> "$DIR/resume-ran.log"
`, state)
	return writeScript(t, path, body)
}

// mockHookServerPID reads the pidfile the mock launch_cmd wrote.
func mockHookServerPID(t *testing.T, state, slug string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, slug, "pid"))
	if err != nil {
		t.Fatalf("read agent-server pidfile: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("parse agent-server pid %q: %v", string(raw), err)
	}
	return pid
}

// procStopped reports whether pid is in stopped (T) state, read from
// /proc/<pid>/stat's state field — the field after comm, which is
// parenthesised and may itself contain spaces.
func procStopped(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(raw)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && i+2 < len(s) {
		return s[i+2] == 'T'
	}
	return false
}
