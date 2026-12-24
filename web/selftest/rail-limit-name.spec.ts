import { expect, test, type Page } from "@playwright/test";
import { Liveness, type SessionData } from "../src/types.js";

// #8712: a limited row's "[limit] resets …" badge must not push the session's
// name out of a narrow rail. The name keeps its share (all of it when short);
// the reset time gives way first, then the badge text. The check measures where
// the name's own glyphs land, so it holds whatever the row's markup is.

const NAMES = ["fix-auth-bug", "fix-login-page"];

async function seed(page: Page) {
  const response = await page.request.post("/v1/Snapshot", { data: { repo_id: "" } });
  expect(response.ok()).toBe(true);
  const original = await response.json();
  const sessions = original.data.instances as SessionData[];
  const a = sessions.find(s => s.title === (process.env.AF_WEB_SESSION_A ?? "probe-a"));
  const b = sessions.find(s => s.title === (process.env.AF_WEB_SESSION_B ?? "probe-b"));
  expect(a?.id).toBeTruthy();
  expect(b?.id).toBeTruthy();
  // A reset on another day gives the longest badge: "[limit] resets Mon D h:mmpm ".
  const reset = new Date(Date.now() + 36 * 3600_000);
  reset.setMinutes(4);
  const limited = (s: SessionData, title: string, created: string): SessionData => ({
    ...s,
    title,
    created_at: created,
    liveness: Liveness.LimitReached,
    limit_reset_at: reset.toISOString(),
  });
  const instances = [limited(a!, NAMES[0], "2000-01-01T00:00:00Z"), limited(b!, NAMES[1], "2001-01-01T00:00:00Z")];
  await page.route("**/v1/Snapshot", route =>
    route.fulfill({ json: { ...original, data: { ...original.data, instances } } }));
  // Freeze daemon churn: the rail must show exactly the projection above.
  await page.routeWebSocket(url => url.pathname === "/v1/events", () => {});
  return a!.id!;
}

/** Per row: the title's plain text, the name, the name's full and visible
 *  widths, and the title's width. */
async function nameVisibility(page: Page) {
  return page.locator(".af-rail-list .af-row-title").evaluateAll((titles, names) =>
    titles.map(title => {
      const box = title.getBoundingClientRect();
      const text = title.textContent ?? "";
      const name = names.find(n => text.endsWith(n)) ?? "";
      const walker = document.createTreeWalker(title, NodeFilter.SHOW_TEXT);
      let node: Text | null = null;
      while (walker.nextNode()) {
        node = walker.currentNode as Text;
      }
      const range = document.createRange();
      const end = node?.data.trimEnd().length ?? 0;
      range.setStart(node!, end - name.length);
      range.setEnd(node!, end);
      const r = range.getBoundingClientRect();
      const visible = Math.max(0, Math.min(r.right, box.right) - Math.max(r.left, box.left));
      return { text, name, full: r.width, visible, title: box.width };
    }), NAMES);
}

/** The TUI's fitNameAndBadge rule: the whole name, or two thirds of the row. */
function expectNameShare(row: { name: string; full: number; visible: number; title: number }, where: string) {
  expect(row.full, `${row.name} rendered`).toBeGreaterThan(0);
  expect(row.visible, `${row.name} keeps its share on a ${where}`).toBeGreaterThanOrEqual(
    Math.min(row.full, (2 / 3) * row.title) - 4,
  );
}

for (const width of [200, 320, 480]) {
  test(`#8712 a limited row keeps its whole name on a ${width}px rail`, async ({ page }, testInfo) => {
    await page.setViewportSize({ width: 1280, height: 720 });
    const id = await seed(page);
    await page.addInitScript(w => {
      document.addEventListener("DOMContentLoaded", () => {
        const style = document.createElement("style");
        style.textContent = `.af-rail { width: ${w}px !important; flex-basis: ${w}px !important; }`;
        document.head.append(style);
      });
    }, width);
    await page.goto(`/#/session/${encodeURIComponent(id)}`);
    await page.locator("#app[data-af-resync-settled]").waitFor();
    await expect(page.locator(".af-rail-list .af-row")).toHaveCount(2);
    const rows = await nameVisibility(page);
    await page.locator(".af-rail").screenshot({ path: testInfo.outputPath(`rail-${width}.png`) });
    for (const row of rows) {
      // Plain text (search, the accessible name) still carries the whole badge.
      expect(row.text).toMatch(new RegExp(`^\\[limit\\] resets \\S+ \\d+ \\d+(:\\d\\d)?[ap]m ${row.name}$`));
      expectNameShare(row, `${width}px rail`);
    }
    // The badge text itself survives on an ordinary rail.
    if (width >= 320) {
      await expect(page.locator(".af-row-badge").first()).toBeVisible();
    }
  });
}

test("#8712 a limited row keeps its whole name on a phone", async ({ browser }, testInfo) => {
  const ctx = await browser.newContext({ viewport: { width: 320, height: 568 }, hasTouch: true, isMobile: true });
  const page = await ctx.newPage();
  try {
    const id = await seed(page);
    await page.goto(`/#/session/${encodeURIComponent(id)}`);
    await page.locator("#app[data-af-resync-settled]").waitFor();
    await page.getByRole("button", { name: /^Toggle sessions/ }).tap();
    await expect(page.locator(".af-rail-list .af-row").first()).toBeVisible();
    const rows = await nameVisibility(page);
    await page.screenshot({ path: testInfo.outputPath("rail-phone.png") });
    for (const row of rows) {
      expectNameShare(row, "phone");
    }
  } finally {
    await ctx.close();
  }
});
