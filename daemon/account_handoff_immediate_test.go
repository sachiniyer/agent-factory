package daemon

import (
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
	require.Empty(t, pending)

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
