package app

import (
	"context"
	"fmt"
	"github.com/sachiniyer/agent-factory/cmd/cmd_test"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"os"
	"strings"
	"testing"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui"
	"github.com/sachiniyer/agent-factory/ui/overlay"
	"github.com/sachiniyer/agent-factory/ui/store"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain runs before all tests to set up the test environment
func TestMain(m *testing.M) {
	sessionenv.HandleInternalExec()
	// #8109: mock executors script no session environment, so they model an
	// unmarked tmux session (kept as ours); real executors keep the home check.
	tmux.SetUnmarkedExecutorsForTest(cmd_test.IsMock)
	// #837: fail the package loudly if any test touches the real config.json.
	verifyRealConfig := testguard.ConfigTripwire()
	// #1056: fail loudly if a test leaks an af_ session onto the ambient tmux
	// server, and default the whole package into a sandboxed
	// AGENT_FACTORY_HOME so stray config/state/log writes land in a temp dir
	// instead of the developer's real one. Sandbox AFTER the tripwires
	// snapshot the real environment, BEFORE logging resolves its file path.
	verifyTmux := testguard.TmuxTripwire()
	restoreHome := testguard.SandboxHome()
	// #1122: default the whole package onto a private tmux server so a test
	// that forgets IsolateTmux can never create or sweep sessions on the
	// developer's real server.
	restoreTmux := testguard.SandboxTmux()
	log.Initialize(false)
	// #8656: the hand-off picker asks the backend catalog for a local row; a
	// test that wants the move row stubs it, the rest get no hook.
	handoffMoveCatalog = func(string) bool { return false }

	// Run all tests
	exitCode := m.Run()
	// The CLI↔daemon integration tests share one af binary built once for the
	// whole package (buildIntegrationBinary), so its temp directory is a
	// package-lifetime resource and this is the only place that can remove it.
	removeIntegrationBinary()
	log.Close()
	restoreTmux()
	restoreHome()
	if err := verifyRealConfig(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		exitCode = 1
	}
	if err := verifyTmux(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		exitCode = 1
	}

	// Exit with the same code as the tests
	os.Exit(exitCode)
}

// TestConfirmationModalStateTransitions tests state transitions without full instance setup
func TestConfirmationModalStateTransitions(t *testing.T) {
	// Create a minimal home struct for testing state transitions
	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
	}

	t.Run("shows confirmation on D press", func(t *testing.T) {
		// Simulate pressing 'D'
		h.state = stateDefault
		h.confirmationOverlay = nil

		// Manually trigger what would happen in handleKeyPress for 'D'
		h.state = stateConfirm
		h.confirmationOverlay = overlay.NewConfirmationOverlay(`Delete session "test"?`)

		assert.Equal(t, stateConfirm, h.state)
		assert.NotNil(t, h.confirmationOverlay)
		assert.False(t, h.confirmationOverlay.Dismissed)
	})

	t.Run("returns to default on y press", func(t *testing.T) {
		// Start in confirmation state
		h.state = stateConfirm
		h.confirmationOverlay = overlay.NewConfirmationOverlay("Test confirmation")

		// Simulate pressing 'y' using HandleKeyPress
		keyMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}
		shouldClose := h.confirmationOverlay.HandleKeyPress(keyMsg)
		if shouldClose {
			h.state = stateDefault
			h.confirmationOverlay = nil
		}

		assert.Equal(t, stateDefault, h.state)
		assert.Nil(t, h.confirmationOverlay)
	})

	t.Run("returns to default on n press", func(t *testing.T) {
		// Start in confirmation state
		h.state = stateConfirm
		h.confirmationOverlay = overlay.NewConfirmationOverlay("Test confirmation")

		// Simulate pressing 'n' using HandleKeyPress
		keyMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}
		shouldClose := h.confirmationOverlay.HandleKeyPress(keyMsg)
		if shouldClose {
			h.state = stateDefault
			h.confirmationOverlay = nil
		}

		assert.Equal(t, stateDefault, h.state)
		assert.Nil(t, h.confirmationOverlay)
	})

	t.Run("returns to default on esc press", func(t *testing.T) {
		// Start in confirmation state
		h.state = stateConfirm
		h.confirmationOverlay = overlay.NewConfirmationOverlay("Test confirmation")

		// Simulate pressing ESC using HandleKeyPress
		keyMsg := tea.KeyMsg{Type: tea.KeyEscape}
		shouldClose := h.confirmationOverlay.HandleKeyPress(keyMsg)
		if shouldClose {
			h.state = stateDefault
			h.confirmationOverlay = nil
		}

		assert.Equal(t, stateDefault, h.state)
		assert.Nil(t, h.confirmationOverlay)
	})
}

// TestConfirmationModalKeyHandling tests the actual key handling in confirmation state
func TestConfirmationModalKeyHandling(t *testing.T) {
	proj := store.NewProjection()
	sidebar := ui.NewSidebar(proj)

	// Create enough of home struct to test handleKeyPress in confirmation state
	h := &home{
		ctx:                 context.Background(),
		state:               stateConfirm,
		appConfig:           config.DefaultConfig(),
		store:               proj,
		sidebar:             sidebar,
		confirmationOverlay: overlay.NewConfirmationOverlay("Kill session?"),
	}
	wireTestPanes(h, proj)

	testCases := []struct {
		name              string
		key               string
		expectedState     state
		expectedDismissed bool
		expectedNil       bool
	}{
		{
			name:              "y key confirms and dismisses overlay",
			key:               "y",
			expectedState:     stateDefault,
			expectedDismissed: true,
			expectedNil:       true,
		},
		{
			name:              "n key cancels and dismisses overlay",
			key:               "n",
			expectedState:     stateDefault,
			expectedDismissed: true,
			expectedNil:       true,
		},
		{
			name:              "esc key cancels and dismisses overlay",
			key:               "esc",
			expectedState:     stateDefault,
			expectedDismissed: true,
			expectedNil:       true,
		},
		{
			name:              "other keys are ignored",
			key:               "x",
			expectedState:     stateConfirm,
			expectedDismissed: false,
			expectedNil:       false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Reset state
			h.state = stateConfirm
			h.confirmationOverlay = overlay.NewConfirmationOverlay("Kill session?")

			// Create key message
			var keyMsg tea.KeyMsg
			if tc.key == "esc" {
				keyMsg = tea.KeyMsg{Type: tea.KeyEscape}
			} else {
				keyMsg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.key)}
			}

			// Call handleKeyPress
			model, _ := h.handleKeyPress(keyMsg)
			homeModel, ok := model.(*home)
			require.True(t, ok)

			assert.Equal(t, tc.expectedState, homeModel.state, "State mismatch for key: %s", tc.key)
			if tc.expectedNil {
				assert.Nil(t, homeModel.confirmationOverlay, "Overlay should be nil for key: %s", tc.key)
			} else {
				assert.NotNil(t, homeModel.confirmationOverlay, "Overlay should not be nil for key: %s", tc.key)
				assert.Equal(t, tc.expectedDismissed, homeModel.confirmationOverlay.Dismissed, "Dismissed mismatch for key: %s", tc.key)
			}
		})
	}
}

// TestConfirmationMessageFormatting pins the delete confirmation's first line.
// Names in TUI confirmations take Go's %q double quotes, the style the tab
// delete dialog already used (#7136): the session dialogs used single quotes,
// so one screen read 'gamma' and the next "watch". %q also escapes a quote
// inside a user-chosen title instead of letting it close the quotation early.
func TestConfirmationMessageFormatting(t *testing.T) {
	testCases := []struct {
		name         string
		sessionTitle string
		firstLine    string
	}{
		{
			name:         "short session name",
			sessionTitle: "my-feature",
			firstLine:    `Delete session "my-feature"?`,
		},
		{
			name:         "long session name",
			sessionTitle: "very-long-feature-branch-name-here",
			firstLine:    `Delete session "very-long-feature-branch-name-here"?`,
		},
		{
			name:         "session with spaces",
			sessionTitle: "feature with spaces",
			firstLine:    `Delete session "feature with spaces"?`,
		},
		{
			name:         "session with special chars",
			sessionTitle: "feature/branch-123",
			firstLine:    `Delete session "feature/branch-123"?`,
		},
		{
			name:         "session with embedded quotes",
			sessionTitle: `say "hi"`,
			firstLine:    `Delete session "say \"hi\""?`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			message := killConfirmMessage(tc.sessionTitle, "", nil)
			assert.Equal(t, tc.firstLine, strings.SplitN(message, "\n", 2)[0])
		})
	}
}

// TestConfirmationFlowSimulation tests the confirmation flow by simulating the state changes
func TestConfirmationFlowSimulation(t *testing.T) {
	proj := store.NewProjection()
	sidebar := ui.NewSidebar(proj)

	// Add test instance
	instance, err := session.NewInstance(session.InstanceOptions{
		Title:   "test-session",
		Path:    t.TempDir(),
		Program: "claude",
	})
	require.NoError(t, err)
	_ = proj.AddInstance(instance)
	sidebar.SetSelectedInstance(0)

	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
		store:     proj,
		sidebar:   sidebar,
	}
	wireTestPanes(h, proj)

	// Simulate what happens when D is pressed
	selected := h.sidebar.GetSelectedInstance()
	require.NotNil(t, selected)

	// This is what the KeyKill handler does
	message := killConfirmMessage(selected.Title, "", nil)
	h.confirmationOverlay = overlay.NewConfirmationOverlay(message)
	h.state = stateConfirm

	// Verify the state
	assert.Equal(t, stateConfirm, h.state)
	assert.NotNil(t, h.confirmationOverlay)
	assert.False(t, h.confirmationOverlay.Dismissed)
	// Test that overlay renders with the correct message
	rendered := h.confirmationOverlay.Render()
	assert.Contains(t, rendered, `Delete session "test-session"?`)
}

// TestConfirmActionWithDifferentTypes tests that confirmAction works with different action types
func TestConfirmActionWithDifferentTypes(t *testing.T) {
	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
	}

	t.Run("works with simple action returning nil", func(t *testing.T) {
		actionCalled := false
		action := func() tea.Msg {
			actionCalled = true
			return nil
		}

		// Set up callback to track action execution
		actionExecuted := false
		h.confirmationOverlay = overlay.NewConfirmationOverlay("Test action?")
		h.confirmationOverlay.OnConfirm = func() {
			h.state = stateDefault
			actionExecuted = true
			action() // Execute the action
		}
		h.state = stateConfirm

		// Verify state was set
		assert.Equal(t, stateConfirm, h.state)
		assert.NotNil(t, h.confirmationOverlay)
		assert.False(t, h.confirmationOverlay.Dismissed)
		assert.NotNil(t, h.confirmationOverlay.OnConfirm)

		// Execute the confirmation callback
		h.confirmationOverlay.OnConfirm()
		assert.True(t, actionCalled)
		assert.True(t, actionExecuted)
	})

	t.Run("works with action returning error", func(t *testing.T) {
		expectedErr := fmt.Errorf("test error")
		action := func() tea.Msg {
			return expectedErr
		}

		// Set up callback to track action execution
		var receivedMsg tea.Msg
		h.confirmationOverlay = overlay.NewConfirmationOverlay("Error action?")
		h.confirmationOverlay.OnConfirm = func() {
			h.state = stateDefault
			receivedMsg = action() // Execute the action and capture result
		}
		h.state = stateConfirm

		// Verify state was set
		assert.Equal(t, stateConfirm, h.state)
		assert.NotNil(t, h.confirmationOverlay)
		assert.False(t, h.confirmationOverlay.Dismissed)
		assert.NotNil(t, h.confirmationOverlay.OnConfirm)

		// Execute the confirmation callback
		h.confirmationOverlay.OnConfirm()
		assert.Equal(t, expectedErr, receivedMsg)
	})

	t.Run("works with action returning custom message", func(t *testing.T) {
		action := func() tea.Msg {
			return testForwardedMsg{}
		}

		// Set up callback to track action execution
		var receivedMsg tea.Msg
		h.confirmationOverlay = overlay.NewConfirmationOverlay("Custom message action?")
		h.confirmationOverlay.OnConfirm = func() {
			h.state = stateDefault
			receivedMsg = action() // Execute the action and capture result
		}
		h.state = stateConfirm

		// Verify state was set
		assert.Equal(t, stateConfirm, h.state)
		assert.NotNil(t, h.confirmationOverlay)
		assert.False(t, h.confirmationOverlay.Dismissed)
		assert.NotNil(t, h.confirmationOverlay.OnConfirm)

		// Execute the confirmation callback
		h.confirmationOverlay.OnConfirm()
		_, ok := receivedMsg.(testForwardedMsg)
		assert.True(t, ok, "Expected testForwardedMsg but got %T", receivedMsg)
	})
}

// TestMultipleConfirmationsDontInterfere tests that multiple confirmations don't interfere with each other
func TestMultipleConfirmationsDontInterfere(t *testing.T) {
	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
	}

	// First confirmation
	action1Called := false
	action1 := func() tea.Msg {
		action1Called = true
		return nil
	}

	// Set up first confirmation
	h.confirmationOverlay = overlay.NewConfirmationOverlay("First action?")
	firstOnConfirm := func() {
		h.state = stateDefault
		action1()
	}
	h.confirmationOverlay.OnConfirm = firstOnConfirm
	h.state = stateConfirm

	// Verify first confirmation
	assert.Equal(t, stateConfirm, h.state)
	assert.NotNil(t, h.confirmationOverlay)
	assert.False(t, h.confirmationOverlay.Dismissed)
	assert.NotNil(t, h.confirmationOverlay.OnConfirm)

	// Cancel first confirmation (simulate pressing 'n')
	keyMsg := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("n")}
	shouldClose := h.confirmationOverlay.HandleKeyPress(keyMsg)
	if shouldClose {
		h.state = stateDefault
		h.confirmationOverlay = nil
	}

	// Second confirmation with different action
	action2Called := false
	action2 := func() tea.Msg {
		action2Called = true
		return fmt.Errorf("action2 error")
	}

	// Set up second confirmation
	h.confirmationOverlay = overlay.NewConfirmationOverlay("Second action?")
	var secondResult tea.Msg
	secondOnConfirm := func() {
		h.state = stateDefault
		secondResult = action2()
	}
	h.confirmationOverlay.OnConfirm = secondOnConfirm
	h.state = stateConfirm

	// Verify second confirmation
	assert.Equal(t, stateConfirm, h.state)
	assert.NotNil(t, h.confirmationOverlay)
	assert.False(t, h.confirmationOverlay.Dismissed)
	assert.NotNil(t, h.confirmationOverlay.OnConfirm)

	// Execute second action to verify it's the correct one
	h.confirmationOverlay.OnConfirm()
	err, ok := secondResult.(error)
	assert.True(t, ok)
	assert.Equal(t, "action2 error", err.Error())
	assert.True(t, action2Called)
	assert.False(t, action1Called, "First action should not have been called")

	// Test that cancelled action can still be executed independently
	firstOnConfirm()
	assert.True(t, action1Called, "First action should be callable after being replaced")
}

// TestConfirmActionForwardsNonErrorMsg verifies that a non-error tea.Msg returned
// by a confirmation action is forwarded back into the Bubble Tea event loop so
// its handler can run (e.g. selectionChanged updating the content pane after a
// session is killed). Regression test for #259.
func TestConfirmActionForwardsNonErrorMsg(t *testing.T) {
	proj := store.NewProjection()
	sidebar := ui.NewSidebar(proj)

	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
		store:     proj,
		sidebar:   sidebar,
	}
	wireTestPanes(h, proj)

	// Build an action mirroring killAction: returns a non-error tea.Msg on success.
	actionCalled := false
	action := func() tea.Msg {
		actionCalled = true
		return testForwardedMsg{}
	}

	// Trigger the confirmation flow.
	_ = h.confirmAction(`Delete session "test"?`, action)
	require.Equal(t, stateConfirm, h.state)
	require.NotNil(t, h.confirmationOverlay)

	// Simulate pressing 'y' to confirm. handleStateConfirm should now return
	// a command that emits the forwarded msg back to the event loop.
	confirmKey := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}
	_, cmd := h.handleStateConfirm(confirmKey)

	assert.True(t, actionCalled, "confirmation action should have run")
	assert.Equal(t, stateDefault, h.state)
	assert.Nil(t, h.confirmationOverlay)
	assert.Nil(t, h.pendingConfirmMsg, "pending msg should be consumed after forwarding")
	require.NotNil(t, cmd, "handleStateConfirm must return a tea.Cmd that forwards the msg")

	// Execute the returned command and confirm it emits the forwarded msg.
	msg := cmd()
	_, ok := msg.(testForwardedMsg)
	assert.True(t, ok, "expected testForwardedMsg, got %T", msg)

	// Feed the message into Update to confirm the main event loop handles it
	// without panicking (the forwarded msg is a no-op in Update, but the point
	// is that the forwarding plumbing delivers it back to the event loop).
	_, updateCmd := h.Update(msg)
	_ = updateCmd
}

// TestConfirmActionErrorStillRecorded verifies that error returns from the
// confirmation action still reach the error box and do NOT get forwarded as
// a regular tea.Msg.
func TestConfirmActionErrorStillRecorded(t *testing.T) {
	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
		errBox:    ui.NewErrBox(),
	}

	expectedErr := fmt.Errorf("boom")
	action := func() tea.Msg { return expectedErr }

	_ = h.confirmAction("Do thing?", action)
	confirmKey := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")}
	_, cmd := h.handleStateConfirm(confirmKey)

	// Errors are handled inline (recorded in errBox); no tea.Cmd should be returned.
	assert.Nil(t, cmd, "errors should not be forwarded as tea.Msg")
	assert.Nil(t, h.pendingConfirmMsg)
	assert.Equal(t, stateDefault, h.state)
}

// TestConfirmationModalVisualAppearance tests that confirmation modal has distinct visual appearance
func TestConfirmationModalVisualAppearance(t *testing.T) {
	h := &home{
		ctx:       context.Background(),
		state:     stateDefault,
		appConfig: config.DefaultConfig(),
	}

	// Create a test confirmation overlay
	message := "[!] Delete everything?"
	h.confirmationOverlay = overlay.NewConfirmationOverlay(message)
	h.state = stateConfirm

	// Verify the overlay was created with confirmation settings
	assert.NotNil(t, h.confirmationOverlay)
	assert.Equal(t, stateConfirm, h.state)
	assert.False(t, h.confirmationOverlay.Dismissed)

	// Test the overlay render (we can test that it renders without errors)
	rendered := h.confirmationOverlay.Render()
	assert.NotEmpty(t, rendered)

	// Test that it includes the message content and instructions
	assert.Contains(t, rendered, "Delete everything?")
	assert.Contains(t, rendered, "y/enter confirm")
	assert.Contains(t, rendered, "confirm")
	assert.Contains(t, rendered, "cancel")

	// Test that the danger indicator is preserved
	assert.Contains(t, rendered, "[!")
}

// testForwardedMsg is a test-only tea.Msg used to exercise the
// pendingConfirmMsg forwarding path in confirmAction — it stands in for any
// non-error tea.Msg a confirmation action returns (e.g. startKillMsg in
// production), letting the tests verify the plumbing without coupling to a
// specific production message type or triggering its handler side effects.
type testForwardedMsg struct{}
