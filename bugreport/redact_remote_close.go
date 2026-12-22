package bugreport

import "github.com/sachiniyer/agent-factory/session"

// notePendingRemoteTabClose records the tmux session name each pending off-box
// close carries, the way noteSession does for PendingTabCleanup. A pending
// remote close names the surviving tmux session the daemon's restart retry must
// kill by name, and the retry logs it on every start until the kill is
// confirmed — so the log tail prints these names for exactly the sessions whose
// teardown is stuck, and scrubLog must recognize them (#2776).
func (r *redactor) notePendingRemoteTabClose(d *session.InstanceData) {
	for _, close := range d.PendingRemoteTabClose {
		r.noteTmuxName(close.TmuxName)
	}
}

// redactPendingRemoteTabClose blanks the title-derived tmux name each pending
// off-box close carries, mirroring the typed-path redaction PendingTabCleanup
// gets. PendingRemoteTabClose ships in instances.json under
// pending_remote_tab_close[].tmux_name; without this the typed path leaked the
// free-text session title the way pending_tab_cleanup[].tmux_name did before
// #2776. The tab id and incarnation beside it are minted, never derived from
// user text, and stay for triage.
func (r *redactor) redactPendingRemoteTabClose(d *session.InstanceData) {
	for i := range d.PendingRemoteTabClose {
		if d.PendingRemoteTabClose[i].TmuxName != "" {
			d.PendingRemoteTabClose[i].TmuxName = redactedMarker
		}
	}
}
