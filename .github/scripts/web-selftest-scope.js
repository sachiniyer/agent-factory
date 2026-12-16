// Decides whether a change needs the Playwright web-driver selftest (#2762).
//
// The suite is a REQUIRED gate — pr.yml's Build job lists it in `needs`, which is
// what gives a red run teeth (docs/dev/web-selftest.md, and the header on
// .github/workflows/web-selftest.yml). But it is also the most expensive thing in
// CI: a Go+Node+Chromium image, then a real daemon and a real browser. Running it
// on every PR would tax every docs typo with that; running it on none of them is
// the hole #2762 recorded. So it runs on exactly the changes that can break it.
//
// The path list below is the ONE source of truth for that decision. The `paths:`
// filter on web-selftest.yml's push trigger repeats it as literal YAML — GitHub
// gives no way to compute a trigger filter — and web-selftest-scope.test.js reads
// that file and fails if the two disagree, so the copy cannot drift silently.
//
// The workflow chooses to RUN whenever it cannot compute a diff (an unexpected
// event, a shallow clone with no base parent). This helper is only consulted with
// a real file list; "I don't know" never reaches it, because the safe answer to
// that question is to run the suite, not to ask a predicate about an empty list.

// Paths whose change can break the web selftest.
//
// **Go source is watched wholesale**, and that is a deliberate correction. The
// first cut enumerated the packages thought to matter (daemon, agentproto,
// apiproto) and was wrong twice in review: it missed the harness invocation chain,
// then missed `session/**` and `task/**` — which the entry script drives directly
// via `$BIN sessions create|list|get|archive|restore|kill|tab-create|tab-delete`
// and `$BIN tasks add`, with the spec round-tripping those flows in the browser.
//
// The second miss is the tell. The harness BUILDS AND RUNS THE WHOLE `af` BINARY,
// so the honest predicate is not "which packages did I remember?" — a question
// nobody answers correctly twice running — but "does this change any Go the binary
// is built from?", which is decidable. Enumerating packages made the filter's
// blind spots a function of my memory, and a gate whose blind spots nobody can
// enumerate is the #2762 failure one level in.
//
// The cost that argued for a narrow list is gone: measured cold on a runner the
// suite is ~4 minutes, and it runs in parallel with `Test` and `Test (macOS)`,
// which are longer — so a Go-touching PR pays approximately nothing in wall clock.
// Docs-, plugin- and prose-only PRs still skip it, which is what the filter is
// actually for.
//
//   * **/*.go, go.mod, go.sum   everything the binary is built from.
//   * web/**                    the SPA, and the committed bundle the harness serves.
//   * daemon/**                 kept alongside `**/*.go` on purpose: these also
//     agentproto/**             carry non-Go files (testdata, fixtures) that the
//     apiproto/**               suite can depend on. #1932 (a stale header) and
//                               #1894 (a detach that dropped scroll) were both
//                               found exactly this way.
//   * the harness itself — the WHOLE invocation chain, not just its middle. CI
//     runs `make web-selftest-container`, so the closure is Makefile ->
//     scripts/testbox.sh -> Dockerfile.web-selftest + web-selftest-entry.sh ->
//     copy-src.sh (the entry sources it to stage /src into /work). Miss a link and
//     a PR editing only that link merges without running the suite it just
//     changed, which is the same "reads as coverage" failure as #2762 itself.
//   * the CI wiring that decides whether it gates — a change to this file or to
//     pr.yml's Build `needs` must re-prove the gate on the PR that makes it, not
//     on some later one.
const SELFTEST_PATHS = [
  "**/*.go",
  "go.mod",
  "go.sum",
  "web/**",
  "daemon/**",
  "agentproto/**",
  "apiproto/**",
  "Makefile",
  "scripts/testbox.sh",
  "scripts/container/Dockerfile.web-selftest",
  "scripts/container/web-selftest-entry.sh",
  "scripts/container/copy-src.sh",
  ".github/workflows/web-selftest.yml",
  ".github/workflows/pr.yml",
  ".github/scripts/web-selftest-scope.js",
];

// The pull_request scope of the web selftest (#8523). On a PR the suite runs
// only when the diff touches the web client or its own harness — not on every
// Go change the way SELFTEST_PATHS does on master, which is what the
// throughput decision (2026-10-27) took off PRs. Until #8523 a PR never ran it
// at all, so #8522 (web/** only) merged an empty panel between the terminal
// header and host that broke the #2224/#3981 layout check, and master went red.
// web/** is the SPA, its committed bundle and the specs; the rest is the
// container chain the suite runs in and the wiring that schedules it.
const WEB_PR_PATHS = [
  "web/**",
  "scripts/container/Dockerfile.web-selftest",
  "scripts/container/web-selftest-entry.sh",
  ".github/workflows/web-selftest.yml",
  ".github/scripts/web-selftest-scope.js",
];

function scopeWebPr(changedPaths) {
  const matched = changedPaths.filter((path) =>
    WEB_PR_PATHS.some((pattern) => matchesPattern(pattern, path)),
  );
  return { run: matched.length > 0, matched };
}

// The narrower client-performance scope requested in #3908 review. web/**
// includes the Playwright configs, committed bundle, and per-theme goldens.
// Docs-only and CI-gate-only edits do not pay for a second container job.
//
// config/** is on the list because the Config view renders the daemon's
// manifest — keys, purposes, tiers — verbatim: a schema change there moves
// pixels (the "Config N" count and the advanced fold) without touching web/**.
// #4358 added watcher_events_per_minute under exactly that shape, the perf
// job never ran, and the committed goldens drifted until the next web PR ate
// the failure.
const PERF_PATHS = ["web/**", "app/**", "ui/**", "config/**", "scripts/perf/**", "scripts/container/**"];

function scopePerf(changedPaths) {
  const matched = changedPaths.filter((path) =>
    PERF_PATHS.some((pattern) => matchesPattern(pattern, path)),
  );
  return { run: matched.length > 0, matched };
}

// The surface the TUI driver selftest measures (#4000): the Bubble Tea app, its
// widgets and key bindings, the tmux integration it drives, and the driver and
// container harness itself. A footer copy change in ui/** broke it on master
// once (#5549 -> #5643); on a PR touching these paths it runs before merge.
// Exact paths and `dir/**` only — scripts/tui-driver*.sh is the two files it names.
const TUI_PATHS = [
  "ui/**",
  "app/**",
  "keys/**",
  "session/tmux/**",
  "scripts/tui-driver.sh",
  "scripts/tui-driver-selftest.sh",
  "scripts/testbox.sh",
  "scripts/container/**",
  ".github/workflows/tui-driver-selftest.yml",
];

function scopeTui(changedPaths) {
  const matched = changedPaths.filter((path) =>
    TUI_PATHS.some((pattern) => matchesPattern(pattern, path)),
  );
  return { run: matched.length > 0, matched };
}

// A deliberately tiny subset of GitHub's `paths:` globbing, matching what the
// trigger filter does for the three shapes actually used:
//
//   `**/*.ext`  any file with that extension, at any depth INCLUDING the root
//               (GitHub's `**` matches zero or more directories, so `**/*.go`
//               covers `main.go` as well as `daemon/x.go`)
//   `dir/**`    everything under a directory
//   anything else is an exact file path
//
// The test asserts every pattern stays one of those three — a shape this does not
// implement would be silently mismatched rather than half-supported, which is how
// a filter starts skipping the suite it exists to schedule.
function matchesPattern(pattern, path) {
  if (pattern.startsWith("**/*.")) {
    // slice(4) keeps the dot: "**/*.go" -> ".go", so "cargo.go" matches on the
    // extension but "going.md" cannot match on a bare suffix.
    return path.endsWith(pattern.slice(4));
  }
  if (pattern.endsWith("/**")) {
    return path.startsWith(pattern.slice(0, -2));
  }
  return path === pattern;
}

/**
 * @param {string[]} changedPaths repo-relative paths changed by the PR/push.
 * @returns {{run: boolean, matched: string[]}} whether to run, and the paths that
 *   decided it (capped by the caller for logging).
 */
function scopeWebSelftest(changedPaths) {
  const matched = changedPaths.filter((path) =>
    SELFTEST_PATHS.some((pattern) => matchesPattern(pattern, path)),
  );
  return { run: matched.length > 0, matched };
}

// CLI: `node web-selftest-scope.js <file-of-changed-paths>` prints `run=true` or
// `run=false` on stdout for `>> "$GITHUB_OUTPUT"`, and the reasoning on stderr so
// the job log says why it did what it did. A missing/unreadable file is not an
// empty diff — it is a broken diff, so it prints run=true. A third argument
// `perf` uses PERF_PATHS and prints perf_run=… into the same scope job; `web`
// uses WEB_PR_PATHS and prints web_run=…, `tui` uses TUI_PATHS and tui_run=….
if (require.main === module) {
  const fs = require("node:fs");
  const file = process.argv[2];
  const mode = process.argv[3];
  const perf = mode === "perf";
  const tui = mode === "tui";
  const web = mode === "web";
  const output = perf ? "perf_run" : tui ? "tui_run" : web ? "web_run" : "run";
  const label = perf ? "perf-scope" : tui ? "tui-scope" : web ? "web-pr-scope" : "web-selftest-scope";
  let changed;
  try {
    changed = fs.readFileSync(file, "utf8").split("\n");
  } catch (error) {
    process.stderr.write(`${label}: cannot read ${file} (${error.message}) — running the suite\n`);
    process.stdout.write(`${output}=true\n`);
    process.exit(0);
  }
  const paths = changed.map((line) => line.trim()).filter((line) => line.length > 0);
  const { run, matched } = (perf ? scopePerf : tui ? scopeTui : web ? scopeWebPr : scopeWebSelftest)(paths);
  if (run) {
    process.stderr.write(
      `${label}: ${matched.length} of ${paths.length} changed path(s) are in scope, e.g.\n` +
        matched
          .slice(0, 10)
          .map((path) => `  ${path}\n`)
          .join(""),
    );
  } else {
    process.stderr.write(
      `${label}: none of ${paths.length} changed path(s) are in scope — skipping.\n`,
    );
  }
  process.stdout.write(`${output}=${run}\n`);
}

module.exports = {
  SELFTEST_PATHS,
  WEB_PR_PATHS,
  PERF_PATHS,
  TUI_PATHS,
  scopeWebSelftest,
  scopeWebPr,
  scopePerf,
  scopeTui,
  matchesPattern,
};
