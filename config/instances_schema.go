package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/sachiniyer/agent-factory/log"
)

var errInstancesSchemaContent = errors.New("invalid instances.json schema content")

type instancesEnvelope struct {
	SchemaVersion int             `json:"schema_version"`
	Instances     json.RawMessage `json:"instances"`
}

// NewInstancesSchemaMigrationPlan returns the v0 array-root -> v1 envelope
// migration plan for a single per-repo instances.json file.
func NewInstancesSchemaMigrationPlan(path string) SchemaMigrationPlan {
	registry := NewSchemaMigrationRegistry()
	if err := registry.Register(LegacySchemaVersion, migrateLegacyInstancesArray); err != nil {
		panic(err)
	}
	return SchemaMigrationPlan{
		StoreName:      InstancesFileName,
		Path:           path,
		CurrentVersion: InstancesSchemaVersion,
		DetectVersion:  detectInstancesSchemaVersion,
		Migrators:      registry,
		Validate:       validateInstancesEnvelope,
		Perm:           0644,
		// detectInstancesSchemaVersion is DetectJSONSchemaVersion plus a
		// "null" -> legacy pre-case, and the probe refuses "null" (it is not a
		// JSON object), so the two agree wherever the probe answers true.
		ProveCurrentVersion: ProveJSONSchemaVersion,
		// instances.json is af-managed state at a path af chose, so the
		// migration write-back keeps the plain writer's semantics — the same
		// side of #3672 every other write to this file is on. Stated rather
		// than left to the zero value because the store next door
		// (task/schema_migration.go) answers the other way, and a reader
		// comparing the two should find the decision, not its absence.
		LinkPolicy: SchemaWriteReplaceLink,
	}
}

// repoInstanceIDsForDaemonLoad lists the repo-scoped subdirectories under the
// instances directory. It is the walk the upgrade manifest
// (RepoInstancesMigrateOnLoadPaths) enumerates, so the manifest snapshots every
// per-repo instances.json. A missing instances directory is not an error: a
// daemon with no per-repo state has nothing to snapshot.
//
// A subdirectory whose name is not a valid repoID is skipped here, the same way
// a non-directory entry already is. repoInstancesPath validates the id before
// touching the filesystem, so feeding an unvalidated name to the manifest's
// resolve step fails at that pre-condition — a failure that is neither corrupted
// content nor a write failure. Skipping at the walk keeps that class from
// blocking the manifest while preserving the hard-refuse posture for real repos
// with read/write/newer-schema problems. This matches
// LoadAllRepoInstancesReportingMissing, which already logs and continues on the
// identical case (state.go).
func repoInstanceIDsForDaemonLoad() ([]string, error) {
	dir, err := instancesDirPath()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read instances directory: %w", err)
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if err := ValidateRepoID(entry.Name()); err != nil {
			log.WarningLog.Printf("skipping instances subdirectory %q: not a valid repo id: %v", entry.Name(), err)
			continue
		}
		ids = append(ids, entry.Name())
	}
	return ids, nil
}

// RepoInstancesMigrateOnLoadPaths returns the absolute path of every per-repo
// instances.json under the instances directory. The upgrade transaction manifest
// (#2212 R3) snapshots exactly these files — letting a binary-only rollback to
// the previous daemon restore state in a schema it can still read, instead of
// stranding it on a vN+1 file it cannot parse. Errors propagate rather than
// skip: an incomplete manifest silently under-protects the rollback, which is
// the failure mode this whole path exists to prevent.
func RepoInstancesMigrateOnLoadPaths() ([]string, error) {
	ids, err := repoInstanceIDsForDaemonLoad()
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(ids))
	for _, repoID := range ids {
		path, err := repoInstancesPath(repoID)
		if err != nil {
			return nil, fmt.Errorf("resolve instances path for repo %s: %w", repoID, err)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

// extractInstancesArray migrates raw to the current schema and returns its
// instances array, decoding the envelope EXACTLY ONCE (#3726).
//
// The decode is not cheap and it used to happen twice per read. Migration
// validates the bytes it is about to hand back — for this store that means
// decoding the envelope and normalizing the array — and this function then threw
// that away and decoded the same bytes again for the array it wanted.
// `json.RawMessage` copies what it captures, so each pass copied the whole
// instances array (1.36 MB on this repo's largest file) and normalization
// unmarshalled it into a []json.RawMessage and marshalled it straight back.
//
// So take the validator's work instead of repeating it: swap in a Validate that
// keeps the array it decoded. The plan is a value, so this affects no other
// caller, and validation still runs INSIDE MigrateSchemaBytes — which is what
// keeps every error identically worded and identically classified. The store's
// default validator is the same function with the array discarded, so the two
// cannot drift.
func extractInstancesArray(raw []byte, path string) (json.RawMessage, error) {
	var instances json.RawMessage
	validated := false
	plan := NewInstancesSchemaMigrationPlan(path)
	plan.Validate = func(migrated []byte) error {
		validated = true
		var err error
		instances, err = decodeInstancesEnvelope(migrated)
		return err
	}
	if _, _, err := MigrateSchemaBytes(raw, plan); err != nil {
		return nil, err
	}
	// MigrateSchemaBytes calls Validate on every path that returns nil, so this
	// cannot fire today. It is here because the alternative failure mode is
	// silent: a future path that skipped validation would hand callers a nil
	// array and no error, which reads as "this repo has no sessions" — the
	// clobbering bug #766 exists to prevent.
	if !validated {
		return nil, fmt.Errorf("%w: instances envelope was migrated without being decoded", errInstancesSchemaContent)
	}
	return instances, nil
}

// loadRepoInstancesForAll reads one repo's instances.json for the all-repo
// loaders. missing reports that the file did not exist, which the returned "[]" alone
// cannot say: every all-repo reader treats a missing file as an empty repo, but
// the daemon must not count one as a successful re-read of a repo it skipped
// (#4783).
func loadRepoInstancesForAll(repoID string) (raw json.RawMessage, missing bool, err error) {
	path, err := repoInstancesPath(repoID)
	if err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return json.RawMessage("[]"), true, nil
		}
		return nil, false, fmt.Errorf("failed to read repo instances: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return json.RawMessage("[]"), false, nil
	}
	instances, err := extractInstancesArray(data, path)
	if err == nil {
		return instances, false, nil
	}
	var newer *UnsupportedSchemaVersionError
	if errors.As(err, &newer) {
		return nil, false, err
	}
	// All-repo callers historically decoded each repo's raw bytes themselves
	// so they could aggregate and name corrupted repos (#730). Preserve that
	// behavior even though single-repo reads now unwrap envelopes here.
	return json.RawMessage(data), false, nil
}

// marshalInstancesEnvelope writes the current envelope around data, a JSON
// array of rows. A valid array takes the one-pass path (#8861); anything else
// takes the decode-and-remarshal path, which also reports the error.
func marshalInstancesEnvelope(data json.RawMessage) ([]byte, error) {
	if out, ok := instancesEnvelopeFromValidArray(data); ok {
		return out, nil
	}
	return marshalInstancesEnvelopeDecoded(data)
}

// instancesEnvelopeFromValidArray is marshalInstancesEnvelopeDecoded's output,
// byte for byte, without its passes over the whole file: normalizeJSONRawArray
// unmarshals and re-marshals every row, and MarshalIndent compacts and
// validates each one again before indenting it. On a 10 MB file those passes
// were most of the final save (#8861). Here the array is validated once, split,
// and each row indented once.
//
// It declines (ok false) what it cannot reproduce exactly: input that is not a
// valid array, and input holding a character encoding/json escapes when it
// re-marshals a json.RawMessage (<, >, &, U+2028, U+2029), which json.Indent
// copies as is. Rows json.Marshal wrote never hold those raw.
func instancesEnvelopeFromValidArray(data json.RawMessage) ([]byte, bool) {
	// Three scans rather than one ContainsAny: a non-ASCII set drops
	// ContainsAny to decoding every rune of a 10 MB file.
	if bytes.ContainsAny(data, "<>&") || bytes.Contains(data, []byte("\u2028")) ||
		bytes.Contains(data, []byte("\u2029")) || !json.Valid(data) {
		return nil, false
	}
	rows, ok := splitValidJSONArray(data)
	if !ok {
		return nil, false
	}
	for i, row := range rows {
		var indented bytes.Buffer
		if err := json.Indent(&indented, row, "    ", "  "); err != nil {
			return nil, false
		}
		rows[i] = indented.Bytes()
	}
	out, _ := instancesEnvelopeFromRows(rows)
	return out, true
}

// marshalInstancesEnvelopeDecoded is the general path: normalize the array
// through a full decode, then MarshalIndent the envelope.
func marshalInstancesEnvelopeDecoded(data json.RawMessage) ([]byte, error) {
	instances, err := normalizeJSONRawArray(data, "instances")
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(instancesEnvelope{
		SchemaVersion: InstancesSchemaVersion,
		Instances:     instances,
	}, "", "  ")
}

func migrateLegacyInstancesArray(raw []byte) ([]byte, error) {
	return marshalInstancesEnvelope(raw)
}

// decodeInstancesEnvelope decodes one instances.json envelope, checks it, and
// returns its normalized instances array. It is the single decode both readers
// share: validateInstancesEnvelope is this with the array dropped, and
// extractInstancesArray is this with the array kept (#3726).
func decodeInstancesEnvelope(raw []byte) (json.RawMessage, error) {
	var envelope instancesEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("%w: failed to parse instances envelope: %v", errInstancesSchemaContent, err)
	}
	if envelope.SchemaVersion != InstancesSchemaVersion {
		return nil, fmt.Errorf("schema_version = %d, want %d", envelope.SchemaVersion, InstancesSchemaVersion)
	}
	return normalizeJSONRawArray(envelope.Instances, "instances")
}

func validateInstancesEnvelope(raw []byte) error {
	_, err := decodeInstancesEnvelope(raw)
	return err
}

// instancesArrayInCurrentEnvelope returns the instances member of raw verbatim
// — no decode and no re-marshal — for bytes ProveJSONSchemaVersion has already
// proved are a well-formed current-version document (#5169). json.Valid ran
// inside the probe, so every member value this pulls out is a complete JSON
// value and every '['-led one is a complete array: those bytes are already the
// normalized array in the only sense normalizeJSONRawArray's callers use it,
// since the array goes straight to an unmarshal that whitespace cannot change.
//
// Only a plainly array-shaped member takes the fast return. Everything else —
// an absent member, one found under a case-variant key, null, or a non-array
// value — defers to the same decodeInstancesEnvelope the slow path ran, so the
// verdict and the error text cannot drift: the decoder's case-insensitive
// field match and its nil-RawMessage handling of an explicit null reproduce
// exactly what the migration-validated read produced.
func instancesArrayInCurrentEnvelope(raw []byte) (json.RawMessage, error) {
	if member, found := lastTopLevelJSONMember(raw, "instances"); found {
		if trimmed := bytes.TrimSpace(member); len(trimmed) > 0 && trimmed[0] == '[' {
			return member, nil
		}
	}
	return decodeInstancesEnvelope(raw)
}

func detectInstancesSchemaVersion(raw []byte) (int, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return LegacySchemaVersion, nil
	}
	version, err := DetectJSONSchemaVersion(raw)
	if err != nil {
		return LegacySchemaVersion, fmt.Errorf("%w: %v", errInstancesSchemaContent, err)
	}
	return version, nil
}

func normalizeJSONRawArray(raw json.RawMessage, field string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w: %s must be a JSON array", errInstancesSchemaContent, field)
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage("[]"), nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("%w: %s must be a JSON array: %v", errInstancesSchemaContent, field, err)
	}
	if items == nil {
		return json.RawMessage("[]"), nil
	}
	out, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal %s array: %w", field, err)
	}
	return json.RawMessage(out), nil
}
