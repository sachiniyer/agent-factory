package daemon

import (
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// The badge's count is the app's "needs you" count, by the app's rule
// (web/src/status.ts hasAttention, web/src/questions.ts matchQuestions): a
// session needs the user when it has an attention request or an open question
// to the human, and its row reads ready or working. One rule, so the icon and
// the open app never disagree; daemon/testdata/needs_you.json holds the cases
// both sides are tested on.

// needsYouRow is what the count reads of one session.
type needsYouRow struct {
	RepoID     string             `json:"repo"`
	ID         string             `json:"id"`
	Title      string             `json:"title"`
	Liveness   session.Liveness   `json:"liveness"`
	Op         session.InFlightOp `json:"in_flight_op"`
	UserKilled bool               `json:"user_killed"`
	Attention  bool               `json:"attention"`
}

// needsYouQuestion is one open question in a project's mailbox.
type needsYouQuestion struct {
	RepoID        string `json:"repo"`
	From          string `json:"from"`
	FromSessionID string `json:"from_session_id"`
	To            string `json:"to"`
}

// readyOrWorking is the app's rowKind in {ready, working}: an operation in
// flight reads working; a pending kill reads dead; otherwise by liveness.
func (r needsYouRow) readyOrWorking() bool {
	if r.Op != session.OpNone {
		return true
	}
	if r.UserKilled && r.Liveness != session.LiveArchived {
		return false
	}
	switch r.Liveness {
	case session.LiveReady, session.LiveRunning, session.LivenessUnset:
		return true
	}
	return false
}

// needsYouCount counts the sessions that need the user.
func needsYouCount(rows []needsYouRow, open []needsYouQuestion) int {
	asked := map[int]bool{}
	for _, q := range open {
		if q.To != "human" || q.From == "human" {
			continue
		}
		for i, r := range rows {
			if r.RepoID != q.RepoID || r.Liveness == session.LiveArchived {
				continue
			}
			if q.FromSessionID != "" && r.ID == q.FromSessionID || q.FromSessionID == "" && r.Title == q.From {
				asked[i] = true
				break // the app marks the first row that matches
			}
		}
	}
	n := 0
	for i, r := range rows {
		if (r.Attention || asked[i]) && r.readyOrWorking() {
			n++
		}
	}
	return n
}

// webNotifyBadge counts the sessions that need the user, over all projects.
// It runs on the notifier's worker; instance state and mailboxes are read
// after the Manager lock is released.
func (m *Manager) webNotifyBadge() int {
	type keyed struct {
		repoID string
		inst   *session.Instance
	}
	var all []keyed
	m.mu.Lock()
	for key, inst := range m.instances {
		if inst == nil {
			continue
		}
		rid, _ := splitDaemonInstanceKey(key)
		all = append(all, keyed{rid, inst})
	}
	m.mu.Unlock()
	rows := make([]needsYouRow, 0, len(all))
	repos := map[string]bool{}
	for _, k := range all {
		rows = append(rows, needsYouRow{
			RepoID:     k.repoID,
			ID:         k.inst.ID,
			Title:      k.inst.Title,
			Liveness:   k.inst.GetLiveness(),
			Op:         k.inst.GetInFlightOp(),
			UserKilled: k.inst.UserKilled(),
			Attention:  k.inst.Attention() != nil,
		})
		repos[k.repoID] = true
	}
	var open []needsYouQuestion
	for rid := range repos {
		box := m.existingMailBox(rid)
		if box == nil {
			continue
		}
		for _, st := range box.store.Questions(mail.QuestionFilter{Open: true}) {
			q, _ := mail.DecodeQuestion(st.Question)
			open = append(open, needsYouQuestion{RepoID: rid, From: st.Question.From, FromSessionID: q.FromSessionID, To: st.Question.To})
		}
	}
	return needsYouCount(rows, open)
}
