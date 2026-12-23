#!/usr/bin/env bash
# tui-driver-selftest.sh — the acceptance proof for the #1161 TUI driver.
#
# Runs the exact scenario that failed in #1156 — and it is now a handful of
# self-synchronizing lines instead of a hand-rolled tmux harness:
#
#   boot → create TWO instances → select each (assert selection) →
#   open a pane → enter interactive → type into the pane → exit →
#   attach full-screen → detach → assert selection preserved →
#   assert no orphan attach clients.
#
# It is BOTH the acceptance proof and the bitrot guard. Run it in the
# container sandbox:
#
#   make tui-driver-selftest
#   # or directly against a running sandbox (name is unique per run, #1171):
#   docker exec "$AF_PLAYTEST_NAME" bash /src/scripts/tui-driver-selftest.sh
#
# Exit status: 0 = every step green; non-zero = the first failed step (with
# the offending screen dumped to stderr by the driver).

set -uo pipefail

# Resolve the driver next to this script (works from /src in the container).
SELF_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/tui-driver.sh
source "$SELF_DIR/tui-driver.sh"

PASS=0
FAIL=0

# step <description> <command...> — run a driver step, tally, and abort the
# whole run on the first failure (a broken premise makes later steps noise).
step() {
    local desc="$1"; shift
    printf '\n>>> %s\n' "$desc"
    if "$@"; then
        printf '    ✓ %s\n' "$desc"
        PASS=$((PASS + 1))
    else
        printf '    ✗ FAILED: %s\n' "$desc"
        FAIL=$((FAIL + 1))
        printf '\n=== SELF-TEST FAILED at: %s ===\n' "$desc"
        printf 'passed %d step(s) before the failure.\n' "$PASS"
        exit 1
    fi
}

# #4017/#4054: the model of tab deletion must require dialog consent. Keep the
# real wait/count helpers; replace only terminal I/O and focus setup. The stub
# screen draws the consent the way af does: an opaque modal that blanks every
# row it spans, rail included (#5297), so no tab row shows while it is up.
# shellcheck disable=SC2317
_expect_tab_delete_consent() {
    # 2s, not 1: _af_now counts whole seconds, so a 1s budget can expire
    # between the two agreeing frames _af_wait_tab_deleted needs.
    local AF_DRIVER_TIMEOUT=2 AF_DRIVER_POLL=0.02
    (
        local tabs=3 dialog=0 confirms=0 escapes=0 show_dialog=1 y_closes=1 output torn
        af_ensure_nav() { :; }
        af_focus_tree() { :; }
        af_capture() {
            local i
            printf '%s\n' ' Agent Factory' ' ▼ Sessions (1)' '  ▾  stub               ●'
            # A torn capture (af_capture reading mid-repaint) alternates with
            # whole ones while $torn holds 1: the top border row is rewritten,
            # the rows the dialog blanked are not. The toggle lives in a file
            # because af_capture runs in a command substitution.
            if [ "$dialog" -eq 1 ] && [ "$(cat "$torn")" = 1 ]; then
                printf '%s\n' 2 >"$torn"
                printf '%s\n' '' '' ''
            elif [ "$dialog" -eq 1 ]; then
                [ "$(cat "$torn")" = 2 ] && printf '%s\n' 1 >"$torn"
                printf '%s\n' \
'                        ╭──────────────────────────────────────────────────╮' \
'                        │  Delete tab "shell" from session "stub"?         │' \
'                        │  y/enter confirm · n/esc cancel                  │' \
'                        ╰──────────────────────────────────────────────────╯'
            else
                for ((i = 1; i < tabs; i++)); do printf '    ├ %d tab-%d\n' "$i" "$i"; done
                printf '    └ %d tab-%d\n' "$tabs" "$tabs"
            fi
            printf '%s\n' '    n new · t new tab · w del tab · ? help · q quit'
        }
        af_send() {
            case "$1" in
                w) [ "$dialog" -eq 1 ] || dialog="$show_dialog" ;;
                n) dialog=0 ;;
                Escape) escapes=$((escapes + 1)); dialog=0 ;;
                y)
                    confirms=$((confirms + 1))
                    [ "$dialog" -eq 1 ] || { _af_fail 'confirmed before the dialog appeared'; return 1; }
                    [ "$y_closes" -eq 1 ] || return 0
                    tabs=$((tabs - 1)); dialog=0 ;;
            esac
        }
        output="$(mktemp)" torn="$(mktemp)"
        trap 'rm -f "$output" "$torn"' EXIT
        af_send w
        if [ "$tabs" -ne 3 ] || [ "$dialog" -ne 1 ]; then
            _af_fail 'bare w must open consent without reducing the tab count'; return 1
        fi
        af_send n
        af_close_tab || return 1
        if [ "$tabs" -ne 2 ] || [ "$confirms" -ne 1 ]; then
            _af_fail 'af_close_tab must confirm once before the tab count drops'; return 1
        fi
        # #8636: a consent already pending on entry hides the tab rows, so a
        # baseline counted under it read 0 and the real deletion could never
        # fall below it. It must be cancelled, then the delete run as usual.
        af_send w
        if ! af_close_tab >"$output" 2>&1; then
            cat "$output" >&2
            _af_fail '#8636: a consent pending on entry must not fail af_close_tab'; return 1
        fi
        if [ "$tabs" -ne 1 ] || [ "$confirms" -ne 2 ] || [ "$escapes" -ne 1 ]; then
            _af_fail "#8636: expected the pending consent cancelled and one delete (tabs=$tabs confirms=$confirms escapes=$escapes)"
            return 1
        fi
        # A frame still showing the dialog after y reads no tab rows at all; it
        # must not stand in for the deletion.
        tabs=3 y_closes=0
        if af_close_tab >"$output" 2>&1; then
            _af_fail 'a dialog still up after y must not count as the tab deleted'; return 1
        fi
        # Nor may a torn frame: its border row already repainted, so no dialog
        # is recognized, while the rows the dialog blanked still read no tabs.
        # Only two agreeing dialog-free captures count as the deletion.
        af_send Escape
        printf '%s\n' 1 >"$torn"
        if af_close_tab >"$output" 2>&1; then
            _af_fail 'a torn frame with the dialog still up must not count as the tab deleted'; return 1
        fi
        printf '%s\n' 0 >"$torn"
        af_send Escape
        tabs=2 y_closes=1 show_dialog=0
        if af_close_tab >"$output" 2>&1; then
            _af_fail 'missing deletion dialog must fail'; return 1
        fi
        if [ "$confirms" -ne 4 ] || [ "$tabs" -ne 2 ]; then
            _af_fail 'missing dialog must never send consent or delete a tab'; return 1
        fi
        grep -q 'delete-tab confirmation did not appear' "$output" || {
            cat "$output" >&2
            _af_fail 'missing dialog must name the failed confirmation guard'; return 1
        }
    )
}

# #8635: af_send_to_pane must type its text VERBATIM. It used to prefix every
# line with a `: "AF…";` delivery marker, which inside a heredoc is body text:
# the closing EOF arrived as `: "AF…"; EOF` and the heredoc never ended. The
# stub records exactly what reached the pane and echoes it back, as a terminal
# does, so the best-effort echo sync still has something to find.
# shellcheck disable=SC2317,SC2016
_expect_send_to_pane_verbatim() {
    local AF_DRIVER_POLL=0.02
    (
        local probe line want
        probe="$(mktemp -d)"
        trap 'rm -rf "$probe"' EXIT
        : >"$probe/typed"
        af_send_literal() { printf '%s' "$1" >>"$probe/typed"; }
        af_send() { [ "$1" != Enter ] || printf '\n' >>"$probe/typed"; }
        af_capture() { cat "$probe/typed"; }
        for line in "cat <<'EOF' | bash" 'echo HEREDOC_$((8000+635))' 'EOF'; do
            af_send_to_pane "$line" 2>/dev/null || return 1
        done
        want="$(printf '%s\n' "cat <<'EOF' | bash" 'echo HEREDOC_$((8000+635))' 'EOF')"
        if [ "$(cat "$probe/typed")" != "$want" ]; then
            _af_log 'the pane received:'
            cat "$probe/typed" >&2
            _af_fail '#8635: af_send_to_pane must type each line verbatim'; return 1
        fi
    )
}

# _expect_pane_heredoc_runs — the live half of #8635: a heredoc typed line by
# line through af_send_to_pane must close and run. HEREDOC_8635 is computed by
# the heredoc's body, so only the command's output can show it; before the fix
# the pane sat at `>` with every later line swallowed as body text. It clears
# the pane afterwards: the heredoc's own `>` rows would otherwise trip the
# #2147 step's refute of a continuation prompt in this same shell.
# shellcheck disable=SC2317,SC2016
_expect_pane_heredoc_runs() {
    af_send_to_pane "cat <<'EOF' | bash" || return 1
    af_send_to_pane 'echo HEREDOC_$((8000+635))' || return 1
    af_send_to_pane 'EOF' || return 1
    af_wait_for 'HEREDOC_8635([^0-9]|$)' 10 'heredoc closed and ran (#8635)' || return 1
    af_send_to_pane clear || return 1
    af_wait_gone 'HEREDOC_8635' 10 'pane cleared after the heredoc'
}

# _expect_close_tab_over_pending_consent — the live half of #8636. With a stray
# `w` pending, the consent dialog blanks the rail rows it spans, and the old
# af_close_tab counted its baseline there and false-failed a deletion that
# happened. At the default 100x30 the dialog spans the rows where the fixture
# draws cycle's tabs; both premises are checked, not assumed (a smaller window
# scrolls the tab rows out of the rail instead).
# Precondition: the selected session has a deletable tab.
# shellcheck disable=SC2317
_expect_close_tab_over_pending_consent() {
    local before
    af_ensure_nav
    af_focus_tree || return 1
    before="$(_af_tab_count)"
    if [ "$before" -lt 2 ]; then
        _af_fail "#8636 premise not met: expected the agent tab and a deletable tab, saw $before tab rows"
        af_capture >&2
        return 1
    fi
    af_send w
    _af_wait_for_screen_state _af_dialog_frame_present 1 "$AF_DRIVER_TIMEOUT" \
        'the stray consent dialog' || return 1
    if [ "$(_af_tab_count)" -ge "$before" ]; then
        _af_fail "#8636 premise not met: the dialog hides none of the $before tab rows, so this step proves nothing"
        af_capture >&2
        return 1
    fi
    af_close_tab || return 1
    if [ "$(_af_tab_count)" -ne $((before - 1)) ]; then
        _af_fail "expected $((before - 1)) tab rows after the delete, saw $(_af_tab_count)"
        return 1
    fi
}

# --- #6750 regression: a close helper may report "closed" only on positive ---
# evidence the surface is gone — never on a footer fragment's absence and never
# on a frame captured before its key took effect. The old af_close_config sent
# one Escape and returned on the first capture lacking `esc close`; the field
# editor's footer is `↵ save · esc cancel`, so the PRE-Escape frame already
# satisfied the check and the helper returned while a live field still held the
# screen. The caller's next global key then typed into it (the issue's
# `> emacs,,,,`).
#
# This stub needs no TUI: the "screen" is a state machine whose frames are the
# editor's rounded dialog at each level, and it exercises BOTH orderings that
# defeat a negative-evidence check — late_escape, the send lands only after
# the first capture has been read, and eaten_escape, the first Escape never
# lands at all (how the field stayed in edit mode through four "closes").
# shellcheck disable=SC2317
_expect_close_config_really_closes() {
    local AF_DRIVER_POLL=0.02
    (
        local variant probe actual state field swallowed globals
        # Stub state lives in files: af_capture/af_send run inside command
        # substitutions, where shell-variable mutations do not survive (the
        # _expect_empty_tasks_over_empty_workspace pattern).
        probe="$(mktemp -d)"
        trap 'rm -rf "$probe"' EXIT
        af_capture() {
            case "$(cat "$probe/displayed")" in
                field_edit) printf '%s\n' \
'╭──────────────────────────────────────────────╮' \
'│  Config  /sandbox/home/config.toml           │' \
'│  › default_program   > emacs                 │' \
'│                                              │' \
'│  ↵ save · esc cancel                         │' \
'╰──────────────────────────────────────────────╯' ;;
                list) printf '%s\n' \
'╭─────────────────────────────────────────────────╮' \
'│  Config  /sandbox/home/config.toml              │' \
'│  › default_program   emacs                      │' \
'│                                                 │' \
'│  ↑/↓ move · ↵ edit · C assistant · esc close    │' \
'╰─────────────────────────────────────────────────╯' ;;
                closed) printf '%s\n' \
' Agent Factory' \
' n new · ? help · q quit' ;;
            esac
            # A send's effect is only visible from the NEXT capture — this
            # capture showed the pre-send frame, exactly the #6750 ordering.
            cat "$probe/actual" > "$probe/displayed"
        }
        af_send() {
            actual="$(cat "$probe/actual")"
            if [ "${1:-}" = Escape ]; then
                printf 'x\n' >> "$probe/escapes"
                case "$actual" in
                    field_edit)
                        # late: every send lands; eaten: the FIRST send is
                        # swallowed whole, later ones land — either way the
                        # transition is visible only from the next capture.
                        if [ "$variant" = late_escape ] || [ "$(wc -l < "$probe/escapes")" -gt 1 ]; then
                            printf 'list' > "$probe/actual"
                        fi ;;
                    list) printf 'closed' > "$probe/actual" ;;
                esac
                return 0
            fi
            case "$actual" in
                field_edit) printf '%s' "$1" >> "$probe/field" ;;
                list) printf '%s' "$1" >> "$probe/swallowed" ;;
                closed) printf '%s' "$1" >> "$probe/globals" ;;
            esac
            return 0
        }
        for variant in late_escape eaten_escape; do
            printf 'field_edit' > "$probe/actual"
            printf 'field_edit' > "$probe/displayed"
            printf '> emacs' > "$probe/field"
            : > "$probe/swallowed"
            : > "$probe/globals"
            : > "$probe/escapes"
            af_close_config || return 1
            # The next key a caller sends is a GLOBAL key — the `,` that
            # reopened this editor in the issue. After a REAL close it reaches
            # the host; under the false close it lands inside the still-live
            # dialog — typed into the field (eaten) or swallowed by the list
            # (late).
            af_send ','
            state="$(cat "$probe/actual")"; field="$(cat "$probe/field")"
            globals="$(cat "$probe/globals")"; swallowed="$(cat "$probe/swallowed")"
            if [ "$field" != '> emacs' ] || [ -n "$swallowed" ] || \
               [ "$globals" != ',' ] || [ "$state" != closed ]; then
                _af_fail "#6750(${variant}): af_close_config reported 'closed' leaving the screen at '${state}' — the next global key reached '${globals:-nothing}' (field='${field}' swallowed='${swallowed}')"
                return 1
            fi
        done
        return 0
    )
}

# Every ERE metacharacter must stay literal in session/title assertions (#4037).
# shellcheck disable=SC2317
_expect_regex_escape_literal() {
    local literal="$1" decoy="$2" pattern
    pattern="$(_af_regex_escape "$literal")"
    if ! printf '▾ %s\n' "$literal" | grep -qE "^▾ ${pattern}$"; then
        _af_log "escaped pattern '$pattern' did not match literal '$literal'"
        return 1
    fi
    if printf '▾ %s\n' "$decoy" | grep -qE "^▾ ${pattern}$"; then
        _af_log "escaped pattern '$pattern' wrongly matched '$decoy'"
        return 1
    fi
}

# A rail title can contain a corner glyph before the actual matched border.
# Keep top and bottom prefixes independent so either edge can regress (#4048).
# shellcheck disable=SC2317
_expect_tasks_frame_after_rail_corner() {
    if ! printf '%s%s\n' \
        "$1" '╭────────────────────────────────╮' \
        '                   ' '│ n new · esc back               │' \
        "$2" '╰────────────────────────────────╯' | _af_tasks_overlay_visible; then
        _af_log 'task dialog rejected because a rail corner precedes its matched border'
        return 1
    fi
}

# Same-row candidates must retain their own footer and bottom geometry (#4006).
# shellcheck disable=SC2317
_expect_tasks_frame_beside_foreign_box() {
    local side_by_side
    side_by_side=$'╭───╮ ╭────────────────────╮\n│   │ │ Tasks              │\n│   │ │ n new · esc back   │\n╰───╯ ╰────────────────────╯'
    if ! printf '%s\n' "$side_by_side" | _af_tasks_overlay_visible; then
        _af_fail 'a complete foreign box left of the same-row task frame hid it'
        return 1
    fi
    # The left box cannot close the right candidate before its own bottom.
    local missing_task_bottom
    missing_task_bottom=$'╭───╮ ╭────────────────────╮\n│   │ │ n new · esc back   │\n╰───╯ │                    │'
    if printf '%s\n' "$missing_task_bottom" | _af_tasks_overlay_visible; then
        _af_fail 'a foreign bottom closed an incomplete task-frame candidate'
        return 1
    fi
}

# Exercise the public create/select/assert path, not just the escape helper.
# shellcheck disable=SC2317
_expect_literal_instance_title() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS"
    af_resize 80 24 || return 1
    af_new_instance 'a+b' || return 1
    af_select 'a+b' || return 1
    af_expect_selected 'a+b' || return 1
    printf '\n=== literal a+b created, ready, and selected: 80x24 ===\n'
    af_capture
    af_resize "$saved_cols" "$saved_rows" || return 1
}

# Both lists are empty: the workspace and task recovery share their action copy.
# Inject one captured pre-overlay frame to make the stale-frame race deterministic,
# then exercise the real dialog and prove closing it sends exactly one Escape.
# shellcheck disable=SC2317
_expect_empty_tasks_over_empty_workspace() (
    local probe escape_count=0 rc=0
    probe="$(mktemp -d)"
    trap 'rm -rf "$probe"' EXIT
    af_assert_screen 'Sessions \(0\)' 'session list is empty' || return 1
    af_assert_screen 'No sessions yet' 'first-run workspace is visible' || return 1
    af_capture >"$probe/workspace"
    af_capture() {
        if [ -f "$probe/stale" ]; then
            rm "$probe/stale"
            cat "$probe/workspace"
        else
            touch "$probe/fresh"
            tmux capture-pane -p -t "$AF_DRIVER_SESSION" 2>/dev/null
        fi
    }
    af_send() {
        [ "$1" != m ] || touch "$probe/stale"
        if [ "$1" = Escape ]; then
            escape_count=$((escape_count + 1))
        fi
        tmux send-keys -t "$AF_DRIVER_SESSION" "$@"
    }
    af_open_tasks || return 1
    if [ ! -f "$probe/fresh" ]; then
        _af_log 'empty tasks: open accepted the stale workspace frame'
        rc=1
    fi
    af_wait_for 'No tasks' 10 'empty task dialog really painted' || return 1
    printf '\n=== empty tasks over empty workspace: before close ===\n'
    af_capture
    af_close_tasks || rc=1
    if [ "$escape_count" -ne 1 ]; then
        _af_log "empty tasks: close sent $escape_count Escapes, expected exactly one"
        rc=1
    fi
    af_wait_gone 'No tasks' 3 'empty task dialog closed' || return 1
    af_assert_screen 'No sessions yet' 'plain workspace remains after one Escape' || return 1
    printf '\n=== empty tasks over empty workspace: after close ===\n'
    af_capture
    return "$rc"
)

# _expect_resize_rejected — the NEGATIVE check for af_resize (Greptile, #1201):
# a resize tmux cannot honor must FAIL LOUDLY, never masquerade as success (or a
# tiny-size gate would keep running at the wrong size). We point af_resize at a
# session that does not exist; it must return non-zero. AF_DRIVER_SESSION is
# saved/restored so the rest of the run is unaffected; af_resize leaves
# AF_DRIVER_COLS/ROWS untouched because it returns before recording them on a
# failed resize.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_resize_rejected() {
    local saved="$AF_DRIVER_SESSION" rc=0
    AF_DRIVER_SESSION="no-such-driver-session-selftest"
    af_resize 60 15 >/dev/null 2>&1 || rc=$?
    AF_DRIVER_SESSION="$saved"
    if [ "$rc" -eq 0 ]; then
        _af_log "af_resize wrongly SUCCEEDED on a missing session (should fail loudly)"
        return 1
    fi
    return 0
}

# --- #7669 regression: the geometry model must always describe the LIVE ---
# tmux window while the driver session exists. A multi-phase scenario runs
# each phase in a fresh `docker exec` shell; before the fix every fresh
# shell fell back to the 100x30 launch defaults even when the real `drive`
# session sat at 80x24, so _af_rail_title_avail sized a rail the TUI was
# not drawing and every _af_row_re helper false-timed-out on a healthy
# screen.
#
# Each case runs its whole driver contact inside an inner `bash` — the
# `docker exec` shape itself — so AF_DRIVER_*/TMUX_TMPDIR mutations stay
# out of this file's subshells (a subshell assignment would make every
# later read here look stale to shellcheck). A private tmux server under
# TMUX_TMPDIR is the case's OWN, never the sandbox's.
#
# A fresh `docker exec` shell carries none of the driver's env knobs, so
# each inner script must start from the driver's OWN DEFAULTS for all of
# them — unset every env-overridable `:=` tui-driver.sh reads (the
# AF_DRIVER_*/AGENT_FACTORY_* config block and the internal _AF_* regex
# knobs) plus the caller's TMUX attach pointer. A partial unset was the
# #7693 bug: a host-exported AF_DRIVER_SESSION=perf-drive survived into
# the inner shells, so the live-window sync and af_resize queried a
# session that does not exist on the probe server and the cases failed on
# a fixture the host steered. Every invocation below therefore also
# exports a bogus AF_DRIVER_SESSION=perf-drive — the pin proving a host
# export cannot steer the fixture.

# A fresh shell sourcing the driver against a live 80x24 session must model
# 80x24 — the same display-message read af_resize verifies its resize with.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_geometry_syncs_from_live_window() (
    probe="$(mktemp -d)"
    trap 'rm -rf "$probe"' EXIT
    cat > "$probe/inner.sh" <<'INNER'
        export TMUX_TMPDIR="$PROBE"
        # Start from the driver's OWN defaults for every env-overridable `:=`
        # it reads — no host export may steer the fixture (#7693).
        unset TMUX \
            AF_DRIVER_SESSION AF_DRIVER_COLS AF_DRIVER_ROWS AF_DRIVER_REPO \
            AGENT_FACTORY_HOME AGENT_FACTORY_AUTO_UPDATE \
            AF_DRIVER_BIN AF_DRIVER_BIN_WAIT AF_DRIVER_LAUNCH_ENV \
            AF_DRIVER_TIMEOUT AF_DRIVER_POLL AF_DRIVER_KEY_SETTLE_POLLS \
            AF_DRIVER_DETACH_KEY AF_DRIVER_STATE_DIR \
            AF_DRIVER_SEND_LINE_ATTEMPTS AF_DRIVER_HELP_SEEN \
            _AF_PANE_BORDER_FS _AF_RAIL_MARKER _AF_CONFIG_HINT \
            _AF_TASKS_RUN_HINT _AF_TASKS_TEXT_STOP_HINT _AF_TASKS_LIST_TITLE \
            _AF_TASKS_EDIT_TITLE _AF_TASKS_FOOTER \
            _AF_TASKS_FRAME_TOP _AF_TASKS_FRAME_BOTTOM
        tmux new-session -d -s drive -x 80 -y 24 'sleep 300' || exit 1
        trap 'tmux kill-server 2>/dev/null || :' EXIT
        [ "$(tmux display-message -p -t drive '#{window_width}x#{window_height}')" = "80x24" ] || {
            printf 'premise: the private session is not live at 80x24\n' >&2; exit 1; }
        source "$DRIVER"
        [ "$AF_DRIVER_COLS" = 80 ] && [ "$AF_DRIVER_ROWS" = 24 ] || {
            printf 'a fresh shell modeled %sx%s; the live window is 80x24\n' \
                "$AF_DRIVER_COLS" "$AF_DRIVER_ROWS" >&2; exit 1; }
INNER
    PROBE="$probe" DRIVER="$SELF_DIR/tui-driver.sh" \
        AF_DRIVER_SESSION=perf-drive bash "$probe/inner.sh"
)

# With no driver session the launch defaults stand — the sync must not
# invent a geometry from a tmux error.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_geometry_defaults_without_session() (
    probe="$(mktemp -d)"
    trap 'rm -rf "$probe"' EXIT
    cat > "$probe/inner.sh" <<'INNER'
        export TMUX_TMPDIR="$PROBE"   # no server on it → no driver session
        # Start from the driver's OWN defaults for every env-overridable `:=`
        # it reads — no host export may steer the fixture (#7693).
        unset TMUX \
            AF_DRIVER_SESSION AF_DRIVER_COLS AF_DRIVER_ROWS AF_DRIVER_REPO \
            AGENT_FACTORY_HOME AGENT_FACTORY_AUTO_UPDATE \
            AF_DRIVER_BIN AF_DRIVER_BIN_WAIT AF_DRIVER_LAUNCH_ENV \
            AF_DRIVER_TIMEOUT AF_DRIVER_POLL AF_DRIVER_KEY_SETTLE_POLLS \
            AF_DRIVER_DETACH_KEY AF_DRIVER_STATE_DIR \
            AF_DRIVER_SEND_LINE_ATTEMPTS AF_DRIVER_HELP_SEEN \
            _AF_PANE_BORDER_FS _AF_RAIL_MARKER _AF_CONFIG_HINT \
            _AF_TASKS_RUN_HINT _AF_TASKS_TEXT_STOP_HINT _AF_TASKS_LIST_TITLE \
            _AF_TASKS_EDIT_TITLE _AF_TASKS_FOOTER \
            _AF_TASKS_FRAME_TOP _AF_TASKS_FRAME_BOTTOM
        source "$DRIVER"
        [ "$AF_DRIVER_COLS" = 100 ] && [ "$AF_DRIVER_ROWS" = 30 ] || {
            printf 'no live session must keep the 100x30 defaults, modeled %sx%s\n' \
                "$AF_DRIVER_COLS" "$AF_DRIVER_ROWS" >&2; exit 1; }
INNER
    PROBE="$probe" DRIVER="$SELF_DIR/tui-driver.sh" \
        AF_DRIVER_SESSION=perf-drive bash "$probe/inner.sh"
)

# A size an earlier shell's af_resize left behind is the live size the next
# `docker exec` must model — the exact failure from #7669. The nested
# `bash -c` inherits no unexported AF_DRIVER_* — it IS the later shell.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_geometry_follows_resize_across_shells() (
    probe="$(mktemp -d)"
    trap 'rm -rf "$probe"' EXIT
    cat > "$probe/inner.sh" <<'INNER'
        export TMUX_TMPDIR="$PROBE"
        # Start from the driver's OWN defaults for every env-overridable `:=`
        # it reads — no host export may steer the fixture (#7693).
        unset TMUX \
            AF_DRIVER_SESSION AF_DRIVER_COLS AF_DRIVER_ROWS AF_DRIVER_REPO \
            AGENT_FACTORY_HOME AGENT_FACTORY_AUTO_UPDATE \
            AF_DRIVER_BIN AF_DRIVER_BIN_WAIT AF_DRIVER_LAUNCH_ENV \
            AF_DRIVER_TIMEOUT AF_DRIVER_POLL AF_DRIVER_KEY_SETTLE_POLLS \
            AF_DRIVER_DETACH_KEY AF_DRIVER_STATE_DIR \
            AF_DRIVER_SEND_LINE_ATTEMPTS AF_DRIVER_HELP_SEEN \
            _AF_PANE_BORDER_FS _AF_RAIL_MARKER _AF_CONFIG_HINT \
            _AF_TASKS_RUN_HINT _AF_TASKS_TEXT_STOP_HINT _AF_TASKS_LIST_TITLE \
            _AF_TASKS_EDIT_TITLE _AF_TASKS_FOOTER \
            _AF_TASKS_FRAME_TOP _AF_TASKS_FRAME_BOTTOM
        tmux new-session -d -s drive -x 80 -y 24 'sleep 300' || exit 1
        trap 'tmux kill-server 2>/dev/null || :' EXIT
        source "$DRIVER" || exit 1
        af_resize 60 15 || exit 1
        bash -c 'source "$1"; [ "$AF_DRIVER_COLS" = 60 ] && [ "$AF_DRIVER_ROWS" = 15 ]' _ "$DRIVER" || {
            printf 'a later shell did not model the resized 60x15 window\n' >&2; exit 1; }
INNER
    PROBE="$probe" DRIVER="$SELF_DIR/tui-driver.sh" \
        AF_DRIVER_SESSION=perf-drive bash "$probe/inner.sh"
)

# An export-time pin is the caller's geometry choice — it survives the
# live-window sync as BOTH the model and the launch size (record-demo.sh's
# export → source → af_boot shape). The stub tmux inside logs every call,
# display-message reports whatever size new-session/resize-window last
# recorded, and capture-pane prints af_boot's three gate markers.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_geometry_launch_pin_wins_boot() (
    probe="$(mktemp -d)"
    trap 'rm -rf "$probe"' EXIT
    printf '80x24\n' > "$probe/size"          # the live window a fresh shell sees
    # The stub af binary stands in for AF_DRIVER_BIN — af_boot's -x check is
    # all it must satisfy (the stub tmux swallows the launch line). A file the
    # case owns is host-agnostic: /bin/true is Linux-only (absent on macOS,
    # the #7671 break), and a missing path also burned af_boot's whole build
    # grace — AF_DRIVER_BIN_WAIT bounds that to seconds.
    printf '#!/bin/sh\nexit 0\n' > "$probe/af-stub"
    chmod 755 "$probe/af-stub"
    cat > "$probe/inner.sh" <<'INNER'
        # Start from the driver's OWN defaults for every env-overridable `:=`
        # it reads — no host export may steer the fixture (#7693).
        unset TMUX \
            AF_DRIVER_SESSION AF_DRIVER_COLS AF_DRIVER_ROWS AF_DRIVER_REPO \
            AGENT_FACTORY_HOME AGENT_FACTORY_AUTO_UPDATE \
            AF_DRIVER_BIN AF_DRIVER_BIN_WAIT AF_DRIVER_LAUNCH_ENV \
            AF_DRIVER_TIMEOUT AF_DRIVER_POLL AF_DRIVER_KEY_SETTLE_POLLS \
            AF_DRIVER_DETACH_KEY AF_DRIVER_STATE_DIR \
            AF_DRIVER_SEND_LINE_ATTEMPTS AF_DRIVER_HELP_SEEN \
            _AF_PANE_BORDER_FS _AF_RAIL_MARKER _AF_CONFIG_HINT \
            _AF_TASKS_RUN_HINT _AF_TASKS_TEXT_STOP_HINT _AF_TASKS_LIST_TITLE \
            _AF_TASKS_EDIT_TITLE _AF_TASKS_FOOTER \
            _AF_TASKS_FRAME_TOP _AF_TASKS_FRAME_BOTTOM
        # This case's declared inputs, set inside the shell that sources the
        # driver — the COLS/ROWS pin exactly the way record-demo.sh exports
        # it, the rest keeping af_boot's state and stub inside $PROBE.
        export AF_DRIVER_COLS=120 AF_DRIVER_ROWS=40
        AGENT_FACTORY_HOME="$PROBE/home"
        AF_DRIVER_STATE_DIR="$PROBE/state"
        AF_DRIVER_BIN="$PROBE/af-stub"
        AF_DRIVER_BIN_WAIT=5
        tmux() {
            printf '%s\n' "$*" >> "$PROBE/tmux.log"
            local c="" r=""
            case " $* " in
                *" new-session "*|*" resize-window "*)
                    while [ $# -gt 0 ]; do
                        case "$1" in
                            -x) c="$2"; shift 2 ;;
                            -y) r="$2"; shift 2 ;;
                            *) shift ;;
                        esac
                    done
                    [ -n "$c" ] && [ -n "$r" ] && printf '%sx%s\n' "$c" "$r" > "$PROBE/size" ;;
                *" display-message "*) cat "$PROBE/size" ;;
                *" capture-pane "*) printf ' Agent Factory\n Sessions (0)\n n new · ? help · q quit\n' ;;
                *" load-buffer "*) cat >/dev/null ;;
            esac
            return 0
        }
        source "$DRIVER"
        # The pin is the caller's explicit size — the sync must not touch it.
        [ "$AF_DRIVER_COLS" = 120 ] && [ "$AF_DRIVER_ROWS" = 40 ] || {
            printf 'live sync rewrote the pin: model %sx%s, want 120x40\n' \
                "$AF_DRIVER_COLS" "$AF_DRIVER_ROWS" >&2; exit 1; }
        af_boot || exit 1
        [ "$AF_DRIVER_COLS" = 120 ] && [ "$AF_DRIVER_ROWS" = 40 ] || {
            printf 'post-boot model %sx%s, want 120x40\n' \
                "$AF_DRIVER_COLS" "$AF_DRIVER_ROWS" >&2; exit 1; }
INNER
    if ! PROBE="$probe" DRIVER="$SELF_DIR/tui-driver.sh" \
        AF_DRIVER_SESSION=perf-drive bash "$probe/inner.sh"; then
        cat "$probe/tmux.log" >&2 2>/dev/null || true
        return 1
    fi
    grep -q 'new-session -d -s drive -x 120 -y 40' "$probe/tmux.log" || {
        _af_fail 'af_boot did not launch at the exported 120x40 pin'; return 1; }
    grep -q 'resize-window -t drive -x 120 -y 40' "$probe/tmux.log" || {
        _af_fail 'af_boot did not pin the live window to 120x40'; return 1; }
)

# _expect_wrapped_send_no_timeout — regression proof for #1287. At a narrow
# width the echoed command wraps inside the framed pane; af_send_to_pane must
# still confirm it without burning the old 8s false timeout.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_wrapped_send_no_timeout() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS"
    local started elapsed rc=0
    # shellcheck disable=SC2016
    local long_cmd='printf "%s\n" "wrap-check-abcdefghijklmnopqrstuvwxyz-0123456789-abcdefghijklmnopqrstuvwxyz-0123456789"; echo WRAP_SEND_DONE_$((1200+87))'

    af_resize 60 18 || return 1
    af_wait_for 'nav mode' 10 'interactive mode after narrow resize' || rc=$?
    if [ "$rc" -eq 0 ]; then
        started="$(_af_now)"
        af_send_to_pane "$long_cmd" || rc=$?
        elapsed=$(( $(_af_now) - started ))
        if [ "$elapsed" -ge 7 ]; then
            _af_log "wrapped command echo confirmation took ${elapsed}s; likely hit the old false timeout"
            rc=1
        fi
        af_wait_for 'WRAP_SEND_DONE_1287([^0-9]|$)' 10 'wrapped command output' || rc=$?
    fi

    af_resize "$saved_cols" "$saved_rows" || return 1
    return "$rc"
}

# _expect_wrapped_marker_recognized — regression proof for #1994. When pane
# echo (then af_send_to_pane's delivery marker) wraps INSIDE the framed pane, the
# wrap-tolerant matcher must still recognize it instead of burning the full 8s
# false timeout. Driven against a stubbed capture (no live TUI) that reproduces
# the exact failing shape: the marker AF32561AE1 is split across two rows AND the
# continuation row's sidebar cell carries a tree-guide │ — the extra border that
# defeated the old one-pair frame strip, compounded by that strip's byte-wise
# bracket matching in the container's C locale. A match on the first capture
# returns immediately; a regression would loop to the 3s timeout and fail here.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_wrapped_marker_recognized() {
    (
        sleep() { :; }
        af_capture() {
            printf ' \xe2\x94\x9c 1 Agent     \xe2\x94\x82 dev@host:~/sandbox/mock-repo$ : "AF32561 \xe2\x94\x82\n'
            printf ' \xe2\x94\x82 \xe2\x94\x94 2 Terminal \xe2\x94\x82 AE1"; sed -n 1,120p todo.sh        \xe2\x94\x82\n'
        }
        _af_wait_for_pane_echo 'AF32561AE1' 3 'wrapped delivery marker (#1994)'
    )
}

# _enter_interactive_and_probe_literal_send — regression proof for #1504. The
# literal sender used to pass the text as tmux command arguments, so leading
# hyphens were parsed as flags and repeated semicolons were parsed as command
# separators. Type but do not run the probe, then clear the shell line.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_enter_interactive_and_probe_literal_send() {
    local text='- item ;; literal-send-1504'
    af_enter_interactive || return 1
    af_send_literal "$text" || return 1
    _af_wait_for_pane_echo "$text" 8 "literal send preserves leading hyphen and ;;" || return 1
    af_send C-u
    sleep "$AF_DRIVER_POLL"
}

# _expect_archive_confirm_names_the_restore_key — #2479 real-TUI proof. The
# archive confirmation must tell the user how to bring the session back by naming
# the in-TUI restore KEY, never a shell command. Drives the live dialog: select a
# session, press the archive key, read the rendered overlay, and CANCEL with `n`
# so nothing is torn down.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_archive_confirm_names_the_restore_key() {
    af_select alpha || return 1
    af_send a
    af_wait_for 'Archive session' 10 'archive confirmation opened' || return 1
    # The off-ramp names the in-TUI restore key ("Restore with r."), and
    # carries no `af sessions` shell command (#2479).
    af_assert_screen 'with r' 'archive dialog names the restore key' || return 1
    af_refute_screen 'af sessions' 'archive dialog prescribes no shell command' || return 1
    # Cancel with `n` (not Escape) so the session is not actually archived, then
    # confirm the dialog is gone. Wait on the DIALOG's own text disappearing, not
    # on `n new`: that hint lives in the always-present footer, so it is on screen
    # even while the dialog is up and would let the check pass before `n` lands.
    af_send n
    af_wait_gone 'Archive session' 10 'archive confirmation cancelled' || return 1
}

# _expect_multipane_hide — regression proof for #1822. Hiding a pane while
# ANOTHER pane is still open advances focus to the pane that takes its slot, NOT
# back to the tree; af_hide_pane waited for the tree menu (`n new`) and so
# false-timed-out on the first `x` of every multi-pane flow even though the pane
# was hidden correctly.
#
# The multi-pane state needs no wide terminal: below MultiPaneMinWidth (110
# cols) only ONE pane is visible at a time, so at the driver's default 100x30
# the second pane is merely auto-hidden — still open, and it takes focus on the
# next `x`. Two af_open_pane calls reach that state deterministically (the `S`
# split verb in the #1822 report is just one of several ways in; it additionally
# depends on a live preview transaction, so it is the wrong lever for a
# regression gate).
#
# Both flows are proven here: hide #1 is the multi-pane case (a pane remains),
# hide #2 is the single-pane case (the workspace empties and the tree takes
# focus back).
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_multipane_hide() {
    af_select alpha || return 1
    af_open_pane || return 1
    af_select beta || return 1
    af_open_pane || return 1

    # #1822 proper: a pane remains, so focus advances to it.
    af_hide_pane || return 1
    # Assert the PREMISE actually held — a pane is still focused. If the tree
    # menu is up here, only one pane was open and this step would be silently
    # re-testing the single-pane path that already worked.
    if af_capture | grep -qE 'n new'; then
        _af_log "#1822: tree menu is up after hiding one of TWO panes — premise broken"
        return 1
    fi

    # Single-pane case: the last pane leaves, focus returns to the tree.
    # af_hide_pane returns on the first frame whose pane header row changed,
    # and the status bar is the last row a repaint reaches, so wait for the
    # menu rather than judging that one frame (#7197). If focus never comes
    # back to the tree this still fails, at the timeout.
    af_hide_pane || return 1
    af_wait_for 'n new' 10 'focus back on the tree after the last pane is hidden' || return 1
}

# _expect_hide_pane_rejects_tree_focus — the NEGATIVE check for af_hide_pane
# (cf. _expect_resize_rejected). With focus on the TREE, `x` is a no-op — and
# the old tree-menu marker was ALREADY satisfied, so af_hide_pane returned 0 and
# reported success for a hide that never happened. It must now fail. A short
# AF_DRIVER_TIMEOUT keeps the negative probe from burning the full 25s.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_hide_pane_rejects_tree_focus() {
    local saved="$AF_DRIVER_TIMEOUT" rc=0
    af_ensure_nav
    af_focus_tree || return 1
    AF_DRIVER_TIMEOUT=3
    af_hide_pane >/dev/null 2>&1 || rc=$?
    AF_DRIVER_TIMEOUT="$saved"
    if [ "$rc" -eq 0 ]; then
        _af_log "af_hide_pane wrongly SUCCEEDED with focus on the tree (no pane to hide)"
        return 1
    fi
    return 0
}

# _expect_pane_text_not_counted_as_tabs — regression proof for the #1561
# review finding. _af_tab_count must count sidebar tab rows (including
# custom-named ones) but MUST NOT count tree-like text a shell prints inside a
# workspace pane — otherwise af_close_tab regains a false timeout from the
# opposite direction. Drive this off a synthetic capture (stub af_capture in a
# subshell) so it is deterministic and does not depend on a live pane happening
# to print the right thing: two real sidebar tab rows on the left (one built-in
# `Preview`, one CUSTOM `cli-check`), and a bordered pane on the right whose
# `tree` output prints `├ 1 foo` / `└ 2 bar`. Exactly the two sidebar rows must
# count.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_pane_text_not_counted_as_tabs() {
    local screen count
    # Two dangerous pane rows are represented: one where the pane's `├ 1 foo`
    # shares a line with a sidebar tab row, and one where the sidebar column is
    # BLANK so only the pane's `│` border precedes the pane's `└ 2 bar`.
    screen="$(cat <<'SCREEN'
 ▾ beta                        │ ╭─ 2 cli-check ──────────────╮
   ├ 1 Preview                 │ │ $ tree                     │
   └ 2 cli-check               │ │ ├ 1 foo                    │
 ▸ alpha                       │ │   subdir                   │
                               │ │ └ 2 bar                    │
                               │ ╰────────────────────────────╯
SCREEN
)"
    # Override af_capture only inside this command substitution's subshell.
    count="$(af_capture() { printf '%s\n' "$screen"; }; _af_tab_count)"
    if [ "$count" != "2" ]; then
        _af_log "pane text inflated the tab count: got '$count', want 2 (the two sidebar rows)"
        _af_log "----- synthetic screen -----"
        printf '%s\n' "$screen" >&2
        _af_log "----------------------------"
        return 1
    fi
    return 0
}

# Pane output must not impersonate the status bar, even with a complete menu.
# The target stays display-selected while the cursor is on a section header.
# shellcheck disable=SC2317  # dispatched indirectly via step().
_expect_af_select_ignores_pane_verb() (
    local verb="$1" footer='n new · ? help · q quit'
    af_ensure_nav() { :; }
    af_focus_tree() { return 0; }
    af_send() { :; }
    sleep() { :; }
    af_capture() {
        # The rail row draws the real geometry — ' ▾  ', the 16-cell title
        # cell, the ' ● ' affix — then a pane box beside it whose own text
        # impersonates the status-bar menu.
        printf ' ▾  target           ● │ D %s                                │\n' "$verb"
        printf '               │ n new · D %s · ? help · q quit         │\n' "$verb"
        printf '%s\n' '               │ x hide pane                            │' \
            '               └────────────────────────────────────────┘' \
            "$footer" 'notice below the menu' ''
    }
    if af_select target >/dev/null 2>&1; then
        _af_fail "af_select accepted pane text 'D $verb' with a section-header footer"
        return 1
    fi
    # Only the footer changes: the same display-selected row is now actionable.
    footer="n new · D $verb · ? help · q quit"
    af_select target || return 1
    # The footer alone is sufficient; pane text is not required for success.
    af_capture() { printf ' ▾ target\n%s\n\n' "$footer"; }
    af_select target
)

# A delayed renderer can keep returning the selected frame while navigation is
# queued. Selecting that same actionable row must not enqueue keys that move it
# away after success (the #4056 pre-relaunch race).
# shellcheck disable=SC2317
_expect_af_select_already_selected() (
    local queued=0
    af_ensure_nav() { :; }
    af_focus_tree() { return 0; }
    sleep() { :; }
    af_send() { queued=$((queued + 1)); }
    af_capture() {
        printf '%s\n' ' ▾ target' 'n new · D delete session · ? help · q quit'
    }
    af_select target || return 1
    if [ "$queued" -ne 0 ]; then
        _af_fail "af_select accepted the old selected frame with $queued navigation keys still queued"
        return 1
    fi
)

# _af_select_behind_tui <model> <start> <target> [count] [window] [busy] —
# drive af_select against a stubbed TUI that falls behind its keys, then let
# the TUI catch up and report where the cursor finally rests. The rail holds
# <count> single-tab sessions (default 3: alpha, beta and alphax, as in the
# live run; otherwise s1..s<count>). The cursor starts on session index
# <start>, or on the Sessions header: folded when <start> is -1, open with no
# session expanded when it is -2. -3 puts it on the first session's own row
# with that session folded (h on its tab): k cannot climb, and j moves on to
# the next session. <window> > 0 shows only that many rail rows,
# scrolled around the cursor the way ui/sidebar_render.go's scrollToSelection
# does, with its `▲ N more` and `▼ N more` rows. <busy> 1 puts an in-flight row
# above the first session: no arrow, and not a stop for the cursor.
# File-backed state, because af_capture runs in a command substitution. The
# ways of falling behind, all from #7197:
#   late  every frame shows the keys sent before the PREVIOUS capture, so the
#         frame one poll after a key predates that key;
#   later the same, two captures behind;
#   batch the TUI acts on nothing for two captures, then on every queued key
#         at once before the third.
# Prints the session the cursor rests on once every key has landed, and fails
# when af_select itself fails.
# shellcheck disable=SC2317  # af_capture/af_send/sleep are called by af_select.
_af_select_behind_tui() (
    local model="$1" target="$3" count="${4:-3}" window="${5:-0}" busy="${6:-0}" dir i
    local -a sessions=(alpha beta alphax)
    if [ "$count" -ne 3 ]; then
        sessions=()
        for ((i = 1; i <= count; i++)); do sessions+=("s$i"); done
    fi
    dir="$(mktemp -d "${TMPDIR:-/tmp}/af-7197.XXXXXX")" || exit 1
    trap 'rm -rf "$dir"' EXIT
    : > "$dir/keys"
    printf '%s\n' "$2" > "$dir/cursor"
    printf '0\n' > "$dir/acted"
    printf '0\n' > "$dir/mark"
    printf '0\n' > "$dir/mark2"
    printf '0\n' > "$dir/captures"
    printf '0\n' > "$dir/offset"
    # _act <through> — the TUI acts on every queued key up to <through>. From
    # either header k does nothing and j opens the first session; from the
    # folded first session (-3) k does nothing and j moves to the second.
    _act() {
        local cursor acted key
        read -r cursor < "$dir/cursor"
        read -r acted < "$dir/acted"
        if [ "$1" -gt "$acted" ]; then
            while read -r key; do
                case "$key" in
                    k) [ "$cursor" -gt 0 ] && cursor=$((cursor - 1)) ;;
                    j)
                        if [ "$cursor" -eq -3 ]; then
                            cursor=1
                        elif [ "$cursor" -lt 0 ]; then
                            cursor=0
                        elif [ "$cursor" -lt $((${#sessions[@]} - 1)) ]; then
                            cursor=$((cursor + 1))
                        fi
                        ;;
                esac
            done < <(sed -n "$((acted + 1)),$1p" "$dir/keys")
            printf '%s\n' "$cursor" > "$dir/cursor"
            printf '%s\n' "$1" > "$dir/acted"
        fi
    }
    af_ensure_nav() { :; }
    af_focus_tree() { return 0; }
    sleep() { :; }
    af_send() { printf '%s\n' "$1" >> "$dir/keys"; }
    af_capture() {
        local sent mark mark2 captures cursor offset anchor last idx
        local -a rail=()
        sent="$(wc -l < "$dir/keys")"
        read -r mark < "$dir/mark"
        read -r mark2 < "$dir/mark2"
        read -r captures < "$dir/captures"
        captures=$((captures + 1))
        printf '%s\n' "$captures" > "$dir/captures"
        case "$model" in
            late) _act "$mark"; printf '%s\n' "$sent" > "$dir/mark" ;;
            later)
                _act "$mark2"
                printf '%s\n' "$mark" > "$dir/mark2"
                printf '%s\n' "$sent" > "$dir/mark"
                ;;
            batch) [ $((captures % 3)) -eq 0 ] && _act "$sent" ;;
        esac
        read -r cursor < "$dir/cursor"
        printf '%s\n' ' Agent Factory           │'
        if [ "$cursor" -eq -1 ]; then
            printf ' ▶ Sessions (%d)          │\n' "${#sessions[@]}"
            printf '%s\n' ' n new · ? help · q quit'
            return
        fi
        rail+=("$(printf ' ▼ Sessions (%d)          │' "${#sessions[@]}")")
        [ "$busy" -eq 1 ] && rail+=('     busy-session    ⟳  │')
        anchor=0
        for i in "${!sessions[@]}"; do
            if [ "$i" -eq "$cursor" ]; then
                anchor=${#rail[@]}
                # Session rows draw the rail's real geometry — the ' <arrow>  '
                # prefix, the 16-cell title cell, then the ' ● ' status
                # affix — so the driver's complete-cell row match sees the
                # same bytes the live rail emits.
                rail+=("$(printf '  ▾  %-16s ●  │' "${sessions[$i]}")" '    └ 1 Agent            │')
            else
                rail+=("$(printf '  ▸  %-16s ●  │' "${sessions[$i]}")")
            fi
        done
        read -r offset < "$dir/offset"
        last=$((${#rail[@]} - 1))
        if [ "$window" -gt 0 ]; then
            # Scroll up to the cursor's session row, down until its tab row
            # shows, then back up over any slack at the bottom.
            [ "$anchor" -lt "$offset" ] && offset=$anchor
            [ "$cursor" -ge 0 ] && while [ $((anchor + 1)) -ge $((offset + window)) ]; do offset=$((offset + 1)); done
            while [ "$offset" -gt 0 ] && [ $((${#rail[@]} - offset + 1)) -le "$window" ]; do offset=$((offset - 1)); done
            last=$((offset + window - 1))
            [ "$last" -ge "${#rail[@]}" ] && last=$((${#rail[@]} - 1))
        fi
        printf '%s\n' "$offset" > "$dir/offset"
        [ "$offset" -gt 0 ] && printf ' ▲ %d more              │\n' "$offset"
        for ((idx = offset; idx <= last; idx++)); do printf '%s\n' "${rail[$idx]}"; done
        [ "$last" -lt $((${#rail[@]} - 1)) ] && printf ' ▼ %d more              │\n' $((${#rail[@]} - 1 - last))
        if [ "$cursor" -ge 0 ] || [ "$cursor" -eq -3 ]; then
            printf '%s\n' ' n new · D delete session · t new tab · ? help · q quit'
        else
            printf '%s\n' ' n new · ? help · q quit'
        fi
    }
    af_select "$target" >/dev/null 2>&1 || exit 1
    _act "$(wc -l < "$dir/keys")"
    local cursor
    read -r cursor < "$dir/cursor"
    if [ "$cursor" -lt 0 ]; then
        printf '%s\n' '(the Sessions header)'
    else
        printf '%s\n' "${sessions[$cursor]}"
    fi
)

# _expect_af_select_survives_a_lagging_tui — regression proof for #7197.
# af_select used to judge every key one fixed poll after sending it. Against a
# TUI that falls behind, that either skips the target or accepts a frame from
# before a `j` that then moves the cursor on. The first case is the "could not
# select" failure of the first two sightings. The second fits the third: its
# last frame shows a pane on alphax still open after the #1822 step hid the two
# it opened, holding the output of the steps that typed into "beta's" pane. The
# only af_select before that pane opened was the reselect of beta after the
# #7060 create.
#
# The other cases pin the anchor's review findings (#7198): the first VISIBLE
# row of a rail scrolled past its top is not the first session; k cannot climb
# off a section header, folded or not, or off a folded first session; one
# burst of 30 k presses cannot climb more than 30 stops; and an in-flight row
# hidden above the first session leaves `▲ 2 more` at the real top.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_af_select_survives_a_lagging_tui() {
    local model start target got case
    local -a cases=()
    for start in 0 1 2; do
        for target in alpha beta alphax; do cases+=("late later batch|$start $target 3 0 0"); done
    done
    # A rail windowed to the expanded session's two rows; the cursor on the
    # folded and the open Sessions header, and on a folded first session; a
    # windowed scan that scrolls; rails
    # longer than one burst of 30 k presses can climb; and a windowed rail with
    # an in-flight row above the first session. The long and in-flight rails
    # are slow enough to stub that fewer lag models cover them.
    cases+=("late later batch|2 alpha 3 2 0" "late later batch|2 beta 3 2 0"
        "late later batch|0 alphax 3 2 0" "late later batch|-1 alpha 3 0 0"
        "late later batch|-1 beta 3 0 0" "late later batch|-2 alpha 3 0 0"
        "late later batch|-2 beta 3 0 0" "late later batch|-3 beta 3 0 0"
        "late later batch|-3 alphax 3 0 0" "late|0 s8 10 4 0" "late|31 s1 32 0 0"
        "late|33 s3 34 8 0" "late later|5 s1 8 4 1" "late|5 s3 8 4 1")
    for case in "${cases[@]}"; do
        for model in ${case%%|*}; do
            # shellcheck disable=SC2086  # each case is five words by design
            set -- ${case#*|}
            if ! got="$(_af_select_behind_tui "$model" "$1" "$2" "$3" "$4" "$5")"; then
                _af_fail "af_select '$2' from session $1 of $3 (window $4, busy row $5) against a '$model' TUI reported failure"
                return 1
            fi
            if [ "$got" != "$2" ]; then
                _af_fail "af_select '$2' from session $1 of $3 (window $4, busy row $5) against a '$model' TUI returned while keys were still queued; the cursor settled on '$got'"
                return 1
            fi
        done
    done
}

# _expect_af_select_boundary — regression proof for #1759. af_select must
# evaluate its ready condition AFTER the final downward `j`, not only before it.
# Drive af_select against stubbed send/capture (no live TUI, no real sleeps) in
# a subshell so nothing leaks: a counter tracks `j` presses, and the row is
# display-selected (▾) throughout, but the instance verb appears ONLY once
# the count reaches 40 — exactly the loop boundary. The old loop pressed the 40th `j` and exited without a
# trailing capture, so it never saw the actionable frame and returned non-zero
# here; the fixed loop checks the post-`j` state and returns 0.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_af_select_boundary() {
    (
        _AF_BOUNDARY_JCOUNT=0
        local verb="${1:-delete session}"
        # Stubs local to this subshell; the sourced af_select resolves them
        # dynamically when it calls them.
        af_ensure_nav() { :; }
        af_focus_tree() { return 0; }
        sleep() { :; }
        af_send() { [ "${1:-}" = j ] && _AF_BOUNDARY_JCOUNT=$((_AF_BOUNDARY_JCOUNT + 1)); return 0; }
        af_capture() {
            if [ "$_AF_BOUNDARY_JCOUNT" -ge 40 ]; then
                printf ' ▾ target\nn new · D %s · ? help · q quit\n' "$verb"
            else
                printf '%s\n' ' ▾ target' 'n new · ? help · q quit'
            fi
        }
        af_select target || return 1
        [ "$_AF_BOUNDARY_JCOUNT" -eq 40 ] || {
            _af_fail "af_select accepted display selection without the instance verb"
            return 1
        }
    )
}

# _expect_af_select_open_pane — regression proof for #1996. Scanning onto an
# instance that already has an open workspace pane auto-focuses that pane, which
# replaces the tree footer (removing 'D delete session') and stops the scan keys from
# driving the tree — so af_select used to exhaust its scan and report a false
# selection failure even though the instance WAS selected. Stubbed (no live TUI):
# a `j` counter flips the target to display-selected-with-pane-menu at the loop
# midpoint, and af_focus_tree restores the tree footer. The old af_select never
# saw 'D delete session' and failed; the fixed one detects the pane menu, re-focuses the
# tree, and finalizes. Until then the cursor rests on the session above the
# target, which is where af_select's k anchor leaves it in a real rail (#7197).
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_af_select_open_pane() {
    (
        _AF_OPENPANE_JCOUNT=0
        _AF_OPENPANE_FOCUS=tree
        af_ensure_nav() { :; }
        # Restoring tree focus clears the pane menu (as the real af_focus_tree does).
        af_focus_tree() { _AF_OPENPANE_FOCUS=tree; return 0; }
        sleep() { :; }
        af_send() {
            if [ "${1:-}" = j ]; then
                _AF_OPENPANE_JCOUNT=$((_AF_OPENPANE_JCOUNT + 1))
                [ "$_AF_OPENPANE_JCOUNT" -ge 5 ] && _AF_OPENPANE_FOCUS=pane
            fi
            return 0
        }
        af_capture() {
            if [ "$_AF_OPENPANE_JCOUNT" -lt 5 ]; then
                printf '%s\n' ' ▾ above' ' ▸ target' 'n new · D delete session · ? help · q quit'
            elif [ "$_AF_OPENPANE_FOCUS" = pane ]; then
                printf '%s\n' ' ▸ above' ' ▾ target' '← prev pane · → next pane · s open pane · x hide pane · ? help · q quit'
            else
                printf '%s\n' ' ▸ above' ' ▾ target' 'n new · D delete session · ? help · q quit'
            fi
        }
        af_select target
    )
}

# _expect_attach_send_no_truncation — regression proof for #1995. In a
# full-screen attach, a bare `af_send_literal … ; af_send Enter` can let the
# Enter overtake a still-draining paste and execute a TRUNCATED command;
# af_send_line must wait for the whole line to echo before submitting. Stubbed
# (no live TUI): a file-backed counter reveals the pasted line ~8 chars per
# capture (drain latency), and Enter "executes" whatever is visible at that
# instant. First it proves the naive path truncates (so this stays a real
# regression proof), then proves af_send_line delivers the whole command.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_attach_send_no_truncation() {
    (
        local state target submitted
        state="$(mktemp "${TMPDIR:-/tmp}/af-1995.XXXXXX")" || return 1
        target='git status --short && echo ATTACH_OK'
        sleep() { :; }
        _vis_for() {
            local n="${1:-0}" reveal
            reveal=$(( n * 8 ))
            if [ "$reveal" -ge "${#target}" ]; then printf '%s' "$target"
            else printf '%s' "${target:0:$reveal}"; fi
        }
        af_capture() {
            local n; n="$(cat "$state" 2>/dev/null || echo 0)"; n=$(( n + 1 ))
            printf '%s' "$n" > "$state"
            printf 'dev@host:~/sandbox/mock-repo$ %s\n' "$(_vis_for "$n")"
        }
        af_send_literal() { printf '0' > "$state"; return 0; }
        # ctrl-u wipes the input line, exactly as readline does — af_send_line
        # clears before each paste (#2147), and a stub that ignored the clear
        # would leave the previous attempt's text on screen and confirm it.
        af_send() {
            case "${1:-}" in
                Enter) submitted="$(_vis_for "$(cat "$state" 2>/dev/null || echo 0)")" ;;
                C-u)   printf '0' > "$state" ;;
            esac
            return 0
        }

        # 1. The naive sequence must truncate here, or the stub isn't reproducing
        #    the race and the pass below would be meaningless.
        printf '0' > "$state"; submitted='<none>'
        af_send_literal "$target"; af_send Enter
        if [ "$submitted" = "$target" ]; then
            rm -f "$state"
            _af_fail "#1995 stub did not reproduce truncation (naive path submitted the full line)"
            return 1
        fi

        # 2. af_send_line waits for the whole line before Enter, so it submits it intact.
        printf '0' > "$state"; submitted='<none>'
        af_send_line "$target" 3
        rm -f "$state"
        if [ "$submitted" = "$target" ]; then
            return 0
        fi
        _af_fail "#1995: af_send_line submitted a TRUNCATED command: [$submitted]"
        return 1
    )
}

# _expect_short_command_delivery_waits — regression proof for the SHORT-command
# hole in the #1995 fix, now expressed against the whole-line matcher (#2147).
#
# The original hole was in _af_delivery_tail: a bare `${ws: -24}` evaluates to
# the EMPTY string whenever the command is shorter than 24 characters (bash does
# not clamp to the whole string), and an empty tail satisfied the matcher's
# `[ -z "$tail" ]` short-circuit — so af_send_line returned WITHOUT waiting for
# most real commands ('git status', 'ls -la', 'make'). Matching the WHOLE text
# removes the tail, and with it the short-command special case: there is no
# length below which the matcher stops looking at anything. This pins the
# BEHAVIOUR that hole broke, so it stays locked however the matcher is written.
#
# Both polarities, because either alone is satisfiable by a broken matcher: one
# that always fails passes the negative, one that always succeeds passes the
# positive.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_short_command_delivery_waits() {
    (
        local short='git status' rc=0

        # 1. NEGATIVE — a screen that never echoes the command must never
        #    confirm. Reporting success here is the bug: delivery "confirmed"
        #    for a paste that never arrived.
        af_capture() { printf '%s\n' 'dev@host:~/sandbox/mock-repo$ '; }
        _af_wait_for_line_echo "$short" 1 >/dev/null 2>&1 || rc=$?
        if [ "$rc" -eq 0 ]; then
            _af_fail "#1995: _af_wait_for_line_echo reported success for a short command that never echoed"
            return 1
        fi

        # 2. POSITIVE — once the short command IS echoed it must confirm, or the
        #    negative above would also pass on a matcher that never matches.
        af_capture() { printf '%s\n' 'dev@host:~/sandbox/mock-repo$ git status'; }
        if ! _af_wait_for_line_echo "$short" 1 >/dev/null 2>&1; then
            _af_fail "#1995: _af_wait_for_line_echo failed to confirm a short command that IS fully echoed"
            return 1
        fi
        return 0
    )
}

# _expect_partial_middle_not_confirmed — the assumption #2147 broke. The old
# matcher checked a 24-character TAIL of the line, on the theory that the only
# way a paste can be incomplete is a racing Enter chopping its END. The
# full-screen attach path falsifies that: whole INTERIOR chunks go missing while
# the tail lands (reproduced live — a 128-char line arrived as chunks 1, 2 and 4,
# with chunk 3 dropped), and a tail-only check happily confirms that mangled
# line, so af_send_line submits a command the user never wrote.
#
# The stub is that live shape: the screen holds the line's first half and its
# last quarter, with a 32-byte middle chunk missing. The tail is fully present,
# so a tail matcher returns 0 here; the whole-line matcher must not.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_partial_middle_not_confirmed() {
    (
        local target mangled tail_ws mangled_ws rc=0
        target='sed -i "/first item/a ./todo.sh done 1" test.sh && echo tests-edited-2147'
        # Drop 20 characters out of the MIDDLE, keep the rest — including the
        # whole tail window — verbatim.
        mangled="${target:0:20}${target:40}"
        af_capture() { printf 'dev@host:~/sandbox/mock-repo$ %s\n' "$mangled"; }

        # Premise: the old 24-character tail check would still PASS on this
        # screen. Without that, the case proves nothing about tail matching —
        # it would just be another "incomplete line" the old code also caught.
        tail_ws="$(printf '%s' "$target" | tr -d '[:space:]')"; tail_ws="${tail_ws: -24}"
        mangled_ws="$(printf '%s' "$mangled" | tr -d '[:space:]')"
        if ! printf '%s' "$mangled_ws" | grep -Fq -- "$tail_ws"; then
            _af_fail "#2147 stub is not reproducing the shape: the mangled screen lost the TAIL too, so a tail matcher would have caught it"
            return 1
        fi

        _af_wait_for_line_echo "$target" 1 >/dev/null 2>&1 || rc=$?
        if [ "$rc" -eq 0 ]; then
            _af_fail "#2147: delivery was CONFIRMED for a line with a dropped middle chunk — af_send_line would submit a mangled command"
            return 1
        fi
        return 0
    )
}

# _expect_send_line_refuses_partial — the #2147 headline: af_send_line must not
# press Enter on a line it could not confirm.
#
# The old helper logged "submitting best-effort" and submitted anyway. That is
# strictly worse than failing: the live repro pasted a ~120-character QUOTED
# command, only its first 32 bytes landed, and submitting that prefix left bash
# in its `>` continuation prompt — after which every later scripted command
# became a continuation line and the whole scenario was driving a corrupted
# shell while reporting success.
#
# The stub makes the live drop permanent: the screen only ever shows the first 32
# bytes, on every attempt. Three things are asserted, and the first is the one
# that matters — no Enter is EVER sent. A helper that returns non-zero but has
# already submitted has still wrecked the session.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_send_line_refuses_partial() {
    (
        local target enters=0 cleared=0 rc=0
        target='sed -i '"'"'/\.\/todo.sh | grep -q "first item"/a ./todo.sh done 1'"'"' test.sh && echo tests-edited'
        # The real clock and the real poll sleep are used deliberately. _af_now is
        # called as `$(_af_now)`, i.e. in a SUBSHELL, so a counter-in-a-variable
        # clock stub can never advance and the wait loop spins forever; and
        # stubbing sleep against a real clock busy-forks for the whole timeout.
        # A 1s budget over 2 attempts keeps this at ~2s.
        af_capture() { printf 'dev@host:~/sandbox/mock-repo$ %s\n' "${target:0:32}"; }
        af_send_literal() { return 0; }
        af_send() {
            case "${1:-}" in
                Enter) enters=$(( enters + 1 )) ;;
                C-u)   cleared=$(( cleared + 1 )) ;;
            esac
            return 0
        }

        AF_DRIVER_SEND_LINE_ATTEMPTS=2
        af_send_line "$target" 1 >/dev/null 2>&1 || rc=$?

        if [ "$enters" -ne 0 ]; then
            _af_fail "#2147: af_send_line SUBMITTED an unconfirmed partial line (${enters} Enter(s)) — that is what corrupts the attached shell"
            return 1
        fi
        if [ "$rc" -eq 0 ]; then
            _af_fail "#2147: af_send_line reported SUCCESS for a line that only ever landed as a 32-byte prefix"
            return 1
        fi
        if [ "$cleared" -eq 0 ]; then
            _af_fail "#2147: af_send_line gave up without clearing the partial line, leaving an unbalanced fragment on the prompt"
            return 1
        fi
        return 0
    )
}

# --- #1884/#1885 multi-tab pane cycling ---
# The tab-cycling play-test that found #1884/#1885/#1886: on one instance with
# several tabs, a pane-focused number key (1-9) jumps THAT pane, and the pane
# layer keys on the FOCUSED PANE + the STABLE TAB ID rather than the tree's
# active tab. These helpers drive that flow end to end with per-tab content
# markers so the rendered tab is unambiguous (shell tabs all render "Terminal").

# _cycle_plant <tabnum> <marker> — pane-focused jump to tab <tabnum> (#1885),
# then type a unique marker into that tab's shell so later jumps can tell the
# tabs apart by content. Precondition: a pane is focused.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_cycle_plant() {
    local tabnum="$1" marker="$2"
    af_ensure_nav
    af_send "$tabnum"                     # pane-focused jump to tab N
    af_enter_interactive || return 1
    af_send_to_pane "echo $marker"
    af_wait_for "$marker" 10 "tab $tabnum planted $marker" || return 1
    af_exit_interactive || return 1
}

# _expect_cycle_jumps_land — plant markers in tabs 2 and 3, then prove a
# pane-focused number jump LANDS on the addressed tab and STAYS there: the pane
# renders that tab's own marker, never the other tab's (the #1885 repaint
# symptom — "press 4, see tab 2"). Precondition: cycle selected, a pane focused,
# tabs = agent + shell + shell-2.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_cycle_jumps_land() {
    _cycle_plant 2 AF_CYCLE_T2 || return 1
    _cycle_plant 3 AF_CYCLE_T3 || return 1

    af_ensure_nav
    af_send 2
    af_wait_for 'AF_CYCLE_T2' 10 'pane jump to tab 2 shows the shell marker' || return 1
    af_refute_screen 'AF_CYCLE_T3' 'tab-2 jump must NOT render shell-2 (no repaint #1885)' || return 1

    af_send 3
    af_wait_for 'AF_CYCLE_T3' 10 'pane jump to tab 3 shows the shell-2 marker' || return 1
    af_refute_screen 'AF_CYCLE_T2' 'tab-3 jump must NOT render shell (no repaint #1885)' || return 1
}

# _expect_cycle_w_closes_viewed — the #1884 destructive divergence: the tree's
# active tab is shell-2 (last created), but the FOCUSED pane is jumped to shell.
# Confirmed w must delete the tab the user is VIEWING (shell), leaving shell-2 — not the
# tree's active tab. Verified by content: after w then y, tab 2 is now shell-2 (its
# marker), and shell's marker is gone. The old bug closed shell-2 and left shell
# here, which the refute would catch.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_cycle_w_closes_viewed() {
    # Pane-focused jump to shell (tab 2); the tree's active tab stays shell-2.
    af_ensure_nav
    af_send 2
    af_wait_for 'AF_CYCLE_T2' 10 'pane viewing shell (tab 2) before close' || return 1

    local before; before="$(_af_tab_count)"
    # Keep pane focus: af_close_tab would focus the tree and change this target.
    af_send w || return 1                  # asks about the VIEWED tab (#1884)
    _af_confirm_tab_delete || return 1
    _af_wait_tab_deleted "$before" || return 1

    # Reopen a pane and land on tab 2: it must now be shell-2 (its marker), proof
    # that confirmed w deleted the VIEWED shell tab and left shell-2 alive.
    af_ensure_nav
    af_focus_tree || return 1
    af_open_pane || return 1
    af_send 2
    af_wait_for 'AF_CYCLE_T3' 10 'surviving tab 2 is shell-2 — confirmed w deleted the VIEWED tab (#1884)' || return 1
    af_refute_screen 'AF_CYCLE_T2' 'the viewed shell tab was closed, so its marker is gone' || return 1
}

# _expect_live_attach_send_line — the LIVE half of #2147, and the reason the
# stub above is not enough on its own. The #1995 case is a deterministic stub
# proof, and it stayed green while the real 80x24 attach path mis-drove every
# day: only a driver talking to a real attach can show that a ~120-character
# quoted command actually arrives whole and RUNS.
#
# Shaped to reproduce the drop rather than dodge it. The paste goes in
# immediately after af_attach, which is where the loss concentrates (the first
# paste after an attach truncated on 3 of 3 live attempts with no added settle,
# versus intermittently later), so af_send_line's clear-and-re-paste recovery is
# exercised on nearly every run rather than only when unlucky.
#
# The asserted marker is COMPUTED by the command (arithmetic expansion), so
# AF_2147_9182 can appear ONLY in the command's OUTPUT — the echoed input line
# shows the literal $((9000+182)). A shell that echoed the line but never ran it
# therefore fails here. Single quotes are REQUIRED so the arithmetic reaches the
# attached shell unexpanded.
#
# The refute is the corruption check proper: an unbalanced quote from a
# submitted prefix leaves bash in its `>` continuation prompt, which is the
# state that swallowed every subsequent command in the #2147 report.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
# shellcheck disable=SC2016
_expect_live_attach_send_line() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS" rc=0
    # shellcheck disable=SC2016
    local cmd='printf "%s\n" "af-2147-alpha-bravo-charlie-delta-echo" | grep -q "charlie" && echo AF_2147_$((9000+182))'

    af_resize 80 24 || return 1
    if af_select beta && af_attach; then
        af_send_line "$cmd" || rc=$?
        if [ "$rc" -eq 0 ]; then
            af_wait_for 'AF_2147_9182([^0-9]|$)' 15 'the WHOLE quoted line ran in the attached shell' || rc=$?
            af_refute_screen '^>' 'attached shell is NOT stuck in a quote-continuation prompt (#2147)' || rc=$?
        fi
        # shellcheck disable=SC2119  # af_detach's optional arg is for encoded keys
        af_detach || rc=1
    else
        rc=1
    fi

    af_resize "$saved_cols" "$saved_rows" || return 1
    return "$rc"
}

# _expect_scrolled_rail_reads_as_booted — regression proof for #2148, driven off
# stubbed captures (no live TUI) so all three polarities are deterministic.
#
# 1. POSITIVE: the exact first frame from the report — three sessions at 80x24
#    with a lower one restored, so the rail has scrolled `Sessions (N)` out of
#    the window and drew `▲ 2 more` in its place. af_boot waited 35s for the
#    header, never saw it, and reported a boot failure for a TUI that had booted
#    fine with every session alive.
# 2. NEGATIVE (not booted): a bare shell prompt must still time out. Without
#    this, "fix" the marker by matching anything and the boot gate becomes
#    decorative — it would report success for an af that never started.
# 3. NEGATIVE (pane text): a workspace pane printing "▲ 3 more" must NOT satisfy
#    the gate. The indicator is anchored to the sidebar's left edge, so only
#    leading whitespace may precede it; pane text always carries the sidebar
#    columns and a pane border ahead of it.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_scrolled_rail_reads_as_booted() {
    (
        # Real clock/sleep on purpose — see _expect_send_line_refuses_partial:
        # `$(_af_now)` is a subshell, so a variable-counter clock stub never
        # advances and the negative probes would spin forever. The positive
        # matches on its first capture; the two negatives cost 1s each.
        af_capture() {
            cat <<'SCREEN'
                      ╭────────────────────────────────────────╮
 Agent Factory        │ PREVIEW gamma · ◆ Agent                │
 ▲ 2 more             │dev@host:~/sandbox/mock-repo-gamma$     │
                      │                                        │
  ▸  beta          ●  │                                        │
     ⎇-dev/beta       │                                        │
                      │                                        │
  ▾  gamma         ●  │                                        │
     ⎇-dev/gamma      │                                        │
                      │                                        │
    └ 1 ◆ Agent *     │                                        │
                      ╰────────────────────────────────────────╯
     n new · D delete session │ t new tab · w del tab │ ? help · q quit
SCREEN
        }
        # Premise: the frame really is missing the header, or this is just
        # re-testing the case that always worked.
        if af_capture | grep -qE -- 'Sessions \('; then
            _af_fail "#2148 stub is not reproducing the shape: the scrolled frame still shows the Sessions header"
            return 1
        fi
        if ! af_wait_for "$_AF_RAIL_MARKER" 3 'scrolled rail reads as booted (#2148)' >/dev/null 2>&1; then
            _af_fail "#2148: a scrolled rail (▲ N more, header off-window) was not accepted as booted"
            return 1
        fi

        local rc=0
        af_capture() { printf '%s\n' 'dev@host:~/sandbox/mock-repo$ '; }
        af_wait_for "$_AF_RAIL_MARKER" 1 'not booted' >/dev/null 2>&1 || rc=$?
        if [ "$rc" -eq 0 ]; then
            _af_fail "#2148: the boot marker matched a bare shell prompt — the gate no longer proves af booted"
            return 1
        fi

        rc=0
        af_capture() {
            printf '%s\n' '  ▾  alpha        ●  │ $ cat rail.txt                     │'
            printf '%s\n' '     ⎇-dev/alpha     │ ▲ 3 more                           │'
        }
        af_wait_for "$_AF_RAIL_MARKER" 1 'pane text' >/dev/null 2>&1 || rc=$?
        if [ "$rc" -eq 0 ]; then
            _af_fail "#2148: pane output containing '▲ 3 more' satisfied the boot gate — the indicator is not anchored to the sidebar"
            return 1
        fi
        return 0
    )
}

# _af_cli_tab_slot <session> <tab-name> — print the 1-9 jump number of the
# session's tab named <tab-name>, read from the daemon rather than from the rail.
# `af sessions get` lists `.tabs` in tab-bar order (slot 0 is the agent tab; see
# `af sessions tab-reorder --index`), and the tree's jump numbers are that same
# order counted from 1 (ui/tree/labels.go TabLabels feeds both).
#
# The rail cannot be the source. At a short height it folds the selected
# session's later tabs into "▼ N more", and how many it folds depends on how many
# session rows earlier steps left behind. #7064 left one more session, so the
# #7061 step's tab row was never drawn and its wait for the row timed out on
# master. A step that reads its number here does not depend on any of that.
#
# It polls for up to 15s, in case `sessions get` lists the new tab later than
# `tab-create` returns. It stops early only on exactly one match.
# shellcheck disable=SC2317  # called from the #7037 and #7061 steps.
_af_cli_tab_slot() {
    local session="$1" tab="$2" bin slots count deadline
    bin="$(_af_resolve_bin)"
    deadline=$(( $(_af_now) + 15 ))
    while :; do
        slots="$(AGENT_FACTORY_HOME="$AGENT_FACTORY_HOME" "$bin" sessions get "$session" --repo "$AF_DRIVER_REPO" 2>/dev/null \
            | jq -r --arg t "$tab" '[.tabs[].name] | to_entries[] | select(.value == $t) | .key + 1')" || true
        count="$(printf '%s' "$slots" | grep -c . || true)"
        [ "$count" -eq 1 ] && break
        if [ "$(_af_now)" -ge "$deadline" ]; then
            _af_fail "expected exactly one tab named '$tab' in '$session' from af sessions get, found $count"
            return 1
        fi
        sleep "$AF_DRIVER_POLL"
    done
    if [ "$slots" -gt 9 ]; then
        _af_fail "tab '$tab' is slot $slots in '$session'; the 1-9 number keys cannot reach it"
        return 1
    fi
    printf '%s\n' "$slots"
}

# _af_jump_preview <slot> <tab-name> — with the tree focused, press <slot>'s
# number key until the screen shows <tab-name>'s transient preview header
# (`<session> · <tab> · preview`).
#
# The tab was created through the CLI, so the first press can reach the TUI
# before the TUI has the tab: the jump is checked against the TUI's own tab list
# (app/handle_tabs.go handleTabJump) and does nothing until the tab is in it. So
# the key is pressed again every 2s. A repeat is harmless: it names the same
# target, which only refreshes the preview, as the 100ms preview tick does. The
# header names the tab, so a slot that pointed at any other tab fails here
# instead of passing. The 25s budget covers both waits it replaces: 15s for the
# tab row and 10s for the preview.
# shellcheck disable=SC2317  # called from the #7037 and #7061 steps.
_af_jump_preview() {
    local slot="$1" header_re deadline next=0
    header_re="$(_af_regex_escape "$2").*· preview"
    deadline=$(( $(_af_now) + 25 ))
    while :; do
        if [ "$(_af_now)" -ge "$next" ]; then
            af_send "$slot"
            next=$(( $(_af_now) + 2 ))
        fi
        sleep "$AF_DRIVER_POLL"
        if af_capture | grep -qE -- "$header_re"; then
            return 0
        fi
        if [ "$(_af_now)" -ge "$deadline" ]; then
            _af_fail "number key $slot did not preview the '$2' tab within 25s"
            af_capture >&2
            return 1
        fi
    done
}

# _expect_altscreen_commit_renders — the LIVE half of #7037. A committed pane is a
# viewer: it keeps the tab's real size and crops it into its box (#4480). On the
# alternate screen a full-screen program parks its cursor wherever it likes —
# `watch` leaves it in the bottom-right corner, below three rows of content — and a
# crop anchored on that cursor showed only blank rows, so the pane stayed empty
# until something resized the tab.
#
# The program here enters the alternate screen, draws one marker row at the top,
# parks the cursor in the bottom-right corner and then idles. It never draws
# again, so the pane can show the marker only if binding the pane does — there is
# no later repaint to wait for. The tab is created through the CLI, which spawns it
# at tmux's default 80x24, and the TUI is shrunk first so the pane box is shorter
# than that: the crop is in play, as it was in the play-test that found this.
#
# The flow is the reported one: tree-focused number key → transient preview,
# then `S` commits it as a pane alongside. The preview is capture-backed and
# rendered the marker before the fix too, so it is asserted as the control. The
# commit's assertion settles past the live attachment's bind before it looks,
# because the new pane can show a capture for a moment before the live grid
# replaces it; the marker must then hold, not merely flash.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_altscreen_commit_renders() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS"
    local marker='AF_ALT_7037_TOP' bin script n header deadline rc=0
    bin="$(_af_resolve_bin)"
    mkdir -p "$AF_DRIVER_STATE_DIR" || return 1
    script="$AF_DRIVER_STATE_DIR/altscreen-idle.sh"
    # The marker lives only in the script, never in the tab's command line, so
    # nothing but the program's own screen can put it on the TUI.
    cat >"$script" <<'EOF' || return 1
#!/bin/sh
printf '\033[?1049h\033[2J\033[1;1HAF_ALT_7037_TOP idle alternate screen\033[999;999H'
exec sleep 100000
EOF
    if ! AGENT_FACTORY_HOME="$AGENT_FACTORY_HOME" "$bin" sessions tab-create cycle \
        --repo "$AF_DRIVER_REPO" --command "sh '$script'" --name altscreen >/dev/null; then
        _af_fail "af sessions tab-create could not add the alternate-screen tab"
        return 1
    fi

    af_resize "$saved_cols" 20 || return 1
    af_select cycle || rc=1
    if [ "$rc" -eq 0 ]; then
        # From the daemon, not the rail: the rail may fold this row (see above).
        n="$(_af_cli_tab_slot cycle altscreen)" || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_focus_tree || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        _af_jump_preview "$n" altscreen || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_wait_for "$marker" 10 'control: the capture-backed preview renders the program' || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_send S
        deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
        while :; do
            header="$(_af_pane_header_row)"
            if printf '%s\n' "$header" | grep -qE -- 'altscreen' \
                && ! printf '%s\n' "$header" | grep -qE -- 'preview'; then
                break
            fi
            if [ "$(_af_now)" -ge "$deadline" ]; then
                _af_fail "S did not commit the preview (pane headers: '$header')"
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi
    if [ "$rc" -eq 0 ]; then
        sleep 3   # past the live attachment's bind: see the comment above
        af_wait_for "$marker" 10 'the committed pane renders the alternate screen (#7037)' || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        deadline=$(( $(_af_now) + 2 ))
        while [ "$(_af_now)" -lt "$deadline" ]; do
            if ! af_capture | grep -qE -- "$marker"; then
                _af_fail 'the committed pane showed the alternate screen, then went blank (#7037)'
                af_capture >&2
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi
    if [ "$rc" -eq 0 ]; then
        printf '\n=== committed alternate-screen pane: %sx20 ===\n' "$saved_cols"
        af_capture
    fi

    af_resize "$saved_cols" "$saved_rows" || return 1
    return "$rc"
}

# _af_expect_dead_pane_holds <rows> — at a TUI height of <rows>, the open pane on
# the finished one-shot tab must show the program's output AND tmux's "Pane is
# dead" marker, and keep showing both: binding the pane is the only repaint a
# dead tab will ever get, so nothing later can fill in a blank (#7061).
# shellcheck disable=SC2317  # called from _expect_dead_tab_pane_renders.
_af_expect_dead_pane_holds() {
    local rows="$1" out_marker='AF_DEAD_7061_OUT' dead_marker='Pane is dead' deadline
    af_wait_for "$out_marker" 10 "the dead tab's pane shows its output at ${AF_DRIVER_COLS}x${rows} (#7061)" || return 1
    af_wait_for "$dead_marker" 10 "the dead tab's pane shows the 'Pane is dead' marker at ${AF_DRIVER_COLS}x${rows} (#7061)" || return 1
    deadline=$(( $(_af_now) + 2 ))
    while [ "$(_af_now)" -lt "$deadline" ]; do
        if ! af_capture | grep -qE -- "$out_marker" || ! af_capture | grep -qE -- "$dead_marker"; then
            _af_fail "the dead tab's pane showed its output and marker at ${AF_DRIVER_COLS}x${rows}, then lost them (#7061)"
            af_capture >&2
            return 1
        fi
        sleep "$AF_DRIVER_POLL"
    done
    printf '\n=== pane on a finished one-shot tab: %sx%s ===\n' "$AF_DRIVER_COLS" "$rows"
    af_capture
}

# _expect_dead_tab_pane_renders — #7061. A one-shot process tab whose command
# already exited when its pane is FIRST opened must show the command's last
# output and tmux's "Pane is dead" marker at once, with no scrolling or
# interaction. #5592 covered a tab that dies while it is being watched; the
# play-test found the pane blank when the tab died before anyone watched it.
#
# The command prints one line and exits, far under a screenful: tmux then pushes
# that line into history when it draws the marker (scroll up one row, draw on the
# last), so the output and the marker are a full pane height apart. The tab is
# created through the CLI, which spawns it at tmux's default 80x24, and the step
# waits until the daemon records the exit before the TUI looks at it. The flow
# is the reported one: tree-focused number key → transient preview, then `s`
# opens the tab as a pane. It is checked with the pane box shorter than the tab
# (the crop is in play), taller than it, and at the play-test's 80x24.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_dead_tab_pane_renders() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS"
    local bin script n header deadline rc=0
    bin="$(_af_resolve_bin)"
    mkdir -p "$AF_DRIVER_STATE_DIR" || return 1
    script="$AF_DRIVER_STATE_DIR/oneshot.sh"
    # The output marker lives only in the script, never in the tab's command
    # line, so nothing but the program's own output can put it on the TUI.
    cat >"$script" <<'EOF' || return 1
#!/bin/sh
printf 'AF_DEAD_7061_OUT one-shot finished\n'
EOF
    if ! AGENT_FACTORY_HOME="$AGENT_FACTORY_HOME" "$bin" sessions tab-create cycle \
        --repo "$AF_DRIVER_REPO" --command "sh '$script'" --name oneshot >/dev/null; then
        _af_fail "af sessions tab-create could not add the one-shot tab"
        return 1
    fi
    # Dead before the TUI ever binds a pane to it: the daemon has seen the exit.
    deadline=$(( $(_af_now) + 15 ))
    until AGENT_FACTORY_HOME="$AGENT_FACTORY_HOME" "$bin" sessions get cycle --repo "$AF_DRIVER_REPO" 2>/dev/null \
        | jq -e '.tabs[] | select(.name == "oneshot") | .exit.status_known == true' >/dev/null 2>&1; do
        if [ "$(_af_now)" -ge "$deadline" ]; then
            _af_fail 'the one-shot tab never reported a known exit status'
            return 1
        fi
        sleep "$AF_DRIVER_POLL"
    done

    af_resize "$saved_cols" 20 || return 1
    af_select cycle || rc=1
    if [ "$rc" -eq 0 ]; then
        # From the daemon, not the rail: this is the row #7064's extra session
        # folded into "▼ 2 more" at this height (see _af_cli_tab_slot).
        n="$(_af_cli_tab_slot cycle oneshot)" || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_focus_tree || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        _af_jump_preview "$n" oneshot || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_send s
        deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
        while :; do
            header="$(_af_pane_header_row)"
            if printf '%s\n' "$header" | grep -qE -- 'oneshot' \
                && ! printf '%s\n' "$header" | grep -qE -- 'preview'; then
                break
            fi
            if [ "$(_af_now)" -ge "$deadline" ]; then
                _af_fail "s did not open the one-shot tab as a pane (pane headers: '$header')"
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi
    if [ "$rc" -eq 0 ]; then
        sleep 3   # past the live attachment's bind, as in the #7037 step
        _af_expect_dead_pane_holds 20 || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        # A pane box taller than the tab's 24 rows: no crop at all.
        af_resize "$saved_cols" 40 || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        _af_expect_dead_pane_holds 40 || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        # The play-test's own geometry: an 80x24 TUI.
        af_resize 80 24 || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        _af_expect_dead_pane_holds 24 || rc=1
    fi

    af_resize "$saved_cols" "$saved_rows" || return 1
    return "$rc"
}

# _expect_dead_shell_tab_renders — #7944. A shell tab is the #7061 case with the
# respawn half cut away: its session ends for good when the shell exits, and
# before this fix nothing anywhere said so — the tree row kept " · open", the
# pane header had no marker, `sessions get` reported exit: null, and Enter put
# the pane in interactive mode where keystrokes silently vanished into the dead
# PTY. The flow is the reported one: open the tab as a pane, enter interactive
# mode, and type `exit` at the bash prompt — then every surface must read dead
# and Enter must refuse with the hint naming the w/t affordance.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_dead_shell_tab_renders() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS"
    local bin n header deadline rc=0
    bin="$(_af_resolve_bin)"
    if ! AGENT_FACTORY_HOME="$AGENT_FACTORY_HOME" "$bin" sessions tab-create cycle \
        --repo "$AF_DRIVER_REPO" --kind shell >/dev/null; then
        _af_fail "af sessions tab-create could not add the shell tab"
        return 1
    fi

    af_resize "$saved_cols" 20 || return 1
    af_select cycle || rc=1
    if [ "$rc" -eq 0 ]; then
        n="$(_af_cli_tab_slot cycle shell)" || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_focus_tree || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        # The pane header shows the tab's DISPLAY label — "Terminal" for the
        # canonical "shell" name the CLI roster reports.
        _af_jump_preview "$n" Terminal || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        af_send s
        deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
        while :; do
            header="$(_af_pane_header_row)"
            if printf '%s\n' "$header" | grep -qE -- 'shell|Terminal' \
                && ! printf '%s\n' "$header" | grep -qE -- 'preview'; then
                break
            fi
            if [ "$(_af_now)" -ge "$deadline" ]; then
                _af_fail "s did not open the shell tab as a pane (pane headers: '$header')"
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi
    if [ "$rc" -eq 0 ]; then
        af_enter_interactive || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        # The reported repro is Ctrl-D; `exit` is the same death one keystroke
        # earlier and needs no eof-binding assumption.
        af_send_to_pane exit || rc=1
    fi
    if [ "$rc" -eq 0 ]; then
        # The daemon stamps the exit on its next probe pass (async — a
        # shell's session is gone outright, so the evidence is a
        # strict-probe-proven absence, and `exit` carries no status). Select the
        # dead tab by name — the step created exactly the "shell" tab, and a
        # positional select would silently pass on the wrong row.
        deadline=$(( $(_af_now) + 15 ))
        until AGENT_FACTORY_HOME="$AGENT_FACTORY_HOME" "$bin" sessions get cycle --repo "$AF_DRIVER_REPO" 2>/dev/null \
            | jq -e '.tabs[] | select(.name == "shell") | .exit != null' >/dev/null 2>&1; do
            if [ "$(_af_now)" -ge "$deadline" ]; then
                _af_fail 'the dead shell tab never reported a stamped exit'
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi
    if [ "$rc" -eq 0 ]; then
        # Nav mode must come back on its own: a pane whose PTY is gone cannot
        # stay interactive. Grow the TUI so the dead tab's row is unfolded —
        # at 20 rows cycle's tabs collapse into "▼ N more" — then the tree
        # row and the header both read dead.
        af_resize "$saved_cols" 40 || rc=1
        deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
        while [ "$rc" -eq 0 ]; do
            # The tree ROW is what must read dead — anchor on the ├/└
            # connector so the pane header's own "Terminal · dead" can't
            # satisfy the first half. The label may render truncated
            # ("Termin… · dead"), so match the name loosely.
            if af_capture | grep -qE -- '[├└].*Termin.*· dead' \
                && _af_pane_header_row | grep -qE -- '· dead'; then
                break
            fi
            if [ "$(_af_now)" -ge "$deadline" ]; then
                _af_fail "the dead shell tab never read dead in the tree row and pane header"
                af_capture >&2
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi
    if [ "$rc" -eq 0 ]; then
        # Enter must refuse with the hint that names the existing respawn
        # affordance — no interactive mode swallowing keystrokes into a dead
        # PTY. The invariant drops interactive mode a poll or two after the
        # stamp lands, so Enter is retried: while the mode still holds the
        # key forwards harmlessly into the dead pane; once nav is back the
        # guard fires the hint.
        deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
        local next_enter=0
        while :; do
            if [ "$(_af_now)" -ge "$next_enter" ]; then
                af_send Enter
                next_enter=$(( $(_af_now) + 3 ))
            fi
            # The guard's own hint, verbatim — "is dead" alone would match
            # tmux's "Pane is dead" banner wherever it renders.
            if af_capture | grep -qE -- 'press w to close it, then t for a new one'; then
                break
            fi
            if [ "$(_af_now)" -ge "$deadline" ]; then
                _af_fail "Enter on the dead shell tab never refused with the respawn hint"
                af_capture >&2
                rc=1
                break
            fi
            sleep "$AF_DRIVER_POLL"
        done
    fi

    af_resize "$saved_cols" "$saved_rows" || return 1
    return "$rc"
}

# _expect_scrolled_rail_relaunch — the LIVE half of #2148. At 80x24, seed
# enough sessions for the current row density and select the last: the rail scrolls,
# the header is gone, and the boot gate has to read the frame as booted anyway.
# af_relaunch shares af_boot's gate, so this drives the real thing end to end.
#
# The premise is asserted AFTER the relaunch rather than assumed: if the rail
# happened NOT to scroll, the relaunch would pass on unfixed code too and this
# step would be quietly vacuous.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_scrolled_rail_relaunch() {
    local saved_cols="$AF_DRIVER_COLS" saved_rows="$AF_DRIVER_ROWS" rc=0

    af_resize 80 24 || return 1
    # Compact rows can fit the original three-session fixture without scrolling.
    # Grow the fixture until it establishes the premise, with a bounded cap.
    local last=cycle n cap
    af_select "$last" || return 1
    for n in $(seq 1 10); do
        if af_capture | grep -qE -- '^[[:space:]]*▲ [0-9]+ more'; then
            break
        fi
        last="scroll-$n"
        af_new_instance "$last" || return 1
        af_select "$last" || return 1
    done
    if af_select "$last"; then
        printf '\n=== scrolled rail before relaunch: 80x24 (%s) ===\n' "$last"
        af_capture
        af_relaunch || rc=$?
        if [ "$rc" -eq 0 ]; then
            cap="$(af_capture)"
            if ! printf '%s\n' "$cap" | grep -qE -- '^[[:space:]]*▲ [0-9]+ more'; then
                _af_log "#2148 premise not met: the 80x24 rail did NOT scroll, so this step proves nothing"
                printf '%s\n' "$cap" >&2
                rc=1
            elif printf '%s\n' "$cap" | grep -qE -- 'Sessions \('; then
                _af_log "#2148 premise not met: the header is still visible, so the old gate would have passed too"
                printf '%s\n' "$cap" >&2
                rc=1
            else
                printf '\n=== scrolled rail after relaunch: 80x24 ===\n'
                printf '%s\n' "$cap"
            fi
        fi
    else
        rc=1
    fi

    af_resize "$saved_cols" "$saved_rows" || return 1
    return "$rc"
}

# _seed_config_editor_start_value makes the live-apply transition non-vacuous
# even when scripts/testbox.sh reuses a pinned AF_SELFTEST_NAME. The sandbox
# reset intentionally preserves config.toml, so a previous run otherwise leaves
# codex active before the editor writes codex again. This command runs after the
# reset killed the sandbox daemon and the apply poke is non-spawning; the
# daemon therefore boots from claude, then the editor must transition it to
# codex for the live ListPrograms readback below to pass.
# shellcheck disable=SC2317  # dispatched indirectly via step().
_seed_config_editor_start_value() {
    (cd / && af config set default_program claude >/dev/null) || return 1
    grep -q "default_program = 'claude'" "$AGENT_FACTORY_HOME/config.toml" || {
        printf 'could not seed default_program = claude before daemon boot:\n'
        cat "$AGENT_FACTORY_HOME/config.toml"
        return 1
    }
}

printf '=== tui-driver self-test (#1161) ===\n'
printf 'session=%s size=%sx%s home=%s\n' \
    "$AF_DRIVER_SESSION" "$AF_DRIVER_COLS" "$AF_DRIVER_ROWS" "$AGENT_FACTORY_HOME"
SELFTEST_BASE_COLS="$AF_DRIVER_COLS"
SELFTEST_BASE_ROWS="$AF_DRIVER_ROWS"

# Start from a clean slate so the run is deterministic even in a reused
# container (scoped to the sandbox; fails closed on a non-sandbox home).
step "tab deletion requires confirmation (#4017/#4054)" _expect_tab_delete_consent
step "af_send_to_pane types each line verbatim (#8635)" _expect_send_to_pane_verbatim
step "config close returns only on proof the editor is gone (#6750)" _expect_close_config_really_closes
step "literal plus (#4037)" _expect_regex_escape_literal 'a+b' 'ab'
step "literal dot (#4037)" _expect_regex_escape_literal 'x.y' 'xay'
step "literal brackets (#4037)" _expect_regex_escape_literal '[tag]' 't'
step "literal alternation (#4037)" _expect_regex_escape_literal 'a|b' 'a'
# shellcheck disable=SC2016
step "literal dollar (#4037)" _expect_regex_escape_literal '$HOME' 'HOME'
step "literal backslash (#4037)" _expect_regex_escape_literal 'path\title' 'pathtitle'
# shellcheck disable=SC1003  # the literal intentionally ends with a backslash.
step "all ERE metacharacters (#4037)" _expect_regex_escape_literal '.[](){}*+?^$|\' 'unrelated'

step "task frame accepts an earlier top corner in the rail" _expect_tasks_frame_after_rail_corner '  project╭name     ' '  project-name     '
step "task frame accepts an earlier bottom corner in the rail" _expect_tasks_frame_after_rail_corner '  project-name     ' '  project╰name     '
step "task frame accepts earlier rail corners on both edges" _expect_tasks_frame_after_rail_corner '  project╭name     ' '  project╰name     '

step "task frame beside a foreign same-row box retains its own geometry" _expect_tasks_frame_beside_foreign_box

step "af_select leaves an already actionable selection in place (#4056)" _expect_af_select_already_selected
step "af_select settles on its target when the TUI lags its keys (#7197)" _expect_af_select_survives_a_lagging_tui
step "af_select rejects delete-session text in a pane (#4055 review)" _expect_af_select_ignores_pane_verb "delete session"
step "af_select rejects legacy kill text in a pane (#4055 review)" _expect_af_select_ignores_pane_verb "kill"

step "a fresh shell models the live window, not the launch defaults (#7669)" _expect_geometry_syncs_from_live_window
step "no live session keeps the 100x30 launch defaults (#7669)" _expect_geometry_defaults_without_session
step "a later shell models the size af_resize left (#7669)"  _expect_geometry_follows_resize_across_shells
step "an export-time pin still chooses the launch size (#7669)" _expect_geometry_launch_pin_wins_boot

step "reset sandbox to a clean state"                       af_reset_sandbox
step "seed a non-codex default before daemon boot"           _seed_config_editor_start_value
# af_boot routes launch geometry through af_resize, which verifies the window
# actually took the requested size — so a green boot is also positive proof
# af_resize works (#1174 item 2 / #1201).
step "boot af at ${AF_DRIVER_COLS}x${AF_DRIVER_ROWS}"        af_boot
step "empty task dialog over empty workspace opens and closes once" _expect_empty_tasks_over_empty_workspace
step "af_resize fails loudly on an impossible resize"       _expect_resize_rejected
# --- #2148 regression: the boot gate must survive a scrolled rail ---
# The `Sessions (N)` header is the rail's first windowed ROW, not chrome, so a
# scrolled rail hides it behind `▲ N more` and a header-only gate false-times-out
# on a TUI that booted fine. Deterministic stub proof — both polarities.
step "a scrolled rail still reads as booted (#2148)"        _expect_scrolled_rail_reads_as_booted
step "create instance 'alpha'"                              af_new_instance alpha

# --- #1174 item 1 / #1199 regression: the SINGLE-instance false positive ---
# With exactly one instance the row auto-display-selects (sticky ▾) while the
# tree cursor still sits on the section header — so GetSelectedInstance() is
# nil and cursor-driven verbs (o/D) silently NO-OP even though the row LOOKS
# selected. The old af_select returned on iteration 0 (▾ present) and a
# play-test could wrongly "pass". af_select now lands the cursor on an
# actionable tab row, so `o attach` MUST actually fire here. If the bug returns,
# either af_select fails (no 'D delete session') or af_attach times out waiting for the
# chrome to vanish.
step "select the SOLE instance alpha"                       af_select alpha
step "assert alpha display-selected (sole instance)"        af_expect_selected alpha
step "attach the SOLE instance (proves 'o' is NOT a no-op)" af_attach
step "detach from the single-instance attach"              af_detach
step "assert alpha survived the single-instance round trip"  af_expect_selected alpha

# #2479: the archive confirmation names the in-TUI restore key, not a shell command.
step "archive confirm names the restore key (#2479)"        _expect_archive_confirm_names_the_restore_key

step "create instance 'beta'"                               af_new_instance beta

# The #1156 failure, now two lines each.
step "select alpha"                                         af_select alpha
step "assert alpha is selected"                             af_expect_selected alpha
step "select beta"                                          af_select beta
step "assert beta is selected"                              af_expect_selected beta

# --- #7060 regression: the naming row keeps the selection through a taken title ---
# Type a prefix of an existing session's title, the exact title, then a free
# suffix, and submit. The exact match used to auto-expand the EXISTING alpha as
# if it were the selection; its tab row shifted the rail under the cursor, which
# committed the row above the naming row (▾ beta) and never came back, so the
# finished create landed unselected. While the form is open no session row may
# carry ▾; once the create is ready, the new session must.
#
# _af_wait_draft <title> <min-lines> waits for the frame that renders the draft:
# the naming row prints the bare title, so an exact match of an existing title
# shows on two rail lines. A drift commits in that same frame (the rail
# re-derives its rows when it paints), so the refute below reads it.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_af_wait_draft() {
    local re n deadline screen
    re="(^|[[:space:]])$(_af_regex_escape "$1")([[:space:]]|\$)"
    n="$2"
    deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
    while :; do
        screen="$(af_capture)"
        if [ "$(printf '%s\n' "$screen" | grep -cE -- "$re")" -ge "$n" ]; then
            return 0
        fi
        if [ "$(_af_now)" -ge "$deadline" ]; then
            _af_log "TIMEOUT waiting for the naming draft '$1' on $n line(s)"
            printf '%s\n' "$screen" >&2
            return 1
        fi
        sleep "$AF_DRIVER_POLL"
    done
}
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_naming_row_keeps_selection() {
    local drifted='▾[[:space:]]+(alpha|beta)([[:space:]]|$)'
    af_ensure_nav
    af_focus_tree || return 1
    af_send n
    af_wait_for 'submit name' "$AF_DRIVER_TIMEOUT" 'name prompt' || return 1
    af_send_literal alph
    _af_wait_draft alph 1 || return 1
    af_refute_screen "$drifted" 'prefix draft: no session row took the selection' || return 1
    af_send_literal a
    _af_wait_draft alpha 2 || return 1
    af_refute_screen "$drifted" 'exact-title draft: no session row took the selection' || return 1
    af_send_literal x
    _af_wait_draft alphax 1 || return 1
    af_refute_screen "$drifted" 'suffix draft: the selection came back to the form' || return 1
    af_send Enter
    af_wait_for 'alphax.*●' "$AF_DRIVER_TIMEOUT" "instance 'alphax' ready" || return 1
    af_expect_selected alphax || return 1
    af_refute_screen "$drifted" 'the create landed on the new session, not a neighbour'
}
step "naming row keeps the selection through a taken title (#7060)" _expect_naming_row_keeps_selection
# Later steps act on beta's tab; put the selection back where they expect it.
step "reselect beta after the #7060 create"                 af_select beta
step "assert beta is selected again"                        af_expect_selected beta

# --- #7551 regression: a verb sent with no settle after selection lands ---
# af_select returns once the screen shows the landed selection — but the
# TUI's own queue can still be settling behind it, and a snapshot reconcile
# landing in that window used to drop the verb or point it at a neighbour.
# The gesture is the assertion: send the verb the moment af_select returns,
# then read the confirmation — it must name the row the scan landed on, never
# nothing and never another session. All three dialogs are cancelled with `n`
# so no session is torn down.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_verb_after_select_names_row() {
    local verb="$1" target="$2" confirm_re="$3"
    af_select "$target" || return 1
    af_send "$verb"
    af_wait_for "$confirm_re" 10 "'$verb' confirmation on $target" || return 1
    af_send n
    af_wait_gone "$confirm_re" 10 "'$verb' confirmation on $target cancelled" || return 1
}
step "create instance 'hello-task'"                         af_new_instance hello-task
# The repro is a SCAN onto hello-task: anchor on alpha first so af_select
# walks several rows, then fire D the instant it returns.
step "anchor on alpha before the hello-task scan"           af_select alpha
step "verb D right after a j/k scan names the landed row (#7551)" \
    _expect_verb_after_select_names_row D hello-task 'Delete session "hello-task"'
step "verb a right after selecting alpha names it (#7551)" \
    _expect_verb_after_select_names_row a alpha 'Archive session "alpha"'
step "verb a right after selecting beta names it (#7551)" \
    _expect_verb_after_select_names_row a beta 'Archive session "beta"'
step "reselect beta after the #7551 rows"                   af_select beta

# --- #1759 regression: af_select must check AFTER the final scan step ---
# A row that only becomes actionable on the loop's boundary `j` used to be
# missed (false selection failure). Deterministic stub proof — no live TUI.
step "af_select evaluates the boundary step with delete session (#4054)" _expect_af_select_boundary "delete session"
step "af_select still accepts the legacy kill verb (#4054)"  _expect_af_select_boundary "kill"
step "af_select handles a target with an open pane (#1996)"  _expect_af_select_open_pane

# --- #1757/#3995 regressions: task-overlay context and run action ---
# A populated reopen may settle in list mode after a refresh or remain in the
# selected task's edit form. af_open_tasks syncs on the rounded dialog plus its
# pinned footer rather than a scrollable title or optional run action. Reveal
# secondary actions only in list mode, then retain #1757's assertion that the
# compact run action is discoverable.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_task_overlay_marker_context() {
    local pane foreign_modal list_modal compact_list_modal nested_edit footer_below no_footer_below glyph_footer_below glyph_no_footer_below scrolled_edit
    pane=$'┌────────────────────┐\n│ alpha · Terminal   │\n│ Tasks              │\n└────────────────────┘'
    if printf '%s\n' "$pane" | _af_tasks_overlay_visible; then
        _af_fail 'a bare Tasks line inside a workspace pane satisfied the task-overlay marker'
        return 1
    fi

    foreign_modal=$'        ╭────────────────────╮\n        │  Agent prompt      │\n        │  esc back          │\n        ╰────────────────────╯'
    if printf '%s\n' "$foreign_modal" | _af_tasks_overlay_visible; then
        _af_fail 'a foreign rounded dialog with an Esc footer satisfied the task-overlay marker'
        return 1
    fi

    list_modal=$'        ╭────────────────────╮\n        │                    │\n        │  Tasks             │\n        │  n new · esc back  │\n        │                    │\n        ╰────────────────────╯'
    if ! printf '%s\n' "$list_modal" | _af_tasks_overlay_visible; then
        _af_fail 'the rounded task dialog and its pinned list footer did not satisfy the marker'
        return 1
    fi

    local preceding_box mismatched_bottom
    preceding_box=$'╭────────╮\n│ output │\n╰────────╯\n│ n new · esc back │'
    if ! printf '%s\n%s\n' "$preceding_box" "$list_modal" | _af_tasks_overlay_visible; then
        _af_fail 'a footer-less rounded box above the real task dialog hid it'
        return 1
    fi
    mismatched_bottom=$'╭────────────────────╮\n│ n new · esc back │\n    ╰────────╯'
    if printf '%s\n' "$mismatched_bottom" | _af_tasks_overlay_visible; then
        _af_fail 'an unrelated bottom with different geometry satisfied the task marker'
        return 1
    fi

    local outside_footer hooks_modal
    outside_footer=$'╭───────╮\n│ agent │ n new · esc back │\n╰───────╯'
    if printf '%s\n' "$outside_footer" | _af_tasks_overlay_visible; then
        _af_fail 'task-like text outside the candidate frame satisfied the marker'
        return 1
    fi
    hooks_modal=$'╭────────────────────────────────────────────╮\n│ Post-worktree hooks                        │\n│ n add · enter edit · D delete · esc back    │\n╰────────────────────────────────────────────╯'
    if printf '%s\n' "$hooks_modal" | _af_tasks_overlay_visible; then
        _af_fail 'the hooks overlay footer satisfied the task marker'
        return 1
    fi

    local footer_with_top
    footer_with_top=$'╭────────────────────╮\n│  Tasks             │\n│  n new · esc back  │ ╭──╮\n╰────────────────────╯'
    if ! printf '%s\n' "$footer_with_top" | _af_tasks_overlay_visible; then
        _af_fail 'a pane top-edge fragment beside the footer hid the real task dialog'
        return 1
    fi

    local stray_corner
    stray_corner=$'╭ text  ╭────────────────────╮\n        │  Tasks             │\n        │  n new · esc back  │\n╰ text  ╰────────────────────╯'
    if ! printf '%s\n' "$stray_corner" | _af_tasks_overlay_visible; then
        _af_fail 'stray corner glyphs before the matched edges hid the task dialog'
        return 1
    fi

    local unavailable_editor
    unavailable_editor=$'╭────────────────────────────────────────────╮\n│ Cannot load tasks                          │\n│ tab fields · typing · esc back             │\n╰────────────────────────────────────────────╯'
    if ! printf '%s\n' "$unavailable_editor" | _af_tasks_overlay_visible; then
        _af_fail 'the unavailable editor live-key footer was not recognized'
        return 1
    fi

    local side_by_side
    side_by_side=$'╭───╮ ╭────────────────────╮\n│   │ │ Tasks              │\n│   │ │ n new · esc back   │\n╰───╯ ╰────────────────────╯'
    if ! printf '%s\n' "$side_by_side" | _af_tasks_overlay_visible; then
        _af_fail 'a complete foreign box left of the same-row task frame hid it'
        return 1
    fi

    local incomplete_enclosing
    incomplete_enclosing=$'╭────────────────────────────────────╮\n        ╭────────────────────╮\n        │ Tasks              │\n        │ n new · esc back   │\n        ╰────────────────────╯'
    if ! printf '%s\n' "$incomplete_enclosing" | _af_tasks_overlay_visible; then
        _af_fail 'an incomplete enclosing pane frame hid the completed task dialog'
        return 1
    fi

    local create_modal
    create_modal=$'╭────────────────────────────────────────────────────────────╮\n│New task                                                    │\n│tab/shift+tab fields · enter create · esc cancel · q quit   │\n╰────────────────────────────────────────────────────────────╯'
    if ! printf '%s\n' "$create_modal" | _af_tasks_overlay_visible; then
        _af_fail 'a task create form footer was not recognized'
        return 1
    fi
    create_modal=$'╭────────────────────────────────────────────────────────────╮\n│New task                                                    │\n│tab fields · enter · esc cancel · q quit                    │\n╰────────────────────────────────────────────────────────────╯'
    if ! printf '%s\n' "$create_modal" | _af_tasks_overlay_visible; then
        _af_fail 'a task create form footer was not recognized'
        return 1
    fi

    compact_list_modal=$'╭──────────────────────────────────────╮\n│                                      │\n│  enter edit · ? actions · esc        │\n│                                      │\n╰──────────────────────────────────────╯'
    if ! printf '%s\n' "$compact_list_modal" | _af_tasks_overlay_visible; then
        _af_fail 'the rounded task dialog and its compact list footer did not satisfy the marker'
        return 1
    fi

    # No title row here on purpose: the edit title is a marker of its own, and
    # this fixture must prove the OUTER footer survives the nested box.
    nested_edit=$'╭────────────────────────────────────────────╮\n│  Prompt: ╭────────╮                        │\n│          │ inner  │                        │\n│          ╰────────╯                        │\n│  tab next · esc list                       │\n╰────────────────────────────────────────────╯'
    if ! printf '%s\n' "$nested_edit" | _af_tasks_overlay_visible; then
        _af_fail 'a task prompt containing a rounded box displaced the outer frame marker'
        return 1
    fi

    footer_below=$'╭────────────────────╮\n│  Tasks             │\n│  n new · esc back  │\n╰────────────────────╯\n│ opened in new tab · esc to interrupt │'
    if ! printf '%s\n' "$footer_below" | _af_tasks_overlay_visible; then
        _af_fail 'footer-like pane output below the task frame rejected an open dialog'
        return 1
    fi

    no_footer_below=$'╭────────────────────╮\n│  Agent prompt      │\n╰────────────────────╯\n│ opened in new tab · esc to interrupt │'
    if printf '%s\n' "$no_footer_below" | _af_tasks_overlay_visible; then
        _af_fail 'footer-like pane output below a foreign frame satisfied the task marker'
        return 1
    fi

    glyph_footer_below=$'● agent  ╭────────────────────╮\n  shell  │  Tasks             │\n◆ beta   │  n new · esc back  │\n         ╰────────────────────╯\n│ opened in new tab · esc to interrupt │'
    if ! printf '%s\n' "$glyph_footer_below" | _af_tasks_overlay_visible; then
        _af_fail 'multibyte-prefix task frame with footer-like output below was rejected'
        return 1
    fi

    glyph_no_footer_below=$'● agent  ╭────────────────────╮\n  shell  │  Tasks             │\n◆ beta   │                    │\n         ╰────────────────────╯\n│ opened in new tab · esc to interrupt │'
    if printf '%s\n' "$glyph_no_footer_below" | _af_tasks_overlay_visible; then
        _af_fail 'multibyte-prefix frame with only footer-like output below was accepted'
        return 1
    fi

    scrolled_edit=$'╭────────────────────────────────────────────────────╮\n│  ↑ more                                            │\n│  Name: focused                                     │\n│  type to edit · tab next · esc list                │\n╰────────────────────────────────────────────────────╯'
    if ! printf '%s\n' "$scrolled_edit" | _af_tasks_overlay_visible; then
        _af_fail 'a windowed edit dialog without its title did not satisfy the pinned-footer marker'
        return 1
    fi
}

# --- #5538 (landed by #5549): the editor's action row is contextual and tiered ---
# The row compacts as the overlay narrows, and a compact tier need not say
# "x toggle", the fragment the recognizer used to key on: the live 40x10 step
# once timed out on master (CI run 40566933350) while every stub fixture above
# still passed, because they all carried footers the renderer no longer printed.
# Since #6400 a focused text field lists no verb at all, only
# "type to edit · tab next · esc list" and its shorter rungs. The fixtures below
# pin every rung of the ladder in ui/task_pane_edit.go, no TUI.

# _task_dialog_frame <inner-width> <row>... — a rounded dialog the way the tasks
# overlay paints one: a blank padding row above and below, two-cell gutters, and
# every row padded to <inner-width> CHARACTER columns. Padding is counted the way
# _af_tasks_dialog_has counts (a UTF-8 continuation byte belongs to the character
# before it), so →, × and · take one cell each even under the sandbox's C/POSIX
# locale, where ${#row} would count bytes and push the right border out.
# shellcheck disable=SC2317  # reached only via _expect_task_editor_footer_ladder.
_task_dialog_frame() {
    local inner="$1"
    shift
    printf '%s\n' "$@" | LC_ALL=C awk -v inner="$inner" '
        function cols(text) { gsub(/[\200-\277]/, "", text); return length(text) }
        function pad(n,    spaces) {
            spaces = ""
            while (n-- > 0) { spaces = spaces " " }
            return spaces
        }
        function rule(left, right,    line, i) {
            line = left
            for (i = 0; i < inner + 4; i++) { line = line "─" }
            return line right
        }
        function row(text) { return "│  " text pad(inner - cols(text)) "  │" }
        BEGIN { print rule("╭", "╮"); print row("") }
        { print row($0) }
        END { print row(""); print rule("╰", "╯") }
    '
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_task_editor_footer_ladder() {
    local frame footer

    # The 40x10 floor as CI captured it in that run, with the pinned row in its
    # #6400 wording: the editor opens on the Name text field, so the row names
    # only typing, tab and esc's destination.
    frame=$'╭──────────────────────────────────────╮\n│                                      │\n│  Edit task 3a6e4e3b                  │\n│                                      │\n│  Essentials                          │\n│  Name:    > selftest-task         …  │\n│    ↓ more                            │\n│  type to edit · tab next · esc list  │\n│                                      │\n╰──────────────────────────────────────╯'
    if ! printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
        _af_fail 'the compact task editor at the 40x10 floor was not recognized (#5549)'
        return 1
    fi

    # Footer path alone: no title row, as when the form scrolls it away at 80x10,
    # so only the pinned action row identifies the dialog. Every rung of
    # renderEditMode's ladder: the rungs a text stop shows, then the rungs a
    # selector or button stop shows.
    for footer in \
        'type to edit · tab next · esc list' \
        'tab next · esc list' \
        'esc list'; do
        frame="$(_task_dialog_frame 56 'Name:    > selftest-task' "$footer")"
        if ! printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
            _af_fail "the task editor footer '${footer}' was not recognized"
            printf '%s\n' "$frame" >&2
            return 1
        fi
    done
    for footer in \
        'r run now · [✓] x toggle · D delete · esc list' \
        'r run · [✓] x toggle · D del · esc list' \
        'r run · [✗] x toggle · D del · esc' \
        '[✓] x toggle · D delete · esc list' \
        '[✓] x toggle · D del · esc list' \
        '[✗] x toggle · D del · esc'; do
        frame="$(_task_dialog_frame 56 'Trigger: ▸ cron' "$footer")"
        if ! printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
            _af_fail "the task editor footer '${footer}' was not recognized"
            printf '%s\n' "$frame" >&2
            return 1
        fi
    done

    # Title path alone: the form is windowed but its id-bearing title is still in
    # view, so the dialog is recognized whatever the footer below it says.
    frame="$(_task_dialog_frame 40 'Edit task 3a6e4e3b' 'Essentials' 'Name:    > selftest-task')"
    if ! printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
        _af_fail 'a complete dialog showing the edit title was not recognized'
        return 1
    fi

    # The anchors must not leak. `esc list` is evidence only on a complete
    # rounded dialog's own row, at a word boundary...
    local square_pane outside_frame decoy
    square_pane=$'┌──────────────────────────────┐\n│ tab next · esc list          │\n└──────────────────────────────┘'
    if printf '%s\n' "$square_pane" | _af_tasks_overlay_visible; then
        _af_fail 'esc list inside a square-cornered pane satisfied the task-overlay marker'
        return 1
    fi
    outside_frame=$'╭───────╮\n│ agent │ tab next · esc list │\n╰───────╯'
    if printf '%s\n' "$outside_frame" | _af_tasks_overlay_visible; then
        _af_fail 'esc list outside the candidate frame satisfied the task-overlay marker'
        return 1
    fi
    frame="$(_task_dialog_frame 40 'Name:    > selftest-task' 'see desc list')"
    if printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
        _af_fail 'a word ending in esc list satisfied the task-overlay marker'
        return 1
    fi
    # ...and the title must carry the task id the editor prints, in a rounded
    # frame: prose that merely says "Edit task" is not the dialog.
    decoy=$'┌──────────────────────────────┐\n│  Edit task 3a6e4e3b          │\n└──────────────────────────────┘'
    if printf '%s\n' "$decoy" | _af_tasks_overlay_visible; then
        _af_fail 'an edit title inside a square-cornered pane satisfied the task-overlay marker'
        return 1
    fi
    frame="$(_task_dialog_frame 40 'Edit task' 'Name:    > selftest-task')"
    if printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
        _af_fail 'an Edit task line with no task id satisfied the task-overlay marker'
        return 1
    fi
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
# #6017: at the 40x10 floor the task LIST's footer is clipped to
# "r run now · x toggle · D delete · ? bac…", so the footer-anchored marker misses
# it and a still-open list read as "closed". The titled list must count as an open
# task dialog, and af_assert_no_overlay must refuse a view it holds.
_expect_clipped_list_counts_as_open() {
    local frame
    frame="$(_task_dialog_frame 34 'Tasks' '▸ [✓] selftest-task' 'r run now · x toggle · D delete · ? bac…')"
    if printf '%s\n' "$frame" | _af_tasks_overlay_visible; then
        _af_fail 'premise: the clipped list footer is expected to MISS the footer marker'
        return 1
    fi
    if ! printf '%s\n' "$frame" | _af_task_dialog_open; then
        _af_fail 'a titled task list with a clipped footer was not recognized as open (#6017)'
        printf '%s\n' "$frame" >&2
        return 1
    fi
    local square
    square=$'┌──────────────────────────────┐\n│ Tasks                        │\n└──────────────────────────────┘'
    if printf '%s\n' "$square" | _af_task_dialog_open; then
        _af_fail 'a square-cornered pane saying Tasks counted as an open task dialog'
        return 1
    fi
}

# #4048 explicitly tests list-to-editor entry. A populated #4006 reopen can
# already be editing, so establish list mode before that Enter step.
# shellcheck disable=SC2317
_open_tasks_list_for_selftest() {
    af_open_tasks || return 1
    if ! af_capture | _af_tasks_list_visible; then
        af_send Escape
    fi
    af_wait_for "$_AF_TASKS_LIST_TITLE" 10 'task list'
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_task_run_action() {
    local screen
    screen="$(af_capture)"
    if _af_tasks_list_visible <<<"$screen"; then
        af_send '?'
    elif ! grep -qE -- "$_AF_TASKS_RUN_HINT" <<<"$screen"; then
        # The editor opens on Name, a text field, whose footer lists no verb
        # (#6400). The run action shows from the Trigger selector, one Tab on.
        af_send Tab
    fi
    af_wait_for "$_AF_TASKS_RUN_HINT" "$AF_DRIVER_TIMEOUT" 'task-overlay run action' || return 1
    af_assert_screen "$_AF_TASKS_RUN_HINT" 'task-overlay run action'
}

# #6400: the editor opens on Name, and a text field's footer lists no verb key,
# because r, x and D type into it there. The play-test pressed the "r run now"
# that the Name footer used to show and renamed the task. Wait for the
# text-stop footer first, so the refute reads the painted editor rather than a
# frame from before it opened.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_task_editor_name_footer_has_no_verb() {
    af_wait_for "$_AF_TASKS_TEXT_STOP_HINT" "$AF_DRIVER_TIMEOUT" 'task editor text-stop footer' || return 1
    af_refute_screen "$_AF_TASKS_RUN_HINT" 'a run verb on the Name field footer (#6400)'
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_task_edit_title_scrolled() {
    local screen
    screen="$(af_capture)"
    if grep -qE -- 'Edit task[[:space:]][^[:space:]]+' <<<"$screen"; then
        _af_fail '80x10 still shows the edit title, so the footer-only premise was not reached'
        return 1
    fi
    if ! _af_tasks_overlay_visible <<<"$screen"; then
        _af_fail 'the open 80x10 edit dialog was not recognized after its title scrolled away'
        return 1
    fi
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_task_overlay_closed() {
    local screen
    screen="$(af_capture)"
    # Either signal: at 40x10 the list's clipped footer misses the footer marker,
    # so a footer-only check passed while the list was still open (#6017).
    if _af_task_dialog_open <<<"$screen"; then
        _af_fail 'the compact task overlay remained visible after af_close_tasks'
        printf '%s\n' "$screen" >&2
        return 1
    fi
    af_assert_no_overlay 'at 40x10 after closing the task overlay'
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
# _expect_config_editor_writes — the config editor's end-to-end flow against the
# sandbox's throwaway AF home: open it, assert it rendered a tier-1 key FROM THE
# MANIFEST, edit a value through the real write path, and assert the editor
# echoed the write AND surfaced the per-key effect returned by that write.
#
# default_program is applied to the running daemon in place (#2480), so this
# acceptance path must confirm that the new value is live now and must not
# resurrect the obsolete instruction to restart the daemon (#2479). Reading the
# notice is not enough: the daemon's ListPrograms answer shares the resolver
# used by a create with no explicit program, so read that live contract back
# through the real HTTP socket too.
_expect_config_editor_writes() {
    af_open_config || return 1
    # The manifest's tier-1 keys lead; the editor holds no key list of its own.
    af_assert_screen 'default_program' 'config editor renders a manifest key' || return 1

    # Edit the selected (first) key: Enter opens the value field pre-filled with
    # the live value, so clear it before typing.
    af_send Enter
    local i
    for i in $(seq 1 32); do af_send BSpace; done
    af_send_literal 'codex' || return 1
    af_send Enter

    af_wait_for 'set default_program = codex' "$AF_DRIVER_TIMEOUT" 'config write echo' || return 1
    af_wait_for 'using the new value now' "$AF_DRIVER_TIMEOUT" 'config live-apply notice' || return 1
    af_refute_screen 'daemon restart' 'config notice prescribes no obsolete restart' || return 1
    af_close_config || return 1

    # It reached the real file, through the real writer.
    grep -q "default_program = 'codex'" "$AGENT_FACTORY_HOME/config.toml" || {
        printf 'config.toml does not hold the edited value:\n'
        cat "$AGENT_FACTORY_HOME/config.toml"
        return 1
    }

    local api_catalog socket_path programs
    api_catalog="$(af api --json)" || {
        printf 'could not resolve the daemon HTTP socket through af api\n'
        return 1
    }
    socket_path="$(printf '%s' "$api_catalog" | jq -er '.data.socket_path')" || {
        printf 'af api did not report a daemon HTTP socket:\n%s\n' "$api_catalog"
        return 1
    }
    programs="$(curl --fail --silent --show-error \
        --max-time "$AF_DRIVER_TIMEOUT" \
        --unix-socket "$socket_path" \
        http://localhost/v1/ListPrograms \
        -d '{}')" || {
        printf 'could not read the live program catalog from the daemon\n'
        return 1
    }
    printf '%s' "$programs" |
        jq -e '.error == null and .data.default == "codex"' >/dev/null || {
        printf 'daemon did not apply default_program = codex live:\n%s\n' "$programs"
        return 1
    }

    # Restore claude through the SAME live path — editor write, file check,
    # ListPrograms readback. Since #4893 the new-session form follows the LIVE
    # default_program rather than the boot-time value (this step's own readback
    # above is the proof that resolution is live). Leaving codex here would
    # make the later 'cycle: create a multi-tab instance' step hit preflight —
    # codex is not installed in the test image — instead of exercising its
    # flow. The sandbox's claude resolves to bash via program_overrides, so
    # claude is the value the rest of the suite can actually spawn.
    af_open_config || return 1
    af_send Enter
    for i in $(seq 1 32); do af_send BSpace; done
    af_send_literal 'claude' || return 1
    af_send Enter

    af_wait_for 'set default_program = claude' "$AF_DRIVER_TIMEOUT" 'config write echo' || return 1
    af_wait_for 'using the new value now' "$AF_DRIVER_TIMEOUT" 'config live-apply notice' || return 1
    af_close_config || return 1

    grep -q "default_program = 'claude'" "$AGENT_FACTORY_HOME/config.toml" || {
        printf 'config.toml was not restored to claude:\n'
        cat "$AGENT_FACTORY_HOME/config.toml"
        return 1
    }

    programs="$(curl --fail --silent --show-error \
        --max-time "$AF_DRIVER_TIMEOUT" \
        --unix-socket "$socket_path" \
        http://localhost/v1/ListPrograms \
        -d '{}')" || {
        printf 'could not re-read the live program catalog from the daemon\n'
        return 1
    }
    printf '%s' "$programs" |
        jq -e '.error == null and .data.default == "claude"' >/dev/null || {
        printf 'daemon did not restore default_program = claude live:\n%s\n' "$programs"
        return 1
    }
}

# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
# _expect_config_editor_rejects — an invalid value is refused by the SAME
# validation the CLI uses, in the UI, with the validator's own message, and the
# field stays open to correct. Nothing reaches the file.
_expect_config_editor_rejects() {
    af_open_config || return 1
    af_send Enter
    local i
    for i in $(seq 1 32); do af_send BSpace; done
    af_send_literal 'emacs' || return 1
    af_send Enter

    # The validator's own message, not one the pane invented: "default_program
    # must be one of [claude, codex, aider, gemini, amp], got "emacs"…".
    # Waiting on 'default_program' here would be VACUOUS — the key is on screen
    # whether or not the value was refused.
    af_wait_for 'must be one of' "$AF_DRIVER_TIMEOUT" 'validator error' || return 1
    af_refute_screen 'set default_program = emacs' 'a rejected value must not echo as written' || return 1
    grep -q "default_program = 'emacs'" "$AGENT_FACTORY_HOME/config.toml" && {
        printf 'a REJECTED value reached config.toml\n'
        return 1
    }
    # #6750: this close must be REAL, not merely "esc close absent" — the
    # rejected field edit is still in edit mode, so the close needs the
    # abandon-then-dismiss sequence. Prove the surface is actually gone — no
    # modal frame — then prove the next GLOBAL key reaches the host: `,`
    # reopens the editor instead of typing into a still-open field (the
    # issue's `> emacs,,,,`).
    af_close_config || return 1
    af_assert_no_overlay 'after af_close_config on the rejected edit (#6750)' || return 1
    af_open_config || return 1
    af_close_config || return 1
    af_assert_no_overlay 'after the final config close (#6750)' || return 1
    return 0
}

# _expect_config_agent_attaches_in_tmux — regression proof for #2019. This is the
# END-TO-END gate for the config-agent takeover, and it is only meaningful HERE:
# the driver runs af inside a real tmux pane, so pressing C hits the reporter's
# exact condition — af has $TMUX set. On unfixed code the config agent's
# `tmux attach-session` refuses to nest ("sessions should be nested with care,
# unset $TMUX to force") and the takeover collapses back to the TUI as
# "config agent: exit status 1". The fix (1) scrubs $TMUX so tmux stops refusing,
# (2) pins the server socket with -S, and (3) attaches to the RESOLVABLE session
# name (the daemon returned the bare seq af-config-<n>, which does not resolve the
# real session af_af-config-<n> — a latent "can't find session" that the nesting
# refusal masked). So the takeover LANDS: the TUI chrome is replaced by the config
# agent's own session.
#
# The sandbox default_program resolves to bash (program_overrides), so the config
# agent needs no real agent binary; the briefing arrives as a bracketed paste, so
# bash keeps running and the takeover stays up until we detach it. The config
# session lives on this same container tmux server, so detach-client by name
# returns control to the TUI without guessing a nested prefix key.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_config_agent_attaches_in_tmux() {
    # C is a global key: an overlay that survived the previous steps would swallow
    # it and this step would burn its whole 75s budget (#6017).
    af_assert_no_overlay 'at the self-test launch size, before C' || return 1
    af_ensure_nav
    af_focus_tree || return 1

    af_send C

    # Resolve one of two mutually exclusive outcomes:
    #   * the attach error surfaces — #2019 reproduced (hard fail), OR
    #   * the TUI chrome vanishes — the takeover landed (pass).
    # The failure strings are deterministic on unfixed code (af always runs inside
    # tmux here), so seeing any of them is the failure. The 75s budget covers the
    # spawn's readiness wait plus the briefing paste.
    local deadline screen; deadline=$(( $(_af_now) + 75 ))
    while :; do
        screen="$(af_capture)"
        if printf '%s\n' "$screen" | grep -qiE 'exit status 1|nested with care|can.t find session'; then
            _af_log "#2019: config agent failed to attach (takeover collapsed to an error):"
            printf '%s\n' "$screen" >&2
            return 1
        fi
        if ! printf '%s\n' "$screen" | grep -qE 'Agent Factory'; then
            break  # chrome gone → the takeover landed
        fi
        if [ "$(_af_now)" -ge "$deadline" ]; then
            _af_log "#2019: config agent neither attached nor errored within 75s"
            printf '%s\n' "$screen" >&2
            return 1
        fi
        sleep "$AF_DRIVER_POLL"
    done

    # We are inside the config agent's tmux session now, on this client's PRIVATE
    # grouped session (#6075), with the configured detach key advertised in its
    # status line. Leave the way a user does — the detach key itself (#6064) — so
    # control returns to the TUI (the app then reaps the session and reloads
    # config). `tmux detach-client -s <af_af-config-n>` is no longer a way out: the
    # client is attached to its own private session, not to that one. The shared
    # session is af_af-config-<n> on this same server.
    local cfg
    cfg="$(tmux list-sessions -F '#{session_name}' 2>/dev/null | grep '^af_af-config-' | head -1)"
    if [ -z "$cfg" ]; then
        _af_log "#2019: takeover landed but no af_af-config-* session was found to detach"
        return 1
    fi
    # The chrome vanishing says the takeover began, not that its client has drawn
    # its status line; wait for the hint (bounded, on the screen — never the clock).
    # If it never appears the takeover is not advertising its key, a real failure.
    af_wait_for 'ctrl\+w leaves' "$AF_DRIVER_TIMEOUT" 'the takeover names its detach key (#6064)' || return 1
    af_send C-w

    # Back in the TUI, and NOT via the error path.
    af_wait_for 'Agent Factory' "$AF_DRIVER_TIMEOUT" 'returned to the TUI after the config-agent takeover' || return 1
    af_refute_screen 'exit status 1' 'the config-agent takeover must not have errored (#2019)' || return 1
    return 0
}

step "task marker rejects a pane's bare Tasks line"         _expect_task_overlay_marker_context
step "a clipped task-list footer still counts as an open dialog (#6017)" _expect_clipped_list_counts_as_open
step "task marker recognizes every task-editor footer tier (#5538)" _expect_task_editor_footer_ladder
step "seed a task via the create form"                      af_add_task selftest-task
step "close the tasks overlay after create"                 af_close_tasks
step "resize to the supported 80x10 floor"                  af_resize 80 10
step "reopen tasks — pinned footer recognized (#1757/#3995)" af_open_tasks
step "edit marker survives its scrolled-away title"         _expect_task_edit_title_scrolled
step "reveal and assert the task run action"                _expect_task_run_action
step "close the tasks overlay"                              af_close_tasks
step "reopen tasks list"                                    _open_tasks_list_for_selftest
step "open the selected task editor"                        af_send Enter
step "Name footer offers no verb that would type into it (#6400)" _expect_task_editor_name_footer_has_no_verb
step "tab to the Trigger selector, where the verbs fire"    af_send Tab
step "task editor run action recognized (#1757)"             af_wait_for "$_AF_TASKS_RUN_HINT" 10
step "assert the task editor shows the run action"          af_assert_screen "$_AF_TASKS_RUN_HINT" 'task-overlay run action'
step "close the explicitly opened task editor"              af_close_tasks
step "resize to the documented 40x10 floor"                 af_resize 40 10
step "open the populated task at 40x10"                     af_open_tasks
step "close the compact task overlay"                       af_close_tasks
step "assert the compact task overlay is gone"               _expect_task_overlay_closed
step "restore the self-test launch size"                    af_resize "$SELFTEST_BASE_COLS" "$SELFTEST_BASE_ROWS"

# --- #2019 regression: the config agent (C) must attach even though af is nested
# inside tmux. On unfixed code the takeover collapses to "config agent: exit
# status 1" (tmux refusing to nest); the fix scrubs $TMUX, pins the socket, and
# attaches to the resolvable session name.
#
# This runs BEFORE the config-editor steps deliberately: those rewrite
# default_program to codex (not installed in the test image), which would make the
# config agent fail preflight rather than exercise the attach. Here the sandbox's
# default_program still resolves to bash (config.json program_overrides), so the
# config agent runs bash and needs no real agent binary.
step "config agent (C) attaches while af runs inside tmux (#2019)"  _expect_config_agent_attaches_in_tmux

step "open the config editor (,) and write through the real path"  _expect_config_editor_writes
step "config editor refuses an invalid value with the CLI error"   _expect_config_editor_rejects

step "open beta's tab as a pane"                            af_open_pane
step "enter interactive mode and probe literal send"         _enter_interactive_and_probe_literal_send
step "send a wrapped command without echo false-timeout"     _expect_wrapped_send_no_timeout
step "recognize a delivery marker split by a pane wrap (#1994)" _expect_wrapped_marker_recognized
# The command COMPUTES its marker (arithmetic expansion), so the sentinel we
# assert on — SELFTEST_42 — appears ONLY in the command's output, never in the
# echoed input line (which shows the literal $((6*7))). A shell that echoed
# input but failed to RUN it would therefore fail this step (Greptile P2).
# Single quotes are REQUIRED: the arithmetic must reach the pane's shell
# unexpanded, not be computed by this script.
# shellcheck disable=SC2016
step "type a command into the pane"                         af_send_to_pane 'echo SELFTEST_$((6*7))'
step "assert the pane RAN it (computed marker, not input echo)" \
    af_wait_for 'SELFTEST_42([^0-9]|$)' 10 'computed pane output'
step "a heredoc typed line by line closes and runs (#8635)"  _expect_pane_heredoc_runs
step "exit interactive mode"                                af_exit_interactive

step "attach full-screen"                                   af_attach
step "detach (and prove the attach client was reaped)"      af_detach

# --- #1995 regression: a following Enter must not overtake an attach paste ---
# af_send_line asserts the pasted line fully echoed before submitting, so it can
# never execute a truncated command the way a bare af_send_literal + af_send
# Enter can. Deterministic stub proof — no live TUI.
step "attach send-line does not submit a truncated command (#1995)" _expect_attach_send_no_truncation
step "short commands still wait for their echo (#1995)"      _expect_short_command_delivery_waits

# --- #2147 regression: an unconfirmed paste must never become shell input ---
# The attach path really does drop bytes, so "submit best-effort" turns a
# ~120-char quoted command into a 32-byte prefix, bash into its `>` continuation
# prompt, and every later scripted command into a continuation line. Two stub
# proofs (no live TUI) then the live 80x24 attach the daily play-test found it in.
step "a dropped middle chunk must not confirm delivery (#2147)" _expect_partial_middle_not_confirmed
step "af_send_line REFUSES to submit a partial line (#2147)"   _expect_send_line_refuses_partial
step "live attach: a long quoted line lands whole and RUNS (#2147)" _expect_live_attach_send_line

step "assert selection survived attach/detach"              af_expect_selected beta
step "assert no orphan tmux attach clients"                 af_assert_no_orphan_clients
step "pane text must not inflate the tab count (#1561 review)" _expect_pane_text_not_counted_as_tabs

# --- #1832 regression: detach when the pane program has upgraded the keyboard ---
# Full-screen attach is a raw byte proxy, so an agent CLI that negotiates a
# richer keyboard encoding with the REAL terminal (claude emits `CSI > 1 u` and
# `CSI > 4 ; 2 m` at startup) makes it report ctrl+w as an escape sequence rather
# than 0x17 — and the user was left with no way out of the attach.
#
# The sandbox terminal is not kitty, so these steps inject the exact bytes such a
# terminal sends for ctrl+w. That reproduces #1832 here without needing kitty:
# before the fix both steps hang in the attach until they time out.
step "attach full-screen (#1832 kitty encoding)"            af_attach
step "detach via the kitty CSI u ctrl+w encoding (#1832)"   af_detach $'\e[119;5u'
step "attach full-screen (#1832 modifyOtherKeys encoding)"  af_attach
step "detach via the modifyOtherKeys ctrl+w encoding (#1832)" af_detach $'\e[27;5;119~'
step "assert selection survived the encoded detaches (#1832)" af_expect_selected beta

# A pane program that also turns on kitty's event-type reporting makes ONE tap of
# ctrl+w report twice — a press then a release — which a single read batches. Both
# halves are the same keypress, so the tap must detach and must not leak its press
# half into the pane on the way out.
step "attach full-screen (batched kitty press+release tap)" af_attach
step "detach via a batched press+release ctrl+w tap"        af_detach $'\e[119;5:1u\e[119;5:3u'
step "assert selection survived the batched tap"            af_expect_selected beta

# --- #1822 regression: af_hide_pane across the multi-pane and single-pane flows ---
step "hide a pane while another remains, then the last (#1822)" _expect_multipane_hide
step "af_hide_pane fails loudly with no pane focused (#1822)"  _expect_hide_pane_rejects_tree_focus

# --- #1884/#1885 multi-tab pane cycling: number jumps land + confirmed w deletes the viewed tab ---
# Runs last: it creates its own 'cycle' instance and ends with a pane open.
step "cycle: create a multi-tab instance"                   af_new_instance cycle
step "cycle: select it"                                     af_select cycle
step "cycle: add a shell tab (t)"                           af_new_tab
step "cycle: add a shell-2 tab (t)"                         af_new_tab
step "cycle: open the active tab as a pane"                 af_open_pane
step "cycle: pane number-jumps land and STAY (#1885)"       _expect_cycle_jumps_land
step "cycle: confirmed w deletes the VIEWED tab, not the tree's (#1884)" _expect_cycle_w_closes_viewed

# --- #7037: a committed pane on an alternate-screen tab renders the tab's screen ---
# Runs on the 'cycle' instance the steps above leave with a pane open: the
# transient preview it commits needs an owner pane.
step "a committed pane on an idle alternate-screen tab renders it (#7037)" _expect_altscreen_commit_renders

# --- #7061: a pane first opened on an already-finished one-shot tab shows its end ---
# Same 'cycle' instance; the previewing pane it opens from is the one above.
step "a pane opened on a finished one-shot tab shows its output and the dead marker (#7061)" _expect_dead_tab_pane_renders
step "a dead shell tab reads dead everywhere and Enter refuses with the respawn hint (#7944)" _expect_dead_shell_tab_renders

# --- #8636: af_close_tab with a delete-tab consent already pending ---
# On 'cycle', with a throwaway tab the step deletes again: a new session would
# add a rail row and push a later step's tab rows under the rail's ▼ N more.
step "consent: select cycle"                                af_select cycle
step "consent: add a throwaway tab to cycle (t)"            af_new_tab
step "af_close_tab over a pending consent deletes the tab (#8636)" _expect_close_tab_over_pending_consent

# --- #7485 regression: the rail ellipsizes a title past its cell ---
# The rail gives a title avail = clamp(⌊cols·25%⌋,22,36) − 9 cells and draws
# `prefix…` past it, so a literal-name match times out on any descriptive
# name. At the default 100x30 the title cell is 16 cells, so
# 'a-very-long-session-name' (24 cells) draws 'a-very-long-ses…' — the same
# `a-very-long-…` row the issue hit. Create must see its ●, select must land
# on its row, and expect-selected must see its ▾. (The title cap is 32 cells
# — handle_input.go — so the name has to stay under it or the form clips.)
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_truncated_title_roundtrip() {
    local name='a-very-long-session-name'
    af_new_instance "$name" || return 1
    # The premise, pinned — vacuous if the row ever renders in full.
    af_assert_screen 'a-very-long-ses…[[:space:]]*●' \
        'the rail truncated the 24-cell title' || return 1
    af_select "$name" || return 1
    af_expect_selected "$name" || return 1
}

# 'collision-alpha-x' and 'collision-alpha-y' both draw 'collision-alpha…':
# the helpers must refuse loudly and name the collision, never pick one. The
# second collider goes in through the raw TUI path — af_new_instance's own
# refusal to create into an ambiguous fixture is asserted separately.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_ambiguous_truncated_titles() {
    local a='collision-alpha-x' b='collision-alpha-y' out deadline
    af_new_instance "$a" || return 1
    af_ensure_nav
    af_focus_tree || return 1
    af_send n
    af_wait_for 'submit name' "$AF_DRIVER_TIMEOUT" 'name prompt' || return 1
    af_wait_gone '[Ss]ession [Nn]ame:' 1 'old name prompt label' || return 1
    af_send_literal "$b"
    af_send Enter
    # Wait until BOTH colliding rows are drawn: a bare 'collision-alpha…'
    # wait matches a's row and cannot tell when b's has materialized.
    deadline=$(( $(_af_now) + AF_DRIVER_TIMEOUT ))
    while [ "$(af_capture | grep -cE '[▾▸][[:space:]]+collision-alpha…')" -lt 2 ]; do
        [ "$(_af_now)" -lt "$deadline" ] || {
            _af_fail "collider '${b}' never drew a second 'collision-alpha…' row"
            return 1
        }
        sleep "$AF_DRIVER_POLL"
    done

    if out="$(af_new_instance 'collision-alpha-z' 2>&1)"; then
        _af_fail 'af_new_instance created into a rendered-title collision'
        return 1
    fi
    printf '%s\n' "$out" | grep -qF "$a" || {
        _af_fail "af_new_instance's refusal must name collider '$a': $out"
        return 1
    }
    printf '%s\n' "$out" | grep -qF "$b" || {
        _af_fail "af_new_instance's refusal must name collider '$b': $out"
        return 1
    }
    if out="$(af_select "$a" 2>&1)"; then
        _af_fail 'af_select silently picked one of two identical rendered rows'
        return 1
    fi
    printf '%s\n' "$out" | grep -qF "$b" || {
        _af_fail "af_select's refusal must name collider '$b': $out"
        return 1
    }
    if af_expect_selected "$a" >/dev/null 2>&1; then
        _af_fail 'af_expect_selected silently accepted one of two identical rendered rows'
        return 1
    fi
    return 0
}

# --- #7506 regression: the complete title cell, not a whitespace prefix ---
# 'foo' beside 'foo bar': the old boundary `title([[:space:]]|$)` counted the
# 'foo bar' row as a rendering of 'foo', so creating/selecting 'foo' refused
# as ambiguous. The cell is complete only when the title's bytes are followed
# by its OWN padding and the status affix — the cells ' bar' occupies are
# neither. Both names must create, select, and assert-selected cleanly.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_space_prefixed_names() {
    af_new_instance 'foo bar' || return 1
    af_new_instance 'foo' || return 1
    af_select 'foo' || return 1
    af_expect_selected 'foo' || return 1
    af_select 'foo bar' || return 1
    af_expect_selected 'foo bar' || return 1
}

# 'ééééééééx' beside 'ééééééééy': 17 UTF-8 bytes but only 9 display cells —
# both fit the 16-cell budget and render whole and DISTINCTLY. The byte-wise
# measure refused them as unmeasurable, then the prefix fallback called them
# a collision. Measured in cells they are neither. A wide-char name past the
# budget exercises the same cell math through the ellipsis path.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_display_cell_names() {
    af_new_instance 'ééééééééx' || return 1
    af_new_instance 'ééééééééy' || return 1
    af_select 'ééééééééx' || return 1
    af_expect_selected 'ééééééééx' || return 1
    af_select 'ééééééééy' || return 1
    af_expect_selected 'ééééééééy' || return 1
    af_new_instance 'のテストですのテストです' || return 1
    af_select 'のテストですのテストです' || return 1
    af_expect_selected 'のテストですのテストです' || return 1
    # A name whose cells the sandbox measure cannot score must be refused,
    # naming the name — never guessed at.
    local out
    if out="$(af_new_instance 'x👨‍👩‍👧y' 2>&1)"; then
        _af_fail 'af_new_instance created a session it cannot measure'
        return 1
    fi
    printf '%s\n' "$out" | grep -qF 'x👨‍👩‍👧y' || {
        _af_fail "the unmeasurable-name refusal must name the name: $out"
        return 1
    }
}

# _expect_relaunch_expands_restored_session — #7552 real-TUI repro: the
# session the cursor is restored to on relaunch must come back expanded —
# the same expansion a live selection produces — with its tab rows visible,
# while every other row stays collapsed (persisting every row's fold is out
# of scope under the feature freeze). Runs late: it relaunches the TUI.
# shellcheck disable=SC2317  # dispatched indirectly via step(); not dead code.
_expect_relaunch_expands_restored_session() {
    af_new_instance relaunch-me || return 1
    af_new_tab || return 1
    af_select 'relaunch-me' || return 1
    af_wait_for '▾  relaunch-me' "$AF_DRIVER_TIMEOUT" \
        'premise: the live selection is expanded before the quit' || return 1
    # The tab row carries the `· open` pane badge, which pushes the label past
    # the rail width (renders `└ 2 › Termin… · open`); the connector `└ 2 ›`
    # is the truncation-proof part of the row.
    af_wait_for '└ 2 ›' "$AF_DRIVER_TIMEOUT" \
        'premise: its tab rows render before the quit' || return 1
    af_relaunch || return 1
    af_wait_for '▾  relaunch-me' "$AF_DRIVER_TIMEOUT" \
        'the restored session comes back expanded (#7552)' || return 1
    af_wait_for '└ 2 ›' "$AF_DRIVER_TIMEOUT" \
        'the restored session keeps its tab rows visible (#7552)' || return 1
    af_wait_for '▸  alpha' "$AF_DRIVER_TIMEOUT" \
        'every other session stays collapsed — no fold state persists (#7552)' || return 1
}

# --- #2148 live: relaunch at 80x24 with enough sessions to scroll the rail.
# Runs last because it adds sessions and relaunches the TUI.
step "literal a+b creates, reaches ready, and is selectable" _expect_literal_instance_title
step "a rail-truncated name drives create, select and assert (#7485)" _expect_truncated_title_roundtrip
step "a shared truncated prefix fails loudly, never picks (#7485)" _expect_ambiguous_truncated_titles
step "a whitespace prefix is not the title cell; foo beside foo bar (#7506)" _expect_space_prefixed_names
step "names measured in display cells, unmeasurable refused loudly (#7506)" _expect_display_cell_names
step "the relaunched session under the cursor comes back expanded (#7552)" _expect_relaunch_expands_restored_session
step "relaunch boots with the rail scrolled past the header (#2148)" _expect_scrolled_rail_relaunch

printf '\n=== SELF-TEST PASSED — %d/%d steps green ===\n' "$PASS" "$PASS"
printf 'the #1156 mis-drive is now a deterministic scenario.\n'

# Leave the sandbox as we found it (best-effort; container teardown is the
# real cleanup).
af_quit >/dev/null 2>&1 || true
exit 0
