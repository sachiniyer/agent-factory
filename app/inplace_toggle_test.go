package app

import (
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
)

// The naming form's checkout toggle (#8449) is the TUI half of
// `af sessions create --here`. These drive the real key path, like the backend
// and account field tests beside them.

func TestNamingFormInPlaceToggleReachesSessionStartRequest(t *testing.T) {
	h := newTestHome(t)
	h.errBox.SetSize(200, 1)
	h.menu.SetSize(200, 1)
	got := recordStartRequest(t)
	startNaming(t, h, "in-my-checkout")

	pressExpectingNotice(t, h, tea.KeyMsg{Type: tea.KeyCtrlT})
	require.True(t, h.pendingInPlace, "ctrl+t must turn the checkout toggle on")
	require.Equal(t, stateNew, h.state, "the toggle has no overlay; the form stays open")
	assert.Contains(t, xansi.Strip(h.errBox.String()), inPlaceOnHint,
		"the bar must say what the toggle means")
	assert.Contains(t, xansi.Strip(h.menu.String()), "project checkout ✓",
		"the hint must confirm the toggle is on until Enter")

	pressFormKey(t, h, tea.KeyMsg{Type: tea.KeyEnter})

	assert.True(t, got.InPlace, "the toggle must ride the request as CreateSessionRequest.InPlace")
	assert.Equal(t, "in-my-checkout", got.Title)
	assert.False(t, h.pendingInPlace, "a submitted form must not leak the toggle into the next create")
}

func TestNamingFormInPlaceDefaultsOffAndTogglesBack(t *testing.T) {
	h := newTestHome(t)
	h.errBox.SetSize(200, 1)
	h.menu.SetSize(200, 1)
	got := recordStartRequest(t)
	startNaming(t, h, "new-worktree")

	assert.Contains(t, xansi.Strip(h.menu.String()), "project checkout",
		"the form must advertise the toggle")
	assert.NotContains(t, xansi.Strip(h.menu.String()), "project checkout ✓",
		"the toggle is off by default")

	pressExpectingNotice(t, h, tea.KeyMsg{Type: tea.KeyCtrlT})
	pressExpectingNotice(t, h, tea.KeyMsg{Type: tea.KeyCtrlT})
	require.False(t, h.pendingInPlace, "a second ctrl+t turns the toggle back off")
	assert.Contains(t, xansi.Strip(h.errBox.String()), inPlaceOffHint)

	pressFormKey(t, h, tea.KeyMsg{Type: tea.KeyEnter})
	assert.False(t, got.InPlace, "an untouched (or toggled-back) form creates a new worktree")
}

func TestNamingFormInPlaceClearedOnCancel(t *testing.T) {
	h := newTestHome(t)
	h.errBox.SetSize(200, 1)
	startNaming(t, h, "cancelled")

	pressExpectingNotice(t, h, tea.KeyMsg{Type: tea.KeyCtrlT})
	require.True(t, h.pendingInPlace)
	pressFormKey(t, h, tea.KeyMsg{Type: tea.KeyEsc})
	assert.False(t, h.pendingInPlace, "esc must clear the toggle with the rest of the form")
}

// An in-place create on an off-box backend is refused before submit, with the
// daemon's own words (session.InPlaceBackendConflict), and the form keeps the
// draft so the user can drop one of the two.
func TestNamingFormInPlaceRefusesOffBoxBackendBeforeSubmit(t *testing.T) {
	h := newTestHome(t)
	h.errBox.SetSize(400, 1)
	got := recordStartRequest(t)
	inst := startNaming(t, h, "here-in-docker")
	h.pendingBackend = config.BackendDocker
	pressExpectingNotice(t, h, tea.KeyMsg{Type: tea.KeyCtrlT})

	pressExpectingNotice(t, h, tea.KeyMsg{Type: tea.KeyEnter})

	assert.Equal(t, stateNew, h.state, "the refused form must stay open")
	assert.Empty(t, got.Title, "nothing may reach the daemon")
	want := session.InPlaceBackendConflict(session.InstanceOptions{
		Backend: session.BackendKind(config.BackendDocker), InPlace: true,
	}, inst.Path)
	require.Error(t, want)
	require.True(t, errors.Is(want, session.ErrInPlaceRemoteBackend))
	full, _ := h.errBox.RetainedNotice()
	assert.Equal(t, want.Error(), full, "the refusal is the daemon's, verbatim")
	assert.True(t, h.pendingInPlace, "the draft keeps the toggle")
}

func TestNamingFormInPlaceHighlightNamesTheVariantAboutToShow(t *testing.T) {
	h := newTestHome(t)
	startNaming(t, h, "highlight")
	cmd, early := h.handleMenuHighlighting(tea.KeyMsg{Type: tea.KeyCtrlT})
	require.False(t, early)
	require.NotNil(t, cmd, "ctrl+t is one of the form's hinted keys")
}

func TestGeneralHelpNamesTheCheckoutToggle(t *testing.T) {
	content := helpTypeGeneral{}.toContent()
	require.True(t, strings.Contains(content, helpKey(keys.KeySetInPlace)),
		"the legend must name the checkout toggle's key; got:\n%s", content)
	require.Contains(t, content, "account · project checkout")
}

// The "Session created" card must not promise an isolated worktree to a session
// that works in the project checkout (#8449).
func TestInstanceStartHelpNamesTheProjectCheckoutForAnInPlaceSession(t *testing.T) {
	base, err := session.NewInstance(session.InstanceOptions{
		Title: "here", Path: t.TempDir(), Program: "claude",
	})
	require.NoError(t, err)
	data := base.ToInstanceData()
	data.Status = session.Running
	data.Liveness = session.LiveRunning
	data.Branch = "main"
	data.Worktree = session.GitWorktreeData{
		RepoPath: data.Path, WorktreePath: data.Path, SessionName: data.Title,
		BranchName: "main", ExternalWorktree: true,
	}
	inst, err := session.FromInstanceData(data)
	require.NoError(t, err)
	require.True(t, inst.IsExternalWorktree(), "precondition: the row is in place")

	content := xansi.Strip(helpStart(inst).toContent())
	assert.Contains(t, content, "(the project checkout · no worktree)")
	assert.NotContains(t, content, "isolated worktree")

	worktree := xansi.Strip(helpStart(newStartedInstance(t, "isolated")).toContent())
	assert.Contains(t, worktree, "isolated worktree", "an ordinary session keeps its wording")
}

// Clicking the toggle's footer hint must press ctrl+t: the hint registers a
// click zone, and an unsynthesizable key would make it decoration (#8449).
func TestNamingFormInPlaceHintClickSynthesizesCtrlT(t *testing.T) {
	msg, ok := keyMsgFromString(helpKey(keys.KeySetInPlace))
	require.True(t, ok, "the checkout hint's key must synthesize")
	require.Equal(t, tea.KeyCtrlT, msg.Type)

	h := newTestHome(t)
	h.errBox.SetSize(200, 1)
	startNaming(t, h, "clicked")
	pressExpectingNotice(t, h, msg)
	require.True(t, h.pendingInPlace, "the synthesized key flips the toggle")
}

// Against a remote daemon the client cannot see the daemon's repo config, so
// the in-place/backend clash is the daemon's call alone (Codex review).
func TestNamingFormInPlaceLeavesBackendClashToARemoteDaemon(t *testing.T) {
	h := newTestHome(t)
	inst := startNaming(t, h, "remote-here")
	h.pendingBackend = config.BackendDocker
	h.pendingInPlace = true
	require.Error(t, h.inPlaceClientRefusal(inst.Path), "precondition: a local target refuses")

	stubRemoteTarget(t)
	assert.NoError(t, h.inPlaceClientRefusal(inst.Path))
}
