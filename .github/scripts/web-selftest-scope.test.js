const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");

const { SELFTEST_PATHS, scopeWebSelftest, matchesPattern } = require("./web-selftest-scope.js");

const WORKFLOWS = path.join(__dirname, "..", "workflows");
const readWorkflow = (name) => fs.readFileSync(path.join(WORKFLOWS, name), "utf8");

// ── the predicate ─────────────────────────────────────────────────────────────

test("a change under a watched directory runs the suite", () => {
  assert.equal(scopeWebSelftest(["web/src/ui.ts"]).run, true);
  assert.equal(scopeWebSelftest(["daemon/server.go"]).run, true);
  assert.equal(scopeWebSelftest(["agentproto/frame.go"]).run, true);
  assert.equal(scopeWebSelftest(["apiproto/envelope.go"]).run, true);
  // The committed bundle counts: it is what the harness actually serves.
  assert.equal(scopeWebSelftest(["web/dist/af-web.js"]).run, true);
});

test("a change that cannot reach the web client skips the suite", () => {
  const { run, matched } = scopeWebSelftest([
    "docs/web-selftest.md",
    "README.md",
    "CLAUDE.md",
    "plugins/claude/agent-factory/skills/agent-factory/SKILL.md",
    ".github/workflows/stale.yml",
  ]);
  assert.equal(run, false);
  assert.deepEqual(matched, []);
});

test("ANY Go source runs the suite — the harness builds and runs the whole binary", () => {
  // This replaced an enumerated package list. The old list called
  // session/git/worktree.go out of scope, which was wrong: the entry script
  // seeds through `$BIN sessions create` and the spec round-trips those flows.
  // Rather than add the packages review found (twice), the predicate now asks a
  // question that is decidable: is this Go the binary is built from?
  for (const path of [
    "main.go", // root package — `**/*.go` must match at depth 0 too
    "session/git/worktree.go",
    "task/runner.go",
    "api/sessions.go",
    "commands/configcmd.go",
    "apiclient/client.go",
    "ui/overlay.go",
    "internal/proctree/proctree_darwin.go",
  ]) {
    assert.equal(scopeWebSelftest([path]).run, true, `${path} is compiled into af and must be watched`);
  }
  assert.equal(scopeWebSelftest(["go.mod"]).run, true);
  assert.equal(scopeWebSelftest(["go.sum"]).run, true);
});

test("one in-scope path among many out-of-scope ones still runs the suite", () => {
  const { run, matched } = scopeWebSelftest(["README.md", "CHANGELOG.md", "daemon/tasks.go"]);
  assert.equal(run, true);
  assert.deepEqual(matched, ["daemon/tasks.go"]);
});

test("a rename OUT of a watched path is still seen (the --no-renames contract)", () => {
  // `git diff --name-only` reports a pure rename as the NEW path only, so the
  // scope job passes --no-renames and git emits the delete AND the add. This
  // pins the helper's half of that contract: given both paths, the watched
  // source still matches even though the destination does not.
  const { run, matched } = scopeWebSelftest([
    "scripts/container/backup-entry.sh", // the rename destination — not watched
    "scripts/container/web-selftest-entry.sh", // the deleted source — watched
  ]);
  assert.equal(run, true);
  assert.deepEqual(matched, ["scripts/container/web-selftest-entry.sh"]);
});

test("an exact-file pattern does not match a longer sibling name", () => {
  // scripts/testbox.sh is watched; scripts/testbox-selftest.sh is a DIFFERENT
  // file and must not match it. A prefix-matching bug here would run the
  // expensive suite on unrelated harness edits — the cheap direction, but it
  // would also mean the pattern semantics are not what the workflow's `paths:`
  // filter does, and then the two schedules disagree.
  assert.equal(matchesPattern("scripts/testbox.sh", "scripts/testbox.sh"), true);
  assert.equal(matchesPattern("scripts/testbox.sh", "scripts/testbox-selftest.sh"), false);
  assert.equal(scopeWebSelftest(["scripts/testbox-selftest.sh"]).run, false);
  assert.equal(scopeWebSelftest(["scripts/testbox.sh"]).run, true);
});

test("a directory pattern does not match a same-prefixed sibling directory", () => {
  assert.equal(matchesPattern("web/**", "web/src/ui.ts"), true);
  assert.equal(matchesPattern("web/**", "webhooks/handler.go"), false);
});

test("an empty change list skips — the workflow never asks about an unknown diff", () => {
  // Documented contract, not an accident: pr.yml resolves "I could not compute
  // the diff" to run=true WITHOUT consulting this helper, so an empty list here
  // always means a genuinely empty diff.
  assert.equal(scopeWebSelftest([]).run, false);
});

test("the whole harness invocation chain is watched, not just its middle", () => {
  // CI runs `make web-selftest-container`, so every link between that command and
  // the browser can break the suite. Missing a link means a PR that edits only
  // that link merges without running the suite it just changed — the same "reads
  // as coverage" failure this whole PR exists to remove (Codex review on #2762
  // caught Makefile and copy-src.sh absent from the first cut).
  for (const link of [
    "Makefile", // defines the web-selftest-container target CI invokes
    "scripts/testbox.sh", // the target's implementation
    "scripts/container/Dockerfile.web-selftest", // the image it builds
    "scripts/container/web-selftest-entry.sh", // what runs inside
    "scripts/container/copy-src.sh", // sourced by the entry to stage /src -> /work
  ]) {
    assert.equal(scopeWebSelftest([link]).run, true, `${link} is part of the harness and must be watched`);
  }
});

test("the CI wiring watches itself, so a change to the gate re-proves the gate", () => {
  assert.equal(scopeWebSelftest([".github/workflows/pr.yml"]).run, true);
  assert.equal(scopeWebSelftest([".github/scripts/web-selftest-scope.js"]).run, true);
  assert.equal(scopeWebSelftest([".github/workflows/web-selftest.yml"]).run, true);
});

test("every pattern is a shape this matcher actually implements", () => {
  for (const pattern of SELFTEST_PATHS) {
    if (pattern.startsWith("**/*.")) {
      assert.equal(pattern.slice(5).includes("*"), false, `${pattern}: only a plain **/*.ext is supported`);
      continue;
    }
    if (pattern.endsWith("/**")) {
      assert.equal(pattern.slice(0, -3).includes("*"), false, `${pattern}: only a TRAILING /** is supported`);
      continue;
    }
    assert.equal(
      pattern.includes("*"),
      false,
      `${pattern}: matchesPattern implements exact paths, a trailing /** and a leading **/*.ext only. ` +
        "Teach it the new shape (and teach the workflow's paths: filter the same one) before adding this.",
    );
  }
});

test("**/*.ext matches by extension, not by a same-prefixed name", () => {
  assert.equal(matchesPattern("**/*.go", "main.go"), true);
  assert.equal(matchesPattern("**/*.go", "a/b/c.go"), true);
  assert.equal(matchesPattern("**/*.go", "docs/going-further.md"), false);
  assert.equal(matchesPattern("**/*.go", "web/src/ui.ts"), false);
});

// ── the copy of the list that lives in the workflow trigger ───────────────────

/** The `paths:` list under a workflow trigger, in file order. */
function triggerPaths(yaml) {
  const lines = yaml.split("\n");
  const start = lines.findIndex((line) => /^\s+paths:\s*$/.test(line));
  assert.notEqual(start, -1, "no `paths:` trigger filter found");
  const indent = lines[start].match(/^\s*/)[0].length;
  const found = [];
  for (let i = start + 1; i < lines.length; i += 1) {
    const line = lines[i];
    if (line.trim() === "") continue;
    if (line.match(/^\s*/)[0].length <= indent) break;
    if (line.trim().startsWith("#")) continue;
    const item = line.trim().match(/^- '(.+)'$/);
    if (!item) break;
    found.push(item[1]);
  }
  return found;
}

test("web-selftest.yml's push filter matches the helper's path list exactly", () => {
  // The whole point of this file. A trigger `paths:` cannot be computed, so that
  // list is a literal copy of SELFTEST_PATHS — and a copy nobody checks is a copy
  // that is wrong. Drift in either direction is a hole: the PR gate and the master
  // signal would then watch different things, and the one that stopped watching
  // would keep reporting green.
  assert.deepEqual(
    triggerPaths(readWorkflow("web-selftest.yml")),
    SELFTEST_PATHS,
    "web-selftest.yml's `paths:` and SELFTEST_PATHS have drifted — update both.",
  );
});

// ── the wiring that gives a red run teeth (#2762) ─────────────────────────────

/** Top-level job ids of a workflow, in file order. */
function jobIds(yaml) {
  const lines = yaml.split("\n");
  const start = lines.findIndex((line) => /^jobs:\s*$/.test(line));
  assert.notEqual(start, -1, "no `jobs:` block found");
  return lines
    .slice(start + 1)
    .map((line) => line.match(/^ {2}([A-Za-z0-9_-]+):\s*$/))
    .filter(Boolean)
    .map((match) => match[1]);
}

/** One job's inline `needs: [a, b]` list, or null. */
function jobNeeds(yaml, jobId) {
  let inJob = false;
  for (const line of yaml.split("\n")) {
    const job = line.match(/^ {2}([A-Za-z0-9_-]+):\s*$/);
    if (job) {
      inJob = job[1] === jobId;
      continue;
    }
    if (!inJob) continue;
    const needs = line.match(/^ {4}needs:\s*\[(.*)\]\s*$/);
    if (needs) {
      return needs[1]
        .split(",")
        .map((entry) => entry.trim())
        .filter(Boolean);
    }
  }
  return null;
}

test("every job in pr.yml is listed in Build's needs", () => {
  // "Lint" and "Build" are this repo's only required checks (ruleset 14851503), so
  // a job that Build does not depend on gates NOTHING — it renders as a check,
  // reads as coverage, and can be red on a PR that merges. That is #2762 (the web
  // selftest) and #2623 (a docs check switched off) in one sentence.
  //
  // So: adding a job to pr.yml without adding it to `needs` fails Lint. If a job is
  // ever meant to be advisory, that is a deliberate decision — delete it from this
  // assertion with a comment saying why, rather than letting it be an omission
  // nobody notices.
  const yaml = readWorkflow("pr.yml");
  const needs = jobNeeds(yaml, "build");
  assert.notEqual(needs, null, "pr.yml's build job has no inline `needs: [...]` list");
  for (const id of jobIds(yaml)) {
    if (id === "build") continue;
    // Deliberate exemption (#5179): gate-reconcile needs Build, not the reverse
    // — it runs AFTER the required checks resolve so a dropped workflow_run
    // event cannot strand their state, and a red dispatch must not block a PR.
    if (id === "gate-reconcile") continue;
    // Deliberately advisory (#6281): the Ubuntu 26.04 leg is report-only
    // (continue-on-error), so it must not gate Build, and a slow or missing
    // 26.04 runner must not hold every merge. Remove this exemption, and add the
    // job to Build's needs, when the leg is made blocking.
    if (id === "test-ubuntu-26") continue;
    // Deliberately advisory (#6631, owner decision 2026-12-10): the macOS leg is
    // report-only (continue-on-error) because GitHub's hosted macOS runners keep
    // cancelling queued legs before they start, so it must not gate Build and a
    // starved runner must not hold every merge. Remove this exemption, and add
    // the job back to Build's needs, when macOS validation is re-enabled.
    if (id === "test-macos") continue;
    assert.ok(needs.includes(id), `pr.yml job "${id}" is not in Build's needs, so it gates nothing`);
  }
});

test("Build runs even when a need fails, so the required check goes red not skipped", () => {
  // GitHub skips a job whose `needs` failed, and a SKIPPED required check does not
  // fail — the merge button stays live. `if: always()` plus the gate step is what
  // converts a failed need into a red "Build". Without it, every `needs` entry
  // above is decorative. The `&& !inputs.probe` clause is true on every event
  // but a probe dispatch (#4563), which gates nothing; pr-probe.test.js pins it.
  const yaml = readWorkflow("pr.yml");
  const build = yaml.slice(yaml.indexOf("\n  build:\n"));
  assert.match(build, /^ {4}if: always\(\) && !inputs\.probe$/m, "pr.yml's build job must keep `if: always()`");
  assert.match(
    build,
    /^ {8}if: contains\(needs\.\*\.result, 'failure'\) \|\| contains\(needs\.\*\.result, 'cancelled'\)$/m,
    "pr.yml's build gate step must fail on a failed or cancelled need",
  );
});

test("pr.yml calls the web selftest workflow, and it is scoped rather than unconditional", () => {
  const yaml = readWorkflow("pr.yml");
  assert.match(
    yaml,
    /^ {4}uses: \.\/\.github\/workflows\/web-selftest\.yml$/m,
    "pr.yml must call web-selftest.yml as a reusable workflow — that is the only way Build can `needs` it",
  );
  assert.deepEqual(jobNeeds(yaml, "web-selftest"), ["web-selftest-scope"]);
  assert.match(yaml, /^ {4}if: needs\.web-selftest-scope\.outputs\.selftest == 'true'$/m);
});

test("web-selftest.yml is callable AND runs on master", () => {
  const yaml = readWorkflow("web-selftest.yml");
  // Callable: the PR gate. Without this pr.yml cannot call it and nothing gates.
  assert.match(yaml, /^ {2}workflow_call:$/m, "web-selftest.yml must stay callable — pr.yml's gate depends on it");
  // Master: the signal run (#2762). Without this a regression that lands stays
  // invisible until some later PR happens to touch these paths.
  assert.match(yaml, /^ {2}push:\n {4}branches: \[master\]$/m, "web-selftest.yml must keep its master push trigger");
  // A second `pull_request:` trigger would double every PR run — once standalone,
  // once through pr.yml — and the standalone one would gate nothing.
  assert.doesNotMatch(yaml, /^ {2}pull_request:$/m, "the PR run goes through pr.yml now, not a pull_request trigger");
});

const { PERF_PATHS, scopePerf } = require("./web-selftest-scope.js");

test("performance path list is pinned to the reviewed client and harness scope", () => {
  assert.deepEqual(PERF_PATHS, ["web/**", "app/**", "ui/**", "config/**", "scripts/perf/**", "scripts/container/**"]);
  for (const changed of [
    "web/src/ui.ts", "web/dist/af-web.js", "web/playwright.demo.config.ts",
    "web/playwright.perf.config.ts", "web/playwright.visual.config.ts",
    "web/selftest/goldens/dashboard-dark.png", "app/app.go", "ui/sidebar.go",
    // The Config view renders the daemon manifest verbatim — a schema change
    // moves pixels without touching web/** (#4358 -> #4360's red gate).
    "config/manifest.go",
    "scripts/perf/baselines.json", "scripts/container/web-demo-entry.sh",
  ]) {
    assert.equal(scopePerf([changed]).run, true, changed);
  }
  assert.deepEqual(scopePerf(["docs/dev/perf-baselines.md", "app/app.go"]), { run: true, matched: ["app/app.go"] });
});

test("config changes run the visual baselines — the Config pane renders the manifest", () => {
  // #4362: the web Config pane's rows come from the config manifest over RPC, so
  // a key added in config/ moves the stills while matching none of the old
  // PERF_PATHS globs — the drift then surfaced on the next unrelated web PR
  // (#4231). The whole directory is watched, not only the file that happened to
  // drift: config_parse.go/config_types.go/resolve.go decide what the pane
  // renders too.
  for (const changed of ["config/manifest.go", "config/config_types.go", "config/resolve.go"]) {
    assert.deepEqual(scopePerf([changed]), { run: true, matched: [changed] }, changed);
  }
  // Same-prefixed siblings must not match: config/** means under config/.
  assert.deepEqual(scopePerf(["configs/other.go"]), { run: false, matched: [] });
});

test("docs-only, gate-only, empty, and similarly prefixed paths skip performance", () => {
  for (const changed of [
    "docs/dev/perf-baselines.md", "mkdocs.yml", "README.md", ".github/workflows/pr.yml",
    ".github/scripts/web-selftest-scope.js", "webhooks/test.go", "apps/other.go", "scripts/performance/other.js",
  ]) {
    assert.deepEqual(scopePerf([changed]), { run: false, matched: [] }, changed);
  }
  assert.equal(scopePerf([]).run, false);
  // Rename detection is disabled by the shared scope job, so the deleted
  // source still triggers even when the destination moves out of scope.
  assert.equal(scopePerf(["docs/old-harness.md", "scripts/perf/report.mjs"]).run, true);
});

test("shared scope exposes both decisions and performance skips only on a known out-of-scope diff", () => {
  const yaml = readWorkflow("pr.yml");
  assert.deepEqual(jobNeeds(yaml, "perf"), ["web-selftest-scope"]);
  const perf = yaml.slice(yaml.indexOf("\n  perf:\n"), yaml.indexOf("\n  test-macos:\n"));
  assert.match(perf, /^ {4}if: needs\.web-selftest-scope\.outputs\.perf == 'true'$/m);
  assert.match(yaml, /perf: \$\{\{ steps\.scope\.outputs\.perf \}\}/);
  // Heavy jobs are off pull_request and on for every other event.
  assert.match(yaml, /heavy=false selftest=false perf=false tui=false\n\s+if \[ "\$\{GITHUB_EVENT_NAME\}" = "pull_request" \]; then/);
  assert.match(yaml, /else\n\s+heavy=true perf=true selftest=true tui=true/);
});

test("performance scope CLI fails open for an unreadable diff and emits its own output key", () => {
  const { execFileSync } = require("node:child_process");
  const { mkdtempSync, writeFileSync, rmSync } = require("node:fs");
  const { tmpdir } = require("node:os");
  const dir = mkdtempSync(path.join(tmpdir(), "af-perf-scope-"));
  const file = path.join(dir, "changed.txt");
  const run = () => execFileSync(process.execPath, [path.join(__dirname, "web-selftest-scope.js"), file, "perf"], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  try {
    assert.equal(run(), "perf_run=true\n");
    writeFileSync(file, "docs/dev/index.md\n");
    assert.equal(run(), "perf_run=false\n");
    writeFileSync(file, "web/selftest/goldens/dashboard.png\n");
    assert.equal(run(), "perf_run=true\n");
  } finally { rmSync(dir, { recursive: true, force: true }); }
});

test("performance preflight does not duplicate the Web job's application checks", () => {
  const entry = fs.readFileSync(path.join(__dirname, "..", "..", "scripts/container/web-demo-entry.sh"), "utf8");
  assert.doesNotMatch(entry, /npm (test|run typecheck)/);
  assert.match(entry, /npx tsc -p tsconfig\.selftest\.json/);
  assert.match(entry, /node --test \/work\/scripts\/perf\/check\.test\.mjs/);
});

test("the visual gate diffs stills against committed goldens and cannot regenerate in CI", () => {
  // The drift gate is a diff, not a rerun: the visual spec pixel-diffs each
  // capture against the committed golden, so a stale artifact fails the job.
  // That property only holds if CI can never reach update mode — a run that
  // rewrites the snapshots passes whatever the browser painted, which turns
  // the oracle into a tautology (#3984). Both guards are pinned: the entry
  // script refuses update/record under CI, and the config throws on the same
  // combination instead of trusting the environment — so the committed
  // artifact is always compared, never regenerated-and-blessed.
  const entry = fs.readFileSync(path.join(__dirname, "..", "..", "scripts/container/web-demo-entry.sh"), "utf8");
  // Pin the guard's BEHAVIOR, not its diagnostic. Matching the message text
  // alone still passes a file whose guard was deleted or inverted while the
  // string survived in a comment — so the actual if..fi block is sliced out
  // and its truth table executed (#4399 review). The environment is explicit:
  // this test itself runs under CI, so ambient CI/update variables must not
  // leak in.
  const guard = entry.match(/if \[ -n "\$\{CI:-\}" \][\s\S]*?\nfi\n/);
  assert.ok(guard, "web-demo-entry.sh must guard CI against the update/record variables");
  const { spawnSync } = require("node:child_process");
  const runGuard = (vars) =>
    spawnSync("bash", ["-c", guard[0]], {
      env: { PATH: process.env.PATH ?? "/usr/bin:/bin", ...vars },
      encoding: "utf8",
    });
  const refused = runGuard({ CI: "1", AF_UPDATE_GOLDENS: "1" });
  assert.equal(refused.status, 1, "CI + AF_UPDATE_GOLDENS must be refused");
  assert.match(refused.stderr, /CI cannot update baselines or goldens/);
  assert.equal(runGuard({ CI: "1", AF_PERF_RECORD: "1" }).status, 1,
    "CI + AF_PERF_RECORD must be refused");
  assert.equal(runGuard({ CI: "1" }).status, 0,
    "a plain CI run must reach the script — the guard is about the update variables, not CI");
  assert.equal(runGuard({ AF_UPDATE_GOLDENS: "1" }).status, 0,
    "a human-run update outside CI is the path the guard exists to keep");
  // The TypeScript guards get the same treatment as the shell guard above:
  // EXECUTE the config under each environment combination rather than assert
  // its source text — a regex still passes while the line is commented out or
  // evaluates as dead code. The module body is evaluated verbatim with its two
  // imports stubbed, so every guard statement runs at its real position and
  // updateSnapshots is resolved by the file's own expression. A refactor that
  // moves the logic behind a shape the replaces miss leaves `import` or
  // `export` tokens behind and the Function constructor throws — the test
  // fails loudly instead of passing on a stale pattern.
  const visual = fs.readFileSync(path.join(__dirname, "..", "..", "web/playwright.visual.config.ts"), "utf8");
  const loadVisualConfig = (env) => new Function(
    "process",
    "defineConfig",
    "demo",
    visual
      .replace(/import \{ defineConfig \} from "@playwright\/test";/, "")
      .replace(/import demo from "\.\/playwright\.demo\.config\.js";/, "")
      .replace(/export default /, "return "),
  )({ env }, (base, over) => ({ ...base, ...over }), {});
  assert.throws(
    () => loadVisualConfig({ AF_PERF_MODE: "1", CI: "1", AF_UPDATE_GOLDENS: "1" }),
    /CI cannot update goldens/,
    "CI + AF_UPDATE_GOLDENS must be refused by the config's own guard",
  );
  assert.throws(
    () => loadVisualConfig({ CI: "1", AF_UPDATE_GOLDENS: "1" }),
    /testbox\.sh perf/,
    "the perf-mode guard fires before the CI guard ever matters",
  );
  assert.equal(loadVisualConfig({ AF_PERF_MODE: "1", CI: "1" }).updateSnapshots, "none",
    "CI must always diff against the committed goldens (updateSnapshots: none)");
  assert.equal(loadVisualConfig({ AF_PERF_MODE: "1" }).updateSnapshots, "none",
    "a plain human run diffs; it does not rewrite baselines");
  // "changed", not "all": "all" rewrites every golden whose bytes differ, and
  // the capture is byte-nondeterministic below the gate threshold (#4557), so
  // each update run would hand a human noise to review as if it were a change.
  assert.equal(loadVisualConfig({ AF_PERF_MODE: "1", AF_UPDATE_GOLDENS: "1" }).updateSnapshots, "changed",
    "update mode belongs to AF_UPDATE_GOLDENS runs a human reviews, and rewrites only goldens the gate rejects");
});

test("web-selftest.yml's standalone and called runs never share a concurrency group (#5660)", () => {
  // In a called workflow github.workflow is the caller's name, so keying on it
  // is what stops pr.yml's reusable call and the standalone master push run
  // from cancelling each other on the same ref.
  const yaml = readWorkflow("web-selftest.yml");
  const group = /^ {2}group: (.+)$/m.exec(yaml.slice(yaml.indexOf("\nconcurrency:\n")))[1];
  assert.match(group, /github\.workflow == 'Web selftest' && 'standalone' \|\| 'called'/);
  assert.match(group, /github\.event_name == 'schedule' && '-nightly'/);
  assert.match(group, /github\.event_name == 'workflow_dispatch' && '-dispatch'/);
  assert.match(yaml, /^ {2}cancel-in-progress: true$/m);
});

const { TUI_PATHS, scopeTui } = require("./web-selftest-scope.js");

test("TUI driver selftest runs on PRs that touch the TUI surface and only those", () => {
  for (const changed of ["ui/sidebar.go", "app/app.go", "keys/keys.go", "session/tmux/tmux.go",
    "scripts/tui-driver.sh", "scripts/tui-driver-selftest.sh", "scripts/testbox.sh",
    "scripts/container/Dockerfile.web-selftest", ".github/workflows/tui-driver-selftest.yml"]) {
    assert.equal(scopeTui([changed]).run, true, changed);
  }
  for (const changed of ["daemon/x.go", "docs/dev/index.md", "web/src/ui.ts", "config/manifest.go", "apps/x.go", "uix/y.go"]) {
    assert.equal(scopeTui([changed]).run, false, changed);
  }
  assert.equal(scopeTui([]).run, false);
  for (const pattern of TUI_PATHS) {
    assert.equal(pattern.endsWith("/**") ? pattern.slice(0, -3).includes("*") : pattern.includes("*"), false, pattern);
  }
});

test("surface jobs are gated by the scope job and listed in Build's needs", () => {
  const yaml = readWorkflow("pr.yml");
  assert.deepEqual(jobNeeds(yaml, "tui-driver-selftest"), ["web-selftest-scope"]);
  assert.match(yaml, /^ {4}if: needs\.web-selftest-scope\.outputs\.tui == 'true'$/m);
  assert.match(yaml, /^ {4}uses: \.\/\.github\/workflows\/tui-driver-selftest\.yml$/m);
  assert.ok(jobNeeds(yaml, "build").includes("tui-driver-selftest"));
  assert.match(readWorkflow("tui-driver-selftest.yml"), /^ {2}workflow_call:$/m);
});

const { WEB_PR_PATHS, scopeWebPr } = require("./web-selftest-scope.js");

// #8522's exact diff (git show --stat 3be84d32). It touched only web/** and
// parity/, the PR scope skipped the Web selftest, and the empty question panel it
// mounted between the terminal header and host turned master red (#8523).
const PR_8522_FILES = [
  "parity/inventory.json",
  "web/build.mjs",
  "web/dist/af-web.css",
  "web/dist/af-web.js",
  "web/dist/lazy/question-card.js",
  "web/src/account_login_race.test.ts",
  "web/src/components.ts",
  "web/src/connect_expired_auth.test.ts",
  "web/src/hosts_conn.test.ts",
  "web/src/index.ts",
  "web/src/modal_invoker.test.ts",
  "web/src/overlay_teardown.test.ts",
  "web/src/question_card.ts",
  "web/src/question_slot.ts",
  "web/src/questions.test.ts",
  "web/src/questions.ts",
  "web/src/questions_sync.ts",
  "web/src/status.ts",
  "web/src/styles.css",
  "web/src/types.ts",
  "web/src/ui.ts",
];

test("#8523: a PR like #8522 (web/** only) runs the Web selftest", () => {
  const { run, matched } = scopeWebPr(PR_8522_FILES);
  assert.equal(run, true);
  assert.deepEqual(matched, PR_8522_FILES.filter((p) => p.startsWith("web/")));
  // The master scope already covered it; only the PR side was missing.
  assert.equal(scopeWebSelftest(PR_8522_FILES).run, true);
});

test("the PR web scope is the web client and the suite's own harness, not every Go change", () => {
  for (const changed of [
    "web/src/ui.ts", "web/dist/af-web.js", "web/selftest/web-driver.spec.ts", "web/package-lock.json",
    "scripts/container/Dockerfile.web-selftest", "scripts/container/web-selftest-entry.sh",
    ".github/workflows/web-selftest.yml", ".github/scripts/web-selftest-scope.js",
  ]) {
    assert.equal(scopeWebPr([changed]).run, true, changed);
  }
  // Go elsewhere, docs and unrelated harness edits keep the throughput decision:
  // master runs the suite on them, the PR does not.
  for (const changed of [
    "daemon/server.go", "session/git/worktree.go", "main.go", "go.mod", "docs/dev/web-selftest.md",
    "webhooks/handler.go", "scripts/container/web-demo-entry.sh", "parity/inventory.json",
  ]) {
    assert.equal(scopeWebPr([changed]).run, false, changed);
  }
  assert.equal(scopeWebPr([]).run, false);
  // Every PR-scoped path is also watched on master: the PR scope narrows, never widens.
  for (const pattern of WEB_PR_PATHS) {
    assert.ok(SELFTEST_PATHS.includes(pattern), `${pattern} must also be in SELFTEST_PATHS`);
    assert.equal(pattern.endsWith("/**") ? pattern.slice(0, -3).includes("*") : pattern.includes("*"), false, pattern);
  }
});

test("pr.yml sets the Web selftest verdict from the PR scope on pull_request (#8523)", () => {
  const yaml = readWorkflow("pr.yml");
  const scope = yaml.slice(yaml.indexOf("\n  web-selftest-scope:\n"), yaml.indexOf("\n  web-selftest:\n"));
  const pr = scope.slice(scope.indexOf('if [ "${GITHUB_EVENT_NAME}" = "pull_request" ]'), scope.indexOf("\n          else\n            heavy=true"));
  assert.match(
    pr,
    /selftest="\$\(node \.github\/scripts\/web-selftest-scope\.js changed-paths\.txt web \| sed 's\/\^web_run=\/\/'\)"/,
    "a pull_request must compute `selftest` from the web PR scope — without it every web PR skips the suite",
  );
  assert.match(pr, /perf=true tui=true selftest=true/, "an unknown diff runs the Web selftest too");
});

test("web scope CLI fails open for an unreadable diff and emits web_run", () => {
  const { execFileSync } = require("node:child_process");
  const { mkdtempSync, writeFileSync, rmSync } = require("node:fs");
  const { tmpdir } = require("node:os");
  const dir = mkdtempSync(path.join(tmpdir(), "af-web-scope-"));
  const file = path.join(dir, "changed.txt");
  const run = () => execFileSync(process.execPath, [path.join(__dirname, "web-selftest-scope.js"), file, "web"], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  try {
    assert.equal(run(), "web_run=true\n");
    writeFileSync(file, "daemon/server.go\n");
    assert.equal(run(), "web_run=false\n");
    writeFileSync(file, PR_8522_FILES.join("\n") + "\n");
    assert.equal(run(), "web_run=true\n");
  } finally { rmSync(dir, { recursive: true, force: true }); }
});
