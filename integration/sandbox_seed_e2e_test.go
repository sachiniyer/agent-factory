package integration_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// TestSandboxSeedE2E is the W11 proof for backend = "hook" (#5571): a
// provision_cmd record that names workspace_seed lets af ADOPT the provisioned
// host's pre-seeded checkout instead of cold-cloning origin — the point of the
// field. The containerized sshd host stands in for "the machine the script
// provisioned", and its /seed clone is what a snapshot image already holds:
// the same origin, checked out, with untracked build outputs baked in.
//
// The daemon's OWN RPCs drive it — create → prompt → archive --push → restore
// → kill — and every step asserts on the host: the seed is checked out on the
// session branch, its untracked build output and the post_worktree_commands
// side-effect live inside it, NO clone dir exists under the session dir, and
// the remote agent-server carries --seed-worktree. Restore re-runs
// provision_cmd and lands the seed on the pushed branch; kill reaps the
// agent-server and session dir but leaves /seed to its provisioner — the
// contract makes the script the owner of the machine's seed.
//
// The hook transport deliberately reads the OPERATOR's ssh setup (no -i flag
// exists on it, and ssh resolves ~/ via getpwuid rather than $HOME), so the
// client key reaches the daemon's ssh children through an ssh-agent — the same
// shape a workstation operator has, and env-propagated instead of written into
// anyone's real ~/.ssh.
//
// CI only (.github/workflows/sandbox-e2e.yml); SKIPS cleanly without docker.
func TestSandboxSeedE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("real-backend E2E; skipped under -short — see #2052")
	}
	requireDocker(t)
	requireTool(t, "ssh-agent")
	requireTool(t, "ssh-add")

	home := testguard.SocketTempDir(t)
	t.Setenv("AGENT_FACTORY_HOME", home)

	// The daemon streams ITS OWN binary onto the host, so it has to run a
	// static build the alpine sshd can execute — the same constraint the
	// sandbox e2e states.
	afBin := buildStaticBinary(t)

	repo := setupGitRepo(t)

	// The hook contract + post_worktree_commands commit BEFORE the fixture's
	// bare-origin clone so the seed's own checkout carries them: the remote
	// resolves post_worktree_commands from the WORKSPACE's repo config, which
	// under adoption is the seed.
	stateDir := t.TempDir()
	recordPath := filepath.Join(stateDir, "record.json")
	hooksDir := filepath.Join(repo, ".agent-factory", "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	// provision_cmd emits its one-line host record from a side file the test
	// fills in once the container's port and host key exist — the same shape
	// as a real provisioner reading them out of instance metadata.
	writeScript(t, filepath.Join(hooksDir, "provision.sh"),
		fmt.Sprintf("cat %q", recordPath))
	// delete_cmd is required and must be slug-deterministic and idempotent.
	// Recording the slugs it sees lets the test prove kill ran it.
	writeScript(t, filepath.Join(hooksDir, "delete.sh"), fmt.Sprintf(`NAME=""
while [ $# -gt 0 ]; do
  case "$1" in
    --name) NAME="$2"; shift 2;;
    *) shift;;
  esac
done
[ -n "$NAME" ] || { echo "delete: --name required" >&2; exit 64; }
printf '%%s\n' "$NAME" >> %q
printf '{"deleted":true}\n'`, filepath.Join(stateDir, "deletes.log")))
	// post_worktree_commands's side effect lands INSIDE the workspace — under
	// adoption that is the seed, which is what the assertion below checks.
	writeFile(t, filepath.Join(repo, ".agent-factory", "config.json"), fmt.Sprintf(
		`{"backend":"hook","remote_hooks":{"provision_cmd":%q,"delete_cmd":%q},"post_worktree_commands":["touch af-seed-hook-ran"]}`,
		filepath.Join(hooksDir, "provision.sh"), filepath.Join(hooksDir, "delete.sh")), 0644)
	runExternal(t, repo, "git", "add", "-A")
	runExternal(t, repo, "git", "commit", "-m", "hook contract + post_worktree_commands")

	host := startSandboxHost(t, repo)

	// --- the provisioner's seed -------------------------------------------
	// A pristine checkout of the SAME origin, already holding the untracked
	// build-output marker a snapshot image carries — the thing this feature
	// exists to keep.
	host.execOK(t, "git -c safe.directory='*' clone -q /repo.git /seed && "+
		"mkdir -p /seed/node_modules/dep && echo built-output > /seed/node_modules/dep/index.js")

	// The host record: the container's published port, and the host key the
	// fixture pinned into known_hosts (line shape "[127.0.0.1]:PORT TYPE KEY").
	hostKey := ""
	knownRaw, err := os.ReadFile(host.known)
	if err != nil {
		t.Fatalf("read pinned known_hosts: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(knownRaw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && strings.HasPrefix(fields[1], "ssh-") {
			hostKey = fields[1] + " " + fields[2]
			break
		}
	}
	if hostKey == "" {
		t.Fatalf("no host key line in %s", host.known)
	}
	writeFile(t, recordPath, fmt.Sprintf(
		`{"host":"127.0.0.1","port":%s,"user":"root","host_key":%q,"workspace_seed":"/seed"}`,
		host.port, hostKey)+"\n", 0600)

	// ssh auth: agent-based, propagated to the daemon's ssh children through
	// SSH_AUTH_SOCK — a key file on the command line is not an option the hook
	// transport has.
	agentSock := filepath.Join(t.TempDir(), "agent.sock")
	agentOut := runExternal(t, "", "ssh-agent", "-s", "-a", agentSock)
	if m := sshAgentPIDRe.FindStringSubmatch(agentOut); m != nil {
		t.Cleanup(func() { _ = exec.Command("kill", m[1]).Run() })
	}
	add := exec.Command("ssh-add", host.privKey)
	add.Env = append(os.Environ(), "SSH_AUTH_SOCK="+agentSock)
	if out, err := add.CombinedOutput(); err != nil {
		t.Fatalf("ssh-add: %v\n%s", err, out)
	}
	t.Setenv("SSH_AUTH_SOCK", agentSock)

	writeFile(t, filepath.Join(home, config.ConfigFileName), `{"auto_update": false}`, 0644)

	h := &harness{t: t, bin: afBin, home: home, repo: repo}
	t.Cleanup(func() { stopDaemons(t, afBin, home) })
	h.startDaemon()

	repoID := config.RepoIDForPath(repo)
	const title = "sbx-seed-e2e"

	snapshot := func() []session.InstanceData {
		var resp daemon.SnapshotResponse
		if err := h.tryHTTPPost("/v1/Snapshot", daemon.SnapshotRequest{}, &resp); err != nil {
			t.Fatalf("Snapshot: %v", err)
		}
		return resp.Instances
	}
	find := func(name string) *session.InstanceData {
		for _, in := range snapshot() {
			if in.Title == name {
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
	preview := func(name string, tab int) string {
		var resp daemon.PreviewResponse
		post("/v1/Preview", daemon.PreviewRequest{Title: name, RepoID: repoID, Tab: tab}, &resp)
		return resp.Content
	}
	agentServers := func() int { return sshdAgentServerProcs(t, host.container) }
	sessionDirs := func() string { return host.exec(t, "ls -1 /root/.af-sessions 2>/dev/null") }
	seedBranch := func() string {
		return host.exec(t, "git -c safe.directory='*' -C /seed rev-parse --abbrev-ref HEAD 2>/dev/null")
	}
	cloneDirs := func() string {
		return host.exec(t, "find /root/.af-sessions -type d -name workspace 2>/dev/null")
	}
	marker := func(path string) string { return host.exec(t, "cat "+path+" 2>/dev/null") }

	// --- create: the seed is adopted, nothing is cloned --------------------
	var created daemon.CreateSessionResponse
	post("/v1/CreateSession", daemon.CreateSessionRequest{Title: title, RepoPath: repo, Program: "claude"}, &created)
	in := find(title)
	if in == nil {
		t.Fatalf("created session %q is not in the daemon snapshot", title)
	}
	// A hook-backed row reports the generic "remote" backend type — the hook
	// kind is the provisioning mechanism, not a distinct surface type.
	if in.BackendType != "remote" {
		t.Fatalf("backend_type = %q, want remote (hook)", in.BackendType)
	}
	if agentServers() == 0 || sessionDirs() == "" {
		t.Fatalf("host shows no agent-server (%d) or session dir (%q) after create", agentServers(), sessionDirs())
	}
	// The adoption proof: the seed itself is checked out on the session branch.
	waitFor(t, "the seed checkout to sit on the session branch", 30*time.Second, func() bool {
		return in.Branch != "" && seedBranch() == in.Branch
	})
	// The untracked build output the snapshot baked in is untouched.
	if got := marker("/seed/node_modules/dep/index.js"); got != "built-output" {
		t.Fatalf("the seed's untracked build output did not survive adoption: %q", got)
	}
	// post_worktree_commands ran inside the adopted checkout — the same place
	// they run under a clone.
	waitFor(t, "post_worktree_commands to run inside the seed", 30*time.Second, func() bool {
		return host.exec(t, "test -f /seed/af-seed-hook-ran && echo yes") == "yes"
	})
	// The other half of the contract: NO clone exists in the session dir, and
	// the remote agent-server was launched with the seed as its worktree.
	if got := cloneDirs(); got != "" {
		t.Fatalf("a clone was made despite workspace_seed: %s", got)
	}
	if n := sshdSeedWorktreeProcs(t, host.container); n == 0 {
		t.Fatal("no remote agent-server was launched with --seed-worktree")
	}

	// --- prompt → preview ---------------------------------------------------
	var sent daemon.SendPromptResponse
	post("/v1/SendPrompt", daemon.SendPromptRequest{Title: title, RepoID: repoID, Prompt: "hello-from-seed-e2e"}, &sent)
	waitFor(t, "the prompt to reach the seeded agent's preview", 60*time.Second, func() bool {
		return strings.Contains(preview(title, 0), "hello-from-seed-e2e")
	})

	// --- session work + archive --push ---------------------------------------
	// The agent's work IS a commit on the seed's checked-out branch — that is
	// what a pushed archive publishes and the restore arm re-materializes.
	host.execOK(t, "cd /seed && echo e2e > e2e-work.txt && git add e2e-work.txt && "+
		"git -c user.name=e2e -c user.email=e2e@example.com commit -q -m seed-e2e-work")
	var pushed daemon.ArchiveSessionResponse
	post("/v1/ArchiveSession", daemon.ArchiveSessionRequest{Title: title, RepoID: repoID, Push: true}, &pushed)
	if a := find(title); a == nil || a.Liveness != session.LiveArchived {
		t.Fatalf("after ArchiveSession{push} the session is %+v, want an archived row", a)
	}
	waitFor(t, "the archived session's agent-server to be reaped", 30*time.Second, func() bool {
		return agentServers() == 0
	})
	if w := pushed.ArchivedWorkspace; w == nil || !w.Pushed || w.Branch == "" {
		t.Fatalf("pushed archive archived_workspace = %+v, want pushed with a branch", w)
	}
	restoredBranch := pushed.ArchivedWorkspace.Branch
	// The image's untracked outputs were never published: the adopt recorded
	// them as the baseline and archive --push excluded them from the snapshot
	// commit — e2e-work.txt (session-made, post-adoption) is the work carried.
	if out := host.execOK(t, "git -C /repo.git ls-tree -r --name-only "+restoredBranch+" -- node_modules"); out != "" {
		t.Fatalf("archive --push published the seed's untracked baseline: %s", out)
	}
	if out := host.execOK(t, "git -C /repo.git ls-tree --name-only "+restoredBranch+" -- e2e-work.txt"); out != "e2e-work.txt" {
		t.Fatalf("archive --push lost the session's work: %q", out)
	}

	// --- restore: provision_cmd re-runs, the SAME seed lands on the pushed
	// branch ----------------------------------------------------------------
	post("/v1/RestoreArchived", daemon.RestoreArchivedRequest{Title: title, RepoID: repoID}, &daemon.RestoreArchivedResponse{})
	waitFor(t, "the restored session to be live", 90*time.Second, func() bool {
		r := find(title)
		return r != nil && r.Liveness != session.LiveArchived && agentServers() > 0
	})
	waitFor(t, "the seed checkout to sit on the restored branch", 30*time.Second, func() bool {
		return seedBranch() == restoredBranch
	})
	if got := marker("/seed/e2e-work.txt"); got != "e2e" {
		t.Fatalf("restored seed lost the session's work: %q", got)
	}
	if got := marker("/seed/node_modules/dep/index.js"); got != "built-output" {
		t.Fatalf("restored seed lost its untracked build output: %q", got)
	}
	if got := cloneDirs(); got != "" {
		t.Fatalf("a clone was made on restore despite workspace_seed: %s", got)
	}
	post("/v1/SendPrompt", daemon.SendPromptRequest{Title: title, RepoID: repoID, Prompt: "after-seed-restore-marker"}, &sent)
	waitFor(t, "the restored agent to echo a prompt", 60*time.Second, func() bool {
		return strings.Contains(preview(title, 0), "after-seed-restore-marker")
	})

	// --- kill: af's bits go away, the SEED stays ----------------------------
	post("/v1/KillSession", daemon.KillSessionRequest{Title: title, RepoID: repoID}, &daemon.KillSessionResponse{})
	waitFor(t, "the host to be clean after kill", 30*time.Second, func() bool {
		return agentServers() == 0 && sessionDirs() == ""
	})
	// The seed belongs to the provisioner, not af: kill must leave it whole —
	// AND release this session's lease, or the snapshot would refuse every
	// later session.
	if out := host.execOK(t, "test -d /seed && cat /seed/node_modules/dep/index.js"); out != "built-output" {
		t.Fatalf("kill disturbed the provisioner's seed: %q", out)
	}
	if out := host.exec(t, "test -f /seed/.git/af-seed-lease && echo held"); out == "held" {
		t.Fatal("kill left the adoption lease held — the seed would refuse a later session")
	}
	deletesRaw, err := os.ReadFile(filepath.Join(stateDir, "deletes.log"))
	if err != nil {
		t.Fatalf("delete_cmd never ran (no log): %v", err)
	}
	if !strings.Contains(string(deletesRaw), "sbx-seed-e2e") {
		t.Fatalf("delete_cmd never ran for the session slug; log = %q", deletesRaw)
	}
	t.Logf("seed adopted on create and restore; no clone ran; kill left /seed whole.")
}

var sshAgentPIDRe = regexp.MustCompile(`SSH_AGENT_PID=([0-9]+)`)

// sshdSeedWorktreeProcs counts remote `af agent-server` processes launched
// with --seed-worktree — the adoption liveness probe. pgrep runs as the exec'd
// command directly (not under sh -c) so the pattern cannot match its own
// invoking command line.
func sshdSeedWorktreeProcs(t *testing.T, cname string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "docker", "exec", cname, "pgrep", "-f", "seed-worktree").CombinedOutput()
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
