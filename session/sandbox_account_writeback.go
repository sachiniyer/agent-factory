package session

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/credbroker"
	"github.com/sachiniyer/agent-factory/log"
)

// The write-back half of W7.3's refresh loop: the allowlisted credential
// files are read back from the host and committed into the registry behind a
// compare-and-swap, so a file only ever moves to a version the committer can
// prove is newer. teardownAccount, removeAccount and the tar codec that both
// directions share live here too.
// pullAccountBack reads the credential files back from the host and replaces
// the registry copy when one changed — a refresh the agent wrote there. Only the
// allowlisted names are accepted, whatever the host's archive contains.
func (w *sandboxWorkspace) pullAccountBack(timeout time.Duration) (changed int, err error) {
	res, err := w.writeBackAccount(timeout)
	return res.Written, err
}

// accountWriteBack is what one write-back did.
type accountWriteBack struct {
	// Written is how many credential files replaced the registry copy.
	Written int
	// Skipped names the files the host changed but that were NOT written, and why —
	// the registry moved on since this session synced it in (another session
	// refreshed it), or this process holds no sync-in baseline for it.
	Skipped []string
}

// accountVersion is the version identity of one credential file: a digest of its
// content. Content, not a timestamp or a counter: it is what the file IS, it
// cannot be spoofed by a clock, and two sessions that synced the same file hold
// the same version.
func accountVersion(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// tarBlock and tarRecord are tar's real arithmetic: an archive is a sequence of
// 512-byte blocks — a header block, the data rounded UP to a block, and a trailer of
// two zero blocks — and the whole archive is then padded to a multiple of the
// RECORD size. GNU tar's default blocking factor is 20 (a 10,240-byte record); a
// writer told `-b 1` pads to 512 instead. The bound below holds for either.
const (
	tarBlock  = 512
	tarRecord = 20 * tarBlock
)

func roundUp(n, to int64) int64 { return (n + to - 1) / to * to }

// tarArchiveSize is the exact size tar writes for regular files of the given sizes
// (names short enough for a plain header, which every credential name is), padded to
// record bytes.
func tarArchiveSize(sizes []int64, record int64) int64 {
	var n int64
	for _, size := range sizes {
		n += tarBlock + roundUp(size, tarBlock)
	}
	n += 2 * tarBlock // the end-of-archive marker
	return roundUp(n, record)
}

// accountArchiveLimit is the hard byte bound on a write-back stream: the LARGEST
// archive an honest tar can produce for this agent's credential files, every one at
// its per-file cap, padded to a full default record. A credential of exactly the
// cap therefore fits (#5901) — the bound is tar's own arithmetic, not an estimate —
// and anything larger is the host misbehaving. The archive is read UNDER this
// bound, never buffered first, so a hostile host cannot grow the daemon past it.
func accountArchiveLimit(agent string) int64 {
	sizes := make([]int64, len(accountCredentialRel[agent]))
	for i := range sizes {
		sizes[i] = accountSyncMaxFileBytes
	}
	return tarArchiveSize(sizes, tarRecord)
}

// writeBackAccount reads the credential files back from the host and replaces the
// registry copy — as a versioned compare-and-swap, from a bounded stream.
//
//   - BOUNDED: the host is untrusted (W7.3's own design), so its stdout is read with
//     a hard byte limit while it streams; past the limit the command is killed and
//     the write-back refused (ErrOutputOverLimit). A truncated or malformed archive
//     is refused whole, and nothing is written until every entry has parsed.
//   - VERSIONED: each file is judged against the version THIS session synced in. A
//     file the host did not change is not a refresh and is never written — a stale
//     snapshot is not news (#5864).
//   - COMPARE-AND-SWAP: a changed file replaces the registry copy only while the
//     registry still holds the version this session synced in. If another session
//     refreshed it first, or the account was removed, the write is skipped and
//     logged: a stale snapshot can never overwrite a fresher one, and a removed
//     account is never resurrected. The check and the replacement happen under one
//     lock per registry file.
//   - CONTENT-GATED: the commit is commitPulledCredential — the same gate the
//     periodic reconcile runs, inside the same CAS. Pulled bytes that are not a
//     refresh of the account's registry copy are refused, logged and skipped,
//     never committed — on the teardown and handoff paths exactly as on a
//     reconcile tick (#8287).
func (w *sandboxWorkspace) writeBackAccount(timeout time.Duration) (accountWriteBack, error) {
	return w.writeBackAccountFrom(w.AccountDir(), timeout)
}

// accountReadBackStderr returns the stderr a failed read-back command captured,
// collapsed to one line, or "" when the failure carries none. It travels on the
// *exec.ExitError for a command that exited, and on RunLimited's
// capturedStderrError for one that timed out (#7323). RunLimited attaches the bounded ssh/remote stderr it captured to the
// *exec.ExitError it returns, and the unbounded shell path's execgroup.Output
// does the same, so the operator's warning log can carry what the host actually
// said ("Permission denied", "Connection refused", a tar error) instead of only
// "exit status N" — %v on an *exec.ExitError renders only the bare status. The
// full bytes stay on Stderr for errors.As; this is the one-line form the
// "reading account … back from the host failed" message embeds, the same way
// syncAccountIn and reap embed captured output.
func accountReadBackStderr(err error) string {
	var captured []byte
	var timedOut *capturedStderrError
	var ee *exec.ExitError
	switch {
	case errors.As(err, &timedOut):
		captured = timedOut.stderr
	case errors.As(err, &ee):
		captured = ee.Stderr
	}
	return strings.Join(strings.Fields(string(captured)), " ")
}

// readBackAccountFiles is the streaming read-back half of writeBackAccountFrom:
// it tars this agent's credential files that exist under dir on the host and
// returns the parsed, allowlist-validated map. A scope that is already gone (a
// repeated teardown) reads back as an empty map rather than an error. The bound
// and the refusals are the write-back's own — the reconcile pass reads through
// the same funnel.
func (w *sandboxWorkspace) readBackAccountFiles(dir string, timeout time.Duration) (map[string][]byte, error) {
	rels := accountCredentialRel[w.spec.Account.Agent]
	limit := accountArchiveLimit(w.spec.Account.Agent)
	quoted := make([]string, 0, len(rels))
	for _, rel := range rels {
		quoted = append(quoted, shellQuote(rel))
	}
	// Missing files are skipped, and a scope that is already gone (a repeated
	// teardown) reads back as nothing rather than as an error. tar is the LAST
	// stage, so the command's exit status is tar's own: a file that shrank while it
	// was read ("padding with zeros", exit 1) fails the whole read instead of
	// arriving as a structurally valid archive (#5902). There is no limiter in the
	// pipeline to mask it — the bound is enforced locally, as the stream is read.
	// A symlinked credential path is excluded up front: [ -f ] follows it, so tar
	// without -h would archive it as a TypeSymlink member, which readAccountArchive
	// rejects whole — fail-closed for a hostile archive, but a single honest host
	// symlink (a dotfile manager, a setup hook) would otherwise kill the entire
	// reconcile pass every tick. Excluding it reads back as a per-file absence,
	// which the per-file convergence logic handles, and a symlink member can then
	// only come from a hostile sender, so the whole-archive refusal stays intact.
	script := "cd " + shellQuote(dir) + " 2>/dev/null || exit 0; " +
		"list=$(for f in " + strings.Join(quoted, " ") + "; do [ -f \"$f\" ] && [ ! -L \"$f\" ] && printf '%s\\n' \"$f\"; done); " +
		"[ -n \"$list\" ] || exit 0; printf '%s\\n' \"$list\" | tar -cf - -T -"
	var out []byte
	var err error
	if ls, ok := w.shell.(limitedShell); ok {
		out, err = ls.RunLimited(timeout, script, nil, limit)
	} else {
		out, err = w.shell.Run(timeout, script, nil, false)
		if err == nil && int64(len(out)) > limit {
			err = ErrOutputOverLimit
		}
	}
	if err != nil {
		if errors.Is(err, ErrOutputOverLimit) {
			return nil, fmt.Errorf("account %q write-back refused: the host sent more than the %d-byte bound: %w", w.spec.Account.Name, limit, err)
		}
		if detail := accountReadBackStderr(err); detail != "" {
			return nil, fmt.Errorf("reading account %q back from the host failed: %s: %w", w.spec.Account.Name, detail, err)
		}
		return nil, fmt.Errorf("reading account %q back from the host failed: %w", w.spec.Account.Name, err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	files, err := readAccountArchive(out, rels)
	if err != nil {
		return nil, fmt.Errorf("account %q write-back refused: %w", w.spec.Account.Name, err)
	}
	return files, nil
}

// writeBackAccountFrom is writeBackAccount for a scope directory other than the
// live one: the account handoff reads the OUTGOING account from the directory it
// was rotated to, with the same allowlist, bound, validation and CAS.
func (w *sandboxWorkspace) writeBackAccountFrom(dir string, timeout time.Duration) (accountWriteBack, error) {
	var res accountWriteBack
	apply, err := w.accountSyncApplies()
	if err != nil || !apply {
		return res, err
	}
	if offBoxRotating(w.spec.Account.Agent) {
		// Nothing to take back: the scope holds an access-only copy the daemon
		// derived, and the refresh happens in the registry (#8340).
		return res, nil
	}
	files, err := w.readBackAccountFiles(dir, timeout)
	if err != nil {
		return res, err
	}
	// A commit into the registry rides the LIVE send licence, not the
	// read-back licence that opened this file: a host taken off the list
	// keeps a reachable, removable scope until teardown but can no longer
	// write into the registry — delisting closes the write channel at the
	// same boundary it closes sends.
	send, sendErr := w.accountSendApplies()
	names := make([]string, 0, len(files))
	for rel := range files {
		names = append(names, rel)
	}
	sort.Strings(names)
	for _, rel := range names {
		data := files[rel]
		synced, known := w.syncedVersion[rel]
		now := accountVersion(data)
		if known && now == synced {
			continue // the host never changed it: not a refresh
		}
		if !known {
			res.Skipped = append(res.Skipped, rel)
			log.WarningLog.Printf("account %q: not writing %s back — this process holds no sync-in baseline for it", w.spec.Account.Name, rel)
			continue
		}
		if !send {
			res.Skipped = append(res.Skipped, rel)
			log.WarningLog.Printf("account %q: not writing %s back — the send licence no longer holds: %v", w.spec.Account.Name, rel, sendErr)
			continue
		}
		path := filepath.Join(w.spec.Account.Dir, filepath.FromSlash(rel))
		// A file that never rotates passes the same in-lock gate every other
		// credential takes: no refresh of it can be refused for changing
		// nothing rotatable, while ungated the last write-back would commit
		// exactly the redirect the reconcile refused (credentialNeverRotates).
		commit, err := commitPulledCredential(path, rel, synced, data)
		if err != nil {
			return res, fmt.Errorf("writing refreshed account %q back failed: %w", w.spec.Account.Name, err)
		}
		switch {
		case commit.refused != nil:
			res.Skipped = append(res.Skipped, rel)
			log.WarningLog.Printf("account %q: not writing %s back — the pulled file is not a refresh of this account (%v); the registry keeps its copy and the refused file is discarded with the session", w.spec.Account.Name, rel, commit.refused)
		case !commit.committed:
			res.Skipped = append(res.Skipped, rel)
			log.WarningLog.Printf("account %q: not writing %s back — the registry's copy is no longer the version this session synced in (another session refreshed it, or the account was removed); its refresh stays on the host and is discarded with the session", w.spec.Account.Name, rel)
		default:
			w.syncedVersion[rel] = now // later write-backs compare against what we wrote
			res.Written++
		}
	}
	return res, nil
}

// commitPulledCredential is THE commit of pulled bytes into the account
// registry — the periodic reconcile, teardown's write-back and the handoff's
// outgoing-account write-back all land through it, so no commit path can skip
// the content gate (#8287). Under the registry file's lock it
//
//   - reads the registry's copy — gone, or no longer the version expected, is a
//     stale verdict: a removed account is never resurrected and a stale
//     snapshot never overwrites a fresher one. ANY other read error refuses
//     the write-back outright: the gate cannot judge pulled bytes against a
//     copy it could not prove it read, so an error there must fail closed,
//     never slip the file past the gate (previously a transient read error
//     outside the lock could skip validation while the CAS's own read still
//     committed — #8287);
//   - refuses pulled bytes that are not a refresh of THAT copy
//     (validatePulledCredential). The digest and the CAS prove ORDERING only;
//     the gate judges the very bytes the CAS just proved current, inside the
//     same lock, so a refusal can never be outrun by a registry change between
//     check and write — and garbage, or a credential that names another
//     account, never reaches the registry whichever path carried it;
//   - swaps the pulled bytes in, atomically.
//
// credentialCommit is commitPulledCredential's verdict for one file: a
// refusal names WHY the content gate turned the file down — a verdict, not a
// failure; the registry keeps its copy, the caller skips the file with a
// warning, and the teardown or handoff still completes.
type credentialCommit struct {
	committed bool
	refused   error
}

func commitPulledCredential(path, rel, expected string, data []byte) (credentialCommit, error) {
	var v credentialCommit
	// The per-file commit lock is credbroker's, shared with the credential
	// broker's own commit (#8340), so a pulled refresh and a brokered one never
	// interleave within the daemon. A write by another process (`af accounts
	// login`) between the check and the atomic rename is a window of
	// microseconds and loses at worst one refresh.
	defer credbroker.LockFile(path)()
	cur, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return v, nil
		}
		return v, err
	}
	if accountVersion(cur) != expected {
		return v, nil
	}
	if rotatingCredentialRel(rel) {
		v.refused = errRotatingWriteBack
		return v, nil
	}
	if refusal := validatePulledCredential(rel, data, cur); refusal != nil {
		v.refused = refusal
		return v, nil
	}
	if err := writeFileAtomic0600(path, data); err != nil {
		return v, err
	}
	v.committed = true
	return v, nil
}

// removeAccount deletes the scoped account directory from the host.
func (w *sandboxWorkspace) removeAccount(timeout time.Duration) error {
	if w.spec.Account.Dir == "" || w.SessionDir == "" {
		return nil
	}
	if out, err := w.shell.Run(timeout, "rm -rf "+shellQuote(w.AccountDir()), nil, true); err != nil {
		return fmt.Errorf("removing the synced account from the host failed: %s: %w", strings.TrimSpace(string(out)), err)
	}
	return nil
}

// teardownAccount is the account's part of a teardown: a last write-back (none
// for a claude or codex login, whose scope holds only an access-only copy,
// #8340), then removal. Write-back failure never blocks the removal — credentials left on a
// host are the worse outcome than a lost refresh — and is reported alongside it.
func (w *sandboxWorkspace) teardownAccount(timeout time.Duration) error {
	if w.spec.Account.Dir == "" {
		return nil
	}
	var pullErr error
	if strings.TrimSpace(w.spec.AccountSyncHost) != "" || w.spec.AccountSyncHook {
		// The pull is licensed wherever the scope is — either licence records
		// that the machine is one af made: the listed-host read-back, or the
		// hook record's own machine. Without it the last refresh the agent
		// rotated between reconcile ticks would be deleted with the scope,
		// leaving the registry on the older — possibly invalidated — token.
		_, pullErr = w.pullAccountBack(timeout)
	}
	rmErr := w.removeAccount(timeout)
	switch {
	case rmErr != nil && pullErr != nil:
		return fmt.Errorf("%w (and the final write-back failed: %v)", rmErr, pullErr)
	case rmErr != nil:
		return rmErr
	default:
		return pullErr
	}
}

// buildAccountArchive tars the account's credential files that exist under dir,
// plus the scope seed, for a send to the host, and returns each credential's
// version as sent. agent decides what crosses: a rotating agent's credential (claude, codex)
// is reduced to its access-token-only copy before it is written, so no send
// path can put a refresh token on the wire (offBoxCredential, #8340).
func buildAccountArchive(agent, dir string, rels []string, seed map[string][]byte) ([]byte, map[string]string, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	versions := map[string]string{}
	for _, rel := range rels {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("reading account credential %s: %w", rel, err)
		}
		if len(data) > accountSyncMaxFileBytes {
			return nil, nil, fmt.Errorf("account credential %s is %d bytes, over the %d-byte sync bound", rel, len(data), accountSyncMaxFileBytes)
		}
		if data, err = offBoxCredential(agent, rel, data); err != nil {
			return nil, nil, err
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return nil, nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, nil, err
		}
		// The version is taken from the SAME bytes that go on the wire, so the
		// baseline can never describe a file other than the one the host received.
		versions[rel] = accountVersion(data)
	}
	// Minimal per-agent scope seed — never a credential, and never read from the
	// account's own settings.
	seedNames := make([]string, 0, len(seed))
	for name := range seed {
		seedNames = append(seedNames, name)
	}
	sort.Strings(seedNames)
	for _, name := range seedNames {
		data := seed[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			return nil, nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), versions, nil
}

// readAccountArchive parses an archive from the HOST — untrusted input — and
// returns only entries whose name is exactly one of allowed, as regular files
// within the size bound. Anything else refuses the whole archive: a name that is
// not on the list, a link, a directory traversal.
func readAccountArchive(data []byte, allowed []string) (map[string][]byte, error) {
	// The archive names are UNTRUSTED. They are only ever used to LOOK UP an entry in
	// the allowlist: the map the caller receives is keyed by the allowlisted constant
	// that matched, never by a string derived from the archive's own header, so no
	// archive-controlled value can reach a filesystem path (the go/zipslip class).
	canonical := make(map[string]string, len(allowed))
	for _, a := range allowed {
		if !filepath.IsLocal(a) {
			return nil, fmt.Errorf("internal: allowlisted credential name %q is not a local path", a)
		}
		canonical[a] = a
	}
	// A complete archive ends in tar's end-of-archive marker. One cut off at a
	// block boundary after a whole entry would otherwise read as a clean, shorter
	// archive.
	if !hasTarTrailer(data) {
		return nil, fmt.Errorf("unreadable archive: it does not end with tar's end-of-archive marker (truncated)")
	}
	out := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("unreadable archive: %w", err)
		}
		name, listed := canonical[strings.TrimPrefix(h.Name, "./")]
		if !listed || h.Typeflag != tar.TypeReg {
			// A traversal ("../x"), an absolute path, a link, or any name that is not
			// exactly an allowlisted credential file: the whole archive is refused.
			return nil, fmt.Errorf("unexpected archive entry %q", h.Name)
		}
		if !filepath.IsLocal(name) {
			return nil, fmt.Errorf("unexpected archive entry %q", h.Name)
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("archive entry %q appears twice", h.Name)
		}
		if h.Size > accountSyncMaxFileBytes {
			return nil, fmt.Errorf("archive entry %q is over the %d-byte bound", h.Name, accountSyncMaxFileBytes)
		}
		b, err := io.ReadAll(io.LimitReader(tr, accountSyncMaxFileBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) != h.Size {
			return nil, fmt.Errorf("archive entry %q holds %d bytes but its header says %d", h.Name, len(b), h.Size)
		}
		if err := validateCredentialContent(name, b); err != nil {
			return nil, err
		}
		out[name] = b
	}
}

// hasTarTrailer reports whether data ends with at least the two zero blocks tar
// writes to close an archive (record padding only adds more zeros).
func hasTarTrailer(data []byte) bool {
	if len(data) < 2*tarBlock {
		return false
	}
	for _, c := range data[len(data)-2*tarBlock:] {
		if c != 0 {
			return false
		}
	}
	return true
}

// validateCredentialContent refuses content that cannot be a credential a real
// agent wrote: empty (a file truncated to nothing would erase a valid login), or
// carrying a NUL byte (zero padding where the file shrank under tar — every
// credential file is text). It is the last gate before the registry is touched, and
// an independent one: it does not trust the transport's exit status.
func validateCredentialContent(name string, data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("archive entry %q is empty; refusing to replace a credential with nothing", name)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("archive entry %q contains NUL bytes (a file that shrank while it was read); refusing to replace a credential with corrupted content", name)
	}
	return nil
}

func writeFileAtomic0600(path string, data []byte) error {
	if err := config.MkdirAllUnderAFHome(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".af-account-*")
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
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
