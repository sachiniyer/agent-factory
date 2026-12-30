import { expect, test, type APIRequestContext, type Page, type TestInfo } from "@playwright/test";
import { seededTabs } from "./seeded-tabs.js";

// #8952: a web tab's "Tell the agent" box. It opens over the page, sends
// through /v1/SendPrompt with one line naming the tab, keeps the user on the
// page, says what happened, and keeps the text unless it was delivered. The
// bar stays one line on a phone, and the box sits inside the visible area.
// Runs in Chromium and WebKit (playwright.config.ts).
//
// Each test writes a screenshot into its output dir, which CI uploads as the
// web-selftest-artifacts artifact.

const sessionA = process.env.AF_WEB_SESSION_A ?? "probe-a";
// As the daemon stores it: a tab name is kept to [A-Za-z0-9_-]
// (session/tab_names.go sanitizeTabName), and the prefix uses the stored name.
const NAME = "Login-page";
// External, so the pane frames nothing and makes no request of its own.
const URL_ = "https://example.invalid/login?next=%2Fhome#form";
const PREFIX = `About the web tab "${NAME}" (opened at ${URL_}):`;
const roster = seededTabs();
// The app's service worker controls the page, and WebKit does not let
// page.route see a controlled page's requests, though sw.js passes /v1 on.
test.use({ serviceWorkers: "block" });

async function openWebTab(page: Page, request: APIRequestContext): Promise<string> {
  const snap = await (await request.post("/v1/Snapshot", { data: { repo_id: "" } })).json();
  const session = snap.data.instances.find((s: { title: string }) => s.title === sessionA);
  expect(session?.id, `session ${sessionA} must be in the Snapshot`).toBeTruthy();
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto(`/#/session/${encodeURIComponent(session.id)}`);
  await page.locator("#app[data-af-resync-settled]").waitFor();
  const base = await roster.enter(page);
  const created = await request.post("/v1/CreateTab", { data: { id: session.id, title: "", repo_id: "", kind: "web", url: URL_, name: NAME } });
  expect(created.ok(), await created.text()).toBeTruthy();
  const tabs = page.locator(".af-tabbar .af-tab");
  await expect(tabs).toHaveCount(base + 1);
  await tabs.nth(base).click();
  await expect(page.locator(".af-webpane-tell")).toBeVisible();
  return session.id as string;
}

async function shot(page: Page, info: TestInfo, name: string): Promise<void> {
  await page.screenshot({ path: info.outputPath(`${name}-${info.project.name}.png`) });
}

function reply(status: string) {
  return { status: 200, contentType: "application/json", body: JSON.stringify({ data: { ok: true, status } }) };
}

test("#8952 the box sends to the agent with the tab's line in front, and the page stays", async ({ page, request }, info) => {
  const id = await openWebTab(page, request);
  const url = page.url();
  await page.locator(".af-webpane-tell").click();
  const box = page.locator(".af-tell");
  const text = box.locator("textarea");
  await expect(text).toBeFocused();
  await expect(page.locator(".af-webpane-tell")).toHaveAttribute("aria-expanded", "true");
  await page.keyboard.type("The submit button is cut off");
  await page.keyboard.press("Shift+Enter");
  await page.keyboard.type("on the right");
  await expect(text).toHaveValue("The submit button is cut off\non the right");
  await shot(page, info, "tell-desktop");

  // The real route, to the fixture's live session.
  const sent = page.waitForRequest("**/v1/SendPrompt");
  const answered = page.waitForResponse("**/v1/SendPrompt");
  await page.keyboard.press("Enter");
  const body = (await sent).postDataJSON();
  expect(body.id).toBe(id);
  expect(body.prompt).toBe(`${PREFIX}\nThe submit button is cut off\non the right`);
  const result = (await (await answered).json()).data;
  const status = box.locator(".af-tell-status");
  if (result?.status === "delivered") {
    await expect(status).toHaveText("Delivered to the agent");
    await expect(text).toHaveValue("");
  } else {
    await expect(status).toContainText(/could not confirm delivery|Not delivered/);
    await expect(text).toHaveValue("The submit button is cut off\non the right");
  }
  expect(page.url()).toBe(url);
  await expect(page.locator(".af-webpane")).toBeVisible();
  await expect(box).toBeVisible();
});

test("#8952 a failed send keeps the text, a delivered one clears it, and Esc keeps the draft", async ({ page, request }, info) => {
  await openWebTab(page, request);
  await page.locator(".af-webpane-tell").click();
  const box = page.locator(".af-tell");
  const text = box.locator("textarea");
  const status = box.locator(".af-tell-status");
  await text.fill("Logo overlaps the menu");

  await page.route("**/v1/SendPrompt", (route) => route.fulfill({
    status: 409,
    contentType: "application/json",
    body: JSON.stringify({ error: { message: `target session "${sessionA}" is Lost; prompt not delivered` } }),
  }));
  await page.keyboard.press("Enter");
  await expect(status).toHaveText(`Not delivered · target session "${sessionA}" is Lost; prompt not delivered`);
  await expect(text).toHaveValue("Logo overlaps the menu");
  await shot(page, info, "tell-refused");

  for (const unproven of ["sent-unverified", "could-not-confirm", "not-delivered"]) {
    await page.unroute("**/v1/SendPrompt");
    await page.route("**/v1/SendPrompt", (route) => route.fulfill(reply(unproven)));
    await box.locator(".af-tell-send").click();
    // The disabled Send hands focus back to the text, so Enter still sends.
    await expect(text).toBeFocused();
    await expect(status).toContainText(unproven === "not-delivered" ? "Not delivered · " : "could not confirm delivery");
    await expect(text).toHaveValue("Logo overlaps the menu");
  }

  await page.unroute("**/v1/SendPrompt");
  await page.route("**/v1/SendPrompt", (route) => route.fulfill(reply("delivered")));
  await page.keyboard.press("Enter");
  await expect(status).toHaveText("Delivered to the agent");
  await expect(text).toHaveValue("");

  await text.fill("half a thought");
  await page.keyboard.press("Escape");
  await expect(box).toHaveCount(0);
  await expect(page.locator(".af-webpane-tell")).toBeFocused();
  await page.locator(".af-webpane-tell").click();
  await expect(page.locator(".af-tell textarea")).toHaveValue("half a thought");
  await page.locator(".af-tell-close").click();
  await expect(page.locator(".af-tell")).toHaveCount(0);
});

for (const width of [320, 390]) {
  test(`#8952 at ${width} px the bar stays on one line and the box fits on screen`, async ({ page, request }, info) => {
    await openWebTab(page, request);
    await page.setViewportSize({ width, height: 700 });
    const bar = page.locator(".af-webpane-bar");
    const button = page.locator(".af-webpane-tell");
    await expect(button).toBeVisible();
    await expect(button).toHaveAccessibleName("Tell the agent");
    const tops = await bar.evaluate((el) => [...el.children]
      .filter((c) => (c as HTMLElement).offsetParent !== null)
      .map((c) => Math.round(c.getBoundingClientRect().top + c.getBoundingClientRect().height / 2)));
    expect(Math.max(...tops) - Math.min(...tops), `bar items on one line: ${tops}`).toBeLessThanOrEqual(2);
    expect(await bar.evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true);
    const barBox = (await bar.boundingBox())!;
    expect(barBox.x + barBox.width).toBeLessThanOrEqual(width);

    await button.click();
    const box = page.locator(".af-tell");
    await expect(box).toBeVisible();
    await page.keyboard.type("Too much padding above the form");
    const r = (await box.boundingBox())!;
    expect(r.x).toBeGreaterThanOrEqual(0);
    expect(r.x + r.width).toBeLessThanOrEqual(width + 0.5);
    expect(r.y + r.height).toBeLessThanOrEqual(700 + 0.5);
    // The phone's rule that hides the app bar's microphone off a terminal must
    // not hide the box's: on a phone it is the only one.
    await expect(box.locator(".af-tell-voice")).toBeVisible();
    for (const control of [".af-tell-send", ".af-tell-close", ".af-tell-voice"]) {
      const c = (await box.locator(control).boundingBox())!;
      expect(c.x + c.width, control).toBeLessThanOrEqual(width + 0.5);
    }
    await shot(page, info, `tell-${width}`);
    await page.locator(".af-tell-close").click();
  });
}

test("#8952 a send in flight survives closing and reopening the box, with Send off, then shows its result", async ({ page, request }) => {
  await openWebTab(page, request);
  let release!: () => void;
  const held = new Promise<void>((r) => { release = r; });
  let calls = 0;
  await page.route("**/v1/SendPrompt", async (route) => {
    calls += 1;
    await held;
    await route.fulfill(reply("delivered"));
  });
  await page.locator(".af-webpane-tell").click();
  const text = page.locator(".af-tell textarea");
  await text.fill("The footer covers the button");
  await page.keyboard.press("Enter");
  await expect(page.locator(".af-tell-status")).toHaveText("Sending…");
  await expect(page.locator(".af-tell-send")).toBeDisabled();
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-tell")).toHaveCount(0);

  await page.locator(".af-webpane-tell").click();
  await expect(page.locator(".af-tell-status")).toHaveText(/Sending…|Waiting for the session to answer…/);
  await expect(page.locator(".af-tell-send")).toBeDisabled();
  await expect(text).toHaveValue("The footer covers the button");
  await page.keyboard.press("Enter");
  release();
  await expect(page.locator(".af-tell-status")).toHaveText("Delivered to the agent");
  await expect(page.locator(".af-tell-send")).toBeEnabled();
  await expect(text).toHaveValue("");
  expect(calls, "the reopened box must not send the text a second time").toBe(1);
  await page.locator(".af-tell-close").click();
});
