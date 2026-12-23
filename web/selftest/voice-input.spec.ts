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
    stop(): void { setTimeout(() => { this.say("last word"); this.onend?.(null); }, 30); }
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

for (const [phone, dark] of [[false, false], [false, true], [true, false], [true, true]] as const) {
  const where = `${phone ? "phone 320px" : "desktop"} ${dark ? "dark" : "light"}`;
  test(`#8736 voice input types final words, never Enter, and Esc stops without reaching the agent (${where})`, async ({ browser, request }, testInfo) => {
    const { page, stream, mic, done } = await setup(browser, request, "works", { phone, dark });
    try {
      await expect(mic).toHaveAttribute("aria-pressed", "false");
      if (phone) {
        const box = (await mic.boundingBox())!;
        expect(box.height, "the phone button is a 44px target").toBeGreaterThanOrEqual(43.99);
        expect(box.x + box.width, "the button stays on screen at 320px").toBeLessThanOrEqual(320.01);
      }
      await mic.click();
      // First use, off the device: one sentence, before any listening.
      const notice = page.getByRole("dialog", { name: "Voice input" });
      await expect(notice).toContainText("Your browser may send audio to its maker to turn it into text.");
      await notice.getByRole("button", { name: "Continue" }).click();
      await expect(mic).toHaveAttribute("aria-pressed", "true");
      await expect(mic).toHaveText("Listening");
      await expect(page.locator(".af-pane-host .xterm-helper-textarea").first(), "Enter must send after a click").toBeFocused();
      await page.screenshot({ path: testInfo.outputPath(`voice-listening-${phone ? "phone" : "desktop"}-${dark ? "dark" : "light"}.png`) });

      const before = stream().length;
      await say(page, "hello\r\nworld\x1b[A\x03");
      await say(page, "again");
      await expect.poll(() => stream().slice(before)).toContain("hello world [A");
      await expect.poll(() => stream().slice(before)).toContain(" again");
      const typed = stream().slice(before).replace(/\x1b\[20[01]~/g, "");
      expect(typed, "nothing recognised can submit or drive the terminal").not.toMatch(/[\x00-\x1f\x7f]/);

      const beforeEsc = stream().length;
      await page.keyboard.press("Escape");
      await expect(mic).toHaveAttribute("aria-pressed", "false");
      await page.waitForTimeout(200);
      expect(stream().slice(beforeEsc), "Esc while listening never reaches the agent").toBe("");

      // A click stops gracefully: the last word, arriving after it, is kept.
      await mic.click();
      await expect(mic).toHaveText("Listening");
      await mic.click();
      await expect.poll(() => stream()).toContain(" last word");
      await expect(mic).toHaveAttribute("aria-pressed", "false");
      expect(stream(), "voice input never sends Enter").not.toMatch(/again\r|word\r/);
      if (!phone && !dark) await page.screenshot({ path: testInfo.outputPath("voice-idle-desktop-light.png") });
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
