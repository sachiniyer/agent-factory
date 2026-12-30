// Playwright config for the web-driver-selftest harness (#1592 Phase 5 PR6).
//
// The harness is gated ENTIRELY behind `make web-selftest-container`: like
// web-build/web-test, Node + Playwright never enter the Go build or the Go test
// suite (the locked toolchain decision). It drives the daemon's embedded SPA in a
// headless Chromium against a REAL af daemon that the container entry script
// (scripts/container/web-selftest-entry.sh) brings up on a throwaway home — a
// loopback plain-HTTP listener — and exports as env:
//
//   AF_WEB_BASE_URL   http://127.0.0.1:<port>   the SPA + /v1 API origin
//   AF_WEB_SESSION_A  / AF_WEB_SESSION_B          the two seeded session titles
//
// No token is exported: the daemon binds loopback, so under #1696 the browser is a
// loopback peer the daemon exempts from the bearer token — the SPA auto-connects
// with no credential. The harness asserts exactly that tokenless flow.
//
// The listener is plain HTTP (af removed TLS — terminate it at a proxy if you need
// it), so there is no cert to trust; the origin is loopback anyway.

import { defineConfig, devices } from "@playwright/test";

const baseURL = process.env.AF_WEB_BASE_URL;
if (!baseURL) {
  throw new Error(
    "AF_WEB_BASE_URL is unset — run the harness through `make web-selftest-container` " +
      "(or scripts/container/web-selftest-entry.sh), which boots the daemon and exports it.",
  );
}

export default defineConfig({
  testDir: "./selftest",
  // The demo recorder lives beside the gate in ./selftest so it shares this
  // harness, but it is NOT a gate: it records a video for the docs and asserts
  // nothing about correctness (#3855). Reached only through
  // playwright.demo.config.ts, so `npx playwright test` — which is exactly how
  // web-selftest-entry.sh invokes CI's Web selftest — never picks it up.
  testIgnore: /web-(demo|perf)\.spec\.ts$/,
  // One daemon, one browser: the flows mutate shared session state (create / kill /
  // archive), so they must run serially against a single worker.
  fullyParallel: false,
  workers: 1,
  forbidOnly: true,
  retries: 0,
  // Generous but bounded: a real session create spins up a git worktree + tmux
  // pane, so individual assertions poll for a few seconds.
  timeout: 60_000,
  expect: { timeout: 15_000 },
  reporter: [["list"]],
  use: {
    baseURL,
    headless: true,
    // Capture a trace only on a failing run, into the gitignored artifacts dir.
    trace: "retain-on-failure",
  },
  outputDir: "./test-results",
  snapshotPathTemplate: "{testDir}/goldens/{arg}{ext}",
  projects: [
    {
      name: "chromium",
      use: {
        ...devices["Desktop Chrome"],
        // The harness container runs as root (it builds af + runs the daemon), and
        // Chromium's setuid sandbox refuses to start as root; disable it. Safe here —
        // the whole run is fenced inside a throwaway container, exactly like testbox.
        // --disable-dev-shm-usage: a container's default 64MB /dev/shm is too small for
        // Chromium and crashes it under load; route shared memory to /tmp instead.
        // These are Chromium flags — WebKit must not see them.
        launchOptions: { args: ["--no-sandbox", "--disable-dev-shm-usage"] },
      },
    },
    // #6669 demands a WebKit pass on the mermaid surface specifically: srcdoc
    // inherits the page's CSP and in WebKit 'self' matches nothing inside an
    // opaque origin — the only engine where the old shape rendered nothing.
    // Scope it to the mermaid spec (testMatch by filename) so the suite does
    // not double; the image already ships the browser. Goldens stay
    // chromium-only — they are pixel-calibrated to one engine's rasterizer.
    // docs-tab-refresh rides along (#7409): WebKit is where a Docs tab click
    // that straddled a doc-list refresh was lost, so it proves the fix there.
    {
      name: "webkit",
      use: { ...devices["Desktop Safari"] },
      // tab-origin-pool rides along too (#8816): the owner's viewer is WebKit (Brave
      // on an iPhone), so the per-tab port pool and its key cookie inside the
      // tab's iframe are proven there, not only in Chromium.
      // photo-button rides along (#8927): an iPhone's picker is WebKit's, and
      // some Safari versions drop the change event of a detached input.
      // tell-agent rides along (#8952): the box must stay usable in Safari's
      // textarea and at a phone's width there.
      // terminal-find rides along (#8954): the find box on an iPhone is WebKit's,
      // and Cmd+F and the on-screen keyboard are Safari's to get right.
      testMatch: /(docs-(mermaid|tab-refresh)|tab-origin-(pool|loopback)|photo-button|tell-agent|terminal-find)\.spec\.ts$/,
    },
  ],
});
