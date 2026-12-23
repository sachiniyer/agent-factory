package app

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The move back's three dialogs (#8656 7a), with the deterministic renderer and
// clock of the design stills: the discard question, the refusals with nothing
// to confirm, and more ignored entries than the dialog lists for consent.
func TestMoveDialogDesignScenes(t *testing.T) {
	configureDesignStillsOutput(t)
	many := make([]string, moveListCap+12)
	for i := range many {
		many[i] = fmt.Sprintf("build/out-%02d.log", i)
	}
	scenes := []struct {
		name string
		resp daemon.CheckSessionMoveResponse
	}{
		{"move-discard", daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: []string{".env", "node_modules/"}}},
		{"move-refused", daemon.CheckSessionMoveResponse{Refusals: []string{
			"its agent is working; move it once it is idle",
			"the sandbox's remote origin (file:///srv/repo.git) is not outside the sandbox, so what is pushed there is deleted with it; remove the remote, or push its branches somewhere outside the sandbox",
		}}},
		{"move-too-many", daemon.CheckSessionMoveResponse{Refusals: []string{}, Ignored: many}},
	}
	for _, mode := range []string{"dark", "light"} {
		for _, scene := range scenes {
			t.Run(scene.name+"-"+mode, func(t *testing.T) {
				prev := checkSessionMoveThroughDaemon
				t.Cleanup(func() { checkSessionMoveThroughDaemon = prev })
				checkSessionMoveThroughDaemon = func(daemon.HandoffSessionRequest) (daemon.CheckSessionMoveResponse, error) {
					return scene.resp, nil
				}
				h, _ := newDesignDriverSceneHome(t, mode, nil)
				inst := handoffActionInstance(t, "Continue migration", tmux.ProgramClaude)
				inst.SetBackend(noSwapBackend{session.NewFakeBackend()})
				inst.ReconcileMoveTo("local")
				inst.CreatedAt = designStillsNow(t)
				h.store.AddInstance(inst)
				h.sidebar.SelectInstance(inst)
				h.relayout()
				h.handleHandoff()
				_, cmd := h.handleStateSelectHandoffAgent(tea.KeyMsg{Type: tea.KeyEnter})
				require.NotNil(t, cmd)
				h.Update(cmd())
				require.NotNil(t, h.confirmationOverlay)

				frame := h.View()
				svg := recoverySVG(frame, mode, 120, 36)
				name := scene.name + "-" + mode + ".svg"
				if out := os.Getenv("AF_TUI_DESIGN_CAPTURE"); out != "" {
					require.NoError(t, os.MkdirAll(out, 0755))
					require.NoError(t, os.WriteFile(filepath.Join(out, name), []byte(svg), 0644))
					return
				}
				golden, err := os.ReadFile(filepath.Join("testdata", "design", name))
				if err != nil || string(golden) != svg {
					t.Logf("CAPTURE %s %s", name, base64.StdEncoding.EncodeToString([]byte(svg)))
				}
				require.NoError(t, err)
				require.Equal(t, string(golden), svg)
			})
		}
	}
}
