import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type Frame, type Page, type TestInfo } from "@playwright/test";

// #8944: a same-machine viewer's web tab lives at its own loopback port, with
// the web UI at http://127.0.0.1 and at http://localhost, with the token off
// and on, in Chromium and WebKit (playwright.config.ts). Page fetch, storage
// and Open all work there. Proven for an explicit pool (the premise, which ran
// first on the unchanged base) and for the default pool an unset key gives.
// Where the default pool's port cannot be reached, or the web UI is not at a
// loopback address, the tab and Open stay on the mirror.
//
// The harness starts with network.tab_origin_ports "off"; each test puts that
// back when it is done.

const afBin = process.env.AF_BIN;
// Its own explicit pool, apart from AF_POOL_PORTS, so its web tabs never use up
// the ports tab-origin-pool.spec.ts gives an editor.
const pool = process.env.AF_LOOPBACK_POOL_PORTS;
const appPort = process.env.AF_POOL_APP_PORT;
const sessionTitle = process.env.AF_WEB_SESSION_POOL ?? "probe-pool";
const repo = process.env.AF_MOCK_REPO;
const afHome = process.env.AGENT_FACTORY_HOME;
const baseURL = process.env.AF_WEB_BASE_URL;
const lanHost = process.env.AF_LAN_HOST;

test.skip(!afBin || !pool || !appPort || !repo || !afHome || !baseURL, "set only by web-selftest-entry.sh");

/** Where the default pool can lie (config.DefaultTabOriginPorts). */
const DEFAULT_LO = 20000;
const DEFAULT_HI = 24799;

type PoolMode = "explicit" | "default";

function af(...args: string[]): string {
  return execFileSync(afBin as string, args, { stdio: "pipe", encoding: "utf8" });
}

function setKey(key: string, value: string | null): void {
  if (value === null) {
    try {
      af("config", "unset", key);
    } catch {
      // already unset
    }
  } else af("config", "set", key, value);
}

function setPool(mode: PoolMode | "off"): void {
  if (mode === "default") setKey("network.tab_origin_ports", null);
  else setKey("network.tab_origin_ports", mode === "off" ? "off" : (pool as string));
}

function uiBase(host: string): string {
  const u = new URL(baseURL as string);
  u.hostname = host;
  return u.origin;
}

function inPool(port: number, mode: PoolMode): boolean {
  const [lo, hi] = mode === "explicit" ? (pool as string).split("-").map(Number) : [DEFAULT_LO, DEFAULT_HI];
  return port >= lo && port <= hi;
}

function createTab(name: string): void {
  af("sessions", "tab-create", "--repo", repo as string, sessionTitle, "--kind", "web", "--url", `http://127.0.0.1:${appPort}/a/`, "--name", name);
}

function deleteTab(name: string): void {
  try {
    af("sessions", "tab-delete", "--repo", repo as string, sessionTitle, "--name", name);
  } catch {
    // already gone
  }
}

async function signIn(page: Page, base: string, token: string): Promise<void> {
  await page.goto(`${base}/`);
  if (token === "") return;
  await expect(page.locator("#af-token")).toBeVisible();
  await page.locator("#af-token").fill(token);
  await page.locator(".af-login-form button[type=submit]").click();
  await expect(page.locator(".af-app")).toBeVisible();
}

async function openSession(page: Page, base: string, token = ""): Promise<void> {
  const headers: Record<string, string> = token === "" ? {} : { Authorization: `Bearer ${token}` };
  const snap = await (await page.request.post(`${base}/v1/Snapshot`, { data: { repo_id: "" }, headers })).json();
  const selected = snap.data.instances.find((s: { title: string }) => s.title === sessionTitle);
  expect(selected?.id).toBeTruthy();
  await page.goto(`${base}/#/session/${encodeURIComponent(selected.id)}`);
  await page.locator("#app[data-af-resync-settled]").waitFor();
}

async function openTab(page: Page, name: string): Promise<Frame> {
  await page.locator(".af-tabbar .af-tab", { hasText: name }).click();
  const iframe = page.locator(".af-term-host iframe.af-webframe");
  await expect(iframe).toHaveCount(1);
  await expect(iframe).toHaveAttribute("src", /./);
  const frame = await (await iframe.elementHandle())!.contentFrame();
  expect(frame).toBeTruthy();
  await expect.poll(() => frame!.url()).not.toBe("about:blank");
  return frame!;
}

/** Waits until url() is the tab's page on its own port of `host` (a first visit
 *  passes through the bootstrap's clear page first), then checks the port. */
async function expectOwnPort(url: () => string, host: string, mode: PoolMode): Promise<void> {
  await expect.poll(() => {
    const u = new URL(url());
    return `${u.hostname} ${u.pathname}`;
  }).toBe(`${host} /a/`);
  const port = Number(new URL(url()).port);
  expect(inPool(port, mode), `port ${port} is in the ${mode} pool`).toBe(true);
}

async function expectMirror(url: () => string): Promise<void> {
  await expect.poll(() => new URL(url()).pathname).toMatch(/^\/v1\/webtab\//);
}

for (const mode of ["explicit", "default"] as const) {
  for (const host of ["127.0.0.1", "localhost"]) {
    for (const tokenOn of [false, true]) {
      test(`#8944: a web tab on its own port of the ${mode} pool works at http://${host}, token ${tokenOn ? "on" : "off"}`, async ({ page }, info: TestInfo) => {
        const name = `lp-${mode[0]}${host === "localhost" ? "l" : "i"}${tokenOn ? "t" : "n"}-${info.project.name}`;
        createTab(name);
        setPool(mode);
        let token = "";
        if (tokenOn) {
          token = readFileSync(join(afHome as string, "daemon-token"), "utf8").trim();
          setKey("network.require_token", "true");
          setKey("network.require_loopback_token", "true");
        }
        const base = uiBase(host);
        try {
          await signIn(page, base, token);
          await openSession(page, base, token);
          const frame = await openTab(page, name);
          await expectOwnPort(() => frame.url(), host, mode);
          await expect(frame.locator("#fetch")).toHaveText("data:a");
          await expect(frame.locator("#store")).toHaveText(/^visits=\d+$/);
          await expect(page.locator(".af-webpane-notice")).toHaveCount(0);

          const [popup] = await Promise.all([page.waitForEvent("popup"), page.locator(".af-webpane-open").click()]);
          try {
            await expectOwnPort(() => popup.url(), host, mode);
            await expect(popup.locator("#fetch")).toHaveText("data:a");
            await expect(popup.locator("#store")).toHaveText(/^visits=\d+$/);
          } finally {
            await popup.close();
          }
        } finally {
          if (tokenOn) {
            setKey("network.require_loopback_token", null);
            setKey("network.require_token", null);
          }
          setPool("off");
          deleteTab(name);
        }
      });
    }
  }
}

/** Counts the page's own asks for a web tab's port. A wrapper around the call
 *  the pane makes, not page.route: in WebKit page.route did not see this POST
 *  (see tab-origin-pool.spec.ts). Starts at 0 on every load. */
async function countTabOriginAsks(page: Page): Promise<() => Promise<number>> {
  await page.addInitScript(() => {
    const w = window as unknown as { __afTabOriginAsks: number };
    w.__afTabOriginAsks = 0;
    const real = window.fetch.bind(window);
    window.fetch = (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (url.includes("/v1/tab-origin?")) w.__afTabOriginAsks++;
      return real(input, init);
    };
  });
  return () => page.evaluate(() => (window as unknown as { __afTabOriginAsks?: number }).__afTabOriginAsks ?? 0);
}

test("#8944: a default-pool port this browser cannot reach keeps the tab and Open on the mirror, and later panes skip the pool", async ({ page }, info) => {
  const name = `lp-unreach-${info.project.name}`;
  const second = `lp-unreach2-${info.project.name}`;
  createTab(name);
  createTab(second);
  setPool("default");
  // The framed probe never answers, as for a viewer behind an SSH tunnel that
  // forwards only the web UI's port: same loopback address, unreachable ports.
  await page.route("**/_af/editor-probe**", (route) => route.abort());
  const asks = await countTabOriginAsks(page);
  try {
    await openSession(page, uiBase("127.0.0.1"));
    const frame = await openTab(page, name);
    await expectMirror(() => frame.url());
    await expect(frame.locator("#label")).toHaveText("a");
    expect(await asks(), "the first pane asked for its port").toBeGreaterThan(0);
    // Nobody exposed the default pool, so there is no "unreachable" notice. The
    // mirror's own hint for this page (its fetch() is refused there) may show,
    // as it does with the pool off: the tab is no worse off than before.
    await page.waitForTimeout(3000);
    await expect(page.locator(".af-webpane-notice[data-kind='unreachable']")).toHaveCount(0);
    await expect(page.locator(".af-webpane-notice:not([data-kind='blocked'])")).toHaveCount(0);
    const [popup] = await Promise.all([page.waitForEvent("popup"), page.locator(".af-webpane-open").click()]);
    try {
      await expectMirror(() => popup.url());
      await expect(popup.locator("#label")).toHaveText("a");
    } finally {
      await popup.close();
    }

    // The page remembers: a second pane goes straight to the mirror, with no ask.
    const before = await asks();
    const frame2 = await openTab(page, second);
    await expectMirror(() => frame2.url());
    await expect(frame2.locator("#label")).toHaveText("a");
    await page.waitForTimeout(1000);
    expect(await asks(), "a second pane made no /v1/tab-origin request").toBe(before);

    // A reload forgets and tries again.
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    const frame3 = await openTab(page, second);
    await expect.poll(asks, { message: "the reloaded page asked again" }).toBeGreaterThan(0);
    await expectMirror(() => frame3.url());
  } finally {
    await page.unrouteAll({ behavior: "ignoreErrors" });
    setPool("off");
    deleteTab(name);
    deleteTab(second);
  }
});

test("#8944: a web UI at a non-loopback address is not offered the default pool", async ({ page }, info) => {
  expect(lanHost, "web-selftest-entry.sh exports the container's own address as AF_LAN_HOST").toBeTruthy();
  const name = `lp-lan-${info.project.name}`;
  createTab(name);
  setKey("network.allowed_hosts", lanHost as string);
  setPool("default");
  try {
    await openSession(page, `http://${lanHost}:${new URL(baseURL as string).port}`);
    const frame = await openTab(page, name);
    await expectMirror(() => frame.url());
    const [popup] = await Promise.all([page.waitForEvent("popup"), page.locator(".af-webpane-open").click()]);
    try {
      await expectMirror(() => popup.url());
    } finally {
      await popup.close();
    }
  } finally {
    setPool("off");
    setKey("network.allowed_hosts", null);
    deleteTab(name);
  }
});
