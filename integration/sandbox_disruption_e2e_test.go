package integration_test

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// agentServerScanScript lists the sandbox host's agent-server processes as
// "pid:starttime cmdline", one per line. The match is the product's own
// identity proof (sweepFindPIDs): argv[0] is the session dir's `af` binary
// AND the process environment's AF_TOKEN_REF equals the ref that session's
// af-identity.env carries — not a substring of the command line. The
// `pgrep -f "agent-server --listen"` snapshot this replaced (#7472) also
// counted any `sh -c` carrying the launch text and every $(...) subshell
// that inherits it, which is how a transient remote helper read as a
// second agent-server. The start time (field 22 of /proc/<pid>/stat once
// the comm field is stripped) keeps a recycled pid from faking identity, so
// pid:starttime is the "same process" the assertions compare.
const agentServerScanScript = `for d in /root/.af-sessions/*/; do d=${d%/}; af=$d/af; ` +
	`[ -f "$d/af-identity.env" ] || continue; ` +
	`tok=$(sed -n "s/^AF_TOKEN_REF=//p" "$d/af-identity.env" | sed "s/^'//; s/'\$//" | head -1); ` +
	`[ -n "$tok" ] || continue; ` +
	`for p in /proc/[0-9]*; do pid=${p#/proc/}; ` +
	`a=$(tr '\000' '\n' < "$p/cmdline" 2>/dev/null | sed -n '1p'); [ "$a" = "$af" ] || continue; ` +
	`r=$(tr '\000' '\n' < "$p/environ" 2>/dev/null | sed -n 's/^AF_TOKEN_REF=//p' | sed -n '1p'); ` +
	`[ "$r" = "$tok" ] || continue; ` +
	`st=$(awk '{sub(/^.*\) /,""); print $20}' "$p/stat" 2>/dev/null); ` +
	`[ -n "$st" ] && echo "$pid:$st $(tr '\000' ' ' < "$p/cmdline")"; done; done`

// leftoverScanScript lists agent-server-shaped leftovers on the sandbox
// host as "pid cmdline", one per line. It is deliberately broad — argv
// carrying "agent-server --listen" OR argv[0] under the sessions root —
// because it answers "is anything left", the question the precise
// identity scan cannot answer once teardown has removed the session dir
// (and with it the af-identity.env anchor the precise match needs). An
// orphaned server's argv[0] still names its deleted dir, so it proves
// itself here (TestSandboxReapScriptWithUnresolvedSessionDirOrphansThe-
// Process documents that failure mode). Over-detection can only fail the
// test — the safe direction. The AFLEFTOVERSCAN marker keeps the scanning
// shell out of its own result: its cmdline carries the marker text, and
// every $(...) child inherits it.
const leftoverScanScript = `for p in /proc/[0-9]*; do pid=${p#/proc/}; ` +
	`c=$(tr '\000' ' ' < "$p/cmdline" 2>/dev/null); [ -n "$c" ] || continue; ` +
	`case "$c" in *AFLEFTOVERSCAN*) continue;; esac; ` +
	`a0=${c%% *}; case "$a0" in /root/.af-sessions/*) echo "$pid $c"; continue;; esac; ` +
	`case "$c" in *"agent-server --listen"*) echo "$pid $c";; esac; done`

// TestSandboxDisruptionsE2E is the W10.4 regression net (epic #5571): the same
// real daemon and containerized sshd host as TestSandboxDaemonE2E, but the point
// is what survives a disruption, not the happy lifecycle. One live session takes
// four hits in turn:
//
//  1. The daemon restarts mid-session. The SAME agent-server process, the same
//     tab roster and the conversation stay live, and nothing is re-provisioned.
//  2. The daemon-to-sandbox ssh connection is killed. The session reconnects with
//     no operator action, the agent-server is still the same process, and a new
//     prompt round-trips.
//  3. The agent-server is SIGKILLed while the session's af link names an OLDER
//     build. The reattach relaunches it, sees the skew, and upgrades it in
//     place to the daemon's version — the tmux session is re-adopted and the
//     agent's own process (pid) is untouched (W1.4).
//  4. The session is archived (the workspace is preserved), the host and the
//     daemon restart, and restore hands back the SAME workspace byte for byte:
//     HEAD, a staged file, an unstaged edit, an untracked file and an ignored
//     one (W8.5/W8.6).
//
// CI only (.github/workflows/sandbox-e2e.yml); SKIPS cleanly without docker.
func TestSandboxDisruptionsE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("real-backend E2E; skipped under -short — see #2052")
	}
	requireDocker(t)

	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)
	afBin := buildStaticBinary(t)

	repo := setupGitRepo(t)
	host := startSandboxHost(t, repo)
	writeFile(t, filepath.Join(repo, ".agent-factory", "config.json"), `{"backend":"sandbox"}`, 0644)
	writeFile(t, filepath.Join(home, config.ConfigFileName),
		mustJSON(t, map[string]any{"auto_update": false, "sandbox_ssh": host.sshCommand()}), 0644)

	h := &harness{t: t, bin: afBin, home: home, repo: repo}
	t.Cleanup(func() { stopDaemons(t, afBin, home) })
	h.startDaemon()

	repoID := config.RepoIDForPath(repo)
	const title = "sbx-disrupt"

	find := func() *session.InstanceData {
		var resp daemon.SnapshotResponse
		if err := h.tryHTTPPost("/v1/Snapshot", daemon.SnapshotRequest{}, &resp); err != nil {
			return nil
		}
		for _, in := range resp.Instances {
			if in.Title == title {
				in := in
				return &in
			}
		}
		return nil
	}
	post := func(path string, req, dst any) {
		t.Helper()
		if err := h.tryHTTPPost(path, req, dst); err != nil {
			t.Fatalf("%v", err)
		}
	}
	preview := func() string {
		var resp daemon.PreviewResponse
		if err := h.tryHTTPPost("/v1/Preview", daemon.PreviewRequest{Title: title, RepoID: repoID, Tab: 0}, &resp); err != nil {
			return ""
		}
		return resp.Content
	}
	prompt := func(marker string) {
		t.Helper()
		post("/v1/SendPrompt", daemon.SendPromptRequest{Title: title, RepoID: repoID, Prompt: marker}, &daemon.SendPromptResponse{})
		waitFor(t, "the prompt "+marker+" to reach the sandbox agent", 90*time.Second, func() bool {
			return strings.Contains(preview(), marker)
		})
	}
	// The session's agent-server processes on the host, keyed by stable
	// identity — "pid:starttime" — with each match's full command line for
	// the failure dump. The remote scan proves the product's own identity
	// rule (agentServerScanScript), so a helper that merely carries the
	// launch text never appears in this set.
	agentServers := func() map[string]string {
		out, _ := exec.Command("docker", "exec", host.container, "sh", "-c", agentServerScanScript).Output()
		procs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if id, cmd, ok := strings.Cut(line, " "); ok && id != "" {
				procs[id] = cmd
			}
		}
		return procs
	}
	// A transient matching process lives seconds; a real second agent-server
	// persists. The property under test is that exactly one agent-server
	// exists once observation settles, so poll to a singleton instead of
	// comparing a pid set captured at a racy instant (#7472), and on timeout
	// dump every match so a genuine duplicate names itself.
	wantSingleAgentServer := func(what string) string {
		t.Helper()
		var procs map[string]string
		deadline := time.Now().Add(30 * time.Second)
		for {
			procs = agentServers()
			if len(procs) == 1 {
				for id := range procs {
					return id
				}
			}
			if !time.Now().Before(deadline) {
				var dump []string
				for id, cmd := range procs {
					dump = append(dump, id+" "+cmd)
				}
				sort.Strings(dump)
				t.Fatalf("%s: the agent-server set never settled to one (%d match):\n%s",
					what, len(procs), strings.Join(dump, "\n"))
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	// A disruption must not replace the server: once the set settles, the
	// one agent-server is still the SAME pid+start time it was before.
	requireSameAgentServer := func(what, want string) {
		t.Helper()
		if got := wantSingleAgentServer(what); got != want {
			t.Fatalf("%s replaced the agent-server: %s -> %s", what, want, got)
		}
	}
	// The BROAD leftover scan answers "is anything left" — a job the
	// precise scan cannot do, because a server orphaned by teardown
	// deleting its session dir no longer has the identity anchor it needs
	// (an established failure mode; see leftoverScanScript).
	agentServerLeftovers := func() map[string]string {
		out, _ := exec.Command("docker", "exec", host.container, "sh", "-c", leftoverScanScript).Output()
		procs := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			if pid, cmd, ok := strings.Cut(line, " "); ok && pid != "" {
				procs[pid] = cmd
			}
		}
		return procs
	}
	requireNoAgentServers := func(what string, timeout time.Duration) {
		t.Helper()
		var procs map[string]string
		deadline := time.Now().Add(timeout)
		for {
			procs = agentServerLeftovers()
			if len(procs) == 0 {
				return
			}
			if !time.Now().Before(deadline) {
				var dump []string
				for pid, cmd := range procs {
					dump = append(dump, pid+" "+cmd)
				}
				sort.Strings(dump)
				t.Fatalf("%s:\n%s", what, strings.Join(dump, "\n"))
			}
			time.Sleep(300 * time.Millisecond)
		}
	}
	sessionDirs := func() string { return host.exec(t, "ls -1 /root/.af-sessions 2>/dev/null") }
	roster := func() string {
		in := find()
		if in == nil {
			return ""
		}
		var names []string
		for _, tab := range in.Tabs {
			names = append(names, strconv.Itoa(int(tab.Kind))+":"+tab.Name)
		}
		return strings.Join(names, ",")
	}
	live := func() bool {
		in := find()
		return in != nil && (in.Liveness == session.LiveRunning || in.Liveness == session.LiveReady)
	}
	workspace := func() string {
		return host.exec(t, "main=$(dirname $(find /root/.af-sessions -maxdepth 4 -name .git | head -1)); "+
			"git -C $main worktree list --porcelain | awk '/^worktree /{p=$2} END{print p}'")
	}

	// --- a live session with a roster, a conversation and committed work -------
	post("/v1/CreateSession", daemon.CreateSessionRequest{Title: title, RepoPath: repo, Program: "claude"}, &daemon.CreateSessionResponse{})
	post("/v1/CreateTab", daemon.CreateTabRequest{Title: title, RepoID: repoID, Kind: "web", URL: "https://example.com", Name: "dev"}, &daemon.CreateTabResponse{})
	prompt("before-restart-marker")
	if out := host.exec(t, "cd "+workspace()+" && echo survives > e2e-disrupt.txt && git add e2e-disrupt.txt && "+
		"git -c user.name=e2e -c user.email=e2e@example.com commit -q -m sbx-disrupt-work 2>&1; git log --oneline -1"); !strings.Contains(out, "sbx-disrupt-work") {
		t.Fatalf("could not commit in the sandbox workspace:\n%s", out)
	}
	server, dirs, tabs := wantSingleAgentServer("setup"), sessionDirs(), roster()
	if dirs == "" || !strings.HasSuffix(tabs, ":dev") {
		t.Fatalf("setup: session dirs %q, roster %q", dirs, tabs)
	}
	// W1.4's detach: the provisioning ssh session is long gone, and the
	// agent-server is its own session leader re-parented to init — never a
	// child of a session whose teardown could have reached it.
	if pidPart, _, _ := strings.Cut(server, ":"); true {
		fields := strings.Fields(host.execOK(t,
			`awk '{sub(/^.*\) /,""); print $2, $4}' /proc/`+pidPart+`/stat`))
		if len(fields) != 2 || fields[0] != "1" || fields[1] != pidPart {
			t.Fatalf("the agent-server is not detached (want ppid=1 sid=pid): ppid=%s sid=%s", fields[0], fields[1])
		}
	}

	// --- 1. daemon restart mid-session ------------------------------------------
	stopDaemons(t, afBin, home)
	h.startDaemon()
	waitFor(t, "the session to be live again after the daemon restart", 120*time.Second, live)
	requireSameAgentServer("daemon restart", server)
	if got := sessionDirs(); got != dirs {
		t.Fatalf("daemon restart re-provisioned the session: dirs %q -> %q", dirs, got)
	}
	if got := roster(); got != tabs {
		t.Fatalf("daemon restart changed the tab roster: %q -> %q", tabs, got)
	}
	if !strings.Contains(preview(), "before-restart-marker") {
		t.Fatalf("the conversation did not survive the daemon restart; preview:\n%s", preview())
	}
	prompt("after-daemon-restart-marker")

	// --- 2. the ssh connection dies ---------------------------------------------
	// The supervisor (W1.2) re-dials after a capped backoff, so the forward is
	// down for a moment after the kill and liveness has not noticed yet: a prompt
	// sent now is refused on the dead local endpoint (the first run of this test
	// did exactly that). Wait on the transport itself, not on a sleep: a
	// replacement ssh -L process (not one of the killed pids) must carry the SAME
	// local endpoint the session already holds — a unix socket path in its
	// generation dir (#7495) — and that endpoint must accept connections. The
	// bound is the redial ladder's ceiling (30s, +25% jitter) plus the readiness
	// probe (20s) with margin.
	killed := killTunnelSSH(t, host.privKey)
	if len(killed) == 0 {
		t.Fatalf("found no daemon-owned ssh -L tunnel for %s to kill", host.privKey)
	}
	forwardAddr := killed[0].addr
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("supervisor lines from the daemon log:\n%s", transportLogLines(home))
		}
	})
	waitFor(t, "a replacement ssh tunnel forwarding local endpoint "+forwardAddr, 90*time.Second, func() bool {
		for _, tun := range tunnelSSHProcs(host.privKey) {
			if tun.addr == forwardAddr && !containsInt(pidsOf(killed), tun.pid) {
				return true
			}
		}
		return false
	})
	waitFor(t, "the restored forward on "+forwardAddr+" to accept connections", 60*time.Second, func() bool {
		c, err := dialLocalForward(forwardAddr)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	})
	waitFor(t, "the session to be live after the tunnel loss", 120*time.Second, live)
	// Cached liveness is not a readiness barrier (the daemon keeps the last-known
	// value through transport failures), so also require a read-only round trip
	// through the recovered transport: the preview reads the agent-server.
	waitFor(t, "a preview round trip through the recovered tunnel", 60*time.Second, func() bool {
		return strings.Contains(preview(), "after-daemon-restart-marker")
	})
	prompt("after-tunnel-loss-marker")
	t.Logf("supervisor lines after the tunnel loss:\n%s", transportLogLines(home))
	// Reconnected, not abandoned: a prompt only round-trips through a live tunnel.
	if len(tunnelSSHPIDs(host.privKey)) == 0 {
		t.Fatalf("the prompt round-tripped but no ssh tunnel is running")
	}
	requireSameAgentServer("tunnel loss", server)
	if got := sessionDirs(); got != dirs {
		t.Fatalf("tunnel loss re-provisioned the session: dirs %q -> %q", dirs, got)
	}

	// --- 3. SIGKILL the agent-server on a skewed build: restart + upgrade -------
	// W1.4: a crashed agent-server restarts on the next probe and re-adopts its
	// tmux without re-running the agent, and the same path upgrades it in place
	// to the daemon's build. Repoint the session's af link at an OLDER-stamped
	// build and SIGKILL the server — the crash restart relaunches the OLD
	// binary, the health probe reads the skew, and the upgrade replaces it —
	// while the agent's own process never dies, so its pid must not change.
	agentPane := func() string {
		return host.exec(t, `for s in /tmp/tmux-*/default; do tmux -S "$s" list-panes -a -F '#{pane_pid} #{pane_current_command}' 2>/dev/null; done | awk '$2=="cat"{print $1}'`)
	}
	agentPID := agentPane()
	if agentPID == "" {
		t.Fatalf("setup: no agent pane (the stub's cat) found in the sandbox tmux")
	}
	oldBin := buildStaticBinaryVersion(t, "0.0.0-e2e-old")
	runExternal(t, "", "docker", "cp", oldBin, host.container+":/root/.af-bin/af-e2e-old")
	host.execOK(t, "chmod +x /root/.af-bin/af-e2e-old && d=$(ls -d /root/.af-sessions/*/ | head -1) && ln -sfn /root/.af-bin/af-e2e-old ${d}af")
	serverPID, _, _ := strings.Cut(server, ":")
	oldServer := server
	host.execOK(t, "kill -9 "+serverPID)

	stopDaemons(t, afBin, home)
	h.startDaemon()
	waitFor(t, "the session to be live again after the agent-server crash", 240*time.Second, func() bool {
		return live() && len(agentServers()) > 0
	})
	server = wantSingleAgentServer("agent-server crash")
	if server == oldServer {
		t.Fatalf("the SIGKILLed agent-server %s is still the live one", oldServer)
	}
	// The banner proves the replacement is the daemon's own build — the skewed
	// restart was upgraded in place, not just relaunched as the old binary.
	// It is rewritten on each launch (the crash restart briefly writes the OLD
	// stamp before the upgrade replaces it), so poll for the daemon's.
	afVersion := func() string {
		out, err := exec.Command(afBin, "version").Output()
		if err != nil {
			t.Fatalf("af version failed: %v", err)
		}
		f := strings.Fields(strings.TrimSpace(string(out)))
		if len(f) < 3 {
			t.Fatalf("unparseable af version output %q", out)
		}
		return f[2]
	}
	waitFor(t, "the upgraded agent-server's banner to report the daemon's build", 60*time.Second, func() bool {
		return strings.Contains(host.exec(t, "cat /root/.af-sessions/*/agent-server.json 2>/dev/null"),
			`"version":"`+afVersion()+`"`)
	})
	if got := agentPane(); got != agentPID {
		t.Fatalf("the crash+upgrade re-ran the agent: pane pid %s -> %s", agentPID, got)
	}
	if !strings.Contains(preview(), "after-tunnel-loss-marker") {
		t.Fatalf("the conversation did not survive the agent-server crash; preview:\n%s", preview())
	}
	prompt("after-crash-marker")

	// --- 4. archive-preserve, restart the host and the daemon, restore ----------
	// A host restart kills every process on it (the agent-server included) but the
	// container filesystem survives, so the preserved workspace is still there.
	// Archive keeps it (W8.5) and restore reattaches it (W8.6, #5947) instead of
	// re-cloning, so the work comes back byte for byte: committed HEAD, a staged
	// file, an unstaged edit, an untracked file and an ignored one.
	ws := workspace()
	// Every setup step must succeed, and the fingerprint is stdout only under
	// set -e (execOK): a failed step or a missing file would otherwise read as an
	// identical absence before and after. The exclude file is resolved with
	// --git-path because a linked worktree's info/exclude lives in the common dir.
	host.execOK(t, "cd "+ws+" && echo staged > staged.txt && git add staged.txt && echo edited >> e2e-disrupt.txt && echo loose > untracked.txt && "+
		"ex=$(git rev-parse --git-path info/exclude) && mkdir -p \"$(dirname \"$ex\")\" && echo '*.ign' >> \"$ex\" && echo ignored > keep.ign")
	treeState := func() string {
		return host.execOK(t, "cd "+ws+" && git status --porcelain --ignored && git rev-parse HEAD && cat e2e-disrupt.txt staged.txt untracked.txt keep.ign")
	}
	stateAtArchive := treeState()
	for _, want := range []string{"A  staged.txt", " M e2e-disrupt.txt", "?? untracked.txt", "!! keep.ign"} {
		if !strings.Contains(stateAtArchive, want) {
			t.Fatalf("the fixture does not hold %q, so the fingerprint would not cover it:\n%s", want, stateAtArchive)
		}
	}
	originHasWork := func() bool {
		return strings.Contains(host.exec(t, "git -c safe.directory='*' -C /repo.git log --all --format=%s 2>&1"), "sbx-disrupt-work")
	}

	var archived daemon.ArchiveSessionResponse
	post("/v1/ArchiveSession", daemon.ArchiveSessionRequest{Title: title, RepoID: repoID}, &archived)
	requireNoAgentServers("the archived session's agent-server to stop", 30*time.Second)
	if loc := archived.ArchivedWorkspace; loc == nil || loc.Pushed || loc.Dir == "" {
		t.Fatalf("archive response archived_workspace = %+v, want an unpushed preserved dir", loc)
	}
	if got := treeState(); got != stateAtArchive {
		t.Fatalf("archiving changed the workspace:\nbefore:\n%s\nafter:\n%s", stateAtArchive, got)
	}

	host.restart(t)
	if got := treeState(); got != stateAtArchive {
		t.Fatalf("the host restart changed the preserved workspace:\nbefore:\n%s\nafter:\n%s", stateAtArchive, got)
	}
	stopDaemons(t, afBin, home)
	h.startDaemon()
	if r := find(); r == nil || r.Liveness != session.LiveArchived || r.ArchivedWorkspace == nil {
		t.Fatalf("after the host and daemon restarts the row is %+v, want the archived row still reporting its preserved workspace", r)
	}

	post("/v1/RestoreArchived", daemon.RestoreArchivedRequest{Title: title, RepoID: repoID}, &daemon.RestoreArchivedResponse{})
	waitFor(t, "the preserved session to be live again after the host restart", 240*time.Second, func() bool {
		return live() && len(agentServers()) > 0
	})
	if got := treeState(); got != stateAtArchive {
		t.Fatalf("restore did not hand back the workspace exactly as archived:\nbefore:\n%s\nafter:\n%s", stateAtArchive, got)
	}
	if got := workspace(); got != ws {
		t.Fatalf("restore moved the workspace: %q -> %q (it must reattach, not re-clone)", ws, got)
	}
	if originHasWork() {
		t.Fatalf("restoring a preserved workspace published its commit to origin")
	}
	if r := find(); r == nil || r.ArchivedWorkspace != nil {
		t.Fatalf("a restored row must no longer report a preserved workspace: %+v", r)
	}
	prompt("after-host-restart-marker")

	post("/v1/KillSession", daemon.KillSessionRequest{Title: title, RepoID: repoID}, &daemon.KillSessionResponse{})
	requireNoAgentServers("the host has agent-server leftovers after kill", 60*time.Second)
	waitFor(t, "the session dirs to be gone after kill", 30*time.Second, func() bool { return sessionDirs() == "" })
}

// tunnelProc is one daemon-host `ssh -L` tunnel process and the local endpoint
// it forwards — a unix socket path under the daemon's generation dir (#7495),
// or a bare port if a forward ever goes back to TCP.
type tunnelProc struct {
	pid  int
	addr string
}

// tunnelSSHProcs lists the daemon-host `ssh -L` processes that carry a session's
// tunnel to this fixture's host: the ssh binary itself (not the sh or lifeline
// wrapper around it), with a forward, using the fixture's key.
func tunnelSSHProcs(privKey string) []tunnelProc {
	out, _ := exec.Command("pgrep", "-f", privKey).Output()
	var procs []tunnelProc
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			continue
		}
		comm, _ := os.ReadFile("/proc/" + f + "/comm")
		cmdline, _ := os.ReadFile("/proc/" + f + "/cmdline")
		if strings.TrimSpace(string(comm)) != "ssh" {
			continue
		}
		if addr := forwardLocalAddr(strings.Split(string(cmdline), "\x00")); addr != "" {
			procs = append(procs, tunnelProc{pid: pid, addr: addr})
		}
	}
	return procs
}

func tunnelSSHPIDs(privKey string) []int { return pidsOf(tunnelSSHProcs(privKey)) }

// killTunnelSSH SIGKILLs those processes — a dropped connection, not a daemon
// shutdown — and returns what it killed.
func killTunnelSSH(t *testing.T, privKey string) []tunnelProc {
	t.Helper()
	procs := tunnelSSHProcs(privKey)
	for _, tun := range procs {
		if p, err := os.FindProcess(tun.pid); err == nil {
			_ = p.Kill()
		}
	}
	return procs
}

func pidsOf(procs []tunnelProc) []int {
	var pids []int
	for _, p := range procs {
		pids = append(pids, p.pid)
	}
	return pids
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// forwardLocalAddr returns the local end of an ssh argv's -L forward, spelled
// `-L spec` or `-Lspec`. The spec is a path local end when the first field is a
// path (`socket:host:hostport`, `socket:socket`, or bracket-escaped
// `[socket]:host:hostport` — af quotes the unix path so a ':' in the AF home
// still parses, #7495 R5) and a TCP port otherwise
// (`[bind:]port:host:hostport`); "" if none.
func forwardLocalAddr(args []string) string {
	for i, a := range args {
		spec := ""
		switch {
		case a == "-L" && i+1 < len(args):
			spec = args[i+1]
		case strings.HasPrefix(a, "-L") && len(a) > 2:
			spec = a[2:]
		default:
			continue
		}
		if strings.HasPrefix(spec, "[") {
			// A bracket-escaped first field is literal: the local end runs to
			// the matching ']'. Inside the brackets a '/' names a socket
			// path; anything else is a TCP bind address and the port follows.
			end := strings.Index(spec, "]:")
			if end < 0 {
				continue
			}
			if inner := spec[1:end]; strings.HasPrefix(inner, "/") {
				return inner
			}
			rest := spec[end+2:]
			if f := strings.SplitN(rest, ":", 2); len(f) == 2 && f[0] != "" {
				return f[0]
			}
			continue
		}
		f := strings.Split(spec, ":")
		switch {
		case strings.HasPrefix(f[0], "/"):
			return f[0]
		case len(f) == 3:
			return f[0]
		case len(f) == 4:
			return f[1]
		}
	}
	return ""
}

// dialLocalForward connects to a local forward endpoint the way the endpoint
// itself dictates: a unix socket when the address is a path, loopback TCP when
// it is a bare port (#7495).
func dialLocalForward(addr string) (net.Conn, error) {
	if strings.HasPrefix(addr, "/") {
		return net.DialTimeout("unix", addr, time.Second)
	}
	return net.DialTimeout("tcp", "127.0.0.1:"+addr, time.Second)
}

// transportLogLines returns the supervisor's lines from the daemon log.
func transportLogLines(home string) string {
	raw, _ := os.ReadFile(filepath.Join(home, "agent-factory.log"))
	var out []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.Contains(l, "ssh transport") || strings.Contains(l, "sandbox runtime") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// forwardLocalAddr must read the endpoint's own shape from an ssh -L argv:
// bracket-escaped unix paths (af quotes the socket so a ':' in the AF home
// still parses, #7495 R5), bare unix paths, and the legacy TCP forms.
func TestForwardLocalAddrShapes(t *testing.T) {
	cases := []struct {
		spec string
		want string
	}{
		{"[/tmp/af/tunnels/d1-abcdef/s1-x.sock]:127.0.0.1:9", "/tmp/af/tunnels/d1-abcdef/s1-x.sock"},
		{"[/tmp/a:b/t/s1.sock]:127.0.0.1:9", "/tmp/a:b/t/s1.sock"},
		{"/tmp/af/tunnels/d1-abcdef/s1-x.sock:127.0.0.1:9", "/tmp/af/tunnels/d1-abcdef/s1-x.sock"},
		{"/tmp/af/tunnels/d1-abcdef/s1-x.sock:/run/agent.sock", "/tmp/af/tunnels/d1-abcdef/s1-x.sock"},
		{"40001:127.0.0.1:9", "40001"},
		{"127.0.0.1:40001:127.0.0.1:9", "40001"},
		{"[::1]:40001:127.0.0.1:9", "40001"},
		{"", ""},
	}
	for _, c := range cases {
		if got := forwardLocalAddr([]string{"ssh", "-N", "-L", c.spec}); got != c.want {
			t.Errorf("forwardLocalAddr(%q) = %q, want %q", c.spec, got, c.want)
		}
	}
}
