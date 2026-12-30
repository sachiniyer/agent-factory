import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type Frame, type Page, type TestInfo } from "@playwright/test";

// #8944: a same-machine viewer's web tab lives at its own loopback port, with
// the web UI at http://127.0.0.1 and at http://localhost, with the token off
// and on, in Chromium and WebKit (playwright.config.ts). Page fetch, storage
// and Open all work there.

const afBin = process.env.AF_BIN;
const pool = process.env.AF_POOL_PORTS;
const appPort = process.env.AF_POOL_APP_PORT;
const sessionTitle = process.env.AF_WEB_SESSION_POOL ?? "probe-pool";
const repo = process.env.AF_MOCK_REPO;
const afHome = process.env.AGENT_FACTORY_HOME;
const baseURL = process.env.AF_WEB_BASE_URL;

test.skip(!afBin || !pool || !appPort || !repo || !afHome || !baseURL, "set only by web-selftest-entry.sh");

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

function uiBase(host: string): string {
  const u = new URL(baseURL as string);
  u.hostname = host;
  return u.origin;
}

function inPool(port: number): boolean {
  const [lo, hi] = (pool as string).split("-").map(Number);
  return port >= lo && port <= hi;
}

async function signIn(page: Page, base: string, token: string): Promise<void> {
  await page.goto(`${base}/`);
  if (token === "") return;
  await expect(page.locator("#af-token")).toBeVisible();
  await page.locator("#af-token").fill(token);
  await page.locator(".af-login-form button[type=submit]").click();
  await expect(page.locator(".af-app")).toBeVisible();
}

async function openSession(page: Page, base: string, token: string): Promise<void> {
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

function ownPort(url: string, host: string): number {
  const u = new URL(url);
  expect(u.hostname, `the tab's frame is at ${url}`).toBe(host);
  expect(u.pathname).toBe("/a/");
  const port = Number(u.port);
  expect(inPool(port), `port ${port} is in the pool ${pool}`).toBe(true);
  return port;
}

for (const host of ["127.0.0.1", "localhost"]) {
  for (const tokenOn of [false, true]) {
    test(`#8944: a web tab at its own port works at http://${host}, token ${tokenOn ? "on" : "off"}`, async ({ page }, info: TestInfo) => {
      const name = `lp-${host === "localhost" ? "l" : "i"}${tokenOn ? "t" : "n"}-${info.project.name}`;
      af("sessions", "tab-create", "--repo", repo as string, sessionTitle, "--kind", "web", "--url", `http://127.0.0.1:${appPort}/a/`, "--name", name);
      setKey("network.tab_origin_ports", pool as string);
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
        await expect.poll(() => new URL(frame.url()).hostname).toBe(host);
        ownPort(frame.url(), host);
        await expect(frame.locator("#fetch")).toHaveText("data:a");
        await expect(frame.locator("#store")).toHaveText(/^visits=\d+$/);
        await expect(page.locator(".af-webpane-notice")).toHaveCount(0);

        const [popup] = await Promise.all([page.waitForEvent("popup"), page.locator(".af-webpane-open").click()]);
        try {
          await expect.poll(() => popup.url()).toMatch(new RegExp(`^http://${host.replace(/\./g, "\\.")}:\\d+/a/$`));
          ownPort(popup.url(), host);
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
        setKey("network.tab_origin_ports", null);
        try {
          af("sessions", "tab-delete", "--repo", repo as string, sessionTitle, "--name", name);
        } catch {
          // already gone
        }
      }
    });
  }
}
