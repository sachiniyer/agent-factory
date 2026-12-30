// Package doctor implements `af doctor` (#1044, #1104): a read-only sweep
// that detects the leak classes behind the 2026-07-03 outage — orphaned
// session descendants burning CPU forever, runaway children of live
// sessions, af_ tmux sessions with no backing record, stale temp
// agent-factory homes, and unhealthy daemons — and, with --fix, applies only
// the remediations whose ancestry is verified.
//
// It also validates the remote-hook backend (#1039) for the repository
// containing the current working directory: config completeness, hook-script
// presence, and executability. The provision-and-expose contract has no
// read-only connectivity verb, so doctor does not run either mutating hook.
// When no remote backend is configured — the common case — the remote checks
// record a single informational "n/a" line and add no findings, so local-only
// users see no new noise.
//
// The safety stance is asymmetric by design: detection is generous,
// remediation is conservative. A process is only ever killed when its
// AF_SESSION env marker proves it was spawned inside an af tmux session that
// no longer exists, and every signal re-verifies the (pid, starttime)
// identity. Anything ambiguous — a process that merely looks orphaned, a
// session that might belong to another agent-factory home — is reported,
// never touched.
//
// The same asymmetry governs removing an abandoned temp home, and it is worth
// stating explicitly because getting it wrong deletes someone's work. `--fix`
// removes one only on a POSITIVE proof: the home's daemon.lock exists on a
// filesystem whose flock we trust and doctor could TAKE it, which the kernel
// guarantees means no live daemon owns the home (#1989) — plus no live tmux
// session names it. Every other outcome, including "no lock file at all" and
// "this filesystem's flock cannot be trusted", is UNKNOWN: reported, never
// removed. Doctor never infers "unused" from having failed to find a user;
// under-cleaning is cosmetic, over-cleaning is not.
package doctor

import (
	"fmt"
	"time"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/session/tmux"
	"github.com/sachiniyer/agent-factory/task"
)

// Finding is one visible diagnostic observation.
type Finding struct {
	// Check is the detector that produced this finding (stable slug).
	Check string
	// Detail is the human-readable description.
	Detail string
	// Actionable means doctor established a specific unhealthy condition that
	// must be corrected before the run is healthy. It is deliberately
	// independent of FixAction: some proven conditions require an exact manual
	// command, while UNKNOWN observations remain advisory even though they carry
	// inspection guidance.
	Actionable bool
	// FixAction describes what --fix will do; empty means report-only.
	FixAction string
	fix       func() error
	// Fixed / FixErr record the outcome when a fix was attempted.
	Fixed  bool
	FixErr error
	// Section, Severity, and Remediation drive the grouped doctor renderer.
	// Empty values are filled from the Check slug so existing detectors stay
	// compact while new checks can be explicit.
	Section     string
	Severity    CheckStatus
	Remediation string
}

// CheckStatus is the user-facing status for one doctor row.
type CheckStatus string

const (
	StatusPass  CheckStatus = "PASS"
	StatusInfo  CheckStatus = "INFO"
	StatusWarn  CheckStatus = "WARN"
	StatusFail  CheckStatus = "FAIL"
	StatusFixed CheckStatus = "FIXED"
)

// HeaderItem is one key-value fact printed before grouped checks.
type HeaderItem struct {
	Label string
	Value string
}

// CheckResult is one grouped doctor row that is not backed by a Finding.
type CheckResult struct {
	Section     string
	Name        string
	Status      CheckStatus
	Detail      string
	Remediation string
	Problem     bool
}

// Report is the result of a doctor run.
type Report struct {
	// Header holds the key environment facts printed before the sections.
	Header []HeaderItem
	// Checks holds sectioned PASS/INFO/WARN/FAIL rows that are not Finding-backed.
	Checks []CheckResult
	// OK holds informational healthy lines, grouped by section.
	OK []string
	// Findings holds detected problems in detection order.
	Findings []Finding
	// Incomplete names the checks that did NOT finish looking, in the order
	// they gave up.
	//
	// It exists because the alternative is the failure mode #3466 was filed
	// for: a sweep that stopped early prints a SMALLER problem count than a
	// sweep that finished, and nothing in the output distinguishes the two. A
	// reader — including one who is looking straight at it — reads the shorter
	// list as the healthier machine. Whatever is in here must reach the
	// summary line, because that is the part people actually read.
	//
	// Deliberately NOT part of UnresolvedCount: "I did not finish looking" is
	// an unknown, not a proven unhealthy condition, and this package keeps
	// those axes apart everywhere else (see the Finding.Actionable contract).
	// The command exits 1 for either unresolved issues or incomplete checks.
	// Scripts distinguish those cases through summary.unresolved and
	// summary.incomplete in --json.
	Incomplete []string
}

// markIncomplete records that a check stopped before it had seen everything.
// Naming the check is the point: "something was skipped" is not usable, and
// the summary prints these names.
func (r *Report) markIncomplete(check string) {
	for _, existing := range r.Incomplete {
		if existing == check {
			return
		}
	}
	r.Incomplete = append(r.Incomplete, check)
}

// addActionableFinding records a condition doctor established is unhealthy.
// Keeping the classification in the call name makes detector authors choose it
// separately from automated fix support.
func (r *Report) addActionableFinding(f Finding) {
	f.Actionable = true
	r.Findings = append(r.Findings, f)
}

// addAdvisoryFinding records a visible observation that does not establish an
// unhealthy run. Typical examples are UNKNOWN ownership/liveness and behavior
// that may be intentional. Advisories never drive a health probe or exit code.
func (r *Report) addAdvisoryFinding(f Finding) {
	f.Actionable = false
	r.Findings = append(r.Findings, f)
}

// hasActionableFindingByCheck reports whether the run already recorded an
// actionable finding whose Check slug matches any of checks. Detectors that
// share an underlying probe use it to avoid double-counting one failure: a
// later detector skips its own finding when an earlier one already reported
// the same root cause (#6995 review).
func (r *Report) hasActionableFindingByCheck(checks ...string) bool {
	if len(checks) == 0 {
		return false
	}
	for _, f := range r.Findings {
		if !f.Actionable || f.Fixed {
			continue
		}
		for _, c := range checks {
			if f.Check == c {
				return true
			}
		}
	}
	return false
}

// UnresolvedCount returns how many underlying issues remain un-remediated
// (whether automated or manual). Advisory observations are intentionally
// excluded: the count is the health-probe boundary and may only include
// conditions doctor established are unhealthy. It is the number the summary
// leads with and the exit code keys on, so it counts TRUE underlying actionable
// issues — a collapsed "… and N more" summary finding stands for N issues, not
// one — and therefore equals the sum of the actionable per-check counts, not the
// smaller number of collapsed rows (#1979).
func (r *Report) UnresolvedCount() int {
	n := 0
	for _, c := range r.Checks {
		if c.Problem && c.Status != StatusPass && c.Status != StatusFixed {
			n++
		}
	}
	return n + countUnresolvedFindings(r.Findings)
}

// Options configures a doctor run. Zero values resolve to production
// defaults; tests override ConfigDir/TempDir/Exec to stay hermetic.
type Options struct {
	// Version is the af version stamped into the root command.
	Version string
	// Fix applies the safe remediations instead of only reporting.
	Fix bool
	// Setup runs the onboarding profile only: local prerequisites, writable
	// AF home/config/state/log storage, daemon health, and remote-hook setup.
	// It intentionally skips the full process/tmux/temp-home leak sweep.
	Setup bool
	// ConfigDir is the active agent-factory home; defaults to
	// config.GetConfigDir().
	ConfigDir string
	// TempDir is the temp root scanned for stale AF homes; defaults to
	// os.TempDir().
	TempDir string
	// Exec runs tmux commands; defaults to cmd.MakeExecutor().
	Exec cmd.Executor
	// MinTempHomeAge is how old an unused temp home must be before it
	// counts as stale; defaults to 7 days (long enough that no plausible
	// test or debug run is still coming back for it).
	MinTempHomeAge time.Duration

	// MaxTempHomeCandidates bounds how many candidate directories one temp-home
	// sweep will inspect; defaults to defaultMaxTempHomeCandidates. A sweep that
	// hits the bound reports how far it got rather than returning a short list
	// as if it were the whole picture.
	//
	// Zero means "use the default". Tests set it low to exercise truncation
	// deterministically, and a caller may set it negative to disable the bound
	// and accept an unbounded sweep.
	MaxTempHomeCandidates int

	// remoteConfig resolves the remote-hook backend to validate and the repo
	// root it was loaded from; nil hooks mean no remote is configured and the
	// remote checks skip cleanly. Defaults to resolving the repo of the current
	// working directory (remoteConfigFor); tests inject a hermetic resolver.
	remoteConfig func() (*config.RemoteHooks, string, error)

	// checkHosts asks the daemon to probe the listed hosts; defaults to
	// daemon.CheckHost. Tests inject a fake: doctor's tests never dial a host.
	checkHosts func(daemon.CheckHostRequest) (daemon.CheckHostResponse, error)

	// inRepoUnknownLeaves lists the unknown [docker]/[ssh] leaves in the
	// current repo's in-repo config (#4599). Defaults to loading the repo of
	// the current working directory; tests inject a hermetic list.
	inRepoUnknownLeaves func() []config.InRepoUnknownLeaf

	// removedRootAgentKeyFiles lists the config files still holding removed
	// root-agent keys (#8247). Defaults to config.RemovedRootAgentKeyFiles,
	// which sweeps the af home; tests inject a hermetic list.
	removedRootAgentKeyFiles func() ([]string, error)

	// The skew checks' injection points (#1044). Every one of them reaches for
	// real daemon/system state, so each is a func field the tests replace with
	// a fake: doctor's own tests must never depend on — let alone disturb — the
	// daemon or the installs on the machine running them.
	//
	// daemonHealth resolves daemon liveness and the version it reports;
	// defaults to daemon.Health.
	daemonHealth func() daemon.HealthStatus
	// autostartUnit reads the installed autostart unit; defaults to
	// daemon.InspectAutostart.
	autostartUnit func() daemon.AutostartUnitInfo
	// autostartSupervision probes the service manager; defaults to
	// daemon.AutostartSupervision.
	autostartSupervision func() daemon.SupervisionInfo
	// autostartServesHome reports whether the installed autostart unit's daemon
	// would serve the home under inspection; defaults to
	// daemon.AutostartUnitServesHome (#1919).
	autostartServesHome func(configDir string) (serves bool, installed bool, err error)
	// selfBinary resolves the path of the binary running this command;
	// defaults to os.Executable.
	selfBinary func() (string, error)
	// binaryCandidates lists af install paths to compare; defaults to
	// defaultBinaryCandidates.
	binaryCandidates func() []string
	// binaryVersion reports the version of the af binary at a path; defaults
	// to execBinaryVersion.
	binaryVersion func(path string) (string, error)
	// tailscaleServeStatus returns `tailscale serve status --json` for the
	// tab-port row (#8947); defaults to execTailscaleServeStatus.
	tailscaleServeStatus func() ([]byte, error)

	// Escalation windows for --fix kills; default to 2s/2s.
	killGrace    time.Duration
	killTermWait time.Duration

	// minProcessLeakAge is the persistence window for orphan/escape findings.
	// Production uses processLeakMinAge; tests shorten it when their freshly
	// spawned fixtures represent already-durable leaks.
	minProcessLeakAge time.Duration

	// minLeakedDaemonAge is how long a daemon running from a temp-dir binary
	// must have been up before --fix offers to stop it. Production uses
	// leakedDaemonMinAge; tests shorten it, since a fixture spawned a
	// millisecond ago stands for a daemon that has been up for eleven days.
	minLeakedDaemonAge time.Duration

	// snapshot overrides the process-table scan; tests inject a snapshot
	// containing only their own spawned processes so a --fix run can never act
	// on anything outside the test.
	snapshot func() (map[int]proctree.Process, error)

	// sessionInventory returns the running daemon's GLOBAL session list — every
	// project on the box, not the cwd's repo — and defaults to
	// daemonSessionInventory. It is the preferred half of the owner set the
	// orphaned-pin check computes: a session whose pin exists may not be
	// checkpointed to disk yet, so an inventory that reads only disk would call
	// a live session's directory an orphan (#3560).
	sessionInventory func() ([]session.InstanceData, error)

	// taskInventory returns every task on the box, each carrying whether its
	// arming was actually observed (task.ArmingUnknown when it was not). Defaults
	// to daemonTaskInventory; see there for why there is deliberately no
	// run-level "a daemon answered" flag alongside it.
	taskInventory func() ([]task.Task, error)
}

// scanContext carries the shared, immutable inputs of one run.
type scanContext struct {
	opts Options
	// globalConfigMissing distinguishes the normal pre-first-write posture from
	// a config load failure. Most checks keep treating a missing file as
	// unconfigured; responding-daemon diagnostics alone compare against the
	// defaults a subsequent daemon start would materialize.
	globalConfigMissing bool
	// snap is the process-table snapshot, or nil when it could not be read.
	//
	// nil means BLIND, not healthy. Every check that consumes it must say so
	// out loud rather than skipping quietly: a doctor that finds no orphans
	// because it never looked reports the same clean bill as a machine that
	// genuinely has none, and the operator cannot tell which one they got.
	// checkProcessInspection turns that state into a FAIL row; see snapErr.
	snap map[int]proctree.Process
	// snapAt is the instant immediately before snap was collected. Process age
	// is measured against this fixed point so later shell-outs cannot age a
	// candidate across the leak threshold during one doctor run.
	snapAt time.Time
	// snapErr is why snap is nil. Held so the report can name the cause
	// instead of asserting health from an empty table (#1939).
	snapErr error
	// selfAncestors holds our own PID and every ancestor — never proposed
	// for a kill, no matter what markers they carry.
	selfAncestors map[int]bool
	// The run's ONE tmux session listing, memoized by tmuxSessions — a union
	// map from each live session name to every socket it was listed on, covering
	// the daemon's recorded socket PLUS every prior socket generation the
	// record names (#6339). A restart can move the daemon to a new socket
	// while its previous server and sessions stay alive on the old one, so a
	// name's absence is evidence of death only once EVERY socket the daemon
	// has recorded has been listed; one unlistable prior generation makes the
	// whole run blind.
	//
	// tmuxErr non-nil means BLIND, not "no sessions are live" — the same
	// distinction snap/snapErr carry for the process table, and for the same
	// reason: every consumer of this list treats a name's ABSENCE as evidence
	// that the session is dead, and two of them act on that evidence by killing
	// processes or removing a home (#2874). checkTmuxInspection turns the
	// failure into a FAIL row; the consumers then stay silent.
	//
	// Memoized rather than re-listed per check so one run cannot see two
	// different worlds — a check that disagrees with the row reporting the
	// listing is worse than either answer alone.
	tmuxLive    map[string][]string
	tmuxErr     error
	tmuxScanned bool
	// socketSessions memoizes the run's per-socket tmux listings: the union
	// build fills it for the recorded and prior sockets, the ambient listing
	// the rm -rf home guards union in is socket "", and the orphaned-process
	// kill arm adds the socket each marked process's own TMUX env names
	// (#6339). Sharing one memo means a process's corroboration reads the
	// same per-socket view the union did.
	socketSessions map[string]socketListing
	// paneCaptures memoizes the run's per-(session,socket) pane-tree captures:
	// every marked process on the same session shares one capture — a full
	// process-table read plus a bounded tmux round-trip — instead of paying it
	// per process (#6339). The error is held alongside the result for the same
	// reason socketListing holds its own.
	paneCaptures map[string]paneCapture
	// daemons memoizes the run's daemon scan (see daemonProcs); daemonsScanned
	// distinguishes "scanned, found none" from "not scanned yet".
	daemons        []daemonProc
	daemonsScanned bool
	// The run's ONE listing of the temp dir, memoized by tempHomeCandidates.
	// Both temp-dir checks read it (#3845), and a temp dir with thousands of
	// entries must be listed once — and must present ONE picture to both.
	tempSweep     tempHomeSweep
	tempSweepDone bool
	// The run's ONE index of live working directories, memoized by
	// liveWorkingDirs (#3845). Read per candidate directory, so it must not be
	// a process-table scan per candidate.
	cwds        map[int]string
	cwdsScanned bool
	// The FIX pass's rechecks, taken once for the pass rather than once per
	// removal (#3845). See fixTimeTmuxHomes for why once-per-pass keeps what the
	// recheck is for while 626 removals × 16 tmux shell-outs does not.
	fixTmuxHomes   map[string]bool
	fixTmuxErr     error
	fixTmuxScanned bool
	fixCwds        map[int]string
	fixCwdsScanned bool
	// The test-residue check's reading of what holds a harness directory open
	// or names it (#4170): once for detection, once for the fix pass, for the
	// reasons liveWorkingDirs and fixTimeTmuxHomes give.
	residueRefs        residueRefs
	residueRefsScanned bool
	fixResidueRefs     residueRefs
	fixResidueErr      error
	fixResidueScanned  bool
	// autostart scope memo (see autostartScope): whether the installed unit is
	// this home's at all.
	autostartServes    bool
	autostartInstalled bool
	autostartScopeErr  error
	autostartScoped    bool
	// The daemon's recorded tmux server socket, memoized once per run so the
	// session listing, pane-tree capture, and home-marker reads all pin to
	// the server that actually hosts this home's sessions — not the one
	// doctor's own $TMUX/$TMUX_TMPDIR resolves. See recordedSocket.
	recordedServerState         tmux.ServerState
	recordedServerStateOK       bool
	recordedServerStateErr      error
	recordedServerStateResolved bool
	// The run's ONE repository-context probe, memoized by repoProbe so the
	// default profile's repo header, worktree-mode row, and agent-config row
	// share one observation of git rather than three that can disagree when
	// the probe is flaky. A first probe that fails while a later one succeeds
	// would otherwise leave the header saying "repo not inspectable" while
	// the agent checks PASS and the run exits 0 — the worktree check skipped
	// on a probe the agent checks never saw fail (#6995 review).
	repo       *config.RepoContext
	repoErr    error
	repoProbed bool
}

// applyDefaults resolves every zero-valued option to its production default.
// It must run to completion before the Options are copied into a scanContext:
// a default applied afterwards would land on this copy only and never reach
// the checks, silently disabling whatever it guards (see #1785).
func (o *Options) applyDefaults() error {
	if o.ConfigDir == "" {
		dir, err := config.GetConfigDir()
		if err != nil {
			return fmt.Errorf("resolving agent-factory home: %w", err)
		}
		o.ConfigDir = dir
	}
	if o.TempDir == "" {
		o.TempDir = tempDirDefault()
	}
	if o.Exec == nil {
		o.Exec = cmd.MakeExecutor()
	}
	if o.MinTempHomeAge == 0 {
		o.MinTempHomeAge = 7 * 24 * time.Hour
	}
	if o.MaxTempHomeCandidates == 0 {
		o.MaxTempHomeCandidates = defaultMaxTempHomeCandidates
	}
	if o.killGrace == 0 {
		o.killGrace = 2 * time.Second
	}
	if o.killTermWait == 0 {
		o.killTermWait = 2 * time.Second
	}
	if o.minProcessLeakAge == 0 {
		o.minProcessLeakAge = processLeakMinAge
	}
	if o.minLeakedDaemonAge == 0 {
		o.minLeakedDaemonAge = leakedDaemonMinAge
	}
	if o.snapshot == nil {
		o.snapshot = proctree.Snapshot
	}
	if o.sessionInventory == nil {
		o.sessionInventory = daemonSessionInventory
	}
	if o.taskInventory == nil {
		o.taskInventory = daemonTaskInventory
	}
	if o.daemonHealth == nil {
		o.daemonHealth = daemon.Health
	}
	if o.autostartUnit == nil {
		o.autostartUnit = daemon.InspectAutostart
	}
	if o.autostartSupervision == nil {
		o.autostartSupervision = daemon.AutostartSupervision
	}
	if o.autostartServesHome == nil {
		o.autostartServesHome = daemon.AutostartUnitServesHome
	}
	if o.selfBinary == nil {
		o.selfBinary = resolvedSelfBinary
	}
	if o.binaryCandidates == nil {
		o.binaryCandidates = defaultBinaryCandidates
	}
	if o.binaryVersion == nil {
		o.binaryVersion = execBinaryVersion
	}
	if o.tailscaleServeStatus == nil {
		o.tailscaleServeStatus = execTailscaleServeStatus
	}
	return nil
}

// newScanContext defaults the options and seals them into the run's context.
// Every caller must go through here: scanContext holds its own copy of the
// Options, so this is the one place where defaulting is guaranteed to happen
// before that copy is taken.
func newScanContext(opts Options) (*scanContext, error) {
	if err := opts.applyDefaults(); err != nil {
		return nil, err
	}
	return &scanContext{opts: opts, selfAncestors: map[int]bool{}}, nil
}

// Run executes all checks and (when opts.Fix) applies the safe remediations.
// Past the constructor, ctx.opts is the only source of truth for the run's
// options — reading or mutating the `opts` argument here would diverge from
// what the checks actually see (#1785).
func Run(opts Options) (*Report, error) {
	ctx, err := newScanContext(opts)
	if err != nil {
		return nil, err
	}

	report := &Report{}
	if ctx.opts.Setup {
		checkSetup(ctx, report)
		return report, nil
	}

	cfg := checkConfigAndStorage(ctx, report)
	checkInRepoUnknownLeaves(ctx, report)
	checkRemovedRootAgentKeys(ctx, report)
	checkEnvironment(ctx, report, cfg)

	// A failed snapshot is recorded, never discarded: checkProcessInspection
	// reports it as a failure to OBSERVE, and the process checks below stay
	// silent only because that row already spoke for them (#1939).
	snapAt := time.Now()
	if snap, err := ctx.opts.snapshot(); err == nil {
		ctx.snap = snap
		ctx.snapAt = snapAt
		for pid := range selfAndAncestors(snap) {
			ctx.selfAncestors[pid] = true
		}
	} else {
		ctx.snapErr = err
	}

	// Whether doctor can see the process table at all is reported FIRST, before
	// every check that reads ctx.snap — a failed snapshot is a FAIL row naming
	// the cause, never a silent omission read as health (#1939).
	checkProcessInspection(ctx, report)
	// One health probe feeds every daemon check: each call dials the control
	// socket, and three checks asking the same daemon the same question could
	// disagree if a restart landed between them.
	health := ctx.opts.daemonHealth()
	checkDaemonHealth(ctx, report, health, cfg)
	checkDaemonVersionSkew(ctx, report, health)
	checkDuplicateDaemons(ctx, report)
	checkHTTPSocket(ctx, report, health)
	checkAutostartPath(ctx, report)
	checkSplitBrainBinaries(ctx, report)
	checkStaleSockets(ctx, report, health)
	checkAutostartSupervision(ctx, report, health)
	// Before every check that reads the session list, so its silence is
	// explained before it is read rather than after.
	checkTmuxInspection(ctx, report)
	checkTmuxRecordCurrency(ctx, report)
	checkOrphanedProcesses(ctx, report)
	checkRunawayChildren(ctx, report)
	checkLeakedTmuxSessions(ctx, report)
	checkStaleTempHomes(ctx, report)
	checkForeignDaemons(ctx, report)
	// After checkForeignDaemons, which owns the daemon whose HOME is gone; these
	// two own the daemon whose BINARY is not an install, and the directory a
	// dead one left behind (#3845). Both read the temp-dir sweep the
	// stale-temp-home check has already taken, through the same memo.
	checkLeakedDaemonBinaries(ctx, report)
	checkStrandedPlaytestSandboxes(report)
	checkDeadSocketHomes(ctx, report)
	// Reads the same memoized sweep, but its ROOT listing rather than the
	// budgeted candidates: the directories af's own test harness leaves behind
	// sit directly under the temp dir by construction (#4170).
	checkTestResidue(ctx, report)
	checkTaskSchedules(ctx, report)
	checkMailboxes(ctx, report)
	checkRemoteSetup(ctx, report)
	checkOrphanedHookHosts(ctx, report)
	checkListedHosts(ctx, report, cfg, health)
	checkPendingAccountSwaps(ctx, report, health)
	checkKillNeedsOperator(ctx, report, health)

	if ctx.opts.Fix {
		for i := range report.Findings {
			f := &report.Findings[i]
			if f.fix == nil {
				continue
			}
			if err := f.fix(); err != nil {
				f.FixErr = err
				log.WarningLog.Printf("doctor --fix: %s: %s: %v", f.Check, f.FixAction, err)
			} else {
				f.Fixed = true
				log.InfoLog.Printf("doctor --fix: %s: %s", f.Check, f.FixAction)
			}
		}
	}
	return report, nil
}

// selfAndAncestors walks from our own PID to init, collecting every PID on
// the way. Bounded by snapshot lookups, so a cyclic/garbled snapshot cannot
// loop forever.
func selfAndAncestors(snap map[int]proctree.Process) map[int]bool {
	out := map[int]bool{}
	pid := selfPID()
	for i := 0; i < 128; i++ {
		if pid <= 0 || out[pid] {
			break
		}
		out[pid] = true
		p, ok := snap[pid]
		if !ok {
			break
		}
		pid = p.PPID
	}
	return out
}
