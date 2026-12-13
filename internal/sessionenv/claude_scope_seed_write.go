package sessionenv

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/sachiniyer/agent-factory/log"
)

// claudeSeedLockFile serializes first-run seeding of one scope dir across
// processes (#8314). Two sessions on the same named account start their panes
// concurrently, and for a LOCAL named account the scope dir is the operator's
// real account registry: an unserialized read-modify-write there can install a
// torn file or drop a peer's project entry. The file is never removed —
// unlinking a flock file lets a waiter lock an inode a newcomer no longer
// reaches.
const claudeSeedLockFile = ".af-seed.lock"

// claudeSeedLockWait bounds how long a pane waits for a peer's seed. A merge
// holds the lock for milliseconds, but many panes on one account starting
// together on a loaded host queue behind each other, and a pane that gives up
// launches unseeded and stalls at claude's trust dialog. A few seconds of
// launch delay under contention beats that, so the bound is generous (#8415);
// a wait this long means something is wrong, and seeding is best-effort (the
// dialog gate still protects delivery), so the launch then proceeds unseeded
// rather than stalling. A var so tests can set it.
var claudeSeedLockWait = 10 * time.Second

// errClaudeSeedLockBusy reports that claudeSeedLockWait elapsed with a peer
// still holding the scope's seed lock.
var errClaudeSeedLockBusy = errors.New("another af process is still seeding this account")

// renameClaudeState is os.Rename, swappable so a test can fail the commit
// step and prove the staged temp file does not linger.
var renameClaudeState = os.Rename

// warnClaudeSeed reports a skipped seed. The pane's stderr is where the person
// waiting on the launch looks, and the af log keeps it past the pane. Tests
// swap it to observe the warning without writing to the test's stderr.
var warnClaudeSeed = func(format string, args ...any) {
	msg := "af: claude first-run seeding skipped: " + fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintln(os.Stderr, msg)
	log.WarningLog.Print(msg)
}

// lockClaudeScope takes the scope dir's exclusive seed lock, polling for at
// most wait. O_NOFOLLOW keeps a planted symlink from redirecting the lock (and
// its O_CREAT) outside the scope. The returned func releases the lock.
func lockClaudeScope(dir string, wait time.Duration) (func(), error) {
	path := filepath.Join(dir, claudeSeedLockFile)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	delay := 2 * time.Millisecond
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
				_ = file.Close()
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("lock %s: %w", path, errClaudeSeedLockBusy)
		}
		time.Sleep(delay)
		if delay < 50*time.Millisecond {
			delay *= 2
		}
	}
}

// mergeClaudeStateFile applies mutate to the JSON object at path and commits
// the result atomically. The caller must hold the scope's seed lock: this read
// IS the re-read under the lock, so every key a peer seed (or claude itself)
// wrote before the lock was taken is carried forward rather than lost.
//
// The operator's file is never damaged: anything that is not a regular file
// holding one JSON object — a symlink, invalid JSON, a top-level array, a
// mutate that finds an unexpected shape — is left exactly as it is. An existing
// file keeps its mode; a new one is created 0600. Numbers are carried as their
// literal text (UseNumber), so 64-bit values claude stored are not rounded
// through float64. A merge that changes nothing writes nothing. Returns true
// when the file was written.
func mergeClaudeStateFile(path string, mutate func(map[string]any) bool) bool {
	doc := map[string]any{}
	data, mode, exists, err := readClaudeState(path)
	if err != nil {
		warnClaudeSeed("%v", err)
		return false
	}
	if exists {
		if doc, err = decodeClaudeState(data); err != nil {
			warnClaudeSeed("%s is not a JSON object (%v); leaving it untouched — fix or remove it so claude can read it", path, err)
			return false
		}
	}
	before, err := encodeClaudeState(doc)
	if err != nil {
		return false
	}
	if !mutate(doc) {
		warnClaudeSeed("%s has an unexpected shape; leaving it untouched", path)
		return false
	}
	after, err := encodeClaudeState(doc)
	if err != nil {
		return false
	}
	if exists && bytes.Equal(before, after) {
		return false
	}
	if err := writeClaudeStateAtomic(path, after, mode); err != nil {
		warnClaudeSeed("write %s: %v", path, err)
		return false
	}
	return true
}

// readClaudeState reads the state file through one descriptor: O_NOFOLLOW
// refuses a symlink (renaming over it would replace someone's dotfile link with
// a regular file), O_NONBLOCK keeps a FIFO planted at the name from stalling
// the launch, and the mode and regular-file check come from fstat on that same
// descriptor, so nothing swapped in after an lstat can be read instead. A
// missing file reports exists=false with the 0600 a new file gets.
func readClaudeState(path string) (data []byte, mode os.FileMode, exists bool, err error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0o600, false, nil
	}
	if errors.Is(err, unix.ELOOP) {
		return nil, 0, false, fmt.Errorf("%s is a symlink; leaving it untouched", path)
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, 0, false, fmt.Errorf("inspect %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, false, fmt.Errorf("%s is not a regular file; leaving it untouched", path)
	}
	data, err = io.ReadAll(file)
	if err != nil {
		return nil, 0, false, fmt.Errorf("read %s: %w", path, err)
	}
	return data, info.Mode().Perm(), true, nil
}

// decodeClaudeState parses exactly one JSON object, numbers kept as written.
func decodeClaudeState(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the top-level value")
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, errors.New("top-level value is not an object")
	}
	return obj, nil
}

// encodeClaudeState renders doc the way claude writes its own state (two-space
// indent, no HTML escaping), so a seeded file reads like one claude wrote.
func encodeClaudeState(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeClaudeStateAtomic stages data in a temp file unique to this writer in
// path's directory, fsyncs it, and renames it over path. A fixed staging name
// let two writers truncate and rename each other's bytes (#8314); CreateTemp's
// O_EXCL name cannot be shared. The temp is removed on every failure.
//
// No MkdirAll: seeding only runs where .credentials.json already exists, so the
// scope dir is present — and a bare MkdirAll under the AF home is refused
// anyway (#1093, bare_mkdirall_test).
func writeClaudeStateAtomic(path string, data []byte, mode os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".af-seed-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	// Fchmod, not the create mode: umask must not narrow or widen what the
	// operator chose for the file being replaced.
	if err = tmp.Chmod(mode); err != nil {
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = renameClaudeState(tmpName, path); err != nil {
		return err
	}
	if d, derr := os.Open(dir); derr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
