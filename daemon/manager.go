package daemon

import (
	stdlog "log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/handoffengine"
	"github.com/sachiniyer/agent-factory/internal/rateindex"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/accountlogin"
	"github.com/sachiniyer/agent-factory/task"
)

// Manager owns the daemon's authoritative session mutations.
type Manager struct {
	// advisory scopes best-effort background work (host-readiness probes) that
	// must never delay shutdown: drainDaemon cancels it FIRST, before it closes the
	// transports or joins anything, so a probe's ssh child is killed rather than
	// waited on (#5839). Zero-value safe; see advisory.go.
	advisory advisoryScope
	// reattachRuns tracks the startup sandbox reattach (reattachRestoredRuntimes),
	// which persists to instances.json, so a stop joins it by its deadline or
	// exits holding the home (#7440). Zero-value safe.
	reattachRuns joinedRuns
	// moves tracks backend moves (#8656): which run in this process, and the
	// retry state of the ones recovery is settling. Zero-value safe.
	moves moveTracker
	// cfg is the FROZEN startup config. It is read only by the keys that
	// deliberately do NOT hot-reload: branch_prefix (the title-reservation
	// helpers). The network listener keys used
	// to read it too; #2480 PR2 made them applied-live (livePosture per
	// request; listen_addr/preview_listen_addr rebind in place). Everything
	// hot-reloadable reads live via
	// Config() instead.
	cfg *config.Config
	// live is the hot-reloadable global config (#2480). ApplyConfig swaps it in
	// place so a running daemon applies saved config without a restart or session
	// loss. Read via Config(); each operation snapshots it EXACTLY ONCE at entry
	// and threads that snapshot down — a per-use read inside one op could observe
	// two config generations and produce an inconsistent result (e.g. a branch
	// derived from one generation and a worktree path from the next).
	// The publication also carries the #5183 upgrade-probation token floor —
	// deliberately inside the same atomic, because the apply sequence (arm →
	// publish → disarm) makes cfg and floor two halves of one state, and a gate
	// that loaded them separately could observe a pair that never coexisted.
	live atomic.Pointer[livePosturePublication]
	// configApplyMu serializes live config swaps and their side effects.
	configApplyMu sync.Mutex
	// attentionClears maps each instance with an input-driven attention clear in
	// flight to the newest request a keystroke saw, so a burst of keystrokes
	// starts one clear, not one per key, and a key for a newer request is kept.
	attentionClears sync.Map
	// accountSwapAfterManualPrecheckForTest pauses a manual handoff after its
	// advisory launch check and before personal policy is locked.
	accountSwapAfterManualPrecheckForTest func()
	// pollReloadCh signals the poll goroutine to reset its ticker after ApplyConfig
	// changed daemon_poll_interval (#2480). Buffered size 1 with a non-blocking
	// send, so a burst of applies collapses to one reset and ApplyConfig never
	// blocks on the poll loop.
	pollReloadCh chan struct{}
	// webListeners owns the restartable web + preview TCP listeners (#2480 PR2), so
	// ApplyConfig can rebind them in place for a listen_addr / preview_listen_addr
	// change (bind-new-before-close). Nil on a manager built without startHTTPServer
	// (many tests); ApplyConfig's reconcile is a no-op then. The auth/CORS keys do
	// NOT go through here — their handlers read live config per request.
	webListeners *webListeners

	// listenTCP is the construction-time arm of the webListeners.listenTCP seam
	// (#7460): when set, the webListeners startHTTPServer builds bind through it
	// instead of net.Listen. Only tests set it — a fixture that must hand an
	// already-open listener to a bind that happens INSIDE startHTTPServer has no
	// wl to install listenTCP on yet. Read once at webListeners construction.
	listenTCP func(network, address string) (net.Listener, error)

	// sandboxTokens holds the per-session callback credentials handed to
	// provisioned sandboxes (#2999). In memory only and never persisted: a
	// daemon restart invalidates every outstanding one, which is the correct
	// side to fail on.
	sandboxTokens sandboxTokenRegistry
	// pushCreds answers push-credential requests (#5571 W7.8); push_credential.go.
	pushCreds pushCredentialState

	// sandboxEndpointSocket is the live dedicated sandbox callback endpoint's
	// socket path (#5571 W3.4); nil or empty while it is not listening. The mint
	// reads it instead of the client listener's address and auth posture.
	sandboxEndpointSocket atomic.Pointer[string]
	// sandboxEndpointDeath is why the endpoint stopped when its listener died
	// rather than being closed (#8460); nil while bound or never bound. It is
	// the reason the picker and the refused mint report.
	sandboxEndpointDeath atomic.Pointer[string]

	// previewSecret is the HMAC key from which the web-tab PREVIEW listener derives
	// a PER-TAB credential (#1856 step 3): the origin label for (sessionID, tabID) is
	// previewTabHostLabel(previewSecret, sid, tid). It is minted once, in memory, at
	// daemon start (crypto/rand, 256 bits) and never written to disk — so it rotates
	// on every restart and leaves no persistent secret. It is DELIBERATELY distinct
	// from the daemon bearer token: the preview origin serves untrusted,
	// repo/agent-controlled content, so a credential that leaked from there must
	// authorize preview serving of ITS OWN TAB only, never another tab and never the
	// control API (DeliverPrompt et al.). The preview listener's gate re-derives the
	// expected label from the tab a request's Host names and compares; an
	// authenticated control-plane client obtains a tab's origin via
	// GET /v1/preview-auth?session=&tab=. The secret itself is NEVER vended or logged
	// — only the per-tab derivations are. Immutable after construction, read lock-free.
	previewSecret string

	// previewOrigins maps a minted per-tab preview host label back to its tab. The
	// label is a one-way HMAC, so this is the only direction that exists: the daemon
	// can compute a tab's label, never read a label back into a tab. Populated by
	// /v1/preview-auth and read by the preview listener's gate and proxy. Its own
	// mutex, deliberately: the gate must resolve a request without ever touching a
	// session lock (#1878's "the proxy must not do the restore's job").
	previewOrigins *previewOriginRegistry

	// editorOriginSecret is the PERSISTED HMAC key behind a session's VS Code origin
	// (#2743). Deliberately separate from previewSecret and with the opposite
	// lifetime: an editor's workbench state (layout, opened editors, terminal
	// history) lives in origin-scoped browser IndexedDB, so its origin must be the
	// same name after a daemon restart or that state is silently destroyed. Empty
	// when it could not be loaded, which withholds editor origins rather than
	// promising a stable one it cannot keep. Immutable after construction.
	editorOriginSecret string

	// editorLabels indexes editor host labels back to their sessions so an unknown
	// preview host is an O(1) rejection. Any peer that can dial the preview listener
	// can invent correctly-shaped hosts without a credential, so the miss path must
	// not do per-session work (#2743 review).
	editorLabels *editorLabelIndex

	// editorPorts serves per-session editor origins to remote viewers from the
	// network.tab_origin_ports pool (W5.2); see editor_port_origin.go.
	editorPorts *editorPortOrigins
	// webTabBlocked rate-limits webtab.blocked events per tab (#8816); see
	// webtab_blocked.go.
	webTabBlocked webTabBlockedLimiter

	// limitDetector is the resolved usage-limit matcher set (#1146), built from
	// cfg.LimitPatterns (it compiles the override regexes) and reused across poll
	// ticks. Held behind an atomic pointer so ApplyConfig can rebuild it in place
	// when limit_patterns changes (#2480) — it snapshots at construction, so a
	// config swap alone would not reach it. Read lock-free by the poll loop via
	// Load().
	limitDetector atomic.Pointer[task.LimitDetector]
	// accountLimitMu serializes limit publication with automated delivery
	// admission, account-swap evidence, runtime teardown, and identity commit.
	// Manager.mu protects roster shape; it cannot cover
	// per-instance liveness writes without inverting existing lock order.
	accountLimitMu sync.Mutex

	// ready is closed once restored state is safe for state-dependent RPCs. For
	// RunDaemon that includes the startup orphan sweep as well as instance restore,
	// so a create cannot race the destructive sweep (#2632). Until then the daemon
	// is "warming up": the control socket is already bound (#829), but
	// state-dependent RPCs return errDaemonStarting.
	ready     chan struct{}
	readyOnce sync.Once
	// lifecycle is the daemon-wide health/admission state. Manager readiness
	// means persisted session state is safe to read; lifecycle readiness is the
	// later barrier where scheduler, watcher, and status work may run.
	lifecycle *daemonLifecycle

	// mu is the daemon's main lock. It records its holder, so a hold past a
	// second is logged by name (main_lock.go, #8861).
	mu mainLock
	// treeCache is the id→row map the event fan-out resolves tree projections
	// against without taking mu, refreshed under mu wherever rows come and
	// go; treeMu serializes reparents so two moves cannot each pass the
	// cycle check against the other's old link (session_tree.go, #8899).
	treeCache    atomic.Pointer[treeView]
	treeUnloaded session.TreeIndex // rows refresh read but could not materialize; guarded by mu
	treeMu       sync.Mutex
	// taskTargetMu makes the enabled-task snapshot and a session archive one
	// transaction with respect to AddTask/UpdateTask. Archive/DeleteProject hold
	// it through their lifecycle mutation; task writers hold it through validation
	// and commit. A writer that wins is visible to archive, while an archive that
	// wins leaves an OpArchiving/Archived fence the writer must reject (#2646).
	// Scheduler-owned status writes do not change Enabled, TargetSession, or repo
	// membership and therefore do not participate.
	taskTargetMu sync.Mutex
	storage      *session.Storage
	instances    map[string]*session.Instance
	// skippedRepos names repos whose instances.json was corrupted/unreadable,
	// or parsed but whose rows failed to load, and dropped at daemon startup
	// (#603, #4783, #4998 follow-up), seeded by restoreInstances and trimmed by
	// the polling refresh — only once it re-reads a repo AND re-materializes its
	// rows — without ever adding one that fails mid-life. The startup orphan
	// sweep reads it to defer the destructive docker pass until the
	// protected-slug set is complete. The Snapshot RPC carries the
	// corrupted/unreadable drop to clients instead of silently serving a partial
	// list as complete (#730 extended to the wire surface #1029 PR 2), EXCEPT a
	// fresh startup rows-failure, which startupRowsFailedRepos withholds. Guarded by m.mu.
	skippedRepos []SkippedRepo
	// startupRowsFailedRepos names repos whose instances.json PARSED at startup
	// but whose rows failed to load. The sweep deferral still arms from
	// skippedRepos, but the Snapshot RPC withholds these from the wire
	// SkippedRepos so list/get/whoami serve the loadable rows plus a log warning
	// instead of refusing — matching master, which never seeded a fresh startup
	// rows-failure (the refusal names a count, not a session; restore/kill
	// resolve titles against the in-memory set, which excludes the unloadable
	// row). A previously-skipped repo is NOT in this set, so its rows-failed
	// rewrite still surfaces on the wire (see seedStartupRowsFailedRepos).
	startupRowsFailedRepos map[string]bool
	// deferredOrphanSweepArmed is set at startup when the orphan-container sweep
	// was deferred because skippedRepos was non-empty — the daemon's session view
	// is known-incomplete (a corrupted/unreadable file OR a parses-but-unloadable
	// one), so the sweep's protected-slug set cannot distinguish a skipped repo's
	// live container from a genuine orphan. The poll loop runs the deferred sweep
	// once the skip set drains to empty, by which point the protected set is
	// complete again. Guarded by m.mu.
	deferredOrphanSweepArmed bool
	// deferredOrphanSweepInFlight tracks whether the deferred orphan sweep
	// worker is currently running, so the poll loop does not launch a second
	// worker while one is still mid-sweep — the sweep's Docker list/reap can
	// take many seconds or stall on an unavailable engine, and the poll loop
	// ticks on a fixed cadence. Guarded by m.mu.
	deferredOrphanSweepInFlight bool
	// createSweepMu is the create/sweep admission barrier: it serializes the
	// deferred orphan sweep with CreateSession's pendingCreates publication so a
	// create admitted after the protected-slug snapshot cannot publish a
	// mid-sweep container whose slug is absent from the protected set (#2632). It
	// is separate from m.mu because the deferred sweep's Docker list/reap can take
	// many seconds (or stall on an unavailable engine), and holding m.mu through
	// it would block Snapshot, RefreshInstances, and every other manager
	// operation; createSweepMu blocks only CreateSession admission for that
	// window, which is exactly the exclusion the race needs. Always taken before
	// m.mu (createSweepMu -> m.mu) so the two never invert.
	createSweepMu sync.Mutex
	// pendingCreates is the daemon-owned projection of creates that have passed
	// admission but have not finished provisioning. It is intentionally separate
	// from instances: a docker/ssh/hook backend may block inside NewInstance before
	// a concrete Instance exists. Snapshot and the events plane expose these rows;
	// mutation lookups do not, so a half-built runtime cannot be acted on.
	pendingCreates map[string]session.InstanceData
	reservedTitles map[string]struct{}
	// projectDeletes is a short-lived admission fence keyed by repo ID. A delete
	// installs it under m.mu in the same decision that proves no create is already
	// reserved or pending; reserveCreate checks it under that lock before any title
	// reuse or reservation mutation. This closes the preflight-to-first-mutation
	// gap without holding m.mu across config, task, or archive I/O.
	projectDeletes map[string]struct{}
	// projectIdentityOwed latches the durable repo_id backfill writes the boot
	// pass proved but could not persist (#3530, kept from the root-agent
	// snapshot when the feature was removed in #8247 — the write is generic,
	// it only rode in on that file). The poll loop's healProjectIdentities
	// retries them on the projectIdentityNextAttempt failure backoff.
	projectIdentityOwed        map[string]projectIdentityOwedEntry
	projectIdentityNextAttempt time.Time
	projectIdentityFailures    int
	// projectDeleteSeq counts every project-delete fence TRANSITION — install and
	// remove alike — across all repos, and projectDeleteLastSeq records the value
	// each repo's most recent transition was stamped with. A create samples the
	// counter and later asks whether its own repo's stamp has passed that sample.
	//
	// Two properties this shape has and a per-repo counter does not:
	//
	// It is samplable BEFORE the repo is known. reserveCreate's first act is
	// config.RepoFromPath, itself an unbounded `git rev-parse`, and a delete can
	// run to completion while it is stalled. Anything repo-keyed is unsamplable
	// there by construction — the key is what that call returns (#2947). A counter
	// needs no key, while the per-repo stamp keeps the comparison precise, so an
	// unrelated project's delete never refuses this create.
	//
	// Stamping the REMOVE as well as the install is what covers a delete that was
	// already running when the create began: its install predates the sample, but
	// its removal does not, so the stamp still passes the sample. Deletes that
	// finished entirely beforehand leave a stamp at or below it and are correctly
	// ignored — that is ordinary history, not a race.
	//
	// Entries are never removed. A reset would read at or below an old sample and
	// silently stop fencing; the cost is one uint64 per repo ever deleted in this
	// daemon's lifetime.
	projectDeleteSeq     uint64
	projectDeleteLastSeq map[string]uint64
	// reservedTmuxNames closes the second namespace a local create claims. Titles
	// such as "a/b" and "a_b" can derive distinct git branches but the same
	// positive-policy tmux name; reserving only the raw title leaves that collision
	// open until Start, after the worktree already exists. Keyed per repo by the
	// exact sanitized tmux name; the value is the user-facing title for errors.
	reservedTmuxNames map[string]string
	// reservedArchiveTitles holds only creates of local, relocatable worktrees.
	// Unlike tmux names, these exclude --here sessions. Keys are (repoID, title).
	reservedArchiveTitles map[string]struct{}
	// reservedArchiveDestinations holds active archive moves by (repoID, path).
	// The owning instance identifies both the refusal and the release authority.
	reservedArchiveDestinations map[string]*session.Instance
	worktreeMissingUndurable    map[string]bool // owed flag writes (#5102), true once announced; guarded by mu — see worktree_missing_poll.go
	// worktreeMissingWriteBackoff holds, per repo, when a worktree-missing pass
	// may next try a write that failed for the whole file (#6976); guarded by mu.
	worktreeMissingWriteBackoff map[string]time.Time
	// reservedRemoteNames holds in-flight remote-hook slug reservations, keyed by
	// the BARE slug — deliberately global, unlike every other name a session owns.
	//
	// Session titles are unique per-repo, but a remote hook name is not a name af
	// controls: launch_cmd/delete_cmd receive it verbatim as `--name <slug>` with
	// no repo component (docs/remote-hooks.md), and external provisioners tag and
	// reap real VMs/containers by it. Two repos handing scripts the same name
	// would clobber one sandbox and let either delete reap the other's. So the
	// hook-name namespace is global for as long as the name scripts see is
	// title-derived, and this key must match what they actually receive.
	//
	// Note this map is IN-FLIGHT only — populated at reserve, dropped in release,
	// never rebuilt from disk — so it guards concurrent creates. The settled case
	// is covered by the live/disk slug scans in validateTitleAvailableLocked.
	reservedRemoteNames map[string]struct{}
	// reservedTaskRuns counts a task's session creates that have been admitted
	// against its max_concurrent_runs cap but have not yet registered an instance
	// in m.instances, keyed by task id (#1892).
	//
	// Like reservedRemoteNames it is IN-FLIGHT only — populated at admit, dropped
	// in release, never rebuilt from disk. It has to exist because a create holds
	// the manager lock only to reserve, then runs for as long as the agent takes to
	// come up before its instance appears in m.instances; without the reservation a
	// burst could count zero in-flight sessions N times over and admit them all.
	// The settled case needs no reservation: a registered instance is counted
	// straight off m.instances by admitTaskRunLocked, which is why a daemon restart
	// cannot lose the count.
	reservedTaskRuns map[string]int
	// ghostTaskRuns counts a task's in-flight runs that exist ON DISK but could not
	// be materialized into an Instance, keyed the same way (#1892). Rebuilt from
	// disk on every refresh — the exact opposite of reservedTaskRuns above, and for
	// the opposite reason: these are runs the in-memory map cannot see, so they must
	// come from the projection, not from bookkeeping.
	//
	// It exists because m.instances is not the universe. refreshDaemonInstances
	// skips a row it cannot load, and everything that walks the map — including the
	// cap's count — then behaves as if that session does not exist. Its agent may
	// still be running, so the cap must keep counting it or a failed LOAD becomes a
	// licence to exceed max_concurrent_runs after every restart.
	ghostTaskRuns                          map[string]int
	repoStartLocks, worktreeAdmissionLocks map[string]*sync.Mutex
	// repoRowLocks is the innermost leaf lock of the row-write order (#6210); see
	// rowWriteLockForRepo. Zero value is ready: entries are created lazily.
	repoRowLocks sync.Map
	// aliveObservations counts POSITIVE liveness observations per session (keyed by
	// stableSessionKey, so a same-title successor never inherits its predecessor's).
	// Incremented only where the poll actually gets an answer OUT of a runtime; read
	// by the Lost-restore loop, which may only clear a session's failure history when
	// this has advanced past the spawn. Guarded by mu.
	aliveObservations map[string]uint64
	// targetLocks serializes DeliverPrompt per (repo, title) so concurrent
	// deliveries to the same shared target session create it once and deliver
	// the rest in arrival order instead of racing creation and dropping the
	// losers' prompts (#865). Lazily populated like repoStartLocks.
	targetLocks map[string]*sync.Mutex
	// deferredTaskLifecycle parks a task's declared on_complete verb (#2595) for a
	// session whose run finished while a TUI was attached, mapping the session's
	// daemon key to the stable id of the session that finished. The paused poll
	// path spends the completion edge without being able to act on it (tearing
	// down under a live attach is what the pause prevents), so the intent waits
	// here and the first unpaused tick drains it. Guarded by m.mu.
	deferredTaskLifecycle map[string]string
	// killsInFlight marks sessions (by daemon instance key) with an exclusive
	// lifecycle operation in progress (kill/archive/restore). The status poll's
	// finish-kill pass for tombstoned records (#1108) therefore never runs a
	// second concurrent teardown, duplicate operations are rejected, and project
	// deletion can see a restore claim before the row changes lifecycle state.
	killsInFlight map[string]struct{}
	// archiveCleanupClaims marks the killsInFlight entries an archive cleanup
	// command holds (#6316): lifecycle operations refuse with a message naming
	// it, while prune of that session is admitted under it. Guarded by m.mu and
	// never persisted.
	archiveCleanupClaims map[string]*archiveCleanupClaim
	// dispatchIdleSince times each OPEN dispatch's current idle streak, keyed
	// by dispatch id — the in-memory half of the "idle without done" notice
	// clock (#8235 PR 4). Deliberately in-memory: a restart re-arms the 20m
	// window (delaying the notice), while the mail log's notice event is the
	// once-ever dedupe. Guarded by m.mu; the poll sweep alone touches it.
	dispatchIdleSince map[string]time.Time
	// mailPumpBusy keeps the mail pump (mail_pump.go) to one pass at a time:
	// a nudge waits on a pane, so the pass runs off the status tick.
	mailPumpBusy atomic.Bool
	// mailPumpWoke remembers, per paused target, the newest task mail the
	// pump already spent a sandbox wake on, so a failing resume is not
	// retried every poll. In-memory by design; guarded by m.mu.
	mailPumpWoke map[string]string
	// mailPumpHeld is, per session with task mail waiting on a nudge, why
	// the nudge is held and since when — so the reason is logged once and
	// named in the needs-you text (#8821). In-memory; guarded by m.mu.
	mailPumpHeld map[string]*taskMailHold
	// agentMailWake is, per recipient session key, wake-on-mail's timing
	// state (#8235, mail_wake.go): the last agent-mail nudge, the last urgent
	// bypass of the limit, and when a due nudge its composer held may next be
	// tried. In-memory, so a restart allows one more; guarded by m.mu.
	agentMailWake map[string]agentMailWakeState
	// savePhase names the step the final save is in and when it and the save
	// began (manager_storage.go), for the line logged if the save is abandoned
	// at its deadline or runs long (#6976, #8861).
	savePhase atomic.Pointer[savePhaseMark]
	// mailFlagDisplaced records, by stable session id, that an af ask
	// question replaced a LIVE task-mail needs-you request — the only case
	// settleAskAttention may hand that request back. A request the user had
	// already dismissed is never in it, so answering a later question cannot
	// revive it. In-memory: after a restart a displaced flag is not handed
	// back (it errs toward never resurrecting a dismissal). Guarded by m.mu.
	mailFlagDisplaced map[string]bool

	// killRetries paces finishUserKill's retry of a retained tombstone, keyed by
	// daemon instance key. Without it the poll retried every second forever
	// (#2737). In memory on purpose: a restart re-attempts a retired record once,
	// which is right when an operator may have fixed the cause in between.
	killRetries map[string]*session.CleanupRetry
	// hostWakes paces the resume_cmd runs for hook hosts af did not pause itself
	// (#8339), keyed by stableSessionKey. Guarded by mu.
	hostWakes map[string]*hostWakeState
	// ghostCleanupStalls is the process-epoch fence for a descriptor cleanup that
	// outlived its caller deadline. The persisted record re-arms the exact identity
	// after restart; this map prevents a second worker in the same daemon process.
	// Values are stable IDs so title reuse cannot inherit an old fence.
	ghostCleanupStalls map[string]string
	// backgroundMutationWG owns detached writers spawned by otherwise-synchronous
	// control/poll paths: conversation capture, task on-complete teardown, and
	// late ghost cleanup. backgroundMutationMu makes launch-vs-shutdown admission
	// atomic, so the terminal checkpoint can close the gate and join every writer
	// without racing a WaitGroup.Add. It counts, so a join that times out can
	// say how many writers it was still waiting for (#8861).
	backgroundMutationMu       sync.Mutex
	backgroundMutationWG       countedWaitGroup
	backgroundMutationStop     chan struct{}
	backgroundMutationsStopped bool
	// restoresInFlight identifies the subset of killsInFlight entries admitted
	// by a manual restore. DeleteProject treats these as early blockers because
	// an archived row has not necessarily changed lifecycle state yet. Keeping
	// the subset explicit preserves the existing partial-failure behavior for
	// ordinary kill/archive operations already in progress.
	restoresInFlight map[string]struct{}
	// lostRestoreStates tracks per-session retry state for the Lost-session
	// restore loop (#1108 PR 2). Keyed
	// by stableSessionKey (the stable instance ID), NOT by daemon instance key:
	// an episode describes one runtime's failures, so a later session that merely
	// reuses the title must not inherit them (#2868).
	lostRestoreStates map[string]*lostRestoreState
	// lostRestoreConfirmations is the confirmed-restore flap history: the
	// timestamps of CONFIRMED automatic lost-session restores for each session,
	// keyed by stableSessionKey for the same reason as lostRestoreStates
	// (#2868). It is a separate map rather than a field of lostRestoreState on
	// purpose: the retry episode is retired at confirmation, while this is the
	// memory that must survive that retirement so the confirmed-restore-then-
	// died cycle can be bounded (#5238). Guarded by m.mu.
	lostRestoreConfirmations map[string][]time.Time
	// limitResumeStates tracks per-session retry state for the usage-limit
	// auto-resume scheduler (#1146 PR3) — the opt-in sibling of lostRestoreStates,
	// and keyed the same way for the same reason: by stableSessionKey (the stable
	// instance ID), so a session that merely reuses a title cannot inherit the
	// backoff gate a discarded predecessor armed (#2876). Guarded by m.mu.
	limitResumeStates map[string]*limitResumeState
	// handoffRetryDue throttles recovery of rendered takeover missions
	// that survived a daemon restart before delivery was confirmed. Keyed by
	// stable instance identity so a same-title successor cannot inherit an old
	// retry delay. Guarded by m.mu.
	handoffRetryDue map[string]time.Time
	// settleOwed holds sessions whose SETTLEMENT write failed — the write that
	// records the outcome of an irreversible step (a delivered handoff mission, a
	// recovery that rebuilt a branch). Keyed like handoffRetryDue by stable
	// instance identity. It exists because nothing else repairs those writes: the
	// status poll's change detection does not look at what they carry, so a lost
	// one survives to the next daemon (#2781, #2883). flushOwedSettlements drains
	// it on the poll. Guarded by m.mu.
	settleOwed map[string]settleOwedEntry
	// dischargeOwed holds stand-down discharges whose durable marker-CLEAR did not
	// land, so the poll can re-run them (#4738). Keyed by stable instance identity
	// like settleOwed, but in its OWN map: a generic settlement's
	// recordSettlementWrite must NOT touch this obligation. The whole-row writes
	// that retire a settleOwed entry (a status/churn checkpoint, a handoff, a
	// recovery) re-write the restored marker along with the row, so retiring a
	// discharge retry on one would lose the clear while disk still carries the
	// marker and re-arm a teardown the stand-down decided against. The retry is
	// re-run as a discharge on the poll rather than persisted as a stale snapshot,
	// and carries the discharged marker so it only clears THAT marker. Guarded by
	// m.mu; drained by FlushOwedSettlements alongside settleOwed.
	dischargeOwed map[string]dischargeRetryEntry
	// remoteLossStates debounces the remote Lost transition (#1794), keyed by
	// stableSessionKey — the stable instance ID, which is what every writer and
	// every clearRemoteLoss call site actually passes. This said "daemon instance
	// key" until #2868, and being wrong here is not cosmetic: it is the comment a
	// reader consults when deciding how to key the NEXT per-session map, and
	// lostRestoreStates is what came of consulting it.
	//
	// A remote probe failure is transport-shaped — one blip fails identically to a
	// dead sandbox — so the poll accumulates consecutive failures here and only
	// settles Lost once they are durable. Guarded by m.mu; entries are dropped the
	// moment a probe succeeds.
	remoteLossStates map[string]*remoteLossState
	// resumingAnnounced is the edge memory for the sweep's resuming-state
	// publish (#5571 W11): the sweep skips transitioning rows entirely, so a
	// row mid-resume is otherwise silent for minutes — but publishing every
	// tick would spam the events plane. One publish per transition edge, keyed
	// by daemon instance key; ensureRemoteAwake clears it when the transition
	// completes so a later pause/resume cycle re-announces. Rows removed by a
	// kill leave only the dead flag — the sweep never iterates them, so the
	// edge can never land over a tombstone. Guarded by m.mu.
	resumingAnnounced map[string]bool
	// instanceOpLocks serializes the mutually-exclusive per-session
	// operations — kill teardown and Lost-recovery — by daemon instance key.
	// killsInFlight alone is a point-in-time signal; this lock is what makes
	// a KillSession arriving mid-Recover WAIT for the recover attempt and
	// then tear the restored session down, instead of interleaving a teardown
	// with a re-spawn. The recover side only TryLocks (the poll goroutine
	// must never stall behind a slow teardown). Lazily populated like
	// repoStartLocks; entries are never removed (a few bytes per session ever
	// touched).
	instanceOpLocks map[string]*sync.Mutex
	// pendingConversationCaptures counts provider conversation discoveries that
	// have started for an exact in-memory instance but have not finished polling.
	// The commit phase takes instanceOpLocks, but polling deliberately does not;
	// a root reap consults this map so it cannot delete the record an eventual
	// capture result is bound to before that result reaches the commit lock.
	// Guarded by m.mu and keyed by pointer so a same-title successor never
	// inherits its predecessor's pending work.
	pendingConversationCaptures map[*session.Instance]int
	// armedConversationCaptures marks the one capture loop admitted for an
	// instance's CURRENT runtime generation (#6769). An arm for the same token
	// already exists, so admission is refused; an arm for a different token —
	// a handoff or swap that replaced the runtime — displaces the marker, and
	// the displaced goroutine exits on its next qualifier check instead of
	// holding the slot while the new conversation goes unrecorded. Only the
	// goroutine owning the recorded token clears the entry. Guarded by m.mu.
	armedConversationCaptures map[*session.Instance]session.AgentRuntimeToken

	// pausedPolls records sessions whose daemon capture-pane liveness poll is
	// paused while a TUI is attached full-screen to them (#1160), keyed by stable
	// session ID when the client has one and by daemon instance key only for
	// legacy ID-less callers. Guarded by pausedMu, a DEDICATED mutex (NOT m.mu):
	// refreshInstanceStatus deliberately snapshots under m.mu
	// and then runs each slow tmux probe with m.mu RELEASED so a hung probe
	// can't block unrelated RPCs — the pause check runs inside that lock-free
	// window, so reusing m.mu would reintroduce exactly the contention the
	// release avoids. Each entry is lease-bounded (statusPollLease): a crashed
	// TUI that never sends Resume auto-resumes within one lease, so the pause
	// can never permanently blind the daemon.
	// Keyed leaseKey -> HOLDER -> expiry (#3027). The inner map is what makes a
	// release safe: two clients attached to one session are both admitted (unlike
	// killsInFlight, where a second acquirer is refused), so a single expiry per
	// session meant the first release revoked the other's claim and left it
	// believing it held a pause that was no longer in effect. A holder's renewal
	// overwrites its own entry, which is why this is keyed rather than counted —
	// the attached TUI heartbeats once a second and a count would never fall to
	// zero. "" is the legacy shared holder for clients that send none.
	pausedMu    sync.Mutex
	pausedPolls map[string]map[string]time.Time
	// taskRunProbeDue schedules the backstop observation for a PAUSED session whose
	// task run is still in flight (#1892). Guarded by pausedMu (the same lock as
	// pausedPolls) but keyed by stableSessionKey — the stable instance ID — rather
	// than the legacy daemon-instance-key lease fallback. An attach suppresses the
	// liveness probe, and the cap's slot is released
	// by observing the agent go idle — so without a bounded backstop a user watching
	// their own task run silently stalls the task. Entries live only while the
	// session is paused: ResumeStatusPoll drops one on a clean detach (matching the
	// writer's key), and sweepPausedPollState reclaims any whose lease lapsed or
	// whose session was torn down, so the map tracks pausedPolls and never grows
	// unbounded over the daemon's lifetime (#2015).
	taskRunProbeDue map[string]time.Time

	// taskRunTurnWatches holds each in-flight task run's pane-chrome watcher —
	// the stateful detector that folds consecutive captures into "the agent's
	// own in-turn row is ticking" evidence (#5219). Keyed by stableSessionKey,
	// created lazily by the poll while a run is active, rebuilt when the
	// resolved agent changes mid-run, and reclaimed by sweepTaskRunTurnWatches
	// once the run ends or the row is gone. Guarded by pausedMu.
	taskRunTurnWatches map[string]*taskRunTurnWatchEntry

	// unverifiedSendWatches holds the poll-fed chrome watchers re-verifying
	// task sends recorded unproven — sent-unverified or sent-unconfirmed
	// (#6590, #6819): a turn the agent began after the send promotes the
	// recorded verdict to sent. Keyed by stableSessionKey then task ID.
	// Guarded by pausedMu.
	unverifiedSendWatches map[string]map[string]*unverifiedSendWatch
	// pendingSwapNoticeWatches holds the poll-fed chrome watchers
	// re-verifying ambiguous account-swap notice verdicts — one per committed
	// swap, keyed by stableSessionKey like unverifiedSendWatches (#6767).
	pendingSwapNoticeWatches map[string]*pendingSwapNoticeWatch
	// unreachableSends holds each session's unproven send whose host did not
	// answer right after it (#8417), awaiting the reconnect that settles it.
	// Keyed by stableSessionKey, created lazily; guarded by pausedMu.
	unreachableSends map[string]*unreachableSend
	// stagedDraftWatches holds the poll-fed staged-draft watches (#7545): one
	// per session whose last send still reads sent-unverified and whose bound
	// composer evidence is being re-checked while the agent sits Ready.
	// Keyed by stableSessionKey; guarded by pausedMu.
	stagedDraftWatches map[string]*stagedDraftWatch
	// dialogHolds is what one poll owes the next about a session whose trust
	// gate holds a launch dialog (#7635): a hold to flag, or marks to take
	// down. What is durable — the request's Origin marker and the flagged
	// pane's key — lives on the session, not here. Keyed by stableSessionKey;
	// guarded by dialogHoldMu, a leaf.
	dialogHoldMu sync.Mutex
	dialogHolds  map[string]*dialogHoldEntry
	// rateIndexer is the bounded rollout-store reader the account-limit proof
	// reconcile refreshes per walled account (#6776 1d). Its per-file memo is
	// the reason an every-45s cadence is cheap: an unchanged file costs zero
	// bytes on the next pass. Built lazily by usageIndexer; guarded by
	// rateIndexerMu now that the shadow-engine ticker is a second caller
	// (both still serialize — the memoization is what they share).
	rateIndexerMu sync.Mutex
	rateIndexer   *rateindex.Indexer
	// handoffEngine is the shadow decision engine (#6776 slice 4): built
	// lazily by accountHandoffEngine and touched only from its own ticker
	// goroutine — no lock.
	handoffEngine *handoffengine.Engine
	// handoffObserved carries the status poll's last capture verdict per
	// session — the ONLY pane knowledge the engine sees, so fact assembly
	// adds zero pane reads. Keyed by stableSessionKey; guarded by m.mu.
	handoffObserved map[string]handoffObservation
	// handoffReportCh feeds the report_to delivery worker (R15): buffered so
	// the decision ticker never blocks — a full queue drops with a warn.
	handoffReportCh chan handoffReportJob
	// handoffActive is the poll hook's and tick's cheap gate (#6817 round-2
	// review): while no resolved config has engaged shadow — recomputed by
	// accountHandoffDiscover at daemon start and on every config apply,
	// never on a timer — a probe's noteHandoffObservation and an engine
	// tick both do literally nothing. Read from every poll goroutine.
	handoffActive atomic.Bool
	// handoffDiscoverMu serialises accountHandoffDiscover (#6817 final
	// review): compute and store run under the same hold, so a discovery
	// that began before a newer config apply cannot win the store with a
	// stale answer — whoever computes under the lock sees the newest config.
	handoffDiscoverMu sync.Mutex
	// handoffMoveMu is the one-move-at-a-time rail (design R14). The tick
	// takes it with TryLock and holds it for the WHOLE move — swap,
	// verification, recovery — so a busy mover skips the next tick instead of
	// queueing behind a minutes-long move. TryLock only, from inside the tick:
	// code the tick reaches already runs under its hold and must never Lock
	// it (sync.Mutex is not re-entrant, so that deadlocks the tick), and no
	// other caller may Lock it either.
	handoffMoveMu sync.Mutex
	// sendReverifyRearmOnce runs the boot re-arm once on the first sweep: the
	// watches are memory-only while their verdict rows are durable (#6590).
	sendReverifyRearmOnce sync.Once

	// events is the WS events-plane fan-out (#1592 Phase 2 PR5): every session/
	// task mutation the daemon owns publishes here, and GET /v1/events streams it
	// to clients. On the Manager (not a controlServer) because both transports
	// mutate through this one Manager, so a single hub captures every change.
	// Immutable after construction; the hub is internally synchronized.
	events *eventsHub
	// webNotify announces new requests to devices that opted in (#8796).
	webNotify *webNotifier

	// vscode owns the daemon-spawned VS Code editors behind TabKindVSCode tabs, one
	// code-server per session (vscode_server.go): kill/archive/close-tab stop it and
	// the webtab proxy resolves a vscode tab's target through it. Immutable after
	// construction; its own mutex keeps spawning (seconds) off m.mu.
	vscode *vscodeSupervisor
	// relayTransports caches one workspace-loopback transport per off-box session
	// (W5.3); see relayTransport.
	relayTransports sync.Map
	// routeServices runs the proposal routes.
	routeServices
	// configAgents owns the bare tmux sessions spawned for config agents. They
	// have no Instance and so appear in no roster; this is the only thing that
	// knows they exist, which is why its Stop() is wired into daemon teardown.
	configAgents *configAgentSupervisor
	// accountLogins owns the bare tmux sessions spawned for `af accounts login`
	// (#3384) — the same shape and the same ownership argument as configAgents: a
	// login pane has no Instance, so nothing else in this process knows it exists,
	// and a daemon that exits without reaping one leaves an orphan no future
	// daemon can find. Its Stop() is wired into daemon teardown beside
	// configAgents.Stop(). Immutable after construction; it carries its own mutex.
	accountLogins *accountlogin.Supervisor
	// configAssistants owns the single web config-assistant stream (#2467): the
	// spawn-or-reuse singleton, its bare-session broker, and the last-detach grace
	// reaper. Its stop() is wired into daemon teardown alongside configAgents.Stop().
	configAssistants *configAssistantHub

	// warnLog is where THIS Manager's warnings go (#3787 part 2). Nil in
	// production, which means the process-global log.WarningLog — see warn().
	//
	// It exists because "this Manager warned X" was not a checkable claim. Every
	// warning went to a process-global logger, so a test asserting it read a sink
	// that every OTHER Manager in the test binary — and every goroutine they had
	// left running — wrote into too. Part 1 stopped that racing the reader; it
	// could not stop a foreign Manager's warning from LANDING in the buffer and
	// satisfying the assertion. A test that pins one to a Manager of its own is
	// asserting about that Manager.
	//
	// Set once at construction and never mutated, so it is read lock-free from
	// any goroutine — including the ones a Manager leaves running past the test
	// that made it, which is the case that started #3787.
	warnLog *stdlog.Logger

	// diskPressure is the poll loop's disk-pressure watch state (#6979): which
	// filesystems (by device) are currently under the warn watermark, so the
	// WARNING logs once on the crossing and INFO once on recovery instead of
	// once per poll tick. Touched only by the poll goroutine — no lock.
	diskPressure diskPressureWatch

	// infoLog and errorLog are the same seam at the other two levels (#3797).
	// They are here because the contamination never had anything to do with the
	// LEVEL: `contains(logs, "giving up")` reads a process-global sink whether
	// the message was a warning, an info line or an error, and the strings these
	// tests match on are emitted from more than one owner — "giving up" from both
	// (*Manager).lostRestoreFailed and (*taskWatcher).run, "restored after" from
	// both (*Manager).restoreLostSession and a package-level helper.
	//
	// Same lifetime rule as warnLog: set at construction, never mutated, read
	// lock-free.
	infoLog  *stdlog.Logger
	errorLog *stdlog.Logger
}

// RestoreInstances loads every repo's persisted instances into a standalone
// manager and marks it ready. RunDaemon uses restoreInstances directly and opens
// readiness only after its startup orphan sweep (#2632).
func (m *Manager) RestoreInstances() error {
	if err := m.restoreInstances(); err != nil {
		return err
	}
	m.finishInstanceRestore()
	return nil
}

// restoreInstances loads persisted state without opening the readiness barrier.
// RunDaemon binds its control socket first (#829), performs this load, then keeps
// state RPCs gated until the startup orphan sweep is complete (#2632).
func (m *Manager) restoreInstances() error {
	instances, ghosts, skipped, _, unloaded, err := refreshDaemonInstances(nil)
	if err != nil {
		return err
	}
	owed := persistLoadRuntimeReplacements(instances)
	m.attachCredentialsToAll(instances)
	// A post-worktree hook started by the PREVIOUS daemon generation may still be
	// running over an intact tree — #3658 keeps it alive on purpose, so a restart
	// or an auto-upgrade does not kill an operator's build mid-pnpm. Adopt it
	// here, before the instances are published, so the restored session reports
	// hooks in flight through completion of the remaining list. The session
	// adopter excludes terminal/tombstoned and external worktrees, and retires
	// terminal journals before any resume can be scheduled.
	//
	// Restore only, not the refresh poll: the poll runs on a timer and would turn
	// this into a manager round trip per tick, while a survivor by definition
	// belongs to the generation this one replaced.
	session.AdoptRunningHookRuns(daemonInstances(instances))
	// #7880 rollback fence: re-derive TaskTargetSession from task-side evidence
	// before the rows are published and before armOwedTaskLifecyclesLocked may
	// drain anything. A binary rolled back to the release before the additive
	// field existed decodes it as false and erases it on its next durable write;
	// this restores the sticky fact so the on_complete lifecycle keeps the target
	// in place — the same load-time re-derivation the other rollback fences
	// perform.
	m.restoreTaskTargetSessionFence(instances)
	m.mu.Lock()
	m.instances = instances
	m.treeUnloaded = unloaded
	m.noteTreeRowsLocked()
	m.ghostTaskRuns = ghosts
	// Seed the startup-time skip set so the startup orphan sweep can defer the
	// destructive docker pass for repos whose instances.json was
	// corrupted/unreadable, or parsed but whose rows failed to load (their live
	// containers are absent from the protected-slug set). The Snapshot RPC
	// carries the corrupted/unreadable drops but withholds a fresh startup
	// rows-failure (seedStartupRowsFailedRepos) so list/get/whoami serve the
	// loadable rows plus a log warning, not a refusal with no working title. A
	// restart recomputes the set from scratch (#603; #4998 follow-up).
	m.skippedRepos = skipped
	m.seedStartupRowsFailedRepos(skipped)
	m.registerLoadRuntimeSettlementsLocked(owed)
	// Re-park every on_complete obligation the previous generation left durable
	// on its rows (#4162): the completion edge cannot re-fire, so without this a
	// marked session would sit forever with nothing scheduled to reap it.
	m.armOwedTaskLifecyclesLocked()
	m.mu.Unlock()
	return nil
}

func (m *Manager) finishInstanceRestore() {
	m.readyOnce.Do(func() {
		// Every restored row the operator didn't place taints its machine before
		// the daemon is ready, and before any push credential is answered (#5571
		// W7.8).
		m.recordRestoredPlacements()
		close(m.ready)
	})
	// Publish the lifecycle phase only after the Manager readiness barrier is
	// open. A Ping that says upgrade_probation must never race a Snapshot that
	// still says the restore is in progress. Transaction-tagged mutations remain
	// blocked independently of phase, so this ordering opens no write gap.
	if m.lifecycle != nil {
		m.lifecycle.markRestoreComplete()
	}
}

// Ready reports whether the initial instance restore has completed.
func (m *Manager) Ready() bool {
	select {
	case <-m.ready:
		return true
	default:
		return false
	}
}

// Snapshot returns the authoritative InstanceData for every session the manager
// owns, scoped to repoID (all repos when repoID is empty). It is the read side
// of the single-writer model (#960 PR 3): the manager's settled instance map plus
// its daemon-owned pending-create map ARE the source of truth, so clients mirror
// this projection instead of re-reading instances.json or inventing optimistic
// rows. It copies the instance pointers/pending values under m.mu,
// then serializes each Instance via ToInstanceData (which takes its own lock)
// OUTSIDE m.mu so a slow serialize never blocks a concurrent mutation. Results
// are ordered by (repo, title) key for a stable diff, so the TUI reconcile does
// not repaint on map-iteration jitter. Each operation lock is probed without
// waiting after its row is serialized; a free lock is released immediately.
//
// This is the instance-only view; the Snapshot RPC handler reads it together
// with the skip set via SnapshotWithSkipped (see snapshot.go), which captures
// both under one acquisition of m.mu so a polling refresh cannot leave the
// response carrying the old instance list with a cleared skip set.
func (m *Manager) Snapshot(repoID string) []session.InstanceData {
	instances, _ := m.SnapshotWithSkipped(repoID)
	return instances
}
