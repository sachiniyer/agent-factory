package tmux

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/proctree"
)

// #8851: a fresh spawn supersedes the recorded launch generation together with
// the pane-root evidence, so a generation from an earlier launch can never
// admit that launch's processes as this one's leftovers.
func TestSpawnSupersedeClearsTheLaunchGeneration(t *testing.T) {
	ts := NewTmuxSessionFromSanitizedName("af_supersede_generation", "sleep 300")
	ts.noteLaunchGeneration("earlier-launch")
	require.Equal(t, "earlier-launch", ts.LaunchGeneration())

	ts.reconcilePaneRootEvidence(paneRootAnswer{supersede: true})
	require.Empty(t, ts.LaunchGeneration(), "the superseded launch's generation must not survive the spawn")

	ts.noteLaunchGeneration("this-launch")
	ts.reconcilePaneRootEvidence(paneRootAnswer{keep: paneRootKeepUnanswered})
	require.Equal(t, "this-launch", ts.LaunchGeneration(), "only a spawn boundary clears it")
}

// stubLeftoverReads replaces the live reads leftoverAncestryClear makes with a
// synthetic table: identity per pid (TmuxUnknown when absent) and whether
// each pid is still the snapshot's process (true when absent).
func stubLeftoverReads(t *testing.T, identity map[int]proctree.TmuxIdentity, same func(pid int) bool) {
	t.Helper()
	prevIdentity, prevSame := leftoverTmuxIdentityOf, leftoverSameProcess
	leftoverTmuxIdentityOf = func(pid int) proctree.TmuxIdentity { return identity[pid] }
	leftoverSameProcess = func(p proctree.Process) bool { return same == nil || same(p.PID) }
	t.Cleanup(func() { leftoverTmuxIdentityOf, leftoverSameProcess = prevIdentity, prevSame })
}

// leftoverChain is helper 30 → parent 20 → init 1, each with its StartID.
func leftoverChain() map[int]proctree.Process {
	return map[int]proctree.Process{
		30: {PID: 30, PPID: 20, StartID: 300},
		20: {PID: 20, PPID: 1, StartID: 200},
		1:  {PID: 1, PPID: 0, StartID: 10},
	}
}

func TestLeftoverAncestryClearAdmitsAChainReadToInit(t *testing.T) {
	stubLeftoverReads(t, map[int]proctree.TmuxIdentity{20: proctree.NotTmux, 1: proctree.NotTmux}, nil)
	require.True(t, leftoverAncestryClear(leftoverChain(), 30, "g", "s", "/home"))
}

// Decision 2: an ancestor missing from the snapshot is not evidence of a clean
// chain — the walk cannot see what sits above it.
func TestLeftoverAncestryClearRefusesAMissingAncestor(t *testing.T) {
	stubLeftoverReads(t, map[int]proctree.TmuxIdentity{20: proctree.NotTmux, 1: proctree.NotTmux}, nil)
	snap := leftoverChain()
	delete(snap, 20)
	require.False(t, leftoverAncestryClear(snap, 30, "g", "s", "/home"))
}

// Decision 2: an ancestor whose tmux identity cannot be read may be af's own
// server above a pane that inherited the markers (#6846): not admitted.
func TestLeftoverAncestryClearRefusesAnUnknownTmuxIdentity(t *testing.T) {
	stubLeftoverReads(t, map[int]proctree.TmuxIdentity{20: proctree.TmuxUnknown, 1: proctree.NotTmux}, nil)
	require.False(t, leftoverAncestryClear(leftoverChain(), 30, "g", "s", "/home"))
}

// A pid reused between the snapshot and the live reads is never judged as the
// ancestor — whether it changed before the reads or during them.
func TestLeftoverAncestryClearRefusesAReusedAncestorPid(t *testing.T) {
	identity := map[int]proctree.TmuxIdentity{20: proctree.NotTmux, 1: proctree.NotTmux}

	stubLeftoverReads(t, identity, func(pid int) bool { return pid != 20 })
	require.False(t, leftoverAncestryClear(leftoverChain(), 30, "g", "s", "/home"), "reused before the reads")

	checks := 0
	stubLeftoverReads(t, identity, func(pid int) bool {
		if pid != 20 {
			return true
		}
		checks++
		return checks == 1 // the snapshot's process at the first check, gone by the second
	})
	require.False(t, leftoverAncestryClear(leftoverChain(), 30, "g", "s", "/home"), "reused during the reads")
}
