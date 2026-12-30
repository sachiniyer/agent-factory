import { expect, test, type APIRequestContext, type Browser, type Page, type TestInfo } from "@playwright/test";
import { decode, encode, Op, repaintFrame } from "../src/frame.js";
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

async function setup(browser: Browser, request: APIRequestContext, viewport: { width: number; height: number }, phone = false, routed = false, prepare?: (page: Page) => Promise<void>) {
  // routed: the test answers the chunk's request itself, which a service
  // worker would otherwise serve out of page.route's sight (WebKit).
  const ctx = await browser.newContext({ viewport, ...(phone ? { hasTouch: true, isMobile: true } : {}), ...(routed ? { serviceWorkers: "block" as const } : {}) });
  const page = await ctx.newPage();
  const sent = recordStream(page);
  const created = await (await request.post("/v1/CreateSession", { data: { repo_path: process.env.AF_MOCK_REPO, title_base: "probe-echo-find" } })).json();
  expect(created.error).toBeFalsy();
  const id = created.data.instance.id as string;
  await prepare?.(page);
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

    // A reopened bar starts at the newest match, even with the oldest one still
    // selected from the bar before.
    await box(page).press("Enter");
    await expect(count(page)).toHaveText("4 of 4");
    await box(page).press("Escape");
    await expect(textarea(page)).toBeFocused();
    await page.keyboard.press("Control+Shift+F");
    await expect(box(page)).toBeFocused();
    await page.keyboard.type(WORD);
    await expect(count(page)).toHaveText("1 of 4");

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

test("#8954 while the find chunk loads no key reaches the program; Escape cancels; a failed load lets go", async ({ browser, request }) => {
  const { page, sent, done } = await setup(browser, request, { width: 1280, height: 800 }, false, true);
  const chunk = "**/lazy/terminal-find.js";
  const reload = async () => {
    await page.reload();
    await expect(page.locator(".af-pane-host").first()).toContainText("AF_SELFTEST_READY");
    await textarea(page).focus();
    await page.waitForTimeout(500);
  };
  try {
    // A failed load: the user is told, and typing goes to the terminal again.
    await page.route(chunk, (route) => route.abort());
    await textarea(page).focus();
    await page.waitForTimeout(500);
    let before = sent();
    await page.keyboard.press("Control+Shift+F");
    await expect(page.getByRole("alert").filter({ hasText: "Could not load find · try again" })).toBeVisible();
    await page.keyboard.type("x");
    await expect.poll(() => sent().input).toBe(before.input + "x");
    await page.keyboard.press("Backspace");
    await page.unroute(chunk);

    // Escape while it loads gives up on the bar, and is not the program's either.
    await page.route(chunk, async (route) => { await new Promise((r) => setTimeout(r, 1500)); await route.continue(); });
    await reload();
    before = sent();
    await page.keyboard.press("Control+Shift+F");
    await page.keyboard.press("Escape");
    await page.waitForTimeout(2500);
    await expect(bar(page)).toHaveCount(0);
    expect(sent().input, "Escape during the load is not sent").toBe(before.input);

    // Typing, Enter, Tab and arrows while it loads: the characters land in the
    // box, nothing reaches the program.
    await reload();
    before = sent();
    await page.keyboard.press("Control+Shift+F");
    await page.keyboard.type("abc");
    for (const key of ["Enter", "Tab", "ArrowUp", "Control+c"]) await page.keyboard.press(key);
    await expect(box(page)).toBeFocused({ timeout: 10_000 });
    await expect(box(page)).toHaveValue("abc");
    await page.waitForTimeout(300);
    expect(sent().input, "no key typed during the load reaches the program").toBe(before.input);
    await box(page).press("Escape");

    // A paste from the context menu while it loads (#8956): the box's too.
    await reload();
    before = sent();
    await page.keyboard.press("Control+Shift+F");
    await textarea(page).evaluate((el) => {
      const data = new DataTransfer();
      data.setData("text/plain", "pasted-kq");
      el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: data, bubbles: true, cancelable: true }));
    });
    await expect(box(page)).toHaveValue("pasted-kq", { timeout: 10_000 });
    await page.waitForTimeout(300);
    expect(sent().input, "a paste during the load does not reach the program").toBe(before.input);
    await box(page).press("Escape");
  } finally {
    await page.unroute(chunk).catch(() => {});
    await done();
  }
});

/** The boxes xterm draws for its selection, rounded. */
const selectionBoxes = (page: Page) => page.locator(".af-pane-host .xterm-selection").first().evaluate((el) =>
  [...el.querySelectorAll("div")].map((d) => d.getBoundingClientRect()).filter((r) => r.width > 0)
    .map((r) => [Math.round(r.left), Math.round(r.top), Math.round(r.width), Math.round(r.height)]));

test("#8954 new output never changes a selection the user made while the bar is open", async ({ browser, request }) => {
  const { page, done, id } = await setup(browser, request, { width: 1280, height: 800 });
  try {
    await typeLines(page, [`${WORD} one`, "select me please", `${WORD} two`]);
    await page.keyboard.press("Control+Shift+F");
    await box(page).fill(WORD);
    await expect(count(page)).toHaveText("1 of 2");
    // The user drags across another line in the terminal.
    const line = page.locator(".af-pane-host .xterm-rows > div", { hasText: "select me please" }).first();
    const r = (await line.boundingBox())!;
    await page.mouse.move(r.x + 2, r.y + r.height / 2);
    await page.mouse.down();
    await page.mouse.move(r.x + 120, r.y + r.height / 2, { steps: 5 });
    await page.mouse.up();
    // xterm draws the selection on a later frame (later still on WebKit): until it
    // has, the boxes are the current match's, on another line, or an in-between
    // step of the drag. Wait for the whole drag (to x + 120, less a cell) on the
    // line the user chose.
    await expect.poll(async () => {
      const first = (await selectionBoxes(page))[0];
      return first !== undefined && first[1] === Math.round(r.y) && first[2] >= 110;
    }, { message: "the user's whole drag is drawn, on the line the user chose" }).toBe(true);
    const chosen = await selectionBoxes(page);
    // New output arrives, from the daemon; the bar recounts when it pauses.
    const prompt = await (await request.post("/v1/SendPrompt", { data: { id, title: "", repo_id: "", prompt: `${WORD} three` } })).json();
    expect(prompt.error).toBeFalsy();
    await expect(count(page)).toHaveText("2 of 3");
    await page.waitForTimeout(500);
    expect(await selectionBoxes(page), "the user's selection is still theirs").toEqual(chosen);
    await expect(note(page)).toBeHidden();
  } finally {
    await done();
  }
});

test("#8956 a selection that starts at the current match but ends further on is still the user's", async ({ browser, request }) => {
  const { page, done, id } = await setup(browser, request, { width: 1280, height: 800 });
  try {
    await typeLines(page, [`${WORD} one`, `${WORD} drag across this line`]);
    await page.keyboard.press("Control+Shift+F");
    await box(page).fill(WORD);
    await expect(count(page)).toHaveText("1 of 2");
    await expect.poll(async () => (await selectionBoxes(page)).length, { message: "the current match is drawn" }).toBeGreaterThan(0);
    const match = (await selectionBoxes(page))[0];
    // The user drags from the current match's first cell well past its end.
    const line = page.locator(".af-pane-host .xterm-rows > div", { hasText: "drag across this line" }).first();
    const r = (await line.boundingBox())!;
    await page.mouse.move(r.x + 2, r.y + r.height / 2);
    await page.mouse.down();
    await page.mouse.move(r.x + 200, r.y + r.height / 2, { steps: 5 });
    await page.mouse.up();
    // xterm draws the drag on a later frame (later still on WebKit): until it has,
    // the first row is the match, or an in-between step of the drag that is already
    // wider than it. Record the selection once the whole drag (to x + 200, less a
    // cell) is drawn.
    await expect.poll(async () => (await selectionBoxes(page))[0]?.[2] ?? 0,
      { message: "the whole drag is drawn" }).toBeGreaterThanOrEqual(190);
    expect(match[2], "the drag is wider than the match it starts at").toBeLessThan(190);
    const chosen = await selectionBoxes(page);
    const prompt = await (await request.post("/v1/SendPrompt", { data: { id, title: "", repo_id: "", prompt: `${WORD} three` } })).json();
    expect(prompt.error).toBeFalsy();
    await expect(count(page)).toHaveText("2 of 3");
    await page.waitForTimeout(500);
    expect(await selectionBoxes(page), "not shrunk to the match").toEqual(chosen);
  } finally {
    await done();
  }
});

test("#8956 the terminal's reply to a status query does not let output move the view the bar holds", async ({ browser, request }) => {
  // The stream is routed so the test can write output the way the daemon
  // would: tmux answers a program's ESC[6n itself, so only the browser's own
  // xterm can be asked. Repaint frames are rendered but not counted.
  let inject = (_text: string): void => {};
  let input = "";
  const { page, done } = await setup(browser, request, { width: 1280, height: 800 }, false, false, (p) =>
    p.routeWebSocket((url) => url.pathname.endsWith("/stream"), (ws) => {
      const server = ws.connectToServer();
      ws.onMessage((m) => {
        if (typeof m !== "string") {
          const f = decode(new Uint8Array(m));
          if (f.op === Op.Input) input += new TextDecoder().decode(f.data);
        }
        server.send(m);
      });
      server.onMessage((m) => ws.send(m));
      inject = (text) => ws.send(Buffer.from(encode(repaintFrame(new TextEncoder().encode(text)))));
    }));
  try {
    await typeLines(page, [`${WORD} here`]);
    await page.keyboard.press("Control+Shift+F");
    await box(page).fill(WORD);
    await expect(count(page)).toHaveText("1 of 1");
    await page.waitForTimeout(300);
    const top = () => page.locator(".af-pane-host .xterm-viewport").first().evaluate((el) => el.scrollTop);
    const held = await top();
    const before = input.length;
    inject("\x1b[6n");
    // eslint-disable-next-line no-control-regex
    await expect.poll(() => input.slice(before), { message: "xterm answers the query" }).toMatch(/\x1b\[\d+;\d+R/);
    inject(Array.from({ length: 80 }, (_, i) => `\r\nscrolled ${i}`).join(""));
    await page.waitForTimeout(500);
    expect(await top(), "the view stays where the bar holds it").toBe(held);
  } finally {
    await done();
  }
});

test("#8954 past 1,000 matches the bar still stops at the newest and the oldest", async ({ browser, request }) => {
  test.setTimeout(180_000);
  const { page, sent, done } = await setup(browser, request, { width: 1280, height: 800 });
  try {
    const many = "zq7";
    await textarea(page).focus();
    await page.keyboard.type(`${many}\n`.repeat(1001));
    await typeLines(page, ["end-of-many"]);
    const before = sent();
    // The view's scroll offset tells where the current match is: at the
    // bottom for the newest, at the top for the oldest.
    const scroll = () => page.locator(".af-pane-host .xterm-viewport").first().evaluate((el) => ({ top: el.scrollTop, bottom: el.scrollHeight - el.clientHeight }));
    // Typed at once, before the chunk has loaded in this fresh page: the keys
    // are the box's and never reach the program (checked at the end).
    await page.keyboard.press("Control+Shift+F");
    await page.keyboard.type(many);
    await expect(count(page)).toHaveText("1,000+ matches");
    await expect.poll(async () => { const s = await scroll(); return s.bottom - s.top; }).toBeLessThan(40);
    // Newer at the newest stays put: the addon would wrap to the oldest.
    await box(page).press("Shift+Enter");
    await page.getByRole("button", { name: "Newer match" }).click();
    await page.waitForTimeout(300);
    const after = await scroll();
    expect(after.bottom - after.top, "still at the newest match, not wrapped to the top").toBeLessThan(40);
    await box(page).press("Escape");
    expect(sent()).toEqual(before);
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

      // With the soft keyboard up (stood in for by the inset it publishes), the
      // newest match, on the terminal's last rows, is moved clear of it.
      await typeLines(page, [...Array.from({ length: 80 }, (_, i) => `filler ${i}`), `${WORD} last`]);
      await page.evaluate(() => document.documentElement.style.setProperty("--af-vv-bottom", "300px"));
      let quiet = sent();
      await openByMenu(page, async () => { await page.waitForTimeout(700); quiet = sent(); });
      await box(page).fill(WORD);
      await expect(count(page)).toHaveText("1 of 3");
      await expect.poll(async () => {
        const sel = await selectionBoxes(page);
        const top = await bar(page).evaluate((el) => el.getBoundingClientRect().top);
        return sel.length > 0 && sel.every(([, y, , h]) => y + h <= top + 1);
      }, { message: "the current match is above the bar and the keyboard" }).toBe(true);
      await shot(page, info, `phone-${width}-keyboard`);
      expect(sent().resizes, "moved, not resized").toBe(quiet.resizes);
      const lift = () => page.locator(".af-pane-host .xterm").first().evaluate((el) => (el as HTMLElement).style.transform);
      expect(await lift(), "the terminal is lifted while the bar has the keyboard").not.toBe("");

      // Tapping into the terminal to type closes the bar: no lift left, the
      // keybar in the bar's place, and the keyboard is the terminal's.
      const host = (await page.locator(".af-pane-host").first().boundingBox())!;
      await page.touchscreen.tap(host.x + 40, host.y + 60);
      await expect(bar(page)).toHaveCount(0);
      expect(await lift()).toBe("");
      await expect(page.locator(".af-terminal-keybar")).toBeVisible();
      await expect(textarea(page)).toBeFocused();
    } finally {
      await done();
    }
  });
}
