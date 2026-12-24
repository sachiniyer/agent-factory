#!/usr/bin/env bash
# One leg of PR Validation's Linux Test, split in two (#8671).
#
# The daemon package is the long pole of the suite: its tests run serially,
# because its package-var seams forbid t.Parallel(). So each shard runs half of
# the daemon tests and, at the same time, a share of every other package:
#
#   daemon: shard 1 the tests that sort before the median name, shard 2 the
#           rest;
#   others: dealt by weight, the number of test functions each package
#           declares, heaviest first to the lighter shard.
#
# Both splits are derived here on every run (scripts/testshard): no hand-kept
# list, and a test or package added later lands in exactly one shard. Before
# running anything, each shard asks go test itself which daemon tests its regex
# selects and fails unless that is exactly its half, and testshard fails unless
# every other package is in exactly one shard.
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

# Every package and its directory. Captured into a variable and checked, never
# piped straight into the split: a pipe drops go list's exit status, and an
# empty list would make `go test` run only the module root, so a shard could go
# green without the other packages ever running (#8839 review).
if ! all_pkgs="$(go list -f '{{.ImportPath}}{{"\t"}}{{.Dir}}' ./...)"; then
  echo "::error::go list ./... failed, so shard $shard cannot know which packages to test."
  exit 1
fi
if [ -z "$all_pkgs" ]; then
  echo "::error::go list ./... printed no packages."
  exit 1
fi
if ! cut -f1 <<< "$all_pkgs" | grep -qxF "$daemon_pkg"; then
  echo "::error::go list ./... does not list $daemon_pkg, so the split below would not cover what it claims to."
  exit 1
fi
if [ -z "$(cut -f1 <<< "$all_pkgs" | grep -vxF "$daemon_pkg")" ]; then
  echo "::error::go list ./... lists no package but $daemon_pkg."
  exit 1
fi
printf '%s\n' "$all_pkgs" > "$tmp/packages.txt"
if ! mine="$(go run ./scripts/testshard -packages "$tmp/packages.txt" -exclude "$daemon_pkg" -shard "$shard")"; then
  echo "::error::could not split the packages between the shards."
  exit 1
fi
others=()
if [ -n "$mine" ]; then
  mapfile -t others <<< "$mine"
fi

# The same -race build the run below uses, so listing costs no extra compile.
go test -race -list '.*' ./daemon/ > "$tmp/daemon-all.txt" || exit 1
re="$(go run ./scripts/testshard -list "$tmp/daemon-all.txt" -shard "$shard")" || exit 1
go test -race -list "$re" ./daemon/ > "$tmp/daemon-selected.txt" || exit 1
go run ./scripts/testshard -list "$tmp/daemon-all.txt" -shard "$shard" \
  -selected "$tmp/daemon-selected.txt" > /dev/null || exit 1

others_pid=""
if [ "${#others[@]}" -gt 0 ]; then
  go test "${flags[@]}" "${others[@]}" > "$tmp/others.log" 2>&1 &
  others_pid=$!
fi

go test "${flags[@]}" -run "$re" ./daemon/
daemon_status=$?

others_status=0
if [ -n "$others_pid" ]; then
  wait "$others_pid"
  others_status=$?
  echo "===== shard $shard's share of the other packages (go test exited $others_status) ====="
  cat "$tmp/others.log"
fi

if [ "$daemon_status" -ne 0 ] || [ "$others_status" -ne 0 ]; then
  echo "::error::shard $shard failed: daemon tests exited $daemon_status, the other packages $others_status"
  exit 1
fi
