package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session"
)

// moveE2EAgentScript is the stand-in claude for the move round trip. It does
// the three things of a real claude a move depends on:
//
//   - it files its conversation where claude does —
//     <store>/projects/<cwd with every non-alphanumeric as ->/<id>.jsonl, one
//     record per launch naming the directory, appended — for the id af gives it
//     (--session-id for a new conversation, --resume to go on with one);
//   - it logs every launch's directory and arguments to
//     $HOME/af-move-e2e-agent.log, and its pid to $HOME/af-move-e2e-agent.pids
//     (exec keeps it), so the test can tell which conversation each launch
//     resumed and whether an agent still runs; and a line for each turn it
//     finishes to $HOME/af-move-e2e-turns.log, so the test can wait out the
//     turn a move's brief starts;
//   - it answers a submitted prompt the way claude does, which is what af takes
//     as proof the prompt was submitted: its composer between two rules, and
//     above it a status row whose timer ticks while the turn runs. A stub that
//     only echoes (exec cat) shows a prompt that never leaves the composer, so
//     af rightly keeps a handoff's mission owed (#8785).
const moveE2EAgentScript = `#!/bin/bash
id=""; prev=""
for a in "$@"; do
  case "$prev" in --session-id|--resume|-r) id="$a";; esac
  prev="$a"
done
dir=$(pwd -P)
printf '%s\t%s\n' "$dir" "$*" >> "$HOME/af-move-e2e-agent.log"
echo $$ >> "$HOME/af-move-e2e-agent.pids"
if [ -n "$id" ]; then
  store="${CLAUDE_CONFIG_DIR:-$HOME/.claude}/projects/$(printf '%s' "$dir" | sed 's/[^A-Za-z0-9]/-/g')"
  mkdir -p "$store"
  printf '{"type":"system","sessionId":"%s","cwd":"%s","note":"launch"}\n' "$id" "$dir" >> "$store/$id.jsonl"
fi
rule='────────────────────────────────────────'
frame() { printf '\n%s\n%s\n❯ \n%s\n' "$1" "$rule" "$rule"; }
frame ''
while IFS= read -r line; do
  # A pasted prompt arrives as a burst of lines and ends with its Enter: take
  # the burst whole, then run one turn.
  while IFS= read -r -t 0.2 more; do :; done
  for s in 1 2 3 4 5 6; do frame "✻ Working… (${s}s)"; sleep 1; done
  frame "✻ Worked for 6s"
  printf '%s\n' "$dir" >> "$HOME/af-move-e2e-turns.log"
done
`

var moveE2ESessionIDRe = regexp.MustCompile(`--session-id ([0-9a-f-]{36})`)

// TestSandboxMoveE2E moves a session from a local worktree to a provision_cmd
// hook sandbox and back (#8656), through a real daemon, the real CLI and a real
// agent-server on a containerized host — the round trip 5b (#8785) enables,
// which is the one that deletes a sandbox:
//
//  1. a local session with a commit, an uncommitted change, an untracked file
//     and a recorded conversation moves to hook, and all of it is there;
//  2. in the sandbox: another commit, another change, a longer conversation
//     and an ignored file; the harness's origin, a path on the host, refuses
//     until it is repointed at a network URL; a second worktree with a commit
//     refuses the dry run and the move, and is still there afterwards;
//  3. --dry-run lists the ignored file and changes nothing; the move refuses
//     because of it;
//  4. --discard-ignored moves it back: work and conversation are here, the
//     local agent resumed that conversation, no agent is left in the sandbox,
//     and delete_cmd ran once, after the commit, with no retry pending;
//  5. a delete_cmd that fails leaves the session local and no agent in the
//     sandbox, and the daemon retries the teardown.
//
// CI only (.github/workflows/sandbox-e2e.yml); SKIPS cleanly without docker.
func TestSandboxMoveE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("real-backend E2E; skipped under -short — see #2052")
	}
	requireDocker(t)
	requireTool(t, "ssh-agent")
	requireTool(t, "ssh-add")
	requireTool(t, "tmux")
	testguard.IsolateTmux(t)

	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)
	afBin := buildStaticBinary(t)
	// The local claude store and the agent log live under HOME; set only now,
	// so the build above keeps the runner's Go caches. ssh reads its own
	// configuration through getpwuid, not $HOME.
	localHome := t.TempDir()
	t.Setenv("HOME", localHome)

	// The stub agent sits at the same absolute path here and on the host (a
	// bind mount), and as the host's bare claude too, so the command af
	// launches resolves to it on either side.
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "claude")
	writeFile(t, stub, moveE2EAgentScript, 0755)

	repo := setupGitRepo(t)
	stateDir := t.TempDir()
	recordPath := filepath.Join(stateDir, "record.json")
	deletesLog := filepath.Join(stateDir, "deletes.log")
	failOnce := filepath.Join(stateDir, "fail-next-delete")
	hooksDir := filepath.Join(repo, ".agent-factory", "hooks")
	writeScript(t, filepath.Join(hooksDir, "provision.sh"), fmt.Sprintf("cat %q", recordPath))
	// delete_cmd records each call with a copy of the rows persisted at that
	// moment, so the test reads the session's own move phase from it and can
	// tell it ran after the commit; it fails once when armed.
	writeScript(t, filepath.Join(hooksDir, "delete.sh"), fmt.Sprintf(`NAME=""
while [ $# -gt 0 ]; do
  case "$1" in
    --name) NAME="$2"; shift 2;;
    *) shift;;
  esac
done
[ -n "$NAME" ] || { echo "delete: --name required" >&2; exit 64; }
rows=%q/rows-$(date +%%s%%N).json
find %q -name instances.json -exec cat {} + > "$rows" 2>/dev/null
if [ -f %q ]; then
  rm -f %q
  printf '%%s %%s failed\n' "$NAME" "$rows" >> %q
  echo "delete: failing as armed" >&2
  exit 1
fi
printf '%%s %%s\n' "$NAME" "$rows" >> %q
printf '{"deleted":true}\n'`, stateDir, home, failOnce, failOnce, deletesLog, deletesLog))
	writeFile(t, filepath.Join(repo, ".agent-factory", "config.json"), fmt.Sprintf(
		`{"remote_hooks":{"provision_cmd":%q,"delete_cmd":%q}}`,
		filepath.Join(hooksDir, "provision.sh"), filepath.Join(hooksDir, "delete.sh")), 0644)
	writeFile(t, filepath.Join(repo, ".gitignore"), ".env\n", 0644)
	runExternal(t, repo, "git", "add", "-A")
	runExternal(t, repo, "git", "commit", "-m", "hook contract and .gitignore")

	host := startSandboxHostWith(t, repo, sandboxImageExtra{
		tag:        "af-sandbox-move-e2e:test",
		files:      map[string]string{"claude-move": stub},
		dockerfile: "COPY claude-move /usr/local/bin/claude\nRUN chmod +x /usr/local/bin/claude\n",
		runArgs:    []string{"-v", stubDir + ":" + stubDir + ":ro"},
	})
	writeFile(t, recordPath, fmt.Sprintf(`{"host":"127.0.0.1","port":%s,"user":"root","host_key":%q}`,
		host.port, pinnedHostKey(t, host))+"\n", 0600)
	useSSHAgentFor(t, host)
	writeFile(t, filepath.Join(home, config.ConfigFileName),
		fmt.Sprintf(`{"auto_update": false, "program_overrides": {"claude": %q}}`, stub), 0644)

	h := &harness{t: t, bin: afBin, home: home, repo: repo}
	t.Cleanup(func() { stopDaemons(t, afBin, home) })
	h.startDaemon()
	repoID := config.RepoIDForPath(repo)
	mv := &moveE2E{t: t, h: h, host: host, repoID: repoID, localHome: localHome, deletesLog: deletesLog}

	// --- 1. local → hook ----------------------------------------------------
	const title = "sbx-move-e2e"
	local := mv.createLocal(title)
	wt := local.Worktree.WorktreePath
	writeFile(t, filepath.Join(wt, "local-commit.txt"), "committed locally\n", 0644)
	runExternal(t, wt, "git", "add", "local-commit.txt")
	runExternal(t, wt, "git", "commit", "-m", "local commit")
	writeFile(t, filepath.Join(wt, "README.md"), "changed locally, not committed\n", 0644)
	writeFile(t, filepath.Join(wt, "local-untracked.txt"), "untracked locally\n", 0644)
	conv := mv.localConversationID()
	mv.appendLocalTranscript(conv, `{"type":"user","message":"local turn"}`)

	turns := mv.sandboxTurns()
	toHook := mv.handoff(title, "--backend", "hook")
	sbx, _ := toHook["workspace"].(string)
	if toHook["to_backend"] != "hook" || sbx == "" || !carried(toHook) {
		t.Fatalf("move to hook = %v, want to_backend hook, a workspace and a carried conversation", toHook)
	}
	git := "git -c safe.directory='*' -C " + shQuote(sbx) + " "
	if got := host.execOK(t, git+"log -1 --format=%s"); got != "local commit" {
		t.Fatalf("the sandbox's branch tip is %q, want the local commit", got)
	}
	if got := host.execOK(t, "cat "+shQuote(sbx+"/README.md")); got != "changed locally, not committed" {
		t.Fatalf("the sandbox lost the uncommitted change: %q", got)
	}
	if got := host.execOK(t, "cat "+shQuote(sbx+"/local-untracked.txt")); got != "untracked locally" {
		t.Fatalf("the sandbox lost the untracked file: %q", got)
	}
	sbxTranscript := host.execOK(t, "find /root/.claude/projects -name "+conv+".jsonl")
	if !strings.Contains(host.execOK(t, "cat "+shQuote(sbxTranscript)), "local turn") {
		t.Fatal("the sandbox's copy of the conversation lacks the local turn")
	}
	if log := host.execOK(t, "cat /root/af-move-e2e-agent.log"); !strings.Contains(log, "--resume "+conv) {
		t.Fatalf("the sandbox's agent did not resume conversation %s:\n%s", conv, log)
	}
	if row := mv.row(title); row.BackendType != "remote" || row.Move != nil {
		t.Fatalf("after the move to hook the row is %s with move %+v", row.BackendType, row.Move)
	}
	mv.waitBriefDone(title, turns)

	// --- 2. work in the sandbox ---------------------------------------------
	gitID := "git -c safe.directory='*' -c user.name=e2e -c user.email=e2e@example.com -C " + shQuote(sbx) + " "
	host.execOK(t, "echo committed in the sandbox > "+shQuote(sbx+"/sandbox-commit.txt")+" && "+
		gitID+"add sandbox-commit.txt && "+gitID+"commit -q -m 'sandbox commit'")
	host.execOK(t, "echo changed in the sandbox >> "+shQuote(sbx+"/local-commit.txt"))
	host.execOK(t, "echo SECRET=1 > "+shQuote(sbx+"/.env"))
	host.execOK(t, "printf '%s\\n' '{\"type\":\"user\",\"message\":\"sandbox turn\"}' >> "+shQuote(sbxTranscript))
	mv.waitIdle(title)

	// The harness's origin is a path on the host (file:///repo.git): what is
	// pushed there is deleted with the sandbox, so its presence refuses. A
	// network origin is what a real sandbox clones from.
	dry := mv.handoff(title, "--backend", "local", "--dry-run")
	if dry["movable"] != false || !strings.Contains(fmt.Sprint(dry["refusals"]), "remote origin (file:///repo.git) is not outside the sandbox") {
		t.Fatalf("dry run with a local origin = %v, want not movable, naming the remote", dry)
	}
	mv.assertUnmoved(title)
	networkOrigin(t, host, sbx)

	// A second worktree with a commit: the move back would delete it, so the
	// dry run and the move refuse, and it is still there afterwards.
	const extra = "/root/move-e2e-extra"
	host.execOK(t, gitID+"worktree add -q -b experiment "+extra+" && "+
		"git -c safe.directory='*' -c user.name=e2e -c user.email=e2e@example.com -C "+extra+" commit -q --allow-empty -m experiment")
	dry = mv.handoff(title, "--backend", "local", "--dry-run")
	if dry["movable"] != false || !strings.Contains(fmt.Sprint(dry["refusals"]), extra) {
		t.Fatalf("dry run with a second worktree = %v, want not movable, naming %s", dry, extra)
	}
	if out, err := mv.handoffErr(title, "--backend", "local", "--discard-ignored"); err == nil || !strings.Contains(out, extra) {
		t.Fatalf("the move back with a second worktree: err=%v out=%s, want a refusal naming %s", err, out, extra)
	}
	if got := host.execOK(t, "git -c safe.directory='*' -C "+extra+" log -1 --format=%s"); got != "experiment" {
		t.Fatalf("the second worktree did not survive the refusals: %q", got)
	}
	mv.assertUnmoved(title)
	host.execOK(t, gitID+"worktree remove --force "+extra+" && "+gitID+"branch -D experiment")

	// --- 3. the ignored file: listed, and refused ---------------------------
	dry = mv.handoff(title, "--backend", "local", "--dry-run")
	if refusals, _ := dry["refusals"].([]any); dry["movable"] != false || fmt.Sprint(dry["ignored"]) != "[.env]" || len(refusals) != 0 {
		t.Fatalf("dry run = %v, want not movable, ignored [.env], no refusals", dry)
	}
	if out, err := mv.handoffErr(title, "--backend", "local"); err == nil || !strings.Contains(out, ".env") {
		t.Fatalf("the move back without --discard-ignored: err=%v out=%s, want a refusal naming .env", err, out)
	}
	mv.assertUnmoved(title)

	// --- 4. back to local, discarding it -------------------------------------
	back := mv.handoff(title, "--backend", "local", "--discard-ignored")
	home2, _ := back["workspace"].(string)
	if back["to_backend"] != "local" || home2 == "" || !carried(back) || fmt.Sprint(back["ignored_deleted"]) != "[.env]" {
		t.Fatalf("move back = %v, want to_backend local, a workspace, a carried conversation and ignored_deleted [.env]", back)
	}
	if got := runExternal(t, home2, "git", "log", "--format=%s", "-2"); got != "sandbox commit\nlocal commit\n" {
		t.Fatalf("the local branch holds %q, want the sandbox's commit on the local one", got)
	}
	for file, want := range map[string]string{
		"local-commit.txt":    "committed locally\nchanged in the sandbox\n",
		"README.md":           "changed locally, not committed\n",
		"local-untracked.txt": "untracked locally\n",
	} {
		if got, err := os.ReadFile(filepath.Join(home2, file)); err != nil || string(got) != want {
			t.Fatalf("%s here is %q (%v), want %q", file, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(home2, ".env")); !os.IsNotExist(err) {
		t.Fatalf("the discarded ignored file came back: %v", err)
	}
	if tr := mv.localTranscript(home2, conv); !strings.Contains(tr, "local turn") || !strings.Contains(tr, "sandbox turn") {
		t.Fatalf("the conversation here lacks the sandbox's turns:\n%s", tr)
	}
	if last := mv.lastLocalLaunch(); !strings.HasPrefix(last, home2+"\t") || !strings.Contains(last, "--resume "+conv) {
		t.Fatalf("the local agent's launch is %q, want it in %s resuming %s", last, home2, conv)
	}
	mv.assertNoSandboxAgent()
	// The record is cleared: the daemon's teardown retry (RecoverMoves) only
	// visits rows that carry one, so none is pending.
	row := mv.row(title)
	if row.BackendType == "remote" || row.Move != nil {
		t.Fatalf("after the move back the row is %q with move %+v", row.BackendType, row.Move)
	}
	mv.assertDeletedOnceAfterCommit(title)

	// --- 5. a delete_cmd that fails ------------------------------------------
	const second = "sbx-back-e2e"
	mv.createLocal(second)
	mv.localConversationIDFor(mv.row(second).Worktree.WorktreePath)
	turns = mv.sandboxTurns()
	toHook2 := mv.handoff(second, "--backend", "hook")
	sbx2, _ := toHook2["workspace"].(string)
	if toHook2["to_backend"] != "hook" || sbx2 == "" {
		t.Fatalf("second move to hook = %v", toHook2)
	}
	mv.waitBriefDone(second, turns)
	networkOrigin(t, host, sbx2)
	writeFile(t, failOnce, "armed\n", 0644)
	failed := mv.handoff(second, "--backend", "local")
	if w := fmt.Sprint(failed["warning"]); failed["to_backend"] != "local" || !strings.Contains(w, "tearing the sandbox down failed") || !strings.Contains(w, "retries it in the background") {
		t.Fatalf("move back with a failing delete_cmd = %v, want moved to local with the teardown's warning", failed)
	}
	if row := mv.row(second); row.BackendType == "remote" {
		t.Fatalf("a failed teardown moved the session back to the sandbox: %+v", row)
	}
	mv.assertNoSandboxAgent()
	waitFor(t, "the daemon to retry the sandbox's teardown", 2*time.Minute, func() bool {
		d := mv.deletes(second)
		return len(d) == 2 && strings.HasSuffix(d[0], " failed") && !strings.HasSuffix(d[1], " failed")
	})
	// A move back records its phases under names of its own (Phase.Back), so
	// that an older af holds the record rather than act on it as a move out.
	if p := mv.deletePhase(second, mv.deletes(second)[1]); p != string(move.PhaseCommitted.Back()) {
		t.Fatalf("the retried delete_cmd ran with %s's move at phase %q, want %q", second, p, move.PhaseCommitted.Back())
	}
	waitFor(t, "the move record to clear once the sandbox is gone", 30*time.Second, func() bool {
		r := mv.row(second)
		return r.Move == nil && r.BackendType != "remote"
	})
	// A full retry cadence has passed since step 4: the first session's
	// sandbox was still deleted exactly once.
	mv.assertDeletedOnceAfterCommit(title)
	t.Logf("moved to hook and back twice; a failed delete_cmd was retried; refusals left the sandbox untouched")
}

// moveE2E is the round trip's view of the daemon, the host and the local side.
type moveE2E struct {
	t          *testing.T
	h          *harness
	host       *sandboxHost
	repoID     string
	localHome  string
	deletesLog string
}

func (m *moveE2E) row(title string) session.InstanceData {
	m.t.Helper()
	var resp daemon.SnapshotResponse
	if err := m.h.tryHTTPPost("/v1/Snapshot", daemon.SnapshotRequest{}, &resp); err != nil {
		m.t.Fatalf("Snapshot: %v", err)
	}
	for _, in := range resp.Instances {
		if in.Title == title {
			return in
		}
	}
	m.t.Fatalf("session %q is not in the daemon's snapshot", title)
	return session.InstanceData{}
}

func (m *moveE2E) createLocal(title string) session.InstanceData {
	m.t.Helper()
	var created daemon.CreateSessionResponse
	if err := m.h.tryHTTPPost("/v1/CreateSession", daemon.CreateSessionRequest{Title: title, RepoPath: m.h.repo, Program: "claude"}, &created); err != nil {
		m.t.Fatalf("CreateSession: %v", err)
	}
	row := m.row(title)
	if row.BackendType == "remote" || row.Worktree.WorktreePath == "" {
		m.t.Fatalf("session %q was not created locally: backend %q, worktree %q", title, row.BackendType, row.Worktree.WorktreePath)
	}
	m.waitIdle(title)
	return row
}

// waitIdle waits for the agent to read as idle: a move refuses a working one.
func (m *moveE2E) waitIdle(title string) {
	m.t.Helper()
	waitFor(m.t, "session "+title+" to be idle", 60*time.Second, func() bool {
		return m.row(title).Liveness == session.LiveReady
	})
}

func (m *moveE2E) agentLog() string {
	raw, _ := os.ReadFile(filepath.Join(m.localHome, "af-move-e2e-agent.log"))
	return string(raw)
}

// localConversationID is the conversation the first local launch was given.
func (m *moveE2E) localConversationID() string { return m.localConversationIDFor("") }

// localConversationIDFor is the conversation the newest local launch in dir
// (any, when empty) started.
func (m *moveE2E) localConversationIDFor(dir string) string {
	m.t.Helper()
	id := ""
	waitFor(m.t, "the local agent to start a conversation", 30*time.Second, func() bool {
		for _, line := range strings.Split(m.agentLog(), "\n") {
			if dir != "" && !strings.HasPrefix(line, dir+"\t") {
				continue
			}
			if match := moveE2ESessionIDRe.FindStringSubmatch(line); match != nil {
				id = match[1]
			}
		}
		return id != ""
	})
	return id
}

func (m *moveE2E) lastLocalLaunch() string {
	lines := strings.Split(strings.TrimSpace(m.agentLog()), "\n")
	return lines[len(lines)-1]
}

func (m *moveE2E) localTranscriptPath(dir, id string) string {
	project := regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(dir, "-")
	return filepath.Join(m.localHome, ".claude", "projects", project, id+".jsonl")
}

func (m *moveE2E) appendLocalTranscript(id, record string) {
	m.t.Helper()
	matches, _ := filepath.Glob(filepath.Join(m.localHome, ".claude", "projects", "*", id+".jsonl"))
	if len(matches) != 1 {
		m.t.Fatalf("want one local transcript for %s, found %q", id, matches)
	}
	f, err := os.OpenFile(matches[0], os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		m.t.Fatalf("open the local transcript: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(record + "\n"); err != nil {
		m.t.Fatalf("append to the local transcript: %v", err)
	}
}

func (m *moveE2E) localTranscript(dir, id string) string {
	raw, err := os.ReadFile(m.localTranscriptPath(dir, id))
	if err != nil {
		m.t.Fatalf("the conversation is not in the local store for %s: %v", dir, err)
	}
	return string(raw)
}

// deletes is delete_cmd's log for one session's sandbox.
func (m *moveE2E) deletes(title string) []string {
	raw, _ := os.ReadFile(m.deletesLog)
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if name, _, _ := strings.Cut(line, " "); strings.Contains(name, title) {
			out = append(out, line)
		}
	}
	return out
}

// sandboxTurns counts the turns the sandbox's agents have finished.
func (m *moveE2E) sandboxTurns() int {
	m.t.Helper()
	n, err := strconv.Atoi(m.host.exec(m.t, "cat /root/af-move-e2e-turns.log 2>/dev/null | wc -l"))
	if err != nil {
		m.t.Fatalf("counting the sandbox agents' finished turns: %v", err)
	}
	return n
}

// waitBriefDone waits out the brief a move to hook delivers to the sandbox's
// agent, given the finished turns counted before the move, in order:
// confirmed delivered (until then the session owes it, and every later move
// refuses on that); the turn it starts finished; and only then the row idle,
// since a row can read idle from a capture taken before the brief landed, and
// a move refuses a working agent.
func (m *moveE2E) waitBriefDone(title string, turnsBefore int) {
	m.t.Helper()
	waitFor(m.t, "the move's brief to be confirmed delivered", 30*time.Second, func() bool {
		return m.row(title).PendingHandoffMission == ""
	})
	waitFor(m.t, "the sandbox's agent to finish the brief's turn", 60*time.Second, func() bool {
		return m.sandboxTurns() > turnsBefore
	})
	m.waitIdle(title)
}

// deletePhase is the move phase title's own row had when delete_cmd logged
// line: the rows it copied, decoded, and the one with that title found.
func (m *moveE2E) deletePhase(title, line string) string {
	m.t.Helper()
	fields := strings.Fields(line)
	if len(fields) < 2 {
		m.t.Fatalf("delete_cmd's log line %q has no rows file", line)
	}
	raw, err := os.ReadFile(fields[1])
	if err != nil {
		m.t.Fatalf("reading the rows delete_cmd copied: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		var doc any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if p, ok := findRowPhase(doc, title); ok {
			return p
		}
	}
	m.t.Fatalf("no row titled %s in the rows delete_cmd copied (%s)", title, fields[1])
	return ""
}

// findRowPhase finds, anywhere in a decoded instances file, the row titled
// title and returns its move phase ("" for a row with no move).
func findRowPhase(v any, title string) (string, bool) {
	switch x := v.(type) {
	case map[string]any:
		if x["title"] == title {
			mv, _ := x["move"].(map[string]any)
			p, _ := mv["phase"].(string)
			return p, true
		}
		for _, c := range x {
			if p, ok := findRowPhase(c, title); ok {
				return p, true
			}
		}
	case []any:
		for _, c := range x {
			if p, ok := findRowPhase(c, title); ok {
				return p, true
			}
		}
	}
	return "", false
}

// assertDeletedOnceAfterCommit checks delete_cmd ran exactly once for title's
// sandbox, with its own row's move back committed: "back-committed", the name
// an older af holds rather than acts on (Phase.Back).
func (m *moveE2E) assertDeletedOnceAfterCommit(title string) {
	m.t.Helper()
	d := m.deletes(title)
	if len(d) != 1 || strings.HasSuffix(d[0], " failed") {
		m.t.Fatalf("delete_cmd calls for %s = %q, want exactly one", title, d)
	}
	if p := m.deletePhase(title, d[0]); p != string(move.PhaseCommitted.Back()) {
		m.t.Fatalf("delete_cmd ran with %s's move at phase %q, want %q", title, p, move.PhaseCommitted.Back())
	}
}

// assertNoSandboxAgent checks no agent the sandbox ever launched still runs:
// once the local agent runs, the sandbox's must have stopped.
func (m *moveE2E) assertNoSandboxAgent() {
	m.t.Helper()
	waitFor(m.t, "the sandbox's agent to have stopped", 15*time.Second, func() bool {
		return m.sandboxAgentsAlive() == ""
	})
}

// sandboxAgentsAlive lists the recorded sandbox agent pids still running.
func (m *moveE2E) sandboxAgentsAlive() string {
	return strings.TrimSpace(m.host.exec(m.t, `for p in $(cat /root/af-move-e2e-agent.pids 2>/dev/null); do kill -0 "$p" 2>/dev/null && echo "$p"; done; true`))
}

// networkOrigin repoints a sandbox clone's origin, a path on the host in this
// harness, at a network URL nothing fetches from, as a real sandbox's is.
func networkOrigin(t *testing.T, host *sandboxHost, checkout string) {
	t.Helper()
	host.execOK(t, "git -c safe.directory='*' -C "+shQuote(checkout)+" remote set-url origin https://git.example.invalid/repo.git")
}

// assertUnmoved checks a refused move changed nothing: the row still in the
// sandbox, its agent-server running, and its sandbox never deleted.
func (m *moveE2E) assertUnmoved(title string) {
	m.t.Helper()
	if row := m.row(title); row.BackendType != "remote" || row.Move != nil {
		m.t.Fatalf("a refused move changed the row: backend %q, move %+v", row.BackendType, row.Move)
	}
	if sshdAgentServerProcs(m.t, m.host.container) == 0 {
		m.t.Fatal("a refused move stopped the sandbox's agent-server")
	}
	// The positive control for assertNoSandboxAgent: the stub writes its pid
	// where that check reads, and the sandbox's agent is alive now.
	if alive := m.sandboxAgentsAlive(); alive == "" {
		m.t.Fatalf("a refused move left no live agent in the sandbox (pids recorded: %q)",
			m.host.exec(m.t, "cat /root/af-move-e2e-agent.pids 2>&1"))
	}
	if d := m.deletes(title); len(d) != 0 {
		m.t.Fatalf("a refused move ran delete_cmd: %q", d)
	}
}

// handoff runs `af sessions handoff <title> args...` and decodes its JSON.
func (m *moveE2E) handoff(title string, args ...string) map[string]any {
	m.t.Helper()
	out, err := m.handoffErr(title, args...)
	if err != nil {
		m.t.Fatalf("af sessions handoff %s %s: %v\n%s", title, strings.Join(args, " "), err, out)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(out), &data); err != nil {
		m.t.Fatalf("decode handoff output: %v\n%s", err, out)
	}
	return data
}

// handoffErr runs the CLI with a move's budget: a move takes minutes.
func (m *moveE2E) handoffErr(title string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.h.bin, append([]string{"sessions", "--repo", m.h.repo, "handoff", title}, args...)...)
	cmd.Dir = m.h.repo
	cmd.Env = append(os.Environ(), "AGENT_FACTORY_HOME="+m.h.home, "TERM=xterm")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

func carried(out map[string]any) bool {
	conv, _ := out["conversation"].(map[string]any)
	return conv["carried"] == true
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// pinnedHostKey is the host key the fixture pinned into known_hosts, as a host
// record names it ("TYPE KEY").
func pinnedHostKey(t *testing.T, host *sandboxHost) string {
	t.Helper()
	raw, err := os.ReadFile(host.known)
	if err != nil {
		t.Fatalf("read pinned known_hosts: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if fields := strings.Fields(line); len(fields) == 3 && strings.HasPrefix(fields[1], "ssh-") {
			return fields[1] + " " + fields[2]
		}
	}
	t.Fatalf("no host key line in %s", host.known)
	return ""
}

// useSSHAgentFor hands the host's client key to the daemon's ssh children
// through an ssh-agent, as the seed e2e does: the hook transport reads the
// operator's ssh setup and has no key flag.
func useSSHAgentFor(t *testing.T, host *sandboxHost) {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "agent.sock")
	out := runExternal(t, "", "ssh-agent", "-s", "-a", sock)
	if m := sshAgentPIDRe.FindStringSubmatch(out); m != nil {
		t.Cleanup(func() { _ = exec.Command("kill", m[1]).Run() })
	}
	add := exec.Command("ssh-add", host.privKey)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+sock)
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("ssh-add: %v\n%s", err, out)
	}
	t.Setenv("SSH_AUTH_SOCK", sock)
}
