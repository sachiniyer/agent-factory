package session

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// lsRemoteBranch asks originURL for refs/heads/<branch> with the sandbox
// archive's probe (lsRemoteArgs: the environment-backed GitHub credential, no
// terminal prompt), within timeout. found is true when origin answered with the
// ref, false only on a positive "origin lacks it"; anything else (no URL,
// unreachable, auth) is an error. out is what ls-remote printed.
func lsRemoteBranch(originURL, branch string, timeout time.Duration) (out []byte, found bool, err error) {
	if strings.TrimSpace(originURL) == "" {
		return nil, false, errors.New("the repository has no origin remote")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", lsRemoteArgs(originURL, branch)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = dockerWaitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err = cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		// git itself exited 0 — a non-zero exit surfaces as an *exec.ExitError,
		// not ErrWaitDelay — and only a descendant (e.g. a transport/credential
		// helper that inherited the capture pipe) held it open past
		// dockerWaitDelay. The ref line is already complete in out, so this is
		// not a failure: treating it as one would discard a healthy ls-remote
		// answer and refuse a session restore whose branch is on origin
		// (#1967 convention, same guard as originRemoteURL and dockerExec).
		err = nil
	}
	if err == nil {
		return out, true, nil
	}
	var exit *exec.ExitError
	// --exit-code makes 2 mean "reached origin, no matching ref"; any other
	// failure says nothing about the ref.
	if errors.As(err, &exit) && exit.ExitCode() == 2 && ctx.Err() == nil {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("git ls-remote: %w: %s", err, strings.TrimSpace(stderr.String()+string(out)))
}
