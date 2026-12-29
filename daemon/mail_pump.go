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
	"context"
	"encoding/json"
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
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// taskMailAttentionAfter is how long task mail may sit unhandled after its
// nudge (or its arrival, when no nudge was possible) before the pump raises
// "needs you". The epic's 30 minutes (#8235, Waking).
var taskMailAttentionAfter = 30 * time.Minute

// taskMailHeldLogAfter is how long a nudge may stay held before the pump logs
// why (#8821). Short holds are routine — a busy agent finishes its turn — and
// logging them would be a line per poll; a hold this long is worth a line.
var taskMailHeldLogAfter = 5 * time.Minute

// taskMailHeldRelogEvery is the least time between two lines about one hold
// (#8821). A reason that flips — a pane that repaints now and
// then reads busy, then idle with a draft — would otherwise log every flip.
var taskMailHeldRelogEvery = 10 * time.Minute

// mailPumpComposerRead reads the recipient's composer through a
// non-consuming read. A var so tests can stand in for a pane.
var mailPumpComposerRead = readTaskMailComposer

// readTaskMailComposer reads the agent tab's composer: grid and cursor from
// one tmux command list where the runtime can (a local session), its text
// alone otherwise. Read afresh on each call, so the send guard re-reads both
// under the op lock (#8685). A failed read is unreadable.
func readTaskMailComposer(inst *session.Instance) tmux.ComposerReading {
	tabID := ""
	for _, t := range inst.GetTabs() {
		if t.Kind == session.TabKindAgent {
			tabID = t.ID
			break
		}
	}
	if tabID == "" {
		return tmux.ComposerUnreadable
	}
	server := inst.AgentServer()
	if framer, ok := server.(session.ComposerFramer); ok {
		frame, err := framer.ComposerFrameByID(tabID)
		if err == nil {
			return tmux.ReadComposer(frame.Grid, frame.CursorCol, frame.CursorRow, true)
		}
		// A sandbox that cannot serve a frame falls back to the text read
		// it always had; any other failure is "cannot tell".
		if !errors.Is(err, session.ErrComposerFrameUnsupported) {
			return tmux.ComposerUnreadable
		}
	}
	snap, err := server.PreviewByID(tabID, false)
	if err != nil {
		return tmux.ComposerUnreadable
	}
	return tmux.ReadComposer(snap.Content, 0, 0, false)
}

// mailPumpSend is the guarded send the nudge types through. A var so tests
// can observe exactly what the pump would type without a tmux pane.
var mailPumpSend = func(m *Manager, req SendPromptRequest, guard func(*session.Instance, string) error) (session.PromptDeliveryStatus, error) {
	return m.sendPromptAttempt(mailPumpSendContext(), req, guard)
}

// mailPumpSendBudget bounds the nudge's send to a sandbox (#8235). The pump
// visits sessions one after another, so a sandbox that answers the composer
// read but stalls the send must not hold every other nudge for a remote
// submit's worst case (about five minutes). A normal confirmed submit takes a
// few seconds, one redelivery included; a send cut short may still have
// typed the line, which nudgeTaskMail treats as an unconfirmed nudge (marked,
// never retyped). Ordinary prompt sends keep their own budget.
var mailPumpSendBudget = 20 * time.Second

// mailPumpSendContext carries mailPumpSendBudget to the remote send.
func mailPumpSendContext() context.Context {
	return session.WithSendPromptBudget(context.Background(), mailPumpSendBudget)
}

// mailPumpBackOff starts a sandbox's composer back-off after its nudge send
// failed, the same 30 s a failed composer read starts. A var so tests can
// stand in for a sandbox.
var mailPumpBackOff = (*session.Instance).BackOffComposerReads

// taskMailNudgeLine is the only text the pump ever types.
func taskMailNudgeLine(n int) string {
	if n == 1 {
		return "You have 1 new af message. Run: af mail check"
	}
	return fmt.Sprintf("You have %d new af messages. Run: af mail check", n)
}

// taskMailDefaultPayload marks task mail stored by the mail default rather
// than an explicit `mail` choice. The pump's composer rule differs between the
// two (taskMailNudgeHeld).
var taskMailDefaultPayload = json.RawMessage(`{"deliver":"default"}`)

// isDefaultTaskMail reports whether msg was stored by the mail default.
func isDefaultTaskMail(msg mail.Message) bool {
	var p struct {
		Deliver string `json:"deliver"`
	}
	return isTaskMail(msg) && len(msg.Payload) > 0 && json.Unmarshal(msg.Payload, &p) == nil && p.Deliver == "default"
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
	if !m.Ready() {
		return
	}
	if !m.taskMailPumpOwed() {
		// No pass will run to see the held mail gone, so end its holds here,
		// or a later hold would inherit the old start (#8821).
		m.endTaskMailHolds()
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
	boxes := make(map[string]*mailBox, len(m.mailStores.boxes))
	for repoID, box := range m.mailStores.boxes {
		boxes[repoID] = box
	}
	m.mailStores.mu.Unlock()
	for _, box := range boxes {
		if box.store.AnyUnhandledFrom("task:") {
			return true
		}
	}
	if m.agentMailWakeOwed(boxes, nowFunc()) {
		return true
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
	visited := make(map[string]bool, len(targets))
	for _, tg := range targets {
		select {
		case <-stop: // nil in the synchronous form: never ready
			return
		default:
		}
		visited[daemonInstanceKey(tg.repoID, tg.inst.Title)] = true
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
	m.pruneTaskMailHolds(visited)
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
	total := len(all)
	now := nowFunc()
	var taskMail, pending, agentPending []mail.Message
	for i := range all {
		msg := all[i]
		_, nudged := msg.NudgedAt[title]
		switch {
		case isTaskMail(msg):
			taskMail = append(taskMail, msg)
			if !nudged {
				pending = append(pending, msg)
			}
		case !nudged && isWakeableAgentMail(&msg, title) && agentMailFresh(msg.CreatedAt, now):
			agentPending = append(agentPending, msg)
		}
	}
	key := daemonInstanceKey(repoID, title)
	held := ""
	if len(pending) > 0 {
		// The line a task nudge types covers every unhandled message, so
		// it announces the wakeable agent mail too, due or not (#8235).
		covered := append(append([]mail.Message(nil), pending...), agentPending...)
		if inst.IsPaused() || inst.PauseTransitioning() {
			held = taskMailHeldPaused
			// Task mail resumes a paused sandbox once per batch, whichever
			// mode stored it: mail stored while the sandbox was awake and
			// held (busy, a draft) must still reach it, as the typed run
			// would have. Agent mail never does (the branch below).
			m.wakePausedForTaskMail(repoID, inst, pending[len(pending)-1].ID)
		} else if marked, why := m.nudgeTaskMail(repoID, box, inst, total, covered); !marked {
			held = why
		} else {
			if len(agentPending) > 0 {
				m.noteAgentMailNudge(key, now, false)
			}
			// Re-read after a nudge: the snapshot above predates the
			// NudgedAt marks just written, and judging the batch on its
			// arrival time would flag a session the moment it came back
			// from a long limit park, skipping the window a nudge owes it.
			taskMail, _ = unhandledTaskMail(box, title)
		}
	} else if len(agentPending) > 0 && total <= agentMailMaxBacklog && !inst.IsPaused() && !inst.PauseTransitioning() {
		// Wake-on-mail (mail_wake.go). The timing is judged first, from
		// memory; only a due recipient costs the project-config read of
		// agentMailWakeTarget and the composer read of the nudge. A due
		// nudge that is held is tried again after agentMailRetryEvery, not
		// on every tick. No hold is logged and no needs-you raised for
		// agent mail.
		if due, urgentBypass := agentMailDueAt(agentPending, m.agentMailState(key), now); due {
			if !m.agentMailWakeTarget(inst) {
				m.holdAgentMailNudge(key, now)
			} else if marked, _ := m.nudgeTaskMail(repoID, box, inst, total, agentPending); marked {
				m.noteAgentMailNudge(key, now, urgentBypass)
			} else {
				m.holdAgentMailNudge(key, now)
			}
		}
	}
	m.noteTaskMailHold(repoID, inst, held)
	m.flagTaskMail(repoID, box, inst, taskMail, held)
	m.settleTaskMailAttention(repoID, box, inst)
}

// unhandledTaskMail is the task mail (isTaskMail) among recipient's
// unhandled messages, in order, and how many unhandled messages it has in
// all — what `af mail check` will return.
func unhandledTaskMail(box *mailBox, recipient string) (taskMail []mail.Message, total int) {
	all := box.store.Unhandled(recipient, mail.UnhandledFilter{})
	for _, msg := range all {
		if isTaskMail(msg) {
			taskMail = append(taskMail, msg)
		}
	}
	return taskMail, len(all)
}

// The reasons a nudge is held, in the plain words the log and the needs-you
// text both use: each reads after "not nudged because".
const (
	taskMailHeldNoRuntime = "the session is not running"
	taskMailHeldPaused    = "its sandbox is idle-paused"
	taskMailHeldLimit     = "it is at a usage limit"
	taskMailHeldBusy      = "the agent is busy"
	taskMailHeldTerminal  = "a terminal is attached to it or typing into it"
	taskMailHeldAttention = "it is waiting on another needs-you request"
	// Named apart from a draft, so a Claude redraw af no longer reads shows
	// up in the log as itself (#8685).
	taskMailHeldUnreadable = "af cannot read its input box (no composer row, or the cursor is outside it)"
	taskMailHeldComposer   = "its input box holds text (a draft, or something af cannot read)"
)

// taskMailNudgeHeld names the first condition that forbids typing into the
// recipient right now, or "" when every condition holds. It runs once as a
// cheap pre-check and again as the send guard, under the op lock.
//
// defaultOnly says every message the nudge covers came from the mail default
// rather than an explicit `mail` choice. Only then may text with the cursor at
// the start of the input — Claude's undimmed ghost text, or a draft whose
// cursor was moved home — be nudged: that is what today's typed delivery
// would have done to it, with the whole prompt (#8685).
func (m *Manager) taskMailNudgeHeld(repoID string, inst *session.Instance, defaultOnly bool) string {
	if !inst.Started() {
		return taskMailHeldNoRuntime
	}
	// A paused sandbox has no pane to read: the preview would fail against
	// it on every poll. wakePausedForTaskMail owns that case.
	if inst.IsPaused() || inst.PauseTransitioning() {
		return taskMailHeldPaused
	}
	view := inst.LifecycleView()
	if view.Liveness == session.LiveLimitReached {
		return taskMailHeldLimit
	}
	if view.Activity() != session.ActivityIdle {
		return taskMailHeldBusy
	}
	// The pause lease: a full-screen TUI attach, a TUI pane in interactive
	// mode, or a web terminal with a half-typed line. Each lapses within
	// statusPollLease once its client stops renewing it.
	if m.isPollPaused(repoID, inst.Title, inst.ID) {
		return taskMailHeldTerminal
	}
	// An open af ask question does not hold the nudge: it is non-blocking by
	// design, so the agent keeps working — and goes idle — while it waits,
	// possibly for days. The nudge is daemon automation (TaskOrigin), which
	// never clears attention — nor does the work it starts (#8926) — and only
	// `af ask` answers a question. A dialog
	// hold or the agent's own request is a session waiting on the user in its
	// pane: typing there would answer it, so those still hold.
	if a := inst.Attention(); a != nil && a.Origin != session.AttentionOriginTaskMail && a.QuestionID() == "" {
		return taskMailHeldAttention
	}
	switch mailPumpComposerRead(inst) {
	case tmux.ComposerEmpty:
	case tmux.ComposerAtInputStart:
		if !defaultOnly {
			return taskMailHeldComposer
		}
	case tmux.ComposerUnreadable:
		return taskMailHeldUnreadable
	default:
		return taskMailHeldComposer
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
// the pending mail nudged, and reports whether it marked any — or, when a
// condition held it, which one. total is all of the recipient's unhandled
// mail — what `af mail check` will return — so the line's count is honest.
func (m *Manager) nudgeTaskMail(repoID string, box *mailBox, inst *session.Instance, total int, pending []mail.Message) (marked bool, held string) {
	// The default's composer rule (cursor at the input start) applies only
	// to a batch whose task mail all came from the mail default. Agent mail
	// (mail_wake.go) always takes the strict rule: before wake-on-mail it
	// typed nothing at all, so it must never land in front of a person's
	// draft, and Claude's dim suggestion text already reads as empty
	// (#8822). Agent mail a task nudge covers does not change that nudge's
	// rule: the task mail decides whether anything is typed.
	defaultOnly, anyTask := true, false
	for _, msg := range pending {
		if isTaskMail(msg) {
			anyTask = true
			defaultOnly = defaultOnly && isDefaultTaskMail(msg)
		}
	}
	defaultOnly = defaultOnly && anyTask
	if why := m.taskMailNudgeHeld(repoID, inst, defaultOnly); why != "" {
		return false, why
	}
	guard := func(cur *session.Instance, rid string) error {
		if why := m.taskMailNudgeHeld(rid, cur, defaultOnly); why != "" {
			held = why
			return fmt.Errorf("%w: %s", errMailPumpHeld, why)
		}
		return nil
	}
	status, err := mailPumpSend(m, SendPromptRequest{
		ID: inst.ID, Title: inst.Title, RepoID: repoID,
		Prompt: taskMailNudgeLine(total), TaskOrigin: true,
	}, guard)
	if err != nil && held == "" {
		// The send failed, timed out or was refused for a reason other than
		// the guard's: one back-off per sandbox for reads and sends, so it
		// costs the pass at most one budget per back-off.
		mailPumpBackOff(inst)
	}
	switch {
	case err != nil && (errors.Is(err, errNotAttempted) || isNotAttemptedErr(err)):
		return false, held // nothing was typed: a later poll tries again
	case err == nil && status == session.PromptNotDelivered:
		return false, "" // proven not to have arrived: safe to try again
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
	return true, ""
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
//
// held is why this pass could not nudge the recipient's un-nudged mail, ""
// when nothing held it; the needs-you text names it.
func (m *Manager) flagTaskMail(repoID string, box *mailBox, inst *session.Instance, taskMail []mail.Message, held string) {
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
	reason := taskMailAttentionReason(len(taskMail), held)
	undo, err := inst.SetOwnedAttention(reason, session.AttentionOriginTaskMail, now)
	if err != nil {
		return // not live: lost, dead, archived, or at a usage limit
	}
	if !m.persistAttention(repoID, inst, undo, "raise") {
		return
	}
	if held != "" {
		log.InfoLog.Printf("mail pump: %q has %d af message(s) from tasks unread past %s, not nudged because %s; raised needs-you", title, len(overdue), taskMailAttentionAfter, held)
	} else {
		log.InfoLog.Printf("mail pump: %q has %d af message(s) from tasks unread past %s; raised needs-you", title, len(overdue), taskMailAttentionAfter)
	}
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
// mail the pump flagged, with the reason its needs-you request carries; held
// is why its nudge is held, "" when nothing holds it.
func flaggedTaskMailReason(box *mailBox, recipient, held string) (string, bool) {
	taskMail, _ := unhandledTaskMail(box, recipient)
	flagged := false
	for _, msg := range taskMail {
		if _, ok := msg.FlaggedAt[recipient]; ok {
			flagged = true
		}
	}
	return taskMailAttentionReason(len(taskMail), held), flagged
}

// taskMailAttentionReason is the needs-you text for n unread task messages,
// naming why the nudge is held when it is, so the user knows what to clear.
func taskMailAttentionReason(n int, held string) string {
	if held != "" {
		return fmt.Sprintf("%d af message(s) from tasks unread for %s, not nudged because %s — run af mail check", n, taskMailAttentionAfter, held)
	}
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
	// Settle on the tracked row: a backend move that held the op lock may have
	// replaced the instance the pump read (#8910).
	inst, err := m.trackedUnderOpLock(repoID, inst)
	if err != nil {
		return
	}
	existing := inst.Attention()
	if existing == nil || existing.Origin != session.AttentionOriginTaskMail {
		return
	}
	// Read under the op lock the raise takes, so a raise and this settle
	// serialize and a just-flagged batch is never cleared by a stale read.
	taskMail, _ := unhandledTaskMail(box, inst.Title)
	for _, msg := range taskMail {
		if _, flagged := msg.FlaggedAt[inst.Title]; flagged {
			return
		}
	}
	if undo, cleared := inst.ClearAttention(existing.SetAt); cleared {
		m.persistAttention(repoID, inst, undo, "clear")
	}
}

// taskMailHold is one session's current nudge hold (#8821): why the nudge is
// held, since when, and the reason last logged.
type taskMailHold struct {
	inst     *session.Instance
	reason   string
	since    time.Time
	logged   string
	loggedAt time.Time
}

// noteTaskMailHold records why this pass held inst's nudge — held "" ends the
// hold. It logs once the hold has lasted taskMailHeldLogAfter, again whenever
// the reason changes after that, and once more when a logged hold ends, so a
// session held all afternoon costs a few lines, never one per poll. It only
// touches a small map: the tick stays cheap.
func (m *Manager) noteTaskMailHold(repoID string, inst *session.Instance, held string) {
	key := daemonInstanceKey(repoID, inst.Title)
	now := nowFunc()
	m.mu.Lock()
	h := m.mailPumpHeld[key]
	if h != nil && h.inst != inst {
		h = nil // a same-title successor starts its own hold
	}
	if held == "" {
		delete(m.mailPumpHeld, key)
		m.mu.Unlock()
		if h != nil && h.logged != "" {
			log.InfoLog.Printf("mail pump: nudge to %q no longer held, after %s (last held because %s)",
				inst.Title, now.Sub(h.since).Round(time.Second), h.reason)
		}
		return
	}
	if h == nil {
		h = &taskMailHold{inst: inst, since: now}
		if m.mailPumpHeld == nil {
			m.mailPumpHeld = map[string]*taskMailHold{}
		}
		m.mailPumpHeld[key] = h
	}
	h.reason = held
	heldFor := now.Sub(h.since)
	first := h.logged == ""
	if heldFor < taskMailHeldLogAfter || h.logged == held ||
		(!first && now.Sub(h.loggedAt) < taskMailHeldRelogEvery) {
		m.mu.Unlock()
		return
	}
	h.logged, h.loggedAt = held, now
	m.mu.Unlock()
	if first {
		log.InfoLog.Printf("mail pump: nudge to %q about af mail from tasks held for %s, because %s",
			inst.Title, heldFor.Round(time.Second), held)
	} else {
		log.InfoLog.Printf("mail pump: nudge to %q still held after %s, now because %s",
			inst.Title, heldFor.Round(time.Second), held)
	}
}

// taskMailHeldReason is why inst's nudge is held right now, "" when nothing
// holds it.
func (m *Manager) taskMailHeldReason(repoID string, inst *session.Instance) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h := m.mailPumpHeld[daemonInstanceKey(repoID, inst.Title)]; h != nil && h.inst == inst {
		return h.reason
	}
	return ""
}

// endTaskMailHolds ends every hold once no task mail is left to pump: the
// mail was handled, so no pass will visit those sessions to end them. A hold
// that was logged gets its closing line, as one a pass ends does. Cheap when
// nothing is held, which is the steady state.
func (m *Manager) endTaskMailHolds() {
	now := nowFunc()
	m.mu.Lock()
	if len(m.mailPumpHeld) == 0 {
		m.mu.Unlock()
		return
	}
	var ended []*taskMailHold
	for key, h := range m.mailPumpHeld {
		if h.logged != "" {
			ended = append(ended, h)
		}
		delete(m.mailPumpHeld, key)
	}
	m.mu.Unlock()
	for _, h := range ended {
		log.InfoLog.Printf("mail pump: nudge to %q no longer held, after %s: its af mail from tasks was handled (last held because %s)",
			h.inst.Title, now.Sub(h.since).Round(time.Second), h.reason)
	}
}

// pruneTaskMailHolds drops the holds of sessions a full pass did not visit —
// deleted or renamed — so the map never outgrows the live session set.
func (m *Manager) pruneTaskMailHolds(visited map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.mailPumpHeld {
		if !visited[key] {
			delete(m.mailPumpHeld, key)
		}
	}
	for key := range m.agentMailWake {
		if !visited[key] {
			delete(m.agentMailWake, key)
		}
	}
}
