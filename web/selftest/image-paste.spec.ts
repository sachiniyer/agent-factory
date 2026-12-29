import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { phoneInputStream } from "./phone-keybar.js";

// #8902: an image pasted into a session terminal reaches the PTY as exactly ONE
// bracketed paste holding the saved file's path — against the real xterm, the
// real daemon route and the fixture's local session. Without the capture
// handler stopping the event, xterm's own paste listener (which ignores
// defaultPrevented) sends an empty ESC[200~ESC[201~ first, and Claude Code reads
// an empty paste as "attach an image from your own clipboard".
//
// The fixture agent is `cat` with tty echo on, so a typed line comes back as
// raw output: typing ESC[?2004h + Enter turns xterm's bracketed-paste mode on,
// the mode real agents run in, and ESC[?2004l + Enter turns it off again so the
// replayed scrollback leaves later specs as they were.

const PNG = [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52];

async function attach(page: Page, request: APIRequestContext): Promise<string> {
  const resp = await request.post("/v1/Snapshot", { data: { repo_id: "" } });
  const body = await resp.json();
  const title = process.env.AF_WEB_SESSION_A ?? "probe-a";
  const found = (body?.data?.instances ?? []).find((s: { title: string }) => s.title === title);
  expect(found?.id, `session ${title} must be in the Snapshot`).toBeTruthy();
  await page.goto(`/#/session/${encodeURIComponent(found.id)}`);
  await expect(page.locator(".af-term-host .xterm").first()).toBeVisible();
  return found.id as string;
}

/** Dispatches a paste on xterm's helper textarea, as a browser does for Ctrl+V. */
async function paste(page: Page, what: { text?: string; png?: number[] }): Promise<void> {
  await page.locator(".af-term-host .xterm-helper-textarea").first().evaluate((el, w) => {
    const data = new DataTransfer();
    if (w.text !== undefined) data.setData("text/plain", w.text);
    if (w.png) data.items.add(new File([new Uint8Array(w.png)], "screenshot.png", { type: "image/png" }));
    el.dispatchEvent(new ClipboardEvent("paste", { clipboardData: data, bubbles: true, cancelable: true }));
  }, what);
}

/** Types ESC + rest + Enter into the terminal: cat sends the line back raw. */
async function typeLine(page: Page, rest: string): Promise<void> {
  const textarea = page.locator(".af-term-host .xterm-helper-textarea").first();
  await textarea.focus();
  await page.keyboard.press("Escape");
  await page.keyboard.type(rest);
  await page.keyboard.press("Enter");
}

test("#8902 an image paste reaches the PTY as exactly one bracketed paste, holding the saved path", async ({ page, request }) => {
  const stream = phoneInputStream(page);
  await attach(page, request);
  await typeLine(page, "[?2004h");
  try {
    // Wait until xterm really is in bracketed-paste mode: a text paste comes
    // back wrapped. Re-send the mode line if the first one raced the attach.
    await expect(async () => {
      const before = stream().length;
      await paste(page, { text: "af-bracket-probe" });
      await expect.poll(() => stream().slice(before), { timeout: 1500 }).toContain("af-bracket-probe");
      if (!stream().slice(before).includes("\x1b[200~af-bracket-probe\x1b[201~")) {
        await typeLine(page, "[?2004h");
        throw new Error("bracketed paste not on yet");
      }
    }).toPass({ timeout: 15_000 });
    await page.keyboard.press("Enter"); // flush the probe text out of cat's line

    const before = stream().length;
    await paste(page, { png: PNG });
    await expect.poll(() => stream().slice(before), { timeout: 20_000 }).toContain("\x1b[201~");
    await page.waitForTimeout(600); // anything else xterm meant to send has arrived by now
    const sent = stream().slice(before);
    const pastes = [...sent.matchAll(/\x1b\[200~([\s\S]*?)\x1b\[201~/g)].map((m) => m[1]);
    expect(pastes, `exactly one bracketed paste must reach the PTY; got ${JSON.stringify(sent)}`).toHaveLength(1);
    expect(pastes[0]).toMatch(/^\/\S*\/af-images\/[^/\s]+\/image-[0-9a-f]{16}\.png$/);
    expect(sent.replace(/\x1b\[200~[\s\S]*?\x1b\[201~/, ""), "nothing but the paste is sent").toBe("");
  } finally {
    await page.keyboard.press("Enter");
    await typeLine(page, "[?2004l");
  }
});
