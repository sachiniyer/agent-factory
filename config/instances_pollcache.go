package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/sachiniyer/agent-factory/log"
)

// RepoFileSignature is the write-safe change signature of one repo's
// instances.json (#5169). It captures every property of the file object a
// write can move without touching the byte stream the cache never sees:
//
//   - (dev, ino) names the file object. Every af writer — SaveRepoInstances,
//     UpdateRepoInstances, the schema-migration write-back — goes through
//     AtomicWriteFile's rename, which always lands a NEW inode, so af's own
//     writes can never reuse the signature they invalidate. That is the
//     "generation bump" an in-process writer would otherwise have to provide.
//   - size and nanosecond mtime catch in-place rewrites; both move unless the
//     writer produces identical-length content within one filesystem timestamp
//     tick.
//   - ctime closes the residual hole mtime leaves: it is not settable, so a
//     back-dated restore (cp -p, tar, rsync -t) of same-size content over the
//     same inode still moves it. On platforms without a known ctime field the
//     helper reports zero and the rest of the signature still stands.
//   - perm catches a chmod that changes whether the file may be read at all,
//     which the daemon must observe rather than serve cached bytes.
//
// A signature hit therefore means the bytes parsed are the bytes on disk; any
// write — atomic rename, in-place rewrite, metadata-only chmod — produces a
// different signature and forces a full re-read, re-migrate, and re-parse.
//
// Almost any write. The filesystem stamps inode times at kernel-tick
// granularity — 1ms at HZ=1000, 4ms at HZ=250, 10ms at HZ=100 — so a rewrite
// landing inside the same tick as the stamped one leaves mtime and ctime
// untouched, and a same-size one then reproduces the signature exactly
// (#8284). git solves the identical problem for its index by treating a stat
// match inside the granularity window as unverified ("racy") and comparing
// content; the signature carries the same rule here: while its stamps sit
// within one racy margin of the instant they were recorded, racy() flags it
// and the caller must re-verify content instead of trusting the match.
type RepoFileSignature struct {
	dev     uint64
	ino     uint64
	size    int64
	mtimeNS int64
	ctimeNS int64
	perm    uint32
	known   bool
}

// Known reports whether the signature was computed from a real stat. A zero
// signature never compares equal to a real one, so callers may hand it around
// without a separate validity flag.
func (s RepoFileSignature) Known() bool { return s.known }

// racy reports whether the signature's stamps are too fresh to trust on their
// own (#8284). A write landing inside one filesystem tick of the stamped time
// reproduces mtime and ctime, so while recordedAt — the observation-clock
// instant this signature's content was last verified at — is within margin of
// either stamp, the ambiguity window is still open: a rewrite could be hiding
// under an identical signature and the content must be re-checked. Once a
// verification happens a full margin past both stamps the tick that could
// hide it has closed, and the signature attests the bytes by itself again. A
// stamp dated after recordedAt is racy too — the most that proves is that
// someone is forging times, which is a reason to verify, not to trust.
func (s RepoFileSignature) racy(recordedAt int64, margin time.Duration) bool {
	m := int64(margin)
	return recordedAt-s.mtimeNS < m || recordedAt-s.ctimeNS < m
}

// statRepoFileSignature stats path and returns its signature, or the zero
// signature if the stat fails or the platform has no Stat_t to read. Failing
// open — unknown rather than a partial guess — means a file this cannot
// fingerprint is simply never cached and always re-read.
func statRepoFileSignature(path string) RepoFileSignature {
	info, err := os.Stat(path)
	if err != nil {
		return RepoFileSignature{}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return RepoFileSignature{}
	}
	return RepoFileSignature{
		dev:     uint64(st.Dev),
		ino:     uint64(st.Ino),
		size:    info.Size(),
		mtimeNS: info.ModTime().UnixNano(),
		ctimeNS: statCTimeNS(info),
		perm:    uint32(info.Mode().Perm()),
		known:   true,
	}
}

// RepoInstancesPollResult is one pass over every repo's instances.json: the
// same triple LoadAllRepoInstancesReportingMissing returns, plus a signature
// for every repo whose file was observed AND proven non-racy this call. Only
// signature-bearing repos may be cached downstream; a repo whose file was
// missing, unreadable under the stat, rewritten mid-parse, or whose stamps
// still sit inside the racy margin gets no signature — so nothing downstream
// keys a cache to a stamp a same-tick rewrite could still reproduce.
type RepoInstancesPollResult struct {
	Instances  map[string]json.RawMessage
	Skipped    []RepoInstancesSkip
	Missing    map[string]bool
	Signatures map[string]RepoFileSignature
}

type repoInstancesPollEntry struct {
	sig RepoFileSignature
	raw json.RawMessage
	// data is the file bytes raw was extracted from. While the entry is racy
	// a signature match cannot attest the content — a same-tick rewrite would
	// carry this exact signature — so the file is re-read and compared
	// against these bytes instead. Keeping them costs nothing in the common
	// case: a current-schema raw is a subslice of data, so its backing array
	// is retained anyway, and a corrupt file's raw IS data. Comparing bytes
	// is exact and, unlike hashing them, near free: a SHA-256 of a
	// 6,000-session file took ~24ms on every cache miss.
	data []byte
	// recordedAt is the observation-clock instant this content was last
	// verified: at store, or at a racy re-verification that found the bytes
	// unchanged. The entry stops being racy once recordedAt lands a full
	// racyMargin past the signature's stamps, because the tick that could
	// hide a rewrite of the same signature has closed by then.
	recordedAt int64
}

// RepoInstancesFileCache is the per-repo file cache behind the daemon's
// instance poll (#5169). It fuses what used to be two full passes over every
// repo file — the standalone in-place migration sweep (now this cache's
// migrateAndExtract cold path) and LoadAllRepoInstancesReportingMissing's
// read+extract — into one stat-gated load: a file whose signature still matches
// the cached entry is served from the cache without being read, validated,
// normalized, or migrated at all.
//
// The cached value is the extracted instances array, exactly what
// loadRepoInstancesForAll returned: normalized array bytes for a loadable file,
// the raw file bytes for a corrupt one (the daemon's own decoder then raises
// the corruption and reports it, as before), or "[]" for a missing/empty file.
// Keeping the bytes means a downstream consumer that missed its own cache can
// still parse a hit — and means a corrupt file keeps costing nothing per tick.
//
// Racy-timestamp handling (#8284), after git's index: while a cached entry's
// signature sits inside one racy margin of when it was recorded, a signature
// match no longer proves the bytes — a same-tick rewrite would carry the
// identical signature — so the file is re-read and compared byte for byte
// instead. Each matching verification re-stamps recordedAt; once it lands a
// full margin past the stamps the ambiguity tick has closed and the cheap
// signature-only path resumes.
type RepoInstancesFileCache struct {
	mu      sync.Mutex
	entries map[string]repoInstancesPollEntry
	// hits and reads exist so tests and benchmarks can observe that a
	// non-racy unchanged poll tick performs zero file reads.
	hits  atomic.Int64
	reads atomic.Int64
	// statSig, now and racyMargin are the seams tests use to drive the racy
	// paths deterministically instead of depending on the host's HZ: a stat
	// that pins inode times inside one tick simulates a coarse kernel clock
	// (4ms at HZ=250), the controllable clock decides whether a record sits
	// inside or past the margin, and the margin itself can be widened or
	// zeroed outright.
	statSig    func(path string) RepoFileSignature
	now        func() time.Time
	racyMargin time.Duration
}

// defaultRacyMargin is the inode-timestamp ambiguity window: the widest tick
// a stock Linux kernel stamps at — 10ms at HZ=100, comfortably over HZ=250's
// 4ms and HZ=1000's 1ms. A signature whose stamps are younger than this at
// their last verification is re-checked by content, not trusted.
const defaultRacyMargin = 10 * time.Millisecond

// NewRepoInstancesFileCache returns an empty cache. One instance is meant to
// live behind the daemon's poll loop; tests construct their own.
func NewRepoInstancesFileCache() *RepoInstancesFileCache {
	return &RepoInstancesFileCache{
		entries:    make(map[string]repoInstancesPollEntry),
		statSig:    statRepoFileSignature,
		now:        time.Now,
		racyMargin: defaultRacyMargin,
	}
}

// Stats reports cache hits and real file reads since the cache was created.
func (c *RepoInstancesFileCache) Stats() (hits, reads int64) {
	return c.hits.Load(), c.reads.Load()
}

// SetRacyClockForTest swaps the observation clock and returns a function
// restoring the production default. It exists for other packages' tests —
// the daemon's refresh-path assertions — that need to observe the post-margin
// steady state deterministically instead of waiting out the real racy window.
// The same-package tests drive now, statSig, and racyMargin directly.
func (c *RepoInstancesFileCache) SetRacyClockForTest(now func() time.Time) (restore func()) {
	prev := c.now
	c.now = now
	return func() { c.now = prev }
}

// LoadAll returns the per-repo view the daemon refreshes from. Its contract
// mirrors LoadAllRepoInstancesReportingMissing — same Instances map, same
// Missing semantics, same skip-list shape for repoIDs that cannot resolve to a
// path — with the migration sweep's error behavior fused in: a file that exists
// but cannot be read, or fails to migrate for a reason other than malformed
// content, aborts the whole load the way the standalone sweep did, while a
// malformed file keeps producing its raw bytes for the daemon to name.
//
// Each poll that observes a file's signature unchanged — and past its racy
// margin — returns the cached extraction without touching the file, so a
// steady-state tick is O(number of repo directories), not O(total records
// across them).
func (c *RepoInstancesFileCache) LoadAll() (RepoInstancesPollResult, error) {
	dir, err := instancesDirPath()
	if err != nil {
		return RepoInstancesPollResult{}, err
	}
	result := RepoInstancesPollResult{
		Instances:  make(map[string]json.RawMessage),
		Missing:    make(map[string]bool),
		Signatures: make(map[string]RepoFileSignature),
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}
		return RepoInstancesPollResult{}, fmt.Errorf("failed to read instances directory: %w", err)
	}

	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		repoID := entry.Name()
		path, perr := repoInstancesPath(repoID)
		if perr != nil {
			// The standalone sweeps answered this case twice over: the
			// migrator's walk warned and skipped the name, and the loader's
			// repoInstancesPath failure logged it again and landed it on the
			// skip list. Keep all three outputs.
			log.WarningLog.Printf("skipping instances subdirectory %q: not a valid repo id: %v", repoID, perr)
			log.WarningLog.Printf("failed to load instances for repo %s: %v", repoID, perr)
			result.Skipped = append(result.Skipped, RepoInstancesSkip{RepoID: repoID, Err: perr})
			continue
		}
		seen[path] = true
		raw, missing, sig, err := c.loadRepoFile(repoID, path)
		if err != nil {
			return RepoInstancesPollResult{}, err
		}
		if missing {
			result.Missing[repoID] = true
		}
		result.Instances[repoID] = raw
		if sig.Known() {
			result.Signatures[repoID] = sig
		}
	}
	c.prune(seen)
	return result, nil
}

// loadRepoFile produces the loader-visible bytes for one repo file: a
// non-racy signature hit serves the recorded extraction, a racy one re-reads
// the file and compares it to the recorded bytes — a same-tick rewrite would
// carry the identical signature — and a miss performs today's full pipeline:
// read, migrate-if-needed, extract, cached under the file's observed
// signature.
func (c *RepoInstancesFileCache) loadRepoFile(repoID, path string) (json.RawMessage, bool, RepoFileSignature, error) {
	observedAt := c.now()
	pre := c.statSig(path)
	if pre.Known() {
		if ent, ok := c.get(path); ok && ent.sig == pre {
			if !pre.racy(ent.recordedAt, c.racyMargin) {
				c.hits.Add(1)
				return ent.raw, false, pre, nil
			}
			return c.verifyRacy(repoID, path, pre, ent, observedAt)
		}
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return readFailure(repoID, rerr)
	}
	c.reads.Add(1)
	return c.ingest(repoID, path, data, pre, observedAt)
}

// readFailure gives the cold path and the racy re-verification one read-error
// contract: a vanished file is a missing repo, and any other failure aborts
// the whole load — the standalone migration sweep read every repo file BEFORE
// the loader ran, so a read failure never reached the loader's skip list, it
// aborted the whole refresh, and this read stands in for that one.
func readFailure(repoID string, rerr error) (json.RawMessage, bool, RepoFileSignature, error) {
	if os.IsNotExist(rerr) {
		return json.RawMessage("[]"), true, RepoFileSignature{}, nil
	}
	return nil, false, RepoFileSignature{}, fmt.Errorf("failed to migrate instances for repo %s: %w",
		repoID, fmt.Errorf("failed to read repo instances: %w", rerr))
}

// verifyRacy resolves a signature hit on a racy entry: while the stamps sit
// inside the margin of their recording instant, a rewrite landing in their
// tick would carry this exact signature, so the file is re-read and compared
// against the recorded bytes — the same thing git does when it re-stats a
// racily clean index entry by content. A content match re-attests the
// cached extraction at this observation (touch advances recordedAt, which is
// what eventually lets the entry leave the racy window); a mismatch is the
// rewrite the racy path exists to catch, and the fresh bytes go through the
// full pipeline rather than a second read.
func (c *RepoInstancesFileCache) verifyRacy(repoID, path string, pre RepoFileSignature, ent repoInstancesPollEntry, observedAt time.Time) (json.RawMessage, bool, RepoFileSignature, error) {
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		return readFailure(repoID, rerr)
	}
	c.reads.Add(1)
	if c.statSig(path) == pre && bytes.Equal(data, ent.data) {
		c.hits.Add(1)
		return ent.raw, false, c.touch(path, ent, observedAt), nil
	}
	return c.ingest(repoID, path, data, pre, observedAt)
}

// ingest runs the full pipeline — migrate-if-needed, extract — on file bytes
// already read, then caches the result under pre. It backs both the cold path
// and the racy path whose content check proved the stamps were lying.
func (c *RepoInstancesFileCache) ingest(repoID, path string, data []byte, pre RepoFileSignature, observedAt time.Time) (json.RawMessage, bool, RepoFileSignature, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		empty := json.RawMessage("[]")
		return empty, false, c.store(path, pre, data, empty, observedAt), nil
	}
	if !ProveJSONSchemaVersion(data, InstancesSchemaVersion) {
		return c.migrateAndExtract(repoID, path, data, pre, observedAt)
	}
	instances, err := instancesArrayInCurrentEnvelope(data)
	if err != nil {
		// Preserve the decode-and-report contract for corrupt content: the
		// all-repo loaders always returned the file's own bytes so the
		// daemon's row decode is what names the corruption.
		raw := json.RawMessage(data)
		return raw, false, c.store(path, pre, data, raw, observedAt), nil
	}
	return instances, false, c.store(path, pre, data, instances, observedAt), nil
}

// migrateAndExtract is the cold path for bytes ProveJSONSchemaVersion did not
// prove current: legacy schemas, newer schemas, and corrupt content all meet
// the real migration machinery here, under the file lock, exactly as the
// standalone sweep ran it. The plan's Validate is swapped for the same
// array-capturing form extractInstancesArray uses, so the envelope still decodes
// exactly once (#3726).
func (c *RepoInstancesFileCache) migrateAndExtract(repoID, path string, data []byte, pre RepoFileSignature, observedAt time.Time) (json.RawMessage, bool, RepoFileSignature, error) {
	var captured json.RawMessage
	validated := false
	plan := NewInstancesSchemaMigrationPlan(path)
	plan.Validate = func(migrated []byte) error {
		validated = true
		var err error
		captured, err = decodeInstancesEnvelope(migrated)
		return err
	}
	_, result, merr := LoadAndMigrateSchemaFile(plan)
	if merr != nil {
		var newer *UnsupportedSchemaVersionError
		switch {
		case errors.As(merr, &newer):
			return nil, false, RepoFileSignature{}, fmt.Errorf("failed to migrate instances for repo %s: %w", repoID, merr)
		case errors.Is(merr, errInstancesSchemaContent):
			// A malformed file is skip-and-warn per repo, not an abort: hand
			// the daemon the raw file bytes, whose row decode reports the
			// corruption exactly as before.
			raw := json.RawMessage(data)
			return raw, false, c.store(path, pre, data, raw, observedAt), nil
		default:
			return nil, false, RepoFileSignature{}, fmt.Errorf("failed to migrate instances for repo %s: %w", repoID, merr)
		}
	}
	if !validated {
		return nil, false, RepoFileSignature{}, fmt.Errorf("failed to migrate instances for repo %s: %w",
			repoID, fmt.Errorf("%w: instances envelope was migrated without being decoded", errInstancesSchemaContent))
	}
	if result.Migrated {
		// The file was just rewritten; the pre-read signature describes the old
		// inode. Report no signature so the next poll re-observes the migrated
		// file, then reaches steady state.
		return captured, false, RepoFileSignature{}, nil
	}
	// The probe refused a file the full plan proved current — escaped keys or
	// unusual formatting — and nothing was rewritten, so the stat bracket still
	// describes the bytes that were parsed.
	return captured, false, c.store(path, pre, data, captured, observedAt), nil
}

// store records raw for path under pre, and returns the signature to report —
// but only when the file still carries that signature AFTER the parse AND the
// signature is past its racy margin. The stat bracket is what makes the cache
// correct: if the parse read stale bytes and a write landed mid-flight, the
// post-parse stat disagrees with pre, nothing is cached, and the next poll
// re-reads rather than serving a signature-attested view of superseded
// content. The racy check is what makes the signature reportable: while its
// stamps sit inside one margin of recordedAt, a same-tick rewrite could still
// reproduce them — so downstream signature-keyed caches get no signature to
// bind to these bytes until the window closes (#8284). The entry keeps
// the file bytes themselves (data), not just the extracted raw, so the racy
// path can compare a fresh read against exactly what was parsed.
func (c *RepoInstancesFileCache) store(path string, pre RepoFileSignature, data, raw json.RawMessage, observedAt time.Time) RepoFileSignature {
	if !pre.Known() {
		return RepoFileSignature{}
	}
	post := c.statSig(path)
	if post != pre {
		return RepoFileSignature{}
	}
	recordedAt := observedAt.UnixNano()
	c.mu.Lock()
	c.entries[path] = repoInstancesPollEntry{
		sig:        pre,
		raw:        raw,
		data:       data,
		recordedAt: recordedAt,
	}
	c.mu.Unlock()
	if pre.racy(recordedAt, c.racyMargin) {
		return RepoFileSignature{}
	}
	return pre
}

// touch re-attests a racy entry whose content just verified unchanged:
// recordedAt advances to this observation — the mechanism that eventually
// lets the entry leave the racy window — and the signature is handed back for
// downstream reporting only once it does.
func (c *RepoInstancesFileCache) touch(path string, ent repoInstancesPollEntry, observedAt time.Time) RepoFileSignature {
	recordedAt := observedAt.UnixNano()
	c.mu.Lock()
	if cur, ok := c.entries[path]; ok && cur.sig == ent.sig {
		cur.recordedAt = recordedAt
		c.entries[path] = cur
	}
	c.mu.Unlock()
	if ent.sig.racy(recordedAt, c.racyMargin) {
		return RepoFileSignature{}
	}
	return ent.sig
}

// NoteWrite records the bytes this process just wrote in place (#6976), so the
// next poll's read-back verifies them by content — the racy path's re-read and
// byte comparison — instead of migrating and extracting the file again. The
// entry goes through store, so a file rewritten since the write is not cached,
// and a later rewrite under the same signature fails the comparison.
func (c *RepoInstancesFileCache) NoteWrite(repoID string, w InstanceRowsWrite) {
	if w.Data == nil || !w.After.Known() {
		return
	}
	path, err := repoInstancesPath(repoID)
	if err != nil {
		return
	}
	raw, err := instancesArrayInCurrentEnvelope(w.Data)
	if err != nil {
		return
	}
	c.store(path, w.After, w.Data, raw, c.now())
}

func (c *RepoInstancesFileCache) get(path string) (repoInstancesPollEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[path]
	return ent, ok
}

// prune drops entries for paths this poll did not enumerate — repo dirs that
// vanished, or paths from an AF home this cache is no longer pointed at — so
// the map stays bounded by the live repo set.
func (c *RepoInstancesFileCache) prune(seen map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for path := range c.entries {
		if !seen[path] {
			delete(c.entries, path)
		}
	}
}
