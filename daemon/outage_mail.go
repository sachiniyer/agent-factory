package daemon

import (
	"errors"
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// mailOutageNotice tells a session's report_to that af has confirmed it
// unreachable, or that it answers again (#8672). An agent waiting on this
// session's report would otherwise wait for ever behind a status that still
// reads running.
//
// Which outages are mailed is decided on the row (session.ConfirmUnreachable):
// only one the remote-loss debounce and its confirmation probe both held, so a
// short blip sends nothing; never a session af paused itself, whose probes are
// not run; and once per outage, across daemon restarts, because the mark is
// persisted. A mail that cannot be stored is logged, not retried: the row's
// unreachable field still says it.
func (m *Manager) mailOutageNotice(repoID string, inst *session.Instance, n session.OutageNotice) {
	data := inst.ToInstanceData()
	to := m.effectiveReportTo(repoID, data)
	msg := mail.Message{From: "daemon", To: to, Recipients: []string{to}, Type: mail.TypeStatus}
	if n.Ended {
		msg.Subject = fmt.Sprintf("session %s is reachable again", inst.Title)
		msg.Body = fmt.Sprintf("session %q's agent-server answers again. af had confirmed it unreachable at %s.",
			inst.Title, n.ConfirmedAt.UTC().Format(time.RFC3339))
	} else {
		restore := shellsuggest.PositionalCommand("af", append([]string{"sessions", "restore"}, sessionRepoScope(inst)...), inst.Title)
		msg.Subject = fmt.Sprintf("session %s is unreachable", inst.Title)
		msg.Body = fmt.Sprintf("af has had no answer from session %q's agent-server since %s (last error: %s). "+
			"Its last-known status, %s, cannot be confirmed, so do not wait for its report. "+
			"af keeps retrying and mails again when it answers. Once its host answers over ssh, `%s` restarts an agent-server that is proven dead in place, with the same workspace and conversation.",
			inst.Title, n.Since.UTC().Format(time.RFC3339), n.Error, session.LivenessName(data.Liveness), restore)
	}
	box, err := m.mailStoreFor(repoID)
	if err == nil {
		_, err = box.store.Append(msg)
	}
	if err != nil && !errors.Is(err, mail.ErrDurabilityUnconfirmed) {
		m.warn().Printf("session %q: could not mail %s %q: %v", inst.Title, to, msg.Subject, err)
		return
	}
	m.mailSignal(repoID)
}
