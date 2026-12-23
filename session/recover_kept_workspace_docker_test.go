package session

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDockerKeptCLI answers the docker calls the kept-workspace check makes
// and records every call.
type fakeDockerKeptCLI struct {
	inspect    string
	inspectErr error
	answer     string
	answerErr  error
	calls      [][]string
}

func (f *fakeDockerKeptCLI) exec(_ context.Context, _ []string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	switch args[0] {
	case "inspect":
		return []byte(f.inspect), f.inspectErr
	case "commit":
		return []byte("sha256:snap\n"), nil
	case "exec", "run":
		return []byte(f.answer), f.answerErr
	case "rm", "rmi":
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected docker call %v", args)
}

func (f *fakeDockerKeptCLI) call(verb string) []string {
	for _, c := range f.calls {
		if c[0] == verb {
			return c
		}
	}
	return nil
}

func dockerKeptRow(t *testing.T, f *fakeDockerKeptCLI) *Instance {
	t.Helper()
	t.Cleanup(SetDockerExecForTest(f.exec))
	dp := &dockerProvisioner{spec: ProvisionSpec{Title: "s"}, containerID: "c0ffee"}
	return &Instance{Title: "s", Path: "/repo", backend: &dockerBackend{containerID: "c0ffee", provisioner: dp}}
}

// A container stopped by docker stop keeps /workspace in its writable layer,
// which the replacement's docker rm -f deletes (#8737). The check asks a
// running container with docker exec, and a stopped one through a throwaway
// copy with no network, no mounts and no session environment, removed
// whatever happens.
func TestDockerKeptWorkspaceCheck(t *testing.T) {
	const running = `{"running":true,"mounts":[]}`
	const stopped = `{"running":false,"mounts":[]}`

	f := &fakeDockerKeptCLI{inspect: running, answer: "UNCOMMITTED /af-s\n" + keptWorkMarker + "\n"}
	err := dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uncommitted /af-s")
	assert.Contains(t, err.Error(), "--force-reap -- s")
	assert.Equal(t, []string{"exec", "c0ffee", "env", "-i", dockerKeptEnvPath, "sh", "-c"}, f.call("exec")[:7])

	f = &fakeDockerKeptCLI{inspect: stopped, answer: "** WARNING: something\n" + keptWorkMarker + "\n"}
	require.NoError(t, dockerKeptRow(t, f).refuseReplacingUnsavedWork(), "a clean stopped container is replaced")
	commit := f.call("commit")
	require.NotNil(t, commit)
	assert.Contains(t, commit, "LABEL "+dockerKeptCheckLabel+"=1")
	run := strings.Join(f.call("run"), " ")
	assert.Contains(t, run, "--network none")
	assert.Contains(t, run, "--entrypoint sh")
	assert.Contains(t, run, "exec env -i "+dockerKeptEnvPath)
	for _, never := range []string{" -e ", " --env", " -v ", " --volume", " --mount", " --env-file"} {
		assert.NotContains(t, run, never, "the check gets nothing of the session")
	}
	assert.Equal(t, "rmi", f.calls[len(f.calls)-1][0], "the throwaway image is removed")
	assert.Contains(t, f.calls[len(f.calls)-1], "sha256:snap")

	f = &fakeDockerKeptCLI{inspect: stopped, answerErr: fmt.Errorf("docker timed out: %w", context.DeadlineExceeded)}
	err = dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	assert.ErrorIs(t, err, ErrKeptWorkspaceUnanswered, "a check that ran out of time is a wait")
	assert.NotNil(t, f.call("rmi"), "and the throwaway image is still removed")
	assert.NotNil(t, f.call("rm"), "and so is its container")

	f = &fakeDockerKeptCLI{inspect: "Error: No such container: c0ffee", inspectErr: errors.New("exit status 1")}
	require.NoError(t, dockerKeptRow(t, f).refuseReplacingUnsavedWork(), "a container that is gone is replaced")

	f = &fakeDockerKeptCLI{inspect: `{"running":false,"mounts":[{"Destination":"/workspace"}]}`}
	err = dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	require.Error(t, err, "a snapshot cannot read a mount, so it cannot tell")
	assert.Contains(t, err.Error(), "unreadable /workspace")
	assert.Nil(t, f.call("commit"))

	f = &fakeDockerKeptCLI{inspect: stopped}
	i := dockerKeptRow(t, f)
	i.backend.(*dockerBackend).provisioner.reaped = true
	require.NoError(t, i.refuseReplacingUnsavedWork())
	assert.Empty(t, f.calls, "an already reaped container is gone")
}

// The orphan sweep removes the check's throwaways a crash left on this home.
func TestSweepKeptCheckLeftovers(t *testing.T) {
	var removed []string
	defer SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		switch args[0] {
		case "ps":
			assert.Contains(t, args, "label="+dockerHomeLabel+"=/home/af")
			return []byte("cid1\n"), nil
		case "images":
			return []byte("img1\n"), nil
		default:
			removed = append(removed, strings.Join(args, " "))
			return nil, nil
		}
	})()
	sweepKeptCheckLeftovers(nil, "/home/af")
	assert.Equal(t, []string{"rm -f cid1", "rmi -f img1"}, removed)
}
