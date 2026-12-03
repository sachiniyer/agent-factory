#!/usr/bin/env bash
# Real-TUI regression for the kill-confirm race (#4926's kill analogue): a
# background snapshot poll settles a row to LiveArchived WHILE the kill
# confirmation overlay is open (the row was LIVE at press time, so the press-time
# dialog ran the W8.2 measurement but never carried the W8.5 "archived without
# pushing" framing), then the user confirms. Pre-fix the kill confirm only
# re-checked row EXISTENCE at the boundary — never the row's state — so it
# emitted startKillMsg from stale press-time consent and the daemon (which
# supports killing an archived row) reaped the preserved workspace with no
# warning. Post-fix the confirm re-checks state at the boundary (mirroring the
# sibling archive/restore verbs) and refuses when the row has settled to
# Archived mid-dialog: no startKillMsg, no optimistic OpKilling, the row stays
# Archived — the user re-presses against the row's current state, which now
# surfaces the W8.5 warning.
#
#   scripts/testbox.sh scenario scripts/tui-kill-confirm-archived-race-scenario.sh
#
# The race leg is driven for real: a SECOND archiving surface
# (`af sessions archive`) completes the archive out-of-band while the TUI kill
# confirm dialog is open, then the TUI's 750 ms snapshot poll settles the same
# row to LiveArchived (the leg the unit test
# TestHandleKill_ConfirmArchivedMidDialogSuppressesStartKill drives through
# Update(snapshotFetchedMsg)). Then the user confirms on the now-stale row.
set -euo pipefail

# shellcheck source=/dev/null
source /src/scripts/tui-driver.sh

export AF_DRIVER_COLS=120 AF_DRIVER_ROWS=30
export AF_DRIVER_REPO="$HOME/sandbox/mock-repo"

af_reset_sandbox
# A fast mock agent so the scenario never depends on a real Claude binary.
af_set_config 'default_program = "claude"
[program_overrides]
claude = "bash"'

af_boot
af_new_instance worker

bin="$(_af_resolve_bin)"

# 1. Open the kill confirmation on the live row. The dialog opens at once with
#    a pending note while the loss checks run; wait for the completed dialog,
#    THEN wait for the pending note to clear — the confirm key is withheld until
#    killLossCheckedMsg lands, so matching 'Delete session' alone can return
#    while 'Checking for unsaved work…' still renders and the later `y` would
#    be rejected without exercising the confirm-boundary guard.
af_select worker
af_send D
af_wait_for 'Delete session' "$AF_DRIVER_TIMEOUT" 'kill confirmation opened on the live row'
af_wait_gone 'Checking for unsaved work' "$AF_DRIVER_TIMEOUT" 'kill dialog loss check completed (confirm key enabled)'

# 2. Inject the race: a SECOND archiving surface completes the archive of the
#    SAME session out-of-band while this TUI's kill confirm dialog is still
#    open. The daemon archives the session directly; this TUI's next snapshot
#    poll observes LiveArchived and reconciles the row into the Archived
#    folder. Run from the session's repo cwd: `af sessions` resolves the repo
#    scope from cwd, and from /src the worker session is out of scope ([]).
cd "$AF_DRIVER_REPO"
"$bin" sessions archive worker >/tmp/kill-race-out-of-band-archive.log 2>&1 || {
    _af_fail "race: out-of-band 'af sessions archive worker' failed; see /tmp/kill-race-out-of-band-archive.log"
    cat /tmp/kill-race-out-of-band-archive.log >&2
    exit 1
}

# 3. Wait for the TUI's snapshot poll to reconcile the same row into the
#    Archived folder — the real Update(snapshotFetchedMsg) leg. 'Archived (1)'
#    is the rail marker for one archived session.
af_wait_for 'Archived \(1\)' "$AF_DRIVER_TIMEOUT" 'snapshot poll settled the row to Archived'

# 4. The reconcile must NOT have dismissed the confirm overlay (the snapshot
#    handler never touches m.state/confirmationOverlay) — so the user can still
#    confirm on the now-stale row. This is the leg that makes the race
#    non-vacuous and that the fix must handle.
af_assert_screen 'Delete session' 'kill confirm overlay survived the snapshot reconcile'

# 5. Confirm on the now-LiveArchived row. The row was LIVE at press time and has
#    since been archived mid-dialog, so the fix's confirm-boundary guard
#    (inst.IsArchived() && !wasArchivedAtPress) refuses: no startKillMsg is
#    emitted, no optimistic OpKilling is raised, and no KillSession RPC reaches
#    the daemon — the row stays Archived.
af_send y

# 6. Settle: give the event loop a moment to process the confirm. The kill
#    teardown must NOT have started — refute the Deleting/Tearing-down status
#    text a real kill would have raised, and refute that the row was removed
#    (the daemon deletes the record on a real kill). Allow a short window for
#    a (would-be) teardown to render, then refute it.
sleep 1
af_refute_screen 'Tearing down' 'no kill teardown started on the suppressed confirm'
af_refute_screen 'Deleting' 'no Deleting status from a suppressed kill'
af_assert_screen 'Archived \(1\)' 'row remains Archived after the suppressed kill confirm (no KillSession reaped it)'
# The refused confirm must have CLOSED the dialog (the overlay's OnConfirm
# resets state to stateDefault and surfaces a notice); refute that 'Delete
# session' is still showing so step 7's re-press genuinely re-opens the
# confirmation rather than matching the same still-open dialog.
af_refute_screen 'Delete session' 'kill confirm overlay closed after the suppressed confirm'

# 7. A fresh kill press against the now-archived row re-derives the dialog from
#    the row's current state. The fix's second leg (app/sync_update.go mirrors
#    ArchivedWorkspace from the snapshot) keeps the W8.5 record reachable for a
#    remote-workspace archive; for this local-session scenario the re-press
#    still opens the (archived-row) kill confirmation, confirming the refusal
#    loop sends the user to a re-derived dialog rather than a hard block.
af_send D
af_wait_for 'Delete session' "$AF_DRIVER_TIMEOUT" 'a fresh kill press re-opens the confirmation against the now-archived row'

af_assert_no_orphan_clients
af_quit
echo 'PASS: kill-confirm race — a LiveArchived settle mid-dialog suppresses the stale kill RPC and keeps the row Archived'
