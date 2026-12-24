package session

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// loginShellFindTimeout bounds the create-time confirmation below. A create is
// waiting on it, so it is far shorter than the agent-server's probe: a profile
// that does not answer in time lets the create go ahead.
const loginShellFindTimeout = 3 * time.Second

// LoginShellFinder returns a lookup that asks the user's shell for its PATH
// and reports whether an executable named name is on it — the PATH the pane's
// `default-shell -c` would see, which can be newer than the PATH the daemon was
// started with (#6404). The shell starts at most once, on the first lookup, and
// every name is answered from that one PATH, so checking several agents costs
// one shell start. answered is false when the shell gave no usable answer (it
// hung, failed, or its PATH reaches a relative entry first): the caller must
// not read that as "absent". No name reaches the shell: the shell is asked only
// for its PATH, and the walk happens here (see hostProbePathOnly).
func LoginShellFinder(ctx context.Context) func(name string) (found, answered bool) {
	return loginShellFinder(ctx, hostProgramProber{
		shell:      loginShellName(os.Getenv),
		run:        execProbeRunner,
		canExecute: pushcred.ExecutableFile,
		nonce:      randomProbeNonce,
	})
}

func loginShellFinder(ctx context.Context, p hostProgramProber) func(name string) (found, answered bool) {
	var once sync.Once
	var path string
	var probed bool
	return func(name string) (bool, bool) {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(ctx, loginShellFindTimeout)
			defer cancel()
			path, probed = p.probePath(ctx)
			probed = probed && ctx.Err() == nil
		})
		if !probed {
			return false, false
		}
		exe, decided := p.findOnPATH(name, path)
		return exe != "", decided
	}
}
