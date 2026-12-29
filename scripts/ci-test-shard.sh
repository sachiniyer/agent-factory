#!/usr/bin/env bash
# One leg of PR Validation's Linux Test, split in two (#8671).
#
# The daemon package is the long pole of the suite: its tests run serially,
# because its package-var seams forbid t.Parallel(). So each shard runs half of
# the daemon tests and, at the same time, every second other package:
#
#   daemon: shard 1 the tests that sort before the median name, shard 2 the
#           rest (scripts/testshard);
#   others: go list's packages without daemon, dealt alternately, shard 1 the
#           first, third, fifth…
#
# Both splits are derived here on every run: no hand-kept list, and a test or
# package added later lands in exactly one shard by construction. Before
# running anything, each shard asks go test itself which daemon tests its regex
# selects and fails unless that is exactly its half, so between them the two
# shards run every test `go test -list` reports, once.
#
# The flags are the probe step's too (.github/scripts/pr-probe.test.js keeps
# them equal). -timeout is explicit rather than Go's default 10m per package
# (#3580): a package timeout is not a test failure, Go kills the binary and
# names no slow test, so the budget sits far above the measured time.
set -uo pipefail

shard="${1:?usage: ci-test-shard.sh <1|2>}"
flags=(-v -race -count=1 -timeout 30m)
tmp="${RUNNER_TEMP:-$(mktemp -d)}"
daemon_pkg="$(go list ./daemon/)" || exit 1

# Every package but daemon, dealt alternately between the shards. Captured into a variable and checked,
# never piped straight into the read loop below: a pipe drops go list's exit status, and
# an empty list would make `go test` run only the module root, so a shard could
# go green without the other packages ever running (#8839 review).
if ! all_pkgs="$(go list ./...)"; then
  echo "::error::go list ./... failed, so shard $shard cannot know which packages to test."
  exit 1
fi
if [ -z "$all_pkgs" ]; then
  echo "::error::go list ./... printed no packages."
  exit 1
fi
if ! grep -qxF "$daemon_pkg" <<< "$all_pkgs"; then
  echo "::error::go list ./... does not list $daemon_pkg, so the split below would not cover what it claims to."
  exit 1
fi
others_list="$(grep -vxF "$daemon_pkg" <<< "$all_pkgs")"
if [ -z "$others_list" ]; then
  echo "::error::go list ./... lists no package but $daemon_pkg."
  exit 1
fi
# Line N goes to shard 1 when N is odd and to shard 2 when it is even.
# With 90+ packages an empty share is always a fault, never a shard with
# nothing to do: fail rather than go green on the daemon half alone (#8844
# review).
if ! mine="$(awk -v shard="$shard" 'NR % 2 == shard % 2' <<< "$others_list")"; then
  echo "::error::could not deal the packages to shard $shard."
  exit 1
fi
if [ -z "$mine" ]; then
  echo "::error::shard $shard was dealt no packages besides $daemon_pkg."
  exit 1
fi
# A read loop, not mapfile: macOS runs this script's tests under its system
# bash 3.2, which has no mapfile (#8884). $mine is non-empty (checked above),
# so others is never empty and "${others[@]}" is safe under set -u there too.
others=()
while IFS= read -r pkg; do
  others+=("$pkg")
done <<< "$mine"

# The same -race build the run below uses, so listing costs no extra compile.
go test -race -list '.*' ./daemon/ > "$tmp/daemon-all.txt" || exit 1
re="$(go run ./scripts/testshard -list "$tmp/daemon-all.txt" -shard "$shard")" || exit 1
go test -race -list "$re" ./daemon/ > "$tmp/daemon-selected.txt" || exit 1
go run ./scripts/testshard -list "$tmp/daemon-all.txt" -shard "$shard" \
  -selected "$tmp/daemon-selected.txt" > /dev/null || exit 1

go test "${flags[@]}" "${others[@]}" > "$tmp/others.log" 2>&1 &
others_pid=$!

go test "${flags[@]}" -run "$re" ./daemon/
daemon_status=$?

wait "$others_pid"
others_status=$?
echo "===== shard $shard's share of the other packages (go test exited $others_status) ====="
cat "$tmp/others.log"

if [ "$daemon_status" -ne 0 ] || [ "$others_status" -ne 0 ]; then
  echo "::error::shard $shard failed: daemon tests exited $daemon_status, the other packages $others_status"
  exit 1
fi
