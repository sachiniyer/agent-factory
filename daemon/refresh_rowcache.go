package daemon

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/log"
	"github.com/sachiniyer/agent-factory/session"
)

// repoRowsOutcome is everything refreshDaemonInstances derived from one repo's
// instances.json the last time the file carried its current signature: the
// parse verdict — empty, corrupt, or the decoded rows — plus each row's
// precomputed daemon key. While the signature holds, a poll replays this
// outcome instead of re-reading, re-validating, and re-decoding the file
// (#5169).
//
// Only the PARSE is replayed. The materialize loop still runs over the cached
// rows against the live existing map on every tick, so existing-wins pointer
// reuse, per-tick retry of a row that cannot materialize, the legacy-ID
// backfill write, ghost task-run counting, and the reread retraction accounting
// all run through the same code they did before — fed cached rows instead of a
// fresh unmarshal of unchanged bytes.
type repoRowsOutcome struct {
	sig config.RepoFileSignature
	// corruptErr is set for a file whose rows could not be decoded at all; the
	// poll replays the corrupt-repo branch, warning and all.
	corruptErr error
	// empty is set for a file whose rows decoded to nothing — a "[]", a "null",
	// or the same via a missing file, though missing files never carry a
	// signature and so never reach this.
	empty bool
	rows  []session.InstanceData
	keys  []string
	// written overlays rows by index with the rows this process wrote in
	// place since rows was decoded (noteWrite). rows is shared and never
	// modified, so a write costs a copy of this small map, not of every row.
	written map[int]session.InstanceData
	// instances, set on an outcome noteWrite carried across an own write, is
	// the array that write produced. The signature alone cannot vouch for
	// it: an outside in-place rewrite in the same tick keeps the signature,
	// and the file cache tells the two apart only by bytes. So such an
	// outcome replays only while the loader serves exactly these bytes.
	instances json.RawMessage
}

// replays reports whether the outcome describes raw, the array the loader
// served under its signature.
func (o repoRowsOutcome) replays(raw json.RawMessage) bool {
	return o.instances == nil || bytes.Equal(o.instances, raw)
}

// repoRowsOutcomeCache stores one outcome per repoID, keyed by the file
// signature that produced it. Entries are only ever installed when the loader
// reported a signature — proof the file state was observed — and a hit requires
// the signature to still match, so a write of any kind re-derives the outcome.
type repoRowsOutcomeCache struct {
	mu      sync.Mutex
	entries map[string]repoRowsOutcome
	hits    atomic.Int64
}

// refreshRowOutcomes is the poll loop's outcome cache. Package-level because
// refreshDaemonInstances is a free function shared by restoreInstances and
// refreshLocked; entries are signature-gated, so a test that reuses a repoID in
// a different AF home can only miss.
var refreshRowOutcomes = &repoRowsOutcomeCache{entries: make(map[string]repoRowsOutcome)}

// get returns the cached outcome for repoID when the file's signature is
// unchanged. A repo the loader did not sign — a missing file, a stat failure,
// or a file the parse saw get rewritten mid-flight — never hits.
func (c *repoRowsOutcomeCache) get(repoID string, sig config.RepoFileSignature) (repoRowsOutcome, bool) {
	if !sig.Known() {
		return repoRowsOutcome{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[repoID]
	if !ok || ent.sig != sig {
		return repoRowsOutcome{}, false
	}
	c.hits.Add(1)
	return ent, true
}

func (c *repoRowsOutcomeCache) store(repoID string, outcome repoRowsOutcome) {
	if !outcome.sig.Known() {
		return
	}
	c.mu.Lock()
	c.entries[repoID] = outcome
	c.mu.Unlock()
}

// noteWrite carries repoID's outcome across an in-place row write this process
// made (#6976): when the cached outcome is for exactly the bytes the write
// replaced rows in (its signature is the write's Before), the outcome for the
// written bytes is the same rows with the replaced ones decoded from what was
// written — what a full decode would produce, without one. Anything else is
// left for the next poll to decode.
func (c *repoRowsOutcomeCache) noteWrite(repoID string, w config.InstanceRowsWrite) {
	if w.Instances == nil || !w.Before.Known() || !w.After.Known() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[repoID]
	// The signature alone cannot vouch that the outcome describes the bytes
	// the write spliced into: an outside same-size rewrite in the same tick
	// keeps it. So the outcome must also replay the array the write read.
	if !ok || ent.sig != w.Before || ent.corruptErr != nil || ent.empty || !ent.replays(w.Read) {
		return
	}
	written := maps.Clone(ent.written)
	if written == nil {
		written = make(map[int]session.InstanceData, len(w.Replaced))
	}
	rows, keys := ent.rows, ent.keys
	keysCopied := false
	for i, raw := range w.Replaced {
		if i < 0 || i >= len(ent.rows) {
			return
		}
		var row session.InstanceData
		if err := json.Unmarshal(raw, &row); err != nil {
			return
		}
		written[i] = row
		// A row write keeps its title, except the archived-name reuse's
		// rename (#8861). A full decode keys the row by its new title, so
		// the replay must too; keys is shared with every reader of the old
		// outcome, so the new key goes on a copy.
		if key := daemonInstanceKey(repoID, row.Title); key != keys[i] {
			if !keysCopied {
				keys, keysCopied = slices.Clone(keys), true
			}
			keys[i] = key
		}
	}
	if w.Appended != nil {
		// rows and keys are shared with every reader of the old outcome, so
		// the appended row goes on copies (#8861).
		var row session.InstanceData
		if err := json.Unmarshal(w.Appended, &row); err != nil {
			return
		}
		rows = append(slices.Clip(rows), row)
		keys = append(slices.Clip(keys), daemonInstanceKey(repoID, row.Title))
	}
	c.entries[repoID] = repoRowsOutcome{sig: w.After, rows: rows, keys: keys, written: written, instances: w.Instances}
}

// prune drops outcomes for repos absent from this poll's load result — dirs
// that vanished or were skipped — keeping the map bounded by the live set.
func (c *repoRowsOutcomeCache) prune(all map[string]json.RawMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for repoID := range c.entries {
		if _, ok := all[repoID]; !ok {
			delete(c.entries, repoID)
		}
	}
}

// hitsTotal exposes the hit count for tests asserting that an unchanged tick
// replayed rather than re-parsed.
func (c *repoRowsOutcomeCache) hitsTotal() int64 { return c.hits.Load() }

// recordCorruptedRepo is the corrupted-file branch of the refresh loop, lifted
// out so a replayed corrupt outcome and a fresh parse failure share one body:
// warn, mark the repo skipped, and re-hydrate its prior in-memory instances so
// a transient corruption does not silently drop running sessions (#603).
func recordCorruptedRepo(repoID string, err error, existing, next map[string]*session.Instance, skipped []SkippedRepo) []SkippedRepo {
	log.WarningLog.Printf("daemon skipping repo %s: corrupted instances.json: %v", repoID, err)
	skipped = append(skipped, SkippedRepo{RepoID: repoID, Reason: SkippedRepoReasonCorruptedInstancesJSON})
	if existing != nil {
		keyPrefix := repoID + "\x00"
		for key, inst := range existing {
			if strings.HasPrefix(key, keyPrefix) {
				next[key] = inst
			}
		}
	}
	return skipped
}
