package tmux

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/sachiniyer/agent-factory/cmd"
	"github.com/sachiniyer/agent-factory/internal/proctree"
	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

const ProgramClaude = "claude"
const ProgramCodex = "codex"
const ProgramAider = "aider"
const ProgramGemini = "gemini"
const ProgramAmp = "amp"
const ProgramOpencode = "opencode"
const ProgramDevin = "devin"

// SupportedPrograms is the canonical list of known agent programs.
//
// APPEND-ONLY: app/handle_overlay.go indexes this slice by overlay position, so
// inserting an entry silently re-points every agent after it at the wrong menu
// row. New agents go on the end.
var SupportedPrograms = []string{ProgramClaude, ProgramCodex, ProgramAider, ProgramGemini, ProgramAmp, ProgramOpencode, ProgramDevin}

// SupportedProgramsString returns the canonical user-facing agent enum list.
func SupportedProgramsString() string {
	return strings.Join(SupportedPrograms, ", ")
}

// IsSupportedProgram reports whether name is one of the canonical agent enum
// names. It answers the membership question against the same slice
// SupportedProgramsString renders, so a caller's validation and its error
// message can never disagree about what the list is.
func IsSupportedProgram(name string) bool {
	for _, supported := range SupportedPrograms {
		if name == supported {
			return true
		}
	}
	return false
}

// ProgramNeedsTrustDismissal reports whether AF should run its trust-dismissal
// check against a pane running this agent.
//
// It is deliberately NOT named "has a trust prompt": amp and opencode are in the
// set without a known dialog of their own. The question this answers is whether
// AF looks.
//
// Neither answer is a safe default: wrongly out risks a briefing typed into an
// undismissed modal (#729, #2416), wrongly in risks 'D'+Enter injected into a
// live agent that asked nothing (#1952). The full argument, and the per-agent
// decisions with their evidence, live in ONE place —
// TestProgramNeedsTrustDismissal_ClassifiesEverySupportedAgent's table, which is
// what goes red when a new agent is added and so is where the decision actually
// gets made. Do not restate the argument here; two copies of it is what #2416
// was, in prose.
//
// task's TestTrustDialogIsReadyOnlyForAgentsAFCanDismiss holds this set against
// isReadyContent's trust arms, so the two enumerations cannot drift apart.
//
// This is the ONE gate. Both dismissal sites call it instead of enumerating the
// agents themselves: LocalBackend.CheckAndHandleTrustPrompt (a live session) and
// dismissConfigAgentTrustPrompt (a config-agent spawn). Two hand-copied lists
// under a "mirrors the other one" comment is exactly what #2416 was — opencode
// was added to the session gate in #1959 and missed in the daemon's. #2097 was
// the same drift over the retry budget, and #729 was codex missing from the
// enumeration entirely. The answer has to come from one place or it drifts again.
//
// The argument is the RESOLVED agent, so a program_overrides entry pointing an
// agent name at some other binary never inherits an agent's trust handling
// (#1116/#1131). A non-agent answers false: running a dismissal loop against an
// arbitrary program is the harm this gate exists to prevent.
//
// devin is out of the set because AF has no predicate that identifies its
// workspace-trust modal ("Do you trust the authors of this directory?"). The only
// check membership would run for it is DocTrustPromptPresent, which cannot ever
// true-positive on that wording — so the set would buy no dismissal at all and
// only the false-positive exposure above. #2410 declined to treat an unclearable
// dialog as handled for the same reason, which is the #729 trap.
//
// This is NOT the claim that devin never shows the modal. af suppresses it on
// every launch path it owns — ordinary sessions through injectSystemPrompt and the
// config-agent spawn directly, both via EnsureDevinWorkspaceTrustSuppressed
// (#2435). The one remaining way it renders is a program_overrides.devin that sets
// --respect-workspace-trust true explicitly, which that helper deliberately leaves
// alone so a user's own choice wins — opt-in, and not something af can silently
// dismiss. Closing even that would need an anchored devin predicate, not a change
// here.
//
// TestProgramNeedsTrustDismissal_ClassifiesEverySupportedAgent forces a new agent
// to record which side it is on rather than defaulting quietly out of the set.
func ProgramNeedsTrustDismissal(program string) bool {
	switch program {
	case ProgramClaude, ProgramCodex, ProgramAider, ProgramGemini, ProgramAmp, ProgramOpencode:
		return true
	}
	return false
}

// devinWorkspaceTrustFlag is devin's interactive workspace-trust switch. af
// created and owns the worktree it launches devin in, so devin is launched with
// this flag set false — the trusted-workspace answer — rather than being asked.
const devinWorkspaceTrustFlag = "--respect-workspace-trust"

// EnsureDevinWorkspaceTrustSuppressed appends "--respect-workspace-trust false"
// to a devin launch command so devin's first-run workspace-trust modal ("Do you
// trust the authors of this directory?") never renders and the session reaches
// ready with no human answering it (verified against devin 3000.2.17).
//
// This is the ONE place the suppression lives, and every path that launches devin
// under af calls it. Ordinary worktree sessions reach it through
// injectSystemPrompt; the config-agent spawn reaches it directly (#2435). That
// path is deliberately OUTSIDE injectSystemPrompt's skill-injection seam — a
// config agent edits config, it has no worktree and must not inherit plugin/skill
// files — so before this it launched bare devin and hung on the modal for the full
// readiness timeout before being reaped. Two launch paths each re-deriving the
// flag is exactly the drift that produced #729/#2097/#2416; one function is how
// they cannot disagree.
//
// Two conditions, both load-bearing:
//   - A non-devin command is returned unchanged. A program_overrides entry can
//     point "devin" at another binary (the #1116/#1131 class); appending a devin
//     flag to it would make that binary exit on an unknown argument.
//   - A command already carrying --respect-workspace-trust is left alone. devin
//     rejects the flag given twice ("cannot be used multiple times", verified), so
//     a second would crash the launch — and a user who set the flag explicitly
//     (either value) must win.
func EnsureDevinWorkspaceTrustSuppressed(command string) string {
	if DetectAgentFromCommand(command) != ProgramDevin {
		return command
	}
	if strings.Contains(command, devinWorkspaceTrustFlag) {
		return command
	}
	return command + " " + devinWorkspaceTrustFlag + " false"
}

// codexUpdateCheckConfigKey is codex's top-level config.toml key for the
// startup update prompt ("Update available! … 1. Update now 2. Skip …").
// Verified against codex-cli 0.163.0: it is a ConfigToml field, and codex's
// get_upgrade_version_for_popup returns nothing when it is false — no check,
// no picker, no keystroke for af to get wrong (#5238).
const codexUpdateCheckConfigKey = "check_for_update_on_startup"

// EnsureCodexUpdateCheckDisabled inserts "-c check_for_update_on_startup=false"
// into a codex launch command so codex's startup update picker never renders
// and the session reaches ready without af navigating a modal that can exit
// the process. The picker is answered, not just displayed: confirming "Update
// now" makes the TUI exit and run the installer synchronously in the same
// process, which is how a restored session dies seconds after af interacted
// with the dialog (#5238). Preventing the prompt is strictly safer than
// answering it — handleCodexUpdatePrompt remains as the fallback for commands
// launched outside these paths.
//
// Same one-helper contract as EnsureDevinWorkspaceTrustSuppressed: every path
// that launches codex under af calls this — ordinary sessions through
// injectSystemPrompt (which create, lazy respawn, and Recover all funnel
// through) and the config-agent spawn directly — so the two cannot drift.
//
// The flag is spliced immediately after the codex executable, not appended:
// `-c`/`--config` is codex's top-level option, accepted there before any
// subcommand or argument (verified against `codex -c k=v …` on 0.163.0 —
// `resume --help`, `exec --help`, and `--version` all parse with it). That one
// position is the only one that is a real option for EVERY shape the launch
// can take (#5238 review):
//   - `codex` and `/path/codex` — the ordinary case;
//   - `exec codex` / `env codex` — the flag belongs to codex's argv, so it
//     lands after the codex operand, not at the command's tail where env
//     would read it as its own word;
//   - `codex -- '-prompt'` — appending would place the flag AFTER the
//     end-of-options terminator, where clap reads it as prompt text;
//   - `codex resume <id>` (the account-swap carry build) and `codex exec
//     --json` — an existing subcommand shifts right, the flag stays global.
//
// The restore splice then lands `resume --last` behind it (`codex -c k=v
// resume --last`, a positional extension of the launch command), so the
// generated-argument declaration grows by the same two words through either
// splice position. The splice uses the byte offset right after the executable
// token, the same technique as resumeProgram, so operator quoting and
// metachars pass through.
//
// Two conditions, both load-bearing:
//   - A non-codex command is returned unchanged. A program_overrides entry can
//     point "codex" at another binary (the #1116/#1131 class); appending a
//     codex flag to it would make that binary exit on an unknown argument.
//   - A command already carrying the key — any -c/--config spelling, any
//     value — is left alone, so a user's explicit choice wins. `=true` is the
//     opt-back-in: codex runs its startup check because the operator asked
//     for it, and af's dismisser answers the picker exactly as it does on a
//     launch the flag never touched.
func EnsureCodexUpdateCheckDisabled(command string) string {
	tokens, ends := SplitShellTokens(command)
	// The flag must land on codex's own argv, so the executable is located
	// through the account boundary's own parser — never a later token that
	// merely names codex (`my-chat --persona codex`), never a bare-name
	// spelling the boundary would not model (`./env codex` and `/tmp/exec
	// codex` run a path-qualified file, not GNU env or the exec builtin),
	// and never a compound or non-literal command the boundary refuses
	// (#5238 review).
	execIdx := sessionenv.CommandExecutableIndex(command)
	if execIdx < 0 || execIdx >= len(tokens) || strings.ToLower(filepath.Base(tokens[execIdx])) != ProgramCodex {
		return command
	}
	agentIdx := execIdx
	// Only codex's own option surface decides "already set": tokens before
	// the executable belong to the wrapper prefix (an `env` option or
	// assignment, never codex's config), and a `--` terminator makes the
	// rest positional prompt text rather than an override.
	if _, overridden := codexCommandConfigValue(tokens[agentIdx+1:], codexUpdateCheckConfigKey); overridden {
		return command
	}
	off := ends[agentIdx]
	return command[:off] + " -c " + codexUpdateCheckConfigKey + "=false" + command[off:]
}

// codexCommandConfigValue reports the value the tokens' -c/--config overrides
// assign key, in every spelling clap accepts: `-c k=v`, `-ck=v`, `-c=k=v`,
// `--config k=v`, `--config=k=v` (#5238 review). The caller passes the tokens
// AFTER the agent executable so a wrapper's own options (ionice's -c, env's
// operands) are never mistaken for codex's. A bare substring match cannot
// make this call — `FOO=/tmp/check_for_update_on_startup codex` or `codex -c
// model=check_for_update_on_startup` would read as "the operator already
// chose", launch WITHOUT the flag, and re-expose the picker. Tokens arrive
// unquoted from SplitShellTokens; the key is whatever precedes the operand's
// first '='. Scanning stops at the end-of-options terminator — `codex -- -c
// x=y` passes that text as a prompt, not an override. Repeated overrides
// resolve the way codex resolves them — the last operand wins.
func codexCommandConfigValue(tokens []string, key string) (string, bool) {
	var value string
	found := false
	for i, tok := range tokens {
		if tok == "--" {
			break
		}
		var operand string
		switch {
		case tok == "-c" || tok == "--config":
			if i+1 >= len(tokens) {
				continue
			}
			operand = tokens[i+1]
		case strings.HasPrefix(tok, "--config="):
			operand = tok[len("--config="):]
		case strings.HasPrefix(tok, "-c") && len(tok) > 2:
			operand = tok[2:]
		default:
			continue
		}
		operand = strings.TrimPrefix(operand, "=")
		if k, v, ok := strings.Cut(operand, "="); ok && strings.TrimSpace(k) == key {
			value, found = strings.TrimSpace(v), true
		}
	}
	return value, found
}

// skipCodexConfigOptions advances past codex's global -c/--config option
// tokens — the same spellings codexCommandConfigValue reads — so
// resumeProgram's subcommand check sees the token position that follows them
// rather than treating the first -c as the subcommand slot. A dangling `-c`
// at the end cannot consume a missing operand, so the scan stops on it.
func skipCodexConfigOptions(tokens []string, i int) int {
	for i < len(tokens) {
		tok := tokens[i]
		switch {
		case tok == "-c" || tok == "--config":
			if i+1 >= len(tokens) {
				return i
			}
			i += 2
		case strings.HasPrefix(tok, "--config="),
			strings.HasPrefix(tok, "-c") && len(tok) > 2:
			i++
		default:
			return i
		}
	}
	return i
}

// TmuxSession represents a managed tmux session
type TmuxSession struct {
	// home caches the #8109 home verdict per tmux session incarnation.
	home homeVerdict

	// closeReapDone is a test seam, set before Close and never mutated during
	// teardown. It runs after the asynchronous reap, including all its logs.
	closeReapDone func()

	// Initialized by NewTmuxSession
	//
	// The name of the tmux session and the sanitized name used for tmux commands.
	sanitizedName string
	// program is the command the pane runs. It is mutated by Restore() while
	// other goroutines read it, so all access goes through the programMu-guarded
	// accessors in program.go (#1254) — never touch these fields directly.
	program   string
	programMu sync.RWMutex
	// envPassthrough is the explicit, global-only extension to the session
	// environment allowlist. It is protected by programMu because a start reads
	// it alongside program and sibling tabs copy both launch settings.
	envPassthrough []string
	// envEmpty is the credential-mount pin list an outer runtime's agent-server
	// flags delivered: names the pane's exec shim re-asserts defined-and-empty
	// immediately before the agent execs, after tmux's default-shell or a config
	// file could re-set them (#7529 R1). Guarded by programMu with envPassthrough.
	envEmpty []string
	// instanceID is the stable id of the instance whose agent this session runs,
	// stamped into the session environment at new-session as AF_INSTANCE_ID
	// (#6258). Guarded by programMu with the other launch settings. Empty for
	// sessions that are not an instance's agent (siblings, login panes).
	instanceID string

	// pendingCapabilities are the launch capabilities the current prepare has
	// minted and not yet committed or revoked (#4731).
	capMu               sync.Mutex
	pendingCapabilities []pendingCapability
	// account is the credential account this session runs its agent as, or empty
	// for the ambient identity. Guarded by programMu with envPassthrough (#3051).
	account string
	// accountAgent is the namespace in which account was selected. It is kept
	// separately from the resolved program so a program_overrides change cannot
	// reinterpret the same account name as another agent's identity (#3083 review).
	accountAgent string
	// accountEnvironmentOnly marks a non-agent sibling pane. It receives the
	// selected account's environment without pretending its shell/process command
	// is the provider executable guarded by the direct-agent launch proof.
	accountEnvironmentOnly bool
	// remainOnExit keeps the pane as a held dead pane after its command exits,
	// so a process tab's completion is provable through pane_dead /
	// pane_dead_status instead of the session's absence alone (#4479). Set only
	// on process-tab siblings — agent and shell panes keep the default
	// exit-destroys-session semantics their own restore contracts rely on.
	// Guarded by programMu; read by Start's new-session arguments.
	remainOnExit bool
	// exactResumeOnly makes Restore's re-spawn refuse an account-wide "latest"
	// resume (codex resume --last, amp threads continue --last): a shared account
	// home holds every session's conversations, so "latest" can name a sibling's.
	// The caller applies the session's own recorded id to the program first, and a
	// session with none starts fresh. Guarded by programMu.
	exactResumeOnly bool
	// exactResumeRefusal is why the program carries no conversation id when
	// the session HAD one recorded and refused it (#7101), so the fresh start
	// is reported as a refusal instead of as "nothing recorded". Guarded by
	// programMu.
	exactResumeRefusal ExactResumeRefusal
	// beforeRespawn runs once, on Restore's re-spawn branch only, after the
	// session is confirmed gone and immediately before the replacement starts
	// (SetBeforeRespawn). Guarded by programMu.
	beforeRespawn func() error
	// accountLoginEnv holds the NAME=VALUE entries that make an account LOGIN
	// pane browser-free (#3854), or nil for every other pane. It is a resolved
	// list rather than a bool because the operator's own pass-through wins: a name
	// they already asked for is left out here and flows through with their value.
	//
	// Guarded by programMu with envPassthrough, which it extends — the exec shim
	// re-filters the environment before exec, so a value tmux holds and the
	// allowlist does not admit never reaches the agent.
	accountLoginEnv []string
	// skipWindowSizePin exempts this pane from the window-size manual pin that
	// Start queues and reattach renews (#7434). The pin exists so a plain
	// `tmux attach` cannot reflow a pane whose churn answers attention
	// requests — but panes a REAL tmux client is the interface for (account
	// login panes, the config agent) need exactly that attach-resizes
	// behaviour, or they render inside the pin's stored size instead of the
	// attaching terminal's (#7437 review). Guarded by programMu with the
	// other launch settings; set before Start and never mutated after.
	skipWindowSizePin bool
	// generatedArgs are the argument words af authored for program, declared so
	// the account boundary can verify af's output instead of refusing it (#3083,
	// #3108). Guarded by programMu with program itself, because a launch reads
	// the two together and a declaration that described a DIFFERENT program string
	// than the one being wrapped would be worse than none.
	generatedArgs []string
	// trustedExecutable is the exact path af's built-in program detection chose
	// for an account-scoped launch. Empty keeps the ordinary bare-name rule.
	// Guarded and snapshotted with program/generatedArgs: all three are one proof.
	trustedExecutable string
	// inputMu serializes every multi-command transaction that injects pane input.
	// A submit must not clear/paste between a prompt handler's selected-row
	// capture and Enter, two submits must not clear each other's freshly pasted
	// composers, and two prompt handlers must not navigate the same picker
	// concurrently (#2178/#2181).
	inputMu sync.Mutex
	// codexSafety remembers the last normal-pane model footer across polls so a
	// safety-buffering intervention can prove it did not select the downgrade.
	// Access only while inputMu is held.
	codexSafety codexSafetyBufferingState
	// codexUpdate prevents a delayed picker repaint from repeating navigation or
	// confirmation while dismissing Codex's launch-time update prompt.
	// Access only while inputMu is held.
	codexUpdate codexUpdatePromptState
	// claudeTrust remembers whether the folder-trust handler has already
	// reported a dialog it refuses to answer, so the daemon's per-second poll
	// logs that once rather than every tick. Access only while inputMu is held.
	claudeTrust claudeTrustState
	// dialogInput is the last key af injected into a modal on this pane, used to
	// report a pane that dies while af is answering a dialog as its own outcome
	// rather than as a bare "capture-pane: exit status 1" (#3579).
	//
	// It has its OWN mutex on purpose: it is read from the capture paths, and
	// CheckAndHandleTrustPrompt captures while holding inputMu, so guarding it
	// with inputMu would deadlock the dismissal it exists to describe.
	dialogInputMu sync.Mutex
	dialogInput   dialogKeystroke
	// dialogKeysSentCount counts every key noteDialogKeystroke has recorded on this
	// TmuxSession. It only grows, so two reads that differ prove af pressed a
	// key between them (#7635). Guarded by dialogInputMu.
	dialogKeysSentCount uint64
	// dialogHold times a dialog the trust gate holds on an unchanged pane, and
	// carries the notice once the hold has settled (#7635). It has its own
	// leaf lock, so reading the notice never waits on inputMu.
	dialogHold dialogHoldRecorder
	// lastPastedTail is the normalized distinctive tail of the most recent
	// payload paste that tmux accepted. The next submit may use it only as
	// provenance for the cleared-composer diagnostic: matching arbitrary pane
	// text is not enough to claim that a prior delivery was stranded (#2225).
	// Protected by inputMu; it never gates delivery.
	lastPastedTail string
	// stagedDraft is the bound evidence of the most recent submit attempt —
	// the strings the Enter-boundary frame proved this send introduced
	// (boundEvidence) — kept so the daemon's staged-draft recheck (#7545) can
	// ask whether that same evidence still sits in an idle composer's live
	// draft. It is a Pointer so the status poll reads it without inputMu: a
	// recheck concurrent with a send sees at worst a one-tick skew the next
	// poll corrects, never a deadlock on the send path. Memory-only (#7545
	// decision): a daemon restart forgets sends it did not watch rather than
	// putting prompt-derived text on a durable row.
	stagedDraft atomic.Pointer[stagedDraftEvidence]
	// paneRootEvidence is the most recently resolved (pid, StartID) pane-root
	// identity — stamped by PaneRootProcess at every launch and reattach
	// boundary that proves a root stands behind the name. If the session then
	// vanishes, the process sweep admits a survivor only on kernel evidence
	// this recorded root supplies: its pid is the SID its same-session
	// members carry, and the pair names the root itself (#7435 item 5, R2).
	// A session whose root was never resolved carries none — and the sweep
	// refuses on any marked candidate rather than signalling on env markers.
	paneRootEvidence atomic.Pointer[proctree.Process]
	// launchGeneration is the AF_SESSION_GEN the live session of this name
	// answered with at its last pane resolution — the generation af stamped at
	// launch and never rewrites. Memory-only (#8851 decision 4): it names this
	// session's own leftovers for CloseAndWaitForPaneExitClearingOwnLeftovers,
	// and a process that restarted after the session vanished has none, so
	// that relaunch keeps refusing.
	launchGeneration atomic.Pointer[string]
	// serverEvidence is the tmux-server identity stamped beside the pane
	// root — socket, server (pid, StartID), session id, pid namespace —
	// recorded at every pane resolution and seeded from the persisted
	// launch record on restore (#7469). The vanished-session sweep judges a
	// detached marked carrier against it: provably another server means
	// foreign, which is refused and named, never signalled. An absent
	// record degrades the verdict to undecidable — today's verdict, never
	// a promotion. A STALE record is worse than absent — it can read the
	// session's own survivors foreign — so every spawn boundary retires it
	// before the re-stamp, in memory and on the row (R1): the cell never
	// names an incarnation older than the session's current one.
	serverEvidence atomic.Pointer[ServerIdentity]
	// serverEvidenceRetired marks that a spawn boundary retired the record
	// and nothing has re-stamped since (#7469 R1a). The retirement is keyed
	// to "a new incarnation can exist" — the new-session issue inside
	// start() — never to Start's success: a respawn that issues new-session
	// and then fails readiness or exits leaves this true, which is how the
	// persisted row learns to write ABSENT rather than the previous
	// incarnation's (socket, server pid). Cleared by the next live stamp or
	// restore seed.
	serverEvidenceRetired atomic.Bool
	// provenNoPane records that a Start attempt PROVED this name had no tmux
	// session and then returned before running new-session, so nothing can be
	// running behind it. Guarded by provenMu; read through ProvenNoPane.
	//
	// The default is false and that direction is the safety property: every other
	// way a TmuxSession comes into being — a restore binding a persisted name, a
	// pending-cleanup handle, a sibling tab, an adoption — may have a live pane
	// behind it, and a teardown must gate on liveness for all of them. Only Start
	// can establish otherwise, and only at the two points below.
	provenNoPane bool
	// closedConclusively records that closeAndWaitForPaneExit completed a
	// conclusive non-blind close — the pane was observed to exit. It is scoped to
	// the account-swap redundant-stop path: a redundant stopForAccountSwap can skip
	// re-closing an already-dead session rather than re-classifying it blind and
	// wrapping ErrAccountSwapAgentTeardownBlind onto an unrelated error (#703b4a70).
	//
	// It is NOT used by closeTabForDestructiveTeardown because that path consumes
	// the flag before any of the three clearing paths run — Start, RestoreWithResult's
	// live-session branch, or a second closeAndWaitForPaneExit call — so a proof
	// taken at close time could be stale by the time teardown checks it (an external
	// process could have recreated the session in between). Cleared at the top of
	// every closeAndWaitForPaneExit call; re-latched only on conclusive non-blind
	// success. Also cleared by Start and RestoreWithResult's live-session branch.
	// Its one consumer, stopForAccountSwap, reads it through
	// ClosedConclusivelyAndStillAbsent, which re-proves the name absent at skip
	// time so a stale latch cannot pass a recreated session.
	// Guarded by provenMu.
	closedConclusively bool
	// spawnedAt is the instant start took just before it ran the new-session
	// that spawned the current pane process: after start's existence gate
	// answered that no session stood behind the name (and after Restore's own
	// probe), so whatever process ran there before was already gone. Zero
	// until a spawn. Guarded by provenMu; read through SpawnedAt.
	spawnedAt time.Time
	// The teardown mark lives on statusMonitor (io.go), not here: the fact a
	// status poll needs is the teardown attribution of the session generation
	// IT is polling, and a shared session-level flag lets a same-object
	// restart rewrite that attribution out from under an in-flight poll of
	// the old generation (Codex on #4473). Accessors below proxy the current
	// monitor's mark for callers — and for the clear sites that fire on
	// tmux's answered-live evidence.
	provenMu sync.RWMutex
	// ptyFactory is used to create a PTY for the tmux session.
	ptyFactory PtyFactory
	// cmdExec is used to execute commands in the tmux session.
	cmdExec cmd.Executor

	// Initialized by Start or Restore
	//
	// monitor monitors the tmux pane content and sends signals to the UI when it's status changes.
	// The pointer is swapped by Restore() (a fresh monitor on every restore) on the
	// restore/RPC/event-loop goroutines while the daemon's per-second poll reads it — and mutates
	// its dead/prevOutputHash fields — inside HasUpdated(). Every access therefore goes through the
	// monitorMu-guarded helpers in monitor.go; never touch these two fields directly (#1528).
	//
	// There is deliberately no attach-client PTY here (#1592 Phase 2 PR7): the
	// local runtime's data plane is the daemon's clientless agent-server
	// (pipe-pane → WS broker, PR5/6), and interactive full-screen attach is a WS
	// subscriber in the client (apiclient.AttachStream). The tmux-server-mediated
	// attach driver — the attach ptmx, its io.Copy/detach-key goroutines, and the
	// SIGTERM/SIGKILL abandon-drain machinery — was retired here.
	monitor   *statusMonitor
	monitorMu sync.Mutex
}

const TmuxPrefix = "af_"

// ErrSessionGone is returned by PTY/tmux operations when the underlying tmux
// session no longer exists. Non-daemon callers (preview pane, sidebar resize,
// terminal pane) use errors.Is to detect this case and degrade gracefully
// (render an inactive-session state, skip silently) instead of logging at
// ERROR level (#496). The daemon's statusMonitor has its own latch (#489) and
// does not use this sentinel.
var ErrSessionGone = errors.New("tmux session no longer exists")

// ErrSessionNotStarted is positive evidence that a failed Start left no pane
// process able to write into the fresh worktree. The launch may have failed
// before its process began, or bounded readiness-timeout cleanup may have both
// removed the session and confirmed its pane exited. An answered launch failure
// is not enough: later name absence cannot prove that a pane never ran or finished
// flushing. LocalBackend may remove a newly-created worktree only when this marker
// is present; every other Start error is conservatively treated as a session that
// may still be using that workspace.
//
// A readiness timeout for a legacy spelling still does not prove tmux failed to
// create one: tmux may have rewritten that spelling (#2207). Only names admitted
// by hasStableTmuxSpelling can turn a confirmed absence into this marker.
var ErrSessionNotStarted = errors.New("tmux session definitely did not start")

// ErrSessionNameTaken marks the one ErrSessionNotStarted whose cause is the
// positive existence gate: a same-named pane was positively present when Start
// probed. Callers that re-diagnose after the fact must not lose that verdict —
// a blocker that exits before the second probe leaves the name free while the
// launch still never ran, which is a launch failure, not a finished flow.
var ErrSessionNameTaken = errors.New("tmux session already exists")

// ErrSpawnDirMissing marks a refused spawn: the working directory Start was
// given does not exist (or is not a directory) when tmux is asked to launch
// into it. Without the refusal, `tmux new-session -c <missing>` silently falls
// back to the server's current directory and the pane lands in an unrelated
// checkout or the daemon's $HOME (#5172). Every af spawn passes through
// Start, so this seam is the invariant's single enforcer: a session never
// launches into a directory af did not verify exists. The stat-to-chdir race
// that remains — the directory removed or swapped between this stat and the
// server's own resolution of -c — is a deliberate follow-up (#5172 slice 2),
// tracked rather than silently accepted.
var ErrSpawnDirMissing = errors.New("spawn start directory missing")

// ErrAccountEnvironmentRefresh marks a live restored tmux session whose scoped
// session environment or default command could not be upgraded in place.
var ErrAccountEnvironmentRefresh = errors.New("account-scoped tmux environment refresh failed")

// DetachKeyByte is the ASCII byte for the key used to detach from attached sessions.
// Default is 23 (Ctrl-W). Set via SetDetachKey.
var DetachKeyByte byte = 23

// DetachKeyDisplay is the human-readable name for the detach key, in the
// help-overlay spelling ("ctrl+w"). The config file keeps its "ctrl-w" form;
// SetDetachKey normalises it on the way in (#4176).
var DetachKeyDisplay string = "ctrl+w"

// SetDetachKey sets the global detach key byte and display name.
func SetDetachKey(b byte, display string) {
	DetachKeyByte = b
	DetachKeyDisplay = detachKeyDisplayForm(display)
}

// detachKeyDisplayForm renders a config-shaped key name ("ctrl-w") in the
// spelling the help overlay uses for every other ctrl binding ("ctrl+w").
// Anything that does not look like a ctrl- combination passes through
// unchanged rather than being re-spelled.
func detachKeyDisplayForm(display string) string {
	if rest, ok := strings.CutPrefix(strings.ToLower(strings.TrimSpace(display)), "ctrl-"); ok {
		return "ctrl+" + rest
	}
	return display
}

// repoHash returns a short hex hash of the repo path for use in tmux session names.
func repoHash(repoPath string) string {
	h := sha256.Sum256([]byte(repoPath))
	return hex.EncodeToString(h[:4]) // 8 hex chars
}

// toTmuxName builds the tmux session name from a user-supplied title.
//
// tmux 3.4's session_check_name rewrites '.' and ':', then utf8_stravis
// escapes backslashes, variable-like '$' sequences, and control bytes. The
// command layer also expands '#' formats before storing the name. Mirroring
// those version-dependent transformations with a punctuation denylist has
// repeatedly missed another character (#574, #2207), and a missed character
// makes Start probe a different name from the one tmux created.
//
// Use a positive policy instead: Unicode letters, numbers and combining marks
// keep human-readable titles intact, while only '_' and '-' are admitted from
// ASCII punctuation. Whitespace is removed for compatibility with the existing
// naming scheme; every other rune becomes '_'. Persisted sessions bypass this
// function through NewTmuxSessionFromSanitizedName, so their exact names remain
// restorable across upgrades.
func toTmuxName(title string, repoPath string) string {
	title = strings.Map(func(r rune) rune {
		switch {
		case stableTmuxNameRune(r):
			return r
		case unicode.IsSpace(r):
			return -1
		default:
			return '_'
		}
	}, title)
	if repoPath != "" {
		return fmt.Sprintf("%s%s_%s", TmuxPrefix, repoHash(repoPath), title)
	}
	return fmt.Sprintf("%s%s", TmuxPrefix, title)
}

// stableTmuxNameRune is the positive punctuation policy shared by fresh-name
// construction and the post-start proof that tmux could not have rewritten the
// name. Keeping one predicate makes widening or narrowing that policy atomic.
func stableTmuxNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || r == '_' || r == '-'
}

// SanitizedNameForRepo returns the exact tmux session name a fresh local
// session with title will use in repoPath. Admission checks call this same
// derivation as NewTmuxSessionForRepo so the namespace they reserve cannot drift
// from the namespace Start eventually claims.
func SanitizedNameForRepo(title, repoPath string) string {
	return toTmuxName(title, repoPath)
}

// hasStableTmuxSpelling reports whether tmux stores name byte-for-byte. Fresh
// names produced by toTmuxName satisfy this positive policy. Legacy persisted
// exact names may not; Start must keep treating an apparently absent legacy name
// as unknown because tmux may have rewritten it when it was created (#2207).
func hasStableTmuxSpelling(name string) bool {
	if !strings.HasPrefix(name, TmuxPrefix) {
		return false
	}
	for _, r := range name {
		if !stableTmuxNameRune(r) {
			return false
		}
	}
	return true
}

// NewTmuxSession creates a new TmuxSession with the given name and program (no repo scoping).
func NewTmuxSession(name string, program string) *TmuxSession {
	return newTmuxSession(toTmuxName(name, ""), program, MakePtyFactory(), cmd.MakeExecutor())
}

// NewTmuxSessionForRepo creates a new TmuxSession with a repo-scoped name to avoid collisions.
func NewTmuxSessionForRepo(name string, repoPath string, program string) *TmuxSession {
	return newTmuxSession(SanitizedNameForRepo(name, repoPath), program, MakePtyFactory(), cmd.MakeExecutor())
}

// NewTmuxSessionFromSanitizedName creates a new TmuxSession with an exact pre-computed name.
// Used when restoring sessions from storage where the tmux name was already persisted.
func NewTmuxSessionFromSanitizedName(sanitizedName string, program string) *TmuxSession {
	return newTmuxSession(sanitizedName, program, MakePtyFactory(), cmd.MakeExecutor())
}

// NewTmuxSessionWithDeps creates a new TmuxSession with provided dependencies for testing.
func NewTmuxSessionWithDeps(name string, program string, ptyFactory PtyFactory, cmdExec cmd.Executor) *TmuxSession {
	return newTmuxSession(toTmuxName(name, ""), program, ptyFactory, cmdExec)
}

// NewTmuxSessionFromSanitizedNameWithDeps creates a TmuxSession with an exact
// pre-computed name AND injected dependencies. Used by restore-survival tests
// that reconstruct sessions by their exact persisted names while keeping the
// tmux interactions mock-backed (hermetic).
func NewTmuxSessionFromSanitizedNameWithDeps(sanitizedName, program string, ptyFactory PtyFactory, cmdExec cmd.Executor) *TmuxSession {
	return newTmuxSession(sanitizedName, program, ptyFactory, cmdExec)
}

// ProvenNoPane reports that this session object provably never created a pane:
// Start found the name positively absent and failed before running new-session.
//
// It is NOT "Start did not succeed", and the difference is the whole point. A
// create whose spawn worked and whose later setup failed has a live pane and an
// object that never completed its success path — a predicate built on the latter
// would licence deleting a worktree out from under that pane (#2985). This says
// only what was proved, so it stays false wherever nothing was.
func (t *TmuxSession) ProvenNoPane() bool {
	t.provenMu.RLock()
	defer t.provenMu.RUnlock()
	return t.provenNoPane
}

// ClosedConclusively reports that the most recent closeAndWaitForPaneExit call
// completed with the pane observed to have exited (blind=false, PaneStateKnown).
// This is used by the account-swap redundant-stop path (stopForAccountSwap) to
// skip re-closing a session that finishRecoverTabFailure's inner close already
// killed, rather than re-classifying it blind and wrapping
// ErrAccountSwapAgentTeardownBlind onto an unrelated error (#703b4a70).
//
// It is NOT used by closeTabForDestructiveTeardown: that path checks the flag
// before any of the three invalidation paths (Start, RestoreWithResult's
// live-session branch, or a second closeAndWaitForPaneExit) have a chance to
// clear it, so a proof taken at close time could be stale if an external process
// recreated the session in between.
//
// Callers acting on the latch use ClosedConclusivelyAndStillAbsent, which
// re-proves the name absent at decision time; the bare getter stays available
// for tests and diagnostics that only need the recorded proof.
func (t *TmuxSession) ClosedConclusively() bool {
	t.provenMu.RLock()
	defer t.provenMu.RUnlock()
	return t.closedConclusively
}

// ClosedConclusivelyAndStillAbsent reports whether the closed-conclusively
// proof still holds NOW: the latch says the last closeAndWaitForPaneExit killed
// this session's whole process set, and a fresh strict has-session probe still
// proves the name absent.
//
// The latch alone is a point-in-time fact. Every path that re-binds this object
// to a live session clears it — Start, RestoreWithResult's live-session branch,
// and a fresh closeAndWaitForPaneExit — but a session recreated OUTSIDE those
// paths (another handle or an external tmux client minting the same name
// between the close and a later account swap) leaves it stale, and
// stopForAccountSwap's skip is the one consumer that would then pass a live
// credential-bearing pane without probing. The skip therefore re-proves absence
// here rather than trusting the stored bit.
//
// The probe is the strict form: only tmux's determinate "can't find session"
// answer — or a definitive no-server answer — counts as absent. An unanswered
// probe returns false, so the caller runs the real close and fails closed; a
// probe that finds the session again clears the stale latch on the way out.
func (t *TmuxSession) ClosedConclusivelyAndStillAbsent() bool {
	if !t.ClosedConclusively() {
		return false
	}
	exists, known, _ := probeSessionStrict(t.cmdExec, t.sanitizedName)
	switch {
	case known && exists:
		// The name is live again: the stored proof is superseded, not stale-
		// but-still-usable. Drop it so no later consumer re-checks it. The
		// teardown mark retires only if the live session is the generation the
		// monitor polls — a replacement behind the name is not the session af
		// closed, and its mark still describes af's own teardown.
		t.setClosedConclusively(false)
		t.clearTeardownMarkForConfirmedGeneration()
		return false
	default:
		return known && !exists
	}
}

// proveNoPaneIfDeterminatelyAbsent records "nothing is running behind this name",
// but ONLY on tmux's determinate answer that the session is not there.
//
// The gate at the top of Start is not that answer. probeSession collapses every
// non-timeout execution failure into absence — its own comment says it "has always
// conflated" the two — so a wrapper or socket policy that denies access while the
// server and its pane are very much alive reads as "the name is free". Latching on
// that would let a teardown skip the liveness gate and delete or move the worktree
// out from under a live agent, which is the exact loss the gate exists to prevent.
//
// probeSessionStrict is the package's existing answer to that distinction: only
// tmux's exact "can't find session" diagnostic, or a definitive no-server answer,
// counts as determinate. Anything else stays unknown, and unknown keeps the gate —
// which means a create that fails while tmux is unreachable in an indeterminate way
// still leaves a tombstone. That is the correct trade: a tombstone is recoverable
// by the user, a worktree deleted under a running agent is not.
func (t *TmuxSession) proveNoPaneIfDeterminatelyAbsent() {
	exists, known, _ := probeSessionStrict(t.cmdExec, t.sanitizedName)
	if known && !exists {
		t.setProvenNoPane(true)
	}
}

func (t *TmuxSession) setProvenNoPane(proven bool) {
	t.provenMu.Lock()
	t.provenNoPane = proven
	t.provenMu.Unlock()
}

// SpawnedAt is the instant just before this session last spawned its pane
// process with new-session, or zero if it never has. It is taken after the
// existence gate, so it is the earliest instant at which the new process can
// have run and the latest by which any process an earlier pane ran under the
// name was gone. A launch dates the replacement of the runtime an operator
// repair was made against by it (#7147).
func (t *TmuxSession) SpawnedAt() time.Time {
	t.provenMu.RLock()
	defer t.provenMu.RUnlock()
	return t.spawnedAt
}

func (t *TmuxSession) setSpawnedAt(at time.Time) {
	t.provenMu.Lock()
	t.spawnedAt = at
	t.provenMu.Unlock()
}

func (t *TmuxSession) setClosedConclusively(closed bool) {
	t.provenMu.Lock()
	t.closedConclusively = closed
	t.provenMu.Unlock()
}

// teardownInitiated reports whether af itself asked for the teardown of the
// session the CURRENT monitor is polling — the predicate the status monitor
// uses to keep expected disappearances out of ERROR (#4472).
//
// Unexported: the production reader is HasUpdatedWithBaseline, which reads the
// mark off its own snapshotted monitor rather than through this accessor, so
// nothing outside the package needs it (#4473 review). It survives as the
// package's read-side assertion helper.
func (t *TmuxSession) teardownInitiated() bool {
	t.monitorMu.Lock()
	defer t.monitorMu.Unlock()
	return t.monitor != nil && t.monitor.generation != nil && t.monitor.generation.teardownInitiated
}

// clearTeardownMarkForConfirmedGeneration retires the current monitor's
// teardown mark at a call site that has already established the NAME is live
// — close()'s survived-kill answer, Start's exists gate,
// ClosedConclusivelyAndStillAbsent's re-probe. A live name is only proof that
// the POLLED generation survived when the monitor is unbound (the pre-binding
// name semantics) or when the session answering resolves to that same
// generation: a bound monitor watching a replaced name must keep its mark, or
// af's own teardown of the old generation reads as an unrequested vanish
// (Codex on #4473). An unresolvable live session is not proof either way —
// the mark stays.
func (t *TmuxSession) clearTeardownMarkForConfirmedGeneration() {
	// Establish whether anything needs clearing BEFORE asking tmux anything:
	// a monitor with no marked generation owes no resolution, and running the
	// display-message query unconditionally spends a bounded tmux call on
	// every exists-gated Start while reaching test doubles that stub only
	// RunFunc — which is how an already-exists Start panicked on a nil
	// OutputFunc instead of returning ErrSessionNotStarted (Codex on #4473).
	t.monitorMu.Lock()
	mon := t.monitor
	if mon == nil || mon.generation == nil || !mon.generation.teardownInitiated {
		t.monitorMu.Unlock()
		return
	}
	g := mon.generation
	if g.sessionID == "" {
		// An unbound monitor's mark is name-scoped, so the live-name answer
		// the caller already established is the whole proof — there is no id
		// to resolve and nothing to query.
		g.teardownInitiated = false
		g.teardownSettledAt = time.Time{}
		t.monitorMu.Unlock()
		return
	}
	t.monitorMu.Unlock()

	live, _ := t.confirmedGeneration()

	t.monitorMu.Lock()
	defer t.monitorMu.Unlock()
	if live == nil || !g.sameAs(live) {
		return
	}
	g.teardownInitiated = false
	g.teardownSettledAt = time.Time{}
}

// SanitizedName returns the sanitized tmux session name.
func (t *TmuxSession) SanitizedName() string {
	return t.sanitizedName
}

func newTmuxSession(sanitizedName string, program string, ptyFactory PtyFactory, cmdExec cmd.Executor) *TmuxSession {
	return &TmuxSession{
		sanitizedName: sanitizedName,
		program:       program,
		ptyFactory:    ptyFactory,
		cmdExec:       cmdExec,
	}
}

// NewSiblingSession builds a second TmuxSession in the same worktree that
// shares this session's PTY factory and command executor. Used for the #930
// per-tab sessions (e.g. an instance's shell tab alongside its agent tab):
// the sibling inherits the agent session's dependencies so a mock-backed agent
// session produces a mock-backed sibling in tests, keeping them hermetic, while
// production sessions get the real factory/executor. sanitizedName is the exact
// tmux session name (already repo-scoped/sanitized by the caller); program is
// the command to run.
func (t *TmuxSession) NewSiblingSession(sanitizedName, program string) *TmuxSession {
	t.programMu.RLock()
	extra := append([]string(nil), t.envPassthrough...)
	envEmpty := append([]string(nil), t.envEmpty...)
	account, accountAgent := t.account, t.accountAgent
	t.programMu.RUnlock()
	sibling := newTmuxSession(sanitizedName, program, t.ptyFactory, t.cmdExec)
	_ = sibling.SetEnvPassthrough(extra)
	_ = sibling.SetEnvEmpty(envEmpty)
	sibling.SetAccountEnvironmentForAgent(accountAgent, account)
	return sibling
}

// NewShellSiblingSession is NewSiblingSession for an af-created terminal. A
// selected account requires a startup-file-free shell form so the user's rc
// files cannot replace the identity after the boundary is applied.
func (t *TmuxSession) NewShellSiblingSession(sanitizedName, shell string) (*TmuxSession, error) {
	t.programMu.RLock()
	extra := append([]string(nil), t.envPassthrough...)
	envEmpty := append([]string(nil), t.envEmpty...)
	account, accountAgent := t.account, t.accountAgent
	t.programMu.RUnlock()
	sibling := newTmuxSession(sanitizedName, shell, t.ptyFactory, t.cmdExec)
	_ = sibling.SetEnvPassthrough(extra)
	_ = sibling.SetEnvEmpty(envEmpty)
	if err := sibling.SetAccountShellEnvironmentForAgent(accountAgent, account); err != nil {
		return nil, err
	}
	return sibling, nil
}
