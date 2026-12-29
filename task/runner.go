package task

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

var (
	waitForReadyTimeout      = 60 * time.Second
	waitForReadyPollInterval = 500 * time.Millisecond
	// waitForReadyCaptureTimeout bounds a single pane capture so a slow or wedged
	// `tmux capture-pane` can never block the poll loop indefinitely — the loop
	// must always be able to observe cancellation and its own deadline, and
	// release the per-repo start lock, within a bounded window (Greptile P1 on
	// #1756). Generous vs. a normal capture (milliseconds).
	waitForReadyCaptureTimeout = 10 * time.Second
	// waitForReadyHookGrace bounds how long in-flight post-worktree hooks may
	// hold the readiness deadline open (see WaitForReady). It only matters for a
	// misconfigured non-terminating hook; real provisioning builds finish far
	// inside it, so it is generous rather than tight. Shared with the daemon's
	// report of an off-box run still going past it (#5571 W2.6).
	waitForReadyHookGrace = session.PostWorktreeHookGrace
)

// postWorktreeHooksDoneForWait resolves the instance's post-worktree hook
// completion channel. Indirected so tests can drive the hook-aware readiness
// timing without standing up a real worktree and hook run.
var postWorktreeHooksDoneForWait = func(instance *session.Instance) <-chan struct{} {
	return instance.PostWorktreeHooksDone()
}

// LimitReachedError is what WaitForReady returns when the agent shows a
// usage-limit banner during startup instead of its input prompt (#1146 PR4):
// the plan is exhausted, so the agent will never become ready and spinning the
// full readiness timeout would record the task run as FAILED. It is a distinct,
// NON-failure outcome — callers PARK the session (mark it LimitReached, record a
// "waiting for the limit window" status, fire no failure side-effects) and let
// the existing resume machinery (the daemon auto-resume scheduler, or the manual
// `c` retry) re-deliver the stored prompt once the window resets. ResetAt is the
// parsed reset time, zero when the banner carried none. Evidence is the reset
// phrase the detector consumed to produce ResetAt (#6765): the send-path park's
// parse IS the first parse of the banner, so its phrase must accompany its reset
// — otherwise the daemon's first poll over the still-displayed banner fails the
// same-phrase dedupe and re-parses against a later clock, moving the stored reset
// (a time-only phrase past its stated time jumps a full day). BannerPrefix and
// BannerCount are the detection anchor (#6823): the pane bytes before the last
// banner match and the total match count, which the parked session records so a
// later clipped re-read of the same banner is told apart from a banner printed
// after it — the (ResetAt, Evidence) pair alone cannot make that distinction.
type LimitReachedError struct {
	ResetAt      time.Time
	Evidence     string
	BannerPrefix string
	BannerCount  int
	// BannerText is the matched banner lead (LimitSighting.BannerText): what
	// scopes a transcript refusal record to the wall on screen (#8473).
	BannerText string
	// FreshRefusal reports that the session's own transcript proved this
	// sighting is a NEW refusal renewing the row's recorded wall, not that
	// wall's leftover banner (#8473). The park that consumes the error must
	// take the refusal's own claim — session.LimitBanner.FreshRefusal carries
	// it there — rather than the recorded wall's spent reset and tombstone.
	FreshRefusal bool
	// DatedResetAt is the pane parse's reset when the banner's phrase named an
	// explicit calendar date (LimitSighting.DatedReset), zero otherwise. Unlike
	// ResetAt it is never replaced by a transcript record: it is the banner's
	// own claim, which the residue verdict weighs against an expired recorded
	// wall (#8634).
	DatedResetAt time.Time
}

// ErrLimitReached is the sentinel LimitReachedError wraps so callers can match
// it with errors.As(&LimitReachedError) or errors.Is(ErrLimitReached) without
// depending on the concrete type.
var ErrLimitReached = errors.New("agent hit a usage limit during startup")

func (e *LimitReachedError) Error() string { return ErrLimitReached.Error() }

func (e *LimitReachedError) Unwrap() error { return ErrLimitReached }

// Indirected so tests can pin a fixed detector + clock instead of loading config
// and calling time.Now(). Production resolves the same limit_patterns overrides
// the daemon poll uses, so a hand-tuned detect regex parks a task run identically
// to how it surfaces one (#1146).
var (
	newLimitDetectorForWait = defaultLimitDetectorForWait
	waitLimitNow            = time.Now
)

// defaultLimitDetectorForWait builds the usage-limit detector WaitForReady uses,
// honoring config.LimitPatterns. A config-load failure degrades to the built-in
// claude/codex matchers rather than blocking startup — detection is best-effort
// and must never break the create path.
func defaultLimitDetectorForWait() LimitDetector {
	cfg, err := config.LoadConfig()
	if err != nil {
		return NewLimitDetector(nil)
	}
	return NewLimitDetector(cfg.LimitPatterns)
}

// WaitForReady polls the instance's tmux pane until the program shows its
// input prompt or trust prompt, or times out after 60 seconds.
//
// The poll is bound to ctx: if the caller abandons the create (client
// disconnect, parent cancellation), the loop stops capturing the pane and
// returns ctx.Err() instead of spinning to the internal timeout. That, plus the
// 60s cap, is the guard against a stuck create leaving a capture-pane poll
// pinning the daemon indefinitely (the amp hang). A nil ctx is treated as
// context.Background() so the internal timeout still governs.
func WaitForReady(ctx context.Context, instance *session.Instance) error {
	return WaitForReadyOn(ctx, instanceReadinessTarget{inst: instance})
}

// ReadinessTarget is the narrow contract WaitForReadyOn polls. It exists so the
// readiness logic — the per-agent isReadyContent matching, the usage-limit park,
// the hook-aware budget — has exactly ONE implementation, shared by a full
// session.Instance and by a bare tmux session that has no Instance behind it
// (the config agent, which must never become a row in the session list).
//
// Forking a second copy of this loop was the obvious alternative and would have
// been a mistake: isReadyContent is per-agent, heuristic, and already on the
// regression-prone list, so two copies would drift and only one of them would
// get the next fix.
type ReadinessTarget interface {
	// ResolvedAgent names the agent the pane ACTUALLY runs, detected from its
	// command rather than a config enum, so an override pointing "claude" at
	// something else gets that program's readiness heuristic (#1116, #1131).
	ResolvedAgent() string
	// PreviewContent captures the pane, abandoning the capture when ctx is done.
	PreviewContent(ctx context.Context) (string, error)
	// HooksDone is closed when post-worktree provisioning finishes, or nil when
	// none is in flight (no worktree, an external one, or no hooks configured) —
	// in which case the readiness budget is armed immediately.
	HooksDone() <-chan struct{}
}

// instanceReadinessTarget adapts a full session.Instance to ReadinessTarget.
// Keeping the adapter here (rather than changing WaitForReady's signature) means
// every existing caller and test is untouched by the split.
type instanceReadinessTarget struct{ inst *session.Instance }

func (t instanceReadinessTarget) ResolvedAgent() string { return t.inst.ResolvedAgent() }

func (t instanceReadinessTarget) PreviewContent(ctx context.Context) (string, error) {
	return capturePreview(ctx, t.inst)
}

func (t instanceReadinessTarget) HooksDone() <-chan struct{} {
	return postWorktreeHooksDoneForWait(t.inst)
}

// agentZoneTarget is the optional capability a ReadinessTarget exposes to say
// whether its agent shares the daemon's time zone (#8753): an off-box agent's
// does not, and a reset clock with no zone is then not read in the daemon's.
type agentZoneTarget interface{ AgentZoneKnown() bool }

// AgentZoneKnown reports whether the agent runs on the daemon's machine.
func (t instanceReadinessTarget) AgentZoneKnown() bool { return !t.inst.StreamsViaAgentServer() }

// LimitSightingIsResidue forwards the session row's residue verdict: the
// pane still showing the row's own recorded wall after its claimed reset
// passed is not a wall the wait may refuse (#6959), unless the transcript
// recorded a refusal since the last prompt (#8473) or the banner names a
// dated reset still ahead (#8634). freshRuntime is the caller's "this pane was
// just launched" signal — a just-launched pane can never prove residue (#6972).
func (t instanceReadinessTarget) LimitSightingIsResidue(prefix string, count int, evidence, bannerText string, datedReset time.Time, freshRuntime bool) (residue, freshRefusal bool) {
	return t.inst.LimitSightingIsResidue(waitLimitNow(), prefix, count, evidence, bannerText, datedReset, freshRuntime)
}

// ClaudeActiveLimitReset forwards the session's structural reset source: the
// refusal record in the session's own Claude transcript carries the wall's
// instant in epoch seconds — authoritative over a pane parse that a wrapped
// banner can derail (#6944). banner is the sighting's matched banner text;
// it names which wall the pane shows.
func (t instanceReadinessTarget) ClaudeActiveLimitReset(now time.Time, banner string) (time.Time, bool) {
	return t.inst.ClaudeActiveLimitReset(now, banner)
}

// ClaudeRefusalStanding forwards whether the session's own Claude transcript,
// readable for this run and account, shows a standing refusal — the evidence
// that overrules a screen reading its limit message as history (#8890).
func (t instanceReadinessTarget) ClaudeRefusalStanding(now time.Time) bool {
	return t.inst.ClaudeTranscriptWall(now).Confirmed
}

type readinessClock struct {
	after     func(time.Duration) <-chan time.Time
	newTicker func(time.Duration) (<-chan time.Time, func())
	// now reads the clock the cross-poll readiness judgement measures with
	// (readinessJudge). Nil means the wall clock.
	now func() time.Time
}

var wallReadinessClock = readinessClock{
	now:   time.Now,
	after: time.After,
	newTicker: func(interval time.Duration) (<-chan time.Time, func()) {
		ticker := time.NewTicker(interval)
		return ticker.C, ticker.Stop
	},
}

// WaitForReadyOn is WaitForReady against any ReadinessTarget — the seam a bare
// tmux session uses. See WaitForReady for the cancellation contract.
func WaitForReadyOn(ctx context.Context, target ReadinessTarget) error {
	return waitForReadyOn(ctx, target, wallReadinessClock, false)
}

func waitForReadyOn(ctx context.Context, target ReadinessTarget, clock readinessClock, freshRuntime bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Resolve the canonical agent once so isReadyContent matches the right
	// per-agent prompt signals (#714). ResolvedAgent detects the agent from
	// the command the pane actually runs — not the config-name enum — so a
	// program_overrides entry pointing at a different program gets that
	// program's readiness heuristic, and a non-agent override gets the
	// generic one instead of waiting 60s for a claude glyph (#1116, #1131).
	agent := target.ResolvedAgent()
	// One judge per wait: it carries the only readiness memory that spans
	// polls (a bare Gemini composer's first sighting, #7168).
	judge := newReadinessJudge(agent, clock)
	// Resolve the usage-limit detector once so a pane that shows a limit banner
	// mid-startup is recognized and PARKED, not spun into a failure (#1146 PR4).
	// Only agents with a matcher park here — claude/codex (with a reset time) and
	// devin (detect-only, #2411); agents with no matcher never park.
	detector := newLimitDetectorForWait()

	// The readiness budget measures the AGENT's startup. Post-worktree hooks
	// (e.g. a `make dev_install` build in post_worktree_commands) run
	// concurrently with the agent and can saturate the machine, starving the
	// agent's process so it renders its ready prompt late. That hook runtime must
	// not be charged against readiness, or a perfectly healthy agent looks like
	// it failed to start — the amp "does-amp-work" timeout. So the timeout stays
	// disarmed while provisioning is in flight and starts fresh only once the
	// hooks drain. A fast agent that becomes ready mid-hook still returns
	// immediately from the ticker branch below, and when no hooks are in flight
	// (hooksDone == nil — no worktree, external worktree, or no hooks configured)
	// the timeout is armed right away, exactly as before.
	hooksDone := target.HooksDone()
	var timeout <-chan time.Time
	var hookGrace <-chan time.Time
	if hooksDone == nil {
		timeout = clock.after(waitForReadyTimeout)
	} else {
		// Safety valve: a misconfigured non-terminating post_worktree_command
		// (e.g. a foreground server) would otherwise hold the deadline open
		// forever and wedge session startup. Cap how long hooks may defer the
		// readiness clock; normal provisioning builds finish well within it.
		hookGrace = clock.after(waitForReadyHookGrace)
	}
	ticker, stopTicker := clock.newTicker(waitForReadyPollInterval)
	defer stopTicker()

	// probe is one look at the pane, and done reports whether that look settled
	// the wait. It is the SAME function at both sites that look before the
	// deadline — once before the first tick and then on every tick — so the
	// ErrSessionGone and usage-limit handling cannot diverge between them the way
	// the ticker and timeout branches once did (#989).
	probe := func() (done bool, err error) {
		content, err := target.PreviewContent(ctx)
		if err != nil {
			// A cancelled/timed-out create surfaces here as context.Canceled /
			// DeadlineExceeded: return at once (the top-of-loop check would
			// catch it next hop, but returning here frees the lock a poll
			// sooner).
			if ctx.Err() != nil {
				return true, ctx.Err()
			}
			// ErrSessionGone is a definitive, non-retryable failure: the
			// tmux session no longer exists, so it can never become ready.
			// Fail fast with a clear cause instead of polling the full
			// timeout and returning a misleading "timed out" error (#976).
			// Other errors (incl. a capture that hit waitForReadyCaptureTimeout)
			// are transient — keep polling.
			if errors.Is(err, tmux.ErrSessionGone) {
				return true, fmt.Errorf("session died while waiting for agent to start: %w", err)
			}
			return false, nil
		}
		// Check the usage-limit banner BEFORE readiness: a limit-blocked pane
		// never shows the ready glyph, but checking limit first keeps the
		// intent explicit and future-proofs against a banner that also carried
		// one. On a hit, stop waiting and return the park sentinel (#1146) —
		// unless the sighting is residue: the pane still showing the row's OWN
		// recorded wall after its claimed reset passed is not a wall at all
		// (#6959). A parked row at reset+grace must send past the banner it
		// already parked on; refusing it re-parks the row on an expired claim
		// and the prompt replays on every idle poll. Only a banner the row
		// never recorded is a live wall.
		if perr := limitParkError(detector, content, agent, target); perr != nil &&
			!expiredRecordedLimitWall(target, perr, freshRuntime) {
			return true, perr
		}
		return judge.ready(content), nil
	}

	// Look once before waiting for the first tick (#4464). The ticker's first
	// fire is a full poll interval away, and the loop used to look ONLY when it
	// fired — so a pane that was already ready (a reattached live agent, the
	// composer back after a trust dialog was dismissed, any ready test fake) still
	// waited out the interval. A freshly launched pane is blank here, which reads
	// as not ready, so a normal agent start polls exactly as before. The
	// cancellation check comes first, as at the top of every iteration below, so
	// an abandoned wait starts no capture at all.
	if err := ctx.Err(); err != nil {
		return err
	}
	if done, err := probe(); done {
		return err
	}

	for {
		// Observe cancellation at the top of every iteration, before starting
		// another capture: if the create was abandoned/cancelled while the
		// previous capture ran, return NOW rather than spending a poll on a pane
		// nobody is waiting for. This — plus the bounded, cancellable capture
		// below — is what releases the per-repo start lock within ~one poll
		// interval of cancellation instead of stalling inside tmux (Greptile P1).
		if err := ctx.Err(); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			// The caller gave up (abandoned/cancelled create): stop polling
			// immediately so no capture-pane loop lingers after the caller is
			// gone. Returns "context canceled"/"deadline exceeded" — the create
			// path tears the half-started instance down on any error.
			return ctx.Err()
		case <-hooksDone:
			// Provisioning finished: arm the full readiness budget from here and
			// stop watching the hooks channels.
			hooksDone, hookGrace = nil, nil
			timeout = clock.after(waitForReadyTimeout)
		case <-hookGrace:
			// Hooks ran too long to be normal provisioning; stop deferring to
			// them and enforce the readiness budget so startup can't hang forever.
			hooksDone, hookGrace = nil, nil
			timeout = clock.after(waitForReadyTimeout)
		case <-timeout:
			content, err := target.PreviewContent(ctx)
			if err != nil {
				// Mirror the ticker case: ErrSessionGone is a definitive,
				// non-retryable death, so surface the actionable "session died"
				// cause even when it happens right at the timeout boundary —
				// never the misleading generic timeout error (#979 fixed only
				// the ticker case; #989 closes this gap so both Preview() call
				// sites handle the sentinel identically).
				if errors.Is(err, tmux.ErrSessionGone) {
					return fmt.Errorf("session died while waiting for agent to start: %w", err)
				}
				log.ErrorLog.Printf("waitForReady timed out (preview also failed: %v)", err)
				return formatWaitForReadyTimeoutError(waitForReadyTimeout, "")
			}
			// A limit banner may be all that ever rendered: park instead of
			// failing even at the timeout boundary, symmetric with the ticker case —
			// unless the sighting is the target's own expired recorded wall,
			// which is residue and never a wall (#6959; same rule as the probe).
			if perr := limitParkError(detector, content, agent, target); perr != nil &&
				!expiredRecordedLimitWall(target, perr, freshRuntime) {
				return perr
			}
			// The deadline firing is not itself proof of failure — only the pane
			// is. The pane is sampled every waitForReadyPollInterval, so an agent
			// that renders its prompt during the final poll gap is first observed
			// HERE, and at the exact boundary the runtime may pick this branch over
			// an equally-ready ticker tick. Either way the capture above already
			// shows the agent is up, so honor it exactly as the ticker branch does:
			// reporting a timeout would make the create path kill a healthy, ready
			// session (#1783). Checked after limitParkError, mirroring the ticker
			// branch's ordering.
			if judge.ready(content) {
				return nil
			}
			log.ErrorLog.Printf("waitForReady timed out. Last pane content: %s", content)
			return formatWaitForReadyTimeoutError(waitForReadyTimeout, content)
		case <-ticker:
			if done, err := probe(); done {
				return err
			}
		}
	}
}

// contextPreviewer is the optional capability an agent server exposes when its
// pane capture can be bound to a context — cancelling the context tears down the
// in-flight capture (the local tmux runtime kills the `capture-pane` subprocess).
// WaitForReady uses it so an abandoned create leaves no lingering capture.
type contextPreviewer interface {
	PreviewContext(ctx context.Context, tab int, full bool) (string, error)
}

// CaptureAgentPane is capturePreview for the daemon's due-time checks (#8753).
func CaptureAgentPane(ctx context.Context, instance *session.Instance) (string, error) {
	return capturePreview(ctx, instance)
}

// capturePreview captures the agent pane but abandons the wait the moment ctx is
// done OR the capture exceeds waitForReadyCaptureTimeout, so a cancelled/timed-out
// create returns — and releases the per-repo start lock — within a bounded window
// instead of blocking inside a slow/wedged `tmux capture-pane` (Greptile P1 on
// #1756).
//
// When the agent server supports a context-bound capture (the local tmux runtime),
// cctx is threaded all the way into the capture so cancellation SIGKILLs the
// capture subprocess — the goroutine then returns promptly too, leaving nothing
// behind. Runtimes without that capability (a future remote capture) fall back to
// the ctx-free Preview; the wait still returns promptly via the cctx race, and the
// goroutine completes its own bounded work. The buffered channel keeps the
// goroutine from blocking on send after the wait has moved on.
func capturePreview(ctx context.Context, instance *session.Instance) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, waitForReadyCaptureTimeout)
	defer cancel()
	server := instance.AgentServer()
	type previewResult struct {
		content string
		err     error
	}
	ch := make(chan previewResult, 1)
	go func() {
		var content string
		var err error
		if cp, ok := server.(contextPreviewer); ok {
			content, err = cp.PreviewContext(cctx, 0, false)
		} else {
			var snapshot session.PreviewSnapshot
			snapshot, err = server.Preview(0, false)
			content = snapshot.Content
		}
		ch <- previewResult{content: content, err: err}
	}()
	select {
	case <-cctx.Done():
		return "", cctx.Err()
	case r := <-ch:
		return r.content, r.err
	}
}

// limitParkError returns a *LimitReachedError when content shows a usage-limit
// banner for agent, else nil. Factored out so both the ticker and timeout
// branches of WaitForReady detect the banner identically (#1146 PR4). The
// evidence (reset phrase) from Check's 4th return is carried alongside the
// reset so the send-path park records the phrase that produced its reset — the
// park's parse is the FIRST parse of the banner, and without the phrase the
// daemon's next poll fails the same-phrase dedupe and re-parses against a
// later clock (#6765). The banner anchor (prefix + count) rides along too so
// the park records WHICH banner produced the read — the signal that lets the
// next poll tell a clipped re-read of it from a banner printed after (#6823).
func limitParkError(detector LimitDetector, content, agent string, target ReadinessTarget) error {
	now := waitLimitNow()
	sight := detector.Sight
	if z, ok := target.(agentZoneTarget); ok && !z.AgentZoneKnown() {
		sight = detector.SightZoneUnknown // #8753: not the daemon's zone
	}
	s := sight(content, agent, now)
	if standing, ok := s.Standing(); ok {
		if src, ok := target.(claudeRefusalTarget); ok && src.ClaudeRefusalStanding(now) {
			s = standing // the transcript overrules the screen's "history" (#8890)
		}
	}
	if s.Hit {
		err := &LimitReachedError{
			ResetAt:      s.ResetAt,
			Evidence:     s.Evidence,
			BannerPrefix: s.BannerPrefix,
			BannerCount:  s.BannerCount,
			BannerText:   s.BannerText,
			DatedResetAt: s.DatedReset(),
		}
		// A Claude session's own transcript is the authoritative reset source
		// (#6944): its refusal record carries the wall's instant in epoch
		// seconds, so a banner whose pane parse resolved the wrong zone — or
		// could not parse at all — still parks on the wall's real instant.
		// The pane's evidence phrase is untouched: it is the wall's identity
		// on BOTH sources, which is what keeps a parked row the same wall
		// across a source switch (#6959/#6960/#6972).
		if agent == tmux.ProgramClaude {
			if src, ok := target.(claudeLimitResetTarget); ok {
				if resetAt, ok := src.ClaudeActiveLimitReset(now, s.BannerText); ok {
					err.ResetAt = resetAt
				}
			}
		}
		return err
	}
	return nil
}

// recordedLimitWallTarget is the optional capability a ReadinessTarget exposes
// to declare a sighted banner its OWN recorded usage-limit wall whose claimed
// reset has already passed — residue left in the capture, not a live wall
// (#6959 review). session.Instance implements it; bare tmux targets, which
// carry no recorded wall behind them, simply do not — and for them every
// banner remains a wall.
type recordedLimitWallTarget interface {
	LimitSightingIsResidue(prefix string, count int, evidence, bannerText string, datedReset time.Time, freshRuntime bool) (residue, freshRefusal bool)
}

// claudeLimitResetTarget is the optional capability a ReadinessTarget exposes
// when the session's own Claude transcript can prove the wall's reset instant
// (#6944): the refusal record carries resetsAt in epoch seconds, which a
// wrapped pane banner cannot derail. session.Instance implements it; bare
// tmux targets have no transcript and simply do not — the pane parse stands.
type claudeLimitResetTarget interface {
	ClaudeActiveLimitReset(now time.Time, banner string) (time.Time, bool)
}

// claudeRefusalTarget is the optional capability a ReadinessTarget exposes
// when the session's own Claude transcript can show a standing refusal for this
// run and account (#8890). session.Instance implements it; bare tmux targets
// do not, and the screen's reading stands.
type claudeRefusalTarget interface {
	ClaudeRefusalStanding(now time.Time) bool
}

// expiredRecordedLimitWall reports whether err is a LimitReachedError whose
// sighting the target recognizes as its own recorded wall's residue — the
// banner it already parked on, still displayed after the reset it advertised.
// The readiness wait treats that sighting as nothing and proceeds to readiness
// or the send; honoring it would re-park the row onto an expired claim and the
// retry's prompt would replay on every idle poll. freshRuntime is the caller's
// "this pane was just launched" signal: a just-launched pane can never prove
// residue, so a lookalike banner there stays a wall (#6972). A sighting the
// target proves is a fresh refusal is marked on err itself (FreshRefusal), so
// the park that consumes the error knows it is new evidence (#8473).
func expiredRecordedLimitWall(target ReadinessTarget, err error, freshRuntime bool) bool {
	var limitErr *LimitReachedError
	if !errors.As(err, &limitErr) {
		return false
	}
	rw, ok := target.(recordedLimitWallTarget)
	if !ok {
		return false
	}
	residue, fresh := rw.LimitSightingIsResidue(limitErr.BannerPrefix, limitErr.BannerCount, limitErr.Evidence, limitErr.BannerText, limitErr.DatedResetAt, freshRuntime)
	if fresh {
		limitErr.FreshRefusal = true
	}
	return residue
}

// formatWaitForReadyTimeoutError builds the user-facing timeout error. When
// the captured pane content is non-empty, the error body carries a trimmed
// snippet of the last few lines so users see what the agent was doing instead
// of an opaque "timed out" message. See sachiniyer/agent-factory#502.
func formatWaitForReadyTimeoutError(timeout time.Duration, content string) error {
	return withPaneContent(fmt.Sprintf("timed out waiting for program to start (%s)", timeout), "last pane content", content)
}

// agentExitedAfterPromptError is why a create whose agent exited as its
// prompt was sent failed (#8801), with the last pane af captured after the
// send or, when the agent was gone before af looked again, the pane the
// prompt was sent into.
func agentExitedAfterPromptError(last, before string) error {
	const base = "the agent exited as its prompt was sent; if it was showing a dialog, the prompt's Enter may have answered it"
	if trimPaneSnippet(last) != "" {
		return withPaneContent(base, "last pane content", last)
	}
	return withPaneContent(base, "pane the prompt was sent into", before)
}

// withPaneContent is base, then the last few lines of the captured pane
// content under label when it has any.
func withPaneContent(base, label, content string) error {
	snippet := trimPaneSnippet(content)
	if snippet == "" {
		return errors.New(base)
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteString("\n" + label + ":")
	for _, line := range strings.Split(snippet, "\n") {
		b.WriteString("\n  ")
		b.WriteString(line)
	}
	return errors.New(b.String())
}

// trimPaneSnippet returns at most the last 5 non-empty trailing lines of the
// captured pane content, capped at 400 bytes. ANSI escape sequences are left
// intact — keeping the snippet short matters more than stripping them.
func trimPaneSnippet(content string) string {
	lines := strings.Split(content, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > 400 {
		out = out[len(out)-400:]
	}
	return out
}

// TaskRunBaseTitle returns the preferred title for a task-created session.
func TaskRunBaseTitle(t Task) string {
	if t.Name != "" {
		return t.Name
	}
	return fmt.Sprintf("task-%s", t.ID)
}
