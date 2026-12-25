package tmux

import "github.com/sachiniyer/agent-factory/internal/proctree"

// The #8851 leftover admission: what a sandbox relaunch of an agent that had
// already exited may admit on top of the strict vanished-session sweep. See
// CloseAndWaitForPaneExitClearingOwnLeftovers.

// admitsLeftover is the #8851 admission: generation is exactly the recorded
// LeftoverGeneration, and leftoverAncestryClear passes for pid. The caller has
// already matched the session name and this home.
func (m cohortMembership) admitsLeftover(snap map[int]proctree.Process, generation string, pid int, sanitizedName, ownHome string) bool {
	if m.LeftoverGeneration == "" || generation != m.LeftoverGeneration {
		return false
	}
	return leftoverAncestryClear(snap, pid, m.LeftoverGeneration, sanitizedName, ownHome)
}

// leftoverAncestryClear walks pid's ancestors to the top of the process table.
// Every ancestor must be in the snapshot, and each one must either be
// positively not tmux or carry this session's exact markers (a tmux server the
// session's own agent started inherits them, and its panes are this session's
// leftovers too, #8851 decision 3). An ancestor that is missing, whose tmux
// identity cannot be read, or that is a tmux server without those markers — af's
// own server above a pane that inherited the markers through tmux's global
// environment (#6846), or a user's server — fails the walk: not admitted.
// The candidate itself is not checked for tmux identity, so the agent's own
// tmux server can be admitted by its markers.
//
// The tmux identity and environment are read live by pid, so each ancestor is
// checked to still be the snapshot's process (pid and StartID) before and
// after those reads: a pid reused in between is never judged as the ancestor.
func leftoverAncestryClear(snap map[int]proctree.Process, pid int, generation, sanitizedName, ownHome string) bool {
	p, ok := snap[pid]
	if !ok {
		return false
	}
	for range 128 {
		parent := p.PPID
		if parent <= 0 {
			return true
		}
		next, ok := snap[parent]
		if !ok || !leftoverSameProcess(next) {
			return false
		}
		switch leftoverTmuxIdentityOf(parent) {
		case proctree.NotTmux:
		case proctree.Tmux:
			if !carriesSessionMarkers(parent, generation, sanitizedName, ownHome) {
				return false
			}
		default:
			return false
		}
		if !leftoverSameProcess(next) {
			return false
		}
		p = next
	}
	return false
}

// leftoverTmuxIdentityOf and leftoverSameProcess are seams so tests can stage
// an unreadable tmux identity and a reused pid without racing the kernel.
var (
	leftoverTmuxIdentityOf = proctree.TmuxIdentityOf
	leftoverSameProcess    = func(p proctree.Process) bool {
		same, err := proctree.SameIdentity(p)
		return err == nil && same
	}
)

// carriesSessionMarkers reports whether pid's environment carries this
// session's name, exactly this generation and a home that is this home.
// An unreadable environment is false.
func carriesSessionMarkers(pid int, generation, sanitizedName, ownHome string) bool {
	environ, err := proctree.Environ(pid)
	if err != nil {
		return false
	}
	session, ok := processEnvValue(environ, EnvMarkerSession)
	if !ok || session != sanitizedName {
		return false
	}
	gen, ok := processEnvValue(environ, EnvMarkerGeneration)
	if !ok || gen != generation {
		return false
	}
	home, ok := processEnvValue(environ, EnvMarkerHome)
	return ok && classifyHomeDir(home, ownHome) == homeSame
}
