package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
)

// InstanceRowKey is the part of a stored instance row a targeted writer matches
// on, decoded without the rest of the row.
type InstanceRowKey struct {
	Title string `json:"title"`
	ID    string `json:"id"`
}

// InstanceRowsWrite describes a write UpdateRepoInstanceRows made in place: the
// file's signature before the read and after the write, both taken under the
// file lock, the bytes written, and the replacement rows by index. It is empty
// when nothing was written in place (no replacement, or a legacy file written
// back through SaveRepoInstances).
type InstanceRowsWrite struct {
	Before, After RepoFileSignature
	Data          []byte
	// Instances is Data's instances array: the bytes a poll of the written
	// file serves, so a cache primed from this write can check it is
	// replaying exactly them.
	Instances json.RawMessage
	// Read is the instances array the write read and spliced into, so a
	// cache can tell whether it described exactly those bytes.
	Read     json.RawMessage
	Replaced map[int]json.RawMessage
	// Appended is the row AppendRepoInstanceRow added after the stored rows,
	// as its caller encoded it; nil for a replacement.
	Appended json.RawMessage
}

// ErrInstanceRowsNotCurrent is AppendRepoInstanceRow's refusal of a file it
// cannot append to row by row: missing, empty, not provably at the current
// schema, or holding a row whose key it cannot read. Nothing was written; the
// caller takes the whole-file writer, UpdateRepoInstances.
var ErrInstanceRowsNotCurrent = errors.New("instances file is not provably current; append through the whole-file writer")

// UpdateRepoInstanceRows replaces whole rows of one repo's instances file, under
// the same lock and atomic write as UpdateRepoInstances (#6976). fn receives
// every stored row's key, in stored order, and returns the replacement rows by
// index; returning none writes nothing.
//
// Only the replaced rows are encoded. Every other row keeps its stored bytes,
// so a write costs one scan of the file rather than a decode and re-encode of
// every row in it: on a home with thousands of archived rows that is the
// difference between milliseconds and most of a second per row change. A file
// that is not provably at the current schema takes the ordinary migrating read
// and is written back whole through SaveRepoInstances.
func UpdateRepoInstanceRows(repoID string, fn func(keys []InstanceRowKey) (map[int]json.RawMessage, error)) (InstanceRowsWrite, error) {
	return updateRepoInstanceRows(repoID, func(keys []InstanceRowKey, _ []json.RawMessage) (map[int]json.RawMessage, error) {
		return fn(keys)
	})
}

// AppendRepoInstanceRow adds one row after the stored rows of a current-schema
// file, under the same lock and atomic write as UpdateRepoInstances (#8861).
// fn receives every stored row's key and returns the row to append, or nil to
// write nothing. As with UpdateRepoInstanceRows, only the new row is encoded,
// and the file is byte for byte what UpdateRepoInstances writes for the same
// rows when they are in the form af writes them.
//
// Any file it cannot prove current it refuses with ErrInstanceRowsNotCurrent
// before calling fn, so those files keep the whole-file writer's bytes.
func AppendRepoInstanceRow(repoID string, fn func(keys []InstanceRowKey) (json.RawMessage, error)) (InstanceRowsWrite, error) {
	return rewriteRepoInstanceRows(repoID, true, func(keys []InstanceRowKey, _ []json.RawMessage) (map[int]json.RawMessage, json.RawMessage, error) {
		row, err := fn(keys)
		return nil, row, err
	})
}

// ReplaceCurrentRepoInstanceRows is UpdateRepoInstanceRows for a file it can
// prove current (#8861). Any other file it refuses with
// ErrInstanceRowsNotCurrent before calling fn, as AppendRepoInstanceRow does,
// so the caller's whole-file writer keeps deciding and writing those files.
func ReplaceCurrentRepoInstanceRows(repoID string, fn func(keys []InstanceRowKey) (map[int]json.RawMessage, error)) (InstanceRowsWrite, error) {
	return rewriteRepoInstanceRows(repoID, true, func(keys []InstanceRowKey, _ []json.RawMessage) (map[int]json.RawMessage, json.RawMessage, error) {
		replacements, err := fn(keys)
		return replacements, nil, err
	})
}

// updateRepoInstanceRows is UpdateRepoInstanceRows with each stored row's
// bytes beside its key, for a writer that patches a field the key does not
// carry.
func updateRepoInstanceRows(repoID string, fn func(keys []InstanceRowKey, rows []json.RawMessage) (map[int]json.RawMessage, error)) (InstanceRowsWrite, error) {
	return rewriteRepoInstanceRows(repoID, false, func(keys []InstanceRowKey, rows []json.RawMessage) (map[int]json.RawMessage, json.RawMessage, error) {
		replacements, err := fn(keys, rows)
		return replacements, nil, err
	})
}

// rewriteRepoInstanceRows is the body of both row writers: fn returns the
// replacement rows by index and a row to append. appendOnly refuses a file
// that is not provably current, before fn runs; it does not stop fn from
// replacing rows (ReplaceCurrentRepoInstanceRows).
func rewriteRepoInstanceRows(repoID string, appendOnly bool, fn func(keys []InstanceRowKey, rows []json.RawMessage) (map[int]json.RawMessage, json.RawMessage, error)) (InstanceRowsWrite, error) {
	path, err := repoInstancesPath(repoID)
	if err != nil {
		return InstanceRowsWrite{}, err
	}
	var written InstanceRowsWrite
	err = WithFileLockTimeout(path, RepoInstancesLockTimeout, func() error {
		before := statRepoFileSignature(path)
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to read repo instances: %w", err)
		}
		// A file still holding exactly the bytes the last in-place write
		// produced is current and valid by construction — its untouched rows
		// came from a validated file and its replaced ones through json.Indent
		// — so it skips the whole-file proof.
		last, _ := lastInstanceRowsWrite.Load(path)
		lastData, _ := last.([]byte)
		ownBytes := len(data) > 0 && bytes.Equal(data, lastData)
		if !ownBytes {
			// Gone or rewritten since: the remembered bytes prove nothing
			// any more, and holding a whole file for a repo that may never
			// be written again is a leak.
			lastInstanceRowsWrite.Delete(path)
		}
		current := ownBytes || ProveJSONSchemaVersion(data, InstancesSchemaVersion)
		if appendOnly && !current {
			return ErrInstanceRowsNotCurrent
		}
		var array json.RawMessage
		if current {
			array, err = instancesArrayInCurrentEnvelope(data)
		} else {
			array, err = LoadRepoInstances(repoID)
		}
		if err != nil {
			return err
		}
		var rows []json.RawMessage
		ok := false
		if current {
			rows, ok = splitValidJSONArray(array)
		}
		if !ok {
			if appendOnly {
				return ErrInstanceRowsNotCurrent
			}
			rows = nil
			if err := json.Unmarshal(array, &rows); err != nil {
				return fmt.Errorf("%w: instances must be a JSON array: %v", errInstancesSchemaContent, err)
			}
		}
		keys := make([]InstanceRowKey, len(rows))
		for i, row := range rows {
			if err := readInstanceRowKey(row, &keys[i]); err != nil {
				if appendOnly {
					return ErrInstanceRowsNotCurrent
				}
				return fmt.Errorf("%w: instance row %d: %v", errInstancesSchemaContent, i, err)
			}
		}
		replacements, appended, err := fn(keys, rows)
		if err != nil || (len(replacements) == 0 && appended == nil) {
			return err
		}
		for i, row := range replacements {
			if i < 0 || i >= len(rows) {
				return fmt.Errorf("instance row %d out of range (%d rows)", i, len(rows))
			}
			// The indentation MarshalIndent gives a row inside the envelope, so
			// a file written either way reads the same.
			var indented bytes.Buffer
			if err := json.Indent(&indented, row, "    ", "  "); err != nil {
				return fmt.Errorf("instance row %d: %w", i, err)
			}
			rows[i] = indented.Bytes()
		}
		if appended != nil {
			var indented bytes.Buffer
			if err := json.Indent(&indented, appended, "    ", "  "); err != nil {
				return fmt.Errorf("appended instance row: %w", err)
			}
			rows = append(rows, indented.Bytes())
		}
		if !current {
			out, err := json.Marshal(rows)
			if err != nil {
				return err
			}
			return SaveRepoInstances(repoID, out)
		}
		out, spliced := instancesEnvelopeFromRows(rows)
		if err := AtomicWriteFile(path, out, 0644); err != nil {
			return err
		}
		lastInstanceRowsWrite.Store(path, out)
		written = InstanceRowsWrite{Before: before, After: statRepoFileSignature(path), Data: out, Instances: spliced, Read: array, Replaced: replacements, Appended: appended}
		return nil
	})
	if err != nil {
		return InstanceRowsWrite{}, err
	}
	return written, nil
}

// lastInstanceRowsWrite holds, per instances file, the bytes the last in-place
// write produced (#6976).
var lastInstanceRowsWrite sync.Map

// instancesEnvelopeFromRows writes the current envelope around rows already
// indented for it, byte for byte what marshalInstancesEnvelope writes for the
// same rows, and returns the instances array within it.
func instancesEnvelopeFromRows(rows []json.RawMessage) (envelope, array []byte) {
	size := 64
	for _, row := range rows {
		size += len(row) + 6
	}
	b := make([]byte, 0, size)
	b = append(b, "{\n  \"schema_version\": "...)
	b = strconv.AppendInt(b, InstancesSchemaVersion, 10)
	b = append(b, ",\n  \"instances\": "...)
	start := len(b)
	b = append(b, '[')
	for i, row := range rows {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, "\n    "...)
		b = append(b, row...)
	}
	if len(rows) > 0 {
		b = append(b, "\n  "...)
	}
	b = append(b, ']')
	end := len(b)
	b = append(b, "\n}"...)
	return b, b[start:end]
}

// splitValidJSONArray returns the elements of array, which must already have
// passed json.Valid, without decoding them: the same bracket and quote
// counting ProveJSONSchemaVersion's member lookup uses on validated bytes.
func splitValidJSONArray(array []byte) ([]json.RawMessage, bool) {
	i := skipJSONSpace(array, 0)
	if i >= len(array) || array[i] != '[' {
		return nil, false
	}
	var rows []json.RawMessage
	for i = skipJSONSpace(array, i+1); i < len(array) && array[i] != ']'; {
		end, ok := endOfJSONValue(array, i)
		if !ok {
			return nil, false
		}
		rows = append(rows, json.RawMessage(array[i:end]))
		i = skipJSONSpace(array, end)
		if i < len(array) && array[i] == ',' {
			i = skipJSONSpace(array, i+1)
		}
	}
	return rows, i < len(array)
}

// readInstanceRowKey reads a row's title and id from its exact top-level
// members, decoding only those two values. A row without both in that exact
// spelling — the decoder also accepts other casings — is decoded in full.
func readInstanceRowKey(row json.RawMessage, key *InstanceRowKey) error {
	if members, ok := lastTopLevelJSONMembers(row, "title", "id"); ok && members[0] != nil && members[1] != nil &&
		json.Unmarshal(members[0], &key.Title) == nil && json.Unmarshal(members[1], &key.ID) == nil {
		return nil
	}
	*key = InstanceRowKey{}
	return json.Unmarshal(row, key)
}
