import { expect, test, type Browser, type APIRequestContext, type Page } from "@playwright/test";
import { leavePageAndCleanup, phoneInputStream } from "./phone-keybar.js";

// #8736 voice input, end to end against a real daemon, with a fake recogniser
// injected before the app loads (no browser microphone in CI). Pins that the
// words reach the PTY through the paste path with no Enter and no control
// byte, that Esc stops listening without reaching the agent, and that where
// recognition is missing, broken or barred by a plain-http page, the button
// opens the dictation sheet instead of failing silently. Real Brave on an
// iPhone is not testable here; the PR says so.

type Mode = "works" | "missing" | "broken" | "insecure";

/** Runs in the page before the app: replaces the speech API per `mode`. */
function fakeSpeech(mode: Mode): void {
  const w = window as unknown as Record<string, unknown>;
  delete w.SpeechRecognition;
  delete w.webkitSpeechRecognition;
  if (mode === "insecure") Object.defineProperty(window, "isSecureContext", { value: false });
  if (mode === "missing" || mode === "insecure") return;
  type Handler = ((e: unknown) => void) | null;
  class FakeRecognition {
    lang = ""; continuous = false; interimResults = true;
    onresult: Handler = null; onerror: Handler = null; onend: Handler = null;
    private results: { transcript: string; isFinal: boolean }[] = [];
    start(): void {
      w.__voiceRec = this;
      if (mode === "broken") setTimeout(() => { this.onerror?.({ error: "service-not-allowed" }); this.onend?.(null); }, 20);
    }
    say(text: string): void {
      this.results.push({ transcript: text, isFinal: true });
      const results = this.results.map(r => Object.assign([{ transcript: r.transcript }], { isFinal: r.isFinal }));
      this.onresult?.({ resultIndex: results.length - 1, results });
    }
    // The last word arrives after the click: stop() still delivers it.
    stop(): void { setTimeout(() => { this.say("last word"); this.onend?.(null); }, Number(w.__voiceStopDelay ?? 30)); }
    abort(): void { /* drops everything */ }
  }
  w.webkitSpeechRecognition = FakeRecognition;
}

async function openSession(request: APIRequestContext, base: string): Promise<string> {
  const created = await (await request.post("/v1/CreateSession", { data: { repo_path: process.env.AF_MOCK_REPO, title_base: base } })).json();
  expect(created.error).toBeFalsy();
  return created.data.instance.id as string;
}

async function setup(browser: Browser, request: APIRequestContext, mode: Mode, opts: { phone: boolean; dark: boolean }) {
  const ctx = await browser.newContext(opts.phone
    ? { viewport: { width: 320, height: 640 }, hasTouch: true, isMobile: true, colorScheme: opts.dark ? "dark" : "light" }
    : { viewport: { width: 1280, height: 800 }, colorScheme: opts.dark ? "dark" : "light" });
  const page = await ctx.newPage();
  const stream = phoneInputStream(page);
  await page.addInitScript(fakeSpeech, mode);
  const id = await openSession(request, `probe-voice-${mode}`);
  await page.goto(`/#/session/${encodeURIComponent(id)}`);
  await page.locator(".af-pane-host .xterm").first().click();
  await expect(page.locator(".af-pane-host .xterm-helper-textarea").first()).toBeFocused();
  const mic = page.getByRole("button", { name: "Voice input" }).locator("visible=true").first();
  await expect(mic).toBeVisible();
  const done = async () => leavePageAndCleanup(page, async () => {
    const killed = await request.post("/v1/KillSession", { data: { id } });
    expect((await killed.json()).error).toBeFalsy();
    await ctx.close();
  });
  return { page, stream, mic, done };
}

const say = (page: Page, text: string) => page.evaluate((t) => (window as unknown as { __voiceRec: { say(t: string): void } }).__voiceRec.say(t), text);

// Desktop: what only a browser shows — the hardware Esc swallowed at window
// capture before xterm — plus the screenshots. The rest is unit-tested.
for (const dark of [false, true]) {
  test(`#8736 desktop: Esc while listening never reaches the agent (${dark ? "dark" : "light"})`, async ({ browser, request }, testInfo) => {
    const { page, stream, mic, done } = await setup(browser, request, "works", { phone: false, dark });
    try {
      await mic.click();
      await page.getByRole("dialog", { name: "Voice input" }).getByRole("button", { name: "Continue" }).click();
      await expect(mic).toHaveAttribute("aria-label", "Voice input — Listening");
      await expect(page.locator(".af-pane-host .xterm-helper-textarea").first(), "Enter must send after a click").toBeFocused();
      const before = stream().length;
      await say(page, "hello\r\nworld");
      await expect.poll(() => stream().slice(before)).toContain("hello world");
      await page.screenshot({ path: testInfo.outputPath(`voice-listening-desktop-${dark ? "dark" : "light"}.png`) });
      const beforeEsc = stream().length;
      await page.keyboard.press("Escape");
      await expect(mic).toHaveAttribute("aria-pressed", "false");
      await page.waitForTimeout(200);
      expect(stream().slice(beforeEsc), "Esc while listening never reaches the agent").toBe("");
    } finally {
      await done();
    }
  });
}

// Phone: the owner's main case. The words arrive unsubmitted, a stop tap keeps
// the last word, and the key bar's Esc — a phone's only Esc — stops listening
// without sending ESC to the agent.
for (const dark of [false, true]) {
  test(`#8736 phone 320px: dictation, the stop tap, and the key bar's Esc (${dark ? "dark" : "light"})`, async ({ browser, request }, testInfo) => {
    const { page, stream, mic, done } = await setup(browser, request, "works", { phone: true, dark });
    try {
      const box = (await mic.boundingBox())!;
      expect(box.height, "a 44px target").toBeGreaterThanOrEqual(43.99);
      expect(box.width, "a 44px target").toBeGreaterThanOrEqual(43.99);
      expect(box.x + box.width, "on screen at 320px").toBeLessThanOrEqual(320.01);
      await mic.tap();
      await page.getByRole("dialog", { name: "Voice input" }).getByRole("button", { name: "Continue" }).tap();
      await expect(mic).toHaveAttribute("aria-pressed", "true");
      await page.screenshot({ path: testInfo.outputPath(`voice-listening-phone-${dark ? "dark" : "light"}.png`) });
      const before = stream().length;
      await say(page, "hello\r\nworld\x1b[A\x03");
      await expect.poll(() => stream().slice(before)).toContain("hello world [A");
      expect(stream().slice(before).replace(/\x1b\[20[01]~/g, ""), "nothing recognised can submit or drive the terminal").not.toMatch(/[\x00-\x1f\x7f]/);

      // A stop tap keeps the word that arrives after it.
      await mic.tap();
      await expect.poll(() => stream()).toContain(" last word");
      await expect(mic).toHaveAttribute("aria-pressed", "false");
      expect(stream(), "voice input never sends Enter").not.toMatch(/word\r/);

      // The key bar's Esc while listening.
      await mic.tap();
      await expect(mic).toHaveAttribute("aria-label", "Voice input — Listening");
      await page.locator(".af-pane-host .xterm").first().tap();
      const bar = page.locator(".af-terminal-keybar:visible");
      await expect(bar).toBeVisible();
      const beforeEsc = stream().length;
      await bar.getByRole("button", { name: "Esc", exact: true }).tap();
      await expect(mic).toHaveAttribute("aria-pressed", "false");
      await page.waitForTimeout(200);
      expect(stream().slice(beforeEsc), "the bar's Esc only stopped listening").toBe("");
      await bar.getByRole("button", { name: "Esc", exact: true }).tap();
      await expect.poll(() => stream().slice(beforeEsc), "and is Esc again afterwards").toBe("\x1b");
    } finally {
      await done();
    }
  });
}

for (const mode of ["missing", "broken", "insecure"] as const) {
  test(`#8736 at phone size, ${mode} recognition opens the dictation sheet; Insert pastes cleaned text, unsubmitted`, async ({ browser, request }, testInfo) => {
    const { page, stream, mic, done } = await setup(browser, request, mode, { phone: true, dark: false });
    try {
      const sheet = page.locator(".af-modal-backdrop");
      if (mode === "broken") {
        await mic.click();
        await page.getByRole("dialog", { name: "Voice input" }).getByRole("button", { name: "Continue" }).click();
        await expect(page.getByRole("alert").filter({ hasText: "tap the microphone again" })).toBeVisible();
        await expect(mic).toHaveAttribute("aria-pressed", "false");
      } else {
        await expect(mic).toHaveAttribute("aria-description", mode === "insecure" ? /https or localhost/ : /no speech recognition/);
      }
      await mic.tap();
      await expect(sheet, "the tap opens the sheet at once").toHaveCount(1);
      const area = sheet.getByRole("textbox", { name: "Text to insert" });
      await expect(area, "focused inside the tap, so iOS raises its keyboard").toBeFocused();
      await expect(sheet.getByRole("button", { name: "Try voice again" })).toHaveCount(mode === "broken" ? 1 : 0);
      await page.screenshot({ path: testInfo.outputPath(`voice-sheet-${mode}.png`) });
      const before = stream().length;
      await area.fill("make it\nso\x1b");
      await sheet.getByRole("button", { name: "Insert" }).click();
      await expect(sheet).toHaveCount(0);
      await expect.poll(() => stream().slice(before)).toContain("make it so");
      expect(stream().slice(before).replace(/\x1b\[20[01]~/g, "")).not.toMatch(/[\x00-\x1f\x7f]/);
      await expect(page.locator(".af-pane-host .xterm-helper-textarea").first()).toBeFocused();
    } finally {
      await done();
    }
  });
}

// The button never moves its neighbours: the same box at rest, starting,
// listening and finishing, on a desktop and at 320px. Its words share one
// grid cell, and the phone shows the microphone alone.
for (const phone of [false, true]) {
  test(`#8736 the voice button keeps one width in every state (${phone ? "phone 320px" : "desktop"})`, async ({ browser, request }) => {
    const { page, mic, done } = await setup(browser, request, "works", { phone, dark: false });
    try {
      const size = async () => { const b = (await mic.boundingBox())!; return [Math.round(b.width * 10) / 10, Math.round(b.height * 10) / 10]; };
      const rest = await size();
      await mic.click();
      const notice = page.getByRole("dialog", { name: "Voice input" });
      await expect(notice).toBeVisible();
      await expect(mic).toHaveAttribute("data-state", "starting");
      expect(await size(), "starting").toEqual(rest);
      await notice.getByRole("button", { name: "Continue" }).click();
      await expect(mic).toHaveAttribute("data-state", "listening");
      expect(await size(), "listening").toEqual(rest);
      await page.evaluate(() => { (window as unknown as Record<string, unknown>).__voiceStopDelay = 2000; });
      await mic.click();
      await expect(mic).toHaveAttribute("data-state", "finishing");
      expect(await size(), "finishing").toEqual(rest);
      await expect(mic).toHaveAttribute("data-state", "idle", { timeout: 5000 });
      expect(await size(), "back at rest").toEqual(rest);
    } finally {
      await done();
    }
  });
}

// Only the Sessions view has a terminal: the app-bar button is not on Tasks or
// Config, and comes back with the session.
test("#8736 desktop: the voice button shows only in the Sessions view", async ({ browser, request }) => {
  const { page, mic, done } = await setup(browser, request, "works", { phone: false, dark: false });
  try {
    for (const view of ["Tasks", "Config"]) {
      await page.getByRole("tab", { name: view, exact: true }).click();
      await expect(page.locator(".af-term-voice"), `hidden on ${view}`).toBeHidden();
    }
    await page.getByRole("tab", { name: "Sessions", exact: true }).click();
    await expect(mic, "back with the session").toBeVisible();
  } finally {
    await done();
  }
});

// A microphone never stays on out of sight: leaving Sessions, or a dialog over
// the terminal, stops listening, and nothing said afterwards is typed.
test("#8736 desktop: switching to Tasks or Config, or opening a dialog, stops listening", async ({ browser, request }) => {
  const { page, stream, mic, done } = await setup(browser, request, "works", { phone: false, dark: false });
  try {
    await mic.click();
    await page.getByRole("dialog", { name: "Voice input" }).getByRole("button", { name: "Continue" }).click();
    await expect(mic).toHaveAttribute("data-state", "listening");
    const before = stream().length;
    await page.getByRole("tab", { name: "Tasks", exact: true }).click();
    await expect(page.locator(".af-term-voice")).toHaveAttribute("data-state", "idle");
    await say(page, "said on tasks");
    await page.getByRole("tab", { name: "Config", exact: true }).click();
    await expect(page.locator(".af-term-voice")).toHaveAttribute("data-state", "idle");
    await say(page, "said on config");
    await page.waitForTimeout(200);
    expect(stream().slice(before), "nothing typed out of sight").toBe("");

    await page.getByRole("tab", { name: "Sessions", exact: true }).click();
    await mic.click();
    await expect(mic).toHaveAttribute("data-state", "listening");
    await page.getByRole("button", { name: "Keyboard shortcuts", exact: true }).click();
    await expect(page.locator('[aria-modal="true"]').first()).toBeVisible();
    await expect(page.locator(".af-term-voice")).toHaveAttribute("data-state", "idle");
    await say(page, "said behind a dialog");
    await page.waitForTimeout(200);
    expect(stream().slice(before), "nothing typed behind a dialog").toBe("");
  } finally {
    await done();
  }
});
