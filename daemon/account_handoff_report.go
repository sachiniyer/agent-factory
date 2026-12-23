package daemon

import (
	"errors"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/handoff"
	"github.com/sachiniyer/agent-factory/internal/handoffengine"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// The report_to delivery worker (#6776 R15, #6818): the digest backlog per
// recipient, immediate delivery of halted and move-failed rows, and the
// guarded send.

// handoffReportJob is one resolved report_to delivery: the spec the engine
// used, the recipient's stable session key, and the rows emitted for that
// spec this tick.
type handoffReportJob struct {
	spec string
	key  string
	rows []handoff.EventRow
}

// reportFlushInterval caps the digest cadence (R15): at most one digest a
// minute per recipient. A halted or move-failed row does not wait for it:
// its arrival attempts delivery at once (handoff.ImmediateReport).
var reportFlushInterval = time.Minute

// reportImmediateTTL is how long an immediate row's signature stays sent to
// one recipient: the engine reannounces an unchanged verdict every 30
// minutes, and each must not reach the recipient again (#6818 review).
const reportImmediateTTL = 24 * time.Hour

// reportPendingCap bounds rows held for one recipient while delivery waits —
// a recipient attached for hours cannot grow the queue without bound.
const reportPendingCap = 512

// reportSendOutcome tells the worker what one send attempt did:
// delivered/dropped/unconfirmed retire the rows; held keeps them for the
// next flush — a held delivery waits rather than retrying (#6818 review).
// Held is reserved for attempts that provably put no digest in front of the
// recipient: a guard veto before the send, or a not-delivered verdict after
// it (#7309). Unconfirmed is the ambiguous send — submitted, arrival unknown
// — and must never be held, because the flush would submit it again.
type reportSendOutcome int

const (
	reportSent reportSendOutcome = iota
	reportHeld
	reportDropped
	reportUnconfirmed
)

// reportPending is one recipient's digest backlog. Each row keeps the
// report_to spec it was emitted under, so two specs that resolve to one
// recipient keep both their rows and share one digest (#6818 review): a row
// whose emitter no longer reports to its spec drops at flush. The held
// fields drive retry backoff and the warn-once latch: a recipient whose
// composer never proves empty is retried on a doubling schedule, never
// every minute, and reported once it has been silent too long (#6818 final
// review).
type reportPending struct {
	rows        []queuedReport
	heldSince   time.Time     // first held verdict this episode
	nextAttempt time.Time     // no delivery attempt before this instant
	backoff     time.Duration // current hold delay — doubles to the cap
	warned      bool          // warn-once latch for this held episode
}

// queuedReport is one backlog row and the report_to spec it was emitted
// under.
type queuedReport struct {
	spec string
	row  handoff.EventRow
}

// reportHeldWarnAfter bounds how long a held backlog may stay silent:
// past it the worker warns once — in the log and durably, so af quota's
// mover line can say the reports are not arriving (#6818 final review).
var reportHeldWarnAfter = 10 * time.Minute

// reportHeldBackoffMax caps the doubling retry schedule for a held
// recipient. An every-minute attempt runs a full resolve+restore —
// refreshLocked rereads every repo's instances.json under m.mu — for a
// recipient whose answer cannot have changed.
const reportHeldBackoffMax = 10 * time.Minute

// startHandoffReportLoop runs the report_to delivery worker. It owns the
// prompt sends so the decision ticker never blocks on a remote transport:
// the ticker only ever does a non-blocking channel write.
func startHandoffReportLoop(manager *Manager, stopCh <-chan struct{}, wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		// A restart abandons every in-memory backlog and warned latch, so a
		// reports_held record left by the previous process is always stale
		// (#6818 review): reconcile it at worker start. A held episode that
		// re-forms warns and records again — the marker only ever means the
		// CURRENT process holds a warned backlog.
		if store, err := handoff.DefaultRailsStore(); err == nil {
			if cerr := store.ClearReportsHeld(); cerr != nil {
				manager.warn().Printf("account-handoff: reconcile held-report record: %v", cerr)
			}
		}
		flush := time.NewTicker(reportFlushInterval)
		defer flush.Stop()
		pending := map[string]*reportPending{} // recipient key → digest backlog
		for {
			select {
			case <-stopCh:
				return
			case job := <-manager.handoffReportCh:
				manager.queueReportJob(pending, job)
			case <-flush.C:
				manager.flushHandoffReports(pending)
			}
		}
	}()
}

// flushHandoffReports is one flush tick: every recipient whose backoff has
// elapsed gets one delivery attempt.
func (m *Manager) flushHandoffReports(pending map[string]*reportPending) {
	for key := range pending {
		m.flushHandoffRecipient(pending, key, false)
	}
}

// flushHandoffRecipient makes one delivery attempt to one recipient — now,
// for an immediate row (force), else once its held backoff has elapsed.
// Only reportHeld keeps the rows for a later attempt; every other outcome —
// reportUnconfirmed included, so an ambiguous digest is never submitted
// twice — retires them, and the immediate rows among them count as sent.
func (m *Manager) flushHandoffRecipient(pending map[string]*reportPending, key string, force bool) {
	entry := pending[key]
	if entry == nil {
		return
	}
	rows := m.liveReportRows(entry)
	if len(rows) == 0 {
		m.clearReportsHeldIf(pending, entry)
		delete(pending, key)
		return
	}
	if !force && nowFunc().Before(entry.nextAttempt) {
		return // held backoff — no resolve+restore yet
	}
	// Every spec must still resolve uniquely to THIS recipient at send time
	// (#6818 review); deliverHandoffReport re-checks the one it is handed.
	rows = m.reportRowsStillAddressed(key, rows)
	if len(rows) == 0 {
		m.clearReportsHeldIf(pending, entry)
		delete(pending, key)
		return
	}
	digest := make([]handoff.EventRow, len(rows))
	for i, q := range rows {
		digest[i] = q.row
	}
	switch m.deliverHandoffReport(rows[0].spec, key, handoff.ReportDigest(digest)) {
	case reportHeld:
		entry.rows = rows
		m.noteReportHeld(key, entry)
	default:
		m.noteImmediateSent(key, rows)
		m.clearReportsHeldIf(pending, entry)
		delete(pending, key)
	}
}

// reportRowsStillAddressed keeps the rows whose spec still resolves
// uniquely to recipient key, over one fresh walk of the sessions.
func (m *Manager) reportRowsStillAddressed(key string, rows []queuedReport) []queuedReport {
	inputs := m.accountHandoffInputs()
	addressed := map[string]bool{}
	out := rows[:0:0]
	for _, q := range rows {
		ok, seen := addressed[q.spec]
		if !seen {
			resolved, found, _ := handoffengine.ResolveRecipient(q.spec, inputs)
			ok = found && resolved.Key == key
			addressed[q.spec] = ok
			if !ok {
				m.warn().Printf("account-handoff report_to %q no longer resolves uniquely to recipient %s — dropped", q.spec, key)
			}
		}
		if ok {
			out = append(out, q)
		}
	}
	return out
}

// noteImmediateSent records the immediate rows of a retired delivery as
// sent to recipient key, so a reannouncement inside reportImmediateTTL —
// or a copy already queued behind a held digest — does not reach it again
// (#6818 review: once per recipient, deferred deliveries included).
func (m *Manager) noteImmediateSent(key string, rows []queuedReport) {
	now := nowFunc()
	for sig, at := range m.handoffImmediateSent {
		if now.Sub(at) >= reportImmediateTTL {
			delete(m.handoffImmediateSent, sig)
		}
	}
	for _, q := range rows {
		if !handoff.ImmediateReport(q.row) {
			continue
		}
		if m.handoffImmediateSent == nil {
			m.handoffImmediateSent = map[string]time.Time{}
		}
		m.handoffImmediateSent[key+"\x00"+handoff.ReportSignature(q.row)] = now
	}
}

// queueReportJob adds a tick's rows to the recipient's backlog. A new
// halted or move-failed row attempts delivery at once instead of waiting
// for the next flush.
func (m *Manager) queueReportJob(pending map[string]*reportPending, job handoffReportJob) {
	immediate := false
	for _, row := range job.rows {
		if m.queueReportRow(pending, job, row) && handoff.ImmediateReport(row) {
			immediate = true
		}
	}
	if immediate {
		m.flushHandoffRecipient(pending, job.key, true)
	}
}

// noteReportHeld records one held delivery: the episode's first held time,
// a doubling backoff (flush interval → cap), and — past the warn threshold
// — a once-per-episode warning in the log plus the durable record af
// quota's mover line reads (#6818 final review).
func (m *Manager) noteReportHeld(key string, entry *reportPending) {
	now := nowFunc()
	if entry.heldSince.IsZero() {
		entry.heldSince = now
	}
	if entry.backoff == 0 {
		entry.backoff = reportFlushInterval
	} else {
		entry.backoff *= 2
		if entry.backoff > reportHeldBackoffMax {
			entry.backoff = reportHeldBackoffMax
		}
	}
	entry.nextAttempt = now.Add(entry.backoff)
	if entry.warned || now.Sub(entry.heldSince) < reportHeldWarnAfter {
		return
	}
	entry.warned = true
	m.warn().Printf("account-handoff: report delivery to %s held %s — recipient composer never proves empty, or its digest keeps not arriving",
		key, now.Sub(entry.heldSince).Round(time.Minute))
	if store, err := handoff.DefaultRailsStore(); err == nil {
		if werr := store.NoteReportsHeld(entry.heldSince); werr != nil {
			m.warn().Printf("account-handoff: record held report: %v", werr)
		}
	}
}

// clearReportsHeldIf retires the durable held record when this entry's
// backlog drains or dies — but only when no OTHER recipient's held
// episode still stands recorded (#6818 final review).
func (m *Manager) clearReportsHeldIf(pending map[string]*reportPending, entry *reportPending) {
	if !entry.warned {
		return
	}
	for _, other := range pending {
		if other != entry && other.warned {
			return
		}
	}
	if store, err := handoff.DefaultRailsStore(); err == nil {
		if cerr := store.ClearReportsHeld(); cerr != nil {
			m.warn().Printf("account-handoff: clear held-report record: %v", cerr)
		}
	}
}

// queueReportRow appends one row to the recipient's backlog under its cap
// and reports whether it did. An immediate row already sent to this
// recipient inside reportImmediateTTL, or already queued for it, is not
// queued again: the signature is per recipient, so each recipient of a
// mover-level halt hears it once (#6818 review).
func (m *Manager) queueReportRow(pending map[string]*reportPending, job handoffReportJob, row handoff.EventRow) bool {
	entry := pending[job.key]
	if entry == nil {
		entry = &reportPending{}
		pending[job.key] = entry
	}
	if handoff.ImmediateReport(row) {
		sig := handoff.ReportSignature(row)
		if at, sent := m.handoffImmediateSent[job.key+"\x00"+sig]; sent && nowFunc().Sub(at) < reportImmediateTTL {
			return false
		}
		for _, q := range entry.rows {
			if handoff.ImmediateReport(q.row) && handoff.ReportSignature(q.row) == sig {
				return false
			}
		}
	}
	if len(entry.rows) >= reportPendingCap {
		return false
	}
	entry.rows = append(entry.rows, queuedReport{spec: job.spec, row: row})
	return true
}

// liveReportRows filters a digest backlog down to rows whose emitting
// session still wants their spec: the emitter must resolve to a config
// still in shadow mode whose report_to is the spec the row was emitted
// under (#6818 review — pending rows die when mode or report_to changes).
// A row whose emitter is gone drops with it. A mover-level row has no
// emitting session: it stays while any session's project still reports to
// its spec (#6818 review).
func (m *Manager) liveReportRows(entry *reportPending) []queuedReport {
	m.mu.Lock()
	roots := make(map[string]string, len(entry.rows))
	var allRoots []string
	for k, inst := range m.instances {
		if inst == nil {
			continue
		}
		repoID, _ := splitDaemonInstanceKey(k)
		root := inst.GetRepoPath()
		if root == "" {
			root = inst.Path
		}
		roots[stableSessionKey(repoID, inst)] = root
		allRoots = append(allRoots, root)
	}
	m.mu.Unlock()
	// Resolve once per project root per flush (#6818 round-2 review): a
	// backlog holds many rows from few emitters, and resolution walks the
	// project's config file — per-row resolution is a disk read per line.
	resolved := map[string]*config.ResolvedConfig{}
	reportsTo := func(root, spec string) bool {
		if root == "" {
			return false
		}
		cfg, seen := resolved[root]
		if !seen {
			var err error
			cfg, err = config.ResolveConfigForIdentityDecisionFromGlobal(root, m.Config())
			if err != nil {
				cfg = nil
			}
			resolved[root] = cfg
		}
		return cfg != nil && cfg.AccountHandoff.Mode == config.AccountHandoffModeShadow &&
			cfg.AccountHandoff.ReportTo == spec
	}
	var out []queuedReport
	for _, q := range entry.rows {
		if q.row.SessionKey != handoffengine.MoverRowKey {
			if reportsTo(roots[q.row.SessionKey], q.spec) {
				out = append(out, q)
			}
			continue
		}
		for _, root := range allRoots {
			if reportsTo(root, q.spec) {
				out = append(out, q)
				break
			}
		}
	}
	return out
}

// enqueueHandoffReport hands the worker one job. The send is non-blocking by
// contract: a saturated queue drops the rows with a warn rather than stall
// the engine tick behind an operator's recipient.
func (m *Manager) enqueueHandoffReport(spec, key string, rows []handoff.EventRow) {
	select {
	case m.handoffReportCh <- handoffReportJob{spec: spec, key: key, rows: rows}:
	default:
		m.warn().Printf("account-handoff report queue full — dropped %d row(s) for %s", len(rows), key)
	}
}

// deliverHandoffReport sends one fixed-template prompt to the resolved
// recipient session through the SAME guarded path any automated delivery
// takes (#6818 review): the spec is resolved fresh on EVERY attempt so a
// backlog can never ride a stale resolution to a different session; the
// attach lease defers while a TUI is typing in the pane, and
// sendPromptGuarded carries the operation lock, teardown and pending-swap
// checks, the automated liveness gate — which parks a limit-reached
// recipient instead of answering its picker — and the send-confirmation
// record. A vanished or re-resolved-away recipient drops; a held one
// reports reportHeld so the worker waits for detach instead of retrying
// into a different session. After the send, only a not-delivered verdict
// holds; an ambiguous one reports reportUnconfirmed and is never resent.
func (m *Manager) deliverHandoffReport(spec, key, text string) reportSendOutcome {
	// The spec must still resolve uniquely to THIS recipient at send time
	// (#6818 review): a same-titled session created while the digest sat
	// held makes the spec ambiguous — engine ticks stop queuing on the
	// next pass, and the queued rows retire here rather than ride a stale
	// resolution to whichever session it would now guess. The walk feeds
	// persisted title claims too, so a failed restore also vetoes.
	resolved, found, _ := handoffengine.ResolveRecipient(spec, m.accountHandoffInputs())
	if !found || resolved.Key != key {
		m.warn().Printf("account-handoff report_to %q no longer resolves uniquely to recipient %s — dropped", spec, key)
		return reportDropped
	}
	m.mu.Lock()
	var target *session.Instance
	var repoID string
	for k, inst := range m.instances {
		rid, _ := splitDaemonInstanceKey(k)
		if inst != nil && stableSessionKey(rid, inst) == key {
			target, repoID = inst, rid
			break
		}
	}
	m.mu.Unlock()
	if target == nil {
		m.warn().Printf("account-handoff report recipient %s is gone — dropped", key)
		return reportDropped
	}
	// The attach/composer revalidation runs INSIDE sendPromptGuarded's
	// guard — i.e. under the recipient's operation lock, immediately
	// before the liveness gate and the submit (#6818 round-3 review): a
	// user who attaches and starts typing while the request waits on
	// that lock cannot be pasted over. The cheap pre-checks still run
	// first so a recipient that never frees up returns held without
	// queueing on the lock at all.
	if m.isPollPaused(repoID, target.Title, target.ID) {
		return reportHeld
	}
	if !target.Started() {
		return reportHeld // no runtime ⇒ no provable-empty composer
	}
	guard := func(inst *session.Instance, rid string) error {
		if m.isPollPaused(rid, inst.Title, inst.ID) {
			return errReportHeld
		}
		if !inst.Started() {
			return errReportHeld // no runtime ⇒ no provable-empty composer
		}
		if !reportComposerProvableEmpty(inst) {
			return errReportHeld
		}
		return nil
	}
	status, err := m.sendPromptGuarded(SendPromptRequest{
		ID: target.ID, Title: target.Title, RepoID: repoID,
		Prompt: text, TaskOrigin: true,
	}, guard)
	if err != nil {
		if errors.Is(err, errReportHeld) {
			return reportHeld
		}
		m.warn().Printf("account-handoff report to %q: %v", target.Title, err)
		return reportDropped
	}
	// A nil error means the submission call returned, not that the digest
	// landed; the status says which of three things happened.
	switch status {
	case session.PromptDelivered:
		return reportSent
	case session.PromptNotDelivered:
		// Proof the digest did not arrive, so sending it again cannot
		// duplicate it: keep the rows for the next flush (#7309).
		m.warn().Printf("account-handoff report to %q (recipient %s): delivery status %s — the digest did not arrive; holding its rows for the next flush",
			target.Title, key, status)
		return reportHeld
	default:
		// sent-unverified, could-not-confirm, or a status this code does not
		// know: the digest was submitted and may already have landed.
		// session/tmux/submit.go reports sent-unverified rather than
		// not-delivered precisely so no caller redelivers, so this must not
		// reach the held path — its flush would submit a second copy (#7318
		// review). sendPromptGuarded has already spent the one re-verification
		// that cannot resubmit (promoteUnverifiedSend), so what is left is to
		// retire the rows and say so, once, for the user to check.
		m.warn().Printf("account-handoff report to %q (recipient %s): delivery status %s — the digest was submitted but its arrival could not be confirmed; not resending it, check that session for the digest",
			target.Title, key, status)
		return reportUnconfirmed
	}
}

// errReportHeld marks a guard veto that means "wait", not "drop" — the
// worker keeps the rows for the next flush.
var errReportHeld = errors.New("account-handoff report held")

// reportComposerProvableEmpty reads the recipient's composer through a
// NON-consuming preview (#6818 round-3 review): SnapshotAgent would
// swallow the status poll's change notification, so the poll's churn
// accounting and first-update detection must not ride on this read. A
// capture failure, a missing agent tab, or a non-empty OR unprovable
// composer all answer false — the report's C-u would otherwise erase a
// draft the attach lease could not see.
func reportComposerProvableEmpty(inst *session.Instance) bool {
	tabID := ""
	for _, t := range inst.GetTabs() {
		if t.Kind == session.TabKindAgent {
			tabID = t.ID
			break
		}
	}
	if tabID == "" {
		return false
	}
	snap, err := inst.AgentServer().PreviewByID(tabID, false)
	if err != nil {
		return false
	}
	draft, provable := tmux.ComposerDraftPresent(snap.Content)
	return !draft && provable
}
