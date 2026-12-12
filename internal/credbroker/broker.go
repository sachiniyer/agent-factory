// Package credbroker is af's credential broker for the agents whose OAuth
// login ROTATES — claude and codex (#8340).
//
// Both agents keep an access token and a refresh token in one file in the
// account directory, and both rotate the refresh token on every use. A copy of
// that file in two places is two independent refreshers holding one refresh
// token: whichever spends it second presents a token the provider has already
// rotated, and refresh-token reuse detection revokes the whole login. That is
// the failure #8340 recorded: four sandboxes seeded with one claude account
// all refreshed within minutes of each other and the account was logged out.
//
// The broker makes the daemon the single refresher for an account that backs an
// off-box synced scope. It refreshes ahead of expiry — Lead before the access
// token runs out, well before either agent's own threshold — under the agent's
// own cross-process lock where the agent has one, commits behind a
// compare-and-swap, and records a per-account status file the CLI reads. It
// never reads a credential it does not have to, never writes one on failure,
// and never logs, returns or records token material: every message it builds
// is fixed text plus an HTTP status and a sanitized OAuth error code.
//
// Accounts that back no off-box scope are not brokered: local sessions run on
// the account directory itself and their agent refreshes it, serialized by the
// agent's own re-read-before-refresh (and lock, for claude). The daemon decides
// the set; this package only acts on the account it is handed.
package credbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// The agents whose login rotates. The values are the agent names af uses
// everywhere else (tmux.ProgramClaude, tmux.ProgramCodex); this package does
// not import tmux to say so.
const (
	Claude = "claude"
	Codex  = "codex"
)

// credentialFiles is the file, relative to an account directory, that holds a
// rotating agent's login — the same names session.accountCredentialRel syncs.
var credentialFiles = map[string]string{
	Claude: ".credentials.json",
	Codex:  "auth.json",
}

// CredentialFile is the rotating credential file of agent, relative to an
// account directory, and false for an agent whose login does not rotate.
func CredentialFile(agent string) (string, bool) {
	rel, ok := credentialFiles[agent]
	return rel, ok
}

// Rotating reports whether af brokers agent's login: claude and codex. Devin's
// API token and gemini's Google login do not rotate this way and keep today's
// sync unchanged.
func Rotating(agent string) bool {
	_, ok := credentialFiles[agent]
	return ok
}

// Lead is how far ahead of the access token's expiry the broker refreshes.
//
// Both agents start their own proactive refresh 5 minutes before expiry —
// claude 2.1.112's isOAuthTokenExpired is `Date.now()+300000 >= expiresAt`,
// codex 0.174's CHATGPT_ACCESS_TOKEN_REFRESH_WINDOW_MINUTES is 5 — so a broker
// that is running refreshes about 25 minutes before any local agent would
// consider it, and that agent's guarded re-read adopts the broker's token
// instead of spending the refresh token itself. The margin also gives a failing
// refresh about half an hour of retries, and the operator a loud status, before
// any session notices.
const Lead = 30 * time.Minute

// maxCredentialBytes bounds a credential file the broker reads. Real ones are a
// few KiB; the bound matches the sync's own per-file bound.
const maxCredentialBytes = 1 << 20

// Account is one registered account the daemon asks the broker about.
type Account struct {
	Agent string
	Name  string
	// Dir is the account's directory (agentaccount.Dir): the agent's home.
	Dir string
}

// Outcome is what one Tick did.
type Outcome int

const (
	// OutcomeIdle: nothing was due — the token is fresh, or the agent does not
	// rotate.
	OutcomeIdle Outcome = iota
	// OutcomeRefreshed: the broker refreshed the login and committed it to the
	// account directory. The daemon pushes it to the account's off-box scopes.
	OutcomeRefreshed
	// OutcomeSkipped: a refresh was due but the broker stood aside this tick —
	// the agent holds its refresh lock, someone else refreshed first, or the
	// previous failure's backoff has not elapsed.
	OutcomeSkipped
	// OutcomeFailed: the refresh ran and failed; the status says why.
	OutcomeFailed
	// OutcomeUnsupported: the broker cannot refresh this account at all (an
	// unknown credential format, a Keychain login, a non-file codex store).
	OutcomeUnsupported
)

// Result is what one Tick did, and the status it left on disk.
type Result struct {
	Outcome Outcome
	Status  Status
}

// Broker refreshes rotating accounts. The zero value is not usable; use New.
type Broker struct {
	home   string
	client *http.Client
	now    func() time.Time
	goos   string
	// endpoints overrides tokenEndpoints, per agent. Only this package's tests
	// set it: a refresh token must never be redirectable from configuration
	// or the environment.
	endpoints map[string]string
	warnf     func(format string, args ...any)

	warnMu sync.Mutex
	warned map[string]string // account dir -> last warned message
}

// New returns a broker that records status under the agent-factory home.
func New(home string) *Broker {
	return &Broker{
		home:   home,
		client: newHTTPClient(),
		now:    time.Now,
		goos:   runtime.GOOS,
		warnf:  log.WarningLog.Printf,
	}
}

// accountLocks serializes the broker per account directory across every Broker
// in the process: the daemon loop and a sync-in that refreshes first (#8340)
// must never refresh one account twice at once.
var accountLocks sync.Map // cleaned dir -> *sync.Mutex

func accountLock(dir string) *sync.Mutex {
	mu, _ := accountLocks.LoadOrStore(filepath.Clean(dir), &sync.Mutex{})
	return mu.(*sync.Mutex)
}

// fileLocks serializes every in-process commit to one credential file: the
// broker's and the off-box write-back's (session.commitPulledCredential).
var fileLocks sync.Map // cleaned path -> *sync.Mutex

// LockFile takes the process-wide commit lock for one registry credential file
// and returns its release. Every in-process writer of an account's credential
// file holds it across its read-compare-write, so no two of them interleave.
func LockFile(path string) (unlock func()) {
	mu, _ := fileLocks.LoadOrStore(filepath.Clean(path), &sync.Mutex{})
	l := mu.(*sync.Mutex)
	l.Lock()
	return l.Unlock
}

// Tick refreshes acct's login when its access token expires within Lead, and
// records the outcome in the account's status file. It is safe to call at any
// cadence and from any goroutine: calls for one account serialize, and a call
// with nothing due reads one file and returns.
func (b *Broker) Tick(ctx context.Context, acct Account) Result {
	rel, ok := CredentialFile(acct.Agent)
	if !ok {
		return Result{Outcome: OutcomeIdle}
	}
	mu := accountLock(acct.Dir)
	mu.Lock()
	defer mu.Unlock()

	prev, _ := b.loadStatus(acct)
	now := b.now()
	path := filepath.Join(acct.Dir, rel)

	if reason := b.unsupportedReason(acct); reason != "" {
		return b.record(acct, prev, Status{State: StateUnsupported, Message: reason}, OutcomeUnsupported)
	}
	data, err := readCredential(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return b.record(acct, prev, Status{
				State:   StateLoginRequired,
				Message: fmt.Sprintf("the account holds no %s; log in with af accounts login %s %s", rel, acct.Agent, acct.Name),
			}, OutcomeFailed)
		}
		return b.record(acct, prev, b.failure(prev, now, "", "af could not read the account's credential file: "+describeReadError(err)), OutcomeFailed)
	}
	version := digest(data)
	// A terminal verdict holds until the file changes: a dead login stays dead
	// until someone logs in again, and an unknown format stays unknown until
	// the agent rewrites it.
	if (prev.State == StateLoginRequired || prev.State == StateUnsupported) && prev.CredentialVersion == version {
		return Result{Outcome: OutcomeSkipped, Status: prev}
	}
	cred, err := parseCredential(acct.Agent, data)
	if err != nil {
		st := Status{State: StateUnsupported, Message: "unsupported credential format: " + err.Error(), CredentialVersion: version}
		return b.record(acct, prev, st, OutcomeUnsupported)
	}
	expiry := cred.expiry()
	if expiry.Sub(now) > Lead {
		st := prev
		st.State, st.Message, st.Failures = StateOK, "", 0
		st.NextAttemptAt, st.CredentialVersion = time.Time{}, version
		st.AccessExpiresAt = expiry
		return b.record(acct, prev, st, OutcomeIdle)
	}
	if prev.State == StateRefreshFailed && prev.CredentialVersion == version && now.Before(prev.NextAttemptAt) {
		return Result{Outcome: OutcomeSkipped, Status: prev}
	}
	return b.refresh(ctx, acct, prev, path, version)
}

// refresh performs one refresh of a login that is due, under the agent's own
// cross-process lock (claude) and behind a compare-and-swap commit.
func (b *Broker) refresh(ctx context.Context, acct Account, prev Status, path, version string) Result {
	now := b.now()
	release, held, err := acquireAgentLock(acct, b.now)
	if err != nil {
		return b.record(acct, prev, b.failure(prev, now, version, "af could not take the agent's refresh lock: "+describeReadError(err)), OutcomeFailed)
	}
	if held {
		// The agent itself is refreshing; its result lands in the file and the
		// next tick adopts it. Not a failure, and not news.
		return Result{Outcome: OutcomeSkipped, Status: prev}
	}
	defer release()

	// Re-read under the lock: an agent that refreshed between the decision
	// and the lock has already done the work, and its refresh token is the
	// only live one.
	data, err := readCredential(path)
	if err != nil || digest(data) != version {
		return Result{Outcome: OutcomeSkipped, Status: prev}
	}
	cred, err := parseCredential(acct.Agent, data)
	if err != nil {
		return Result{Outcome: OutcomeSkipped, Status: prev}
	}
	endpoint, err := b.endpointFor(acct.Agent, cred)
	if err != nil {
		st := Status{State: StateUnsupported, Message: err.Error(), CredentialVersion: version}
		return b.record(acct, prev, st, OutcomeUnsupported)
	}
	resp, err := b.exchange(ctx, endpoint, cred)
	if err != nil {
		var rerr *refreshError
		if errors.As(err, &rerr) && rerr.loginRequired() {
			st := Status{
				State: StateLoginRequired,
				Message: fmt.Sprintf("%s; log in again with af accounts login %s %s",
					rerr.Error(), acct.Agent, acct.Name),
				CredentialVersion: version,
			}
			st.LastSuccessAt, st.AccessExpiresAt = prev.LastSuccessAt, cred.expiry()
			return b.record(acct, prev, st, OutcomeFailed)
		}
		return b.record(acct, prev, b.failure(prev, now, version, "refresh failed: "+err.Error()), OutcomeFailed)
	}
	next, expiry, err := cred.apply(resp, b.now())
	if err != nil {
		return b.record(acct, prev, b.failure(prev, now, version, "refresh failed: "+err.Error()), OutcomeFailed)
	}
	if err := commitCredential(acct, path, version, next); err != nil {
		return b.record(acct, prev, b.failure(prev, now, version, err.Error()), OutcomeFailed)
	}
	st := Status{State: StateOK, LastSuccessAt: b.now(), AccessExpiresAt: expiry, CredentialVersion: digest(next)}
	return b.record(acct, prev, st, OutcomeRefreshed)
}

// errCredentialMoved is the commit's verdict when the file changed between the
// broker's read and its write: some other writer ignored the lock (or the agent
// has none — codex). The broker's new token is discarded rather than clobber
// the other writer's, and the operator is told the login may need repair.
var errCredentialMoved = errors.New("the credential file changed while af was refreshing it, so af did not write its refresh; " +
	"another process refreshed the same login concurrently, and the account may need a fresh login if the provider revoked it")

// commitCredential writes next over path only while path still holds the
// version the refresh was made from — under the in-process commit lock and,
// for codex, codex's own commit flock, the protocol codex's persist_tokens uses.
func commitCredential(acct Account, path, version string, next []byte) error {
	unlock := LockFile(path)
	defer unlock()
	if acct.Agent == Codex {
		release, err := lockCodexCommit(path)
		if err != nil {
			return fmt.Errorf("af refreshed the login but could not take codex's commit lock to write it: %s", describeReadError(err))
		}
		defer release()
	}
	cur, err := readCredential(path)
	if err != nil {
		return fmt.Errorf("af refreshed the login but could not re-read the credential file to commit it: %s", describeReadError(err))
	}
	if digest(cur) != version {
		return errCredentialMoved
	}
	if err := writeFileAtomic0600(path, next); err != nil {
		return fmt.Errorf("af refreshed the login but could not write it: %s", describeReadError(err))
	}
	return nil
}

// unsupportedReason names why the broker cannot refresh acct at all, or "".
func (b *Broker) unsupportedReason(acct Account) string {
	switch acct.Agent {
	case Claude:
		if b.goos == "darwin" {
			// claude 2.1.112's secure storage on darwin is the Keychain with the
			// plaintext file as a fallback (t3()), and it reads the Keychain first:
			// a refresh written to .credentials.json would be ignored by every
			// local claude, which would then spend the same refresh token itself.
			return "claude on macOS keeps its live login in the Keychain, not in .credentials.json, so af cannot refresh it without racing claude"
		}
	case Codex:
		store, set, err := codexCredentialStore(acct.Dir)
		if err != nil {
			return "af could not read the account's config.toml to confirm codex keeps its login in auth.json"
		}
		if set && !strings.EqualFold(store, "file") {
			return fmt.Sprintf("the account sets cli_auth_credentials_store = %q, so codex does not keep its login in auth.json and af cannot refresh it", store)
		}
	}
	return ""
}

// failure is the status of a retryable failure: the attempt count grows and the
// next attempt backs off from one minute, doubling, to ten.
func (b *Broker) failure(prev Status, now time.Time, version, message string) Status {
	n := 1
	if prev.State == StateRefreshFailed {
		n = prev.Failures + 1
	}
	delay := time.Minute
	for i := 1; i < n && delay < 10*time.Minute; i++ {
		delay *= 2
	}
	if delay > 10*time.Minute {
		delay = 10 * time.Minute
	}
	return Status{
		State:             StateRefreshFailed,
		Message:           message,
		Failures:          n,
		NextAttemptAt:     now.Add(delay),
		CredentialVersion: version,
		LastSuccessAt:     prev.LastSuccessAt,
		AccessExpiresAt:   prev.AccessExpiresAt,
	}
}

// record stamps st, persists it when it differs from prev in anything but the
// attempt time, warns once per distinct failure message, and returns the
// result.
func (b *Broker) record(acct Account, prev, st Status, outcome Outcome) Result {
	st.Agent, st.Name = acct.Agent, acct.Name
	if outcome != OutcomeIdle {
		st.LastAttemptAt = b.now()
	} else {
		st.LastAttemptAt = prev.LastAttemptAt
	}
	if st.LastSuccessAt.IsZero() {
		st.LastSuccessAt = prev.LastSuccessAt
	}
	if !st.sameAs(prev) {
		if err := b.saveStatus(acct, st); err != nil {
			b.warnOnce(acct, "status:"+err.Error(), "account %s/%s: af could not record the credential broker's status: %v", acct.Agent, acct.Name, err)
		}
	}
	switch st.State {
	case StateRefreshFailed, StateLoginRequired, StateUnsupported:
		b.warnOnce(acct, string(st.State)+":"+st.Message, "account %s/%s: %s: %s", acct.Agent, acct.Name, st.State.Label(), st.Message)
	default:
		b.clearWarned(acct)
	}
	return Result{Outcome: outcome, Status: st}
}

func (b *Broker) warnOnce(acct Account, key, format string, args ...any) {
	b.warnMu.Lock()
	if b.warned == nil {
		b.warned = map[string]string{}
	}
	if b.warned[acct.Dir] == key {
		b.warnMu.Unlock()
		return
	}
	b.warned[acct.Dir] = key
	b.warnMu.Unlock()
	if b.warnf != nil {
		b.warnf(format, args...)
	}
}

func (b *Broker) clearWarned(acct Account) {
	b.warnMu.Lock()
	delete(b.warned, acct.Dir)
	b.warnMu.Unlock()
}

// readCredential reads a credential file: a regular file, bounded.
func readCredential(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCredentialBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), maxCredentialBytes)
	}
	return data, nil
}

// describeReadError renders a filesystem error without echoing anything but
// the operation and the reason: *fs.PathError carries a path, which is fine,
// and never file content.
func describeReadError(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Op + " " + pe.Path + ": " + pe.Err.Error()
	}
	return err.Error()
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeFileAtomic0600(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".af-broker-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
