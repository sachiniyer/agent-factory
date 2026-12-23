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
	"slices"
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
	files, err := writeCarryTar(stage, tarPath, rename, rename(c.transcript))
	if err != nil {
		return AgentConversationData{}, err
	}
	f, err := os.Open(tarPath)
	if err != nil {
		return AgentConversationData{}, err
	}
	defer f.Close()
	if out, err := m.shell.Run(sshProvisionStepTimeout, m.carryScript(c.agent, files), f, true); err != nil {
		return AgentConversationData{}, fmt.Errorf("it could not be installed in the sandbox: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return mc.conv, nil
}

// carryFile is one file of a carry and its git blob id.
type carryFile struct{ rel, blob string }

// writeCarryTar archives every regular file under stage, renamed, and returns
// them with their blob ids, transcript last: it is the file whose arrival makes
// the conversation resumable, so it is installed only after the rest.
func writeCarryTar(stage, tarPath string, rename func(string) string, transcript string) ([]carryFile, error) {
	out, err := os.OpenFile(tarPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	tw := tar.NewWriter(out)
	var files []carryFile
	err = filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name := rename(filepath.ToSlash(rel))
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
		sum := sha1.New() //nolint:gosec // git's blob id
		_, _ = io.WriteString(sum, fmt.Sprintf("blob %d\x00", len(data)))
		sum.Write(data)
		files = append(files, carryFile{rel: name, blob: hex.EncodeToString(sum.Sum(nil))})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("staging the conversation: %w", err)
	}
	last := slices.IndexFunc(files, func(f carryFile) bool { return f.rel == transcript })
	if last < 0 {
		return nil, fmt.Errorf("staging the conversation: the transcript was not staged")
	}
	files = append(append(files[:last:last], files[last+1:]...), files[last])
	return files, tw.Close()
}

// carryScript extracts the archive on stdin into a scratch directory inside the
// store, proves every file identical there, then moves each into place,
// transcript last, and proves the installed transcript again. It names paths
// and blob ids only: the conversation itself arrives on stdin.
func (m *MoveSandbox) carryScript(agent string, files []carryFile) string {
	var b strings.Builder
	b.WriteString("set -e; umask 077\n")
	switch {
	case m.accountScoped:
		b.WriteString("store=" + shellQuote(m.sessionDir+"/"+sshAccountSubdir) + "\n")
	case agent == tmux.ProgramClaude:
		// The agent-server's own environment: the identity file it sources.
		b.WriteString(m.sourceIdentity() + `store="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"` + "\n")
	default:
		b.WriteString(m.sourceIdentity() + `store="${CODEX_HOME:-$HOME/.codex}"` + "\n")
	}
	b.WriteString(`tmp="$store/.af-move-carry"; trap 'rm -rf "$tmp"' EXIT
rm -rf "$tmp"; mkdir -p "$tmp"; tar -xf - -C "$tmp"
check() { [ "$(git hash-object -- "$1")" = "$2" ] || { echo "a carried file differs on arrival" >&2; exit 1; }; }
`)
	for _, f := range files {
		b.WriteString(`check "$tmp"/` + shellQuote(f.rel) + " " + f.blob + "\n")
	}
	for _, f := range files {
		q := shellQuote(f.rel)
		b.WriteString(`mkdir -p "$(dirname "$store"/` + q + `)"; mv -f "$tmp"/` + q + ` "$store"/` + q + "\n")
	}
	last := files[len(files)-1]
	b.WriteString(`check "$store"/` + shellQuote(last.rel) + " " + last.blob + "\n")
	return b.String()
}

func (m *MoveSandbox) sourceIdentity() string {
	p := shellQuote(m.sessionDir + "/" + sshIdentityEnvName)
	return "if [ -f " + p + " ]; then set -a; . " + p + "; set +a; fi\n"
}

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
