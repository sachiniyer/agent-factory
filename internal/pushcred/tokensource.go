package pushcred

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/internal/execgroup"
)

// A configured token source for lent push credentials (#8655): a file or a
// command on the daemon box that names the ONE token a project's sandboxes are
// lent, in place of the daemon box's own GitHub login (Source).
//
// The rules, each pinned by a test:
//
//   - Read at every request, never cached: rotating the token, or changing or
//     removing the setting, reaches the next request with no restart.
//   - Fail closed: a source that cannot be read, times out, exits non-zero, or
//     gives an empty, multi-line or oversize value is a *TokenSourceError —
//     never a fallback to the daemon's login.
//   - Value-free errors: the error names the setting and a reason from a
//     closed set. The token, the file's bytes and the command's output never
//     appear in it; Detail carries only what is safe for the daemon log (a
//     path, an exit status).
//   - Bounded: the read and the run share TokenSourceTimeout, and at most
//     maxTokenBytes+1 bytes of a file or of stdout are ever held. A command's
//     stderr is discarded unread.

// ErrTokenSource marks every failure to read a configured token source.
var ErrTokenSource = errors.New("the configured push token source could not be read")

// TokenSourceTimeout bounds one read of a token file or one run of a token
// command. A var so a test can shorten it.
var TokenSourceTimeout = 10 * time.Second

// TokenSource is a configured source: the dotted setting that names it, and
// exactly one of File (an absolute path) or Command (run with sh -c).
type TokenSource struct {
	Setting string
	File    string
	Command string
}

// The reasons a source is refused — a closed set, so a refusal built from one
// is a bounded constant text.
const (
	ReasonFileMissing    = "the file does not exist"
	ReasonFileNotRegular = "it is not a regular file (af refuses a symlink, a directory or a device)"
	ReasonFileOwner      = "the file is not owned by the daemon's user"
	ReasonFileMode       = "the file is readable or writable by group or others; it must be mode 0600 or stricter"
	ReasonFileUnreadable = "the file could not be read"
	ReasonTimedOut       = "reading it timed out"
	ReasonCancelled      = "the request was cancelled before it was read"
	ReasonExited         = "the command exited non-zero"
	ReasonNotStarted     = "the command could not be started"
	ReasonEmpty          = "it gave an empty value"
	ReasonMultiLine      = "it gave more than one line"
	ReasonNotToken       = "it gave a value that is not a single printable token, or one over 4096 bytes"
	ReasonUnset          = "it names neither a file nor a command"
)

// TokenSourceReasons is every reason above, for a caller that registers the
// refusal texts it can build.
var TokenSourceReasons = []string{
	ReasonFileMissing, ReasonFileNotRegular, ReasonFileOwner, ReasonFileMode, ReasonFileUnreadable,
	ReasonTimedOut, ReasonCancelled, ReasonExited, ReasonNotStarted,
	ReasonEmpty, ReasonMultiLine, ReasonNotToken, ReasonUnset,
}

// TokenSourceError is a configured source's refusal. Error() is Setting and
// Reason alone; Detail is for the daemon log and never holds the token or any
// byte the source produced.
type TokenSourceError struct {
	Setting string
	Reason  string
	Detail  string
}

func (e *TokenSourceError) Error() string {
	return fmt.Sprintf("%s: %s", e.Setting, e.Reason)
}

func (e *TokenSourceError) Unwrap() error { return ErrTokenSource }

// ReadToken reads src once. ctx can only cut the read short;
// TokenSourceTimeout bounds it regardless.
func ReadToken(ctx context.Context, src TokenSource) (string, error) {
	fail := func(reason, detail string) (string, error) {
		return "", &TokenSourceError{Setting: src.Setting, Reason: reason, Detail: detail}
	}
	ctx, cancel := context.WithTimeout(ctx, TokenSourceTimeout)
	defer cancel()
	var (
		raw    []byte
		reason string
		detail string
	)
	switch {
	case src.File != "":
		raw, reason, detail = readTokenFile(ctx, src.File)
	case src.Command != "":
		raw, reason, detail = runTokenCommand(ctx, src.Command)
	default:
		return fail(ReasonUnset, "")
	}
	if reason != "" {
		return fail(reason, detail)
	}
	return checkTokenValue(raw, fail)
}

// checkTokenValue accepts exactly one token line: surrounding whitespace (a
// trailing newline) is dropped, and anything else that is not a plausible
// token is refused by class.
func checkTokenValue(raw []byte, fail func(reason, detail string) (string, error)) (string, error) {
	if len(raw) > maxTokenBytes {
		return fail(ReasonNotToken, fmt.Sprintf("over %d bytes", maxTokenBytes))
	}
	token := strings.TrimSpace(string(raw))
	switch {
	case token == "":
		return fail(ReasonEmpty, "")
	case strings.ContainsAny(token, "\r\n"):
		return fail(ReasonMultiLine, "")
	case !plausibleToken(token):
		return fail(ReasonNotToken, "")
	}
	return token, nil
}

// TokenFilePosture checks path the way ReadToken will, without reading it:
// the reason it would be refused for, or "" when its posture is acceptable.
// af doctor uses it.
func TokenFilePosture(path string) (reason, detail string) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ReasonFileMissing, path
		}
		return ReasonFileUnreadable, fmt.Sprintf("%s: %v", path, errnoOnly(err))
	}
	return filePosture(path, info)
}

func filePosture(path string, info os.FileInfo) (reason, detail string) {
	if !info.Mode().IsRegular() {
		return ReasonFileNotRegular, fmt.Sprintf("%s has mode %s", path, info.Mode())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return ReasonFileOwner, fmt.Sprintf("%s is owned by uid %d, not uid %d", path, st.Uid, os.Geteuid())
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return ReasonFileMode, fmt.Sprintf("%s has mode %04o — run `chmod 600 %s`", path, perm, path)
	}
	return "", ""
}

// readTokenFile opens path without following a leaf symlink and without
// blocking on a FIFO, checks the opened inode's posture (the rule af's own
// operator env file follows, internal/remoteenv), and reads at most
// maxTokenBytes+1 bytes. The read runs off the caller's goroutine so a stalled
// mount turns into a timeout instead of a wedged request.
func readTokenFile(ctx context.Context, path string) (raw []byte, reason, detail string) {
	type result struct {
		raw            []byte
		reason, detail string
	}
	done := make(chan result, 1)
	go func() {
		var r result
		r.raw, r.reason, r.detail = readTokenFileNow(path)
		done <- r
	}()
	select {
	case r := <-done:
		return r.raw, r.reason, r.detail
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ReasonTimedOut, path
		}
		return nil, ReasonCancelled, path
	}
}

func readTokenFileNow(path string) (raw []byte, reason, detail string) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, ReasonFileMissing, path
		case errors.Is(err, syscall.ELOOP):
			return nil, ReasonFileNotRegular, path + " is a symlink"
		}
		return nil, ReasonFileUnreadable, fmt.Sprintf("%s: %v", path, errnoOnly(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, ReasonFileUnreadable, fmt.Sprintf("%s: %v", path, errnoOnly(err))
	}
	if reason, detail := filePosture(path, info); reason != "" {
		return nil, reason, detail
	}
	raw, err = io.ReadAll(io.LimitReader(f, maxTokenBytes+1))
	if err != nil {
		return nil, ReasonFileUnreadable, fmt.Sprintf("%s: %v", path, errnoOnly(err))
	}
	return raw, "", ""
}

// errnoOnly keeps an fs error's errno and drops the rest: a *PathError's text
// is "op path: errno", and the path is already in the detail.
func errnoOnly(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// runTokenCommand runs command with sh -c — the way af runs move_cmd,
// on_archive_command and provision_cmd — from "/", with stdin empty, in its own
// process group so a timeout kills everything it started. stdout is kept up to
// maxTokenBytes+1 bytes and the rest discarded; stderr is never read.
func runTokenCommand(ctx context.Context, command string) (raw []byte, reason, detail string) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = "/"
	cmd.Stdin = nil
	cmd.Env = os.Environ()
	// af's one bounded-command contract (internal/execgroup): the command
	// leads its own group, a deadline SIGKILLs the whole group, and after the
	// leader exits any member still holding stdout or stderr WaitDelay later
	// is SIGKILLed too — so a command that exits 0 but leaves a background
	// child on its stdout does not leave that child running once per
	// credential request (security review on #8662). A member holding none of
	// its pipes — an ssh ControlPersist master's proxy a `ssh secrets-host …`
	// command leaves behind — is deliberately left alone (#7115).
	execgroup.Lead(cmd)
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, n: maxTokenBytes + 1}
	cmd.Stderr = io.Discard
	err := execgroup.Run(cmd)
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return nil, ReasonTimedOut, fmt.Sprintf("killed after %s", TokenSourceTimeout)
		}
		return nil, ReasonCancelled, ""
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, ReasonExited, fmt.Sprintf("exit status %d (its output is not shown)", exitErr.ExitCode())
		}
		if errors.Is(err, exec.ErrWaitDelay) {
			// The command exited 0 and only a child it left behind held stdout
			// past WaitDelay: what it printed is complete.
			return stdout.Bytes(), "", ""
		}
		return nil, ReasonNotStarted, errnoOnly(err).Error()
	}
	return stdout.Bytes(), "", ""
}
