package proposal

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	attachRefPrefix = "refs/af/attach/"
	cursorRefPrefix = "refs/af/cursor/"
	briefRefPrefix  = "refs/af/brief/"
)

// BriefState is the state of the briefing marker a session holds for one
// attachment (#6755). The marker's blob is "<slug> <state>".
type BriefState string

const (
	// BriefOwed means a request asked the daemon to brief the agent and the
	// contract prompt has not reached it yet.
	BriefOwed BriefState = "owed"
	// BriefDone means the contract was delivered for this attachment (a send
	// that may have landed counts; a double paste is worse than a lost one).
	BriefDone BriefState = "done"
	// BriefUnconfirmed means the send may have landed but the pane never
	// confirmed it. It settles like done — never resent — but reports itself
	// honestly when a repeated attach asks what happened.
	BriefUnconfirmed BriefState = "unconfirmed"
)

// ErrNotAttached means the session has no proposal.
var ErrNotAttached = errors.New("this session is not attached to a proposal: run af proposal start <slug> or af proposal attach <slug>")

// ErrOtherProposal means a working copy's request names a proposal the
// session is no longer attached to (#8654): it changes nothing, so one
// proposal's text never lands in another.
var ErrOtherProposal = errors.New("this session is attached to another proposal")

// Attached returns the slug that session sessionID is attached to, or "" when
// it has none.
func (s *Store) Attached(sessionID string) (string, error) {
	if err := validateSessionID(sessionID); err != nil {
		return "", err
	}
	if ok, err := s.present(); !ok || err != nil {
		return "", err
	}
	return s.attachedLocked(sessionID)
}

func (s *Store) attachedLocked(sessionID string) (string, error) {
	out, err := s.git(nil, "cat-file", "blob", attachRefPrefix+sessionID)
	if err != nil {
		if _, verr := s.git(nil, "rev-parse", "--verify", "--quiet", attachRefPrefix+sessionID); verr != nil {
			return "", nil
		}
		if kind, terr := s.git(nil, "cat-file", "-t", attachRefPrefix+sessionID); terr != nil || strings.TrimSpace(kind) != "blob" {
			return "", fmt.Errorf("%w: session %s: the ref names no readable blob", errBadAttachment, sessionID)
		}
		return "", err
	}
	slug := strings.TrimSpace(out)
	if err := ValidateSlug(slug); err != nil {
		return "", fmt.Errorf("%w: session %s: %v", errBadAttachment, sessionID, err)
	}
	return slug, nil
}

// errBadAttachment marks an attachment ref whose blob names no valid slug.
// Attach and Detach replace or drop such a ref; everything else refuses it.
var errBadAttachment = errors.New("corrupt proposal attachment; run af proposal attach or detach to repair it")

// Brief returns the slug and state of the session's briefing marker, or
// "", "" when it has none.
func (s *Store) Brief(sessionID string) (string, BriefState, error) {
	if err := validateSessionID(sessionID); err != nil {
		return "", "", err
	}
	if ok, err := s.present(); !ok || err != nil {
		return "", "", err
	}
	return s.briefLocked(sessionID)
}

func (s *Store) briefLocked(sessionID string) (string, BriefState, error) {
	out, err := s.git(nil, "cat-file", "blob", briefRefPrefix+sessionID)
	if err != nil {
		if _, verr := s.git(nil, "rev-parse", "--verify", "--quiet", briefRefPrefix+sessionID); verr != nil {
			return "", "", nil
		}
		return "", "", fmt.Errorf("proposal briefing marker of session %s: %w", sessionID, err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return "", "", fmt.Errorf("corrupt proposal briefing marker of session %s: %q", sessionID, strings.TrimSpace(out))
	}
	if err := ValidateSlug(f[0]); err != nil {
		return "", "", fmt.Errorf("corrupt proposal briefing marker of session %s: %v", sessionID, err)
	}
	switch BriefState(f[1]) {
	case BriefOwed:
		return f[0], BriefOwed, nil
	case BriefDone:
		return f[0], BriefDone, nil
	case BriefUnconfirmed:
		return f[0], BriefUnconfirmed, nil
	}
	return "", "", fmt.Errorf("corrupt proposal briefing marker of session %s: state %q", sessionID, f[1])
}

// AttachOwing is Attach plus the briefing debt, in the same transaction:
// the request asked the daemon to deliver the contract, so the marker is
// armed (or kept, on a same-slug resync) at the moment the attachment becomes
// visible — the push machinery can never see one without the other.
func (s *Store) AttachOwing(slug, sessionID string) error {
	return s.attachOwing(slug, sessionID, true)
}

// MarkBriefDone settles the session's briefing marker for slug after a send:
// confirmed deliveries record done, unconfirmed ones record unconfirmed, so a
// later attach repeats the honest state instead of claiming a delivery that
// was never verified. It does nothing when the marker no longer owes slug,
// so a delivery finishing late never retires a debt that is not its own.
func (s *Store) MarkBriefDone(sessionID, slug string, d Delivery) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	return s.withLock(func() error {
		got, cur, err := s.briefLocked(sessionID)
		if err != nil || got != slug || cur != BriefOwed {
			return err
		}
		state := BriefDone
		if d == DeliveryUnconfirmed {
			state = BriefUnconfirmed
		}
		return s.writeBriefLocked(sessionID, slug, state)
	})
}

func (s *Store) writeBriefLocked(sessionID, slug string, state BriefState) error {
	blob, err := s.git([]byte(slug+" "+string(state)+"\n"), "hash-object", "-w", "--stdin")
	if err != nil {
		return err
	}
	_, err = s.git(nil, "update-ref", briefRefPrefix+sessionID, strings.TrimSpace(blob))
	return err
}

// Attachments maps each attached session ID to its slug.
func (s *Store) Attachments() (map[string]string, error) {
	got := map[string]string{}
	if ok, err := s.present(); !ok || err != nil {
		return got, err
	}
	out, err := s.git(nil, "for-each-ref", "--format=%(refname)", attachRefPrefix)
	if err != nil {
		return nil, err
	}
	for _, ref := range strings.Fields(out) {
		id := strings.TrimPrefix(ref, attachRefPrefix)
		slug, err := s.attachedLocked(id)
		if errors.Is(err, errBadAttachment) {
			continue
		}
		if err != nil {
			return nil, err
		}
		got[id] = slug
	}
	return got, nil
}

// Attach attaches session sessionID to proposal slug. A session holds at most
// one proposal, so this replaces an earlier attachment. Attaching again to the
// same slug keeps the cursor, so no unread change is skipped, and keeps the
// briefing marker, so a repeated attach is not a new briefing. Attaching a
// different slug drops the marker: a later re-attach of the first slug owes
// its contract again.
func (s *Store) Attach(slug, sessionID string) error {
	return s.attachOwing(slug, sessionID, false)
}

func (s *Store) attachOwing(slug, sessionID string, owe bool) error {
	if err := validateSessionID(sessionID); err != nil {
		return err
	}
	return s.withLock(func() error {
		if err := s.RequireSlug(slug); err != nil {
			return err
		}
		current, err := s.attachedLocked(sessionID)
		if errors.Is(err, errBadAttachment) {
			current, err = "", nil
		}
		if err != nil {
			return err
		}
		if current == slug {
			if err := s.ensureCursor(sessionID); err != nil {
				return err
			}
			if !owe {
				return nil
			}
			// A same-slug resync keeps a settled marker — the contract still
			// goes exactly once — but re-arms a missing or corrupt one.
			got, _, err := s.briefLocked(sessionID)
			if err == nil && got == slug {
				return nil
			}
			return s.writeBriefLocked(sessionID, slug, BriefOwed)
		}
		if _, err := s.snapshot(); err != nil {
			return err
		}
		blob, err := s.git([]byte(slug+"\n"), "hash-object", "-w", "--stdin")
		if err != nil {
			return err
		}
		head, err := s.head()
		if err != nil {
			return err
		}
		tx := "update " + attachRefPrefix + sessionID + " " + strings.TrimSpace(blob) + "\n" +
			"update " + cursorRefPrefix + sessionID + " " + head + "\n"
		if owe {
			brief, err := s.git([]byte(slug+" "+string(BriefOwed)+"\n"), "hash-object", "-w", "--stdin")
			if err != nil {
				return err
			}
			tx += "update " + briefRefPrefix + sessionID + " " + strings.TrimSpace(brief) + "\n"
		} else {
			tx += "delete " + briefRefPrefix + sessionID + "\n"
		}
		_, err = s.git([]byte(tx), "update-ref", "--stdin")
		return err
	})
}

// ensureCursor creates the session's cursor at HEAD when it is missing, for
// example after a crash between the attach and cursor ref updates.
func (s *Store) ensureCursor(sessionID string) error {
	if _, err := s.git(nil, "rev-parse", "--verify", "--quiet", cursorRefPrefix+sessionID+"^{commit}"); err == nil {
		return nil
	} else if !isExitCode(err, 1) {
		return err
	}
	head, err := s.head()
	if err != nil {
		return err
	}
	_, err = s.git(nil, "update-ref", cursorRefPrefix+sessionID, head)
	return err
}

// Detach removes the attachment, cursor and briefing marker of session
// sessionID. It returns the slug it was attached to, or "" when it had none.
func (s *Store) Detach(sessionID string) (string, error) {
	if err := validateSessionID(sessionID); err != nil {
		return "", err
	}
	if ok, err := s.present(); !ok || err != nil {
		return "", err
	}
	var slug string
	err := s.withLock(func() error {
		var err error
		if slug, err = s.attachedLocked(sessionID); errors.Is(err, errBadAttachment) {
			slug, err = "", nil
		}
		if err != nil {
			return err
		}
		for _, ref := range []string{attachRefPrefix + sessionID, cursorRefPrefix + sessionID, briefRefPrefix + sessionID} {
			if _, err := s.git(nil, "update-ref", "-d", ref); err != nil {
				return err
			}
		}
		return nil
	})
	return slug, err
}

// Edit is one commit that a session has not seen.
type Edit struct {
	Commit  string   `json:"commit"`
	Author  Author   `json:"author"`
	Session string   `json:"session,omitempty"`
	At      string   `json:"at"`
	Files   []string `json:"files"`
	Patch   string   `json:"patch"`
	// Truncated means the edit alone did not fit under changesLimit, so its
	// patch was cut short; the files it names hold the whole edit.
	Truncated bool `json:"truncated,omitempty"`
}

// changesLimit caps the printed size of one changes reply (#8965), as
// printedSize measures it. Some agent shells cut output at 30,000
// characters, and the cursor would already have moved past whatever they
// cut. The 1,000 bytes under 28,000 leave room for a working copy's path,
// which a sandbox puts in Next in place of the proposal folder's.
const changesLimit = 27_000

// Changes is the result of Store.Changes.
type Changes struct {
	Slug string `json:"slug"`
	From string `json:"from"`
	To   string `json:"to"`
	// Remaining counts the edits past To that did not fit under
	// changesLimit; Next says to run changes again for them.
	Remaining int    `json:"remaining,omitempty"`
	Next      string `json:"next,omitempty"`
	Edits     []Edit `json:"edits"`
}

// ChangesOf snapshots external edits, returns the commits since the session's
// cursor that touch its proposal and are not its own agent commits, and moves
// the cursor past them. It returns them oldest first and stops at the last
// that fits under changesLimit, at least one; the cursor then stops there and
// Remaining counts the rest. want names the proposal the caller holds (empty is the
// attached one): when the session is attached to another, nothing is
// snapshotted and the cursor stays.
func (s *Store) ChangesOf(sessionID, want string) (*Changes, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	if ok, err := s.present(); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotAttached
	}
	var res *Changes
	err := s.withLock(func() error {
		slug, cursor, err := s.sessionStateOf(sessionID, want)
		if err != nil {
			return err
		}
		if _, err := s.snapshot(); err != nil {
			return err
		}
		head, err := s.head()
		if err != nil {
			return err
		}
		edits, err := s.unseen(slug, sessionID, cursor, head)
		if err != nil {
			return err
		}
		docs, err := s.Docs(slug)
		if err != nil {
			return err
		}
		for i := range docs {
			docs[i] += ".md"
		}
		res = &Changes{Slug: slug, From: cursor}
		if err := s.fitEdits(res, slug, head, edits, docs); err != nil {
			return err
		}
		if _, err := s.git(nil, "update-ref", cursorRefPrefix+sessionID, res.To); err != nil {
			return err
		}
		return nil
	})
	return res, err
}

// Checkpoint is the result of Store.Checkpoint.
type Checkpoint struct {
	Slug   string `json:"slug"`
	Commit string `json:"commit"`
	Cursor string `json:"cursor"`
	// Unseen counts edits by others that changes has not shown yet. The
	// cursor does not move past them.
	Unseen int `json:"unseen"`
	// Docs is what an off-box checkpoint (CheckpointUpload) did with each doc
	// it was sent. Empty for an on-disk checkpoint.
	Docs []DocCheckpoint `json:"docs,omitempty"`
}

// Checkpoint commits the uncommitted edits in the session's proposal as its
// own. Edits outside that proposal are snapshotted as external first. The
// cursor moves to HEAD only when that skips no edit by someone else.
func (s *Store) Checkpoint(sessionID string) (*Checkpoint, error) {
	if err := validateSessionID(sessionID); err != nil {
		return nil, err
	}
	if ok, err := s.present(); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotAttached
	}
	var res *Checkpoint
	err := s.withLock(func() error {
		slug, cursor, err := s.sessionState(sessionID)
		if err != nil {
			return err
		}
		if _, err := s.snapshot(slug); err != nil {
			return err
		}
		commit, err := s.commitPaths("checkpoint "+slug, AuthorAgent, sessionID, slug)
		if err != nil {
			return err
		}
		cursor, unseen, err := s.advanceCursor(slug, sessionID, cursor)
		if err != nil {
			return err
		}
		res = &Checkpoint{Slug: slug, Commit: commit, Cursor: cursor, Unseen: unseen}
		return nil
	})
	return res, err
}

// advanceCursor moves the session's cursor from cursor to HEAD after its
// checkpoint, but only when that skips no edit by someone else. It returns
// the cursor and how many such edits are unseen.
func (s *Store) advanceCursor(slug, sessionID, cursor string) (string, int, error) {
	head, err := s.head()
	if err != nil {
		return "", 0, err
	}
	edits, err := s.unseen(slug, sessionID, cursor, head)
	if err != nil || len(edits) > 0 {
		return cursor, len(edits), err
	}
	if _, err := s.git(nil, "update-ref", cursorRefPrefix+sessionID, head); err != nil {
		return "", 0, err
	}
	return head, 0, nil
}

// sessionStateOf is sessionState that refuses with ErrOtherProposal when want
// is set and the session is attached to another proposal.
func (s *Store) sessionStateOf(sessionID, want string) (slug, cursor string, err error) {
	slug, cursor, err = s.sessionState(sessionID)
	if err == nil && want != "" && slug != want {
		return "", "", fmt.Errorf("%w: it is attached to %s, not %s; nothing was changed", ErrOtherProposal, slug, want)
	}
	return slug, cursor, err
}

func (s *Store) sessionState(sessionID string) (slug, cursor string, err error) {
	slug, err = s.attachedLocked(sessionID)
	if err != nil {
		return "", "", err
	}
	if slug == "" {
		return "", "", ErrNotAttached
	}
	cursor, err = s.gitTrim("rev-parse", "--verify", cursorRefPrefix+sessionID+"^{commit}")
	if err != nil {
		return "", "", fmt.Errorf("proposal cursor of this session is missing: run af proposal attach %s: %w", slug, err)
	}
	return slug, cursor, nil
}

const (
	fieldSep  = "\x1f"
	recordSep = "\x1e"
)

// unseen lists commits in from..to that touch slug, oldest first, without the
// agent commits of session sessionID. Files and Patch stay empty: git runs
// once, and fitEdits fills them in.
func (s *Store) unseen(slug, sessionID, from, to string) ([]Edit, error) {
	format := "--format=%H" + fieldSep + "%ct" + fieldSep +
		"%(trailers:key=Af-Author,valueonly,separator=)" + fieldSep +
		"%(trailers:key=Af-Session,valueonly,separator=)" + recordSep
	out, err := s.git(nil, "log", "--reverse", format, from+".."+to, "--", slug+"/")
	if err != nil {
		return nil, err
	}
	edits := []Edit{}
	for _, rec := range strings.Split(out, recordSep) {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		f := strings.Split(rec, fieldSep)
		if len(f) != 4 {
			return nil, fmt.Errorf("unexpected git log record %q", rec)
		}
		e := Edit{
			Commit:  f[0],
			Author:  Author(strings.TrimSpace(f[2])),
			Session: strings.TrimSpace(f[3]),
		}
		if e.Author == AuthorAgent && e.Session == sessionID {
			continue
		}
		if e.Author == "" {
			e.Author = AuthorExternal
		}
		if e.Author != AuthorAgent {
			e.Session = ""
		}
		if sec, err := strconv.ParseInt(f[1], 10, 64); err == nil {
			e.At = time.Unix(sec, 0).UTC().Format(time.RFC3339)
		}
		edits = append(edits, e)
	}
	return edits, nil
}

// fitEdits fills in the diffs of edits, oldest first, and sets c to show the
// ones whose whole reply fits under changesLimit, always at least one. A
// first edit that alone does not fit has its patch cut short and marked
// Truncated.
// docs, every doc of the proposal, stands in for the most a working copy's
// "kept" list can add.
func (s *Store) fitEdits(c *Changes, slug, head string, edits []Edit, docs []string) error {
	dir := s.SlugPath(slug)
	for i := range edits {
		e := &edits[i]
		var err error
		if e.Files, e.Patch, err = s.commitDiff(e.Commit, slug); err != nil {
			return err
		}
		c.show(edits, i+1, head, dir)
		if printedSize(c, docs) <= changesLimit {
			continue
		}
		if i > 0 {
			c.show(edits, i, head, dir)
			return nil
		}
		// The longest prefix of the patch that fits. JSON escaping can print
		// a byte as six, so search rather than subtract.
		patch := e.Patch
		e.Truncated = true
		cut := sort.Search(len(patch)+1, func(n int) bool {
			e.Patch = patch[:n]
			c.show(edits, 1, head, dir)
			return printedSize(c, docs) > changesLimit
		}) - 1
		cut = max(cut, 0)
		if j := strings.LastIndexByte(patch[:cut], '\n'); j >= 0 {
			cut = j + 1
		}
		e.Patch = strings.ToValidUTF8(patch[:cut], "")
		c.show(edits, 1, head, dir)
		return nil
	}
	c.show(edits, len(edits), head, dir)
	return nil
}

// show sets c to the first n of edits, with To, Remaining and Next to match;
// dir is where the docs are.
func (c *Changes) show(edits []Edit, n int, head, dir string) {
	c.Edits, c.To, c.Remaining = edits[:n], head, len(edits)-n
	if n < len(edits) {
		c.To = edits[n-1].Commit
	}
	c.SetNext(dir)
}

// SetNext sets Next from Edits and Remaining; dir is where the docs are, the
// proposal folder or a sandbox's working copy.
func (c *Changes) SetNext(dir string) {
	var next []string
	if len(c.Edits) == 1 && c.Edits[0].Truncated {
		next = append(next, fmt.Sprintf("the patch of edit %s passes the %d-byte output limit and is partial: read the current text of the docs it names in %s", c.Edits[0].Commit, changesLimit, dir))
	}
	if c.Remaining > 0 {
		next = append(next, fmt.Sprintf("%d more %s did not fit in this output: run af proposal changes again to see %s", c.Remaining, plural(c.Remaining, "edit", "edits"), plural(c.Remaining, "it", "them")))
	}
	c.Next = strings.Join(next, "; ")
}

// printedSize bounds what the CLI prints for c: the --json envelope, which
// indents it one level deeper than plain output and keeps HTML escaping, with
// docs as the working copy's "kept" list.
func printedSize(c *Changes, docs []string) int {
	var out struct {
		Data struct {
			*Changes
			Kept []string `json:"kept"`
		} `json:"data"`
		Error any `json:"error"`
	}
	out.Data.Changes, out.Data.Kept = c, docs
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return math.MaxInt
	}
	return len(b)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (s *Store) commitDiff(commit, slug string) ([]string, string, error) {
	rel := "--relative=" + slug + "/"
	names, err := s.git(nil, "show", "--format=", "--name-only", rel, commit)
	if err != nil {
		return nil, "", err
	}
	patch, err := s.git(nil, "show", "--format=", "--patch", "--text", "--no-ext-diff", "--no-textconv", rel, commit)
	if err != nil {
		return nil, "", err
	}
	files := []string{}
	for _, line := range strings.Split(names, "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	return files, patch, nil
}

func isExitCode(err error, code int) bool {
	var got int
	return exitCode(err, &got) && got == code
}

func exitCode(err error, code *int) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	*code = exitErr.ExitCode()
	return true
}
