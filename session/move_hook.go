package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/afhome"
	"github.com/sachiniyer/agent-factory/move"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// Moving a local session to a provision_cmd hook sandbox (#8656 PR 2). The
// daemon owns the order (move.Run); these are the session-side effects, each
// reusing the path a hook create, restore or relaunch already takes.

// moveWorktreeSubdir is where a move creates the session's linked worktree
// inside the sandbox's session dir, beside the clone it is checked out from.
const moveWorktreeSubdir = "worktree"

// MoveProvision is what a move hands the hook runtime.
type MoveProvision struct {
	// Snapshot is the stopped source's snapshot: its bundle seeds the clone,
	// and its overlay makes the new worktree hold the uncommitted work.
	Snapshot *move.Snapshot
	// RecordCleanup persists the sandbox's cleanup identity before
	// provision_cmd runs; an error refuses the provision before it creates
	// anything.
	RecordCleanup func(*RuntimeCleanupData) error
}

// MoveSandbox is a hook sandbox provisioned for a move: its agent-server runs
// over the overlaid worktree, and no agent has been started in it.
type MoveSandbox struct {
	res      ProvisionResult
	shell    sandboxShell
	worktree string
	creds    SandboxCredentials
	// accountScoped: the agent reads the account scope under the session dir.
	accountScoped bool
	// program is the command the destination launch runs (program_overrides
	// applied), whose command-local assignments determine the store the
	// launched agent reads — the same model the source side's carrySourceHome
	// applies.
	program string
}

// Reap removes the sandbox and anything running in it through delete_cmd, and
// once that is confirmed revokes the callback credential minted for it.
func (m *MoveSandbox) Reap() error {
	if m.res.Teardown != nil {
		if err := m.res.Teardown(); err != nil {
			return err
		}
	}
	if m.creds != nil {
		m.creds.Revoke()
	}
	return nil
}

// Cleanup is the provisioned sandbox's full cleanup identity — what the record
// and the row in the destination's shape carry from move.PhaseStarting on.
func (m *MoveSandbox) Cleanup() *RuntimeCleanupData {
	if p, ok := m.res.Backend.(runtimeCleanupProvider); ok {
		return p.runtimeCleanupData()
	}
	return nil
}

// Worktree is the session's worktree path on the sandbox.
func (m *MoveSandbox) Worktree() string { return m.worktree }

// RunInWorktree runs script in the sandbox's worktree and returns its stdout.
func (m *MoveSandbox) RunInWorktree(script string) (string, error) {
	out, err := m.shell.Run(sshProvisionStepTimeout, "cd "+shellQuote(m.worktree)+" && { "+script+"\n}", nil, false)
	return string(out), err
}

// ProvisionMoveSandbox provisions this local session's provision_cmd hook
// sandbox, seeded from mp.Snapshot rather than a fresh clone (#8656). The spec
// is the one a hook re-provision builds — same program, branch, passthrough,
// creator stamps and account licence — so a moved session is provisioned
// exactly as a created one. On error the runtime has already tried to reap what
// it created; the caller reaps again by the recorded identity, since delete_cmd
// tolerates a sandbox that is gone.
func (i *Instance) ProvisionMoveSandbox(mp MoveProvision) (*MoveSandbox, error) {
	snap := mp.Snapshot
	i.mu.RLock()
	passthrough, err := configuredSessionEnvPassthrough(i.sessionEnvPassthrough)
	spec := ProvisionSpec{
		RepoRoot:               i.Path,
		Title:                  i.Title,
		Program:                moveDestinationProgram(i.Program),
		CloneURL:               originRemoteURL(i.Path),
		Branch:                 snap.Branch,
		Host:                   i.Host,
		SessionEnvPassthrough:  passthrough,
		OperatorCreated:        i.createdByOperator,
		CreatorAccountEligible: i.creatorAccountEligible,
		SeedBundlePath:         snap.BundlePath,
		SeedRefs:               []string{"refs/heads/" + snap.Branch, snap.Ref},
		MoveOverlay:            snap.OverlayCommand(),
		RecordHookCleanup:      mp.RecordCleanup,
	}
	accountName, creds := i.Account, i.sandboxCreds
	i.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	spec.GitUserName, spec.GitUserEmail = operatorGitIdentity(spec.RepoRoot)
	if spec.AgentPolicy, err = agentPolicyFor(spec.RepoRoot, nil); err != nil {
		return nil, err
	}
	if strings.TrimSpace(accountName) != "" {
		if err := MoveAccountRefusal(i.Path, accountName); err != nil {
			return nil, err
		}
		if spec.Account, err = selectAccountInNamespace(i.AccountAgent(), accountName); err != nil {
			return nil, fmt.Errorf("the session's account %q cannot be carried: %w", accountName, err)
		}
	}
	rt, err := ResolveRuntime(BackendHook)
	if err != nil {
		return nil, err
	}
	cred := mintForProvision(&spec, BackendHook, creds)
	res, err := rt.Provision(spec)
	if err != nil {
		if cred.Granted() && creds != nil {
			creds.Revoke()
		}
		return nil, err
	}
	if res.CallbackUnavailable == "" {
		res.CallbackUnavailable = cred.UnavailableReason
	}
	if rerr := revalidateAfterProvision(cred); rerr != nil {
		if creds != nil {
			creds.Revoke()
		}
		res.CallbackUnavailable = rerr.Error()
	}
	hb, ok := res.Backend.(*HookBackend)
	if !ok || hb.sandbox == nil {
		ms := &MoveSandbox{res: res, creds: creds}
		return nil, errors.Join(fmt.Errorf("the hook runtime did not provision through provision_cmd"), ms.Reap())
	}
	return &MoveSandbox{res: res, shell: hb.sandbox, worktree: hb.sandbox.sessionDir + "/" + moveWorktreeSubdir, creds: creds,
		accountScoped: spec.Account.Dir != "", program: moveSandboxProgram(hb, spec.Program)}, nil
}

// moveSandboxProgram is the command the sandbox's launch runs: the hook's
// resolved program, with program_overrides applied, else the spec's. A store
// relocated in program_overrides is the carry's to follow too (#8765).
func moveSandboxProgram(hb *HookBackend, specProgram string) string {
	if p := strings.TrimSpace(hb.resolvedProgram); p != "" {
		return p
	}
	return specProgram
}

// MoveAccountRefusal is why an account-scoped session in repoRoot cannot move to
// a provision_cmd hook sandbox, or nil when it can: the project must license
// carrying an account there, or the move would run the session on another
// identity while its row still names this one.
func MoveAccountRefusal(repoRoot, accountName string) error {
	_, carried, err := accountCarriedHost(BackendHook, repoRoot, "")
	if err != nil {
		return fmt.Errorf("the session runs under account %q, and whether this project lets a hook sandbox carry it could not be read: %w", accountName, err)
	}
	if !carried {
		return fmt.Errorf("the session runs under account %q, but this project does not let provision_cmd hook sandboxes carry an account; set hook_credentials.agent (`af config set hook_credentials.agent true --project %s`) or move it without an account", accountName, shellQuote(repoRoot))
	}
	return nil
}

// HookMoveRefusal is why repoRoot's sessions cannot move to a hook sandbox, or
// nil: only the provision_cmd contract lets af seed the sandbox's workspace and
// run its agent-server; a launch_cmd script owns both.
func HookMoveRefusal(repoRoot string) error {
	resolved, err := resolveRepoConfig(repoRoot)
	if err != nil {
		return fmt.Errorf("the project's config could not be read: %w", err)
	}
	return HookMoveConfigRefusal(resolved)
}

// HookMoveConfigRefusal is HookMoveRefusal for a config already resolved —
// the backend catalog's, so it reads nothing.
func HookMoveConfigRefusal(resolved *config.ResolvedConfig) error {
	if resolved == nil || resolved.RemoteHooks == nil {
		return fmt.Errorf("this project configures no remote_hooks, so there is no hook sandbox to move to")
	}
	if err := resolved.RemoteHooks.Validate(); err != nil {
		return fmt.Errorf("this project's remote_hooks are invalid: %w", err)
	}
	if !resolved.RemoteHooks.UsesProvisionCmd() {
		return fmt.Errorf("this project's hooks use launch_cmd, whose script starts the agent-server itself, so af cannot seed the sandbox with the session's work; a move needs provision_cmd")
	}
	return nil
}

// moveDestinationProgram is the source's program without a Claude conversation
// selector (--resume, --session-id, --continue): that conversation is not in
// the new sandbox, so the agent would exit at launch. The record keeps the
// program as it was, for a rollback.
func moveDestinationProgram(program string) string {
	return tmux.ClaudeProgramWithoutConversationSelector(program)
}

// MoveProgramRefusal is why the program a session in repoRoot launches cannot
// start fresh in a sandbox, or nil: a conversation selector that is not a
// Claude one on the row itself — a `codex resume <id>`, or any selector a
// program_overrides entry adds — cannot be stripped without changing what the
// operator configured, so the move names it instead.
func MoveProgramRefusal(repoRoot, program string) error {
	resolved, err := resolveRepoConfig(repoRoot)
	if err != nil {
		return fmt.Errorf("the project's config could not be read: %w", err)
	}
	launch := config.ResolveProgram(&resolved.Config, moveDestinationProgram(program))
	if args := tmux.ConversationSelectorArgs(launch); len(args) > 0 {
		return fmt.Errorf("its program pins the conversation %q, which the sandbox does not have; remove it from the program (or program_overrides) and move again", strings.Join(args, " "))
	}
	return nil
}

// NewMoveRecord is the record a move from local to `to` starts with: the
// source's worktree, agent tmux session, program and conversation, read from
// data before anything changes.
func NewMoveRecord(data InstanceData, to string, now time.Time) *MoveRecord {
	w := data.Worktree
	rec := &MoveRecord{
		Phase:       move.PhaseStopping,
		StartedAt:   now,
		Source:      MoveEndpoint{BackendType: "local", Worktree: &w, TmuxName: data.TmuxName},
		Destination: MoveEndpoint{BackendType: to},
		Program:     data.Program,
	}
	if data.AgentConversation != nil {
		c := *data.AgentConversation
		rec.Conversation = &c
	}
	return rec
}

// MoveDestinationData is the row in the destination's shape (#8656): the hook
// sandbox's backend and cleanup identity, no local worktree or tmux binding, and
// a fresh conversation (carrying it is PR 3). Everything that addresses the
// session — id, title, parent, mailbox, tasks — is the same row. It is what is
// stored from move.PhaseStarting on, so an older af that drops the record knows
// only the destination.
func MoveDestinationData(src InstanceData, cleanup *RuntimeCleanupData, rec *MoveRecord) InstanceData {
	d := src
	d.BackendType = "remote"
	d.Program = moveDestinationProgram(src.Program)
	d.Worktree = GitWorktreeData{}
	d.TmuxName = ""
	d.AgentConversation = nil
	d.RuntimeCleanup = cleanup.clone()
	d.RuntimeProgram, d.RuntimePID, d.RuntimeStartID = "", 0, 0
	d.RuntimeServerSocket, d.RuntimeServerPID, d.RuntimeServerStartID = "", 0, 0
	d.RuntimeServerSessionID, d.RuntimeServerPIDNS = "", ""
	d.CaptureRuntimePID, d.CaptureRuntimeStartID = 0, 0
	d.Tabs = moveTabs(src.Tabs, "", nil)
	d.Move = cloneMoveRecord(rec)
	return d
}

// MoveSourceData is the row back in the source's shape, rebuilt from the
// record alone: what a restarted daemon rolls a move back to once the
// destination is confirmed gone.
func MoveSourceData(dst InstanceData, rec *MoveRecord) InstanceData {
	d := dst
	d.BackendType = rec.Source.BackendType
	d.Worktree = GitWorktreeData{}
	if rec.Source.Worktree != nil {
		d.Worktree = *rec.Source.Worktree
	}
	d.TmuxName = rec.Source.TmuxName
	// A sandbox source (a move back to local, #8656) comes back with its
	// cleanup identity; a local one has none.
	d.RuntimeCleanup = rec.Source.RuntimeCleanup.clone()
	d.Program = rec.Program
	d.AgentConversation = cloneConversationData(rec.Conversation)
	d.Tabs = moveTabs(dst.Tabs, rec.Source.TmuxName, rec.Conversation)
	d.Move = cloneMoveRecord(rec)
	return d
}

func cloneConversationData(c *AgentConversationData) *AgentConversationData {
	if c == nil {
		return nil
	}
	v := *c
	return &v
}

// moveTabs rebinds the agent tab to tmuxName and conv; the other tabs a move
// admits (external web tabs) carry over unchanged.
func moveTabs(tabs []TabData, tmuxName string, conv *AgentConversationData) []TabData {
	out := append([]TabData(nil), tabs...)
	for k := range out {
		if out[k].Kind == TabKindAgent {
			out[k].TmuxName = tmuxName
			out[k].Conversation = cloneConversationData(conv)
		}
	}
	return out
}

// BindMoveSandbox installs the provisioned sandbox's live wiring on an instance
// built from MoveDestinationData, replacing the inert handle the load rebuilt
// from the cleanup identity.
func (i *Instance) BindMoveSandbox(m *MoveSandbox) error { return i.bindProvisionResult(m.res) }

// SetMove records the move's state on the row; nil clears it.
func (i *Instance) SetMove(r *MoveRecord) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.move = cloneMoveRecord(r)
	i.touchLocked()
}

// MoveOwnsDestination reports whether a backend move that has not committed is
// recorded on the row (#8656). Until it commits, only the move's recovery may
// touch the destination: recovery may already have decided to reap it, so a
// reattach or a resume_cmd that revived it could leave a live sandbox beside
// the relaunched source, with the record — the only pointer to it — cleared.
// A phase this af does not know counts as uncommitted. A committed move's
// destination is the session's runtime, and is reattached like any other.
func (i *Instance) MoveOwnsDestination() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	// Only a sandbox destination: in a move back to local the sandbox is the
	// source, which a restart reattaches and the rollback relaunches.
	return i.move != nil && i.move.Phase.Base() != move.PhaseCommitted && i.move.Destination.BackendType != "local"
}

// errMoveOwnsDestination is the refusal of every path that would wake or bind
// the destination of an uncommitted move.
var errMoveOwnsDestination = errors.New("a backend move that has not committed owns this sandbox; only its recovery may touch it")

// Move returns a copy of the row's move record, or nil.
func (i *Instance) Move() *MoveRecord {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return cloneMoveRecord(i.move)
}

// StopAgentForMove stops the local agent and returns only once its exit is
// confirmed — the W7.1 relaunch's stop, without the respawn. The worktree is
// kept.
func (i *Instance) StopAgentForMove() error {
	if _, ok := i.currentBackend().(*LocalBackend); !ok {
		return fmt.Errorf("session %q has no local runtime to stop", i.Title)
	}
	i.mu.RLock()
	ts := i.tmuxLocked()
	i.mu.RUnlock()
	if ts == nil {
		return fmt.Errorf("session %q has no tmux binding", i.Title)
	}
	alive, err := i.AgentServer().Alive()
	if err != nil {
		return fmt.Errorf("cannot tell whether %q's agent is running: %w", i.Title, err)
	}
	return i.stopAgentForMoveWith(ts, alive)
}

// stopAgentForMoveWith is the stop with its tmux session injected: it closes
// the agent's tmux session and returns only when nothing of it is left, so
// nothing of the source's runtime survives into the commit.
func (i *Instance) stopAgentForMoveWith(ts paneStopper, alive bool) error {
	if err := confirmAgentStopped(i.Title, ts, alive); err != nil {
		return err
	}
	i.noteAgentRuntimeReplaced()
	return nil
}

// ResumeAgentAfterMove relaunches the local agent a move stopped, in its
// untouched worktree, through the respawn a relaunch uses (its recorded
// conversation is resumed by the same rewrite).
func (i *Instance) ResumeAgentAfterMove() error {
	b, ok := i.currentBackend().(*LocalBackend)
	if !ok {
		return fmt.Errorf("session %q has no local runtime to relaunch", i.Title)
	}
	return b.Respawn(i)
}

// ReapMoveDestination reaps a move's destination by its recorded cleanup
// identity alone — the restart's rollback, and a kill's, when no live handle
// exists. delete_cmd stops when ctx is done, and the reap is then unconfirmed.
func ReapMoveDestination(ctx context.Context, title string, e MoveEndpoint) error {
	if e.RuntimeCleanup == nil {
		return nil
	}
	backend, teardown, err := restoreRuntimeCleanup(title, e.BackendType, e.RuntimeCleanup)
	if err != nil {
		return err
	}
	if hb, ok := backend.(*HookBackend); ok && hb.provisioner != nil {
		hb.provisioner.reapCtx = ctx
	}
	if teardown == nil {
		// An identity is on record, so something may exist; no way to reap it
		// is not a confirmed reap.
		return fmt.Errorf("the recorded %s cleanup identity yields no teardown, so the sandbox cannot be confirmed gone", e.BackendType)
	}
	return teardown()
}

// ReleaseMovedWorktree releases a move's source worktree after the commit: it
// is moved aside to <worktree root>/.af-moved/<title>-<id> and detached there,
// so the branch is free for a later `git worktree add` and nothing in it is
// lost. Its files are not changed. When git refuses the move — a worktree that
// holds submodules — it is detached where it is. Either way the path it is left
// at is returned; an error means it could not even be detached.
func ReleaseMovedWorktree(w GitWorktreeData, title, id string) (string, error) {
	path := w.WorktreePath
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// A retry after a release that already moved it.
		if aside := movedAsidePath(w, title, id); dirExists(aside) {
			return aside, nil
		}
		return "", fmt.Errorf("the local worktree %s is gone", path)
	}
	aside := movedAsidePath(w, title, id)
	if err := afhome.MkdirAll(filepath.Dir(aside), 0o755); err == nil {
		if _, err := move.Git(w.RepoPath, "worktree", "move", path, aside); err == nil {
			path = aside
		}
	}
	if _, err := move.Git(path, "checkout", "-q", "--detach"); err != nil {
		return path, fmt.Errorf("detaching the local worktree at %s: %w", path, err)
	}
	return path, nil
}

func movedAsidePath(w GitWorktreeData, title, id string) string {
	return filepath.Join(filepath.Dir(w.WorktreePath), ".af-moved", Slugify(title)+"-"+id)
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
