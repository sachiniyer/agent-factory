package session

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

var pastedImageSamples = map[string][]byte{
	".png":  []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"),
	".jpg":  {0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F'},
	".gif":  []byte("GIF89a\x01\x00\x01\x00"),
	".webp": []byte("RIFF\x24\x00\x00\x00WEBPVP8 "),
}

func TestPastedImageExtAcceptsTheFourFormatsByContent(t *testing.T) {
	for want, data := range pastedImageSamples {
		got, err := PastedImageExt(data)
		if err != nil || got != want {
			t.Errorf("PastedImageExt(%s sample) = %q, %v; want %q", want, got, err, want)
		}
	}
	for _, data := range [][]byte{
		nil,
		[]byte("<svg xmlns='http://www.w3.org/2000/svg'/>"),
		[]byte("RIFF\x24\x00\x00\x00WAVEfmt "),
		[]byte("hello.png"),
		[]byte("BM\x00\x00"), // BMP is not on the list
	} {
		if _, err := PastedImageExt(data); !errors.Is(err, ErrNotAnImage) {
			t.Errorf("PastedImageExt(%q) err = %v; want ErrNotAnImage", data, err)
		}
	}
	big := append(append([]byte{}, pastedImageSamples[".png"]...), make([]byte, MaxPastedImageBytes)...)
	if _, err := PastedImageExt(big); !errors.Is(err, ErrImageTooLarge) {
		t.Errorf("oversize err = %v; want ErrImageTooLarge", err)
	}
}

func TestSavePastedImageNamesAndProtectsTheFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "af-images", "sid")
	data := pastedImageSamples[".png"]
	path, err := SavePastedImage(dir, data)
	if err != nil {
		t.Fatalf("SavePastedImage: %v", err)
	}
	if !filepath.IsAbs(path) || filepath.Dir(path) != dir {
		t.Fatalf("path %q is not an absolute path in %q", path, dir)
	}
	base := filepath.Base(path)
	if !strings.HasPrefix(base, "image-") || !strings.HasSuffix(base, ".png") || strings.ContainsAny(base, " '\"\\") {
		t.Fatalf("file name %q is not af's image-<hex>.png", base)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("saved bytes = %q, %v", got, err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v; want 0600", st.Mode().Perm())
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v; want 0700", st.Mode().Perm())
	}
	second, err := SavePastedImage(dir, data)
	if err != nil || second == path {
		t.Fatalf("a second save = %q, %v; want a distinct file", second, err)
	}
	if _, err := SavePastedImage(dir, []byte("text")); !errors.Is(err, ErrNotAnImage) {
		t.Fatalf("a non-image save err = %v; want ErrNotAnImage", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Fatalf("dir holds %d files; a refused save must write nothing", len(entries))
	}
}

func TestLocalPastedImagesGoWithTheSession(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", t.TempDir())
	home, err := config.GetConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	inst := &Instance{Title: "s", ID: "sid-1"}
	path, err := (&localAgentServer{inst: inst}).PasteImage(pastedImageSamples[".gif"])
	if err != nil {
		t.Fatalf("PasteImage: %v", err)
	}
	if want := filepath.Join(home, "af-images", "sid-1"); filepath.Dir(path) != want {
		t.Fatalf("image saved in %q; want %q", filepath.Dir(path), want)
	}
	other, err := (&localAgentServer{inst: &Instance{Title: "o", ID: "sid-2"}}).PasteImage(pastedImageSamples[".jpg"])
	if err != nil {
		t.Fatal(err)
	}

	DiscardLocalSetupPayload("s", "sid-1")
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("session's image dir survived its discard: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("a sibling session's image went too: %v", err)
	}

	SweepStaleSetupPayloads(map[string]bool{})
	if _, err := os.Stat(filepath.Dir(other)); !os.IsNotExist(err) {
		t.Fatalf("the sweep left a stale image dir: %v", err)
	}

	if _, err := (&localAgentServer{inst: &Instance{Title: "bad", ID: ".."}}).PasteImage(pastedImageSamples[".png"]); err == nil {
		t.Fatal("an id that is not one path element must not name an image dir")
	}
}

func TestRemotePasteImageGoesToAnAdvertisingSandbox(t *testing.T) {
	w := newTabWireServer(t).route("/v1/agent/paste-image", map[string]any{"path": "/home/u/.af-sessions/x/af-images/image-ab.png"})
	srv := httptest.NewServer(w.mux)
	defer srv.Close()

	s := frameServer(t, w, srv.URL, PasteImageFeature)
	path, err := s.PasteImage(pastedImageSamples[".png"])
	require.NoError(t, err)
	assert.Equal(t, "/home/u/.af-sessions/x/af-images/image-ab.png", path)
	w.mu.Lock()
	assert.Equal(t, base64.StdEncoding.EncodeToString(pastedImageSamples[".png"]), w.bodies["/v1/agent/paste-image"]["data"], "the bytes travel as base64")
	w.mu.Unlock()
}

func TestRemotePasteImageRefusesWithoutTheNetwork(t *testing.T) {
	var calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) { calls.Add(1) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	w := newTabWireServer(t)

	old := frameServer(t, w, srv.URL, tabAPIFeature)
	_, err := old.PasteImage(pastedImageSamples[".png"])
	assert.ErrorIs(t, err, ErrPasteImageUnsupported, "an older agent-server is named as one")
	assert.Contains(t, err.Error(), "older af")

	current := frameServer(t, w, srv.URL, PasteImageFeature)
	_, err = current.PasteImage([]byte("not an image"))
	assert.ErrorIs(t, err, ErrNotAnImage, "the daemon side checks before it sends")

	assert.Zero(t, calls.Load(), "none of these may reach the network")
}
