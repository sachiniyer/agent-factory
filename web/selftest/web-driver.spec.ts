// web-driver-selftest (#1592 Phase 5 PR6) — the acceptance proof for the embedded
// browser web client, the browser analogue of tui-driver-selftest.sh.
//
// It drives a headless Chromium against a REAL af daemon (a throwaway home on a
// loopback plain-HTTP listener, brought up by web-selftest-entry.sh) and asserts the core
// v1 loop end to end — assertions are the gate, not screenshots:
//
//   1. tokenless open  no token required ⇒ the SPA auto-connects with NO credential
//                      and NEVER shows the paste-token login (#1696); the decision
//                      follows the daemon's /v1/auth-info answer, and a forced
//                      auth_required=true brings the login back even on loopback
//   1b. real errors    a failed login renders the daemon's own message — never the
//                      literal "[object Object]" the string/object envelope fork gave
//   2. sidebar         the rail lists the sessions from the Snapshot/events plane
//   3. attach          click-to-attach opens the xterm terminal + shows live output
//   4. keyboard (#1694/#2517) j/k navigate the rail, Enter attaches, ctrl+] returns to
//      rail, and Escape forwards to the agent as its interrupt
//   5. create          the + New modal creates a session; its row appears
//   6. kill            the kill confirm removes the session's row
//   7. archive         the archive confirm moves a session to the archived group
//
// The daemon runs with the shipped default require_token=false, so NO peer needs a
// token — the SPA's /v1/auth-info probe reports auth_required=false, the login screen
// is skipped, and every core action (create/kill/archive/restore/retry/attach) runs on
// the empty-token credential. That makes this harness the end-to-end regression guard
// that tokenless authorization works for ALL actions, not just the read path.
//
// The token-PASTE UI is exercised here by intercepting /v1/auth-info to force
// auth_required=true: that both proves the SPA obeys the daemon's answer rather than
// sniffing its own loopback address (so the tokenless path works for a network peer
// too) and gives the failed-login error assertions a screen to render on. The real
// server-side enforcement stays covered by the Go handler tests
// (daemon/httpauth_test.go network-peer → 401 + spoof-resistance, and
// daemon/web_listener_policy_test.go for the config→policy→gate wiring).
//
// Everything the test needs is handed in via env by the entry script (see
// playwright.config.ts): AF_WEB_BASE_URL and the two seeded session titles
// AF_WEB_SESSION_A / AF_WEB_SESSION_B. No token is needed.

import {
  expect,
  type Browser,
  type BrowserContext,
  type CDPSession,
  type Locator,
  type Page,
  type Route,
  test,
} from "@playwright/test";
import { readFileSync } from "node:fs";
import { decode, Op } from "../src/frame.js";
import { openAfterInitialResync } from "./initial-resync.js";
import { stopPolledRoutes } from "./polled-route.js";

const surfaceTokens: { light: string; dark: string } = JSON.parse(
  readFileSync(new URL("../../design/tokens.json", import.meta.url), "utf8"),
).colors.surface;
const surfaceRGB = (mode: "light" | "dark") =>
  `rgb(${[1, 3, 5].map(i => parseInt(surfaceTokens[mode].slice(i, i + 2), 16)).join(", ")})`;

const SESSION_A = process.env.AF_WEB_SESSION_A ?? "probe-a";
const SESSION_B = process.env.AF_WEB_SESSION_B ?? "probe-b";
// The session seeded in a SECOND repo (redesign PR2), used to prove the single-
// project rail scopes to one project and hides the others. It is created BEFORE
// A/B/web, so the most-recently-active default lands on the first repo — A/B are the
// visible rail on load, and SESSION_C is hidden until its project is selected.
const SESSION_C = process.env.AF_WEB_SESSION_C ?? "probe-c";
// The name of the task the harness seeds (web-selftest-entry.sh) so the tasks list
// is non-empty on load.
const SEEDED_TASK = process.env.AF_WEB_TASK_NAME ?? "probe-task";
const SEEDED_TASK_CRON = process.env.AF_WEB_TASK_CRON ?? "0 9 * * *";
// The task the harness seeds ALREADY OVERDUE (#3626): created a month back with an
// daily schedule and no run, so the daemon derives it as overdue on first read.
const OVERDUE_TASK = process.env.AF_WEB_OVERDUE_TASK ?? "probe-overdue";
// The task in the TASK-ONLY project (a third repo with a task but no session,
// redesign PR2): proves a task-only repo lists in the switcher and its tasks scope.
const TASK3_NAME = process.env.AF_WEB_TASK3_NAME ?? "mock3-task";
// The marker the seeded fake agent prints on launch (web-selftest-entry.sh), so
// "the terminal shows live output" is a deterministic string assertion.
const READY_MARKER = process.env.AF_WEB_READY_MARKER ?? "AF_SELFTEST_READY";
// The web-tab session (feat: web/iframe tabs) and its seeded targets: a LOCAL web
// tab named "preview" pointing at a loopback server the daemon proxies, and an
// EXTERNAL web tab named "external" whose host this test intercepts.
const SESSION_WEB = process.env.AF_WEB_SESSION_WEB ?? "probe-web";
// A session the harness already drove through web tab -> archive -> restore (#1809).
const SESSION_WEB_RESTORED = process.env.AF_WEB_SESSION_WEB_RESTORED ?? "probe-restored";
// A session the harness left ARCHIVED holding a preserved web tab (#1809 follow-up).
const SESSION_WEB_SHELVED = process.env.AF_WEB_SESSION_WEB_SHELVED ?? "probe-shelved";
// The malformed/older web tab (kind=web, no target url) the harness seeds directly
// into the daemon's store, because every API path refuses to mint one (#1818). It is
// part of probe-web's REAL roster for the whole run, not a per-test mock.
const NOURL_TAB = process.env.AF_WEBTAB_NOURL_NAME ?? "nourl";
const WEBTAB_LOCAL_MARKER = process.env.AF_WEBTAB_LOCAL_MARKER ?? "AF_WEBTAB_LOCAL_OK";
const VSCODE_MARKER = process.env.AF_VSCODE_MARKER ?? "AF_VSCODE_TAB_OK";
// No vscode session/tab is seeded — the test below creates its tab through the +
// menu, which needs no fixture and covers the real create flow.
const WEBTAB_EXTERNAL_URL = process.env.AF_WEBTAB_EXTERNAL_URL ?? "https://blocked.example.test/";
// The mirror-path session (#1806/#1811): one web tab targeting a SUBDIRECTORY
// document with sibling, parent-relative and absolute-path assets — the shape the
// original single-document fixture had no sub-resources to express.
const SESSION_VITE = process.env.AF_WEB_SESSION_VITE ?? "probe-vite";
const VITE_MARKER = process.env.AF_VITE_MARKER ?? "AF_VITE_OK";
const VITE_ABS_TITLE = process.env.AF_VITE_ABS_TITLE ?? "AF_ABS_ASSET_EXECUTED";
// The #1810 misroute session — tabs [agent, lower, mis, after], where "mis" is the
// vite-shaped server and "lower"/"after" are the plain one. Visited by exactly one
// test, so its close-a-tab assertions are independent of what an earlier test left
// selected. See web-selftest-entry.sh for why that tab layout is load-bearing.
const SESSION_MIS = process.env.AF_WEB_SESSION_MIS ?? "probe-misroute";
// The dead-dev-server session (#1813): one web tab pointing at DEAD_PORT, which
// NOTHING listens on. The daemon proxies it, gets ECONNREFUSED, and answers 502 with
// the {data,error} envelope — the state the pane used to render as raw text.
// NOT "probe-dead": the status-dot tests mock a rail row by that name, and row()
// filters by substring, so a real session called that wedges them on two matches.
const SESSION_DEAD = process.env.AF_WEB_SESSION_DEAD ?? "probe-noserver";
const DEAD_PORT = process.env.AF_WEB_DEAD_PORT ?? "8892";
// The rename/reorder session (#1813): tabs [agent, alpha(web), beta(process),
// gamma(process)] in creation order. The tests below permute and rename these, so
// they run in file order against the state the previous one left.
const SESSION_ORDER = process.env.AF_WEB_SESSION_ORDER ?? "probe-order";
// The #2347 geometry-reclaim session: dedicated because the assertion samples the
// emulator ~50ms after activation, and on SHARED probe-a the peer's pane sat on
// the agent stream until peer-fit-2347's roster row landed — then re-bound on
// activation, a fresh attach force-sending the peer's grid inside the read
// window (run 42244518786, #6892). No other test may open tabs on this session.
const SESSION_GEOM = process.env.AF_WEB_SESSION_GEOM ?? "probe-geometry";

/** session.TabKindWeb — the kind travels as a bare int in the snapshot projection
 *  (web/src/types.ts TabKind.Web), never as a name. */
const TabKindWeb = 3;

/** Whether a web tab's target is loopback, i.e. one the daemon will actually
 *  proxy. Mirrors tabaddr.ts isLoopbackWebUrl closely enough for fixture picking. */
function isLoopbackTarget(raw: string): boolean {
  try {
    const host = new URL(raw).hostname.toLowerCase().replace(/^\[|\]$/g, "");
    return host === "localhost" || host === "::1" || host.startsWith("127.");
  } catch {
    return false;
  }
}

/** A rail row by its session title. */
function row(page: Page, title: string): Locator {
  return page.locator(".af-rail-list .af-row", { hasText: title });
}

/** The rail row a keyboard walk is currently on. */
function selectedRailRow(page: Page): Locator {
  return page.locator(".af-rail-list .af-row.af-row-selected");
}

/** How long a rail-nav press gets to move the selection before the walk concludes it
 *  has CLAMPED at the end. Generous for a re-render, and — this is the point — a wrong
 *  guess cannot pass silently: the callers assert the walk moved across more than one
 *  row, so a truncated walk fails loudly instead of quietly asserting less (#2893). */
const RAIL_STEP_SETTLE_MS = 5_000;

/** Where the rail selection is, as a walk sees it.
 *
 *  `index` is the row's POSITION in the rail, and that choice is load-bearing (#2893).
 *  Two earlier attempts were both wrong:
 *
 *    * the TITLE churns — rowTitleParts (web/src/status.ts) adds `[lost] `,
 *      `[deleting] `, `[model changed] ` before the name, so a repaint under the Lost -> Ready churn of
 *      #2813 looks like a step with the selection never moving;
 *    * the BRANCH collides — sessionRow renders `s.branch || "—"`, so every row without
 *      a branch shares one identity, and a real move between two of them looks like no
 *      move at all, which this helper would then report as the end of the list.
 *
 *  Position cannot do either. It is also exactly what nav means by moving: nextSelection
 *  (web/src/nav.ts) walks positions in `orderedIds`.
 *
 *  `title` is carried alongside for assertions, which match session names as substrings
 *  and so are unaffected by a prefix appearing. */
interface RailStop {
  index: number;
  title: string;
}

/** The selected rail row's position and title, or null when the rail does not show
 *  exactly one selected row. Read in ONE evaluate so position and title cannot come
 *  from two different renders. */
async function readRailStop(page: Page): Promise<RailStop | null> {
  return page.evaluate(() => {
    const rows = Array.from(document.querySelectorAll(".af-rail-list .af-row"));
    const selected = rows.filter((r) => r.classList.contains("af-row-selected"));
    if (selected.length !== 1) {
      return null;
    }
    const el = selected[0] as Element;
    return {
      index: rows.indexOf(el),
      title: (el.querySelector(".af-row-title")?.textContent ?? "").trim(),
    };
  });
}

/**
 * Presses a rail-nav key and returns the row it landed on, or `null` if the selection
 * did not move — which at a clamped end is the correct answer (`nextSelection` in
 * web/src/nav.ts clamps rather than wraps).
 *
 * It WAITS for the move rather than sampling for it. A keypress schedules a re-render,
 * and a `count()`/`getAttribute()` issued straight afterwards does not wait: under load
 * it reads the pre-press DOM. Two walks in this file did exactly that, and because both
 * accumulate into an assertion that a bad row was NEVER selected, every early read
 * pushed them towards PASSING.
 *
 * A timeout is treated as a clamp ONLY when the rail still shows exactly one selected
 * row and it is the one we started on. Anything else — no selected row, or several — is
 * a real defect and throws: a nav regression that parks the selection on a row the rail
 * does not render (the hidden archived session this suite's filter test guards against)
 * would otherwise look exactly like the end of the list, and the walk would stop early
 * and pass. That is the vacuity this whole change exists to remove, so it must not be
 * reintroduced by the helper doing the removing.
 */
async function stepRailSelection(page: Page, key: string, from: RailStop): Promise<RailStop | null> {
  await page.keyboard.press(key);
  // Reports `from.index` — not null — while the rail is unsettled, so the poll keeps
  // waiting instead of satisfying `.not.toBe(...)` on the first tick.
  const readIndex = async (): Promise<number> => (await readRailStop(page))?.index ?? from.index;
  try {
    await expect.poll(readIndex, { timeout: RAIL_STEP_SETTLE_MS }).not.toBe(from.index);
  } catch {
    const settled = await readRailStop(page);
    if (settled === null) {
      throw new Error(
        `${key} left the rail with no single selected row (the selection may have moved to a row the rail ` +
          `does not render). That is a nav defect, not the end of the list.`,
      );
    }
    // A render slower than the poll window is a LATE move, not a clamp. Returning null
    // here would end the walk early and let the anti-vacuity checks cover a prefix.
    return settled.index === from.index ? null : settled;
  }
  return readRailStop(page);
}

/**
 * Walks the rail with `key` until the selection clamps, returning every row it settled
 * on in order. Bounded by `maxSteps` so a nav regression that cycles forever fails as a
 * test error rather than hanging the suite.
 */
async function walkRailSelection(page: Page, key: string, from: RailStop, maxSteps: number): Promise<RailStop[]> {
  const visited: RailStop[] = [];
  let current = from;
  for (let i = 0; i < maxSteps; i += 1) {
    const next = await stepRailSelection(page, key, current);
    if (next === null) {
      return visited; // clamped
    }
    visited.push(next);
    current = next;
  }
  throw new Error(`${key} never clamped after ${maxSteps} steps — rail navigation is cycling`);
}

/**
 * Parks the rail selection at the end `key` walks towards, and returns the row it
 * settled on (#2893).
 *
 * Deliberately does NOT assert which row that is. Nav walks the ENTERABLE rows, and a
 * rail can render rows keyboard nav skips (a creating row, an id-less one), so "the
 * clamped end" and "the first rendered row" are not the same thing. Pressing until the
 * selection stops moving asks the product where its end is instead of assuming.
 */
async function parkRailSelection(page: Page, key: string, maxSteps: number): Promise<RailStop> {
  // A freshly loaded rail has NO selection, and that is a legal starting state rather
  // than a precondition to assert: connect reconciles with pickSelection(..., null),
  // which deliberately does not auto-select, and nextSelection (web/src/nav.ts) maps a
  // null selection to the end the key walks from. Requiring a selection up front would
  // fail every walk that runs straight after a page load.
  let current = await readRailStop(page);
  if (current === null) {
    await page.keyboard.press(key);
    await expect(selectedRailRow(page), "a rail-nav key must select a row even from no selection").toHaveCount(
      1,
      { timeout: 10_000 },
    );
    current = await readRailStop(page);
  }
  if (current === null) {
    throw new Error("the rail never settled on a single selected row");
  }
  for (let i = 0; i < maxSteps; i += 1) {
    const next = await stepRailSelection(page, key, current);
    if (next === null) {
      return current; // clamped
    }
    current = next;
  }
  throw new Error(`${key} never clamped after ${maxSteps} steps — rail navigation is cycling`);
}

/** Waits for a rail row to leave the TRANSIENT Lost state (#2813).
 *
 *  A freshly restored fixture session passes through Lost on its way to Ready
 *  while the daemon re-establishes liveness. A test asserting on selection or
 *  attachment during that window is racing fixture startup rather than the
 *  behavior it names — which is exactly what the #1694 keyboard test's call log
 *  showed: five resolutions at `probe-a — Lost`, then fourteen at `probe-a —
 *  Ready`, with the selection assertion timing out across both.
 *
 *  This is a liveness gate, NOT a longer timeout: it waits for a named state to
 *  be reached, so it returns the moment the row settles and fails loudly if the
 *  row never does. Bumping the assertion's own timeout would have hidden the
 *  race instead of removing it. */
async function waitForRowSettled(page: Page, title: string): Promise<void> {
  await expect(row(page, title), `${title} must appear in the rail`).toBeVisible({ timeout: 30_000 });
  await expect(row(page, title), `${title} must settle out of the transient Lost state before it is driven`).not.toHaveAttribute(
    "title",
    /— Lost/,
    { timeout: 30_000 },
  );
}

/** Attaches to a session from the rail, having first let it settle (#2813/#2816).
 *
 *  Use this instead of inheriting attachment from whatever the previous test left
 *  behind. Playwright discards the worker after ANY failure and re-runs beforeAll
 *  with a fresh page, so a test that inherits state does not merely depend on its
 *  predecessor passing — it FAILS when the predecessor fails, turning one flake
 *  into two and hiding whether the second test's own behavior still works. */
async function attachToSettledRow(page: Page, title: string): Promise<void> {
  await showSessionsView(page);
  await waitForRowSettled(page, title);
  await row(page, title).click();
  await expect(row(page, title), `${title} must be the selected row`).toHaveClass(/af-row-selected/);
  await expect(page.locator(".af-app.af-kb-terminal"), "clicking a row hands the keyboard to its terminal").toBeVisible();
}

/** Selects the sessions view. The rail only exists there, so both helpers below
 *  start here rather than assuming whichever view the previous test left. */
async function showSessionsView(page: Page): Promise<void> {
  const tab = page.locator('.af-viewtab[data-view="sessions"]');
  await tab.click();
  await expect(tab, "the sessions view must be active").toHaveClass(/af-viewtab-active/);
}

/** Puts the app in rail mode on the sessions view, from ANY starting state (#2816).
 *
 *  Idempotent by construction: it selects the sessions view, then detaches only if
 *  the keyboard is currently owned by a terminal. Keyboard mode is "terminal" only
 *  while a session is selected AND the sessions view is showing it (index.ts), so
 *  both halves are needed and neither is safe to assume. */
async function ensureRailOnSessions(page: Page): Promise<void> {
  await showSessionsView(page);
  // Poll rather than branch on one isVisible() read: that read does not wait, so a
  // frame sampled mid-transition answers "not terminal", the detach is skipped, and
  // the assertion that follows fails for a reason that has nothing to do with the
  // test. Detaching inside the poll is safe because it is only issued while terminal
  // mode is actually observed, and it is idempotent once rail mode is reached.
  await expect
    .poll(
      async () => {
        if (await page.locator(".af-app.af-kb-rail").isVisible()) {
          return "rail";
        }
        if (await page.locator(".af-app.af-kb-terminal").isVisible()) {
          await page.keyboard.press("Control+]");
          return "terminal";
        }
        return "neither";
      },
      { message: "the rail must end up owning the keyboard", timeout: 15_000 },
    )
    .toBe("rail");

  // Hand the keyboard back to the DOCUMENT. Selecting the view above is a click on a
  // <button>, which leaves that button focused — and index.ts's document-level key
  // handler returns early for a focused native control, deliberately, so a focused
  // "+ New" keeps its own Enter (isNativeControl, index.ts). Without this blur the
  // helper swallows the very chords it exists to set up: the first `]` after it went
  // to the viewtab button and the view never cycled. Rail mode's real invariant is
  // the one the callers state — "the active element is document.body" — so establish
  // that, not merely the CSS class.
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  await expect
    .poll(() => page.evaluate(() => document.activeElement?.tagName ?? ""), {
      message: "no native control may hold focus, or the document-level key handler never sees the chord",
      timeout: 5_000,
    })
    .toBe("BODY");
}

/** How far a terminal viewport sits from the bottom, in px (#2816).
 *
 *  0 (within a pixel of rounding) means "pinned to the newest output". This is the
 *  honest way to ask "did the wheel scroll us back into history?", because it is
 *  invariant under the terminal GROWING: new output keeps a pinned viewport pinned,
 *  while it moves the raw scrollTop by a row every time. An exact scrollTop
 *  comparison cannot tell those two apart, which is the whole of the #2681 flake. */
async function distanceFromBottom(viewport: Locator): Promise<number> {
  return viewport.evaluate((el) => el.scrollHeight - el.clientHeight - el.scrollTop);
}

/** One of the quiet lifecycle glyphs revealed on the selected rail row (#2186). */
function railAction(page: Page, title: string, name: "Archive session" | "Restore session" | "Delete session"): Locator {
  return row(page, title).getByRole("button", { name: `${name} “${title}”`, exact: true, includeHidden: true });
}

async function openRailActions(p: Page, title: string): Promise<void> {
  const trigger = row(p, title).getByRole("button", { name: `Actions for ${title}`, exact: true });
  if (await trigger.getAttribute("aria-expanded") !== "true") await trigger.click();
}
async function clickRailAction(p: Page, title: string, name: "Archive session" | "Restore session" | "Delete session"): Promise<void> {
  await openRailActions(p, title);
  await railAction(p, title, name).click();
}
async function taskAction(target: Locator, label: string): Promise<void> {
  if (label === "Enable" || label === "Disable") await target.getByRole("switch").click();
  else await target.getByRole("button", { name: label, exact: true }).click();
  if (label === "Remove") await target.page().getByRole("dialog").getByRole("button", { name: "Remove", exact: true }).click();
}

/** One state's checkbox in the rail's filter menu (feat: hide archived by default). */
function filterItem(page: Page, kind: string): Locator {
  return page.locator(`.af-filter-item[data-kind="${kind}"]`);
}

/**
 * Sets one state's checkbox in the rail filter and closes the menu.
 *
 * Idempotent (it clicks only when the box disagrees), because these flows share one
 * page in serial order and the filter is PERSISTED: a test that assumed a starting
 * state instead of asserting it would pass or fail on whatever the previous test
 * left in localStorage. Every test that changes the filter restores it before it
 * ends, for the same reason.
 */
async function setFilter(page: Page, kind: string, on: boolean): Promise<void> {
  await page.locator(".af-rail-filter").click();
  const item = filterItem(page, kind);
  await expect(item).toBeVisible();
  if ((await item.getAttribute("aria-checked")) !== String(on)) {
    await item.click();
  }
  await expect(item).toHaveAttribute("aria-checked", String(on));
  // Dismiss by clicking outside the control (the rail title is inert chrome).
  await page.locator(".af-rail-title").click();
  await expect(page.locator(".af-filter-menu")).toBeHidden();
}

/** Restores the default filter — every state but archived — via the menu's own reset,
 *  so a test leaves the shared page as it found it. */
async function resetFilter(page: Page): Promise<void> {
  await page.locator(".af-rail-filter").click();
  const reset = page.locator(".af-filter-reset");
  if (await reset.isEnabled()) {
    await reset.click();
  }
  await expect(reset).toBeDisabled();
  await page.locator(".af-rail-title").click();
  await expect(page.locator(".af-filter-menu")).toBeHidden();
}

/** A project switcher menu item by its EXACT repo basename (redesign PR2). Filters on
 *  the name span with an anchored regex so "mock-repo" never also matches
 *  "mock-repo-2" / "mock-repo-3" (they share the prefix). */
function projectItem(page: Page, name: string): Locator {
  return page
    .locator(".af-project-menu .af-project-item")
    .filter({ has: page.locator(".af-project-item-name", { hasText: new RegExp(`^${name}$`) }) });
}

/**
 * Simulates dragging the tab labelled `tabText` from the tab bar onto an `edge` of
 * the (single) current pane. Playwright's mouse-based dragTo doesn't drive HTML5
 * drag-and-drop reliably, so we dispatch the drag events ourselves with a shared
 * DataTransfer — the same object across dragstart/dragover/drop makes getData work,
 * exactly as a real drag would — and aim the drop at the edge band so the pane splits
 * in that direction (see split.ts zoneAt). A center drop uses the middle instead.
 */
async function dragTabToPane(page: Page, tabText: string, edge: "left" | "right" | "top" | "bottom" | "center"): Promise<void> {
  await page.evaluate(
    ({ tabText, edge }) => {
      const tab = [...document.querySelectorAll(".af-tabbar .af-tab")].find((t) => t.textContent?.includes(tabText));
      const pane = document.querySelector(".af-term-host .af-pane");
      if (!tab || !pane) {
        throw new Error("drag source or target pane not found");
      }
      const dt = new DataTransfer();
      tab.dispatchEvent(new DragEvent("dragstart", { bubbles: true, cancelable: true, dataTransfer: dt }));
      const r = pane.getBoundingClientRect();
      let x = r.left + r.width / 2;
      let y = r.top + r.height / 2;
      const m = 6;
      if (edge === "left") {
        x = r.left + m;
      } else if (edge === "right") {
        x = r.right - m;
      } else if (edge === "top") {
        y = r.top + m;
      } else if (edge === "bottom") {
        y = r.bottom - m;
      }
      const init = { bubbles: true, cancelable: true, dataTransfer: dt, clientX: x, clientY: y };
      pane.dispatchEvent(new DragEvent("dragenter", init));
      pane.dispatchEvent(new DragEvent("dragover", init));
      pane.dispatchEvent(new DragEvent("drop", init));
      tab.dispatchEvent(new DragEvent("dragend", { bubbles: true, dataTransfer: dt }));
    },
    { tabText, edge },
  );
}

/**
 * Reduces the shown session's tab bar to its single unclosable Agent tab, whatever the
 * previous test left behind — and with it the layout, since dropping to one tab
 * validates every pane back down to one.
 *
 * The suite is serial against one daemon, so a test that fails BEFORE its own cleanup
 * hands the next test a stray tab. That next test then either quietly exercises a
 * different path than it claims, or reds out on a precondition — a second failure
 * pointing at the wrong subject, which is exactly what makes a red suite hard to read
 * (#1897). Asserting the state you need is cheaper than inheriting it.
 *
 * The agent tab (index 0) renders no ×, so closing every × converges on it.
 *
 * The loop converges on "no close control remains" rather than on a tab count. It
 * used to stop after nine iterations because that was af's per-session ceiling;
 * with the cap removed (#3023) a fixture holding ten or more closable tabs would
 * have exited still dirty and then failed its own postcondition — cascading one
 * test's state into every later serial test, with the failure surfacing somewhere
 * else entirely. The remaining bound is a runaway guard, deliberately not the old
 * product limit, so it cannot quietly become a cap again.
 */
async function resetToAgentTab(page: Page): Promise<void> {
  const tabbar = page.locator(".af-tabbar");
  const runawayGuard = 200;
  for (let guard = 0; guard < runawayGuard; guard++) {
    const closable = tabbar.locator(".af-tab-close");
    if ((await closable.count()) === 0) {
      break;
    }
    const before = await tabbar.locator(".af-tab").count();
    if (!(await tabbar.isVisible())) await openSessionActions(page);
    await closable.first().click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(tabbar.locator(".af-tab")).toHaveCount(before - 1, { timeout: 30_000 });
  }
  await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
}

/** Secondary session operations live in the same keyboard/pointer disclosure. */
async function openSessionActions(page: Page): Promise<void> {
  const trigger = page.getByRole("button", { name: /^(More app controls|More session actions)$/ }).filter({ visible: true });
  await expect(trigger).toBeVisible();
  if (await trigger.getAttribute("aria-expanded") !== "true") await trigger.click();
}

/** Creates a tab through the header's one-click Terminal button; the `t` keyboard
 *  shortcut is its one-keystroke twin. */
async function createTerminalTab(page: Page): Promise<void> {
  const tabbar = page.locator(".af-tabbar");
  // What the pane is bound to BEFORE the new tab exists, so the wait at the end is
  // for a change of state rather than for an elapsed duration.
  const pane = page.locator(".af-term-host .af-pane").first();
  const boundBefore = await pane.getAttribute("data-tab-id");
  const tabsBefore = await tabbar.locator(".af-tab").count();

  const newTerminal = page.locator(".af-term-new-shell").filter({ visible: true });
  await expect(newTerminal).toHaveCount(1);
  await newTerminal.click();

  // The click says the REQUEST went out. It does not say the tab exists, nor
  // that the pane has been rebound to it — and returning there is a race every caller
  // inherits, because `.af-term-host` is a single PERSISTENT element (web/src/index.ts
  // keeps it alive across renders so a focused xterm survives rail updates). Clicking
  // it before the rebind focuses the xterm of the tab being LEFT, so keystrokes meant
  // for a fresh shell go to the agent instead.
  //
  // That produces a red nobody can read. Text typed into claude still appears inside
  // `.af-term-host`, so a toContainText assertion passes and only the "did it
  // execute?" assertion fails, twenty lines later, looking exactly like a lost
  // keystroke in the product (#2811/#2856) rather than a test that typed into the
  // wrong terminal.
  //
  // data-tab-id is the honest signal: split.ts publishes what each pane is bound to
  // precisely because an ordinal shifts and a name can be renamed (#1779/#1901).
  // Waiting for it does NOT wait for the socket — the rebind happens during the UI
  // reconcile while the new tab's WebSocket is still connecting — so a caller that
  // means to type into a connecting terminal still can.
  await expect(tabbar.locator(".af-tab")).toHaveCount(tabsBefore + 1, { timeout: 30_000 });
  await expect(pane, "the pane must be bound to the new tab before anyone types into it").not.toHaveAttribute(
    "data-tab-id",
    boundBefore ?? "",
  );
}

/**
 * Focuses a freshly created shell tab and does not return until the shell is
 * demonstrably READING keystrokes.
 *
 * `data-term-status="open"` says the socket is open, which is NOT the same as the
 * shell being ready for input: on a loaded runner the first characters typed into a
 * new tab can be lost before anything reads them. What that produces is not an
 * obvious dropped keystroke but a MANGLED command — observed in CI, where the
 * leading `for i in $(seq 1 80); do printf 'mouse` of a setup command vanished, the
 * surviving tail left the shell sitting at a PS2 continuation prompt, the loop never
 * ran, and the test then failed waiting on output that was never going to appear.
 * The assertion that failed was 56 lines away from the behaviour under test, which
 * is exactly what makes this kind of red expensive to read (#1897).
 *
 * A comment line is inert to the shell, so re-sending it can never change shell
 * state; its ECHO is the proof that keystrokes now reach something that reads them.
 * (If the leading `#` itself is the character that gets lost, the shell answers
 * "command not found" — which contains the marker too, and equally proves it is
 * reading.) This is setup only: it asserts nothing about the product beyond the
 * precondition every one of these tests already assumed silently.
 */
async function typeableShellTab(p: Page): Promise<Locator> {
  const host = p.locator(".af-term-host");
  await expect(p.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  await host.click();
  const marker = "af-shell-typeable";
  await expect(async () => {
    await p.keyboard.type(`# ${marker}`);
    await p.keyboard.press("Enter");
    await expect(host).toContainText(marker, { timeout: 3_000 });
  }).toPass({ timeout: 45_000, intervals: [500, 1_000, 2_000] });
  return host;
}

/**
 * The terminal row a command's OUTPUT begins on: a row whose text STARTS with
 * `text`, the newest such row.
 *
 * Not "a row containing it", and not `toContainText` on the host, because the shell
 * echoes the command line before it runs it — and the command line carries the same
 * text, after the prompt. A wait on the text alone passes on that echo, the output
 * has not arrived, and the row it picks is the command line, so a gesture aimed at
 * its left edge lands on the prompt (#4585: the long press copied `#`). Output
 * printed at column 0 is the one row whose text begins with it; the echo begins with
 * the prompt. Waiting for THIS row to be visible is waiting for the output itself.
 *
 * Pair it with {@link LATE_OUTPUT}, which makes the race this guards against happen
 * on every run instead of on an unlucky one.
 */
function outputRowStartingWith(host: Locator, text: string): Locator {
  const anchored = new RegExp(`^${text.replace(/[.*+?^${}()|[\]\\/]/g, "\\$&")}`);
  return host.locator(".xterm-rows > div", { hasText: anchored }).last();
}

/**
 * Appended to a command whose output a test then locates and presses on: the output
 * arrives a second AFTER the shell has echoed the command line, instead of usually
 * in the same frame. This is not a wait — the test never sleeps on it — it is the
 * late-output condition #4585 flaked on, staged deliberately, so a wait that is
 * satisfied by the echo fails every run rather than one run in a hundred. The output
 * itself is byte-for-byte what printf wrote.
 */
const LATE_OUTPUT = " | { sleep 1; cat; }";

interface ElementBox {
  x: number;
  y: number;
  width: number;
  height: number;
}

/**
 * Dispatches a drop carrying a HAND-CRAFTED drag payload ({index, tabs}) onto the
 * (single) current pane — bypassing the real tab buttons so a stale / out-of-range /
 * mid-drag-reorder snapshot can be injected. Used to prove the drop handler validates
 * the payload (range + drag-time tab-set snapshot vs live) and no-ops an invalid one
 * instead of binding a pane to the wrong / a nonexistent tab.
 */
async function dropSnapshotOnPane(page: Page, payload: { index: number; tabs: string[] }): Promise<void> {
  await page.evaluate((payload) => {
    const pane = document.querySelector(".af-term-host .af-pane");
    if (!pane) {
      throw new Error("no pane to drop on");
    }
    const dt = new DataTransfer();
    dt.setData("application/x-af-tab", JSON.stringify(payload));
    const r = pane.getBoundingClientRect();
    const init = {
      bubbles: true,
      cancelable: true,
      dataTransfer: dt,
      clientX: r.right - 6, // aim at the right edge → a split, if it were allowed
      clientY: r.top + r.height / 2,
    };
    pane.dispatchEvent(new DragEvent("dragover", init));
    pane.dispatchEvent(new DragEvent("drop", init));
  }, payload);
}

/**
 * Drags the tab labelled `tabText` onto an `edge` of the pane at `paneIndex`, HIT-TESTING
 * the drop point the way the browser does instead of dispatching straight at the pane.
 *
 * This is what makes it a regression test for the iframe-swallow bug. dragTabToPane above
 * dispatches directly on .af-pane, which bypasses hit-testing entirely — it would pass
 * whether or not a frame covers the pane, so it can't see this bug. Here the drop point is
 * resolved with elementFromPoint (which honours pointer-events, exactly like the browser's
 * own drag hit-testing). Landing on an <iframe> means the real browser delivers the event
 * to the FRAMED document and this document sees no dragover/drop at all, so that case
 * dispatches NOTHING — reproducing the user's "nothing happens". Returns what was hit so a
 * test can assert on the swallow itself.
 *
 * The aim point is the MIDDLE of the edge band, which is where a user actually drags. A few
 * px from the rim (dragTabToPane's `m = 6`) would land in .af-pane-host's ~10px padding
 * gutter — parent DOM that never swallowed anything — and would quietly miss the bug.
 */
async function dragTabOntoPaneHitTested(
  page: Page,
  tabText: string,
  edge: "left" | "right" | "top" | "bottom" | "center",
  paneIndex = 0,
): Promise<{ hitTag: string; swallowed: boolean }> {
  return await page.evaluate(
    ({ tabText, edge, paneIndex, band }) => {
      const tab = [...document.querySelectorAll(".af-tabbar .af-tab")].find((t) => t.textContent?.includes(tabText));
      const pane = [...document.querySelectorAll(".af-term-host .af-pane")][paneIndex];
      if (!tab || !pane) {
        throw new Error("drag source or target pane not found");
      }
      const dt = new DataTransfer();
      // The real delegated dragstart listener stamps the payload AND sets the body flag
      // the pointer-events rule keys off — so the hit-test below sees true drag state.
      tab.dispatchEvent(new DragEvent("dragstart", { bubbles: true, cancelable: true, dataTransfer: dt }));

      const r = pane.getBoundingClientRect();
      let x = r.left + r.width / 2;
      let y = r.top + r.height / 2;
      const inset = band / 2; // the middle of the outer band
      if (edge === "left") {
        x = r.left + r.width * inset;
      } else if (edge === "right") {
        x = r.right - r.width * inset;
      } else if (edge === "top") {
        y = r.top + r.height * inset;
      } else if (edge === "bottom") {
        y = r.bottom - r.height * inset;
      }

      const hitEl = document.elementFromPoint(x, y);
      const swallowed = hitEl instanceof HTMLIFrameElement;
      const hitTag = hitEl ? hitEl.tagName.toLowerCase() : "none";
      if (hitEl && !swallowed) {
        // Dispatch on whatever the pointer really lands on; the pane's handlers catch it
        // as it bubbles, just as a genuine drag would.
        const init = { bubbles: true, cancelable: true, dataTransfer: dt, clientX: x, clientY: y };
        hitEl.dispatchEvent(new DragEvent("dragenter", init));
        hitEl.dispatchEvent(new DragEvent("dragover", init));
        hitEl.dispatchEvent(new DragEvent("drop", init));
      }
      tab.dispatchEvent(new DragEvent("dragend", { bubbles: true, dataTransfer: dt }));
      return { hitTag, swallowed };
    },
    { tabText, edge, paneIndex, band: 0.3 }, // EDGE_BAND in split.ts
  );
}

/**
 * Drags one finger down the page from `fromY` to `toY`, through CDP's
 * Input.dispatchTouchEvent — the same call Playwright's own touchscreen.tap makes.
 *
 * That routing is the point (#2682). These arrive as TRUSTED touch events at the
 * browser's gesture pipeline, so Chromium decides who owns the drag exactly as it
 * does on a phone: whether it pans, whether preventDefault claims it, and whether
 * compatibility mouse events follow. TouchEvents synthesized in page.evaluate would
 * prove only that our listeners ran, which is the false pass the issue warns about.
 * The context must be built with hasTouch, or Chromium ignores these entirely.
 */
async function touchDrag(cdp: CDPSession, x: number, fromY: number, toY: number, steps = 12): Promise<void> {
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y: fromY }] });
  for (let step = 1; step <= steps; step++) {
    await cdp.send("Input.dispatchTouchEvent", {
      type: "touchMove",
      touchPoints: [{ x, y: fromY + ((toY - fromY) * step) / steps }],
    });
  }
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
}

/**
 * touchDrag at a measured cadence (#5020): `steps` moves paced `stepMs` apart on
 * the wall clock, so the gesture's release velocity — and therefore its momentum —
 * is a parameter of the test rather than an accident of CDP round-trip time. The
 * final `tail` moves go back-to-back so the velocity window always ends on fresh,
 * fast samples: a real finger accelerates into the lift, and a lone stalled send
 * before touchEnd would otherwise empty the ~100ms estimator window. `tailShare`
 * (default: the tail's even share) gives the tail a bigger slice of the travel —
 * the whip at the end of a hard flick. Whipped tails (tailStepMs 0) pipeline their
 * sends into ~one flight; `tailStepMs > 0` still QUEUES sends rather than awaiting
 * them, so the tail lands at a real wall-clock cadence instead of one CDP
 * round-trip per move, and the lift rides in the final move's flight — an awaited
 * round-trip between last move and touchEnd would register as a stationary hold
 * and dilute the measured velocity.
 */
async function touchDragTimed(
  cdp: CDPSession,
  x: number,
  fromY: number,
  toY: number,
  steps: number,
  stepMs: number,
  tail = 2,
  holdBeforeEndMs = 0,
  tailShare?: number,
  tailStepMs = 0,
): Promise<void> {
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y: fromY }] });
  const span = toY - fromY;
  const share = tailShare ?? tail / (steps + tail);
  const piped: Promise<unknown>[] = [];
  for (let step = 1; step <= steps + tail; step++) {
    const pos =
      step <= steps
        ? fromY + (span * (1 - share) * step) / steps
        : fromY + span * (1 - share) + (span * share * (step - steps)) / tail;
    const sent = cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x, y: pos }] });
    if (step <= steps) {
      await sent;
      await new Promise((resolve) => setTimeout(resolve, stepMs));
    } else if (tailShare !== undefined && tailStepMs === 0) {
      piped.push(sent); // the whip: everything in one flight, lands inside ~1 RTT
    } else if (tailStepMs > 0) {
      // A paced tail queues instead of awaiting: sends go out at wall-clock
      // cadence, so arrival spacing holds on a slow runner instead of stretching
      // to one round-trip per move.
      piped.push(sent);
      if (step < steps + tail) {
        await new Promise((resolve) => setTimeout(resolve, tailStepMs));
      }
    } else {
      await sent;
    }
  }
  if (holdBeforeEndMs > 0) {
    await Promise.all(piped);
    await new Promise((resolve) => setTimeout(resolve, holdBeforeEndMs));
    await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    return;
  }
  // The lift queues behind the last move in the same flight — see the note above.
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  await Promise.all(piped);
}

/**
 * Taps once at a point — the gesture that must keep reaching a mouse-aware
 * application even when the drag above no longer does.
 *
 * The tap CARRIES A FEW PIXELS OF MOVEMENT, because a real finger does. That jitter
 * is the entire difference between a tap the terminal has to pass through and a
 * scroll it has to claim, and it is invisible to a tap synthesized as a bare
 * down-up: claiming a touch means cancelling it, and a cancelled touch fires no
 * compatibility mouse events, so a tap held slightly unsteady would silently stop
 * reaching the application while a perfectly still one kept working.
 */
/** Holds one finger still at a point for long enough to be a long press, then lifts
 *  it. No touchmove at all: a press that wobbles past the threshold is a scroll, and
 *  that boundary is asserted separately. */
async function touchLongPress(cdp: CDPSession, x: number, y: number, holdMs = 700): Promise<void> {
  await touchPressAndHold(cdp, x, y, holdMs);
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
}

/** The first half of a long press: down, and held past the threshold, WITHOUT the
 *  lift — so a test can look at the world while the finger is still on the glass. */
async function touchPressAndHold(cdp: CDPSession, x: number, y: number, holdMs = 700): Promise<void> {
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y }] });
  await new Promise((resolve) => setTimeout(resolve, holdMs));
}

async function touchTap(cdp: CDPSession, x: number, y: number): Promise<void> {
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y }] });
  // Several small steps rather than one, because they are what a wobble really looks
  // like and what a naive implementation accumulates: each is a fraction of a row on
  // its own, so only the running total ever reaches one. Their sum stays under the
  // scroll threshold, which is what makes this a tap and not a short drag.
  for (const step of [2, 4, 6]) {
    await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x, y: y + step }] });
  }
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
}

/** Polls a scroll offset until it has been still for `quietMs` wall time — i.e. a
 *  momentum coast has run out — then returns the settled value (#5020). One equal
 *  sample is NOT enough: near the decay floor a coast emits a whole row only every
 *  ~400ms, so a single quiet interval can fall mid-coast. */
async function settledScrollTop(viewport: Locator, quietMs = 600, timeoutMs = 15_000): Promise<number> {
  const deadline = Date.now() + timeoutMs;
  let prev = await viewport.evaluate((el) => el.scrollTop);
  let quietSince = Date.now();
  while (Date.now() < deadline) {
    await new Promise((resolve) => setTimeout(resolve, 150));
    const next = await viewport.evaluate((el) => el.scrollTop);
    if (next !== prev) {
      prev = next;
      quietSince = Date.now();
    } else if (Date.now() - quietSince >= quietMs) {
      return next;
    }
  }
  return prev;
}

/** The same settle, for the wheel-report stream on the alternate-screen path. */
async function settledReportCount(reports: readonly unknown[], quietMs = 600, timeoutMs = 15_000): Promise<number> {
  const deadline = Date.now() + timeoutMs;
  let prev = reports.length;
  let quietSince = Date.now();
  while (Date.now() < deadline) {
    await new Promise((resolve) => setTimeout(resolve, 150));
    const next = reports.length;
    if (next !== prev) {
      prev = next;
      quietSince = Date.now();
    } else if (Date.now() - quietSince >= quietMs) {
      return next;
    }
  }
  return prev;
}

/** One decoded SGR (1006) mouse report inside the PTY input the page sent. */
interface SgrReport {
  button: number;
  release: boolean;
}

/**
 * Every SGR mouse report in the captured OpInput stream, in order.
 *
 * Wheel reports arrive as `\x1b[<64;col;rowM` (up) and `\x1b[<65;col;rowM`
 * (down); a click is a press/release pair `\x1b[<0;col;rowM` then `...m`. The
 * button field is read raw rather than masked, so a direction leak (the wrong
 * button) is as visible as a missing report.
 */
function sgrReportButtons(payloads: number[][]): SgrReport[] {
  const text = payloads.map((bytes) => String.fromCharCode(...bytes)).join("");
  return [...text.matchAll(/\x1b\[<(\d+);\d+;\d+([Mm])/g)].map((m) => ({ button: Number(m[1]), release: m[2] === "m" }));
}

/** Points the task modal's schedule picker (#2057) at the "every N minutes" preset.
 *  The task form no longer has a bare cron text box: a schedule TYPE plus its
 *  contextual inputs generate the expression, so a test that wants an
 *  every-N-minutes cron drives the preset that produces it. */
async function setEveryNMinutes(modal: Locator, minutes: number): Promise<void> {
  await modal.locator('select[aria-label="Schedule type"]').selectOption("everyNMinutes");
  await modal.locator('input[aria-label="Interval"]').fill(String(minutes));
}

/** Points the schedule picker at Custom and fills its raw cron field — the advanced
 *  escape hatch, and the only place a literal expression is typed now. */
async function setCustomCron(modal: Locator, expr: string): Promise<void> {
  await modal.locator('select[aria-label="Schedule type"]').selectOption("custom");
  await modal.locator('input[aria-label="Cron expression"]').fill(expr);
}

/** Schedule used by the task CRUD case before it manually fires TriggerTask.
 *  Keep the minute user-visible, but place the next matching hour far beyond this
 *  two-minute suite so the real scheduler cannot race the manual RPC under test. */
function manualTriggerFixtureCron(now: Date): string {
  return `${now.getMinutes()} ${(now.getHours() + 12) % 24} * * *`;
}

/** Minimal matcher for the minute/hour fields the fixture helper emits. */
function cronMatchesMinute(cron: string, when: Date): boolean {
  const [minuteField, hourField] = cron.split(" ");
  const matches = (field: string, value: number): boolean => {
    if (field === "*") return true;
    const every = /^\*\/(\d+)$/.exec(field);
    return every ? value % Number(every[1]) === 0 : Number(field) === value;
  };
  return matches(minuteField, when.getMinutes()) && matches(hourField, when.getHours());
}

/** Opens the app on the loopback daemon and asserts the tokenless auto-connect
 *  (#1696): the SPA learns via /v1/auth-info that this loopback client needs no
 *  token, skips the paste-token login entirely, and renders the authed shell with
 *  NO credential. The absence of the #af-token field is the proof no login was
 *  shown; the rail being populated proves the Snapshot was fetched authorized. */
async function openTokenless(page: Page): Promise<void> {
  await pinRealFixtureProject(page);
  await page.goto("/");
  // The authed shell renders without any login interaction.
  await expect(page.locator(".af-app")).toBeVisible();
  // The paste-token login was never required — its input is absent from the DOM.
  await expect(page.locator("#af-token")).toHaveCount(0);
  await assertRealRailFixture(page);
}

/**
 * A fresh browser tab has no persisted project choice, so the product correctly
 * defaults to the project holding the newest live session. This harness creates
 * sessions in several repos as it runs; its real-rail tests intentionally consume
 * the original mock repo. Pin that contract before the app's first script executes.
 * The sessionStorage marker makes it one-shot, so later project-persistence tests can
 * select another repo and reload without this setup overwriting their choice.
 */
async function pinRealFixtureProject(page: Page): Promise<void> {
  const repo = process.env.AF_MOCK_REPO;
  if (!repo) return;
  await page.addInitScript((fixtureRepo) => {
    if (window.top !== window) return;
    try {
      const marker = "af-selftest-real-project-pinned";
      if (sessionStorage.getItem(marker) === "1") return;
      localStorage.setItem("af-project", fixtureRepo);
      sessionStorage.setItem(marker, "1");
    } catch {
      // Sandboxed/non-origin documents can deny storage; the real app document does
      // not, and assertRealRailFixture will report the selected repo if that changes.
    }
  }, repo);
}

class RealRailFixtureUnavailableError extends Error {}

/**
 * Describes the three surfaces that can disagree when the seeded rail disappears:
 * the browser's selected project/rendered rows, an out-of-page real Snapshot probe,
 * and a fresh real events socket. Page routing does not affect APIRequestContext, so
 * the Snapshot line still reports the daemon's truth when a regression test (or a
 * stale service worker/client projection) gives the SPA an empty response.
 */
async function realRailDiagnostics(page: Page): Promise<string> {
  const selectedRepo = await page.locator(".af-project-switch-name").textContent().catch(() => null);
  const selectedRepoKey = await page.evaluate(() => localStorage.getItem("af-project")).catch(() => null);
  const renderedRows = await page.locator(".af-rail-list .af-row").allTextContents().catch(() => []);
  const liveState = await page.locator(".af-app").getAttribute("data-live").catch(() => null);

  let snapshotLine: string;
  try {
    const url = new URL("/v1/Snapshot", page.url()).toString();
    const response = await page.context().request.post(url, { data: { repo_id: "" } });
    const status = response.status();
    const text = await response.text();
    let body: unknown;
    try {
      body = JSON.parse(text);
    } catch {
      body = text;
    }
    const envelope = body as {
      data?: { instances?: Array<{ title?: unknown; worktree?: { repo_path?: unknown } }> | null };
      error?: unknown;
    };
    const instances = Array.isArray(envelope?.data?.instances) ? envelope.data.instances : [];
    const rows = instances.map(
      (instance) =>
        `title=${JSON.stringify(instance.title ?? null)} repo=${JSON.stringify(instance.worktree?.repo_path ?? null)}`,
    );
    snapshotLine = `status=${status} error=${JSON.stringify(envelope?.error ?? null)} instances=[${rows.join(", ")}]`;
  } catch (err) {
    snapshotLine = `request failed: ${err instanceof Error ? err.message : String(err)}`;
  }

  const eventsLine = await page
    .evaluate(
      (timeoutMs) =>
        new Promise<string>((resolve) => {
          const url = new URL("/v1/events", window.location.href);
          url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
          // Keep the probe distinguishable from the app's subscription. Tests can
          // isolate a stale client projection while this socket still reaches the
          // daemon's real events plane; the daemon ignores the diagnostic marker.
          url.searchParams.set("af_selftest_probe", "1");
          const socket = new WebSocket(url);
          let settled = false;
          const finish = (result: string): void => {
            if (settled) return;
            settled = true;
            clearTimeout(timer);
            socket.close();
            resolve(result);
          };
          const timer = window.setTimeout(() => finish(`timeout after ${timeoutMs}ms`), timeoutMs);
          socket.addEventListener("open", () => finish("open"), { once: true });
          socket.addEventListener("error", () => finish("error"), { once: true });
          socket.addEventListener("close", (event) => finish(`closed code=${event.code} reason=${JSON.stringify(event.reason)}`), {
            once: true,
          });
        }),
      1_500,
    )
    .catch((err) => `probe failed: ${err instanceof Error ? err.message : String(err)}`);

  return [
    `selected repo=${JSON.stringify(selectedRepo)} persisted=${JSON.stringify(selectedRepoKey)}`,
    `rendered rail rows=${JSON.stringify(renderedRows)} ui events=${JSON.stringify(liveState)}`,
    `real Snapshot: ${snapshotLine}`,
    `real events: ${eventsLine}`,
  ].join("\n");
}

/** Fails at the first missing-row boundary instead of blaming the next selector. */
async function assertRealRailFixture(page: Page, expectedTitle = SESSION_A): Promise<void> {
  try {
    // Presence, not CSS visibility: the responsive rail is deliberately
    // visibility:hidden while its mobile drawer is closed.
    await expect(row(page, expectedTitle)).toHaveCount(1, { timeout: 3_000 });
  } catch {
    throw new RealRailFixtureUnavailableError(
      `real rail fixture unavailable: expected ${JSON.stringify(expectedTitle)}\n${await realRailDiagnostics(page)}`,
    );
  }
}

// NO file-wide serial mode, deliberately (#1898).
//
// The flows do share one daemon and one page, and they must run IN ORDER — but
// order is not what serial mode buys. `fullyParallel: false` + `workers: 1`
// (playwright.config.ts) already run every test sequentially, in declaration
// order, in one worker. With `retries: 0`, the ONLY thing a file-wide
// `mode: "serial"` added was this: when any test fails, skip every test after it.
//
// That is a gate that blinds itself. A failure is exactly when the rest of the
// suite most needs to run, and the cost is not hypothetical — a single flake in
// the status-dots test (#1898) skipped 41 tests, and #1895's fixture drift skipped
// every test behind it on the branch that found it. A regression in any of them
// would have been invisible behind an unrelated red.
//
// Ordinary test isolation replaces it. Playwright discards the worker process
// after a failure and starts a new one, so beforeAll re-runs and the next test
// gets a fresh page, a fresh login, and fresh module state — the page-level
// pollution serial mode was protecting against cannot cross a failure. What
// survives a restart is the DAEMON's state, which is why the few tests that hand
// state to each other are grouped into their own small serial describe (see
// "create → kill" below): the blast radius of a failure is that group, not the
// file.
//
// So: a new test belongs at the top level unless it consumes state another test
// produced. If it does, put the pair in their own serial describe — never reach
// for a file-wide one.

let page: Page;
// The title of the session the create flow makes, handed to the kill flow. It is
// module state, so a worker restart resets it — which is exactly why the two flows
// that share it live in one serial describe rather than at the top level.
let createdTitle = "";
// The hook-backend twin of createdTitle, handed between the remote create and
// remote kill pair below — module state for the same worker-restart reason.
let remoteCreatedTitle = "";
let realRailUnavailable = "";
// Keep the tagged details at each declaration (instead of registering through a
// wrapper) so a failure still reports its real source line; beforeEach uses the tag
// to skip only seeded-rail consumers after a worker restart.
const REAL_FIXTURE_TAG = "@real-fixture";
const REAL_FIXTURE = { tag: REAL_FIXTURE_TAG };

test.beforeAll(async ({ browser }) => {
  page = await browser.newPage();
  try {
    await openTokenless(page);
  } catch (err) {
    if (!(err instanceof RealRailFixtureUnavailableError)) throw err;
    // Do not fail beforeAll: Playwright would restart it for every following test.
    // The first tokenless test reports this once; after a mid-suite worker restart,
    // tagged real-fixture tests skip while independent mocked tests keep running.
    realRailUnavailable = err.message;
  }
});

test.beforeEach(({}, testInfo) => {
  if (realRailUnavailable === "" || !testInfo.tags.includes(REAL_FIXTURE_TAG)) return;
  testInfo.skip(true, "the seeded real rail is unavailable; see the initiating #2276 diagnostic failure");
});

test.afterAll(async () => {
  await page.close();
});

test("tokenless loopback (#1696): the SPA auto-connects with no token, no login screen", async () => {
  test.skip(realRailUnavailable !== "", "the dedicated #2276 diagnostic test reports the missing real rail");
  // The authed shell is up (openTokenless asserted it) with NO paste-token step —
  // reload to prove it is not a one-off: a fresh load re-probes /v1/auth-info and
  // again auto-connects with no credential.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await expect(page.locator("#af-token")).toHaveCount(0);
  await assertRealRailFixture(page);
  // The events WS connected on the empty-token credential (the ?access_token= is
  // blank and the loopback peer is exempt): the client publishes an open stream.
  await expect(page.locator(".af-app")).toHaveAttribute("data-live", "open");
});

test("#2276: a fresh shell with no seeded real row reports rail-plane diagnostics", async ({ browser }) => {
  if (realRailUnavailable) throw new Error(realRailUnavailable);
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await p.routeWebSocket(
      (url) => url.pathname === "/v1/events" && !url.searchParams.has("af_selftest_probe"),
      () => {
        // Keep the app's socket open but deliberately silent: the browser
        // projection stays on its mocked Snapshot while the marked diagnostic
        // socket below bypasses this route and probes the real events plane.
      },
    );
    await p.route("**/v1/Snapshot", async (route) => {
      const resp = await route.fetch();
      const body = await resp.json();
      const fixturelessBody = body?.data ? { ...body, data: { ...body.data, instances: [] } } : body;
      await route.fulfill({
        status: resp.status(),
        contentType: "application/json",
        body: JSON.stringify(fixturelessBody),
      });
    });

    let failure = "";
    try {
      await openTokenless(p);
    } catch (err) {
      failure = err instanceof Error ? err.message : String(err);
    }

    expect(failure).toContain(`real rail fixture unavailable: expected ${JSON.stringify(SESSION_A)}`);
    expect(failure).toContain("selected repo=");
    expect(failure).toContain("real Snapshot: status=200");
    const snapshotDiagnostic = failure.split("\n").find((line) => line.startsWith("real Snapshot: ")) ?? "";
    expect(snapshotDiagnostic).toContain(JSON.stringify(SESSION_A));
    expect(failure).toContain("real events: open");
  } finally {
    await stopPolledRoutes(ctx);
    await ctx.close();
  }
});

// The auth-info envelope the SPA probes, as the daemon would send it.
function authInfoBody(required: boolean): string {
  return JSON.stringify({ data: { auth_required: required }, error: null });
}

// The daemon's REAL failure envelope: `error` is an OBJECT ({message}), not a
// string (apiproto.EnvelopeError). This is the shape that used to render as the
// literal text "[object Object]" on every error surface.
function failureBody(message: string): string {
  return JSON.stringify({ data: null, error: { message, daemon_rejected: true } });
}

test("the tokenless path follows the daemon's answer, not loopback detection (#1696)", async ({ browser }) => {
  // This browser IS a loopback peer, so a client that decided "no token" by sniffing
  // its own address would auto-connect here. Force the daemon's answer to
  // auth_required=true and the SPA must show the paste-token login anyway — that is
  // the proof the tokenless path keys off /v1/auth-info and nothing else, so it will
  // equally trigger for a NETWORK peer whose daemon reports no token required
  // (the require_token=false default).
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/auth-info", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: authInfoBody(true) }),
  );

  await p.goto("/");
  await expect(p.locator("#af-token")).toBeVisible();
  await expect(p.locator(".af-app")).toHaveCount(0);

  await ctx.close();

  // The same decision can change while a tokenless client is already open: a
  // live config apply may begin requiring tokens. A subsequent snapshot 401
  // must return to a paste-token form, not preserve the
  // stale auth_required=false choice and offer an empty-credential retry loop.
  const transitionCtx = await browser.newContext();
  const live = await transitionCtx.newPage();
  let rejectSnapshot = false;
  await live.addInitScript(() => {
    const NativeWebSocket = window.WebSocket;
    window.WebSocket = new Proxy(NativeWebSocket, {
      construct(target, args) {
        const socket = Reflect.construct(target, args) as WebSocket;
        if (String(args[0]).includes("/v1/events")) {
          (window as unknown as { __afAuthTransitionSocket?: WebSocket }).__afAuthTransitionSocket = socket;
        }
        return socket;
      },
    });
  });
  await live.route("**/v1/Snapshot", (route) => {
    if (!rejectSnapshot) return route.continue();
    return route.fulfill({
      status: 401,
      contentType: "application/json",
      body: failureBody("token required after live config apply"),
    });
  });
  await openTokenless(live);
  rejectSnapshot = true;
  await live.evaluate(() => {
    const socket = (window as unknown as { __afAuthTransitionSocket?: WebSocket }).__afAuthTransitionSocket;
    if (!socket) throw new Error("events WebSocket was not captured");
    socket.close();
  });
  await expect(live.locator("#af-token")).toBeVisible();
  await expect(live.locator(".af-login-form button[type=submit]")).toContainText("Connect");
  await expect(live.locator(".af-app")).toHaveCount(0);
  await transitionCtx.close();
});

test("a failed login renders the daemon's real message, never [object Object]", async ({ browser }) => {
  // The regression this pins: the client typed the envelope's `error` as a string
  // while the daemon sends {message}, so `new ApiError(status, env.error)` stringified
  // an object and every failure read "Login failed: [object Object]" — telling the
  // operator nothing. Drive a real failed login and assert the daemon's own words
  // reach the screen.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/auth-info", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: authInfoBody(true) }),
  );
  // The login probe hits Snapshot; fail it with a structured, non-401 envelope so
  // describeError takes the branch that renders the message (401 has canned text).
  await p.route("**/v1/Snapshot", (route) =>
    route.fulfill({
      status: 400,
      contentType: "application/json",
      body: failureBody("token rejected by policy: expired credential"),
    }),
  );

  await p.goto("/");
  await p.locator("#af-token").fill("some-token");
  await p.locator(".af-login-form button[type=submit]").click();

  const err = p.locator(".af-error");
  await expect(err).toBeVisible();
  await expect(err).toContainText("token rejected by policy: expired credential");
  await expect(err).not.toContainText("[object Object]");
  await expect(err).not.toContainText("undefined");

  await ctx.close();
});

test("an unreachable daemon reports a real transport message, not [object Object]", async ({ browser }) => {
  // The other failure mode Sachin hit: connection refused rather than a bad token.
  // The thrown value is a TypeError, not an envelope — errorText must still yield a
  // readable string.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/auth-info", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: authInfoBody(true) }),
  );
  await p.route("**/v1/Snapshot", (route) => route.abort("connectionrefused"));

  await p.goto("/");
  await p.locator("#af-token").fill("some-token");
  await p.locator(".af-login-form button[type=submit]").click();

  const err = p.locator(".af-recovery");
  await expect(err).toBeVisible();
  await expect(err).toContainText("Couldn't reach the daemon");
  await expect(err).not.toContainText("[object Object]");
  await expect(err).not.toContainText("undefined");

  await ctx.close();
});

// --- token persistence (feat: log in once) ---------------------------------
//
// The property: after ONE successful token login, a returning visit — new tab,
// reload, browser restart — resumes the stored credential and lands in the authed
// shell with no prompt, until the daemon rejects it. Before this, the token lived in
// sessionStorage, so every new tab was a fresh paste of `af token show`.
//
// A browser CONTEXT is the unit of persistence here: pages in one context share the
// origin's localStorage exactly as tabs of one browser profile do, and a second
// context is a different profile. So "a new tab in the same context" is the honest
// proxy for a returning visit, and it is precisely what the old per-tab
// sessionStorage failed.
//
// The daemon under test requires no token (require_token=false), so any bearer is
// accepted — /v1/auth-info is intercepted to force the paste-token login into
// existence, and the rejection cases fake the 401 the same way.

/** The stored bearer token as the page sees it, or null when nothing is stored. */
function storedToken(p: Page): Promise<string | null> {
  return p.evaluate(() => localStorage.getItem("af.token"));
}

/** A context whose pages all believe the daemon requires a token. Context-level (not
 *  page-level) routing so a SECOND page in the context inherits it — that second page
 *  is the returning visit under test. */
async function tokenRequiredContext(browser: Browser): Promise<BrowserContext> {
  const ctx = await browser.newContext();
  await ctx.route("**/v1/auth-info", (route) =>
    route.fulfill({ status: 200, contentType: "application/json", body: authInfoBody(true) }),
  );
  return ctx;
}

/** Pastes a token into the login form and waits for the authed shell. */
async function loginWithToken(p: Page, token: string): Promise<void> {
  await p.goto("/");
  await expect(p.locator("#af-token")).toBeVisible();
  await p.locator("#af-token").fill(token);
  await p.locator(".af-login-form button[type=submit]").click();
  await expect(p.locator(".af-app")).toBeVisible();
}

test("token persistence: a NEW TAB after a login resumes the token and never prompts", async ({ browser }) => {
  const ctx = await tokenRequiredContext(browser);
  const first = await ctx.newPage();
  await loginWithToken(first, "persisted-token");
  expect(await storedToken(first)).toBe("persisted-token");

  // The returning visit: a fresh tab on the same profile, no interaction at all. It
  // must land in the authed shell — the paste field never renders. (On the old
  // sessionStorage build this tab started empty and showed the login form.)
  const second = await ctx.newPage();
  await second.goto("/");
  await expect(second.locator(".af-app")).toBeVisible();
  await expect(second.locator("#af-token")).toHaveCount(0);
  // And it is really authorized, not just past the gate: the events WS connected on
  // the resumed credential.
  await expect(second.locator(".af-app")).toHaveAttribute("data-live", "open");

  // A reload of the ORIGINAL tab resumes it too (the browser-restart case, minus the
  // restart), and the login form still never appears.
  await first.reload();
  await expect(first.locator(".af-app")).toBeVisible();
  await expect(first.locator("#af-token")).toHaveCount(0);

  await ctx.close();
});

test("token persistence: the login screen says the token will be saved", async ({ browser }) => {
  // Persisting a full-access credential silently is the thing not to do: the screen
  // that takes the token says it keeps it, and names the way back out. Kept as its
  // own test so a copy change never masquerades as a persistence failure.
  const ctx = await tokenRequiredContext(browser);
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator(".af-login-note")).toContainText("Saved here until you log out");
  await ctx.close();
});

test("token persistence: Disconnect forgets the token, so the next visit prompts", async ({ browser }) => {
  const ctx = await tokenRequiredContext(browser);
  const p = await ctx.newPage();
  await loginWithToken(p, "forget-me");

  // The logout affordance: on a shared machine or after a rotation, this is the way
  // back to the prompt. It must clear the STORE, not just the in-memory credential.
  await p.locator('.af-viewtab[data-view="config"]').click();
  await p.locator(".af-config-disconnect").click();
  await expect(p.locator("#af-token")).toBeVisible();
  expect(await storedToken(p)).toBeNull();

  // A new tab confirms it: nothing was left behind to resume.
  const after = await ctx.newPage();
  await after.goto("/");
  await expect(after.locator("#af-token")).toBeVisible();
  await expect(after.locator(".af-app")).toHaveCount(0);

  await ctx.close();
});

test("token persistence: a REJECTED stored token clears itself and prompts once — no loop", async ({ browser }) => {
  const ctx = await tokenRequiredContext(browser);
  // The rotation case: the stored token is no longer valid, so the daemon 401s the
  // login probe. Without the clear, every load would retry the dead credential.
  await ctx.route("**/v1/Snapshot", (route) =>
    route.fulfill({ status: 401, contentType: "application/json", body: failureBody("unauthorized") }),
  );
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator("#af-token")).toBeVisible();
  // Seed a stale token the way a previous successful login would have, then return.
  await p.evaluate(() => localStorage.setItem("af.token", "rotated-away"));

  await p.reload();
  // Exactly one outcome: the paste form, with the rejection explained.
  await expect(p.locator("#af-token")).toBeVisible();
  await expect(p.locator(".af-error")).toContainText("That token was rejected");
  await expect(p.locator(".af-app")).toHaveCount(0);
  // Cleared, so the next load prompts straight away rather than re-probing a token
  // that is known bad.
  expect(await storedToken(p)).toBeNull();

  // And it stays put: a further reload shows the same clean prompt, no error carried
  // over from a retry the app should not be making.
  await p.reload();
  await expect(p.locator("#af-token")).toBeVisible();
  await expect(p.locator(".af-error")).toHaveCount(0);

  await ctx.close();
});

test("token persistence: an unreachable daemon KEEPS the stored token", async ({ browser }) => {
  // The distinction that makes persistence usable: a transport failure says nothing
  // about the credential. Clearing on it would mean every daemon restart (or asleep
  // laptop) deleted a good token and demanded a fresh paste — the exact behavior this
  // feature exists to remove.
  const ctx = await tokenRequiredContext(browser);
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator("#af-token")).toBeVisible();
  await p.evaluate(() => localStorage.setItem("af.token", "still-good"));

  await ctx.route("**/v1/Snapshot", (route) => route.abort("connectionrefused"));
  await p.reload();
  await expect(p.locator(".af-recovery")).toContainText("Couldn't reach the daemon");
  expect(await storedToken(p)).toBe("still-good");

  // Daemon back: the very next load resumes silently, with no paste in between.
  await ctx.unroute("**/v1/Snapshot");
  await p.reload();
  await expect(p.locator(".af-app")).toBeVisible();
  await expect(p.locator("#af-token")).toHaveCount(0);

  await ctx.close();
});

test("token persistence: the tokenless path stores no credential (#1696)", async () => {
  // The shared page is the tokenless loopback client: it connects with the empty-token
  // sentinel, which must never be written out as a stored credential — a stored ""
  // would read back as "this client needs none" and could skip a login that IS
  // required. Nothing on disk; the /v1/auth-info probe decides afresh on every load.
  expect(await storedToken(page)).toBeNull();
});

test("sidebar lists the seeded sessions from the Snapshot/events plane", REAL_FIXTURE, async () => {
  // Both seeded rows are present — proof the rail is driven by the daemon
  // projection, not a static list. The rail is SCOPED to the default project (the
  // first repo, redesign PR2), so A and B (that repo) show while SESSION_C (the
  // second repo) is hidden until its project is selected.
  await expect(row(page, SESSION_A)).toBeVisible();
  await expect(row(page, SESSION_B)).toBeVisible();
  // The other project's session is NOT in the scoped rail.
  await expect(row(page, SESSION_C)).toHaveCount(0);
  // The top-right switcher shows the current (default) project.
  await expect(page.locator(".af-project-switch-name")).toContainText("mock-repo");
  await expect(page.locator(".af-rail-count")).toHaveText(/[2-9]|\d{2,}/);
  // The events WebSocket connected: the client publishes an open stream, proving the
  // push plane the rail resyncs from is up.
  await expect(page.locator(".af-app")).toHaveAttribute("data-live", "open");
});

test("status semantics (#1766, #3220): action groups are legible and only the working glyph spins", REAL_FIXTURE, async ({
  browser,
}) => {
  // The daemon can't be coerced to Running/Lost/Dead/Limit on demand, so pin the
  // states by rewriting the Snapshot. Every asserted row is SYNTHETIC, and that is
  // the whole point rather than a convenience (#1898).
  //
  // A REAL row cannot be pinned. The Snapshot fixes its liveness exactly once, at
  // load; the events plane then keeps pushing `session.updated` deltas for it, and
  // applyEvent upserts them in place with NO resync (web/src/sessions.ts) — so the
  // daemon's truth lands straight on top of the fixture. The seeded fake agent
  // prints its marker and then `exec cat`s, so the daemon's pane-churn liveness
  // flips LiveRunning→LiveReady a beat after seeding. Whenever that beat fell inside
  // this test, probe-a's pinned "working" row acquired a real green dot and the
  // "working shows none" assertion failed — a flake that, under the old global
  // serial mode, took the whole suite behind it down with it.
  //
  // A synthetic id the daemon has never heard of receives no deltas, so the pinned
  // state is the only state there will ever be. That makes this deterministic by
  // construction rather than by out-waiting a race. It costs nothing in coverage:
  // the dot is a pure function of liveness, and these rows drive that render path
  // through exactly the same code.
  //
  // Its own context, too: routing Snapshot on the shared page meant a reload in,
  // a reload out, and a window where a leaked route could color another test.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/Snapshot", async (route) => {
    const resp = await route.fetch();
    const body = await resp.json();
    const snap = body?.data as { instances?: Array<Record<string, unknown> & { title: string }> };
    const list = snap?.instances ?? [];
    // Clone a REAL record (same worktree/repo_path, so the synthetic rows land in
    // this project's scoped rail) and vary only what the dot reads. Each gets a
    // distinct branch so its rendered branch line never contains another row's name
    // (the row() locator matches row text by substring).
    const proto = { ...(list.find((s) => s.title === SESSION_A) ?? {}) };
    const synth = (title: string, liveness: number, idleReason = "") => ({
      ...proto,
      id: `synth-${title}`,
      title,
      branch: `synth-${title}`,
      liveness,
      in_flight_op: 0,
      idle_reason: idleReason,
    });
    list.push(
      synth("probe-working", 1), // Running → working → no dot
      synth("probe-needs-you", 2, "settled-after-pane-change"),
      { ...synth("probe-no-branch", 2, "settled-after-pane-change"), branch: "" },
      synth("probe-broken-prompt", 2, "prompt-not-delivered"),
      synth("probe-lost", 3, "process-exited"),
      synth("probe-dead", 4, "process-exited"),
      synth("probe-limit", 6, "usage-limit"),
      {
        ...synth("probe-handoff-retry", 1),
        pending_account_swap: {
          manual: true,
          replacement_panes_started: true,
          mission_delivery_status: "could-not-confirm",
        },
      },
    );
    if (snap) {
      snap.instances = list;
    }
    await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
  });
  await p.goto("/");
  await expect(p.locator(".af-app")).toBeVisible();

  // The rail carries state by glyph only: no state words in any row.
  await expect(row(p, "probe-working")).toBeVisible({ timeout: 15_000 });
  await expect(p.locator(".af-rail-list .af-operator-state")).toHaveCount(0);
  const workingDot = row(p, "probe-working").locator(".af-dot");
  await expect(workingDot).toHaveClass(/af-dot-working/);
  await expect(workingDot.locator('.af-icon[data-icon="loader-circle"]')).toHaveCount(1);
  expect(
    await workingDot.locator(".af-icon").evaluate((el) => getComputedStyle(el).animationName),
    "the working glyph spins",
  ).toBe("af-working-spin");
  await expect(row(p, "probe-working")).toHaveClass(/af-row-operator-working/);
  // An idle Ready row is blank, but keeps its fixed status cell so titles align.
  await expect(row(p, "probe-needs-you").locator(".af-dot")).toHaveCount(0);
  await expect(row(p, "probe-needs-you").locator(".af-row-status")).toHaveCount(1);
  await expect(row(p, "probe-needs-you")).toHaveClass(/af-row-operator-needs-you/);
  await expect(row(p, "probe-needs-you").locator(".af-idle-reason")).toHaveCount(0);
  await expect(row(p, "probe-needs-you").locator(".af-row-branch")).toHaveText("synth-probe-needs-you");
  await expect(row(p, "probe-no-branch").locator(".af-row-branch")).toHaveText("");
  await expect(row(p, "probe-no-branch").locator(".af-row-branch-name")).toHaveCount(0);
  await row(p, "probe-needs-you").click();
  await expect(row(p, "probe-needs-you").locator(".af-idle-reason")).toContainText("pane changed");
  // Positive non-delivery is Broken even though the underlying process is Ready,
  // so the row draws the dead glyph instead of staying blank.
  const promptBroken = row(p, "probe-broken-prompt");
  await expect(promptBroken).toHaveClass(/af-row-operator-broken/);
  await expect(promptBroken.locator(".af-dot")).toHaveClass(/af-dot-dead/);
  await expect(promptBroken.locator(".af-idle-reason")).toHaveCount(0);
  await promptBroken.click();
  await expect(promptBroken.locator(".af-idle-reason")).toContainText("prompt not delivered");
  await expect(row(p, "probe-needs-you").locator(".af-idle-reason")).toHaveCount(0);
  // Error/terminal states keep distinct STATIC shapes.
  for (const title of ["probe-lost", "probe-dead", "probe-limit", "probe-broken-prompt"]) {
    expect(
      await row(p, title).locator(".af-dot .af-icon").evaluate((el) => getComputedStyle(el).animationName),
      `${title} glyph is static`,
    ).toBe("none");
  }
  await expect(row(p, "probe-lost").locator('.af-icon[data-icon="circle-dashed"]')).toHaveCount(1);
  await expect(row(p, "probe-lost").locator(".af-dot")).toHaveClass(/af-dot-lost/);
  await expect(row(p, "probe-lost")).toHaveClass(/af-row-operator-broken/);
  await expect(row(p, "probe-dead").locator('.af-icon[data-icon="circle"]')).toHaveCount(1);
  await expect(row(p, "probe-limit").locator('.af-icon[data-icon="diamond"]')).toHaveCount(1);
  await expect(row(p, "probe-limit")).toHaveClass(/af-row-operator-waiting-limit/);
  await expect(p.locator(".af-dot-spin")).toHaveCount(0);

  // Retry limit remains the conditional pane-header escape from a usage-limit wall
  // (#1934): selecting the synthetic limit row reveals it, while selecting an
  // ordinary waiting row withdraws it. The rail move must not displace this path.
  await row(p, "probe-limit").click();
  const retry = p.locator(".af-term-head").getByRole("button", { name: "Retry limit", exact: true });
  await expect(retry).toBeVisible();
  await row(p, "probe-handoff-retry").click();
  const handoffRetry = p.locator(".af-term-head").getByRole("button", { name: "Retry handoff", exact: true });
  await expect(handoffRetry).toBeVisible();
  await expect(handoffRetry).toHaveAttribute("title", "Retry the handoff after inspecting the pane");
  await row(p, "probe-limit").click();
  await expect(retry).toBeVisible();
  const selectedActions = row(p, "probe-limit").locator(".af-row-actions");
  const waitingActions = row(p, "probe-needs-you").locator(".af-row-actions");
  await expect(selectedActions).toHaveCSS("opacity", "1");
  await expect(waitingActions).toHaveCount(1);
  await expect(waitingActions).toHaveCSS("opacity", "0");

  // #2223: selection, pointer hover, and keyboard focus all reveal the same quiet
  // controls. Every row reserves the slot, so hovering an unselected row cannot move
  // its text under the pointer.
  await row(p, "probe-limit").hover();
  await expect(selectedActions).toHaveCSS("opacity", "1");
  await p.mouse.move(0, 0);
  const geometry = () =>
    row(p, "probe-needs-you").evaluate((el) => {
      const main = el.querySelector(".af-row-main")!.getBoundingClientRect();
      const actions = el.querySelector(".af-row-actions")!.getBoundingClientRect();
      return { mainLeft: main.left, mainWidth: main.width, actionsLeft: actions.left, actionsWidth: actions.width };
    });
  const beforeHover = await geometry();
  await row(p, "probe-needs-you").hover();
  await expect(waitingActions).toHaveCSS("opacity", "1");
  expect(await geometry(), "hover reveal keeps the reserved row geometry").toEqual(beforeHover);
  await p.mouse.move(0, 0);
  await expect(waitingActions).toHaveCSS("opacity", "0");

  // #6409: the rail's quiet controls reveal on keyboard focus too, but the Tab
  // order is bounded — only the SELECTED row and its actions button are stops.
  // An unselected row's button leaves the order entirely.
  const keyboardTarget = row(p, "probe-needs-you").getByRole("button", { name: "Actions for probe-needs-you", exact: true });
  await expect(keyboardTarget).toHaveJSProperty("tabIndex", -1);
  const selectedRow = row(p, "probe-limit");
  await selectedRow.focus();
  await expect(selectedRow).toBeFocused();
  await expect(selectedActions).toHaveCSS("opacity", "1");
  const selectedTrigger = selectedRow.getByRole("button", { name: "Actions for probe-limit", exact: true });
  await p.keyboard.press("Tab");
  await expect(selectedTrigger).toBeFocused();
  await expect(selectedActions).toHaveCSS("opacity", "1");
  await selectedTrigger.evaluate((el) => el.blur());
  await row(p, "probe-needs-you").click();
  await expect(retry).toBeHidden();

  await stopPolledRoutes(ctx);
  await ctx.close();
});


test("#2234: creating and id-less rows expose no lifecycle actions; the shared projection chooses the verb", REAL_FIXTURE, async ({
  browser,
}) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/Snapshot", async (route) => {
    const resp = await route.fetch();
    const body = await resp.json();
    const snap = body?.data as { instances?: Array<Record<string, unknown> & { title: string }> };
    const list = snap?.instances ?? [];
    const proto = { ...(list.find((s) => s.title === SESSION_A) ?? {}) };
    const synth = (title: string, extra: Record<string, unknown>) => ({
      ...proto,
      id: `synth-${title}`,
      title,
      branch: `synth-${title}`,
      liveness: 2,
      in_flight_op: 0,
      lifecycle_action: "archive",
      can_kill: true,
      ...extra,
    });
    list.push(
      synth("probe-actionable", {}),
      synth("probe-restorable", { liveness: 3, lifecycle_action: "restore" }),
      synth("probe-startup-unknown", { startup_state_unknown: true, lifecycle_action: undefined }),
      synth("probe-creating", { in_flight_op: 1, lifecycle_action: undefined, can_kill: undefined }),
      synth("probe-idless", { id: undefined, lifecycle_action: undefined, can_kill: undefined }),
    );
    if (snap) {
      snap.instances = list;
    }
    await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
  });
  await p.goto("/");
  await expect(row(p, "probe-actionable")).toBeVisible({ timeout: 15_000 });

  // These are visible status rows, but the Go projection withheld a lifecycle
  // action. The web must not manufacture controls from their pixels/state.
  for (const title of ["probe-creating", "probe-idless"]) {
    const inert = row(p, title);
    await expect(inert).toBeVisible();
    await expect(inert).toHaveAttribute("aria-disabled", "true");
    await inert.hover();
    await expect(inert.locator(".af-row-actions")).toHaveCount(0);
    await expect(inert.getByRole("button")).toHaveCount(0);
  }

  // Runtime uncertainty is not a reversible lifecycle action and cannot attach,
  // but its stable retained record remains explicitly removable.
  const uncertain = row(p, "probe-startup-unknown");
  await expect(uncertain).toBeVisible();
  await uncertain.hover();
  await expect(railAction(p, "probe-startup-unknown", "Delete session")).toHaveCount(1);
  await expect(railAction(p, "probe-startup-unknown", "Archive session")).toHaveCount(0);
  await expect(railAction(p, "probe-startup-unknown", "Restore session")).toHaveCount(0);

  // Keyboard navigation must apply the same runtime-entry fence as row clicks.
  // Walk the entire visible rail in both directions: a kill-only retained row may
  // own its explicit Delete session button, but j/k must never make it the terminal target.
  // The walk WAITS for each press to land instead of sampling for it (#2893). The old
  // shape read aria-selected with a non-waiting getAttribute straight after the press
  // and OR-ed it into a `toBe(false)` assertion, so every read that arrived before the
  // re-render pushed the test towards passing — a loaded box passed it whether or not
  // this fence existed, and nothing asserted the keys had moved anything at all.
  const railRows = p.locator(".af-rail-list .af-row");
  await expect(railRows.first()).toBeVisible();
  const rowsAtStart = await railRows.count();
  const maxSteps = rowsAtStart + 2;

  const top = await parkRailSelection(p, "k", maxSteps);
  const down = [top, ...(await walkRailSelection(p, "j", top, maxSteps))];
  const bottom = down[down.length - 1]!;
  const up = [bottom, ...(await walkRailSelection(p, "k", bottom, maxSteps))];
  const positions = (stops: RailStop[]) => [...new Set(stops.map((r) => r.index))].sort();

  // Anti-vacuity, and the reason a truncated walk cannot pass quietly. Two invariants
  // that hold regardless of WHICH rows this fixture makes enterable, so they stay true
  // as it grows: the walk moved, and walking back covers the same rows. A run whose
  // reads all arrived early would visit fewer and fail here, where the old shape
  // asserted less and reported success. Symmetry is safe in THIS test because its
  // snapshot is intercepted and static; the shared-page filter test uses the weaker
  // form, since its live events plane may legitimately change the roster mid-walk.
  expect(positions(down).length, "j must walk more than one row, or the walk proves nothing").toBeGreaterThan(1);
  expect(positions(up), "k must walk back over exactly the rows j walked").toEqual(positions(down));
  expect(
    [...down, ...up].map((r) => r.title),
    "j/k must never make the runtime-uncertain row the terminal target",
  ).not.toContainEqual(expect.stringContaining("probe-startup-unknown"));
  await expect(uncertain).not.toHaveAttribute("aria-selected", "true");

  // The same server-owned value selects Archive vs Restore, and every accessible
  // name carries its target now that unselected rows can own controls.
  await expect(railAction(p, "probe-actionable", "Archive session")).toHaveCount(1);
  await expect(railAction(p, "probe-actionable", "Delete session")).toHaveCount(1);
  await expect(railAction(p, "probe-restorable", "Restore session")).toHaveCount(1);
  await expect(railAction(p, "probe-restorable", "Archive session")).toHaveCount(0);

  await stopPolledRoutes(ctx);
  await ctx.close();
});

// #2458: the two "live" indicators are gone from the rendered UI — the pip and
// "Live"/"Connecting…" label beside the project selector, and the "Live · master"
// meta beside the attached session's title.
//
// Asserted on the REAL shell, attached, because that is the only state in which
// both used to render: a removal test run on an empty pane would pass against the
// unfixed code. The paired data-attribute assertions are the other half — they
// prove the machinery still reports open, so this is a removal of the indicators
// and not of the thing they indicated.
test("#2458: no live indicator by the project selector, no live/branch meta by the title", REAL_FIXTURE, async () => {
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  await expect(page.locator(".af-app")).toHaveAttribute("data-live", "open");

  await expect(page.locator(".af-live"), "the appbar live indicator must be gone").toHaveCount(0);
  await expect(page.locator(".af-live-pip")).toHaveCount(0);
  await expect(page.locator(".af-live-label")).toHaveCount(0);
  await expect(page.locator(".af-term-meta"), "the pane-header live/branch meta must be gone").toHaveCount(0);

  // Text, not just class names: a rebuilt indicator under a different class would
  // slip past the selectors above while looking identical to the user. The appbar
  // and pane header are checked rather than the whole page, since "Live" can
  // legitimately appear in session content or the terminal's own output.
  await expect(page.locator(".af-appbar")).not.toContainText("Live");
  await expect(page.locator(".af-appbar")).not.toContainText("Connecting…");
  await expect(page.locator(".af-term-head")).not.toContainText("Live");

  // The branch went with it: "Live · master" was one unit, and the head now carries
  // the session title and its separator before the tab labels.
  const head = await page.locator(".af-term-head-main").textContent();
  expect(head?.trim()).toBe(`${SESSION_A} ·`);
});

// The phone path is checked separately because the indicator was not merely
// narrower there — below the breakpoint it moved INTO the More popover and carried
// its own sizing rule, so a desktop-only check would miss a copy still rendering
// behind a disclosure the user has to open to see.
test("#2458 mobile (375px): the phone appbar carries no live indicator", REAL_FIXTURE, async ({ browser }) => {
  const ctx = await browser.newContext({ viewport: { width: 375, height: 667 } });
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await expect(p.locator(".af-app")).toHaveAttribute("data-live", "open");

    // With no session open the More menu has nothing to hold, so it is not
    // offered: Notifications moved to the Configuration view (#8901).
    await expect(p.locator(".af-appbar-more")).toBeHidden();
    await expect(p.locator(".af-appbar .af-live")).toHaveCount(0);
    await expect(p.locator(".af-appbar")).not.toContainText("Live");
    await expect(p.locator(".af-appbar")).not.toContainText("Connecting…");
  } finally {
    await ctx.close();
  }
});

test("click-to-attach opens the xterm terminal and shows live output", REAL_FIXTURE, async () => {
  await row(page, SESSION_A).click();

  // The main pane switched to the terminal view and mounted a real xterm instance.
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(page.locator(".af-term-host .xterm")).toBeVisible();

  // Live output: the seeded fake agent printed its ready marker over the WS PTY
  // stream, and xterm rendered it into the pane. This is the flagship assertion —
  // a real binary PTY frame decoded by the TS codec and painted in the browser.
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  // The terminal's own connection resolved to the live stream, and the keyboard
  // followed the attach into terminal mode (#1693/#1694).
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  await expect(page.locator(".af-app.af-kb-terminal")).toBeVisible();

  // Every actionable instance reserves the quiet action slot, but only the selected
  // row shows it at rest. Delete session remains muted; af-danger is reserved for confirmation.
  // Every row reserves the slot — asserted WITHOUT sampling a count (#2893). The old
  // shape passed `await rows.count()` as the EXPECTED value: one non-waiting sample,
  // frozen, while Playwright retried the left side against it. Any roster change in
  // that window — including the transient Lost -> Ready churn of #2813 — made it
  // unsatisfiable. Counting the rows that LACK a slot needs no such sample.
  await expect(
    page.locator(".af-rail-list .af-row:not(:has(.af-row-actions))"),
    "every rail row must reserve the quiet action slot",
  ).toHaveCount(0);
  await expect(row(page, SESSION_A).locator(".af-row-actions")).toHaveCSS("opacity", "1");
  await page.mouse.move(0, 0);
  await expect(row(page, SESSION_B).locator(".af-row-actions")).toHaveCSS("opacity", "0");
  await row(page, SESSION_A).hover();
  await expect(row(page, SESSION_A).locator(".af-row-actions")).toHaveCSS("opacity", "1");
  await expect(railAction(page, SESSION_A, "Archive session")).toHaveCount(1);
  await expect(railAction(page, SESSION_A, "Delete session")).toHaveCount(1);
  await expect(railAction(page, SESSION_A, "Delete session")).not.toHaveClass(/af-danger/);
  await expect(page.locator(".af-term-head button", { hasText: "Prompt" })).toHaveCount(0);
  await expect(page.locator(".af-term-head button", { hasText: "Archive" })).toHaveCount(0);
  await expect(page.locator(".af-term-head button", { hasText: "Delete session" })).toHaveCount(0);
});

test("#2681/#2787: application mouse mode selects on a plain drag and keeps a modifier escape", REAL_FIXTURE, async ({
  browser,
}) => {
  const ctx = await browser.newContext({ permissions: ["clipboard-read", "clipboard-write"] });
  const p = await ctx.newPage();
  const inputPayloads: number[][] = [];

  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    // Keep the suite's long-lived default page on A untouched. This test mutates
    // B's tab roster in its isolated context and removes that tab in finally.
    await row(p, SESSION_B).click();
    await resetToAgentTab(p);
    await createTerminalTab(p);

    const host = await typeableShellTab(p);
    const xterm = host.locator(".xterm");
    const viewport = host.locator(".xterm-viewport");
    await p.keyboard.type("for i in $(seq 1 80); do printf 'mouse-mode-%s\\n' \"$i\"; done");
    await p.keyboard.press("Enter");
    await expect(host).toContainText("mouse-mode-80", { timeout: 15_000 });

    // Outside application mouse mode, leave modifier-wheel semantics entirely to
    // xterm. On Linux xterm intentionally treats Shift+wheel as a no-op; the af
    // escape must not introduce a new scroll path in an ordinary shell.
    await p.keyboard.down("Shift");
    await p.mouse.wheel(0, -900);
    await p.keyboard.up("Shift");
    // "Still pinned to the bottom", not "scrollTop is the same number". The wheel can
    // only be shown to have scrolled us by our LEAVING the bottom; a raw scrollTop
    // equality also fails when the shell merely printed another line, which is a fact
    // about output timing and not about who owns the wheel (#2816).
    expect(
      await distanceFromBottom(viewport),
      "normal-mode modifier wheel stays xterm-owned: the viewport must not leave the bottom",
    ).toBeLessThanOrEqual(1);

    // DECSET 9/X10 captures button-down only, not wheel. Its plain wheel must
    // remain browser-owned, and its modifier wheel must retain xterm semantics.
    await p.keyboard.type("printf '\\033[?9h'");
    await p.keyboard.press("Enter");
    await expect(xterm).toHaveClass(/enable-mouse-events/);
    inputPayloads.length = 0;
    const x10Bottom = await viewport.evaluate((el) => el.scrollTop);
    await p.mouse.wheel(0, -900);
    await expect.poll(() => viewport.evaluate((el) => el.scrollTop), { message: "X10 plain wheel stays browser-owned" }).toBeLessThan(x10Bottom);
    expect(inputPayloads, "X10 does not report wheel bytes").toHaveLength(0);
    const x10Scrolled = await viewport.evaluate((el) => el.scrollTop);
    await p.keyboard.down("Shift");
    await p.mouse.wheel(0, -900);
    await p.keyboard.up("Shift");
    // Exact equality is KEPT here, unlike the two bottom-pinned assertions in this
    // test, because the race that forced those does not exist at this point and a
    // one-sided bound would stop covering a real bug. Nothing writes to the PTY in
    // this window — the X10 plain wheel above sends zero bytes, as the assertion two
    // lines up requires, and nothing is typed — so the buffer cannot grow underneath
    // it. xterm holds ydisp steady while scrolled up short of scrollback eviction
    // (80 lines against a 1000-line default), so scrollTop is stable.
    //
    // Relaxing this to "did not scroll further up" would have let an INVERTED delta
    // through: a handler that acted on the wheel with the wrong sign scrolls DOWN,
    // and a one-sided bound calls that a pass.
    expect(
      await viewport.evaluate((el) => el.scrollTop),
      "X10 modifier wheel keeps xterm behavior: the viewport must not move at all",
    ).toBe(x10Scrolled);
    const mouseHint = host.locator(".af-mouse-capture-hint");
    await expect(mouseHint, "X10 wheel never advertises an unnecessary escape").not.toHaveClass(/af-visible/);
    await p.keyboard.type("printf '\\033[?9l'");
    await p.keyboard.press("Enter");

    // A full-screen TUI enables DEC mouse tracking. Drive the real terminal mode,
    // rather than mocking pointer handlers, so xterm itself decides who owns each
    // event. This is the state-dependent boundary behind both reported symptoms.
    await p.keyboard.type("printf '\\033[?1000h\\033[?1006h'");
    await p.keyboard.press("Enter");
    await expect(xterm).toHaveClass(/enable-mouse-events/);

    // Start from the bottom, then assert we are STILL at the bottom after the wheel.
    //
    // The settle-poll below is kept, because starting pinned is a real precondition —
    // but settling before the wheel cannot make an exact scrollTop comparison after it
    // safe, and that is why this assertion still flaked (#2813/#2816). In DEC 1000/1006
    // the wheel bytes are delivered to the PTY — the assertion two lines down REQUIRES
    // that — and the fixture's "application" is a bare shell, whose readline ECHOES
    // them. Once that echo wraps a line the terminal grows and a pinned viewport's
    // scrollTop moves down by exactly one row: the observed 816 -> 833. That is output
    // arriving, not the wheel scrolling, and a wheel-up could not have produced it
    // anyway — it moves scrollTop the other way.
    //
    // "Did the wheel take us off the bottom" is the property the test names, and it is
    // invariant under the buffer growing, so it survives the echo it provokes.
    let previousTop = Number.NaN;
    await expect
      .poll(
        async () => {
          const { top, distance } = await viewport.evaluate((el) => ({
            top: el.scrollTop,
            distance: el.scrollHeight - el.clientHeight - el.scrollTop,
          }));
          const stable = top === previousTop;
          previousTop = top;
          return { stable, pinned: distance <= 1 };
        },
        { message: "output must settle while the terminal is pinned to the bottom", timeout: 10_000 },
      )
      .toEqual({ stable: true, pinned: true });
    inputPayloads.length = 0;
    await host.hover();
    await p.mouse.wheel(0, -900);
    await expect.poll(() => inputPayloads.length, { message: "application mouse mode must receive the plain wheel" }).toBeGreaterThan(0);
    expect(
      await distanceFromBottom(viewport),
      "plain wheel is application-owned by design: the viewport must not leave the bottom",
    ).toBeLessThanOrEqual(1);

    const newestRow = host.locator(".xterm-rows > div", { hasText: "mouse-mode-80" }).last();
    await expect(newestRow).toBeVisible();
    const rowBox = await newestRow.boundingBox();
    expect(rowBox, "the visible output row must have selectable geometry").toBeTruthy();
    const { x, y, width, height } = rowBox as { x: number; y: number; width: number; height: number };
    const drag = async (): Promise<void> => {
      await p.mouse.move(x + 4, y + height / 2);
      await p.mouse.down();
      await p.mouse.move(x + Math.min(width - 4, 150), y + height / 2, { steps: 8 });
      await p.mouse.up();
    };
    // #2787: a PLAIN drag selects, even while the application owns the mouse. This is
    // the whole of Sachin's second complaint — nothing can be copied out of an agent
    // pane if making a selection needs a modifier nobody discovers. No unit test can
    // see this: xterm itself decides, off the raw MouseEvent.
    inputPayloads.length = 0;
    await drag();
    const selection = host.locator(".xterm-selection > div");
    await expect(selection, "a plain drag must select text even while the app owns the mouse").not.toHaveCount(0);
    expect(inputPayloads, "a selecting drag must not ALSO report the button to the application").toHaveLength(0);

    // The hint explains what the plain gesture no longer does — the application did
    // not get that click — and names the modifier that still gives it one.
    await expect.soft(mouseHint).toHaveClass(/af-visible/, { timeout: 2_000 });
    await expect.soft(mouseHint).toHaveAttribute("aria-hidden", "false");
    await expect.soft(mouseHint).toContainText("Drag selects · Hold Shift for app clicks");

    const beforeCopyInputs = inputPayloads.length;
    await p.keyboard.press("Control+c");
    await expect(selection, "copy clears the selection so the next Ctrl+C can interrupt").toHaveCount(0);
    expect(inputPayloads, "copy must not send an interrupt or mouse bytes to the PTY").toHaveLength(beforeCopyInputs);
    await expect
      .poll(() => p.evaluate(() => navigator.clipboard.readText()), { message: "the plain-drag selection must reach the clipboard" })
      .toContain("mode-80");

    // The inverse half — the capability #2681 protects. Mouse-aware TUIs keep their
    // pointer: the modifier hands the drag to the application instead of selecting.
    inputPayloads.length = 0;
    await p.keyboard.down("Shift");
    await drag();
    await p.keyboard.up("Shift");
    // Both halves of the button — press AND release — so no straggling report can
    // land in the log after the history-wheel check below zeroes it.
    await expect
      .poll(() => inputPayloads.length, { message: "Shift+drag must report the button to the mouse-aware application" })
      .toBeGreaterThan(1);
    await expect(selection, "the modifier hands the drag to the app, so it makes no selection").toHaveCount(0);

    // …and it arrives as a PLAIN button. The modifier is af's escape hatch, not
    // something the user aimed at the application, so it must not reach the app as a
    // Shift/Alt chord. xterm forwards the rest of a drag from DOCUMENT-level
    // listeners that encode each event's own modifiers, so press and release can
    // easily disagree — an incoherent sequence for any TUI with modified-click
    // bindings. SGR (1006) puts the modifiers in the button field: +4 shift, +8 meta,
    // +16 ctrl.
    const buttons = [...inputPayloads.map((bytes) => String.fromCharCode(...bytes)).join("").matchAll(/\x1b\[<(\d+);/g)].map(
      (m) => Number(m[1]),
    );
    expect(buttons.length, "the app must receive both the press and the release").toBeGreaterThan(1);
    expect(
      buttons.filter((b) => b & 4),
      "af's escape modifier must never leak into the app's mouse reports as Shift",
    ).toEqual([]);

    const beforeHistoryScroll = await viewport.evaluate((el) => el.scrollTop);
    inputPayloads.length = 0;
    await p.keyboard.down("Shift");
    await p.mouse.wheel(0, -900);
    await p.keyboard.up("Shift");
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), {
        message: "Shift+wheel must scroll terminal history while application mouse mode is active",
      })
      .toBeLessThan(beforeHistoryScroll);
    expect(inputPayloads, "the history override must not leak a wheel report to the application").toHaveLength(0);

    // Chromium can omit modifier flags on a momentum wheel while xterm still has
    // the matching keydown. The fallback must both scroll and suppress the hint.
    await expect(mouseHint).not.toHaveClass(/af-visible/, { timeout: 5_000 });
    const beforeLatchedScroll = await viewport.evaluate((el) => el.scrollTop);
    await p.locator(".xterm-helper-textarea").dispatchEvent("keydown", { key: "Shift", shiftKey: true });
    await p.mouse.wheel(0, 120);
    await expect.poll(() => viewport.evaluate((el) => el.scrollTop), { message: "latched modifier scrolls history" }).toBeGreaterThan(beforeLatchedScroll);
    await expect(mouseHint, "a successful latched override must not advertise its own modifier").not.toHaveClass(/af-visible/);
    await p.locator(".xterm-helper-textarea").dispatchEvent("keyup", { key: "Shift" });

    // A key released while the page is unfocused never produces keyup here. Window
    // blur must clear the fallback latch or the next plain wheel would be stolen
    // from the mouse-aware application indefinitely.
    await p.locator(".xterm-helper-textarea").dispatchEvent("keydown", { key: "Shift", shiftKey: true });
    await p.evaluate(() => window.dispatchEvent(new Event("blur")));
    inputPayloads.length = 0;
    await p.mouse.wheel(0, -120);
    await expect.poll(() => inputPayloads.length, { message: "plain wheel after window blur returns to the application" }).toBeGreaterThan(0);

    // The scrollbar is browser-owned even while the application owns the screen.
    // Once the prior hint expires, using that working control must not re-show it.
    await expect(mouseHint).not.toHaveClass(/af-visible/, { timeout: 5_000 });
    await viewport.dispatchEvent("pointerdown", { bubbles: true });
    await expect(mouseHint, "a working scrollbar must not advertise an unnecessary modifier").not.toHaveClass(/af-visible/);
  } finally {
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
    // The real-browser suite intentionally shares one long-lived page between
    // serial tests. Restore its selection explicitly so this isolated B-tab
    // exercise cannot perturb the #1694 keyboard flow that follows.
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("#2811: typing the instant a tab opens loses nothing — type-ahead is held, not dropped", REAL_FIXTURE, async ({
  browser,
}) => {
  // Deliberately does NOT use typeableShellTab(): that helper exists to keep the
  // OTHER tests off this race, and using it here would test the helper instead of
  // the product. This types the way a user does — immediately, into a tab that has
  // only just appeared, with the socket very likely still CONNECTING.
  //
  // The old failure mode was not a lost keystroke but a MANGLED command: the
  // dropped prefix left the surviving tail to reach the shell on its own and run
  // as something else. So the assertion is that the whole line arrives intact.
  //
  // What this test does NOT do is guarantee it exercised the hold. It types into a
  // tab whose socket is very likely still connecting, which is the realistic path a
  // user takes — but on a fast local daemon the socket can win the race, and then
  // this passes through the ordinary already-open path and would pass with the hold
  // removed. The test below is the one that proves the hold; this one covers the
  // end-to-end shape it protects.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();

  try {
    await openTokenless(p);
    await row(p, SESSION_B).click();
    await resetToAgentTab(p);

    // Scoped to the PANE, not to `.af-term-host`. The host is one persistent element
    // shared by every tab, so an assertion made against it can be satisfied by the tab
    // being LEFT — which is how this test could report the marker present but no line
    // of output: the text had gone to the agent, where nothing executes it. The pane is
    // what carries the tab binding, so every assertion below is about the shell this
    // test created.
    // Still no wait for data-term-status, on purpose: it is set on `main`
    // (web/src/ui.ts) rather than per pane, so it can read "open" from the tab we just
    // left while THIS tab's socket is connecting — exactly how the #2796 run typed into
    // a connecting terminal and lost the front of its command. createTerminalTab waits
    // for the pane REBIND instead, which is deterministic and does not wait away the
    // window under test.
    const host = p.locator(".af-term-host .af-pane").first();
    await createTerminalTab(p);
    await host.click();
    const marker = "af-2811-typeahead-ok";
    await p.keyboard.type(`printf '%s\\n' ${marker}`);
    await p.keyboard.press("Enter");

    // The command must have RUN, which is stronger than the text merely appearing:
    // its output is a line that contains only the marker, and it can only exist if
    // every byte of the command line arrived, in order.
    await expect(host, "type-ahead typed before the socket opened must still reach the shell").toContainText(marker, {
      timeout: 20_000,
    });
    await expect
      .poll(
        async () =>
          (await host.locator(".xterm-rows > div").allInnerTexts()).filter((line) => line.trim() === marker).length,
        { message: "the command must have executed, not just echoed as a mangled line" },
      )
      .toBeGreaterThan(0);

    // …and the shell must be at a fresh prompt rather than parked on a continuation
    // prompt, which is where a truncated command line strands it.
    const screen = (await host.locator(".xterm-rows > div").allInnerTexts()).map((l) => l.trimEnd());
    const lastNonEmpty = [...screen].reverse().find((l) => l.trim() !== "") ?? "";
    expect(lastNonEmpty.trimStart().startsWith(">"), `shell left at a continuation prompt: ${JSON.stringify(screen.slice(-4))}`).toBe(
      false,
    );
  } finally {
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("#2811: type-ahead survives a socket that is not open — held, then delivered in order", REAL_FIXTURE, async ({
  browser,
}) => {
  // The sibling test above types into a probably-connecting tab, which is realistic but
  // not a guarantee: a fast daemon can open the socket first, and then it proves nothing
  // about the hold. This one removes the timing from the question entirely by making the
  // socket deterministically NOT open, so every byte typed here MUST go through the
  // pending queue. Delete the queue and this test fails.
  //
  // The gap is manufactured the way the spec already mocks a socket (#2276 above uses
  // routeWebSocket to keep one open-but-silent): the route closes every stream attempt,
  // so the client sits in its reconnect loop with readyState never OPEN — the same
  // condition a fresh tab is in before its first open, which is what sendInput keys on.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  let forwardStream = false;

  try {
    await p.routeWebSocket(
      (url) => url.pathname.includes("/stream"),
      (ws) => {
        if (forwardStream) {
          ws.connectToServer();
          return;
        }
        // Refuse this attempt. onclose → scheduleReconnect, so the terminal stays in
        // "reconnecting" and every keystroke takes the held path.
        ws.close();
      },
    );

    await openTokenless(p);
    await row(p, SESSION_B).click();
    await resetToAgentTab(p);
    await createTerminalTab(p);

    const main = p.locator(".af-main");
    const host = p.locator(".af-term-host .af-pane").first();
    // The deterministic precondition, and the whole point of this test: the socket is
    // demonstrably NOT open before a single key is typed. A duration would only make
    // this likely; the status seam makes it certain.
    await expect(main, "the stream must be down before typing, or the hold is untested").toHaveAttribute(
      "data-term-status",
      "reconnecting",
      { timeout: 30_000 },
    );

    const marker = "af-2811-held-then-delivered";
    await host.click();
    await p.keyboard.type(`printf '%s\\n' ${marker}`);
    await p.keyboard.press("Enter");

    // Nothing can have reached the shell yet — there is no socket. Let one through and
    // the queue must deliver the whole line, in order, to a shell that then runs it.
    forwardStream = true;
    await expect(main, "the stream must come back so the held input can be delivered").toHaveAttribute(
      "data-term-status",
      "open",
      { timeout: 45_000 },
    );

    await expect
      .poll(
        async () =>
          (await host.locator(".xterm-rows > div").allInnerTexts()).filter((line) => line.trim() === marker).length,
        {
          message: "input typed while the socket was down must be delivered and EXECUTED, not dropped",
          timeout: 30_000,
        },
      )
      .toBeGreaterThan(0);

    // And in order: a queue that delivered the bytes scrambled would leave the shell on
    // a continuation prompt with nothing run, which is the corruption #2811 described.
    const screen = (await host.locator(".xterm-rows > div").allInnerTexts()).map((l) => l.trimEnd());
    const lastNonEmpty = [...screen].reverse().find((l) => l.trim() !== "") ?? "";
    expect(
      lastNonEmpty.trimStart().startsWith(">"),
      `shell left at a continuation prompt: ${JSON.stringify(screen.slice(-4))}`,
    ).toBe(false);
  } finally {
    forwardStream = true;
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("#3024: a partially typed line takes the daemon's delivery-hold lease", REAL_FIXTURE, async ({ browser }) => {
  // The HOLD ITSELF is the daemon's and is already pinned there:
  // TestDeliverPrompt_DefersWhileTargetAttached asserts that an automated delivery
  // returns StatusDeferredAttached and pastes NOTHING while the status-poll pause
  // lease is held, and lands on release. It takes the lease by calling
  // manager.PauseStatusPoll directly rather than by attaching a TUI, so it pins the
  // rule for ANY lease holder — which is why the web gets the behaviour by taking
  // the same lease instead of reimplementing the policy.
  //
  // What that test cannot cover, and this change owns, is the wiring: does the
  // browser take the lease when the user is mid-line, and stop when they commit?
  // Observed through the RPC rather than by racing a real delivery, which would be
  // timing-dependent about the very thing under test.
  //
  // Note there is no resume to assert: releasing is "stop renewing", because the
  // lease has one holder slot and clearing it would revoke an attached TUI's claim.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  let pauses = 0;

  try {
    await p.route("**/v1/PauseStatusPoll", async (route) => {
      pauses += 1;
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: {} }) });
    });

    await openTokenless(p);
    await row(p, SESSION_B).click();
    await resetToAgentTab(p);
    const host = p.locator(".af-term-host .af-pane").first();
    await host.click();
    pauses = 0;

    // Mid-line on the AGENT tab: the lease must be taken.
    await p.keyboard.type("partial-line-3024");
    await expect
      .poll(() => pauses, {
        message: "a partially typed agent line must take the daemon's pause lease, so a delivery is held",
      })
      .toBeGreaterThan(0);

    // Committing stops the renewals, so the lease lapses and a held delivery lands.
    const afterTyping = pauses;
    await p.keyboard.press("Enter");
    await p.waitForTimeout(2_000);
    expect(pauses, "committing the line must stop renewing the lease").toBe(afterTyping);
  } finally {
    try {
      await p.keyboard.press("Escape");
    } finally {
      await ctx.close();
    }
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("#3025: a queued editing key after queued Enter keeps the delivery-hold lease across reconnect", REAL_FIXTURE, async ({
  browser,
}) => {
  // The live-path #3024 test above proves the browser takes the lease on a half-typed
  // agent line and stops renewing once it is committed. This one pins the queued path
  // that #3024 deliberately does not reach: input typed against a DOWN stream is
  // queued (noteQueued), whose commit tracking `noteQueued` owns separately from the
  // live `noteInput` path.
  //
  // The bug: a queued Enter stamped `queuedEndsLine=true`, and a subsequent queued
  // editing key (history recall via arrow-up ESC[A) skipped the `queuedEndsLine`
  // update because it is ESC-prefixed. The stale true survived into `noteFlushed`,
  // which released the hold over a line the flush had just populated with the recalled
  // draft. The renew timer then stopped, the daemon's pause lease lapsed, and the
  // next automated delivery could paste+Enter into the same PTY (#1586/#1638).
  //
  // Observed through the PauseStatusPoll RPC, exactly as #3024: a hold that survives
  // the flush keeps renewing the lease; one that was false-released stops. The live
  // path treats ESC[A as a draft-starting edit, so the queued path must agree and the
  // renewals must continue past the reconnect.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  let forwardStream = false;

  try {
    await p.routeWebSocket(
      (url) => url.pathname.includes("/stream"),
      (ws) => {
        if (forwardStream) {
          ws.connectToServer();
          return;
        }
        // Refuse this attempt. onclose → scheduleReconnect, so the agent terminal
        // stays "reconnecting" and every keystroke takes the queued path.
        ws.close();
      },
    );

    let pauses = 0;
    await p.route("**/v1/PauseStatusPoll", async (route) => {
      pauses += 1;
      await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: {} }) });
    });

    await openTokenless(p);
    await row(p, SESSION_B).click();
    await resetToAgentTab(p);

    const main = p.locator(".af-main");
    const host = p.locator(".af-term-host .af-pane").first();
    // Deterministic precondition, and the whole point of this test: the agent stream
    // is NOT open before a single key is typed. A duration would only make this
    // likely; the status seam makes it certain, so every keystroke takes the queued
    // path the bug lives in rather than the live one #3024 covers.
    await expect(main, "the stream must be down before typing, or the queued path is untested").toHaveAttribute(
      "data-term-status",
      "reconnecting",
      { timeout: 30_000 },
    );

    await host.click();
    pauses = 0;
    // The exact failing sequence: a draft, a queued Enter, then a queued history-recall
    // (arrow-up). All three are queued while the stream is down, so none reaches the
    // PTY until the flush on reconnect.
    await p.keyboard.type("ls");
    await p.keyboard.press("Enter");
    await p.keyboard.press("ArrowUp");

    // Let one through and the flush lands — this is where the bug fired. onopen calls
    // onStatus("open") BEFORE flushPendingInput, so once the attribute reads "open"
    // the flush has run and the hold's post-flush state is settled.
    forwardStream = true;
    await expect(main, "the stream must come back so the queued input can be flushed").toHaveAttribute(
      "data-term-status",
      "open",
      { timeout: 45_000 },
    );

    // The renew timer fires every 500ms and tick re-pauses every ~1s. Over this
    // window a hold that survived the flush adds several renewals; one that was
    // false-released (the bug) stops the timer during the flush and adds none. The
    // +2 floor absorbs a single residual renewal in flight at the flush boundary.
    await p.waitForTimeout(500);
    const pausesAtOpen = pauses;
    await expect
      .poll(() => pauses, {
        message: "the hold must survive the flush of [Enter, arrow-up]: renewals keep the daemon lease alive",
        timeout: 10_000,
      })
      .toBeGreaterThanOrEqual(pausesAtOpen + 2);

    // Liveness: a REAL Enter on the now-open stream commits the recalled line and
    // must stop the renewals, so the lease lapses and a held delivery can land —
    // the fix bounds the hold, it does not pin it. Same contract as #3024 above.
    const afterSurvived = pauses;
    await p.keyboard.press("Enter");
    await p.waitForTimeout(2_000);
    expect(pauses, "a real Enter on the open stream must stop renewing the lease").toBe(afterSurvived);
  } finally {
    forwardStream = true;
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("#2787: Cmd+C copies the terminal selection to the system clipboard", REAL_FIXTURE, async ({ browser }) => {
  // The defect this pins is invisible to a unit test, which is how it shipped: the
  // old unit test asserted only that our handler declined Cmd+C, under a NAME that
  // claimed "the macOS browser copies before xterm". It does not. xterm keeps its own
  // selection model and paints an overlay, so document.getSelection() is empty and
  // the browser's native copy writes NOTHING — silently. Only a real browser holding
  // a real system clipboard can tell the two apart, so this reads the clipboard back.
  const ctx = await browser.newContext({ permissions: ["clipboard-read", "clipboard-write"] });
  const p = await ctx.newPage();
  const inputPayloads: number[][] = [];

  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    // Isolated context on B, like the mouse-mode exercise above: this mutates B's tab
    // roster and restores it in finally, leaving the suite's shared page untouched.
    await row(p, SESSION_B).click();
    await resetToAgentTab(p);
    await createTerminalTab(p);

    const host = await typeableShellTab(p);
    await p.keyboard.type(`printf 'af-2787-copy-me\\n'${LATE_OUTPUT}`);
    await p.keyboard.press("Enter");

    const outputRow = outputRowStartingWith(host, "af-2787-copy-me");
    await expect(outputRow).toBeVisible({ timeout: 15_000 });
    const rowBox = await outputRow.boundingBox();
    expect(rowBox, "the visible output row must have selectable geometry").toBeTruthy();
    const { x, y, width, height } = rowBox as { x: number; y: number; width: number; height: number };
    await p.mouse.move(x + 4, y + height / 2);
    await p.mouse.down();
    await p.mouse.move(x + Math.min(width - 4, 150), y + height / 2, { steps: 8 });
    await p.mouse.up();
    const selection = host.locator(".xterm-selection > div");
    await expect(selection, "the drag must produce a terminal selection to copy").not.toHaveCount(0);

    // Seed a sentinel so a failure is unambiguous: an unclaimed Cmd+C leaves THIS in
    // the clipboard — the silent no-op the report describes — rather than erroring.
    // Best-effort: if the seed itself is refused the assertion below still fails on
    // the stale content, so it must not become its own failure mode.
    await p.evaluate(() => navigator.clipboard.writeText("af-2787-clipboard-untouched").catch(() => {}));
    inputPayloads.length = 0;
    await p.keyboard.press("Meta+c");
    // Not the leading "af-": a drag that starts past the midpoint of a cell snaps the
    // selection to the next column, exactly as a real terminal does. What is being
    // asserted is that the SELECTED TEXT reached the clipboard, not the pixel the
    // drag began on.
    await expect
      .poll(async () => {
        const text = await p.evaluate(() => navigator.clipboard.readText());
        return {
          copiedSelection: text.includes("2787-copy-me"),
          replacedSentinel: !text.includes("untouched"),
        };
      }, {
        message: "Cmd+C must put the xterm selection on the system clipboard",
      })
      .toEqual({ copiedSelection: true, replacedSentinel: true });
    await expect(selection, "Cmd+C keeps the selection — it has no interrupt to fall through to").not.toHaveCount(0);
    expect(inputPayloads, "Cmd+C is a copy, never an interrupt: nothing may reach the PTY").toHaveLength(0);

    // Drop the selection through the path that owns clearing it — Ctrl+C copies and
    // then clears, so the NEXT Ctrl+C can interrupt — rather than assuming a bare
    // click deselects.
    await p.keyboard.press("Control+c");
    await expect(selection, "Ctrl+C copies and clears the selection").toHaveCount(0);

    // With NOTHING selected, Cmd+C must stay a no-op. On macOS it is not the
    // interrupt gesture, so emitting \x03 here would kill a running agent. Ordering
    // the assertion behind a byte that MUST arrive makes the negative real: an
    // interrupt would already be in the log ahead of the marker keystroke.
    inputPayloads.length = 0;
    await p.keyboard.press("Meta+c");
    await p.keyboard.press("x");
    await expect.poll(() => ({
      received: inputPayloads.length > 0,
      bytes: inputPayloads.flat(),
    }), { message: "Cmd+C with no selection sends nothing before the marker keystroke" }).toEqual({
      received: true,
      bytes: [0x78],
    });

    // Ctrl+C keeps BOTH of its meanings on every platform (the reflex the interrupt
    // path exists for): nothing selected, so this one really does interrupt.
    inputPayloads.length = 0;
    await p.keyboard.press("Control+c");
    await expect
      .poll(() => inputPayloads.flat(), { message: "Ctrl+C with no selection still interrupts" })
      .toEqual([0x03]);
  } finally {
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("#2337: agent Shift+Enter preserves xterm input effects while shell keeps CR", REAL_FIXTURE, async ({
  browser,
}) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  const inputPayloads: number[][] = [];
  let shellCreated = false;

  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    await row(p, SESSION_A).click();
    await expect(p.locator(".af-term-host .xterm")).toBeVisible();
    await expect(p.locator(".af-main")).toHaveAttribute("data-term-status", "open");

    await p.keyboard.press("Shift+Enter");
    await expect.poll(() => ({
      count: inputPayloads.length,
      bytes: inputPayloads[0] ?? [],
    }), { message: "Shift+Enter must emit one OpInput carrying LF / Ctrl+J" }).toEqual({
      count: 1,
      bytes: [0x0a],
    });

    await p.keyboard.press("Enter");
    await expect.poll(() => ({
      count: inputPayloads.length,
      bytes: inputPayloads[1] ?? [],
    }), { message: "plain Enter must emit one more OpInput carrying CR" }).toEqual({
      count: 2,
      bytes: [0x0d],
    });

    // A direct websocket write can produce the right LF while bypassing xterm's
    // user-input effects. Build real agent scrollback, park at the oldest line,
    // and create a real xterm selection. Shift+Enter must both reach the PTY and
    // return the user to the prompt with no stale selection left behind.
    const host = p.locator(".af-term-host");
    await host.click();
    for (let i = 1; i <= 40; i += 1) {
      await p.keyboard.type(`shift-enter-scroll-${i}`);
      await p.keyboard.press("Enter");
    }
    await expect(host).toContainText("shift-enter-scroll-40", { timeout: 15_000 });
    const viewport = host.locator(".xterm-viewport");
    await host.hover();
    await p.mouse.wheel(0, -5000);
    await expect(host, "the real wheel must park the agent viewport above the prompt").not.toContainText(
      "shift-enter-scroll-40",
    );
    const parked = await viewport.evaluate((el) => el.scrollTop);

    const oldestRow = host.locator(".xterm-rows > div", { hasText: READY_MARKER }).first();
    await expect(oldestRow).toBeVisible();
    const oldestBox = await oldestRow.boundingBox();
    expect(oldestBox, "the visible ready-marker row must have selectable geometry").toBeTruthy();
    const { x, y, width, height } = oldestBox as { x: number; y: number; width: number; height: number };
    await p.mouse.move(x + 4, y + height / 2);
    await p.mouse.down();
    await p.mouse.move(x + Math.min(width - 4, 120), y + height / 2, { steps: 8 });
    await p.mouse.up();
    const selection = host.locator(".xterm-selection > div");
    await expect(selection, "the setup must create an actual xterm selection").not.toHaveCount(0);

    inputPayloads.length = 0;
    await p.keyboard.press("Shift+Enter");
    await expect.poll(() => ({
      count: inputPayloads.length,
      bytes: inputPayloads[0] ?? [],
    }), { message: "the selected agent still receives one LF" }).toEqual({
      count: 1,
      bytes: [0x0a],
    });
    await expect(host, "genuine user input must reveal the newest line at the prompt").toContainText(
      "shift-enter-scroll-40",
    );
    await expect
      .poll(async () => viewport.evaluate((el) => el.scrollTop), {
        message: "genuine user input must advance the viewport from its parked scrollback position",
      })
      .toBeGreaterThan(parked);
    await expect(selection, "genuine user input must clear the stale xterm selection").toHaveCount(0);

    // Ctrl+C immediately after the newline is the behavioral discriminator: if
    // the selection survived, the clipboard branch would copy and send no ETX.
    await p.keyboard.press("Control+c");
    await expect.poll(() => ({
      count: inputPayloads.length,
      bytes: inputPayloads[1] ?? [],
    }), { message: "the cleared selection leaves Ctrl+C on the interrupt path" }).toEqual({
      count: 2,
      bytes: [0x03],
    });

    // The same terminal component owns non-agent tabs, where raw-mode programs
    // may distinguish CR from LF. Preserve xterm's historical Shift+Enter CR and
    // execute one command with each Enter variant to pin both paths end to end.
    await createTerminalTab(p);
    shellCreated = true;
    await expect(p.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal", { timeout: 30_000 });
    // Same latent race as the tabs above: prove the shell reads keystrokes before
    // typing one this test measures. The reset below discards the handshake's bytes.
    await typeableShellTab(p);

    inputPayloads.length = 0;
    await p.keyboard.type("echo $((233700 + 42))");
    await p.keyboard.press("Shift+Enter");
    await expect(p.locator(".af-term-host")).toContainText("233742");
    expect(inputPayloads.at(-1), "a shell keeps xterm's historical Shift+Enter CR").toEqual([0x0d]);

    await p.keyboard.type("echo $((233700 + 43))");
    await p.keyboard.press("Enter");
    await expect(p.locator(".af-term-host")).toContainText("233743");
    expect(inputPayloads.at(-1), "plain shell Enter remains CR").toEqual([0x0d]);
  } finally {
    if (shellCreated) {
      await resetToAgentTab(p);
    }
    await ctx.close();
  }
});

test("#2682 mobile: one finger scrolls the terminal, and keeps doing so under application mouse mode", REAL_FIXTURE, async ({
  browser,
}) => {
  // A phone, not a narrow desktop window. hasTouch/isMobile put Chromium into real
  // touch emulation, so every gesture below is a trusted touch the browser routes
  // itself. A resized desktop window keeps delivering wheel events and would pass
  // this whole test while a real phone stayed stuck — the false pass #2682 names up
  // front, and the reason there is no unit test standing in for this one.
  const ctx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    hasTouch: true,
    isMobile: true,
  });
  const p = await ctx.newPage();
  const cdp = await ctx.newCDPSession(p);
  const inputPayloads: number[][] = [];

  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    // At this width the rail is an off-canvas drawer, so reaching a terminal at all
    // goes through the hamburger — the mobile path the report was filed from.
    await p.locator(".af-nav-toggle").click();
    await row(p, SESSION_B).click();
    await expect(p.locator(".af-app.af-nav-open"), "opening a session must close the drawer over it").toHaveCount(0);
    // Isolated context on B, like the mouse-mode exercise above: this mutates B's tab
    // roster and restores it in finally, leaving the suite's shared page untouched.
    await resetToAgentTab(p);

    await createTerminalTab(p);
    await expect(p.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal", { timeout: 30_000 });
    const host = await typeableShellTab(p);
    const xterm = host.locator(".xterm");
    const viewport = host.locator(".xterm-viewport");
    const mouseHint = host.locator(".af-mouse-capture-hint");
    // Seed off the live grid, not a constant: #5492 halves the phone font, so a
    // count sized for the 13px grid underflows the doubled row count. Five lines
    // per visible row also keeps the scrollback deeper in PIXELS than the flick
    // plus its coast can cross — the margin 200 lines bought on ~15px cells.
    const hostRows = host.locator(".xterm-rows > div");
    await expect.poll(() => hostRows.count()).toBeGreaterThan(0);
    const lineCount = (await hostRows.count()) * 5;
    const lastLine = `touch-scroll-${lineCount}`;
    await p.keyboard.type(`for i in $(seq 1 ${lineCount}); do printf 'touch-scroll-%s\\n' "$i"; done`);
    await p.keyboard.press("Enter");
    await expect(host).toContainText(lastLine, { timeout: 20_000 });

    // Aim at the screen — the element a finger actually lands on. The scrollable
    // .xterm-viewport is its SIBLING, which is the whole reason a browser has nothing
    // to pan here and why the terminal has to move history itself.
    const screen = host.locator(".xterm-screen");
    const screenBox = await screen.boundingBox();
    expect(screenBox, "the terminal screen must have geometry to drag on").toBeTruthy();
    const { x, y, width, height } = screenBox as ElementBox;
    const column = x + width / 2;
    const dragIntoHistory = (): Promise<void> => touchDrag(cdp, column, y + height * 0.3, y + height * 0.8);
    const dragTowardNewest = (): Promise<void> => touchDrag(cdp, column, y + height * 0.8, y + height * 0.3);

    // 1. The ordinary shell, where xterm's own touch handling is live. ESTABLISH that
    //    state rather than assume it: af starts every tmux session with `mouse on`
    //    (session/tmux/start.go), so a pane can already be tracking before any agent
    //    runs — which is why this breakage is not exotic. Turning every tracking mode
    //    off and waiting for xterm to agree is what keeps the two halves distinct, and
    //    keeps the fix below from quietly taking over the path xterm still owns.
    await p.keyboard.type("printf '\\033[?1000l\\033[?1002l\\033[?1003l\\033[?1006l'");
    await p.keyboard.press("Enter");
    await expect(xterm, "the plain half must run with application mouse tracking OFF").not.toHaveClass(
      /enable-mouse-events/,
    );
    const bottom = await viewport.evaluate((el) => el.scrollTop);
    expect(bottom, `${lineCount} lines of fresh output must leave real scrollback above the view`).toBeGreaterThan(0);
    await dragIntoHistory();
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), { message: "a one-finger drag must reach scrollback in a plain shell" })
      .toBeLessThan(bottom);
    const parked = await viewport.evaluate((el) => el.scrollTop);
    await dragTowardNewest();
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), { message: "dragging the other way must come back toward the newest output" })
      .toBeGreaterThan(parked);

    // 2. The report. A full-screen TUI turns mouse tracking on, and xterm answers by
    //    switching its OWN touch scrolling off (both of its touch listeners return
    //    early while mouse events are active). Nothing takes over: the finger is on
    //    the screen, and the scrollable element is not one of its ancestors. Typing
    //    the mode in returns the viewport to the bottom on its own — xterm scrolls to
    //    bottom on genuine user input — so the sample below is taken after it settles.
    await p.keyboard.type("printf '\\033[?1000h\\033[?1006h'");
    await p.keyboard.press("Enter");
    await expect(xterm).toHaveClass(/enable-mouse-events/);
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), { message: "typing must return the viewport to the newest output" })
      .toBeGreaterThan(parked);

    inputPayloads.length = 0;
    const captured = await viewport.evaluate((el) => el.scrollTop);
    await dragIntoHistory();
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), {
        message: "a one-finger drag must still reach scrollback while an application owns the mouse",
      })
      .toBeLessThan(captured);
    expect(inputPayloads, "the scroll gesture must not ALSO report a drag to the application").toHaveLength(0);

    // The desktop escape is advice a phone cannot take: there is no Shift to hold,
    // and the gesture it would name just worked.
    await expect(mouseHint, "a touch pointer must not be told to hold a key it has no way to press").not.toHaveClass(
      /af-visible/,
    );

    // The SLOW drag, whose first move lands inside the tap threshold and is therefore
    // the one move the terminal deliberately does not cancel. It has to end up in the
    // same place as the fast one: scrolling history, and reporting nothing — a
    // gesture that both scrolled and clicked would fire a TUI's button under a finger
    // that was only reading. The drag above cannot see this; its first step is
    // already past the threshold, so it exercises the cancelled-from-the-start path.
    inputPayloads.length = 0;
    const beforeSlow = await viewport.evaluate((el) => el.scrollTop);
    await touchDrag(cdp, column, y + height * 0.35, y + height * 0.75, 40);
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), {
        message: "a slow drag must reach scrollback too, not only a flick",
      })
      .toBeLessThan(beforeSlow);
    expect(inputPayloads, "a slow scroll must not ALSO deliver a click to the application").toHaveLength(0);

    // 3. A TAP still belongs to the application. That capability is what mouse mode
    //    was turned on for, and it is what forbids cancelling the touch outright
    //    rather than only the drag — including the unsteady tap that carries a few
    //    pixels of movement, which is what a real finger produces and what a
    //    cancel-every-move handler would swallow.
    inputPayloads.length = 0;
    const beforeTap = await viewport.evaluate((el) => el.scrollTop);
    await touchTap(cdp, column, y + height * 0.5);
    await expect
      .poll(() => inputPayloads.length, { message: "a tap must still report a click to the mouse-aware application" })
      .toBeGreaterThan(0);
    // …and that wobble must not ALSO have been read as a scroll. The direction is
    // what carries the meaning, not the exact value: reading the wobble as a scroll
    // pulls older output in, which only ever DECREASES scrollTop, while the reported
    // click legitimately increases it — xterm scrolls to the bottom on user input
    // whenever the view sits above it, and a mouse report reaches the PTY through
    // exactly that path (CoreMouseService.triggerMouseEvent →
    // CoreService.triggerDataEvent(…, wasUserInput) → onRequestScrollToBottom). An
    // equality here would therefore fail on the fix working, and would also inherit
    // the row-of-new-output fragility documented in #2816.
    expect(
      await viewport.evaluate((el) => el.scrollTop),
      "a tap's wobble must never scroll back into history",
    ).toBeGreaterThanOrEqual(beforeTap);
    await expect(mouseHint, "a working tap must not advertise an escape either").not.toHaveClass(/af-visible/);
  } finally {
    // The shell holding mouse mode dies with its tab, so nothing has to unwind the
    // mode itself — and the mouse-report bytes the tap left on its command line go
    // with it rather than into a later `type()`.
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
  }
});

test("#4982 mobile: a touch drag on an alternate-screen mouse app reports wheel input", REAL_FIXTURE, async ({
  browser,
}) => {
  // The same really-touch-emulated phone context as #2682 — the property under
  // test is a gesture the browser itself routes, so only trusted touch input can
  // prove it. This is the codex-cli 0.159 failure: a full-screen app on the
  // alternate buffer WITH mouse tracking, where a drag used to scroll a local
  // scrollback that does not exist and reached the application never.
  const ctx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    hasTouch: true,
    isMobile: true,
  });
  const p = await ctx.newPage();
  const cdp = await ctx.newCDPSession(p);
  const inputPayloads: number[][] = [];

  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    await p.locator(".af-nav-toggle").click();
    await row(p, SESSION_B).click();
    await expect(p.locator(".af-app.af-nav-open"), "opening a session must close the drawer over it").toHaveCount(0);
    await resetToAgentTab(p);

    await createTerminalTab(p);
    const host = await typeableShellTab(p);
    const xterm = host.locator(".xterm");
    const viewport = host.locator(".xterm-viewport");
    const mouseHint = host.locator(".af-mouse-capture-hint");

    // Fill the NORMAL buffer's scrollback first — the drag's other half still
    // scrolls it — then switch to the alternate screen under SGR mouse reporting,
    // the minimal stand-in for a full-screen mouse app. `cat` swallows the
    // reports the shell would otherwise echo back onto its own command line, so
    // the escape sequence typed to leave the screen later still parses.
    await p.keyboard.type("for i in $(seq 1 200); do printf 'alt-scroll-%s\\n' \"$i\"; done");
    await p.keyboard.press("Enter");
    await expect(host).toContainText("alt-scroll-200", { timeout: 20_000 });
    await p.keyboard.type("printf '\\033[?1049h\\033[?1000h\\033[?1006h\\033[H'");
    await p.keyboard.press("Enter");
    // A real mouse-mode app runs the PTY raw: echoing the reports back onto the
    // grid makes the DOM renderer recycle row nodes mid-gesture, which detaches
    // the touch target and eats the rest of the stream (#5020).
    await p.keyboard.type("stty -echo -icanon && cat > /dev/null");
    await p.keyboard.press("Enter");
    await expect(xterm).toHaveClass(/enable-mouse-events/);
    // Prove the state the bug lived in, not just the mode flag: the scrollback
    // is gone from view and the viewport has nothing local left to scroll.
    await expect(host).not.toContainText("alt-scroll-200");
    expect(
      await viewport.evaluate((el) => el.scrollHeight <= el.clientHeight + 1),
      "the alternate buffer exposes no local scrollback for a drag to move",
    ).toBe(true);

    const screen = host.locator(".xterm-screen");
    const screenBox = await screen.boundingBox();
    expect(screenBox, "the terminal screen must have geometry to drag on").toBeTruthy();
    const { x, y, width, height } = screenBox as ElementBox;
    const column = x + width / 2;

    // A TAP still belongs to the application — the reason mouse mode exists, and
    // the gesture whose compatibility click the drag must never be mistaken for.
    inputPayloads.length = 0;
    await touchTap(cdp, column, y + height * 0.5);
    await expect
      .poll(() => sgrReportButtons(inputPayloads).some((r) => r.button === 0 && !r.release), {
        message: "a tap must still report a button press to the mouse-aware application",
      })
      .toBe(true);
    // The release is a second report of its own — a mousedown frame can land here
    // while the mouseup frame is still in flight (the #4217 sighting), so it is
    // polled the same way rather than read off the array the press filled.
    await expect
      .poll(() => sgrReportButtons(inputPayloads).some((r) => r.button === 0 && r.release), {
        message: "a tap must report the button's release as well",
      })
      .toBe(true);

    // A finger travelling DOWN the screen pulls older content into view — what a
    // desktop wheel-up does here. One report per line of travel, button 64.
    inputPayloads.length = 0;
    await touchDrag(cdp, column, y + height * 0.3, y + height * 0.8);
    await expect
      .poll(() => sgrReportButtons(inputPayloads).length, {
        message: "a claimed drag must reach a wheel-owning application on the alternate screen",
      })
      .toBeGreaterThanOrEqual(4);
    expect(
      sgrReportButtons(inputPayloads).every((r) => r.button === 64),
      "the downward drag must report wheel-up only — no click, no wrong direction",
    ).toBe(true);
    await expect(mouseHint, "synthesized wheel reports must not flash the desktop escape hint").not.toHaveClass(
      /af-visible/,
    );
    // A flick-ended drag keeps reporting while it coasts (#5020) — let that wind
    // down so its wheel-ups can't bleed into the upward drag's purity window.
    await settledReportCount(inputPayloads);

    // …and a finger travelling UP is wheel-down — button 65.
    inputPayloads.length = 0;
    await touchDrag(cdp, column, y + height * 0.8, y + height * 0.3);
    await expect
      .poll(() => sgrReportButtons(inputPayloads).length, {
        message: "the upward drag must report wheel-down",
      })
      .toBeGreaterThanOrEqual(4);
    expect(
      sgrReportButtons(inputPayloads).every((r) => r.button === 65),
      "the upward drag must report wheel-down only",
    ).toBe(true);
    await expect(mouseHint).not.toHaveClass(/af-visible/);
    // The coast's reports outlive the lift (#5020); spend them before the
    // encoding flips, where leftover wheel-downs would arrive as \x1b[Ma and
    // pollute the default-encoding purity assertion below.
    await settledReportCount(inputPayloads);

    // DEFAULT encoding next: SGR off but DECSET 1000 still on. The reports now
    // leave xterm on the BINARY channel — \x1b[M then three byte-coded fields —
    // which reached the PTY never until the review fix this regression pins.
    // The toggle line is typed at a shell that may have flushed pending input
    // around the Ctrl+C, so probe drags retry it until a binary report lands;
    // when the line lands, SGR is off and `cat` is swallowing again together.
    const defaultReports = () =>
      inputPayloads.filter((pl) => pl[0] === 0x1b && pl[1] === 0x5b && pl[2] === 0x4d);
    await p.keyboard.press("Control+c");
    inputPayloads.length = 0;
    await expect(async () => {
      await p.keyboard.press("Control+c");
      await p.keyboard.type("printf '\\033[?1006l'; stty -echo -icanon; cat > /dev/null");
      await p.keyboard.press("Enter");
      // The probe holds its lift: a flicked drag's coast (#5020) would keep
      // emitting reports while the NEXT retry types the toggle line, injecting
      // them into the command it is trying to land.
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.5, 8, 25, 0, 300);
      expect(
        defaultReports().length,
        "default-encoded wheel reports must reach the PTY byte-for-byte",
      ).toBeGreaterThanOrEqual(3);
      expect(
        defaultReports().every((pl) => pl[3] === 0x60),
        "the downward drag must report wheel-up (\\x1b[M`) in DEFAULT encoding",
      ).toBe(true);
    }).toPass({ timeout: 15_000 });
    // Same coast drain as above: the probe drag's wheel-ups must be spent before
    // the upward drag's window opens.
    await settledReportCount(inputPayloads);

    inputPayloads.length = 0;
    await touchDrag(cdp, column, y + height * 0.8, y + height * 0.3);
    await expect
      .poll(() => defaultReports().length, {
        message: "the upward drag must report wheel-down in DEFAULT encoding too",
      })
      .toBeGreaterThanOrEqual(4);
    expect(
      defaultReports().every((pl) => pl[3] === 0x61),
      "the upward drag must report wheel-down only (\\x1b[Ma)",
    ).toBe(true);
    // And its own coast must be spent before the normal-buffer section asserts
    // a clean inputPayloads after its clear.
    await settledReportCount(inputPayloads);

    // Back on the normal buffer — mouse tracking STILL on — the same drag keeps
    // its #2682 meaning: it scrolls local history and reports nothing.
    //
    // Killing `cat` is the one place the typed setup can be lost: bash flushes
    // pending input as it resumes after SIGINT, so the printf is retried until
    // the normal buffer is actually back — "alt-scroll-200" reappearing is the
    // honest signal, since it only renders while the normal buffer is active.
    await p.keyboard.press("Control+c");
    await expect(async () => {
      await p.keyboard.type("printf '\\033[?1049l'");
      await p.keyboard.press("Enter");
      await expect(host).toContainText("alt-scroll-200", { timeout: 3_000 });
    }).toPass({ timeout: 15_000 });
    const normalBottom = await viewport.evaluate((el) => el.scrollTop);
    expect(normalBottom, "returning to the normal buffer must expose its scrollback again").toBeGreaterThan(0);
    inputPayloads.length = 0;
    await touchDrag(cdp, column, y + height * 0.3, y + height * 0.8);
    await expect
      .poll(() => viewport.evaluate((el) => el.scrollTop), {
        message: "the same drag on the normal buffer must still scroll history",
      })
      .toBeLessThan(normalBottom);
    expect(inputPayloads, "history scrolling must not leak reports to the application").toHaveLength(0);
  } finally {
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
  }
});

test("#5020 mobile: a touch drag scrolls with gain and a flick coasts with momentum", REAL_FIXTURE, async ({
  browser,
}, testInfo) => {
  // The same really-touch context as #2682/#4982: every gesture below is a trusted
  // touch Chromium routes itself — the only routing that proves anything about a
  // phone. What this test adds is MEASUREMENT: lines moved per drag and per flick,
  // on both scroll paths, so the PR can compare them against the same run on
  // master instead of asserting the feel is faster.
  const ctx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    hasTouch: true,
    isMobile: true,
  });
  const p = await ctx.newPage();
  const cdp = await ctx.newCDPSession(p);
  // Timestamped SGR reports — the momentum split on the wheel path is "arrived
  // after the lift".
  const reports: { button: number; release: boolean; t: number }[] = [];
  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op !== Op.Input) {
        return;
      }
      const t = Date.now();
      const text = String.fromCharCode(...frame.data);
      for (const m of text.matchAll(/\x1b\[<(\d+);\d+;\d+([Mm])/g)) {
        reports.push({ button: Number(m[1]), release: m[2] === "m", t });
      }
    });
  });

  const metrics: Record<string, number> = {};
  const failures: string[] = [];
  // A measured step records its numbers into the artifact FIRST and only then
  // asserts — and its failure lands in the artifact too rather than ending the
  // test, so the same spec run against a pre-#5020 build yields the before-column
  // the PR body needs.
  const step = async (name: string, fn: () => Promise<void>): Promise<void> => {
    try {
      await fn();
    } catch (err) {
      failures.push(`${name}: ${err instanceof Error ? err.message.split("\n")[0] : String(err)}`);
    }
  };
  const wheels = (since = 0): { button: number; release: boolean; t: number }[] =>
    reports.filter((r) => (r.button === 64 || r.button === 65) && r.t >= since);

  try {
    await openTokenless(p);
    await p.locator(".af-nav-toggle").click();
    await row(p, SESSION_B).click();
    await expect(p.locator(".af-app.af-nav-open")).toHaveCount(0);
    await resetToAgentTab(p);
    await createTerminalTab(p);
    const host = await typeableShellTab(p);
    const xterm = host.locator(".xterm");
    const viewport = host.locator(".xterm-viewport");
    const scrollTop = (): Promise<number> => viewport.evaluate((el) => el.scrollTop);
    // The coast's own ledger, mirrored onto the pane host by terminal.ts:
    // `applied` counts every coast tick that emitted scroll px, and `stopped`
    // freezes that count at the moment the coast last stopped. Proving a press
    // stopped the coast needs THIS, not scrollTop — xterm flushes scrollLines to
    // the DOM a painted frame after the buffer moved, so a press-time scrollTop
    // read can sit a whole coast tick stale (the master sighting at run
    // 36816835160 measured 68px — exactly one tick — with nothing applied after
    // the stop).
    const coastCounters = (): Promise<{ applied: number; stopped: number; liveStops: number }> =>
      host
        .locator(".af-pane-host")
        .first()
        .evaluate((el) => ({
          applied: Number(el.getAttribute("data-af-coast-applied") ?? 0),
          stopped: Number(el.getAttribute("data-af-coast-stop-count") ?? 0),
          liveStops: Number(el.getAttribute("data-af-coast-live-stops") ?? 0),
        }));
    // Deep scrollback: a clamped flick coasts hundreds of lines, and a coast cut
    // short by the top of history would read as less momentum than there is.
    await p.keyboard.type("for i in $(seq 1 1200); do printf 'fast-scroll-%s\\n' \"$i\"; done");
    await p.keyboard.press("Enter");
    await expect(host).toContainText("fast-scroll-1200", { timeout: 20_000 });

    const screen = host.locator(".xterm-screen");
    const screenBox = await screen.boundingBox();
    expect(screenBox, "the terminal screen must have geometry to drag on").toBeTruthy();
    const { x, y, width, height } = screenBox as ElementBox;
    const column = x + width / 2;
    const rowHeight = await host
      .locator(".xterm-rows > div")
      .first()
      .evaluate((el) => el.getBoundingClientRect().height);
    metrics.screenHeightPx = height;
    metrics.rowHeightPx = rowHeight;
    metrics.viewportRows = height / rowHeight;

    // PART A — the normal buffer UNDER application mouse reporting, where af owns
    // the drag (#2682). cat swallows the reports the gestures send to the PTY, so
    // click bytes never land on a command line the next Enter would run.
    await p.keyboard.type("printf '\\033[?1000h\\033[?1006h'");
    await p.keyboard.press("Enter");
    await expect(xterm).toHaveClass(/enable-mouse-events/);
    await p.keyboard.type("cat > /dev/null");
    await p.keyboard.press("Enter");
    const bottom = await scrollTop();
    expect(bottom, "1200 lines of output must leave real scrollback above the view").toBeGreaterThan(0);

    await step("normal drag", async () => {
      // Half a screen at ~0.3 px/ms: a deliberate scroll, too slow to fling. The
      // finger travels DOWN — into history, like #2682's drag — and it is the gain
      // that's being measured: 1:1 would move half a viewport of history.
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 20, 45, 0);
      const parked = await scrollTop();
      metrics.normalDragLines = (bottom - parked) / rowHeight;
      metrics.normalDragGain = metrics.normalDragLines / ((height * 0.5) / rowHeight);
      // …and a drag this slow must stop DEAD at the lift: any later movement is
      // momentum a careful finger never earned.
      await new Promise((resolve) => setTimeout(resolve, 300));
      expect(await scrollTop(), "a slow drag must not acquire momentum").toBe(parked);
      expect(metrics.normalDragGain, "touch scrolling must move ≥ ~3x the finger's travel").toBeGreaterThanOrEqual(2.8);
    });

    await step("normal flick", async () => {
      await p.keyboard.press("Enter");
      await expect.poll(scrollTop, { message: "typing must return the viewport to the newest output" }).toBeGreaterThan(
        bottom - rowHeight,
      );
      const beforeFlick = await scrollTop();
      // An accelerating flick — a real finger gathers then whips: a slow first
      // half, then a fast tail covering most of the travel, so the release
      // window reads whip speed and not send round-trip time.
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 4, 25, 5, 0, 0.6, 50);
      const atRelease = await scrollTop();
      const settled = await settledScrollTop(viewport);
      metrics.normalFlickDragLines = (beforeFlick - atRelease) / rowHeight;
      metrics.normalFlickCoastLines = (atRelease - settled) / rowHeight;
      metrics.normalFlickTotalLines = (beforeFlick - settled) / rowHeight;
      expect(
        metrics.normalFlickCoastLines,
        "a quick flick must KEEP scrolling after the lift — through at least a viewport",
      ).toBeGreaterThanOrEqual(metrics.viewportRows);
      expect(
        metrics.normalFlickCoastLines,
        "a GENTLE flick stays gentle — a few viewports, not the whole buffer",
      ).toBeLessThanOrEqual(6 * metrics.viewportRows);
      expect(
        metrics.normalFlickTotalLines,
        "a quick flick across long history must travel several screenfuls in all",
      ).toBeGreaterThanOrEqual(3 * metrics.viewportRows);
    });

    // Page-side touch counters: a browser-stolen pan shows up as touchcancel with
    // the move stream cut short, which the metrics alone cannot distinguish from
    // a gesture that arrived but produced no scroll.
    const armTouchProbe = (): Promise<void> =>
      p.evaluate(() => {
        const w = window as unknown as {
          __touchProbe?: { moves: number; cancels: number; ends: number };
          __touchProbeArmed?: boolean;
        };
        w.__touchProbe = { moves: 0, cancels: 0, ends: 0 };
        if (w.__touchProbeArmed) return;
        w.__touchProbeArmed = true;
        const probe = () => w.__touchProbe!;
        document.addEventListener("touchmove", () => (probe().moves += 1), { capture: true, passive: true });
        document.addEventListener("touchcancel", () => (probe().cancels += 1), { capture: true, passive: true });
        document.addEventListener("touchend", () => (probe().ends += 1), { capture: true, passive: true });
      });
    const readTouchProbe = async (prefix: string): Promise<void> => {
      const probe = await p.evaluate(
        () => (window as unknown as { __touchProbe?: { moves: number; cancels: number; ends: number } }).__touchProbe,
      );
      metrics[`${prefix}MovesSeen`] = probe?.moves ?? -1;
      metrics[`${prefix}CancelsSeen`] = probe?.cancels ?? -1;
      metrics[`${prefix}EndsSeen`] = probe?.ends ?? -1;
    };

    await step("normal hard flick", async () => {
      await p.keyboard.press("Enter");
      await expect.poll(scrollTop).toBeGreaterThan(bottom - rowHeight);
      const beforeFlick = await scrollTop();
      await armTouchProbe();
      // A whip over most of the screen: four small paced moves claim the gesture
      // at deliberate speed, then five pipelined ~104px moves whip the release
      // window to ~4+ px/ms — the review's >=10-viewport requirement.
      await touchDragTimed(cdp, column, y + height * 0.2, y + height * 0.95, 4, 30, 5, 0, 0.9);
      await readTouchProbe("normalHardFlick");
      const atRelease = await scrollTop();
      const settled = await settledScrollTop(viewport);
      metrics.normalHardFlickDragLines = (beforeFlick - atRelease) / rowHeight;
      metrics.normalHardFlickCoastLines = (atRelease - settled) / rowHeight;
      metrics.normalHardFlickTotalLines = (beforeFlick - settled) / rowHeight;
      expect(
        metrics.normalHardFlickTotalLines,
        "a hard flick must travel >= 10 viewports — momentum scales with release velocity",
      ).toBeGreaterThanOrEqual(10 * metrics.viewportRows);
      expect(metrics.normalHardFlickCoastLines).toBeGreaterThan(metrics.normalFlickCoastLines);
    });

    await step("normal tap-to-stop", async () => {
      await p.keyboard.press("Enter");
      await expect.poll(scrollTop).toBeGreaterThan(bottom - rowHeight);
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 4, 25, 5, 0, 0.6, 50);
      // The press lands mid-coast: from touchstart the view must hold still for as
      // long as the finger stays down.
      await new Promise((resolve) => setTimeout(resolve, 150));
      await touchPressAndHold(cdp, column, y + height * 0.5, 200);
      const held = await scrollTop();
      await new Promise((resolve) => setTimeout(resolve, 150));
      const heldLater = await scrollTop();
      await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
      metrics.normalTapToStopDriftPx = Math.abs(heldLater - held);
      expect(heldLater, "a finger landing on a coasting view must stop it").toBe(held);
    });

    await step("normal pause-then-lift", async () => {
      // A real drag that then RESTS — finger down, motionless — must not fling:
      // the lift is sampled after 300ms of stillness, so no recent velocity exists.
      await touchDragTimed(cdp, column, y + height * 0.35, y + height * 0.6, 6, 14, 0, 300);
      const atLift = await scrollTop();
      await new Promise((resolve) => setTimeout(resolve, 400));
      const settled = await scrollTop();
      metrics.normalPausedLiftDriftPx = Math.abs(atLift - settled);
      expect(settled, "a drag that paused before the lift must not coast").toBe(atLift);
    });

    await step("normal tap", async () => {
      reports.length = 0;
      await touchTap(cdp, column, y + height * 0.5);
      await expect
        .poll(
          () =>
            reports.some((r) => r.button === 0 && !r.release) && reports.some((r) => r.button === 0 && r.release),
          { message: "a tap must still report a click to the mouse-aware application" },
        )
        .toBe(true);
      metrics.normalTapReports = reports.length;
    });

    await step("normal pointerdown mid-coast", async () => {
      await p.keyboard.press("Enter");
      await expect.poll(scrollTop).toBeGreaterThan(bottom - rowHeight);
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 4, 25, 5, 0, 0.6, 50);
      const atLift = (await coastCounters()).applied;
      // On a hybrid device a mouse or pen press while the flick still coasts is
      // fresh scroll intent — the coast must die at pointerdown, not fight it.
      // Asserted on the coast's own ledger, not on scrollTop drift: the DOM's
      // scrollTop trails the buffer by a painted frame, so a DOM read at the
      // press can sit a whole tick stale — comparing counts is immune to when
      // either sample lands relative to the in-flight flush.
      await new Promise((resolve) => setTimeout(resolve, 120));
      await p.mouse.move(column, y + height * 0.55);
      // Sampled immediately before the press: a stop that lands while momentum
      // is live bumps data-af-coast-live-stops, which is the proof this press
      // interrupted a running coast rather than arriving after natural decay —
      // ticks accumulated earlier could pass the count check either way.
      const prePress = await coastCounters();
      await p.mouse.down();
      // Two painted frames give every rAF queued at the press — the stopped
      // coast's last-scheduled tick and xterm's pending scrollTop flush alike —
      // their one legal run before the counts are read.
      await p.evaluate(
        () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve(undefined)))),
      );
      await new Promise((resolve) => setTimeout(resolve, 400));
      const afterPress = await coastCounters();
      await p.mouse.up();
      metrics.normalPointerStopMidCoastTicks = afterPress.stopped - atLift;
      metrics.normalPointerStopPostStopApplied = afterPress.applied - afterPress.stopped;
      metrics.normalPointerStopLiveStops = afterPress.liveStops - prePress.liveStops;
      expect(
        metrics.normalPointerStopMidCoastTicks,
        "the press must land while the coast is still applying ticks",
      ).toBeGreaterThan(0);
      expect(
        metrics.normalPointerStopLiveStops,
        "the press must be the stop that landed while momentum was still live",
      ).toBe(1);
      expect(
        metrics.normalPointerStopPostStopApplied,
        "a mouse press mid-coast must stop momentum — no coast tick applies after it",
      ).toBe(0);
    });

    // PART B — the alternate screen under an application that owns the wheel
    // (#4982): the same gestures must become wheel reports, with the same gain and
    // the same momentum, coalesced at most one batch per frame.
    await p.keyboard.press("Control+c");
    await expect(async () => {
      await p.keyboard.type("printf '\\033[?1049h\\033[H'");
      await p.keyboard.press("Enter");
      await expect(host, "entering the alternate screen must clear the seeded history").not.toContainText(
        "fast-scroll-1200",
        { timeout: 3_000 },
      );
    }).toPass({ timeout: 15_000 });
    // No echo, byte-at-a-time reads: a real mouse-mode application puts the PTY
    // in raw mode. Left on, each wheel report echoes back as output and xterm's
    // DOM renderer recycles row nodes — the touch sequence's capture target dies
    // mid-gesture and the browser drops the rest of the stream without even a
    // touchcancel (probe: a few moves, zero ends).
    await p.keyboard.type("stty -echo -icanon && cat > /dev/null");
    await p.keyboard.press("Enter");
    await expect
      .poll(async () => viewport.evaluate((el) => el.scrollHeight <= el.clientHeight + 1), {
        message: "the alternate buffer must be the unscrollable one",
      })
      .toBe(true);

    await step("alternate drag", async () => {
      reports.length = 0;
      const t0 = Date.now();
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 20, 45, 0);
      await settledReportCount(reports);
      metrics.altDragLines = wheels(t0).length;
      metrics.altDragGain = metrics.altDragLines / ((height * 0.5) / rowHeight);
      expect(wheels(t0).every((r) => r.button === 64), "a drag toward history must report wheel-up").toBe(true);
      expect(metrics.altDragGain, "the wheel path must carry the same ≥ ~3x gain").toBeGreaterThanOrEqual(2.8);
    });

    await step("alternate flick", async () => {
      reports.length = 0;
      const t0 = Date.now();
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 4, 25, 5, 0, 0.6, 50);
      const releaseAt = Date.now();
      await settledReportCount(reports);
      metrics.altFlickTotalLines = wheels(t0).length;
      metrics.altFlickCoastLines = wheels(releaseAt + 40).length;
      expect(
        metrics.altFlickCoastLines,
        "the lift must not end the gesture — wheel reports must keep arriving",
      ).toBeGreaterThanOrEqual(metrics.viewportRows);
      expect(metrics.altFlickCoastLines, "a gentle flick stays gentle on the wheel path too").toBeLessThanOrEqual(
        6 * metrics.viewportRows,
      );
      expect(metrics.altFlickTotalLines).toBeGreaterThanOrEqual(3 * metrics.viewportRows);
      expect(wheels(t0).every((r) => r.button === 64)).toBe(true);
    });

    await step("alternate hard flick", async () => {
      reports.length = 0;
      const t0 = Date.now();
      await armTouchProbe();
      // Same whip as the normal path — downward into history = wheel-up reports.
      await touchDragTimed(cdp, column, y + height * 0.2, y + height * 0.95, 4, 30, 5, 0, 0.9);
      await readTouchProbe("altHardFlick");
      const releaseAt = Date.now();
      await settledReportCount(reports);
      metrics.altHardFlickTotalLines = wheels(t0).length;
      metrics.altHardFlickCoastLines = wheels(releaseAt + 40).length;
      expect(
        metrics.altHardFlickTotalLines,
        "the wheel path must carry the same scaled momentum — >= 10 viewports of reports",
      ).toBeGreaterThanOrEqual(10 * metrics.viewportRows);
      expect(metrics.altHardFlickCoastLines).toBeGreaterThan(metrics.altFlickCoastLines);
      expect(wheels(t0).every((r) => r.button === 64)).toBe(true);
    });

    await step("alternate tap-to-stop", async () => {
      reports.length = 0;
      await touchDragTimed(cdp, column, y + height * 0.3, y + height * 0.8, 4, 25, 5, 0, 0.6, 50);
      await new Promise((resolve) => setTimeout(resolve, 150));
      await touchPressAndHold(cdp, column, y + height * 0.5, 200);
      const held = wheels().length;
      await new Promise((resolve) => setTimeout(resolve, 150));
      const heldLater = wheels().length;
      await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
      metrics.altTapToStopReportsDuringHold = heldLater - held;
      expect(heldLater, "a finger landing mid-coast must stop the report stream").toBe(held);
    });

    await step("alternate tap", async () => {
      reports.length = 0;
      await touchTap(cdp, column, y + height * 0.5);
      await expect
        .poll(
          () =>
            reports.some((r) => r.button === 0 && !r.release) && reports.some((r) => r.button === 0 && r.release),
          { message: "a tap on the alternate screen must still click through" },
        )
        .toBe(true);
      metrics.altTapReports = reports.length;
    });

    await step("alternate app exit mid-coast", async () => {
      // The app can leave the alternate screen mid-coast — e.g. in response to
      // one of our own reports: its ?1049l rides an ordinary PTY frame, and the
      // buffer the gesture was emitting wheel events into is suddenly gone. The
      // momentum must die with it, not pour into the restored normal buffer.
      await p.keyboard.press("Control+c");
      await p.keyboard.type("(sleep 1.2; printf '\\033[?1049l') & stty -echo -icanon; cat > /dev/null");
      await p.keyboard.press("Enter");
      reports.length = 0;
      const t0 = Date.now();
      await touchDragTimed(cdp, column, y + height * 0.2, y + height * 0.95, 4, 30, 5, 0, 0.9);
      await expect(host, "the timed rmcup lands mid-coast and restores the seeded screen").toContainText(
        "fast-scroll-",
        { timeout: 6_000 },
      );
      metrics.altExitMidCoastReports = wheels(t0).length;
      // The restored buffer re-renders once as the shell prompt returns; after
      // that only a still-running coast could move the view — history-ward, the
      // direction this flick drove. A drop means momentum outlived its buffer.
      const afterSwitch = await scrollTop();
      await new Promise((resolve) => setTimeout(resolve, 1500));
      const later = await scrollTop();
      metrics.altExitMidCoastDriftPx = afterSwitch - later;
      expect(metrics.altExitMidCoastDriftPx, "momentum must die with the alternate buffer").toBeLessThanOrEqual(0);
    });
  } finally {
    await testInfo.attach("scroll-metrics", {
      body: JSON.stringify({ metrics, failures }, null, 2),
      contentType: "application/json",
    });
    console.log(`#5020 metrics: ${JSON.stringify(metrics)}`);
    if (failures.length > 0) {
      console.log(`#5020 step failures: ${failures.join(" | ")}`);
    }
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
  }
  expect(failures, "every measured step above must hold").toEqual([]);
});

test("#2849 mobile: a long press copies the token under the finger", REAL_FIXTURE, async ({ browser }) => {
  // The same phone-shaped, really-touch-emulated context as #2682 — and the same
  // reason for it. Nothing here can be proved from a desktop window: what is being
  // asserted is that a gesture with NO modifier key reaches the system clipboard.
  const ctx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    hasTouch: true,
    isMobile: true,
    permissions: ["clipboard-read", "clipboard-write"],
  });
  const p = await ctx.newPage();
  const cdp = await ctx.newCDPSession(p);
  const inputPayloads: number[][] = [];

  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    await p.locator(".af-nav-toggle").click();
    await row(p, SESSION_B).click();
    await expect(p.locator(".af-app")).toHaveClass(/af-session-first/);
    await resetToAgentTab(p);
    await createTerminalTab(p);
    await expect(p.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal", { timeout: 30_000 });
    const host = await typeableShellTab(p);
    const selection = host.locator(".xterm-selection > div");

    // A token carrying the punctuation that makes a terminal word worth copying
    // whole — a path, a dash, a dot — printed FIRST on its line, with a second word
    // after it. Starting at column 0 means the press needs no cell arithmetic (the
    // row's own left edge is that cell), and the trailing word is what makes the
    // word-vs-line assertions below actually discriminate.
    const TOKEN = "/srv/af-2849.log";
    const TRAILER = "ready";
    await p.keyboard.type(`printf '%s %s\\n' ${TOKEN} ${TRAILER}${LATE_OUTPUT}`);
    await p.keyboard.press("Enter");

    // The printf output's row, NOT the echoed command line above it, which holds the
    // same text after the prompt and exists before the command has even run.
    const tokenRow = outputRowStartingWith(host, `${TOKEN} ${TRAILER}`);
    await expect(tokenRow).toBeVisible({ timeout: 20_000 });
    const rowBox = await tokenRow.boundingBox();
    expect(rowBox, "the token's row must have geometry to press on").toBeTruthy();
    const { x, y, width, height } = rowBox as ElementBox;
    const pressY = y + height / 2;

    await p.evaluate(() => navigator.clipboard.writeText("af-2849-clipboard-untouched").catch(() => {}));
    inputPayloads.length = 0;
    // Record what the browser actually DELIVERS for a long press. Which events arrive,
    // and in what order, is the whole mechanism here — a copy wired to an event the
    // browser never sends looks identical from the outside to one that is never wired
    // at all, and both read as "the clipboard is untouched".
    await p.evaluate(() => {
      const w = window as unknown as { __afTouchLog: string[] };
      w.__afTouchLog = [];
      for (const type of ["touchstart", "touchmove", "touchend", "touchcancel", "contextmenu", "mousedown", "pointercancel"]) {
        document.addEventListener(type, () => w.__afTouchLog.push(`${type}@${Math.round(performance.now())}`), true);
      }
    });
    await touchLongPress(cdp, x + 2, pressY);
    const delivered = await p.evaluate(() => (window as unknown as { __afTouchLog: string[] }).__afTouchLog.join(" "));

    // Staged, so a red here says WHICH half broke. A selection proves the press was
    // recognised and resolved to a cell; the failure toast proves the copy ran and
    // both clipboard paths refused. Without these, "the clipboard still holds the
    // sentinel" is equally consistent with the gesture never firing at all.
    await expect(selection, "the press must resolve to a cell and paint a selection").not.toHaveCount(0);
    await expect(
      p.locator("[role=alert]", { hasText: "Copy failed" }),
      "the copy must not fall all the way through to the clipboard-unavailable toast",
    ).toHaveCount(0);

    // THE assertion: a finger, no keyboard, and the token is on the system clipboard.
    await expect
      .poll(async () => {
        const text = await p.evaluate(() => navigator.clipboard.readText());
        return {
          copiedToken: text.includes(TOKEN),
          excludedTrailer: !text.includes(TRAILER),
        };
      }, {
        message: `a long press must put the token under the finger on the system clipboard [delivered: ${delivered}]`,
      })
      .toEqual({ copiedToken: true, excludedTrailer: true });
    // The selection xterm paints is the only feedback this gesture has, so it must
    // survive the press rather than being cleared by the click that follows it.
    await expect(selection, "the copied token must stay visibly selected").not.toHaveCount(0);
    expect(inputPayloads, "a long press is not input — nothing may reach the PTY").toHaveLength(0);

    // A press on blank space past the end of a line falls back to the line itself,
    // which is how a whole command or error message gets copied.
    await p.evaluate(() => navigator.clipboard.writeText("af-2849-clipboard-untouched").catch(() => {}));
    await touchLongPress(cdp, x + width - 2, pressY);
    await expect
      .poll(() => p.evaluate(() => navigator.clipboard.readText()), {
        message: "a press past the end of a line must copy the line",
      })
      .toContain(TRAILER);

    // A token WIDER THAN THE SCREEN, which on a ~40-column phone is the normal shape
    // of the URLs and paths this gesture exists for. It soft-wraps onto a second
    // buffer row, and a scan that stopped at the row edge would copy a fragment and
    // look like it had worked.
    const LONG = `/srv/af-2849/${"wrapped-".repeat(6)}end`;
    await p.keyboard.type(`printf '%s\\n' ${LONG}${LATE_OUTPUT}`);
    await p.keyboard.press("Enter");
    const wrappedRow = outputRowStartingWith(host, "/srv/af-2849/wrapped-");
    await expect(wrappedRow).toBeVisible({ timeout: 20_000 });
    // …and ALL of it, both rows. The first row can paint before the PTY delivers the
    // rest, and a press then reads a token that really does end at the screen edge —
    // correctly, since nothing more exists yet. The echo already holds LONG once, so the
    // output is the second occurrence.
    await expect
      .poll(async () => ((await host.textContent()) ?? "").split(LONG).length - 1, {
        message: "the wrapped token's output must have arrived whole before it is pressed",
        timeout: 20_000,
      })
      .toBeGreaterThanOrEqual(2);
    const wrappedBox = (await wrappedRow.boundingBox()) as ElementBox;
    await p.evaluate(() => navigator.clipboard.writeText("af-2849-clipboard-untouched").catch(() => {}));
    await touchLongPress(cdp, wrappedBox.x + 2, wrappedBox.y + wrappedBox.height / 2);
    await expect
      .poll(() => p.evaluate(() => navigator.clipboard.readText()), {
        message: "a token that wraps must be copied whole, not cut at the screen edge",
      })
      .toContain(LONG);

    // The selection appears while the finger is still down — that is the feedback the
    // gesture promises, and it is what the timer is for.
    //
    // What is deliberately NOT asserted here is that the clipboard stays untouched
    // until the lift. The write is made from whichever trusted event the browser
    // actually delivers, and in this browser a held touch produces a compatibility
    // mousedown rather than a touchend; pinning the write to one of them would be
    // asserting an implementation detail that varies by platform, and would race the
    // very path that makes the gesture work.
    await p.evaluate(() => navigator.clipboard.writeText("af-2849-clipboard-untouched").catch(() => {}));
    await touchPressAndHold(cdp, x + 2, pressY);
    await expect(selection, "the selection appears while the finger is still down").not.toHaveCount(0);
    await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    await expect
      .poll(() => p.evaluate(() => navigator.clipboard.readText()), { message: "the completed gesture copies the token" })
      .toContain(TOKEN);

    // A press the timer ALREADY recognised, which the finger then turns into a
    // scroll. The copy is staged at that point, so without discarding it the lift
    // would overwrite the clipboard with a token the user has since scrolled away
    // from — a slow-starting scroll that silently steals the clipboard.
    await p.evaluate(() => navigator.clipboard.writeText("af-2849-clipboard-untouched").catch(() => {}));
    await p.evaluate(() => ((window as unknown as { __afTouchLog: string[] }).__afTouchLog = []));
    await touchPressAndHold(cdp, x + 2, pressY);
    await expect(selection, "the press is recognised before the finger moves").not.toHaveCount(0);
    for (const step of [10, 40, 90]) {
      await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x: x + 2, y: pressY + step }] });
    }
    await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    const scrolledAway = await p.evaluate(() => (window as unknown as { __afTouchLog: string[] }).__afTouchLog.join(" "));
    expect(
      await p.evaluate(() => navigator.clipboard.readText()),
      `a press that turns into a scroll must not copy on lift [delivered: ${scrolledAway}]`,
    ).toContain("untouched");
    await expect(
      selection,
      `…and must not leave a selection promising it did [delivered: ${scrolledAway}]`,
    ).toHaveCount(0);

    // …and the gesture that is NOT a press still is not one. A drag from the same
    // spot scrolls (#2682) and copies nothing, so the two cannot be confused.
    await p.evaluate(() => navigator.clipboard.writeText("af-2849-clipboard-untouched").catch(() => {}));
    const screenBox = await host.locator(".xterm-screen").boundingBox();
    const box = screenBox as ElementBox;
    await touchDrag(cdp, box.x + box.width / 2, box.y + box.height * 0.3, box.y + box.height * 0.8);
    expect(
      await p.evaluate(() => navigator.clipboard.readText()),
      "a drag is a scroll, not a copy — it must leave the clipboard alone",
    ).toContain("untouched");
  } finally {
    try {
      await resetToAgentTab(p);
    } finally {
      await ctx.close();
    }
  }
});

test("#2899 mobile: a finger long-presses a tab and drags it to REORDER — and a tap/scroll does not", REAL_FIXTURE, async ({
  browser,
}) => {
  // Reordering a tab (and dragging one onto a pane to split) were HTML5 drag-and-drop
  // only, which does not start from a finger: every tab advertised draggable=true on a
  // phone and the gesture was silently declined. This drives the real thing.
  //
  // Trusted touch through CDP, for the reason #2682 documents: a synthesized
  // PointerEvent would prove only that our listeners ran. A real touchStart is what
  // makes Chromium produce the pointerType "touch" pointerdown — and, just as
  // importantly, what makes it decide whether the gesture is a scroll.
  //
  // The tabs are created OUT OF BAND with distinct names on purpose. tabLabel renders
  // every Shell tab as "Terminal", so a bar built from two shell tabs cannot show a
  // reorder at all — the label list is identical before and after, and the assertion
  // could never pass however well the product worked (Codex on #2901). Named process
  // tabs are the only way this test can observe the thing it claims to.
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const first = "drag-2899-one";
  const second = "drag-2899-two";

  const ctx = await browser.newContext({
    viewport: { width: 390, height: 844 },
    deviceScaleFactor: 3,
    hasTouch: true,
    isMobile: true,
  });
  const p = await ctx.newPage();
  const cdp = await ctx.newCDPSession(p);
  let created = false;

  /** Tab labels left to right — the order the reorder has to change. */
  const labels = async (): Promise<string[]> =>
    (await p.locator(".af-tabbar .af-tab .af-tab-label").allInnerTexts()).map((t) => t.trim());

  /** The center of a tab, AFTER bringing it into view. At 390px the tabs plus the
   *  new-tab control overflow the bar, so an off-screen tab's box is a coordinate no
   *  finger could ever land on. */
  const centerOf = async (name: string): Promise<{ x: number; y: number }> => {
    await openSessionActions(p);
    const tab = p.locator(".af-tabbar .af-tab", { hasText: name });
    await tab.scrollIntoViewIfNeeded();
    const box = await tab.boundingBox();
    expect(box, `tab ${name} must have on-screen geometry to touch`).toBeTruthy();
    const b = box as { x: number; y: number; width: number; height: number };
    return { x: b.x + b.width / 2, y: b.y + b.height / 2 };
  };

  try {
    await openTokenless(p);
    // At 390px the rail is a drawer, so a row is not clickable until it is opened
    // (Codex on #2901). The hamburger is the same control the mobile tests use.
    await p.locator(".af-nav-toggle").click();
    await row(p, SESSION_B).click();
    await expect(p.locator(".af-app")).toHaveClass(/af-session-first/);
    await resetToAgentTab(p);

    af("sessions", "tab-create", SESSION_B, "--command", "bash", "--name", first);
    af("sessions", "tab-create", SESSION_B, "--command", "bash", "--name", second);
    created = true;
    // Wait for the DAEMON's tabs to reach the bar: tab-create returns before the event
    // has been published and repainted, so reading geometry any earlier can measure a
    // bar that holds fewer tabs than the test needs (Codex on #2901).
    await expect(p.locator(".af-tabbar .af-tab", { hasText: first })).toHaveCount(1, { timeout: 20_000 });
    await expect(p.locator(".af-tabbar .af-tab", { hasText: second })).toHaveCount(1, { timeout: 20_000 });
    const before = await labels();
    expect(before.filter((l) => l === first || l === second), "both named tabs must be in the bar").toHaveLength(2);

    const insert = p.locator(".af-tab-insert");

    // --- the capability: a settled long press picks the tab up, dragging moves it ---
    const from = await centerOf(second);
    await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: from.x, y: from.y }] });
    // The insertion indicator appearing IS the pick-up: nothing else shows it, and it
    // is the same indicator the mouse drag uses.
    await expect(insert, "a settled long press must pick the tab up").toBeVisible({ timeout: 6_000 });
    const onto = await centerOf(first);
    for (let step = 1; step <= 8; step++) {
      await cdp.send("Input.dispatchTouchEvent", {
        type: "touchMove",
        touchPoints: [{ x: from.x + ((onto.x - 2 - from.x) * step) / 8, y: from.y }],
      });
    }
    await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });

    // The two named tabs must swap: distinguishable labels are what makes this
    // observable at all.
    await expect
      .poll(
        async () => (await labels()).filter((l) => l === first || l === second).join(","),
        { message: "a long-press drag must reorder the tab, as a mouse drag does", timeout: 15_000 },
      )
      .toBe(`${second},${first}`);
    const after = await labels();
    expect(after.slice().sort(), "a reorder moves tabs, it does not add or drop any").toEqual(before.slice().sort());
    expect(after[0], "the agent tab is pinned first through any reorder").toBe(before[0]);

    // --- and the two gestures it must NOT steal -------------------------------------
    const order = await labels();

    // A TAP stays a tap: it selects the tab, and must never reorder.
    const tapAt = await centerOf(second);
    await touchTap(cdp, tapAt.x, tapAt.y);
    await expect(insert, "a tap must not pick a tab up").toBeHidden({ timeout: 2_000 });
    expect(await labels(), "a tap must not reorder").toEqual(order);

    // A SCROLL stays a scroll — the bar is horizontally scrollable when tabs overflow,
    // and a pick-up suspends that, so a false pick-up would strand it. Travel past slop
    // and THEN hold well past the pick-up threshold: this is the exact gesture that
    // would wrongly pick a tab up if movement did not disqualify a press for good.
    const scrollFrom = await centerOf(second);
    await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x: scrollFrom.x, y: scrollFrom.y }] });
    for (let step = 1; step <= 6; step++) {
      await cdp.send("Input.dispatchTouchEvent", {
        type: "touchMove",
        touchPoints: [{ x: scrollFrom.x - step * 8, y: scrollFrom.y }],
      });
    }
    await p.waitForTimeout(900); // outlast holdMs while still down
    await expect(insert, "a scrolling finger must never pick a tab up").toBeHidden({ timeout: 2_000 });
    await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
    expect(await labels(), "scrolling the bar must not reorder").toEqual(order);
  } finally {
    if (created) {
      for (const name of [first, second]) {
        try {
          af("sessions", "tab-delete", SESSION_B, "--name", name);
        } catch {
          // best effort: the assertions above are the subject, not the cleanup
        }
      }
    }
    await ctx.close();
    await row(page, SESSION_A).click();
    await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  }
});

test("the #1694 keyboard model: j/k navigate, Enter attaches, ctrl+] returns to rail", REAL_FIXTURE, async () => {
  // Attach to A HERE rather than inheriting terminal mode from the previous flow
  // (#2816). Inheriting made this test fail whenever its predecessor did: a failure
  // makes Playwright discard the worker and re-run beforeAll with a fresh page, so
  // the attachment this test opened on simply was not there, and the keyboard model
  // was reported broken when only the setup was missing. attachToSettledRow also
  // waits out the transient Lost window (#2813) that had this same assertion timing
  // out against a row still churning liveness.
  await attachToSettledRow(page, SESSION_A);

  // ctrl+] is the one KEYBOARD hatch back to the rail (#2517, mirroring the TUI's
  // tea.KeyCtrlCloseBracket) — no stray byte leaks to the PTY. Escape is no longer a
  // detach (it interrupts the agent); the dedicated interrupt-forwarding test below
  // proves that on the PTY.
  await page.keyboard.press("Control+]");
  await expect(page.locator(".af-app.af-kb-rail")).toBeVisible();
  await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);

  // j moves the selection off A to the next row; the terminal is NOT stolen — j/k
  // always navigate the rail in nav mode. (Pre-#1693 j/k silently fed the agent.)
  await page.mouse.move(0, 0);
  await page.keyboard.press("j");
  await expect(row(page, SESSION_A)).not.toHaveClass(/af-row-selected/);
  await expect(row(page, SESSION_A).locator(".af-row-actions")).toHaveCSS("opacity", "0");
  const movedTo = page.locator(".af-rail-list .af-row.af-row-selected");
  await expect(movedTo).toHaveCount(1);
  await expect(movedTo.locator(".af-row-actions")).toHaveCSS("opacity", "1");
  await expect(
    page.locator(".af-rail-list .af-row:not(:has(.af-row-actions))"),
    "every rail row must reserve the quiet action slot (#2893: no sampled count)",
  ).toHaveCount(0);
  await expect(page.locator(".af-app.af-kb-rail")).toBeVisible();

  // k moves back up to A — j/k are symmetric rail navigation.
  await page.keyboard.press("k");
  await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);

  // Enter attaches the selected row and hands the keyboard to its terminal.
  await page.keyboard.press("Enter");
  await expect(page.locator(".af-app.af-kb-terminal")).toBeVisible();

  // ctrl+] detaches back to the rail, completing the round trip.
  await page.keyboard.press("Control+]");
  await expect(page.locator(".af-app.af-kb-rail")).toBeVisible();
});

test("#2517: Escape interrupts the agent (forwards down the PTY) and never detaches; ctrl+] detaches without leaking", REAL_FIXTURE, async ({
  browser,
}) => {
  // The bug: Escape is the agents' interrupt key (#2070), but the web consumed it as a
  // detach so a running agent could never be interrupted. Proof on the REAL browser +
  // PTY: with the terminal focused, Escape emits exactly one OpInput carrying the ESC
  // byte (0x1b) and the keyboard STAYS in terminal mode; ctrl+] is the detach and never
  // reaches the PTY.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  const inputPayloads: number[][] = [];
  p.on("websocket", (ws) => {
    if (!ws.url().includes("/v1/sessions/") || !ws.url().includes("/stream")) {
      return;
    }
    ws.on("framesent", ({ payload }) => {
      const raw = typeof payload === "string" ? new TextEncoder().encode(payload) : new Uint8Array(payload);
      const frame = decode(raw);
      if (frame.op === Op.Input) {
        inputPayloads.push(Array.from(frame.data));
      }
    });
  });

  try {
    await openTokenless(p);
    await row(p, SESSION_A).click();
    await expect(p.locator(".af-term-host .xterm")).toBeVisible();
    await expect(p.locator(".af-main")).toHaveAttribute("data-term-status", "open");
    await expect(p.locator(".af-app.af-kb-terminal")).toBeVisible();

    // Escape FORWARDS to the agent as its interrupt, exactly like every other key.
    inputPayloads.length = 0;
    await p.keyboard.press("Escape");
    await expect
      .poll(() => ({ count: inputPayloads.length, bytes: inputPayloads[0] ?? [] }), {
        message: "Escape must reach the agent as the ESC byte (0x1b)",
      })
      .toEqual({ count: 1, bytes: [0x1b] });
    await expect(
      p.locator(".af-app.af-kb-terminal"),
      "Escape must NOT detach — focus stays in the terminal so the user can keep driving the agent",
    ).toBeVisible();

    // ctrl+] is the sole keyboard detach; it is consumed by the app and never leaks a
    // byte into the PTY.
    inputPayloads.length = 0;
    await p.keyboard.press("Control+]");
    await expect(p.locator(".af-app.af-kb-rail"), "ctrl+] detaches back to the rail").toBeVisible();
    await expect(row(p, SESSION_A)).toHaveClass(/af-row-selected/);
    expect(inputPayloads, "the ctrl+] detach chord must not reach the agent").toEqual([]);
  } finally {
    await ctx.close();
  }
});

test("#3626: the tasks list marks a task that has stopped firing, and says how far behind", REAL_FIXTURE, async () => {
  // The web is the surface the #2212 owner — a box whose owner never opens the
  // TUI — actually opens, and before this it was the one showing none of #3623:
  // an enabled task dark for a month read exactly like a healthy one.
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const tasks = page.locator(".af-tasks");
  await expect(tasks).toBeVisible();

  const overdue = tasks.locator(".af-task-row", { hasText: OVERDUE_TASK });
  await expect(overdue).toHaveCount(1);

  // The MARK, on the row you are not scrolling to — the enabled tick is replaced
  // rather than a column added, as the rail does it.
  const mark = overdue.locator(".af-task-enabled.af-task-warn");
  await expect(mark).toHaveCount(1);
  // Hidden from assistive tech: the glyph is there to survive visual clipping,
  // and CSS ellipsis does not clip the accessibility tree — labelling it with the
  // same summary the row already shows announced the verdict twice (#3626
  // review). The words below are what a screen reader gets.
  await expect(mark).toHaveAttribute("aria-hidden", "true");

  // The DETAIL, in the row, in the rail's own words. The count is whatever the
  // daemon derived from a month of a daily schedule, so the assertion is on the
  // shape rather than on a number the harness would have to keep in step. (Daily,
  // and at an hour computed half a day out from setup: a fixture armed on a real
  // daemon for the whole suite would otherwise FIRE mid-run, clear its own overdue
  // verdict, and fail this by wall-clock luck — see the seeding script.)
  await expect(overdue.locator(".af-task-health")).toHaveText(/^overdue · missed \d+\+?$/);

  // A static glyph and nothing else: no animation anywhere on the marked row
  // (#1766 — state reads from a glyph in this app).
  const animated = await overdue.evaluate((row) =>
    Array.from(row.querySelectorAll("*")).filter((el) => {
      const s = getComputedStyle(el);
      return s.animationName !== "none" || (s.transitionDuration !== "0s" && s.transitionProperty !== "none");
    }).length,
  );
  expect(animated).toBe(0);

  // And the healthy seeded task in the same list carries neither, which is what
  // makes the mark mean something.
  const healthy = tasks.locator(".af-task-row", { hasText: SEEDED_TASK });
  await expect(healthy).toHaveCount(1);
  await expect(healthy.locator(".af-task-enabled.af-task-warn")).toHaveCount(0);
  await expect(healthy.locator(".af-task-health")).toHaveCount(0);

  await page.locator('.af-viewtab[data-view="sessions"]').click();
});

test("the #1694 keyboard model: [ / ] cycle the top-level view (sessions → tasks → config)", REAL_FIXTURE, async () => {
  // Establish rail mode on the sessions view rather than inheriting it from the
  // previous flow (#2816) — same reasoning as the j/k test above: an inherited
  // precondition turns a predecessor's failure into this test's failure.
  await ensureRailOnSessions(page);

  // [ / ] cycle the top-level view; they fire in rail mode only (a modal or focused
  // terminal would swallow them). In rail mode the active element is document.body, so
  // the document-level capture-phase keydown listener (index.ts) handles the press. The
  // Projects view is gone (redesign PR2); the config view joins the cycle with the
  // config editor.
  const active = (view: string) =>
    expect(page.locator(`.af-viewtab[data-view="${view}"]`)).toHaveClass(/af-viewtab-active/);
  await active("sessions");
  // ] advances sessions -> tasks -> config, then wraps config -> sessions.
  await page.keyboard.press("]");
  await active("tasks");
  await page.keyboard.press("]");
  await active("config");
  await page.keyboard.press("]");
  await active("sessions");
  // [ steps the other way, wrapping sessions -> config, and back to the start view so
  // the following rail-driven flows still see the sessions rail.
  await page.keyboard.press("[");
  await active("config");
  await page.keyboard.press("[");
  await active("tasks");
  await page.keyboard.press("[");
  await active("sessions");
  await expect(page.locator(".af-rail-list")).toBeVisible();
});

test("config: the editor renders from the manifest and writes through the real path", REAL_FIXTURE, async () => {
  // The config view is rendered entirely from GetConfig (the config manifest zipped
  // with live values) — the bundle carries no key list of its own. This drives the
  // real daemon against the container's throwaway AF home, so the write goes through
  // config.SetGlobalConfigValue: the same validated, file-locked, atomic path
  // `af config set` uses.
  await page.locator('.af-viewtab[data-view="config"]').click();
  const pane = page.locator(".af-config");
  await expect(pane).toBeVisible();

  // A tier-1 key the manifest always carries, with its purpose line.
  const row = pane.locator('.af-config-row[data-key="default_program"]');
  await expect(row).toBeVisible();
  await expect(row.locator(".af-config-purpose")).not.toBeEmpty();

  // The advanced tier folds until asked for, so the handful of keys that matter
  // are not buried under twenty.
  await expect(pane.locator('.af-config-row[data-key="daemon_poll_interval"]')).toHaveCount(0);
  await pane.locator(".af-config-toggle").click();
  await expect(pane.locator('.af-config-row[data-key="daemon_poll_interval"]')).toBeVisible();

  // An enumerated key renders a picker built from the manifest's own enum.
  const channel = pane.locator('.af-config-row[data-key="update_channel"] select');
  await expect(channel).toBeVisible();
  await channel.selectOption("preview");

  // The notice is PER-KEY (#2480): it states when THIS key takes effect, not one
  // canned sentence. The echo names what was written; each per-key notice below is
  // asserted right after its edit, because only the last-edited row shows a notice
  // (config.ts renders it only where status.key === row key).
  //
  // update_channel is CLIENT-SIDE — the daemon never reads it — so the notice points
  // at the next af launch and must NEVER imply a running daemon did anything. The old
  // notice said "af daemon restart" (the sentence #2480 removes); its generic
  // replacement wrongly claimed "a running daemon applies most changes right away"
  // for this daemon-independent key. Both are the lie this asserts against.
  await expect(pane.locator('.af-config-row[data-key="update_channel"] .af-config-echo')).toHaveText(
    /set update_channel = preview/,
  );
  const channelNotice = pane.locator('.af-config-row[data-key="update_channel"] .af-config-notice');
  await expect(channelNotice).toContainText("next time you launch af");
  await expect(channelNotice).not.toContainText("daemon");

  // A key the running daemon applies in place says so — "using the new value now" —
  // not "restart to apply". This pane writes through a REAL daemon shared with every
  // test below, so the applied-live key it exercises must touch a subsystem NONE of
  // them drive. log_max_backups reconfigures log rotation and nothing else — no
  // session create reads it, no tab reads it, no liveness poll reads it — so setting
  // it is invisible to the rest of the suite. (default_program would hang later
  // creates on an unavailable agent; vscode_server_binary would hang the VS Code tab
  // test #2077 — both are applied-live but NOT inert, which is the trap here.)
  const backups = pane.locator('.af-config-row[data-key="log_max_backups"] input');
  await expect(backups).toBeVisible();
  await backups.fill("7");
  await backups.press("Enter");
  await expect(pane.locator('.af-config-row[data-key="log_max_backups"] .af-config-echo')).toHaveText(
    /set log_max_backups = 7/,
  );
  await expect(pane.locator('.af-config-row[data-key="log_max_backups"] .af-config-notice')).toContainText(
    "using the new value now",
  );

  // NB: this pane shares ONE real daemon with every test below, so it must not
  // write a network listener key. Since #2480 PR2 those apply live — listen_addr
  // would REBIND this very daemon's listener out from under the selftest, and
  // require_token would change its auth posture — so the live-read + rebind
  // behavior is pinned in Go (daemon/listener_reload_test.go), not here. The two
  // notice classes exercised above (client-side, applied-live) are what the web
  // surface must render, and they touch only inert keys.

  // Enter on an UNTOUCHED field must do nothing. The Save button is disabled
  // there, and Enter has to honor the same gate: a no-op write would still echo
  // and still raise an effect notice, telling the user something took effect when
  // they changed nothing.
  const branch = pane.locator('.af-config-row[data-key="branch_prefix"]');
  await expect(branch.locator("button.af-config-save")).toBeDisabled();
  await branch.locator("input").press("Enter");
  await expect(branch.locator(".af-config-echo")).toHaveCount(0);

  // #3345 removes the read-only manifest class completely. These seven rows
  // formerly carried the immutable marker: the retired theme key and the
  // removed root-agent keys (#8247) render no row at all, and each of the rest
  // now gets a real field whose save traverses SetConfigValue ->
  // SetGlobalConfigValue -> ApplyConfig. Read the server's value back after
  // every save: an echo alone would prove only that the POST returned, not
  // that the refreshed pane can round-trip the result.
  await expect(pane.locator(".af-config-readonly")).toHaveCount(0);

  const editJSON = async (key: string, change: (current: any) => any): Promise<void> => {
    const structuredRow = pane.locator(`.af-config-row[data-key="${key}"]`);
    const input = structuredRow.locator("input");
    await expect(input).toBeVisible();
    const next = change(JSON.parse(await input.inputValue()));
    await input.fill(JSON.stringify(next));
    await input.press("Enter");
    await expect(structuredRow.locator(".af-config-echo")).toHaveText(new RegExp(`^set ${key} = `));
    await expect
      .poll(async () => JSON.parse(await structuredRow.locator("input").inputValue()))
      .toEqual(next);
  };

  await expect(pane.locator('.af-config-row[data-key="theme"]')).toHaveCount(0);
  // The removed root-agent keys decode as inert settings on disk — they are
  // not rows the manifest can offer, exactly like the retired theme key.
  await expect(pane.locator('.af-config-row[data-key="root_agents"]')).toHaveCount(0);
  await expect(pane.locator('.af-config-row[data-key="root_agent"]')).toHaveCount(0);
  await editJSON("program_overrides", (value) => ({ ...value, devin: "devin --web-config-selftest" }));
  await editJSON("session_env_passthrough", (value) => [...value, "AF_WEB_CONFIG_SELFTEST"]);
  await editJSON("limit_patterns", (value) => ({ ...value, devin: "AF_WEB_CONFIG_LIMIT" }));
  await editJSON("keys", (value) => ({ ...value, quit: "Q" }));

  // Back to the sessions view for the flows that follow.
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await expect(page.locator(".af-rail-list")).toBeVisible();
});

test("config: a refresh landing mid-edit preserves focus, caret, and later typing (#4244)", REAL_FIXTURE, async ({ browser }) => {
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    // Entering Config starts independent config + account reads. Let both settle
    // so the delayed checkbox response below is the one rebuild under test.
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // Hold an unrelated save response so its rebuild lands only after this field
    // has become the active edit. The daemon is not mutated: the intercepted reply
    // is enough to drive configStatus and the same ConfigPane.update/render path.
    await pane.locator('.af-config-row[data-key="auto_update"] input').click();
    await saveStarted;

    const field = pane.locator('.af-config-row[data-key="network.listen_addr"] input');
    await field.evaluate((input: HTMLInputElement) => {
      input.focus();
      input.value = "abcdef";
      input.dispatchEvent(new InputEvent("input", { bubbles: true, data: "abcdef", inputType: "insertText" }));
      input.setSelectionRange(3, 3);
    });

    releaseSave!();
    await expect(pane.locator('.af-config-row[data-key="auto_update"] .af-config-echo')).toBeVisible();
    await expect(field).toBeFocused();
    await expect.poll(() => field.evaluate((input: HTMLInputElement) => input.selectionStart)).toBe(3);

    // This is the user-visible contract: after the rebuild, typing still reaches
    // the replacement input at the preserved caret instead of falling onto body
    // and being discarded (or interpreted as a view shortcut).
    await p.keyboard.type("Z");
    await expect(field).toHaveValue("abcZdef");
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a same-key Enter-save keeps focus on the rebuilt field", REAL_FIXTURE, async ({ browser }) => {
  // The sibling of #4244. #4244 pins the UNRELATED-rebuild case: a different key's
  // save landing while a field is mid-edit. This pins the SAME-key case: the user
  // commits the field they are editing with Enter. Enter does not blur (config.ts
  // preventDefault()s it), so the input genuinely holds focus through the whole
  // save round-trip, and rerenderKeepingUserState's `wasEditing` is true coming in.
  // But update()'s close-on-save clears `this.editing` BEFORE the rerender, so the
  // `if (this.editing === e.key)` gate in renderControl no longer re-points
  // `editingInput` at the rebuilt input — `editingInput` stays null, the
  // `if (wasEditing && this.editingInput)` restoration branch no-ops, and focus
  // falls to <body>. The user's next keystrokes then become document shortcuts
  // (`[`/`]` cycle the view) or, for any other printable key, are silently
  // swallowed (decideKey returns {kind:"none"} without preventDefault for a
  // body-focused key in config view). The fix re-points editingInput for the
  // just-saved row so the existing restoration branch keeps focus on the rebuilt
  // input — without re-opening the edit.
  //
  // The route is intercepted, so the daemon is NOT mutated: network.listen_addr
  // applies live and would otherwise rebind this very daemon's listener. Only the
  // canned reply drives configStatus + ConfigPane.update/render.
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // network.listen_addr — a text row. Mark it dirty with a nonce the daemon does
    // not hold, set the caret at offset 3, then commit with Enter so the save is
    // for the SAME key the field is editing.
    const field = pane.locator('.af-config-row[data-key="network.listen_addr"] input');
    await field.evaluate((input: HTMLInputElement) => {
      input.focus();
      input.value = "abcdef";
      input.dispatchEvent(new InputEvent("input", { bubbles: true, data: "abcdef", inputType: "insertText" }));
      input.setSelectionRange(3, 3);
    });
    await field.press("Enter");
    await saveStarted;
    releaseSave!();

    // The echo proves configStatus drove ConfigPane.update (the close-on-save
    // clear + the rebuild ran), which is the exact path that dropped focus before.
    await expect(pane.locator('.af-config-row[data-key="network.listen_addr"] .af-config-echo')).toBeVisible();
    // RED without the fix: focus fell to <body> when the rebuilt input replaced the
    // focused one and the restoration gate no-oped on `this.editingInput === null`.
    await expect(field).toBeFocused();
    // The caret survived the rebuild — direct evidence the restoration branch
    // (the only site that re-applies setSelectionRange) drove the rebuilt input.
    await expect.poll(() => field.evaluate((input: HTMLInputElement) => input.selectionStart)).toBe(3);

    // Typing reaches the rebuilt input at the restored caret instead of falling
    // onto <body> (where it would be discarded or interpreted as a view shortcut).
    // The rebuilt input's value is the daemon's freshly re-read value, not the
    // nonce: the intercepted save did not mutate the daemon, so refreshConfig
    // repopulates the field from e.value and Z is inserted at the restored caret.
    await p.keyboard.type("Z");
    await expect.poll(() => field.evaluate((input: HTMLInputElement) => input.value)).toContain("Z");
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a Save-button click keeps focus on the rebuilt field", REAL_FIXTURE, async ({ browser }) => {
  // The Save-button sibling of the same-key Enter-save test above and the
  // checkbox/select/click-focused-text siblings below (#5531/#5562). A text row's
  // Save button (button.af-config-save) is the primary commit gesture, and clicking
  // it in Chromium focuses the button; its own commit() then rebuilds the pane and
  // detaches that focused button. The restoration ladder captured only
  // selects/checkbox/text inputs (focusedConfigControlKey) plus the typed-edit,
  // toggle, explain, and account controls — no rung named the Save button — so the
  // rebuild dropped focus to <body> and the user's next `[`/`]` cycled the top-level
  // view out of config (other printable keys were silently swallowed), the exact
  // body-focus hazard rerenderKeepingUserState's own header comment warns about.
  // The fix captures the row's key from its input's `aria-label` (the button itself
  // carries none) and re-locates the rebuilt row's input after the rebuild.
  //
  // The route is intercepted, so the daemon is NOT mutated: network.listen_addr
  // applies live and would otherwise rebind this very daemon's listener. Only the
  // canned reply drives configStatus + ConfigPane.update/render.
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    // Entering Config starts independent config + account reads. Let both settle
    // so the held save response below is the one rebuild under test.
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // network.listen_addr — a text row. Mark it dirty with a nonce the daemon does
    // not hold and place the caret at offset 3, then commit by clicking the row's
    // Save button. The click focuses the button and fires commit() → save, so the
    // save round-trip begins while the button — not the input — holds focus.
    const field = pane.locator('.af-config-row[data-key="network.listen_addr"] input');
    await field.evaluate((input: HTMLInputElement) => {
      input.focus();
      input.value = "abcdef";
      input.dispatchEvent(new InputEvent("input", { bubbles: true, data: "abcdef", inputType: "insertText" }));
      input.setSelectionRange(3, 3);
    });
    const save = pane.locator('.af-config-row[data-key="network.listen_addr"] .af-config-save');
    await save.click();
    await saveStarted;
    releaseSave!();

    // The echo proves configStatus drove ConfigPane.update (the close-on-save clear
    // + the rebuild ran) — the exact path that dropped focus before.
    await expect(pane.locator('.af-config-row[data-key="network.listen_addr"] .af-config-echo')).toBeVisible();
    // RED without the fix: the rebuilt input replaced the focused Save button and
    // the restoration ladder had no rung for it, so focus fell to <body>.
    await expect(field).toBeFocused();

    // Downstream contract — the user-visible symptom from the report: with focus
    // on a native INPUT the document-level keydown gate (isNativeControl) returns
    // early, so a bare `[` is NOT a view-cycle shortcut. RED without the fix: focus
    // on <body> let `[` cycle the view out from under the user mid-edit.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);

    // Typing reaches the rebuilt input at its restored focus instead of falling
    // onto <body> (where it would be discarded or interpreted as a view shortcut).
    await p.keyboard.type("Z");
    await expect.poll(() => field.evaluate((input: HTMLInputElement) => input.value)).toContain("Z");
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a Save-button commit via Tab then Enter keeps focus on the rebuilt field", REAL_FIXTURE, async ({ browser }) => {
  // The keyboard sibling of the Save-button click test above. The mouse gesture
  // focuses the button via click; the keyboard gesture Tabs onto it (the dirty
  // status span between the input and the Save button is not focusable, so Tab
  // lands directly on the Save button) and commits with Enter — the path the
  // report reproduced (Tab→Enter). Enter on a <button type=button> activates it
  // without moving focus, so the button genuinely holds focus through the save
  // round-trip, exactly as the click path does. Before the fix the same body-focus
  // hazard followed: the rebuild detached the focused button and the restoration
  // ladder had no rung for it.
  //
  // The route is intercepted, so the daemon is NOT mutated.
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    const field = pane.locator('.af-config-row[data-key="network.listen_addr"] input');
    await field.evaluate((input: HTMLInputElement) => {
      input.focus();
      input.value = "abcdef";
      input.dispatchEvent(new InputEvent("input", { bubbles: true, data: "abcdef", inputType: "insertText" }));
    });
    const save = pane.locator('.af-config-row[data-key="network.listen_addr"] .af-config-save');
    // Tab from the input onto the Save button — the keyboard gesture. Asserting
    // the button is focused first proves the precondition: the gesture genuinely
    // puts focus on the button, so the rebuild's focus loss is the thing under test
    // (not a Tab that never reached the button).
    await field.press("Tab");
    await expect(save).toBeFocused();
    // Enter activates the focused Save button (click) without moving focus, so
    // commit() fires while the button holds focus.
    await save.press("Enter");
    await saveStarted;
    releaseSave!();

    await expect(pane.locator('.af-config-row[data-key="network.listen_addr"] .af-config-echo')).toBeVisible();
    // RED without the fix: the rebuilt input replaced the focused Save button and
    // the restoration ladder had no rung for it, so focus fell to <body>.
    await expect(field).toBeFocused();

    // Downstream contract: with focus on a native INPUT the document-level keydown
    // gate (isNativeControl) returns early, so a bare `[` is NOT a view-cycle
    // shortcut. RED without the fix: focus on <body> let `[` cycle the view.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);

    await p.keyboard.type("Z");
    await expect.poll(() => field.evaluate((input: HTMLInputElement) => input.value)).toContain("Z");
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a checkbox save keeps focus on the rebuilt control", REAL_FIXTURE, async ({ browser }) => {
  // The checkbox sibling of the same-key Enter-save test above. A bool row commits
  // on `change` — toggling IS the edit — and the save round-trip rebuilds the whole
  // pane, so the focused checkbox is destroyed and replaced. The restoration
  // ladder only knew about `editingInput` (text rows), `advancedToggle`, and the
  // account fields, so a checkbox save dropped focus to <body>: the app's
  // document-level keydown gate then ran, and in config view the user's next
  // `[`/`]` cycled the top-level view (other keystrokes were silently swallowed) —
  // the exact body-focus hazard rerenderKeepingUserState's own comments describe.
  // The fix captures the focused checkbox's `aria-label` (the config key) before
  // the rebuild and re-locates its replacement afterward.
  //
  // The route is intercepted, so the daemon is NOT mutated.
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    // Entering Config starts independent config + account reads. Let both settle
    // so the held checkbox response below is the one rebuild under test.
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // auto_update is a core-tier bool row, visible without expanding advanced.
    // Clicking it focuses it and fires `change` → save.
    const box = pane.locator('.af-config-row[data-key="auto_update"] input');
    await box.click();
    await saveStarted;

    releaseSave!();
    // The echo proves configStatus drove ConfigPane.update (the rebuild ran) — the
    // exact path that dropped focus before.
    await expect(pane.locator('.af-config-row[data-key="auto_update"] .af-config-echo')).toBeVisible();
    // RED without the fix: the rebuilt checkbox replaced the focused one and the
    // restoration ladder had no branch for it, so focus fell to <body>.
    await expect(box).toBeFocused();

    // Downstream contract — the user-visible symptom from the report: with focus
    // on a native INPUT the document-level keydown gate (isNativeControl) returns
    // early, so a bare `[` is NOT a view-cycle shortcut. RED without the fix:
    // focus on <body> let `[` cycle the view out from under the user.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a select save keeps focus on the rebuilt control", REAL_FIXTURE, async ({ browser }) => {
  // The select sibling of the checkbox test above. An enumerated row commits on
  // `change` and the save round-trip rebuilds the pane, so the focused select is
  // destroyed and replaced. The restoration ladder had a branch for the
  // account-agent select but none for a per-key config select, so a select save
  // dropped focus to <body> and the user's next `[`/`]` cycled the view. The fix
  // captures the focused select's `aria-label` (the config key) before the rebuild
  // and re-locates its replacement afterward.
  //
  // The route is intercepted, so the daemon is NOT mutated.
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // update_channel is a core-tier enum row (stable | preview). Pick the option
    // the select does not already hold so `change` actually fires.
    const channel = pane.locator('.af-config-row[data-key="update_channel"] select');
    const current = await channel.evaluate((sel: HTMLSelectElement) => sel.value);
    const target = current === "stable" ? "preview" : "stable";
    // Focus the select first, mirroring the real gesture the bug report
    // reproduced ("clicking a config-row <select>, changing the option"): a mouse
    // click on the select focuses it and opens the dropdown, and Tabbing to it
    // focuses it the same way. Playwright's `selectOption` from a NON-focused
    // state dispatches the change event without transferring focus to the
    // select, so the element never holds DOM focus and the bug's "rebuild
    // destroys the focused select" scenario never materializes. Focus() first
    // makes the select genuinely hold focus at change time, exactly as a user's
    // own click-to-open or Tab would — so the assertion below proves the fix
    // catches the same focus loss the bug report observed.
    await channel.focus();
    await channel.selectOption(target);
    await saveStarted;

    releaseSave!();
    // The echo proves configStatus drove ConfigPane.update (the rebuild ran).
    await expect(pane.locator('.af-config-row[data-key="update_channel"] .af-config-echo')).toBeVisible();
    // RED without the fix: the rebuilt select replaced the focused one and the
    // restoration ladder had no branch for it, so focus fell to <body>.
    await expect(channel).toBeFocused();

    // Downstream contract: with focus on a native SELECT the document-level keydown
    // gate (isNativeControl) returns early, so a bare `[` is NOT a view-cycle
    // shortcut. RED without the fix: focus on <body> let `[` cycle the view.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a click-focused-but-untyped text field keeps focus across an unrelated rebuild", REAL_FIXTURE, async ({ browser }) => {
  // The text-input sibling of the #4244/checkbox/select family. #4244 types into
  // the field first, so the `input` event assigns `this.editingInput` and the
  // `wasEditing` branch (caret-preserving) restores focus. This test deliberately
  // SKIPS the `input` event: the user has only CLICKED into the field.
  // `editingInput` is therefore null (it is set only on the `input` event in
  // renderControl, i.e. once the user has typed), so `wasEditing` is false, and
  // before the fix the restoration ladder had no branch for a click-focused text
  // input — `focusedConfigControlKey` matched only checkbox/select — so the
  // rebuild detached the focused input and focus fell to <body>. The user's next
  // `[` then cycled the view out of config mid-edit, and any other printable key
  // was silently swallowed. The fix extends `focusedConfigControlKey` to
  // `type === "text"`, and because render() already sets `aria-label = e.key` on
  // every text input, the unchanged querySelector restore re-locates the rebuilt
  // input — exactly the path already used for checkbox/select. The `wasEditing`
  // check is first in the ladder, so a TYPED text row keeps the caret-preserving
  // branch; this branch only fires for the untyped, click-focused case.
  //
  // The route is intercepted, so the daemon is NOT mutated.
  const ctx = await browser.newContext();
  let releaseSave: (() => void) | undefined;
  try {
    const p = await ctx.newPage();
    let markSaveStarted!: () => void;
    const saveStarted = new Promise<void>((resolve) => { markSaveStarted = resolve; });
    const saveMayFinish = new Promise<void>((resolve) => { releaseSave = resolve; });
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      markSaveStarted();
      await saveMayFinish;
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    // Entering Config starts independent config + account reads. Let both settle
    // so the held checkbox response below is the one rebuild under test.
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // Hold an unrelated save response so its rebuild lands only after this field
    // has been click-focused. The daemon is not mutated: the intercepted reply is
    // enough to drive configStatus and the same ConfigPane.update/render path.
    await pane.locator('.af-config-row[data-key="auto_update"] input').click();
    await saveStarted;

    // Click-focus the text field WITHOUT typing. The #4244 sibling dispatches an
    // `input` event here (setting `editingInput`); this test deliberately does not,
    // so `wasEditing` is false and only the `focusedConfigControlKey` branch can
    // restore focus.
    const field = pane.locator('.af-config-row[data-key="network.listen_addr"] input');
    await field.click();
    // Place the caret at a NON-default position (the middle of the value) before
    // the rebuild lands. The `focusedConfigControlKey` branch must restore not only
    // focus but the caret, so the user's first keystroke lands where they clicked
    // rather than at the field's default selection. RED without the caret
    // preservation: focus comes back but at position 0 (the input's default), so
    // the next keystroke inserts at the start instead of where the user aimed.
    const fieldValue = await field.inputValue();
    const caretStart = Math.max(1, Math.floor(fieldValue.length / 2));
    await field.focus();
    await field.evaluate((el, start) => {
      const input = el as HTMLInputElement;
      input.setSelectionRange(start, start);
    }, caretStart);
    expect(await field.evaluate((el) => (el as HTMLInputElement).selectionStart)).toBe(caretStart);

    releaseSave!();
    // The echo proves configStatus drove ConfigPane.update (the rebuild ran) — the
    // exact path that dropped focus before.
    await expect(pane.locator('.af-config-row[data-key="auto_update"] .af-config-echo')).toBeVisible();
    // RED without the fix: the rebuilt input replaced the focused one and the
    // restoration ladder had no branch for a click-focused text field, so focus
    // fell to <body>.
    await expect(field).toBeFocused();
    // The caret survived the rebuild and is still where the user placed it — not
    // reset to the input's default. RED without the caret-preservation fix.
    expect(await field.evaluate((el) => (el as HTMLInputElement).selectionStart)).toBe(caretStart);
    expect(await field.evaluate((el) => (el as HTMLInputElement).selectionEnd)).toBe(caretStart);

    // Downstream contract — the user-visible symptom from the report: with focus
    // on a native INPUT the document-level keydown gate (isNativeControl) returns
    // early, so a bare `[` is NOT a view-cycle shortcut. RED without the fix:
    // focus on <body> let `[` cycle the view out from under the user mid-edit.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);
  } finally {
    releaseSave?.();
    await ctx.close().catch(() => {});
  }
});

test("config: a later save's status does not pull focus out of the field the user is in", REAL_FIXTURE, async ({ browser }) => {
  // The third case in this family, and the only one that moves focus to the WRONG
  // ROW rather than to <body>. Saves are serialized PER KEY (createKeyedQueue), and
  // config.test.ts pins that two keys have no ordering relationship — so key A's
  // response can land after key B's. By then the user is in B: B's own save closed
  // its field and handed focus back to the rebuilt input. A's status then drives
  // another ConfigPane.update/render, and a restoration that picked its row from
  // `status.key` would re-point `editingInput` at A and move focus — plus the caret
  // captured from B — into a field the user never opened, so the next keystroke
  // edits the wrong setting silently. Restoration reads the key that actually HELD
  // focus instead, so A's late status rebuilds the list without moving the user.
  //
  // Every SetConfigValue is intercepted, so the daemon is NOT mutated:
  // network.listen_addr applies live and would otherwise rebind this very daemon's
  // listener. Only the canned replies drive configStatus + ConfigPane.update.
  const ctx = await browser.newContext();
  const startResolvers = new Map<string, () => void>();
  const releaseResolvers = new Map<string, () => void>();
  const started = (key: string) => new Promise<void>((resolve) => startResolvers.set(key, resolve));
  const held = (key: string) => new Promise<void>((resolve) => releaseResolvers.set(key, resolve));
  const addrStarted = started("network.listen_addr");
  const prefixStarted = started("branch_prefix");
  const holds: Record<string, Promise<void>> = {
    "network.listen_addr": held("network.listen_addr"),
    branch_prefix: held("branch_prefix"),
  };
  const releaseAll = () => { for (const resolve of releaseResolvers.values()) resolve(); };
  try {
    const p = await ctx.newPage();
    await p.route("**/v1/SetConfigValue", async (route) => {
      const body = route.request().postDataJSON() as { key: string; value: string };
      startResolvers.get(body.key)?.();
      await holds[body.key];
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            result: { key: body.key, value: body.value, path: "/tmp/config.toml", requires_restart: false },
            restart_notice: "",
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);
    // branch_prefix is the only other text row without an enum, and it is advanced:
    // network.listen_addr is the single core-tier free-text key.
    await pane.locator(".af-config-toggle").click();
    const addr = pane.locator('.af-config-row[data-key="network.listen_addr"] input');
    const prefix = pane.locator('.af-config-row[data-key="branch_prefix"] input');
    await expect(prefix).toBeVisible();

    // A is committed first and its response is held, so it is still in flight when
    // B is committed — the overlap the per-key queue permits by design.
    await addr.evaluate((input: HTMLInputElement) => {
      input.focus();
      input.value = "127.0.0.1:9443";
      input.dispatchEvent(new InputEvent("input", { bubbles: true, data: "3", inputType: "insertText" }));
    });
    await addr.press("Enter");
    await addrStarted;

    await prefix.evaluate((input: HTMLInputElement) => {
      input.focus();
      input.value = "af-web-selftest/";
      input.dispatchEvent(new InputEvent("input", { bubbles: true, data: "/", inputType: "insertText" }));
    });
    await prefix.press("Enter");
    await prefixStarted;

    // B answers first: its save closes its own field and focus comes back to the
    // rebuilt input — the same-key behavior the sibling test above pins.
    releaseResolvers.get("branch_prefix")!();
    await expect(pane.locator('.af-config-row[data-key="branch_prefix"] .af-config-echo')).toBeVisible();
    await expect(prefix).toBeFocused();

    // A answers second. RED without the fix: `status.key` now names
    // network.listen_addr, so the restoration re-pointed editingInput at THAT row
    // and focus left branch_prefix for a field the user never opened.
    releaseResolvers.get("network.listen_addr")!();
    await expect(pane.locator('.af-config-row[data-key="network.listen_addr"] .af-config-echo')).toBeVisible();
    await expect(prefix).toBeFocused();
    await expect(addr).not.toBeFocused();

    // The user-visible contract behind the focus assertion: the next keystroke
    // edits the field they are in, and leaves the other one alone.
    const addrBefore = await addr.inputValue();
    await p.keyboard.type("x");
    await expect.poll(() => prefix.inputValue()).toMatch(/x$/);
    await expect(addr).toHaveValue(addrBefore);
  } finally {
    releaseAll();
    await ctx.close().catch(() => {});
  }
});

// typeIntoAssistantAndExpectEcho is the config assistant's live-output proof. The
// assistant runs the fake agent (`cat`), so a keystroke makes the full round trip —
// OpInput → daemon → tmux PTY → `cat` echo → /v1/config-assistant/stream → xterm — and
// the typed nonce, being unique and arriving after the briefing, is reliably visible.
// The startup marker is NOT usable here: the daemon pastes the config briefing on spawn
// (which `cat` echoes), scrolling the one-line marker out of the pane.
async function typeIntoAssistantAndExpectEcho(page: Page, nonce: string): Promise<void> {
  const term = page.locator(".af-assistant-term");
  await term.click(); // focus the xterm before typing
  await page.keyboard.type(nonce);
  await expect(term).toContainText(nonce, { timeout: 30_000 });
}

test("accounts: one Add account disclosure preserves a refused name and keyboard focus", REAL_FIXTURE, async ({ browser }) => {
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const add = p.locator(".af-account-disclosure summary");
    await expect(add).toHaveCount(1);
    await expect(p.locator(".af-accounts-register:visible")).toHaveCount(0);
    await add.focus();
    await p.keyboard.press("Enter");
    await p.getByLabel("Account agent", { exact: true }).selectOption("claude");
    const name = p.getByLabel("New claude account name", { exact: true });
    await name.fill("invalid/name");
    await name.press("Enter");
    await expect(p.locator(".af-accounts-register:visible [role=alert]")).toBeVisible();
    await expect(name).toHaveValue("invalid/name");
    await expect(name).toBeFocused();
    await name.fill("design-review-account");
    await name.press("Enter");
    await expect(name).toHaveValue("");
    await name.fill("next-account-draft");
    await p.locator(".af-config-toggle").click();
    await expect(name).toHaveValue("next-account-draft");
    await add.click();
    await expect(p.locator(".af-accounts-register:visible")).toHaveCount(0);
  } finally { await ctx.close(); }
});

test("accounts: a Register button keeps focus on the rebuilt button after a refused registration", REAL_FIXTURE, async ({ browser }) => {
  // The Accounts-section sibling of the Save-button focus test above (#6051). The
  // Register button (button.af-accounts-add) lives OUTSIDE `.af-config-list`, so the
  // Save-button rung (gated on `closest(".af-config-list")`) never matched it, and
  // the restoration ladder had no other rung for it either. Clicking Register in
  // Chromium focuses the button; the refusal reply's `.then`→`.catch` writes the
  // account status that rebuilds the pane, detaching the focused button — focus
  // fell to <body>, and the next `[`/`]` cycled the top-level view out of config
  // (the body-focus hazard rerenderKeepingUserState's own header comment warns
  // about). The Enter-on-the-input path is already covered by the disclosure-focus
  // test above; this covers the mouse-click path the ladder missed.
  //
  // The route is intercepted, so the daemon is NOT mutated: no real account is
  // created. The canned refusal drives setAccountStatus + ConfigPane.update/render.
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await p.route("**/v1/RegisterAccount", async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({ data: null, error: { message: "simulated registration refusal" } }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    // Entering Config starts independent config + account reads. Let both settle
    // so the refusal response below is the one rebuild under test.
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    const add = pane.locator(".af-account-disclosure summary");
    await add.click();
    await expect(pane.locator(".af-accounts-register:visible")).toHaveCount(1);
    await p.getByLabel("Account agent", { exact: true }).selectOption("claude");
    const name = p.getByLabel("New claude account name", { exact: true });
    await name.fill("focus-probe-account");
    // Commit by CLICKING the Register button (the Enter path is already covered).
    // The click focuses the button, so the button — not the input — holds focus
    // when the refusal-driven rebuild lands.
    const register = pane.locator(".af-accounts-register:visible .af-accounts-add");
    await register.click();

    // The refusal alert proves setAccountStatus drove ConfigPane.update (the
    // .catch wrote the refusal + the rebuild ran) — the exact path that dropped
    // focus to <body> before. The drafted name survives via the accounts-drafts
    // capture (readAccountDrafts/restoreAccountDrafts).
    await expect(pane.locator(".af-accounts-register:visible [role=alert]")).toBeVisible();
    await expect(name).toHaveValue("focus-probe-account");
    // RED without the fix: the rebuilt Register button replaced the focused one
    // and the restoration ladder had no rung for it, so focus fell to <body>.
    await expect(register).toBeFocused();

    // Downstream contract — the user-visible symptom from the report: with focus
    // on a native BUTTON the document-level keydown gate (isNativeControl) returns
    // early, so a bare `[` is NOT a view-cycle shortcut. RED without the fix: focus
    // on <body> let `[` cycle the view out from under the user mid-flow.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);
  } finally { await ctx.close().catch(() => {}); }
});

test("accounts: a Log in button keeps focus on the rebuilt button across its own status writes", REAL_FIXTURE, async ({ browser }) => {
  // The other Accounts-section sibling the focus ladder was missing. The Log in
  // button (button.af-accounts-login) is per-row, and its flow writes its "Starting
  // the … login…" status SYNCHRONOUSLY inside the click dispatch (index.ts
  // doOpenAccountLogin → setAccountStatus → store.set, whose listeners fire
  // synchronously — see store.ts), so the pane rebuild detaches the focused button
  // BEFORE the click returns. The `.then` then re-rebuilds on the outcome. Both
  // rebuilds ran while the button held focus and, with no matching rung, left focus
  // on <body>. The no-pane exit (finished=true) is the branch the report flags as
  // never masked by term.focus(): the outcome lands on the account's own row, not
  // behind an overlay, so nothing re-focuses anything afterwards — the honest
  // worst case for focus loss here.
  //
  // The route is intercepted, so the daemon spawns nothing: the canned no-pane
  // reply drives setAccountStatus + refreshAccounts + ConfigPane.update/render.
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await p.route("**/v1/AccountLogin", async (route) => {
      const body = route.request().postDataJSON() as { agent: string; name: string };
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            agent: body.agent,
            name: body.name,
            dir: "/tmp/af-accounts",
            program: `${body.agent} login`,
            session_name: "",
            socket_path: "",
            reused: false,
            finished: true,
            logged_in: false,
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    // An existing-account row carries the Log in button. The harness seeds at
    // least one account; click the first row's button. The locator is live, so it
    // re-queries the rebuilt row after every rerender.
    const row = pane.locator(".af-accounts-row[data-account]").first();
    await expect(row).toBeVisible();
    const login = row.locator(".af-accounts-login");
    await expect(login).toBeVisible();
    await login.click();

    // The synchronous "Starting…" rebuilt the pane during the click dispatch; the
    // no-pane finished status (logged_in=false → error → role=alert) then re-built
    // on the row, and refreshAccounts re-read (preserving this status) re-built
    // once more. The role=alert landing proves the outcome rebuild ran — the path
    // that left focus on <body> before. RED without the fix: the rebuilt Log in
    // button replaced the focused one and the ladder had no rung for it.
    await expect(row.locator("[role=alert]")).toBeVisible();
    await expect(login).toBeFocused();

    // Downstream contract — the user-visible symptom from the report: with focus
    // on a native BUTTON the document-level keydown gate returns early, so a bare
    // `[` is NOT a view-cycle shortcut. RED without the fix: focus on <body> let
    // `[` cycle the view out from under the user mid-flow.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);
  } finally { await ctx.close().catch(() => {}); }
});

test("accounts: a Register button keeps focus after a successful registration (the .then + refreshAccounts rebuilds)", REAL_FIXTURE, async ({ browser }) => {
  // The success sibling of the refusal test above. `doRegisterAccount`'s `.then`
  // (not `.catch`) is the other Register rebuild trigger: it writes a NON-ERROR
  // status, CLEARS the just-submitted name (registrationSucceeded in config.ts
  // update()), and re-reads the accounts (refreshAccounts) — a SECOND rebuild that
  // lands while the button still holds focus. Both rebuilds detached the focused
  // button and, with no rung, left focus on <body>; the report flags this path (no
  // overlay, no re-focus) as unmasked. The route is intercepted, so the daemon is
  // NOT mutated: the canned success drives setAccountStatus + refreshAccounts +
  // ConfigPane.update/render.
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await p.route("**/v1/RegisterAccount", async (route) => {
      const body = route.request().postDataJSON() as { agent: string; name: string };
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        body: JSON.stringify({
          data: {
            entry: {
              agent: body.agent,
              name: body.name,
              dir: `/tmp/af/accounts/${body.agent}/${body.name}`,
              registration_only: false,
              logged_in: false,
            },
            notices: [],
          },
          error: null,
        }),
      });
    });

    await openTokenless(p);
    await p.locator('.af-viewtab[data-view="config"]').click();
    const pane = p.locator(".af-config");
    await expect(pane).toBeVisible();
    await expect(pane.locator(".af-account-disclosure")).toHaveCount(1);

    const add = pane.locator(".af-account-disclosure summary");
    await add.click();
    await expect(pane.locator(".af-accounts-register:visible")).toHaveCount(1);
    await p.getByLabel("Account agent", { exact: true }).selectOption("claude");
    const name = p.getByLabel("New claude account name", { exact: true });
    await name.fill("focus-probe-account");
    // The click focuses the Register button, so the button — not the input —
    // holds focus when the success-driven rebuilds land.
    const register = pane.locator(".af-accounts-register:visible .af-accounts-add");
    await register.click();

    // The success status is a non-error echo on the register form (not an alert);
    // its landing proves the `.then` rebuild ran. registrationSucceeded cleared the
    // submitted name, so the rebuilt input is empty — distinct from the refusal
    // path that keeps the drafted name.
    await expect(pane.locator(".af-accounts-register:visible .af-accounts-echo")).toBeVisible();
    await expect(name).toHaveValue("");
    // RED without the fix: the rebuilt Register button replaced the focused one
    // across both the status rebuild and the refreshAccounts rebuild, so focus
    // fell to <body>.
    await expect(register).toBeFocused();

    // Downstream contract: focus on a native BUTTON gates the document keydown,
    // so a bare "[" does not cycle the view out of config.
    await p.keyboard.press("[");
    await expect(p.locator('.af-viewtab[data-view="config"]')).toHaveClass(/af-viewtab-active/);
  } finally { await ctx.close().catch(() => {}); }
});

test("config assistant (#2467): open → live stream → close reaps → reopen spawns fresh", REAL_FIXTURE, async () => {
  // The web counterpart of the TUI's config-agent takeover, over the bare-session PTY
  // route (#2522). This proves the COMPOSED LIFECYCLE the unit tests structurally
  // cannot: the button opens a real overlay, the daemon spawns the config assistant
  // (the seeded fake agent at AF home, which has no Instance and so is unreachable
  // through the session stream route), its PTY streams into the pane and renders live
  // output, closing disposes the terminal AND fires the DELETE reap, and reopening
  // cold-spawns a fresh one. The individual calls — endpoint URLs, spawn/reap status
  // handling, and the 409 retry — are pinned at the unit level (stream_endpoint.test.ts,
  // api.test.ts). The 409 arm STAYS there deliberately: forcing a concurrent DELETE
  // mid-spawn from a browser is impractical and would only add flake, so this exercises
  // the wiring and the happy round-trip, not that retry.
  await page.locator('.af-viewtab[data-view="config"]').click();
  await expect(page.locator(".af-config")).toBeVisible();

  // Open: the "Configure with assistant" button lives in the config header. The daemon
  // spawns the assistant (POST /v1/config-assistant) and the overlay mounts its xterm.
  await page.locator(".af-config-assistant-btn").click();
  await expect(page.locator(".af-assistant-card")).toBeVisible();
  await expect(page.locator(".af-assistant-term .xterm")).toBeVisible({ timeout: 30_000 });
  // The status seam confirms the WS stream reached open, not a reconnect loop.
  await expect(page.locator(".af-assistant-status")).toHaveText("Connected", { timeout: 30_000 });

  // Live output END TO END, over the new bare-session route. See typeIntoAssistant... for
  // why the round-trip echo is the signal rather than the startup marker.
  await typeIntoAssistantAndExpectEcho(page, "af-pr3-probe-alpha");

  // Close (the × button) disposes the terminal AND issues the best-effort DELETE reap.
  // Arm the request wait BEFORE the click so the fetch cannot slip past it.
  const firstReap = page.waitForRequest(
    (r) => r.method() === "DELETE" && r.url().includes("/v1/config-assistant"),
    { timeout: 10_000 },
  );
  await page.locator(".af-assistant-close").click();
  await firstReap;
  await expect(page.locator(".af-assistant-card")).toHaveCount(0);

  // Reopen cold-spawns a fresh assistant: the DELETE reaped the last one, so the POST
  // sees no current assistant and spawns anew. A second nonce echoing through the new
  // pane is the browser-observable proof the reap actually tore the old session down —
  // the config assistant is deliberately not a rail row, so there is no session-list
  // signal, and a fresh stream carrying live output is the honest indirect check.
  await page.locator(".af-config-assistant-btn").click();
  await expect(page.locator(".af-assistant-card")).toBeVisible();
  await expect(page.locator(".af-assistant-status")).toHaveText("Connected", { timeout: 30_000 });
  await typeIntoAssistantAndExpectEcho(page, "af-pr3-probe-bravo");

  // Clean up: close (reaps again) and return to sessions for the flows that follow,
  // matching the config-editor test's own teardown.
  await page.locator(".af-assistant-close").click();
  await expect(page.locator(".af-assistant-card")).toHaveCount(0);
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await expect(page.locator(".af-rail-list")).toBeVisible();
});

test("tabs: create a shell tab, switch to it, see its distinct output, close it (#1592 PR7)", REAL_FIXTURE, async () => {
  // Capture the tab-mutation request bodies so we can assert they carry the stable
  // session id (#1592 PR7 fix 1 — the daemon must resolve by id, not the cross-repo
  // ambiguous title), and let one CloseTab be forced to fail (fix 3 — the error
  // surfaces as a visible toast).
  let lastCreateBody: { id?: string } | null = null;
  let lastCloseBody: { id?: string } | null = null;
  let failClose = false;
  await page.route("**/v1/CreateTab", async (route) => {
    lastCreateBody = route.request().postDataJSON();
    await route.continue();
  });
  await page.route("**/v1/CloseTab", async (route) => {
    lastCloseBody = route.request().postDataJSON();
    if (failClose) {
      await route.fulfill({
        status: 200,
        contentType: "application/json",
        // The daemon's real failure shape: `error` is an object carrying `message`
        // (apiproto.EnvelopeError). This mock used to send a bare string, mirroring
        // the client's old (wrong) type — so the two agreed with each other and
        // disagreed with the daemon, which is how "[object Object]" survived.
        body: JSON.stringify({ data: null, error: { message: "simulated tab-close failure", daemon_rejected: true } }),
      });
      return;
    }
    await route.continue();
  });

  // Attach to A so its tab bar renders. A fresh session has exactly one tab — the
  // unclosable "Agent" tab — and it is active.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar).toBeVisible();
  await expect(tabbar.locator(".af-tab")).toHaveCount(1);
  await expect(tabbar.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");

  // Create a $SHELL tab via the header's Terminal button (the mouse twin of the web `t`). The tab bar grows
  // to two tabs, the new "Terminal" tab appears AND becomes active (createSessionTab
  // attaches it), and the terminal re-points its WS stream to that tab.
  await createTerminalTab(page);
  await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
  const shellTab = tabbar.locator(".af-tab", { hasText: "Terminal" });
  await expect(shellTab).toHaveClass(/af-tab-active/);

  // Fix 1: the CreateTab request carried the stable session id, not just the title.
  expect(lastCreateBody?.id, "CreateTab must send the stable session id").toBeTruthy();

  // Distinct output: the shell tab is a FRESH PTY, not the agent's — its pane does
  // not carry the agent's ready marker (the terminal was rebuilt for the new tab).
  await expect(page.locator(".af-term-host")).not.toContainText(READY_MARKER);
  // Wait for the shell tab's stream to be live before typing — keystrokes sent
  // before the WS opens are dropped by the terminal's send() guard.
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  // The + attached the shell tab, so keys reach it: type a marker and see it come
  // back over the new tab's stream — proof the switch re-pointed to a live PTY.
  await page.keyboard.type("echo AF_TAB_OUTPUT_OK");
  await page.keyboard.press("Enter");
  await expect(page.locator(".af-term-host")).toContainText("AF_TAB_OUTPUT_OK", { timeout: 15_000 });

  // 1-9 switch tabs in rail nav mode: ctrl+] back to the rail (#2517), then 1 selects
  // the agent tab and 2 the shell tab — the active highlight follows the digit.
  await page.keyboard.press("Control+]");
  await expect(page.locator(".af-app.af-kb-rail")).toBeVisible();
  await page.keyboard.press("1");
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
  await page.keyboard.press("2");
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal");

  // Fix 3: a failed close surfaces a visible toast (tab ops have no modal). Force
  // the next CloseTab to error, click ×, and assert the toast — the tab stays.
  failClose = true;
  await shellTab.locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(page.locator(".af-toast.af-toast-show")).toContainText("simulated tab-close failure");
  // A failed close leaves the tab in place.
  await expect(tabbar.locator(".af-tab")).toHaveCount(2);
  // The CloseTab request was also id-scoped, at the same session as the create.
  expect(lastCloseBody?.id, "CloseTab must send the stable session id").toBeTruthy();
  expect(lastCloseBody?.id).toBe(lastCreateBody?.id);

  // Now let the close succeed via its × (mirrors `w`): the bar shrinks back to the
  // unclosable agent tab, which becomes active again AND the terminal re-points to
  // it (fix 2 — the visible tab and the streamed tab stay in sync as the list
  // shrinks; the agent pane's ready marker is back on screen).
  failClose = false;
  await shellTab.locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  await page.unroute("**/v1/CreateTab");
  await page.unroute("**/v1/CloseTab");
});

/**
 * The five split-pane flows below drive one shared roster — `SESSION_A` — and each ends
 * by restoring it to a single tab "for the later flows". That tail is precisely what does
 * NOT run when a test aborts mid-body, and #3663 is what that costs: a rebind race redded
 * out :3531's setup, SESSION_A kept the Terminal tab it had just created, and the next
 * test in the block — which asserts an ABSOLUTE count of 2 — then failed at 3. One race,
 * two reds, the second pointing at the wrong subject (#1897). Playwright restarts the
 * worker after a failure and hands the next test a fresh page, but the roster lives in
 * the daemon, so the stray tab outlives that reset.
 *
 * The hook normalizes the roster regardless of outcome, so a failure costs one red that
 * names its own cause. A describe-scoped afterEach rather than a `resetToAgentTab` at
 * each entry, deliberately: an entry call only covers the test someone remembered to
 * annotate, and this block is where the next split-pane flow will be written. The entry
 * calls already in the file stay — asserting the state you need is still cheaper than
 * inheriting it, and they read as each test's own precondition rather than as cleanup.
 *
 * NOT `mode: "serial"`. That is #2816's remedy for a different defect — a test consuming
 * state it never established — and it would SKIP the rest of the block on the first
 * failure, trading a misattributed red for lost coverage. These tests each do establish
 * their own precondition; the gap is the state a FAILING one leaves behind.
 */
test.describe("split panes (SESSION_A roster)", () => {
  test.afterEach(async ({}, testInfo) => {
    // A test skipped because the seeded rail is unavailable (the #2276 beforeEach) still
    // runs this hook, and there is no live app to normalize. Asserting against it would
    // turn one honest diagnostic failure into a red for every test in the block.
    if (realRailUnavailable !== "") {
      return;
    }
    // Hook time is spent from the TEST's budget, so a flow that used most of its 60s
    // would starve the cleanup and red out here instead of where it actually went wrong.
    // Buy the cleanup its own headroom (the documented shape for a slow hook).
    testInfo.setTimeout(testInfo.timeout + 60_000);

    // Re-select A rather than assume the aborted test left it selected — re-selecting the
    // session already showing is a supported no-op (#1855), so the healthy path pays one
    // click and two settled assertions.
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await resetToAgentTab(page);
    // The layout follows the roster: layout.ts's validate() clamps every leaf into the
    // surviving tab range and drops the duplicates it produces, so dropping to one tab
    // collapses a stray split back to one pane. Assert that rather than assume it — a
    // leftover split reds the next test's entry `toHaveCount(1)` on `.af-pane` exactly as
    // surely as a stray tab reds its tab count.
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  });

  test("split panes (feat): drag a tab to a pane edge splits into two live panes; close collapses back", REAL_FIXTURE, async () => {
    // Attach to A and give it a second tab, so there is a distinct tab to drag into a
    // split (dragging the only tab onto itself just moves it — no split).
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

    const tabbar = page.locator(".af-tabbar");
    await createTerminalTab(page);
    await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
    await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");

    // A single pane so far — today's zero-config default.
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

    // Drag the Agent tab (index 0) onto the RIGHT edge → the pane splits into two, the
    // new right pane bound to the agent tab with its OWN live WS stream.
    await dragTabToPane(page, "Agent", "right");
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
    // Two concurrent xterm instances now render side by side, each with per-pane chrome.
    await expect(page.locator(".af-term-host .xterm")).toHaveCount(2);
    await expect(page.locator(".af-term-host .af-pane.af-pane-multi")).toHaveCount(2);

    // BOTH panes show live output. The new agent pane streams the ready marker over its
    // own stream — identify it by that marker.
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 15_000 });
    const agentPane = page.locator(".af-term-host .af-pane", { hasText: READY_MARKER });
    const shellPane = page.locator(".af-term-host .af-pane", { hasNotText: READY_MARKER });
    await expect(agentPane).toHaveCount(1);
    await expect(shellPane).toHaveCount(1);
    // The other pane (the shell tab) is an independent live PTY — focus it and type, and
    // its echo comes back over its own stream, proving both panes are live at once.
    await shellPane.locator(".af-pane-host").click();
    await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
    await page.keyboard.type("echo AF_SPLIT_OK");
    await page.keyboard.press("Enter");
    await expect(shellPane).toContainText("AF_SPLIT_OK", { timeout: 15_000 });

    // Close the agent pane via its × — the split collapses and the shell pane fills the
    // whole area (one pane again), without closing the underlying tab.
    await agentPane.locator(".af-pane-close").click();
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
    // The tab list is unchanged — only the pane closed, not the underlying tab.
    await expect(tabbar.locator(".af-tab")).toHaveCount(2);

    // Restore A to a single tab for the later create/kill/archive flows.
    await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
  });

  test("split panes (feat): a FRESHLY-CREATED tab is a drag source too — drag the new tab splits (#1737 follow-up)", REAL_FIXTURE, async () => {
    // The regression: only tabs present at first render were drag sources; a tab created
    // AFTER load (a new terminal tab) could not be dragged into a split. Create a new
    // terminal tab, then drag THAT tab (not an initial one) onto a pane edge and prove it
    // splits into two live panes — the drag wiring must cover tabs created after render.
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

    const tabbar = page.locator(".af-tabbar");
    await createTerminalTab(page);
    await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
    const shellTab = tabbar.locator(".af-tab", { hasText: "Terminal" });
    await expect(shellTab).toHaveClass(/af-tab-active/);

    // The freshly-created tab is a real HTML5 drag source: draggable is set on it just
    // like an initial tab. A real mouse drag needs this attribute (a synthetic dispatch
    // would fire regardless), so assert it directly — a missing draggable is exactly the
    // "the new tab isn't a drag source" framing of the bug.
    await expect(shellTab).toHaveJSProperty("draggable", true);

    // Show the AGENT tab in the single pane, so dragging the new Terminal tab produces a
    // split with two DISTINCT tabs (agent + the freshly-created shell), not a self-split.
    await tabbar.locator(".af-tab", { hasText: "Agent" }).click();
    await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

    // Drag the NEWLY-CREATED Terminal tab (index 1) onto the RIGHT edge → the pane splits,
    // the new right pane bound to the shell tab with its OWN live WS stream.
    await dragTabToPane(page, "Terminal", "right");
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
    await expect(page.locator(".af-term-host .xterm")).toHaveCount(2);
    await expect(page.locator(".af-term-host .af-pane.af-pane-multi")).toHaveCount(2);

    // BOTH panes are live: the agent pane still streams the ready marker, and the other
    // pane is the shell tab the freshly-created drag source bound. Type into the shell
    // pane and its echo returns over its own stream — proving the split from the NEW tab
    // is a real, independent PTY, not a dead pane.
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 15_000 });
    const agentPane = page.locator(".af-term-host .af-pane", { hasText: READY_MARKER });
    const shellPane = page.locator(".af-term-host .af-pane", { hasNotText: READY_MARKER });
    await expect(agentPane).toHaveCount(1);
    await expect(shellPane).toHaveCount(1);
    await shellPane.locator(".af-pane-host").click();
    await page.keyboard.type("echo AF_NEWTAB_DRAG_OK");
    await page.keyboard.press("Enter");
    await expect(shellPane).toContainText("AF_NEWTAB_DRAG_OK", { timeout: 15_000 });

    // Collapse the split and restore A to a single tab for the later flows.
    await shellPane.locator(".af-pane-close").click();
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
    await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
  });

  test("split panes (feat): a create pinned while an earlier close is still settling still rebinds the pane (#5061)", REAL_FIXTURE, async () => {
    // The intermittent failure this blocks: an earlier tab mutation's post-await
    // apply used to bump layoutGeneration like a USER intent write, so a
    // createSessionTab pinned while it was still in flight read the landing as
    // "the layout moved" and refused its own rebind — the bar grew past
    // toHaveCount while the pane kept the old data-tab-id for the full 15s
    // ("the pane must be bound to the new tab before anyone types into it"; the
    // failing trace even rendered "Tab created · the layout changed meanwhile").
    // Sightings: PR #4466 job 105416978093 and PR #5045 job 110276144061 — both
    // Go-only changes that could not have moved this code.
    //
    // Here the losing order is scripted rather than raced: __afTabRebindHold
    // (index.ts's test seam) parks each gesture's post-await step until released,
    // so the earlier gesture's apply lands inside the later one's window on EVERY
    // run. Before the fix this test times out on the final data-tab-id assertion.
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await resetToAgentTab(page);

    const tabbar = page.locator(".af-tabbar");
    const pane = page.locator(".af-term-host .af-pane").first();
    // The agent tab's stable id, read while the pane is bound to it — the value the
    // create's apply must move the pane OFF of.
    const agentTabId = await pane.getAttribute("data-tab-id");

    // Give A a closable tab to close slowly (below), bound to the pane.
    await createTerminalTab(page);
    await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });

    // Arm the seam: every guarded tab mutation's post-await step now parks until
    // its verb is released, so the apply order is scripted.
    await page.evaluate(() => {
      const parked = new Map<string, () => void>();
      const w = window as unknown as {
        __afTabRebindHold?: (verb: string) => Promise<void>;
        __afTabRebindParked?: (verb: string) => boolean;
        __afTabRebindRelease?: (verb: string) => void;
      };
      w.__afTabRebindHold = (verb) => new Promise<void>((resolve) => parked.set(verb, resolve));
      w.__afTabRebindParked = (verb) => parked.has(verb);
      w.__afTabRebindRelease = (verb) => parked.get(verb)?.();
    });
    const parked = (verb: string) =>
      page.waitForFunction(
        (v) => (window as unknown as { __afTabRebindParked?: (x: string) => boolean }).__afTabRebindParked?.(v),
        verb,
      );
    const release = (verb: string) =>
      page.evaluate(
        (v) => (window as unknown as { __afTabRebindRelease?: (x: string) => void }).__afTabRebindRelease?.(v),
        verb,
      );
    // A released hold's post-await step is synchronous once resumed, so one task
    // turn guarantees it has run to completion before the next scripted step.
    const flush = () => page.evaluate(() => new Promise((r) => setTimeout(r, 0)));

    try {
      // Close the shell tab and park its post-await apply. Its seq pin precedes the
      // create's — that is what makes it the EARLIER gesture.
      await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
      await page.getByRole("button", { name: "Delete tab", exact: true }).click();
      await parked("close");

      // Issue the create while the close is parked — its pin is taken now, inside
      // the earlier gesture's window: the ordering the flake hit.
      await page.locator(".af-term-new-shell").filter({ visible: true }).click();
      await parked("create");

      // Land the close first — exactly what used to veto the create's rebind.
      await release("close");
      await flush();
      await expect(pane).toHaveAttribute("data-tab-id", agentTabId ?? "");

      // Then let the create land: its pin was never newer-intent'd — the only write
      // in its window was the earlier gesture's own landing, which is not intent.
      await release("create");
      await flush();

      await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
      await expect(
        pane,
        "the pane must be bound to the new tab once its own gesture lands, regardless of an earlier gesture settling meanwhile",
      ).not.toHaveAttribute("data-tab-id", agentTabId ?? "");
      await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal");
    } finally {
      // Never leave the seam or a parked gesture behind for the next test: the
      // suite shares one page and one roster, and a hold left armed would park the
      // afterEach's own close gestures mid-flight.
      await page.evaluate(() => {
        const w = window as unknown as {
          __afTabRebindHold?: unknown;
          __afTabRebindParked?: unknown;
          __afTabRebindRelease?: (verb: string) => void;
        };
        delete w.__afTabRebindHold;
        w.__afTabRebindRelease?.("close");
        w.__afTabRebindRelease?.("create");
        delete w.__afTabRebindParked;
        delete w.__afTabRebindRelease;
      });
      await flush();
    }
  });

  test("split panes (feat): a bar rebuild that replaces a drag's source ends the drag cleanly — no stuck state (#1737 Greptile)", REAL_FIXTURE, async () => {
    // If the source tab button is REPLACED mid-drag (a concurrent tab change rebuilds the
    // bar), no dragend can fire on the now-detached source — the global "dragging" state
    // would otherwise stick, leaving the pane hints + drop overlay on screen forever. The
    // bar rebuild must reconcile-clear that state.
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    const tabbar = page.locator(".af-tabbar");
    await createTerminalTab(page);
    await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });

    // Begin a real drag on the Terminal tab and drive a dragover so a pane shows its drop
    // overlay — the exact on-screen state a drop/dragend would normally clear. The single
    // shared DataTransfer carries the tab MIME, so split.ts recognises the drag.
    await page.evaluate(() => {
      const tab = [...document.querySelectorAll(".af-tabbar .af-tab")].find((t) => t.textContent?.includes("Terminal"));
      const pane = document.querySelector(".af-term-host .af-pane");
      if (!tab || !pane) {
        throw new Error("drag source or pane not found");
      }
      const dt = new DataTransfer();
      tab.dispatchEvent(new DragEvent("dragstart", { bubbles: true, cancelable: true, dataTransfer: dt }));
      const r = pane.getBoundingClientRect();
      const init = { bubbles: true, cancelable: true, dataTransfer: dt, clientX: r.right - 6, clientY: r.top + r.height / 2 };
      pane.dispatchEvent(new DragEvent("dragenter", init));
      pane.dispatchEvent(new DragEvent("dragover", init));
    });
    // The drag is visibly in progress: body flag set, a drop overlay shown.
    await expect(page.locator("body.af-dragging-tab")).toHaveCount(1);
    await expect(page.locator(".af-term-host .af-drop-overlay.af-drop-show")).toBeVisible();

    // Force a bar rebuild that REPLACES the drag's source button, with NO dragend on it —
    // add another tab (a concurrent tab change would do the same).
    await createTerminalTab(page);
    await expect(tabbar.locator(".af-tab")).toHaveCount(3, { timeout: 30_000 });

    // The drag ended cleanly: no stuck flag, and the overlay is no longer shown (its
    // visibility is gated on the now-cleared flag).
    await expect(page.locator("body.af-dragging-tab")).toHaveCount(0);
    await expect(page.locator(".af-term-host .af-drop-overlay.af-drop-show")).not.toBeVisible();

    // Restore A to a single tab for the later flows.
    await tabbar.locator(".af-tab", { hasText: "Terminal" }).first().locator(".af-tab-close").click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
    await tabbar.locator(".af-tab", { hasText: "Terminal" }).first().locator(".af-tab-close").click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
  });

  test("split panes (feat): an out-of-range dropped tab is ignored — no broken pane", REAL_FIXTURE, async () => {
    // Attach to A (a single agent tab, so tab index 1+ does not exist).
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

    // Drop an out-of-range tab index (99) on the pane's edge. The drop handler validates
    // it against the live tab count and no-ops it — no split is created, so no pane can
    // bind to a nonexistent tab and break its stream.
    await dropSnapshotOnPane(page, { index: 99, tabs: ["0:x"] });
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);
    await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);
    // The one pane still shows the live agent output — it was never disturbed.
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);
  });

  test("split panes (feat): a mid-drag tab-set change cancels the drop — no misbinding (#1738 repro)", REAL_FIXTURE, async () => {
    // Attach to A and give it a second tab, so a drop index of 1 is IN RANGE (2 tabs).
    // This is the T-Rex reproduction: the index is valid, but the tab set changed since
    // the drag began, so binding by index alone would attach the new pane to the WRONG
    // live tab.
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    const tabbar = page.locator(".af-tabbar");
    await createTerminalTab(page);
    await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

    // Drop an IN-RANGE index (1) whose drag-time snapshot (2 entries — count matches the
    // live 2 tabs, so neither the range nor a count check would catch it) does NOT match
    // the live tab identities. Only the snapshot-vs-live comparison can reject this, and
    // it must: the layout stays a single pane, no split bound to the wrong tab.
    await dropSnapshotOnPane(page, { index: 1, tabs: ["0:stale-agent", "1:stale-shell"] });
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);
    await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);

    // A well-formed drag with the LIVE snapshot still splits (the happy path is intact) —
    // proven here to show the cancel above was the stale check, not a broken drop path.
    await dragTabToPane(page, "Agent", "right");
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });

    // Clean up: collapse back to one pane and restore A to a single tab.
    await page.locator(".af-term-host .af-pane", { hasText: READY_MARKER }).locator(".af-pane-close").click();
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
    await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
  });
});

test("split panes (#1901): dragging the ACTIVE tab splits and opens a DIFFERENT tab beside it", REAL_FIXTURE, async () => {
  // The regression: the tab a pane already shows could not be dragged into a split. The
  // drop bound that tab to BOTH halves, so the one-tab-one-pane dedupe closed the
  // original and the split collapsed back — the drag read as a dead gesture. The new
  // half must open one of the session's OTHER tabs instead, so the user gets two
  // different tabs side by side, never A|A.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  const tabbar = page.locator(".af-tabbar");
  await resetToAgentTab(page);
  await createTerminalTab(page);
  await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  // Creating a tab switches to it: the pane now shows Terminal, and Terminal is the tab
  // the bar marks active. That is the gesture's precondition — the dragged tab and the
  // target pane's tab are THE SAME.
  await expect(tabbar.locator(".af-tab.af-tab-active")).toContainText("Terminal");
  const paneTabId = async (nth: number) =>
    await page.locator(".af-term-host .af-pane").nth(nth).getAttribute("data-tab-id");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);
  const beforeId = await paneTabId(0);

  // Drag the ACTIVE tab onto the pane's own right edge.
  await dragTabToPane(page, "Terminal", "right");

  // It splits — the assertion that fails outright against the bug (one pane, unchanged).
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .xterm")).toHaveCount(2);

  // The two halves are bound to DIFFERENT tabs — the point of the fix. Read the stable
  // tab id each pane binds, not its label: the label is an ordinal and would still read
  // as two different panes if both were on one tab.
  const leftId = await paneTabId(0);
  const rightId = await paneTabId(1);
  expect(leftId, "the left pane binds a real tab id").toBeTruthy();
  expect(rightId, "the right pane binds a real tab id").toBeTruthy();
  expect(rightId, "the two halves must bind DIFFERENT tabs — never A|A").not.toBe(leftId);
  // The dragged tab stayed put and the new half (on the dragged edge) took the other
  // tab — here the Agent tab, the one focus was last on.
  expect(leftId, "the dragged tab keeps its original half").toBe(beforeId);

  // Both halves are LIVE, each on its own stream. The Agent tab streams the ready
  // marker; the Terminal half echoes what we type into its own PTY.
  const agentPane = page.locator(".af-term-host .af-pane", { hasText: READY_MARKER });
  await expect(agentPane).toHaveCount(1, { timeout: 15_000 });
  await expect(agentPane, "the new half is the Agent tab").toHaveAttribute("data-tab-id", rightId ?? "");
  const termPane = page.locator(".af-term-host .af-pane", { hasNotText: READY_MARKER });
  await termPane.locator(".af-pane-host").click();
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  await page.keyboard.type("echo AF_SELFSPLIT_OK");
  await page.keyboard.press("Enter");
  await expect(termPane).toContainText("AF_SELFSPLIT_OK", { timeout: 15_000 });

  // Restore A to one pane and one tab for the flows that follow.
  await agentPane.locator(".af-pane-close").click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
});

test("split panes (#1901): dragging the only tab of a ONE-tab session is an inert no-op", REAL_FIXTURE, async () => {
  // The documented degradation: with no other tab to put in the new half, the drag does
  // NOTHING — it does not split, and it does not duplicate the tab into two panes. A
  // duplicate would be the very A|A the dedupe exists to prevent, and it would collapse
  // on the next reconcile anyway. Nothing here may throw.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  // Assert the one-tab precondition rather than inherit it — it IS the subject here.
  await resetToAgentTab(page);
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);
  const before = await page.locator(".af-term-host .af-pane").getAttribute("data-tab-id");

  await dragTabToPane(page, "Agent", "right");

  // Still exactly one pane, still on the same tab, still live.
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);
  await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);
  await expect(page.locator(".af-term-host .af-pane")).toHaveAttribute("data-tab-id", before ?? "");
  // The pane is untouched, not merely present: its stream still carries the session.
  await page.locator(".af-term-host .af-pane-host").click();
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
});

test("web tab (feat): a local dev-server preview is daemon-proxied and rendered in an iframe", REAL_FIXTURE, async () => {
  // The web-tab session was seeded (web-selftest-entry.sh) with a LOCAL web tab
  // "preview" pointing at a loopback HTTP server. Attaching shows the agent tab
  // plus the two web tabs; the tab bar renders web tabs by name.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar).toBeVisible();
  const previewTab = tabbar.locator(".af-tab", { hasText: "preview" });
  await expect(previewTab).toHaveCount(1);

  // Switch to the local web tab: the pane mounts an IFRAME (not an xterm) whose src
  // is the SAME-ORIGIN daemon proxy path, so a remote viewer's browser hits the
  // daemon (which reaches the loopback dev server) rather than its own machine.
  await previewTab.click();
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  await expect(frame).toHaveAttribute("src", /\/v1\/webtab\//);
  // The pane is an iframe, not a terminal.
  await expect(page.locator(".af-term-host .af-pane-host .xterm")).toHaveCount(0);
  // Every web tab has a reload control for dev-preview refreshes.
  await expect(page.locator(".af-webpane-reload")).toHaveCount(1);

  // The daemon actually reverse-proxied the loopback server: the framed document
  // shows the marker the server served (proof the proxy relayed real content).
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER, {
    timeout: 15_000,
  });

  // The daemon credential is allowed in an iframe src only as a one-hop bootstrap
  // transport. Drive that path with an inert fixture value, observe the redirect,
  // and then ask the framed document what URL arbitrary preview JavaScript sees.
  // The app must render only after the private parameter has disappeared.
  const bootstrapSeen = page.waitForResponse(
    (response) => response.url().includes("af_webtab_token=browser-fixture") && response.status() === 307,
  );
  await frame.evaluate((node) => {
    const iframe = node as HTMLIFrameElement;
    const bootstrap = new URL(iframe.src);
    bootstrap.searchParams.set("af_webtab_token", "browser-fixture");
    bootstrap.searchParams.set("_af_bootstrap_probe", "clean-hop");
    iframe.src = `${bootstrap.pathname}${bootstrap.search}`;
  });
  await bootstrapSeen;
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER, {
    timeout: 15_000,
  });
  await expect
    .poll(() => page.frameLocator(".af-webframe").locator("html").evaluate(() => window.location.href))
    .toContain("_af_bootstrap_probe=clean-hop");
  const renderedAddress = await page
    .frameLocator(".af-webframe")
    .locator("html")
    .evaluate(() => ({ href: window.location.href, referrer: document.referrer }));
  expect(new URL(renderedAddress.href).searchParams.get("_af_bootstrap_probe")).toBe("clean-hop");
  expect(new URL(renderedAddress.href).searchParams.has("af_webtab_token")).toBe(false);
  expect(renderedAddress.href).not.toContain("browser-fixture");
  expect(renderedAddress.referrer).not.toContain("browser-fixture");
});

test("web tab (#1806/#1811): a Vite-shaped subdirectory app previews, and its absolute-path asset 404s instead of getting the SPA shell", REAL_FIXTURE, async () => {
  // The fixture is the shape the old single-document fixture structurally could not
  // fail on: a document under /app/ referencing a SIBLING (x.css), a PARENT-relative
  // (../shared.css) and an ABSOLUTE (/assets/app.js) asset.
  await row(page, SESSION_VITE).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  await tabbar.locator(".af-tab", { hasText: "vite" }).click();

  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  // The src MIRRORS the target's path and is keyed by the tab's stable id — not an
  // ordinal (#1810), not a bare prefix that drops the target's path (#1806).
  await expect(frame).toHaveAttribute("src", /\/v1\/webtab\/[^/]+\/[^/]+\/app\/viewer\.html/);

  const framed = page.frameLocator(".af-webframe");
  // 1. The SUBDIRECTORY target document itself loads. This is what #1806 documented
  //    as a known limit; the mirror model removes it.
  await expect(framed.locator("#marker")).toHaveText(VITE_MARKER, { timeout: 15_000 });
  // 2. A SIBLING asset resolves beside the document (/app/x.css upstream).
  await expect(framed.locator("#sib")).toHaveCSS("color", "rgb(1, 2, 3)", { timeout: 15_000 });
  // 3. A PARENT-relative asset resolves INSIDE the prefix (/shared.css upstream).
  //    This is the one only a depth-mirroring URL can serve: with a flat prefix,
  //    "../" climbs out of the tab entirely.
  await expect(framed.locator("#par")).toHaveCSS("color", "rgb(4, 5, 6)", { timeout: 15_000 });

  // 4. The ABSOLUTE-path asset escaped the prefix and hit the daemon ROOT. The page
  //    above really did request it (the framed document carries the <script>), but an
  //    opaque-origin subframe's escaped request is not reported to page.on("response")
  //    — so ask the daemon for that exact URL directly instead, which is the contract
  //    that matters: it must fail HONESTLY rather than silently, with a 404 and never
  //    "200 text/html" handing af's own SPA shell to a <script>.
  const abs = await page.request.get("/assets/app.js");
  expect(abs.status(), "/assets/app.js must 404, not be answered with the SPA shell").toBe(404);
  expect(abs.headers()["content-type"] ?? "", "/assets/app.js must not be answered as HTML").not.toContain(
    "text/html",
  );
  expect(await abs.text(), "the af SPA's own HTML was served as the app's JavaScript").not.toContain(
    'id="app"',
  );

  // 5. And nothing executed: the framed document's title is untouched, so the shell
  //    was never run as the app's script.
  const viteFrame = page.frames().find((f) => f.url().includes("/app/viewer.html"));
  expect(viteFrame, "the previewed frame should be attached").toBeTruthy();
  expect(await viteFrame!.title()).not.toContain(VITE_ABS_TITLE);
});

test("web tab (#1856): a per-tab preview origin loads absolute-path assets and still cannot read across origins", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const previewPort = process.env.AF_WEB_PREVIEW_PORT;
  test.skip(!afBin || !previewPort, "AF_BIN/AF_WEB_PREVIEW_PORT are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  // preview_listen_addr rebinds the listener LIVE (#2480), so this needs no daemon
  // restart — and it is turned back off in the finally, because every other web-tab
  // test in this file deliberately covers the same-origin mirror path (the one a
  // REMOTE viewer keeps using) and must find the default posture.
  const setPreview = (value: string): void => {
    execFileSync(afBin as string, ["config", "set", "preview_listen_addr", value], { stdio: "pipe" });
  };
  const originRe = new RegExp(`^http://af[a-z2-7]{32}\\.localhost:${previewPort}`);

  setPreview(`127.0.0.1:${previewPort}`);
  try {
    await page.reload();

    // A SIBLING preview origin for the cross-origin read below. It is minted through
    // the same endpoint the SPA uses, for a REAL web tab found via the snapshot —
    // the endpoint refuses to mint for a (session, tab) pair that names no live tab,
    // which is what stops an unreadable cross-origin GET from filling the registry.
    //
    // Read from the snapshot rather than scraped from another session's open pane:
    // this file's web-tab tests permute and consume each other's tabs in file order,
    // so a scraped src would make this assertion depend on what ran before it.
    const snap = await page.request.post("/v1/Snapshot", { data: { repo_id: "" } });
    expect(snap.ok()).toBe(true);
    const instances = ((await snap.json()) as {
      data: { instances: { id: string; title: string; tabs?: { id?: string; kind: number; url?: string }[] }[] };
    }).data.instances;
    // kind travels as a bare int (TabKind.Web === 3), and the target must be
    // LOOPBACK: an external web tab is a valid iframe tab but the daemon refuses to
    // proxy it, so it would prove less about a served sibling.
    const sibling = instances
      .filter((i) => !i.title.includes(SESSION_VITE))
      .flatMap((i) =>
        (i.tabs ?? [])
          .filter((tb) => tb.kind === TabKindWeb && tb.id && isLoopbackTarget(tb.url ?? ""))
          .map((tb) => ({ sid: i.id, tid: tb.id as string })),
      )[0];
    expect(sibling, "the fixture must hold a loopback web tab outside the vite session").toBeTruthy();
    const auth = await page.request.get(
      `/v1/preview-auth?session=${encodeURIComponent(sibling!.sid)}&tab=${encodeURIComponent(sibling!.tid)}`,
    );
    expect(auth.ok(), "the control plane must vend a preview origin once the listener is bound").toBe(true);
    const otherOrigin = ((await auth.json()) as { data: { origin: string } }).data.origin;
    expect(otherOrigin, "a live web tab must mint an origin").toMatch(originRe);

    // Now the vite-shaped app — the fixture whose ABSOLUTE-path asset the mirror
    // path structurally cannot serve (#1811, asserted 404 in the test above).
    await row(page, SESSION_VITE).click();
    await page.locator(".af-tabbar").locator(".af-tab", { hasText: "vite" }).click();
    const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
    await expect(frame).toHaveCount(1, { timeout: 15_000 });
    // The frame is on the tab's OWN origin, whose ROOT is the dev server's root, and
    // the target's path is mirrored onto it. No credential rides the URL: the opaque
    // host label IS the credential.
    await expect(frame).toHaveAttribute("src", originRe, { timeout: 15_000 });
    const src = (await frame.getAttribute("src")) ?? "";
    expect(new URL(src).pathname).toBe("/app/viewer.html");
    expect(src, "no af credential may ride a per-tab preview URL").not.toContain("af_webtab_token");
    expect(src, "no af credential may ride a per-tab preview URL").not.toContain("af_preview_token");
    const previewOrigin = new URL(src).origin;
    expect(previewOrigin).not.toBe(otherOrigin);

    const framed = page.frameLocator(".af-webframe");
    await expect(framed.locator("#marker")).toHaveText(VITE_MARKER, { timeout: 15_000 });
    // Relative assets keep working — the origin move must not cost what the mirror
    // already delivered.
    await expect(framed.locator("#sib")).toHaveCSS("color", "rgb(1, 2, 3)", { timeout: 15_000 });
    await expect(framed.locator("#par")).toHaveCSS("color", "rgb(4, 5, 6)", { timeout: 15_000 });

    const viteFrame = page.frames().find((f) => f.url().startsWith(previewOrigin));
    expect(viteFrame, "the previewed frame should be attached").toBeTruthy();

    // THE HEADLINE. /assets/app.js — the absolute path that 404s through the mirror —
    // resolves against this tab's own origin root, loads, and EXECUTES. Its only
    // effect is to set the document title, so the title is the proof.
    await expect.poll(() => viteFrame!.title(), { timeout: 15_000 }).toContain(VITE_ABS_TITLE);

    // The frame has a REAL origin of its own (that is what allow-same-origin buys it:
    // localStorage, cookies, service workers) …
    expect(await viteFrame!.evaluate(() => window.origin)).toBe(previewOrigin);
    expect(
      await viteFrame!.evaluate(() => {
        try {
          window.localStorage.setItem("af-probe", "1");
          return "usable";
        } catch {
          return "opaque";
        }
      }),
    ).toBe("usable");

    // … and it STILL cannot reach the af web UI. This is the whole reason the
    // sandbox could be relaxed: the frame is CROSS-origin to the SPA, so the
    // browser's own origin check denies it the parent document — and with it the
    // bearer token — regardless of allow-same-origin.
    expect(
      await viteFrame!.evaluate(() => {
        try {
          return String(window.parent.document.title);
        } catch {
          return "blocked";
        }
      }),
      "a previewed dev server must never reach the af web UI's document",
    ).toBe("blocked");

    // And it cannot read ANOTHER TAB's preview either. The discriminator matters:
    // the no-cors probe RESOLVES, which proves the daemon really served that
    // request — so the cors-mode failure is the browser refusing to expose a
    // cross-origin response, not the address being dead.
    expect(
      await viteFrame!.evaluate(async (other) => {
        try {
          await fetch(other + "/", { mode: "no-cors", cache: "no-store" });
          return "reached";
        } catch {
          return "unreachable";
        }
      }, otherOrigin),
      "the sibling tab's origin must really be served — otherwise the read test below proves nothing",
    ).toBe("reached");
    expect(
      await viteFrame!.evaluate(async (other) => {
        try {
          const r = await fetch(other + "/", { cache: "no-store" });
          return await r.text();
        } catch {
          return "blocked";
        }
      }, otherOrigin),
      "one tab's preview must not be readable from another tab's origin",
    ).toBe("blocked");
  } finally {
    setPreview("");
    await page.reload();
  }
});

test("per-tab preview origin (#1856): ↻ recovers from a STICKY reachability success when the browser path to the preview port drops", REAL_FIXTURE, async () => {
  // Bug: `previewOriginReachable` cached a successful probe in the module-scope
  // `previewReachable` map for the whole SPA lifetime (only a failure evicted). If a
  // per-tab origin became browser-UNREACHABLE later (same port, daemon still bound,
  // but the browser-to-port path broken — e.g. the preview-port ssh forward dropped
  // while the main forward stayed up) it kept returning the stale `true`, so the
  // iframe was navigated to the dead origin with no fallback. ↻/Retry nulls the
  // per-mount origin memo but did NOT clear the reachability cache — until the fix
  // threaded `fresh` into `previewOriginReachable` so an explicit re-probe bypasses
  // the cache the same way it bypasses `previewSrcOnce`.
  //
  // The "browser path broken while daemon bound" condition is reproduced at the
  // browser boundary exactly where the bug lives: Playwright route interception
  // aborts navigations to the per-tab origin's port (the probe frame AND the pane
  // frame). The daemon keeps vending the same origin (its listener stays bound), so
  // `previewOriginReachable` is the only signal that can notice.
  //
  // Ordering note: this reuses probe-web's "preview" tab, which the #1810 test
  // below closes. This test must stay BEFORE it, exactly as the #1856 test above
  // stays before it.
  const afBin = process.env.AF_BIN;
  const previewPort = process.env.AF_WEB_PREVIEW_PORT;
  test.skip(!afBin || !previewPort, "AF_BIN/AF_WEB_PREVIEW_PORT are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const setPreview = (value: string): void => {
    execFileSync(afBin as string, ["config", "set", "preview_listen_addr", value], { stdio: "pipe" });
  };

  // The probe frame hostname the daemon answers from on the preview port.
  const PREVIEW_PROBE_HOST = "afprobe.localhost";
  const originRe = new RegExp(`^http://af[a-z2-7]{32}\\.localhost:${previewPort}`);

  setPreview(`127.0.0.1:${previewPort}`);
  let previewOrigin = "";
  try {
    // Now that preview_listen_addr is bound, the live config has changed; reload so
    // the SPA re-reads /v1/preview-auth and the per-tab origin path is eligible.
    await page.reload();

    await row(page, SESSION_WEB).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible({ timeout: 15_000 });
    const tabbar = page.locator(".af-tabbar");
    const previewTab = tabbar.locator(".af-tab", { hasText: "preview" });
    await expect(previewTab).toHaveCount(1, { timeout: 15_000 });
    await previewTab.click();
    const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe").first();

    // PHASE 1 — prime the reachability cache with a SUCCESS. The probe frame hits
    // the real preview listener (NOT intercepted yet), the daemon answers, and the
    // pane moves onto the per-tab origin. This is the cached-true state.
    await expect(frame).toHaveAttribute("src", originRe, { timeout: 15_000 });
    previewOrigin = new URL((await frame.getAttribute("src")) ?? "").origin;
    expect(previewOrigin, "the pane landed on the per-tab preview origin").toMatch(originRe);
    // Wait until the frame has actually loaded against the live listener, so the
    // later fallback assertion is a real transition rather than the initial load.
    await expect.poll(async () => {
      const f = page.frames().find((x) => x.url().startsWith(previewOrigin));
      return f !== undefined && f.url() !== "about:blank";
    }, { timeout: 15_000 }).toBe(true);

    // PHASE 2 — drop the browser's path to the preview port, modeling the ssh
    // forward being removed while the daemon stays bound. Block EVERY navigation
    // to the preview port (the probe frame's afprobe.localhost:<port> AND the pane's
    // af<label>.localhost:<port>). The daemon's own listener stays up and keeps
    // vending the same brand: exactly the surviving trigger in the report.
    await page.route(`http://${PREVIEW_PROBE_HOST}:${previewPort}/**`, (route) => route.abort("connectionrefused"));
    await page.route(`${previewOrigin}/**`, (route) => route.abort("connectionrefused"));

    // PHASE 3 — click ↻ / Retry. BEFORE the fix `previewOriginReachable` returned
    // the cached `true` WITHOUT re-probing and the frame was set to the dead origin
    // (no fallback, no recovery). AFTER the fix the `fresh` flag deletes the cached
    // entry; the re-probe's frame is aborted (connectionrefused) → times out →
    // `false` → `resolvePreviewSrc` returns "" → the pane falls back to the
    // same-origin mirror, which is served from the main control port (still up).
    const reload = page.locator(".af-term-host .af-pane-host").locator("button.af-webpane-reload").first();
    await expect(reload).toBeVisible({ timeout: 15_000 });
    await reload.click();

    // The mirror fallback: the frame's src is the same-origin /v1/webtab/ mirror,
    // NOT the dead per-tab origin.
    await expect.poll(async () => (await frame.getAttribute("src")) ?? "", { timeout: 15_000 }).toMatch(/\/v1\/webtab\//);
    const afterSrc = (await frame.getAttribute("src")) ?? "";
    expect(afterSrc, "↻ must not re-navigate to the dead per-tab origin").not.toMatch(originRe);
  } finally {
    await page.unroute(`http://${PREVIEW_PROBE_HOST}:${previewPort}/**`).catch(() => {});
    await page.unroute(`${previewOrigin}/**`).catch(() => {});
    setPreview("");
    await page.reload();
  }
});

test("web tab (#1810): closing a LOWER tab leaves an open preview on its OWN dev server", REAL_FIXTURE, async () => {
  // The #1810 misroute, end to end. This session's tabs are [agent, lower, mis,
  // after]; a pane opens on "mis" (index 2, the vite-shaped server). Closing "lower"
  // shifts mis 2->1 and after 3->2, so an ORDINAL-keyed iframe would start serving
  // "after" — the OTHER dev server, at HTTP 200, with no error and no reload. The
  // stable-id route makes that impossible.
  await row(page, SESSION_MIS).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar.locator(".af-tab", { hasText: "lower" })).toHaveCount(1, { timeout: 15_000 });

  await tabbar.locator(".af-tab", { hasText: "mis" }).click();
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  const framed = page.frameLocator(".af-webframe");
  await expect(framed.locator("#marker")).toHaveText(VITE_MARKER, { timeout: 15_000 });

  // Stamp the live iframe: the expando survives only if this exact element stays
  // mounted. Id-keying means a mere ordinal shift no longer forces a remount, so the
  // dev server's in-page state is kept too.
  await page.evaluate(() => {
    const f = document.querySelector(".af-term-host .af-pane-host iframe.af-webframe") as
      | (HTMLIFrameElement & { __afStamp?: string })
      | null;
    if (f) {
      f.__afStamp = "af-not-remounted";
    }
  });

  // The developer closes an UNRELATED, LOWER tab.
  await tabbar.locator(".af-tab", { hasText: "lower" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab", { hasText: "lower" })).toHaveCount(0, { timeout: 30_000 });
  // The shift really happened — without this the assertion below proves nothing.
  await expect(tabbar.locator(".af-tab")).toHaveCount(3, { timeout: 30_000 });

  // THE ASSERTION: the pane still shows mis's OWN dev server. Under the ordinal route
  // this read WEBTAB_LOCAL_MARKER — a different app, silently.
  await expect(framed.locator("#marker")).toHaveText(VITE_MARKER, { timeout: 15_000 });
  await expect(framed.locator("#marker")).not.toHaveText(WEBTAB_LOCAL_MARKER);
  // Still the same frame element: followed, not torn down.
  const stamp = await page.evaluate(() => {
    const f = document.querySelector(".af-term-host .af-pane-host iframe.af-webframe") as
      | (HTMLIFrameElement & { __afStamp?: string })
      | null;
    return f?.__afStamp ?? null;
  });
  expect(stamp).toBe("af-not-remounted");
});

test("web tab (#1809): a web tab survives archive -> restore and still renders through the proxy", REAL_FIXTURE, async () => {
  // The harness already drove the issue's CLI repro end to end against the real
  // daemon: this session was given a web tab ("webpreview" -> the loopback server)
  // plus a process tab ("watcher"), then archived and restored. Archive used to
  // truncate the tab roster to the agent tab, erasing the URL with no way to get it
  // back. Assert the restored session is whole and its web tab is LIVE, not just a
  // surviving row.
  await row(page, SESSION_WEB_RESTORED).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar).toBeVisible();

  const restoredTab = tabbar.locator(".af-tab", { hasText: "webpreview" });
  await expect(restoredTab).toHaveCount(1);
  // The process tab does NOT come back: its tmux was torn down at archive time
  // (#1028). The fix is kind-aware, not a blanket "keep every tab".
  await expect(tabbar.locator(".af-tab", { hasText: "watcher" })).toHaveCount(0);

  // The restored web tab renders through the SAME-ORIGIN daemon proxy...
  await restoredTab.click();
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  await expect(frame).toHaveAttribute("src", /\/v1\/webtab\//);

  // ...and the proxy relays real content from the still-live target, so the URL
  // survived the round trip intact rather than coming back as an empty shell.
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER, {
    timeout: 15_000,
  });
});

test("web tab (#1809 follow-up): an ARCHIVED session's preserved web tab is inert — placeholder, no proxy, no ×", REAL_FIXTURE, async () => {
  // The harness left this session archived holding a preserved web tab (and already
  // proved the CLI refuses to delete it). Preserving the URL must not make an
  // archived session live again: the target is a loopback address whose dev server
  // is gone and whose port may now host something else.
  //
  // Archived rows are hidden by default (feat: hide archived by default), so reveal
  // them to reach this one — and put the filter back before leaving.
  await setFilter(page, "archived", true);
  await row(page, SESSION_WEB_SHELVED).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  const shelvedTab = tabbar.locator(".af-tab", { hasText: "shelvedweb" });
  await expect(shelvedTab).toHaveCount(1, { timeout: 15_000 });

  // The × is withdrawn: clicking it would strip the very URL the archive preserved,
  // and the daemon would refuse anyway — so the affordance must not be offered.
  await expect(shelvedTab.locator(".af-tab-close")).toHaveCount(0);
  // Creation does not vanish: the session actions menu names the restore step
  // instead of looking indistinguishable from a product with no tab-create feature (#2077).
  await expect(page.locator(".af-term-new-shell")).toBeHidden();
  await expect(page.locator(".af-term-new-vscode")).toBeHidden();
  await openSessionActions(page);
  const unavailable = page.locator(".af-term-menu .af-tab-new-unavailable");
  await expect(unavailable).toBeVisible();
  await expect(unavailable).toHaveText("Restore this session to create tabs");
  await page.keyboard.press("Escape");

  await shelvedTab.click();

  // The pane shows the archived placeholder instead of a frame...
  const archived = page.locator(".af-webpane-fallback.af-webpane-archived");
  await expect(archived).toBeVisible({ timeout: 15_000 });
  await expect(archived).toContainText("archived");
  // ...the iframe is hidden and never had a src assigned at all, so no proxy request
  // is issued — this is the assertion that would fail if the pane merely overlaid a
  // loaded frame with the placeholder.
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toBeHidden();
  expect(await frame.getAttribute("src")).toBeNull();
  // ...and the live target's content is nowhere on the page.
  await expect(page.locator(".af-term-host")).not.toContainText(WEBTAB_LOCAL_MARKER);
  // The "open ↗" escape hatch is withdrawn too: it would only hit the refusing proxy.
  await expect(page.locator(".af-webpane-open:visible")).toHaveCount(0);
  // ...as is ↻: an archived session is inert by design, so the frame is never
  // pointed anywhere and there is nothing to refetch. Restoring the session is the
  // real next step, which is what the placeholder above says.
  await expect(
    page.locator(".af-term-host .af-webpane-reload:visible"),
    "an archived pane must not offer a ↻ that cannot reload",
  ).toHaveCount(0);

  await resetFilter(page);
});

test("web tab (item A / Sachin): an external tab shows af's fallback + a working open link, NEVER the browser's raw refusal", REAL_FIXTURE, async () => {
  // The bug: an external site that sends X-Frame-Options renders the BROWSER'S OWN
  // "refused to connect" page inside the iframe — and that block page FIRES the iframe
  // `load` event, so the old onLoad hid the fallback and revealed the raw refusal. The
  // frame's opaque origin is unreadable, so a working embed and a block page are
  // indistinguishable, and only the refusal is forbidden. So af no longer frames an
  // external target at all: the designed fallback is the whole surface.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  const externalTab = tabbar.locator(".af-tab", { hasText: "external" });
  await expect(externalTab).toHaveCount(1);
  await externalTab.click();

  // af's calm fallback is the persistent, primary state — shown at once, not after a
  // timeout, and not gated on any load.
  const fallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-external");
  await expect(fallback).toBeVisible({ timeout: 15_000 });
  await expect(fallback).toContainText("This site may block embedding.");
  // ...with a WORKING open link at the external URL (the fallback's own, and the bar's).
  await expect(fallback.locator("a.af-webpane-fallback-link")).toHaveAttribute("href", WEBTAB_EXTERNAL_URL);
  await expect(page.locator("a.af-webpane-open")).toHaveAttribute("href", WEBTAB_EXTERNAL_URL);
  await expect(page.locator("a.af-webpane-open")).toBeVisible();

  // ...and NO ↻, because this pane has nothing it could reload. The frame is never
  // navigated here by design, so pressing it re-ran load() straight back onto this
  // same card: no fetch, no navigation, no change, no explanation — a control that is
  // present and does nothing, which reads as af being broken and offers no next step.
  // The working escape is the open link asserted just above; that is the whole point
  // of withdrawing this one rather than leaving it to be discovered as inert.
  await expect(
    page.locator(".af-term-host .af-webpane-reload:visible"),
    "an external pane must not offer a ↻ that cannot reload",
  ).toHaveCount(0);

  // The frame is never pointed at the target — so the browser can never render a
  // refusal page in it. This is the structural guarantee: no src, no navigation, no
  // raw refusal possible, no request made to the external host at all.
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toBeHidden();
  expect(await frame.getAttribute("src"), "an external frame must never be navigated").toBeNull();

  // The regression itself: a block page fires `load`. Dispatch one and prove it can no
  // longer reveal the frame — there is no onLoad left to un-hide the fallback.
  await frame.dispatchEvent("load");
  await expect(fallback, "a synthetic load must not reveal a bare frame").toBeVisible();
  await expect(frame).toBeHidden();
  expect(await frame.getAttribute("src")).toBeNull();
});

test("web tab (feat): a tab with no target URL renders a clean fallback, not a blank pane", REAL_FIXTURE, async () => {
  // The URL-less web tab is a malformed/older record that no API can mint — three
  // guards refuse an empty target — so the harness writes it the way an older version
  // would have, straight into the daemon's own store before it boots
  // (web-selftest-entry.sh). It is therefore REAL here: the daemon serves it on the
  // Snapshot AND on every session.updated, so nothing can contradict it mid-test.
  //
  // This used to rewrite the Snapshot in the browser to inject the tab. That mock
  // patched only ONE plane, so any session.updated — which a tab change now emits
  // (#1812) — replaced the projection with the real roster and deleted the injected
  // tab out from under the assertion below: an intermittent, entirely fictional
  // failure (#1818). Seeding it for real is what removes the race; there is no reload,
  // no route, and no retry left to prop it up.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  const nourlTab = tabbar.locator(".af-tab", { hasText: NOURL_TAB });
  await expect(nourlTab).toHaveCount(1, { timeout: 15_000 });
  await nourlTab.click();

  // A clean fallback (no broken iframe), not a blank pane.
  const fallback = page.locator(".af-term-host .af-pane-host .af-webpane-fallback");
  await expect(fallback).toBeVisible({ timeout: 10_000 });
  await expect(fallback).toContainText("no URL");
  // The "open ↗" link is WITHDRAWN — there is nothing to open. This asserts the
  // `hidden` actually takes effect: .af-webpane-open carries an author `display`
  // rule, which outranks the UA [hidden] rule, so hiding it needs an explicit
  // [hidden] override in styles.css. Without that this link renders and goes nowhere
  // (the state #1827's voice polish silently left it in until #1809 caught it).
  await expect(page.locator(".af-webpane-open:visible")).toHaveCount(0);
  // ↻ is withdrawn for the same reason and with the same CSS caveat: with no target
  // there is nothing to reload, and this branch returns before the click listener is
  // even attached — so the button was not merely useless, it was unwired.
  await expect(
    page.locator(".af-term-host .af-webpane-reload:visible"),
    "a URL-less pane must not offer a ↻ that cannot reload",
  ).toHaveCount(0);
});

test("split panes (fix): a WEB/iframe pane doesn't swallow a tab drag — dropping on its edge splits", REAL_FIXTURE, async () => {
  // The bug: dragover/drop over an <iframe> go to the FRAMED document, so a pane showing a
  // web tab ate the drag — no drop zone, no split, "nothing happens". The fix makes pane
  // iframes pointer-events:none for the duration of a drag, so the drag reaches the pane.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  await tabbar.locator(".af-tab", { hasText: "preview" }).click();
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

  // Drag the Agent tab onto the RIGHT edge of the iframe pane. The drop point is over the
  // frame, exactly where a user aims.
  const res = await dragTabOntoPaneHitTested(page, "Agent", "right");
  // The drag reached the parent document rather than being taken by the frame — the bug
  // itself, asserted directly. Before the fix this is `true` and the split below never
  // happens.
  expect(res.swallowed).toBe(false);

  // The split really happened: two panes, the web tab's iframe alongside a live xterm.
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .af-pane.af-pane-multi")).toHaveCount(2);
  await expect(page.locator(".af-term-host iframe.af-webframe")).toHaveCount(1);
  await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);
  // The framed content survived the split — still the proxied dev server, not a blank pane.
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER, {
    timeout: 15_000,
  });

  // Collapse back to a single pane for the flows that follow.
  const termPane = page.locator(".af-term-host .af-pane", { hasNot: page.locator("iframe.af-webframe") });
  await termPane.locator(".af-pane-close").click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
});

test("split panes (fix): the WEB tab itself drags onto a terminal pane edge and splits", REAL_FIXTURE, async () => {
  // The mirror of the case above: the web tab as the drag SOURCE, dropped on a terminal
  // pane. The target isn't framed, so this proves the fix didn't break the ordinary path.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  await tabbar.locator(".af-tab", { hasText: "Agent" }).click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);
  await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);

  await dragTabOntoPaneHitTested(page, "preview", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  // One pane is the web tab's iframe, the other the agent's terminal.
  await expect(page.locator(".af-term-host iframe.af-webframe")).toHaveCount(1, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);

  const webPane = page.locator(".af-term-host .af-pane", { has: page.locator("iframe.af-webframe") });
  await webPane.locator(".af-pane-close").click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
});

test("split panes (#1817 follow-up): Alt+j onto a WEB pane returns the keyboard to the rail, not the pane you left", REAL_FIXTURE, async () => {
  // The cyclePane half of the SplitView.focus() boolean contract. nav.ts resolves Alt+j/k
  // in EITHER mode, ahead of the terminal branch, so a user ATTACHED to a terminal pane can
  // cycle onto an iframe pane that has no xterm to receive the keyboard. When cyclePane
  // ignored the boolean, focus() silently no-opped and the pane the user cycled AWAY from
  // kept DOM focus: the header highlighted the web pane while keystrokes still went to the
  // agent — a silent WRONG target, worse than the silent no-target on the create path.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  await tabbar.locator(".af-tab", { hasText: "Agent" }).click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

  await dragTabOntoPaneHitTested(page, "preview", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await expect(page.locator(".af-term-host iframe.af-webframe")).toHaveCount(1, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .xterm")).toHaveCount(1);

  // The precondition: really attached, with a real xterm holding the keyboard. (Clicking
  // the terminal directly — rail+Enter would attach the FOCUSED pane, which the drop just
  // made the web one.)
  await page.locator(".af-term-host .xterm").click();
  await expect(page.locator(".af-app.af-kb-terminal")).toBeVisible();

  // Alt+j cycles pane focus onto the web pane. There is no terminal to hand the keyboard
  // to, so it must come back to the rail rather than stay with the agent behind us.
  await page.keyboard.press("Alt+j");
  await expect(
    page.locator(".af-app.af-kb-rail"),
    "cycling onto a pane with no terminal must release the keyboard to the rail",
  ).toBeVisible();

  // Proof the keyboard really is the rail's: a bare j navigates instead of reaching the
  // agent we cycled away from.
  //
  // Assert the invariant the chord actually depends on, not just the CSS class (#2893).
  // index.ts's document-level handler returns early when a native control holds focus
  // (isNativeControl), so `.af-kb-rail` being visible does NOT mean `j` will be
  // delivered — that gap is what #2857 found under ensureRailOnSessions, and this test
  // presses a chord without that helper.
  await expect(row(page, SESSION_WEB)).toHaveClass(/af-row-selected/);
  await expect
    .poll(() => page.evaluate(() => document.activeElement?.tagName ?? ""), {
      message: "no native control may hold focus, or the document-level key handler never sees the j",
      timeout: 5_000,
    })
    .toBe("BODY");
  await page.keyboard.press("j");
  await expect(
    row(page, SESSION_WEB),
    "j must navigate the rail, not land in the terminal we cycled away from",
  ).not.toHaveClass(/af-row-selected/);
  await page.keyboard.press("k");
  await expect(row(page, SESSION_WEB)).toHaveClass(/af-row-selected/);

  // Leave one pane behind, exactly as the tests around this one do.
  const webPane = page.locator(".af-term-host .af-pane", { has: page.locator("iframe.af-webframe") });
  await webPane.locator(".af-pane-close").click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
});

test("split panes (#1737 a11y): Enter on the keyboard-focused pane-close × closes the pane (Space parity)", REAL_FIXTURE, async () => {
  // The bug: onKeydown's native-control exemption used `!inTerminal`, so the per-pane close
  // <button> (rendered INSIDE termHost by SplitView, unlike af-term-head's buttons which are
  // a SIBLING of termHost) was NOT exempted. Enter on the focused × flowed to decideKey,
  // which in rail mode with a selection returned {kind:"attach"}, so onKeydown preventDefault'd
  // the button's native Enter→click and focusTerminal()'d instead — the pane stayed open while
  // Space still activated it. The fix keys the exemption on the xterm <textarea> tag, not on
  // "anything in termHost", so every native control EXCEPT the xterm textarea keeps its keys.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await resetToAgentTab(page);
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  // Give A a second tab, so there is a distinct tab to drag into a split (dragging the only
  // tab onto itself just moves it — no split).
  const tabbar = page.locator(".af-tabbar");
  await createTerminalTab(page);
  await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

  // Drag the Agent tab (index 0) onto the RIGHT edge → the pane splits into two.
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .af-pane.af-pane-multi")).toHaveCount(2);

  // The × is inside termHost (the bug's root cause): prove the containment the guard saw, so
  // this test stays readable as "the exemption must cover a button inside termHost too".
  const inTermHost = await page.evaluate(() => {
    const btn = document.querySelector(".af-pane-close");
    return btn ? document.querySelector(".af-term-host")!.contains(btn) : false;
  });
  expect(inTermHost, "the pane-close button lives inside .af-term-host").toBe(true);

  // Detach to the rail so state.focus is "rail" — the exact mode that resolves Enter→attach,
  // i.e. the path that used to hijack the ×'s Enter before the fix.
  await page.keyboard.press("Control+]");
  await expect(page.locator(".af-app.af-kb-rail")).toBeVisible();

  // Keyboard-focus the × of one pane (NOT a click). Tabbing from outside termHost lands on it
  // because paneChrome's head precedes .af-pane-host in DOM order (split.ts:979).
  const pane = page.locator(".af-term-host .af-pane").first();
  const closeBtn = pane.locator(".af-pane-close");
  await closeBtn.focus();
  await expect(closeBtn).toBeFocused();

  // G1/G5: Enter must activate the button (native button activation) and close the pane —
  // exactly as Space already did. The pane count drops 2 → 1…
  await page.keyboard.press("Enter");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  // …and the underlying tab is NOT closed (closing a pane is NOT closing a tab).
  await expect(tabbar.locator(".af-tab")).toHaveCount(2);

  // Restore A to a single tab for the flows that follow.
  await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
});

test("split panes (#1737 a11y): Space still closes the focused ×; Escape does NOT close the pane", REAL_FIXTURE, async () => {
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await resetToAgentTab(page);
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  const tabbar = page.locator(".af-tabbar");
  await createTerminalTab(page);
  await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await page.keyboard.press("Control+]");
  await expect(page.locator(".af-app.af-kb-rail")).toBeVisible();

  // G5 (no regression): Space still closes the focused × (decideKey returns {kind:"none"} for
  // Space, so onKeydown never preventDefaults, and the button's native Space→click fires).
  const pane = page.locator(".af-term-host .af-pane").first();
  await pane.locator(".af-pane-close").focus();
  await expect(pane.locator(".af-pane-close")).toBeFocused();
  await page.keyboard.press("Space");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  await expect(tabbar.locator(".af-tab")).toHaveCount(2);

  // Re-split for the Escape assertion. The two original tabs (Agent + Terminal) are still
  // present — closing a pane does NOT close a tab — so re-drag the Agent tab into a split
  // without creating a third tab.
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await page.keyboard.press("Control+]");

  // G6: Escape on the focused × must NOT close the pane. decideKey returns {kind:"none"} for
  // Escape in rail mode (no modal, not terminal mode), so onKeydown does not preventDefault;
  // a <button>'s native Escape is a no-op. The pane count stays at 2.
  const pane2 = page.locator(".af-term-host .af-pane").first();
  await pane2.locator(".af-pane-close").focus();
  await expect(pane2.locator(".af-pane-close")).toBeFocused();
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2);

  // Cleanup: collapse back to a single tab for the flows that follow.
  await pane2.locator(".af-pane-close").click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
});

test("split panes (fix): a pane iframe is inert ONLY while dragging — normal interaction is untouched", REAL_FIXTURE, async () => {
  // The fix must not cost the web tab its interactivity: the frame is inert for the drag
  // and immediately usable again afterwards. Both states are asserted on the live frame.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await page.locator(".af-tabbar .af-tab", { hasText: "preview" }).click();
  await expect(page.locator(".af-term-host iframe.af-webframe")).toHaveCount(1, { timeout: 15_000 });

  const framePointerEvents = () =>
    page.evaluate(() => {
      const f = document.querySelector(".af-term-host iframe.af-webframe");
      return f ? getComputedStyle(f).pointerEvents : "missing";
    });

  // At rest the frame takes the pointer — clicks and scrolls inside the preview work.
  expect(await framePointerEvents()).toBe("auto");

  // Mid-drag it is inert, which is what lets the drag through to the pane.
  await page.evaluate(() => {
    const tab = [...document.querySelectorAll(".af-tabbar .af-tab")].find((t) => t.textContent?.includes("Agent"));
    tab?.dispatchEvent(new DragEvent("dragstart", { bubbles: true, cancelable: true, dataTransfer: new DataTransfer() }));
  });
  expect(await framePointerEvents()).toBe("none");

  // dragend restores it. (A drag whose source is replaced mid-drag is covered by the bar
  // rebuild clearing the same flag — see the #1737 stuck-state test above — so the frame
  // can't be left dead either way.)
  await page.evaluate(() => {
    const tab = [...document.querySelectorAll(".af-tabbar .af-tab")].find((t) => t.textContent?.includes("Agent"));
    tab?.dispatchEvent(new DragEvent("dragend", { bubbles: true, dataTransfer: new DataTransfer() }));
  });
  expect(await framePointerEvents()).toBe("auto");
});

test("web tab (feat): a surviving web tab that only SHIFTS ordinal is followed, not remounted (#1779)", REAL_FIXTURE, async () => {
  // Ordering note: this consumes probe-web's "preview" tab, so it must stay AFTER the
  // web-tab tests above that rely on it.
  //
  // A pane shows the EXTERNAL web tab (index 2). A lower tab is closed, so the tab it
  // shows shifts to index 1. Nothing about that tab changed — and an external tab's
  // iframe src is the target URL, which encodes no ordinal — so the frame must be
  // FOLLOWED in place. Remounting would reload it and drop its in-page state.
  //
  // (A PROXIED tab used to be the opposite case and had to remount, because its src
  // was /v1/webtab/{session}/{ORDINAL}/. Since #1810 keyed that route by the stable
  // tab id, no web pane's address embeds an ordinal and both kinds are followed —
  // see the #1810 test above, which asserts it on a proxied pane.)
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar.locator(".af-tab", { hasText: "preview" })).toHaveCount(1, { timeout: 15_000 });

  await tabbar.locator(".af-tab", { hasText: "external" }).click();
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  // An external tab is now frameless (item A): its pane shows af's fallback, not the
  // site. But the no-remount property this test turns on is unchanged — the iframe
  // ELEMENT still lives in the pane (hidden, no src), so stamping it and watching the
  // stamp survive an ordinal shift proves the pane was FOLLOWED, not rebuilt, exactly
  // as before. The external fallback's presence is what marks it as the external tab.
  const externalFallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-external");
  await expect(externalFallback).toBeVisible();

  // Stamp the iframe element. An expando rides the DOM node itself, so it survives if
  // and only if this exact element is still mounted — a remount builds a fresh one.
  await page.evaluate(() => {
    const f = document.querySelector(".af-term-host .af-pane-host iframe.af-webframe") as
      | (HTMLIFrameElement & { __afStamp?: string })
      | null;
    if (f) {
      f.__afStamp = "af-not-remounted";
    }
  });

  // Close the LOWER "preview" tab: the shown external tab shifts from index 2 to 1.
  await tabbar.locator(".af-tab", { hasText: "preview" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab", { hasText: "preview" })).toHaveCount(0, { timeout: 30_000 });
  // The shift really happened — without this the assertion below would prove nothing.
  // Asserted as "external now sits at ordinal 1", not as a roster total (#1863): probe-web
  // permanently carries the seeded URL-less tab (#1818), and any tab mutation republishes
  // the roster (#1812), so a total is both bigger than it looks and free to move under the
  // assertion. The ordinal is the thing this test actually turns on — [Agent, preview,
  // external, nourl] before the close, [Agent, external, nourl] after, so "external"
  // shifts 2 → 1. data-tab-index is the roster index the bar rendered it at.
  await expect(tabbar.locator('.af-tab[data-tab-index="1"] .af-tab-label')).toHaveText("external", {
    timeout: 30_000,
  });

  // The pane still shows the SAME tab, through the SAME iframe element.
  await expect(frame).toHaveCount(1);
  await expect(externalFallback).toBeVisible();
  const stamp = await page.evaluate(() => {
    const f = document.querySelector(".af-term-host .af-pane-host iframe.af-webframe") as
      | (HTMLIFrameElement & { __afStamp?: string })
      | null;
    return f?.__afStamp ?? null;
  });
  expect(stamp).toBe("af-not-remounted");
});

// Ordering note: the #1779 test above consumed probe-web's "preview" tab, so the
// session's tabs here are [Agent, external] and "external" is the non-agent tab these
// two use as the retained pane.

test("tabs (#1855): re-selecting the SAME session leaves the bar on the tab the pane shows, not Agent", REAL_FIXTURE, async () => {
  // Selecting a session asserted `activeTab: 0` about a layout it had already retained:
  // the tree still pointed at tab N, so the bar highlighted Agent while the pane kept
  // showing N. Re-selecting the session you are ALREADY on is the shortest proof —
  // setSession's same-session branch finds nothing changed, so report() (the only
  // writer of activeTab) never fires and the reset is never undone.
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");

  // Park the pane on "external" (index 1) via a REAL index change (0 then 1): clicking
  // the tab you are already on is itself a no-op report, so it could not establish this
  // precondition on a desynced store.
  await tabbar.locator(".af-tab", { hasText: "Agent" }).click();
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
  await tabbar.locator(".af-tab", { hasText: "external" }).click();
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("external");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });

  // Click the row that is already selected. The pane is untouched (same session, same
  // tree) — so the bar must still name the tab it is showing. External tabs are
  // frameless (item A), so the external fallback's presence is the "pane still shows
  // external" signal, and the active label is the bar's claim under test.
  await row(page, SESSION_WEB).click();
  await expect(frame).toHaveCount(1);
  await expect(page.locator(".af-term-host .af-webpane-fallback.af-webpane-external")).toBeVisible();
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("external");
});

test("tabs (#1855): switching away and back keeps activeTab on the visible pane — and the next close doesn't yank it to Agent", REAL_FIXTURE, async () => {
  // The issue's own repro. It needs the re-entry to settle on the SAME focused index the
  // last report carried: report() dedups on (focusedTab, shownTabs, paneCount), so an
  // identical index makes it early-return and the `activeTab: 0` reset stands
  // uncorrected. probe-web is re-entered on tab 1 ("external"), so probe-b is parked on
  // ITS tab 1 to collide.
  const tabbar = page.locator(".af-tabbar");
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");

  // A throwaway terminal tab on probe-web, so there is a tab to close later that is
  // NEITHER the agent tab nor the active one — closing it must not move the pane.
  //
  // Waited on BY NAME, never by a roster total (#1863). probe-web permanently carries the
  // seeded URL-less tab (#1818), so its roster here is [Agent, external, nourl] and the
  // old "3 tabs" wait was ALREADY satisfied before the + click even landed — it passed
  // instantly against the pre-create roster and let the test race ahead of the
  // precondition it was there to establish. The tab's own name can't be true early, and
  // it stays true across the session.updated rebuild the create publishes (#1812).
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await createTerminalTab(page);
  const throwaway = tabbar.locator(".af-tab", { hasText: "Terminal" });
  await expect(throwaway).toHaveCount(1, { timeout: 30_000 });
  // The create attaches the new tab, so the pane is on it — which is what makes the
  // "external" click below the real index change this test needs going in.
  await expect(throwaway).toHaveClass(/af-tab-active/, { timeout: 30_000 });

  // Park probe-web on "external" (index 1) — an index change, so the store is truthful
  // going in.
  await tabbar.locator(".af-tab", { hasText: "external" }).click();
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("external");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });

  // Switch away, and leave probe-b focused on its own tab 1 (create also attaches),
  // so the last reported focused tab is 1 — the collision.
  await row(page, SESSION_B).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await createTerminalTab(page);
  await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal");

  // Back to probe-web: the retained pane still shows "external", so the bar must too.
  // External is frameless (item A); the external fallback marks the shown tab.
  await row(page, SESSION_WEB).click();
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  await expect(page.locator(".af-term-host .af-webpane-fallback.af-webpane-external")).toBeVisible();
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("external");

  // Closing an UNRELATED tab (the throwaway, to the RIGHT of the active one) leaves the
  // pane where it was. With a stale activeTab the close arithmetic read 0 and re-pointed
  // the pane at Agent, tearing down the live iframe.
  // (The bar always renders the SELECTED session, and probe-web is selected here, so
  // `throwaway` resolves against probe-web's Terminal — not the one probe-b grew above.)
  await throwaway.locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  // Again by name (#1863): the disappearance of THIS tab is the event being waited on,
  // and the seeded nourl tab means the surviving total is 3, not 2.
  await expect(throwaway).toHaveCount(0, { timeout: 30_000 });
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("external");
  await expect(frame).toHaveCount(1);

  // Restore probe-b's tab set for the flows that follow.
  await row(page, SESSION_B).click();
  await expect(tabbar.locator(".af-tab", { hasText: "Terminal" })).toHaveCount(1);
  await tabbar.locator(".af-tab", { hasText: "Terminal" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect(tabbar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
});

test("split panes (feat): logout clears retained trees — a fresh login shows the single-leaf default", REAL_FIXTURE, async () => {
  // Split A into two panes.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  await createTerminalTab(page);
  await expect(tabbar.locator(".af-tab")).toHaveCount(2, { timeout: 30_000 });
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });

  // Log out, then reconnect (tokenless loopback: the no-auth login offers a single
  // Connect button, no token to paste).
  await page.locator('.af-viewtab[data-view="config"]').click();
  await page.locator(".af-config-disconnect").click();
  await expect(page.locator(".af-login")).toBeVisible();
  await page.locator(".af-login button.af-primary").click();
  await expect(page.locator(".af-app")).toBeVisible();
  await expect(page.locator(".af-app")).toHaveAttribute("data-live", "open");

  // Re-select A: the retained split was cleared on logout, so it opens as a SINGLE
  // pane (the zero-config default), not the previous two-pane split.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1);

  // Restore A to a single tab (the shell tab survived on the daemon; only the pane
  // was gone) for the later create/kill/archive flows.
  const bar = page.locator(".af-tabbar");
  const shellTab = bar.locator(".af-tab", { hasText: "Terminal" });
  if ((await shellTab.count()) > 0) {
    await shellTab.locator(".af-tab-close").click();
    await page.getByRole("button", { name: "Delete tab", exact: true }).click();
    await expect(bar.locator(".af-tab")).toHaveCount(1, { timeout: 30_000 });
  }
});

test("project switcher (redesign PR2): lists projects with counts; selecting one scopes + swaps the rail; persists", REAL_FIXTURE, async () => {
  // The top-right switcher shows the current (default) project — the first repo.
  const switcher = page.locator(".af-project-switch");
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");

  // Open the menu: it lists every project — the two session repos AND the task-only
  // repo (the cross-project glance that replaces the old all-projects rail), each with
  // its per-project count meta.
  await switcher.click();
  const menu = page.locator(".af-project-menu");
  await expect(menu).toBeVisible();
  const items = menu.locator(".af-project-item");
  await expect(items).toHaveCount(3);
  const currentItem = menu.locator(".af-project-item-current");
  await expect(currentItem.locator(".af-project-item-name")).toHaveText("mock-repo");
  // The second project (a session repo) shows its session count; the third (task-only,
  // no session) shows its task count — proof it's derived from sessions OR tasks.
  await expect(projectItem(page, "mock-repo-2").locator(".af-project-item-meta")).toContainText("1 session");
  await expect(projectItem(page, "mock-repo-3").locator(".af-project-item-meta")).toContainText("1 task");

  // Select the second project: the rail SWAPS to it — only SESSION_C shows, and the
  // first repo's A/B are gone (proof the rail is scoped to ONE project, the behavior
  // this PR replaces).
  await projectItem(page, "mock-repo-2").click();
  await expect(menu).toBeHidden();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-2");
  await expect(row(page, SESSION_C)).toBeVisible();
  await expect(row(page, SESSION_A)).toHaveCount(0);
  await expect(row(page, SESSION_B)).toHaveCount(0);

  // The choice persists across a reload (localStorage): the second project is still
  // selected and its rail still shows only SESSION_C.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-2");
  await assertRealRailFixture(page, SESSION_C);
  await expect(row(page, SESSION_C)).toBeVisible();
  await expect(row(page, SESSION_A)).toHaveCount(0);

  // Switch back to the first project so the following rail-driven flows (tabs, create,
  // kill, archive) see A/B again. Persisted as the first repo for the rest of the run.
  await switcher.click();
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
  await expect(row(page, SESSION_A)).toBeVisible();
  await expect(row(page, SESSION_B)).toBeVisible();
});

test("#2276: selecting the reconciled project repairs a stale persisted choice", REAL_FIXTURE, async ({ browser }) => {
  const fixtureRepo = process.env.AF_MOCK_REPO;
  expect(fixtureRepo, "the real-project persistence regression needs AF_MOCK_REPO").toBeTruthy();

  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await expect(p.locator(".af-project-switch-name")).toHaveText("mock-repo");

    // Reproduce the state left by a project disappearing: reconciliation has already
    // selected a valid fallback in memory, but localStorage still names the vanished
    // project. Clicking the checked project is the user's explicit choice to keep it,
    // so it must repair storage even though the in-memory scope does not change.
    await p.evaluate((stale) => localStorage.setItem("af-project", stale), `${fixtureRepo}-deleted`);
    await p.locator(".af-project-switch").click();
    const current = projectItem(p, "mock-repo");
    await expect(current).toHaveAttribute("aria-selected", "true");
    await current.click();
    await expect(p.locator(".af-project-menu")).toBeHidden();

    expect(await p.evaluate(() => localStorage.getItem("af-project"))).toBe(fixtureRepo);
  } finally {
    await ctx.close();
  }
});

// #8900: on a phone with a session open the app bar has no project name, so the
// drawer's heading is the project name, as a button onto the SAME menu. It
// unfolds in place under the heading; picking a project switches to it and
// keeps the drawer open on that project's sessions; closing puts the one menu
// back in the switcher.
test("#8900 phone: the drawer's project name opens the project list in place and keeps the drawer open", REAL_FIXTURE, async ({ browser }) => {
  const ctx = await browser.newContext({ viewport: { width: 375, height: 667 } });
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await p.locator(".af-nav-toggle").click();
    await row(p, SESSION_B).click();
    await expect(p.locator(".af-app")).toHaveClass(/af-session-first/);
    await expect(p.locator(".af-project-switch")).toBeHidden();

    await p.locator(".af-nav-toggle").click();
    await expect(p.locator(".af-app")).toHaveClass(/af-nav-open/);
    const heading = p.locator(".af-rail-head .af-rail-project");
    await expect(heading).toBeVisible();
    await expect(heading).toHaveText("mock-repo");
    await expect(p.locator(".af-rail-head .af-rail-title")).toBeHidden();
    await expect(p.locator(".af-project-menu"), "one menu, never a second list").toHaveCount(1);

    // From the keyboard: Enter opens it with focus left on the button, and
    // Escape from there closes it and keeps focus on the button.
    await heading.focus();
    await p.keyboard.press("Enter");
    await expect(p.locator(".af-rail-project-slot .af-project-menu")).toBeVisible();
    await p.keyboard.press("Escape");
    await expect(heading).toHaveAttribute("aria-expanded", "false");
    await expect(p.locator(".af-rail-project-slot .af-project-menu")).toHaveCount(0);
    await expect(heading).toBeFocused();

    await heading.click();
    await expect(heading).toHaveAttribute("aria-expanded", "true");
    await expect(p.locator(".af-rail-project-slot .af-project-menu")).toBeVisible();

    // A long project list (many projects) scrolls inside the drawer instead of
    // pushing the sessions out, down to 320x568. Extra rows are cloned into
    // the open list: what is checked is its box, not the rows.
    await p.setViewportSize({ width: 320, height: 568 });
    const box = await p.evaluate(() => {
      const menu = document.querySelector<HTMLElement>(".af-rail-project-slot .af-project-menu")!;
      const item = menu.querySelector(".af-project-item")!;
      for (let i = 0; i < 40; i++) {
        const clone = item.cloneNode(true) as HTMLElement;
        clone.dataset.clone = "1";
        menu.insertBefore(clone, item);
      }
      const list = document.querySelector(".af-rail-list")!.getBoundingClientRect();
      return { client: menu.clientHeight, scroll: menu.scrollHeight, overflow: getComputedStyle(menu).overflowY, listTop: list.top, viewport: innerHeight };
    });
    expect(box.scroll, "the cloned list is long").toBeGreaterThan(box.client);
    expect(box.overflow).toBe("auto");
    expect(box.client, "bounded to half the screen").toBeLessThanOrEqual(box.viewport / 2 + 1);
    expect(box.listTop, "the sessions stay on screen below it").toBeLessThan(box.viewport);
    await p.setViewportSize({ width: 375, height: 667 });
    await p.evaluate(() => document.querySelectorAll("[data-clone]").forEach((el) => el.remove()));
    await projectItem(p, "mock-repo-3").click();

    await expect(p.locator(".af-app"), "the drawer stays open on the new project").toHaveClass(/af-nav-open/);
    await expect(heading).toHaveText("mock-repo-3");
    await expect(heading).toHaveAttribute("aria-expanded", "false");
    await expect(p.locator(".af-rail-project-slot .af-project-menu")).toHaveCount(0);
    await expect(p.locator(".af-project-switch-wrap .af-project-menu"), "the menu is home again").toHaveCount(1);
  } finally {
    await ctx.close();
  }
});

test("task-only project (redesign PR2, Fix 1): a repo with a task but no session lists, scopes Tasks, and its delete is disabled", REAL_FIXTURE, async () => {
  // Select the task-only project (a third repo with a task but NO session). It lists in
  // the switcher (derived from sessions OR tasks), so its tasks stay reachable.
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo-3").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-3");

  // P4: the pane owns the condition/action; the rail keeps only its count.
  await expect(page.locator(".af-rail-empty-project")).toHaveCount(0);
  await expect(page.locator(".af-main .af-recovery h1")).toHaveText("No sessions");
  await expect(page.locator(".af-main .af-recovery button")).toHaveText("New session");

  // The delete-project action is DISABLED here — there are no live sessions to archive,
  // so it can never be a silent no-op (Greptile Fix 2). An archived-only repo, by the
  // same rule, is never even a project. Toggle the menu open, assert, then closed.
  await page.locator(".af-project-switch").click();
  await expect(page.locator(".af-project-menu .af-project-delete")).toBeDisabled();
  await page.locator(".af-project-switch").click();
  await expect(page.locator(".af-project-menu")).toBeHidden();

  // The Tasks view is scoped to this project: its task shows, and the first repo's
  // seeded task does NOT (proof the Tasks view operates within the selected project).
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const tasks = page.locator(".af-tasks");
  await expect(tasks).toBeVisible();
  await expect(tasks.locator(".af-task-row", { hasText: TASK3_NAME })).toHaveCount(1);
  await expect(tasks.locator(".af-task-row", { hasText: SEEDED_TASK })).toHaveCount(0);

  // Return to the first project + the sessions view for the following rail-driven flows.
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
  await expect(row(page, SESSION_A)).toBeVisible();
});

test("task-only project (redesign PR2, follow-on): add-task targets ITS repo, and a reload restores it as itself", REAL_FIXTURE, async () => {
  // Capture the AddTask request so we can prove it targeted the task-only project's
  // repo — not a session-derived one, and not blocked by the absence of a session.
  let addBody: { task?: { project_path?: string } } | null = null;
  await page.route("**/v1/AddTask", async (route) => {
    addBody = route.request().postDataJSON();
    await route.continue();
  });

  // Select the task-only project.
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo-3").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-3");

  // Fix 1: add a task from the Tasks view. The project picker DEFAULTS to this
  // (task-only) project, so submitting creates the task on mock-repo-3's repo, and the
  // form is not blocked despite the project having no session.
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const added = `mock3-added-${Date.now().toString(36)}`;
  await page.locator(".af-tasks-add").click();
  const modal = page.locator(".af-modal-card");
  await expect(modal).toBeVisible();
  await modal.locator('input[aria-label="Task name"]').fill(added);
  await setEveryNMinutes(modal, 5);
  await modal.locator('textarea[aria-label="Prompt"]').fill("echo mock3-added");
  await modal.locator("button.af-primary").click();

  await expect(page.locator(".af-tasks .af-task-row", { hasText: added })).toBeVisible({ timeout: 30_000 });
  await expect(modal).toBeHidden();
  // The task was created on the SELECTED task-only project's repo (mock-repo-3), not
  // another project's (mock-repo / mock-repo-2).
  expect(addBody?.task?.project_path, "AddTask must target the selected task-only project's repo").toContain(
    "mock-repo-3",
  );
  expect(addBody?.task?.project_path).not.toContain("mock-repo-2");
  await page.unroute("**/v1/AddTask");

  // Fix 2: reload. The persisted task-only selection restores AS ITSELF (a real
  // task-derived project), not a temporary session-backed fallback — and the Tasks
  // view scopes to it (its tasks show, another project's seeded task does not).
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-3");
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  await expect(page.locator(".af-tasks .af-task-row", { hasText: TASK3_NAME })).toHaveCount(1);
  await expect(page.locator(".af-tasks .af-task-row", { hasText: SEEDED_TASK })).toHaveCount(0);

  // Return to the first project + the sessions view for the following rail-driven flows.
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
  await expect(row(page, SESSION_A)).toBeVisible();
});

test("#2381: the manual-trigger fixture cannot also fire from its cron during the test window", () => {
  const boundary = new Date(2026, 6, 22, 9, 10, 0);
  const cron = manualTriggerFixtureCron(boundary);

  for (let offset = 0; offset <= 10; offset += 1) {
    const duringTest = new Date(boundary.getTime() + offset * 60_000);
    expect(cronMatchesMinute(cron, duringTest), `schedule ${cron} fires at +${offset} minutes`).toBe(false);
  }
});

test("#2588: a committed add refreshes and warns instead of inviting a duplicate", REAL_FIXTURE, async () => {
  let listCalls = 0;
  await page.route("**/v1/ListTasks", async (route) => {
    listCalls += 1;
    await route.continue();
  });
  await page.route("**/v1/AddTask", async (route) => {
    await route.fulfill({
      status: 500,
      contentType: "application/json",
      body: JSON.stringify({
        data: null,
        error: { message: "task was saved, but scheduler reload failed", code: "mutation_committed" },
      }),
    });
  });

  try {
    await page.locator('.af-viewtab[data-view="tasks"]').click();
    const tasks = page.locator(".af-tasks");
    await tasks.locator(".af-tasks-add").click();
    const modal = page.locator(".af-modal-card");
    await modal.locator('input[aria-label="Task name"]').fill("committed-add-probe");
    await setCustomCron(modal, manualTriggerFixtureCron(new Date()));
    await modal.locator('textarea[aria-label="Prompt"]').fill("echo committed");

    const beforeSubmit = listCalls;
    await modal.locator("button.af-primary").click();

    await expect(modal, "a committed add must leave the retryable create form").toBeHidden();
    await expect.poll(() => listCalls, { message: "a committed add must refresh the task projection" }).toBeGreaterThan(
      beforeSubmit,
    );
    await expect(page.locator(".af-toast")).toContainText("scheduler reload failed");
  } finally {
    await page.unroute("**/v1/AddTask");
    await page.unroute("**/v1/ListTasks");
  }
});

test("tasks view (#1592 PR8): list the seeded task; add / trigger / remove round-trips", REAL_FIXTURE, async () => {
  // Capture the task-mutation request bodies so we can prove every mutation carries
  // the STABLE task id — the add mints it client-side, and trigger/remove must send
  // that SAME id, never the (non-unique) name (the #1678 id-scoping class, PR8).
  let addedTaskId: string | undefined;
  let triggerId: string | undefined;
  let removeId: string | undefined;
  await page.route("**/v1/AddTask", async (route) => {
    addedTaskId = route.request().postDataJSON()?.task?.id;
    await route.continue();
  });
  await page.route("**/v1/TriggerTask", async (route) => {
    triggerId = route.request().postDataJSON()?.id;
    await route.continue();
  });
  await page.route("**/v1/RemoveTask", async (route) => {
    removeId = route.request().postDataJSON()?.id;
    await route.continue();
  });

  // Switch to the tasks view. The seeded cron task is listed on load — proof the
  // pane is driven by the daemon's ListTasks, not a static list.
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  await expect(page.locator('.af-viewtab[data-view="tasks"]')).toHaveClass(/af-viewtab-active/);
  const tasks = page.locator(".af-tasks");
  await expect(tasks).toBeVisible();
  const seeded = tasks.locator(".af-task-row", { hasText: SEEDED_TASK });
  await expect(seeded).toHaveCount(1);
  await expect(seeded.locator(".af-task-trigger")).toContainText(SEEDED_TASK_CRON);

  // Add a cron task via the + Add modal. The project picker defaults to the scoped
  // project (redesign PR2), so the task lands in it; a cron task requires a prompt
  // (the daemon rejects an empty one).
  const added = `probe-task-${Date.now().toString(36)}`;
  await tasks.locator(".af-tasks-add").click();
  const modal = page.locator(".af-modal-card");
  await expect(modal).toBeVisible();
  await modal.locator('input[aria-label="Task name"]').fill(added);
  await setCustomCron(modal, manualTriggerFixtureCron(new Date()));
  await modal.locator('textarea[aria-label="Prompt"]').fill("echo scheduled-web");
  await modal.locator("button.af-primary").click();

  // The new task's row appears (AddTask succeeded; the list refetched).
  const addedRow = tasks.locator(".af-task-row", { hasText: added });
  await expect(addedRow).toBeVisible({ timeout: 30_000 });
  await expect(modal).toBeHidden();
  expect(addedTaskId, "AddTask must mint + send a stable task id").toBeTruthy();

  // Enable/disable round-trips via UpdateTask: the new task is enabled (Disable
  // shown). Disabling flips it, and re-enabling flips it back — proof the toggle
  // rides UpdateTask keyed by the task's id.
  const enabled = addedRow.getByRole("switch");
  await expect(enabled).toHaveAttribute("aria-checked", "true");
  await taskAction(addedRow, "Disable");
  await expect(enabled).toHaveAttribute("aria-checked", "false", { timeout: 30_000 });
  await taskAction(addedRow, "Enable");
  await expect(enabled).toHaveAttribute("aria-checked", "true", { timeout: 30_000 });

  // Trigger-now round-trips via TriggerTask (enabled cron tasks only). Await the RPC
  // response and assert the envelope carries no error — the daemon fired it — and the
  // id sent matches the one AddTask minted (id-stability, not the name).
  const [triggerResp] = await Promise.all([
    page.waitForResponse("**/v1/TriggerTask"),
    taskAction(addedRow, "Trigger"),
  ]);
  expect((await triggerResp.json()).error, "TriggerTask must succeed (no envelope error)").toBeNull();
  expect(triggerId, "TriggerTask must send the same stable id AddTask minted").toBe(addedTaskId);

  // Remove round-trips via RemoveTask: the row disappears, and the id sent is again
  // the stable one (never the name).
  await taskAction(addedRow, "Remove");
  await expect(tasks.locator(".af-task-row", { hasText: added })).toHaveCount(0, { timeout: 30_000 });
  expect(removeId, "RemoveTask must send the same stable id").toBe(addedTaskId);

  await page.unroute("**/v1/AddTask");
  await page.unroute("**/v1/TriggerTask");
  await page.unroute("**/v1/RemoveTask");

  // Return to the sessions view so the subsequent create/kill/archive flows drive the
  // rail (which is hidden while the tasks view shows).
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await expect(page.locator(".af-rail-list")).toBeVisible();
});

test("tasks view edit (#1935): the Edit form is seeded from the task, and a changed cron/prompt PERSISTS", REAL_FIXTURE, async () => {
  // The gap this fixes: before #1935 the web could create a task but never change it —
  // the only UpdateTask call was the enable toggle, and no edit form existed. This
  // fails on the old bundle at the very first step (no "Edit" button in the row).
  //
  // Capture the AddTask (to learn the minted id) and UpdateTask (to prove the patch is
  // a field-level UpdateTask keyed by that SAME stable id, #1678) request bodies.
  let addedTaskId: string | undefined;
  let updateBody: { id?: string; update?: Record<string, unknown> } | null = null;
  await page.route("**/v1/AddTask", async (route) => {
    addedTaskId = route.request().postDataJSON()?.task?.id;
    await route.continue();
  });
  await page.route("**/v1/UpdateTask", async (route) => {
    updateBody = route.request().postDataJSON();
    await route.continue();
  });

  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const tasks = page.locator(".af-tasks");
  await expect(tasks).toBeVisible();

  // Seed a task of our own to edit (so this test never mutates the harness's seeded
  // task, which other tests assert on). A cron task requires a prompt.
  const named = `probe-edit-${Date.now().toString(36)}`;
  const originalCron = "*/5 * * * *";
  await tasks.locator(".af-tasks-add").click();
  const addModal = page.locator(".af-modal-card");
  await expect(addModal).toBeVisible();
  await addModal.locator('input[aria-label="Task name"]').fill(named);
  await setEveryNMinutes(addModal, 5); // generates originalCron
  await addModal.locator('textarea[aria-label="Prompt"]').fill("echo original");
  await addModal.locator("button.af-primary").click();

  const editedRow = tasks.locator(".af-task-row", { hasText: named });
  await expect(editedRow).toBeVisible({ timeout: 30_000 });
  await expect(addModal).toBeHidden();
  expect(addedTaskId, "AddTask must mint + send a stable task id").toBeTruthy();
  await expect(editedRow.locator(".af-task-trigger")).toContainText(originalCron);

  // Open the Edit form. It reuses the add-task modal in edit mode, SEEDED from the
  // task's current values — proof the form is not a blank re-entry.
  await editedRow.getByRole("button", { name: "Edit", exact: true }).click();
  const editModal = page.locator(".af-modal-card");
  await expect(editModal).toBeVisible();
  await expect(editModal.locator(".af-modal-title")).toHaveText("Edit task");
  await expect(editModal.locator('input[aria-label="Task name"]')).toHaveValue(named);
  // The schedule seeds through ParseCron (#2057): the stored expression re-opens as
  // the preset it maps to, and the read-only cron line shows what would be saved.
  await expect(editModal.locator('select[aria-label="Schedule type"]')).toHaveValue("everyNMinutes");
  await expect(editModal.locator('input[aria-label="Interval"]')).toHaveValue("5");
  await expect(editModal.locator('input[aria-label="Generated cron"]')).toHaveValue(originalCron);
  await expect(editModal.locator('textarea[aria-label="Prompt"]')).toHaveValue("echo original");

  // Change the cron expression and the prompt, then save. This one goes through the
  // Custom escape hatch, so the literal expression is what gets stored.
  const newCron = "30 8 * * 1";
  await setCustomCron(editModal, newCron);
  await editModal.locator('textarea[aria-label="Prompt"]').fill("echo edited");
  await editModal.locator("button.af-primary", { hasText: "Save" }).click();
  await expect(editModal).toBeHidden();

  // The UpdateTask patch is a field-level TaskUpdate keyed by the SAME id AddTask
  // minted (never the name). It carries the changed fields plus project_path (#1935's
  // type addition reaching the wire), and does NOT carry `enabled` — the edit form
  // leaves the toggle's bit as-stored (the field-level merge, #1700).
  expect(updateBody?.id, "UpdateTask must target the id AddTask minted").toBe(addedTaskId);
  expect(updateBody?.update?.cron_expr).toBe(newCron);
  // The task was created with cron and no watch_cmd, so an edit that stays on cron
  // carries it through patchedWatchCmd as `undefined` (#8242 — no spurious patch for
  // the unchanged, empty trigger arm), the same no-op the `enabled` line below uses.
  expect(updateBody?.update, "switching to/keeping cron with no stored watch omits watch_cmd").not.toHaveProperty("watch_cmd");
  expect(updateBody?.update?.prompt).toBe("echo edited");
  expect(updateBody?.update?.project_path, "the edit reaches project_path (#1935)").toBeTruthy();
  expect(updateBody?.update, "the edit patch omits `enabled` (the toggle owns it)").not.toHaveProperty("enabled");

  // The row reflects the new trigger without a reload (the list refetched).
  await expect(editedRow.locator(".af-task-trigger")).toContainText(newCron, { timeout: 30_000 });

  // The real proof: RELOAD and re-fetch from the daemon. The new cron persisted, so
  // the daemon actually applied the UpdateTask — not just an optimistic local echo.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const reloadedRow = page.locator(".af-tasks .af-task-row", { hasText: named });
  await expect(reloadedRow).toBeVisible({ timeout: 30_000 });
  await expect(reloadedRow.locator(".af-task-trigger")).toContainText(newCron);
  await expect(reloadedRow.locator(".af-task-trigger")).not.toContainText(originalCron);

  // Clean up our task and return to the sessions view for the following flows.
  await page.route("**/v1/RemoveTask", (route) => route.continue());
  await taskAction(reloadedRow, "Remove");
  await expect(page.locator(".af-tasks .af-task-row", { hasText: named })).toHaveCount(0, { timeout: 30_000 });

  await page.unroute("**/v1/AddTask");
  await page.unroute("**/v1/UpdateTask");
  await page.unroute("**/v1/RemoveTask");
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await expect(page.locator(".af-rail-list")).toBeVisible();
});

test("schedule picker (#2057): a preset generates the cron, an edit re-opens as that preset, and the change PERSISTS", REAL_FIXTURE, async () => {
  // Phase 2 of #2057: the raw-cron box in the task form is replaced by a schedule
  // TYPE plus only that type's inputs, a plain-English preview, and the generated
  // cron shown read-only. Cron is still what gets stored, so this asserts the whole
  // chain — picker state → generated expression → what the daemon persists → what
  // the picker shows when the task is re-opened.
  //
  // The cron/human strings asserted here are the same ones the shared vector file
  // (schedule/testdata/vectors.json) pins for the Go model, so this flow also
  // demonstrates the browser and TUI pickers agreeing on real input.
  let addedCron: string | undefined;
  let updateBody: { update?: Record<string, unknown> } | null = null;
  await page.route("**/v1/AddTask", async (route) => {
    addedCron = route.request().postDataJSON()?.task?.cron_expr;
    await route.continue();
  });
  await page.route("**/v1/UpdateTask", async (route) => {
    updateBody = route.request().postDataJSON();
    await route.continue();
  });

  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const tasks = page.locator(".af-tasks");
  await expect(tasks).toBeVisible();

  const named = `probe-sched-${Date.now().toString(36)}`;
  await tasks.locator(".af-tasks-add").click();
  const addModal = page.locator(".af-modal-card");
  await expect(addModal).toBeVisible();
  await addModal.locator('input[aria-label="Task name"]').fill(named);

  // A brand-new task opens on a friendly default (daily at 9:00 AM), NOT a blank
  // cron box, with the preview and generated cron already filled in.
  const typeSelect = addModal.locator('select[aria-label="Schedule type"]');
  const generated = addModal.locator('input[aria-label="Generated cron"]');
  const preview = addModal.locator(".af-schedule-human");
  await expect(typeSelect).toHaveValue("daily");
  await expect(generated).toHaveValue("0 9 * * *");
  await expect(preview).toHaveText("Every day at 9:00 AM");

  // Contextual inputs: a daily schedule shows the time, and nothing else. The
  // weekday toggles, the day-of-month cell and the raw-cron escape hatch are all
  // hidden until their type is picked — and the OTHER trigger's watch field stays
  // hidden too (it shares the same `hidden` mechanism this relies on).
  await expect(addModal.locator('input[aria-label="Hour"]')).toBeVisible();
  await expect(addModal.locator(".af-weekdays")).toBeHidden();
  await expect(addModal.locator('input[aria-label="Day of month"]')).toBeHidden();
  await expect(addModal.locator('input[aria-label="Cron expression"]')).toBeHidden();
  await expect(addModal.locator('input[aria-label="Watch command"]')).toBeHidden();

  // Build "every week on Mon, Wed at 9:30 AM" through the picker.
  await typeSelect.selectOption("weekly");
  await expect(addModal.locator(".af-weekdays")).toBeVisible();
  await addModal.locator('input[aria-label="Minute"]').fill("30");
  // Monday is on by default; adding Wednesday makes the two-day list.
  await expect(addModal.locator('button[aria-label="Monday"]')).toHaveAttribute("aria-pressed", "true");
  await addModal.locator('button[aria-label="Wednesday"]').click();
  await expect(addModal.locator('button[aria-label="Wednesday"]')).toHaveAttribute("aria-pressed", "true");

  // The preview and the read-only cron are live, and byte-identical to what the Go
  // model produces for this schedule.
  await expect(preview).toHaveText("Every week on Mon, Wed at 9:30 AM");
  await expect(generated).toHaveValue("30 9 * * 1,3");

  await addModal.locator('textarea[aria-label="Prompt"]').fill("echo scheduled");
  await addModal.locator("button.af-primary").click();

  // What the daemon was asked to store is the generated expression — the wire format
  // is unchanged, only the input UX.
  const row = tasks.locator(".af-task-row", { hasText: named });
  await expect(row).toBeVisible({ timeout: 30_000 });
  await expect(addModal).toBeHidden();
  expect(addedCron, "AddTask must carry the picker's generated cron").toBe("30 9 * * 1,3");
  await expect(row.locator(".af-task-trigger")).toContainText("30 9 * * 1,3");

  // Re-open it: the stored cron round-trips back through ParseCron into the WEEKLY
  // preset with its cells restored — not a raw string in a text box.
  await row.getByRole("button", { name: "Edit", exact: true }).click();
  const editModal = page.locator(".af-modal-card");
  await expect(editModal).toBeVisible();
  await expect(editModal.locator('select[aria-label="Schedule type"]')).toHaveValue("weekly");
  await expect(editModal.locator('input[aria-label="Hour"]')).toHaveValue("9");
  await expect(editModal.locator('input[aria-label="Minute"]')).toHaveValue("30");
  await expect(editModal.locator('select[aria-label="AM/PM"]')).toHaveValue("AM");
  await expect(editModal.locator('button[aria-label="Monday"]')).toHaveAttribute("aria-pressed", "true");
  await expect(editModal.locator('button[aria-label="Wednesday"]')).toHaveAttribute("aria-pressed", "true");
  await expect(editModal.locator('button[aria-label="Tuesday"]')).toHaveAttribute("aria-pressed", "false");
  await expect(editModal.locator('input[aria-label="Generated cron"]')).toHaveValue("30 9 * * 1,3");

  // Switch it to a different preset and save.
  await editModal.locator('select[aria-label="Schedule type"]').selectOption("everyNHours");
  await editModal.locator('input[aria-label="Interval"]').fill("6");
  await expect(editModal.locator(".af-schedule-human")).toHaveText("Every 6 hours");
  await expect(editModal.locator('input[aria-label="Generated cron"]')).toHaveValue("0 */6 * * *");
  await editModal.locator("button.af-primary", { hasText: "Save" }).click();
  await expect(editModal).toBeHidden();

  expect(updateBody?.update?.cron_expr, "the edit patch carries the newly generated cron").toBe("0 */6 * * *");
  await expect(row.locator(".af-task-trigger")).toContainText("0 */6 * * *", { timeout: 30_000 });

  // The real proof: RELOAD and re-fetch from the daemon — the generated cron was
  // actually persisted, and the picker seeds itself from it again.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await page.locator('.af-viewtab[data-view="tasks"]').click();
  const reloadedRow = page.locator(".af-tasks .af-task-row", { hasText: named });
  await expect(reloadedRow).toBeVisible({ timeout: 30_000 });
  await expect(reloadedRow.locator(".af-task-trigger")).toContainText("0 */6 * * *");
  await reloadedRow.getByRole("button", { name: "Edit", exact: true }).click();
  const reopened = page.locator(".af-modal-card");
  await expect(reopened.locator('select[aria-label="Schedule type"]')).toHaveValue("everyNHours");
  await expect(reopened.locator('input[aria-label="Interval"]')).toHaveValue("6");
  await reopened.locator("button.af-ghost", { hasText: "Cancel" }).click();
  await expect(reopened).toBeHidden();

  // Clean up and return to the sessions view for the following flows.
  await taskAction(reloadedRow, "Remove");
  await expect(page.locator(".af-tasks .af-task-row", { hasText: named })).toHaveCount(0, { timeout: 30_000 });

  await page.unroute("**/v1/AddTask");
  await page.unroute("**/v1/UpdateTask");
  await page.locator('.af-viewtab[data-view="sessions"]').click();
  await expect(page.locator(".af-rail-list")).toBeVisible();
});

test("#2218: slow create closes immediately, shows daemon state, then opens attached", REAL_FIXTURE, async () => {
  const created = `probe-create-slow-${Date.now().toString(36)}`;
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  await page.locator("button.af-rail-new").click();
  const modal = page.locator(".af-modal-card");
  await expect(modal).toBeVisible();
  await modal.locator('input[aria-label="Session title"]').fill(created);
  await modal.locator("button.af-primary").click();

  // The fake agent sleeps for eight seconds, so neither assertion can be hidden by
  // a fast local create. Submit synchronously releases the modal; the row arrives
  // separately from the daemon's session.updated projection with OpCreating.
  await expect(modal, "submit must release the modal before provisioning finishes").toBeHidden({ timeout: 3000 });
  const creating = row(page, created);
  await expect(creating, "the daemon's pending row must arrive during the slow backend").toHaveClass(/af-row-creating/, {
    timeout: 6000,
  });
  await expect(creating).toHaveAttribute("aria-disabled", "true");

  // A pending row has its final id but no terminal. It must stay inert so a click
  // cannot pre-select that id and suppress the success-time selection change that
  // builds the pane (the exact slow-only regression guarded by index.ts's comment).
  const selectedAfterClick = await creating.evaluate((row) => {
    row.dispatchEvent(new MouseEvent("click", { bubbles: true }));
    return row.getAttribute("aria-selected");
  });
  expect(selectedAfterClick).toBe("false");

  // Completion replaces the same id, selects it in the same store update, and opens
  // the Agent tab attached. A stuck empty pane here is the naive async regression.
  await expect(creating).not.toHaveClass(/af-row-creating/, { timeout: 30_000 });
  await expect(creating).toHaveAttribute("aria-selected", "true");
  await expect(page.locator(".af-tabbar .af-tab")).toHaveCount(1);
  await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 30_000 });

  // Leave no successful probe behind for later shared-page tests.
  await clickRailAction(page, created, "Delete session");
  const killModal = page.locator(".af-modal-card");
  await expect(killModal).toBeVisible();
  await killModal.getByRole("button", { name: "Delete session", exact: true }).click();
  await expect(row(page, created)).toHaveCount(0, { timeout: 30_000 });
});

test("#2218: failing slow create shows the daemon error and leaves no phantom row", REAL_FIXTURE, async () => {
  const created = `probe-create-fail-${Date.now().toString(36)}`;
  await page.locator("button.af-rail-new").click();
  const modal = page.locator(".af-modal-card");
  await expect(modal).toBeVisible();
  await modal.locator('input[aria-label="Session title"]').fill(created);
  const response = page.waitForResponse((r) => r.url().endsWith("/v1/CreateSession") && r.request().method() === "POST");
  await modal.locator("button.af-primary").click();

  await expect(modal, "a failing backend must not hold the form open either").toBeHidden({ timeout: 3000 });
  const creating = row(page, created);
  await expect(creating, "failure must still expose the real in-flight window").toHaveClass(/af-row-creating/, {
    timeout: 6000,
  });

  const failed = await response;
  const envelope = (await failed.json()) as { error?: { message?: string } };
  const daemonMessage = envelope.error?.message ?? "";
  expect(daemonMessage).toContain("failed to start instance");
  await expect(page.locator(".af-modal-error"), "the retained form must explain the failure").toContainText(daemonMessage);
  await expect(page.locator('input[aria-label="Session title"]')).toHaveValue(created);
  await expect(creating, "the failed provisional id must be removed").toHaveCount(0, { timeout: 30_000 });

  // A fresh authoritative Snapshot must agree: reload cannot resurrect a phantom.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await expect(row(page, created)).toHaveCount(0);
});

test.describe("create → kill (one session, two flows)", () => {
  // The ONE genuine ordering dependency in this file, and the only place serial
  // mode is warranted: create stashes the title it invented and kill consumes it,
  // so kill cannot run — or mean anything — on its own. Serial keeps the pair
  // honest: if create fails, kill SKIPS rather than failing a second time for a
  // reason that is not its own.
  //
  // Scoped to these two tests on purpose. This is the blast radius of a failure
  // here: two tests, not the 41 a file-wide serial took down in #1898.
  test.describe.configure({ mode: "serial" });

  test("create: the + New modal creates a session and its row appears", REAL_FIXTURE, async () => {
    const created = `probe-created-${Date.now().toString(36)}`;

    // Regression guard (#1592 PR7 review): first move the CURRENT session onto a
    // NON-agent tab, so a create path that wrongly preserved activeTab would build a
    // ?tab=1 stream URL for the brand-new session (which has only the agent tab).
    await row(page, SESSION_A).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await createTerminalTab(page);
    await expect(page.locator(".af-tabbar .af-tab")).toHaveCount(2, { timeout: 30_000 });
    await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal");

    // Capture every PTY stream WebSocket opened from here on, so we can assert the
    // new session's stream carries NO stale tab= selector.
    const streamUrls: string[] = [];
    page.on("websocket", (ws) => {
      if (ws.url().includes("/stream")) {
        streamUrls.push(ws.url());
      }
    });

    await page.locator("button.af-rail-new").click();
    const modal = page.locator(".af-modal-card");
    await expect(modal).toBeVisible();

    // #1933 end-to-end: the backend picker is populated by the DAEMON (ListBackends
    // against the picked project), not by a list in the web. This is the only test
    // that proves the whole chain — enum → RPC → rendered options — through a real
    // daemon; the unit tests either side of it both stub their counterpart.
    if (!await modal.locator(".af-defaults").evaluate((el) => (el as HTMLDetailsElement).open)) await modal.locator(".af-defaults summary").click();
    const backendSelect = modal.locator('select[aria-label="Backend"]');
    const programSelect = modal.locator('select[aria-label="Program"]');
    await expect(backendSelect).toBeVisible();
    // Populated asynchronously, so wait for the daemon's answer rather than the
    // "repo default"-only placeholder the field is built with.
    await expect(backendSelect.locator("option")).not.toHaveCount(1, { timeout: 30_000 });
    await expect(backendSelect.locator("option")).toHaveText(
      [
        /^Repo default \(local\)$/,
        "local",
        "docker",
        "ssh",
        // `sandbox` (#2476 PR2) reached this list with NO web change — it was added
        // to config.SupportedBackends and registered as a runtime, and the picker
        // read it off the daemon. That is the property this test exists to prove,
        // so a new backend appearing here is the design working, not drift.
        "sandbox",
        "Remote sandbox · coder-launch.sh (hook)",
      ],
      { timeout: 30_000 },
    );
    // The mock repo configures no docker.image. Picking docker must state the missing
    // key AND block Create — the choose-time message standing in for the create-time
    // failure this issue is about. The reason is the daemon's own text, so this also
    // proves the CLI and the web say the same thing.
    await backendSelect.selectOption("docker");
    // Hints are associated with their operation even when Account is disclosed separately.
    await expect(modal.locator(".af-backend-hint")).toHaveText(/docker\.image/);
    await expect(modal.locator("button.af-primary")).toBeDisabled();

    // The repo's versioned remote_hooks config is available, and the option names
    // its launcher while retaining "hook" as the submitted CLI/config key.
    await backendSelect.selectOption("hook");
    await expect(modal.locator(".af-backend-hint")).toHaveText("");
    await expect(modal.locator("button.af-primary")).toBeEnabled();

    // Back to the repo default: the notice clears, Create is live again, and the
    // submit below sends NO backend — so this create stays local.
    await backendSelect.selectOption("");
    await expect(modal.locator(".af-backend-hint")).toHaveText("");
    await expect(modal.locator("button.af-primary")).toBeEnabled();

    // #3844 end-to-end: the account picker is populated by the DAEMON (ListAccounts
    // against its own home), not by a list in the web. Like the backend block above,
    // this is the only test that proves the whole chain — registry → RPC → rendered
    // options — through a real daemon; the unit tests either side of it stub their
    // counterpart.
    const accountSelect = modal.locator('select[aria-label="Account"]');
    const accountHint = modal.locator(".af-account-hint");
    await expect(accountSelect).toBeVisible();
    // Populated asynchronously, so wait for the daemon's answer rather than the
    // ambient-identity-only placeholder the field is built with. The entry script
    // registered two claude accounts; the registration test added a third.
    // Only web-signed-in holds the artifact claude's login would leave.
    await expect(accountSelect.locator("option")).toHaveText(
      [
        "Use agent login (no default)",
        "design-review-account — not logged in",
        "web-registered — not logged in",
        "web-signed-in",
      ],
      { timeout: 30_000 },
    );
    // A registered-but-not-logged-in account is a legitimate choice — it is the one
    // someone picks right after creating it in the Config view — so it says what is
    // missing and leaves Create live. Hiding it, or blocking on it, would both be
    // wrong.
    await accountSelect.selectOption("web-registered");
    await expect(accountHint).toHaveText(/no claude credential yet/);
    await expect(modal.locator("button.af-primary")).toBeEnabled();

    // An account belongs to ONE agent, so changing the program drops the pick rather
    // than carrying a claude account name into another agent's registry, where the
    // same spelling is a different identity. codex has no registered accounts here,
    // so the honest list is the ambient row alone.
    await programSelect.selectOption("codex");
    await expect(accountSelect.locator("option")).toHaveText(["Use agent login (no default)"]);
    await expect(accountSelect).toHaveValue("");
    await expect(accountHint).toHaveText("");

    // Back to "Repo default", which the daemon reported resolves to claude: the
    // accounts return, so the repo-default program resolves its agent through the
    // catalog rather than being treated as no agent at all. The submit below leaves
    // the field on the ambient identity, so `account` is omitted entirely and this
    // create runs on the fake agent's own environment.
    await programSelect.selectOption("");
    await expect(accountSelect.locator("option")).toHaveCount(4, { timeout: 30_000 });
    await expect(accountSelect).toHaveValue("");
    await expect(modal.locator("button.af-primary")).toBeEnabled();

    // Title is required; the project picker defaults to the scoped project (redesign
    // PR2 — the first mock repo A/B live in), so the created session lands there and is
    // visible in the scoped rail. Program is left at "Repo default" (claude → the fake
    // agent). Submit with the modal's Create button.
    await modal.locator('input[aria-label="Session title"]').fill(created);
    await modal.locator("button.af-primary").click();

    // The fast path may cross OpCreating between animation frames, but it must still
    // close immediately and settle to the daemon's completed projection.
    await expect(modal).toBeHidden();
    await expect(row(page, created)).toBeVisible({ timeout: 30_000 });

    // The new session is auto-selected AND attached at its AGENT tab (index 0), not
    // the tab-2 we were on: its tab bar has just the agent tab, and its terminal
    // shows the fake agent's ready marker — which it could not if the stream had
    // dialed a ?tab=<n> the session has no tab for.
    await expect(page.locator(".af-tabbar .af-tab")).toHaveCount(1);
    await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 30_000 });

    // And the new session's stream URL carries no stale tab= selector (the agent tab
    // is the default, sent only for a non-agent tab).
    const lastStream = streamUrls[streamUrls.length - 1];
    expect(lastStream, "a PTY stream WS should have opened for the new session").toBeTruthy();
    expect(lastStream).not.toContain("tab=");

    // Stash it for the kill flow.
    createdTitle = created;
  });

  test("kill: the kill confirm removes the session's row", REAL_FIXTURE, async () => {
    expect(createdTitle).not.toBe("");
    // The created session is the current selection, so its rail row reveals the
    // quiet actions. Delete session it and confirm.
    await row(page, createdTitle).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await clickRailAction(page, createdTitle, "Delete session");

    const modal = page.locator(".af-modal-card");
    await expect(modal).toBeVisible();
    await modal.getByRole("button", { name: "Delete session", exact: true }).click();

    // The killed row disappears from the rail (the killed event removes it).
    await expect(row(page, createdTitle)).toHaveCount(0, { timeout: 30_000 });
  });
});

test.describe("remote create → kill (one hook session, two flows)", () => {
  // The hook-backend twin of the pair above: its create hands a title to its
  // kill through module state, so the same serial binding applies — scoped to
  // its own two tests for the same #1898 blast-radius reason, so a local-create
  // failure cannot also blind the remote proof (or vice versa).
  test.describe.configure({ mode: "serial" });

  test("create remote: the + New modal provisions a hook session and its row appears", REAL_FIXTURE, async () => {
    // This submit picks backend=hook, so the daemon provisions a real remote
    // sandbox (clone + agent-server + remote readiness) — seconds warm, tens of
    // seconds cold in this container. The default test budget leaves no margin
    // for the asserting half on a cold box; triple it like the slow-create tests.
    test.setTimeout(180_000);
    const created = `probe-remote-${Date.now().toString(36)}`;

    // Same regression guard as the local create (#1592 PR7 review): move the
    // CURRENT session onto a NON-agent tab first, so a create path that wrongly
    // preserved activeTab would build a ?tab=1 stream URL for the brand-new
    // session (which has only the agent tab). SESSION_B carries the guard so the
    // pair does not stack a second terminal on SESSION_A's bar.
    await row(page, SESSION_B).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await createTerminalTab(page);
    await expect(page.locator(".af-tabbar .af-tab")).toHaveCount(2, { timeout: 30_000 });
    await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Terminal");

    // Capture every PTY stream WebSocket opened from here on, so we can assert the
    // new session's stream carries NO stale tab= selector — the remote pane
    // arrives over the daemon's remote-pane proxy, and this URL is the seam a
    // wrong selector would hide in.
    const streamUrls: string[] = [];
    page.on("websocket", (ws) => {
      if (ws.url().includes("/stream")) {
        streamUrls.push(ws.url());
      }
    });

    await page.locator("button.af-rail-new").click();
    const modal = page.locator(".af-modal-card");
    await expect(modal).toBeVisible();

    // Capture the submit's request body: a session that comes up locally
    // satisfies every assertion below while proving nothing about the remote
    // path, so the picked backend must be read off the wire, not inferred.
    let createBody: { backend?: string } | undefined;
    await page.route("**/v1/CreateSession", async (route) => {
      createBody = route.request().postDataJSON() as { backend?: string };
      await route.continue();
    });

    // The picker chain — daemon ListBackends → rendered options → reasoned
    // hints — is already proven by the local create above; here the field only
    // has to carry hook to the submit, the seam this pair exists to cover.
    if (!await modal.locator(".af-defaults").evaluate((el) => (el as HTMLDetailsElement).open)) await modal.locator(".af-defaults summary").click();
    const backendSelect = modal.locator('select[aria-label="Backend"]');
    await expect(backendSelect.locator("option")).not.toHaveCount(1, { timeout: 30_000 });
    await backendSelect.selectOption("hook");
    await expect(modal.locator(".af-backend-hint")).toHaveText("");
    await expect(modal.locator("button.af-primary")).toBeEnabled();

    // Title is required; project and program stay at the same defaults the
    // local create leaves them on, so the ONLY thing this submit changes is
    // the backend.
    await modal.locator('input[aria-label="Session title"]').fill(created);

    // The submit goes out with backend=hook (#1933/#5107): the picker already
    // proved the option exists and enables Create; sending it is the seam a
    // regression could silently break — daemon-side remote create is covered by
    // integration's TestWebCreateSessionOnHookBackend, so the browser half must
    // carry the modal-to-createSession propagation all the way to a WORKING
    // remote session. The fixture's coder-launch.sh is a real provisioner, so
    // everything asserted below — row ready, Agent tab attached, ready marker —
    // arrives over the daemon's remote-pane proxy, not a local PTY.
    await modal.locator("button.af-primary").click();
    expect(createBody?.backend, "the modal must send the picked backend — a dropped " +
      "field would create locally and pass every later assertion without touching " +
      "the remote path").toBe("hook");

    // The remote create crosses OpCreating for real: the row lands as an inert
    // creating row while launch_cmd provisions, and only the completed
    // projection selects it — so the waits below are sized for remote
    // provisioning, not the local fast path.
    await expect(modal).toBeHidden();
    await expect(row(page, created)).toBeVisible({ timeout: 30_000 });

    // The new session is auto-selected AND attached at its AGENT tab (index 0):
    // its tab bar has just the agent tab, and its terminal shows the fake
    // agent's ready marker — which could only arrive over the remote proxy if
    // the stream bound to the right session's right tab.
    await expect(page.locator(".af-tabbar .af-tab")).toHaveCount(1, { timeout: 90_000 });
    await expect(page.locator(".af-tab.af-tab-active .af-tab-label")).toHaveText("Agent");
    await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 60_000 });

    // And the new session's stream URL carries no stale tab= selector (the agent tab
    // is the default, sent only for a non-agent tab).
    const lastStream = streamUrls[streamUrls.length - 1];
    expect(lastStream, "a PTY stream WS should have opened for the new session").toBeTruthy();
    expect(lastStream).not.toContain("tab=");

    await page.unroute("**/v1/CreateSession");

    // Stash it for the kill flow.
    remoteCreatedTitle = created;
  });

  test("kill remote: the kill confirm removes the remote session's row", REAL_FIXTURE, async () => {
    // The session it kills is the remote hook one from the serial pair above —
    // KillSession tears down the agent-server transport and runs delete_cmd,
    // slower than a local tmux teardown but well inside this budget.
    test.setTimeout(90_000);
    expect(remoteCreatedTitle).not.toBe("");
    // The created session is the current selection, so its rail row reveals the
    // quiet actions. Delete session it and confirm.
    await row(page, remoteCreatedTitle).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await clickRailAction(page, remoteCreatedTitle, "Delete session");

    const modal = page.locator(".af-modal-card");
    await expect(modal).toBeVisible();
    await modal.getByRole("button", { name: "Delete session", exact: true }).click();

    // The killed row disappears from the rail (the killed event removes it).
    await expect(row(page, remoteCreatedTitle)).toHaveCount(0, { timeout: 30_000 });
  });
});

test("#2680: archive retires an unselected row even when the follow-up Snapshot fails", REAL_FIXTURE, async () => {
  // Keep A selected, then invoke B's hover-revealed action. The modal target must be
  // the row that owns the button; deriving it from the current selection would archive
  // A instead (#2223).
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await page.mouse.move(0, 0);
  await expect(row(page, SESSION_B).locator(".af-row-actions")).toHaveCSS("opacity", "0");
  await row(page, SESSION_B).hover();
  await expect(row(page, SESSION_B).locator(".af-row-actions")).toHaveCSS("opacity", "1");
  await clickRailAction(page, SESSION_B, "Archive session");
  const modal = page.locator(".af-modal-card");
  await expect(modal).toBeVisible();
  await expect(modal).toContainText(SESSION_B);
  await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  await expect(row(page, SESSION_B)).not.toHaveClass(/af-row-selected/);

  // The archived event itself must carry the daemon's projected Archived row. If
  // the browser needs a second Snapshot to learn the liveness, one transient fetch
  // failure leaves the old live row in place forever even though the archive
  // committed; only a reload repairs it (#2680). Make that dependency unavailable
  // so this test watches the actual live-update contract rather than a lucky refetch.
  let failedSnapshots = 0;
  const failSnapshot = async (route: Route): Promise<void> => {
    failedSnapshots += 1;
    await route.abort("connectionfailed");
  };
  await page.route("**/v1/Snapshot", failSnapshot);
  await modal.locator("button.af-primary").click();

  // B LEAVES the default rail (feat: hide archived by default) — archived sessions are
  // history, and the rail shows the work you can still act on. This is the real
  // archive flow, not a filter toggle: the full daemon projection on the archived
  // event moves the row without depending on a fallible second request.
  try {
    await expect(row(page, SESSION_B)).toHaveCount(0, { timeout: 5_000 });
  } catch (liveError) {
    // Preserve the issue's cheapest diagnostic in the fail-first output: on the
    // broken client the live row stays, but a fresh Snapshot on reload clears it.
    await page.unroute("**/v1/Snapshot", failSnapshot);
    await page.reload();
    await expect(row(page, SESSION_B), "reload must clear the stale archived row").toHaveCount(0, {
      timeout: 15_000,
    });
    throw new Error(
      `archived row stayed live after ${failedSnapshots} failed Snapshot request(s); reload cleared it: ${String(liveError)}`,
    );
  } finally {
    await page.unroute("**/v1/Snapshot", failSnapshot);
  }

  // B is NOT killed, though — revealing the archive brings the very same row back,
  // muted, carrying the static archive shape (no spinner): the error/terminal states
  // keep distinct static icons (#1766).
  await setFilter(page, "archived", true);
  await expect(row(page, SESSION_B)).toHaveClass(/af-row-archived/, { timeout: 30_000 });
  const archivedDot = row(page, SESSION_B).locator(".af-dot");
  await expect(archivedDot).toHaveClass(/af-dot-archived/);
  await expect(archivedDot.locator('.af-icon[data-icon="archive"]')).toHaveCount(1);
  await expect(archivedDot).not.toHaveClass(/af-dot-spin/);
  // An archived unselected row reserves the same quiet slot, reveals it on hover,
  // and reverses the lifecycle action to Restore rather than Archive.
  await page.mouse.move(0, 0);
  await expect(row(page, SESSION_B).locator(".af-row-actions")).toHaveCSS("opacity", "0");
  await expect(railAction(page, SESSION_B, "Archive session")).toHaveCount(0);
  await expect(
    railAction(page, SESSION_B, "Restore session"),
  ).toHaveCount(1);
  await row(page, SESSION_B).hover();
  await expect(row(page, SESSION_B).locator(".af-row-actions")).toHaveCSS("opacity", "1");

  await resetFilter(page);
  await expect(row(page, SESSION_B)).toHaveCount(0);
});

test("restore (#1932): the selected rail row's Restore action brings an archived session back", REAL_FIXTURE, async () => {
  // The return leg of archive. The preceding test left B archived; the web could
  // shelve a session but — until #1932 — offered no way back, contradicting the "you
  // can restore it later" copy the archive confirm itself prints. This drives the real
  // round-trip through the daemon AND pins the LIVE button swap: renderMain (which
  // builds the pane header) runs only on a selection change, so archiving/restoring
  // the row that STAYS selected has to flip Archive⇄Restore in place — now in the
  // rail, but still patched by patchMainHead rather than decided only at render time.
  //
  // Hold the archived filter ON for the whole flow so B stays visible in the rail
  // across both transitions; restore the default (archived hidden) only at the end,
  // leaving B archived for the downstream filter tests.
  await setFilter(page, "archived", true);
  await expect(row(page, SESSION_B)).toHaveClass(/af-row-archived/, { timeout: 30_000 });

  await row(page, SESSION_B).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  // An archived session's lifecycle slot IS Restore, not Archive — one selected-row
  // slot whose accessible verb and static glyph both reverse.
  await expect(railAction(page, SESSION_B, "Archive session")).toHaveCount(0);
  await expect(
    railAction(page, SESSION_B, "Restore session"),
  ).toHaveCount(1);
  await clickRailAction(page, SESSION_B, "Restore session");

  // A safe local restore starts immediately; the modal only reports progress/errors.

  // The daemon's session.restored event resyncs the rail: B rejoins the LIVE group,
  // no longer archived — the end-to-end proof the archived session returned to active.
  await expect(row(page, SESSION_B)).not.toHaveClass(/af-row-archived/, { timeout: 30_000 });
  // ...and its rail row — STILL selected, never reselected — flips its verb back to
  // Archive in place: the patchMainHead path remains load-bearing after the move.
  await expect(railAction(page, SESSION_B, "Restore session")).toHaveCount(0, { timeout: 30_000 });
  await expect(railAction(page, SESSION_B, "Archive session")).toHaveCount(1);

  // Re-archive from that same live-flipped button (NO reselect): restores the fixture
  // the downstream filter tests need (B archived) and re-proves both the archive leg
  // and the reverse (Archive→Restore) live flip in one flow.
  await clickRailAction(page, SESSION_B, "Archive session");
  const archiveModal = page.locator(".af-modal-card");
  await expect(archiveModal).toBeVisible();
  await archiveModal.locator("button.af-primary").click();
  await expect(row(page, SESSION_B)).toHaveClass(/af-row-archived/, { timeout: 30_000 });
  await expect(railAction(page, SESSION_B, "Archive session")).toHaveCount(0);
  await expect(
    railAction(page, SESSION_B, "Restore session"),
  ).toHaveCount(1);

  // Back to the default filter (archived hidden): B drops from the rail, exactly as
  // the archive test left it.
  await resetFilter(page);
  await expect(row(page, SESSION_B)).toHaveCount(0);
});

// --- the status filter (feat: hide archived by default) --------------------
//
// These run right after the archive flow, which leaves the first project holding both
// live sessions (A, the web probes) and an archived one (B) — the mix the filter
// exists to sort out. They restore the default filter before finishing, so the flows
// that follow see the rail they expect (the filter is persisted, and the page is
// shared).

test("filter (feat): the default shows every state EXCEPT archived", REAL_FIXTURE, async () => {
  // The sane default: archived off, everything else on. Asserted through the menu the
  // user actually reads, so a default that drifts in filter.ts is caught here too.
  await page.locator(".af-rail-filter").click();
  await expect(filterItem(page, "archived")).toHaveAttribute("aria-checked", "false");
  for (const kind of ["attention", "needs-you", "working", "waiting-limit", "broken"]) {
    await expect(filterItem(page, kind), `${kind} must be shown by default`).toHaveAttribute("aria-checked", "true");
  }
  // The default is NOT a "narrowed" state — it must not nag with an indicator the
  // user has to go undo, and its reset is inert.
  await expect(page.locator(".af-rail-filter")).not.toHaveClass(/af-rail-filter-narrowed/);
  await expect(page.locator(".af-filter-reset")).toBeDisabled();
  await page.locator(".af-rail-title").click();

  // Live sessions show; the archived one does not.
  await expect(row(page, SESSION_A)).toBeVisible();
  await expect(row(page, SESSION_B)).toHaveCount(0);
  // The count agrees with the rows on screen — it counts what the rail SHOWS, not
  // what the project holds.
  const shown = await page.locator(".af-rail-list .af-row").count();
  await expect(page.locator(".af-rail-count")).toHaveText(String(shown));
});

test("filter (feat): Show archived reveals the archived row as inactive, and hides it again", REAL_FIXTURE, async () => {
  await setFilter(page, "archived", true);
  // The archived row is back and reads as inactive through words + a static glyph.
  // It keeps full opacity so informative text does not fall below contrast.
  const archived = row(page, SESSION_B);
  await expect(archived).toBeVisible();
  await expect(archived).toHaveClass(/af-row-archived.*af-row-operator-archived|af-row-operator-archived.*af-row-archived/);
  await expect(archived.locator(".af-dot-archived")).toHaveCount(1);
  expect(Number(await archived.evaluate((el) => Number(getComputedStyle(el).opacity)))).toBe(1);
  // Revealing the archive IS a departure from the default, so the control says so.
  await expect(page.locator(".af-rail-filter")).toHaveClass(/af-rail-filter-narrowed/);
  await expect(page.locator(".af-rail-filter-dot")).toHaveClass(/af-rail-filter-dot-on/);

  // Unchecking puts it away again — the toggle is symmetric, not one-way.
  await setFilter(page, "archived", false);
  await expect(row(page, SESSION_B)).toHaveCount(0);
  await expect(page.locator(".af-rail-filter")).not.toHaveClass(/af-rail-filter-narrowed/);
});

test("filter (feat): the choice persists across a reload", REAL_FIXTURE, async () => {
  await setFilter(page, "archived", true);
  await expect(row(page, SESSION_B)).toBeVisible();

  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);

  // The archived row is there on load with NO interaction — the choice came back from
  // localStorage, and the menu agrees with what the rail drew.
  await expect(row(page, SESSION_B)).toHaveClass(/af-row-archived/, { timeout: 30_000 });
  await page.locator(".af-rail-filter").click();
  await expect(filterItem(page, "archived")).toHaveAttribute("aria-checked", "true");
  await page.locator(".af-rail-title").click();

  // ...and so does the default, once restored: the persistence is a round trip, not a
  // one-way write that can only ever add rows. Select a live row first: reloading
  // an archived session's deep link deliberately reveals Archived (#3909).
  await row(page, SESSION_A).click();
  await resetFilter(page);
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await expect(row(page, SESSION_A)).toBeVisible({ timeout: 30_000 });
  await expect(row(page, SESSION_B)).toHaveCount(0);
});

test("filter (feat): the default hides ONLY archived, and each state's box hides exactly its own group", REAL_FIXTURE, async ({
  browser,
}) => {
  // One row per state, SYNTHETIC and in their own context — the #1898 rule: a real
  // row cannot be pinned to a state (the daemon keeps pushing session.updated deltas
  // that land straight on top of a Snapshot fixture, and the seeded agent's liveness
  // flips LiveRunning→LiveReady a beat after seeding). A synthetic id the daemon has
  // never heard of receives no deltas, so "Ready is unchecked ⇒ the ready row is
  // gone" is deterministic by construction instead of by out-waiting a race. The
  // filter is a pure function of the row's state, so these drive the same code path.
  //
  // The context is its own for a second reason: the filter is PERSISTED, and toggling
  // six states on the shared page would leak into the serial flows that follow.
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/Snapshot", async (route) => {
    const resp = await route.fetch();
    const body = await resp.json();
    const snap = body?.data as { instances?: Array<Record<string, unknown> & { title: string }> };
    const list = snap?.instances ?? [];
    // Clone a REAL record so the synthetic rows land in this project's scoped rail,
    // and vary only what the filter reads. Distinct branches keep each row's text
    // free of another's name (row() matches by substring).
    const proto = { ...(list.find((s) => s.title === SESSION_A) ?? {}) };
    const synth = (title: string, liveness: number, idleReason = "") => ({
      ...proto,
      id: `synth-filter-${title}`,
      title,
      branch: `synth-filter-${title}`,
      liveness,
      in_flight_op: 0,
      idle_reason: idleReason,
    });
    list.push(
      synth("filt-working", 1), // LiveRunning
      synth("filt-needs-you", 2, "settled-after-pane-change"),
      synth("filt-broken-lost", 3, "process-exited"),
      synth("filt-broken-prompt", 2, "prompt-not-delivered"),
      synth("filt-archived", 5), // LiveArchived
      synth("filt-waiting-limit", 6, "usage-limit"),
    );
    if (snap) {
      snap.instances = list;
    }
    await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
  });
  await openTokenless(p);

  // Each state's row and the checkbox that governs it, in the menu's own order.
  const states: Array<{ kind: string; titles: string[] }> = [
    { kind: "needs-you", titles: ["filt-needs-you"] },
    { kind: "working", titles: ["filt-working"] },
    { kind: "waiting-limit", titles: ["filt-waiting-limit"] },
    { kind: "broken", titles: ["filt-broken-lost", "filt-broken-prompt"] },
    { kind: "archived", titles: ["filt-archived"] },
  ];

  // THE DEFAULT: every state but archived. Asserted per state against a real row, so
  // a default that hides more than the archive is caught here, not by a user.
  for (const { kind, titles } of states) {
    const shown = kind !== "archived";
    for (const title of titles) {
      await expect(row(p, title), `${title} default visibility`).toHaveCount(shown ? 1 : 0, { timeout: 15_000 });
    }
  }

  // Each box hides exactly its own group: uncheck it, that row goes and EVERY other
  // state stays — then recheck and it comes back.
  for (const { kind, titles } of states) {
    if (kind === "archived") {
      continue; // already off by default; its reveal is covered above
    }
    await setFilter(p, kind, false);
    for (const title of titles) {
      await expect(row(p, title), `${kind} unchecked ⇒ its row goes`).toHaveCount(0);
    }
    for (const other of states) {
      if (other.kind === kind || other.kind === "archived") {
        continue;
      }
      for (const title of other.titles) {
        await expect(row(p, title), `${kind} unchecked must not disturb ${other.kind}`).toHaveCount(1);
      }
    }
    await setFilter(p, kind, true);
    for (const title of titles) {
      await expect(row(p, title), `${kind} rechecked ⇒ its row is back`).toHaveCount(1);
    }
  }

  // Narrowing to a SINGLE state is the "show me only what's working" case: uncheck
  // every other state and only that group is left standing.
  for (const { kind } of states) {
    if (kind !== "working") {
      await setFilter(p, kind, false);
    }
  }
  await expect(row(p, "filt-working")).toHaveCount(1);
  await expect(p.locator(".af-rail-list .af-row-archived")).toHaveCount(0);
  for (const { kind, titles } of states) {
    if (kind !== "working") {
      for (const title of titles) {
        await expect(row(p, title), `${title} must be filtered out`).toHaveCount(0);
      }
    }
  }

  await stopPolledRoutes(ctx);
  await ctx.close();
});

test("#2188: a filtered selected session keeps one visible management surface", REAL_FIXTURE, async ({ browser }) => {
  // Use a separate context because the filter is persisted, but a REAL session: the
  // invariant matters precisely while its terminal keeps streaming. Hiding every
  // live state makes the final absence deterministic even if the agent transitions
  // Ready↔Working while the check is in flight.
  const title = SESSION_A;
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await openTokenless(p);

    await expect(row(p, title)).toBeVisible({ timeout: 15_000 });
    await row(p, title).click();
    await expect(p.locator(".af-term-title")).toHaveText(title);
    await expect(p.locator(".af-main.af-main-term .xterm")).toBeVisible();

    // While the selected row is visible, its rail controls are the one action
    // surface; the pane header must not duplicate them.
    await openRailActions(p, title);
    await expect(railAction(p, title, "Archive session")).toBeVisible();
    await expect(railAction(p, title, "Delete session")).toBeVisible();
    await expect(p.locator(".af-term-actions")).toBeHidden();

    // Hide every non-archived state. Selection and the terminal pane intentionally
    // survive this display filter, so management must move with them instead of
    // disappearing with the row.
    for (const kind of ["attention", "needs-you", "working", "waiting-limit", "broken"]) {
      await setFilter(p, kind, false);
    }
    await expect(row(p, title)).toHaveCount(0);
    await expect(p.locator(".af-term-title")).toHaveText(title);
    await expect(p.locator(".af-main.af-main-term .xterm")).toBeVisible();
    const headActions = p.locator(".af-term-actions");
    await p.getByRole("button", { name: "More session actions", exact: true }).click();
    await expect(headActions.getByRole("button", { name: `Archive session “${title}”`, exact: true })).toBeVisible();
    await expect(headActions.getByRole("button", { name: `Delete session “${title}”`, exact: true })).toBeVisible();

    // The fallback is the same action path, not decorative recovery copy: both
    // buttons open the existing target-qualified confirmations. Cancelling keeps the
    // seeded fixture unchanged for every later flow.
    const modal = p.locator(".af-modal-card");
    await headActions.getByRole("button", { name: `Archive session “${title}”`, exact: true }).click();
    await expect(modal).toContainText(`Archive ${title}?`);
    await modal.getByRole("button", { name: "Cancel", exact: true }).click();
    await expect(modal).toBeHidden();
    await p.getByRole("button", { name: "More session actions", exact: true }).click();
    await headActions.getByRole("button", { name: `Delete session “${title}”`, exact: true }).click();
    await expect(modal).toContainText(`Delete session ${title}?`);
    await modal.getByRole("button", { name: "Cancel", exact: true }).click();
  } finally {
    await ctx.close();
  }
});

test("filter (feat): keyboard nav walks the VISIBLE rows — j never lands on a hidden one", REAL_FIXTURE, async () => {
  // The rail's j/k order must be the rows on screen. If nav still walked the archived
  // rows the rail hides, j would select something invisible: the pane would swap to a
  // session the user cannot see in the rail, with no row highlighted.
  await setFilter(page, "archived", false);
  await row(page, SESSION_A).click();
  await page.keyboard.press("Control+]"); // hand the keyboard back to the rail (#2517)

  // Each step WAITS for the selection to move rather than sampling right after the
  // press (#2893). The old shape did `if ((await sel.count()) === 1)` immediately after
  // `j` — a non-waiting read — and SKIPPED the iteration when it arrived early, so
  // under load rows went unrecorded and the `not.toContain` below quietly asserted
  // less. It also queried `.af-row-selected` page-wide rather than inside the rail.
  const rowsAtStart = await page.locator(".af-rail-list .af-row").count();
  const maxSteps = rowsAtStart + 2;
  const top = await parkRailSelection(page, "k", maxSteps);
  const down = [top, ...(await walkRailSelection(page, "j", top, maxSteps))];
  const bottom = down[down.length - 1]!;
  const up = [bottom, ...(await walkRailSelection(page, "k", bottom, maxSteps))];
  const visited = [...down, ...up];

  // j walked the rail and never selected the archived session hidden from it.
  //
  // Anti-vacuity here is "both directions moved across more than one row" rather than
  // the stricter down/up symmetry the #2234 fence test uses. That test drives an
  // INTERCEPTED static snapshot; this one runs on the shared page against the live
  // events plane, where a session.updated landing mid-walk legitimately changes the
  // roster. Demanding symmetry here would turn ordinary daemon churn into a red —
  // inventing exactly the kind of flake this change exists to remove.
  expect(new Set(down.map((r) => r.index)).size, "j must move the selection across more than one row").toBeGreaterThan(
    1,
  );
  expect(new Set(up.map((r) => r.index)).size, "k must walk back across more than one row").toBeGreaterThan(1);
  expect(
    visited.map((r) => r.title),
    "j must never select a row the filter hides",
  ).not.toContainEqual(expect.stringContaining(SESSION_B));
  // The old trailing loop re-found each visited row with row(page, title) to assert it
  // was visible. That is now BOTH redundant and wrong (#2893): redundant because
  // readRailStop only ever reports a row matched inside `.af-rail-list` that carries
  // `.af-row-selected`, so every recorded stop was a drawn rail row at the moment it
  // was recorded; and wrong because the rendered title carries mutable prefixes, so
  // re-finding by that text fails when the churn this walk was changed to tolerate
  // drops a `[lost] ` between the walk and the check.
});

test("add + delete a registered empty project (#2456): appears while another is selected, then deletes", REAL_FIXTURE, async () => {
  // Uses a real git repo the fixture deliberately gives NO sessions and NO tasks, so
  // it is a project ONLY once registered — the case a session-derived repo can't
  // exercise. mock-repo stays SELECTED throughout the add, so this also pins the P1-b
  // render gate: the switcher must re-render on a registry change even when the
  // sessions/tasks/selection are all unchanged.
  const emptyRepo = process.env.AF_MOCK_REPO_EMPTY;
  expect(emptyRepo, "the registered-empty flow needs AF_MOCK_REPO_EMPTY (set by web-selftest-entry.sh)").toBeTruthy();

  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");

  // The always-openable switcher hosts "+ Add project". A non-git path is rejected by
  // the REAL daemon and shown INLINE while the modal stays open (proving a real
  // round-trip); editing clears the error and a VALID sessionless checkout registers.
  await page.locator(".af-project-switch").click();
  const add = page.locator(".af-project-menu .af-project-add");
  await expect(add).toBeVisible();
  await add.click();
  const addModal = page.locator(".af-modal-card");
  await expect(addModal.locator(".af-modal-title")).toHaveText("Add project");
  const pathInput = addModal.locator('input[aria-label="Repository path or git URL"]');
  await pathInput.fill("/work/definitely-not-a-git-repo");
  await addModal.locator("button.af-primary").click();
  await expect(addModal.locator(".af-modal-error")).toBeVisible();
  await expect(addModal).toBeVisible();
  await pathInput.fill(emptyRepo!);
  await expect(addModal.locator(".af-modal-error")).toBeHidden();
  await addModal.locator("button.af-primary").click();
  await expect(addModal).toBeHidden();

  // P1-b: WITHOUT a reload, and with mock-repo STILL selected, the newly-registered
  // sessionless repo appears in the switcher — the daemon's projects.changed drove a
  // registry refetch and the switcher re-rendered (the render gate now watches
  // registeredProjects). It reads its zero-state glance, not a session/task count.
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
  await page.locator(".af-project-switch").click();
  await expect(projectItem(page, "mock-repo-empty")).toHaveCount(1);
  await expect(projectItem(page, "mock-repo-empty").locator(".af-project-item-meta")).toContainText("no sessions yet");

  // It is a real, selectable project: switch to it and its rail is the empty state
  // (a session can be created into it — the affordance is coherent, not a no-op).
  await projectItem(page, "mock-repo-empty").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-empty");
  await expect(page.locator(".af-rail-count")).toHaveText("0");

  // P1-a: the registered empty project's Delete is ENABLED (not the permanently-
  // disabled no-op the old liveCount===0 gate produced once a project had no live
  // session). Deleting it removes the durable registry record, so it LEAVES the
  // switcher — a create verb whose entries can actually be destroyed. The confirm is
  // honest about there being nothing to archive.
  await page.locator(".af-project-switch").click();
  const del = page.locator(".af-project-menu .af-project-delete");
  await expect(del).toBeEnabled();
  await del.click();
  const delModal = page.locator(".af-modal-card");
  await expect(delModal).toBeVisible();
  await expect(delModal).toContainText("No live sessions to archive.");
  await delModal.locator("button.af-primary").click();
  await expect(delModal).toBeHidden();

  // It actually goes away (not a lingering row whose delete silently no-ops, the
  // #1735 regression the registry read would otherwise cause). The selection
  // reconciles to a still-valid project; pin it to mock-repo for the downstream cases.
  await expect(page.locator(".af-project-switch-name")).not.toHaveText("mock-repo-empty", { timeout: 30_000 });
  await page.locator(".af-project-switch").click();
  await expect(projectItem(page, "mock-repo-empty")).toHaveCount(0);
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
});

test("add-project directory picker (#2788): descend, ascend, pick a repo — and a refusal is an ERROR, never an empty list", REAL_FIXTURE, async () => {
  // The acceptance run the issue asks for, against the REAL daemon: descend at
  // least two levels, ascend, confirm a git checkout is selectable and a plain
  // directory is not, and confirm a directory the daemon cannot read renders as
  // an error rather than as "nothing here".
  //
  // Fixture (scripts/container/web-selftest-entry.sh):
  //   $AF_BROWSE_ROOT/level-one/level-two/{browsable-repo, plain-dir, doomed-dir}
  const browseRoot = process.env.AF_BROWSE_ROOT;
  const level1 = process.env.AF_BROWSE_L1 ?? "level-one";
  const level2 = process.env.AF_BROWSE_L2 ?? "level-two";
  const browseRepo = process.env.AF_BROWSE_REPO ?? "browsable-repo";
  const plainDir = process.env.AF_BROWSE_PLAIN ?? "plain-dir";
  const doomedDir = process.env.AF_BROWSE_DOOMED ?? "doomed-dir";
  expect(browseRoot, "the picker flow needs AF_BROWSE_ROOT (set by web-selftest-entry.sh)").toBeTruthy();
  // The descent chain from the filesystem root: every component of the browse
  // root, then the two fixture levels. Derived from the path rather than
  // hardcoded, so moving the fixture cannot leave this walking a stale tree.
  const descent = [...(browseRoot as string).split("/").filter(Boolean), level1, level2];
  const { rmSync } = await import("node:fs");

  // A clean start: no remembered directory, so the FIRST open is the "else $HOME"
  // half of the issue's start rule — a path the DAEMON chose, which the browser
  // has no way to know.
  await page.evaluate(() => localStorage.removeItem("af.addproject.dir"));

  await page.locator(".af-project-switch").click();
  await page.locator(".af-project-menu .af-project-add").click();
  const addModal = page.locator(".af-modal-card");
  await expect(addModal.locator(".af-modal-title")).toHaveText("Add project");

  const picker = addModal.locator(".af-dirpicker");
  const pickerPath = picker.locator(".af-dirpicker-path");
  const upBtn = picker.locator(".af-dirpicker-up");
  const pickerError = picker.locator(".af-dirpicker-error");
  const dirRow = (name: string): Locator =>
    picker.locator(".af-dirpicker-row").filter({ has: page.locator(".af-dirpicker-text", { hasText: new RegExp(`^${name}$`) }) });

  const homeBtn = picker.locator(".af-dirpicker-home");
  await expect(picker).toBeVisible();

  // Focus must be INSIDE the dialog. This modal deliberately does not focus its
  // text field (that raises the virtual keyboard over the picker on a phone), so
  // without an explicit target focus would stay on the "+ Add project" button
  // BEHIND the overlay — where Tab walks the page underneath and Enter re-opens
  // what you are already in (#2800 review).
  await expect
    // `!!…?.closest()`, not `… !== null`: with a null activeElement the optional
    // chain yields undefined, and `undefined !== null` is TRUE — an assertion that
    // passes precisely when nothing is focused.
    .poll(() => page.evaluate(() => !!document.activeElement?.closest(".af-modal-card")))
    .toBe(true);
  await expect(pickerPath).toHaveText(/^\//, { timeout: 15_000 });
  const daemonHome = (await pickerPath.textContent()) ?? "";
  // The shortcut is hidden where it would be a no-op: this IS the daemon's home.
  await expect(homeBtn).toBeHidden();

  // ASCEND to the filesystem root. The up affordance is the daemon's `parent`
  // field, so this also proves the root is where it stops: at "/" there is no
  // parent, and the control must go dead rather than loop.
  //
  // Loop on the PATH, not on the button's disabled state: every control is
  // disabled while a listing is in flight, so a disabled-button predicate would
  // read "we have arrived" off a mid-navigation frame. Playwright's actionability
  // wait makes the click itself block until the previous load settles.
  for (let i = 0; i < 12; i++) {
    const before = await pickerPath.textContent();
    if (before === "/") {
      break;
    }
    await upBtn.click();
    await expect(pickerPath).not.toHaveText(before ?? "", { timeout: 15_000 });
  }
  await expect(pickerPath).toHaveText("/");
  await expect(upBtn).toBeDisabled();

  // From the root the shortcut appears and takes the picker back — the daemon
  // host's home is a fact only the daemon knows, carried on every listing.
  await expect(homeBtn).toBeVisible();
  await homeBtn.click();
  await expect(pickerPath).toHaveText(daemonHome);
  await expect(upBtn).toBeEnabled();

  // Back up to the root, then DESCEND to the fixture's leaf — more than the two
  // levels the issue asks for, and every hop is a real round trip to the daemon.
  for (let i = 0; i < 12; i++) {
    const before = await pickerPath.textContent();
    if (before === "/") {
      break;
    }
    await upBtn.click();
    await expect(pickerPath).not.toHaveText(before ?? "", { timeout: 15_000 });
  }
  for (const step of descent) {
    await dirRow(step).locator(".af-dirpicker-item").click();
  }
  await expect(pickerPath).toHaveText(`${browseRoot}/${level1}/${level2}`);

  // A git checkout is marked and selectable; a plain directory beside it is
  // navigable but visibly not a target — no "Use", no mark.
  await expect(dirRow(browseRepo).locator(".af-dirpicker-meta")).toHaveText("git repo");
  await expect(dirRow(browseRepo).locator(".af-dirpicker-use")).toBeVisible();
  await expect(dirRow(plainDir).locator(".af-dirpicker-use")).toHaveCount(0);
  await expect(dirRow(plainDir).locator(".af-dirpicker-meta")).toHaveCount(0);

  // A REAL refusal, no mocking: delete a listed directory from outside the
  // browser, then navigate into it. The daemon answers with an error, and the
  // picker must show it while STAYING where it is — the list underneath is still
  // level-two's, not an empty one.
  rmSync(`${browseRoot}/${level1}/${level2}/${doomedDir}`, { recursive: true, force: true });
  await dirRow(doomedDir).locator(".af-dirpicker-item").click();
  await expect(pickerError).toBeVisible();
  await expect(pickerError).toContainText("no such directory");
  await expect(pickerPath).toHaveText(`${browseRoot}/${level1}/${level2}`); // it did not move
  await expect(dirRow(browseRepo)).toBeVisible();
  await expect(picker.locator(".af-dirpicker-empty")).toBeHidden();

  // The permission-denied half. It is FORCED through route interception rather
  // than chmod because this harness runs the daemon as root, and root reads a
  // 0o000 directory happily — a fixture that cannot produce the denial would be
  // asserting nothing. What is under test here is the CLIENT's rendering of the
  // daemon's refusal; that the daemon actually refuses an unreadable directory
  // (instead of answering 200 with []) is proven against a real filesystem in
  // daemon/listdir_test.go.
  await page.route("**/v1/ListDirectory", async (route) => {
    await route.fulfill({
      status: 500,
      contentType: "application/json",
      body: JSON.stringify({ data: null, error: { message: `cannot read ${browseRoot}/${level1}/${level2}/${plainDir}: permission denied`, daemon_rejected: true } }),
    });
  });
  await dirRow(plainDir).locator(".af-dirpicker-item").click();
  await expect(pickerError).toContainText("permission denied");
  await expect(picker.locator(".af-dirpicker-empty")).toBeHidden();
  await expect(dirRow(browseRepo)).toBeVisible();
  await page.unroute("**/v1/ListDirectory");

  // Picking fills the free-text field — the escape hatch stays the single input
  // the submit reads, so what gets registered is always what is on screen.
  const pathInput = addModal.locator('input[aria-label="Repository path or git URL"]');
  await dirRow(browseRepo).locator(".af-dirpicker-use").click();
  await expect(pathInput).toHaveValue(`${browseRoot}/${level1}/${level2}/${browseRepo}`);

  // And the picked path is real: it registers through the same RegisterProject
  // round trip a typed path takes, and the repo shows up in the switcher.
  await addModal.locator("button.af-primary").click();
  await expect(addModal).toBeHidden();
  await page.locator(".af-project-switch").click();
  await expect(projectItem(page, browseRepo)).toHaveCount(1);

  // Clean up so the following tests see the fixture's project set, not this one's.
  await projectItem(page, browseRepo).click();
  await expect(page.locator(".af-project-switch-name")).toHaveText(browseRepo);
  await page.locator(".af-project-switch").click();
  await page.locator(".af-project-menu .af-project-delete").click();
  const delModal = page.locator(".af-modal-card");
  await expect(delModal).toBeVisible();
  await delModal.locator("button.af-primary").click();
  await expect(delModal).toBeHidden();
  await expect(page.locator(".af-project-switch-name")).not.toHaveText(browseRepo, { timeout: 30_000 });
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
});

test("delete project (#1735, redesign PR2, Fix 2): deleting an archived-only-bound project makes it go away — not a no-op", REAL_FIXTURE, async () => {
  // Use the SECOND project (SESSION_C, no task): switch to it, then delete it from the
  // switcher menu footer. Delete archives its one live session; with no task left, the
  // repo is no longer a project — so it must DISAPPEAR from the switcher (not linger as
  // a stale archived-only entry whose delete is a silent no-op).
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo-2").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-2");
  await expect(row(page, SESSION_C)).toBeVisible();

  // Open the switcher menu and click the reversible Delete-project footer action (it is
  // ENABLED here — there is a live session to archive). The copy makes the reversibility
  // explicit ("restorable").
  await page.locator(".af-project-switch").click();
  const del = page.locator(".af-project-menu .af-project-delete");
  await expect(del).toBeEnabled();
  await del.click();
  const modal = page.locator(".af-modal-card");
  await expect(modal).toBeVisible();
  await expect(modal).toContainText("restore sessions anytime");
  await modal.locator("button.af-primary").click();

  // The project ACTUALLY GOES AWAY: SESSION_C is archived, the repo now has no live
  // session and no task, so it drops from the derivation and selection reconciles to
  // another valid project. Do not hard-code WHICH one: an earlier task flow creates a
  // newer live session in mock-repo-3, so the product's most-recent default can
  // correctly choose either fixture depending on when that event reaches this page.
  const switchName = page.locator(".af-project-switch-name");
  await expect(switchName).not.toHaveText("mock-repo-2", { timeout: 30_000 });
  await page.locator(".af-project-switch").click();
  await expect(projectItem(page, "mock-repo-2")).toHaveCount(0);
  await expect(projectItem(page, "mock-repo")).toHaveCount(1);
  // Downstream real-rail cases consume SESSION_A, so restore their project explicitly
  // instead of handing them whichever valid default won the timing race above.
  await projectItem(page, "mock-repo").click();
  await expect(switchName).toHaveText("mock-repo");
  await expect(page.locator(".af-project-menu")).toBeHidden();

  // Back on the explicitly selected first project, its live rail is intact.
  await expect(row(page, SESSION_A)).toBeVisible();
});

test("#2549: deleting a registered project whose session is still STARTING is REFUSED, not half-done — and converges on retry", REAL_FIXTURE, async () => {
  test.setTimeout(90_000); // slow by design: the session stays mid-create ~8s, then a retry converges.
  // The composed bug no unit test can see: a create lives in m.pendingCreates through its
  // slow provisioning and only joins m.instances at the end, so a delete that snapshotted
  // only m.instances MISSED it, deregistered the project, reported success, and let the
  // create finish into a LIVE ORPHAN that kept the project in the switcher forever. The
  // fix fails CLOSED — it refuses while a session is mid-create rather than half-delete.
  // A "probe-create-slow" title makes the fixture agent stay in OpCreating (~8s), so the
  // mid-create window is deterministic instead of a timing race.
  const emptyRepo = process.env.AF_MOCK_REPO_EMPTY;
  expect(emptyRepo, "the #2549 repro needs AF_MOCK_REPO_EMPTY (set by web-selftest-entry.sh)").toBeTruthy();

  // Register a fresh empty project and switch to it (an earlier test may have
  // registered/deleted mock-repo-empty already — re-adding mints a fresh identity).
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo").click();
  await page.locator(".af-project-switch").click();
  const add = page.locator(".af-project-menu .af-project-add");
  await expect(add).toBeVisible();
  await add.click();
  const addModal = page.locator(".af-modal-card");
  await addModal.locator('input[aria-label="Repository path or git URL"]').fill(emptyRepo!);
  await addModal.locator("button.af-primary").click();
  await expect(addModal).toBeHidden();
  await page.locator(".af-project-switch").click();
  await projectItem(page, "mock-repo-empty").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo-empty");

  // Create a session that STAYS mid-create for ~8s (the probe-create-slow fixture hook).
  const slowTitle = `probe-create-slow-${Date.now().toString(36)}`;
  await page.locator("button.af-rail-new").click();
  const newModal = page.locator(".af-modal-card");
  await expect(newModal).toBeVisible();
  await newModal.locator('input[aria-label="Session title"]').fill(slowTitle);
  await newModal.locator("button.af-primary").click();
  await expect(newModal).toBeHidden();
  // Wait for its provisional (creating) row to appear — proof the create is registered in
  // pendingCreates — so the delete below provably races a mid-create session, not a
  // create that has not started yet.
  await expect(row(page, slowTitle)).toBeVisible({ timeout: 15_000 });

  // Immediately delete the project — the session is provably still starting.
  await page.locator(".af-project-switch").click();
  const del = page.locator(".af-project-menu .af-project-delete");
  await expect(del).toBeEnabled();
  await del.click();
  const delModal = page.locator(".af-modal-card");
  await expect(delModal).toBeVisible();
  await delModal.locator("button.af-primary").click();
  // REFUSED (fail closed): the modal stays OPEN with an inline error naming the
  // still-starting session, and nothing was changed — no half-delete, no orphan.
  await expect(delModal.locator(".af-modal-error")).toContainText("still starting", { timeout: 15_000 });
  await expect(delModal).toBeVisible();

  // The refuse is transient — the create settles on its own (~8s). Clicking Delete again
  // then CONVERGES (the retry contract), archiving the now-settled session and removing
  // the project. The modal stays open through refusals, so retry the danger button until
  // it closes on real success (which also cleans the fixture).
  //
  // Re-click ONLY while the modal is still open AND idle (#3482). The converging delete
  // is a REAL archive — tmux teardown, worktree move, registry write — and its documented
  // worst case is seconds, not milliseconds: the pane-exit wait alone is 3s
  // (session/tmux/close.go paneExitWait), before the TERM→KILL reaper's 3+2+1s or any
  // 10s tmux command timeout. So that one RPC routinely outlives the 2500ms budget below,
  // and every attempt after it is made against a DISABLED danger button. Clicking
  // unconditionally there blocks on actionability — and when the delete lands it REMOVES
  // the modal, so the click goes on waiting for a button that never comes back. The loop
  // wedges until its own 45s budget expires and reports the stale "still busy" sample: a
  // delete that CONVERGED, reported as a hang. Gating the click keeps every attempt
  // idempotent AND terminating, so the loop still observes the close on a later pass.
  // The contract is unchanged — a delete that genuinely never converges still fails here.
  const dangerBtn = delModal.locator("button.af-primary");
  await expect(async () => {
    if ((await dangerBtn.isVisible().catch(() => false)) && (await dangerBtn.isEnabled().catch(() => false))) {
      await dangerBtn.click({ timeout: 2500 });
    }
    await expect(delModal).toBeHidden({ timeout: 2500 });
  }).toPass({ timeout: 45_000 });

  // The project left the switcher and stays gone after a reload — the registry record
  // was removed only because the session was actually archived (no orphan re-derives it).
  await expect(page.locator(".af-project-switch-name")).not.toHaveText("mock-repo-empty", { timeout: 30_000 });
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await page.locator(".af-project-switch").click();
  await expect(projectItem(page, "mock-repo-empty")).toHaveCount(0);
  // The menu is open — selecting mock-repo both selects and closes it, leaving a
  // deterministic selection for downstream tests.
  await projectItem(page, "mock-repo").click();
  await expect(page.locator(".af-project-switch-name")).toHaveText("mock-repo");
});

// NOTE on #1675 PR4 (ended PTY → "exited", not a reconnect loop): this is already
// wired end-to-end — the daemon emits a MsgExit control frame on session-end
// (daemon/ws_pty.go, covered by the Go handler tests), and terminal.ts settles to an
// "exited" state + stops reconnecting on it (see onControl's "exit" arm and the
// TerminalStatus="exited" pane header). It is NOT browser-tested here: a real
// mid-stream exit can't be forced without killing the session (which removes the row
// and disposes the terminal before the exit renders), and mocking the per-session WS
// against the loopback HTTP daemon proved unreliable in this harness. The Go side is
// the regression guard for the emit; the client arm is exercised by the daemon's own
// session-end path in manual play-testing.

test("empty state (#1592 PR9, #2456): an empty Snapshot + registry renders the zero-projects state with the add affordance", async () => {
  // Force the authoritative Snapshot to come back empty, then reload so bootstrap
  // re-seeds the rail from it. HTTP routing (unlike WS mocking) is deterministic
  // against the loopback daemon, so this reliably drives the zero-sessions state the
  // seeded harness otherwise never reaches. Runs LAST — it reloads and mocks, so it
  // must not precede the create/kill/archive flows.
  await page.route("**/v1/Snapshot", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ data: { instances: [] }, error: null }),
    });
  });
  // Empty the task list too (redesign PR2): a task-only project would otherwise keep a
  // project selected, so the GLOBAL no-projects empty state needs both planes empty.
  await page.route("**/v1/ListTasks", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ data: { tasks: [] }, error: null }),
    });
  });
  // Empty the project REGISTRY too (#2456): the switcher now unions ListProjects, and
  // the add-project test above registered mock-repo into the REAL registry — without
  // this mock the union would surface it and this would not be a zero-projects state.
  await page.route("**/v1/ListProjects", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ data: { projects: [] }, error: null }),
    });
  });
  await page.reload();

  // The authed shell still comes up (tokenless loopback), but the rail shows its
  // zero-projects empty-state copy instead of rows, and the count reads 0 — the empty
  // state renders as designed rather than a broken/blank shell. Post-#2456 the copy
  // points at the switcher's add action, not the TUI.
  await expect(page.locator(".af-app")).toBeVisible();
  await expect(page.locator(".af-rail-empty")).toHaveCount(0);
  await expect(page.locator(".af-main .af-recovery h1")).toHaveText("No project registered");
  // #2479: the zero-projects rail names no shell command AND offers no button that
  // cannot act — with no projects the New-session modal's Create is disabled, so a
  // New button here would dead-end. The coherent action is the switcher's
  // "+ Add project" (asserted just below, #2456/#2546), not a rail button.
  await expect(page.locator(".af-main .af-recovery button")).toHaveText("Add project");
  await expect(page.locator(".af-rail-empty .af-rail-empty-new")).toHaveCount(0);
  await expect(page.locator(".af-rail-count")).toHaveText("0");
  // With no project registered the recovery pane offers registration.
  await expect(page.locator(".af-main-empty")).toContainText("No project registered");

  // #2456: the zero-projects switcher is still OPENABLE (the dead end it replaced
  // removed its dead-end "+ New" for), and its ONE coherent action is the "+ Add project"
  // footer — the empty state points the user straight at it. With no project selected
  // there is no Delete-project action alongside it.
  await page.locator(".af-project-switch").click();
  const menu = page.locator(".af-project-menu");
  await expect(menu).toBeVisible();
  await expect(menu.locator(".af-project-menu-empty")).toContainText("No projects yet");
  await expect(menu.locator(".af-project-add")).toBeVisible();
  await expect(menu.locator(".af-project-delete")).toHaveCount(0);
  await page.locator(".af-project-switch").click(); // close the menu

  await page.unroute("**/v1/Snapshot");
  await page.unroute("**/v1/ListTasks");
  await page.unroute("**/v1/ListProjects");
});

test("filter (feat): a project whose sessions are ALL archived reads as empty, and the filter still reveals them", REAL_FIXTURE, async ({
  browser,
}) => {
  // An archived-only project is only reachable when something else keeps the repo a
  // project: a scheduled task. projectSummaries makes a repo a project if it has a LIVE
  // session OR a task, so an archived-only repo with no task stops being one and the
  // switcher drops it entirely (the deliberate #1735 rule — a stale archived-only entry
  // whose delete is a silent no-op must never list).
  //
  // So the fixture is a SYNTHETIC repo: archived sessions + a task to keep it a project.
  // Synthetic and in its own context for the #1898 reason — flipping the REAL rows to
  // archived does not hold, because the events plane keeps pushing session.updated for
  // them and applyEvent lands the daemon's truth straight back on top of the fixture
  // (an earlier draft of this test did exactly that, and the rail refilled with live
  // rows before the first assertion). Ids the daemon has never heard of receive no
  // deltas, so the state is the only state there will ever be.
  const ARCHIVED_REPO = "/work/mock-archived-only";
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.route("**/v1/Snapshot", async (route) => {
    const resp = await route.fetch();
    const body = await resp.json();
    const snap = body?.data as { instances?: Array<Record<string, unknown> & { title: string }> };
    const list = snap?.instances ?? [];
    const proto = { ...(list.find((s) => s.title === SESSION_A) ?? {}) };
    const shelved = (title: string) => ({
      ...proto,
      id: `synth-shelved-${title}`,
      title,
      branch: `synth-shelved-${title}`,
      liveness: 5, // LiveArchived
      in_flight_op: 0,
      worktree: { ...(proto.worktree as Record<string, unknown>), repo_path: ARCHIVED_REPO },
    });
    list.push(shelved("shelf-one"), shelved("shelf-two"));
    if (snap) {
      snap.instances = list;
    }
    await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
  });
  // The task is what keeps the archived-only repo a project at all.
  await p.route("**/v1/ListTasks", async (route) => {
    const resp = await route.fetch();
    const body = await resp.json();
    const data = body?.data as { tasks?: Array<Record<string, unknown>> };
    const tasks = data?.tasks ?? [];
    const proto = { ...(tasks[0] ?? {}) };
    tasks.push({
      ...proto,
      id: "synth-shelved-task",
      name: "shelf-task",
      project_path: ARCHIVED_REPO,
    });
    if (data) {
      data.tasks = tasks;
    }
    await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
  });
  await p.goto("/");
  await expect(p.locator(".af-app")).toBeVisible();

  // The archived-only repo IS a project (its task keeps it listed) — select it.
  await p.locator(".af-project-switch").click();
  await projectItem(p, "mock-archived-only").click();
  await expect(p.locator(".af-project-switch-name")).toHaveText("mock-archived-only");

  // The rail is NOT a blank panel: it says the project has no active work, and —
  // crucially — accounts for what it is hiding rather than leaving the sessions
  // silently missing.
  const empty = p.locator(".af-rail-empty-project");
  await expect(empty).toBeVisible({ timeout: 15_000 });
  await expect(empty).toContainText("No active sessions in");
  await expect(empty).toContainText("mock-archived-only");
  await expect(empty).toContainText("2 archived hidden");
  await expect(p.locator(".af-rail-list .af-row")).toHaveCount(0);
  await expect(p.locator(".af-rail-count")).toHaveText("0");

  // The hint's inline "Show archived" is a real control, not decoration: it reveals the
  // archive in place, from the very empty state that reported it.
  await empty.locator(".af-rail-show-archived").click();
  await expect(p.locator(".af-rail-list .af-row")).toHaveCount(2);
  await expect(p.locator(".af-rail-count")).toHaveText("2");
  await expect(row(p, "shelf-one")).toHaveClass(/af-row-archived/);
  await expect(row(p, "shelf-two")).toHaveClass(/af-row-archived/);
  // The empty state still stands above them, and no longer claims to be hiding
  // anything: "no active sessions" is a statement about live work, not a claim that
  // the rail is bare.
  await expect(empty).toBeVisible();
  await expect(empty).not.toContainText("archived hidden");

  await stopPolledRoutes(ctx);
  await ctx.close();
});

// --- theme (redesign PR1): design tokens + light/dark ----------------------
//
// These run LAST: the first reloads with a persisted dark choice (to prove the boot
// stamp beats first paint), and both mutate localStorage + data-theme. They assert on
// the chrome (data-theme + token-driven computed colors), not on session state, so
// the earlier flows are undisturbed. The final test resets to Auto + clears the saved
// choice so the page is left in its default theme.

/** The computed background color of a selector, for a token-driven-color diff. */
async function bgColor(p: Page, selector: string): Promise<string> {
  return p.evaluate((sel) => {
    const node = document.querySelector(sel);
    return node ? getComputedStyle(node).backgroundColor : "";
  }, selector);
}

/** The resolved value of a CSS custom property on :root, for a token-flip diff. */
async function cssVar(p: Page, name: string): Promise<string> {
  return p.evaluate((n) => getComputedStyle(document.documentElement).getPropertyValue(n).trim(), name);
}

/** WCAG contrast of one semantic foreground token against the surface token. */
async function tokenContrast(p: Page, foreground: string): Promise<number> {
  return p.evaluate((fg) => {
    const probe = document.createElement("span");
    probe.style.color = `var(${fg})`;
    probe.style.backgroundColor = "var(--af-surface)";
    document.body.append(probe);
    const parse = (value: string): number[] => (value.match(/[\d.]+/g) ?? []).slice(0, 3).map(Number);
    const [fr = 0, fgChannel = 0, fb = 0] = parse(getComputedStyle(probe).color);
    const [br = 0, bg = 0, bb = 0] = parse(getComputedStyle(probe).backgroundColor);
    probe.remove();
    const luminance = (rgb: number[]): number => {
      const [r = 0, g = 0, b = 0] = rgb.map((channel) => {
        const value = channel / 255;
        return value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4;
      });
      return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const front = luminance([fr, fgChannel, fb]);
    const back = luminance([br, bg, bb]);
    return (Math.max(front, back) + 0.05) / (Math.min(front, back) + 0.05);
  }, foreground);
}

const CONTRAST_TOKENS = ["--af-ink", "--af-ink-muted", "--af-ready", "--af-running", "--af-dead", "--af-accent"] as const;

test("theme (redesign PR1): a saved dark choice is stamped before the app mounts — no flash", async () => {
  // Persist a dark choice, then install a document-start trap on #app.replaceChildren
  // (how index.ts mounts its content into #app) that records data-theme AT THE EXACT
  // synchronous instant the app first mounts. Because the boot stamp runs at index.ts
  // module top — earlier in the SAME synchronous module turn than mount() — the trap
  // must see data-theme already "dark". This is race-free (no rAF/microtask timing),
  // unlike a paint- or observer-based probe.
  await page.evaluate(() => localStorage.setItem("af-theme", "dark"));
  await page.addInitScript(() => {
    interface ThemeProbe {
      __afMountTheme?: string | null;
    }
    const w = window as unknown as ThemeProbe;
    w.__afMountTheme = "__unset__";
    const orig = Element.prototype.replaceChildren;
    Element.prototype.replaceChildren = function (this: Element, ...args: (Node | string)[]): void {
      if (this.id === "app" && w.__afMountTheme === "__unset__") {
        w.__afMountTheme = document.documentElement.getAttribute("data-theme");
      }
      return orig.apply(this, args);
    };
  });
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();

  const atMount = await page.evaluate(
    () => (window as unknown as { __afMountTheme?: string | null }).__afMountTheme,
  );
  // data-theme was already "dark" the instant the app mounted: no light→dark flash.
  expect(atMount).toBe("dark");
  // And it stuck: <html data-theme="dark"> after the app is up.
  expect(await page.evaluate(() => document.documentElement.getAttribute("data-theme"))).toBe("dark");
  await page.locator('.af-viewtab[data-view="config"]').click();
  await expect(page.locator(".af-theme-select")).toHaveValue("dark");
  await page.locator('.af-viewtab[data-view="sessions"]').click();
});

test("theme (redesign PR1): toggling Light vs Dark changes token-driven colors live", async () => {
  // Force Dark and capture a token-driven color (the rail surface).
  await page.locator('.af-viewtab[data-view="config"]').click();
  await page.locator(".af-theme-select").selectOption("dark");
  await expect(page.locator("html")).toHaveAttribute("data-theme", "dark");
  const darkRail = await bgColor(page, ".af-rail");
  const darkBody = await bgColor(page, "body");
  // The web/iframe-pane tokens (fixed in this PR to match the terminal pane) resolve
  // to their dark values.
  const darkTerm = await cssVar(page, "--af-surface");
  const darkBorderSubtle = await cssVar(page, "--af-border");
  for (const token of CONTRAST_TOKENS) {
    expect(await tokenContrast(page, token), `${token} must hold contrast in dark mode`).toBeGreaterThanOrEqual(4.5);
  }

  // Toggle to Light: the SAME selectors resolve to different token values, proving the
  // chrome is driven by the CSS custom properties, not hardcoded colors.
  await page.locator(".af-theme-select").selectOption("light");
  await expect(page.locator("html")).toHaveAttribute("data-theme", "light");
  const lightRail = await bgColor(page, ".af-rail");
  const lightBody = await bgColor(page, "body");
  const lightTerm = await cssVar(page, "--af-surface");
  const lightBorderSubtle = await cssVar(page, "--af-border");
  for (const token of CONTRAST_TOKENS) {
    expect(await tokenContrast(page, token), `${token} must hold contrast in light mode`).toBeGreaterThanOrEqual(4.5);
  }

  expect(lightRail).not.toBe(darkRail);
  expect(lightBody).not.toBe(darkBody);
  // The web-pane canvas + separator tokens flip too, so the embedded web pane reads
  // correctly in both themes (the dark-mode regression this PR fixes).
  expect(lightTerm).not.toBe(darkTerm);
  expect(lightBorderSubtle).not.toBe(darkBorderSubtle);
  // Slice A uses the fixed generated surface in both modes.
  expect(lightRail).toBe(surfaceRGB("light"));
  expect(darkRail).toBe(surfaceRGB("dark"));
  expect(await bgColor(page, ".af-appbar")).toBe(lightRail);
  await expect(page.locator(".af-theme-select")).toHaveValue("light");

  // Palette responses from old daemons cannot change fixed browser appearance.
  let paletteReads = 0;
  await page.route("**/v1/GetTheme", (route) => { paletteReads++; return route.fulfill({status: 500}); });
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  expect(await bgColor(page, "body")).toBe(surfaceRGB("light"));
  expect(paletteReads).toBe(0);
  await page.unroute("**/v1/GetTheme");
  await page.locator('.af-viewtab[data-view="config"]').click();
  await page.locator(".af-theme-select").selectOption("system");
  await expect(page.locator("html")).not.toHaveAttribute("data-theme");
  await page.emulateMedia({ colorScheme: "dark" });
  await expect(page.locator("html")).toHaveAttribute("data-af-theme", "dark");
  await page.emulateMedia({ colorScheme: "light" });
  await expect(page.locator("html")).toHaveAttribute("data-af-theme", "light");
  await page.evaluate(() => localStorage.removeItem("af-theme"));
  await page.locator('.af-viewtab[data-view="sessions"]').click();

});

// #8901: notifications are on by default, so a device that never chose is
// asked once, from its first tap. The tap must still do what it was for (here,
// open Configuration), the answer is recorded so the next tap asks nothing,
// and whatever the browser answered, no error lands over the user's work: the
// state is in Configuration's "Notifications on this device" row, which is in
// the lazy Configuration chunk.
test("#8901 the first tap asks for notifications once and still opens its view", REAL_FIXTURE, async ({ browser }) => {
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    // Headless Chromium answers "denied" before any question, which af records
    // as off at once. Stub a browser whose question is still open: permission
    // "default", and a question that is dismissed, counted per call.
    await p.addInitScript(() => {
      const w = window as unknown as { __afAsks: number };
      w.__afAsks = 0;
      Object.defineProperty(Notification, "permission", { get: () => "default", configurable: true });
      Notification.requestPermission = () => { w.__afAsks++; return Promise.resolve("default"); };
    });
    const asks = () => p.evaluate(() => (window as unknown as { __afAsks: number }).__afAsks);
    await openTokenless(p);
    expect(await asks(), "nothing asked before a tap").toBe(0);
    expect(await p.evaluate(() => localStorage.getItem("af.notifications"))).toBeNull();

    await p.locator('.af-viewtab[data-view="config"]').click();
    await expect(p.locator(".af-theme-select"), "the tap opened Configuration").toBeVisible();
    await expect.poll(asks, { message: "asked from the first tap" }).toBe(1);
    await expect.poll(() => p.evaluate(() => localStorage.getItem("af.notifications")), { message: "the dismissal is recorded" }).toBe("off");
    const row = p.locator(".af-notify-row");
    await expect(row).toContainText("Notifications on this device");
    await expect(row.locator(".af-notify__status")).toHaveText("Off");
    await expect(row.locator(".af-config-error")).toHaveCount(0);
    await expect(p.locator(".af-modal-card")).toHaveCount(0);
    await expect(p.locator(".af-appbar .af-notify, .af-appbar-tools .af-notify")).toHaveCount(0);

    await p.locator('.af-viewtab[data-view="sessions"]').click();
    await p.locator('.af-viewtab[data-view="config"]').click();
    expect(await asks(), "never asked twice").toBe(1);
  } finally {
    await ctx.close();
  }
});

interface TerminalGeometry {
  hostHeight?: number;
  viewportHeight: number;
  scrollHeight: number;
  scrollTop: number;
  rows: number;
}

async function terminalGeometry(host: Locator, includeHost = false): Promise<TerminalGeometry> {
  return host.evaluate(
    (root, withHost) => {
      const pane = root.querySelector<HTMLElement>(".af-pane-host");
      const viewport = root.querySelector<HTMLElement>(".xterm-viewport");
      return {
        ...(withHost ? { hostHeight: pane?.clientHeight ?? -1 } : {}),
        viewportHeight: viewport?.clientHeight ?? -1,
        scrollHeight: viewport?.scrollHeight ?? -1,
        scrollTop: viewport?.scrollTop ?? -1,
        rows: root.querySelectorAll(".xterm-rows > div").length,
      };
    },
    includeHost,
  );
}

// #6964 stray-writer diagnostics: install the opt-in flag before the bundle's
// first fit so every terminal appends its resize-machinery events to
// window.__afTermTrace (see terminal.ts). A late OpResize then names its
// producer — arm, delivery, decision, or connect — in the run log. The flag is
// off in production; the trace stays inert.
const TERM_DIAG_INIT = "window.__afTermDiag = true; window.__afTermTrace = [];";
const dumpTermTrace = async (p: Page, label: string): Promise<void> => {
  try {
    const trace = await p.evaluate(
      () => (window as unknown as { __afTermTrace?: unknown[] }).__afTermTrace ?? [],
    );
    if (trace.length > 0) {
      console.log(`[6964-diag] ${label}: ${JSON.stringify(trace)}`);
    }
  } catch {
    // The page/context is already gone — nothing to dump.
  }
};

/** Proves the #2347 failure boundary and the user-visible repair against two real
 *  browser subscribers to one PTY. The tall peer deliberately owns a grid larger
 *  than all emitted output, collapsing the first client's scroll range to zero. */
async function assertActiveTerminalReclaimsPeerGeometry(
  first: Page,
  second: Page,
  firstHost: Locator,
  lastLine: string,
  lineCount: number,
  scenario: string,
  expectedFirstRow?: string,
  wheelImmediately = false,
): Promise<void> {
  const firstViewport = firstHost.locator(".xterm-viewport");
  const firstRows = (): Promise<number> => firstHost.locator(".xterm-rows > div").count();

  // On a phone the drawer closes underneath the pointer that selected the row,
  // leaving that pointer over the newly exposed terminal. Move it to inert appbar
  // chrome and cross two paint boundaries so a delayed pointerenter from the drawer
  // transition cannot reassert the tall peer after we return to the first page.
  await second.mouse.move(0, 0);
  await second.evaluate(
    () =>
      new Promise<void>((resolve) => {
        requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
      }),
  );
  await expect
    .poll(firstRows, { message: `${scenario}: the authoritative peer resize must reach the first client` })
    .toBeGreaterThan(lineCount);
  const stranded = await terminalGeometry(firstHost, true);
  expect(stranded.rows, `${scenario}: the peer must overwrite the local row count`).toBeGreaterThan(lineCount);
  expect(stranded.scrollHeight, `${scenario}: the oversized grid must remove the local scroll range`).toBe(
    stranded.viewportHeight,
  );

  // The pointer comes back to the first window before the user reaches for the
  // wheel. Its container never changed, so ResizeObserver has nothing to report;
  // pointer activation must reclaim local geometry. Before #2347, rows stayed at
  // the peer's size, every wheel was dead, and only a physical resize fixed them.
  // The tall peer is already the active page after construction. Re-focusing it
  // here would queue another local fit immediately before the first page's fit;
  // that synthetic race would correctly let the peer win last-writer-wins again.
  if (wheelImmediately) {
    // The peer's authoritative grid persists after disconnect. Close only this
    // page so a delayed tall-host activation cannot win again while this branch
    // isolates the first-wheel-vs-deferred-restore ordering.
    await second.close();
  }
  await first.bringToFront();
  if (wheelImmediately) {
    // Target the actual pane with a trusted pointer transition, then send the real
    // wheel immediately—without polling for the deferred anchor frame in between.
    await firstHost.locator(".af-pane-host").hover();
    await first.mouse.wheel(0, -900);
    await expect
      .poll(firstRows, { message: `${scenario}: the first wheel must refit the peer-owned grid` })
      .toBeLessThan(lineCount);
    await first.evaluate(
      () =>
        new Promise<void>((resolve) => {
          requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
        }),
    );
    const repaired = await terminalGeometry(firstHost);
    expect(
      repaired.scrollHeight,
      `${scenario}: the first wheel must recreate scrollback; geometry=${JSON.stringify({ stranded, repaired })}`,
    ).toBeGreaterThan(repaired.viewportHeight);
    expect(
      repaired.scrollTop,
      `${scenario}: deferred restore must not erase the first wheel; geometry=${JSON.stringify({ stranded, repaired })}`,
    ).toBeLessThan(repaired.scrollHeight - repaired.viewportHeight);
    return;
  }
  // Target the actual xterm mount, not its full split-layout wrapper. On narrow
  // layouts the wrapper also spans drawer/scrim stacking surfaces; the production
  // activation listener lives on .af-pane-host.
  await firstHost.locator(".af-pane-host").hover();
  await expect
    .poll(firstRows, { message: `${scenario}: pointer activation must refit; stranded=${JSON.stringify(stranded)}` })
    .toBeLessThan(lineCount);
  const refit = await terminalGeometry(firstHost);
  expect(
    refit.scrollHeight,
    `${scenario}: the local grid must recreate scrollback; geometry=${JSON.stringify({ stranded, refit })}`,
  ).toBeGreaterThan(refit.viewportHeight);
  await expect
    .poll(() => firstViewport.evaluate((el) => el.scrollTop), {
      message: `${scenario}: activation must restore the pre-peer position; geometry=${JSON.stringify({ stranded, refit })}`,
    })
    .toBeGreaterThan(0);
  if (expectedFirstRow !== undefined) {
    await expect(firstHost.locator(".xterm-rows > div").first()).toHaveText(expectedFirstRow);
  } else {
    // A bottom-following viewport must still show the newest output. A deliberately
    // scrolled-up viewport proved that output before activation and must not be
    // yanked down merely so the newest line remains in xterm's rendered DOM.
    await expect(firstHost).toContainText(lastLine);
  }
  const repaired = await terminalGeometry(firstHost);
  await first.mouse.wheel(0, -900);
  await expect
    .poll(() => firstViewport.evaluate((el) => el.scrollTop), {
      message: `${scenario}: wheel must work without a resize; geometry=${JSON.stringify({ stranded, repaired })}`,
    })
    .toBeLessThan(repaired.scrollTop);
}

test("#2933: session churn patches the rail without taking the reader back to the top", REAL_FIXTURE, async ({
  browser,
}) => {
  // Churn must preserve scroll whether the client rebuilds or patches rows.
  // Observe descendants: keyed snapshots retain the list children (#3914), so
  // requiring their replacement would reject the intended optimization.
  // An actual row mutation still proves the out-of-band event arrived.
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const tabName = "scrollkeep-2933";

  // Short viewport so the seeded rail is taller than its box — without an overflowing
  // rail there is no scroll offset to lose and the test would prove nothing.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 400 } });
  const p = await ctx.newPage();
  let created = false;
  try {
    await openTokenless(p);
    const list = p.locator(".af-rail-list");
    const overflows = await list.evaluate((el) => el.scrollHeight > el.clientHeight + 8);
    expect(overflows, "the seeded rail must overflow at 400px, or this proves nothing").toBe(true);

    // Park the reader somewhere that is not the top.
    await list.evaluate((el) => {
      el.scrollTop = 64;
    });
    const parked = await list.evaluate((el) => el.scrollTop);
    expect(parked, "the rail must actually be scrolled before the churn").toBeGreaterThan(0);

    await p.evaluate(() => {
      const el = document.querySelector(".af-rail-list");
      const w = window as unknown as { __railPatches: number };
      w.__railPatches = 0;
      if (el) {
        new MutationObserver(() => {
          w.__railPatches += 1;
        }).observe(el, { childList: true, subtree: true });
      }
    });

    // Churn from OUTSIDE the browser, on a session nothing has selected: exactly the
    // shape of the real complaint, where somebody else's session moves the list.
    //
    // SESSION_A, not SESSION_B: this test sits late in the serial file, and by here an
    // earlier flow has ARCHIVED probe-b — tab-create then fails with "cannot add a tab
    // to an archived session". The #2347 flow just above does tab-create on A at this
    // same position, so A is known live here.
    af("sessions", "tab-create", SESSION_A, "--command", "bash", "--name", tabName);
    created = true;

    await expect
      .poll(() => p.evaluate(() => (window as unknown as { __railPatches: number }).__railPatches), {
        message: "the out-of-band change must actually patch a rail row",
        timeout: 20_000,
      })
      .toBeGreaterThan(0);

    expect(
      await list.evaluate((el) => el.scrollTop),
      "a patch driven by churn must keep the reader's place",
    ).toBe(parked);
  } finally {
    if (created) {
      try {
        af("sessions", "tab-delete", SESSION_A, "--name", tabName);
      } catch {
        // best effort: the assertion above is the subject, not the cleanup
      }
    }
    await ctx.close();
  }
});

test("#2347: activating a terminal repairs peer-owned geometry before scrolling", REAL_FIXTURE, async ({
  browser,
}) => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const shellName = "peer-fit-2347";

  const firstCtx = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  await firstCtx.addInitScript(TERM_DIAG_INIT);
  let secondCtx: BrowserContext | null = null;
  let created = false;
  try {
    const first = await firstCtx.newPage();
    await openTokenless(first);
    await row(first, SESSION_GEOM).click();
    af("sessions", "tab-create", SESSION_GEOM, "--command", "bash", "--name", shellName);
    created = true;
    const firstShell = first.locator(".af-tabbar .af-tab", { hasText: shellName });
    await expect(firstShell).toHaveCount(1, { timeout: 15_000 });
    await firstShell.click();
    await expect(first.locator(".af-main")).toHaveAttribute("data-term-status", "open");
    const firstHost = first.locator(".af-term-host");
    const firstRows = (): Promise<number> => firstHost.locator(".xterm-rows > div").count();
    await expect.poll(firstRows).toBeGreaterThan(24);
    const localRows = await firstRows();
    const localViewport = first.viewportSize();
    expect(localViewport, "desktop peer test needs a fixed local viewport").not.toBeNull();

    await firstHost.click();
    await first.keyboard.type("for i in $(seq 1 60); do echo peer-fit-line-$i; done");
    await first.keyboard.press("Enter");
    await expect(firstHost).toContainText("peer-fit-line-60", { timeout: 15_000 });
    const firstViewport = firstHost.locator(".xterm-viewport");
    await first.mouse.wheel(0, -180);
    await expect
      .poll(async () => {
        const { scrollHeight, viewportHeight, scrollTop } = await terminalGeometry(firstHost);
        return scrollTop > 0 && scrollTop < scrollHeight - viewportHeight;
      }, { message: "desktop shell setup must pause on a real middle scrollback line" })
      .toBe(true);
    const readingLine = (await firstHost.locator(".xterm-rows > div").first().textContent()) ?? "";
    expect(readingLine.trim(), "desktop shell setup must anchor a non-empty visible line").not.toBe("");
    // Leave the pane for the peer window. Returning across this boundary is the
    // pointer-activation path a side-by-side user takes before their first wheel.
    await first.mouse.move(0, 0);

    secondCtx = await browser.newContext({ viewport: { width: 1280, height: 2000 } });
    await secondCtx.addInitScript(TERM_DIAG_INIT);
    const second = await secondCtx.newPage();
    await openTokenless(second);
    await row(second, SESSION_GEOM).click();
    const secondShell = second.locator(".af-tabbar .af-tab", { hasText: shellName });
    await expect(secondShell).toHaveCount(1, { timeout: 15_000 });
    await secondShell.click();
    await expect(second.locator(".af-main")).toHaveAttribute("data-term-status", "open");
    const secondHost = second.locator(".af-term-host");
    await expect.poll(firstRows).toBeGreaterThan(60);
    // New output while the first client is inactive must not stale its reading
    // anchor. A one-time distance from the bottom jumps down by these ten lines.
    await secondHost.click();
    await second.keyboard.type("for i in $(seq 61 70); do echo peer-fit-line-$i; done");
    await second.keyboard.press("Enter");
    await expect(firstHost).toContainText("peer-fit-line-70", { timeout: 15_000 });
    await assertActiveTerminalReclaimsPeerGeometry(
      first,
      second,
      firstHost,
      "peer-fit-line-70",
      60,
      "desktop shell",
      readingLine,
    );

    await test.step("a second peer resize already matching the local grid still restores the reading anchor", async () => {
      const secondReadingLine = (await firstHost.locator(".xterm-rows > div").first().textContent()) ?? "";
      expect(secondReadingLine.trim(), "second peer setup must anchor a visible line").not.toBe("");
      await first.mouse.move(0, 0);

      // The tall peer reclaims the shared PTY, so the first client records a fresh
      // pending anchor. Then the SAME peer resizes to the first page's viewport and
      // broadcasts the local grid before the first page becomes active again.
      await second.bringToFront();
      await secondHost.locator(".af-pane-host").hover();
      await expect
        .poll(firstRows, { message: "the tall peer must own the grid before returning it to local size" })
        .toBeGreaterThan(60);
      await second.setViewportSize(localViewport!);
      await awaitFrame(second, "the peer restoring the first host's viewport size");
      await awaitFrame(first, "the first client repainting the echoed grid");
      await expect
        .poll(firstRows, { message: "the peer's second resize must already match the first host's local rows" })
        .toBe(localRows);
      const alreadyLocal = await terminalGeometry(firstHost, true);

      // No FitAddon resize is needed now, but the peer reflows above still displaced
      // the viewport. Activation must consume the pending marker independently of
      // whether `needsFit` is true.
      await first.bringToFront();
      await firstHost.locator(".af-pane-host").hover();
      await first.evaluate(
        () =>
          new Promise<void>((resolve) => {
            requestAnimationFrame(() => requestAnimationFrame(() => resolve()));
          }),
      );
      await expect(
        firstHost.locator(".xterm-rows > div").first(),
        `already-local activation must restore the named reading row; geometry=${JSON.stringify(alreadyLocal)}`,
      ).toHaveText(secondReadingLine);
    });
  } finally {
    for (const p of firstCtx.pages()) await dumpTermTrace(p, "2347-first");
    for (const p of secondCtx?.pages() ?? []) await dumpTermTrace(p, "2347-second");
    await secondCtx?.close();
    await firstCtx.close();
    if (created) {
      try {
        af("sessions", "tab-delete", SESSION_GEOM, "--name", shellName);
      } catch {
        // The throwaway daemon may already have removed a failed startup.
      }
    }
  }
});

test("#2347: the mobile agent terminal also reclaims peer-owned geometry", REAL_FIXTURE, async ({ browser }) => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const sessionName = "peer-agent-2347";
  af("sessions", "create", "--name", sessionName, "--program", "claude");

  const firstCtx = await browser.newContext({ viewport: { width: 375, height: 667 } });
  await firstCtx.addInitScript(TERM_DIAG_INIT);
  let secondCtx: BrowserContext | null = null;
  try {
    const first = await firstCtx.newPage();
    await openTokenless(first);
    await first.locator(".af-nav-toggle").click();
    await expect(row(first, sessionName)).toBeVisible({ timeout: 15_000 });
    await row(first, sessionName).click();
    await expect(first.locator(".af-main")).toHaveAttribute("data-term-status", "open");
    const firstHost = first.locator(".af-term-host");
    const firstRows = (): Promise<number> => firstHost.locator(".xterm-rows > div").count();
    await expect.poll(firstRows).toBeGreaterThan(0);
    // lineCount has to sit between the two grids this test drives: above the live
    // local rows so the seeded output overflows them, yet under HALF the tall
    // peer's — every typed line emits two rows (the PTY echo plus cat's copy),
    // and the peer check only proves its point while the tall grid swallows all
    // of them. Size it from the settled grid, not a constant: #5492's font
    // halving roughly doubled the phone row count a fixed count was sized for.
    let localRows = 0;
    await expect
      .poll(async () => {
        const next = await firstRows();
        const settled = next > 0 && next === localRows;
        localRows = next;
        return settled;
      }, { message: "the phone grid must finish its attach fit before it is measured" })
      .toBe(true);
    const lineCount = Math.floor((localRows * 3) / 2);
    const lastLine = `peer-agent-line-${lineCount}`;
    await expect.poll(firstRows).toBeLessThan(lineCount);

    // The fixture's `claude` is the real agent-tab PTY path with a deterministic
    // cat-shaped agent. Feed it many lines directly so this test covers the agent
    // terminal without polluting SESSION_A's marker-dependent serial flows. Use
    // real Enter key events: insertText("\\n") writes literal LF bytes and does
    // not exercise the PTY line discipline, so it can paint text without creating
    // the row progression/scrollback that this regression needs.
    await firstHost.click();
    for (let i = 1; i <= lineCount; i += 1) {
      await first.keyboard.type(`peer-agent-line-${i}`);
      await first.keyboard.press("Enter");
    }
    await expect(firstHost).toContainText(lastLine, { timeout: 15_000 });
    const local = await terminalGeometry(firstHost);
    expect(
      local.scrollHeight,
      `mobile agent setup must have scrollback; geometry=${JSON.stringify(local)}`,
    ).toBeGreaterThan(local.viewportHeight);
    expect(
      local.scrollTop,
      `mobile agent setup must start at the bottom; geometry=${JSON.stringify(local)}`,
    ).toBeGreaterThan(0);
    await first.mouse.move(0, 0);

    const peerContext = await browser.newContext({ viewport: { width: 375, height: 2000 } });
    await peerContext.addInitScript(TERM_DIAG_INIT);
    secondCtx = peerContext;
    const openTallPeer = async (label: string): Promise<Page> => {
      const peer = await peerContext.newPage();
      await openTokenless(peer);
      await peer.locator(".af-nav-toggle").click();
      await expect(row(peer, sessionName)).toBeVisible({ timeout: 15_000 });
      await row(peer, sessionName).click();
      await expect(peer.locator(".af-main")).toHaveAttribute("data-term-status", "open");
      await expect.poll(firstRows, { message: label }).toBeGreaterThan(lineCount);
      const stranded = await terminalGeometry(firstHost, true);
      expect(stranded.rows, `${label}; peer geometry=${JSON.stringify(stranded)}`).toBeGreaterThan(lineCount);
      expect(stranded.scrollHeight, `${label}; peer geometry=${JSON.stringify(stranded)}`).toBe(
        stranded.viewportHeight,
      );
      return peer;
    };
    const expectSettledLocalGeometry = async (label: string): Promise<void> => {
      let observed = await terminalGeometry(firstHost, true);
      try {
        await expect
          .poll(
            async () => {
              observed = await terminalGeometry(firstHost, true);
              return observed.rows < lineCount && observed.scrollHeight > observed.viewportHeight;
            },
            { message: label },
          )
          .toBe(true);
      } catch (error) {
        const detail = error instanceof Error ? error.message : String(error);
        throw new Error(`${label}; last geometry=${JSON.stringify(observed)}\n${detail}`);
      }
    };

    // Each tall peer leaves its authoritative grid behind, then disconnects. That
    // isolates the local trigger under test: an activation still queued in a live
    // peer is a legitimate later writer, not evidence that this host failed to fit.
    // Start with #2354's explicit drawer transition. dispatchEvent deliberately does
    // not focus or move a pointer into this page, so the only possible repair is the
    // app shell's layout-change hook — not #2347's focus/pointer fallbacks.
    let peer = await openTallPeer("the tall peer must strand the mobile client before the drawer check");
    await peer.close();
    await test.step("drawer visibility transitions explicitly refit the active pane", async () => {
      const app = first.locator(".af-app");
      const toggle = first.locator(".af-nav-toggle");
      await toggle.dispatchEvent("click");
      await expect(app).toHaveClass(/af-nav-open/);
      await expectSettledLocalGeometry("opening the overlay must reclaim peer-owned terminal geometry");
      await toggle.dispatchEvent("click");
      await expect(app).not.toHaveClass(/af-nav-open/);
    });

    // Exercise the real xterm DOM listeners while the stale peer grid remains.
    peer = await openTallPeer("the tall peer must strand the mobile client before the touch check");
    await peer.close();
    await test.step("touch scroll input reclaims the peer grid", async () => {
      await firstHost.locator(".af-pane-host").dispatchEvent("touchmove", {
        bubbles: true,
        cancelable: true,
        touches: [{ identifier: 1, clientX: 180, clientY: 300 }],
        changedTouches: [{ identifier: 1, clientX: 180, clientY: 300 }],
      });
      await expectSettledLocalGeometry("touchmove must reclaim the measurable local grid and rebuild scrollback");
    });

    peer = await openTallPeer("the next tall peer must strand the mobile client before the scrollbar check");
    await peer.close();
    await test.step("scrollbar input reclaims the peer grid", async () => {
      await firstHost.locator(".xterm-viewport").dispatchEvent("pointerdown", {
        bubbles: true,
        cancelable: true,
        pointerType: "mouse",
        button: 0,
        buttons: 1,
      });
      await expectSettledLocalGeometry("a pointer on xterm's scrollbar viewport must reclaim the local grid");
    });

    peer = await openTallPeer("the final tall peer must strand the mobile client before the immediate-wheel check");

    await assertActiveTerminalReclaimsPeerGeometry(
      first,
      peer,
      firstHost,
      lastLine,
      lineCount,
      "mobile agent",
      undefined,
      true,
    );
  } finally {
    for (const p of firstCtx.pages()) await dumpTermTrace(p, "2347m-first");
    for (const p of secondCtx?.pages() ?? []) await dumpTermTrace(p, "2347m-peer");
    await secondCtx?.close();
    await firstCtx.close();
    try {
      af("sessions", "kill", sessionName);
    } catch {
      // The throwaway daemon may already have removed a failed startup.
    }
  }
});

// The #1812 regression guard: a tab created or deleted by ANY actor other than
// this browser window — an agent running `af sessions tab-create` inside its own
// session, the TUI, a script, a second window — must reach an already-open client
// live. Before the fix the daemon persisted the roster silently, so the SPA (which
// only re-Snapshots after its OWN mutation, and never polls) stayed stale until the
// user reloaded or an unrelated session.updated happened to repair it as a
// side-effect. On a quiet session that repair never comes — which broke the web
// tab's stated purpose: letting an agent inject a live browser view into the user's
// screen.
//
// The mutation is driven through the real `af` CLI over the control socket, not the
// HTTP API the SPA uses, so this also proves the event reaches the browser
// regardless of which transport drove the change (both mutate one Manager).
test("#1812: a tab created/deleted out-of-band reaches the open client with no reload", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const OOB_TAB = "livepreview";

  await row(page, SESSION_A).click();
  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar).toBeVisible();
  const oob = tabbar.locator(".af-tab", { hasText: OOB_TAB });
  await expect(oob).toHaveCount(0);

  // Stamp the live document. A reload wipes this, so asserting it survives is what
  // makes "WITHOUT a reload" a real claim rather than an assumption — the whole
  // point of #1812 is that the user must not have to refresh.
  await page.evaluate(() => {
    (window as Window & { __af1812?: boolean }).__af1812 = true;
  });
  const notReloaded = (): Promise<boolean> =>
    page.evaluate(() => (window as Window & { __af1812?: boolean }).__af1812 === true);

  // Repro A: an agent injects a live browser view mid-work. The tab must land in
  // this window, which did not create it.
  af("sessions", "tab-create", SESSION_A, "--kind", "web", "--port", "3200", "--name", OOB_TAB);
  await expect(oob, "a tab created out-of-band must appear without a reload").toHaveCount(1, {
    timeout: 15_000,
  });
  expect(await notReloaded(), "the tab must arrive on the LIVE page, not via a reload").toBe(true);

  // The delete side: the tab must vanish from a window that did not close it.
  af("sessions", "tab-delete", SESSION_A, "--name", OOB_TAB);
  await expect(oob, "a tab deleted out-of-band must disappear without a reload").toHaveCount(0, {
    timeout: 15_000,
  });
  expect(await notReloaded()).toBe(true);
});

test("#2330: an older reconnect Snapshot cannot overwrite a newer session event", REAL_FIXTURE, async ({ browser }) => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, "sessions", ...args], { stdio: "pipe" });
  };

  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  const tabName = "resync-race-2330";
  let created = false;
  let snapshotCalls = 0;
  let releaseStale = (): void => {};
  const staleGate = new Promise<void>((resolve) => {
    releaseStale = resolve;
  });
  let staleCaptured = (): void => {};
  const staleStarted = new Promise<void>((resolve) => {
    staleCaptured = resolve;
  });
  let staleResponseCaptured = false;
  let staleSettled = (): void => {};
  const staleFinished = new Promise<void>((resolve) => {
    staleSettled = resolve;
  });

  try {
    await p.route("**/v1/Snapshot", async (route) => {
      const call = ++snapshotCalls;
      try {
        const response = await route.fetch();
        const body = await response.body();
        if (call === 2) {
          staleResponseCaptured = true;
          staleCaptured();
          await staleGate;
        }
        await route.fulfill({ status: response.status(), headers: response.headers(), body });
      } finally {
        if (call === 2) {
          staleSettled();
        }
      }
    });

    // Install the route BEFORE first navigation: connect performs one bootstrap
    // Snapshot, then the newly-open events socket asks for an authoritative resync.
    // Hold that SECOND response after the daemon has already produced it, making it
    // provably older than the event below. There is no prior page whose delayed
    // first-open resync can steal either call number (Codex review P2).
    await openTokenless(p);
    await row(p, SESSION_A).click();
    await expect(p.locator(".af-tabbar")).toBeVisible();
    await staleStarted;

    af("tab-create", SESSION_A, "--kind", "web", "--url", WEBTAB_EXTERNAL_URL, "--name", tabName);
    created = true;
    const liveTab = p.locator(".af-tabbar .af-tab", { hasText: tabName });
    await expect(liveTab, "the real session.updated event lands while the older Snapshot is held").toHaveCount(1);

    releaseStale();
    await expect
      .poll(() => snapshotCalls, {
        message: "discarding a Snapshot crossed by an event schedules a fresh authoritative resync",
        timeout: 5_000,
      })
      .toBeGreaterThanOrEqual(3);
    await expect(liveTab, "the older Snapshot must not rewind the newer event").toHaveCount(1);
  } finally {
    releaseStale();
    if (staleResponseCaptured) {
      await staleFinished;
    }
    await stopPolledRoutes(ctx);
    if (created) {
      af("tab-delete", SESSION_A, "--name", tabName);
    }
    await ctx.close();
  }
});

// The other half of #1812/#1815's bill: the event must arrive WITHOUT disturbing
// what the user is doing. Delivering a tab into the open window is only half the
// feature if it rips the pane they are reading out from under them.
//
// The regression: reconcile re-inserted the split DOM on every resync, and
// re-inserting a pane container detaches it — even when it goes straight back into
// the same parent. The browser drops the scroll offset of every scrollable
// descendant on detach, so the xterm viewport rewound to 0 while xterm's own scroll
// position (ydisp) stayed put. That desync is what killed the WHEEL: a viewport
// pinned at 0 has nothing left to scroll up, emits no scroll event, and xterm never
// moves. It looked like "scrolling is broken", and it healed on the next chunk of
// output (which resyncs scrollTop) — so it bit hardest on a QUIET pane, which is
// exactly the pane someone is scrolled up reading.
//
// Driven through the real `af` CLI, like the #1812 test above: a tab created by
// someone else, on the session being watched, while its scrollback is parked.
test("#1815: a tab created out-of-band must not rewind the scrolled terminal", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const SCROLL_TAB = "scrollprobe";
  const SHELL_TAB = "scrollshell";

  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER);

  // Scrollback needs a real PTY: the seeded agent tab is a fake agent that only
  // echoes. Create a shell tab under a name of our own rather than clicking + — the
  // suite is serial and "Terminal" is the default name every other tab test uses,
  // so a leaked one would make this ambiguous.
  const tabbar = page.locator(".af-tabbar");
  // Whatever this serial suite has left on the session — restored at the end, since
  // the tests after this one inherit it.
  const tabsBefore = await tabbar.locator(".af-tab").count();
  af("sessions", "tab-create", SESSION_A, "--command", "bash", "--name", SHELL_TAB);
  const shell = tabbar.locator(".af-tab", { hasText: SHELL_TAB });
  await expect(shell).toHaveCount(1, { timeout: 15_000 });
  await shell.click();
  await expect(shell).toHaveClass(/af-tab-active/);
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");

  // More than one screen of numbered output, so which line is on screen is exact.
  // xterm renders only the VISIBLE rows, so the pane's text IS its viewport.
  const host = page.locator(".af-term-host");
  await page.keyboard.type("for i in $(seq 1 200); do echo scrollback-line-$i; done");
  await page.keyboard.press("Enter");
  await expect(host).toContainText("scrollback-line-200", { timeout: 15_000 });

  // Park the view up in the scrollback, the way a user reads back through output.
  await host.hover();
  await page.mouse.wheel(0, -900);
  await expect(host, "the wheel must move the viewport off the bottom").not.toContainText(
    "scrollback-line-200",
  );
  const viewport = page.locator(".af-term-host .xterm-viewport");
  const parked = await viewport.evaluate((el) => el.scrollTop);
  expect(parked, "a scrolled-up viewport sits off 0").toBeGreaterThan(0);
  const reading = await host.textContent();

  // Someone else adds a tab to the session being watched. #1815 fans the
  // session.updated out to this window, which re-projects the whole session.
  const probe = page.locator(".af-tabbar .af-tab", { hasText: SCROLL_TAB });
  af("sessions", "tab-create", SESSION_A, "--kind", "web", "--port", "3201", "--name", SCROLL_TAB);
  // The event really landed here — otherwise the assertions below would pass on a
  // client that never re-projected, proving nothing.
  await expect(probe, "the out-of-band tab must reach this window").toHaveCount(1, {
    timeout: 15_000,
  });

  // The pane is untouched: same shell tab, same line, same viewport offset.
  await expect(host).not.toContainText("scrollback-line-200");
  expect(await viewport.evaluate((el) => el.scrollTop), "the viewport must not rewind").toBe(parked);
  expect(await host.textContent(), "the parked view must not move").toBe(reading);

  // ...and the wheel still WORKS afterwards, which is the symptom that was reported:
  // the rewound viewport had nothing left to scroll, so wheel-up went dead.
  await page.mouse.wheel(0, -300);
  await expect
    .poll(async () => viewport.evaluate((el) => el.scrollTop), {
      message: "wheel-up must still scroll after an out-of-band resync",
    })
    .toBeLessThan(parked);

  // Put the roster back: this suite is serial, so both tabs would otherwise leak
  // into every test after this one.
  af("sessions", "tab-delete", SESSION_A, "--name", SCROLL_TAB);
  await expect(probe).toHaveCount(0, { timeout: 15_000 });
  af("sessions", "tab-delete", SESSION_A, "--name", SHELL_TAB);
  await expect(shell).toHaveCount(0, { timeout: 15_000 });
  // The roster this test perturbed is back as it found it. Which tab the pane FALLS
  // BACK to once its own tab is deleted out from under it is a separate contract
  // (the tab tests above own it), so this stops at the roster — but the suite is
  // serial, so park the pane back on the agent tab rather than leave the next test
  // to inherit whatever the fallback picked.
  await expect(tabbar.locator(".af-tab")).toHaveCount(tabsBefore, { timeout: 15_000 });
  await tabbar.locator(".af-tab", { hasText: "Agent" }).click();
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 15_000 });
});

// The same rewind, one gesture later (local Codex review of #1894).
//
// Resizing a divider persists through setRatio, which rebuilds every SplitNode —
// so the root comes back as a NEW object even though the drag already applied the
// ratios to the live DOM and nothing structural moved. That left builtTree pointing
// at the superseded root, and the next roster resync saw tree !== builtTree, took
// the rebuild branch, and rewound the scrolled terminal exactly as before. The
// primary fix held right up until the user touched a divider.
//
// The resize ITSELF is allowed to move the viewport (a narrower pane reflows, and
// xterm rewraps), so the baseline is re-read once the resize has settled. What must
// not move it is the RESYNC that follows.
test("#1815: a resize must not re-arm the rewind on the next out-of-band resync", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const SHELL_TAB = "resizeshell";
  const PROBE_TAB = "resizeprobe";

  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  // Park on the agent tab explicitly: layouts are retained per session, so this
  // pane shows whatever the last test left it on, not necessarily the agent.
  const tabbar = page.locator(".af-tabbar");
  const tabsBefore = await tabbar.locator(".af-tab").count();
  await tabbar.locator(".af-tab", { hasText: "Agent" }).click();
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 15_000 });

  // A shell tab to scroll, and a split so there IS a divider to drag.
  af("sessions", "tab-create", SESSION_A, "--command", "bash", "--name", SHELL_TAB);
  const shellTab = tabbar.locator(".af-tab", { hasText: SHELL_TAB });
  await expect(shellTab).toHaveCount(1, { timeout: 15_000 });
  await shellTab.click();
  await expect(shellTab).toHaveClass(/af-tab-active/);
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");

  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 15_000 });
  const shellPane = page.locator(".af-term-host .af-pane", { hasNotText: READY_MARKER });
  await expect(shellPane).toHaveCount(1);

  // Fill the shell pane's scrollback and park the view up in it.
  await shellPane.locator(".af-pane-host").click();
  await expect(page.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  await page.keyboard.type("for i in $(seq 1 200); do echo resize-line-$i; done");
  await page.keyboard.press("Enter");
  await expect(shellPane).toContainText("resize-line-200", { timeout: 15_000 });
  await shellPane.hover();
  await page.mouse.wheel(0, -900);
  await expect(shellPane).not.toContainText("resize-line-200");

  // Drag the divider — real pointer events, since it captures the pointer.
  const divider = page.locator(".af-term-host .af-divider").first();
  const box = await divider.boundingBox();
  expect(box, "a split must have a divider to drag").toBeTruthy();
  const bx = (box as { x: number; width: number }).x + (box as { width: number }).width / 2;
  const by = (box as { y: number; height: number }).y + (box as { height: number }).height / 2;
  await page.mouse.move(bx, by);
  await page.mouse.down();
  await page.mouse.move(bx - 80, by, { steps: 8 });
  await page.mouse.up();

  // Let the resize settle (the fit is debounced) and take the post-resize baseline:
  // the reflow above is legitimate, the resync below is not.
  const viewport = shellPane.locator(".xterm-viewport");
  await expect
    .poll(async () => viewport.evaluate((el) => el.scrollTop), {
      message: "the resized pane must still be parked off the bottom",
      timeout: 10_000,
    })
    .toBeGreaterThan(0);
  // Wait for the DEBOUNCED fit to stop moving, rather than sleeping 500ms and hoping
  // (#2893). A fixed sleep is a guess about machine speed: under load the sample below
  // lands mid-flight and every later comparison is against a moving baseline. Poll for
  // the real condition instead — two consecutive reads that agree.
  //
  // The sampling interval is explicit and must exceed terminal.ts's RESIZE_DEBOUNCE_MS
  // (120ms): scheduleFit waits out that debounce after the last ResizeObserver event
  // before it calls fitVisibleHost, so two samples taken at the poller's default
  // cadence can BOTH land before the fit has even fired and read as "stable". Three
  // agreeing samples 250ms apart span 500ms, well past the debounce, so the value
  // captured is the settled one rather than the pre-fit one.
  let previous = -1;
  let agreements = 0;
  await expect
    .poll(
      async () => {
        const now = await viewport.evaluate((el) => el.scrollTop);
        agreements = now === previous ? agreements + 1 : 0;
        previous = now;
        return agreements;
      },
      {
        message: "the resized pane's scroll position must stop moving before it is sampled",
        intervals: [250, 250, 250, 250, 250, 250, 250, 250],
        timeout: 15_000,
      },
    )
    .toBeGreaterThanOrEqual(2);
  const parked = previous;
  const reading = await shellPane.textContent();

  // The resync that used to rewind it: someone else adds a tab.
  const probe = tabbar.locator(".af-tab", { hasText: PROBE_TAB });
  af("sessions", "tab-create", SESSION_A, "--kind", "web", "--port", "3202", "--name", PROBE_TAB);
  await expect(probe, "the out-of-band tab must reach this window").toHaveCount(1, {
    timeout: 15_000,
  });

  expect(
    await viewport.evaluate((el) => el.scrollTop),
    "a resync after a resize must not rewind the viewport",
  ).toBe(parked);
  expect(await shellPane.textContent(), "the parked view must not move").toBe(reading);

  // Put it all back for the serial tests after this one.
  af("sessions", "tab-delete", SESSION_A, "--name", PROBE_TAB);
  await expect(probe).toHaveCount(0, { timeout: 15_000 });
  await page
    .locator(".af-term-host .af-pane", { hasText: READY_MARKER })
    .locator(".af-pane-close")
    .click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  af("sessions", "tab-delete", SESSION_A, "--name", SHELL_TAB);
  await expect(shellTab).toHaveCount(0, { timeout: 15_000 });
  await expect(tabbar.locator(".af-tab")).toHaveCount(tabsBefore, { timeout: 15_000 });
});

// The #1812 review guard (Codex): a close is async, and `next` is computed from the
// index that was active when it was ISSUED. A slow CloseTab leaves a window in which
// the user can select another tab — and re-pointing the pane from that stale index
// afterwards would yank their selection away. The user's newer intent must win. The
// roster event races the same window and must still be free to pass the guard, which
// is why it keys off explicit layout mutations rather than the tab index itself.
test("#1812 review: a close held in flight must not clobber a tab the user picks meanwhile", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };

  await row(page, SESSION_A).click();
  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar).toBeVisible();
  const active = page.locator(".af-tab.af-tab-active .af-tab-label");

  // Two named tabs: "doomed" is closed, "keeper" is focused when the close is issued
  // (so the stale `next` would point back at it). Named via the CLI so neither the
  // labels nor the ordinals depend on what earlier tests left behind.
  af("sessions", "tab-create", SESSION_A, "--kind", "web", "--url", WEBTAB_EXTERNAL_URL, "--name", "doomed");
  af("sessions", "tab-create", SESSION_A, "--kind", "web", "--url", WEBTAB_EXTERNAL_URL, "--name", "keeper");
  const doomed = tabbar.locator(".af-tab", { hasText: "doomed" });
  const keeper = tabbar.locator(".af-tab", { hasText: "keeper" });
  await expect(doomed).toHaveCount(1, { timeout: 15_000 });
  await expect(keeper).toHaveCount(1, { timeout: 15_000 });

  await keeper.click();
  await expect(active).toHaveText("keeper");

  // Hold CloseTab open so the mid-flight window is deterministic rather than a race
  // against a fast local daemon.
  let releaseClose: (() => void) | undefined;
  const closeHeld = new Promise<void>((resolve) => {
    releaseClose = resolve;
  });
  let closeInFlight = false;
  await page.unroute("**/v1/CloseTab");
  await page.route("**/v1/CloseTab", async (route) => {
    closeInFlight = true;
    await closeHeld;
    await route.continue();
  });

  await doomed.locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect.poll(() => closeInFlight, { timeout: 15_000 }).toBe(true);

  // Mid-flight: the user picks the agent tab. This is the intent the close must respect.
  await tabbar.locator(".af-tab", { hasText: "Agent" }).first().click();
  await expect(active).toHaveText("Agent");

  // Let the close land. Its `next` was computed against "keeper" — applying it now
  // would snap the pane back to "keeper" and lose the user's choice.
  releaseClose?.();
  await expect(doomed).toHaveCount(0, { timeout: 15_000 });
  await expect(active, "the user's mid-flight selection must survive the close").toHaveText("Agent");

  await page.unroute("**/v1/CloseTab");
  af("sessions", "tab-delete", SESSION_A, "--name", "keeper");
  await expect(keeper).toHaveCount(0, { timeout: 15_000 });
});

// The post-merge Codex findings on #1815. All three are the same shape: #1815 made
// out-of-band roster changes reach an open client LIVE, which turned three latent
// ordinal-vs-identity assumptions into reachable misroutes. Each drives the exact
// scenario Codex described and asserts on the tab the user is actually looking at.

test("#1815 review: a concurrent out-of-band close cannot re-point the pane to a neighbour", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, "sessions", ...args], { stdio: "pipe" });
  };

  await row(page, SESSION_A).click();
  const tabbar = page.locator(".af-tabbar");
  await expect(tabbar).toBeVisible();
  const active = page.locator(".af-tab.af-tab-active .af-tab-label");
  // Earlier flows leave their own tabs on this session, so every count here is
  // relative to what is already on the bar rather than an absolute the next test to
  // leave a tab behind would break.
  const baseline = await tabbar.locator(".af-tab").count();

  // Codex's scenario: this window closes t3 while ANOTHER client closes the LOWER t1
  // first. The old code re-pointed the pane by subtracting its own close's shift from
  // the pre-close ordinal — but t1's removal had already shifted t4 down underneath
  // it, so the result named t5, the neighbour, and the pane the user was reading was
  // torn down to show the wrong tab.
  // One at a time, each awaited: the events hub DROPS a publish for a subscriber that
  // is behind rather than blocking the daemon (clients re-Snapshot to resync), so a
  // burst of CLI mutations can outrun the browser and lose a roster. Real actors don't
  // burst, and this test is about ordering, not backpressure.
  for (const name of ["t1", "t2", "t3", "t4", "t5"]) {
    af("tab-create", SESSION_A, "--kind", "web", "--url", WEBTAB_EXTERNAL_URL, "--name", name);
    await expect(tabbar.locator(".af-tab", { hasText: name })).toHaveCount(1, { timeout: 15_000 });
  }

  // Click the LABEL, not the button. A bar this crowded shrinks each tab until the
  // button's CENTRE — where a bare .click() lands — is its × rather than its label,
  // so clicking the button would close the tab instead of selecting it. The label's
  // click still bubbles to the button's handler, which is the real select path.
  await tabbar.locator(".af-tab", { hasText: "t4" }).locator(".af-tab-label").click();
  await expect(active).toHaveText("t4");

  let releaseClose: (() => void) | undefined;
  const closeHeld = new Promise<void>((resolve) => {
    releaseClose = resolve;
  });
  let closeInFlight = false;
  await page.unroute("**/v1/CloseTab");
  await page.route("**/v1/CloseTab", async (route) => {
    closeInFlight = true;
    await closeHeld;
    await route.continue();
  });

  await tabbar.locator(".af-tab", { hasText: "t3" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect.poll(() => closeInFlight, { timeout: 15_000 }).toBe(true);

  // The other client closes a LOWER tab mid-flight. Waiting for it to leave the bar
  // proves the #1815 event landed and the roster shifted BEFORE the close resolves —
  // which is the whole point: this is the race #1815 itself made reachable.
  af("tab-delete", SESSION_A, "--name", "t1");
  await expect(tabbar.locator(".af-tab", { hasText: "t1" })).toHaveCount(0, { timeout: 15_000 });

  releaseClose?.();
  await expect(tabbar.locator(".af-tab", { hasText: "t3" })).toHaveCount(0, { timeout: 15_000 });
  await expect(active, "the pane must still show the tab the user was on, not its neighbour").toHaveText("t4");

  await page.unroute("**/v1/CloseTab");
  for (const name of ["t2", "t4", "t5"]) {
    af("tab-delete", SESSION_A, "--name", name);
    await expect(tabbar.locator(".af-tab", { hasText: name })).toHaveCount(0, { timeout: 15_000 });
  }
  await expect(tabbar.locator(".af-tab")).toHaveCount(baseline, { timeout: 15_000 });
});

test("#1815 review: a pane focused mid-close keeps its own tab", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, "sessions", ...args], { stdio: "pipe" });
  };

  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  const active = page.locator(".af-tab.af-tab-active .af-tab-label");

  // The guard keyed off layoutGeneration, which counted tab rebinds and splits but
  // NOT a change of which PANE holds focus — and the guarded write (setFocusedTab)
  // targets the focused pane. So a close held in flight could rebind the pane the
  // user had just clicked, using an index computed for the pane that issued it.
  // PROCESS tabs, not web tabs: this test has to move focus BETWEEN panes by clicking
  // them, and a web tab's pane is an iframe that swallows the mousedown the pane's
  // focus handler listens for. A PTY pane is the surface a user actually clicks
  // between, which is the gesture the guard has to survive.
  const baseline = await tabbar.locator(".af-tab").count();
  for (const name of ["k1", "k2"]) {
    af("tab-create", SESSION_A, "--command", "sleep 300", "--name", name);
    await expect(tabbar.locator(".af-tab", { hasText: name })).toHaveCount(1, { timeout: 30_000 });
  }

  await tabbar.locator(".af-tab", { hasText: "k2" }).locator(".af-tab-label").click();
  await expect(active).toHaveText("k2");

  // Split, so there are two panes and "which pane is focused" is a real question. The
  // agent pane is the one streaming the ready marker; the other is k2's.
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2, { timeout: 15_000 });
  await expect(page.locator(".af-term-host")).toContainText(READY_MARKER, { timeout: 15_000 });
  const agentPane = page.locator(".af-term-host .af-pane", { hasText: READY_MARKER });
  const k2Pane = page.locator(".af-term-host .af-pane", { hasNotText: READY_MARKER });
  await expect(agentPane).toHaveCount(1);
  await expect(k2Pane).toHaveCount(1);

  // Focus the k2 pane — this is the pane the close is issued from, and the one whose
  // index the close's `next` is computed against.
  await k2Pane.locator(".af-pane-host").click();
  await expect(active).toHaveText("k2");

  let releaseClose: (() => void) | undefined;
  const closeHeld = new Promise<void>((resolve) => {
    releaseClose = resolve;
  });
  let closeInFlight = false;
  await page.unroute("**/v1/CloseTab");
  await page.route("**/v1/CloseTab", async (route) => {
    closeInFlight = true;
    await closeHeld;
    await route.continue();
  });

  await tabbar.locator(".af-tab", { hasText: "k1" }).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  await expect.poll(() => closeInFlight, { timeout: 15_000 }).toBe(true);

  // Mid-flight the user clicks the OTHER pane. That is a deliberate move of focus, and
  // the close's stale index means nothing for the pane they just chose.
  await agentPane.locator(".af-pane-host").click();
  await expect(active).toHaveText("Agent");

  releaseClose?.();
  await expect(tabbar.locator(".af-tab", { hasText: "k1" })).toHaveCount(0, { timeout: 15_000 });
  await expect(active, "the pane the user focused mid-close must keep its own tab").toHaveText("Agent");

  // Collapse the split and restore A's single-tab baseline for the later flows.
  await page.unroute("**/v1/CloseTab");
  await agentPane.locator(".af-pane-close").click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  af("tab-delete", SESSION_A, "--name", "k2");
  await expect(tabbar.locator(".af-tab")).toHaveCount(baseline, { timeout: 15_000 });
});

test("#1815 review: a retained layout follows its tab when the roster changes while away", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, "sessions", ...args], { stdio: "pipe" });
  };

  const tabbar = page.locator(".af-tabbar");
  const active = page.locator(".af-tab.af-tab-active .af-tab-label");

  // The split view retains a layout per session, but only ever remapped the SHOWN
  // session's panes onto a changed roster; a session the user had navigated away from
  // was merely clamped on return. Its leaves hold ORDINALS, so an out-of-band close
  // while away — which #1815 now delivers live — silently rebound them to whatever
  // slid into the slot. Tabs [Agent,r1,r2,r3] with the pane on r2 (index 2): drop r1
  // and the stale ordinal 2 is r3, an entirely different tab.
  await row(page, SESSION_A).click();
  await expect(tabbar).toBeVisible();
  const baseline = await tabbar.locator(".af-tab").count();
  for (const name of ["r1", "r2", "r3"]) {
    af("tab-create", SESSION_A, "--kind", "web", "--url", WEBTAB_EXTERNAL_URL, "--name", name);
    await expect(tabbar.locator(".af-tab", { hasText: name })).toHaveCount(1, { timeout: 15_000 });
  }
  await tabbar.locator(".af-tab", { hasText: "r2" }).locator(".af-tab-label").click();
  await expect(active).toHaveText("r2");

  // Navigate away, so A's layout is only RETAINED — not the live one being reconciled.
  // B is archived by the time this runs, so reveal the archive to reach it (feat: hide
  // archived by default). B stays the right target for exactly the reason it always
  // was: an agent-tab-only session no other test has moved off its pane.
  await setFilter(page, "archived", true);
  await row(page, SESSION_B).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await resetFilter(page);

  af("tab-delete", SESSION_A, "--name", "r1");

  // Back to A: its pane must still be on r2, which is now index 1.
  await row(page, SESSION_A).click();
  await expect(tabbar.locator(".af-tab", { hasText: "r1" })).toHaveCount(0, { timeout: 15_000 });
  await expect(active, "a retained pane must follow its TAB across an out-of-band close, not its slot").toHaveText(
    "r2",
  );

  for (const name of ["r2", "r3"]) {
    af("tab-delete", SESSION_A, "--name", name);
    await expect(tabbar.locator(".af-tab", { hasText: name })).toHaveCount(0, { timeout: 15_000 });
  }
  await expect(tabbar.locator(".af-tab")).toHaveCount(baseline, { timeout: 15_000 });
});

// The focus-desync regression that #1815 made reachable: an out-of-band roster close
// of the identity bound to the FOCUSED pane rebuilds that pane's AttachTerminal while
// the keyboard is attached to it. reconcile() disposes the DOM-focused terminal and
// constructs a new one, but the disposed terminal's blur is suppressed (terminal.ts
// sets stopped before xterm tears the textarea down), so no onFocusChange(false)
// corrects store.focus — it stays "terminal" while DOM focus falls back to
// document.body, and rail-mode keys (j/k, digits, t, w, Enter, Escape-as-interrupt)
// are silently swallowed by decideKey's `ctx.focus === "terminal"` → kind:"none"
// branch. The three #1815 review tests above cover the UNAFFECTED paths (the focused
// leaf's identity survives); this one stages the affected one — the closed identity
// IS the focused pane's — and asserts the keyboard model stays in sync with the DOM.
test("#1815 focus: an out-of-band close of the focused pane's bound identity keeps the keyboard attached (no desync)", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, "sessions", ...args], { stdio: "pipe" });
  };

  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  const active = page.locator(".af-tab.af-tab-active .af-tab-label");

  // Reset SESSION_A to its single unclosable Agent tab first. The suite is serial and
  // earlier flows leave their own tabs on this session, so the pane clamps onto an
  // UNPREDICTABLE surviving tab when f1 closes — and with it the focus outcome
  // (terminal if the survivor is a PTY tab, rail if it is a web tab). Starting from
  // just Agent makes arithmetic deterministic: create f1 → [Agent, f1]; close f1 and
  // the leaf clamps onto Agent (a terminal), which is the case this test pins.
  await resetToAgentTab(page);
  const baseline = 1;

  // A PROCESS tab so the focused pane can bind a closable terminal identity. (A web
  // tab's pane is an iframe that swallows the mousedown the pane focus handler listens
  // for, so it cannot be the attach target that establishes the terminal-mode precondition.)
  af("tab-create", SESSION_A, "--command", "sleep 300", "--name", "f1");
  await expect(tabbar.locator(".af-tab", { hasText: "f1" })).toHaveCount(1, { timeout: 30_000 });

  // Rebind the FOCUSED pane to f1 by selecting its tab, then attach the keyboard to
  // f1's terminal by clicking into the pane. Clicking the tab blurs the prior terminal
  // (→ rail); the pane click re-focuses f1's textarea (→ terminal), which is exactly
  // the keyboard-attached state the bug bites in.
  await tabbar.locator(".af-tab", { hasText: "f1" }).locator(".af-tab-label").click();
  await expect(active).toHaveText("f1");
  const pane = page.locator(".af-term-host .af-pane");
  await pane.locator(".af-pane-host").click();
  await expect(page.locator(".af-app.af-kb-terminal"), "the keyboard must be attached to f1's terminal").toBeVisible();
  await expect
    .poll(() => page.evaluate(() => document.activeElement?.className ?? ""), {
      message: "f1's xterm textarea must hold DOM focus going into the out-of-band close",
      timeout: 10_000,
    })
    .toContain("xterm-helper-textarea");

  // Another client closes f1 out-of-band. #1815 delivers the roster change LIVE, so
  // reconcile rebuilds the focused pane (f1 → Agent, the only remaining tab) while the
  // keyboard is attached — the exact silent window the bug report describes.
  af("tab-delete", SESSION_A, "--name", "f1");
  await expect(tabbar.locator(".af-tab", { hasText: "f1" })).toHaveCount(0, { timeout: 15_000 });
  await expect(active, "the focused pane follows the roster onto Agent").toHaveText("Agent");

  // THE FIX: the rebuilt terminal re-takes DOM focus, so store.focus="terminal" is
  // TRUE against the new textarea rather than pinned against document.body. Pre-fix
  // this was the desync — af-kb-terminal visible while document.activeElement was BODY
  // — and every rail key was swallowed. The active element must be the focused pane's
  // xterm textarea (the keyboard model matches reality).
  await expect(page.locator(".af-app.af-kb-terminal"), "terminal mode is real, not stale").toBeVisible();
  await expect
    .poll(
      () =>
        page.evaluate(() => {
          const el = document.activeElement;
          // The focused pane's textarea, not body: the rebuilt terminal holds the keyboard.
          return el && el.classList.contains("xterm-helper-textarea")
            ? "xterm"
            : el?.tagName ?? "";
        }),
      {
        message:
          "the rebuilt terminal's textarea must hold DOM focus — pre-fix this was BODY (store.focus=\"terminal\" with no focused terminal)",
        timeout: 15_000,
      },
    )
    .toBe("xterm");

  // The bar is back to its baseline (f1 was the only tab this test created).
  await expect(tabbar.locator(".af-tab")).toHaveCount(baseline, { timeout: 15_000 });
});

// The symmetric web-pane outcome: when the focused pane rebuilds onto a WEB tab (no
// terminal to hand the keyboard to), the fix reports the focus loss itself so
// store.focus lands on "rail" — the right mode when the focused pane ceases to be a
// terminal — rather than staying pinned on a dead "terminal" that swallows rail keys.
test("#1815 focus: an out-of-band close that turns the focused pane into a web tab corrects to rail mode", REAL_FIXTURE, async () => {
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, "sessions", ...args], { stdio: "pipe" });
  };

  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const tabbar = page.locator(".af-tabbar");
  const active = page.locator(".af-tab.af-tab-active .af-tab-label");

  // Reset SESSION_A to just Agent so the ordinal arithmetic is deterministic (serial
  // suite; earlier flows leave their own tabs). [Agent, w1, p1]: focus lands on p1
  // (a process terminal the keyboard can attach to). Closing p1 out-of-band leaves
  // [Agent, w1]; the focused leaf's ordinal 2 clamps to 1, which is w1 — a WEB tab —
  // so reconcile rebuilds the focused pane from a terminal into an iframe.
  await resetToAgentTab(page);
  const baseline = 1;
  af("tab-create", SESSION_A, "--kind", "web", "--url", WEBTAB_EXTERNAL_URL, "--name", "w1");
  await expect(tabbar.locator(".af-tab", { hasText: "w1" })).toHaveCount(1, { timeout: 15_000 });
  af("tab-create", SESSION_A, "--command", "sleep 300", "--name", "p1");
  await expect(tabbar.locator(".af-tab", { hasText: "p1" })).toHaveCount(1, { timeout: 30_000 });

  await tabbar.locator(".af-tab", { hasText: "p1" }).locator(".af-tab-label").click();
  await expect(active).toHaveText("p1");
  const pane = page.locator(".af-term-host .af-pane");
  await pane.locator(".af-pane-host").click();
  await expect(page.locator(".af-app.af-kb-terminal"), "the keyboard must be attached to p1's terminal").toBeVisible();
  await expect
    .poll(() => page.evaluate(() => document.activeElement?.className ?? ""), {
      message: "p1's xterm textarea must hold DOM focus going into the out-of-band close",
      timeout: 10_000,
    })
    .toContain("xterm-helper-textarea");

  // Close p1 out-of-band; the focused pane's ordinal clamps onto w1 (a web tab).
  af("tab-delete", SESSION_A, "--name", "p1");
  await expect(tabbar.locator(".af-tab", { hasText: "p1" })).toHaveCount(0, { timeout: 15_000 });
  await expect(active, "the focused pane follows the roster onto w1").toHaveText("w1");

  // THE FIX: the focused pane is now a web pane (no terminal), so the fix reports the
  // focus loss and store.focus lands on "rail". DOM focus fell back to document.body
  // (the disposed terminal's blur was suppressed), and rail mode is the correct match —
  // rail keys now work, instead of being swallowed by a stale "terminal" claim.
  await expect(page.locator(".af-app.af-kb-rail"), "a focused web pane must land in rail mode, not a stale terminal").toBeVisible();
  await expect
    .poll(() => page.evaluate(() => document.activeElement?.tagName ?? ""), {
      message: "DOM focus fell back to body, and rail mode is the honest match for it",
      timeout: 15_000,
    })
    .toBe("BODY");

  // Restore the bar to its baseline.
  af("tab-delete", SESSION_A, "--name", "w1");
  await expect(tabbar.locator(".af-tab", { hasText: "w1" })).toHaveCount(0, { timeout: 15_000 });
  await expect(tabbar.locator(".af-tab")).toHaveCount(baseline, { timeout: 15_000 });
});

// --- PWA: favicon, theme-color, manifest, service worker, install (feat) --------
//
// These run in their OWN context rather than on the shared serial `page`, because a
// service worker and a localStorage dismissal are per-origin state that would leak
// into every test after them. A fresh context each time also means each test starts
// from "never registered, never dismissed", which is the state a real first visit has.
//
// Worth stating plainly: the SPA registers the worker on EVERY load, so every other
// test in this file already runs with it active. The suite staying green is itself
// the broadest evidence the worker doesn't disturb the app — these tests are the
// specific, deliberate proofs on top of that.

/**
 * Opens the app in a fresh page and returns once a service worker is not merely
 * registered but actually CONTROLLING it — the state in which it could do damage, and
 * therefore the only state worth asserting a bypass against.
 *
 * The reload is not defensive padding, it is the point. On a FIRST visit the shell
 * (page, bundle, CSS) is fetched before the worker exists, so those requests never
 * pass through it and nothing is cached; the worker only takes over via clients.claim
 * once everything is already on screen. It is the SECOND load whose requests actually
 * reach the fetch handler. So this reloads to reach the steady state a returning user
 * is in, which is the state worth testing — a first-load-only check would assert the
 * worker does nothing, which is true and useless.
 */
async function openControlledByWorker(page: Page): Promise<void> {
  await page.goto("/");
  await expect(page.locator(".af-app")).toBeVisible();
  await page.evaluate(async () => {
    await navigator.serviceWorker.ready;
    if (navigator.serviceWorker.controller) {
      return;
    }
    // clients.claim() takes control of an already-open page asynchronously, so the
    // controller may land just after `ready`.
    await new Promise<void>((resolve) => {
      navigator.serviceWorker.addEventListener("controllerchange", () => resolve(), { once: true });
    });
  });
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
}

/** Every URL currently held in every Cache Storage bucket, with the bucket names. */
async function cacheContents(page: Page): Promise<{ names: string[]; urls: string[] }> {
  return page.evaluate(async () => {
    const names = await caches.keys();
    const urls: string[] = [];
    for (const name of names) {
      const cache = await caches.open(name);
      for (const request of await cache.keys()) {
        urls.push(request.url);
      }
    }
    return { names, urls };
  });
}

test("the shell links an SVG favicon, PNG fallbacks, an apple-touch icon, and the manifest", async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.goto("/");

  await expect(p.locator('link[rel="icon"][type="image/svg+xml"]')).toHaveAttribute("href", "/icons/icon.svg");
  await expect(p.locator('link[rel="icon"][sizes="32x32"]')).toHaveAttribute("href", "/icons/favicon-32.png");
  await expect(p.locator('link[rel="icon"][sizes="16x16"]')).toHaveAttribute("href", "/icons/favicon-16.png");
  await expect(p.locator('link[rel="apple-touch-icon"]')).toHaveAttribute("href", "/icons/apple-touch-icon-180.png");
  await expect(p.locator('link[rel="manifest"]')).toHaveAttribute("href", "/manifest.webmanifest");

  // Linking them is half the claim; the daemon actually serving them is the other
  // half, and a link to a 404 looks identical in the DOM.
  const results = await p.evaluate(async () => {
    const hrefs = [...document.querySelectorAll('link[rel="icon"], link[rel="apple-touch-icon"]')].map(
      (l) => (l as HTMLLinkElement).getAttribute("href") ?? "",
    );
    return Promise.all(
      hrefs.map(async (href) => {
        const res = await fetch(href);
        return { href, status: res.status, type: res.headers.get("content-type") ?? "" };
      }),
    );
  });
  expect(results.length).toBeGreaterThanOrEqual(4);
  for (const r of results) {
    expect(r.status, `${r.href} must be served`).toBe(200);
    expect(r.type, `${r.href} must carry an image type`).toMatch(/^image\/(png|svg\+xml)/);
  }
  await ctx.close();
});

test("post-boot theme-color rewrite follows system and explicit choices (#1826, #3978)", async ({
  browser,
}) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator(".af-app")).toBeVisible();

  // Served literals are checked without a browser by TestDesignWebChromeServedBytes.
  // This test deliberately exercises theme.ts after boot.
  const metas = p.locator('meta[name="theme-color"]');
  await expect(metas).toHaveCount(2);
  await expect(p.locator('meta[name="theme-color"][media*="light"]')).toHaveAttribute("content", surfaceTokens.light);
  await expect(p.locator('meta[name="theme-color"][media*="dark"]')).toHaveAttribute("content", surfaceTokens.dark);

  // The audit item is "the chrome matches the app theme", and per-scheme metas alone
  // don't deliver that: they follow the OS, so an explicit Dark on a light OS would
  // leave a white chrome over a dark app. Picking Dark must collapse BOTH metas.
  await p.locator('.af-viewtab[data-view="config"]').click();
  await p.locator(".af-theme-select").selectOption("dark");
  await expect(p.locator("html")).toHaveAttribute("data-theme", "dark");
  await expect(p.locator('meta[name="theme-color"][media*="light"]')).toHaveAttribute("content", surfaceTokens.dark);
  await expect(p.locator('meta[name="theme-color"][media*="dark"]')).toHaveAttribute("content", surfaceTokens.dark);

  await p.locator(".af-theme-select").selectOption("light");
  await expect(p.locator('meta[name="theme-color"][media*="dark"]')).toHaveAttribute("content", surfaceTokens.light);

  // Back to Auto and the metas go per-scheme again, handing the decision back to the
  // media queries.
  await p.locator(".af-theme-select").selectOption("system");
  await expect(p.locator('meta[name="theme-color"][media*="light"]')).toHaveAttribute("content", surfaceTokens.light);
  await expect(p.locator('meta[name="theme-color"][media*="dark"]')).toHaveAttribute("content", surfaceTokens.dark);
  await ctx.close();
});

test("the manifest is fetched by the browser, typed application/manifest+json, and install-complete", async ({
  browser,
}) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.goto("/");

  const manifest = await p.evaluate(async () => {
    const res = await fetch("/manifest.webmanifest");
    return { status: res.status, type: res.headers.get("content-type"), body: await res.json() };
  });
  expect(manifest.status).toBe(200);
  // Go has no .webmanifest in its MIME table and we serve nosniff, so without the
  // daemon's explicit override this arrives as text/plain.
  expect(manifest.type).toBe("application/manifest+json");
  expect(manifest.body).toMatchObject({
    name: "Agent Factory",
    short_name: "af",
    start_url: "/",
    scope: "/",
    display: "standalone",
  });
  expect(manifest.body.description).toBeTruthy();
  expect(manifest.body.theme_color).toBe(surfaceTokens.light);
  expect(manifest.body.background_color).toBe(surfaceTokens.light);

  // Every icon the manifest promises must actually be served — Chrome silently drops
  // an install offer over a manifest whose icons 404.
  const icons = await p.evaluate(async () => {
    const res = await fetch("/manifest.webmanifest");
    const m = (await res.json()) as { icons: { src: string; purpose: string }[] };
    return Promise.all(
      m.icons.map(async (i) => ({ src: i.src, purpose: i.purpose, status: (await fetch(i.src)).status })),
    );
  });
  for (const icon of icons) {
    expect(icon.status, `${icon.src} must be served`).toBe(200);
  }
  expect(icons.some((i) => i.purpose === "maskable")).toBe(true);
  await ctx.close();
});

test("the service worker registers, controls the page, and caches the static shell", async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await openControlledByWorker(p);

  // Controlling the page is the precondition for every claim below: an installed
  // worker that never took control could not intercept anything, so proving the
  // bypass against an idle worker would prove nothing.
  expect(await p.evaluate(() => navigator.serviceWorker.controller !== null)).toBe(true);

  // Polled because the cache write rides event.waitUntil — it completes within the
  // fetch event's lifetime but not necessarily before the response reaches the page,
  // so the entry lands shortly after the asset finishes loading.
  await expect
    .poll(async () => (await cacheContents(p)).names.filter((n) => /^af-shell-[0-9a-f]{12}$/.test(n)).length)
    .toBeGreaterThan(0);
  // Two things must be cached, and they warm by different paths: the bundle as a
  // sub-resource (networkFirst), and the shell under /index.html as a NAVIGATION
  // (handleNavigation, warmed by the openControlledByWorker reload). The latter is
  // what a deep-route offline fallback resolves to, so assert it explicitly here.
  await expect.poll(async () => (await cacheContents(p)).urls.some((u) => u.endsWith("/af-web.js"))).toBe(true);
  await expect.poll(async () => (await cacheContents(p)).urls.some((u) => u.endsWith("/index.html"))).toBe(true);
  await ctx.close();
});

test("offline, a client-routed deep link serves the cached app shell, not a browser error", async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await openControlledByWorker(p);
  // The offline fallback resolves to the cached /index.html, so it must be warm before
  // we cut the network — otherwise this would fail for want of a cache rather than for
  // the behaviour under test.
  await expect.poll(async () => (await cacheContents(p)).urls.some((u) => u.endsWith("/index.html"))).toBe(true);

  await ctx.setOffline(true);

  // /tasks is a route the app never fetched or cached by name — serveSPA answers it
  // with the shell for client-side routing. Offline, the worker must do the same, or a
  // refresh/bookmark of a deep route shows the browser's network-error page instead of
  // the app booting and rendering its own daemon-unreachable state. Before the
  // navigation fallback existed, this passed straight through and failed offline.
  const resp = await p.goto("/tasks");
  expect(resp?.status(), "the deep-link navigation must be answered, not a network failure").toBe(200);
  expect(resp?.fromServiceWorker(), "offline, only the worker could have answered — proving the shell fallback").toBe(
    true,
  );
  // It is the app shell that came back (its module bundle tag), not some other cached
  // response. The bundle then boots from cache and takes over the route client-side.
  expect(await p.evaluate(() => !!document.querySelector('script[src="/af-web.js"]'))).toBe(true);

  await ctx.setOffline(false);
  await ctx.close();
});

test("the service worker NEVER caches /v1 — not the API, not the stream (the bypass allowlist)", async ({
  browser,
}) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await openControlledByWorker(p);

  // By now the app has made real /v1 traffic on this page: the auth-info probe and
  // the Snapshot fetch both ran to render the rail, and the events WS is open. That
  // matters — a worker that cached indiscriminately would have caught them, so the
  // absence below is a real result rather than an absence of opportunity.
  await expect(p.locator(".af-app")).toHaveAttribute("data-live", "open");
  await p.evaluate(() => fetch("/v1/auth-info"));

  const { urls } = await cacheContents(p);
  const v1 = urls.filter((u) => new URL(u).pathname.startsWith("/v1/"));
  expect(v1, "the worker must never cache anything under /v1").toEqual([]);
  await ctx.close();
});

test("the service worker does not SERVE /v1: offline, the shell survives from cache but /v1 fails", async ({
  browser,
}) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await openControlledByWorker(p);
  // Warm the shell cache and make the /v1 requests the app makes on any load. The
  // offline assertions below are only meaningful once the shell is actually cached —
  // otherwise "the shell survives offline" could fail for want of a cache rather than
  // for the reason under test.
  await expect(p.locator(".af-app")).toHaveAttribute("data-live", "open");
  await expect.poll(async () => (await cacheContents(p)).urls.some((u) => u.endsWith("/af-web.js"))).toBe(true);

  // Offline is the sharpest discriminator available, and the reason this test exists
  // rather than relying on the cache enumeration alone: with the network gone, a path
  // the worker serves still resolves and a path it merely passes through cannot. So
  // this separates "we didn't happen to cache /v1" from "the worker will never answer
  // for /v1", which is the actual guarantee the PTY stream depends on.
  await ctx.setOffline(true);

  const shellOffline = await p.evaluate(async () => (await caches.match("/af-web.js")) !== undefined);
  expect(shellOffline, "the shell must still be answerable offline — proving the worker does serve it").toBe(true);

  const apiOffline = await p.evaluate(async () => {
    try {
      const res = await fetch("/v1/auth-info");
      return { served: true, status: res.status };
    } catch {
      return { served: false, status: 0 };
    }
  });
  expect(
    apiOffline.served,
    "/v1 resolved with the network offline — the worker is answering for the API, which would put the PTY stream and the whole data plane behind a cache",
  ).toBe(false);

  await ctx.setOffline(false);
  await ctx.close();
});

test("a live PTY stream and the events WS survive the service worker controlling the page", REAL_FIXTURE, async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await pinRealFixtureProject(p);
  await openControlledByWorker(p);
  await assertRealRailFixture(p);

  // The functional half of the bypass, and the one that matters to a user: with the
  // worker in control, attach and watch real PTY frames arrive. A worker that
  // intercepted or delayed the stream would show up here as an empty pane.
  await expect(p.locator(".af-app")).toHaveAttribute("data-live", "open");
  await row(p, SESSION_A).click();
  await expect(p.locator(".af-term-host .xterm")).toBeVisible();
  await expect(p.locator(".af-term-host")).toContainText(READY_MARKER);
  await expect(p.locator(".af-main")).toHaveAttribute("data-term-status", "open");
  await ctx.close();
});

/** Fires a synthetic beforeinstallprompt and reports whether our handler took it.
 *
 *  Headless Chromium will not fire the real event, so the flow is driven with a
 *  stand-in carrying the only surface install.ts touches: preventDefault, prompt(),
 *  and userChoice. That still exercises the real listener, the real visibility rule,
 *  and the real DOM — only the browser's own decision to offer is stubbed. */
async function fireInstallOffer(page: Page): Promise<void> {
  await page.evaluate(() => {
    const event = new Event("beforeinstallprompt", { cancelable: true }) as Event & {
      prompt: () => Promise<void>;
      userChoice: Promise<{ outcome: string; platform: string }>;
    };
    const w = window as unknown as { __afPromptCalls: number };
    w.__afPromptCalls = 0;
    event.prompt = () => {
      w.__afPromptCalls++;
      return Promise.resolve();
    };
    event.userChoice = Promise.resolve({ outcome: "accepted", platform: "web" });
    window.dispatchEvent(event);
  });
}

test("the install affordance stays hidden until the browser offers an install", async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator(".af-app")).toBeVisible();

  // Nothing has offered an install, so there is nothing to offer the user. This is a
  // real assertion, not a stubbed one: headless Chromium genuinely does not fire
  // beforeinstallprompt here, which is the same reason the button correctly never
  // appears over plain-HTTP Tailscale — no event, no button (see install.ts).
  await expect(p.locator(".af-install")).toBeHidden();

  await fireInstallOffer(p);
  await expect(p.locator(".af-install")).toBeVisible();
  await expect(p.locator(".af-install__go")).toHaveText("Install app");
  await ctx.close();
});

test("the install button prompts once and then retires the spent offer", async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator(".af-app")).toBeVisible();
  await fireInstallOffer(p);

  await p.locator(".af-install__go").click();
  // The stashed event's prompt() ran — the browser's install dialog was asked for.
  await expect
    .poll(() => p.evaluate(() => (window as unknown as { __afPromptCalls: number }).__afPromptCalls))
    .toBe(1);
  // A beforeinstallprompt event is single-use: prompt() throws if called twice. The
  // affordance retires with the offer it was showing, so there is no second click to
  // make.
  await expect(p.locator(".af-install")).toBeHidden();
  await ctx.close();
});

test("dismissing the install affordance sticks across reloads — it must never nag", async ({ browser }) => {
  const ctx = await browser.newContext();
  const p = await ctx.newPage();
  await p.goto("/");
  await expect(p.locator(".af-app")).toBeVisible();
  await fireInstallOffer(p);
  await expect(p.locator(".af-install")).toBeVisible();

  await p.locator(".af-install__dismiss").click();
  await expect(p.locator(".af-install")).toBeHidden();

  // The whole point of persisting the dismissal: a reload that gets a FRESH offer
  // must still stay quiet. Without the localStorage flag this is exactly where the
  // button would come back and start nagging.
  await p.reload();
  await expect(p.locator(".af-app")).toBeVisible();
  await fireInstallOffer(p);
  await expect(p.locator(".af-install")).toBeHidden();
  await ctx.close();
});

test("#2219/#3981: phone tab scrolling never moves the header's new-tab buttons", REAL_FIXTURE, async () => {
  await page.setViewportSize({ width: 1280, height: 720 });
  await expect(page.locator(".af-app")).not.toHaveClass(/af-session-first/);
  if ((await page.locator(".af-project-switch-name").textContent()) !== "mock-repo") {
    await page.locator(".af-project-switch").click();
    await projectItem(page, "mock-repo").click();
  }
  await row(page, SESSION_ORDER).click();
  await page.setViewportSize({ width: 375, height: 700 });
  await awaitFrame(page, "the 375px viewport change");
  await expect(page.locator(".af-app")).toHaveClass(/af-session-first/);
  const terminal = page.locator(".af-appbar .af-term-new-shell");
  await expect(terminal).toBeVisible();
  await expect(terminal.locator(".af-term-new-label")).toBeHidden();
  await openSessionActions(page);
  const tabbar = page.locator(".af-tabbar");
  expect(await tabbar.evaluate(el => el.scrollWidth > el.clientWidth)).toBe(true);
  const before = await terminal.boundingBox();
  await tabbar.evaluate(el => { el.scrollLeft = el.scrollWidth; });
  expect(await terminal.boundingBox()).toEqual(before);
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-appbar-more")).toBeFocused();
  await page.setViewportSize({ width: 1280, height: 720 });
  await awaitFrame(page, "the desktop viewport change");
  await expect(page.locator(".af-app")).not.toHaveClass(/af-session-first/);
});

test("#2224/#3981: desktop keeps title + tabs; phone consolidates session controls", REAL_FIXTURE, async ({ browser }, testInfo) => {
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!mockRepo, "AF_MOCK_REPO is set only by web-selftest-entry.sh");

  // Eight long tabs overflow even the desktop allocation.
  const longTabs = Array.from({ length: 8 }, (_, i) => ({
    id: `title-row-tab-${i}`,
    name: i === 0 ? "agent" : `distinguishing-long-tab-${i}`,
    kind: i === 0 ? 0 : 2,
    command: i === 0 ? undefined : `sleep ${300 + i}`,
  }));
  const oneTab = [longTabs[0]];

  for (const width of [1280, 375]) {
    for (const theme of ["light", "dark"] as const) {
      for (const roster of ["one", "overflow"] as const) {
        await test.step(`${width}px · ${theme} · ${roster}`, async () => {
          const ctx = await browser.newContext({ viewport: { width, height: 720 } });
          try {
            await ctx.addInitScript(
              ({ root, savedTheme }) => {
                localStorage.setItem("af-project", root);
                localStorage.setItem("af-theme", savedTheme);
              },
              { root: mockRepo!, savedTheme: theme },
            );
            const p = await ctx.newPage();
            const title = `title-row-${roster}-${width}-${theme}-with-a-useful-distinguishing-suffix`;
            await p.route("**/v1/Snapshot", async (route) => {
              const resp = await route.fetch();
              const body = await resp.json();
              const snap = body?.data as { instances?: Array<Record<string, unknown> & { title: string }> };
              const list = snap?.instances ?? [];
              const proto = { ...(list.find((s) => s.title === SESSION_A) ?? {}) };
              list.push({
                ...proto,
                id: `synth-${title}`,
                title,
                branch: `synth-${roster}-${width}-${theme}`,
                liveness: roster === "overflow" ? 6 : 2,
                in_flight_op: 0,
                lifecycle_action: "archive",
                limit_reset_at: roster === "overflow" ? "2099-01-01T00:00:00Z" : undefined,
                tabs: roster === "overflow" ? longTabs : oneTab,
                worktree: { ...(proto.worktree as Record<string, unknown>), repo_path: mockRepo },
              });
              if (snap) {
                snap.instances = list;
              }
              await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
            });
            // The synthetic row cannot be reordered by the real daemon. The browser
            // assertion only needs the delegated dragover path and its marker, but a
            // successful-shaped response keeps that gesture free of unrelated toasts.
            await p.route("**/v1/ReorderTab", async (route) => {
              await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: {} }) });
            });
            await p.goto("/");
            await expect(p.locator(".af-app")).toBeVisible();
            if (width <= 768) {
              await p.locator(".af-nav-toggle").click();
              await expect(p.locator(".af-app")).toHaveClass(/af-nav-open/);
            }
            await row(p, title).click();
            await expect(p.locator(".af-main.af-main-term")).toBeVisible();

            if (width <= 768) {
              const titleNode = p.locator(".af-appbar > .af-term-title");
              await expect(titleNode).toHaveText(title);
              await expect(titleNode).toHaveAttribute("title", title);
              await expect(titleNode).toHaveAttribute("aria-label", title);
              expect(await titleNode.evaluate(el => el.scrollWidth > el.clientWidth && getComputedStyle(el).textOverflow === "ellipsis")).toBe(true);
              const more = p.locator(".af-appbar-more");
              await more.focus(); await p.keyboard.press("Enter");
              const panel = p.locator(".af-appbar-tools");
              await expect(panel.locator(".af-project-menu")).toBeVisible();
              await expect(panel.locator(".af-viewnav")).toBeVisible();
              await expect(panel.getByRole("button", { name: "Copy link", exact: true })).toBeVisible();
              await expect(p.locator(".af-appbar .af-term-new-shell"), "Terminal stays one tap away in the phone header").toBeVisible();
              if (roster === "overflow") {
                await expect(panel.getByRole("button", { name: "Retry limit", exact: true })).toBeVisible();
                const bar = panel.locator(".af-tabbar");
                await expect(bar).toBeVisible();
                expect(await bar.evaluate(el => el.scrollWidth > el.clientWidth)).toBe(true);
              } else await expect(panel.locator(".af-tabbar")).toBeHidden();
              await p.keyboard.press("Escape");
              await expect(more).toBeFocused();
              await expect(panel).toBeHidden();
              await p.setViewportSize({ width: 1280, height: 720 });
              await awaitFrame(p, "the desktop viewport change");
              await expect(p.locator(".af-app")).not.toHaveClass(/af-session-first/);
              await expect(p.locator(".af-term-head .af-term-title")).toBeVisible();
              await expect(p.locator(".af-term-head .af-tabbar")).toBeVisible();
              await expect(p.locator(".af-appbar > .af-viewnav")).toBeVisible();
              return;
            }

            const head = p.locator(".af-term-head");
            const titleBox = head.locator(":scope > .af-term-head-main");
            const titleNode = titleBox.locator(".af-term-title");
            const tabbar = head.locator(":scope > .af-tabbar");
            const retry = head.getByRole("button", { name: "Retry limit", exact: true });
            const navToggle = p.locator(".af-nav-toggle");
            await expect(tabbar, "the strip belongs to the pane header").toHaveCount(1);
            await expect(titleNode).toHaveText(title);
            if (width <= 768) {
              await expect(titleBox, "mobile keeps the session title on its own row").toBeVisible();
              await expect(navToggle, "the static hamburger remains the first mobile control").toBeVisible();
              await expect(p.locator(".af-viewnav"), "navigation remains available on a phone").toBeVisible();
              await expect(p.locator(".af-project-switch"), "navigation remains available on a phone").toBeVisible();
              await expect(p.locator(".af-appbar-more"), "navigation remains available on a phone").toBeVisible();
            } else {
              await expect(titleBox, "desktop keeps its identifying pane title").toBeVisible();
              await expect(navToggle).toBeHidden();
            }
            if (roster === "overflow") {
              await expect(retry, "Retry remains reachable at the usage-limit wall").toBeVisible();
            } else {
              await expect(retry, "the common path spends no width on hidden actions").toBeHidden();
            }

            const layout = await p.evaluate(() => {
              const rect = (selector: string) => {
                const box = document.querySelector(selector)!.getBoundingClientRect();
                return {
                  left: box.left,
                  right: box.right,
                  top: box.top,
                  bottom: box.bottom,
                  width: box.width,
                  height: box.height,
                  centerY: box.top + box.height / 2,
                };
              };
              const titleEl = document.querySelector<HTMLElement>(".af-term-title")!;
              const bar = document.querySelector<HTMLElement>(".af-tabbar")!;
              const retrySelector = ".af-term-action[title='Retry after the usage limit']:not([hidden])";
              const retryEl = document.querySelector<HTMLElement>(retrySelector);
              const titleStyle = getComputedStyle(titleEl);
              const barStyle = getComputedStyle(bar);
              return {
                head: rect(".af-term-head"),
                titleBox: rect(".af-term-head-main"),
                title: rect(".af-term-title"),
                bar: rect(".af-tabbar"),
                nav: rect(".af-nav-toggle"),
                retry: retryEl ? rect(retrySelector) : null,
                host: rect(".af-term-host"),
                titleClientWidth: titleEl.clientWidth,
                titleScrollWidth: titleEl.scrollWidth,
                titleOverflow: titleStyle.overflow,
                titleTextOverflow: titleStyle.textOverflow,
                titleWhiteSpace: titleStyle.whiteSpace,
                barClientWidth: bar.clientWidth,
                barScrollWidth: bar.scrollWidth,
                barOverflowX: barStyle.overflowX,
                barPosition: barStyle.position,
                barParent: bar.parentElement?.className ?? "",
                hostPrevious: document.querySelector(".af-term-host")?.previousElementSibling?.className ?? "",
                questionPanels: document.querySelectorAll(".af-questions").length,
              };
            });
            expect(layout.barParent).toContain("af-term-head");
            // This fixture asks no `af ask` question, so no question panel may be
            // mounted: the panel exists only while it shows a card (#8523), and an
            // empty one between head and host is exactly what broke this check.
            expect(layout.questionPanels, "no question, no question panel in the DOM").toBe(0);
            expect(layout.hostPrevious).toContain("af-term-head");
            expect(layout.head.height, "phone separates title and tabs; desktop keeps one row").toBeLessThan(width <= 768 ? 170 : 64);
            expect(layout.bar.top).toBeGreaterThanOrEqual(layout.head.top);
            expect(layout.bar.bottom).toBeLessThanOrEqual(layout.head.bottom);
            expect(layout.host.top).toBeGreaterThanOrEqual(layout.head.bottom - 1);
            if (width <= 768) {
              expect(layout.bar.top, "tabs have their own scrolling row").toBeGreaterThanOrEqual(layout.titleBox.bottom);
              expect(layout.titleClientWidth, "the session title remains readable").toBeGreaterThan(80);
              expect(layout.titleScrollWidth).toBeGreaterThan(layout.titleClientWidth);
              expect(layout.titleTextOverflow).toBe("ellipsis");
              expect(layout.host.top, "navigation and pane controls leave room for output").toBeLessThan(300);
            } else {
              expect(Math.abs(layout.titleBox.centerY - layout.bar.centerY), "desktop title and tabs share a baseline row").toBeLessThanOrEqual(1);
              expect(layout.titleBox.width, "the desktop title keeps a useful allocation").toBeGreaterThanOrEqual(120);
              expect(layout.titleClientWidth, "the readable desktop title never collapses to a token").toBeGreaterThanOrEqual(88);
              expect(layout.titleScrollWidth, "the long desktop title really needs truncation").toBeGreaterThan(layout.titleClientWidth);
              expect({
                overflow: layout.titleOverflow,
                textOverflow: layout.titleTextOverflow,
                whiteSpace: layout.titleWhiteSpace,
              }).toEqual({ overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" });
            }
            expect(layout.barClientWidth, "the scrolling strip keeps an operable viewport").toBeGreaterThanOrEqual(96);
            expect(layout.barOverflowX).toBe("auto");
            expect(layout.barPosition, "#1813 marker keeps the tab bar as its containing block").toBe("relative");
            expect(await horizontalOverflow(p), "the combined row never widens the page").toBeLessThanOrEqual(1);
            if (layout.retry) {
              if (width > 768) expect(Math.abs(layout.retry.centerY - layout.bar.centerY), "desktop Retry stays aligned with the tab strip").toBeLessThanOrEqual(1);
              expect(layout.retry.width, "Retry is fixed-size rather than squeezed").toBeGreaterThan(40);
              expect(layout.retry.right).toBeLessThanOrEqual(layout.head.right);
            }

            const sessionMenu = head.locator(".af-term-menu");
            await expect(sessionMenu).toBeHidden();
            const newTerminal = head.getByRole("button", { name: "New terminal tab", exact: true });
            const newVSCode = head.getByRole("button", { name: "New VS Code tab", exact: true });
            await expect(newTerminal, "Terminal is one click away in the header").toBeVisible();
            await expect(newVSCode, "VS Code is one click away in the header").toBeVisible();
            await expect(newTerminal).toHaveText("Terminal");
            await expect(newVSCode).toHaveText("VS Code");
            const sessionActions = head.getByRole("button", { name: "More session actions", exact: true });
            await sessionActions.focus();
            await p.keyboard.press("Enter");
            await expect(sessionMenu).toBeVisible();
            const copyLink = head.getByRole("button", { name: "Copy link", exact: true });
            await expect(copyLink, "Copy link lives only in the overflow menu").toHaveCount(1);
            await expect(sessionMenu.getByRole("button", { name: "Copy link", exact: true })).toBeVisible();
            await expect(copyLink).toHaveAttribute("title", "Copy link to this session");
            await p.keyboard.press("Escape");
            await expect(sessionMenu).toBeHidden();
            await expect(sessionActions).toBeFocused();

            if (roster === "one") {
              expect(layout.barScrollWidth, "one tab fits without a vestigial second row").toBeLessThanOrEqual(
                layout.barClientWidth + 1,
              );
            } else {
              expect(layout.barScrollWidth, "the long roster genuinely overflows").toBeGreaterThan(layout.barClientWidth);
              await tabbar.evaluate((bar) => { bar.scrollLeft = bar.scrollWidth; });

              // Activating a tab rebuilds every button. The stable strip must retain
              // its viewport across that rebuild instead of snapping back to Agent —
              // otherwise the row moves under the pointer midway through a gesture.
              const farTab = tabByLabel(p, "distinguishing-long-tab-7");
              await farTab.scrollIntoViewIfNeeded();
              const beforeActivationScroll = await tabbar.evaluate((bar) => bar.scrollLeft);
              expect(beforeActivationScroll, "the activation starts from a genuinely scrolled viewport").toBeGreaterThan(0);
              await farTab.click();
              await expect(tabByLabel(p, "distinguishing-long-tab-7")).toHaveClass(/af-tab-active/);
              const afterActivationScroll = await tabbar.evaluate((bar) => bar.scrollLeft);
              expect(
                Math.abs(afterActivationScroll - beforeActivationScroll),
                "activating a tab preserves the strip's horizontal viewport",
              ).toBeLessThanOrEqual(1);

              await tabbar.evaluate((bar) => {
                bar.scrollLeft = 0;
              });
              const drag = await dragTabWithinBar(
                p,
                "distinguishing-long-tab-2",
                "distinguishing-long-tab-1",
                "before",
              );
              expect(drag.dropAllowed, "the nested strip remains a reorder target").toBe(true);
              expect(drag.markerShown, "the nested strip still draws its insertion marker").toBe(true);

              // The first click of a double-click activates an inactive tab and
              // synchronously rebuilds every button. Rename therefore belongs to the
              // stable bar, not to the button that may disappear halfway through the
              // gesture. Escape avoids mutating the synthetic daemon fixture while
              // proving the replacement button still enters edit mode.
              const renameTarget = tabByLabel(p, "distinguishing-long-tab-2");
              await renameTarget.dblclick();
              const edit = tabbar.locator(".af-tab-edit");
              await expect(edit, "an inactive tab remains renameable after activation rebuilds the bar").toBeVisible();
              await p.keyboard.press("Escape");
              await expect(edit).toBeHidden();
              await expect(tabByLabel(p, "distinguishing-long-tab-2")).toHaveCount(1);
            }

            await testInfo.attach(`2224-${width}-${theme}-${roster}`, {
              body: await p.screenshot(),
              contentType: "image/png",
            });
          } finally {
            await stopPolledRoutes(ctx);
            await ctx.close();
          }
        });
      }
    }
  }
});

// --- the icon audit's measurement (#3681) -----------------------------------
//
// The audit reads geometry off a LIVE shell. On the master re-run at 11f91a24 it
// measured 4 of 40 icons as having a box, 28 ms after a screencast frame in which
// every one of them is painted, with the rail's 8 rows reporting innerText
// byte-identical to the passing run one step earlier.
//
// The four survivors are exactly the icons built once at shell construction (the
// appbar project glyph and caret, the rail head funnel and New plus, ui.ts:1040-1076).
// The 36 that measured zero are exactly the ones inside the two containers the shell
// replaces wholesale on every render — the filter menu items (ui.ts:1600) and the rail
// rows (ui.ts:1444).
//
// The trace cannot say which of those two readings is right, and that is the defect
// fixed here. It holds no record of whether a render happened: the DOM snapshots
// around the audit are back-references, but a replaceChildren rebuild that produces
// identical markup is invisible to a snapshot differ, and snapshot SIZE carries no
// signal either — the passing run's own screenshot snapshot is 29081 bytes against the
// failing audit's 29084. What the trace does show is a busier main thread in exactly
// that window: the identical in-page callback took 11.65 ms against 5.71 ms in the
// passing run, and the click before it 48.7 ms against 27.7 ms.
//
// So the measurement records the answer instead of leaving it to be excavated. This
// file already states the rule, three thousand lines down in
// settledMobileDrawerGeometry: "Live session events rebuild the rail with
// replaceChildren(); resolving action locators and later measuring a row in separate
// browser calls can otherwise inspect different row generations." The icon audit is
// the one measurement that never applied it.

/** One `.af-icon` as the audit measured it, with everything needed to say WHY it was
 *  rejected. The old audit collapsed display, visibility and the box into a single
 *  boolean, so a zero count cost a trace excavation and still could not name the
 *  clause that dropped it (#3681). */
interface MeasuredIcon {
  icon: string;
  className: string;
  display: string;
  visibility: string;
  fontSize: string;
  width: number;
  height: number;
  ariaHidden: string | null;
  focusable: string | null;
  stroke: string;
  color: string;
}

/** One reading of every icon, taken inside a single animation frame, plus how many
 *  times the shell rebuilt itself between arming the watch and that frame — and which
 *  of the audit's bounded attempts it came from, so a reading that cost four voided
 *  windows carries that fact itself rather than only in the caller's message (#3690).
 */
interface IconReading {
  attempt: number;
  icons: MeasuredIcon[];
  rebuilds: number;
  quiesced: boolean;
  rows: { className: string; text: string }[];
  unnamedIconControls: string[];
  fontFaces: number;
  fontRequests: string[];
}

/** The containers the shell replaces wholesale on every render — the two the #3681
 *  survivor pattern implicates, and the only ones whose rebuild can swap the nodes a
 *  reading is about. */
const REBUILT_ICON_CONTAINERS = [".af-rail-list", ".af-filter-menu"];

/** Starts counting rebuilds of those containers, so a later reading can say whether
 *  one moved underneath it.
 *
 *  Armed before the audit's PRECONDITIONS, not merely before the measurement. The
 *  reading itself is one page task and nothing can interleave inside it; the window
 *  that needs watching is the one made of several round trips — in the failing trace,
 *  43 ms between the `toHaveCount(4)` gate and the geometry, which is ample for a
 *  session.updated to rebuild both containers. */
async function armIconRebuildWatch(p: Page): Promise<void> {
  await p.evaluate((selectors) => {
    const w = window as unknown as { __afIconWatch?: { observer: MutationObserver; rebuilds: number } };
    w.__afIconWatch?.observer.disconnect();
    const state: { observer: MutationObserver; rebuilds: number } = {
      observer: null as unknown as MutationObserver,
      rebuilds: 0,
    };
    state.observer = new MutationObserver((records) => {
      for (const record of records) {
        if (record.addedNodes.length > 0 || record.removedNodes.length > 0) {
          state.rebuilds += 1;
        }
      }
    });
    for (const selector of selectors) {
      const el = document.querySelector(selector);
      if (el) {
        state.observer.observe(el, { childList: true, subtree: true });
      }
    }
    w.__afIconWatch = state;
  }, REBUILT_ICON_CONTAINERS);
}

/** Reads every icon's geometry in ONE animation frame, after that frame's layout.
 *
 *  Three properties the old audit lacked:
 *
 *   - it waits for the watched containers to go quiet for two consecutive frames, so
 *     the reading is not taken mid-rebuild;
 *   - every icon is measured inside a single page task, so the first and the last
 *     describe the same DOM generation;
 *   - it returns the rebuild count and each rejected icon's display, visibility,
 *     font-size and rect, so a zero box can be attributed rather than guessed at.
 *
 *  A rail that never goes quiet is reported through `quiesced` rather than waited on
 *  forever: silence about it would be the same unfalsifiable reading again. */
async function readIconGeometry(p: Page, attempt: number): Promise<IconReading> {
  return p.evaluate(async (attemptNumber) => {
    const w = window as unknown as { __afIconWatch?: { observer: MutationObserver; rebuilds: number } };
    const watch = w.__afIconWatch;
    const drain = (): void => {
      if (!watch) return;
      for (const record of watch.observer.takeRecords()) {
        if (record.addedNodes.length > 0 || record.removedNodes.length > 0) {
          watch.rebuilds += 1;
        }
      }
    };
    const frame = (): Promise<void> => new Promise((resolve) => requestAnimationFrame(() => resolve()));

    let quiesced = false;
    let quiet = 0;
    for (let i = 0; i < 60 && !quiesced; i += 1) {
      const before = watch?.rebuilds ?? 0;
      await frame();
      drain();
      quiet = (watch?.rebuilds ?? 0) === before ? quiet + 1 : 0;
      quiesced = quiet >= 2;
    }

    // Everything below is one task. No render can interleave between the first icon
    // measured and the last, so the reading describes a single DOM generation.
    drain();
    const measure = (node: Element): MeasuredIcon => {
      const style = getComputedStyle(node);
      const box = node.getBoundingClientRect();
      return {
        icon: node.getAttribute("data-icon") ?? "?",
        className: node.getAttribute("class") ?? "",
        display: style.display,
        visibility: style.visibility,
        fontSize: style.fontSize,
        width: box.width,
        height: box.height,
        ariaHidden: node.getAttribute("aria-hidden"),
        focusable: node.getAttribute("focusable"),
        stroke: style.stroke,
        color: style.color,
      };
    };
    const icons = Array.from(document.querySelectorAll(".af-icon")).map(measure);
    const unnamedIconControls = Array.from(
      document.querySelectorAll<HTMLElement>("button:has(.af-icon), a:has(.af-icon)"),
    )
      .filter((control) => {
        const style = getComputedStyle(control);
        const box = control.getBoundingClientRect();
        return (
          style.display !== "none" &&
          style.visibility !== "hidden" &&
          box.width > 0 &&
          box.height > 0 &&
          (control.innerText ?? "").trim() === ""
        );
      })
      .filter((control) => (control.getAttribute("aria-label") ?? "").trim() === "")
      .map((control) => control.className);
    const fontFaces = Array.from(document.styleSheets).flatMap((sheet) => {
      try {
        return Array.from(sheet.cssRules).filter((rule) => rule instanceof CSSFontFaceRule);
      } catch {
        return [];
      }
    }).length;
    return {
      attempt: attemptNumber,
      icons,
      rebuilds: watch?.rebuilds ?? -1,
      quiesced,
      rows: Array.from(document.querySelectorAll<HTMLElement>(".af-rail-list .af-row")).map((row) => ({
        className: row.className,
        text: (row.innerText ?? "").trim(),
      })),
      unnamedIconControls,
      fontFaces,
      fontRequests: performance
        .getEntriesByType("resource")
        .map((entry) => entry.name)
        .filter((name) => /\.(?:woff2?|ttf|otf)(?:[?#]|$)/i.test(name)),
    };
  }, attempt);
}

/** How many windows the audit will buy before it stops asking. Five, because the shell
 *  it measures rebuilds on ordinary roster churn: one voided window is routine, two in
 *  a row is a slow runner (#3690), and five consecutive dirty windows is not timing —
 *  it is a shell that never goes quiet, which is a finding of its own and is reported
 *  as one, with the count. */
const ICON_AUDIT_ATTEMPTS = 5;

/** The reading the assertions consume: windows are bought until one of them is clean,
 *  bounded at ICON_AUDIT_ATTEMPTS.
 *
 *  #3683 bought exactly one retry, reasoning that a second dirty window is itself
 *  worth reporting. It is — but reporting is not the same as failing, and failing on
 *  it made the audit's own recovery path the flake (#3690): the test that injects ONE
 *  rebuild went red on a runner where ordinary churn happened to land in the
 *  replacement window too, which is a property of the runner rather than of the code
 *  under test. So the count is DATA now — every attempt is kept and the winning
 *  reading carries its own `attempt` — and the failure is reserved for the shell that
 *  yields no quiet window at all inside the bound.
 *
 *  Reporting is still the CALLER's job, and still not optional. The returned reading
 *  can be dirty (all ICON_AUDIT_ATTEMPTS windows straddled a rebuild) or unquiesced,
 *  and its geometry is then void — so a caller that consumes it without checking
 *  `rebuilds` and `quiesced` silently accepts exactly the sustained race this exists
 *  to surface (#3683 Codex). */
async function settledIconAudit(p: Page): Promise<{ reading: IconReading; attempts: IconReading[] }> {
  const attempts: IconReading[] = [];
  for (let attempt = 1; attempt <= ICON_AUDIT_ATTEMPTS; attempt += 1) {
    // Attempt 1 measures the window the CALLER armed, which spans the audit's
    // preconditions — the 43 ms of round trips #3681's rebuild landed in. Every retry
    // arms a window of its own.
    if (attempt > 1) {
      await armIconRebuildWatch(p);
    }
    const reading = await readIconGeometry(p, attempt);
    attempts.push(reading);
    if (reading.rebuilds === 0) {
      break;
    }
  }
  return { reading: attempts[attempts.length - 1], attempts };
}

/** Whether an icon presented a real box to the user. */
function iconIsVisible(icon: MeasuredIcon): boolean {
  return icon.display !== "none" && icon.visibility !== "hidden" && icon.width > 0 && icon.height > 0;
}

/** Why one icon was rejected, in the terms the audit filters on — the three clauses the
 *  old boolean collapsed into one. */
function iconRejection(icon: MeasuredIcon): string {
  if (icon.display === "none") return "display:none";
  if (icon.visibility === "hidden") return "visibility:hidden";
  return `zero box ${icon.width}x${icon.height} (font-size ${icon.fontSize}, display ${icon.display})`;
}

/** The rejected icons, named and grouped, so 36 identical rejections read as four
 *  lines rather than a wall. */
function describeRejectedIcons(icons: MeasuredIcon[]): string {
  const groups = new Map<string, number>();
  for (const icon of icons.filter((candidate) => !iconIsVisible(candidate))) {
    const key = `${icon.icon}:${icon.className} — ${iconRejection(icon)}`;
    groups.set(key, (groups.get(key) ?? 0) + 1);
  }
  return groups.size === 0 ? "none" : Array.from(groups, ([key, n]) => `${key} x${n}`).join("; ");
}

/** The one-line diagnosis a failing audit leaves behind: whether the shell moved under
 *  the reading, how many windows it cost, what each attempt saw, and — named — the
 *  icons that had no box. */
function iconAuditMessage(reading: IconReading, attempts: IconReading[]): string {
  const verdict =
    reading.rebuilds === 0
      ? `no rebuild in the window this reading was taken over (attempt ${reading.attempt} of ` +
        `${ICON_AUDIT_ATTEMPTS}), so a zero box is a real collapse and these icons are the defect`
      : `the shell rebuilt inside all ${attempts.length} windows the audit bought — the last one ` +
        `${reading.rebuilds}x — so a shell that never yields a quiet window is the finding here, ` +
        `not the icons; this reading is void, not evidence`;
  const seen = attempts
    .map(
      (attempt) =>
        `#${attempt.attempt} ${attempt.icons.filter(iconIsVisible).length}/${attempt.icons.length}` +
        `@${attempt.rebuilds}rebuilds${attempt.quiesced ? "" : ",never quiesced"}`,
    )
    .join(" then ");
  return (
    `the live shell must exercise several real icon placements — ${verdict}` +
    `; attempts=${seen}; zero-box=${describeRejectedIcons(reading.icons)}` +
    `; rows=${JSON.stringify(reading.rows)}`
  );
}

test("icons: the Lucide subset is inline, accessible, and currentColor-themed at desktop and 375px", REAL_FIXTURE, async ({
  browser,
}, testInfo) => {
  const accentByTheme = new Map<string, string>();
  for (const width of [1280, 375]) {
    for (const theme of ["light", "dark"] as const) {
      await test.step(`${width}px · ${theme}`, async () => {
        const ctx = await browser.newContext({ viewport: { width, height: 720 } });
        try {
          await ctx.addInitScript((savedTheme) => localStorage.setItem("af-theme", savedTheme), theme);
          const p = await ctx.newPage();
          await openTokenless(p);
          if (width === 375) {
            await p.getByRole("button", { name: "Toggle sessions" }).click();
            await expect(p.locator(".af-rail")).toBeVisible();
          }

          // Exercise a deterministic set of live placements. Session status icons
          // legitimately come and go as the seeded agent moves between Needs you and
          // Working, so they cannot be the reason this coverage happens to exceed its
          // floor. The default filter always exposes five checked semantic groups.
          await p.getByRole("button", { name: "Filter sessions" }).click();
          await expect(p.locator(".af-filter-menu")).toBeVisible();
          // Armed here, before the gate below rather than just before the geometry: the
          // window that went wrong in the #3681 trace is the 43 ms of round trips
          // BETWEEN this gate and the measurement, not the measurement itself.
          await armIconRebuildWatch(p);
          await expect(p.locator(".af-filter-check .af-icon")).toHaveCount(5);

          const projectIcon = p.locator(".af-project-glyph");
          const filterIcon = p.locator(".af-rail-filter-glyph");
          await expect(projectIcon).toBeVisible();
          await expect(filterIcon).toBeVisible();
          const projectPaint = await projectIcon.evaluate((node) => {
            const style = getComputedStyle(node);
            const box = node.getBoundingClientRect();
            return { color: style.color, stroke: style.stroke, width: box.width, height: box.height };
          });
          expect(projectPaint.stroke, "stroke=currentColor must resolve to the icon's theme color").toBe(
            projectPaint.color,
          );
          expect(projectPaint.width).toBeGreaterThanOrEqual(12);
          expect(projectPaint.width).toBeLessThanOrEqual(16);
          expect(projectPaint.height).toBe(projectPaint.width);
          accentByTheme.set(theme, projectPaint.color);

          const { reading, attempts } = await settledIconAudit(p);
          // A SUSTAINED race is the one condition this instrumentation exists to name,
          // and it has to be asserted rather than merely described: a dirty reading
          // that happens to look healthy would otherwise pass silently, and the "void,
          // not evidence" verdict in the message would never be read by anyone (#3683
          // Codex). Since #3690 "sustained" means all ICON_AUDIT_ATTEMPTS windows came
          // back dirty, not two — a second dirty window is ordinary churn on a slow
          // runner, and the audit buys another rather than failing on its own recovery
          // path. Checked before the geometry so a void reading fails as a void
          // reading, never as an icon defect.
          expect(reading.rebuilds, iconAuditMessage(reading, attempts)).toBe(0);
          expect(reading.quiesced, iconAuditMessage(reading, attempts)).toBe(true);
          const visible = reading.icons.filter(iconIsVisible);
          // The assertion stays. With the rebuild count beside it, a zero box over a
          // quiet window is a product defect — the shell would be painting icons the
          // user cannot see, and this audit is the only thing in the suite that would
          // ever notice — while a reading straddling a rebuild says so in its own
          // message instead of being read as one.
          expect(visible.length, iconAuditMessage(reading, attempts)).toBeGreaterThan(5);
          expect(
            visible.every((icon) => icon.ariaHidden === "true" && icon.focusable === "false"),
            "decorative SVGs stay out of the accessibility tree",
          ).toBe(true);
          expect(
            visible.every((icon) => icon.stroke === icon.color),
            "every visible icon inherits the active theme color",
          ).toBe(true);
          expect(reading.unnamedIconControls, "icon-only controls need an explicit accessible name").toEqual([]);
          expect(reading.fontFaces, "the SVG subset must not smuggle in an icon font").toBe(0);
          expect(reading.fontRequests, "the icon surface must make no font/network request").toEqual([]);
          expect(await horizontalOverflow(p), "icons must not widen the desktop or phone layout").toBeLessThanOrEqual(1);

          await testInfo.attach(`icons-${width}-${theme}`, {
            body: await p.screenshot(),
            contentType: "image/png",
          });
        } finally {
          await ctx.close();
        }
      });
    }
  }
  expect(accentByTheme.get("light"), "light and dark tokens must paint distinct icon colors").not.toBe(
    accentByTheme.get("dark"),
  );
});

// Both of these FORCE the condition rather than wait for it. The reading that took
// master red is 1 in 100+ runs, and `retries: 0` means waiting for it is not a test —
// it is a lottery whose losing ticket is a red nobody can diagnose (#3681).

test("#3681 a rebuild scheduled mid-audit voids the reading and buys another, rather than reading as collapsed icons", REAL_FIXTURE, async ({
  browser,
}) => {
  // The rebuild the survivor pattern implicates, scheduled inside the audit's own
  // window. It replaces the rail's children with the SAME nodes, so the markup is
  // byte-identical afterwards — which is exactly why the trace could not settle the
  // question from its DOM snapshots, and why the watch has to live in the page.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await p.getByRole("button", { name: "Filter sessions" }).click();
    await expect(p.locator(".af-filter-menu")).toBeVisible();

    await armIconRebuildWatch(p);
    await p.evaluate(() => {
      const list = document.querySelector(".af-rail-list");
      if (list) {
        setTimeout(() => list.replaceChildren(...Array.from(list.childNodes)), 0);
      }
    });

    const { reading, attempts } = await settledIconAudit(p);
    // What this pins is the VOID-AND-RETRY, not how many windows it took. Asserting
    // "exactly two, and the second was quiet" made ordinary churn landing in the
    // REPLACEMENT window a red — the audit's own recovery path failing as if it were
    // the behaviour under test, which is #3690.
    expect(attempts.length, "a rebuild inside the window must void the reading and buy another").toBeGreaterThanOrEqual(
      2,
    );
    expect(attempts.length, "…without exceeding the bound").toBeLessThanOrEqual(ICON_AUDIT_ATTEMPTS);
    expect(attempts[0]?.rebuilds ?? 0, "the watch must see the rebuild the DOM snapshots cannot").toBeGreaterThan(0);
    expect(reading, "the LAST attempt is the one the assertions consume").toBe(attempts[attempts.length - 1]);
    expect(reading.attempt, "and it says which window it was finally taken over").toBe(attempts.length);
    expect(reading.rebuilds, "windows are bought until one of them is clean").toBe(0);
    expect(reading.quiesced, "the shell must go quiet for two consecutive frames before it is measured").toBe(true);
    // And the recovered reading is a real one: the icons were never the problem here,
    // so the audit must not report them as collapsed.
    expect(reading.icons.filter(iconIsVisible).length, iconAuditMessage(reading, attempts)).toBeGreaterThan(5);
  } finally {
    await ctx.close();
  }
});

/** Dirties the icon audit's window from inside the page — once per armed watch, up to
 *  `windows` times — so a test can FORCE the condition #3690 is about instead of
 *  waiting for a slow runner to produce it.
 *
 *  It has to be driven by the ARMING rather than by a timer, because the audit's
 *  windows have no fixed length: each one runs until the watched containers go quiet
 *  for two consecutive frames. Hooking `window.__afIconWatch` — the handle
 *  `armIconRebuildWatch` installs, and the last thing it does — puts exactly one
 *  rebuild inside each window by construction, whatever the runner's timing. The first
 *  window is already armed by the caller when this runs, so it is dirtied directly.
 *
 *  The rebuild is the shell's own: a self-`replaceChildren`, byte-identical markup
 *  afterwards, visible only to the watch. */
async function injectIconRebuildChurn(p: Page, windows: number): Promise<void> {
  await p.evaluate((limit) => {
    const w = window as unknown as { __afIconWatch?: unknown; __afIconChurn?: { performed: number } };
    const churn = { scheduled: 0, performed: 0 };
    w.__afIconChurn = churn;
    const dirty = (): void => {
      if (churn.scheduled >= limit) return;
      churn.scheduled += 1;
      // Next frame, not this task: the arming evaluate has to return first, so the
      // rebuild lands inside the window the reading is taken over. Re-queried rather
      // than captured, because a real render can replace the list element itself and
      // the fresh watch observes whichever one is in the document by then.
      requestAnimationFrame(() => {
        const list = document.querySelector(".af-rail-list");
        if (!list) return;
        list.replaceChildren(...Array.from(list.childNodes));
        churn.performed += 1;
      });
    };
    let armed = w.__afIconWatch;
    Object.defineProperty(window, "__afIconWatch", {
      configurable: true,
      get: () => armed,
      set: (next: unknown) => {
        armed = next;
        dirty();
      },
    });
    dirty();
  }, windows);
}

/** How many injected rebuilds actually reached the DOM, so a green test cannot be one
 *  whose injection quietly did nothing. */
async function injectedIconChurn(p: Page): Promise<number> {
  return p.evaluate(
    () => (window as unknown as { __afIconChurn?: { performed: number } }).__afIconChurn?.performed ?? -1,
  );
}

test("#3690 two rebuilds in consecutive windows still yield a clean reading, inside the bound", REAL_FIXTURE, async ({
  browser,
}) => {
  // The flake, forced. #3683 bought exactly ONE retry, so a rebuild in the first
  // window and another in the replacement window left the audit handing back a void
  // reading and the caller failing on it — a red about the runner's timing, never
  // about the icons. Two consecutive dirty windows must now cost more windows, not a
  // failure.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await p.getByRole("button", { name: "Filter sessions" }).click();
    await expect(p.locator(".af-filter-menu")).toBeVisible();
    // The injected rebuild is a self-replaceChildren, so it only records a mutation if
    // the list has children to replace. Pinned, rather than left to make an empty rail
    // look like a quiet one.
    await expect(p.locator(".af-rail-list .af-row").first()).toBeVisible();

    await armIconRebuildWatch(p);
    await injectIconRebuildChurn(p, 2);

    const { reading, attempts } = await settledIconAudit(p);
    expect(await injectedIconChurn(p), "both injected rebuilds must actually have landed").toBe(2);
    expect(attempts[0]?.rebuilds ?? 0, "the first window is dirtied").toBeGreaterThan(0);
    expect(
      attempts[1]?.rebuilds ?? 0,
      "and so is the replacement — the case #3683's single retry could not survive",
    ).toBeGreaterThan(0);
    expect(attempts.length, "so a third window is bought rather than the second being consumed").toBeGreaterThanOrEqual(
      3,
    );
    expect(attempts.length, "and the buying stays inside the bound").toBeLessThanOrEqual(ICON_AUDIT_ATTEMPTS);
    expect(reading, "the reading consumed is the last attempt").toBe(attempts[attempts.length - 1]);
    expect(reading.rebuilds, iconAuditMessage(reading, attempts)).toBe(0);
    expect(reading.quiesced, iconAuditMessage(reading, attempts)).toBe(true);
    // #3683's point survives as DATA: what the recovery cost is recorded in the
    // reading, and is not the reason for a failure.
    expect(reading.attempt, "what it cost is recorded, not failed on").toBeGreaterThanOrEqual(3);
    expect(reading.icons.filter(iconIsVisible).length, iconAuditMessage(reading, attempts)).toBeGreaterThan(5);
  } finally {
    await ctx.close();
  }
});

test("#3690 a shell that rebuilds in EVERY window is refused at the bound, and named with the count", REAL_FIXTURE, async ({
  browser,
}) => {
  // The other end of the bound. Buying windows until one is clean has to TERMINATE,
  // and what it terminates with has to be the finding rather than silence: a shell
  // that never goes quiet is not an icon defect and must not be reported as one.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await p.getByRole("button", { name: "Filter sessions" }).click();
    await expect(p.locator(".af-filter-menu")).toBeVisible();
    await expect(p.locator(".af-rail-list .af-row").first()).toBeVisible();

    await armIconRebuildWatch(p);
    await injectIconRebuildChurn(p, ICON_AUDIT_ATTEMPTS);

    const { reading, attempts } = await settledIconAudit(p);
    expect(await injectedIconChurn(p), "every window the audit armed must have been dirtied").toBe(
      ICON_AUDIT_ATTEMPTS,
    );
    expect(attempts.length, "the loop stops at the bound rather than spinning on a shell that never settles").toBe(
      ICON_AUDIT_ATTEMPTS,
    );
    expect(
      attempts.every((attempt) => attempt.rebuilds > 0),
      "…having found no quiet window anywhere inside it",
    ).toBe(true);
    expect(reading, "the reading handed back is still the last attempt").toBe(attempts[ICON_AUDIT_ATTEMPTS - 1]);
    expect(reading.attempt, "which names itself as the last one").toBe(ICON_AUDIT_ATTEMPTS);
    expect(reading.rebuilds, "and is void — the caller's rebuilds===0 assertion is what refuses it").toBeGreaterThan(0);

    const message = iconAuditMessage(reading, attempts);
    expect(message, "the refusal names the shell, not the icons").toContain("void, not evidence");
    expect(message, "and says how many windows it bought before giving up").toContain(
      `all ${ICON_AUDIT_ATTEMPTS} windows`,
    );
    expect(message, "with every attempt numbered beside its own count").toContain(`#${ICON_AUDIT_ATTEMPTS} `);
  } finally {
    await ctx.close();
  }
});

test("#3681 a zero box over a QUIET window is reported as a product defect, naming the icons", REAL_FIXTURE, async ({
  browser,
}) => {
  // The other half: with the measurement sound, a real collapse must still be caught
  // and must say WHICH icons and WHY. The box is zeroed directly, and the two routes
  // that did NOT work are worth recording, because both narrow #3681's product
  // reading — the one the issue framed as "every .af-icon is width: 1em, so the box is
  // font-relative and inherited, and if that resolves to zero the user sees the rail
  // flicker its icons out":
  //
  //   - `font-size: 0` on `.af-rail-list` / `.af-filter-menu` leaves all 40 icons
  //     measuring a full box. Intermediate elements re-declare their own size
  //     (`.af-row-title` in rem; the action `<button>`s take the UA default rather
  //     than inheriting), so an inherited zero never reaches the icons.
  //   - `font-size: 0` on the icons themselves collapses 32 of the 36 — but not the 8
  //     `git-branch` glyphs, because `.af-branch-icon` is sized in REM
  //     (styles.css:1271-1274) and no font-size anywhere can touch it.
  //
  // In the failing master reading those 8 measured zero along with the rest. So the
  // observed collapse cannot have been a font-size collapse at all: it would have had
  // to leave the rem-sized glyphs standing, and it did not. Measured here rather than
  // reasoned about, which is the whole point of the exercise.
  //
  // No rebuild is involved: a stylesheet mutates no childList, so the window stays
  // quiet and the reading is evidence rather than void.
  const ctx = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await p.getByRole("button", { name: "Filter sessions" }).click();
    await expect(p.locator(".af-filter-menu")).toBeVisible();
    await expect(p.locator(".af-filter-check .af-icon")).toHaveCount(5);

    await armIconRebuildWatch(p);
    await p.addStyleTag({
      content: ".af-rail-list .af-icon, .af-filter-menu .af-icon { width: 0; height: 0 }",
    });

    const { reading, attempts } = await settledIconAudit(p);
    expect(reading.rebuilds, "a stylesheet mutates no childList, so the window stays quiet").toBe(0);
    const survivors = reading.icons.filter(iconIsVisible).map((icon) => icon.icon);
    expect(survivors, "only the icons built outside the replaced containers keep a box").toEqual([
      "folder-git",
      "chevron-down",
      "funnel",
      "plus",
    ]);
    // 4 is the count master reported. The audit must still refuse it…
    expect(survivors.length).toBeLessThanOrEqual(5);
    // …and the message must name the icons and the clause, so the next occurrence
    // costs a glance rather than a trace excavation.
    const message = iconAuditMessage(reading, attempts);
    expect(message, "a quiet window makes a zero box the product's defect, not the reading's").toContain(
      "no rebuild in the window",
    );
    for (const named of ["check:af-icon", "git-branch:af-icon", "plus:af-icon", "ellipsis:af-icon"]) {
      expect(message, `the failure must name ${named}`).toContain(named);
    }
    expect(message, "and say which of the three clauses rejected it").toContain("zero box 0x0");
    // Not merely "no box": every rejected icon carries the resolved font-size and
    // display behind it, which is the reading the old single boolean threw away and
    // the trace therefore could not reconstruct.
    const collapsed = reading.icons.filter((icon) => !iconIsVisible(icon));
    // Not a fixed count: this file is serial, and by here earlier flows have added
    // tabs and rows, so the rail carries more icons than the 40 the master reading
    // saw. What must hold is that the injection emptied enough of the replaced
    // containers to take the audit below its own floor, which the survivors assertion
    // above already pins from the other side.
    expect(collapsed.length, "the injection must actually empty the replaced containers").toBeGreaterThan(5);
    expect(
      collapsed.every((icon) => icon.fontSize !== "" && icon.display !== ""),
      "each rejected icon carries the computed values that name its cause",
    ).toBe(true);
  } finally {
    await ctx.close();
  }
});

test("vscode tab (#2743): one session's editor state is readable in another's on the shared origin, and is NOT once each session has its own", REAL_FIXTURE, async () => {
  // The leak and the fix, in one run, driven rather than reasoned about.
  //
  // code-server is VS Code Web and keeps workbench state — including
  // `terminal.history.entries.commands` in `vscode-web-state-db-global`, which is NOT
  // workspace-scoped — in ORIGIN-scoped browser storage. So the question is entirely
  // "do two sessions' editors share an origin", and the honest way to answer it is to
  // write a value in one session's editor and try to read it from the other's.
  //
  // localStorage stands in for IndexedDB deliberately: both are partitioned by the
  // same origin rule, and the fake code-server this fixture runs has no real terminal
  // to generate history with. What is under test is the PARTITION, not VS Code.
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  const previewPort = process.env.AF_WEB_PREVIEW_PORT;
  test.skip(!afBin || !mockRepo || !previewPort, "set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };

  // Two sessions of its OWN, created out of band and killed in the finally. The
  // seeded fixture sessions are permuted, archived and consumed by earlier tests in
  // file order — probe-b is archived by the time this runs, and "cannot add a tab to
  // an archived session" is not a fact about origins. A test whose subject is
  // cross-SESSION isolation has to own both sessions outright.
  //
  // The names avoid the fixture's substring rule (no seeded name contains these, and
  // these contain none), so the rail's hasText lookups cannot cross-match.
  const SA = "probe-2743-alpha";
  const SB = "probe-2743-beta";
  const setPreview = (value: string): void => {
    execFileSync(afBin as string, ["config", "set", "preview_listen_addr", value], { stdio: "pipe" });
  };

  const PROBE_KEY = "af-2743-probe";
  const PROBE_VALUE = "AF_EDITOR_STATE_ALPHA_7b21e";

  /** Opens `session`'s vscode tab, waits for the editor to render, and returns the
   *  frame plus the origin it landed on. */
  const openEditor = async (session: string): Promise<{ origin: string; frameUrl: string }> => {
    await row(page, session).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    await page.locator(".af-tabbar").locator(".af-tab", { hasText: "editor" }).click();
    const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
    await expect(frame).toHaveCount(1, { timeout: 15_000 });
    await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(VSCODE_MARKER, {
      timeout: 30_000,
    });
    const src = (await frame.getAttribute("src")) ?? "";
    return { origin: new URL(src, page.url()).origin, frameUrl: src };
  };

  /** Runs fn inside the editor frame of the CURRENTLY open pane, handing it the probe
   *  key/value pair (a frame callback is serialized, so it can close over nothing). */
  const inEditor = <T>(origin: string, fn: (kv: [string, string]) => T): Promise<T> => {
    const f = page.frames().find((fr) => fr.url().startsWith(origin) && fr !== page.mainFrame());
    expect(f, `an editor frame on ${origin} should be attached`).toBeTruthy();
    return f!.evaluate(fn, [PROBE_KEY, PROBE_VALUE] as [string, string]);
  };

  // create then WAIT: `sessions create` can return before the record is resolvable,
  // and tab-create against a half-created session fails. The entry script polls the
  // same way for the same reason.
  const afOk = (...args: string[]): boolean => {
    try {
      af(...args);
      return true;
    } catch {
      return false;
    }
  };
  for (const s of [SA, SB]) {
    af("sessions", "create", "--name", s, "--program", "claude");
    await expect.poll(() => afOk("sessions", "get", s), { timeout: 60_000 }).toBe(true);
    af("sessions", "tab-create", s, "--kind", "vscode", "--name", "editor");
  }

  try {
    // The rail learns about out-of-band sessions through the events plane, but a
    // reload is the deterministic way to be sure both rows are present before the
    // assertions start.
    await page.reload();
    await expect(row(page, SA)).toHaveCount(1, { timeout: 30_000 });
    await expect(row(page, SB)).toHaveCount(1, { timeout: 30_000 });

    // ---- 1. THE LEAK, on today's shared origin (preview_listen_addr unset) --------
    const a0 = await openEditor(SA);
    expect(a0.frameUrl, "with no preview listener the editor is on the SPA's own origin").toMatch(
      /^\/v1\/webtab\//,
    );
    await inEditor(a0.origin, ([k, v]) => window.localStorage.setItem(k, v));

    const b0 = await openEditor(SB);
    expect(b0.origin, "both editors share the SPA origin today — that IS the bug").toBe(a0.origin);
    const leaked = await inEditor(b0.origin, ([k]) => window.localStorage.getItem(k));
    expect(
      leaked,
      "session B's editor reads session A's state on the shared origin — the #2743 leak, reproduced",
    ).toBe(PROBE_VALUE);

    // ---- 2. THE FIX: a per-session origin ----------------------------------------
    setPreview(`127.0.0.1:${previewPort}`);
    await page.reload();

    const a1 = await openEditor(SA);
    const b1 = await openEditor(SB);
    const originRe = new RegExp(`^http://af[a-z2-7]{32}\\.localhost:${previewPort}$`);
    expect(a1.origin, "session A's editor moves to its own origin").toMatch(originRe);
    expect(b1.origin, "session B's editor moves to its own origin").toMatch(originRe);
    expect(a1.origin, "two sessions' editors must not share an origin").not.toBe(b1.origin);
    expect(new URL(a1.frameUrl).pathname, "the editor owns its origin's root").toBe("/");

    // The partition is real: B cannot see the value A wrote, because it is a
    // different origin and the browser keeps their storage apart.
    //
    // Re-open A first. Selecting a session tears its predecessor's pane down, so
    // after the openEditor(SB) above there is no A frame attached to write into —
    // only ONE editor frame exists at a time, which is why every write/read below is
    // bracketed by its own openEditor.
    await openEditor(SA);
    await inEditor(a1.origin, ([k, v]) => window.localStorage.setItem(k, v + "_ON_A"));
    await openEditor(SB);
    const isolated = await inEditor(b1.origin, ([k]) => window.localStorage.getItem(k));
    expect(
      isolated,
      "session B's editor must NOT see session A's state once each session owns an origin",
    ).toBeNull();

    // ---- 3. STABILITY: the origin must survive a daemon restart --------------------
    // The whole reason the editor cannot reuse the web-tab derivation: that label is
    // keyed on an in-memory secret, so a restart would hand the editor a brand-new
    // origin and therefore an empty IndexedDB — fixing a leak by destroying the same
    // data. Re-resolving the origin must yield the SAME name.
    const a2 = await openEditor(SA);
    expect(a2.origin, "a session's editor origin must be stable, not per-render").toBe(a1.origin);
    const kept = await inEditor(a2.origin, ([k]) => window.localStorage.getItem(k));
    expect(kept, "and its state must still be there").toBe(PROBE_VALUE + "_ON_A");
  } finally {
    setPreview("");
    // Delete session rather than archive: these sessions exist only for this test, and killing
    // prunes their worktrees and branches so nothing is left for later tests to trip
    // over. Best-effort — a cleanup failure must not mask the assertion that ran.
    for (const s of [SA, SB]) {
      try {
        af("sessions", "kill", s);
      } catch {
        // already gone, or the daemon is unhappy — either way, not this test's verdict
      }
    }
    await page.reload();
  }
});

test("vscode tab (#2077): the header's VS Code button creates a VS Code tab and serves it through the proxy", REAL_FIXTURE, async () => {
  // End to end, with no seeded fixture: click the header's VS Code button,
  // and the daemon spawns a code-server (the FAKE one on PATH — no CI box has a
  // real one) on a 0600 unix socket it names, rooted at THIS session's worktree,
  // and reverse-proxies it into the pane. Nothing has spawned before this click:
  // the editor starts lazily on the first render.
  //
  // It runs near the end of the file on purpose: it leaves a tab on probe-a, and
  // the earlier tabs test asserts that session's exact tab count.
  await row(page, SESSION_A).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();

  const tabbar = page.locator(".af-tabbar");
  // Each kind is a labelled header button, one click from creation. The pre-#2077
  // split control exposed only `+` and an unlabeled caret.
  const head = page.locator(".af-term-head");
  const newVSCode = head.getByRole("button", { name: "New VS Code tab", exact: true });
  await expect(newVSCode).toBeVisible();
  await expect(newVSCode).toHaveText("VS Code");
  await expect(head.getByRole("button", { name: "New terminal tab", exact: true })).toHaveText("Terminal");
  const tabsBefore = await tabbar.locator(".af-tab").count();

  await newVSCode.click();

  const editorTab = tabbar.locator(".af-tab").filter({
    has: page.locator(".af-tab-label", { hasText: /^VS Code$/ }),
  });
  await expect(editorTab).toHaveCount(1, { timeout: 30_000 });
  await expect(tabbar.locator(".af-tab"), "one click creates exactly one tab").toHaveCount(tabsBefore + 1);

  // Creating the tab must NOT strand the keyboard in terminal mode. createSessionTab
  // points the focused pane at the new tab and then attaches it — but a VS Code pane
  // is an iframe with no xterm, so there is nothing to attach to. Before the
  // SplitView.focus() boolean contract, focusTerminal() committed the app to
  // focus:"terminal" anyway and the xterm focus silently no-opped, leaving nav.ts
  // resolving every key but the ctrl+] detach to {kind:"none"}: j/k/digits/t/w reached
  // neither a terminal nor the rail handler, so the user was stuck until they pressed
  // ctrl+] (#2517). (The same trap predates VS Code — it applies to any web tab opened
  // from the tab bar — which is why the fallback lives in focusTerminal rather than here.)
  await expect(
    page.locator(".af-app.af-kb-rail"),
    "creating a tab with no terminal must fall back to rail mode, not claim terminal mode",
  ).toBeVisible();

  // The real proof is that rail keys still DO something: j moves the selection.
  await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);
  await page.keyboard.press("j");
  await expect(
    row(page, SESSION_A),
    "j must still navigate the rail right after creating a VS Code tab",
  ).not.toHaveClass(/af-row-selected/);
  await expect(page.locator(".af-rail-list .af-row.af-row-selected")).toHaveCount(1);
  // k back to A so the editor assertions below run against this session.
  await page.keyboard.press("k");
  await expect(row(page, SESSION_A)).toHaveClass(/af-row-selected/);

  await editorTab.click();

  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  // A vscode tab is ALWAYS daemon-proxied: its code-server listens on a unix socket
  // no browser can address, so the proxy path is the only route to it (#1873).
  await expect(frame).toHaveAttribute("src", /\/v1\/webtab\//);
  // It is an editor pane, not a terminal.
  await expect(page.locator(".af-term-host .af-pane-host .xterm")).toHaveCount(0);
  await expect(page.locator(".af-webpane-reload")).toHaveCount(1);
  // Unlike a web tab, the editor MUST have a real origin: VS Code needs
  // localStorage/workers, which an opaque origin denies. See mountWebPane.
  await expect(frame).toHaveAttribute("sandbox", /allow-same-origin/);

  // The daemon really spawned it and really relayed its content. A cold start shows
  // the self-refreshing "starting" notice first, so poll.
  const framed = page.frameLocator(".af-webframe");
  await expect(framed.locator("#marker")).toHaveText(VSCODE_MARKER, { timeout: 30_000 });
  // ...rooted at THIS session's worktree, not some other directory.
  await expect(framed.locator("#folder")).toContainText(SESSION_A, { timeout: 15_000 });
});

// ===========================================================================
// #1813 — the tab UX pass: real pane labels, a designed dead-server state,
// rename, and reorder. Each of the four was an observation from the same
// exploratory play-test, and each is asserted here against the real daemon.
// ===========================================================================

/** A tab-bar tab by its EXACT label, anchored so "storefront" never also matches
 *  "storefront-2" — which the dup-suffix test below deliberately creates. */
function tabByLabel(page: Page, label: string): Locator {
  return page
    .locator(".af-tabbar .af-tab")
    .filter({ has: page.locator(".af-tab-label", { hasText: new RegExp(`^${label}$`) }) });
}

/** The tab bar's labels, left to right — the order a reorder permutes. */
function tabLabels(page: Page): Promise<string[]> {
  return page.locator(".af-tabbar .af-tab .af-tab-label").allTextContents();
}

/** Drives the bar's inline rename end to end: double-click the tab, replace the
 *  text, commit with Enter. Returns once the edit input is gone. */
async function renameTabViaUI(page: Page, label: string, newName: string): Promise<void> {
  await tabByLabel(page, label).dblclick();
  const input = page.locator(".af-tabbar .af-tab-edit");
  await expect(input, "a double-click on a renameable tab must open an inline edit").toBeVisible();
  await input.fill(newName);
  await input.press("Enter");
  await expect(input).toHaveCount(0);
}

/**
 * Simulates dragging the tab labelled `label` to a drop point WITHIN THE TAB BAR —
 * the reorder gesture, as opposed to dragTabToPane's drag-to-split.
 *
 * Same synthetic-DnD approach and same reason as dragTabToPane (Playwright's
 * mouse-based dragTo doesn't drive HTML5 drag-and-drop reliably): one shared
 * DataTransfer across dragstart/dragover/drop, so the real delegated listeners stamp
 * and read the payload exactly as a genuine drag would.
 *
 * The events are dispatched ON THE TARGET TAB and left to bubble to the bar, which is
 * where the handlers live — the same path a real drag takes — rather than fired at the
 * bar directly. The aim point is `side` of the target tab's CENTRE, because the centre
 * is what the insertion math resolves against (tabreorder.ts insertionIndexAt).
 *
 * Returns what the bar showed and whether it accepted the drop, so a test can assert
 * the REFUSAL of a drag (the pinned agent tab) rather than only its acceptance:
 * dragover going unprevented is precisely "this is not a drop target".
 */
async function dragTabWithinBar(
  page: Page,
  label: string,
  targetLabel: string,
  side: "before" | "after",
): Promise<{ markerShown: boolean; dropAllowed: boolean }> {
  return await page.evaluate(
    ({ label, targetLabel, side }) => {
      const byLabel = (want: string): Element | undefined =>
        [...document.querySelectorAll(".af-tabbar .af-tab")].find(
          (t) => t.querySelector(".af-tab-label")?.textContent === want,
        );
      const tab = byLabel(label);
      const target = byLabel(targetLabel);
      const marker = document.querySelector<HTMLElement>(".af-tab-insert");
      if (!tab || !target || !marker) {
        throw new Error(`drag source ${label} / target ${targetLabel} / marker not found`);
      }
      const dt = new DataTransfer();
      // The real delegated dragstart stamps the payload AND records the source index
      // the bar's dragover consults to refuse the pinned agent tab.
      tab.dispatchEvent(new DragEvent("dragstart", { bubbles: true, cancelable: true, dataTransfer: dt }));

      const r = target.getBoundingClientRect();
      // Just inside the target's far/near edge — unambiguously past / before its
      // centre, which is the gap the insertion math resolves to.
      const x = side === "after" ? r.right - 2 : r.left + 2;
      const y = r.top + r.height / 2;
      const init = { bubbles: true, cancelable: true, dataTransfer: dt, clientX: x, clientY: y };
      target.dispatchEvent(new DragEvent("dragenter", init));
      const over = new DragEvent("dragover", init);
      target.dispatchEvent(over);
      // preventDefault on dragover IS the "I accept a drop here" signal; without it a
      // real browser fires no drop at all, which is how the agent tab is refused.
      const dropAllowed = over.defaultPrevented;
      const markerShown = !marker.hidden;
      if (dropAllowed) {
        target.dispatchEvent(new DragEvent("drop", init));
      }
      tab.dispatchEvent(new DragEvent("dragend", { bubbles: true, dataTransfer: dt }));
      return { markerShown, dropAllowed };
    },
    { label, targetLabel, side },
  );
}

test("#1813: a pane header names its tab — icon + name — not a positional 'Tab N'", REAL_FIXTURE, async () => {
  // The bug: every pane header read `Tab ${leaf.tab + 1}`, so at the exact moment the
  // label matters — several panes open, which is the whole point of splits — it told
  // you nothing, and it silently meant a different tab after a close.
  await row(page, SESSION_ORDER).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(tabByLabel(page, "alpha")).toHaveCount(1, { timeout: 15_000 });

  // Two panes: the agent tab and the web tab beside it.
  await dragTabToPane(page, "alpha", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2);

  // Each header names its own tab, in pane order.
  await expect(page.locator(".af-term-host .af-pane-label")).toHaveText(["Agent", "alpha"]);
  // ...with the kind icon beside it, the same mark the tab bar draws.
  expect(
    await page.locator(".af-term-host .af-pane-glyph .af-icon").evaluateAll((nodes) =>
      nodes.map((node) => node.getAttribute("data-icon")),
    ),
  ).toEqual(["bot", "panels"]);
  // The positional label is GONE — the assertion that would have failed before #1813.
  // Scoped to the pane host, which holds the panes and nothing else (the tab bar is
  // its sibling), and asserted on that single container rather than on the two
  // .af-pane-head nodes, which a negative match can't address without strict mode.
  await expect(page.locator(".af-term-host")).not.toContainText("Tab 1");
  await expect(page.locator(".af-term-host")).not.toContainText("Tab 2");

  // The tab bar carries the same icons, so the two surfaces agree.
  await expect(tabByLabel(page, "alpha").locator('.af-tab-glyph[data-icon="panels"]')).toHaveCount(1);
  await expect(tabByLabel(page, "Agent").locator('.af-tab-glyph[data-icon="bot"]')).toHaveCount(1);
  await expect(tabByLabel(page, "beta").locator('.af-tab-glyph[data-icon="terminal"]')).toHaveCount(1);
});

test("#1813: dragging a tab within the bar reorders it, and the order survives a reload", REAL_FIXTURE, async () => {
  // Reordering is a drag over the BAR; splitting is a drag over a PANE. Same payload,
  // disjoint drop regions — this asserts the bar half exists at all, which it did not
  // before #1813 (the strip had dragstart but no dragover/drop).
  await row(page, SESSION_ORDER).click();
  expect(await tabLabels(page)).toEqual(["Agent", "alpha", "beta", "gamma"]);

  // Move gamma up in front of beta.
  const res = await dragTabWithinBar(page, "gamma", "beta", "before");
  expect(res.dropAllowed, "the bar must accept a reorder drop").toBe(true);
  expect(res.markerShown, "an insertion indicator must show where the drop lands").toBe(true);
  await expect(page.locator(".af-tabbar .af-tab .af-tab-label")).toHaveText(["Agent", "alpha", "gamma", "beta"]);

  // The daemon persisted it: a reload re-reads the roster from the Snapshot, so the
  // new order surviving proves it is real state and not a local DOM shuffle.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await row(page, SESSION_ORDER).click();
  await expect(page.locator(".af-tabbar .af-tab .af-tab-label")).toHaveText(["Agent", "alpha", "gamma", "beta"], {
    timeout: 15_000,
  });
});

test("#1813: a reorder does not misroute an OPEN pane — panes are pinned by tab id", REAL_FIXTURE, async () => {
  // The #1810 guarantee, now reachable from the client for the first time: before
  // #1813 no client could produce a reorder at all, so the id-keyed pane binding had
  // never actually been driven by one. Moving a tab must move the PANE's tab with it,
  // never rebind the pane to whoever takes the vacated ordinal.
  await row(page, SESSION_ORDER).click();
  await dragTabToPane(page, "alpha", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2);

  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER, {
    timeout: 15_000,
  });
  const srcBefore = await frame.getAttribute("src");

  // Move alpha from index 1 to the end: its ORDINAL changes, which is exactly the
  // condition an ordinal-keyed pane would misroute on.
  const res = await dragTabWithinBar(page, "alpha", "beta", "after");
  expect(res.dropAllowed).toBe(true);
  await expect(page.locator(".af-tabbar .af-tab .af-tab-label")).toHaveText(["Agent", "gamma", "beta", "alpha"]);

  // The pane still shows ALPHA's own dev server...
  await expect(page.locator(".af-term-host .af-pane-label")).toHaveText(["Agent", "alpha"]);
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER, {
    timeout: 15_000,
  });
  // ...addressed by the SAME stable tab id as before the move. The src is id-keyed
  // (#1810), so an unchanged src is the proof the pane followed its tab rather than
  // being rebound to the tab that took index 1.
  expect(await frame.getAttribute("src"), "the pane must still address alpha's own tab id").toBe(srcBefore);
});

test("#1813: the agent tab can't be reordered, but still drags onto a pane to split", REAL_FIXTURE, async () => {
  // Go's Tabs[0] is a load-bearing invariant (archive teardown and the agent's own
  // conversation/tmux all index it), so the daemon refuses to move it or to move
  // anything in front of it. The bar refuses up front — but it must refuse ONLY the
  // reorder: dragging the agent tab into a pane is the oldest gesture this feature
  // has, and pinning the tab at the DROP rather than at the source is what keeps it.
  await row(page, SESSION_ORDER).click();
  const before = await tabLabels(page);

  // Refused over the bar: no drop target, no indicator, no request.
  const onBar = await dragTabWithinBar(page, "Agent", "gamma", "after");
  expect(onBar.dropAllowed, "the bar must not accept the pinned agent tab").toBe(false);
  expect(onBar.markerShown, "no insertion indicator for a drop that cannot happen").toBe(false);
  expect(await tabLabels(page), "the roster must be untouched").toEqual(before);

  // ...and nothing may drop in FRONT of it either: aim at the agent tab's left half
  // with a movable tab, and the drop resolves to the gap AFTER the agent tab rather
  // than to index 0. Asserted through a retrying locator, not a tabLabels() snapshot:
  // the drop fires an RPC + resync, so a point-read races the repaint.
  const inFront = await dragTabWithinBar(page, "beta", "Agent", "before");
  expect(inFront.dropAllowed).toBe(true);
  await expect(
    page.locator(".af-tabbar .af-tab .af-tab-label"),
    "beta lands just AFTER the pinned agent tab, never in front of it",
  ).toHaveText(["Agent", "beta", "gamma", "alpha"]);

  // The split gesture still works for the agent tab — the regression this guards, and
  // the reason the tab stays draggable and is pinned at the DROP instead.
  //
  // Reload first, for a single-pane layout (the retained trees are in-memory). Both
  // ends of that matter: dragging the agent tab onto a pane it ALREADY occupies is a
  // no-op under the one-tab-one-pane rule, and starting from two panes would end at
  // two panes whether or not the drag did anything — so neither would fail if the tab
  // were undraggable. Point the single pane at another tab first, then drag the agent
  // tab in beside it: 1 → 2 panes is the assertion that can actually fail.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await row(page, SESSION_ORDER).click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  await tabByLabel(page, "alpha").click();
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2);
  await expect(page.locator(".af-term-host .af-pane-label")).toHaveText(["alpha", "Agent"]);
});

test("#1813: renaming from the UI repaints the tab bar AND an open pane, live", REAL_FIXTURE, async () => {
  await row(page, SESSION_ORDER).click();
  // Put alpha in its own pane, so the rename has an open pane header to repaint —
  // the case reconcile() used to miss entirely (it set a pane's label only when the
  // pane was created or rebound, and a rename does neither). Reload first for a
  // single-pane start (the retained trees are in-memory): under #6429's pane
  // minimum, an inherited three-leaf layout can legitimately hide a leaf — and a
  // drop onto a pane's own tab opens the COMPANION tab, not a copy, which is how
  // a hidden beta sliver replaced the alpha pane this assertion reads.
  await page.reload();
  await expect(page.locator(".af-app")).toBeVisible();
  await assertRealRailFixture(page);
  await row(page, SESSION_ORDER).click();
  await expect(page.locator(".af-term-host .af-pane")).toHaveCount(1, { timeout: 15_000 });
  await tabByLabel(page, "alpha").click();
  await dragTabToPane(page, "Agent", "right");
  await expect(page.locator(".af-term-host .af-pane-label")).toContainText(["alpha"]);

  await renameTabViaUI(page, "alpha", "storefront");

  // The bar renames...
  await expect(tabByLabel(page, "storefront")).toHaveCount(1, { timeout: 15_000 });
  await expect(tabByLabel(page, "alpha")).toHaveCount(0);
  // ...and so does the OPEN pane's header, without a reload and without the pane's
  // iframe being torn down (a rename changes no address, so the live preview stays).
  await expect(page.locator(".af-term-host .af-pane-label")).toContainText(["storefront"], { timeout: 15_000 });
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(WEBTAB_LOCAL_MARKER);
});

test("#1813: the daemon's RESOLVED name is rendered, not the one that was typed", REAL_FIXTURE, async () => {
  // The daemon applies the same sanitize + dup-suffix rules a create goes through, so
  // what a user types and what the tab is called are different strings. Renaming beta
  // to a name that is already taken must land as "storefront-2" — rendering the typed
  // string would show two identical tabs and silently disagree with the daemon.
  await row(page, SESSION_ORDER).click();
  await renameTabViaUI(page, "beta", "storefront");

  await expect(tabByLabel(page, "storefront-2"), "the dup-suffixed name the daemon returned").toHaveCount(1, {
    timeout: 15_000,
  });
  // Exactly one tab is called "storefront" — the original.
  await expect(tabByLabel(page, "storefront")).toHaveCount(1);
  await expect(tabByLabel(page, "beta")).toHaveCount(0);
});

test("#1813: Escape cancels a rename, and an agent tab offers no rename at all", REAL_FIXTURE, async () => {
  await row(page, SESSION_ORDER).click();

  // Escape abandons the edit — and the blur it causes must not commit it instead.
  await tabByLabel(page, "gamma").dblclick();
  const input = page.locator(".af-tabbar .af-tab-edit");
  await expect(input).toBeVisible();
  await input.fill("thrown-away");
  await input.press("Escape");
  await expect(input).toHaveCount(0);
  await expect(tabByLabel(page, "gamma"), "Escape must leave the name alone").toHaveCount(1);
  await expect(tabByLabel(page, "thrown-away")).toHaveCount(0);

  // The agent tab renders a FIXED label and ignores its name (ui/tree/labels.go), so
  // renaming it would change nothing visible — the daemon refuses, and the affordance
  // is never offered rather than being offered and failing.
  await tabByLabel(page, "Agent").dblclick();
  await expect(page.locator(".af-tabbar .af-tab-edit"), "no rename affordance on the agent tab").toHaveCount(0);
});

test("#1813 (#1812 path): a CLI rename reaches a SECOND open window with no reload", REAL_FIXTURE, async ({ browser }) => {
  // The event half: a rename is published as session.updated, so a window that did
  // not make the change still repaints. This is the shape a real user hits — an agent
  // renames a tab from inside its own session while the browser sits open.
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };

  // A genuinely separate window, not a second tab of the same page.
  const ctx = await browser.newContext();
  const second = await ctx.newPage();
  try {
    await openTokenless(second);
    await row(second, SESSION_ORDER).click();
    await expect(tabByLabel(second, "gamma")).toHaveCount(1, { timeout: 15_000 });

    // Stamp the live document: a reload wipes this, so asserting it survives is what
    // makes "with no reload" a claim rather than an assumption.
    await second.evaluate(() => {
      (window as Window & { __af1813?: boolean }).__af1813 = true;
    });

    af("sessions", "tab-rename", SESSION_ORDER, "--name", "gamma", "--new-name", "renamed-by-cli");

    await expect(tabByLabel(second, "renamed-by-cli"), "a CLI rename must reach an open window").toHaveCount(1, {
      timeout: 15_000,
    });
    await expect(tabByLabel(second, "gamma")).toHaveCount(0);
    expect(
      await second.evaluate(() => (window as Window & { __af1813?: boolean }).__af1813 === true),
      "the rename must arrive on the LIVE page, not via a reload",
    ).toBe(true);
  } finally {
    await second.close();
    await ctx.close();
  }
});

test("#1813: a roster change mid-edit renames the EDITED tab, not whatever slid into its slot", REAL_FIXTURE, async () => {
  // The stale-ordinal bug, driven through the path that makes it ordinary rather than
  // rare. An inline edit captured the ordinal it was opened at and dereferenced it at
  // COMMIT — against a roster that another client may have permuted meanwhile. What
  // makes that reachable is not a narrow race: the session.updated serving the change
  // repaints the bar, the repaint evicts the focused input, and evicting a focused
  // input FIRES ITS BLUR — which is itself the commit. So the roster change and the
  // commit are the same event, and the tab that slid into the slot got renamed.
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const EDITED_TO = "edited-tab-wins";

  await row(page, SESSION_ORDER).click();
  // Assert the roster this needs rather than inherit it (see resetToAgentTab): the
  // slots are load-bearing here, and reading the names keeps the test honest if an
  // earlier one renames them.
  await expect(page.locator(".af-tabbar .af-tab"), "the four-tab roster this permutes").toHaveCount(4, {
    timeout: 15_000,
  });
  const [, pinned, edited, mover] = await tabLabels(page);

  // Open an edit on slot 2 and type a name — WITHOUT committing it. The input stays
  // focused, which is what makes the repaint below blur it.
  await tabByLabel(page, edited).dblclick();
  const input = page.locator(".af-tabbar .af-tab-edit");
  await expect(input, "a double-click on a renameable tab must open an inline edit").toBeVisible();
  await input.fill(EDITED_TO);

  // The SECOND defect on this path, which the assertions below cannot see because it
  // heals itself. Chromium fires a focused node's blur while it is still CONNECTED, so
  // an input evicted by the bar's replaceChildren() runs its handler — and that
  // handler's own input.replaceWith(btn) mutates the very child list replaceChildren is
  // walking, which throws NotFoundError and aborts the repaint half-built. The bar is
  // left holding a partial tab list, and renderTabBar's signature is never updated. It
  // survives only because the rename's own resync repaints it a moment later, so the
  // bar below converges and every text assertion passes either way; the throw is the
  // one durable trace. renderTabBar settles an open edit through its own blur path
  // BEFORE rebuilding (settleTabEdit), so the commit is identical but the child list is
  // quiescent. Collected from here — the reorder is what triggers the repaint.
  const pageErrors: string[] = [];
  page.on("pageerror", (e) => pageErrors.push(e.message));

  // Another client moves `mover` INTO the edited tab's slot. `edited` shifts right.
  af("sessions", "tab-reorder", SESSION_ORDER, "--name", mover, "--index", "2");

  // The commit lands on the tab whose input was edited, wherever it now sits — and the
  // tab that took its slot keeps its name. Asserted as the whole bar, left to right, so
  // it pins the pairing of name to POSITION: renaming the right tab but drawing it in
  // the wrong slot, or renaming `mover` (the bug: it now occupies the captured ordinal),
  // both fail here. Under the bug this read [Agent, pinned, EDITED_TO, edited].
  await expect(page.locator(".af-tabbar .af-tab .af-tab-label")).toHaveText(["Agent", pinned, mover, EDITED_TO], {
    timeout: 15_000,
  });
  await expect(input, "the edit is settled by the repaint, not left orphaned in the bar").toHaveCount(0);
  expect(pageErrors, "the repaint that ends an edit must not throw — see settleTabEdit").toEqual([]);
  // Nothing was renamed twice: exactly one tab answers to the typed name.
  await expect(tabByLabel(page, EDITED_TO)).toHaveCount(1);
});

test("#1813: a close+recreate of the same name mid-edit renames NOTHING — never the replacement", REAL_FIXTURE, async ({
  browser,
}) => {
  // The same class as the spec above, one layer in from the ordinal. Keying the commit
  // on an identity fixes the reorder — but only if the identity is the one the user
  // OPENED the edit on. Re-reading it at commit asks a different question ("who is at
  // this position NOW?"), and tabBarSig covers only what the bar DRAWS (kind/name/
  // active/shown), so a close plus a recreate of the SAME name in the same slot is
  // signature-identical: the bar is never rebuilt, the input survives, and the
  // per-snapshot identity cache underneath it has been restamped with the REPLACEMENT's
  // id. The commit then lands on a tab the user never edited.
  //
  // The snapshot gap that fuses the two is DESIGNED, not exotic: events published while
  // the socket is down are dropped rather than replayed, so the reconnect's single
  // re-Snapshot (events.ts) is exactly where a close and a recreate arrive as one roster
  // change. This test opens that gap the way an outage does — it blocks the events
  // endpoint and drops the live socket — because the fusion is the whole point:
  // delivered as two live events the close and the recreate would each repaint the bar
  // and settle the edit early, which is the path the spec above already covers.
  const afBin = process.env.AF_BIN;
  const mockRepo = process.env.AF_MOCK_REPO;
  test.skip(!afBin || !mockRepo, "AF_BIN/AF_MOCK_REPO are set only by web-selftest-entry.sh");
  const { execFileSync } = await import("node:child_process");
  const af = (...args: string[]): void => {
    execFileSync(afBin as string, ["--repo", mockRepo as string, ...args], { stdio: "pipe" });
  };
  const VICTIM = "victim-of-recreate";
  const TYPED = "typed-into-a-dead-tab";

  // Driven in its OWN window: the gap is opened by holding this client's event stream
  // DOWN, and the shared `page` must not inherit that — a socket left blocked by a
  // failing assertion would fail every spec after this one rather than just this one.
  const ctx = await browser.newContext();
  const win = await ctx.newPage();
  try {
    // The SPA's event socket, held by its CONSTRUCTOR: a handle on each one so the test
    // can drop it, and a switch that refuses every new one for as long as the gap is
    // held. Together they reproduce a real outage: the socket drops, retries fail, and
    // the events published meanwhile are dropped by the daemon's hub rather than queued
    // (events.ts) — which is exactly why the reconnect must re-Snapshot, and why that
    // one Snapshot carries a close and a recreate FUSED into a single roster change.
    //
    // The constructor is the only layer that does both. Going offline leaves an
    // established WebSocket open, so the client never notices, never reconnects, and
    // never re-Snapshots (measured — the first cut of this test timed out waiting for
    // it). And CDP's Network.setBlockedURLs, which held the retries off before #4584,
    // refuses matching HTTP requests but NOT WebSocket handshakes (measured: 20 of 20
    // handshakes opened under the block). That made the "outage" one 500 ms reconnect
    // backoff long (events.ts), and the spec raced it — whenever the two CLI mutations
    // below outran the backoff, the recreate arrived as a LIVE event and rebound the
    // pane before the offline assertion read it.
    //
    // A refused attempt is closed while still CONNECTING, which fails it without ever
    // firing `open`. The close is a microtask so the app has attached its handlers, and
    // it lands before any task could deliver an open. To the client that is a refused
    // connection — error, close, schedule the next retry — so it keeps reporting
    // "reconnecting". An allowed attempt is not altered, so the app connects exactly as
    // it always does.
    await win.addInitScript(() => {
      const w = window as unknown as { __afEventSockets: WebSocket[]; __afRefuseEvents: boolean };
      w.__afEventSockets = [];
      w.__afRefuseEvents = false;
      const Native = WebSocket;
      window.WebSocket = new Proxy(Native, {
        construct(target, args: [string, (string | string[])?]) {
          const ws = new target(...args);
          if (String(args[0]).includes("/v1/events")) {
            w.__afEventSockets.push(ws);
            if (w.__afRefuseEvents) {
              queueMicrotask(() => ws.close());
            }
          }
          return ws;
        },
      });
    });

    // Wait for the startup resync CHAIN to be accepted before manufacturing the
    // outage. openTokenless proves the seed Snapshot rendered the rail, but the event
    // socket's first-open resync is debounced separately, and a crossing event can
    // fence that response out and schedule another. If any older request is pending,
    // it can sample the real deleted-only roster between tab-delete and tab-create,
    // repaint the bar, and fail this fused-reconnect assertion (#3081).
    await openAfterInitialResync(win, () => openTokenless(win));
    await row(win, SESSION_ORDER).click();
    await expect(win.locator(".af-tabbar .af-tab")).toHaveCount(4, { timeout: 15_000 });
    // A tab of this test's OWN, appended LAST: a recreate appends, so closing and
    // recreating the last tab restores the roster exactly — same kinds, same names, same
    // order — which is what makes the signature identical and the bar hold still. Owning
    // it also keeps this test independent of whatever the specs above renamed.
    af("sessions", "tab-create", SESSION_ORDER, "--command", "sleep 300", "--name", VICTIM);
    await expect(tabByLabel(win, VICTIM)).toHaveCount(1, { timeout: 15_000 });
    // Start the outage from a fresh, accepted roster containing the victim.
    // Its create event can paint the tab before an older startup Snapshot has
    // drained; that old four-tab roster would clamp this pane to its neighbour
    // during the gap and stop exercising an atomic close+recreate altogether.
    await openAfterInitialResync(win, () => win.reload().then(() => {}));
    await row(win, SESSION_ORDER).click();
    await expect(tabByLabel(win, VICTIM)).toHaveCount(1);
    const roster = await tabLabels(win);
    // The bar WHILE the edit is open: the input REPLACES the edited tab's button, so
    // that tab draws no label until the edit is settled.
    const editing = roster.filter((label) => label !== VICTIM);

    // Open an edit on it and type a new name, WITHOUT committing.
    await tabByLabel(win, VICTIM).dblclick();
    const input = win.locator(".af-tabbar .af-tab-edit");
    await expect(input, "a double-click on a renameable tab must open an inline edit").toBeVisible();
    await input.fill(TYPED);
    const editedPane = win.locator(".af-term-host .af-pane");
    await expect(editedPane, "the edited tab must own the one visible pane").toHaveCount(1);
    const editedPaneID = await editedPane.getAttribute("data-tab-id");
    expect(editedPaneID, "the edited pane must expose the tab's stable id").toMatch(/\S/);

    // The gap: retries are refused, then the live socket is dropped. Neither the close
    // nor the recreate below is delivered as an event — delivered live they would each
    // repaint the bar and settle the edit early, which is the (already-covered) path
    // above, not this one. Refused BEFORE the drop, in the same evaluate: the drop's
    // reconnect is scheduled by its close handler, which cannot run first.
    const eventSocketClose = await win.evaluate(async () => {
      const w = window as unknown as { __afEventSockets: WebSocket[]; __afRefuseEvents: boolean };
      w.__afRefuseEvents = true;
      await Promise.all(
        w.__afEventSockets.map(
          (ws) =>
            new Promise<void>((resolve) => {
              if (ws.readyState === WebSocket.CLOSED) {
                resolve();
                return;
              }
              ws.addEventListener("close", () => resolve(), { once: true });
              if (ws.readyState === WebSocket.CONNECTING || ws.readyState === WebSocket.OPEN) {
                ws.close();
              }
            }),
        ),
      );
      return {
        closed: WebSocket.CLOSED,
        states: w.__afEventSockets.map((ws) => ws.readyState),
      };
    });
    expect(eventSocketClose.states, "the test must capture the live event socket").not.toHaveLength(0);
    expect(
      eventSocketClose.states.every((state) => state === eventSocketClose.closed),
      `the event gap must exist before daemon mutations; socket states=${JSON.stringify(eventSocketClose.states)}`,
    ).toBe(true);
    await expect(
      win.locator(".af-app"),
      "the client must enter reconnecting state while the events endpoint stays blocked",
    ).toHaveAttribute("data-live", "reconnecting");
    af("sessions", "tab-delete", SESSION_ORDER, "--name", VICTIM);
    af("sessions", "tab-create", SESSION_ORDER, "--command", "sleep 300", "--name", VICTIM);
    // Still in the gap once both mutations have landed — asserted, because a reconnect
    // that got through is exactly how this spec used to flake (#4584): the client read
    // "open" here and had the recreate as a live event before the binding below was
    // read. Checked first so a leak in the staging fails under its own name, not as a
    // lost binding.
    await expect(
      win.locator(".af-app"),
      "no events socket may open while the gap is held — it would deliver the mutations live",
    ).toHaveAttribute("data-live", "reconnecting");
    await expect(editedPane, "the offline fixture must retain the old binding until reconnect")
      .toHaveAttribute("data-tab-id", editedPaneID!);

    // Unblocked: the next retry opens, and an open re-Snapshots. THAT single roster change
    // carries both. Waited on explicitly, because committing before it lands would make
    // the assertions below pass against the bug too — the commit would then miss on an id
    // that simply has not been replaced yet, which is the one way this test could rot
    // into proving nothing.
    const resync = win.waitForResponse((r) => r.url().includes("/v1/Snapshot") && r.status() === 200, {
      timeout: 30_000,
    });
    await win.evaluate(() => {
      (window as unknown as { __afRefuseEvents: boolean }).__afRefuseEvents = false;
    });
    const resyncResponse = await resync;
    const resyncEnvelope = (await resyncResponse.json()) as {
      data?: {
        instances?: { title?: string; tabs?: { id?: string; name?: string }[] }[];
      } | null;
    };
    const replacementID = resyncEnvelope.data?.instances
      ?.find((instance) => instance.title === SESSION_ORDER)
      ?.tabs?.find((tab) => tab.name === VICTIM)?.id;
    expect(replacementID, "the reconnect Snapshot must carry the recreated tab's stable id").toMatch(/\S/);
    expect(replacementID, "the daemon must never reuse the closed tab's identity").not.toBe(editedPaneID);
    // waitForResponse resolves at the response headers, before the app necessarily
    // reads the body and applies it. Poll the pane's production identity instead: it
    // changes only when the reconnect Snapshot has reached store.set → split reconcile,
    // so Enter below cannot race a stale client cache under a loaded test box (#2387).
    // Compare with the replacement's EXACT id, not merely `id !== editedPaneID`: a
    // deleted-only intermediate roster clamps this last-slot pane onto its neighbour,
    // whose different id would otherwise satisfy the wait while proving the wrong bind.
    await expect
      .poll(
        async () => await editedPane.getAttribute("data-tab-id"),
        {
          message: "the reconnect Snapshot must bind the pane to the replacement tab id",
          timeout: 15_000,
        },
      )
      .toBe(replacementID);

    // The bar held still across all of it — the precondition the bug needs, asserted
    // rather than assumed: had the roster change repainted, the input would be gone and
    // this test would be exercising the (already-covered) settle path instead of this one.
    await expect(input, "a same-name close+recreate must be invisible to tabBarSig").toBeVisible();
    await expect(win.locator(".af-tabbar .af-tab .af-tab-label")).toHaveText(editing);

    await input.press("Enter");
    await expect(input).toHaveCount(0);

    // The miss is REPORTED — and this assertion comes FIRST because it is the only one
    // here that is deterministic. Resolving the miss is synchronous (no request is made
    // at all), so the toast is up within a frame of Enter; a regression that renamed the
    // replacement instead would issue a request, succeed, and never raise it, failing
    // here rather than racing. The two assertions below are the user-visible outcome,
    // but on their own they would also pass against the bug simply by being evaluated
    // before its rename round-tripped — see the note above about proving nothing.
    await expect(win.locator(".af-toast"), "an unresolvable rename must say so").toContainText("nothing was renamed");
    // NOTHING was renamed: no tab answers to what was typed, and the replacement keeps
    // the name it was created with.
    await expect(tabByLabel(win, TYPED), "the rename must land on nothing, never on the replacement").toHaveCount(0);
    await expect(
      win.locator(".af-tabbar .af-tab .af-tab-label"),
      "the replacement must NOT inherit the edit",
    ).toHaveText(roster);
  } finally {
    // Restore the roster for the specs below, whatever happened above. Best-effort: the
    // tab may already be gone, and a teardown failure must not mask the real one.
    try {
      af("sessions", "tab-delete", SESSION_ORDER, "--name", VICTIM);
    } catch {
      /* already gone */
    }
    await win.close();
    await ctx.close();
  }
});

test("#1813: a double-click renames an INACTIVE tab, not only the active one", REAL_FIXTURE, async () => {
  // The first click of a double-click switches tabs, which changes tabBarSig (active)
  // and so REPLACES the very button the gesture began on — a shape that has broken real
  // gestures here before (#1737). Rename is therefore owned by the stable bar: it
  // captures the first click's tab identity, then resolves the replacement button on
  // click two. So rename-by-double-click works from any tab, active or not, even when
  // the replacement shifts away from the original pointer coordinate.
  //
  // Pinned because the reasoning is not local to this file — it is a property of how
  // Blink resolves a click target across a DOM swap — and because the specs above all
  // happen to double-click tabs without pinning which one is ACTIVE, so none of them
  // would notice if this stopped working.
  await row(page, SESSION_ORDER).click();
  await expect(page.locator(".af-tabbar .af-tab"), "the seeded roster").toHaveCount(4, { timeout: 15_000 });
  const [, , , victim] = await tabLabels(page);

  // Make the target provably INACTIVE, rather than inheriting whatever the spec above
  // left active — the whole point of the test is the state it is exercised from.
  await tabByLabel(page, "Agent").click();
  await expect(page.locator(".af-tabbar .af-tab.af-tab-active"), "the agent tab holds the highlight").toContainText(
    "Agent",
  );
  await expect(tabByLabel(page, victim), "the tab under test must not be the active one").not.toHaveClass(
    /af-tab-active/,
  );

  await tabByLabel(page, victim).dblclick();
  await expect(
    page.locator(".af-tabbar .af-tab-edit"),
    "a double-click on an INACTIVE tab must open its rename input",
  ).toBeVisible();
  await page.locator(".af-tabbar .af-tab-edit").press("Escape");
});

test("#1738 invariant: every tab the daemon serves carries a stable id — the premise the bar's rename rests on", REAL_FIXTURE, async () => {
  // A tab BUTTON outlives every snapshot that leaves tabBarSig unchanged: the
  // signature covers only what the bar DRAWS (kind/name/active/shown) and is
  // deliberately blind to tab IDS, because rebuilding on an id change would destroy a
  // button held mid-drag — the #1737 regression. So a button can in principle hold a
  // tab object whose id has since been restamped, and since #1904 made the rename
  // id-keyed, committing that stale identity against the CURRENT roster would resolve
  // to nothing and SILENTLY DO NOTHING.
  //
  // What keeps that off the reachable path is this invariant: every Tab constructor
  // mints an id (session/tab.go) and restoreLocalTabs backfills a legacy pre-#1738
  // record on load (session/instance_data.go), while ToInstanceData copies it
  // verbatim — so the SPA is never served an id-less tab, never synthesizes the
  // kind:name fallback, and the "" → real backfill a stale identity would need simply
  // never happens here. (ui.ts no longer DEPENDS on that: liveTabIdentity resolves an
  // identity from the per-snapshot cache at commit rather than trusting the object the
  // button was built with. This asserts the premise anyway, because it is enforced two
  // layers away in another language and nothing on the web side would notice it bend.)
  //
  // The proxy has no such slack and is why this matters beyond rename: a web/vscode
  // pane's src is /v1/webtab/{session}/{tabId}/, id-keyed since #1810 with no ordinal
  // form to fall back on, so an id-less tab is simply unaddressable (split.ts).
  const res = await page.request.post("/v1/Snapshot", { data: { repo_id: "" } });
  expect(res.status(), "the Snapshot route must answer the tokenless loopback client").toBe(200);
  const env = (await res.json()) as {
    data?: { instances?: { title?: string; tabs?: { id?: string; name?: string }[] }[] } | null;
  };
  const instances = env.data?.instances ?? [];

  // Name every offender rather than asserting a count, so a failure says WHICH tab.
  const idless = instances.flatMap((inst) =>
    (inst.tabs ?? []).filter((t) => (t.id ?? "") === "").map((t) => `${inst.title ?? "?"}/${t.name ?? "?"}`),
  );
  expect(idless, "every tab the SPA is served must carry a stable id (#1738)").toEqual([]);
  // ...and the roster really had tabs to check: an empty tab list would make the
  // assertion above vacuously true, which is the one way this test could rot into
  // proving nothing.
  const total = instances.flatMap((inst) => inst.tabs ?? []).length;
  expect(total, "the seeded sessions must actually carry tabs for the check to mean anything").toBeGreaterThan(0);
});

test("#1813: a dead dev server shows the designed fallback — never the raw JSON envelope", REAL_FIXTURE, async () => {
  // The most common failure in the loop web tabs exist for: the port isn't up yet, or
  // the server crashed. An agent creating a preview tab and a dev server finishing
  // boot are inherently racy, so "the tab exists before the port answers" is the
  // NORMAL first state — and it used to render the daemon's 502 envelope as text.
  await row(page, SESSION_DEAD).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const deadTab = tabByLabel(page, "deadport");
  await expect(deadTab).toHaveCount(1, { timeout: 15_000 });
  await deadTab.click();

  // The designed state, named for the port a developer has to go fix.
  const fallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-dead");
  await expect(fallback).toBeVisible({ timeout: 15_000 });
  await expect(fallback).toContainText(`No dev server is answering at localhost:${DEAD_PORT} yet.`);

  // No raw JSON, anywhere. The parent probed out of band and never pointed the frame
  // at a target it knew was down, so there is no 502 body in the DOM to leak — the
  // assertion is structural, not a claim that something is merely covered up.
  const host = page.locator(".af-term-host");
  await expect(host, "the API envelope must not be rendered as the preview").not.toContainText("unreachable");
  await expect(host).not.toContainText("connection refused");
  await expect(host).not.toContainText('"error"');
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toBeHidden();
  expect(await frame.getAttribute("src"), "the frame must never be pointed at a dead target").toBeNull();

  // Item B (Codex P3): the BAR's "Open ↗" is withdrawn too, not just the fallback's
  // link. It points at the same proxied URL the probe found 502ing, so clicking it
  // would open a new tab showing the daemon's raw 502 JSON — the exact thing this
  // state exists to hide. Retry is the only offered action.
  await expect(page.locator("a.af-webpane-open"), "the bar's Open ↗ must not route to the 502").toBeHidden();

  // The fallback carries its own retry, and it really re-probes: while the port is
  // still dead, a retry must land back in the same state rather than flashing a frame.
  const retry = fallback.locator(".af-webpane-fallback-retry");
  await expect(retry).toBeVisible();
  await retry.click();
  await expect(fallback).toBeVisible();
  await expect(frame).toBeHidden();

  // ...and when the server finally comes up, the SAME retry recovers into a live
  // preview. This is what makes the state actionable rather than terminal — and it
  // proves the probe is a real request each time, not a one-shot verdict cached at
  // mount. The server is bound here, in the test, precisely because the fixture's
  // whole point is that nothing listens on this port for the rest of the run.
  const { createServer } = await import("node:http");
  const server = createServer((_req, res) => {
    res.setHeader("content-type", "text/html");
    res.end('<!doctype html><html><body><h1 id="marker">AF_DEADPORT_REVIVED</h1></body></html>');
  });
  try {
    await new Promise<void>((resolve) => server.listen(DEAD_PORT, "127.0.0.1", resolve));
    await retry.click();
    await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText("AF_DEADPORT_REVIVED", {
      timeout: 15_000,
    });
    await expect(fallback).toBeHidden();
    // ...and item B in reverse: a live frame's Open ↗ is worth opening again, so
    // showFrame restores the bar link showDead withdrew.
    await expect(page.locator("a.af-webpane-open"), "Open ↗ returns once the frame is live").toBeVisible();
  } finally {
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});

test("item C (Codex P2): a probe that never resolves reaches the fallback within the timeout, not a blank pane", REAL_FIXTURE, async () => {
  // The bug: probeWebTab's fetch had no client timeout, so a loopback target that
  // ACCEPTS the connection but never sends headers left load() awaiting forever — the
  // pane blank, no fallback, no Retry. The fix bounds the probe with an AbortController
  // and treats a timeout like a transport failure: dead.
  //
  // Simulated by routing the proxy path to HANG (never fulfilled), which is exactly
  // "accepts but never answers" from the parent's side. The shrunk fallback ms is also
  // the probe's abort deadline (the caller passes webFallbackMs into the probe), so the
  // abort fires fast and deterministically.
  await page.evaluate(() => {
    (window as unknown as { __afWebtabFallbackMs: number }).__afWebtabFallbackMs = 500;
  });
  // Hang every webtab request — the PROBE (no token) and, were it ever reached, the
  // frame src. Never fulfilled: the connection is open but no response ever comes.
  await page.route("**/v1/webtab/**", () => {
    /* intentionally never fulfill/abort — the fetch hangs until the client aborts it */
  });
  try {
    await row(page, SESSION_DEAD).click();
    await expect(page.locator(".af-main.af-main-term")).toBeVisible();
    const deadTab = tabByLabel(page, "deadport");
    await expect(deadTab).toHaveCount(1, { timeout: 15_000 });
    await deadTab.click();

    // Force a fresh probe through the ↻ control rather than relying on the tab
    // mounting fresh: the preceding test leaves this exact tab mounted, so a re-select
    // alone re-runs nothing. ↻ always calls load(), which arms a new probe — and the
    // route hangs it, so only the AbortController's timeout can end it.
    await page.locator(".af-term-host .af-webpane-reload").click();

    // With the fix, the abort fires at ~500ms and the designed fallback appears. If the
    // probe were still unbounded (the bug) the pane would stay blank forever and this
    // would time out — which is exactly the failure the fix prevents.
    const fallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-dead");
    await expect(fallback, "a hung probe must reach the fallback, not hang the pane").toBeVisible({ timeout: 10_000 });
    await expect(fallback.locator(".af-webpane-fallback-retry")).toBeVisible();
    // And no frame is left navigated (the probe never returned ok — showDead drops src).
    const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
    await expect(frame).toBeHidden();
    expect(await frame.getAttribute("src")).toBeNull();
  } finally {
    await page.unroute("**/v1/webtab/**");
    // Restore the default probe/timeout window so a later test's proxied probe isn't
    // held to this test's deliberately-tiny deadline.
    await page.evaluate(() => {
      delete (window as unknown as { __afWebtabFallbackMs?: number }).__afWebtabFallbackMs;
    });
  }
});

test("#1813: a refused rename surfaces the daemon's OWN message, verbatim, in the toast", REAL_FIXTURE, async () => {
  // The daemon's refusals (agent/shell rename, new_index 0, archived, remote) are all
  // UNREACHABLE through this UI by construction: the affordance is withheld for a tab
  // the daemon would refuse, and the insertion math clamps a reorder off slot 0. That
  // gating is the feature — but it also means the error path has no natural trigger,
  // so the envelope is forced here instead. What is under test is THIS client's
  // surfacing, not the daemon's validation (which its own Go tests cover): a tab op
  // has no modal, so a swallowed error would leave a rename that silently did nothing.
  //
  // The literal that matters is "[object Object]": the {data,error} envelope carries
  // error as an OBJECT, and interpolating it directly is the repo's own historical bug
  // (see api.ts errorText). This asserts the real message wins instead.
  const REFUSAL = "cannot rename a tab on archived session \"probe-order\"; restore it first (af sessions restore)";
  await page.unroute("**/v1/RenameTab");
  await page.route("**/v1/RenameTab", (route) =>
    route.fulfill({
      status: 400,
      contentType: "application/json",
      body: JSON.stringify({ data: null, error: { message: REFUSAL, daemon_rejected: true } }),
    }),
  );

  await row(page, SESSION_ORDER).click();
  await expect(tabByLabel(page, "storefront")).toHaveCount(1, { timeout: 15_000 });
  await renameTabViaUI(page, "storefront", "doesnt-matter");

  // The daemon's sentence, not a generic "rename failed" and not "[object Object]".
  const toast = page.locator(".af-toast.af-toast-show");
  await expect(toast).toContainText(REFUSAL);
  await expect(toast).not.toContainText("[object Object]");
  // A refused rename leaves the tab exactly as it was — nothing was applied
  // optimistically, so there is no wrong name to roll back.
  await expect(tabByLabel(page, "storefront")).toHaveCount(1);
  await expect(tabByLabel(page, "doesnt-matter")).toHaveCount(0);

  await page.unroute("**/v1/RenameTab");
});

test("#1900: ↻ cache-busts a PROXIED preview; an external frame's URL is left untouched", REAL_FIXTURE, async () => {
  // Re-assigning the same URL is not a guarantee of fresh content — the browser's HTTP
  // cache, or any intermediary, may answer from a stale entry, which is exactly the
  // page ↻ exists to escape. A URL that differs per attempt cannot be.
  // probe-vite's tab, NOT probe-web's "preview": the #1779 ordinal-shift test above
  // deletes "preview" (the tab-consuming order the entry script warns about), so it no
  // longer exists by the time this runs. probe-vite is kept separate precisely to be
  // immune to that, and its target is proxied all the same.
  await row(page, SESSION_VITE).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await tabByLabel(page, "vite").click();

  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  // The INITIAL mount stays CLEAN: a fresh preview has nothing stale to escape, and
  // the normal address should read as the normal address.
  await expect(frame).toHaveAttribute("src", /\/v1\/webtab\//);
  expect(await frame.getAttribute("src"), "a first mount must not be cache-busted").not.toContain("_afreload");

  // ↻ once: the URL changes — that difference IS the mechanism.
  await page.locator(".af-webpane-reload").click();
  await expect(frame).toHaveAttribute("src", /_afreload=\d+/, { timeout: 15_000 });
  const first = await frame.getAttribute("src");
  // ...and the busted URL still really resolves through the proxy to the dev server,
  // so the param buys freshness without costing the preview. This is the half that
  // would catch an `_afreload` the daemon or the upstream chokes on.
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(VITE_MARKER, {
    timeout: 15_000,
  });

  // ↻ again: the param is REPLACED, not accumulated. A URL that grew an extra
  // _afreload per press would still load fine, so only counting them catches it.
  await page.locator(".af-webpane-reload").click();
  await expect.poll(() => frame.getAttribute("src"), { timeout: 15_000 }).not.toBe(first);
  const second = (await frame.getAttribute("src")) ?? "";
  expect(second.match(/_afreload=/g)?.length, "one _afreload param, not one per press").toBe(1);
  expect(second).toContain("/v1/webtab/");

  // The EXTERNAL case: cache-busting was always excluded for external targets (a
  // presigned / CDN-token URL signs over its query string, so a param would 403 it).
  // Item A made that exclusion structural — an external target is never framed inline
  // at all — which is the strongest possible form of "never busted": there is no
  // framed URL to append a param to.
  //
  // This half used to PRESS ↻ here and assert the src stayed null. It no longer can,
  // and that is the point rather than an inconvenience: ↻ is not offered on an
  // external pane at all now. It used to sit there and, when pressed, re-show this
  // same fallback — no fetch, no navigation, no change, no explanation — which reads
  // as af being broken and gives the user nothing to act on. Withdrawing it makes
  // "never busted" visible rather than merely true, and the gesture this asserted is
  // gone with it. The escape that DOES work (the open link) is asserted by the item A
  // test above.
  // probe-web's "external" tab is never closed by any test, unlike its "preview".
  await row(page, SESSION_WEB).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await tabByLabel(page, "external").click();
  const externalFallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-external");
  await expect(externalFallback).toBeVisible({ timeout: 15_000 });
  expect(await frame.getAttribute("src"), "an external target is never framed, so never busted").toBeNull();
  await expect(
    page.locator(".af-term-host .af-webpane-reload:visible"),
    "an external pane must not offer a ↻ that cannot reload",
  ).toHaveCount(0);
  // ...and with no ↻ to press and no src to bust, the fallback simply remains the
  // surface. Re-asserted after the check above so this still pins the end state.
  await expect(externalFallback).toBeVisible();
  expect(await frame.getAttribute("src")).toBeNull();
});

test("#1900: the cache-buster is unique across a pane REMOUNT — ↻ never re-issues a URL the cache already holds", REAL_FIXTURE, async () => {
  // The sibling of the dead-↻ bug, and the same shape: the control looks like it
  // worked and didn't. #1900 shipped the buster as a counter local to the pane MOUNT,
  // but the browser's HTTP cache outlives the pane — so a remount reset it to 0 and
  // the next ↻ re-requested a URL the cache still had an entry for, serving exactly
  // the stale page ↻ exists to escape.
  //
  // The essential property, and the only thing this asserts: two reloads separated by
  // a pane recreate must not produce the same URL.
  await row(page, SESSION_VITE).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await tabByLabel(page, "vite").click();

  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");
  await expect(frame).toHaveCount(1, { timeout: 15_000 });

  // ↻ once. This is the URL the browser has now actually fetched — and cached.
  await page.locator(".af-webpane-reload").click();
  await expect(frame).toHaveAttribute("src", /_afreload=\d+/, { timeout: 15_000 });
  const first = (await frame.getAttribute("src")) ?? "";

  // REMOUNT the pane, by binding it to the agent tab (a terminal) and back. This is a
  // real mountWebPane teardown+rebuild — the same one a target change, an archive flip
  // (#1809) or a session switch performs — and it is what reset the per-mount counter.
  // Driven through tab clicks rather than by calling the mount, so the production gate
  // that decides WHETHER to remount (reconcile's staleAddress/pane.term test) is part
  // of what is under test: a test that reached past it could pass on code where no
  // remount ever happens.
  await page.locator(".af-tabbar .af-tab").first().click();
  await expect(frame).toHaveCount(0, { timeout: 15_000 });
  await tabByLabel(page, "vite").click();
  await expect(frame).toHaveCount(1, { timeout: 15_000 });
  // The iframe EXISTING is not the iframe being POINTED anywhere: mountWebPane creates
  // the element and sets src on a later tick, so reading the attribute here raced the
  // mount and returned null — on which `.not.toContain` throws rather than passing
  // (#2816). Wait for the remount to have actually addressed the tab, then assert what
  // that address does NOT carry. This is a readiness gate on the same fact the
  // assertion is about, not a timeout bump.
  await expect(frame, "the remounted pane must be addressed before its URL is judged").toHaveAttribute(
    "src",
    /\/v1\/webtab\//,
    { timeout: 15_000 },
  );
  // A remount is a fresh mount, so its address is clean again — the same rule as a
  // first mount, and the reason the reset LOOKED harmless.
  expect(await frame.getAttribute("src"), "a remount must not be cache-busted").not.toContain("_afreload");

  // ↻ after the remount: the URL must be one this browser has never fetched. A counter
  // scoped to the mount restarts and re-issues `first` VERBATIM here, which the cache
  // can answer from the entry the first ↻ created.
  await page.locator(".af-webpane-reload").click();
  await expect(frame).toHaveAttribute("src", /_afreload=\d+/, { timeout: 15_000 });
  const second = (await frame.getAttribute("src")) ?? "";
  expect(second, "a reload after a remount must not re-issue the first reload's URL").not.toBe(first);
  // Still exactly one param, and still the same tab's proxied address — the nonce is
  // the only thing that moved.
  expect(second.match(/_afreload=/g)?.length, "one _afreload param, not one per press").toBe(1);
  expect(second).toContain("/v1/webtab/");

  // ...and the busted URL still really resolves through the proxy to the dev server.
  // A nonce the daemon or the upstream chokes on would be a different — and worse —
  // bug than the one this fixes, so freshness is asserted together with the preview
  // surviving, never alone.
  await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(VITE_MARKER, {
    timeout: 15_000,
  });
});

// ===========================================================================
// #1909: whose 502 is it? The probe's verdict must follow the ANSWER, not the
// status — and must not be steerable by the server it is probing.
//
// Both tests reuse the dead-port fixture's tab by BINDING a real server on
// DEAD_PORT for their duration. That is the point: the tab, the daemon proxy and
// the client are all the real ones, and the only variable is what the dev server
// says. Each closes its server in a finally, restoring the "nothing listens on
// DEAD_PORT" absence the earlier fixtures depend on.
// ===========================================================================

/** Binds `handler` on DEAD_PORT for the duration of `body`, then restores the port's
 *  emptiness — which is itself the fixture every other SESSION_DEAD test rests on. */
async function withDeadPortServer(
  handler: (req: import("node:http").IncomingMessage, res: import("node:http").ServerResponse) => void,
  body: () => Promise<void>,
): Promise<void> {
  const { createServer } = await import("node:http");
  const server = createServer(handler);
  await new Promise<void>((resolve) => server.listen(Number(DEAD_PORT), "127.0.0.1", resolve));
  try {
    await body();
  } finally {
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
}

/** Selects the dead-port tab and forces a FRESH probe through ↻. The tab is left
 *  mounted by earlier tests, so a re-select alone re-probes nothing — only ↻ calls
 *  load() again, which is what these tests need to observe. */
async function reprobeDeadTab(page: Page): Promise<void> {
  await row(page, SESSION_DEAD).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  const deadTab = tabByLabel(page, "deadport");
  await expect(deadTab).toHaveCount(1, { timeout: 15_000 });
  await deadTab.click();
  await page.locator(".af-term-host .af-webpane-reload").click();
}

test("#1909: an UPSTREAM's own 502 renders the app's page — only af's own 502 shows the fallback", REAL_FIXTURE, async () => {
  // The bug: the daemon proxy forwards upstream statuses UNCHANGED, so an app that
  // answers 502 on its own (a framework proxy whose backend is down, a local gateway
  // error page) was byte-identical, by status, to af's "nothing is listening" 502. The
  // client keyed on the bare status and suppressed both — hiding a page the app really
  // served behind af's dead-server fallback, and telling the developer their dev server
  // was down when it was answering.
  //
  // The marker header separates them: af's ErrorHandler REPLACES the response when the
  // upstream never answered, so it is set exactly when af generated the failure.
  //
  // Both halves run here, back to back, against the SAME tab and the SAME port. That
  // is what makes it a real test of the distinction rather than of two situations: the
  // only thing that changes between them is who produced the 502.
  const APP_502_MARKER = "AF_APP_OWN_502_PAGE";
  const fallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-dead");
  const frame = page.locator(".af-term-host .af-pane-host iframe.af-webframe");

  await withDeadPortServer(
    (_req, res) => {
      // The app ANSWERED — with its own gateway error page. This is a page to render.
      res.statusCode = 502;
      res.setHeader("content-type", "text/html");
      res.end(`<!doctype html><html><body><h1 id="marker">${APP_502_MARKER}</h1></body></html>`);
    },
    async () => {
      await reprobeDeadTab(page);
      // THE ASSERTION: the app's own error page is rendered. Before the marker, this
      // 502 was read as af's and the pane showed the fallback instead.
      await expect(
        page.frameLocator(".af-webframe").locator("#marker"),
        "an upstream 502 is the APP's page to render",
      ).toHaveText(APP_502_MARKER, { timeout: 15_000 });
      await expect(fallback, "af must not claim the dev server is dead when it answered").toBeHidden();
    },
  );

  // The other half, same tab, same port: with nothing listening the 502 is AF's own,
  // it carries the marker, and the fallback is exactly right. This is what proves the
  // fix narrowed the verdict rather than simply disabling it.
  await reprobeDeadTab(page);
  await expect(fallback, "an af-generated 502 must still reach the dead-server fallback").toBeVisible({
    timeout: 15_000,
  });
  await expect(fallback).toContainText(`No dev server is answering at localhost:${DEAD_PORT} yet.`);
  await expect(frame).toBeHidden();
  expect(await frame.getAttribute("src"), "the frame must never be pointed at a dead target").toBeNull();
});

test("#1909/probe: a preview that redirects CROSS-ORIGIN cannot steer the probe off-origin", REAL_FIXTURE, async () => {
  // fetch follows redirects by DEFAULT, so the health probe — a request the PARENT
  // document makes — could be sent wherever the probed server pointed it. An OAuth/SSO
  // login is the everyday shape: the dev server 302s to an identity provider on another
  // origin, and the proxy passes a foreign Location through untouched (it rewrites only
  // refs naming the upstream it proxies).
  //
  // Two things were wrong with following it. The probe rests on being same-origin to
  // the SPA, and the very thing it probes got to choose otherwise — a probe steerable
  // by its subject. And if the destination disallows CORS the fetch REJECTS, so we
  // called a perfectly live dev server dead and hid it behind the fallback, though the
  // frame would have followed that redirect happily and rendered the login page.
  //
  // The login server here is cross-ORIGIN by port (127.0.0.1:<free>, not :8892) and
  // sends no Access-Control-Allow-Origin — exactly the everyday case, and entirely
  // local, so nothing here touches the network.
  const LOGIN_MARKER = "AF_CROSS_ORIGIN_LOGIN_PAGE";
  const { createServer } = await import("node:http");

  // Every request the off-origin server sees, tagged with what the browser was
  // fetching FOR. The distinction is the whole assertion: a `document`/`iframe` hit is
  // the frame legitimately following the redirect itself, which is correct and
  // expected; an `empty` hit is fetch() — the PROBE — and means it was steered.
  const offOriginHits: string[] = [];
  const login = createServer((req, res) => {
    offOriginHits.push(String(req.headers["sec-fetch-dest"] ?? "unknown"));
    // No CORS headers, deliberately: a followed probe fails here, which is the bug.
    res.setHeader("content-type", "text/html");
    res.end(`<!doctype html><html><body><h1 id="marker">${LOGIN_MARKER}</h1></body></html>`);
  });
  await new Promise<void>((resolve) => login.listen(0, "127.0.0.1", resolve));
  const loginPort = (login.address() as import("node:net").AddressInfo).port;

  try {
    await withDeadPortServer(
      (_req, res) => {
        // A live dev server whose answer is "go log in over there".
        res.statusCode = 302;
        res.setHeader("location", `http://127.0.0.1:${loginPort}/login`);
        res.end();
      },
      async () => {
        await reprobeDeadTab(page);

        // THE ASSERTION: the dev server is alive and redirecting, so the pane must NOT
        // show the dead-server fallback. Before the fix the probe followed the 302,
        // the cross-origin response failed the CORS check, the fetch rejected, and this
        // live server was reported dead.
        const fallback = page.locator(".af-term-host .af-webpane-fallback.af-webpane-dead");
        await expect(fallback, "a redirecting dev server is answering — it is not dead").toBeHidden({
          timeout: 15_000,
        });

        // ...and the frame followed the redirect ITSELF, which is what a preview does.
        await expect(page.frameLocator(".af-webframe").locator("#marker")).toHaveText(LOGIN_MARKER, {
          timeout: 15_000,
        });

        // The steering claim, asserted directly rather than inferred from the outcome:
        // the parent's probe never reached the foreign origin. Only the frame did.
        expect(
          offOriginHits.filter((dest) => dest !== "iframe" && dest !== "document"),
          `the probe must not be steerable off-origin; off-origin server saw ${JSON.stringify(offOriginHits)}`,
        ).toEqual([]);
        expect(offOriginHits.length, "the FRAME is entitled to follow the redirect").toBeGreaterThan(0);
      },
    );
  } finally {
    await new Promise<void>((resolve) => login.close(() => resolve()));
  }
});

test("#1929/#1971: a rename, a reorder and a close from the web carry the tab's STABLE id", REAL_FIXTURE, async () => {
  // The web client already HOLDS the stable tab id (#1738) and threw it away, resolving
  // the tab locally and then sending only its NAME. A name is not an identity — it is
  // the very thing a rename changes — so a request racing a rename from another window
  // or the CLI could name a tab that no longer exists, or one that has since taken the
  // name. The daemon now resolves tab_id first and keeps the name as its fallback.
  //
  // Asserted against the daemon's OWN projection of the id, not merely "non-empty": the
  // failure this guards against is sending a plausible-but-wrong key (a synthesized
  // `kind:name` identity is exactly that, and would 404 a legacy tab), which any
  // non-empty check would wave through.
  await row(page, SESSION_ORDER).click();
  await expect(page.locator(".af-main.af-main-term")).toBeVisible();
  await expect(page.locator(".af-tabbar .af-tab")).not.toHaveCount(0, { timeout: 15_000 });

  /** The daemon's real id for the tab named `name` in SESSION_ORDER, read from the
   *  Snapshot the SPA itself mirrors (loopback is tokenless here, #1696). */
  const realTabId = async (name: string): Promise<string> =>
    page.evaluate(
      async ({ title, tabName }) => {
        const resp = await fetch("/v1/Snapshot", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ repo_id: "" }),
        });
        const env = (await resp.json()) as {
          data: { instances: { title: string; tabs?: { name: string; id?: string }[] }[] };
        };
        const inst = env.data.instances.find((i) => i.title.includes(title));
        return inst?.tabs?.find((t) => t.name === tabName)?.id ?? "";
      },
      { title: SESSION_ORDER, tabName: name },
    );

  // The bar's first non-agent tab: whatever the preceding rename/reorder tests left,
  // every non-agent tab in this session is a renameable (web/process) kind.
  const labels = await tabLabels(page);
  const victim = labels[1];
  expect(victim, "SESSION_ORDER must still have a non-agent tab to rename").toBeTruthy();
  const victimId = await realTabId(victim);
  expect(victimId, "the fixture tab must have a stable id (#1738) — otherwise this proves nothing").not.toBe("");

  // --- rename ---
  let renameBody: Record<string, unknown> = {};
  await page.route("**/v1/RenameTab", async (route) => {
    renameBody = route.request().postDataJSON() as Record<string, unknown>;
    await route.continue(); // let the REAL daemon apply it — the id must work end to end
  });
  const renamed = `idcarry-${Date.now()}`;
  await renameTabViaUI(page, victim, renamed);
  // It really renamed — so the id the client sent is one the daemon resolved, not just
  // a string that rode along in an ignored field.
  await expect(tabByLabel(page, renamed), "the rename must take effect through the real daemon").toHaveCount(1, {
    timeout: 15_000,
  });
  await page.unroute("**/v1/RenameTab");
  expect(renameBody.tab_id, "a rename must carry the tab's stable id").toBe(victimId);
  expect(renameBody.tab_name, "…and the name, which is the daemon's documented fallback").toBe(victim);
  expect(renameBody.new_name).toBe(renamed);

  // --- reorder ---
  // The id must survive the gesture too: the drag reports ORDINALS, and turning an
  // ordinal back into the right tab is precisely what the id is for.
  const after = await tabLabels(page);
  expect(after.length, "a reorder needs at least two non-agent tabs to permute").toBeGreaterThan(2);
  const moverId = await realTabId(after[1]);
  let reorderBody: Record<string, unknown> = {};
  await page.route("**/v1/ReorderTab", async (route) => {
    reorderBody = route.request().postDataJSON() as Record<string, unknown>;
    await route.continue();
  });
  const res = await dragTabWithinBar(page, after[1], after[2], "after");
  expect(res.dropAllowed, "the bar must accept a reorder drop").toBe(true);
  await expect
    .poll(() => tabLabels(page), { timeout: 15_000 })
    .toEqual([after[0], after[2], after[1], ...after.slice(3)]);
  await page.unroute("**/v1/ReorderTab");
  expect(reorderBody.tab_id, "a reorder must carry the MOVED tab's stable id").toBe(moverId);
  expect(reorderBody.tab_name, "…alongside the name fallback").toBe(after[1]);
  expect(reorderBody.new_index, "the wire field is new_index, read in the FINAL roster").toBe(2);

  // --- close (#1971) ---
  // The verb that needs the id most: rename and reorder misroute into a wrong label or
  // a wrong slot, both undoable, while close kills the tab's tmux session and whatever
  // was running in it. The daemon reissues a freed name to the next tab that asks for
  // one, so a name-keyed close racing another window's close+create destroys a tab this
  // user never addressed.
  const beforeClose = await tabLabels(page);
  const doomed = beforeClose[1];
  const doomedId = await realTabId(doomed);
  expect(doomedId, "the tab being closed must have a stable id — otherwise this proves nothing").not.toBe("");
  let closeBody: Record<string, unknown> = {};
  await page.route("**/v1/CloseTab", async (route) => {
    closeBody = route.request().postDataJSON() as Record<string, unknown>;
    await route.continue(); // the REAL daemon must resolve the id, not just receive it
  });
  await tabByLabel(page, doomed).locator(".af-tab-close").click();
  await page.getByRole("button", { name: "Delete tab", exact: true }).click();
  // It really closed — and only it. A close that resolved the wrong tab would still
  // shrink the bar by one, so assert the surviving ROSTER, not just the count.
  await expect
    .poll(() => tabLabels(page), { timeout: 15_000 })
    .toEqual(beforeClose.filter((l) => l !== doomed));
  await page.unroute("**/v1/CloseTab");
  expect(closeBody.tab_id, "a close must carry the CLOSED tab's stable id").toBe(doomedId);
  expect(closeBody.tab_name, "…alongside the name fallback").toBe(doomed);
});

// ---- Mobile / narrow-viewport pass ------------------------------------------
//
// Sachin's ask: the web UI must be USABLE on a phone — below ~768px the session rail
// auto-collapses to an off-canvas drawer so the terminal gets the full width, a
// hamburger slides it back over as an overlay, and picking a session folds it shut. And
// the classic mobile bug — one overflowing element scrolling the whole page sideways —
// must never happen at a phone or small-tablet width.
//
// These drive a REAL headless Chromium at fixed viewport sizes, each in its OWN context
// so the emulated viewport + fresh localStorage never leak into the shared desktop
// `page` the rest of the file uses. They are the responsive-layout gate: the CSS is
// @media-driven, so only a real sized viewport proves the breakpoint actually engages.

/** Opens the app in a fresh context at the given viewport and waits for the tokenless
 *  shell + a populated rail. Rail rows exist in the DOM even while the mobile drawer is
 *  collapsed (visibility:hidden), so this readiness signal is viewport-agnostic — it
 *  works at a phone width and a desktop width alike. */
async function openAt(browser: Browser, width: number, height: number): Promise<{ ctx: BrowserContext; p: Page }> {
  const ctx = await browser.newContext({ viewport: { width, height } });
  const p = await ctx.newPage();
  await openTokenless(p);
  return { ctx, p };
}

/** The page's horizontal overflow past the viewport, in px — the number that must stay
 *  ≤ 0 (a hair of sub-pixel tolerance) or the page scrolls sideways. */
async function horizontalOverflow(p: Page): Promise<number> {
  return p.evaluate(() => {
    const de = document.documentElement;
    return Math.max(de.scrollWidth, document.body.scrollWidth) - window.innerWidth;
  });
}

/** One rendered frame must follow any viewport change: ResizeObserver delivery,
 *  matchMedia change events, and xterm's rAF row renderer all go silent with the
 *  same compositor stall, so every paint-gated predicate after `setViewportSize`
 *  would otherwise die on an opaque timeout on the wrong assertion — exactly what
 *  the 15s row-count timeout in run 41592002500 was (#6215). A stalled browser
 *  still answers `evaluate`, so a single armed rAF plus a plain property read is
 *  enough to name the real fault: no frame, not no refit. */
async function awaitFrame(p: Page, note: string): Promise<void> {
  await p.evaluate(() => {
    const w = window as unknown as { __afFrame?: number };
    w.__afFrame = 0;
    requestAnimationFrame((t) => {
      w.__afFrame = t;
    });
  });
  await expect
    .poll(() => p.evaluate(() => (window as unknown as { __afFrame?: number }).__afFrame ?? 0), {
      message: `browser produced no frame after ${note} — the compositor stalled (see #6215)`,
      timeout: 10_000,
    })
    .toBeGreaterThan(0);
}

/** Waits on the browser's own drawer/descendant animation timeline, then captures the
 *  CURRENT row and all relevant geometry in one page task. Live session events rebuild
 *  the rail with replaceChildren(); resolving action locators and later measuring a row
 *  in separate browser calls can otherwise inspect different row generations. */
async function settledMobileDrawerGeometry(p: Page, title: string) {
  return p.locator(".af-rail").evaluate(async (rail, expectedTitle) => {
    const describeAnimation = (animation: Animation) => {
      const target = animation.effect instanceof KeyframeEffect ? animation.effect.target : null;
      return {
        target: target instanceof Element ? target.getAttribute("class") : null,
        playState: animation.playState,
      };
    };
    // The working spinner and attention blink repeat forever and never finish.
    const animations = rail
      .getAnimations({ subtree: true })
      .filter((animation) => animation.effect?.getComputedTiming().iterations !== Infinity);
    const waitedAnimations = animations.map(describeAnimation);
    await Promise.allSettled(animations.map((animation) => animation.finished));
    await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()));

    const rect = (el: Element) => {
      const box = el.getBoundingClientRect();
      return {
        x: box.x,
        y: box.y,
        width: box.width,
        height: box.height,
        right: box.right,
        bottom: box.bottom,
      };
    };
    const app = rail.closest(".af-app");
    const toggle = app?.querySelector(".af-nav-toggle");
    const rows = Array.from(rail.querySelectorAll<HTMLElement>(".af-row"));
    const matches = rows.filter((candidate) => candidate.textContent?.includes(expectedTitle));
    const selected = matches[0] ?? null;
    const main = selected?.querySelector<HTMLElement>(".af-row-main") ?? null;
    const actions = selected?.querySelector<HTMLElement>(".af-row-actions") ?? null;
    const railStyle = getComputedStyle(rail);

    return {
      appOpen: app?.classList.contains("af-nav-open") ?? false,
      toggleExpanded: toggle?.getAttribute("aria-expanded") ?? null,
      waitedAnimations,
      remainingAnimations: rail
        .getAnimations({ subtree: true })
        .filter((animation) => animation.effect?.getComputedTiming().iterations !== Infinity)
        .map(describeAnimation),
      rail: {
        connected: rail.isConnected,
        rect: rect(rail),
        display: railStyle.display,
        visibility: railStyle.visibility,
        transform: railStyle.transform,
      },
      rows: rows.map((candidate) => ({
        connected: candidate.isConnected,
        text: candidate.textContent,
        rect: rect(candidate),
      })),
      targetMatches: matches.length,
      target:
        selected && main && actions
          ? {
              connected: selected.isConnected,
              rect: rect(selected),
              main: rect(main),
              actions: rect(actions),
              actionStyle: {
                display: getComputedStyle(actions).display,
                opacity: getComputedStyle(actions).opacity,
                visibility: getComputedStyle(actions).visibility,
              },
              buttons: Array.from(actions.querySelectorAll<HTMLButtonElement>("button")).filter((button) => button.getClientRects().length > 0).map((button) => ({
                label: button.getAttribute("aria-label"),
                rect: rect(button),
              })),
              actionsInside: actions.getBoundingClientRect().right <= selected.getBoundingClientRect().right + 1,
              overflow: selected.scrollWidth - selected.clientWidth,
            }
          : null,
    };
  }, title);
}

test("#3981 mobile: session-first budget and drawer navigation survive viewport changes", REAL_FIXTURE, async ({
  browser,
}) => {
  for (const width of [360, 390, 430]) {
    await test.step(`${width}px`, async () => {
      const height = 812;
      const { ctx, p } = await openAt(browser, width, height);
      try {
        const app = p.locator(".af-app");
        const toggle = p.locator(".af-nav-toggle");
        const rail = p.locator(".af-rail");
        const viewNav = p.locator(".af-viewnav");
        const project = p.locator(".af-project-switch");
        const more = p.locator(".af-appbar-more");

        await toggle.click();
        await expect(app).toHaveClass(/af-nav-open/);
        await row(p, SESSION_ORDER).click();
        await expect(app).not.toHaveClass(/af-nav-open/);
        await expect(p.locator(".af-main.af-main-term")).toBeVisible();
        await expect(p.locator(".af-term-title"), "the title identifies the focused session").toBeVisible();
        await expect(viewNav, "navigation is in the session disclosure").toBeHidden();
        await expect(project).toBeHidden();
        await expect(more, "navigation remains visible with a focused session").toBeVisible();

        const geometry = () =>
          p.evaluate(() => {
            const rect = (selector: string) => {
              const box = document.querySelector(selector)!.getBoundingClientRect();
              return {
                x: box.x,
                y: box.y,
                width: box.width,
                height: box.height,
                right: box.right,
                bottom: box.bottom,
                centerY: box.top + box.height / 2,
              };
            };
            return {
              app: rect(".af-app"),
              toggle: rect(".af-nav-toggle"),
              head: rect(".af-term-head"),
              tabs: rect(".af-tabbar"),
              host: rect(".af-term-host"),
            };
          });
        const closed = await geometry();
        expect(closed.host.y - closed.app.y).toBeLessThanOrEqual(50);
        expect(closed.head.height).toBe(0);
        await expect.poll(() => p.locator(".af-pane-host .xterm").first().evaluate(el => el.getBoundingClientRect().height / visualViewport!.height)).toBeGreaterThanOrEqual(0.85);

        // The drawer overlays the pane without changing its usable rectangle.
        await toggle.click();
        await expect(app).toHaveClass(/af-nav-open/);
        await expect(rail).toBeVisible();
        await expect(app).toHaveClass(/af-session-first/);
        await expect(viewNav).toBeHidden();
        await expect(project).toBeHidden();
        await expect(more).toBeVisible();
        const opened = await geometry();
        expect(opened.host, "opening the overlay must not resize or displace the pane").toEqual(closed.host);

        // The single disclosure reaches view switching even with the drawer open.
        await more.click();
        await viewNav.getByRole("tab", { name: "Tasks", exact: true }).click();
        await expect(app).not.toHaveClass(/af-nav-open/);
        await expect(p.locator(".af-tasks")).toBeVisible();
        await p.getByRole("tab", { name: "Sessions", exact: true }).click();
        await expect(p.locator(".af-main.af-main-term")).toBeVisible();
        await expect(viewNav).toBeHidden();

        // Outside tap is the other drawer exit. Aim at the scrim's exposed right
        // edge because the left portion is intentionally covered by the rail.
        await toggle.click();
        await expect(app).toHaveClass(/af-nav-open/);
        const scrim = p.locator(".af-nav-scrim");
        const scrimBox = await scrim.boundingBox();
        expect(scrimBox, "the open drawer exposes an outside-tap surface").not.toBeNull();
        await scrim.click({ position: { x: scrimBox!.width - 4, y: scrimBox!.height / 2 } });
        await expect(app).not.toHaveClass(/af-nav-open/);

        // Switch to a real process terminal from the strip, then change the usable
        // height. ResizeObserver owns orientation/viewport changes; the row count is
        // the product signal that FitAddon actually consumed the new geometry.
        await more.click();
        const processTab = p.locator('.af-tabbar .af-tab:has([data-icon="terminal"])').first();
        await expect(processTab, "the seeded session keeps a real terminal tab for the mobile strip").toBeVisible();
        await processTab.click();
        await expect(processTab).toHaveClass(/af-tab-active/);
        const rows = () => p.locator(".af-term-host .xterm-rows > div").count();
        await expect.poll(rows, { message: "the selected mobile tab has fitted terminal rows" }).toBeGreaterThan(0);
        const beforeResizeRows = await rows();
        await p.setViewportSize({ width, height: height + 120 });
        await awaitFrame(p, `the ${width}px viewport growing to height ${height + 120}`);
        await expect(p.locator(".af-app")).toHaveClass(/af-session-first/);
        await expect
          .poll(rows, { message: "a taller mobile viewport refits the active terminal without manual recovery" })
          .toBeGreaterThan(beforeResizeRows);
        expect(await horizontalOverflow(p), "the phone shell never widens the page").toBeLessThanOrEqual(1);
      } finally {
        await ctx.close();
      }
    });
  }
});

test("mobile (375px): the rail auto-collapses to a drawer; the hamburger reveals it as an overlay and picking a session folds it shut", REAL_FIXTURE, async ({
  browser,
}) => {
  const { ctx, p } = await openAt(browser, 375, 667);
  const app = p.locator(".af-app");
  const rail = p.locator(".af-rail");
  const toggle = p.locator(".af-nav-toggle");

  // Collapsed by default: the hamburger is offered, the rail is off-canvas (not
  // visible), and the terminal/main pane owns the full width.
  await expect(toggle).toBeVisible();
  await expect(rail).not.toBeVisible();
  await expect(app).not.toHaveClass(/af-nav-open/);
  const widths = () =>
    p.evaluate(() => ({
      app: document.querySelector(".af-app")!.getBoundingClientRect().width,
      main: document.querySelector(".af-main")!.getBoundingClientRect().width,
    }));
  let w = await widths();
  expect(w.main, "the main pane fills the width while the rail is collapsed").toBeGreaterThan(w.app - 2);

  // The hamburger slides the drawer in. It overlays the terminal (the main pane keeps
  // its full width underneath) rather than reflowing it, and it sits within the viewport
  // without covering the whole screen.
  await toggle.click();
  await expect(app).toHaveClass(/af-nav-open/);
  await expect(rail).toBeVisible();
  // Poll the settled position: the drawer slides in over ~0.22s, so a boundingBox read
  // the instant it turns visible catches it mid-transform. Poll until its left edge
  // reaches the viewport.
  await expect
    .poll(async () => (await rail.boundingBox())?.x ?? -9999, {
      message: "the open drawer slides fully into the viewport",
    })
    .toBeGreaterThanOrEqual(-1);
  const railBox = await rail.boundingBox();
  expect(railBox!.width, "the drawer does not swallow the whole screen").toBeLessThan(375);
  w = await widths();
  expect(w.main, "opening the drawer overlays — it does not shrink the terminal").toBeGreaterThan(w.app - 2);

  // Picking a session closes the drawer and reveals that session's terminal.
  await p.locator(".af-rail-list .af-row", { hasText: SESSION_A }).click();
  await expect(app).not.toHaveClass(/af-nav-open/);
  await expect(rail).not.toBeVisible();
  await expect(p.locator(".af-main.af-main-term")).toBeVisible();

  // Re-open the narrow drawer with a selection: both quiet glyphs fit inside the row
  // without squeezing its title away or widening the page.
  //
  // Controlled regression for #2331: browser/daemon load can leave a descendant's
  // layout work behind the drawer's immediate visibility flip. Hold the flexible cell
  // at zero basis on the browser animation timeline. The old visibility-only check
  // deterministically read it mid-animation; the settled snapshot below waits on the
  // actual work rather than sleeping or retrying the assertion.
  await row(p, SESSION_A).evaluate((el) => {
    const main = el.querySelector<HTMLElement>(".af-row-main")!;
    main.animate(
      [
        { flexBasis: "0px", flexGrow: "0" },
        { flexBasis: "0px", flexGrow: "1" },
      ],
      { duration: 1_000, easing: "steps(1, end)" },
    );
  });
  await toggle.click();
  const fit = await settledMobileDrawerGeometry(p, SESSION_A);
  const diagnostic = `settled mobile drawer geometry:\n${JSON.stringify(fit, null, 2)}`;
  expect(fit.appOpen, diagnostic).toBe(true);
  expect(fit.toggleExpanded, diagnostic).toBe("true");
  expect(fit.remainingAnimations.filter((animation) => animation.playState !== "finished"), diagnostic).toEqual([]);
  expect(fit.rail.connected, diagnostic).toBe(true);
  expect(fit.rail.visibility, diagnostic).toBe("visible");
  expect(fit.rail.rect.x, diagnostic).toBeGreaterThanOrEqual(-1);
  expect(fit.targetMatches, diagnostic).toBe(1);
  expect(fit.target, diagnostic).not.toBeNull();
  if (!fit.target) throw new Error(diagnostic);
  expect(
    fit.target.buttons.map((button) => button.label),
    diagnostic,
  ).toEqual([`Actions for ${SESSION_A}`]);
  expect(fit.target.buttons.every((button) => button.rect.width > 0 && button.rect.height > 0), diagnostic).toBe(true);
  expect(fit.target.actionStyle, diagnostic).toMatchObject({ display: "flex", opacity: "1", visibility: "visible" });
  expect(fit.target.main.width, diagnostic).toBeGreaterThan(80);
  expect(fit.target.actionsInside, diagnostic).toBe(true);
  expect(fit.target.overflow, diagnostic).toBeLessThanOrEqual(1);

  await ctx.close();
});

test("#2226 mobile (375px): drawer dismissal follows action intent, not click propagation", REAL_FIXTURE, async ({ browser }) => {
  const { ctx, p } = await openAt(browser, 375, 667);
  const app = p.locator(".af-app");
  const rail = p.locator(".af-rail");
  const toggle = p.locator(".af-nav-toggle");
  const modal = p.locator(".af-modal-card");
  const lifecyclePosts: string[] = [];
  p.on("request", (request) => {
    if (/\/v1\/(?:KillSession|ArchiveSession|RestoreSession)$/.test(request.url())) {
      lifecyclePosts.push(request.url());
    }
  });

  const openDrawer = async () => {
    await toggle.click();
    await expect(app).toHaveClass(/af-nav-open/);
    await expect(rail).toBeVisible();
  };
  const expectDrawerClosed = async () => {
    await expect(app).not.toHaveClass(/af-nav-open/);
    await expect(rail).not.toBeVisible();
  };

  // Create lives in the rail HEAD, outside the old delegated list handler. Opening
  // its form is a leave-the-rail action: fold the drawer first so the form can take
  // focus instead of sitting under the overlay.
  await openDrawer();
  await p.locator(".af-rail-new").click();
  await expectDrawerClosed();
  await expect(modal).toBeVisible();
  const modalLayer = await p.evaluate(() => {
    const appbar = document.querySelector(".af-appbar")!;
    const host = document.querySelector(".af-modal-host")!;
    const covered = [".af-project-switch", ".af-appbar-more"].map((selector) => {
      const box = document.querySelector(selector)!.getBoundingClientRect();
      const hit = document.elementFromPoint(box.left + box.width / 2, box.top + box.height / 2);
      return hit?.closest(".af-modal-backdrop") !== null;
    });
    return {
      appbarZ: Number.parseInt(getComputedStyle(appbar).zIndex, 10),
      modalZ: Number.parseInt(getComputedStyle(host).zIndex, 10),
      covered,
    };
  });
  expect(modalLayer.modalZ, "aria-modal content owns the top interaction layer").toBeGreaterThan(modalLayer.appbarZ);
  expect(modalLayer.covered, "the modal backdrop blocks every appbar action").toEqual([true, true]);
  const titleInput = modal.locator('input[aria-label="Session title"]');
  await titleInput.click();
  await expect(titleInput).toBeFocused();
  await modal.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(modal).toBeHidden();

  // Selecting a row leaves the rail for its terminal. This used to pass only because
  // its click happened to bubble to railList; the same action must stay explicit.
  await openDrawer();
  await row(p, SESSION_A).click();
  await expectDrawerClosed();
  await expect(p.locator(".af-main.af-main-term")).toBeVisible();

  // Row actions MUST keep stopPropagation (otherwise they also select the row), so
  // Delete session and Archive have to dismiss by intent before opening their own confirms.
  await openDrawer();
  await clickRailAction(p, SESSION_A, "Delete session");
  await expectDrawerClosed();
  await expect(modal).toContainText(`Delete session ${SESSION_A}?`);
  await modal.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(modal).toBeHidden();
  expect(lifecyclePosts, "cancelling Delete session must not post a lifecycle mutation").toEqual([]);
  await expect(row(p, SESSION_A)).toHaveCount(1);

  await openDrawer();
  await clickRailAction(p, SESSION_A, "Archive session");
  await expectDrawerClosed();
  await expect(modal).toContainText(`Archive ${SESSION_A}?`);
  await modal.getByRole("button", { name: "Cancel", exact: true }).click();
  await expect(modal).toBeHidden();
  expect(lifecyclePosts, "cancelling Archive must not post a lifecycle mutation").toEqual([]);
  await expect(row(p, SESSION_A)).toHaveCount(1);

  // Filtering is a stay-in-the-rail action. Both opening the filter and toggling the
  // archived projection keep the drawer and menu open so several states can be set.
  await openDrawer();
  await p.locator(".af-rail-filter").click();
  await expect(p.locator(".af-filter-menu")).toBeVisible();
  await expect(app).toHaveClass(/af-nav-open/);
  await filterItem(p, "archived").click();
  await expect(filterItem(p, "archived")).toHaveAttribute("aria-checked", "true");
  await expect(p.locator(".af-filter-menu")).toBeVisible();
  await expect(app).toHaveClass(/af-nav-open/);

  // Restore is the archived row's version of the same lifecycle action. On touch,
  // an unselected row has no hover reveal: select the now-visible archived row,
  // let that navigation close the drawer, then reopen it so the selected-row action
  // is exposed. This is the real phone path pinned by #2223's reveal model.
  await expect(row(p, SESSION_B)).toHaveClass(/af-row-archived/);
  await row(p, SESSION_B).click();
  await expectDrawerClosed();
  await expect(row(p, SESSION_B)).toHaveClass(/af-row-selected/);
  await openDrawer();
  await openRailActions(p, SESSION_B);
  // Observe immediate local restore intent without changing the shared archived
  // fixture; the earlier restore round-trip test exercises the real daemon.
  await p.route("**/v1/RestoreSession", route => route.fulfill({ json: { data: {} } }));
  const restore = railAction(p, SESSION_B, "Restore session");
  await expect(restore).toBeVisible();
  await restore.click();
  await expectDrawerClosed();
  await expect.poll(() => ({
    count: lifecyclePosts.length,
    isRestore: /\/v1\/RestoreSession$/.test(lifecyclePosts[0] ?? ""),
  })).toEqual({ count: 1, isRestore: true });
  await expect(modal).toBeHidden();

  // The escape hatch remains location-based by design: the scrim's action IS drawer
  // dismissal. Tap its exposed right edge (the left side sits behind the drawer).
  await openDrawer();
  const scrim = p.locator(".af-nav-scrim");
  const scrimBox = await scrim.boundingBox();
  expect(scrimBox, "the open mobile drawer exposes a scrim").not.toBeNull();
  await scrim.click({ position: { x: scrimBox!.width - 5, y: scrimBox!.height / 2 } });
  await expectDrawerClosed();

  await ctx.close();
});

test("#2227 mobile appbar: project context wins scarce width at 320px and 375px", async ({ browser }, testInfo) => {
  const LONG_PROJECT = "project-with-a-deliberately-long-distinguishing-name";
  const LONG_ROOT = `/work/${LONG_PROJECT}`;

  for (const width of [320, 375]) {
    for (const theme of ["light", "dark"] as const) {
      await test.step(`${width}px · ${theme}`, async () => {
        const ctx = await browser.newContext({ viewport: { width, height: 812 } });
        await ctx.addInitScript(
          ({ root, savedTheme }) => {
            localStorage.setItem("af-project", root);
            localStorage.setItem("af-theme", savedTheme);
          },
          { root: LONG_ROOT, savedTheme: theme },
        );
        const p = await ctx.newPage();
        await p.route("**/v1/Snapshot", async (route) => {
          const resp = await route.fetch();
          const body = await resp.json();
          const snap = body?.data as { instances?: Array<Record<string, unknown> & { title: string }> };
          const list = snap?.instances ?? [];
          const proto = { ...(list.find((s) => s.title === SESSION_A) ?? {}) };
          list.push({
            ...proto,
            id: `synth-mobile-appbar-${width}-${theme}`,
            title: `mobile-appbar-${width}-${theme}`,
            branch: `mobile-appbar-${width}-${theme}`,
            liveness: 2,
            in_flight_op: 0,
            lifecycle_action: "archive",
            worktree: { ...(proto.worktree as Record<string, unknown>), repo_path: LONG_ROOT },
          });
          if (snap) {
            snap.instances = list;
          }
          await route.fulfill({ status: resp.status(), contentType: "application/json", body: JSON.stringify(body) });
        });
        await p.goto("/");
        await expect(p.locator(".af-app")).toBeVisible();
        await expect(p.locator(".af-project-switch-name")).toHaveText(LONG_PROJECT);
        await expect(p.locator("html")).toHaveAttribute("data-theme", theme);

        const brand = p.locator(".af-brand");
        const toggle = p.locator(".af-nav-toggle");
        const project = p.locator(".af-project-switch");
        const projectName = p.locator(".af-project-switch-name");
        const more = p.locator(".af-appbar-more");
        const tools = p.locator(".af-appbar-tools");
        const viewTabs = p.locator(".af-viewtab");
        await expect(brand, "decoration yields before project context").toBeHidden();
        await expect(toggle).toBeVisible();
        await expect(project).toBeVisible();
        await expect(more, "an empty More menu is not offered").toBeHidden();
        await expect(tools).toBeHidden();

        const primary = await p.evaluate(() => {
          const rect = (selector: string) => {
            const box = document.querySelector(selector)!.getBoundingClientRect();
            return { left: box.left, right: box.right, top: box.top, height: box.height, width: box.width };
          };
          return {
            toggle: rect(".af-nav-toggle"),
            views: rect(".af-viewnav"),
            project: rect(".af-project-switch"),
          };
        });
        for (const [name, box] of Object.entries(primary)) {
          expect(box.left, `${name} starts inside ${width}px`).toBeGreaterThanOrEqual(0);
          expect(box.right, `${name} ends inside ${width}px`).toBeLessThanOrEqual(width);
          expect(box.height, `${name} keeps a comfortable tap height`).toBeGreaterThanOrEqual(44);
        }
        expect(primary.project.width, "project context owns nearly the whole second row").toBeGreaterThan(200);
        expect(Math.abs(primary.toggle.top - primary.views.top), "top-level navigation shares one top edge").toBeLessThanOrEqual(1);
        expect(primary.project.top, "the project row follows the top-level navigation row").toBeGreaterThan(
          primary.toggle.top + primary.toggle.height,
        );

        // Visual and focus order must agree at the responsive breakpoint. Positive
        // tabindex or CSS-only reordering would still leave assistive technology
        // jumping between rows, so walk the native DOM sequence end to end.
        await toggle.focus();
        for (let i = 0; i < (await viewTabs.count()); i++) {
          await p.keyboard.press("Tab");
          await expect(viewTabs.nth(i), `view tab ${i + 1} follows the drawer toggle`).toBeFocused();
        }
        await p.keyboard.press("Tab");
        await expect(project, "project follows the view row in DOM and pixels").toBeFocused();

        const truncation = await projectName.evaluate((el) => {
          const css = getComputedStyle(el);
          return {
            clientWidth: el.clientWidth,
            scrollWidth: el.scrollWidth,
            overflow: css.overflow,
            textOverflow: css.textOverflow,
            whiteSpace: css.whiteSpace,
          };
        });
        expect(truncation.scrollWidth, "the long name genuinely exceeds its visible slot").toBeGreaterThan(
          truncation.clientWidth,
        );
        expect(truncation).toMatchObject({ overflow: "hidden", textOverflow: "ellipsis", whiteSpace: "nowrap" });
        expect(await horizontalOverflow(p), "the closed drawer never widens the page").toBeLessThanOrEqual(1);

        // The project popover itself must remain inside the phone and offer several
        // projects. Clicking the current long-name item proves it is hit-testable.
        await project.click();
        const projectMenu = p.locator(".af-project-menu");
        await expect(projectMenu).toBeVisible();
        expect(
          await projectMenu.locator(".af-project-item").count(),
          "the phone menu keeps several projects operable",
        ).toBeGreaterThanOrEqual(3);
        const menuBox = await projectMenu.boundingBox();
        expect(menuBox, "project menu has phone geometry").not.toBeNull();
        expect(menuBox!.x).toBeGreaterThanOrEqual(0);
        expect(menuBox!.x + menuBox!.width).toBeLessThanOrEqual(width);

        await projectItem(p, LONG_PROJECT).click();
        await expect(projectMenu).toBeHidden();

        await testInfo.attach(`2227-${width}-${theme}-drawer-closed`, {
          body: await p.screenshot(),
          contentType: "image/png",
        });

        // Opening the drawer must not reflow the bar, and its z-index must not cover
        // the project menu: selecting the same project while open proves both.
        await toggle.click();
        await expect(p.locator(".af-app")).toHaveClass(/af-nav-open/);
        const openProjectBox = await project.boundingBox();
        expect(openProjectBox, "drawer-open project switch has geometry").not.toBeNull();
        expect(openProjectBox!.x).toBeCloseTo(primary.project.left, 0);
        expect(openProjectBox!.width).toBeCloseTo(primary.project.width, 0);
        await project.click();
        await expect(projectMenu).toBeVisible();
        await projectItem(p, LONG_PROJECT).click();
        await expect(projectMenu).toBeHidden();
        expect(await horizontalOverflow(p), "the open drawer never widens the page").toBeLessThanOrEqual(1);

        await testInfo.attach(`2227-${width}-${theme}-drawer-open`, {
          body: await p.screenshot(),
          contentType: "image/png",
        });
        await stopPolledRoutes(ctx);
        await ctx.close();
      });
    }
  }
});

for (const width of [375, 768]) {
  test(`mobile (${width}px): the page never scrolls sideways, drawer closed or open`, REAL_FIXTURE, async ({ browser }) => {
    const { ctx, p } = await openAt(browser, width, 812);

    expect(await horizontalOverflow(p), "the page must not scroll sideways with the drawer closed").toBeLessThanOrEqual(
      1,
    );

    // Open the drawer and re-check: an off-canvas layer that widened the page would show
    // up here.
    await p.locator(".af-nav-toggle").click();
    await expect(p.locator(".af-app")).toHaveClass(/af-nav-open/);
    expect(await horizontalOverflow(p), "…nor with the drawer slid open").toBeLessThanOrEqual(1);

    await ctx.close();
  });
}

test("desktop (1280px): the mobile drawer never engages — the rail stays in view and the hamburger is hidden", REAL_FIXTURE, async ({
  browser,
}) => {
  // The desktop guard: the responsive rules are scoped to a @media (max-width: 768px)
  // block, so above it the layout must be exactly as it was — rail in the flow, no
  // hamburger. This is the "don't regress desktop" assertion.
  const { ctx, p } = await openAt(browser, 1280, 800);
  await expect(p.locator(".af-rail")).toBeVisible();
  await expect(p.locator(".af-nav-toggle")).toBeHidden();
  await expect(p.locator(".af-brand")).toBeVisible();
  await expect(p.locator(".af-appbar-more")).toBeHidden();
  await expect(p.locator(".af-appbar-tools")).toBeAttached();
  await expect(p.locator(".af-app")).not.toHaveClass(/af-nav-open/);
  await ctx.close();
});


test("#3981: a split terminal fills the phone and restores both panes on desktop", REAL_FIXTURE, async ({ browser }) => {
  const { ctx, p } = await openAt(browser, 1280, 812);
  try {
    await row(p, SESSION_ORDER).click();
    const tabs = p.locator(".af-tabbar .af-tab");
    await tabs.nth(1).click();
    await dragTabToPane(p, "Agent", "bottom");
    await expect(p.locator(".af-pane")).toHaveCount(2);
    for (const width of [360, 390, 430]) {
      await p.setViewportSize({ width, height: 812 });
      await awaitFrame(p, `the ${width}px viewport change`);
      await expect(p.locator(".af-app")).toHaveClass(/af-session-first/);
      await expect(p.locator(".af-pane:visible")).toHaveCount(1);
      await expect(p.locator(".af-pane-head:visible")).toHaveCount(0);
      await expect.poll(() => p.locator(".af-pane-focused .xterm").evaluate(el => el.getBoundingClientRect().height / visualViewport!.height)).toBeGreaterThanOrEqual(0.85);
    }
    await p.setViewportSize({ width: 1280, height: 812 });
    await awaitFrame(p, "the desktop viewport change");
    await expect(p.locator(".af-app")).not.toHaveClass(/af-session-first/);
    await expect(p.locator(".af-pane:visible")).toHaveCount(2);
    await p.setViewportSize({ width: 360, height: 812 });
    await awaitFrame(p, "the 360px viewport change");
    await expect(p.locator(".af-app")).toHaveClass(/af-session-first/);
    await openSessionActions(p);
    await p.getByRole("button", { name: "Hide pane", exact: true }).click();
    await expect(p.locator(".af-pane")).toHaveCount(1);
  } finally { await ctx.close(); }
});

for (const external of [true, false]) {
  test(`project deletion discloses in-place teardown: ${external}`, async ({ browser }) => {
    const ctx = await browser.newContext();
    try {
      const p = await ctx.newPage();
      await p.routeWebSocket(url => url.pathname === "/v1/events", () => {});
      await p.route("**/v1/Snapshot", async route => {
        const response = await route.fetch();
        const body = await response.json();
        for (const session of body.data.instances) {
          if (session.worktree) session.worktree.external_worktree = external;
        }
        await route.fulfill({ json: body });
      });
      await openTokenless(p);
      await p.locator(".af-project-switch").click();
      await p.locator(".af-project-menu .af-project-delete").click();
      const modal = p.getByRole("dialog");
      if (external) {
        await expect(modal).toContainText("ended permanently and cannot be restored");
        await expect(modal).not.toContainText("restore sessions anytime");
      } else {
        await expect(modal).toContainText("restore sessions anytime");
        await expect(modal).not.toContainText("ended permanently");
      }
      await modal.getByRole("button", { name: "Cancel", exact: true }).click();
    } finally {
      await stopPolledRoutes(ctx);
      await ctx.close();
    }
  });
}

test("320px focused keybar keeps its last button inside the viewport", async ({ browser }) => {
  const ctx = await browser.newContext();
  try {
    const p = await ctx.newPage();
    await openTokenless(p);
    await row(p, SESSION_A).click();
    await p.setViewportSize({ width: 320, height: 812 });
    await awaitFrame(p, "the 320px viewport change");
    await p.locator(".af-pane-host .xterm").first().click();
    const arrows = p.locator(".af-terminal-keybar:visible").getByRole("button", { name: "Arrows", exact: true });
    await expect(arrows).toBeVisible();
    expect(await arrows.evaluate(el => el.getBoundingClientRect().right <= innerWidth)).toBe(true);
  } finally {
    await ctx.close();
  }
});

for (const [external, branchCreated] of [[true, true], [false, false], [false, true], [false, undefined]]) {
  test(`session deletion ownership disclosure: external=${external}, branchCreated=${branchCreated}`, async ({ browser }) => {
    const ctx = await browser.newContext();
    try {
      const p = await ctx.newPage();
      await p.routeWebSocket(url => url.pathname === "/v1/events", () => {});
      await p.route("**/v1/Snapshot", async route => {
        const response = await route.fetch();
        const body = await response.json();
        for (const session of body.data.instances) {
          if (session.worktree) {
            session.worktree.external_worktree = external;
            session.worktree.branch_created_by_us = branchCreated;
          }
        }
        await route.fulfill({ json: body });
      });
      await openTokenless(p);
      const target = row(p, SESSION_A);
      await target.hover();
      await target.getByRole("button", { name: /^Actions for / }).click();
      await target.getByRole("button", { name: /^Delete session / }).click();
      const modal = p.getByRole("dialog");
      if (external) {
        await expect(modal).toContainText("session record and runtime");
        await expect(modal).toContainText("checkout and branch stay");
        await expect(modal).not.toContainText("Archive");
        await expect(modal).not.toContainText("are lost");
      } else if (!branchCreated) {
        await expect(modal).toContainText("worktree");
        await expect(modal).toContainText("branch and its commits stay");
        await expect(modal).toContainText("Uncommitted changes are lost");
        await expect(modal).not.toContainText("unpushed commits are lost");
      } else {
        await expect(modal).toContainText("Uncommitted changes and unpushed commits are lost.");
        await expect(modal).toContainText("Archive to keep them.");
      }
      await modal.getByRole("button", { name: "Cancel", exact: true }).click();
    } finally {
      await stopPolledRoutes(ctx);
      await ctx.close();
    }
  });
}
