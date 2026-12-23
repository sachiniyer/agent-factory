package tmux

import (
	"fmt"
	"strings"
)

// PaneCurrentPath is the working directory of the session's active pane, so a
// caller about to stop a session it found by name can first check that the
// session is the one it means (#8656). Bounded like every teardown read.
func (t *TmuxSession) PaneCurrentPath() (string, error) {
	ctx, cancel := tmuxTimeoutContextWithin(tmuxCommandTimeout)
	defer cancel()
	out, err := t.outputTmuxBounded(ctx, "display-message", "-p", "-t", ExactTarget(t.sanitizedName), "#{pane_current_path}")
	if err != nil {
		return "", fmt.Errorf("reading the pane's working directory: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
