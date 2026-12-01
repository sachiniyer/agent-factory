package tmux

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/log"
)

// deadPaneOwnRootProof decides whether a live pid whose AF_SESSION marker
// names this session is THIS LAUNCH's own pane root (#8007). The marker
// carries only the reusable session name — af_<repoHash>_<title> — with no
// AF home and no generation, and another AF home launching a session of the
// same title stamps the identical marker. A pid the kernel reissued to that
// session's pane root therefore matches the name while belonging to another
// launch, on another tmux server. Four facts separate the two, and the reuse
// can forge none of them:
//
//   - server: the pid's snapshot parent is row.server.PID — the #{pid} the
//     ANSWERING server evaluated for this row. An unreaped pane root stays
//     a direct child of its own server until tmux reaps it — while that
//     server still runs. A parent mismatch is a foreign verdict only once
//     the named server is corroborated as the same live instance — the
//     instance the snapshot's own record of the pid ties to the resolve by
//     StartID, so a pid reissued to a new server cannot stand in for it. A
//     server that dies without reaping orphans its still-running pane root
//     to init, which reads identically (#8032), so the mismatch alone proves
//     nothing until the server is proven (deadPaneServerStillSameInstance).
//     A row that cannot name its server cannot prove the link at all.
//   - generation: the AF_SESSION_GEN in the pid's initial environment
//     equals row.generation — the session environment's own answer on the
//     same row. af mints the generation once per new-session and never
//     rewrites it, so a pid stamped by another launch reads a different
//     value — a determinate reuse. An ABSENT generation is not a
//     contradiction, though: this launch's own root can lose the variable
//     at exec (an env -u or whitelist-filtered re-exec keeps AF_SESSION
//     and drops the rest), so absence is undecidable, never a match and
//     never a foreign verdict. A row whose session answers no generation —
//     a pre-generation launch — cannot distinguish same-titled launches.
//   - home: the AF_HOME in the pid's environment classifies homeSame
//     against this af home. The name marker is reusable across homes; the
//     directory is not. An absent or unclassifiable home is undecidable —
//     a launch whose afHomeDir failed stamped none — never a match and
//     never a foreign verdict.
//   - instance: after the environment was read, the pid still names the
//     snapshot's process. The read runs against the LIVE pid while the
//     tree the caller reaps comes from the snapshot; a pid the kernel
//     reissued between them lets the launch facts just checked describe a
//     successor the snapshot never saw — the review's N5 time-of-check
//     gap. Any failure to re-prove the instance is undecidable, never a
//     match.
//
// A positive contradiction — the CORROBORATED answering server does not
// parent the pid, the pid was stamped by another launch, or its home proves
// another install — is a determinate reuse: the same empty capture the
// reaped arm returns, so teardown proceeds and never signals the occupant.
// Anything the evidence cannot decide is ambiguous on the
// errDeadPaneOwnershipAmbiguous rule: never a match, and the refusal every
// kill-session path refuses on, so the row and the session outlive the
// attempt for the retry to re-decide.
func deadPaneOwnRootProof(snap map[int]proctree.Process, sanitizedName string, row paneRow, prove deadPaneServerProof) (bool, error) {
	captured := snap[row.pid]
	if row.server.PID <= 0 {
		return false, fmt.Errorf("dead pane pid %d's row names no answering server, so the pid cannot be proven a child of the server this session lives on: %w",
			row.pid, errDeadPaneOwnershipAmbiguous)
	}
	if captured.PPID != row.server.PID {
		if !deadPaneServerStillSameInstance(snap, prove, row) {
			// The parent mismatch could equally be this pane's own
			// root: a server that dies without reaping orphans its
			// still-running pane root to init, which reads identically
			// (#8032). Without a corroborated live server the verdict is
			// ambiguous — the row and session stay for the retry.
			return false, fmt.Errorf("tmux session %s: dead pane pid %d carries this session's %s marker but its parent %d is not the tmux server %d its row names, which cannot be proven still alive as the same instance — a server that dies without reaping orphans its still-running pane root to init, which reads identically — so af cannot tell whether the pid belongs to this session; the workspace is left intact and the session was not killed, so the ownership decision survives for the retry; if pid %d does belong to this session, stop it, then re-run `af sessions kill`: %w",
				sanitizedName, row.pid, EnvMarkerSession, captured.PPID, row.server.PID, row.pid, errDeadPaneOwnershipAmbiguous)
		}
		log.InfoLog.Printf("tmux: dead pane pid %d's parent %d is not the answering tmux server %d; not capturing it",
			row.pid, captured.PPID, row.server.PID)
		return false, nil
	}
	if row.generation == "" {
		return false, fmt.Errorf("the session's environment names no %s, so dead pane pid %d's launch cannot be told from another same-titled launch: %w",
			EnvMarkerGeneration, row.pid, errDeadPaneOwnershipAmbiguous)
	}
	env, err := proctree.Environ(row.pid)
	if err != nil {
		return false, fmt.Errorf("the environment of marker-matched dead pane pid %d cannot be read, so its launch identity is undecidable: %w",
			row.pid, errDeadPaneOwnershipAmbiguous)
	}
	generation, hasGeneration := processEnvValue(env, EnvMarkerGeneration)
	switch {
	case hasGeneration && generation != row.generation:
		log.InfoLog.Printf("tmux: dead pane pid %d was stamped by another launch (%s %q; this session's is %q); not capturing it",
			row.pid, EnvMarkerGeneration, generation, row.generation)
		return false, nil
	case !hasGeneration:
		// The environment was read and the generation is definitively not
		// in it — but this launch's own root can lose the variable at exec
		// while keeping AF_SESSION, so absence cannot prove foreignness.
		return false, fmt.Errorf("dead pane pid %d carries this session's name but no %s, so its launch cannot be told from another same-titled launch: %w",
			row.pid, EnvMarkerGeneration, errDeadPaneOwnershipAmbiguous)
	}
	ownHome, err := afHomeDir()
	if err != nil {
		return false, fmt.Errorf("af cannot name its own home, so dead pane pid %d's %s cannot be proven to be this install's: %w",
			row.pid, EnvMarkerHome, errDeadPaneOwnershipAmbiguous)
	}
	home, hasHome := processEnvValue(env, EnvMarkerHome)
	switch {
	case hasHome && classifyHomeDir(home, ownHome) == homeForeign:
		log.InfoLog.Printf("tmux: dead pane pid %d claims AF home %q, not this install's %q; not capturing it",
			row.pid, home, ownHome)
		return false, nil
	case !hasHome || classifyHomeDir(home, ownHome) != homeSame:
		return false, fmt.Errorf("dead pane pid %d's %s cannot be proven to be this install's home, so its launch identity is undecidable: %w",
			row.pid, EnvMarkerHome, errDeadPaneOwnershipAmbiguous)
	}
	live, err := proctree.Lookup(row.pid)
	if err != nil || live.StartID != captured.StartID {
		return false, fmt.Errorf("dead pane pid %d no longer names the snapshot's process after its environment was read, so the launch facts just checked may describe a successor the snapshot never saw: %w",
			row.pid, errDeadPaneOwnershipAmbiguous)
	}
	return true, nil
}
