package daemon

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
)

var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

// #8902: the agent-server advertises image-paste and saves a checked image in
// its own session dir, under a name it picks; anything else is refused and
// nothing is written.
func TestHeadlessPasteImage(t *testing.T) {
	require.True(t, slices.Contains(agentServerWireFeatures, session.PasteImageFeature))
	sessionDir := t.TempDir()
	old := pasteImageSessionDir
	pasteImageSessionDir = func() (string, error) { return sessionDir, nil }
	t.Cleanup(func() { pasteImageSessionDir = old })

	hs := &headlessServer{as: newFakeHeadlessAgentServer(), title: "probe", events: newEventsHub()}
	var resp agentPasteImageResponse
	require.NoError(t, hs.PasteImage(agentPasteImageRequest{Data: pngHeader}, &resp))
	assert.Equal(t, filepath.Join(sessionDir, "af-images"), filepath.Dir(resp.Path))
	got, err := os.ReadFile(resp.Path)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(pngHeader, got))

	err = hs.PasteImage(agentPasteImageRequest{Data: []byte("#!/bin/sh\n")}, &resp)
	assert.ErrorIs(t, err, session.ErrNotAnImage)
	entries, _ := os.ReadDir(filepath.Join(sessionDir, "af-images"))
	assert.Len(t, entries, 1, "a refused image writes nothing")
}

// Codex on #8904: a Docker session's session dir is /usr/local/bin, which a
// non-root runtime user cannot write. The image then goes to a private temp
// dir instead of failing behind an advertised feature.
func TestHeadlessPasteImageFallsBackWhenTheSessionDirIsNotWritable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "binary")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	old := pasteImageSessionDir
	// A dir under a regular file can never be created, root or not.
	pasteImageSessionDir = func() (string, error) { return blocker, nil }
	t.Cleanup(func() { pasteImageSessionDir = old })
	t.Setenv("TMPDIR", t.TempDir())
	pasteImageTemp.Lock()
	pasteImageTemp.dir = ""
	pasteImageTemp.Unlock()

	hs := &headlessServer{as: newFakeHeadlessAgentServer(), title: "probe", events: newEventsHub()}
	var first, second agentPasteImageResponse
	require.NoError(t, hs.PasteImage(agentPasteImageRequest{Data: pngHeader}, &first))
	require.NoError(t, hs.PasteImage(agentPasteImageRequest{Data: pngHeader}, &second))
	dir := filepath.Dir(first.Path)
	assert.Equal(t, os.Getenv("TMPDIR"), filepath.Dir(dir), "the fallback is a temp dir")
	assert.Equal(t, dir, filepath.Dir(second.Path), "one fallback dir per process")
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
}

// The daemon route refuses what the client got wrong with a status of its own,
// before it resolves any session, and never echoes the bytes.
func TestPasteImageRefusals(t *testing.T) {
	cs := &controlServer{}
	cases := []struct {
		name   string
		req    PasteImageRequest
		status int
	}{
		{"no id", PasteImageRequest{Data: pngHeader}, http.StatusBadRequest},
		{"not an image", PasteImageRequest{ID: "s", Data: []byte("secret text, not an image")}, http.StatusBadRequest},
		{"too large", PasteImageRequest{ID: "s", Data: append(append([]byte{}, pngHeader...), make([]byte, session.MaxPastedImageBytes)...)}, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		err := cs.PasteImage(tc.req, &PasteImageResponse{})
		var shaped interface{ HTTPStatus() int }
		require.True(t, errors.As(err, &shaped), "%s: %v", tc.name, err)
		assert.Equal(t, tc.status, shaped.HTTPStatus(), tc.name)
		assert.NotContains(t, err.Error(), "secret text", tc.name)
	}
}
