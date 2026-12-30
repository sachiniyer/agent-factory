#!/usr/bin/env bash
# Runs INSIDE the web-selftest container (see scripts/testbox.sh web-selftest):
# build af from the mounted source, bring up a REAL af daemon on a throwaway home
# with a loopback HTTP listener, seed a couple of sessions in a mock repo, then drive
# the embedded SPA in a headless Chromium via Playwright and assert the core flows
# (web/selftest/web-driver.spec.ts).
#
# The daemon binds 127.0.0.1, so under #1696 the browser is a LOOPBACK peer the
# daemon exempts from the bearer token: the SPA auto-connects with no credential and
# the harness asserts that tokenless flow (and that every action works on it). No
# token is pasted or exported.
#
# Everything here — the tmux server, the daemon, the AF home, the sessions, the
# browser — lives and dies with the container. Teardown is `docker rm -f`, not a
# checklist. Nothing touches the host tmux server or the real ~/.agent-factory.
set -euo pipefail

# --- writable working copy (the /src bind mount is read-only) ---------------
# Copy without .git (linked worktrees) or anything this user cannot read
# (#2432); copy-src.sh carries the reasoning for both. Shared with run-tests.sh
# so the two entrypoints cannot drift on which paths reach the build.
# shellcheck source=scripts/container/copy-src.sh
. /src/scripts/container/copy-src.sh
copy_src_tree /src /work --exclude=web/node_modules --exclude=web/test-results
cd /work

# Playwright's outputDir. When testbox.sh bind-mounts it, this is the ONLY way a
# trace/screenshot survives the container (#3505). It does NOT need clearing: the
# host side is scoped to the run token and created fresh, so these artifacts are
# this run's by construction — and a blind `find -delete` here would have been
# actively harmful, deleting a CONCURRENT run's in-progress output back when the
# mount was a single shared path.
WEB_RESULTS=/work/web/test-results

HOME_DIR=/work/afhome
MOCK=/work/mock-repo
# A SECOND mock repo (redesign PR2): the single-project IA scopes the rail to one
# project, so the harness needs a second project to prove sessions from another
# project are hidden and that switching projects swaps the rail. Its one session
# (SESSION_C) is created BEFORE the first repo's sessions so the most-recently-active
# default still lands on the first repo (probe-a/b/web), keeping the A/B-driven flows
# on the default project.
MOCK2=/work/mock-repo-2
# A THIRD mock repo (redesign PR2, Greptile Fix 1): a TASK-ONLY project — a scheduled
# task but NO session — to prove a repo with tasks and no sessions still lists in the
# switcher and its tasks stay reachable (the Tasks view scopes to it, the rail is the
# empty state). It has no session, so it is never the most-recently-active default.
MOCK3=/work/mock-repo-3
# A real git repo that is deliberately given NO sessions and NO tasks, so it is a
# project ONLY once registered (#2456): the add/delete-registered-empty selftest.
MOCK_EMPTY=/work/mock-repo-empty
# A repo seeded with ONE session that is then ARCHIVED, leaving the repo
# archived-only (no live session, no task, no registration) — exactly the
# post-#1735-delete condition. A deep link (#/session/<id>) to its archived
# session must hold the visit through the websocket-onopen resync (#6178/#6209/#7057),
# not be silently dropped by reconcileProject's archived-only demotion +
# applySessions' scope-drop. Named distinctly ("shelved-archonly") so no substring
# collides with another session the row() filter matches by name.
MOCK_ARCH=/work/mock-repo-archived
SESSION_ARCH=shelved-archonly
# The Add-project directory picker's browse tree (#2788). A deliberate shape:
# TWO levels to descend through, a real git checkout to select at the bottom, a
# plain directory beside it that must stay navigable-but-not-a-target, and a
# doomed directory the test deletes out of band mid-run so a navigation gets a
# REAL daemon refusal (proving the picker renders an error, not an empty list).
# It lives outside /work's mock repos so descending into it cannot depend on
# whatever the session fixtures leave lying around next to them.
BROWSE=/work/browse
BROWSE_L1=level-one
BROWSE_L2=level-two
BROWSE_REPO=browsable-repo
BROWSE_PLAIN=plain-dir
BROWSE_DOOMED=doomed-dir
BIN=/work/bin/af
LISTEN=127.0.0.1:8899
BASE_URL="http://${LISTEN}"
READY_MARKER=AF_SELFTEST_READY
SESSION_A=probe-a
SESSION_B=probe-b
SESSION_C=probe-c
SESSION_WEB=probe-web
# No vscode SESSION or TAB is seeded: the Playwright test creates its tab through
# the + menu itself, which needs no fixture and covers the real create flow. Every
# seeded session is also already spoken for — their tab lists, archive, and delete
# are all asserted — so an extra tab on one would break those.
# A session taken through the #1809 repro — web tab → archive → restore — so the
# harness proves a RESTORED web tab still renders live through the daemon proxy.
# Deliberately NOT "probe-web-…": the spec's row() filters by substring, so a name
# containing SESSION_WEB would match probe-web's row too and wedge the web-tab
# tests on a strict-mode violation.
SESSION_WEB_RESTORED=probe-restored
# A session left ARCHIVED with a preserved web tab (#1809 follow-up), so the harness
# can assert an archived session is inert: its web tab renders a placeholder instead
# of proxying, and its tab is not deletable. Same substring caveat as above.
SESSION_WEB_SHELVED=probe-shelved
SEEDED_TASK=probe-task
# The already-overdue task (#3626), seeded with a creation time a month back so the
# web list has schedule health to render on load.
OVERDUE_TASK=probe-overdue
# The task-only project's task name (MOCK3), kept distinct from SEEDED_TASK so the
# scoped Tasks assertions never collide on a substring match.
TASK3_NAME=mock3-task
# A throwaway loopback HTTP server the web-tab test points a local web tab at, so
# the daemon reverse-proxy + iframe render is exercised end to end against real
# content. The external web tab points at a host the Playwright test intercepts.
WEBTAB_PORT=8890
WEBTAB_LOCAL_MARKER=AF_WEBTAB_LOCAL_OK
WEBTAB_EXTERNAL_URL=https://blocked.example.test/
# A FAKE code-server placed on PATH under the real binary's name, so the vscode
# tab exercises the daemon's DETECTION path (the one nearly every user hits)
# rather than the vscode_server_binary override. af never bundles a real
# code-server, and the image carries none, so the fake is what makes an
# end-to-end vscode-tab render testable at all.
VSCODE_MARKER=AF_VSCODE_TAB_OK
# The malformed/older web-tab record (a web tab with NO target url) the harness
# seeds straight into the daemon's store, since no API can mint one (#1818).
NOURL_TAB=nourl
# A SECOND, VITE-SHAPED preview server (#1806/#1810/#1811): unlike the single
# self-contained document above, it serves a SUBDIRECTORY document with real
# sub-resources — a sibling, a PARENT-relative one, and an ABSOLUTE-path one. That
# combination is what the mirror-path URL model exists for and what the old fixture
# structurally could not fail on (it had no sub-resources at all).
VITE_PORT=8891
VITE_MARKER=AF_VITE_OK
# Set as document.title by the ABSOLUTE-path script IF it ever executes. It must
# not: an absolute path escapes the tab prefix and cannot be attributed back to a
# tab (#1811), so it has to 404 rather than be answered with the SPA shell.
VITE_ABS_TITLE=AF_ABS_ASSET_EXECUTED
# The PER-TAB preview origin port (#1856 step 3b). It is deliberately NOT written
# into config.json: preview_listen_addr is off by default, and leaving it off is
# what keeps every test above covering the same-origin /v1/webtab/ mirror — the path
# a REMOTE viewer keeps using, and the one that must not regress. The one test that
# needs per-tab origins turns the key on through `af config set` (which rebinds the
# listener live, #2480) and turns it back off when it is done.
PREVIEW_PORT=8893
# The per-tab port pool (#8816, network.tab_origin_ports). Unset, a daemon uses a
# loopback pool of its own (#8944), so the config below sets it "off": that keeps
# every other test on the mirror, and tab-origin-pool.spec.ts and
# tab-origin-loopback.spec.ts turn it on (or unset it, for the default pool)
# through `af config` for the tests that need it, and back to "off" afterwards. POOL_APP_PORT is a plain static dev
# server that sends no CORS headers, with a WebSocket, an absolute-path asset and
# a request log; SESSION_POOL holds the web tabs that spec creates.
POOL_PORTS=8900-8909
# tab-origin-loopback.spec.ts's explicit pool, apart from POOL_PORTS: a port that
# served a web tab is never given to an editor, so web tabs on the shared pool
# would starve tab-origin-pool.spec.ts's editor test (#8944).
LOOPBACK_POOL_PORTS=8910-8917
POOL_APP_PORT=8894
SESSION_POOL=probe-pool
# The web-tab session for the mirror-path / asset tests, kept SEPARATE from
# SESSION_WEB so it is immune to the tab-consuming order of the tests there.
# Substring caveat as above: no name may contain another session's name.
SESSION_VITE=probe-vite
# The #1810 misroute test gets its OWN session, visited by exactly one test, so its
# close-a-tab assertions are independent of what any earlier test left selected.
SESSION_MIS=probe-misroute
# A loopback port with NOTHING listening on it (#1813). The daemon's proxy answers a
# web tab pointing here with its 502 envelope — which is exactly the state a
# developer hits every time a tab exists before its dev server has finished booting,
# and what used to be rendered as raw JSON in the pane. Nothing binds this port for
# the life of the container; that absence IS the fixture.
DEAD_PORT=8892
# The dead-dev-server session, kept SEPARATE (like SESSION_VITE) so it is immune to
# the tab-consuming order of the probe-web tests.
#
# The substring caveat has a SECOND source the list above doesn't show: the spec also
# MOCKS rows into the rail for the status-dot tests, named probe-dead / probe-lost /
# probe-limit. A real session may not collide with those either — "probe-dead" reads
# like the obvious name here and is exactly the one that breaks, by making that test's
# row() match two rows. Hence probe-noserver.
SESSION_DEAD=probe-noserver
# The rename/reorder session (#1813): an agent tab plus a web tab and two process
# tabs — the renameable kinds — created in a known order, so a reorder has something
# unambiguous to permute. Substring caveat as above, and it bites here: this may NOT
# be "probe-arrange", which contains "probe-a" and would wedge that session's row().
SESSION_ORDER=probe-order
# The #2347 geometry-reclaim session: DEDICATED, like SESSION_VITE. Its assertion
# samples the emulator ~50ms after activation, so a mid-window pane rebind can
# re-assert the peer's grid inside the read window: on shared probe-a the peer's
# pane sat on the agent stream until peer-fit-2347's roster row landed, then
# re-bound on activation — a fresh attach force-sending the peer's grid
# (run 42244518786, #6892). Only the one test may open tabs here.
SESSION_GEOM=probe-geometry
export AGENT_FACTORY_HOME="$HOME_DIR"
# A container binary is built at the branch version (typically behind the latest
# release); without this it would self-update on boot and restart the daemon
# mid-run, racing session creation (#1596). Real users are unaffected.
export AGENT_FACTORY_AUTO_UPDATE=false
mkdir -p "$HOME_DIR" /work/bin

echo ">>> building af from /work ..."
go build -buildvcs=false -o "$BIN" .

# --- throwaway AF home: HTTP listener + a fake agent ------------------------
# The fake agent prints a deterministic ready marker (the "live output" the
# terminal flow asserts on) then execs `cat`, so typed input echoes back — the
# same shape the WS PTY broker round-trip uses. Because the override is a custom
# script (not literally "claude"), af appends no agent flags; locally it counts
# the pane ready as soon as it shows output (#1116/#1131), and for REMOTE
# sessions the script also prints claude's ❯ glyph — the daemon cannot inspect
# the remote pane's real command, so resolvedAgent falls back to the config
# name and waits for claude's composer (see the printf inside).
cat >"$HOME_DIR/fake-agent.sh" <<EOF
#!/bin/sh
# Creation-state probes deliberately hold the REAL backend path open. The web test
# keys behavior by its throwaway session title, which appears in the worktree path:
# one agent starts slowly but succeeds, and one stays alive long enough for the
# creating row to be observed before exiting with no ready output. Every seeded and
# ordinary fast-create session remains on the millisecond path below.
case "\$PWD" in
    *probe-create-slow*) sleep 8 ;;
    *probe-create-fail*) sleep 4; exit 42 ;;
esac
printf '%s\n' "$READY_MARKER"
# Print claude's composer glyph as the prompt line. Local sessions need no glyph
# (the tmux binding exposes this script as the pane program, so readiness is the
# generic any-output arm), but a REMOTE session has no local tmux binding and
# resolvedAgent falls back to the config name "claude" — whose ready arm requires
# "❯". Without it a remote create spins the full 60s waitForReady and dies.
# (Same shape every integration fixture uses: printf '❯ ' then exec cat.)
printf '❯ '
# A session that must stay SILENT (favicon-blink.spec.ts, #6465): \`cat\` echoes whatever
# the browser terminal sends back, and any pane activity is a Running edge, which
# clears an attention request once the agent has been idle (session/attention.go), so a
# stray byte in the middle of the spec's blink sample loses the request before the spec
# dismisses it. This agent turns tty echo off and then does nothing at all.
case "\$PWD" in
    *probe-quiet-view*)
        stty -echo 2>/dev/null
        # One line wider than any viewer grid (#7434): it rewraps on EVERY
        # resize, so the spec can rely on a viewer refit producing real capture
        # churn — at 390px this wraps into several rows, at 1280px it does not.
        # \$(...) must reach the fake agent unexpanded: this heredoc is unquoted.
        printf 'AF_VIEW_WRAP_%s\n' "\$(head -c 200 /dev/zero | tr '\0' 'x')"
        exec sleep 86400
        ;;
    *probe-quiet*)
        stty -echo 2>/dev/null
        exec sleep 86400
        ;;
esac
# A session that echoes SUBMITTED LINES only (attention.spec.ts, #7432): like
# probe-quiet it turns tty echo off, but instead of sleeping it loops \`read\`,
# echoing back each newline-terminated line. The browser terminal's attach
# replies are escape sequences with no newline, so \`read\` buffers them instead
# of letting them surface as pane activity — where \`cat\` echoes every byte back
# and a stray reply lands as a Running edge that can answer a live attention
# request the spec did not mean to answer. The spec's own submitted line or
# send-prompt still echoes, producing the Running edge an answer needs.
case "\$PWD" in
    *probe-echo*)
        stty -echo 2>/dev/null
        while IFS= read -r line; do printf '%s\n' "\$line"; done
        ;;
esac
exec cat
EOF
chmod +x "$HOME_DIR/fake-agent.sh"

# listen_addr turns on the plain-HTTP TCP listener that serves the SPA + /v1 API and
# generates the bearer token (daemon/tcpserver.go). Global-only key, so it lives
# in the home config.json.
cat >"$HOME_DIR/config.json" <<EOF
{
  "default_program": "claude",
  "program_overrides": { "claude": "$HOME_DIR/fake-agent.sh" },
  "listen_addr": "$LISTEN",
  "editor_origin_ports": "off"
}
EOF

# --- mock project repos (never real repos) ----------------------------------
for repo in "$MOCK" "$MOCK2" "$MOCK3" "$MOCK_EMPTY" "$MOCK_ARCH"; do
    if [ ! -d "$repo" ]; then
        mkdir -p "$repo"
        (
            cd "$repo"
            git init -q -b master
            printf '# mock\nA throwaway repo for the web-driver-selftest.\n' >README.md
            git add -A
            git commit -qm "initial project"
        )
    fi
done

# --- the Add-project picker's browse tree (#2788) ---------------------------
# $BROWSE/level-one/level-two/{browsable-repo,plain-dir,doomed-dir}. Only
# browsable-repo is a git checkout, so the picker must mark exactly it as
# selectable; doomed-dir is removed by the test itself, from outside the browser,
# to make one navigation fail for real.
mkdir -p "$BROWSE/$BROWSE_L1/$BROWSE_L2/$BROWSE_PLAIN" \
    "$BROWSE/$BROWSE_L1/$BROWSE_L2/$BROWSE_DOOMED"
if [ ! -d "$BROWSE/$BROWSE_L1/$BROWSE_L2/$BROWSE_REPO/.git" ]; then
    mkdir -p "$BROWSE/$BROWSE_L1/$BROWSE_L2/$BROWSE_REPO"
    (
        cd "$BROWSE/$BROWSE_L1/$BROWSE_L2/$BROWSE_REPO"
        git init -q -b master
        printf '# browsable\nPicked through the web directory picker.\n' >README.md
        git add -A
        git commit -qm "initial project"
    )
fi

# #2189: the primary repo has a real, versioned remote-hook configuration.
# Keeping the executable's real name in launch_cmd is what lets the daemon turn
# af's internal "hook" key into the intent-bearing picker label.
#
# These are REAL provisioners, not availability stubs: the web-driver spec
# submits a backend=hook create through the + New modal and expects a working
# remote session (the browser-level half of the session.create.opt.backend /
# .remote parity evidence; the wire-level half is integration's
# TestWebCreateSessionOnHookBackend). The scripts below are a shell port of
# integration's writeMockHookLaunch/writeMockHookDelete — clone origin, spawn a
# real `af agent-server`, answer {"url","token"} — so keep the two in lockstep.
mkdir -p "$MOCK/.agent-factory"
cat >"$MOCK/.agent-factory/config.json" <<'EOF'
{
  "remote_hooks": {
    "launch_cmd": "coder-launch.sh",
    "delete_cmd": "coder-delete.sh"
  }
}
EOF
git -C "$MOCK" add .agent-factory/config.json
git -C "$MOCK" commit -qm "configure mock remote sandbox"

# The hook backend refuses a repo with no CloneURL before launch_cmd runs, and
# hands the script that URL as --repo. A local bare clone stands in for GitHub
# (self-contained, no network) — the same trick integration's fixture uses.
git clone -q --bare "$MOCK" "$MOCK.git"
git -C "$MOCK" remote add origin "$MOCK.git"

HOOK_STATE=/work/hook-sandboxes
mkdir -p "$HOOK_STATE"

# launch_cmd contract (docs/remote-hooks.md): flags --name/--title/--repo, with
# --program + --program-resolved when the daemon resolved an override; clone the
# workspace, run `af agent-server` detached on a private AGENT_FACTORY_HOME, and
# print its {addr, token} banner as {"url","token"}. Paths are baked in — the
# hook's environment is filtered, so ambient exports may not survive.
cat >"/usr/local/bin/coder-launch.sh" <<EOF
#!/bin/sh
AF_BIN="$BIN"
STATE="$HOOK_STATE"
NAME="" TITLE="" REPO="" PROGRAM="" PROGRAM_RESOLVED=""
while [ \$# -gt 0 ]; do
  case "\$1" in
    --name) NAME="\$2"; shift 2;;
    --title) TITLE="\$2"; shift 2;;
    --repo) REPO="\$2"; shift 2;;
    --program) PROGRAM="\$2"; shift 2;;
    --program-resolved) PROGRAM_RESOLVED="--program-resolved"; shift;;
    --branch) shift 2;;
    --session-env) shift 2;;
    *) shift;;
  esac
done
[ -n "\$NAME" ] || { echo "launch: --name required" >&2; exit 64; }
DIR="\$STATE/\$NAME"
mkdir -p "\$DIR/home"
git clone -q "\$REPO" "\$DIR/workspace"
BANNER="\$DIR/banner.json"
LOG="\$DIR/agent-server.log"
: > "\$BANNER"
ARGS="agent-server --listen 127.0.0.1:0 --repo \$DIR/workspace --title \$TITLE"
[ -n "\$PROGRAM" ] && ARGS="\$ARGS --program \$PROGRAM"
[ -n "\$PROGRAM_RESOLVED" ] && ARGS="\$ARGS \$PROGRAM_RESOLVED"
AGENT_FACTORY_HOME="\$DIR/home" AF_PTY_TRACE=1 TERM=xterm nohup "\$AF_BIN" \$ARGS >"\$BANNER" 2>"\$LOG" &
echo \$! > "\$DIR/pid"
i=0
while [ \$i -lt 200 ]; do
  grep -q '"addr"' "\$BANNER" 2>/dev/null && break
  i=\$((i + 1)); sleep 0.1
done
ADDR=\$(sed -n 's/.*"addr":"\([^"]*\)".*/\1/p' "\$BANNER")
TOKEN=\$(sed -n 's/.*"token":"\([^"]*\)".*/\1/p' "\$BANNER")
[ -n "\$ADDR" ] || { echo "launch: af agent-server printed no banner:" >&2; cat "\$LOG" >&2; exit 1; }
printf '{"url":"http://%s","token":"%s"}\n' "\$ADDR" "\$TOKEN"
EOF
chmod +x "/usr/local/bin/coder-launch.sh"

cat >"/usr/local/bin/coder-delete.sh" <<EOF
#!/bin/sh
STATE="$HOOK_STATE"
NAME=""
while [ \$# -gt 0 ]; do
  case "\$1" in
    --name) NAME="\$2"; shift 2;;
    *) shift;;
  esac
done
[ -n "\$NAME" ] || { echo "delete: --name required" >&2; exit 64; }
PIDFILE="\$STATE/\$NAME/pid"
if [ -f "\$PIDFILE" ]; then
  PID="\$(cat "\$PIDFILE")"
  kill "\$PID" 2>/dev/null || true
  # Keep the pidfile until the process is confirmed gone — removing it on
  # SIGTERM alone would report a SIGTERM-ignoring server as reaped.
  tries=0
  while [ \$tries -lt 100 ]; do
    kill -0 "\$PID" 2>/dev/null || break
    sleep 0.1
    tries=\$((tries + 1))
  done
  if kill -0 "\$PID" 2>/dev/null; then
    echo "delete: agent-server pid \$PID still alive after SIGTERM" >&2
    exit 1
  fi
  rm -f "\$PIDFILE"
fi
printf '{"deleted":true}\n'
EOF
chmod +x "/usr/local/bin/coder-delete.sh"

# --- start the daemon + wait for the HTTP listener --------------------------
# Both are functions because the harness restarts the daemon once, to seed a record
# no API can mint (see the URL-less web tab below); the restart must reuse this exact
# readiness poll rather than a second, drifting copy of it.
start_daemon() {
    # AF_PTY_TRACE arms the #6964 stray-writer logs at the daemon's WS boundary
    # and inside each agent-server's PTY broker (the env reaches agent-servers
    # through the launch hook). Throwaway harness only — the var is unset in
    # production, where none of it logs.
    AF_PTY_TRACE=1 "$BIN" --daemon >>/work/daemon.log 2>&1 &
    DAEMON_PID=$!
}

# Poll the HTTP port until it serves the SPA shell (200). Once it binds, the token
# file exists (EnsureToken runs before the port opens).
wait_for_listener() {
    for i in $(seq 1 60); do
        if curl -s -o /dev/null -w '%{http_code}' "$BASE_URL/" 2>/dev/null | grep -q '^200$'; then
            return 0
        fi
        if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
            echo "daemon exited before binding the listener; see log:" >&2
            cat /work/daemon.log >&2
            exit 1
        fi
        sleep 1
    done
    echo "timed out waiting for $BASE_URL" >&2
    cat /work/daemon.log >&2
    exit 1
}

# --- credential accounts for the create form's account picker (#3844) -------
# Registered BEFORE the daemon starts, because they are a directory tree under the
# throwaway home and `af accounts add` reads that home directly — no daemon
# involved. Two states, so the picker has both to render: one with the artifact
# claude's own login would leave and one without.
#
# NOTHING HERE IS CREDENTIAL MATERIAL. An account is a directory af creates and
# hands to the agent; `logged_in` is a stat of a path af never opens, so an
# empty-of-secrets `{}` is exactly as much as this fixture needs to make one row
# report "logged in" and the other "not logged in".
"$BIN" accounts add claude web-signed-in >/dev/null
"$BIN" accounts add claude web-registered >/dev/null
printf '{}\n' >"$HOME_DIR/accounts/claude/web-signed-in/.credentials.json"

echo ">>> starting af daemon (listen_addr=$LISTEN) ..."
start_daemon
WEBTAB_SERVER_PID=""
VITE_SERVER_PID=""
POOL_APP_PID=""

cleanup() {
    rc=$?
    echo ">>> tearing down (rc=$rc) ..."
    "$BIN" sessions kill "$SESSION_A" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_B" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_C" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_WEB" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_WEB_RESTORED" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_WEB_SHELVED" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_VITE" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_MIS" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_DEAD" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_ORDER" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_GEOM" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_ARCH" >/dev/null 2>&1 || true
    "$BIN" sessions kill "$SESSION_POOL" >/dev/null 2>&1 || true
    # Sweep hook-provisioned sessions the named list cannot know: the serial
    # create test submits through the modal, so if an assertion fails the row
    # outlives its test and its detached agent-server contaminates every later
    # test's rail. launch_cmd namespaces each session under $HOOK_STATE, so the
    # directory names ARE the session names — kill them through the daemon first
    # (proper delete_cmd teardown), then reap any pid that survived anyway.
    for d in "$HOOK_STATE"/*/; do
        [ -d "$d" ] || continue
        "$BIN" sessions kill "$(basename "$d")" >/dev/null 2>&1 || true
        [ -f "$d/pid" ] && kill "$(cat "$d/pid")" >/dev/null 2>&1 || true
    done
    kill "$WEBTAB_SERVER_PID" >/dev/null 2>&1 || true
    kill "$VITE_SERVER_PID" >/dev/null 2>&1 || true
    kill "$POOL_APP_PID" >/dev/null 2>&1 || true
    [ -n "${FWD_PID:-}" ] && kill "$FWD_PID" >/dev/null 2>&1 || true
    kill "$DAEMON_PID" >/dev/null 2>&1 || true
    # Give the daemon its SIGTERM shutdown before reading its logs. RunDaemon exits
    # through a graceful teardown, so snapshotting immediately after `kill` races its
    # final flush and drops precisely the shutdown-adjacent lines a failure needs.
    # BOUNDED rather than a bare `wait`: a daemon that will not die must not hang
    # teardown, and the artifacts we have are better than none.
    for _ in $(seq 1 50); do
        kill -0 "$DAEMON_PID" 2>/dev/null || break
        sleep 0.1
    done
    if [ "$rc" -ne 0 ]; then
        echo "===== daemon.log (tail) =====" >&2
        tail -n 40 /work/daemon.log >&2 || true
        # The daemon redirects its OWN logging into the AF home, so /work/daemon.log
        # holds little more than af's "wrote logs to ..." line — the tail above has
        # been a one-line file all along. The real thing is $HOME_DIR/agent-factory.log.
        echo "===== agent-factory.log (tail) =====" >&2
        tail -n 60 "$HOME_DIR/agent-factory.log" >&2 || true
        # Both logs alongside the Playwright trace (#3505), whole rather than tailed:
        # the interesting event is routinely above the window. Best-effort — a missing
        # log must never change the harness's verdict.
        if [ -d "$WEB_RESULTS" ]; then
            cp /work/daemon.log "$WEB_RESULTS/daemon-stdout.log" 2>/dev/null || true
            cp "$HOME_DIR/agent-factory.log" "$WEB_RESULTS/agent-factory.log" 2>/dev/null || true
            # The PTY broker runs INSIDE each agent-server, so the #6964 broker
            # trace lives in their logs, not the daemon's — ship them too.
            for f in "$HOOK_STATE"/*/agent-server.log; do
                [ -f "$f" ] || continue
                cp "$f" "$WEB_RESULTS/agent-server-$(basename "$(dirname "$f")").log" 2>/dev/null || true
            done
        fi
    fi
    # Hand the rescued artifacts back to whoever owns the source mount. This
    # container runs as root, so without it a dev box is left with root-owned files
    # in its worktree that the developer cannot delete (the cache-volume problem
    # fix_cache_perms solves in testbox.sh). Wholly best-effort: `rc` is already
    # decided, and rescuing diagnostics must never turn a green run red or mask a
    # red one.
    if [ -d "$WEB_RESULTS" ]; then
        chown -R "$(stat -c '%u:%g' /src)" "$WEB_RESULTS" 2>/dev/null || true
    fi
}
trap cleanup EXIT

echo ">>> waiting for the HTTP listener ..."
wait_for_listener

# The token file still exists (EnsureToken runs before the port opens) even though
# the loopback browser never uses it — read it purely as a daemon-health signal.
TOKEN="$(cat "$HOME_DIR/daemon-token")"
if [ -z "$TOKEN" ]; then
    echo "no daemon token at $HOME_DIR/daemon-token" >&2
    exit 1
fi
echo ">>> daemon up at $BASE_URL (loopback ⇒ tokenless browser; token ${#TOKEN} bytes exists for network peers)"

# --- seed a session in the SECOND repo (redesign PR2) -----------------------
# Created first so the most-recently-active default lands on the FIRST repo below.
# This is the "other project" the scoping tests assert is hidden by default.
echo ">>> creating session $SESSION_C in the second repo ..."
"$BIN" sessions create --repo "$MOCK2" --name "$SESSION_C" --program claude >/dev/null

# --- seed two sessions in the (default) mock repo ---------------------------
echo ">>> creating sessions $SESSION_A, $SESSION_B ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_A" --program claude >/dev/null
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_B" --program claude >/dev/null

# Give the workspaces a moment to launch (worktree + tmux pane) so the rail lists
# them and the fake agent's marker is on-screen for the attach flow.
for i in $(seq 1 30); do
    count="$("$BIN" sessions list 2>/dev/null | grep -c '"title"' || true)"
    if [ "${count:-0}" -ge 3 ]; then
        break
    fi
    sleep 1
done

# --- seed a scheduled task (#1592 Phase 5 PR8) ------------------------------
# These tasks are armed on the daemon's real scheduler, so quietness has to be a
# property of their schedule rather than an assumption about when CI starts. The
# top of the hour twelve clock-hours ahead is always 11-12 hours away, well past
# the far end of this ~35-minute suite. One shared expression covers every seeded
# daily task below so a new fixture cannot quietly fall back to a fixed wall-clock
# hour. It remains an ordinary enabled daily schedule: the deliberately old task
# below is still overdue now and will still fire at its next occurrence (#4213).
FIXTURE_HOUR="$(( ( $(date +%-H) + 12 ) % 24 ))"
FIXTURE_CRON="0 $FIXTURE_HOUR * * *"

# So the tasks view is non-empty on load. A cron task needs a prompt (there is no
# event line to fall back to); it just has to exist for the list + the
# enable/disable/trigger/remove flows.
echo ">>> seeding task $SEEDED_TASK ..."
"$BIN" tasks add --repo "$MOCK" --name "$SEEDED_TASK" --prompt "echo scheduled" --cron "$FIXTURE_CRON" >/dev/null

# A task that is already OVERDUE on arrival (#3626), so the web's schedule-health
# rendering has something to render without the test waiting out a cron window.
#
# It goes in over the daemon's own AddTask route rather than through `af tasks
# add`, because the CLI has no way to say "created a month ago" — and the store
# deliberately KEEPS an earlier created_at while clamping a future one, exactly so
# a migration can import real history (task.resetStoreOwnedFields). With no
# last_run_at, the derivation measures lateness from that creation time, so a
# daily task created 30 days ago is overdue the moment the daemon reads it — about
# thirty missed occurrences. No clock manipulation, no hand-edited tasks.json, and
# no waiting.
#
# The shared cron above is load-bearing here too. A next occurrence inside the run
# would actually FIRE: the daemon would stamp last_run_at, the task would stop being
# overdue, and the assertion would fail while also launching an agent run nobody
# asked for. Local hour, not UTC: a schedule with no zone is evaluated in the
# location of the clock handed to it, and that is the daemon's (#3626 review).
echo ">>> seeding overdue task $OVERDUE_TASK ..."
OVERDUE_CREATED="$(date -u -d '30 days ago' +%Y-%m-%dT%H:%M:%SZ)"
curl -sS -X POST "$BASE_URL/v1/AddTask" \
  -H 'Content-Type: application/json' \
  -d "{\"task\":{\"id\":\"3626dead\",\"name\":\"$OVERDUE_TASK\",\"prompt\":\"echo overdue\",\"cron_expr\":\"$FIXTURE_CRON\",\"project_path\":\"$MOCK\",\"program\":\"claude\",\"enabled\":true,\"created_at\":\"$OVERDUE_CREATED\"},\"actor\":\"api\"}" \
  >/dev/null

# A task in the THIRD repo, which has NO session (redesign PR2, Greptile Fix 1): this
# makes MOCK3 a TASK-ONLY project so the harness can prove it lists in the switcher
# and its tasks scope correctly.
echo ">>> seeding task-only project $MOCK3 (task $TASK3_NAME, no session) ..."
"$BIN" tasks add --repo "$MOCK3" --name "$TASK3_NAME" --prompt "echo mock3" --cron "$FIXTURE_CRON" >/dev/null

# --- seed a web-tab session (feat: web/iframe tabs) -------------------------
# A tiny loopback HTTP server serves a deterministic marker; a LOCAL web tab
# points at it (exercising the daemon reverse-proxy + iframe render), and an
# EXTERNAL web tab points at a host the Playwright test intercepts (exercising the
# direct-iframe + blocked-embedding fallback).
echo ">>> starting web-tab preview server on 127.0.0.1:$WEBTAB_PORT ..."
cat >/work/webtab-server.js <<EOF
const http = require("http");
http
  .createServer((req, res) => {
    res.setHeader("content-type", "text/html");
    res.end('<!doctype html><html><body><h1 id="marker">$WEBTAB_LOCAL_MARKER</h1><p>path=' + req.url + "</p></body></html>");
  })
  .listen($WEBTAB_PORT, "127.0.0.1");
EOF
node /work/webtab-server.js &
WEBTAB_SERVER_PID=$!

# --- install the fake code-server (feat: VS Code tabs) ----------------------
# Named "code-server" on PATH so the daemon DETECTS it exactly as it would a real
# install. It honors the flags the daemon actually passes (--socket/--socket-mode,
# and the positional worktree) and serves a deterministic marker, so the Playwright
# test proves the daemon spawned it on ITS socket, rooted at the session's
# worktree, and reverse-proxied it into the pane.
#
# THE SOCKET IS THE CONTRACT, and it is the one thing this fake must not get wrong.
# The daemon reaches an editor by DIALING the unix socket it named on the child's
# argv (daemon/vscode_socket.go): a fake that binds anything else is spawned,
# detected, and never reachable — the proxy dials a socket nobody created and the
# pane times out 30s later with no error anywhere, because startOne discards the
# child's stdout/stderr. That is exactly how this fixture broke in #1895: it still
# demanded the --bind-addr of the pre-#1873 TCP transport and exit(2)'d on a
# socket-bound spawn, turning a green product into a red gate.
#
# So: keep vscodeArgs (daemon/vscode_server.go) and this parser in lockstep. That
# is not left to review — daemon/vscode_selftest_fixture_test.go derives the
# contract from vscodeArgs and fails in `go test`, in milliseconds, naming the
# flag. (The exit(2) below cannot: its message goes to the discarded stderr, which
# is precisely why #1895 surfaced only as a timeout.)
echo ">>> installing the fake code-server on PATH ..."
cat >/usr/local/bin/code-server <<EOF
#!/usr/bin/env node
const http = require("http");
const fs = require("fs");
// Only these flags take a value; a bare word after a boolean flag is the folder.
// --socket/--socket-mode MUST be listed: unlisted, their values parse as the
// positional worktree and the folder assertion reads a socket path.
const valueFlags = new Set(["--socket", "--socket-mode", "--auth", "--config"]);
const args = process.argv.slice(2);
let socketPath = "";
let socketMode = "";
let folder = "";
for (let i = 0; i < args.length; i++) {
  if (valueFlags.has(args[i])) {
    if (args[i] === "--socket") { socketPath = args[i + 1]; }
    if (args[i] === "--socket-mode") { socketMode = args[i + 1]; }
    i++;
    continue;
  }
  if (!args[i].startsWith("--")) { folder = args[i]; }
}
if (!socketPath) { console.error("fake code-server: no --socket"); process.exit(2); }
const server = http.createServer((req, res) => {
  res.setHeader("content-type", "text/html");
  res.end(
    '<!doctype html><html><body><h1 id="marker">$VSCODE_MARKER</h1>' +
      '<p id="folder">' + folder + "</p><p id=\"path\">" + req.url + "</p></body></html>",
  );
});
// code-server upgrades WebSockets on every path; mirror that so the proxy's WS
// relay is exercised rather than 404'd.
server.on("upgrade", (req, sock) => { sock.destroy(); });
// Bind the socket the daemon named. The daemon unlinked it first (startOne), so
// there is nothing to clear here; the mode is applied AFTER listen because that is
// when the file exists — the same order real code-server uses, and the reason the
// daemon forces 0600 itself rather than trusting the child (vscode_socket.go).
server.listen(socketPath, () => {
  if (socketMode) { fs.chmodSync(socketPath, parseInt(socketMode, 8)); }
});
EOF
chmod +x /usr/local/bin/code-server
# A VITE-SHAPED app: a document under /app/ whose assets are referenced the three
# ways real dev servers reference them.
echo ">>> starting vite-shaped preview server on 127.0.0.1:$VITE_PORT ..."
cat >/work/vite-server.js <<EOF
const http = require("http");
const PAGE = [
  "<!doctype html><html><head>",
  // SIBLING: resolves to /app/x.css through the mirrored prefix.
  '<link rel="stylesheet" href="x.css">',
  // PARENT-RELATIVE: resolves to /shared.css — inside the prefix only because the
  // proxy URL mirrors the target's DEPTH.
  '<link rel="stylesheet" href="../shared.css">',
  // ABSOLUTE: resolves against the ORIGIN ROOT and escapes the prefix entirely.
  // Nothing can route it back (#1811) — it must 404, not get the SPA shell.
  '<script src="/assets/app.js"></script>',
  '</head><body><h1 id="marker">$VITE_MARKER</h1>',
  '<p id="sib">sibling</p><p id="par">parent</p></body></html>',
].join("");
http
  .createServer((req, res) => {
    const path = req.url.split("?")[0];
    if (path === "/app/viewer.html") {
      res.setHeader("content-type", "text/html");
      res.end(PAGE);
      return;
    }
    if (path === "/app/x.css") {
      res.setHeader("content-type", "text/css");
      res.end("#sib{color:rgb(1,2,3)}");
      return;
    }
    if (path === "/shared.css") {
      res.setHeader("content-type", "text/css");
      res.end("#par{color:rgb(4,5,6)}");
      return;
    }
    if (path === "/assets/app.js") {
      res.setHeader("content-type", "application/javascript");
      res.end('document.title=" $VITE_ABS_TITLE ";');
      return;
    }
    res.statusCode = 404;
    res.end("404 File not found: " + path);
  })
  .listen($VITE_PORT, "127.0.0.1");
EOF
node /work/vite-server.js &
VITE_SERVER_PID=$!

# A PLAIN static dev server for the per-tab port pool (#8816): no CORS headers at
# all, like `python3 -m http.server`. Its page uses everything the shared mirror
# breaks: a fetch of its own data, localStorage, an absolute-path script and a
# WebSocket. /ok/ is the one site that answers Access-Control-Allow-Origin: null,
# so it works on the mirror too and must never get the hint. /__log lists the
# Cookie header and query of every request it served, so the spec can prove no
# af credential ever reached it.
echo ">>> starting plain pool-app server on 127.0.0.1:$POOL_APP_PORT ..."
cat >/work/pool-app.js <<'POOLEOF'
const http = require("http");
const crypto = require("crypto");
const seen = [];
let served = 0;
const page = (label) => [
  "<!doctype html><html><head><title>pool " + label + "</title>",
  // /ok/ also loads a self-hosted webfont and a crossorigin image, neither of
  // which its server grants: Chromium fetches both in CORS mode, and a site whose
  // only failures are those still works, so it must never get the hint.
  label === "ok" ? "<style>@font-face{font-family:okf;src:url(f.woff2)}body{font-family:okf,serif}</style>" : "",
  '<script src="/abs.js"></script></head><body>',
  '<h1 id="label">' + label + '</h1><p id="served">' + (++served) + '</p><p id="abs">abs-missing</p><p id="fetch">pending</p><p id="store">pending</p><p id="ws">pending</p>',
  "<script>",
  "if (window.__abs) document.getElementById('abs').textContent = window.__abs;",
  "fetch('data.txt').then(function (r) { return r.text(); }).then(function (t) { document.getElementById('fetch').textContent = t; },",
  "  function () { document.getElementById('fetch').textContent = 'fetch-failed'; });",
  "try { var n = Number(localStorage.getItem('visits') || '0') + 1; localStorage.setItem('visits', String(n));",
  "  document.getElementById('store').textContent = 'visits=' + n; } catch (e) { document.getElementById('store').textContent = 'storage-throws'; }",
  "try { var ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws');",
  "  ws.onopen = function () { ws.send('ping'); };",
  "  ws.onmessage = function (e) { document.getElementById('ws').textContent = e.data; ws.close(); };",
  "  ws.onerror = function () { document.getElementById('ws').textContent = 'ws-failed'; };",
  "} catch (e) { document.getElementById('ws').textContent = 'ws-throws'; }",
  // /sw/ also tries to register a service worker that would hijack every
  // navigation on its origin, including the next owner's bootstrap.
  label === "sw" ? "if (!navigator.serviceWorker) document.getElementById('sw').textContent = 'sw-unavailable'; else navigator.serviceWorker.register('/sw.js').then(function () { document.getElementById('sw').textContent = 'sw-registered'; }, function () { document.getElementById('sw').textContent = 'sw-refused'; });" : "",
  "</script>" + (label === "sw" ? '<p id="sw">pending</p>' : "") + (label === "ok" ? '<img crossorigin src="i.png" alt="">' : "") + "</body></html>",
].join("");
const server = http.createServer((req, res) => {
  const [path, query] = req.url.split("?");
  if (path === "/__log") {
    res.setHeader("content-type", "application/json");
    res.end(JSON.stringify(seen));
    return;
  }
  seen.push({ path, query: query || "", cookie: req.headers.cookie || "", origin: req.headers.origin || "" });
  const m = path.match(/^\/([a-z]+)\/(data\.txt)?$/);
  if (m && !m[2]) {
    // /cache/ asks to be cached for a year, as a careless dev server might.
    if (m[1] === "cache") res.setHeader("cache-control", "max-age=31536000, immutable");
    res.setHeader("content-type", "text/html");
    res.end(page(m[1]));
    return;
  }
  if (m && m[2]) {
    if (m[1] === "ok") res.setHeader("access-control-allow-origin", "null");
    res.setHeader("content-type", "text/plain");
    res.end("data:" + m[1]);
    return;
  }
  if (path === "/ok/f.woff2" || path === "/ok/i.png") {
    // No Access-Control-Allow-Origin: a plain static server's answer.
    res.setHeader("content-type", path.endsWith(".png") ? "image/png" : "font/woff2");
    res.end("not-really-" + path);
    return;
  }
  if (path === "/sw.js") {
    res.setHeader("content-type", "application/javascript");
    res.end("self.addEventListener('fetch', function (e) { if (e.request.mode === 'navigate') e.respondWith(new Response('<h1 id=\\\"label\\\">hijacked</h1>', { headers: { 'content-type': 'text/html' } })); });");
    return;
  }
  if (path === "/abs.js") {
    res.setHeader("content-type", "application/javascript");
    res.end("window.__abs = 'abs-ok';");
    return;
  }
  res.statusCode = 404;
  res.end("404 File not found: " + path);
});
// A minimal RFC 6455 echo: answers the first "ping" text frame with "pong".
server.on("upgrade", (req, sock) => {
  if (req.url.split("?")[0] !== "/ws") { sock.destroy(); return; }
  seen.push({ path: "/ws", query: "", cookie: req.headers.cookie || "", origin: req.headers.origin || "" });
  const accept = crypto.createHash("sha1").update(req.headers["sec-websocket-key"] + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").digest("base64");
  sock.write("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n");
  sock.on("data", (buf) => {
    if ((buf[0] & 0x0f) !== 1) { sock.end(); return; }
    const len = buf[1] & 0x7f;
    const mask = buf.subarray(2, 6);
    const data = Buffer.from(buf.subarray(6, 6 + len).map((b, i) => b ^ mask[i % 4])).toString();
    if (data === "ping") sock.write(Buffer.from([0x81, 4, 0x70, 0x6f, 0x6e, 0x67]));
  });
  sock.on("error", () => {});
});
server.listen(Number(process.env.POOL_APP_PORT), "127.0.0.1");
POOLEOF
POOL_APP_PORT="$POOL_APP_PORT" node /work/pool-app.js &
POOL_APP_PID=$!

# The web UI and the pool ports on this container's own non-loopback address, as
# tailscale serve puts them on a tailnet address: a plain-HTTP origin that is NOT
# a secure context (browsers count only loopback and https as one). Clear-Site-Data
# does nothing there, which is what tab-origin-pool.spec.ts's cache test needs. A
# plain TCP forwarder, so the daemon sees a loopback peer, exactly as behind a
# same-host proxy; the spec adds the address to network.allowed_hosts for itself.
LAN_HOST="$(hostname -I 2>/dev/null | awk '{print $1}')"
FWD_PID=""
if [ -n "$LAN_HOST" ]; then
    echo ">>> forwarding $LAN_HOST:{8899,$POOL_PORTS} to loopback ..."
    cat >/work/lan-forward.js <<'FWDEOF'
const net = require("net");
const host = process.env.LAN_HOST;
for (const p of process.env.FWD_PORTS.split(",")) {
  net.createServer((c) => {
    const u = net.connect(Number(p), "127.0.0.1");
    c.pipe(u);
    u.pipe(c);
    u.on("error", () => c.destroy());
    c.on("error", () => u.destroy());
  }).listen(Number(p), host);
}
FWDEOF
    FWD_PORTS="8899,$(seq -s, "${POOL_PORTS%-*}" "${POOL_PORTS#*-}")" LAN_HOST="$LAN_HOST" node /work/lan-forward.js &
    FWD_PID=$!
fi

echo ">>> creating web-tab session $SESSION_WEB ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_WEB" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_WEB" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
# A local web tab (daemon-proxied) named "preview" and an external one named
# "external", so the Playwright test can address each by its tab label.
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_WEB" --kind web --port "$WEBTAB_PORT" --name preview >/dev/null
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_WEB" --kind web --url "$WEBTAB_EXTERNAL_URL" --name external >/dev/null

# --- #1809: a web tab must survive archive -> restore ------------------------
# Drive the issue's exact CLI repro against the real daemon: a session with a web
# tab AND a process tab is archived (the documented restorable reap path) and then
# restored. Archive used to truncate the roster to the agent tab, silently erasing
# the web tab's URL with no way to recover it. The Playwright test then proves the
# restored web tab still renders LIVE through the daemon proxy — not merely that a
# row survived in JSON.
echo ">>> creating archive/restore web-tab session $SESSION_WEB_RESTORED (#1809) ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_WEB_RESTORED" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_WEB_RESTORED" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_WEB_RESTORED" --kind web --port "$WEBTAB_PORT" --name webpreview >/dev/null
# A process tab alongside it: it must NOT come back (its tmux is torn down at
# archive time, #1028) — the fix is kind-aware, not a blanket "keep everything".
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_WEB_RESTORED" --command "sleep 300" --name watcher >/dev/null
"$BIN" sessions archive "$SESSION_WEB_RESTORED" --repo "$MOCK" >/dev/null
"$BIN" sessions restore "$SESSION_WEB_RESTORED" --repo "$MOCK" >/dev/null
# Fail loudly HERE if the roster did not survive, so a regression reads as "the
# archive dropped the web tab" rather than a downstream Playwright selector miss.
if ! "$BIN" sessions get "$SESSION_WEB_RESTORED" | grep -q webpreview; then
    echo "FATAL: the web tab did not survive archive -> restore (#1809)" >&2
    "$BIN" sessions get "$SESSION_WEB_RESTORED" >&2
    exit 1
fi

# --- #1809 follow-up: an ARCHIVED session's preserved web tab is INERT --------
# A session left ARCHIVED with a preserved web tab, so the harness can assert the
# two gates the preservation made reachable: the daemon must refuse to proxy the
# stored loopback URL (an archived session is inert — the port may host something
# else now), and the tab must not be deletable before the restore that was supposed
# to bring it back.
echo ">>> creating archived-web-tab session $SESSION_WEB_SHELVED (#1809 follow-up) ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_WEB_SHELVED" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_WEB_SHELVED" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_WEB_SHELVED" --kind web --port "$WEBTAB_PORT" --name shelvedweb >/dev/null
"$BIN" sessions archive "$SESSION_WEB_SHELVED" --repo "$MOCK" >/dev/null
# The CLI half of the tab-delete gate, end to end through the real daemon: deleting
# the preserved tab while archived must be REFUSED with an actionable message, and
# the record must still carry the URL afterwards.
if "$BIN" sessions tab-delete --repo "$MOCK" "$SESSION_WEB_SHELVED" --name shelvedweb >/dev/null 2>&1; then
    echo "FATAL: tab-delete succeeded on an archived session; the preserved URL is strippable (#1809)" >&2
    exit 1
fi
if ! "$BIN" sessions get "$SESSION_WEB_SHELVED" | grep -q shelvedweb; then
    echo "FATAL: the archived session's preserved web tab is gone after a refused tab-delete (#1809)" >&2
    "$BIN" sessions get "$SESSION_WEB_SHELVED" >&2
    exit 1
fi

# --- a fully-archived-only repo (#6178/#6209/#7057 deep-link visit) ------------
# Create one session in MOCK_ARCH and archive it, leaving the repo with NO live
# session, NO task, and NO registration — the post-#1735-delete condition a deep
# link (#/session/<id>) to its archived session must hold through the resync.
echo ">>> creating archived-only-repo session $SESSION_ARCH (#6178/#6209/#7057 visit) ..."
"$BIN" sessions create --repo "$MOCK_ARCH" --name "$SESSION_ARCH" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_ARCH" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions archive "$SESSION_ARCH" --repo "$MOCK_ARCH" >/dev/null

# --- the mirror-path (#1806/#1811) session -----------------------------------
# One web tab targeting a SUBDIRECTORY document with sibling / parent-relative /
# absolute assets.
echo ">>> creating web-tab session $SESSION_VITE ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_VITE" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_VITE" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_VITE" --kind web \
    --url "http://127.0.0.1:$VITE_PORT/app/viewer.html" --name vite >/dev/null

# --- the per-tab port pool session (#8816) ----------------------------------
# Created empty of web tabs: tab-origin-pool.spec.ts adds its own, named per
# browser project, so the chromium and webkit passes never share a tab (or the
# daemon's per-tab event rate limit).
echo ">>> creating pool session $SESSION_POOL ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_POOL" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_POOL" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done

# --- the #1810 misroute session ---------------------------------------------
# The tab layout is load-bearing, reproducing #1810's SILENT wrong-server shape:
#
#   0 agent
#   1 lower  -> :WEBTAB_PORT  (AF_WEBTAB_LOCAL_OK)
#   2 mis    -> :VITE_PORT/app/viewer.html  (AF_VITE_OK)   <-- a pane opens on this
#   3 after  -> :WEBTAB_PORT  (AF_WEBTAB_LOCAL_OK)
#
# Closing "lower" shifts mis 2->1 and after 3->2. An ORDINAL-keyed iframe minted at
# index 2 would then serve "after" — a DIFFERENT app, HTTP 200, no error, no reload.
# Keyed by the stable tab id, the pane keeps showing mis's own dev server.
echo ">>> creating web-tab session $SESSION_MIS ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_MIS" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_MIS" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_MIS" --kind web --port "$WEBTAB_PORT" --name lower >/dev/null
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_MIS" --kind web \
    --url "http://127.0.0.1:$VITE_PORT/app/viewer.html" --name mis >/dev/null
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_MIS" --kind web --port "$WEBTAB_PORT" --name after >/dev/null

# --- the dead-dev-server session (#1813) ------------------------------------
# A web tab pointing at a loopback port nothing listens on. The daemon proxies it
# and gets ECONNREFUSED, so the mirror path answers 502 with the {data,error}
# envelope — which the pane used to render verbatim, as text, as the "preview".
# tab-create validates the URL's SYNTAX only (it never probes the port), so a dead
# target is stageable through the ordinary CLI: no store surgery needed.
echo ">>> creating dead-dev-server session $SESSION_DEAD (#1813) ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_DEAD" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_DEAD" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_DEAD" --kind web --port "$DEAD_PORT" --name deadport >/dev/null
# Fail loudly HERE if the port is somehow live: the whole fixture is the ABSENCE of
# a server, and a regression would otherwise read as a confusing Playwright miss.
if curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$PREVIEW_PORT/"; then
    echo "FATAL: something is listening on $PREVIEW_PORT; the per-tab preview origin needs it free (#1856)" >&2
    exit 1
fi
if curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$DEAD_PORT/"; then
    echo "FATAL: something is listening on $DEAD_PORT; the dead-dev-server fixture needs it free (#1813)" >&2
    exit 1
fi

# --- the rename/reorder session (#1813) -------------------------------------
# Tabs in creation order: [agent, alpha(web), beta(process), gamma(process)]. The
# order is the fixture — a reorder test has to permute something known — and the
# kinds are the renameable ones (web/process), since agent/shell labels ignore their
# name and the daemon refuses to rename them.
echo ">>> creating rename/reorder session $SESSION_ORDER (#1813) ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_ORDER" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_ORDER" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_ORDER" --kind web --port "$WEBTAB_PORT" --name alpha >/dev/null
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_ORDER" --command "sleep 300" --name beta >/dev/null
"$BIN" sessions tab-create --repo "$MOCK" "$SESSION_ORDER" --command "sleep 300" --name gamma >/dev/null

# --- the #2347 geometry-reclaim session --------------------------------------
# Seeded, not created mid-test: a launch dependency inside the assertion window
# would add a second flake class to the one being removed. Nothing but the #2347
# spec may open tabs on it — any extra roster churn widens the window in which a
# pane's rebind to a newly created tab re-strands the just-activated pane
# (run 42244518786).
echo ">>> creating geometry session $SESSION_GEOM (#2347) ..."
"$BIN" sessions create --repo "$MOCK" --name "$SESSION_GEOM" --program claude >/dev/null
for i in $(seq 1 30); do
    if "$BIN" sessions get "$SESSION_GEOM" >/dev/null 2>&1; then
        break
    fi
    sleep 1
done

# --- seed the URL-less web tab through the daemon's OWN store (#1818) -------
# ORDER MATTERS: this block STOPS the daemon to write its store, so it must come
# after every seeding step that drives the live daemon over the CLI (the #1809
# archive/restore sessions above). The archived + restored records persist, and the
# restarted daemon reloads them — which the assertions below rely on.
#
# A web tab with no target is a MALFORMED/older record, and three live guards
# refuse to mint one (CreateTab's "requires a target", NormalizeWebTabURL, and
# AddWebTab's "requires a non-empty URL"), so there is no API/CLI call that can
# stage it — and weakening a real user-facing validation to let a test in would be
# the wrong trade. The honest way to stage a legacy record is to write it the way an
# older version would have and let the daemon load it: `url` is omitempty, so a tab
# record with no url field IS that shape, and restoreLocalTabs backfills its stable
# id on load.
#
# Seeding it in the daemon's own store — rather than rewriting a Snapshot inside the
# browser, which is what this used to do — is the point of #1818. The daemon then
# serves the tab on BOTH planes, so the Snapshot and every session.updated agree
# about it. The old browser-side mock only patched the Snapshot, so any
# session.updated (which tab changes now emit, #1812) overwrote the projection with
# the real roster and silently deleted the injected tab mid-test: a flake. There is
# nothing left to race here, and no sleep or retry propping it up.
#
# The daemon is the single writer of instances.json (#960), so it must be stopped
# before the file is touched and restarted to pick the record up. `wait` blocks until
# it is really gone — no sleep. Nothing else is in flight at this point (all seeding
# is done, Playwright has not started), so this cannot race session creation the way
# an auto-update restart once did (#1596).
echo ">>> seeding the URL-less web tab ($NOURL_TAB) into the daemon's store ..."
kill "$DAEMON_PID" 2>/dev/null || true
wait "$DAEMON_PID" 2>/dev/null || true

cat >/work/seed-nourl.js <<'EOF'
const fs = require("fs");
const path = require("path");
const [home, title, tab] = process.argv.slice(2);
// Per-repo store: $AGENT_FACTORY_HOME/instances/<repoID>/instances.json. Find the
// file holding the session by title rather than deriving the repo id.
const dir = path.join(home, "instances");
let patched = false;
for (const repoID of fs.readdirSync(dir)) {
  const file = path.join(dir, repoID, "instances.json");
  if (!fs.existsSync(file)) continue;
  const raw = JSON.parse(fs.readFileSync(file, "utf8"));
  // v1 is an envelope ({schema_version, instances}); v0 was a bare array. Keep
  // whichever shape is on disk so the daemon's own migrator still sees what it wrote.
  const instances = Array.isArray(raw) ? raw : raw.instances;
  for (const inst of instances ?? []) {
    if (inst.title !== title) continue;
    // kind 3 = TabKindWeb. No `url` key at all — the legacy shape, not url:"".
    (inst.tabs = inst.tabs ?? []).push({ name: tab, kind: 3 });
    patched = true;
  }
  if (patched) {
    fs.writeFileSync(file, JSON.stringify(raw));
    break;
  }
}
if (!patched) {
  console.error(`seed-nourl: no session titled ${title} under ${dir}`);
  process.exit(1);
}
EOF
node /work/seed-nourl.js "$HOME_DIR" "$SESSION_WEB" "$NOURL_TAB"

echo ">>> restarting the daemon so it loads the seeded record ..."
start_daemon
wait_for_listener

# --- run the Playwright harness ---------------------------------------------
echo ">>> installing web deps + running the Playwright harness ..."
cd /work/web
# The image already carries the matching Chromium build; skip npm's browser
# download and use the bundled one.
export PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
npm ci --no-audit --no-fund

# Everything Playwright writes below lands in the bind-mounted results dir as
# ROOT, and the ownership hand-back in cleanup() only runs on a graceful exit. A
# container killed with SIGKILL — the docker daemon dying, `docker rm -f`, the CI
# job timeout — runs no trap at all, and that is exactly the case the mount is
# meant to rescue, so the rescued files would be root-owned 0755 directories the
# developer cannot delete without sudo. A permissive umask makes them removable on
# every path, trap or no trap; cleanup() still fixes ownership when it can.
umask 000

export AF_WEB_BASE_URL="$BASE_URL"
export AF_WEB_SESSION_A="$SESSION_A"
export AF_WEB_SESSION_B="$SESSION_B"
export AF_WEB_SESSION_C="$SESSION_C"
export AF_WEB_SESSION_WEB="$SESSION_WEB"
export AF_WEB_SESSION_WEB_RESTORED="$SESSION_WEB_RESTORED"
export AF_WEB_SESSION_WEB_SHELVED="$SESSION_WEB_SHELVED"
export AF_WEB_SESSION_ARCH_ONLY="$SESSION_ARCH"
export AF_WEB_READY_MARKER="$READY_MARKER"
export AF_WEB_TASK_NAME="$SEEDED_TASK"
export AF_WEB_TASK_CRON="$FIXTURE_CRON"
export AF_WEB_OVERDUE_TASK="$OVERDUE_TASK"
export AF_WEB_TASK3_NAME="$TASK3_NAME"
export AF_WEBTAB_LOCAL_MARKER="$WEBTAB_LOCAL_MARKER"
export AF_WEBTAB_EXTERNAL_URL="$WEBTAB_EXTERNAL_URL"
export AF_VSCODE_MARKER="$VSCODE_MARKER"
export AF_WEB_SESSION_VITE="$SESSION_VITE"
export AF_WEB_SESSION_MIS="$SESSION_MIS"
export AF_WEB_SESSION_DEAD="$SESSION_DEAD"
export AF_WEB_SESSION_ORDER="$SESSION_ORDER"
export AF_WEB_SESSION_GEOM="$SESSION_GEOM"
export AF_WEB_DEAD_PORT="$DEAD_PORT"
export AF_VITE_MARKER="$VITE_MARKER"
export AF_VITE_ABS_TITLE="$VITE_ABS_TITLE"
export AF_WEBTAB_NOURL_NAME="$NOURL_TAB"
export AF_WEB_PREVIEW_PORT="$PREVIEW_PORT"
export AF_POOL_PORTS="$POOL_PORTS"
export AF_LOOPBACK_POOL_PORTS="$LOOPBACK_POOL_PORTS"
export AF_POOL_APP_PORT="$POOL_APP_PORT"
export AF_WEB_SESSION_POOL="$SESSION_POOL"
export AF_LAN_HOST="${LAN_HOST:-}"
# The af CLI + the mock repo it targets, so a test can mutate state OUT-OF-BAND —
# as an agent or a script does, from outside the browser — and assert the open SPA
# reacts to the daemon's event (#1812). AGENT_FACTORY_HOME is already exported
# above, so the CLI resolves the same throwaway home as the daemon under test.
export AF_BIN="$BIN"
export AF_MOCK_REPO="$MOCK"
export AF_MOCK_REPO_EMPTY="$MOCK_EMPTY"
export AF_BROWSE_ROOT="$BROWSE"
export AF_BROWSE_L1="$BROWSE_L1"
export AF_BROWSE_L2="$BROWSE_L2"
export AF_BROWSE_REPO="$BROWSE_REPO"
export AF_BROWSE_PLAIN="$BROWSE_PLAIN"
export AF_BROWSE_DOOMED="$BROWSE_DOOMED"

# Extra `playwright test` arguments, so investigating a flake does not require
# hand-editing this file inside the image (#3482). Unset = the whole suite, exactly
# as before. Deliberately unquoted so a caller can pass several words, e.g.
# AF_PLAYWRIGHT_ARGS='-g 2549 --repeat-each=15' make web-selftest-container
# shellcheck disable=SC2086
npx playwright test ${AF_PLAYWRIGHT_ARGS:-}
