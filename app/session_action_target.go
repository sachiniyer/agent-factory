package app

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
)

// sessionActionTarget is the immutable identity captured when a retained TUI
// action begins. A title is display text and may be reused while a picker,
// confirmation, or daemon call is in flight; current records therefore resolve
// only by stable ID. CreatedAt keeps pre-ID records usable without letting a
// zero timestamp turn title reuse back into identity.
type sessionActionTarget struct {
	id        string
	title     string
	repoID    string
	createdAt time.Time
	// repoRoot is the project's root when the action began, for display only —
	// it is not part of the identity. A failure that lands after the TUI left
	// that project names it from here (#7381); empty where no report needs it.
	repoRoot string
}

func captureSessionActionTarget(inst *session.Instance, repoID string) sessionActionTarget {
	return sessionActionTarget{
		id: inst.ID, title: inst.Title, repoID: repoID,
		createdAt: inst.CreatedAt,
	}
}

// captureProjectActionTarget is captureSessionActionTarget for an action whose
// failure may be reported after the TUI left the project: it also records the
// project's root, so that report can name it.
func (m *home) captureProjectActionTarget(inst *session.Instance) sessionActionTarget {
	target := captureSessionActionTarget(inst, m.repoID)
	target.repoRoot = m.repoRoot
	return target
}

func (target sessionActionTarget) isZero() bool {
	return target.id == "" && target.title == "" && target.repoID == "" && target.createdAt.IsZero()
}

// sameIdentity compares the immutable part of two retained targets. A stable ID
// is authoritative; pre-ID records fall back to the same non-zero CreatedAt
// policy resolveSessionActionTarget uses.
func (target sessionActionTarget) sameIdentity(other sessionActionTarget) bool {
	if target.repoID != other.repoID {
		return false
	}
	if target.id != "" || other.id != "" {
		return target.id != "" && target.id == other.id
	}
	return target.title == other.title && !target.createdAt.IsZero() && target.createdAt.Equal(other.createdAt)
}

// resolveSessionActionTarget resolves target only inside the project that
// captured it. A non-empty ID is authoritative and never falls back to title.
// Legacy records use the same non-zero CreatedAt fallback as snapshot
// reconciliation.
func (m *home) resolveSessionActionTarget(target sessionActionTarget) *session.Instance {
	if target.repoID == "" || target.repoID != m.repoID {
		return nil
	}
	if target.id != "" {
		for _, inst := range m.store.GetInstances() {
			if inst.ID == target.id {
				return inst
			}
		}
		return nil
	}
	if target.createdAt.IsZero() {
		return nil
	}
	for _, inst := range m.store.GetInstances() {
		if inst.Title == target.title && inst.CreatedAt.Equal(target.createdAt) {
			return inst
		}
	}
	return nil
}

func (target sessionActionTarget) killRequest() daemon.KillSessionRequest {
	return daemon.KillSessionRequest{ID: target.id, Title: target.title, RepoID: target.repoID}
}

func (target sessionActionTarget) archiveRequest() daemon.ArchiveSessionRequest {
	return daemon.ArchiveSessionRequest{ID: target.id, Title: target.title, RepoID: target.repoID}
}

func (target sessionActionTarget) restoreRequest() daemon.RestoreSessionRequest {
	return daemon.RestoreSessionRequest{ID: target.id, Title: target.title, RepoID: target.repoID}
}

// newStatusPollHolder mints an identity for one HOLDER of the daemon's pause
// lease (#3027). The daemon keys the lease by holder so a release only lifts the
// pause when the last holder leaves; a holder that is not unique per lifecycle
// therefore hands one lifecycle the power to revoke another's claim.
//
// Per LIFECYCLE, not per process, and that distinction is the #3028 review's
// point: runStatusPollResume is launched asynchronously and can still be blocked
// on the previous heartbeat after the attach callback has cleared its re-entry
// gates. Re-attach quickly and, with one id per process, that delayed resume
// deletes the holder the NEW attach just took — re-enabling the poll and
// automated delivery underneath a user who is attached and typing. A fresh id per
// attach makes the stale resume address a holder nobody holds, which is a no-op.
//
// Random rather than a pid or a counter: a pid is reused, and a recycled one would
// let a new process release a lease a dead one took — this defect again.
func newStatusPollHolder(kind string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Never fatal: an empty holder is the legacy shared slot, which is the
		// pre-#3027 behaviour rather than a broken one.
		return ""
	}
	return "tui-" + kind + "-" + hex.EncodeToString(b[:])
}

func (target sessionActionTarget) pauseStatusPollRequestAs(holder string) daemon.PauseStatusPollRequest {
	return daemon.PauseStatusPollRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID, Holder: holder,
	}
}

func (target sessionActionTarget) resumeStatusPollRequestAs(holder string) daemon.ResumeStatusPollRequest {
	return daemon.ResumeStatusPollRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID, Holder: holder,
	}
}

func (target sessionActionTarget) handoffRequest(to string, accounts ...string) daemon.HandoffSessionRequest {
	account := ""
	if len(accounts) > 0 {
		account = accounts[0]
	}
	return daemon.HandoffSessionRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID, To: to, Account: account,
	}
}

// moveRequest is a backend move of the target (#8656). discard is the list of
// a move back's ignored files the user confirmed deleting, exactly as shown:
// if it changed since, the daemon refuses again with the new one.
func (target sessionActionTarget) moveRequest(backend string, discard []string) daemon.HandoffSessionRequest {
	if len(discard) == 0 {
		discard = nil
	}
	return daemon.HandoffSessionRequest{ID: target.id, Title: target.title, RepoID: target.repoID, Backend: backend,
		DiscardIgnored: len(discard) > 0, DiscardIgnoredPaths: discard}
}

func (target sessionActionTarget) resumeFromLimitRequest() daemon.ResumeFromLimitRequest {
	return daemon.ResumeFromLimitRequest{ID: target.id, Title: target.title, RepoID: target.repoID}
}

// clearAttentionRequest names the attention request the row SHOWED when the
// key landed: the keyed clear retires exactly that request, so an agent that
// raised a newer one in the meantime keeps it — the contract the web's chip ×
// and `af sessions attention --clear` share (#8449 TP-1).
func (target sessionActionTarget) clearAttentionRequest(setAt time.Time) daemon.SetAttentionRequest {
	return daemon.SetAttentionRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID,
		Clear: true, SetAt: setAt.UTC().Format(time.RFC3339Nano),
	}
}

func (target sessionActionTarget) confirmHandoffDeliveryRequest() daemon.ConfirmHandoffDeliveryRequest {
	return daemon.ConfirmHandoffDeliveryRequest{ID: target.id, Title: target.title, RepoID: target.repoID}
}

func (target sessionActionTarget) createTabRequest(kind session.TabKind) (daemon.CreateTabRequest, bool) {
	switch kind {
	case session.TabKindShell:
		return daemon.CreateTabRequest{
			ID: target.id, Title: target.title, RepoID: target.repoID, Shell: true,
		}, true
	case session.TabKindVSCode:
		return daemon.CreateTabRequest{
			ID: target.id, Title: target.title, RepoID: target.repoID, Kind: "vscode",
		}, true
	default:
		return daemon.CreateTabRequest{}, false
	}
}

func (target sessionActionTarget) closeTabRequest(tabID, tabName string) daemon.CloseTabRequest {
	return daemon.CloseTabRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID,
		TabID: tabID, TabName: tabName,
	}
}

func (target sessionActionTarget) reorderTabRequest(tabID, tabName string, newIndex int) daemon.ReorderTabRequest {
	return daemon.ReorderTabRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID,
		TabID: tabID, TabName: tabName, NewIndex: newIndex,
	}
}

// renameTabRequest addresses the tab by its stable TabID the way
// closeTabRequest does (#1929): a name is freed by a close and handed to the
// next tab that asks for it, so the id — minted once and never reused — is what
// names the tab the user was actually looking at when the prompt opened.
// TabName rides along as the compatibility fallback for a pre-#1738 roster with
// no ids, exactly as closeTabRequest does.
func (target sessionActionTarget) renameTabRequest(tabID, tabName, newName string) daemon.RenameTabRequest {
	return daemon.RenameTabRequest{
		ID: target.id, Title: target.title, RepoID: target.repoID,
		TabID: tabID, TabName: tabName, NewName: newName,
	}
}

// streamAddress returns the WS stream address for inst. A session with a
// recorded stable id is dialed by it, ID-only (apiclient.StreamSession sends
// by=id): a killed-and-recreated row cannot inherit the pane's input the way a
// reused title can, a deferred attach really does reach the captured session
// (#716's intent, carried onto the wire), and a stale id is refused rather than
// reinterpreted as some other session's title (#4760 review). A pre-ID record
// keeps the repo-scoped title contract: an empty id must not occupy the id slot.
func streamAddress(inst *session.Instance, repoID string) apiclient.StreamSession {
	if inst.ID != "" {
		return apiclient.StreamSession{ID: inst.ID}
	}
	return apiclient.StreamSession{Title: inst.Title, RepoID: repoID}
}
