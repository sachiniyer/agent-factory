package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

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

// TestRegisterProjectGlobalScanBoundedProbe pins the three outcomes the global
// collision scan's bounded filesystem probe must produce (Codex's P1 and the
// hold on this PR): a probe that times out or errors on a record's root is
// indeterminate and registration REFUSES; an answered collision refuses; an
// answered non-collision admits.
//
// The global first pass runs BEFORE the identity loop and stats every record's
// root. Before bounding, an unbounded os.Stat on a stalled NFS/FUSE mount on
// any UNRELATED record hung the whole registration — even an idempotent
// re-registration of an otherwise healthy checkout — and a stat failure
// collapsed to "not the same path", silently readmitting the duplicate-root
// state this PR exists to prevent. sameProjectPathBounded runs the stat inside
// fsprobe.Stat's bounded flight and refuses (naming the record and its root)
// when the probe does not answer.
func TestRegisterProjectGlobalScanBoundedProbe(t *testing.T) {
	t.Run("answeredNonCollisionAdmits", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))

		// Two distinct checkouts at distinct paths, each with its own marker.
		checkoutA := initProjectRegistryRepo(t, filepath.Join(base, "checkout-a"))
		checkoutB := initProjectRegistryRepo(t, filepath.Join(base, "checkout-b"))
		projectA, err := RegisterProject(checkoutA)
		require.NoError(t, err)
		projectB, err := RegisterProject(checkoutB)
		require.NoError(t, err, "a distinct checkout at a distinct path admits; no collision")
		require.NotEqual(t, projectA.ID, projectB.ID)
		require.NotEqual(t, projectA.CheckoutID, projectB.CheckoutID)
	})

	t.Run("answeredCollisionRefuses", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))

		checkoutA := initProjectRegistryRepo(t, filepath.Join(base, "checkout-a"))
		checkoutB := initProjectRegistryRepo(t, filepath.Join(base, "checkout-b"))
		projectA, err := RegisterProject(checkoutA)
		require.NoError(t, err)
		projectB, err := RegisterProject(checkoutB)
		require.NoError(t, err)
		require.NotEqual(t, projectA.CheckoutID, projectB.CheckoutID)

		// B's checkout is abandoned; A's checkout — carrying chk_A — is moved
		// onto B's recorded root. Registering A at its new location must
		// refuse because B's record still claims that path under a different
		// identity. Every probe answers (no wedge), so this is the
		// behaves-exactly-as-the-first-head case.
		require.NoError(t, os.RemoveAll(checkoutB))
		require.NoError(t, os.Rename(checkoutA, checkoutB),
			"move the registered checkout A onto project B's last-known root")

		_, err = RegisterProject(checkoutB)
		require.Error(t, err, "registering a moved checkout onto another project's last-known root must refuse")
		require.Contains(t, err.Error(), "is already the last-known root of project")
		require.Contains(t, err.Error(), projectB.ID,
			"the refusal must name the stale record whose root was claimed")
	})

	t.Run("timedOutProbeRefuses", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))

		checkoutA := initProjectRegistryRepo(t, filepath.Join(base, "checkout-a"))
		checkoutB := initProjectRegistryRepo(t, filepath.Join(base, "checkout-b"))
		projectA, err := RegisterProject(checkoutA)
		require.NoError(t, err)
		projectB, err := RegisterProject(checkoutB)
		require.NoError(t, err)
		require.NotEqual(t, projectA.CheckoutID, projectB.CheckoutID,
			"the two checkouts must carry distinct markers so only A's record matches the re-registration")

		// Wedge fsprobe.Stat for B's recorded root only: a stalled mount that
		// never answers. A's checkout stays healthy and responsive.
		entered := wedgeStatForTest(t, checkoutB)

		// Idempotently re-register A. The global scan stats B's root (an
		// unrelated record, different identity) through the bounded probe; the
		// wedged stat must REFUSE rather than hang or read as "not the same
		// path". A's own record matches by identity and is skipped before any
		// probe, so only B's wedged root is stat'd.
		start := time.Now()
		_, err = RegisterProject(checkoutA)
		elapsed := time.Since(start)
		require.Error(t, err, "a wedged record root must refuse registration rather than hang")
		require.Less(t, elapsed, 2*time.Second,
			"a wedged stat must not hang the registration the global scan runs before the identity loop")
		require.Contains(t, err.Error(), "could not be probed",
			"the refusal must state that the probe did not answer")
		require.Contains(t, err.Error(), projectB.ID,
			"the refusal must name the record whose root could not be probed")
		require.Contains(t, err.Error(), checkoutB,
			"the refusal must name the record's root")
		require.Greater(t, entered(), 0,
			"the scan must route the record-root stat through fsprobe.Stat; a direct os.Stat regression would read the responsive root and never touch the seam")
	})

	// markerlessTimedOutProbeRefusesWithoutMintingMarker pins the two follow-on
	// properties of the bounded global scan (Codex P2s on the second head):
	//
	//  1. The refusal-capable probe runs BEFORE the checkout marker is minted,
	//     so a markerless checkout whose registration refuses on a wedged
	//     unrelated root leaves NO stray marker behind. Before the restructure
	//     ensureCheckoutID wrote the marker first, the bounded scan then
	//     refused, and no project record owned the resulting marker —
	//     ResetProjectRegistry discovers markers only through loaded records,
	//     so the failed add permanently mutated the checkout.
	//  2. The refusal preserves the bounded probe's error chain: the
	//     fsprobe.Stat deadline (context.DeadlineExceeded, paired with
	//     fsprobe.ErrProbeTimedOut) is wrapped with %w rather than discarded,
	//     so the HTTP layer's deadline_exceeded classifier still sees it.
	t.Run("markerlessTimedOutProbeRefusesWithoutMintingMarker", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("AGENT_FACTORY_HOME", filepath.Join(base, "af-home"))

		// A registered project whose root later goes unreadable, and a fresh
		// markerless checkout at a distinct path that has never been registered
		// (so it carries no checkout marker yet).
		wedgedRoot := initProjectRegistryRepo(t, filepath.Join(base, "checkout-wedged"))
		freshCheckout := initProjectRegistryRepo(t, filepath.Join(base, "checkout-fresh"))
		projectW, err := RegisterProject(wedgedRoot)
		require.NoError(t, err)
		freshMarker := projectCheckoutMarkerPath(t, freshCheckout)
		_, statErr := os.Stat(freshMarker)
		require.True(t, errors.Is(statErr, os.ErrNotExist),
			"premise: the fresh checkout has no marker before registration is attempted")

		// Wedge fsprobe.Stat for the registered root only: a stalled mount that
		// never answers. The fresh checkout stays healthy and responsive.
		entered := wedgeStatForTest(t, wedgedRoot)

		start := time.Now()
		_, err = RegisterProject(freshCheckout)
		elapsed := time.Since(start)
		require.Error(t, err, "a wedged unrelated record root must refuse a markerless registration rather than hang")
		require.Less(t, elapsed, 2*time.Second,
			"a wedged stat must not hang the markerless registration the global scan runs before the marker is minted")
		require.Contains(t, err.Error(), "could not be probed",
			"the refusal must state that the probe did not answer")
		require.Contains(t, err.Error(), projectW.ID,
			"the refusal must name the record whose root could not be probed")
		require.Contains(t, err.Error(), wedgedRoot,
			"the refusal must name the record's root")
		require.Greater(t, entered(), 0,
			"the scan must route the record-root stat through fsprobe.Stat; a direct os.Stat regression would read the responsive root and never touch the seam")

		// Property 1: no stray marker. The refusal ran before ensureCheckoutID,
		// so the fresh checkout's marker file was never written.
		_, statErr = os.Stat(freshMarker)
		require.True(t, errors.Is(statErr, os.ErrNotExist),
			"a refused markerless registration must not mint a checkout marker no record owns")

		// Property 2: the bounded probe's deadline is preserved through %w, so
		// writeHTTPError's deadline_exceeded classifier (errors.Is(err,
		// context.DeadlineExceeded)) still matches on the wire.
		require.ErrorIs(t, err, context.DeadlineExceeded,
			"the refusal must preserve the fsprobe deadline so remote clients see deadline_exceeded rather than a generic failure")
	})
}
