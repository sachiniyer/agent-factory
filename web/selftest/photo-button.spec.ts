import { expect, test, type APIRequestContext, type Browser, type Page } from "@playwright/test";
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

async function setup(browser: Browser, request: APIRequestContext, width: number,
  opts: { attention?: boolean; prepare?: (id: string) => Promise<void> } = {}) {
  const ctx = await browser.newContext({ viewport: { width, height: 700 }, hasTouch: true, isMobile: true });
  const page = await ctx.newPage();
  // Text on the clipboard, as the app reads it in either engine.
  await page.addInitScript(() => {
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { readText: async () => "clipboard text", writeText: async () => {} } });
  });
  const stream = phoneInputStream(page);
  const id = await openSession(request);
  // Answered history is read when the page opens, so anything it needs comes
  // first — and before the attention request, which answering may clear.
  await opts.prepare?.(id);
  if (opts.attention ?? true) {
    const raised = await (await request.post("/v1/SetAttention", { data: { id, reason: "pick a photo" } })).json();
    expect(raised.error, "the attention request is accepted").toBeFalsy();
  }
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

/** Answers one `af ask` question for `id`, so the answered-history button shows. */
async function answerOne(request: APIRequestContext, id: string): Promise<void> {
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const repoPath = snapshot.data.instances.find((r: { id: string }) => r.id === id)?.worktree?.repo_path;
  expect(repoPath, "the session row carries its project root").toBeTruthy();
  const asked = await (await request.post("/v1/AskQuestion", { data: { session_id: id, question: "Which database?", header: "DB", options: [{ label: "Postgres" }, { label: "SQLite" }] } })).json();
  expect(asked.error, "the question is stored").toBeFalsy();
  const answered = await (await request.post("/v1/AnswerQuestion", { data: { repo_path: repoPath, id: asked.data.id, choices: ["SQLite"] } })).json();
  expect(answered.error, "the question is answered").toBeFalsy();
}

interface Box { name: string; left: number; right: number; top: number; bottom: number; width: number; height: number }

interface ConnText { left: number; text: number; overflow: string }

/** Every control the phone's top row draws, by name, with its box. With `conn`,
 *  the Reconnecting chip is first shown with that text, in the same evaluate:
 *  the live connection state redraws the chip, and anything that ran between
 *  setting it and measuring could hide it again. */
async function topRow(page: Page, conn?: string): Promise<{ boxes: Box[]; overflows: boolean; vw: number; conn?: ConnText }> {
  return page.locator(".af-appbar").evaluate((bar, connText) => {
    let conn: ConnText | undefined;
    if (connText !== undefined) {
      const chip = bar.querySelector<HTMLElement>(".af-term-conn")!;
      chip.hidden = false;
      chip.textContent = connText;
      const range = document.createRange();
      range.selectNodeContents(chip);
      conn = { left: chip.getBoundingClientRect().left, text: range.getBoundingClientRect().left, overflow: getComputedStyle(chip).textOverflow };
    }
    const named: [string, string][] = [
      ["menu", ".af-nav-toggle"], ["title", ".af-term-title"], ["reconnecting", ".af-term-conn"],
      ["attention", ".af-term-attention"], ["microphone", ".af-term-voice"], ["photo", ".af-term-photo"],
      ["answered", ".af-term-answered"], ["new tab", ".af-term-new-shell"], ["app menu", ".af-appbar-more"],
    ];
    const boxes = named.flatMap(([name, sel]) => {
      const el = bar.querySelector<HTMLElement>(sel);
      if (!el || el.getClientRects().length === 0) return [];
      const r = el.getBoundingClientRect();
      if (r.width === 0 && name !== "title") return [];
      return [{ name, left: r.left, right: r.right, top: r.top, bottom: r.bottom, width: r.width, height: r.height }];
    });
    return { boxes, overflows: bar.scrollWidth > bar.clientWidth + 1, vw: innerWidth, conn };
  }, conn);
}

function assertFits(row: { boxes: Box[]; overflows: boolean; vw: number }, expected: string[]): void {
  const names = row.boxes.map((b) => b.name);
  for (const name of expected) expect(names, `${name} is drawn`).toContain(name);
  expect(row.overflows, "the top row does not overflow").toBe(false);
  for (const b of row.boxes) {
    expect(b.left, `${b.name} is on screen`).toBeGreaterThanOrEqual(-0.5);
    expect(b.right, `${b.name} is on screen`).toBeLessThanOrEqual(row.vw + 0.5);
  }
  const solid = row.boxes.filter((b) => b.width > 0);
  for (const [i, a] of solid.entries()) {
    for (const b of solid.slice(i + 1)) {
      const overlap = Math.min(a.right, b.right) - Math.max(a.left, b.left);
      expect(overlap, `${a.name} and ${b.name} do not overlap`).toBeLessThanOrEqual(0.5);
    }
  }
  for (const name of ["menu", "microphone", "photo", "answered", "app menu"]) {
    const b = row.boxes.find((x) => x.name === name);
    if (!b) continue;
    expect(b.width, `${name} is a ${TAP}px target`).toBeGreaterThanOrEqual(TAP - 0.5);
    expect(b.height, `${name} is a ${TAP}px target`).toBeGreaterThanOrEqual(TAP - 0.5);
  }
}

// The worst case Codex named on #8929: the attention chip AND the answered-
// history button showing, with the microphone, the photo button, a new tab
// and the app menu. Then the Reconnecting chip in the title's slot (the
// microphone hides there by design, #8736: nothing to dictate into).
for (const width of [320, 375, 390]) {
  test(`#8927 phone ${width}px: every optional top-row control fits at once, none overlapping, none off screen`, async ({ browser, request }, testInfo) => {
    const { page, done } = await setup(browser, request, width, { prepare: (id) => answerOne(request, id) });
    try {
      const photo = page.getByRole("button", { name: "Add photo" });
      await expect(photo).toBeVisible();
      await expect(page.locator(".af-appbar .af-term-attention")).toBeVisible();
      await expect(page.locator(".af-appbar .af-term-attention")).toHaveAttribute("aria-label", "Needs attention: pick a photo");
      await expect(page.locator(".af-appbar .af-term-answered")).toBeVisible({ timeout: 20_000 });
      await expect(page.locator(".af-appbar .af-term-new-shell")).toBeVisible();
      await expect(page.locator(".af-appbar .af-appbar-more")).toBeVisible();
      // New VS Code tab is not in the phone row; the app menu carries it. The
      // fixture must offer it, or "hidden" below would prove nothing (#8930).
      const vscode = page.locator(".af-appbar .af-term-new-vscode");
      expect(await page.locator(".af-term-new-vscode-entry").evaluate((el) => (el as HTMLElement).hidden), "the fixture offers VS Code").toBe(false);
      expect(await vscode.evaluate((el) => (el as HTMLElement).hidden), "the row button is offered with its entry").toBe(false);
      await expect(vscode).toBeHidden();
      // Below 360px the chip shows its bell, not an × that reads as "close" (#8930).
      const chipBell = page.locator(".af-appbar .af-term-attention-dismiss > .af-term-attention-narrow");
      const chipX = page.locator(".af-appbar .af-term-attention-dismiss > .af-term-attention-x");
      if (width < 360) {
        await expect(chipBell).toBeVisible();
        await expect(chipX).toBeHidden();
      } else {
        await expect(chipBell).toBeHidden();
        await expect(chipX).toBeVisible();
      }
      const row = await topRow(page);
      assertFits(row, ["menu", "attention", "microphone", "photo", "answered", "new tab", "app menu"]);
      const voice = row.boxes.find((b) => b.name === "microphone")!;
      const pic = row.boxes.find((b) => b.name === "photo")!;
      expect(Math.abs(pic.left - voice.right), "the photo button is right after the microphone").toBeLessThanOrEqual(8);
      await page.screenshot({ path: testInfo.outputPath(`photo-button-${width}.png`) });

      // The Reconnecting chip in its slot. Shown by hand: the geometry is what
      // is under test, and #6430's spec drives a real drop. Set and measured in
      // one evaluate, so the live state cannot redraw it in between.
      const down = await topRow(page, "Reconnecting… retry in 3s");
      assertFits(down, ["menu", "reconnecting", "attention", "photo", "answered", "new tab", "app menu"]);
      // Cut only at its end, never at its start ("cting… r", #8930).
      const conn = down.conn!;
      if (width < 360) expect(conn.text, "Reconnecting… starts at its first word").toBeGreaterThanOrEqual(conn.left - 0.5);
      expect(conn.overflow).toBe("ellipsis");
      await page.screenshot({ path: testInfo.outputPath(`photo-button-${width}-reconnecting.png`) });
    } finally {
      await done();
    }
  });
}

// Master's phone row with no optional control: menu, title, microphone, a
// Terminal and a VS Code new-tab button (48px each) and the app menu, with an
// 8px edge and 4px gaps — the title got the viewport less 264px. Add photo
// takes the VS Code button's place, so the title must keep at least that.
const MASTER_TITLE = (width: number) => width - 264;
for (const width of [320, 375, 390]) {
  test(`#8927 phone ${width}px: with no optional control the title is at least as wide as on master`, async ({ browser, request }) => {
    const { page, done } = await setup(browser, request, width, { attention: false });
    try {
      await expect(page.getByRole("button", { name: "Add photo" })).toBeVisible();
      await expect(page.locator(".af-appbar .af-term-attention")).toBeHidden();
      await expect(page.locator(".af-appbar .af-term-answered")).toBeHidden();
      const row = await topRow(page);
      assertFits(row, ["menu", "title", "microphone", "photo", "new tab", "app menu"]);
      const title = row.boxes.find((b) => b.name === "title")!;
      expect(title.width, `the title keeps master's ${MASTER_TITLE(width)}px`).toBeGreaterThanOrEqual(MASTER_TITLE(width) - 0.5);

      // The VS Code new tab, where offered, is one tap into the app menu.
      const entry = page.locator(".af-term-new-vscode-entry");
      if (await entry.count() && !(await entry.evaluate((el) => (el as HTMLElement).hidden))) {
        await page.locator(".af-appbar-more").tap();
        await expect(page.getByRole("button", { name: "New VS Code tab", exact: true })).toBeVisible();
      }
    } finally {
      await done();
    }
  });
}

// #8930: below 360px the chip is a bell, and one tap must not lose the
// request: the first tap shows the reason, the second dismisses it.
test("#8930 phone 320px: the attention chip's first tap shows the reason, the second dismisses it", async ({ browser, request }) => {
  const { page, done } = await setup(browser, request, 320);
  try {
    const chip = page.locator(".af-appbar .af-term-attention");
    await expect(chip).toBeVisible();
    // The button's name says what the next press does.
    await page.getByRole("button", { name: "Show attention request" }).tap();
    await expect(page.getByRole("alert").filter({ hasText: "Needs attention: pick a photo · press again to dismiss" })).toBeVisible();
    await expect(chip, "one tap does not throw the request away").toBeVisible();
    await page.getByRole("button", { name: "Dismiss attention request" }).tap();
    await expect(chip, "the second tap dismisses it").toBeHidden();
  } finally {
    await done();
  }
});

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
