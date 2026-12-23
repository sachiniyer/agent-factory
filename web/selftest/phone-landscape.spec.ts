import { expect, test, type Page } from "@playwright/test";

// #6406: a phone on its side (844x390, 667x375) got the desktop layout — the
// terminal had 64% of the height and there was no keybar — because the phone
// layout keyed on width alone. The phone rule is now touch plus a short
// viewport as well as narrow, so both orientations get the session-first
// layout, while tablets and short desktop windows keep the desktop one.

// A session of its own: the shared probes collect tabs from other specs, and a
// second tab adds the tab-strip row this measures without.
let id = "";
test.beforeAll(async ({ request }) => {
  const created = await (await request.post("/v1/CreateSession", { data: {
    repo_path: process.env.AF_MOCK_REPO, title_base: "probe-landscape",
  } })).json();
  expect(created.error).toBeFalsy();
  id = created.data.instance.id;
});
test.afterAll(async ({ request }) => {
  if (id) expect((await (await request.post("/v1/KillSession", { data: { id } })).json()).error).toBeFalsy();
});

/** The focused terminal's share of the visible height. */
function terminalShare(page: Page): Promise<number> {
  return page.locator(".af-pane-focused .xterm").evaluate((el) => el.getBoundingClientRect().height / visualViewport!.height);
}

const cases = [
  { name: "phone landscape 844x390", width: 844, height: 390, touch: true, phone: true },
  { name: "phone landscape 667x375", width: 667, height: 375, touch: true, phone: true },
  { name: "phone portrait 390x844", width: 390, height: 844, touch: true, phone: true },
  { name: "tablet portrait 820x1180", width: 820, height: 1180, touch: true, phone: false },
  { name: "tablet landscape 1180x820", width: 1180, height: 820, touch: true, phone: false },
  { name: "short desktop window 1280x400", width: 1280, height: 400, touch: false, phone: false },
];

for (const c of cases) {
  test(`#6406 ${c.name} gets the ${c.phone ? "phone" : "desktop"} layout`, async ({ browser }, testInfo) => {
    const ctx = await browser.newContext({
      viewport: { width: c.width, height: c.height }, hasTouch: c.touch, isMobile: c.touch,
    });
    const page = await ctx.newPage();
    try {
      await page.goto(`/#/session/${encodeURIComponent(id)}`);
      const app = page.locator(".af-app");
      await expect(page.locator(".af-pane-focused .xterm")).toBeVisible();
      const keybar = page.locator(".af-terminal-keybar");
      if (c.phone) {
        await expect(app).toHaveClass(/af-session-first/);
        await expect(page.locator(".af-rail")).toBeHidden();
        // The route focuses the terminal, which brings up the keybar meant to
        // sit above a soft keyboard. The 85% rule is the keyboard-closed
        // screen (style guide, phone layout), so release the terminal first.
        await page.keyboard.press("Control+]");
        await expect(keybar).toHaveCount(0);
        await expect.poll(() => terminalShare(page), { message: "the terminal is the screen" }).toBeGreaterThanOrEqual(0.85);
      } else {
        await expect(app).not.toHaveClass(/af-session-first/);
        await expect(page.locator(".af-rail")).toBeVisible();
      }
      console.log(`#6406 ${c.name}: terminal ${(await terminalShare(page) * 100).toFixed(1)}% of the height`);
      await page.screenshot({ path: testInfo.outputPath(`${c.width}x${c.height}.png`) });

      // The keybar comes with the phone layout, and only with it.
      await page.locator(".af-pane-host .xterm").first().click();
      await expect(keybar).toHaveCount(c.phone ? 1 : 0);
      if (c.phone) {
        await expect(keybar).toBeVisible();
        console.log(`#6406 ${c.name}: terminal ${(await terminalShare(page) * 100).toFixed(1)}% with the keybar up`);
      }

      // A soft keyboard must not flip the layout. Chrome and iOS Safari shrink
      // only the visual viewport, which no media query reads; a browser that
      // shrinks the layout viewport too is the worst case, so shrink it.
      await page.setViewportSize({ width: c.width, height: Math.round(c.height * 0.5) });
      await page.evaluate(() => new Promise(requestAnimationFrame));
      if (c.phone) await expect(app).toHaveClass(/af-session-first/);
      else await expect(app).not.toHaveClass(/af-session-first/);
    } finally {
      await ctx.close();
    }
  });
}
