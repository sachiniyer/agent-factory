#!/usr/bin/env bash
# Skeleton pause_cmd for the Agent Factory remote-hook backend's idle pause
# (#5571). Suspends the sandbox af has judged idle — memory, processes and
# files must be preserved for resume_cmd to wake into.
#
# Args:   --name <slug>
# stdout: anything (kept for diagnostics only — not parsed)
# stderr: progress logs
#
# af runs this only after quiescing the session: its own probes, keepalives,
# PTY brokers, relays, and (for provision_cmd) the ssh tunnel are already
# stopped or closed. Exit 0 once the provider confirms the host sleeps — af
# records the session paused on your word. A non-zero exit leaves the session
# RUNNING: af reconnects the transport and carries on, so a pause you are not
# sure landed should fail loudly rather than claim success.
#
# See docs/remote-hooks.md for the full contract (pause_after, the idle
# verdict, resume semantics).

set -euo pipefail

NAME=""
while [[ $# -gt 0 ]]; do
  case $1 in
    --name) NAME="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[[ -n "$NAME" ]] || { echo "Error: --name is required" >&2; exit 1; }

echo "Suspending session $NAME..." >&2

# TODO: Replace with your provider's suspend-and-wait call, e.g.:
#   myprovider suspend "$NAME" --wait
# The call must preserve the guest's memory/processes/files — that is what
# makes pause cheaper than delete+reprovision.

echo "{\"paused\": true}"
