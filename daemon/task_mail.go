package daemon

// Task mail delivery (#8235): a task run that resolves to "mail" — chosen,
// or the default for a target the pump can wake — stores its rendered prompt
// in the target session's af mailbox instead of typing it into the composer.
// The store's append is the whole receipt, so the run records
// TaskStatusMailed — never "sent", which claims pane evidence this path never
// gathers. The mail pump (mail_pump.go) wakes the recipient with one fixed
// line once it is idle with a provably empty composer.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/task"
)

// TaskStatusMailed is the run status of a mail-mode delivery: the prompt is
// durably stored as af mail for the target session. Its own head (no ':'),
// listed in sandboxRunStatusHeads like the sent-* heads.
const TaskStatusMailed = "mailed"

// taskMailRefusedLead opens every refusal to store a task's mail. The
// control socket flattens errors to text, so deliverTaskPromptRun keys on
// this lead to record a watch event's refusal as a failed run.
const taskMailRefusedLead = "task mail not stored"

// resolveTaskDelivery settles a task run's mode under the per-target lock
// (task.ResolveDelivery). The stored choice wins. With none, a run is mailed
// only to an existing session the pump can reach (mailWakeReachable: this
// machine, or a sandbox that serves composer frames and has a live af
// callback), not paused, whose running agent is the one a relaunch would
// start (program_overrides applied) and one the pump can wake. Any other
// target, a missing one and anything unknown resolve to prompt, the path
// that needs neither a callback nor a wake.
//
// A missing target is created with the prompt, as before the default: a
// session created without one waits on the pump's first nudge, and a fresh
// composer's hint is not provably empty in every theme, so that nudge could
// never come.
func (m *Manager) resolveTaskDelivery(repoID string, req DeliverPromptRequest, exists bool) string {
	if req.Deliver != "" {
		return task.CanonicalDeliver(req.Deliver)
	}
	if !exists {
		return task.DeliverPrompt
	}
	m.mu.Lock()
	inst := m.instances[daemonInstanceKey(repoID, req.Title)]
	m.mu.Unlock()
	// Only where the pump can read the composer with its cursor and the
	// session can read its mail (mailWakeReachable): this machine, or a
	// sandbox whose agent-server serves composer frames and that has a live
	// af callback (#8235). A paused sandbox is typed, as before the default:
	// the typed run resumes it, and mail alone never does.
	if inst == nil || !m.mailWakeReachable(inst) || inst.IsPaused() || inst.PauseTransitioning() {
		return task.DeliverPrompt
	}
	// The running agent, and the one a relaunch would start: both must agree,
	// so an override changed since launch is never guessed at.
	agent := inst.CurrentAgentName()
	if launchAgent(inst.Path, inst.Program) != agent {
		agent = ""
	}
	return resolveDefaultDelivery("", req.Title, agent, len(req.Prompt))
}

// taskCreateLandsOffBox reports whether auto-creating an explicit mail task's
// missing target would place it anywhere but this machine, or cannot say. It
// asks the same question the task's real create does, as a task
// (TaskOrigin), with the host trimmed as that create trims it: the task's
// --host, else the repo's backend, else local. A personal default_backend
// plays no part, because task creates never follow it (#8698).
func taskCreateLandsOffBox(req DeliverPromptRequest, workspace string) bool {
	kind, err := createBackendKind(CreateSessionRequest{Host: strings.TrimSpace(req.Host), TaskOrigin: true}, workspace)
	return err != nil || kind != session.BackendLocal
}

// launchAgent is the agent program launches in path's project once
// program_overrides is applied, or "" when the command is not a provable
// agent invocation. The inspection read records no config-load marker, so a
// per-run decision leaves no trace; a launch re-reads strictly.
func launchAgent(path, program string) string {
	program = trimProgramEnumIfBare(program)
	if program == "" {
		return ""
	}
	return session.HandoffEffectiveAgentsForPathInspection(path, []string{program})[program]
}

// taskMailUnreadable says why inst's agent cannot run af mail check against
// this daemon, or "" when it can. A local session reaches the daemon's socket.
// A session off this machine can only through the callback af recorded for
// it, so it needs a recorded callback ref the daemon still holds, and a live
// callback endpoint; docker and launch_cmd hook sessions record none.
func (m *Manager) taskMailUnreadable(inst *session.Instance) string {
	if inst.Capabilities().Workspace != session.WorkspaceRemote {
		return ""
	}
	if why := inst.CallbackUnavailable(); why != "" {
		return "it runs off this machine with no af callback (" + why + ")"
	}
	placement, ok := instancePushPlacement(inst)
	if !ok || placement.CallbackRef == "" {
		return "it runs off this machine and af recorded no callback for it"
	}
	if m.sandboxTokens.refFor(inst.ID) != placement.CallbackRef {
		return "its af callback is not registered with this daemon"
	}
	if why := m.callbackUnavailableReason(); why != "" {
		return "the daemon's callback endpoint is down (" + why + ")"
	}
	return ""
}

// taskMailUnreadableError is the refusal an explicit mail delivery gets for a
// target that cannot read it.
func taskMailUnreadableError(title, why string) error {
	return notAttempted(fmt.Errorf("%s: target session %q cannot read af mail: %s; use --deliver prompt for this task", taskMailRefusedLead, title, why))
}

// defaultTaskMailPayload stamps mail the default stored, so the pump applies
// the default's composer rule to it (isDefaultTaskMail); an explicit `mail`
// carries none.
func defaultTaskMailPayload(req DeliverPromptRequest) json.RawMessage {
	if req.deliverDefaulted {
		return taskMailDefaultPayload
	}
	return nil
}

// resolveDefaultDelivery is task.ResolveDelivery, a var so the daemon's older
// paste-path suites can keep their no-choice fixtures typing.
var resolveDefaultDelivery = task.ResolveDelivery

// deliverTaskMail is DeliverPrompt's mail branch, run under the per-target
// delivery lock. A missing target is auto-created first, the same way a
// prompt delivery creates it, but with NO initial prompt: the new session
// is told nothing at launch, and the pump's wake line reaches it once it
// is idle. The mail is stored after the create so a create that fails
// leaves no mail addressed to a session that never came to exist.
//
// A busy, attached or usage-limited target still gets its mail — storing
// disturbs nothing, and the pump decides when, or whether, to wake it.
func (m *Manager) deliverTaskMail(repoID, workspace string, req DeliverPromptRequest, exists bool) (string, session.InstanceData, error) {
	var created session.InstanceData
	if exists {
		if err := m.taskMailTargetRefusal(repoID, req.Title); err != nil {
			return "", session.InstanceData{}, err
		}
	}
	if !exists {
		// A session created off this machine cannot be known to get a callback
		// until it exists; creating it first would leave a prompt-less session
		// every later run refuses. Refuse before anything is made.
		if taskCreateLandsOffBox(req, workspace) {
			return "", session.InstanceData{}, taskMailUnreadableError(req.Title, "it would be created off this machine, where af cannot know it will get an af callback before it exists")
		}
		createReq := req
		createReq.Prompt = ""
		var err error
		created, err = m.createMissingPromptTarget(createReq)
		switch {
		case err == nil:
		case isConcurrentCreateErr(err):
			// Another creator holds the title: the mailbox is keyed by title,
			// so the mail can be stored as soon as that session is on record.
			if werr := m.waitForTargetSession(repoID, req.Title); werr != nil {
				return "", session.InstanceData{}, notAttempted(werr)
			}
			created = session.InstanceData{}
		case isMutationCommitted(err) && created.ID != "":
			// A committed auto-create keeps its row for inspection (#3357);
			// surface it, unmailed, exactly as the prompt path does.
			return createdTaskStatus(created), created, err
		default:
			return "", session.InstanceData{}, fmt.Errorf("failed to auto-create target session %q: %w", req.Title, err)
		}
	}
	m.mu.Lock()
	inst := m.instances[daemonInstanceKey(repoID, req.Title)]
	m.mu.Unlock()
	if inst != nil {
		if why := m.taskMailUnreadable(inst); why != "" {
			return "", created, taskMailUnreadableError(req.Title, why)
		}
	}
	if err := m.storeTaskMail(repoID, req); err != nil {
		return "", created, err
	}
	return TaskStatusMailed, created, nil
}

// taskMailTargetRefusal refuses mail to a target the prompt path would refuse
// as not live — Lost, Dead or Archived, tearing down, or on record but not
// restorable — with the same notAttempted refusals, so the #8150 target-lost
// count, status and backoff apply and a watch event stays queued. Storing
// mail for such a target would record "mailed" on every run while nothing
// could ever read it. A usage-limited, busy or attached target is NOT
// refused: it can read its mail once it is free.
func (m *Manager) taskMailTargetRefusal(repoID, title string) error {
	key := daemonInstanceKey(repoID, title)
	m.mu.Lock()
	inst := m.instances[key]
	_, killing := m.killsInFlight[key]
	m.mu.Unlock()
	if killing {
		return notAttempted(tearingDownError{title: title})
	}
	if inst == nil {
		return notAttempted(targetNotRestorableError{title: title})
	}
	if inst.IsTearingDown() {
		return notAttempted(tearingDownError{title: title})
	}
	if err := promptTargetLivenessError(title, inst.GetLiveness()); err != nil {
		return notAttempted(err)
	}
	return nil
}

// storeTaskMail appends the task's mail and wakes any CheckMail waiting on
// the project. A refusal — the 64 KiB body bound, the unhandled cap, a
// malformed address — stored nothing and is tagged notAttempted, so a watch
// event keeps its rate slot refunded and stays in the replay queue.
func (m *Manager) storeTaskMail(repoID string, req DeliverPromptRequest) error {
	if req.TaskID == "" {
		return notAttempted(fmt.Errorf("%s: a mail-mode delivery needs its task id", taskMailRefusedLead))
	}
	// The store accepts human as a recipient; a task must never mail the
	// operator's inbox in a session's name, whatever a hand-edited row holds.
	if !mailAddressableTitle(req.Title) {
		return notAttempted(fmt.Errorf("%s: target session %q cannot own an af mailbox", taskMailRefusedLead, req.Title))
	}
	box, err := m.mailStoreFor(repoID)
	if err != nil {
		return notAttempted(fmt.Errorf("%s: %w", taskMailRefusedLead, err))
	}
	_, err = box.store.Append(mail.Message{
		From:       "task:" + req.TaskID,
		To:         req.Title,
		Recipients: []string{req.Title},
		Type:       mail.TypeMessage,
		Subject:    req.MailSubject,
		Body:       req.Prompt,
		Payload:    defaultTaskMailPayload(req),
	})
	if err != nil && !errors.Is(err, mail.ErrDurabilityUnconfirmed) {
		return notAttempted(fmt.Errorf("%s for target session %q: %w", taskMailRefusedLead, req.Title, err))
	}
	if err != nil {
		// The record landed and is indexed; only its fsync failed. It is
		// stored as far as every reader can tell, so the run is mailed.
		log.WarningLog.Printf("task %s: mail to %q stored but its fsync failed: %v", req.TaskID, req.Title, err)
	}
	m.mailSignal(repoID)
	return nil
}

// isTaskMailRefusal reports whether a delivery error is a refusal to store a
// task's mail — matched on the lead because the control socket flattens the
// error to text.
func isTaskMailRefusal(err error) bool {
	return err != nil && strings.Contains(err.Error(), taskMailRefusedLead)
}
