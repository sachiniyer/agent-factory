package daemon

import (
	"fmt"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/internal/shellsuggest"
	"github.com/sachiniyer/agent-factory/session"
)

// sandboxPushTimeout bounds the pre-reap push. It is generous compared with the
// liveness probe because this one is a git push over the network rather than a
// health check, but it is BOUNDED for the same reason: recovery runs on the
// daemon poll, and a wedged sandbox must not stall it. A push that does not
// finish in time is treated exactly like one that failed — nothing is reaped.
// sandboxPushTimeout bounds the CALLER's wait on the pre-reap push.
//
// It must EXCEED the transport's own budget (session.AgentArchiveCallTimeout), and
// that ordering is the whole point rather than a margin. The in-sandbox archive
// handler takes no context, so a client that gives up does not stop the git work
// it started — the sandbox keeps staging, committing and pushing. If this bound
// fired first, the daemon would release the session's op lock while that work ran
// on, and the retry loop would start a SECOND archive against the same worktree:
// index-lock failures and two committers on one tree (Codex on #2923).
//
// Ordered the other way, the client's own deadline is what ends the attempt, so
// by the time this returns the call has provably stopped trying. Recovery stays
// bounded either way, which is what the poll needs.
const sandboxPushTimeout = session.AgentArchiveCallTimeout + 30*time.Second

// instanceConfigRoot is the root a session's project config resolves from: the
// worktree's repo root, else the instance path for a row whose worktree is not
// reconstructable.
func instanceConfigRoot(inst *session.Instance) string {
	if root := inst.GetRepoPath(); root != "" {
		return root
	}
	return inst.Path
}

// The force-reap suggestion renders the per-session escape hatch the refusals below
// must name. A guard that blocks without naming its own release is #2917, so
// every refusal in this file ends with this string.
//
// Per-session and explicit by construction: it names one title, and there is no
// global switch that restores the reaping-without-a-push behaviour for
// everything at once.
// Rendered through shellsuggest, never %q: %q is GO quoting, and a title
// containing $HOME, $(...) or a backtick still expands inside the double quotes
// it produces (#1978). A command advertised for copy-paste has to be one the
// shell reads as a single literal argument.
func sessionRepoScope(instance *session.Instance) []string {
	// A destructive suggestion MUST carry the scope it was resolved under. Without
	// it, an operator who ran the original command with --repo /b copies a
	// title-only command that resolveRepoID re-resolves against their CWD — so it
	// either misses the session or, worse, force-reaps a same-titled one in a
	// different repo.
	root := instanceConfigRoot(instance)
	if root == "" {
		return nil
	}
	return []string{"--repo", root}
}

// forceReapArgvFor is everything before the title: the verb, the resolved scope,
// and the override flag. The title is passed separately to PositionalCommand,
// which puts the option terminator between them — a title beginning with "-"
// would otherwise be parsed as a flag and the advertised command would exit
// "unknown flag" instead of releasing the refusal (#3432).
func forceReapArgvFor(instance *session.Instance) []string {
	args := append([]string{"sessions", "restore"}, sessionRepoScope(instance)...)
	return append(args, "--force-reap")
}

func forceReapSuggestionFor(instance *session.Instance) string {
	return shellsuggest.PositionalCommand("af", forceReapArgvFor(instance), instance.Title)
}

func killSuggestionFor(instance *session.Instance) string {
	args := append([]string{"sessions", "kill"}, sessionRepoScope(instance)...)
	return shellsuggest.PositionalCommand("af", args, instance.Title)
}

// reapRefusalSuggestionFor derives advice from the same guard as --force-reap:
// the branch must be known, durable, and match this session's identity and current
// branch. Reuse the guard rather than duplicating its predicate, so new refusal
// conditions cannot leave the advice advertising a command that immediately fails.
// The record read is worth doing on this recovery path, which already probes the
// sandbox. Preserve the guard's diagnostic: missing/unreadable storage needs repair,
// and a conflicting identity must never lead to a title-only destructive command.
func reapRefusalSuggestionFor(repoID string, instance *session.Instance) string {
	if err := requireDurableSandboxBranch(repoID, instance); err != nil {
		return err.Error()
	}
	return forceReapSuggestionFor(instance) + " replaces the sandbox without pushing it, which deletes its workspace on the host " +
		"and discards everything there that is not on origin: uncommitted and untracked files, and commits that were never pushed"
}

// preserveSandboxBeforeReap runs the push that makes a reachable sandbox's work
// durable before recovery destroys it (#2923/#2925/#2959).
//
// Recovery re-provisions from origin, so anything the sandbox never pushed is
// gone the moment it is reaped. The archive path already gets this right and
// says why: "the workspace state must be durable on GitHub before anything is
// torn down." Recovery reaped first and never pushed at all.
//
// It also fixes where the branch NAME comes from. A sandbox session's daemon-side
// Branch is written by exactly one thing — the Archive() return — so a session
// that was never archived recovers with an empty RestoreBranch, which makes the
// docker/ssh runtimes SKIP the restore fetch and clone the repo's DEFAULT branch.
// This push is that same call, so recording its result here closes the empty-
// branch recovery at the same time, and from the only source that can be trusted:
// the sandbox itself. The daemon cannot derive the name — the in-sandbox worktree
// uses the SANDBOX's branch_prefix, and BranchForTitle adds a random suffix for
// titles that sanitize away — so a derived name would be confidently wrong.
//
// Returns nil when the caller may proceed to reap. A non-nil error means REFUSE:
// leave the session Lost and recoverable, because the alternative is destroying
// work that nothing else has a copy of.
// reapGuidance is the guidance a caller offers when the push refuses: a command
// or a repair diagnostic. It is a parameter because the escape depends on the
// door this was reached through: the restore paths can force a reap, and the
// limit-resume path cannot — RestoreSession refuses a LiveLimitReached session
// (it is not archived, Lost, or Dead) and ResumeFromLimitRequest has no force
// option, so --force-reap there is a hatch that always fails.
//
// Every refusal before the branch is durably settled preserves this classification.
// An archive error or empty branch is a fact about the push attempt, not a new
// verdict about which destructive command is executable. Re-selecting from that
// narrower symptom can advertise kill despite unreadable storage or identity
// drift, or replace an executable force-reap with an unnecessarily destructive
// kill (#4195).
func (m *Manager) preserveSandboxBeforeReap(repoID, key string, instance *session.Instance, reapGuidance string) error {
	// This push is af's own decision, not the user's, so it must not start
	// succeeding just because the host can now get push credentials (#5571 W7.8,
	// the owner's answer to Q4): the credential route refuses this row while the
	// push runs. Only a CONFIRMED success lifts the fence. Any other ending — a
	// timeout, a lost reply, a refusal, a daemon restart — may leave the
	// in-sandbox archive running (it takes no context, and its git steps have no
	// deadline), so the row stays fenced for as long as its current callback
	// credential lives: until a replacement runtime gets a new one, or the
	// session ends. The fence is persisted BEFORE the push starts; if it cannot
	// be, the push does not run.
	// Fenced against the runtime's callback IDENTITY, not the token the registry
	// happens to hold right now: a row the daemon has no token for yet (one not
	// reattached since a restart) is fenced all the same, and the token it gets
	// re-derived later is still fenced.
	var callbackRef string
	if placement, ok := instancePushPlacement(instance); ok {
		callbackRef = placement.CallbackRef
	}
	endFence, ferr := m.pushCreds.beginAutoPush(instance.ID, callbackRef, m.callbackRefSnapshot)
	if ferr != nil {
		return fmt.Errorf(
			"refusing to replace the sandbox for %q: the record that keeps push credentials away from af's own "+
				"preserve-push could not be written (%w), so the push that would make its work durable did not run. "+
				"It stays recoverable. Recovery guidance: %s",
			instance.Title, ferr, reapGuidance)
	}
	// The push is a remote op like any other (#5571 W11): a paused row's
	// transport is down, so wake it through the resume gate first. In practice
	// the callers of this path only reach Lost rows — a paused row is never
	// Lost — but the gate is cheap on an awake row and honest if the states
	// ever meet.
	if err := m.ensureRemoteAwake(repoID, instance); err != nil {
		endFence(false)
		return fmt.Errorf(
			"refusing to replace the sandbox for %q: it could not be woken for the preserve-push (%w). "+
				"It stays recoverable. Recovery guidance: %s",
			instance.Title, err, reapGuidance)
	}
	branch, err := archiveWithin(instance.AgentServer(), sandboxPushTimeout)
	endFence(err == nil)
	if err != nil {
		// Refuse, exactly as ArchiveSandbox refuses (AbortArchiveToLost) when its
		// push fails. The session stays Lost and the retry loop keeps trying, which
		// is what makes this recoverable rather than terminal — up to the bounded
		// give-up budget (#3347): after lostRestoreMaxAttempts persistent push
		// failures the loop publishes a durable LostRestoreFailure and stops, while
		// the sandbox stays intact and --force-reap remains the off-ramp. Give-up
		// ends the forever-retry, not the recoverability.
		return fmt.Errorf(
			"refusing to replace the sandbox for %q: its agent is gone but the sandbox still ANSWERS, "+
				"and the push that would make its unpushed work durable failed (%w). "+
				"Replacing it now would destroy any commits it holds. "+
				"It stays recoverable. Recovery guidance: %s",
			instance.Title, err, reapGuidance)
	}
	if branch == "" {
		// A push that reports no branch leaves recovery with the empty RestoreBranch
		// that clones the default branch — the reported bug. Refuse rather than
		// "succeed" onto the wrong branch.
		//
		// Do not choose an off-ramp from this response. The session may already have
		// a durable branch that makes --force-reap executable, or its stored record
		// may be unreadable or belong to another identity, making a title-only kill
		// fail or target the wrong session. reapGuidance was classified from those
		// actual preconditions before the archive attempt, so retain it unchanged.
		return fmt.Errorf(
			"refusing to replace the sandbox for %q: its push reported no branch name, so af cannot "+
				"prove what branch that attempt made durable. Replacing it automatically could clone the "+
				"repository's default branch or return to stale work and strand whatever the sandbox holds. "+
				"It stays recoverable. Recovery guidance: %s",
			instance.Title, reapGuidance)
	}
	// Record it the INSTANT it is durable, for the reason ArchiveSandbox records it
	// there: from here the branch is the only handle on the user's work, so it
	// belongs on the record whatever happens to the sandbox next.
	//
	// And record it DURABLY before authorizing the reap. A best-effort write that
	// is lost leaves the record with an empty branch while the sandbox that knew it
	// is being destroyed — so the next recovery clones the default branch and
	// strands the work this push just made durable, which is the whole bug. This is
	// a settlement in the #2781/#2883 sense: durable, retried, and refused rather
	// than logged.
	instance.SetSandboxBranch(branch)
	if perr := m.persistSettlement(repoID, key, instance); perr != nil {
		return fmt.Errorf(
			"refusing to replace the sandbox for %q: its work was pushed to %s, but that branch could not "+
				"be recorded (%w). Replacing it now would clone the repository's default branch and strand "+
				"the very work the push just saved. The push already succeeded, so nothing is lost — retry once "+
				"the record is writable",
			instance.Title, branch, perr)
	}
	m.info().Printf("recovery of %q: pushed its sandbox's work to %s before replacing it", instance.Title, branch)
	return nil
}

// requireKnownSandboxBranch refuses a replacement that would provision with an
// empty RestoreBranch.
//
// That is the reported bug stated as an invariant (#2925/#2959): both sandbox
// runtimes SKIP the restore fetch when the branch is empty, so the replacement
// comes up on the repository's default branch and everything the session did —
// including work it had already PUSHED — is stranded under a branch nothing
// points at.
//
// --force-reap does not override this, and the distinction is the flag's whole
// promise: it discards what the sandbox never pushed, which is the operator's
// call to make. Landing on the default branch discards pushed work too, which
// they never agreed to. When the branch cannot be learned there is no correct
// replacement to perform, so the honest answer is to say so and name the
// alternative.
//
// It applies where something could still BE saved — a reachable sandbox, or one
// whose reachability was never established. Deliberately NOT on probeAbsent: af
// knows that runtime is gone, so nothing is stranded by replacing it, the strand
// already happened, and refusing would only make a recoverable session
// unrecoverable for no gain. That arm is the one verdict the design licenses
// unconditionally.
// requireDurableSandboxBranch is requireKnownSandboxBranch plus the durability
// half: the branch must be on DISK, not merely in memory.
//
// In-memory is not enough because a partial archive can populate it without ever
// recording it — ArchiveSandbox sets the branch the instant its push lands, and
// the caller persists that outcome best-effort when the teardown then fails. If
// that write was lost, an in-memory check passes, the sandbox is destroyed, and a
// crash before the post-recovery settlement leaves a branchless record: the next
// recovery clones the default branch and strands the very work the archive pushed
// (Codex on #2923).
//
// So an authorization to DESTROY reads the durable record. Anything less trusts
// state that the destruction itself is about to make unrecoverable.
func requireDurableSandboxBranch(repoID string, instance *session.Instance) error {
	// Check storage and identity before branch state: even an unknown branch
	// cannot license kill advice when its tombstone cannot be written or its
	// title now belongs to a different session.
	rec, err := findPersistedInstance(repoID, instance.Title, instance.ID)
	if err != nil {
		return fmt.Errorf(
			"cannot replace the sandbox for %q: af could not read its stored record to confirm the "+
				"branch is durable, and replacing it on a branch that exists only in memory risks "+
				"stranding the work already pushed there. Retry once the stored record is readable: %w",
			instance.Title, err)
	}
	if rec == nil {
		return fmt.Errorf(
			"cannot replace the sandbox for %q: its stored record is missing, so neither its branch "+
				"durability nor a kill intent can be recorded safely. Retry once this session's own "+
				"record is restored; keep the sandbox intact while repairing storage",
			instance.Title)
	}
	// A record under this title is not necessarily a record of THIS session.
	// Titles are reused — an archived name can be reclaimed — so a stored row
	// belonging to a different instance says nothing about whether this
	// sandbox's branch is durable.
	if !stableIDCompatible(rec.ID, instance.ID) {
		return fmt.Errorf(
			"cannot replace the sandbox for %q: the stored record under that title belongs to a "+
				"different session (stored ID %q, current ID %q), so af cannot confirm this sandbox's "+
				"branch %q was ever recorded. Retry after reconciling these identities and restoring "+
				"this session's own record without overwriting the other session",
			instance.Title, rec.ID, instance.ID, instance.GetBranch())
	}
	if err := requireKnownSandboxBranch(instance); err != nil {
		return err
	}
	if strings.TrimSpace(rec.Branch) == "" {
		return fmt.Errorf(
			"cannot replace the sandbox for %q: its branch %q is known only in memory — the write that "+
				"would have recorded it did not land — so a crash after the replacement would leave nothing "+
				"pointing at the pushed work. Retry once the record is writable; if its work is expendable, "+
				"remove it and create a replacement: %s",
			instance.Title, instance.GetBranch(), killSuggestionFor(instance))
	}
	// Non-empty is not the question — MATCHING is. A partial archive pushes a new
	// branch, updates the instance in memory, then fails teardown and its
	// best-effort persist, so the disk can hold an OLDER nonempty branch. Accepting
	// that would authorize destroying the sandbox on the strength of a record that
	// points somewhere else: if recovery then fails, the next restore returns to
	// the old branch and strands exactly the work the archive just pushed.
	if strings.TrimSpace(rec.Branch) != strings.TrimSpace(instance.GetBranch()) {
		return fmt.Errorf(
			"cannot replace the sandbox for %q: its stored branch is %q but the sandbox is on %q — the "+
				"write that would have recorded the current branch did not land, so a crash after the "+
				"replacement would send the next restore back to the stored branch and strand the work "+
				"pushed to the current one. Retry once the record is writable; if its work is expendable, "+
				"remove it and create a replacement: %s",
			instance.Title, rec.Branch, instance.GetBranch(), killSuggestionFor(instance))
	}
	return nil
}

// findPersistedInstance uses the same identity matching as persistInstanceData:
// skip foreign same-title rows before accepting a compatible record. Retain a
// foreign row only if no compatible row exists, for the identity-drift diagnostic.
func findPersistedInstance(repoID, title, instanceID string) (*session.InstanceData, error) {
	data, err := loadRepoInstanceData(repoID)
	if err != nil {
		return nil, err
	}
	var foreign *session.InstanceData
	for i := range data {
		if data[i].Title != title {
			continue
		}
		if stableIDCompatible(data[i].ID, instanceID) {
			return &data[i], nil
		}
		if foreign == nil {
			foreign = &data[i]
		}
	}
	return foreign, nil
}

func requireKnownSandboxBranch(instance *session.Instance) error {
	if instance.GetBranch() != "" {
		return nil
	}
	return fmt.Errorf(
		"cannot replace the sandbox for %q: af never learned which branch it was working on, so a "+
			"replacement would clone the repository's default branch and strand everything the session did, "+
			"including work it had already pushed. The branch is recorded when a sandbox is archived or when "+
			"recovery pushes a reachable one, and neither has happened here. If its work is expendable, remove "+
			"it and create a replacement: %s",
		instance.Title, killSuggestionFor(instance))
}

// unreachableAge renders the outage's wall-clock span for refusal prose and
// logs. Negative durations (clock skew between set and read) floor at zero.
func unreachableAge(u *session.UnreachableData) string {
	age := time.Since(u.Since)
	if age < 0 {
		age = 0
	}
	return age.Round(time.Second).String()
}

// refuseIndeterminateReap is the message for a sandbox whose reachability could
// not be established at all — a transport failure or a timed-out probe.
//
// Unreachable is NOT gone. A replacement here would reap a sandbox that may still
// be holding hours of unpushed commits, so the decision is to refuse: stranded
// cloud spend is visible on a bill and fixable afterwards, lost work is neither.
func refuseIndeterminateReap(repoID string, instance *session.Instance) error {
	// A row already carrying the outage flag earns the named version: the since
	// and the last transport error are exactly the evidence the operator needs
	// to decide between "wait" and "discard" (#5571 W1.3).
	if u := instance.UnreachableSnapshot(); u != nil {
		return fmt.Errorf(
			"cannot restore %q: its sandbox has been unreachable for %s (last error: %s), so af cannot tell whether it is gone or merely unreachable, "+
				"and replacing it would discard anything it has not pushed. "+
				"It stays recoverable and the daemon keeps retrying. Recovery guidance: %s",
			instance.Title, unreachableAge(u), u.Error, reapRefusalSuggestionFor(repoID, instance))
	}
	return fmt.Errorf(
		"cannot restore %q: af could not determine whether its sandbox is gone or merely unreachable, "+
			"and replacing it would discard anything it has not pushed. "+
			"It stays recoverable and the daemon keeps retrying. Recovery guidance: %s",
		instance.Title, reapRefusalSuggestionFor(repoID, instance))
}

// archiveWithin runs the sandbox's push under a hard local deadline, mirroring
// aliveWithin.
//
// It bounds the CALLER's wait, not the underlying REST call — AgentServer.Archive
// takes no context, for the same reason Alive does not. The orphaned goroutine
// writes to a BUFFERED channel so it never blocks and nothing leaks past its own
// call timeout.
//
// A timeout is an ERROR here, not an empty branch: the push may or may not have
// landed, and the caller must treat "we do not know" as a refusal rather than as
// permission to reap.
func archiveWithin(as session.AgentServer, timeout time.Duration) (string, error) {
	type result struct {
		branch string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		branch, err := as.Archive()
		done <- result{branch: branch, err: err}
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.branch, r.err
	case <-timer.C:
		return "", fmt.Errorf("the sandbox did not finish pushing within %s", timeout)
	}
}
