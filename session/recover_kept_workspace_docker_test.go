package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDockerKeptCLI answers the docker calls the kept-workspace check makes
// and records every call. images lists the labelled check images the engine
// holds; a commit adds one, an rmi removes it.
type fakeDockerKeptCLI struct {
	inspect    string
	inspectErr error
	commitErr  error
	answer     string
	answerErr  error
	rmiErr     error
	images     []string
	calls      [][]string
}

func (f *fakeDockerKeptCLI) exec(_ context.Context, _ []string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string(nil), args...))
	switch args[0] {
	case "inspect":
		return []byte(f.inspect), f.inspectErr
	case "commit":
		// The engine finishes the commit even when the CLI's wait timed out,
		// and podman prints progress before the ID: neither is read.
		f.images = append(f.images, args[len(args)-1])
		return []byte("Getting image source signatures\nWriting manifest to image destination\n"), f.commitErr
	case "images":
		return []byte(strings.Join(f.images, "\n")), nil
	case "rmi":
		if f.rmiErr != nil {
			return nil, f.rmiErr
		}
		f.images = slices.DeleteFunc(f.images, func(id string) bool { return id == args[len(args)-1] })
		return nil, nil
	case "exec", "run":
		return []byte(f.answer), f.answerErr
	case "rm", "ps":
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
// copy under one fixed name per session, with no network and no session
// environment passed in, removed by label whatever happens.
func TestDockerKeptWorkspaceCheck(t *testing.T) {
	const labels = `"labels":{"af.session":"s","af.home":"/home/af"}`
	running := `{"running":true,` + labels + `,"mounts":[]}`
	stopped := "WARNING: a CLI notice on stderr\n" + `{"running":false,` + labels + `,"mounts":[]}`
	tag := "af-kept-check:" + dockerKeptName("s", "/home/af")

	f := &fakeDockerKeptCLI{inspect: running, answer: "UNCOMMITTED /af-s\n" + keptWorkMarker + "\n"}
	err := dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uncommitted /af-s")
	assert.Contains(t, err.Error(), "--force-reap -- s")
	assert.Equal(t, []string{"exec", "c0ffee", "env", "-i", dockerKeptEnvPath, "sh", "-c"}, f.call("exec")[:7])

	f = &fakeDockerKeptCLI{inspect: stopped, answer: "** WARNING: something\n" + keptWorkMarker + "\n"}
	require.NoError(t, dockerKeptRow(t, f).refuseReplacingUnsavedWork(), "a clean stopped container is replaced")
	assert.Equal(t, []string{"commit", "--change", "LABEL " + dockerKeptCheckLabel + "=1", "c0ffee", tag}, f.call("commit"))
	run := strings.Join(f.call("run"), " ")
	for _, want := range []string{"--network none", "--entrypoint sh", "--label " + dockerSessionLabel + "= ", " " + tag + " ", "exec env -i " + dockerKeptEnvPath} {
		assert.Contains(t, run, want)
	}
	for _, never := range []string{" -e ", " --env", " -v ", " --volume", " --mount", " --env-file"} {
		assert.NotContains(t, run, never, "nothing of the session is passed in")
	}
	assert.Empty(t, f.images, "the copy is removed afterwards")
	assert.Contains(t, f.call("images"), "label="+dockerSessionLabel+"=s", "leftovers are found by the session's labels")

	// A commit the CLI gave up on still leaves an image; the next attempt
	// removes it before committing again, under the same name.
	f = &fakeDockerKeptCLI{inspect: stopped, commitErr: fmt.Errorf("docker timed out: %w", context.DeadlineExceeded)}
	f.exec(context.Background(), nil, "commit", "c0ffee", tag) // the earlier attempt's leftover
	f.rmiErr = errors.New("conflict")
	f.calls = nil
	err = dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	assert.ErrorIs(t, err, ErrKeptWorkspaceUnanswered, "a leftover that cannot be removed is a wait")
	assert.Nil(t, f.call("commit"), "and no second copy is made")
	f.rmiErr = nil
	err = dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	assert.ErrorIs(t, err, ErrKeptWorkspaceUnanswered, "a commit that timed out is a wait")
	assert.Empty(t, f.images, "and leaves nothing behind")

	for _, gone := range []string{"Error: No such container: c0ffee", "Error: no such container c0ffee", "error: no such object: c0ffee"} {
		f = &fakeDockerKeptCLI{inspect: gone, inspectErr: errors.New("exit status 1")}
		require.NoError(t, dockerKeptRow(t, f).refuseReplacingUnsavedWork(), "gone, in docker's or podman's words: %q", gone)
	}

	f = &fakeDockerKeptCLI{inspect: `{"running":false,` + labels + `,"mounts":[{"Destination":"/workspace"}]}`}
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
