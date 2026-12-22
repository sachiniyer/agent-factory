package daemon

// The mail pump (#8235 "Waking", scoped to task mail): mail a task stores in
// "mail" mode (task_mail.go) is pulled by the recipient with `af mail
// check`, so something has to tell an idle agent it has mail. On each status
// poll the pump looks at every live session with unhandled mail from a task:
//
//   - Nudge. When that mail includes messages not yet nudged for the
//     recipient, and the recipient is idle, not at a usage limit, has a
//     runtime, has no TUI attached or focused on it, carries no other
//     attention request, and its composer is PROVABLY empty, the pump types
//     one fixed line — never a message body — through the same guarded send
//     every automated delivery takes, with the checks repeated under the
//     session's op lock. One line covers all unread mail. Each covered
//     message is then marked nudged (durable, so a restart never re-nudges);
//     mail that arrives later may nudge again. A refused check types nothing
//     and the next poll looks again. There is no repeating nudge.
//   - Flag. Task mail still unhandled 30 minutes after its nudge — or 30
//     minutes after it was stored, when no nudge was ever possible — raises
//     the session's "needs you" attention, once per batch (the durable
//     flagged mark), so an ignored or ambiguous nudge never leaves mail
//     sitting silently. A session at a usage limit is already flagged by the
//     limit itself and is not raised twice. The request is not cleared by the
//     agent working; it clears when the flagged mail is handled (or the user
//     dismisses it).
//
// Ordinary agent-to-agent mail never wakes or flags anything here: only mail
// from task:<id> senders, which only the daemon's mail-mode delivery stamps.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// taskMailAttentionAfter is how long task mail may sit unhandled after its
// nudge (or its arrival, when no nudge was possible) before the pump raises
// "needs you". The epic's 30 minutes (#8235, Waking).
var taskMailAttentionAfter = 30 * time.Minute

// mailPumpComposerEmpty proves the recipient's composer is empty through a
// non-consuming preview. A var so tests can stand in for a pane.
var mailPumpComposerEmpty = reportComposerProvableEmpty

// mailPumpSend is the guarded send the nudge types through. A var so tests
// can observe exactly what the pump would type without a tmux pane.
var mailPumpSend = func(m *Manager, req SendPromptRequest, guard func(*session.Instance, string) error) (session.PromptDeliveryStatus, error) {
	return m.sendPromptGuarded(req, guard)
}

// taskMailNudgeLine is the only text the pump ever types.
func taskMailNudgeLine(n int) string {
	if n == 1 {
		return "You have 1 new af message. Run: af mail check"
	}
	return fmt.Sprintf("You have %d new af messages. Run: af mail check", n)
}

// isTaskMail reports whether a message came from a task's mail-mode delivery.
func isTaskMail(msg mail.Message) bool {
	return strings.HasPrefix(msg.From, "task:")
}

// errMailPumpHeld is the guard's veto: nothing typed, look again next poll.
var errMailPumpHeld = errors.New("mail pump nudge held")

// startMailPump runs one pump pass in the background, at most one at a time:
// a nudge waits on a pane, and the status tick must not wait with it.
//
// The pass is a daemon-owned background mutation (launchBackgroundMutation):
// shutdown closes its admission and joins it inside the drain's bounded join,
// and the pass stands down at the next session once stop closes, so it never
// writes mail marks or attention after teardown. It is started only when a
// pass is owed — task mail some session has not handled, or a needs-you the
// pump raised that may now need clearing — so a daemon (or a test) with no
// task mail never runs one.
func (m *Manager) startMailPump() {
	if !m.Ready() || !m.taskMailPumpOwed() {
		return
	}
	if !m.mailPumpBusy.CompareAndSwap(false, true) {
		return
	}
	if !m.launchBackgroundMutation(func(stop <-chan struct{}) {
		defer m.mailPumpBusy.Store(false)
		m.pumpTaskMailUntil(stop)
	}) {
		m.mailPumpBusy.Store(false)
	}
}

// taskMailPumpOwed reports whether a pump pass has anything to do. It reads
// only mailboxes already open: the dispatch sweep, which runs just before on
// the same tick, opens every project's mailbox that exists on disk.
func (m *Manager) taskMailPumpOwed() bool {
	m.mailStores.mu.Lock()
	boxes := make([]*mailBox, 0, len(m.mailStores.boxes))
	for _, box := range m.mailStores.boxes {
		boxes = append(boxes, box)
	}
	m.mailStores.mu.Unlock()
	for _, box := range boxes {
		if box.store.AnyUnhandledFrom("task:") {
			return true
		}
	}
	// A request the pump raised clears on a pass once its mail is handled,
	// so the pass is owed while one is up even with no task mail left.
	m.mu.Lock()
	insts := make([]*session.Instance, 0, len(m.instances))
	for _, inst := range m.instances {
		if inst != nil {
			insts = append(insts, inst)
		}
	}
	m.mu.Unlock()
	for _, inst := range insts {
		if a := inst.Attention(); a != nil && a.Origin == session.AttentionOriginTaskMail {
			return true
		}
	}
	return false
}

// pumpTaskMail is one pass with no stop signal — the synchronous form tests
// drive directly.
func (m *Manager) pumpTaskMail() { m.pumpTaskMailUntil(nil) }

// pumpTaskMailUntil is one pass over every tracked session whose project has
// a mailbox on disk, standing down between sessions once stop closes. It
// never creates a mailbox: a project with no mail has nothing to pump.
func (m *Manager) pumpTaskMailUntil(stop <-chan struct{}) {
	if !m.Ready() {
		return
	}
	type target struct {
		repoID string
		inst   *session.Instance
	}
	var targets []target
	m.mu.Lock()
	for key, inst := range m.instances {
		if inst == nil {
			continue
		}
		rid, _ := splitDaemonInstanceKey(key)
		targets = append(targets, target{repoID: rid, inst: inst})
	}
	m.mu.Unlock()
	boxes := map[string]*mailBox{}
	for _, tg := range targets {
		select {
		case <-stop: // nil in the synchronous form: never ready
			return
		default:
		}
		box, seen := boxes[tg.repoID]
		if !seen {
			box = m.existingMailBox(tg.repoID)
			boxes[tg.repoID] = box
		}
		if box == nil {
			continue
		}
		m.pumpSessionMail(tg.repoID, box, tg.inst)
	}
}

// existingMailBox returns the project's mailbox only when one exists — open
// already, or a mail log on disk — so the pump never mints a directory.
func (m *Manager) existingMailBox(repoID string) *mailBox {
	if config.ValidateRepoID(repoID) != nil {
		return nil
	}
	m.mailStores.mu.Lock()
	box := m.mailStores.boxes[repoID]
	m.mailStores.mu.Unlock()
	if box != nil {
		return box
	}
	home, err := config.GetConfigDir()
	if err != nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(home, "mail", repoID)); err != nil {
		return nil
	}
	box, err = m.mailStoreFor(repoID)
	if err != nil {
		log.WarningLog.Printf("mail pump: cannot open %q's mailbox: %v", repoID, err)
		return nil
	}
	return box
}

// pumpSessionMail runs the nudge, flag and settle steps for one session.
func (m *Manager) pumpSessionMail(repoID string, box *mailBox, inst *session.Instance) {
	title := inst.Title
	if !mailAddressableTitle(title) {
		return
	}
	all := box.store.Unhandled(title, mail.UnhandledFilter{})
	var taskMail, pending []mail.Message
	for _, msg := range all {
		if !isTaskMail(msg) {
			continue
		}
		taskMail = append(taskMail, msg)
		if _, nudged := msg.NudgedAt[title]; !nudged {
			pending = append(pending, msg)
		}
	}
	if len(pending) > 0 {
		if inst.IsPaused() || inst.PauseTransitioning() {
			m.wakePausedForTaskMail(repoID, inst, pending[len(pending)-1].ID)
		} else if m.nudgeTaskMail(repoID, box, inst, len(all), pending) {
			// Re-read after a nudge: the snapshot above predates the
			// NudgedAt marks just written, and judging the batch on its
			// arrival time would flag a session the moment it came back
			// from a long limit park, skipping the window a nudge owes it.
			taskMail = taskMail[:0]
			for _, msg := range box.store.Unhandled(title, mail.UnhandledFilter{}) {
				if isTaskMail(msg) {
					taskMail = append(taskMail, msg)
				}
			}
		}
	}
	m.flagTaskMail(repoID, box, inst, taskMail)
	m.settleTaskMailAttention(repoID, box, inst)
}

// taskMailNudgeHeld names the first condition that forbids typing into the
// recipient right now, or "" when every condition holds. It runs once as a
// cheap pre-check and again as the send guard, under the op lock.
func (m *Manager) taskMailNudgeHeld(repoID string, inst *session.Instance) string {
	if !inst.Started() {
		return "no runtime"
	}
	// A paused sandbox has no pane to read: the preview would fail against
	// it on every poll. wakePausedForTaskMail owns that case.
	if inst.IsPaused() || inst.PauseTransitioning() {
		return "its sandbox is idle-paused"
	}
	view := inst.LifecycleView()
	if view.Liveness == session.LiveLimitReached {
		return "at a usage limit"
	}
	if view.Activity() != session.ActivityIdle {
		return "not idle"
	}
	if m.isPollPaused(repoID, inst.Title, inst.ID) {
		return "a TUI is attached or focused"
	}
	// An open af ask question does not hold the nudge: it is non-blocking by
	// design, so the agent keeps working — and goes idle — while it waits,
	// possibly for days. The nudge is daemon automation (TaskOrigin), which
	// never clears attention, and only `af ask` answers a question. A dialog
	// hold or the agent's own request is a session waiting on the user in its
	// pane: typing there would answer it, so those still hold.
	if a := inst.Attention(); a != nil && a.Origin != session.AttentionOriginTaskMail && a.QuestionID() == "" {
		return "it is waiting on another attention request"
	}
	if !mailPumpComposerEmpty(inst) {
		return "its composer is not provably empty"
	}
	return ""
}

// mailPumpWake is the wake a paused target gets: the daemon-owned background
// resume (kickRemoteAwake), the same ensureRemoteAwake a typed prompt runs
// before it transports. A var so tests can count the kicks.
var mailPumpWake = func(m *Manager, repoID string, inst *session.Instance) {
	m.kickRemoteAwake(repoID, inst)
}

// wakePausedForTaskMail wakes an idle-paused sandbox once per batch of new
// task mail: newest is the newest un-nudged message, and the kick is spent on
// it whether the resume then succeeds or fails, so a failing wake is never
// retried on every status poll — only newer mail kicks again (a daemon
// restart forgets the memory and allows one more). Once awake, the next poll
// nudges through the ordinary checks; a wake that never lands leaves the mail
// stored for the 30-minute flag.
func (m *Manager) wakePausedForTaskMail(repoID string, inst *session.Instance, newest string) {
	switch inst.GetLiveness() {
	case session.LiveLimitReached, session.LiveLost, session.LiveDead, session.LiveArchived:
		return
	}
	if inst.UserKilled() || inst.IsTearingDown() {
		return
	}
	key := daemonInstanceKey(repoID, inst.Title)
	m.mu.Lock()
	if m.mailPumpWoke == nil {
		m.mailPumpWoke = map[string]string{}
	}
	if m.mailPumpWoke[key] == newest {
		m.mu.Unlock()
		return
	}
	m.mailPumpWoke[key] = newest
	m.mu.Unlock()
	log.InfoLog.Printf("mail pump: waking idle-paused %q for new af mail from a task", inst.Title)
	mailPumpWake(m, repoID, inst)
}

// nudgeTaskMail types the wake line when every condition holds, then marks
// the pending mail nudged, and reports whether it marked any. total is all of
// the recipient's unhandled mail — what `af mail check` will return — so the
// line's count is honest.
func (m *Manager) nudgeTaskMail(repoID string, box *mailBox, inst *session.Instance, total int, pending []mail.Message) bool {
	if m.taskMailNudgeHeld(repoID, inst) != "" {
		return false
	}
	guard := func(cur *session.Instance, rid string) error {
		if why := m.taskMailNudgeHeld(rid, cur); why != "" {
			return fmt.Errorf("%w: %s", errMailPumpHeld, why)
		}
		return nil
	}
	status, err := mailPumpSend(m, SendPromptRequest{
		ID: inst.ID, Title: inst.Title, RepoID: repoID,
		Prompt: taskMailNudgeLine(total), TaskOrigin: true,
	}, guard)
	switch {
	case err != nil && (errors.Is(err, errNotAttempted) || isNotAttemptedErr(err)):
		return false // nothing was typed: a later poll tries again
	case err == nil && status == session.PromptNotDelivered:
		return false // proven not to have arrived: safe to try again
	}
	if err != nil {
		// Ambiguous: the line may have landed. Mark it nudged anyway — a
		// doubled nudge is harmless, a loop is not — and let the attention
		// window catch mail the agent never picks up.
		log.WarningLog.Printf("mail pump: nudge to %q may not have landed: %v", inst.Title, err)
	} else {
		log.InfoLog.Printf("mail pump: nudged %q about %d unread af message(s) (%s)", inst.Title, total, status)
	}
	for _, msg := range pending {
		if merr := box.store.MarkNudged(msg.ID, inst.Title); merr != nil && !errors.Is(merr, mail.ErrDurabilityUnconfirmed) {
			log.WarningLog.Printf("mail pump: cannot record the nudge for %s to %q: %v", msg.ID, inst.Title, merr)
		}
	}
	return true
}

// taskMailOverdue reports whether a message has waited past the attention
// window: measured from its nudge, or from its arrival when it was never
// nudged.
func taskMailOverdue(msg mail.Message, recipient string, now time.Time) bool {
	since := msg.CreatedAt
	if at, ok := msg.NudgedAt[recipient]; ok {
		since = at
	}
	return now.Sub(since) >= taskMailAttentionAfter
}

// flagTaskMail raises "needs you" for task mail left unhandled past the
// window, once per batch: the messages it covers are marked flagged, so a
// dismissed request or a restart never raises them again, while later mail
// that goes overdue is a new batch.
func (m *Manager) flagTaskMail(repoID string, box *mailBox, inst *session.Instance, taskMail []mail.Message) {
	title := inst.Title
	now := nowFunc()
	var overdue []mail.Message
	for _, msg := range taskMail {
		if _, flagged := msg.FlaggedAt[title]; flagged {
			continue
		}
		if taskMailOverdue(msg, title, now) {
			overdue = append(overdue, msg)
		}
	}
	if len(overdue) == 0 {
		return
	}
	// A limit-parked session already reads as blocked; raising would flag
	// it twice. The batch stays unflagged, so it is raised if the session
	// comes back and still has not read it.
	if inst.GetLiveness() == session.LiveLimitReached {
		return
	}
	key := daemonInstanceKey(repoID, title)
	opLock := m.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()
	m.mu.Lock()
	current := m.instances[key]
	m.mu.Unlock()
	if current != inst {
		return
	}
	if existing := inst.Attention(); existing != nil && existing.Origin != session.AttentionOriginTaskMail {
		// Already "needs you" for another reason — an open question, a dialog
		// hold, the agent's own request. That request is never replaced; the
		// batch stays unflagged and is raised once it clears. A question's
		// settle hands the flag over itself (settleAskAttention).
		return
	}
	reason := taskMailAttentionReason(len(taskMail))
	undo, err := inst.SetOwnedAttention(reason, session.AttentionOriginTaskMail, now)
	if err != nil {
		return // not live: lost, dead, archived, or at a usage limit
	}
	if !m.persistAttention(repoID, inst, undo, "raise") {
		return
	}
	log.InfoLog.Printf("mail pump: %q has %d af message(s) from tasks unread past %s; raised needs-you", title, len(overdue), taskMailAttentionAfter)
	for _, msg := range overdue {
		if merr := box.store.MarkFlagged(msg.ID, title); merr != nil && !errors.Is(merr, mail.ErrDurabilityUnconfirmed) {
			log.WarningLog.Printf("mail pump: cannot record the flag for %s to %q: %v", msg.ID, title, merr)
		}
	}
}

// noteMailFlagDisplaced sets (displaced=true) or consumes (false) the
// session's displaced-flag memory, returning what it held before.
func (m *Manager) noteMailFlagDisplaced(sessionID string, displaced bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	was := m.mailFlagDisplaced[sessionID]
	if displaced {
		if m.mailFlagDisplaced == nil {
			m.mailFlagDisplaced = map[string]bool{}
		}
		m.mailFlagDisplaced[sessionID] = true
	} else {
		delete(m.mailFlagDisplaced, sessionID)
	}
	return was
}

// flaggedTaskMailReason reports whether recipient still has unhandled task
// mail the pump flagged, with the reason its needs-you request carries.
func flaggedTaskMailReason(box *mailBox, recipient string) (string, bool) {
	taskMail, flagged := 0, false
	for _, msg := range box.store.Unhandled(recipient, mail.UnhandledFilter{}) {
		if !isTaskMail(msg) {
			continue
		}
		taskMail++
		if _, ok := msg.FlaggedAt[recipient]; ok {
			flagged = true
		}
	}
	return taskMailAttentionReason(taskMail), flagged
}

// taskMailAttentionReason is the needs-you text for n unread task messages.
func taskMailAttentionReason(n int) string {
	return fmt.Sprintf("%d af message(s) from tasks unread for %s — run af mail check", n, taskMailAttentionAfter)
}

// settleTaskMailAttention clears the pump's own "needs you" once no flagged
// task mail is left unhandled — the mail was handled. It never touches a
// request another path raised.
func (m *Manager) settleTaskMailAttention(repoID string, box *mailBox, inst *session.Instance) {
	if a := inst.Attention(); a == nil || a.Origin != session.AttentionOriginTaskMail {
		return
	}
	key := daemonInstanceKey(repoID, inst.Title)
	opLock := m.opLockFor(key)
	opLock.Lock()
	defer opLock.Unlock()
	repoStartLock := m.startLockForRepo(repoID)
	repoStartLock.Lock()
	defer repoStartLock.Unlock()
	existing := inst.Attention()
	if existing == nil || existing.Origin != session.AttentionOriginTaskMail {
		return
	}
	// Read under the op lock the raise takes, so a raise and this settle
	// serialize and a just-flagged batch is never cleared by a stale read.
	for _, msg := range box.store.Unhandled(inst.Title, mail.UnhandledFilter{}) {
		if _, flagged := msg.FlaggedAt[inst.Title]; flagged && isTaskMail(msg) {
			return
		}
	}
	if undo, cleared := inst.ClearAttention(existing.SetAt); cleared {
		m.persistAttention(repoID, inst, undo, "clear")
	}
}
