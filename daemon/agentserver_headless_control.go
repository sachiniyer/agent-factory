package daemon

import (
	"fmt"
	"net/http"
	"os"
	"sort"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/terminal"
)

// The headless agent-server's control-REST leaf verbs — the thin handlers
// whose wire types mirror session.AgentServer 1:1 over the shared {data,error}
// envelope (newMux in agentserver_headless.go binds them). Split out of
// agentserver_headless.go for the file-length limit.

// agentHealthResponse is GET /v1/health's payload: liveness, the build version
// the banner also carries, and the wire features this server speaks (#5571
// W4.3).
type agentHealthResponse struct {
	OK       bool     `json:"ok"`
	Version  string   `json:"version"`
	Features []string `json:"features"`
}

// healthHandler answers GET /v1/health with liveness plus the version/features
// advertisement — the property that makes the route a capability probe, not
// just a ping.
func (hs *headlessServer) healthHandler(w http.ResponseWriter, r *http.Request) {
	writeHTTPSuccess(w, r, agentHealthResponse{
		OK:       true,
		Version:  Version(),
		Features: agentServerWireFeatures,
	})
}

// --- control REST: 1:1 mirror of session.AgentServer -----------------------

// agentLifecycleRequest carries the firstTimeSetup flag Provision/Launch take: a
// fresh create materializes the worktree and spawns; a restore reconnects.
type agentLifecycleRequest struct {
	FirstTimeSetup bool `json:"first_time_setup"`
	// RestartAdoption marks the launch that adopts a restarted agent-server's
	// surviving workspace (W1.4); only it is refused a guessed respawn.
	RestartAdoption bool `json:"restart_adoption,omitempty"`
	// SiblingTabs: non-agent tabs the daemon's row records (restart adoption).
	SiblingTabs int `json:"sibling_tabs,omitempty"`
	// Tabs: the surviving-tab roster (feature tab-restore).
	Tabs []session.TabData `json:"tabs,omitempty"`
	// Conversation is the daemon's recorded conversation for this launch to
	// resume (#5571 W7.2); honored only where this host's provider store holds it.
	Conversation *session.AgentConversationData `json:"conversation,omitempty"`
}

// agentExposeResponse is StreamEndpoint over the wire — where this session's data
// plane is reachable. For the local runtime it is Local=true with an empty URL;
// the driver then dials the WS stream on this same listener.
type agentExposeResponse struct {
	Local bool   `json:"local"`
	URL   string `json:"url"`
}

func (hs *headlessServer) Expose(_ struct{}, resp *agentExposeResponse) error {
	ep, err := hs.as.Expose()
	if err != nil {
		return err
	}
	resp.Local = ep.Local
	resp.URL = ep.URL
	return nil
}

// agentSnapshotResponse is Observation over the wire — the non-interactive poll
// the daemon reads each tick.
type agentSnapshotResponse struct {
	Updated     bool                      `json:"updated"`
	Baseline    bool                      `json:"baseline"`
	HasPrompt   bool                      `json:"has_prompt"`
	Content     string                    `json:"content"`
	ModelChange *session.AgentModelChange `json:"model_change,omitempty"`
	// Captured reports whether this server's own pane probe actually
	// captured (#5221 review): the daemon's observation streak must not count
	// a snapshot whose in-sandbox capture-pane failed. Always sent so the
	// client can distinguish a reported miss from a server that predates the
	// field.
	Captured bool `json:"captured"`
	// Reflow marks an updated frame attributed to a viewer resize (#7434) —
	// churn a no-indicator agent must not answer an attention request with.
	// Always sent like Captured so a new client can tell a real "not reflow"
	// from a server that predates the field; the client's absent→false
	// resolution makes the two indistinguishable by design.
	Reflow bool `json:"reflow"`
	// DialogHold is this server's trust gate holding a launch dialog on an
	// unchanged pane past the settle time (#7635); omitted when there is none.
	// A daemon that predates the field ignores it.
	DialogHold *session.DialogHold `json:"dialog_hold,omitempty"`
	// Conversation is the conversation identity once the server has one
	// (#5571 W7.2); omitted until then.
	Conversation *session.AgentConversationData `json:"conversation,omitempty"`
}

func (hs *headlessServer) Snapshot(_ struct{}, resp *agentSnapshotResponse) error {
	obs, err := hs.as.Snapshot()
	if err != nil {
		return err
	}
	resp.Updated = obs.Updated
	resp.Baseline = obs.Baseline
	resp.HasPrompt = obs.HasPrompt
	resp.Content = obs.Content
	resp.ModelChange = obs.ModelChange
	resp.Captured = obs.Captured
	resp.Reflow = obs.Reflow
	resp.DialogHold = obs.DialogHold
	if hs.inst != nil {
		if conv := hs.inst.AgentConversation(); conv.HasID() {
			resp.Conversation = &conv
		}
	}
	return nil
}

// agentPreviewRequest selects a tab's content; Full=true returns the entire
// scrollback history, false the visible screen. TabID addresses the tab by its
// stable id and takes precedence over the ordinal Tab, exactly as the daemon's
// own PreviewRequest resolves — a stale id is a 404 (session.ErrTabGone through
// rpcHandler), never a silent fallback to whatever sits at Tab (#5571 W4.3).
type agentPreviewRequest struct {
	TabID string `json:"tab_id,omitempty"`
	Tab   int    `json:"tab"`
	Full  bool   `json:"full"`
	// Grid asks for the per-row grid capture with cursor and size (#5571 W4.2).
	// A server that predates it ignores the field and never sets HasGrid, which
	// is how the client knows to keep the joined Content.
	Grid bool `json:"grid,omitempty"`
}

type agentPreviewResponse struct {
	Content  string         `json:"content"`
	Modes    terminal.Modes `json:"terminal_modes,omitempty"`
	HasModes bool           `json:"has_terminal_modes,omitempty"`
	// LinesAbove is the scrollback above Content; LinesAboveKnown says whether
	// it was measured (0 and "unmeasured" differ, #3169).
	LinesAbove      int  `json:"lines_above,omitempty"`
	LinesAboveKnown bool `json:"lines_above_known,omitempty"`
	// The grid answer: Grid is one line per pane row, 0-based cursor, measured size.
	HasGrid       bool   `json:"has_grid,omitempty"`
	Grid          string `json:"grid,omitempty"`
	HasCursor     bool   `json:"has_cursor,omitempty"`
	CursorRow     int    `json:"cursor_row,omitempty"`
	CursorCol     int    `json:"cursor_col,omitempty"`
	HasVisibility bool   `json:"has_visibility,omitempty"`
	CursorVisible bool   `json:"cursor_visible,omitempty"`
	HasSize       bool   `json:"has_size,omitempty"`
	Rows          uint16 `json:"rows,omitempty"`
	Cols          uint16 `json:"cols,omitempty"`
}

func (hs *headlessServer) Preview(req agentPreviewRequest, resp *agentPreviewResponse) error {
	var snapshot session.PreviewSnapshot
	var err error
	if req.TabID != "" {
		snapshot, err = hs.as.PreviewByID(req.TabID, req.Full)
	} else {
		snapshot, err = hs.as.Preview(req.Tab, req.Full)
	}
	if err != nil {
		return err
	}
	resp.Content = snapshot.Content
	resp.Modes = snapshot.Modes
	resp.HasModes = snapshot.HasModes
	resp.LinesAbove, resp.LinesAboveKnown = snapshot.LinesAbove, snapshot.LinesAboveKnown
	if !req.Grid || req.Full {
		return nil
	}
	gs, ok := hs.as.(session.PaneGridServer)
	if !ok {
		return nil
	}
	var pane session.PaneSnapshot
	var gerr error
	if req.TabID != "" {
		pane, gerr = gs.PreviewGridByID(req.TabID)
	} else {
		pane, gerr = gs.PreviewGrid(req.Tab)
	}
	if gerr != nil {
		// The joined Content above is still a valid answer; the client falls
		// back to it when HasGrid is absent.
		return nil
	}
	resp.HasGrid, resp.Grid, resp.HasCursor, resp.CursorRow, resp.CursorCol, resp.HasVisibility, resp.CursorVisible, resp.HasSize, resp.Rows, resp.Cols =
		true, string(pane.Screen), pane.HasCursor, pane.CursorRow, pane.CursorCol, pane.HasVisibility, pane.CursorVisible, pane.HasSize, pane.Rows, pane.Cols
	if pane.HasModes {
		resp.Modes, resp.HasModes = pane.Modes, true
	}
	return nil
}

type agentAliveResponse struct {
	Alive bool `json:"alive"`
}

func (hs *headlessServer) Alive(_ struct{}, resp *agentAliveResponse) error {
	alive, err := hs.as.Alive()
	if err != nil {
		// Propagate rather than answering a confident `alive:false`. This is the
		// SERVER end of the probe the daemon uses to decide whether to re-provision
		// a sandbox, and the caller must be able to tell "the agent is gone" from
		// "nobody could tell" — reporting the latter as the former is what
		// re-provisions over live work (#1794). In practice the in-sandbox server
		// probes its own tmux in-process and never errors.
		return err
	}
	resp.Alive = alive
	return nil
}

// agentCPUResponse is POST /v1/agent/cpu's payload (#5571 W11) — this
// workspace's process tree cumulative CPU clock as of AtUnix. Two samples over
// the evaluator's window give the "is the tree working" rate; a one-shot
// percentage would smear tab churn. Processes rides along so the daemon can
// log what it measured.
type agentCPUResponse struct {
	CPUSeconds float64          `json:"cpu_seconds"`
	AtUnix     int64            `json:"at_unix"`
	Processes  int              `json:"processes"`
	Members    []agentCPUMember `json:"members,omitempty"`
}

// agentCPUMember is one workspace pane process's contribution to the tree
// sum — reported so the evaluator's debug log can name what kept a rate up
// instead of arguing about it.
type agentCPUMember struct {
	PID        int     `json:"pid"`
	Comm       string  `json:"comm"`
	CPUSeconds float64 `json:"cpu_seconds"`
}

// TreeCPU is the evidence route the daemon's idle-pause evaluator samples over
// pause_after. The workspace's process tree is the pane set plus the subtrees
// this server supervises outside the panes: tmux daemonizes (its server
// reparents to init), so the panes — every shell tab, process tab and agent —
// hang under the workspace's tmux server, rooted by the instance's pinned
// (pid, startID) server evidence and verified against the live snapshot so a
// recycled pid cannot pull a foreign tree in; while code-server's subtree
// (its language servers, debug sessions and integrated-terminal builds —
// work that outlives a closed browser tab) hangs under this server.
// proctree.WorkspaceTreeCPU owns the membership — the agent-server process
// itself, the tmux server, and af's own probe execs are excluded by
// construction, since none of them carry workspace work.
//
// Any unreadable process fails the whole probe: an unmeasurable subtree is not
// a quiet one. The caller treats a failure exactly like a missing route —
// "CPU unknown" — and an unknown reading is never eligible to pause, so the
// honest answer is the error, not a partial sum.
func (hs *headlessServer) TreeCPU(_ struct{}, resp *agentCPUResponse) error {
	snap, err := proctree.Snapshot()
	if err != nil {
		return fmt.Errorf("cpu probe: %w", err)
	}
	if hs.inst == nil {
		return fmt.Errorf("cpu probe: no workspace instance is bound")
	}
	serverPID, serverStartID, ok := hs.inst.RuntimeServerIdentity()
	if !ok {
		return fmt.Errorf("cpu probe: no tmux server identity was recorded for the workspace")
	}
	hs.cpuLedgerMu.Lock()
	if hs.cpuLedger == nil || hs.cpuLedgerPID != serverPID || hs.cpuLedgerStart != serverStartID {
		hs.cpuLedger = &proctree.TreeLedger{}
		hs.cpuLedgerPID = serverPID
		hs.cpuLedgerStart = serverStartID
	}
	total, members, err := proctree.WorkspaceTreeCPU(snap, serverPID, serverStartID, os.Getpid(), hs.cpuLedger,
		func(pid int) (proctree.ProcClock, error) {
			return proctree.CPUClock(proctree.Process{PID: pid})
		})
	hs.cpuLedgerMu.Unlock()
	if err != nil {
		return fmt.Errorf("cpu probe: %w", err)
	}
	resp.CPUSeconds = total.Seconds()
	resp.AtUnix = time.Now().Unix()
	resp.Processes = len(members)
	// The member breakdown is what the evaluator's debug log needs to NAME
	// the process keeping a rate up — sorted by cost so the top of the list
	// is the answer, and capped so an unbounded tree stays a bounded reply.
	sort.Slice(members, func(i, j int) bool { return members[i].CPU > members[j].CPU })
	for i, m := range members {
		if i >= 24 {
			break
		}
		resp.Members = append(resp.Members, agentCPUMember{PID: m.Process.PID, Comm: m.Process.Comm, CPUSeconds: m.CPU.Seconds()})
	}
	return nil
}

type agentSendPromptRequest struct {
	Prompt string `json:"prompt"`
}

type agentSendPromptResponse struct {
	OK     bool                         `json:"ok"`
	Status session.PromptDeliveryStatus `json:"status"`
}

func (hs *headlessServer) SendPrompt(req agentSendPromptRequest, resp *agentSendPromptResponse) error {
	status, err := session.SendPromptWithStatus(hs.as, req.Prompt)
	if err != nil {
		return err
	}
	resp.OK = true
	resp.Status = status
	return nil
}

// agentBoundDraftStillStagedResponse carries only the closed enum: the
// daemon phrases each verdict itself, so the wire can never carry text the
// attention flag or logs might repeat (#7546 — no prompt-derived content
// crosses this route; none crosses any route beyond the send that already
// delivered it).
type agentBoundDraftStillStagedResponse struct {
	Read session.StagedDraftRead `json:"read"`
}

// BoundDraftStillStaged asks the in-sandbox session where the last send's
// bound composer evidence sits — the same session.StagedDraftChecker read the
// daemon's watch runs locally, answered on the side that owns the pane.
func (hs *headlessServer) BoundDraftStillStaged(_ struct{}, resp *agentBoundDraftStillStagedResponse) error {
	read, _ := session.BoundDraftStillStaged(hs.as)
	resp.Read = read
	return nil
}

func (hs *headlessServer) RemovedAutoYes(_ struct{}, _ *agentOKResponse) error {
	return config.RemovedAutoYesError()
}

// agentArchiveResponse carries the pushed branch back to the driving daemon so
// it can record which branch to clone on a later restore (#1592 Phase 4 PR6).
type agentArchiveResponse struct {
	Branch string `json:"branch"`
}

// Archive commits + pushes the workspace's branch to origin, making it durable
// on GitHub before the daemon reaps this sandbox (#1592 Phase 4 PR6).
func (hs *headlessServer) Archive(_ struct{}, resp *agentArchiveResponse) error {
	// Single-flighted: a retry that arrives while an archive is still running joins
	// it instead of starting a second one on the same worktree (#2997 finding 2).
	branch, err := hs.archive.do(hs.as.Archive)
	if err != nil {
		return err
	}
	resp.Branch = branch
	return nil
}

func (hs *headlessServer) Kill(_ struct{}, resp *agentOKResponse) error {
	if err := hs.stopEditor(); err != nil {
		log.WarningLog.Printf("agent-server: workspace editor teardown: %v", err)
	}
	if err := hs.as.Kill(false); err != nil {
		return err
	}
	// This RPC retires the generation's durable swap record (#7897): af
	// sessions kill and create-cleanup remove the session's row here, and
	// archive teardown retires it on a row it keeps — safe because archive
	// refuses a session with an in-flight swap (daemon/archive.go). A signal
	// never reaches this handler or any Kill (#8737): shutdownWorkspace takes
	// the preserving stop, so the record survives with the workspace for the
	// reattach's restart to rehydrate in this session dir. A record can also outlive its row —
	// af reset, or a kill a dead server never answered — which is harmless:
	// it sits in a mktemp session dir no later generation reuses, so nothing
	// ever loads it into a new generation's recorder.
	if hs.inst != nil {
		hs.inst.RetireDurableAccountSwapRecord()
	}
	resp.OK = true
	return nil
}
