import { expect, test, type APIRequestContext, type Browser } from "@playwright/test";
import { clearAttention } from "./attention-clear.js";
import { leavePageAndCleanup, phoneInputStream } from "./phone-keybar.js";

// #8927: the phone's Add photo button, end to end against a real daemon and
// the fixture's mock repo. It is in the top row whenever a terminal is on
// screen — no Keys bar, no terminal tap first — and the row still fits at
// 320, 375 and 390 px with the attention chip showing. One tap raises the
// system picker (Playwright's filechooser, which fires only for a picker the
// page really opened), with text on the clipboard: the Paste key would paste
// that text and never offer the picker. The chosen image's saved path reaches
// the PTY as a paste. Runs in WebKit too (playwright.config.ts). A real
// iPhone is not testable here; the PR says so.

const PNG = Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52]);
const TAP = 44;

async function openSession(request: APIRequestContext): Promise<string> {
  const created = await (await request.post("/v1/CreateSession", { data: { repo_path: process.env.AF_MOCK_REPO, title_base: "probe-photo" } })).json();
  expect(created.error).toBeFalsy();
  return created.data.instance.id as string;
}

async function setup(browser: Browser, request: APIRequestContext, width: number) {
  const ctx = await browser.newContext({ viewport: { width, height: 700 }, hasTouch: true, isMobile: true });
  const page = await ctx.newPage();
  // Text on the clipboard, as the app reads it in either engine.
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { readText: async () => "clipboard text", writeText: async () => {} } });
  });
  const stream = phoneInputStream(page);
  const id = await openSession(request);
  const raised = await (await request.post("/v1/SetAttention", { data: { id, reason: "pick a photo" } })).json();
  expect(raised.error, "the attention request is accepted").toBeFalsy();
  await page.goto(`/#/session/${encodeURIComponent(id)}`);
  await expect(page.locator(".af-pane-host .xterm").first()).toBeVisible();
  const done = async () => leavePageAndCleanup(page, async () => {
    await clearAttention(request, id);
    const killed = await request.post("/v1/KillSession", { data: { id } });
    expect((await killed.json()).error).toBeFalsy();
    await ctx.close();
  });
  return { page, stream, done };
}

for (const width of [320, 375, 390]) {
  test(`#8927 phone ${width}px: Add photo sits beside the microphone and the row fits with the attention chip`, async ({ browser, request }, testInfo) => {
    const { page, done } = await setup(browser, request, width);
    try {
      const photo = page.getByRole("button", { name: "Add photo" });
      await expect(photo).toBeVisible();
      await expect(page.locator(".af-appbar .af-term-attention")).toBeVisible();
      const row = await page.locator(".af-appbar").evaluate((bar) => {
        const box = (el: Element | null) => el ? el.getBoundingClientRect() : null;
        const shown = [...bar.children].filter((el) => (el as HTMLElement).offsetWidth > 0);
        const rects = shown.map((el) => el.getBoundingClientRect());
        return {
          overflows: bar.scrollWidth > bar.clientWidth + 1,
          inside: rects.every((r) => r.left >= -1 && r.right <= innerWidth + 1),
          oneLine: Math.max(...rects.map((r) => r.top + r.height / 2)) - Math.min(...rects.map((r) => r.top + r.height / 2)) <= 2,
          photo: box(bar.querySelector(".af-term-photo")),
          voice: box(bar.querySelector(".af-term-voice")),
          title: box(bar.querySelector(".af-term-title")),
        };
      });
      expect(row.overflows, "the top row does not overflow").toBe(false);
      expect(row.inside, "every control is on screen").toBe(true);
      expect(row.oneLine, "one row, no wrap").toBe(true);
      expect(row.photo!.width).toBeGreaterThanOrEqual(TAP);
      expect(row.photo!.height).toBeGreaterThanOrEqual(TAP);
      expect(Math.abs(row.photo!.left - row.voice!.right), "right after the microphone").toBeLessThanOrEqual(8);
      expect(row.title!.width, "the title keeps some room").toBeGreaterThan(0);
      await page.screenshot({ path: testInfo.outputPath(`photo-button-${width}.png`) });
    } finally {
      await done();
    }
  });
}

test("#8927 phone: one tap opens the picker, with text on the clipboard, and the photo's path is pasted", async ({ browser, request }) => {
  const { page, stream, done } = await setup(browser, request, 320);
  try {
    const before = stream().length;
    const [chooser] = await Promise.all([
      page.waitForEvent("filechooser", { timeout: 5_000 }),
      page.getByRole("button", { name: "Add photo" }).tap(),
    ]);
    expect(chooser.isMultiple(), "several photos at once").toBe(true);
    const accept = await chooser.element().getAttribute("accept");
    expect(accept).toBe("image/png,image/jpeg,image/gif,image/webp");
    expect(await chooser.element().getAttribute("capture"), "no capture: iOS offers library, camera and files").toBeNull();
    await chooser.setFiles({ name: "photo.png", mimeType: "image/png", buffer: PNG });
    await expect.poll(() => stream().slice(before), { timeout: 20_000 }).toMatch(/\/af-images\/[^/\s]+\/image-[0-9a-f]{16}\.png/);
    expect(stream().slice(before), "the clipboard text is not what went in").not.toContain("clipboard text");
    await expect(page.locator("input.af-image-pick"), "the input is taken out once it answers").toHaveCount(0);
  } finally {
    await done();
  }
});
