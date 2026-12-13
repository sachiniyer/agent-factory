package tmux

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// #7435 R15 — the launch's recorded trusted executable is only honored as
// the tier-2 identity when its basename names the agent the program's gate
// (AgentForCommand) resolves. An env-wrapped program
// (/usr/bin/env FOO=1 claude …) records the wrapper (/usr/bin/env) as its
// trusted executable — the built-in detected-claude override's absolute
// alias spelling — and the wrapper's basename ("env") is a general-purpose
// runtime tier 2 must never admit. Before this check the recorded value's
// basename was returned unconditionally, so an env-wrapped launch's
// identity became "env": a re-hosted claude carrier could never match
// (worktree wedged, refused on every pass) while any marked carrier whose
// comm was "env" was admitted and killed (TERM→KILL). With the fix the
// recorded value falls through to the wrapper-aware LocateProgramExecutable
// resolution the gate itself trusts, yielding the agent ("claude").
func TestAgentProgramExeDoesNotTrustEnvWrapperRecording(t *testing.T) {
	for _, tc := range []struct {
		name     string
		program  string
		trusted  string
		declared []string
		want     string
	}{
		{
			// The report's primary shape: the absolute env spelling the
			// alias probe persists, recorded verbatim by the detected-claude
			// override. With the bug this returned "env".
			name:     "absolute env wrapper recorded",
			program:  "/usr/bin/env FOO=1 claude --dangerously-skip-permissions",
			trusted:  "/usr/bin/env",
			declared: []string{"--dangerously-skip-permissions"},
			want:     "claude",
		},
		{
			// Non-regression: a plain agent program whose recorded trusted
			// executable IS the agent binary is honored directly.
			name:    "plain agent recorded path",
			program: "claude --resume",
			trusted: "/opt/af-detected/claude",
			want:    "claude",
		},
		{
			// Non-regression: the gate still rejects a general-purpose
			// runtime before the recorded value is consulted at all. A
			// recorded "/bin/bash" must NOT turn a shell tab into an
			// identity tier 2 can match on.
			name:    "shell recorded executable still gated out",
			program: "bash pane.sh",
			trusted: "/bin/bash",
			want:    "",
		},
		{
			// A recorded value whose basename does NOT match the agent the
			// program resolves to falls through to the program's own
			// resolution: program is claude, the recorded value is a stale
			// wrapper, but the program itself still resolves claude.
			name:    "mismatched recorded value falls through to program resolution",
			program: "claude --continue",
			trusted: "/usr/bin/env",
			want:    "claude",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewTmuxSessionFromSanitizedName("af_prog_wrap", tc.program)
			// SetLaunchProgram pairs program and proof under one lock the way
			// a real launch does; the recorded TrustedExecutable is what
			// agentProgramExe's primary branch reads.
			s.SetLaunchProgram(tc.program, sessionenv.AccountLaunchProof{
				TrustedExecutable: tc.trusted,
				GeneratedArgs:     tc.declared,
			})
			require.Equal(t, tc.want, s.agentProgramExe(),
				"program %q with trusted %q", tc.program, tc.trusted)
		})
	}
}
