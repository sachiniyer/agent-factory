package app

import (
	"bytes"
	"fmt"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/store"
)

// titleTestHome is a home whose Run has pushed the user's title, scoped to the
// project "repo".
func titleTestHome(t *testing.T) (*home, *store.Projection) {
	t.Helper()
	proj := store.NewProjection()
	h := &home{store: proj, sidebar: ui.NewSidebar(proj)}
	h.sidebar.SetProjectName("repo")
	h.titlePushed.Store(true)
	return h, proj
}

func titleInstance(t *testing.T, title string, needsYou bool) *session.Instance {
	t.Helper()
	inst, err := session.NewInstance(session.InstanceOptions{Title: title, Path: t.TempDir(), Program: "test"})
	require.NoError(t, err)
	inst.SetBackend(session.NewFakeBackend())
	inst.SetStartedForTest(true)
	inst.SetStatusForTest(session.Ready)
	if needsYou {
		_, err = inst.SetAttention("which file?", time.Now())
		require.NoError(t, err)
	}
	return inst
}

// writtenTitle runs a title command and returns the title it sets; "" for nil.
func writtenTitle(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		return ""
	}
	return fmt.Sprint(cmd())
}

// #8449 TP-5: the title follows the needs-you count through 0, 1, 2 and back
// to 0, and is written only when it changes.
func TestTerminalTitleFollowsNeedsYouCount(t *testing.T) {
	h, proj := titleTestHome(t)
	proj.AddInstance(titleInstance(t, "quiet", false))()

	assert.Equal(t, "af · repo", writtenTitle(t, h.terminalTitleCmd()), "the first Update writes the plain title")
	assert.Nil(t, h.terminalTitleCmd(), "an unchanged title is not rewritten")

	asksOne := titleInstance(t, "asks-one", true)
	proj.AddInstance(asksOne)()
	assert.Equal(t, "(1) af · repo", writtenTitle(t, h.terminalTitleCmd()))
	assert.Nil(t, h.terminalTitleCmd())

	asksTwo := titleInstance(t, "asks-two", true)
	proj.AddInstance(asksTwo)()
	assert.Equal(t, "(2) af · repo", writtenTitle(t, h.terminalTitleCmd()))
	assert.Nil(t, h.terminalTitleCmd())

	asksOne.ReconcileAttention(nil)
	asksTwo.ReconcileAttention(nil)
	assert.Equal(t, "af · repo", writtenTitle(t, h.terminalTitleCmd()), "the count leaves the title at zero")
	assert.Nil(t, h.terminalTitleCmd())
}

// The title count is the Sessions header's count: the same predicate the
// interactive status bar reads.
func TestTerminalTitleCountMatchesStatusBar(t *testing.T) {
	h, proj := titleTestHome(t)
	proj.AddInstance(titleInstance(t, "asks", true))()
	proj.AddInstance(titleInstance(t, "quiet", false))()
	assert.Equal(t, 1, h.liveAttentionCount())
}

// No title is written before Run pushed the user's own (a headless home), or
// while an attach holds the terminal; once the terminal is back the title is
// written again even though af's value did not change.
func TestTerminalTitleGates(t *testing.T) {
	proj := store.NewProjection()
	headless := &home{store: proj, sidebar: ui.NewSidebar(proj)}
	assert.Nil(t, headless.terminalTitleCmd(), "no title af could not restore")

	h, _ := titleTestHome(t)
	require.NotNil(t, h.terminalTitleCmd())

	h.attached.Store(true)
	h.titleStale.Store(true)
	assert.Nil(t, h.terminalTitleCmd(), "nothing is written while an attach owns the terminal")

	h.attached.Store(false)
	assert.Equal(t, "af · repo", writtenTitle(t, h.terminalTitleCmd()),
		"after the attach the unchanged title is written again")
	assert.Nil(t, h.terminalTitleCmd())
}

// At launch the rail chip has no name yet; the title names the repo the run
// is scoped to, and registry mode (no repo) reads plain "af".
func TestTerminalTitleProjectAtLaunch(t *testing.T) {
	proj := store.NewProjection()
	h := &home{store: proj, sidebar: ui.NewSidebar(proj), repoRoot: "/work/my-repo"}
	h.titlePushed.Store(true)
	assert.Equal(t, "af · my-repo", writtenTitle(t, h.terminalTitleCmd()))

	h.sidebar.SetProjectName("other")
	assert.Equal(t, "af · other", writtenTitle(t, h.terminalTitleCmd()), "a project switch renames the title")

	h.sidebar.SetProjectName("")
	h.repoRoot = ""
	assert.Equal(t, "af", writtenTitle(t, h.terminalTitleCmd()), "registry mode names no project")
}

// withTerminalTitle keeps the Update's own command and adds the title write.
func TestWithTerminalTitleKeepsTheUpdateCommand(t *testing.T) {
	h, _ := titleTestHome(t)
	assert.Nil(t, (&home{}).withTerminalTitle(nil))
	own := func() tea.Msg { return "own" }
	batch := h.withTerminalTitle(own)
	require.NotNil(t, batch)
	msgs, ok := batch().(tea.BatchMsg)
	require.True(t, ok, "the update's command and the title are batched")
	assert.Len(t, msgs, 2)
	assert.Equal(t, "own", fmt.Sprint(h.withTerminalTitle(own)()), "no title change: the command is passed through")
}

// The user's title is pushed once and popped once, whichever exit path runs
// first, and the signal guard pops it before re-raising.
func TestTerminalTitleRestore(t *testing.T) {
	h := &home{}
	var out bytes.Buffer
	h.popTerminalTitle(&out)
	assert.Empty(t, out.String(), "nothing to pop before a push")

	h.pushTerminalTitle(&out)
	h.pushTerminalTitle(&out)
	assert.Equal(t, ui.TerminalTitlePush, out.String(), "pushed once")

	out.Reset()
	h.popTerminalTitle(&out)
	h.popTerminalTitle(&out)
	assert.Equal(t, ui.TerminalTitlePop, out.String(), "popped once: a second exit path cannot pop the user's own entry")
	assert.Nil(t, h.terminalTitleCmd(), "no title is written after the pop")

	sig := &home{}
	var sigOut bytes.Buffer
	sig.pushTerminalTitle(&sigOut)
	sigOut.Reset()
	killed := false
	exitOnSignal(sig, syscall.SIGHUP, &sigOut, func() {}, func(syscall.Signal) {
		assert.Equal(t, ui.TerminalTitlePop, sigOut.String(), "the title is restored before the re-raise")
		killed = true
	})
	assert.True(t, killed)
}
