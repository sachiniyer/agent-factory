package session

import (
	"archive/tar"
	"crypto/sha1" //nolint:gosec // git's blob id, compared with `git hash-object` on the sandbox
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Carrying a moved session's conversation into its hook sandbox (#8656 PR 3).
// The locate step is the account swap's (planAccountSwapCarry, source only); the
// copy runs after the local agent is confirmed stopped, travels over the sandbox
// shell's stdin, and is installed in the sandbox's store only once every file is
// proven identical there. Anything short of that leaves no transcript behind and
// the agent starts fresh with the brief.

// MoveCarry is a located conversation ready to be copied into a move's sandbox.
type MoveCarry struct {
	c    *conversationCarry
	conv AgentConversationData
}

// moveCarryUnsupportedFormat is the stated reason for an agent whose
// conversation af cannot carry.
const moveCarryUnsupportedFormat = "%s's conversation cannot be carried to a sandbox, so the agent starts a fresh conversation with the usual brief"

// PlanMoveCarry locates the stopped local agent's conversation, judged as an
// account swap judges it: a claude or codex conversation recorded for this
// session, still its newest. It returns the carry, or why there is none.
func (i *Instance) PlanMoveCarry() (*MoveCarry, string) {
	i.mu.RLock()
	program := strings.TrimSpace(i.runtimeProgram)
	if program == "" {
		program = i.Program
	}
	account := i.Account
	outgoing := i.reportedConversation
	if len(i.Tabs) > 0 {
		outgoing = i.Tabs[0].Conversation
	}
	i.mu.RUnlock()
	agent := tmux.DetectAgentFromCommand(program)
	if !carrySupportedAgent(agent) {
		return nil, fmt.Sprintf(moveCarryUnsupportedFormat, agent)
	}
	carry, reason := planAccountSwapCarry(accountSwapCarryRequest{
		agent: agent, outgoing: outgoing, current: account, program: program,
		workDir: i.GetWorktreePath(), sourceOnly: true,
		newerIsEvidence: i.newerConversationCountsAgainstCarry,
	})
	if carry == nil {
		return nil, reason
	}
	return &MoveCarry{c: carry, conv: outgoing.withoutRepairStamp()}, ""
}

// CarryConversation copies mc into the sandbox's provider store — the session's
// account scope when it carries one, the sandbox user's own store otherwise —
// and returns the conversation the launch resumes. stageDir is a daemon-local
// scratch directory the caller removes. On error nothing is installed.
func (m *MoveSandbox) CarryConversation(mc *MoveCarry, stageDir string) (AgentConversationData, error) {
	c := mc.c
	stage := filepath.Join(stageDir, "store")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return AgentConversationData{}, err
	}
	if _, err := carryConversationFileOutcome(c.srcRoot, ambientCarryRoot(stage), c.transcript, true); err != nil {
		return AgentConversationData{}, fmt.Errorf("the transcript could not be read: %w", err)
	}
	if c.aux != "" {
		if err := carryConversationTree(c.srcRoot, ambientCarryRoot(stage), c.aux); err != nil {
			return AgentConversationData{}, fmt.Errorf("its per-session files could not be read: %w", err)
		}
	}
	rename := func(rel string) string { return rel }
	if c.agent == tmux.ProgramClaude {
		// Claude files a conversation under its working directory, which the move
		// changes: the sandbox's spelling of the new worktree names the project.
		out, err := m.RunInWorktree("pwd -P")
		if err != nil {
			return AgentConversationData{}, fmt.Errorf("the sandbox worktree's path could not be read: %w", err)
		}
		from, to := filepath.Dir(c.transcript), filepath.Join("projects", claudeProjectName(strings.TrimSpace(out)))
		rename = func(rel string) string { return to + strings.TrimPrefix(rel, from) }
	}
	tarPath := filepath.Join(stageDir, "carry.tar")
	if err := writeCarryTar(stage, tarPath, rename, rename(c.transcript)); err != nil {
		return AgentConversationData{}, err
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return AgentConversationData{}, err
	}
	defer f.Close()
	if out, err := m.shell.Run(sshProvisionStepTimeout, m.carryStore(c.agent)+carryInstallScript, f, true); err != nil {
		return AgentConversationData{}, fmt.Errorf("it could not be installed in the sandbox: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return mc.conv, nil
}

// writeCarryTar streams every regular file under stage into the archive as
// files/<renamed path>, hashing it on the way, then a manifest of "<blob id>
// <path>" lines with the transcript last: it is the file whose arrival makes the
// conversation resumable, so it is installed after the rest.
func writeCarryTar(stage, tarPath string, rename func(string) string, transcript string) error {
	out, err := os.OpenFile(tarPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	tw := tar.NewWriter(out)
	var manifest []string
	last := ""
	err = filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		name := rename(filepath.ToSlash(rel))
		if strings.ContainsAny(name, "\n\r") || strings.TrimSpace(name) != name {
			return fmt.Errorf("af refused a file name it cannot list safely: %q", name)
		}
		blob, err := addCarryFile(tw, path, "files/"+name)
		if err != nil {
			return err
		}
		if name == transcript {
			last = blob + " " + name
		} else {
			manifest = append(manifest, blob+" "+name)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("staging the conversation: %w", err)
	}
	if last == "" {
		return fmt.Errorf("staging the conversation: the transcript was not staged")
	}
	body := strings.Join(append(manifest, last), "\n") + "\n"
	if err := tw.WriteHeader(&tar.Header{Name: "manifest", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, body); err != nil {
		return err
	}
	return tw.Close()
}

// addCarryFile copies one file into the archive through its git blob hash, so
// no transcript is ever held in memory whole.
func addCarryFile(tw *tar.Writer, path, name string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: info.Size(), Typeflag: tar.TypeReg}); err != nil {
		return "", err
	}
	sum := sha1.New() //nolint:gosec // git's blob id
	fmt.Fprintf(sum, "blob %d\x00", info.Size())
	if _, err := io.Copy(io.MultiWriter(tw, sum), f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// carryStore sets $store to the provider store the sandbox's agent reads.
func (m *MoveSandbox) carryStore(agent string) string {
	if m.accountScoped {
		return "store=" + shellQuote(m.sessionDir+"/"+sshAccountSubdir) + "\n"
	}
	// The agent-server's own environment: the identity file it sources.
	p := shellQuote(m.sessionDir + "/" + sshIdentityEnvName)
	env := "if [ -f " + p + " ]; then set -a; . " + p + "; set +a; fi\n"
	if agent == tmux.ProgramClaude {
		return env + `store="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"` + "\n"
	}
	return env + `store="${CODEX_HOME:-$HOME/.codex}"` + "\n"
}

// carryInstallScript extracts the archive on stdin into a scratch directory of
// its own inside $store, proves every file identical there against the
// manifest, refuses if the store already holds a different file at any path,
// then copies the rest in without replacing anything, the transcript last, and
// proves the installed transcript again. Its text is fixed whatever is carried: the paths
// and blob ids travel in the manifest, the conversation in the archive.
const carryInstallScript = `set -e; umask 077
mkdir -p "$store"
tmp=$(mktemp -d "$store/.af-move-carry.XXXXXX"); trap 'rm -rf "$tmp"' EXIT
tar -xf - -C "$tmp"
m="$tmp/manifest"
cut -d' ' -f1 "$m" > "$tmp/want"
(cd "$tmp/files" && cut -d' ' -f2- "$m" | git hash-object --stdin-paths) > "$tmp/got"
cmp -s "$tmp/want" "$tmp/got" || { echo "a carried file differs on arrival; nothing was installed" >&2; exit 1; }
while read -r blob path; do
  if [ -e "$store/$path" ] && [ "$(git hash-object -- "$store/$path")" != "$blob" ]; then
    echo "the sandbox's store already holds a different $path; nothing was overwritten or installed" >&2; exit 1
  fi
done < "$m"
last=$(tail -n 1 "$m"); t=${last#* }
mv "$tmp/files/$t" "$tmp/transcript"
cp -Rpn "$tmp/files/." "$store/"
mkdir -p "$(dirname "$store/$t")"
[ -e "$store/$t" ] || mv -n "$tmp/transcript" "$store/$t"
[ "$(git hash-object -- "$store/$t")" = "${last%% *}" ] || { echo "the installed transcript does not match" >&2; exit 1; }
`

// WithMoveConversation is the destination row with conv pinned on its agent
// tab, so the launch resumes it: only a carry proven installed is pinned.
func WithMoveConversation(d InstanceData, conv AgentConversationData) InstanceData {
	d.AgentConversation = cloneConversationData(&conv)
	d.Tabs = moveTabs(d.Tabs, "", &conv)
	return d
}

// RecordMoveHandoff appends the committed move to the agent tab's handoff
// ledger, with what became of the conversation, so 'af sessions get' answers
// it after the move.
func (i *Instance) RecordMoveHandoff(rec *MoveRecord, toBackend, headSHA string, conv HandoffConversation) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.Tabs) == 0 || rec == nil {
		return
	}
	agent := i.currentAgentNameLocked()
	var from AgentConversationData
	if rec.Conversation != nil {
		from = rec.Conversation.withoutRepairStamp()
	}
	if strings.TrimSpace(from.Agent) == "" {
		from.Agent = agent
	}
	i.Tabs[0].Handoffs = append(i.Tabs[0].Handoffs, AgentHandoff{
		From: from, To: agent, FromAccount: i.Account, ToAccount: i.Account, At: time.Now(),
		HeadSHA: strings.TrimSpace(headSHA), Reason: HandoffReasonMove,
		FromBackend: rec.Source.BackendType, ToBackend: toBackend, Conversation: conv,
	})
	i.touchLocked()
}

// ConversationResumableForLaunch is this host's verdict on whether its store
// can resume conv for this instance's launch: the in-sandbox agent-server's
// answer to a move that carried it (#8656).
func (i *Instance) ConversationResumableForLaunch(conv AgentConversationData) bool {
	i.mu.RLock()
	program := i.Program
	i.mu.RUnlock()
	return i.conversationResumableHere(program, i.GetWorktreePath(), conv)
}

func (i *Instance) noteLaunchResumable(v *bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.launchResumable = v
}

// LaunchConversationResumable reports the last remote launch's verdict on the
// conversation it was sent; answered is false when the server gave none.
func (i *Instance) LaunchConversationResumable() (resumable, answered bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if i.launchResumable == nil {
		return false, false
	}
	return *i.launchResumable, true
}

// SetLaunchResumableForTest sets the last launch's verdict, for daemon tests
// that cannot run an in-sandbox launch.
func (i *Instance) SetLaunchResumableForTest(v *bool) { i.noteLaunchResumable(v) }
