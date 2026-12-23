package daemon

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/testguard"
	"github.com/sachiniyer/agent-factory/session"
)

// A halted mover is delivered on arrival, not at the next flush, and only
// once (#6776 phase 3, 11-05 (c)). The mover-level row has no emitting
// session; it stays deliverable while a project still reports to its spec
// (#6818 review 4478827120). A digest row still waits for the flush.
func TestHaltedRowIsDeliveredAtOnceAndOnce(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.AccountHandoff.Mode = config.AccountHandoffModeShadow
	cfg.AccountHandoff.ReportTo = "observer"
	manager, _ := newManagerCapturingWarnings(t, cfg)
	inst, rec := stashReportReadyRecipient(t, manager, repo.ID, repoPath, session.PromptDelivered)

	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	oldNow := nowFunc
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = oldNow })

	halt := handoff.EventRow{TS: now, Kind: handoff.EventHalted, ReasonCode: handoff.ReasonMoverHalted,
		SessionKey: "mover", Mode: "shadow",
		Params: map[string]string{"halt_reason": handoff.HaltMoveFailed, "halted_at": now.Format(time.RFC3339)}}
	pending := map[string]*reportPending{}
	manager.queueReportJob(pending, handoffReportJob{spec: "observer", key: inst.ID, rows: []handoff.EventRow{halt}})
	require.Len(t, rec.snapshot(), 1, "the halt is delivered on arrival")
	require.Empty(t, pending[inst.ID].rows, "only its sent signature stays")
	require.Contains(t, pending[inst.ID].sent, handoff.ReportSignature(halt))

	halt.TS = now.Add(30 * time.Minute) // the engine's reannouncement
	manager.queueReportJob(pending, handoffReportJob{spec: "observer", key: inst.ID, rows: []handoff.EventRow{halt}})
	require.Len(t, rec.snapshot(), 1, "an unchanged halt reaches its recipient once")

	manager.queueReportJob(pending, handoffReportJob{spec: "observer", key: inst.ID,
		rows: []handoff.EventRow{{Kind: handoff.EventWall, ReasonCode: "wall", SessionKey: inst.ID}}})
	require.Len(t, rec.snapshot(), 1, "a digest row waits for the flush")
	manager.flushHandoffReports(pending)
	require.Len(t, rec.snapshot(), 2)
}

// A dropped immediate report is not marked sent (#6776 PR 5b review): a
// recipient at its own usage limit refuses the halt, and once it recovers the
// engine's reannouncement delivers it, once.
func TestDroppedHaltIsDeliveredOnceTheRecipientRecovers(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.AccountHandoff.Mode = config.AccountHandoffModeShadow
	cfg.AccountHandoff.ReportTo = "observer"
	manager, _ := newManagerCapturingWarnings(t, cfg)
	inst, rec := stashReportReadyRecipient(t, manager, repo.ID, repoPath, session.PromptDelivered)
	halt := handoff.EventRow{Kind: handoff.EventHalted, ReasonCode: handoff.ReasonMoverHalted,
		SessionKey: "mover", Mode: "shadow", Params: map[string]string{"halt_reason": handoff.HaltMoveFailed}}
	job := handoffReportJob{spec: "observer", key: inst.ID, rows: []handoff.EventRow{halt}}
	pending := map[string]*reportPending{}

	inst.SetLimitReached(time.Now().Add(time.Hour))
	manager.queueReportJob(pending, job)
	require.Empty(t, rec.snapshot(), "a recipient at its limit is not prompted")

	inst.ClearLimitReached()
	manager.queueReportJob(pending, job) // the engine's reannouncement
	require.Len(t, rec.snapshot(), 1, "delivered once the recipient recovers")
	manager.queueReportJob(pending, job)
	require.Len(t, rec.snapshot(), 1, "and only once")
}

// outcomeOf is deliverHandoffReport's outcome alone.
func outcomeOf(outcome reportSendOutcome, _ []queuedReport) reportSendOutcome { return outcome }

// One stale spec drops only its own rows (#6776 PR 5b review): two projects
// reach one recipient, by its bare title and by its full path; a same-titled
// session makes the bare title ambiguous, so the full-path project's row
// still arrives and the bare one's is neither sent nor marked sent.
func TestStaleSpecDropsOnlyItsOwnRows(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.AccountHandoff.Mode = config.AccountHandoffModeShadow
	cfg.AccountHandoff.ReportTo = "observer"
	manager, _ := newManagerCapturingWarnings(t, cfg)
	inst, rec := stashReportReadyRecipient(t, manager, repo.ID, repoPath, session.PromptDelivered)

	qualified := repoPath + "/observer"
	other := testguard.SocketTempDir(t)
	gitInit := exec.Command("git", "init", "--quiet")
	gitInit.Dir, gitInit.Env = other, append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := gitInit.CombinedOutput()
	require.NoError(t, err, "git init: %s", out)
	project, err := config.RegisterProject(other)
	require.NoError(t, err)
	personal, err := config.ProjectConfigTomlPath(project.ID)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(personal), 0o700))
	require.NoError(t, os.WriteFile(personal,
		[]byte(fmt.Sprintf("[account_handoff]\nmode = \"shadow\"\nreport_to = %q\n", qualified)), 0o600))
	manager.mu.Lock()
	manager.instances[daemonInstanceKey("other", "observer")] = &session.Instance{ID: "other-observer", Title: "observer", Path: other}
	manager.mu.Unlock()

	halt := func(reason string) handoff.EventRow {
		return handoff.EventRow{Kind: handoff.EventHalted, ReasonCode: handoff.ReasonMoverHalted,
			SessionKey: "mover", Mode: "shadow", Params: map[string]string{"halt_reason": reason}}
	}
	stale, fresh := halt("from-bare-title"), halt("from-full-path")
	pending := map[string]*reportPending{inst.ID: {rows: []queuedReport{
		{spec: "observer", row: stale}, {spec: qualified, row: fresh},
	}}}
	manager.flushHandoffRecipient(pending, inst.ID, true)

	sends := rec.snapshot()
	require.Len(t, sends, 1)
	require.Contains(t, sends[0], "from-full-path")
	require.NotContains(t, sends[0], "from-bare-title", "the stale spec's row is not sent")
	require.Contains(t, pending[inst.ID].sent, handoff.ReportSignature(fresh))
	require.NotContains(t, pending[inst.ID].sent, handoff.ReportSignature(stale), "nor marked sent")
}

// failingSendBackend submits the prompt, then fails: the ambiguous send.
type failingSendBackend struct{ verdictRecordingBackend }

func (b failingSendBackend) SendPromptCommandWithStatus(_ *session.Instance, prompt string) (session.PromptDeliveryStatus, error) {
	b.rec.add(prompt)
	return session.PromptCouldNotConfirm, errors.New("transport reset after the paste")
}

// A send that fails after the paste may have landed (#6776 PR 5b review), so
// the halt counts as sent and the next reannouncement sends nothing.
func TestAmbiguousSendErrorCountsAsSent(t *testing.T) {
	t.Setenv("AGENT_FACTORY_HOME", testguard.SocketTempDir(t))
	repoPath := setupControlRepo(t)
	repo, err := config.RepoFromPath(repoPath)
	require.NoError(t, err)
	cfg := config.DefaultConfig()
	cfg.AccountHandoff.Mode = config.AccountHandoffModeShadow
	cfg.AccountHandoff.ReportTo = "observer"
	manager, _ := newManagerCapturingWarnings(t, cfg)
	inst, rec := stashReportReadyRecipient(t, manager, repo.ID, repoPath, session.PromptDelivered)
	inst.SetBackend(failingSendBackend{verdictRecordingBackend{
		recordingBackend: recordingBackend{readyFakeBackend{session.NewFakeBackend()}, rec},
		verdict:          session.PromptDelivered,
	}})
	halt := handoff.EventRow{Kind: handoff.EventHalted, ReasonCode: handoff.ReasonMoverHalted,
		SessionKey: "mover", Mode: "shadow", Params: map[string]string{"halt_reason": handoff.HaltMoveFailed}}
	job := handoffReportJob{spec: "observer", key: inst.ID, rows: []handoff.EventRow{halt}}
	pending := map[string]*reportPending{}

	manager.queueReportJob(pending, job)
	require.Len(t, rec.snapshot(), 1, "the paste was submitted")
	require.Contains(t, pending[inst.ID].sent, handoff.ReportSignature(halt))
	manager.queueReportJob(pending, job) // the engine's reannouncement
	require.Len(t, rec.snapshot(), 1, "a send that may have landed is not repeated")
}
