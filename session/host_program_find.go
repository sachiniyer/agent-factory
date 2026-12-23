package session

import (
	"context"
	"os"
	"time"

	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// loginShellFindTimeout bounds the create-time confirmation below. A create is
// waiting on it, so it is far shorter than the agent-server's probe: a profile
// that does not answer in time lets the create go ahead.
const loginShellFindTimeout = 3 * time.Second

// LoginShellFinds asks the user's shell for its PATH and reports whether an
// executable named name is on it — the PATH the pane's `default-shell -c`
// would see, which can be newer than the PATH the daemon was started with
// (#6404). answered is false when the shell gave no usable answer (it hung,
// failed, or its PATH reaches a relative entry first): the caller must not read
// that as "absent". The name never reaches the shell: the shell is asked only
// for its PATH, and the walk happens here (see hostProbePathOnly).
func LoginShellFinds(ctx context.Context, name string) (found, answered bool) {
	return loginShellFinds(ctx, name, hostProgramProber{
		shell:      loginShellName(os.Getenv),
		run:        execProbeRunner,
		canExecute: pushcred.ExecutableFile,
		nonce:      randomProbeNonce,
	})
}

func loginShellFinds(ctx context.Context, name string, p hostProgramProber) (found, answered bool) {
	ctx, cancel := context.WithTimeout(ctx, loginShellFindTimeout)
	defer cancel()
	path, probed := p.probePath(ctx)
	if !probed || ctx.Err() != nil {
		return false, false
	}
	exe, decided := p.findOnPATH(name, path)
	return exe != "", decided
}
