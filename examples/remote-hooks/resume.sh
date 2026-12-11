#!/usr/bin/env bash
# Skeleton resume_cmd for the Agent Factory remote-hook backend's idle pause
# (#5571). Wakes a sandbox pause_cmd suspended.
#
# Args:   --name <slug>
# stdout: anything (kept for diagnostics only — not parsed)
# stderr: progress logs
#
# CONTRACT: exit 0 ONLY once the host is reachable again — af dials the
# agent-server/ssh immediately after. A provider "resume accepted" is not
# "reachable": wait for the health check, not the API ack. Cold workers can
# take minutes to come back; the budget is 10 minutes (see Script timeouts in
# docs/remote-hooks.md), so prefer one --wait over a polling loop of your own
# where the provider offers it.
#
# See docs/remote-hooks.md for the full contract.

set -euo pipefail

NAME=""
while [[ $# -gt 0 ]]; do
  case $1 in
    --name) NAME="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[[ -n "$NAME" ]] || { echo "Error: --name is required" >&2; exit 1; }

echo "Resuming session $NAME..." >&2

# TODO: Replace with your provider's resume-and-wait call, e.g.:
#   myprovider resume "$NAME" --wait
#   myprovider wait-healthy "$NAME"   # do not skip this — reachability is the contract

echo "{\"resumed\": true}"
