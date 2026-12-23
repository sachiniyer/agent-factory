package bugreport

import (
	"strings"

	"github.com/sachiniyer/agent-factory/session"
)

// noteSession records a session's tmux name(s) and raw title(s) before they are
// redacted, so scrubLog can strip them from the log tail. Called on each record
// while collecting instances, i.e. before collectLog runs.
func (r *redactor) noteSession(d *session.InstanceData) {
	r.noteTmuxName(d.TmuxName)
	r.noteTitle(d.Title)
	r.noteTitle(d.Worktree.SessionName)
	// The tree's two title-shaped fields (#8235 PR 3): Parent IS a resolved
	// session title, and ReportTo is one whenever it is not a reserved
	// literal ("human" is never user-authored; "root" is an ordinary session
	// title since the root agent was removed in #8250). Registering them
	// scrubs the names from the log tail even when the parent or the
	// report target is a session whose own row is not in the bundle.
	r.noteTitle(d.Parent)
	if d.ReportTo != "human" {
		r.noteTitle(d.ReportTo)
	}
	// A sibling worktree path carries a sanitized and possibly truncated title
	// segment, which can differ byte-for-byte from both display-title fields. It
	// is still user-authored title data, so register the exact representation the
	// worktree layer derives. The helper deliberately omits AF's fixed "session"
	// fallback: that bounded, non-user-authored value remains useful verbatim.
	r.noteWorktreeTitle(d.Worktree.RepoPath, d.Title)
	r.noteWorktreeTitle(d.Worktree.RepoPath, d.Worktree.SessionName)
	r.noteWorktreeSubdirectoryTitle(d.Title)
	r.noteWorktreeSubdirectoryTitle(d.Worktree.SessionName)
	// The two roots this record points at. Registered here, beside the titles,
	// because they are the same kind of fact — something this run knows the name
	// of and every later pass must be able to recognize — and because collecting
	// them before ANY record is redacted is what lets one repo shared by several
	// sessions carry one token (#3588).
	r.noteRepoRoot(d.Worktree.RepoPath)
	r.noteWorktreeRoot(d.Worktree.WorktreePath)
	// The session's project path, for a record that names its repository. It
	// is usually RepoPath, already registered; for a bare repository's
	// linked-worktree project it is the checkout, a different directory that
	// every log line naming the project prints (#6976). A record with no
	// repository keeps the unknown-path policy for its path.
	if d.Worktree.RepoPath != "" {
		r.noteRepoRoot(d.Path)
	}
	for _, tab := range d.Tabs {
		r.noteTmuxName(tab.TmuxName)
		r.noteTmuxName(tab.SandboxTmux)
	}
	// PendingTabs is the durability staging area for metadata-only rows. It uses
	// the same TabData shape as Tabs, so its names need the same log treatment.
	for _, tab := range d.PendingTabs {
		r.noteTmuxName(tab.TmuxName)
		r.noteTmuxName(tab.SandboxTmux)
	}
	// A pending-teardown handle names a tmux session the same way a live tab
	// does, and the retry logs it on every daemon start until the kill is
	// confirmed — so the log tail prints these names most often for exactly the
	// sessions whose teardown is stuck (#2776).
	for _, cleanup := range d.PendingTabCleanup {
		r.noteTmuxName(cleanup.TmuxName)
	}
	r.notePendingRemoteTabClose(d)
}

// noteTitle records one raw session title for structured-string and log
// scrubbing, skipping blanks.
func (r *redactor) noteTitle(title string) {
	if strings.TrimSpace(title) == "" {
		return
	}
	if r.titles == nil {
		r.titles = make(map[string]struct{})
	}
	r.titles[title] = struct{}{}
}

// noteTmuxName records one raw tmux session name for scrubLog, skipping blanks.
func (r *redactor) noteTmuxName(name string) {
	if name == "" {
		return
	}
	if r.tmuxNames == nil {
		r.tmuxNames = make(map[string]struct{})
	}
	r.tmuxNames[name] = struct{}{}
}
