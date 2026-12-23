package daemon

// Task mail delivery (#8235): a task run that resolves to "mail" — chosen,
// or the default for a target the pump can wake — stores its rendered prompt
// in the target session's af mailbox instead of typing it into the composer.
// The store's append is the whole receipt, so the run records
// TaskStatusMailed — never "sent", which claims pane evidence this path never
// gathers. The mail pump (mail_pump.go) wakes the recipient with one fixed
// line once it is idle with a provably empty composer.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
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
// (task.ResolveDelivery): the stored choice, or — with none — mail only when
// the target's agent is one the pump can wake. The agent is the live target's,
// or for a missing target the one its auto-create would launch. Anything
// unknown resolves to prompt, the path that needs no wake.
func (m *Manager) resolveTaskDelivery(repoID string, req DeliverPromptRequest, exists bool) string {
	if req.Deliver != "" {
		return task.CanonicalDeliver(req.Deliver)
	}
	agent := ""
	if exists {
		m.mu.Lock()
		inst := m.instances[daemonInstanceKey(repoID, req.Title)]
		m.mu.Unlock()
		if inst != nil {
			agent = inst.CurrentAgentName()
		}
	} else {
		program := req.Program
		if strings.TrimSpace(program) == "" {
			program, _ = defaultProgramFor(m.Config().DefaultProgram, req.RepoPath)
		}
		agent = tmux.DetectAgentFromCommand(program)
	}
	return resolveDefaultDelivery("", req.Title, agent, len(req.Prompt))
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
func (m *Manager) deliverTaskMail(repoID string, req DeliverPromptRequest, exists bool) (string, session.InstanceData, error) {
	var created session.InstanceData
	if exists {
		if err := m.taskMailTargetRefusal(repoID, req.Title); err != nil {
			return "", session.InstanceData{}, err
		}
	}
	if !exists {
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
