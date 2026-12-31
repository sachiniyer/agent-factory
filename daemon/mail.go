package daemon

// The mailbox RPC handlers (#8235 PR 2): SendMail, CheckMail, ListMail,
// GetMail. Design: docs/dev/proposals/.../agent-mailbox/{api,technical}.md.
//
// THE SECURITY PROPERTY this file enforces:
//
//   - `from` is never taken from the request. The daemon stamps it from the
//     caller's identity: a session claim (session_id, resolved like every
//     other acting RPC — the local socket trusts its peer per technical.md)
//     gets its own title; a sessionless caller gets `human`; a sandbox
//     credential's caller IS the session it is bound to (the scoped wrappers
//     replace the claim, and a request `from` is refused outright).
//   - A caller reads only mail addressed to it. CheckMail/ListMail answer the
//     caller's own mailbox; GetMail returns a message only if the caller sent
//     it or is in its recipients. Reading another address's mail is a named
//     refusal, never an empty list.
//   - Everything is project-scoped: the store is keyed by the resolved
//     project's repo id and a session can never reach another project's.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/mail"
	"github.com/sachiniyer/agent-factory/session"
)

// maxMailWaitMs bounds CheckMail's wait_ms long-poll. Generous on purpose —
// waiting for work is the coordinator primitive the mailbox exists for — but
// still bounded so a mistyped value cannot hold a handler forever.
const maxMailWaitMs = 30 * 60 * 1000

// Stable refusal leads. The gob control socket flattens every handler error
// to its message string, so the CLI's exit-code mapping (api/mail.go) keys on
// these leads — they are the wire contract, same role as
// ScopedInstanceMissText. Changing one is a client-visible change.
const (
	MailUnknownRecipientLead  = "unknown mail recipient"
	MailStartingRecipientLead = "mail recipient is still starting"
	MailEmptyGroupLead        = "mail group expanded to no sessions"
	MailForeignMailboxLead    = "cannot read mail addressed to another address"
	MailCrossProjectLead      = "a session cannot send or read mail outside its project"
	MailBadRequestLead        = "invalid mail request"
	MailDispatchedLead        = "@dispatched is not wired yet"
	MailReservedTitleLead     = "session title collides with a reserved mail address"
	MailUnknownProjectLead    = "unknown mail project"
	MailNoReportToLead        = "no report_to on a sessionless caller"
)

// mailError is a refusal that carries its own HTTP status: rpcHandlerCtx
// honors the HTTPStatus() interface (daemon/httpserver.go), and on the gob
// socket only the message survives, which is why the leads above stay fixed.
type mailError struct {
	status int
	msg    string
}

func (e *mailError) Error() string   { return e.msg }
func (e *mailError) HTTPStatus() int { return e.status }

// APIErrorCode puts the refusal's exit-code class on the HTTP envelope. The
// sandbox response scrub may replace the message text, never the code, so a
// remote `af mail` still maps the refusal to its documented exit code when
// the leads above did not survive the trip. The cap is the only 507 the
// mailbox emits, so the status IS the category here.
func (e *mailError) APIErrorCode() string {
	if e.status == http.StatusInsufficientStorage {
		return apiproto.ErrorCodeMailUnhandledCap
	}
	return apiproto.ErrorCodeMailRefusal
}

// mailStoreError maps the store's typed errors (mail/mail.go) onto the HTTP
// statuses api.md's error table fixes: limits 413, malformed input 400, a
// missing message or non-recipient read 404, the unhandled cap 507. A
// landed-but-unsynced record is no refusal at all — it maps to the committed
// carrier so a bare leak is classified mutation_committed rather than an
// opaque 500 (#8302).
func mailStoreError(err error) error {
	switch {
	case errors.Is(err, mail.ErrDurabilityUnconfirmed):
		return &mutationCommittedError{err: err}
	case errors.Is(err, mail.ErrUnhandledCap):
		return &mailError{http.StatusInsufficientStorage, err.Error()}
	case errors.Is(err, mail.ErrBodyTooLarge), errors.Is(err, mail.ErrPayloadTooLarge):
		return &mailError{http.StatusRequestEntityTooLarge, err.Error()}
	case errors.Is(err, mail.ErrNotFound), errors.Is(err, mail.ErrNotRecipient):
		return &mailError{http.StatusNotFound, err.Error()}
	case errors.Is(err, mail.ErrPayloadNotObject), errors.Is(err, mail.ErrSubjectNotSingleLine),
		errors.Is(err, mail.ErrUnknownType), errors.Is(err, mail.ErrInvalidAddress):
		return &mailError{http.StatusBadRequest, err.Error()}
	}
	return err
}

// --- store registry ---------------------------------------------------------

// mailRegistry owns one lazily-opened mail.Store per repo id plus the
// generation channel CheckMail's bounded wait selects on. The store itself
// serializes writers internally; this mutex only guards the map and the
// channel swap.
type mailRegistry struct {
	mu    sync.Mutex
	boxes map[string]*mailBox
}

// mailBox is one repo's store plus `changed`: a generation channel the append
// path closes and replaces on every stored message, so a waiting CheckMail
// wakes on the next append. Reading the channel BEFORE querying the store is
// what makes the wait immune to a missed wake: an append landing between the
// read and the select has already closed the waiter's generation.
type mailBox struct {
	store   *mail.Store
	changed chan struct{}
	// claimMu serializes a non-peek check's select-and-ack. Unhandled and
	// MarkHandled lock the store separately, so without it two overlapping
	// checks for the same caller — two long polls waking on the same send —
	// could both read a message as unhandled and both return it (marking is
	// idempotent), double-delivering one message to the same coordinator.
	claimMu sync.Mutex
}

// claimUnhandled reads one address's unhandled mail and, when mark is set,
// marks each returned message handled atomically — inside claimMu, so an
// overlapping claim sees the marks rather than the same messages. A peek
// (mark=false) takes no lock at all: it is a look, never a claim. The
// long-poll wait stays outside this call: a waiter holds claimMu only while
// querying.
//
// A mid-batch mark failure (a full disk) splits the batch at the failed
// mark: the already-acked prefix is returned as a successful partial read,
// because both transports drop the response body on error and an error would
// hide mail that is durably consumed. Two failure classes matter, and
// ErrDurabilityUnconfirmed is the distinction (Codex on #8248):
//   - the record never landed — nothing was consumed: an error when it is
//     the FIRST mark, else the acked prefix as a successful partial read;
//   - the record landed but its fsync failed — markAck STILL indexed it
//     (a landed line must be counted or a later torn-tail recovery would
//     disagree with the file): the item is consumed either way, so it stays
//     in the returned batch. Excluding it would lose consumed mail;
//     including it risks at most a re-delivery after a crash — the
//     documented at-least-once trade-off.
func (b *mailBox) claimUnhandled(addr string, filter mail.UnhandledFilter, mark bool) ([]mail.Message, error) {
	if !mark {
		return b.store.Unhandled(addr, filter), nil
	}
	b.claimMu.Lock()
	defer b.claimMu.Unlock()
	msgs := b.store.Unhandled(addr, filter)
	for i := range msgs {
		if err := mailMarkHandled(b, msgs[i].ID, addr); err != nil {
			if errors.Is(err, mail.ErrDurabilityUnconfirmed) {
				return msgs[:i+1], nil
			}
			if i == 0 {
				return nil, mailStoreError(err)
			}
			return msgs[:i], nil
		}
	}
	return msgs, nil
}

// mailMarkHandled is claimUnhandled's mark call as a var seam: a test
// injects the two failure classes appendLine produces — a record never
// written, and a landed-but-unsynced one — without forcing a disk fault.
var mailMarkHandled = func(b *mailBox, id, recipient string) error {
	return b.store.MarkHandled(id, recipient)
}

// mailAppendWithDispatches is sendMail's store call as the same var seam:
// the test appends for real — the record lands and indexes exactly as a
// landed line does — then reports the unconfirmed fsync, so the landed-but-
// unsynced class is exercised without a disk fault (#8302).
var mailAppendWithDispatches = func(b *mailBox, m mail.Message, ds []mail.Dispatch) (mail.Message, error) {
	return b.store.AppendWithDispatches(m, ds)
}

// mailStoreFor returns the repo's mailbox, opening it under <AF
// home>/mail/<repoID>/ on first use. repoID is validated here — it becomes a
// filesystem path element, so a caller-supplied id can never escape the mail
// directory (#515's traversal class).
func (m *Manager) mailStoreFor(repoID string) (*mailBox, error) {
	if err := config.ValidateRepoID(repoID); err != nil {
		return nil, fmt.Errorf("rejected mail request: %w", err)
	}
	m.mailStores.mu.Lock()
	defer m.mailStores.mu.Unlock()
	if m.mailStores.boxes == nil {
		m.mailStores.boxes = map[string]*mailBox{}
	}
	if box, ok := m.mailStores.boxes[repoID]; ok {
		return box, nil
	}
	home, err := config.GetConfigDir()
	if err != nil {
		return nil, err
	}
	store, err := mail.Open(filepath.Join(home, "mail", repoID))
	if err != nil {
		return nil, fmt.Errorf("open mail store for this project: %w", err)
	}
	box := &mailBox{store: store, changed: make(chan struct{})}
	m.mailStores.boxes[repoID] = box
	return box, nil
}

// mailGeneration returns the repo's current changed channel, or nil when the
// box does not exist yet — a wait against a store that was never opened has
// nothing to wake on but its own deadline.
func (m *Manager) mailGeneration(repoID string) <-chan struct{} {
	m.mailStores.mu.Lock()
	defer m.mailStores.mu.Unlock()
	if box, ok := m.mailStores.boxes[repoID]; ok {
		return box.changed
	}
	return nil
}

// mailSignal wakes every CheckMail waiting on the repo's current generation.
// Called after a successful Append.
func (m *Manager) mailSignal(repoID string) {
	m.mailStores.mu.Lock()
	defer m.mailStores.mu.Unlock()
	if box, ok := m.mailStores.boxes[repoID]; ok {
		close(box.changed)
		box.changed = make(chan struct{})
	}
}

// --- caller resolution -------------------------------------------------------

// mailCaller is who a mail request acts as: addr is the concrete mail address
// (the session's canonical title, or "human"), repoID its project, and
// sessionID the session's stable id ("" for human).
type mailCaller struct {
	addr      string
	repoID    string
	sessionID string
}

// mailAddressableTitle reports whether a session title may own a mailbox
// identity — the one rule both caller resolution and group expansion apply.
// "human" is a deliverable ADDRESS but a session carrying that title would
// impersonate the operator; a title that is no deliverable recipient at all
// (a sender-only form like daemon or task:<id>, or a group spelling) can
// never be stamped or expanded to.
func mailAddressableTitle(title string) bool {
	return title != "human" && mail.ValidateRecipient(title) == nil
}

// resolveMailCaller turns the request's identity/scope fields into the
// caller's stamped address and project. A session_id claim resolves against
// the tracked sessions exactly like the other acting RPCs — the local socket
// trusts its peer (technical.md); the sandbox path never gets this far
// unscoped (its credential is bound to one session, applied in the scoped
// variants below).
//
// A session claim with a conflicting repo_id/repo_path is refused: the
// session's own project is the only store it can reach, so disagreeing scope
// fields can only be a foreign-project reach.
func (s *controlServer) resolveMailCaller(sessionID, repoID, repoPath string) (mailCaller, error) {
	if sessionID != "" {
		// The id path resolves to a live instance or a named miss — never a
		// bare row — so the resolved title is the session's own.
		_, sessRepoID, title, id, _, err := s.manager.resolveActionSession(sessionID, "", "")
		if err != nil {
			return mailCaller{}, &mailError{http.StatusNotFound, fmt.Sprintf(
				"the calling session %q is not tracked by the daemon — it may have been killed or archived; run outside a session to act as human (%v)", sessionID, err)}
		}
		// A session's mail identity IS its title, so a title spelling a
		// reserved address — "human", a sender-only form (daemon, task:<id>),
		// or a group — would stamp mail as the operator or a system sender and
		// read mail that was never addressed to a session. The title grammar
		// permits those spellings (mail/address.go documents them as creatable
		// but unaddressable); the mailbox refuses the identity itself. "root"
		// stays deliverable: whoever owns the title owns the address.
		if !mailAddressableTitle(title) {
			return mailCaller{}, &mailError{http.StatusConflict, fmt.Sprintf(
				"%s: session title %q spells a reserved mail address — a session's title is its mail identity, and titles cannot change; recreate the session under another title to use mail",
				MailReservedTitleLead, title)}
		}
		if repoID != "" || repoPath != "" {
			want, err := mailRepoScope(repoID, repoPath)
			if err != nil {
				return mailCaller{}, err
			}
			if want != sessRepoID {
				return mailCaller{}, &mailError{http.StatusForbidden, fmt.Sprintf(
					"%s: session %q belongs to project %s, but the request scoped to %s",
					MailCrossProjectLead, title, sessRepoID, want)}
			}
		}
		return mailCaller{addr: title, repoID: sessRepoID, sessionID: id}, nil
	}

	// Sessionless caller: the unbound local CLI or a terminal outside any af
	// session acts as `human`, scoped by repo_id or repo_path.
	want, err := mailRepoScope(repoID, repoPath)
	if err != nil {
		return mailCaller{}, err
	}
	if want == "" {
		return mailCaller{}, &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: mail needs a project — pass repo_id or repo_path (`af mail` uses --repo or the current directory's project)", MailBadRequestLead)}
	}
	if err := s.mailKnownProject(want); err != nil {
		return mailCaller{}, err
	}
	return mailCaller{addr: "human", repoID: want}, nil
}

// mailKnownProject decides whether a sessionless caller's repo id is one af
// knows as a mail project. Session creation does NOT register a project, so
// the registry alone cannot be the gate: an id is known when ANY of these
// holds — a registered project carries it, the daemon tracks a session under
// it (live or archived; both live in m.instances), or mail/<id>/ already
// exists on disk. Only an id none of those owns is refused, and it is
// refused BEFORE any store is opened — nothing is minted for a stranger.
// A registry read failure is not proof of absence — it surfaces rather than
// mislabeling, reached only when sessions and the store dir did not already
// vouch for the id.
func (s *controlServer) mailKnownProject(repoID string) error {
	s.manager.mu.Lock()
	for key := range s.manager.instances {
		if rid, _ := splitDaemonInstanceKey(key); rid == repoID {
			s.manager.mu.Unlock()
			return nil
		}
	}
	s.manager.mu.Unlock()
	if home, err := config.GetConfigDir(); err == nil {
		if st, err := os.Stat(filepath.Join(home, "mail", repoID)); err == nil && st.IsDir() {
			return nil
		}
	}
	projects, err := config.ListProjects()
	if err != nil {
		return fmt.Errorf("cannot read the project registry: %w", err)
	}
	for _, p := range projects {
		if p.RepoID == repoID {
			return nil
		}
	}
	return &mailError{http.StatusNotFound, fmt.Sprintf(
		"%s: no registered project or session has repo id %s — run `af projects add <path>` or create a session in that project first",
		MailUnknownProjectLead, repoID)}
}

// mailRepoScope resolves the project the request scoped to, from repo_id
// and/or a repo_path on the daemon host. Both set and disagreeing is refused
// rather than silently picking one.
func mailRepoScope(repoID, repoPath string) (string, error) {
	want := repoID
	if repoPath != "" {
		resolved, err := config.ResolveDaemonHostPath(repoPath)
		if err != nil {
			return "", err
		}
		repo, err := config.RepoFromPath(resolved)
		if err != nil {
			return "", &mailError{http.StatusBadRequest, fmt.Sprintf(
				"%s: repo_path %q does not resolve to a project on the daemon host: %v", MailBadRequestLead, repoPath, err)}
		}
		if want != "" && want != repo.ID {
			return "", &mailError{http.StatusBadRequest, fmt.Sprintf(
				"%s: repo_id %s and repo_path %q (project %s) disagree", MailBadRequestLead, repoID, repoPath, repo.ID)}
		}
		want = repo.ID
	}
	if want != "" {
		if err := config.ValidateRepoID(want); err != nil {
			return "", &mailError{http.StatusBadRequest, fmt.Sprintf("%s: %v", MailBadRequestLead, err)}
		}
	}
	return want, nil
}

// --- recipient expansion ------------------------------------------------------

// mailOneRecipientHint is the unknown-recipient refusal's hint for a name with
// a comma: `to` is one address, so a list reads as one title nothing answers to.
const mailOneRecipientHint = "af mail takes one recipient per send. "

// mailUnknownRecipientError is a recipient refusal, typed so a sandbox caller
// can be told the name it sent (sandboxUnknownRecipientMessage) while the
// roster in the local text stays withheld. starting marks the still-starting
// refusal (#8976), whose sandbox text is sandboxStartingRecipientMessage.
type mailUnknownRecipientError struct {
	*mailError
	addr     string
	starting bool
}

func (e *mailUnknownRecipientError) Unwrap() error { return e.mailError }

func mailUnknownRecipient(addr string, names []sessionName) error {
	known := "(none)"
	if len(names) > 0 {
		known = sessionNameHint(addr, names)
	}
	hint := ""
	if strings.Contains(addr, ",") {
		hint = mailOneRecipientHint
	}
	return &mailUnknownRecipientError{&mailError{http.StatusNotFound, fmt.Sprintf(
		"%s %q — no session in this project answers to it. %sSessions in this project: %s. Run `af sessions list` to see the fleet.",
		MailUnknownRecipientLead, addr, hint, known)}, addr, false}
}

// mailStartingRecipient refuses mail to a title whose create is still running
// (#8976). It is refused rather than queued: mailboxes are keyed by title, so
// mail queued for a create that then fails would wait for whichever session
// next takes the title. The text holds only the name and constant words.
func mailStartingRecipient(addr string) error {
	return &mailUnknownRecipientError{&mailError{http.StatusConflict, startingRecipientText(addr)}, addr, true}
}

func startingRecipientText(addr string) string {
	return fmt.Sprintf("%s: %q — its create is still running and mail is not queued until the session exists. Send again in a minute.",
		MailStartingRecipientLead, addr)
}

// maxEchoedRecipientBytes bounds the name a sandbox refusal echoes back.
const maxEchoedRecipientBytes = 256

// sandboxUnknownRecipientMessage is what a sandbox caller is told for an
// unknown recipient (#8862): the lead, the name it sent itself (quoted,
// bounded) and constant text. Nothing in it depends on the host or on the
// project's sessions, so it needs no scrub.
func sandboxUnknownRecipientMessage(addr string) string {
	return fmt.Sprintf("%s %q — no session in this project answers to it; af mail takes one recipient per send, so check the session title",
		MailUnknownRecipientLead, boundedRecipientEcho(addr))
}

// sandboxStartingRecipientMessage is the still-starting refusal a sandbox
// caller is told: the local text, with the echoed name bounded.
func sandboxStartingRecipientMessage(addr string) string {
	return startingRecipientText(boundedRecipientEcho(addr))
}

// boundedRecipientEcho cuts a caller-sent name to maxEchoedRecipientBytes on a rune
// boundary.
func boundedRecipientEcho(addr string) string {
	if len(addr) > maxEchoedRecipientBytes {
		cut := maxEchoedRecipientBytes
		for cut > 0 && !utf8.RuneStart(addr[cut]) {
			cut--
		}
		addr = addr[:cut] + "…"
	}
	return addr
}

// noteSandboxUnknownRecipient lets the sandbox scrub echo the rejected name
// when err is the unknown-recipient refusal. Only the typed error qualifies.
func noteSandboxUnknownRecipient(ctx context.Context, err error) {
	var unknown *mailUnknownRecipientError
	if errors.As(err, &unknown) {
		reply := sandboxUnknownRecipientMessage(unknown.addr)
		if unknown.starting {
			reply = sandboxStartingRecipientMessage(unknown.addr)
		}
		noteSandboxEcho(ctx, err, reply)
	}
}

// expandMailAddress resolves the `to` address to concrete recipients. Groups
// expand over this project's live sessions at send time; a title must name an
// actual session in the project (archived/lost counts — mail waits for a
// restore), and a title whose create is still running is refused as starting;
// human is always deliverable.
func (s *controlServer) expandMailAddress(addr, repoID string) ([]string, error) {
	if err := mail.ValidateAddress(addr); err != nil {
		return nil, &mailError{http.StatusBadRequest, fmt.Sprintf("to: %v", err)}
	}
	if !mail.IsGroup(addr) {
		if addr == "human" {
			// The operator always exists; its mail waits in the store until
			// `af mail check` runs outside a session (or the web UI reads it).
			return []string{addr}, nil
		}
		// "root" is a title like any other, so it takes the same
		// live-or-persisted lookup; a repo whose sessions answer to no such
		// title gets the unknown-recipient refusal.
		// A tracked in-memory session first…
		s.manager.mu.Lock()
		instance := s.manager.instances[daemonInstanceKey(repoID, addr)]
		s.manager.mu.Unlock()
		if instance != nil {
			return []string{instance.Title}, nil
		}
		// …then the persisted rows: an archived session is addressable (its
		// mail waits for a restore) without materializing the row into an
		// Instance. A clean miss is the unknown recipient; a read failure is
		// not proof of absence — it surfaces rather than mislabeling.
		_, _, err := findInstanceDataByTitle(addr, repoID)
		switch {
		case err == nil:
			return []string{addr}, nil
		case errors.Is(err, errSessionNotFound):
			// A create still provisioning holds the title only in
			// pendingCreates (#8976): say so instead of "unknown". The tracked
			// map is read again in the same hold, so a create that committed
			// after the first lookup is delivered, never called unknown.
			key := daemonInstanceKey(repoID, addr)
			s.manager.mu.Lock()
			instance := s.manager.instances[key]
			_, starting := s.manager.pendingCreates[key]
			s.manager.mu.Unlock()
			if instance != nil {
				return []string{instance.Title}, nil
			}
			if starting {
				return nil, mailStartingRecipient(addr)
			}
			return nil, mailUnknownRecipient(addr, s.manager.projectSessionNames(repoID, false))
		default:
			return nil, err
		}
	}

	var titles []string
	var emptyReason string
	switch {
	case addr == "@idle":
		for _, instance := range s.liveMailSessions(repoID) {
			// A session with a reserved-identity title can never read the
			// mail a group send would give it — resolveMailCaller refuses the
			// identity — and a sender-only spelling (daemon, task:<id>) makes
			// Store.Append reject the whole broadcast. Neither may expand.
			if !mailAddressableTitle(instance.Title) {
				continue
			}
			if instance.LifecycleView().Activity() == session.ActivityIdle {
				titles = append(titles, instance.Title)
			}
		}
		emptyReason = "no live sessions are idle right now"
	case strings.HasPrefix(addr, "@program:"):
		name := strings.TrimPrefix(addr, "@program:")
		for _, instance := range s.liveMailSessions(repoID) {
			if !mailAddressableTitle(instance.Title) {
				continue
			}
			if instance.AgentProgram() == name {
				titles = append(titles, instance.Title)
			}
		}
		emptyReason = fmt.Sprintf("no live sessions are running program %q", name)
	case addr == "@dispatched":
		// Dispatch tracking (report_to) is a later PR in the epic: until a
		// session records what it dispatched, this group cannot expand to a
		// truthful set. Refuse with the reason rather than expand to nobody.
		return nil, &mailError{http.StatusConflict, fmt.Sprintf(
			"%s: it expands from each session's report_to, which is a later milestone — send to explicit titles, @idle, or @program:<name>", MailDispatchedLead)}
	default:
		return nil, &mailError{http.StatusBadRequest, fmt.Sprintf("to: %q is not a known group", addr)}
	}
	if len(titles) == 0 {
		return nil, &mailError{http.StatusConflict, fmt.Sprintf("%s: %s — %s", MailEmptyGroupLead, addr, emptyReason)}
	}
	slices.Sort(titles)
	return titles, nil
}

// liveMailSessions returns the project's sessions a group may expand to:
// live on the liveness axis (running, ready, or parked at a limit) — a
// lost/dead/archived session gets mail by explicit title, not by group.
func (s *controlServer) liveMailSessions(repoID string) []*session.Instance {
	var out []*session.Instance
	s.manager.mu.Lock()
	for key, instance := range s.manager.instances {
		if rid, _ := splitDaemonInstanceKey(key); rid != repoID {
			continue
		}
		if instance.IsResting() {
			continue
		}
		out = append(out, instance)
	}
	s.manager.mu.Unlock()
	return out
}

// mailTypesFilter validates a request's type filter against the enum.
func mailTypesFilter(raw []string) ([]mail.Type, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]mail.Type, 0, len(raw))
	for _, t := range raw {
		mt := mail.Type(t)
		if !slices.Contains(mail.AllTypes, mt) {
			return nil, &mailError{http.StatusBadRequest, fmt.Sprintf(
				"%s: unknown type %q (want one of %v)", MailBadRequestLead, t, mail.AllTypes)}
		}
		out = append(out, mt)
	}
	return out, nil
}

// --- the RPCs -----------------------------------------------------------------

// SendMail is the net/rpc entrypoint; the HTTP route uses sendMailScoped so
// the request context reaches the sandbox-owner check and the wait path.
func (s *controlServer) SendMail(req SendMailRequest, resp *SendMailResponse) error {
	return s.sendMailScoped(context.Background(), req, resp)
}

func (s *controlServer) sendMailScoped(ctx context.Context, req SendMailRequest, resp *SendMailResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		// The bound credential IS the identity: the caller's own session
		// replaces whatever the request claimed, naming a sender is refused
		// outright, and the session's own project is the only scope.
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		if req.From != "" {
			return &mailError{http.StatusForbidden, "a sandbox caller cannot name a sender — from is always the bound session"}
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	err := s.sendMail(req, resp)
	noteSandboxUnknownRecipient(ctx, err)
	return err
}

func (s *controlServer) sendMail(req SendMailRequest, resp *SendMailResponse) error {
	if err := s.requireStateMutationAdmission(); err != nil {
		return err
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	if req.To == "" {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: to is required (a session title, human, or a group like @idle)", MailBadRequestLead)}
	}
	msgType := mail.TypeMessage
	if req.Type != "" {
		msgType = mail.Type(req.Type)
		if !slices.Contains(mail.AllTypes, msgType) {
			return &mailError{http.StatusBadRequest, fmt.Sprintf(
				"unknown mail type %q (want one of %v)", req.Type, mail.AllTypes)}
		}
	}
	// A question's from_session_id is the asker's id, which only AskQuestion
	// stamps; histories match on it alone, so a plain send carrying one could
	// plant a question in another session's history (#8668).
	if q, _ := mail.DecodeQuestion(mail.Message{Type: msgType, Payload: req.Payload}); q.FromSessionID != "" {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: from_session_id is stamped by the daemon — ask with `af ask` instead of sending it in a payload", MailBadRequestLead)}
	}
	// reply_to is a message id (the dispatch this closes, the question this
	// answers), stored as sent — the send verb does not resolve it.
	recipients, err := s.expandMailAddress(req.To, caller.repoID)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	// The re-dispatch edge (#8235 PR 4): a type=message a recipient's own
	// report_to sent is a new brief — it opens a fresh dispatch on that
	// session, superseding any open one, so a lane can be reused. `human` is
	// no exception: a session reporting to the operator is dispatched the
	// same way. The dispatch records ride the SAME store call as the
	// message: a worker waiting on CheckMail (or polling) must never see a
	// brief whose dispatch is not yet written (Codex on #8254).
	var redisps []mail.Dispatch
	if msgType == mail.TypeMessage {
		redisps = s.manager.briefRedisps(caller.repoID, caller.addr, recipients)
	}
	stored, err := mailAppendWithDispatches(box, mail.Message{
		From:       caller.addr, // stamped, never req.From
		To:         req.To,
		Type:       msgType,
		Recipients: recipients,
		Subject:    req.Subject,
		Body:       req.Body,
		ReplyTo:    req.ReplyTo,
		Payload:    req.Payload,
		NoWake:     req.NoWake,
	}, redisps)
	if err != nil {
		// A non-empty stored.ID means the message landed and was indexed —
		// whether the follow-up that failed is its own fsync
		// (ErrDurabilityUnconfirmed, the landed-but-unsynced class) or a
		// dispatch record riding the same call that failed to land (a plain
		// "append mail record" error, the errors.Join composition the store
		// returns from AppendWithDispatches). Answer the stored id plus the
		// committed-outcome marker either way, so a retry dedupes against the
		// returned id rather than appending a duplicate — the #8302 contract
		// that the prior error.Is-only guard broke for the dispatch-record
		// class, dropping the id, skipping the wake, and inviting the
		// duplicate it existed to prevent. Only an empty id is a genuine
		// failure (nothing landed). The claim side treats the same landed
		// class the same way (claimUnhandled).
		if stored.ID == "" {
			return mailStoreError(err)
		}
		resp.Code = apiproto.ErrorCodeMutationCommitted
		resp.Warning = err.Error()
	}
	s.manager.mailSignal(caller.repoID)
	resp.ID = stored.ID
	resp.To = stored.To
	resp.From = stored.From
	resp.Recipients = stored.Recipients
	resp.CreatedAt = stored.CreatedAt
	return nil
}

// CheckMail is the net/rpc entrypoint.
func (s *controlServer) CheckMail(req CheckMailRequest, resp *CheckMailResponse) error {
	return s.checkMailScoped(context.Background(), req, resp)
}

func (s *controlServer) checkMailScoped(ctx context.Context, req CheckMailRequest, resp *CheckMailResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.checkMail(ctx, req, resp)
}

func (s *controlServer) checkMail(ctx context.Context, req CheckMailRequest, resp *CheckMailResponse) error {
	if err := s.requireManagerReady(); err != nil {
		return err
	}
	// A non-peek check marks messages handled — a store mutation, so it takes
	// the same upgrade-probation gate as sends.
	if !req.Peek {
		if err := s.requireMutationAdmission(); err != nil {
			return err
		}
	}
	if req.WaitMs < 0 || req.WaitMs > maxMailWaitMs {
		return &mailError{http.StatusBadRequest, fmt.Sprintf(
			"%s: --wait can be at most 30m (wait_ms must be between 0 and %d)", MailBadRequestLead, maxMailWaitMs)}
	}
	if req.Limit < 0 {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: limit cannot be negative", MailBadRequestLead)}
	}
	types, err := mailTypesFilter(req.Types)
	if err != nil {
		return err
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	filter := mail.UnhandledFilter{Types: types, From: req.From, Limit: req.Limit}

	deadline := time.Now().Add(time.Duration(req.WaitMs) * time.Millisecond)
	msgs, err := box.claimUnhandled(caller.addr, filter, !req.Peek)
	if err != nil {
		return err
	}
	for len(msgs) == 0 && req.WaitMs > 0 {
		// Read the generation BEFORE re-querying: an append that lands between
		// the query and the select has already closed this channel, so the
		// select wakes immediately instead of sleeping through its own mail.
		changed := s.manager.mailGeneration(caller.repoID)
		msgs, err = box.claimUnhandled(caller.addr, filter, !req.Peek)
		if err != nil {
			return err
		}
		if len(msgs) > 0 {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		if changed == nil {
			// Defensive only: mailStoreFor above always registered the box.
			select {
			case <-time.After(remaining):
			case <-ctx.Done():
				return ctx.Err()
			}
			break
		}
		select {
		case <-changed:
		case <-time.After(remaining):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	resp.Messages = msgs
	if resp.Messages == nil {
		resp.Messages = []mail.Message{}
	}
	return nil
}

// ListMail is the net/rpc entrypoint.
func (s *controlServer) ListMail(req ListMailRequest, resp *ListMailResponse) error {
	return s.listMailScoped(context.Background(), req, resp)
}

func (s *controlServer) listMailScoped(ctx context.Context, req ListMailRequest, resp *ListMailResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.listMail(req, resp)
}

func (s *controlServer) listMail(req ListMailRequest, resp *ListMailResponse) error {
	if err := s.requireManagerReady(); err != nil {
		return err
	}
	if req.Limit < 0 {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: limit cannot be negative", MailBadRequestLead)}
	}
	var since time.Duration
	if req.Since != "" {
		var err error
		since, err = time.ParseDuration(req.Since)
		if err != nil || since < 0 {
			return &mailError{http.StatusBadRequest, fmt.Sprintf(
				"%s: since %q is not a positive duration (for example 1h or 30m)", MailBadRequestLead, req.Since)}
		}
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	// A caller reads only its own mailbox: `to` widens to the caller's
	// address, anything else is a named refusal (never a silent empty list).
	to := caller.addr
	if req.To != "" {
		if err := mail.ValidateRecipient(req.To); err != nil {
			return &mailError{http.StatusBadRequest, fmt.Sprintf("to: %v", err)}
		}
		if req.To != caller.addr {
			return &mailError{http.StatusForbidden, fmt.Sprintf(
				"%s: af mail list reads only your own mail — --to can name only you (%q); omit it for your own mail",
				MailForeignMailboxLead, caller.addr)}
		}
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	resp.Messages = box.store.List(mail.ListFilter{
		To: to, From: req.From, UnhandledOnly: req.Unhandled, Since: since, Limit: req.Limit,
	})
	if resp.Messages == nil {
		resp.Messages = []mail.Message{}
	}
	return nil
}

// GetMail is the net/rpc entrypoint.
func (s *controlServer) GetMail(req GetMailRequest, resp *GetMailResponse) error {
	return s.getMailScoped(context.Background(), req, resp)
}

func (s *controlServer) getMailScoped(ctx context.Context, req GetMailRequest, resp *GetMailResponse) error {
	if owner, ok := sandboxOwner(ctx); ok {
		if _, err := s.manager.sandboxProjectOf(owner); err != nil {
			return err
		}
		req.SessionID, req.RepoID, req.RepoPath = owner, "", ""
	}
	return s.getMail(req, resp)
}

func (s *controlServer) getMail(req GetMailRequest, resp *GetMailResponse) error {
	if err := s.requireManagerReady(); err != nil {
		return err
	}
	if req.ID == "" {
		return &mailError{http.StatusBadRequest, fmt.Sprintf("%s: id is required (a send response's id, or a list item's)", MailBadRequestLead)}
	}
	caller, err := s.resolveMailCaller(req.SessionID, req.RepoID, req.RepoPath)
	if err != nil {
		return err
	}
	box, err := s.manager.mailStoreFor(caller.repoID)
	if err != nil {
		return err
	}
	msg, err := box.store.Get(req.ID)
	if err != nil {
		return mailStoreError(err)
	}
	// The caller must be the sender or a recipient — anything else is a named
	// refusal, not a silent miss. The refusal does not echo the message's
	// parties back: to this caller the message's only safe fact is that it
	// exists (an id's existence is distinguishable either way).
	if msg.From != caller.addr && !slices.Contains(msg.Recipients, caller.addr) {
		return &mailError{http.StatusForbidden, fmt.Sprintf(
			"%s: %q is not addressed to or from %q — the caller reads only its own mail",
			MailForeignMailboxLead, msg.ID, caller.addr)}
	}
	*resp = msg
	return nil
}
