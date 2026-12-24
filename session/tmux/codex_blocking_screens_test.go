package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The codex_0_174_0_* fixtures under testdata/ are real captures of
// codex-cli 0.174.0 taken with af's own capture flags (-p -e -J) on a private
// tmux server: a throwaway HOME and CODEX_HOME holding a placeholder API-key
// auth.json, a fresh linked worktree of a repository with one project hook
// in .codex/hooks.json, and — for the approval overlay — a local mock of the
// Responses API that asks to run one command. Paths are scrubbed to
// /home/dev/af-trees/codex-0174/fixture-repo at equal width, so every row
// still wraps where codex wrapped it. Cursor state as tmux reported it:
// hidden (cursor_flag 0) on the trust, hooks and approval screens at every
// width, shown (1) on the composer (#8341).
//
// A launch whose CODEX_HOME already held the scope seed's exact table
// ([projects."<worktree>"] trust_level = "trusted") opened on the hooks
// review, byte-identical to codex_0_174_0_hooks_review.ansi: the seed skips
// the folder-trust screen and nothing else.

func codexFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return string(b)
}

// codexFixturePlain is a fixture as the readers see it, escapes removed and
// trailing blank rows dropped: the base paint frames are cut from.
func codexFixturePlain(t *testing.T, name string) string {
	t.Helper()
	return strings.TrimRight(normalizeCodexUpdatePane(codexFixture(t, name)), " \n")
}

// codexPaintFrames is every capture of plain cut after the end of anchor's
// last occurrence: the screen painted top-down up to each byte, the last one
// whole.
func codexPaintFrames(t *testing.T, plain, anchor string) []string {
	t.Helper()
	start := strings.LastIndex(plain, anchor)
	require.GreaterOrEqual(t, start, 0, "fixture must show %q", anchor)
	var frames []string
	for end := start + len(anchor); end <= len(plain); end++ {
		frames = append(frames, plain[:end])
	}
	return frames
}

// Each recorded screen reads as itself and as nothing else.
func TestCodexRecordedScreensReadAsThemselves(t *testing.T) {
	for _, tc := range []struct {
		fixture                string
		trust, hooks, approval bool
	}{
		{"codex_0_174_0_folder_trust_worktree.ansi", true, false, false},
		{"codex_0_174_0_folder_trust_worktree_40_columns.ansi", true, false, false},
		{"codex_0_174_0_folder_trust_worktree_30_columns.ansi", true, false, false},
		{"codex_0_174_0_hooks_review.ansi", false, true, false},
		{"codex_0_174_0_hooks_review_30_columns.ansi", false, true, false},
		{"codex_0_174_0_exec_approval.ansi", false, false, true},
		{"codex_0_174_0_exec_approval_34_columns.ansi", false, false, true},
		{"codex_0_174_0_composer.ansi", false, false, false},
	} {
		content := codexFixture(t, tc.fixture)
		require.Equal(t, tc.trust, CodexTrustPromptPresent(content), "%s: complete folder-trust modal", tc.fixture)
		require.Equal(t, tc.hooks, codexHooksReviewOf(content), "%s: hooks review", tc.fixture)
		require.Equal(t, tc.approval, codexApprovalOverlayOf(content), "%s: approval overlay", tc.fixture)
	}
}

// rust-v0.174.0's startup modal paints "enter continue · esc back · ^c quit"
// whenever the pane fits it, and drops the " · ^c quit" tail when it does not
// — at 30 columns here. On master neither the 100- nor the 40-column frame
// matched any footer, so the modal read as no dialog and its "›" row as the
// composer (#8341).
func TestCodex0174TrustFootersAreTheModals(t *testing.T) {
	wide := codexFixturePlain(t, "codex_0_174_0_folder_trust_worktree.ansi")
	require.Contains(t, wide, "enter continue · esc back · ^c quit")
	narrow := codexFixturePlain(t, "codex_0_174_0_folder_trust_worktree_30_columns.ansi")
	require.True(t, strings.HasSuffix(narrow, "enter continue · esc back"), "the narrow pane drops the quit hint")
	wording := codexDirectoryTrustCompleteModal(codexFixture(t, "codex_0_174_0_folder_trust_worktree_40_columns.ansi"))
	require.NotNil(t, wording)
	require.Equal(t, codexDirectoryTrustNewAffirmative, wording.affirmative, "af's Enter names Trust and continue")

	// The sandbox hint's form of the same footer.
	sandbox := strings.Replace(wide, "enter continue · esc back · ^c quit", "enter continue and create sandbox · esc back · ^c quit", 1)
	require.True(t, CodexTrustPromptPresent(sandbox))
}

// Every frame of the hooks review as codex paints it, from its header on, at
// both recorded widths, reads as the screen: a capture mid-paint is never
// mistaken for a pane af may type into.
func TestCodexHooksReviewHoldsWhilePainting(t *testing.T) {
	for _, fixture := range []string{"codex_0_174_0_hooks_review.ansi", "codex_0_174_0_hooks_review_30_columns.ansi"} {
		for idx, frame := range codexPaintFrames(t, codexFixturePlain(t, fixture), "Hooks need review") {
			require.True(t, codexHooksReviewOf(frame), "%s frame %d:\n%s", fixture, idx, frame)
		}
	}
}

// Upstream's own snapshots of the same screen (codex-rs/tui/src/snapshots/
// codex_tui__startup_hooks_review__tests__*.snap at rust-v0.174.0): two
// hooks at 40 columns, a failed "Trust all" write's error paragraph at 62,
// and the rows while that write runs — unnumbered, with no footer.
const (
	codexHooksReviewSnapshot40 = `
  Hooks need review
  2 hooks are new or changed.
  Hooks can run outside the sandbox
  after you trust them.


› 1. Review hooks
  2. Trust all and continue
  3. Continue without trusting (hooks
     won't run)

  enter confirm · esc skip`
	codexHooksReviewSnapshotError = `
  Hooks need review
  2 hooks are new or changed.
  Hooks can run outside the sandbox after you trust them.
  Failed to trust hooks: config/batchWrite failed in TUI:
  Invalid configuration: features.fast_mode=true is not
  supported; allowed set [fast_mode=false]


› 1. Review hooks
  2. Trust all and continue
  3. Continue without trusting (hooks won't run)

  enter confirm · esc skip`
	codexHooksReviewSnapshotTrusting = `
  Hooks need review
  2 hooks are new or changed.
  Hooks can run outside the sandbox
  after you trust them.
  Trusting hooks...


›    Review hooks
     Trust all and continue
     Continue without trusting (hooks
     won't run)`
)

func TestCodexHooksReviewReadsUpstreamSnapshots(t *testing.T) {
	for name, screen := range map[string]string{
		"40 columns":   codexHooksReviewSnapshot40,
		"trust error":  codexHooksReviewSnapshotError,
		"trusting all": codexHooksReviewSnapshotTrusting,
	} {
		require.True(t, codexHooksReviewOf(screen), name)
		for idx, frame := range codexPaintFrames(t, screen, "Hooks need review") {
			require.True(t, codexHooksReviewOf(frame), "%s frame %d:\n%s", name, idx, frame)
		}
	}
}

// The same words that are not the live screen: quoted with output after its
// footer, a row the screen never paints, or prose that only names it.
func TestCodexHooksReviewIsNotItsWordsElsewhere(t *testing.T) {
	plain := codexFixturePlain(t, "codex_0_174_0_hooks_review.ansi")
	composer := codexFixturePlain(t, "codex_0_174_0_composer.ansi")
	for name, screen := range map[string]string{
		"quoted above the composer": plain + "\n\n" + composer,
		"a row it never paints":     strings.Replace(plain, "2. Trust all and continue", "2. Delete everything", 1),
		"prose naming it":           "codex said: Hooks need review before it continues.\n› ",
		"header mid-line":           "  see Hooks need review\n  1 hook is new or changed.",
		"no count line":             "Hooks need review\n› 1. Review hooks",
		"footer then more":          codexHooksReviewSnapshot40 + "\nwhat next?",
	} {
		require.False(t, codexHooksReviewOf(screen), name)
	}
}

// Every frame of the approval overlay from its selected row's "›" on, at
// both recorded widths — the footer wrapped at 34 columns — reads as the
// overlay. (The user's own turn above it starts with "›" too; it is the
// last such row that is the overlay's.)
func TestCodexApprovalOverlayHoldsWhilePainting(t *testing.T) {
	for _, fixture := range []string{"codex_0_174_0_exec_approval.ansi", "codex_0_174_0_exec_approval_34_columns.ansi"} {
		plain := codexFixturePlain(t, fixture)
		require.Contains(t, plain, "Press enter to confirm or esc to")
		for idx, frame := range codexPaintFrames(t, plain, "\n›") {
			require.True(t, codexApprovalOverlayOf(frame), "%s frame %d:\n%s", fixture, idx, frame)
		}
	}
}

// The overlay's other forms, verbatim from upstream snapshots at
// rust-v0.174.0 (codex_tui__chatwidget__tests__approval_modal_patch and
// codex_tui__bottom_pane__approval_overlay__tests__approval_overlay_
// {permissions,cross_thread}_prompt): an edit, a permission grant, and a
// request from another thread with its "open thread" footer tail.
const (
	codexApprovalSnapshotPatch = `

  Would you like to make the following edits?

  Description: The model wants to apply changes
  Destination: /tmp/project/README.md


› 1. Yes, proceed (y)                                                           
  2. Yes, and don't ask again for these files (a)
  3. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel`
	codexApprovalSnapshotPermissions = `
  Would you like to grant these permissions?

  Reason: need workspace access

  Permission rule: network; read ` + "`/tmp/readme.txt`; write `/tmp/out.txt`" + `


› 1. Yes, grant these permissions for this turn (y)
  2. Yes, grant for this turn with strict auto review (r)
  3. Yes, grant these permissions for this session (a)
  4. No, continue without permissions (d)

  Press enter to confirm or esc to cancel`
	codexApprovalSnapshotThread = `
  Would you like to run the following command?

  Thread: Robie [explorer]

  $ echo hi


› 1. Yes, proceed (y)
  2. No, and tell Codex what to do differently (esc)

  Press enter to confirm or esc to cancel or o to open thread`
)

func TestCodexApprovalOverlayReadsUpstreamSnapshots(t *testing.T) {
	for name, screen := range map[string]string{
		"patch":       codexApprovalSnapshotPatch,
		"permissions": codexApprovalSnapshotPermissions,
		"thread":      codexApprovalSnapshotThread,
	} {
		require.True(t, codexApprovalOverlayOf(screen), name)
		for idx, frame := range codexPaintFrames(t, screen, "\n›") {
			require.True(t, codexApprovalOverlayOf(frame), "%s frame %d:\n%s", name, idx, frame)
		}
	}
}

// The composer, the composer under an answered request, a numbered list in
// a turn and another picker are not the overlay; nor is a quoted overlay with
// output after its footer.
func TestCodexApprovalOverlayIsNotItsWordsElsewhere(t *testing.T) {
	composer := codexFixturePlain(t, "codex_0_174_0_composer.ansi")
	approval := codexFixturePlain(t, "codex_0_174_0_exec_approval.ansi")
	for name, screen := range map[string]string{
		"composer":                 composer,
		"composer under a request": approval + "\n\n✔ You approved codex to run touch af-fixture.txt\n\n" + composer,
		"numbered list in a turn":  "• Plan:\n  1. Read the code\n  2. Fix it\n\n› Ask Codex to do anything",
		"footer then more":         codexApprovalSnapshotPatch + "\n\n• Ran touch af-fixture.txt",
		"selected row, no anchor":  "› 1. Yes, proceed (y)\n  2. No",
		"another picker":           "  Select model\n\n› 1. gpt-5\n  2. gpt-5-mini\n\n  Press enter to confirm or esc to go back",
	} {
		require.False(t, codexApprovalOverlayOf(screen), name)
	}
}

// What af shows for a codex hold comes from the same closed set, and the
// advice fits the screen: a wider pane clears neither the hooks review nor
// an approval prompt, and a create whose budget ran out on the hooks review
// names the launch command's own opt-in.
func TestCodexHoldTextIsBuiltFromTheClosedSet(t *testing.T) {
	for kind, subject := range map[DialogHoldKind]string{
		DialogHoldCodexTrust:    "a Codex folder-trust screen it can't answer",
		DialogHoldCodexHooks:    "a Codex hooks review it won't answer on its own",
		DialogHoldCodexApproval: "a Codex approval prompt it won't answer on its own",
		DialogHoldCodexOther:    "a Codex screen it can't read",
	} {
		require.Equal(t, kind, KnownDialogHoldKind(kind))
		require.Equal(t, subject, DialogHoldSubject(kind, 0, 0))
	}
	require.Equal(t,
		"af is waiting on a Codex hooks review it won't answer on its own (pane 100×32). Answer it in the session's agent tab.",
		DialogHoldReason(DialogHoldCodexHooks, 100, 32))
	require.Equal(t,
		"af is waiting on a Codex folder-trust screen it can't answer (pane 30×30). Widen the pane, or answer it in the session's agent tab.",
		DialogHoldReason(DialogHoldCodexTrust, 30, 30))

	require.True(t, DialogHoldAwaitsUser(DialogHoldCodexHooks))
	require.True(t, DialogHoldAwaitsUser(DialogHoldCodexApproval))
	require.True(t, DialogHoldAwaitsUser(DialogHoldClaudeMenu))
	for kind := range dialogHoldSubjects {
		if kind != DialogHoldCodexHooks && kind != DialogHoldCodexApproval && kind != DialogHoldClaudeMenu {
			require.False(t, DialogHoldAwaitsUser(kind), kind)
			require.NotContains(t, DialogHoldCreateRemedy(kind, "/home/u/repo"), "that folder", kind)
			require.Empty(t, DialogHoldSendHint(kind), kind)
		}
	}
	require.Contains(t, DialogHoldCreateRemedy(DialogHoldCodexHooks, ""), "--dangerously-bypass-hook-trust")
	// #8801 review, P3: the advice names the repository, and says what clears
	// each kind of screen rather than one sentence for all of them.
	for kind, want := range map[DialogHoldKind]string{
		DialogHoldFolderUnreadable: "widen the pane or window if it cuts the dialog off; otherwise run claude once in /home/u/repo, trust it there, and retry",
		DialogHoldFolderPartial:    "widen the pane or window if it cuts the dialog off; otherwise run claude once in /home/u/repo, trust it there, and retry",
		DialogHoldMCPUnreadable:    "widen the pane or window if it cuts the dialog off, and retry",
		DialogHoldMCPPartial:       "widen the pane or window if it cuts the dialog off, and retry",
		DialogHoldCodexTrust:       "widen the pane or window if it cuts the dialog off, and retry",
		DialogHoldOther:            "start the agent once in /home/u/repo yourself, answer the screen there, and retry",
		DialogHoldFirstRun:         "start the agent once in /home/u/repo yourself, answer the screen there, and retry",
		DialogHoldBypass:           "start the agent once in /home/u/repo yourself, answer the screen there, and retry",
	} {
		require.Equal(t, want, DialogHoldCreateRemedy(kind, "/home/u/repo"), kind)
	}
	require.Equal(t, "start the agent once in the repository yourself, answer the screen there, and retry", DialogHoldCreateRemedy(DialogHoldOther, ""))
	require.Contains(t, DialogHoldSendHint(DialogHoldCodexHooks), "--dangerously-bypass-hook-trust")
	require.Empty(t, DialogHoldSendHint(DialogHoldCodexApproval), "af never points at an approval bypass for a prompt mid-run")
	require.False(t, dialogHoldRaisesNotice(DialogHoldCodexApproval))
	require.True(t, dialogHoldRaisesNotice(DialogHoldCodexHooks))
}

// codexDialogHoldKind names each recorded screen the way the gate held it.
func TestCodexDialogHoldKindNamesEachScreen(t *testing.T) {
	for fixture, kind := range map[string]DialogHoldKind{
		"codex_0_174_0_hooks_review.ansi":                     DialogHoldCodexHooks,
		"codex_0_174_0_hooks_review_30_columns.ansi":          DialogHoldCodexHooks,
		"codex_0_174_0_exec_approval.ansi":                    DialogHoldCodexApproval,
		"codex_0_174_0_exec_approval_34_columns.ansi":         DialogHoldCodexApproval,
		"codex_0_174_0_folder_trust_worktree.ansi":            DialogHoldCodexTrust,
		"codex_0_174_0_folder_trust_worktree_30_columns.ansi": DialogHoldCodexTrust,
		"codex_0_174_0_composer.ansi":                         DialogHoldCodexOther,
	} {
		require.Equal(t, kind, codexDialogHoldKind(codexFixture(t, fixture)), fixture)
	}
}
