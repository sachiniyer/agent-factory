package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRegisterProjectMovedDuplicateRoot pins the order-independence of
// RegisterProject's path-collision refusal when a registered checkout is moved
// onto the last-known root of a DIFFERENT registered project.
//
// Before the fix the identity-matching branch returned the moment it found the
// moved checkout's record, so the path-collision refusal for the stale record
// (whose root the moved checkout now occupies) was reached only when that
// record happened to sort first — and loadProjectRecordsDetailed sorts by
// opaque random project ID, so whether the collision was caught was a coin
// flip. The success arm silently rewrote the moved record's root and left two
// records claiming it.
//
// Both subtests force the registry's ID-sorted order by rewriting each
// record's durable project ID (prj_0000… sorts first, prj_ffff… sorts last),
// exercising each record's chance to appear first in the scan; the fix must
// refuse in BOTH with the designed "path … is already the last-known root of
// project …" error and leave no two records sharing a root.
func TestRegisterProjectMovedDuplicateRoot(t *testing.T) {
	const firstID = "prj_00000000000000000000000000000000"
	const lastID = "prj_ffffffffffffffffffffffffffffffff"
	for _, tc := range []struct {
		name       string
		movedFirst bool
	}{
		{name: "movedCheckoutRecordIteratedFirst", movedFirst: true},
		{name: "recordedRootRecordIteratedFirst", movedFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))
			registryDir, err := projectRegistryDir()
			require.NoError(t, err)

			// Two registered checkouts, each with its own checkout marker.
			checkoutA := initProjectRegistryRepo(t, filepath.Join(base, "checkout-a"))
			checkoutB := initProjectRegistryRepo(t, filepath.Join(base, "checkout-b"))
			projectA, err := RegisterProject(checkoutA)
			require.NoError(t, err)
			projectB, err := RegisterProject(checkoutB)
			require.NoError(t, err)
			require.NotEqual(t, projectA.CheckoutID, projectB.CheckoutID,
				"the two checkouts must carry distinct markers so only one is the moving checkout")

			// Force the registry's ID-sorted iteration order. Project IDs are
			// otherwise opaque random hex, so this is the only lever for pinning
			// which record the identity loop sees first — the exact axis the bug
			// decided the outcome on.
			movedID, staleID := firstID, lastID
			if !tc.movedFirst {
				movedID, staleID = lastID, firstID
			}
			setProjectRecordID(t, registryDir, projectA.ID, movedID)
			setProjectRecordID(t, registryDir, projectB.ID, staleID)

			// B's checkout is abandoned; A's checkout — carrying its marker
			// chk_A — is physically moved onto B's recorded root. Registering
			// A at its new location must NOT succeed by rediscovering A's
			// record while B's record still claims that path.
			require.NoError(t, os.RemoveAll(checkoutB))
			require.NoError(t, os.Rename(checkoutA, checkoutB),
				"move the registered checkout A onto project B's last-known root")

			_, err = RegisterProject(checkoutB)
			require.Error(t, err,
				"registering a moved checkout onto another project's last-known root must always refuse")
			require.Contains(t, err.Error(), "is already the last-known root of project")
			require.Contains(t, err.Error(), staleID,
				"the refusal must name the stale record whose root was claimed")
			require.Contains(t, err.Error(), projectA.CheckoutID,
				"the refusal must name the moving checkout's marker")
			require.Contains(t, err.Error(), projectB.CheckoutID,
				"the refusal must name the stale record's marker the path is recorded under")

			// No corruption: a refused registration must not have rewritten any
			// record, and exactly one record may claim the moved path. Before
			// the fix, the success arm rewrote A's root to checkoutB while B's
			// record still held it — two records at one path.
			projects, err := ListProjects()
			require.NoError(t, err)
			require.Len(t, projects, 2, "both records must remain; nothing was added or merged")
			rootCounts := map[string]int{}
			byID := map[string]Project{}
			for _, p := range projects {
				rootCounts[p.Root]++
				byID[p.ID] = p
			}
			assert.Equal(t, 1, rootCounts[checkoutB],
				"exactly one record may claim the moved path; two would mean the moved record was rewritten to it")
			moved, ok := byID[movedID]
			require.True(t, ok)
			stale, ok := byID[staleID]
			require.True(t, ok)
			assert.Equal(t, checkoutA, moved.Root,
				"the moved project's recorded root is unchanged by the refusal (no silent rewrite to the colliding path)")
			assert.Equal(t, checkoutB, stale.Root,
				"the stale project's recorded root is unchanged by the refusal")
			assert.False(t, moved.PathExists,
				"the moved project's original path is gone after the move")
			assert.True(t, stale.PathExists,
				"the stale project's recorded path is now physically occupied by the moved checkout")
		})
	}
}

// setProjectRecordID rewrites a durable project record's ID in place, renaming
// both its JSON id field and its directory, so a test can force the registry's
// opaque (random) project IDs into a known ID-sorted iteration order. The IDs
// prj_0000…/prj_ffff… are the lowest/highest valid 32-hex IDs, pinning a record
// to sort first or last respectively.
func setProjectRecordID(t *testing.T, registryDir, oldID, newID string) {
	t.Helper()
	oldRecordDir := filepath.Join(registryDir, oldID)
	data, err := os.ReadFile(filepath.Join(oldRecordDir, projectMetadataFileName))
	require.NoError(t, err)
	var record projectRecord
	require.NoError(t, json.Unmarshal(data, &record))
	require.Equal(t, oldID, record.ID, "sanity: the record's stored id must match its directory")
	record.ID = newID
	newData, err := json.MarshalIndent(record, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(oldRecordDir, projectMetadataFileName), append(newData, '\n'), 0o644))
	require.NoError(t, os.Rename(oldRecordDir, filepath.Join(registryDir, newID)))
}
