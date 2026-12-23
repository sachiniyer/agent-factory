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
	images     []string           // tags, in commit order
	labelOf    map[string]string  // tag → its af.kept-check value
	runHook    func(image string) // runs inside a check's run, for interleaving
	answerFor  map[string]string  // image → answer, when set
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
		tag := args[len(args)-1]
		f.images = append(f.images, tag)
		if f.labelOf == nil {
			f.labelOf = map[string]string{}
		}
		for i, a := range args {
			if a == "--change" {
				_, f.labelOf[tag], _ = strings.Cut(args[i+1], "=")
			}
		}
		return []byte("Getting image source signatures\nWriting manifest to image destination\n"), f.commitErr
	case "images":
		want := ""
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "label="+dockerKeptCheckLabel+"="); ok {
				want = v
			}
		}
		var out []string
		for _, tag := range f.images {
			if f.labelOf[tag] == want {
				out = append(out, tag)
			}
		}
		return []byte(strings.Join(out, "\n")), nil
	case "rmi":
		if f.rmiErr != nil {
			return nil, f.rmiErr
		}
		f.images = slices.DeleteFunc(f.images, func(id string) bool { return id == args[len(args)-1] })
		return nil, nil
	case "run":
		image := ""
		for i, a := range args {
			if a == "sh" && args[i-1] == "--entrypoint" {
				image = args[i+1]
			}
		}
		if f.runHook != nil {
			hook := f.runHook
			f.runHook = nil
			hook(image)
		}
		if !slices.Contains(f.images, image) {
			return []byte("Error: No such image: " + image), errors.New("exit status 125")
		}
		if a, ok := f.answerFor[image]; ok {
			return []byte(a), nil
		}
		return []byte(f.answer), f.answerErr
	case "exec":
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
	return dockerKeptRowFor(t, f, "c0ffee")
}

func dockerKeptRowFor(t *testing.T, f *fakeDockerKeptCLI, id string) *Instance {
	t.Helper()
	t.Cleanup(SetDockerExecForTest(f.exec))
	dp := &dockerProvisioner{spec: ProvisionSpec{Title: "s"}, containerID: id}
	return &Instance{Title: "s", Path: "/repo", backend: &dockerBackend{containerID: id, provisioner: dp}}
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
	tag := "af-kept-check:c0ffee"

	f := &fakeDockerKeptCLI{inspect: running, answer: "UNCOMMITTED /af-s\n" + keptWorkMarker + "\n"}
	err := dockerKeptRow(t, f).refuseReplacingUnsavedWork()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "uncommitted /af-s")
	assert.Contains(t, err.Error(), "--force-reap -- s")
	assert.Equal(t, []string{"exec", "c0ffee", "env", "-i", dockerKeptEnvPath, "sh", "-c"}, f.call("exec")[:7])

	f = &fakeDockerKeptCLI{inspect: stopped, answer: "** WARNING: something\n" + keptWorkMarker + "\n"}
	require.NoError(t, dockerKeptRow(t, f).refuseReplacingUnsavedWork(), "a clean stopped container is replaced")
	assert.Equal(t, []string{"commit", "--change", "LABEL " + dockerKeptCheckLabel + "=c0ffee", "c0ffee", tag}, f.call("commit"))
	run := strings.Join(f.call("run"), " ")
	for _, want := range []string{"--network none", "--entrypoint sh", "--label " + dockerSessionLabel + "= ", " " + tag + " ", "exec env -i " + dockerKeptEnvPath} {
		assert.Contains(t, run, want)
	}
	for _, never := range []string{" -e ", " --env", " -v ", " --volume", " --mount", " --env-file"} {
		assert.NotContains(t, run, never, "nothing of the session is passed in")
	}
	assert.Empty(t, f.images, "the copy is removed afterwards")
	assert.Contains(t, f.call("images"), "label="+dockerKeptCheckLabel+"=c0ffee", "leftovers are found by the container's own label")

	// A commit the CLI gave up on still leaves an image; the next attempt
	// removes it before committing again, under the same name.
	f = &fakeDockerKeptCLI{inspect: stopped, commitErr: fmt.Errorf("docker timed out: %w", context.DeadlineExceeded)}
	f.exec(context.Background(), nil, "commit", "--change", "LABEL "+dockerKeptCheckLabel+"=c0ffee", "c0ffee", tag) // the earlier attempt's leftover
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

// Two same-titled sessions of different repositories share a slug and a home,
// but never a copy (#8743 review): B's whole check, cleanup and commit
// included, runs between A's commit and A's run, and A still answers for A.
func TestDockerKeptChecksOfTwoContainersNeverShareACopy(t *testing.T) {
	f := &fakeDockerKeptCLI{inspect: `{"running":false,"mounts":[]}`, answerFor: map[string]string{
		"af-kept-check:aaaaaaaaaaaa": "UNCOMMITTED /af-s\n" + keptWorkMarker + "\n",
		"af-kept-check:bbbbbbbbbbbb": keptWorkMarker + "\n",
	}}
	a := dockerKeptRowFor(t, f, "aaaaaaaaaaaa1111")
	b := dockerKeptRowFor(t, f, "bbbbbbbbbbbb2222")
	var bErr error
	f.runHook = func(string) { bErr = b.refuseReplacingUnsavedWork() }
	aErr := a.refuseReplacingUnsavedWork()
	require.NoError(t, bErr, "B's own copy is clean")
	require.Error(t, aErr, "A still answers for A, though B's check ran in between")
	assert.Contains(t, aErr.Error(), "uncommitted /af-s")
	assert.Empty(t, f.images, "both copies are removed")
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
