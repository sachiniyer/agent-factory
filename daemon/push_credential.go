package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pushcred"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// Push credentials on listed hosts (#5571 W7.8): the daemon half.
//
// A session on a listed host that the operator opted in can `git push` its origin
// and run `gh` as the operator. The GitHub token is NEVER stored on the host:
// the session's git credential helper (and its gh shim) asks this route each time
// it needs one, over the session's own scoped af callback (W3.4's -R endpoint,
// W3.5's scope, re-derived across restarts by W3.6). So there is no copy to
// refresh, write back, fan out or chase at teardown: every way a session ends
// revokes its callback, and this route answers only a live row.
//
// What it answers, and for whom, each rule enforced here and pinned by a test:
//
//   - ONLY the session's own callback credential, and only over the dedicated
//     sandbox endpoint. The main web listener also admits sandbox credentials to
//     the scope, so a leaked af-callback.env would otherwise fetch the operator's
//     GitHub token over the network; and the operator's own token gets nothing, so
//     this adds no "give me the daemon's GitHub token" call to the operator API.
//   - ONLY a live, off-box row whose recorded placement the operator licensed: a
//     listed host with push_credentials = true, or the free-form sandbox.ssh
//     target with sandbox.push_credentials = true. Read live, so turning either
//     off stops the next answer. A repository's own [ssh] target never qualifies.
//     "Live" includes the row's own in-flight archive: BeginArchive's OpArchiving
//     composes to Deleting before the pre-archive push runs, and that push is
//     what the route answers; a killing row's identical projection stays refused.
//   - ONLY the session's own origin: the request's host and owner/repo must equal
//     the DAEMON checkout's https GitHub origin. Nothing the host reports is
//     trusted; it is only compared.
//   - NEVER while the daemon runs an automatic preserve-push for the row, so
//     W7.8 changes no af-initiated push (the owner's answer to the plan's Q4). An
//     explicit `archive --push` and the agent's own pushes are answered.
//
// The token itself comes from the session's project's configured token source
// when one resolves (hook_credentials.push_token_file / push_token_command,
// #8655, push_credential_token_source.go) — and then ONLY from it. With none,
// it comes from the daemon box (internal/pushcred): its own GH_TOKEN-family
// variables, else `gh auth token`, with gh located on absolute PATH entries
// only, held in memory for at most a minute. Neither is ever logged.

// GitCredentialRequest is the git credential-protocol request the in-sandbox
// helper relays: the three fields git sends with credential.useHttpPath.
type GitCredentialRequest struct {
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Path     string `json:"path"`
}

// GitCredentialResponse is the credential git receives: GitHub's fixed token
// username and the daemon box's token for the session's origin.
type GitCredentialResponse struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

const pushCredentialUsername = "x-access-token"

// The refusals a sandbox is shown. Constant texts (sandboxRefusal's rule): none
// reflects what the caller sent, and each names what the operator can change.
const (
	refusePushOverMainListener = "push credentials are answered only over the session's own af callback socket"
	refusePushNotLive          = "push credentials are answered only for a live off-box session"
	refusePushStillStarting    = "this session is still starting, and push credentials are answered once af has finished creating it: try again in a moment"
	refusePushNotLicensed      = "push credentials are not enabled for this session's placement: the operator sets push_credentials = true on the listed host, sandbox.push_credentials = true for the sandbox.ssh target, or hook_credentials.push = true in the project's config for a provision_cmd hook sandbox"
	refusePushNoOrigin         = "push credentials cover an https GitHub origin, and this session's origin is not one"
	refusePushOtherRepo        = "push credentials cover only this session's own origin repository"
	refusePushAutoPreserve     = "push credentials are withheld while af runs an automatic preserve-push for this session"
	refusePushNoLogin          = "the daemon box has no GitHub login for this origin's host: run gh auth login there, or set GH_TOKEN for the daemon"
	refusePushSandboxCreated   = "push credentials go only to a session the operator created; this one was started by another session's af, or predates af recording who creates a session (re-create it to make it eligible)"
	refusePushWrongForward     = "push credentials are answered only through the session's own ssh forward"
)

// errGitCredentialOperator refuses the operator's own authority. Not a sandbox
// refusal: the operator is not a sandbox, and its error is not scrubbed.
var errGitCredentialOperator = errors.New("GitCredential answers only a sandbox session's own callback credential")

func (s *pushCredentialState) token(ctx context.Context, o pushcred.Origin) (string, error) {
	if s.tokenFor != nil {
		return s.tokenFor(ctx, o)
	}
	return s.source.Token(ctx, o)
}

// instancePushPlacement and instancePushOrigin read the two session facts the
// licence needs. Package vars, like instanceBackendType, so a test can place a
// session without provisioning one.
var (
	instancePushPlacement = func(i *session.Instance) (session.PushPlacement, bool) { return i.PushCredentialPlacement() }
	instancePushOrigin    = func(i *session.Instance) (pushcred.Origin, bool) { return i.PushCredentialOrigin() }
)

// gitCredential is the /v1/GitCredential handler.
func (s *controlServer) gitCredential(ctx context.Context, req GitCredentialRequest, resp *GitCredentialResponse) error {
	owner, isSandbox := sandboxOwner(ctx)
	if !isSandbox {
		return errGitCredentialOperator
	}
	if !viaSandboxEndpoint(ctx) {
		return sandboxRefusal(refusePushOverMainListener)
	}
	if err := s.requireManagerReady(); err != nil {
		return err
	}
	ask := pushAsk{owner: owner, grant: admittedSandboxCredential(ctx), carrier: carrierPGID(ctx), req: req}
	token, err := s.manager.pushCredentialFor(ctx, ask)
	if err != nil {
		return err
	}
	resp.Username = pushCredentialUsername
	resp.Password = token
	return nil
}

// testHookPushBeforeFinalCheck runs between the second authorization pass and the
// final liveness check. Tests only.
var testHookPushBeforeFinalCheck = func() {}

// pushAsk is one request, as the gate and the endpoint admitted it: the owning
// session, the very credential it presented, and the process group of the
// connection's peer (the forward it arrived through).
type pushAsk struct {
	owner, grant string
	carrier      int
	req          GitCredentialRequest
}

// pushCredentialFor authorizes the request, reads the token, and authorizes
// again: the read can take seconds (a gh run), and a session archived, killed,
// replaced or fenced meanwhile must not be answered with a token its own end was
// meant to stop. A LAST liveness check follows, and only then is the answer
// logged, so the audit line records what was actually sent.
func (m *Manager) pushCredentialFor(ctx context.Context, ask pushAsk) (string, error) {
	if err := m.awaitOwnCreate(ctx, ask.owner); err != nil {
		return "", err
	}
	origin, pass, err := m.authorizePushCredential(ctx, ask)
	if err != nil {
		return "", err
	}
	token, err := m.pushTokenFor(ctx, ask.owner, pass.inst.Path, origin)
	if err != nil {
		return "", err
	}
	again, pass, err := m.authorizePushCredential(ctx, ask)
	if err != nil {
		return "", err
	}
	if again != origin {
		// The daemon checkout's origin moved between the two checks: the token
		// read was for a remote this session no longer has.
		return "", sandboxRefusal(refusePushOtherRepo)
	}
	testHookPushBeforeFinalCheck()
	if err := m.pushStillLive(ctx, ask, pass); err != nil {
		m.info().Printf("push credential: refused session %s for https://%s/%s at the final check: %v", ask.owner, origin.Host, origin.Path, err)
		return "", err
	}
	m.info().Printf("push credential: answered session %s for https://%s/%s", ask.owner, origin.Host, origin.Path)
	return token, nil
}

// pushCreateSettleWait bounds how long a credential request waits for its own
// session's create to commit (#8673), and pushCreateSettlePoll how often it
// looks. Within the in-session client's 30s fetch budget, leaving the rest for
// the authorization and the token read. The wait is a var so a test can
// shorten it.
var pushCreateSettleWait = 15 * time.Second

const pushCreateSettlePoll = 50 * time.Millisecond

// awaitOwnCreate waits while owner's own create is still in flight (#8673).
// The create delivers the first prompt BEFORE it commits the row to the roster
// (manager_create.go: StartAndSendPrompt, then the persist section), so an
// agent that runs gh or git at once asks while only the pending projection
// exists, and the row lookup below would refuse it as not live. This only
// WAITS: it authorizes nothing, and returns nil once the row is committed or
// the create is gone, after which every rule runs on the committed row
// exactly as for a later request. A create that is still pending after the
// bound is refused with a text that says it may pass by itself.
func (m *Manager) awaitOwnCreate(ctx context.Context, owner string) error {
	deadline := time.Now().Add(pushCreateSettleWait)
	for m.createPending(owner) {
		if !time.Now().Before(deadline) {
			return sandboxRefusal(refusePushStillStarting)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pushCreateSettlePoll):
		}
	}
	return nil
}

// createPending reports whether owner has no tracked row but a create in
// flight. The create inserts the row before it drops the pending entry, under
// m.mu both, so a successful create never reads as neither.
func (m *Manager) createPending(owner string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if inst, _ := m.trackedSessionByIDLocked(owner); inst != nil {
		return false
	}
	for _, p := range m.pendingCreates {
		if p.ID == owner {
			return true
		}
	}
	return false
}

// authorizePushCredential applies every rule but the token read, and returns the
// origin the request may be answered for and the row it authorized. Its one
// blocking step, reading the daemon checkout's origin (a git run), comes FIRST;
// every rule that can change runs after it, and the liveness of the row and of
// the very credential presented runs LAST, after every lock and read the others
// take. It also returns what the pass authorized (pushPass), which the final
// check re-validates. ctx bounds the hook licence probe threaded through
// placementLicensed/pushStillLive; the route's request context honours a
// client disconnect there too.
func (m *Manager) authorizePushCredential(ctx context.Context, ask pushAsk) (pushcred.Origin, pushPass, error) {
	none := pushPass{}
	inst, err := m.pushCredentialRow(ask.owner, nil)
	if err != nil {
		return pushcred.Origin{}, none, err
	}
	origin, originOK := instancePushOrigin(inst)
	if _, err := m.pushCredentialRow(ask.owner, inst); err != nil {
		return pushcred.Origin{}, none, err
	}
	backend := instanceBackendType(inst)
	if backend != "ssh" && backend != "sandbox" && backend != "remote" {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushNotLicensed)
	}
	// The creator rule belongs to machines that outlive a session: code that
	// ran on an opted-in machine before its session came from anywhere, so only
	// operator-made sessions are lent credentials there. A provision_cmd hook
	// sandbox is made FOR its session and dies with it — the taint model's
	// whole premise is absent — so the rule takes its hook form instead: a
	// session another session created is lent only when its creator passed the
	// push-eligibility check the scoped create stamps on the row at create time
	// (#8267 review, P2-1) — evaluated whatever the licence read then, so a
	// lane dispatched while the licence was off stays refused if it is turned
	// on. The stamp is durable provenance, not a live re-check: an eligible
	// creator that later loses its standing keeps the lanes it dispatched
	// (they answer under their own licence, liveness and taint gates), and a
	// row written before the stamp existed has none — it fails closed.
	if !(inst.OperatorCreated() || (backend == "remote" && inst.CreatorPushEligible())) {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushSandboxCreated)
	}
	placement, ok := instancePushPlacement(inst)
	if !ok || !m.placementLicensed(ctx, inst, placement, backend) {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushNotLicensed)
	}
	machine := placement.Machine.Identity()
	if machine.Unproven != "" {
		m.info().Printf("push credential: withheld from session %s: af can't establish which machine its host is, because %s", ask.owner, machine.Unproven)
		return pushcred.Origin{}, none, sandboxRefusal(refusePushHostUnproven)
	}
	if !m.pushTaintsRestored() {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushTaintsLoading)
	}
	if err := m.grantRefusal(ask.owner, machine, ""); err != nil {
		return pushcred.Origin{}, none, err
	}
	if m.pushCreds.autoPushFenced(inst.ID, placement.CallbackRef) {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushAutoPreserve)
	}
	if !carriedByOwnForward(ask.carrier, placement.CallbackRef) {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushWrongForward)
	}
	if !originOK {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushNoOrigin)
	}
	if !origin.Matches(ask.req.Protocol, ask.req.Host, ask.req.Path) {
		return pushcred.Origin{}, none, sandboxRefusal(refusePushOtherRepo)
	}
	pass := pushPass{inst: inst, machine: machine, placement: placement, backend: backend}
	if err := m.pushStillLive(ctx, ask, pass); err != nil {
		return pushcred.Origin{}, none, err
	}
	return origin, pass, nil
}

// pushPass is what one authorization pass established: the row, the machine
// identity it resolved, and the placement and backend it licensed.
type pushPass struct {
	inst      *session.Instance
	machine   session.MachineIdentity
	placement session.PushPlacement
	backend   string
}

// pushCredentialRow finds the owner's tracked row. want, when set, is the row an
// earlier step found: a different object under the same id is a replacement, and
// is refused rather than trusted.
func (m *Manager) pushCredentialRow(owner string, want *session.Instance) (*session.Instance, error) {
	m.mu.Lock()
	inst, _ := m.trackedSessionByIDLocked(owner)
	m.mu.Unlock()
	if inst == nil || (want != nil && inst != want) {
		return nil, sandboxRefusal(refusePushNotLive)
	}
	return inst, nil
}

// pushStillLive is the last check of every pass: the machine is still untainted
// (the ledger read again, with the identity the pass resolved, so a taint a
// placement recorded during any earlier step of this pass, the blocking carrier
// lookup included, is seen; Codex P1 on #6433). Then, all from memory and after
// that blocking read, the licence still holds and no automatic push has fenced
// the runtime (Codex P1 on #6433: a change made while the read waited for its
// lock), and the row is still the one authorized, still live, and the
// credential the request presented is still that row's. ctx bounds the licence
// re-read a hook placement takes here, the same bounded probe the first pass
// ran.
func (m *Manager) pushStillLive(ctx context.Context, ask pushAsk, pass pushPass) error {
	inst := pass.inst
	if err := m.grantRefusal(ask.owner, pass.machine, " at the final check"); err != nil {
		return err
	}
	if !m.placementLicensed(ctx, pass.inst, pass.placement, pass.backend) {
		return sandboxRefusal(refusePushNotLicensed)
	}
	if m.pushCreds.autoPushFenced(inst.ID, pass.placement.CallbackRef) {
		return sandboxRefusal(refusePushAutoPreserve)
	}
	if _, err := m.pushCredentialRow(ask.owner, inst); err != nil {
		return err
	}
	// Deleting is the composed projection of BOTH teardown ops, and only one of
	// them refuses here. OpKilling is the session ending: nothing it asks for is
	// lent to. OpArchiving is the row's own in-flight archive — BeginArchive
	// raises the fence BEFORE the pre-archive push runs and leaves liveness live
	// until CommitArchive, so the push's credential request arrives on a row that
	// reads exactly like this — and answering it is what the route is for, the
	// same shape as the in-flight reprovision provisionPushRow admits on
	// OpRestoring.
	deleting := inst.GetStatus() == session.Deleting && inst.GetInFlightOp() != session.OpArchiving
	if inst.IsResting() || deleting || !m.sandboxTokens.stillGrants(ask.owner, ask.grant) {
		return sandboxRefusal(refusePushNotLive)
	}
	return nil
}

// hookRepoProbeBudget bounds each repo-config resolve attempt under
// hookPushLicenceForRoot. The unbounded RepoFromPath/ResolveConfigForRepo run
// git and the config-file reads under context.Background() (config/repo.go:
// RepoFromPathContext's contract), so a git wedged on a stalled mount never
// returns and the classify-and-retry loop below never engages — the loop only
// classifies errors a call RETURNS. The bounded variants turn a stall into
// context.DeadlineExceeded, which ResolveWentUnanswered classifies as
// unanswered, so the retry loop reaches its intended fail-closed path.
// Mirrors daemon/project_identity.go's projectRepoProbeBudget (a stalled
// checkout must not hold the gate) and the session-side twin's
// hookProbeResolveBudget.
var hookRepoProbeBudget = 2 * time.Second

// repoConfigFor resolves the configuration of the repository at root the same
// way the session package's runtimes resolve it — RepoFromPath first, so a
// linked worktree or a path inside the checkout lands on the right identity.
// A var so tests can license a session without writing config files.
//
// Each attempt is bounded by ctx (clamped to hookRepoProbeBudget): a wedged git
// or a stalled mount turns into context.DeadlineExceeded instead of blocking
// the first attempt forever. The caller's ctx is honored too — a request
// cancelled by a client disconnect or a provision-time teardown breaks the
// probe even before the budget elapses.
var repoConfigFor = func(ctx context.Context, root string) (*config.ResolvedConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, hookRepoProbeBudget)
	defer cancel()
	repo, err := config.RepoFromPathContext(ctx, root)
	if err != nil {
		return nil, err
	}
	// Strict: which credential a project is lent, and whether it is lent one,
	// need the project's COMPLETE personal policy. The ordinary resolve turns
	// an unreadable registry into "no personal layer", which would drop a
	// project's narrow token source (lending the daemon's login) or its
	// push = false (review on #8662).
	return config.ResolveConfigForRepoContextStrict(ctx, repo)
}

// hookPushLicenceAttempts is how many times the hook push-licence probe asks
// the repo config before failing closed. Every failure — not only the
// "git never answered" class — is retried, so a transient environmental
// failure (a *fs.PathError read from EMFILE/ENFILE/EIO, a git child that
// completed with a transient nonzero exit) is not fabricated as a final
// "not licensed" verdict on the first try. A genuine verdict (not-a-repo,
// invalid config) fails every attempt identically, so retrying it costs only
// the budget and loses nothing. Mirrors the session-side hook probe
// (hookProbeAttempts) and the launch-class resolver
// (launchConfigResolveAttempts).
var (
	hookPushLicenceAttempts   = 3
	hookPushLicenceRetryPause = 250 * time.Millisecond
)

// hookPushLicenceForRoot reports whether the project owning root opts its
// provision_cmd hook sandboxes into push credentials (hook_credentials.push),
// resolved live on every read — a config write needs no restart, and the
// licence's disappearance withholds the next answer rather than the one after.
//
// A repo probe that FAILS — whether the transient "git never answered" class
// (config.ResolveWentUnanswered, #3500) or a transient environmental failure
// (a *fs.PathError read from EMFILE/ENFILE/EIO, a git child that completed
// with a transient nonzero exit) — is retried a bounded number of times
// before failing closed. Failing closed is correct for a GITHUB TOKEN gate: a
// token must never be handed out without confirmed authorization. But the
// retry ensures a transient load spike (or a transient fs error) does not
// turn into a spurious refusal, and the warning on persistent failure makes
// it visible rather than a bare "not licensed" the operator cannot
// distinguish from "the project didn't opt in." A genuine verdict (not-a-repo,
// invalid config) fails every attempt identically, so retrying it costs only
// the budget and loses nothing. This is the daemon-side twin of the
// session-side hookUsesProvisionCmd gate; both must classify and retry every
// error so the two cannot disagree when the mint's probe and the provision's
// independent resolve race.
//
// ctx bounds each attempt (clamped to hookRepoProbeBudget): a wedged git on a
// stalled mount returns context.DeadlineExceeded on the first attempt instead
// of hanging forever, so the retry loop can classify it. Route callers thread
// the request context so a client disconnect breaks an in-flight probe too;
// the provision seam passes context.Background() and relies on the per-attempt
// budget alone.
func hookPushLicenceForRoot(ctx context.Context, root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	resolved, attempts, err := resolvePushProjectConfig(ctx, root)
	if err == nil {
		return resolved != nil && resolved.HookCredentials.Push
	}
	if ctx.Err() != nil {
		// The caller hung up (#8673): the route's request context ends only
		// when its client closes the connection. Nobody is left to refuse.
		log.InfoLog.Printf("hook push credential: stopped confirming the push licence for %q: the request was abandoned by its caller (%v)", root, ctx.Err())
		return false
	}
	log.WarningLog.Printf("hook push credential: could not resolve the project config for %q to confirm its push licence after %d attempts — refusing until it can be read: %v", root, attempts, err)
	return false
}

// resolvePushProjectConfig is the bounded, retried repo-config resolve every
// push-credential read of a project's config shares: the hook licence and the
// token source (#8655). It returns the attempts it made, for the caller's log.
func resolvePushProjectConfig(ctx context.Context, root string) (*config.ResolvedConfig, int, error) {
	attempts := hookPushLicenceAttempts
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 && ctx.Err() != nil {
			// A caller that went away is not a transient failure: another
			// attempt would only fail the same way.
			return nil, attempt - 1, lastErr
		}
		if attempt > 1 && hookPushLicenceRetryPause > 0 {
			time.Sleep(hookPushLicenceRetryPause)
		}
		resolved, err := repoConfigFor(ctx, root)
		if err == nil {
			return resolved, attempt, nil
		}
		lastErr = err
	}
	return nil, attempts, lastErr
}

// hookPushLicensed is hookPushLicenceForRoot for the session's own repository:
// the project licence is the ONLY licence a hook placement knows — there is no
// machine-level opt-in because the machine itself is per-session.
func (m *Manager) hookPushLicensed(ctx context.Context, inst *session.Instance) bool {
	if inst == nil {
		return false
	}
	return hookPushLicenceForRoot(ctx, inst.Path)
}

// placementLicensed is PushPlacement.Licensed with each licence resolved the
// way its placement kind needs it: the global file for ssh/sandbox, and the
// session's own project for a provision_cmd hook sandbox. ctx bounds the hook
// licence probe; non-hook backends need no repo read.
func (m *Manager) placementLicensed(ctx context.Context, inst *session.Instance, p session.PushPlacement, backend string) bool {
	hookLicensed := false
	if p.Hook && backend == "remote" {
		hookLicensed = m.hookPushLicensed(ctx, inst)
	}
	return p.Licensed(m.Config(), backend, hookLicensed)
}

// --- the provision-time fetch ------------------------------------------------
//
// pushCredentialForProvision answers the ONE credential request that runs
// before its session's callback carrier exists: a provision_cmd hook sandbox's
// clone (#5571). It is not a route — the caller is the daemon's own provision
// loop, which mintForProvision gave the session.PushCredentialSource seam — so
// the route's carrier checks do not apply (the daemon is the carrier), and the
// clone URL is the session's own origin by construction rather than a value a
// remote host chose. What remains is the route's gate set, re-checked live:
//
//   - the row exists AND provisioning it is legitimate — a pending create (the
//     clone runs before the row commits; the pending row is how the fetch knows
//     the session exists) or a tracked row mid-reprovision on the remote
//     backend, neither resting nor being deleted;
//   - the session's project licenses hook sandboxes;
//   - the clone URL parses as an HTTPS GitHub origin;
//   - no taint or unconfirmed ledger entry blocks it;
//   - the minted callback grant still stands, OR the mint was refused — the
//     fetch exists to feed the clone, which needs the GitHub token regardless
//     of the callback's availability. A refused mint (endpoint down, fence
//     invalidated) is tracked so the fetch can distinguish it from a REVOKED
//     grant: a revocation tears the session down and must withhold the token,
//     a refusal degrades to callback-less and the clone still authenticates
//     (#5571 W3.1, #8267);
//   - and after the (possibly seconds-long) token read the gates still stand:
//     row live, grant minted or refused, licence on — the route's post-read
//     recheck.
//
// The session itself is authenticated by the ssh channel the clone rides, not
// by a credential it presents — which is what the in-session route's
// carriedByOwnForward is the remote-side proof of.
func (m *Manager) pushCredentialForProvision(ctx context.Context, owner, cloneURL string) (string, error) {
	pending, inst, err := m.provisionPushRow(owner)
	if err != nil {
		return "", err
	}
	origin, ok := pushcred.ParseOrigin(cloneURL, os.Getenv("GH_HOST"))
	if !ok {
		return "", sandboxRefusal(refusePushNoOrigin)
	}
	// The licence is the session's project's — the tracked row's checkout, or
	// the pending row's recorded identity path. Nothing else qualifies it.
	licenceRoot := ""
	switch {
	case inst != nil:
		licenceRoot = inst.Path
	case pending.ID != "":
		licenceRoot = pending.Worktree.RepoPath
	}
	if !hookPushLicenceForRoot(ctx, licenceRoot) {
		return "", sandboxRefusal(refusePushNotLicensed)
	}
	if !m.pushTaintsRestored() {
		return "", sandboxRefusal(refusePushTaintsLoading)
	}
	// A hook sandbox names no machine — the empty identity taints nothing and
	// shares nothing; what grantRefusal still enforces is the unconfirmed
	// ledger, which withholds everywhere by design.
	if err := m.grantRefusal(owner, session.MachineIdentity{}, " during its provision"); err != nil {
		return "", err
	}
	ref := m.sandboxTokens.refFor(owner)
	if ref == "" {
		// ref is empty either because the mint was REFUSED (endpoint down,
		// fence invalidated — recorded in mintRefused) or because the grant
		// was REVOKED (teardown). A refusal degrades: the clone still needs
		// the GitHub token and the session provisions without callback
		// (#5571 W3.1, #8267). A revocation is a teardown — withhold.
		if !m.sandboxTokens.mintWasRefused(owner) {
			return "", sandboxRefusal(refusePushNotLive)
		}
	}
	if inst != nil && m.pushCreds.autoPushFenced(inst.ID, ref) {
		return "", sandboxRefusal(refusePushAutoPreserve)
	}
	token, err := m.pushTokenFor(ctx, owner, licenceRoot, origin)
	if err != nil {
		return "", err
	}
	// The token read can take seconds; the answer is authorized only if the
	// gates still stand after it — row live, grant minted or refused, licence
	// on, and no unconfirmed ledger entry recorded during the read — the same
	// recheck the route applies through pushStillLive after its read. A
	// revocation during the read clears mintRefused (revoke clears it), so the
	// refused-mint allowance does not survive a teardown.
	if _, _, err := m.provisionPushRow(owner); err != nil {
		return "", err
	}
	if m.sandboxTokens.refFor(owner) == "" && !m.sandboxTokens.mintWasRefused(owner) {
		return "", sandboxRefusal(refusePushNotLive)
	}
	if !hookPushLicenceForRoot(ctx, licenceRoot) {
		return "", sandboxRefusal(refusePushNotLicensed)
	}
	if err := m.grantRefusal(owner, session.MachineIdentity{}, " during its provision"); err != nil {
		return "", err
	}
	m.info().Printf("push credential: answered session %s's provision-time clone for https://%s/%s", owner, origin.Host, origin.Path)
	return token, nil
}

// provisionPushRow is the row lookup the provision-time fetch is gated on. The
// pending create is admitted — its clone runs before the row commits, and the
// caller is that row's own provisioner, the only code holding the seam. A
// tracked row qualifies only on the remote backend (a restore's re-provision
// reaches the same clone) and only while it is not deleting; a resting row is
// admitted only mid-restore, when its OpRestoring fence is the authorized
// in-flight reprovision itself rather than a settled inert state.
func (m *Manager) provisionPushRow(owner string) (pending session.InstanceData, inst *session.Instance, err error) {
	m.mu.Lock()
	inst, _ = m.trackedSessionByIDLocked(owner)
	if inst == nil {
		for _, p := range m.pendingCreates {
			if p.ID == owner {
				pending = p
				break
			}
		}
	}
	m.mu.Unlock()
	switch {
	case inst != nil:
		if instanceBackendType(inst) != "remote" {
			return session.InstanceData{}, nil, sandboxRefusal(refusePushNotLicensed)
		}
		// The creator rule's hook form, same as the route's: a sandbox-created
		// row is lent only on its stamped create-time verdict — a lane
		// dispatched while the licence was off does not gain a credentialed
		// RE-provision when the licence turns on (#8267 review, P2-1).
		if !inst.OperatorCreated() && !inst.CreatorPushEligible() {
			return session.InstanceData{}, nil, sandboxRefusal(refusePushSandboxCreated)
		}
		if inst.GetStatus() == session.Deleting {
			return session.InstanceData{}, nil, sandboxRefusal(refusePushNotLive)
		}
		// A restore's re-provision reaches this same clone while the row is
		// still fenced: LiveLost + OpRestoring is the explicitly authorized
		// in-flight reprovision — a settled resting row is not.
		if inst.IsResting() && inst.GetInFlightOp() != session.OpRestoring {
			return session.InstanceData{}, nil, sandboxRefusal(refusePushNotLive)
		}
		return session.InstanceData{}, inst, nil
	case pending.ID != "":
		// The pending row was stamped by the same create gate: an ineligible
		// creator's lane admitted while the licence was off reaches this clone
		// only if the licence lands mid-create — the stamp still refuses it.
		if !(pending.CreatedByOperator && pending.CreatedBySandbox == "") && !pending.CreatorPushEligible {
			return session.InstanceData{}, nil, sandboxRefusal(refusePushSandboxCreated)
		}
		return pending, nil, nil
	}
	return session.InstanceData{}, nil, sandboxRefusal(refusePushNotLive)
}
