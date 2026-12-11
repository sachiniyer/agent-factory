package tmux

import (
	"strings"
	"testing"
)

// EnsureDevinInProcess carries EnsureDevinWorkspaceTrustSuppressed's two guards:
// a command that is not devin is never given a devin flag (a program_overrides
// entry can point "devin" at another binary, which would exit on an unknown
// argument), and a command that already chooses a process model keeps its
// choice rather than gaining a second, conflicting copy.
func TestEnsureDevinInProcess(t *testing.T) {
	for _, tt := range []struct {
		name, command, want string
	}{
		{"bare devin gets the flag", "devin", "devin --process-model in-process"},
		{
			"it composes after the trust flag",
			"devin --respect-workspace-trust false",
			"devin --respect-workspace-trust false --process-model in-process",
		},
		{
			"an absolute path is still devin",
			"/home/u/.local/bin/devin",
			"/home/u/.local/bin/devin --process-model in-process",
		},
		{"an explicit choice is left alone", "devin --process-model daemon", "devin --process-model daemon"},
		{"the = form is left alone", "devin --process-model=in-process", "devin --process-model=in-process"},
		{"a non-devin command is unchanged", "bash", "bash"},
		{"a claude command is unchanged", "claude --dangerously-skip-permissions", "claude --dangerously-skip-permissions"},
		{"empty is unchanged", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := EnsureDevinInProcess(tt.command)
			if got != tt.want {
				t.Errorf("EnsureDevinInProcess(%q) = %q, want %q", tt.command, got, tt.want)
			}
			if strings.Count(EnsureDevinInProcess(got), devinProcessModelFlag) > 1 {
				t.Errorf("EnsureDevinInProcess is not idempotent on %q", got)
			}
		})
	}
}
