import { expect, test, type APIRequestContext, type Browser, type Page, type TestInfo } from "@playwright/test";
import { decode, Op } from "../src/frame.js";
import { leavePageAndCleanup } from "./phone-keybar.js";

// #8954: find text in a terminal, end to end against a real daemon. The
// session's fixture agent (a probe-echo title) echoes each submitted line, so
// the spec writes known lines into the terminal by typing them, then searches.
// Every frame the page sends on the terminal's stream is recorded: from the
// moment the bar opens until it closes, nothing may go to the PTY — no input
// and no resize. Runs in WebKit too (playwright.config.ts).

const WORD = "needle-kq";
const TAP = 44;

interface Sent { input: string; resizes: number }

/** Records the bytes and resizes the page sends on its terminal streams. */
function recordStream(page: Page): () => Sent {
  const sent: Sent = { input: "", resizes: 0 };
  page.on("websocket", (socket) => {
    if (!new URL(socket.url()).pathname.endsWith("/stream")) return;
    socket.on("framesent", ({ payload }) => {
      if (typeof payload === "string") return;
      const frame = decode(payload);
      if (frame.op === Op.Input) sent.input += new TextDecoder().decode(frame.data);
      if (frame.op === Op.Resize) sent.resizes += 1;
    });
  });
  return () => ({ ...sent });
}

async function setup(browser: Browser, request: APIRequestContext, viewport: { width: number; height: number }, phone = false) {
  const ctx = await browser.newContext(phone ? { viewport, hasTouch: true, isMobile: true } : { viewport });
  const page = await ctx.newPage();
  const sent = recordStream(page);
  const created = await (await request.post("/v1/CreateSession", { data: { repo_path: process.env.AF_MOCK_REPO, title_base: "probe-echo-find" } })).json();
  expect(created.error).toBeFalsy();
  const id = created.data.instance.id as string;
  await page.goto(`/#/session/${encodeURIComponent(id)}`);
  await expect(page.locator(".af-pane-host .xterm").first()).toBeVisible();
  await expect(page.locator(".af-pane-host").first()).toContainText("AF_SELFTEST_READY");
  const done = async () => leavePageAndCleanup(page, async () => {
    const killed = await request.post("/v1/KillSession", { data: { id } });
    expect((await killed.json()).error).toBeFalsy();
    await ctx.close();
  });
  return { page, sent, done, id };
}

const textarea = (page: Page) => page.locator(".af-pane-host .xterm-helper-textarea").first();
const bar = (page: Page) => page.locator(".af-find");
const box = (page: Page) => page.getByRole("textbox", { name: "Find in terminal" });
const count = (page: Page) => page.locator(".af-find-count");
const note = (page: Page) => page.locator(".af-find-note");

/** Types lines into the terminal; the agent echoes each one back. */
async function typeLines(page: Page, lines: string[]): Promise<void> {
  await textarea(page).focus();
  for (const line of lines) {
    await page.keyboard.type(line);
    await page.keyboard.press("Enter");
  }
  await expect(page.locator(".af-pane-host").first()).toContainText(lines.at(-1)!);
}

/** Opens the bar from the ⋯ menu. `opened` runs once the menu is open, before
 *  Find… is pressed: tapping ⋯ takes the keyboard from the terminal (and on a
 *  phone hides the keybar), which is the menu's doing, not find's. */
async function openByMenu(page: Page, opened?: () => Promise<void>): Promise<void> {
  // The pane head's ⋯ on a desktop; on a phone its entries live in the app bar's ⋯.
  await page.getByRole("button", { name: /^More (session actions|app controls)$/ }).filter({ visible: true }).click();
  await opened?.();
  await page.getByRole("button", { name: "Find…" }).click();
  await expect(box(page)).toBeFocused();
}

async function shot(page: Page, info: TestInfo, name: string): Promise<void> {
  await page.screenshot({ path: info.outputPath(`${name}.png`) });
}

test("#8954 find by key: newest first, stepping, the oldest match, no match, Escape, and nothing sent", async ({ browser, request }, info) => {
  const { page, sent, done, id: sessionId } = await setup(browser, request, { width: 1280, height: 800 });
  try {
    await typeLines(page, [`${WORD} one`, "plain line", `${WORD} two`, "another line", `${WORD} three`]);
    await page.waitForTimeout(300);
    const before = sent();

    // Ctrl+Shift+F while the terminal has the keyboard opens the bar.
    await textarea(page).focus();
    await page.keyboard.press("Control+Shift+F");
    await expect(box(page)).toBeFocused();
    await page.keyboard.type(WORD.toUpperCase()); // not case sensitive
    await expect(count(page)).toHaveText("1 of 3");
    await expect(note(page)).toBeHidden();
    await shot(page, info, "desktop-first-match");

    // Enter and the up button go to the older match; Shift+Enter and the down
    // button to the newer one.
    await page.keyboard.press("Enter");
    await expect(count(page)).toHaveText("2 of 3");
    await page.getByRole("button", { name: "Older match" }).click();
    await expect(count(page)).toHaveText("3 of 3");
    await expect(note(page)).toHaveText("Oldest match in the lines this browser holds");
    await shot(page, info, "desktop-oldest");
    // At the oldest the bar stays put rather than wrapping to the newest.
    await box(page).press("Enter");
    await expect(count(page)).toHaveText("3 of 3");
    await box(page).press("Shift+Enter");
    await expect(count(page)).toHaveText("2 of 3");
    await page.getByRole("button", { name: "Newer match" }).click();
    await expect(count(page)).toHaveText("1 of 3");

    // New output while the bar is open (sent by the daemon, not the page):
    // the count grows, the bar stays on the match it was on, and says nothing.
    await box(page).press("Enter");
    await expect(count(page)).toHaveText("2 of 3");
    const prompt = await (await request.post("/v1/SendPrompt", { data: { id: sessionId, title: "", repo_id: "", prompt: `${WORD} four` } })).json();
    expect(prompt.error, "the prompt reaches the agent").toBeFalsy();
    await expect(count(page)).toHaveText("3 of 4");
    await expect(note(page)).toBeHidden();

    await box(page).fill("nothing-like-this");
    await expect(count(page)).toHaveText("No matches");
    await expect(note(page)).toHaveText("Searched every line this browser holds");

    // Escape closes and hands the keyboard back to the terminal.
    await box(page).press("Escape");
    await expect(bar(page)).toHaveCount(0);
    await expect(textarea(page)).toBeFocused();
    await page.waitForTimeout(500);
    expect(sent(), "opening, typing in and closing the bar sends nothing to the PTY").toEqual(before);

    // Plain Ctrl+F is the program's: it goes down the PTY, and no bar opens.
    await page.keyboard.press("Control+f");
    await expect.poll(() => sent().input).toBe(before.input + "\x06");
    await expect(bar(page)).toHaveCount(0);
    await page.keyboard.press("Enter");
  } finally {
    await done();
  }
});

test("#8954 find from the ⋯ menu, and a full-screen program says it keeps its own history", async ({ browser, request }, info) => {
  const { page, sent, done } = await setup(browser, request, { width: 1280, height: 800 });
  try {
    await typeLines(page, [`${WORD} before`]);
    const before = sent();
    await openByMenu(page);
    await box(page).fill(WORD);
    await expect(count(page)).toHaveText("1 of 1");
    await page.getByRole("button", { name: "Close find" }).click();
    await expect(bar(page)).toHaveCount(0);
    await expect(textarea(page)).toBeFocused();
    expect(sent(), "the menu path sends nothing either").toEqual(before);

    // Enter the alternate screen (the agent echoes the escape back), as a
    // full-screen program does. Its screen holds no scrollback.
    await textarea(page).focus();
    await page.keyboard.press("Escape");
    await page.keyboard.type("[?1049h");
    await page.keyboard.press("Enter");
    await expect(page.locator(".af-pane-host").first()).not.toContainText(`${WORD} before`);
    const inAlt = sent();
    await page.keyboard.press("Control+Shift+F");
    await box(page).fill(WORD);
    await expect(count(page)).toHaveText("No matches");
    await expect(note(page)).toHaveText("A full-screen program keeps its own history · only its screen is searched");
    await shot(page, info, "desktop-full-screen");
    await box(page).press("Escape");
    expect(sent()).toEqual(inAlt);
    await page.keyboard.press("Escape");
    await page.keyboard.type("[?1049l");
    await page.keyboard.press("Enter");
  } finally {
    await done();
  }
});

for (const width of [320, 390]) {
  test(`#8954 phone ${width}px: Find… in the ⋯ menu, one row above the keyboard, 44px targets, nothing sent`, async ({ browser, request }, info) => {
    const { page, sent, done } = await setup(browser, request, { width, height: 700 }, true);
    try {
      await typeLines(page, [`${WORD} one`, `${WORD} two`]);
      let before = sent();
      await openByMenu(page, async () => { await page.waitForTimeout(700); before = sent(); });
      await box(page).fill(WORD);
      await expect(count(page)).toHaveText("1 of 2");
      const geometry = await bar(page).evaluate((el, tap) => {
        const r = el.getBoundingClientRect();
        const row = el.querySelector(".af-find-row")!.getBoundingClientRect();
        const vv = visualViewport!;
        const controls = [...el.querySelectorAll<HTMLElement>(".af-find-row button, .af-find-row input")];
        return {
          fits: r.left >= 0 && r.right <= innerWidth + 0.5,
          oneRow: controls.every((c) => Math.abs(c.getBoundingClientRect().top - controls[0].getBoundingClientRect().top) < 2) && row.height < 2 * tap,
          targets: controls.every((c) => c.offsetHeight >= tap) && [...el.querySelectorAll<HTMLElement>("button")].every((b) => b.offsetWidth >= tap),
          aboveKeyboard: Math.abs(r.bottom - (vv.offsetTop + vv.height)) < 2,
        };
      }, TAP);
      expect(geometry).toEqual({ fits: true, oneRow: true, targets: true, aboveKeyboard: true });
      await shot(page, info, `phone-${width}`);
      await page.getByRole("button", { name: "Older match" }).click();
      await expect(count(page)).toHaveText("2 of 2");
      await expect(note(page)).toHaveText("Oldest match in the lines this browser holds");
      await shot(page, info, `phone-${width}-oldest`);
      expect(sent(), "opening and searching sends nothing and does not resize").toEqual(before);
      await page.getByRole("button", { name: "Close find" }).click();
      await expect(bar(page)).toHaveCount(0);
    } finally {
      await done();
    }
  });
}
