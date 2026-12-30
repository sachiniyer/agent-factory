import { execFileSync } from "node:child_process";
import { readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";
import { expect, test, type Frame, type Page, type Request, type TestInfo } from "@playwright/test";

// #8816: a plain local site works in a web tab, from another device too, without
// changing its server. Each web tab gets a port of its own from
// network.tab_origin_ports, so its page has a real origin: its own fetch() calls,
// localStorage, absolute asset paths and WebSockets all work. Where the pool is
// off, the tab stays on the shared mirror, and a pane notice names the next step
// when the page's own requests are refused.
//
// Runs in Chromium AND WebKit (playwright.config.ts): the owner views af from
// Brave on an iPhone behind tailscale serve, where *.localhost origins are no
// help, so the pool — and the key cookie it rides on inside the tab's iframe —
// has to work in WebKit. The web UI here is http://127.0.0.1:<ui port> and the
// pool ports are other ports of the same host, which is the same-site shape a
// tailscale serve front door has.
//
// Tabs are created per browser project and deleted afterwards, so the two passes
// never share a tab, an allocation or the daemon's per-tab event rate limit.

const afBin = process.env.AF_BIN;
const pool = process.env.AF_POOL_PORTS;
const appPort = process.env.AF_POOL_APP_PORT;
const sessionTitle = process.env.AF_WEB_SESSION_POOL ?? "probe-pool";
const repo = process.env.AF_MOCK_REPO;
const afHome = process.env.AGENT_FACTORY_HOME;
const lanHost = process.env.AF_LAN_HOST;
const vscodeMarker = process.env.AF_VSCODE_MARKER;

test.skip(!afBin || !pool || !appPort || !repo, "AF_BIN/AF_POOL_PORTS/AF_POOL_APP_PORT are set only by web-selftest-entry.sh");

function af(...args: string[]): string {
  return execFileSync(afBin as string, args, { stdio: "pipe", encoding: "utf8" });
}

/** Sets the pool; "" turns it off, which is what the harness starts with (an
 *  unset key is the default pool, #8944). */
function setPool(value: string): void {
  af("config", "set", "network.tab_origin_ports", value === "" ? "off" : value);
}

/** A tab name unique to this browser project. */
function tabName(info: TestInfo, base: string): string {
  return `${base}-${info.project.name}`;
}

function createTab(name: string, path: string): void {
  af("sessions", "tab-create", "--repo", repo as string, sessionTitle, "--kind", "web", "--url", `http://127.0.0.1:${appPort}/${path}/`, "--name", name);
}

function deleteTab(name: string): void {
  try {
    af("sessions", "tab-delete", "--repo", repo as string, sessionTitle, "--name", name);
  } catch {
    // already gone
  }
}

async function openSession(page: Page, base = ""): Promise<string> {
  const snap = await (await page.request.post("/v1/Snapshot", { data: { repo_id: "" } })).json();
  const selected = snap.data.instances.find((s: { title: string }) => s.title === sessionTitle);
  expect(selected?.id).toBeTruthy();
  await page.goto(`${base}/#/session/${encodeURIComponent(selected.id)}`);
  await page.locator("#app[data-af-resync-settled]").waitFor();
  return selected.id as string;
}

/** Opens the tab named `name` and returns its frame once the frame has loaded
 *  something other than about:blank. */
async function openTab(page: Page, name: string): Promise<Frame> {
  await page.locator(".af-tabbar .af-tab", { hasText: name }).click();
  const iframe = page.locator(".af-term-host iframe.af-webframe");
  await expect(iframe).toHaveCount(1);
  await expect(iframe).toHaveAttribute("src", /./);
  const handle = await iframe.elementHandle();
  const frame = await handle!.contentFrame();
  expect(frame).toBeTruthy();
  await expect.poll(() => frame!.url()).not.toBe("about:blank");
  return frame!;
}

function poolPortOf(url: string): number {
  return Number(new URL(url).port);
}

function poolRange(): [number, number] {
  const [lo, hi] = (pool as string).split("-").map(Number);
  return [lo, hi];
}

/** PR screenshots (#8816): the pane at desktop and phone width, Chromium only.
 *  Written to the test's output dir, which CI uploads as web-selftest-artifacts.
 *  Not an assertion: a screenshot never decides the run. */
async function shoot(page: Page, info: TestInfo, name: string): Promise<void> {
  if (info.project.name !== "chromium") return;
  const size = page.viewportSize();
  for (const [label, width, height] of [["desktop", 1280, 800], ["phone", 390, 844]] as const) {
    await page.setViewportSize({ width, height });
    await page.waitForTimeout(400);
    await page.screenshot({ path: info.outputPath(`pr-${name}-${label}.png`) });
  }
  if (size) await page.setViewportSize(size);
}

/** Frames two children inside `frame`: "own", a page of frame's own origin that
 *  must render (the positive control: framing works here, and the wait was long
 *  enough), and "other", the one under test. Both must exist, so an assertion on
 *  "other" can never pass by finding nothing (#8819 review). */
async function frameOwnAndOther(frame: Frame, own: string, other: string): Promise<{ own: Frame; other: Frame }> {
  await frame.evaluate(({ own, other }) => {
    for (const [name, src] of [["own", own], ["other", other]]) {
      const f = document.createElement("iframe");
      f.name = name;
      f.src = src;
      document.body.append(f);
    }
  }, { own, other });
  await expect.poll(() => frame.childFrames().length).toBe(2);
  // Identified by their <iframe> element's name attribute, which holds whatever
  // the frame's origin or load state; Frame.name() does not (a refused frame in
  // Chromium, and WebKit generally, report it empty).
  const named = new Map<string, Frame>();
  for (const c of frame.childFrames()) {
    const n = await (await c.frameElement()).getAttribute("name");
    if (n) named.set(n, c);
  }
  const byName = (n: string): Frame => {
    const c = named.get(n);
    expect(c, `child frame ${n}`).toBeTruthy();
    return c as Frame;
  };
  const result = { own: byName("own"), other: byName("other") };
  await expect(result.own.locator("#label")).toHaveText("a");
  // The two were inserted together; give the refused one the same time again.
  await frame.page().waitForTimeout(1500);
  return result;
}

test.describe.configure({ mode: "serial" });

test("#8816: a plain static site works on its tab's own port — fetch, localStorage, absolute paths, WebSocket", async ({ page, context }, info) => {
  const a = tabName(info, "pa");
  createTab(a, "a");
  setPool(pool as string);
  try {
    await openSession(page);
    const frame = await openTab(page, a);
    // The tab is on its own origin: a pool port of the UI's own host, at the
    // target's own path.
    await expect.poll(() => frame.url()).toMatch(/^http:\/\/127\.0\.0\.1:\d+\/a\/$/);
    const port = poolPortOf(frame.url());
    const [lo, hi] = poolRange();
    expect(port).toBeGreaterThanOrEqual(lo);
    expect(port).toBeLessThanOrEqual(hi);

    await expect(frame.locator("#fetch")).toHaveText("data:a");
    await expect(frame.locator("#abs")).toHaveText("abs-ok");
    await expect(frame.locator("#ws")).toHaveText("pong");
    await expect(frame.locator("#store")).toHaveText("visits=1");

    // The key cookie the iframe's requests rode on: HttpOnly, SameSite=Strict,
    // named for this port, and set inside the frame (WebKit included).
    const key = (await context.cookies(`http://127.0.0.1:${port}/`)).find((c) => c.name === `af_editor_${port}`);
    expect(key, "the tab's key cookie is stored for its origin").toBeTruthy();
    expect(key!.httpOnly).toBe(true);
    expect(key!.sameSite).toBe("Strict");

    // A reload re-bootstraps and keeps the origin's storage.
    await page.locator(".af-webpane-reload").click();
    await expect(frame.locator("#store")).toHaveText("visits=2");

    // "Open" is GET /v1/tab-open, which the daemon redirects to the tab's own
    // origin at its own path (#8941).
    await expect(page.locator(".af-webpane-open")).toHaveAttribute("href", /^\/v1\/tab-open\?session=/);
    await openLeadsToOwnPort(page);
    // No notice: nothing is wrong.
    await expect(page.locator(".af-webpane-notice")).toHaveCount(0);
    await shoot(page, info, "after-own-origin");
  } finally {
    setPool("");
    deleteTab(a);
  }
});

/** Clicks the pane's Open link and checks the page it opened is the tab on its
 *  own port, at its own path, with working fetch() and localStorage (#8941). */
async function openLeadsToOwnPort(page: Page): Promise<void> {
  // What the route receives, so the reason is pinned and not only the result:
  // WebKit calls a target=_blank link's navigation cross-site, which the guard
  // refuses, and the web UI's script-opened window same-origin (#8941).
  const sites: (string | undefined)[] = [];
  const onRequest = (req: Request): void => {
    if (new URL(req.url()).pathname === "/v1/tab-open") void req.allHeaders().then((h) => sites.push(h["sec-fetch-site"]));
  };
  page.context().on("request", onRequest);
  const [popup] = await Promise.all([page.waitForEvent("popup"), page.locator(".af-webpane-open").click()]);
  try {
    await expect.poll(() => sites.length).toBeGreaterThan(0);
    // Chromium may not report fetch metadata here; where it does, it must agree.
    for (const site of sites) expect([undefined, "same-origin"], `/v1/tab-open saw Sec-Fetch-Site ${site}`).toContain(site);
    if (test.info().project.name === "webkit") expect(sites[0]).toBe("same-origin");
    await expect.poll(() => popup.url()).toMatch(/^http:\/\/127\.0\.0\.1:\d+\/a\/$/);
    const [lo, hi] = poolRange();
    const port = poolPortOf(popup.url());
    expect(port).toBeGreaterThanOrEqual(lo);
    expect(port).toBeLessThanOrEqual(hi);
    await expect(popup.locator("#fetch")).toHaveText("data:a");
    await expect(popup.locator("#store")).toHaveText(/^visits=\d+$/);
    // On the tab's own page, after the redirect: no way back into the web UI.
    expect(await popup.evaluate(() => window.opener === null), "the opened tab has no opener").toBe(true);
  } finally {
    page.context().off("request", onRequest);
    await popup.close();
  }
}

test("#8941: Open leads to the tab's own port even when clicked before the pane has its port", async ({ page }, info) => {
  const a = tabName(info, "oa");
  createTab(a, "a");
  setPool(pool as string);
  // The pane's own ask for a port answers late, so the click lands first. Held in
  // the page itself, by wrapping its fetch, rather than with page.route: in WebKit
  // page.route never saw this POST (Web selftest at 6a0e19c64), while a wrapper
  // around the call the pane makes holds it in every engine, whatever sits
  // between the page and the network. Only this page: the opened one is not held.
  await page.addInitScript(() => {
    const w = window as unknown as { __afHeldTabOrigin: number };
    w.__afHeldTabOrigin = 0;
    const real = window.fetch.bind(window);
    window.fetch = async (input: RequestInfo | URL, init?: RequestInit): Promise<Response> => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (url.includes("/v1/tab-origin?")) {
        w.__afHeldTabOrigin++;
        await new Promise((r) => setTimeout(r, 4000));
      }
      return real(input, init);
    };
  });
  const held = (): Promise<number> => page.evaluate(() => (window as unknown as { __afHeldTabOrigin?: number }).__afHeldTabOrigin ?? 0);
  try {
    await openSession(page);
    await page.locator(".af-tabbar .af-tab", { hasText: a }).click();
    await expect(page.locator(".af-webpane-open")).toBeVisible();
    // The pane asks once its liveness probe has answered, which is quick; the
    // 4 s hold then keeps its port answer back while Open is clicked.
    await expect.poll(held).toBeGreaterThan(0);
    await openLeadsToOwnPort(page);
  } finally {
    setPool("");
    deleteTab(a);
  }
});

test("#8941: Open leads to the tab's own port when the pane's reachability probe fails", async ({ page }, info) => {
  const a = tabName(info, "ob");
  createTab(a, "a");
  setPool(pool as string);
  // The framed probe never answers, so the pane stays on the mirror and says
  // the port is unreachable; Open must still go to the port.
  await page.route("**/_af/editor-probe**", (route) => route.abort());
  try {
    await openSession(page);
    await page.locator(".af-tabbar .af-tab", { hasText: a }).click();
    await expect(page.locator(".af-webpane-notice[data-kind='unreachable']")).toBeVisible({ timeout: 10_000 });
    await expect(page.locator(".af-term-host iframe.af-webframe")).toHaveAttribute("src", /\/v1\/webtab\//);
    await openLeadsToOwnPort(page);
  } finally {
    await page.unrouteAll({ behavior: "ignoreErrors" });
    setPool("");
    deleteTab(a);
  }
});

/** Follows a page the Open link opened by itself (no script): WebKit labels
 *  that navigation cross-site, so it must land on af's click-through page and
 *  reach the tab with one click there; Chromium calls it same-origin and may go
 *  straight in. Either way it must end on the tab's own port with working
 *  fetch() and localStorage. */
async function followLinkNavigation(popup: Page, info: TestInfo): Promise<void> {
  const through = popup.locator("a", { hasText: "Open the web tab" });
  if (info.project.name === "webkit") {
    await expect(through).toBeVisible();
    await expect.poll(() => new URL(popup.url()).pathname).toBe("/v1/tab-open");
    await through.click();
  } else {
    await popup.waitForLoadState("load");
    if (new URL(popup.url()).pathname === "/v1/tab-open") await through.click();
  }
  await expect.poll(() => popup.url()).toMatch(/^http:\/\/127\.0\.0\.1:\d+\/a\/$/);
  await expect(popup.locator("#fetch")).toHaveText("data:a");
  await expect(popup.locator("#store")).toHaveText(/^visits=\d+$/);
}

test("#8941: a modified click on Open reaches the tab, in WebKit through one click on af's own page", async ({ page, context }, info) => {
  const a = tabName(info, "oc");
  createTab(a, "a");
  setPool(pool as string);
  try {
    await openSession(page);
    await openTab(page, a);
    // A modified click is left to the link itself (the web UI's script steps
    // aside), which WebKit labels cross-site: the route answers its static page.
    const [popup] = await Promise.all([context.waitForEvent("page"), page.locator(".af-webpane-open").click({ modifiers: ["ControlOrMeta"] })]);
    try {
      await followLinkNavigation(popup, info);
    } finally {
      await popup.close();
    }
  } finally {
    setPool("");
    deleteTab(a);
  }
});

test("#8941: when the web UI cannot open a window, a plain click on Open still follows the link", async ({ page, context }, info) => {
  const a = tabName(info, "on");
  createTab(a, "a");
  setPool(pool as string);
  try {
    await openSession(page);
    await openTab(page, a);
    // A popup blocker or an embedded browser: window.open gives no window, so
    // the click must not be swallowed.
    await page.evaluate(() => {
      window.open = () => null;
    });
    const [popup] = await Promise.all([context.waitForEvent("page"), page.locator(".af-webpane-open").click()]);
    try {
      await followLinkNavigation(popup, info);
    } finally {
      await popup.close();
    }
  } finally {
    setPool("");
    deleteTab(a);
  }
});

test("#8816: a tab on its own port cannot read another tab, af's API or the web UI's token", async ({ page, context, baseURL }, info) => {
  const a = tabName(info, "ia");
  const b = tabName(info, "ib");
  createTab(a, "a");
  createTab(b, "b");
  setPool(pool as string);
  try {
    await openSession(page);
    const frameB = await openTab(page, b);
    await expect(frameB.locator("#fetch")).toHaveText("data:b");
    const portB = poolPortOf(frameB.url());
    const frameA = await openTab(page, a);
    await expect(frameA.locator("#fetch")).toHaveText("data:a");
    const portA = poolPortOf(frameA.url());
    expect(portA).not.toBe(portB);

    const probes = await frameA.evaluate(async ({ portB, ui }) => {
      const attempt = async (f: () => Promise<unknown>): Promise<string> => {
        try {
          const v = await f();
          return `read:${String(v).slice(0, 40)}`;
        } catch (e) {
          return `refused:${(e as Error).name}`;
        }
      };
      return {
        otherTab: await attempt(() => fetch(`http://127.0.0.1:${portB}/b/data.txt`, { credentials: "include" }).then((r) => r.text())),
        afApi: await attempt(() => fetch(`${ui}/v1/auth-info`, { credentials: "include" }).then((r) => r.text())),
        afSnapshot: await attempt(() => fetch(`${ui}/v1/Snapshot`, { method: "POST", credentials: "include", headers: { "content-type": "application/json" }, body: "{}" }).then((r) => r.text())),
        parentDocument: await attempt(async () => window.parent.document.title),
        parentStorage: await attempt(async () => window.parent.localStorage.length),
      };
    }, { portB, ui: baseURL as string });
    expect(probes.otherTab).toMatch(/^refused:/);
    expect(probes.afApi).toMatch(/^refused:/);
    expect(probes.afSnapshot).toMatch(/^refused:/);
    expect(probes.parentDocument).toMatch(/^refused:/);
    expect(probes.parentStorage).toMatch(/^refused:/);

    // The keys never reached a dev server: no af cookie and no bootstrap token in
    // anything the app served.
    const log = (await (await page.request.get(`http://127.0.0.1:${appPort}/__log`)).json()) as { cookie: string; query: string }[];
    expect(log.length).toBeGreaterThan(0);
    for (const entry of log) {
      expect(entry.cookie).not.toMatch(/af_(editor|webtab|preview)/);
      expect(entry.query).not.toMatch(/(^|&)(t|af_webtab_token|af_preview_token)=/);
    }
    // … nor the daemon's log files.
    // Only the key and epoch cookies are secrets. The probe's throwaway cookie
    // (af_editor_probe_<port>=1) is not, and a one-character value is in any log,
    // which once made this check fail for nothing (#8819). Each secret must be
    // long, so no short value can ever make the absence checks below meaningless.
    const keys = (await context.cookies()).filter((c) => /^af_editor_(epoch_)?\d+$/.test(c.name)).map((c) => c.value);
    expect(keys.length).toBeGreaterThan(0);
    for (const k of keys) expect(k.length, "a pool key or epoch is a long random value").toBeGreaterThanOrEqual(20);
    if (afHome) {
      const logs: string[] = [];
      const walk = (dir: string, depth: number): void => {
        for (const n of readdirSync(dir)) {
          const p = join(dir, n);
          const st = statSync(p);
          if (st.isDirectory() && depth < 2) walk(p, depth + 1);
          else if (st.isFile() && /\.log(\.\d+)?$/.test(n)) logs.push(readFileSync(p, "utf8"));
        }
      };
      walk(afHome, 0);
      for (const text of logs) for (const k of keys) expect(text.includes(k), "a pool key reached a daemon log").toBe(false);
      // … nor a bug report bundle.
      const out = af("bug-report", "--json");
      for (const k of keys) expect(out.includes(k), "a pool key reached af bug-report").toBe(false);
    }
  } finally {
    setPool("");
    deleteTab(a);
    deleteTab(b);
  }
});

test("#8816: a reassigned port shows nothing of its former tab, and a full pool says so", async ({ page }, info) => {
  const [lo] = poolRange();
  const small = `${lo + 4}-${lo + 5}`; // two ports no other test in this file uses
  const first = tabName(info, "ra");
  const keep = tabName(info, "rb");
  const next = tabName(info, "rc");
  const extra = tabName(info, "rd");
  createTab(first, "a");
  createTab(keep, "b");
  setPool(small);
  try {
    await openSession(page);
    let frame = await openTab(page, first);
    await expect(frame.locator("#store")).toHaveText("visits=1");
    const firstPort = poolPortOf(frame.url());
    frame = await openTab(page, keep);
    await expect(frame.locator("#fetch")).toHaveText("data:b");

    // The first tab goes away; a new tab on the same page path takes its port.
    deleteTab(first);
    createTab(next, "a");
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    frame = await openTab(page, next);
    await expect.poll(() => poolPortOf(frame.url())).toBe(firstPort);
    // Same origin, same page, same storage key — but the reassignment cleared it.
    await expect(frame.locator("#store")).toHaveText("visits=1");

    // Every port now belongs to a live tab: the next tab stays on the mirror and
    // the pane says why.
    createTab(extra, "a");
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    await openTab(page, extra);
    const notice = page.locator(".af-webpane-notice[data-kind='pool-full']");
    await expect(notice).toBeVisible();
    await expect(notice).toContainText("network.tab_origin_ports");
    await expect(page.locator(".af-term-host iframe.af-webframe")).toHaveAttribute("src", /\/v1\/webtab\//);
    await shoot(page, info, "after-pool-full");
  } finally {
    setPool("");
    for (const n of [first, keep, next, extra]) deleteTab(n);
  }
});

test("#8816: a page cannot register a service worker on its port, and the next owner's bootstrap reaches the daemon", async ({ page }, info) => {
  const [lo] = poolRange();
  const single = `${lo + 3}-${lo + 3}`; // one port, so the next tab must reuse it
  const first = tabName(info, "sa");
  const next = tabName(info, "sb");
  createTab(first, "sw");
  setPool(single);
  try {
    await openSession(page);
    let frame = await openTab(page, first);
    const port = poolPortOf(frame.url());
    expect(port).toBe(lo + 3);
    // The page asks to register a worker that would answer every navigation on
    // its origin; the port refuses the worker's script, so registration fails.
    // (An engine with no service worker API at all says sw-unavailable; Chromium
    // and WebKit both have it on 127.0.0.1, a secure context, so here it is the
    // refusal that is proven.)
    await expect(frame.locator("#sw")).toHaveText("sw-refused");
    expect(await frame.evaluate(async () => (navigator.serviceWorker ? (await navigator.serviceWorker.getRegistrations()).length : 0))).toBe(0);
    const log = (await (await page.request.get(`http://127.0.0.1:${appPort}/__log`)).json()) as { path: string }[];
    expect(log.some((e) => e.path === "/sw.js"), "the worker script never reached the dev server").toBe(false);

    // The port goes to the next tab: its bootstrap reaches the daemon (the clear
    // page runs and the page is the new tab's, not a hijacked answer).
    deleteTab(first);
    createTab(next, "a");
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    frame = await openTab(page, next);
    await expect.poll(() => poolPortOf(frame.url())).toBe(port);
    await expect(frame.locator("#label")).toHaveText("a");
    await expect(frame.locator("#store")).toHaveText("visits=1");
    expect(await frame.evaluate(async () => (navigator.serviceWorker ? (await navigator.serviceWorker.getRegistrations()).length : 0))).toBe(0);
  } finally {
    setPool("");
    for (const n of [first, next]) deleteTab(n);
  }
});

test("#8816: an editor still loads after a preview tosses cookies at it", async ({ page, context }, info) => {
  test.skip(!vscodeMarker, "AF_VSCODE_MARKER is set only by web-selftest-entry.sh");
  const [lo] = poolRange();
  // Ports no test before this one gives a web tab, so the editor has clean ones.
  const range = `${lo + 7}-${lo + 9}`;
  const preview = tabName(info, "ta");
  const editorTab = tabName(info, "ed");
  createTab(preview, "a");
  af("sessions", "tab-create", "--repo", repo as string, sessionTitle, "--kind", "vscode", "--name", editorTab);
  setPool(range);
  try {
    const sid = await openSession(page);
    // A same-machine viewer's editor stays on the preview listener in the web UI,
    // so ask for its pool port the way a remote viewer's web UI does.
    const mint = async (): Promise<{ origin: string; bootstrap_url: string }> => {
      const env = await page.evaluate(async (id) => {
        const r = await fetch(`/v1/editor-origin?session=${encodeURIComponent(id)}`, {
          method: "POST", headers: { "content-type": "application/json" }, body: "{}",
        });
        return r.json();
      }, sid);
      expect(env.error, JSON.stringify(env.error)).toBeNull();
      return env.data;
    };
    let minted = await mint();
    const edOrigin = minted.origin;
    const edPort = poolPortOf(edOrigin);
    const editor = await context.newPage();
    await editor.goto(minted.bootstrap_url);
    await expect(editor.locator("#marker")).toHaveText(vscodeMarker as string);

    // The preview, on its own port of the same host, tosses af-named cookies with
    // longer paths at the editor's port.
    const frame = await openTab(page, preview);
    await expect(frame.locator("#fetch")).toHaveText("data:a");
    await frame.evaluate((p) => {
      document.cookie = `af_editor_${p}=TOSSED; path=/static; max-age=3600`;
      document.cookie = `af_editor_epoch_${p}=TOSSED; path=/_af/editor-bootstrap; max-age=3600`;
    }, edPort);
    const jar = await context.cookies();
    expect(jar.filter((c) => c.name === `af_editor_${edPort}`).length, "the tossed key is in the jar beside the real one").toBe(2);

    // The editor still loads under the tossed path…
    const res = await editor.goto(`${edOrigin}/static/workbench.js`);
    expect(res?.status()).toBe(200);
    await expect(editor.locator("#marker")).toHaveText(vscodeMarker as string);
    // …and reopening it keeps its storage: the bootstrap goes straight in (303)
    // rather than to the clear page.
    minted = await mint();
    const boot = editor.waitForResponse((r) => r.url().includes("/_af/editor-bootstrap"));
    await editor.goto(minted.bootstrap_url);
    expect((await boot).status()).toBe(303);
    await editor.close();
  } finally {
    setPool("");
    deleteTab(preview);
    deleteTab(editorTab);
  }
});

/** Same shared-DataTransfer drag as pane-iframe-state.spec.ts: drops tab
 *  `tabIndex` on an edge of pane `paneIndex`, splitting the layout. */
async function dragTabToPane(page: Page, tabIndex: number, paneIndex: number, edge: "left" | "right"): Promise<void> {
  await page.evaluate(
    ({ tabIndex, paneIndex, edge }) => {
      const tab = document.querySelectorAll<HTMLElement>(".af-tabbar .af-tab")[tabIndex];
      const pane = document.querySelectorAll<HTMLElement>(".af-term-host .af-pane")[paneIndex];
      if (!tab || !pane) throw new Error(`drag source ${tabIndex} or target pane ${paneIndex} not found`);
      const dt = new DataTransfer();
      tab.dispatchEvent(new DragEvent("dragstart", { bubbles: true, cancelable: true, dataTransfer: dt }));
      const r = pane.getBoundingClientRect();
      const init = {
        bubbles: true, cancelable: true, dataTransfer: dt,
        clientX: edge === "left" ? r.left + 6 : r.right - 6, clientY: r.top + r.height / 2,
      };
      pane.dispatchEvent(new DragEvent("dragenter", init));
      pane.dispatchEvent(new DragEvent("dragover", init));
      pane.dispatchEvent(new DragEvent("drop", init));
      tab.dispatchEvent(new DragEvent("dragend", { bubbles: true, dataTransfer: dt }));
    },
    { tabIndex, paneIndex, edge },
  );
}

test("#8816: a tab on its own port survives a layout change that reloads its frame", async ({ page }, info) => {
  const a = tabName(info, "la");
  createTab(a, "a");
  setPool(pool as string);
  try {
    await openSession(page);
    await page.setViewportSize({ width: 1400, height: 900 });
    const boots: string[] = [];
    page.on("request", (r) => {
      if (r.url().includes("/_af/editor-bootstrap")) boots.push(r.url());
    });
    const frame = await openTab(page, a);
    await expect(frame.locator("#fetch")).toHaveText("data:a");
    expect(boots.length).toBeGreaterThanOrEqual(1);
    const before = boots.length;
    const spent = new Set(boots);

    // Split the Agent tab in beside it. The layout change re-inserts the pane,
    // and the browser reloads the iframe from its src: the bootstrap URL it was
    // first given, whose token is spent (#8819 review).
    await dragTabToPane(page, 0, 0, "right");
    await expect(page.locator(".af-term-host .af-pane")).toHaveCount(2);
    await expect
      .poll(() => boots.slice(before).some((u) => spent.has(u)), "the frame reloaded from its spent bootstrap URL")
      .toBe(true);

    // With the tab's key in the browser, the replay enters the page again.
    const web = page.frameLocator(".af-term-host iframe.af-webframe");
    await expect(web.locator("#fetch")).toHaveText("data:a");
    await expect(web.locator("#label")).toHaveText("a");
    await expect(web.getByText("Tab address expired")).toHaveCount(0);
  } finally {
    setPool("");
    deleteTab(a);
  }
});

test("#8816: a preview cannot frame another pool port, while the web UI can", async ({ page }, info) => {
  const a = tabName(info, "fa");
  const b = tabName(info, "fb");
  createTab(a, "a");
  createTab(b, "b");
  setPool(pool as string);
  try {
    await openSession(page);
    // The web UI frames tab B on its own port.
    const frameB = await openTab(page, b);
    await expect(frameB.locator("#fetch")).toHaveText("data:b");
    const originB = new URL(frameB.url()).origin;
    // Tab A's page tries to frame tab B's port, with B's key cookie in the jar
    // (ports do not change the site, so SameSite=Strict would send it).
    const frameA = await openTab(page, a);
    await expect(frameA.locator("#fetch")).toHaveText("data:a");
    const { other } = await frameOwnAndOther(frameA, `${new URL(frameA.url()).origin}/a/`, `${originB}/b/`);
    // An engine may keep the refused frame as an error document or leave it
    // empty; either way, tab B's page must not be in it.
    expect(await other.locator("#label").count(), "tab B's page rendered inside tab A's").toBe(0);
    expect(await other.getByText("data:b").count()).toBe(0);
  } finally {
    setPool("");
    deleteTab(a);
    deleteTab(b);
  }
});

test("#8816: a page on a pool port cannot frame the web UI", async ({ page, baseURL }, info) => {
  const a = tabName(info, "ua");
  createTab(a, "a");
  setPool(pool as string);
  try {
    await openSession(page);
    const frameA = await openTab(page, a);
    await expect(frameA.locator("#fetch")).toHaveText("data:a");
    // The page is the same site as the web UI (one host, another port); it tries
    // to frame the web UI, which would run signed in under its overlay.
    const { other } = await frameOwnAndOther(frameA, `${new URL(frameA.url()).origin}/a/`, `${baseURL}/`);
    expect(await other.locator("#app").count(), "the web UI rendered inside a pool-port page").toBe(0);
    // The web UI itself, top-level, still loads.
    await expect(page.locator("#app")).toHaveCount(1);
  } finally {
    setPool("");
    deleteTab(a);
  }
});

test("#8816: on plain HTTP, a reused port does not show the former tab's cached page", async ({ page }, info) => {
  expect(lanHost, "web-selftest-entry.sh exports the container's own address as AF_LAN_HOST").toBeTruthy();
  const [lo] = poolRange();
  const single = `${lo + 6}-${lo + 6}`;
  const first = tabName(info, "ca");
  const next = tabName(info, "cb");
  createTab(first, "cache");
  af("config", "set", "network.allowed_hosts", lanHost as string);
  setPool(single);
  try {
    const lanBase = `http://${lanHost}:8899`;
    await openSession(page, lanBase);
    expect(await page.evaluate(() => isSecureContext), "a plain-HTTP non-loopback origin is not a secure context").toBe(false);
    let frame = await openTab(page, first);
    await expect.poll(() => new URL(frame.url()).origin).toBe(`http://${lanHost}:${lo + 6}`);
    await expect(frame.locator("#label")).toHaveText("cache");
    const firstServed = Number(await frame.locator("#served").textContent());

    // The port goes to the next tab, on the same page path of the same server,
    // which asked the browser to cache that page for a year.
    deleteTab(first);
    createTab(next, "cache");
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    frame = await openTab(page, next);
    await expect.poll(() => new URL(frame.url()).origin).toBe(`http://${lanHost}:${lo + 6}`);
    await expect(frame.locator("#label")).toHaveText("cache");
    // A fresh answer from the server, not the former tab's page out of the cache.
    await expect.poll(async () => Number(await frame.locator("#served").textContent())).toBeGreaterThan(firstServed);
  } finally {
    setPool("");
    try {
      af("config", "unset", "network.allowed_hosts");
    } catch {
      // already unset
    }
    for (const n of [first, next]) deleteTab(n);
  }
});

test("#8816: on the mirror, a page whose own requests are refused gets a hint; a working site does not", async ({ page }, info) => {
  test.setTimeout(90_000);
  const broken = tabName(info, "hb");
  const working = tabName(info, "hw");
  createTab(broken, "a");
  createTab(working, "ok");
  setPool("");
  try {
    await openSession(page);
    // A site that answers Access-Control-Allow-Origin: null works on the mirror:
    // its data arrives and no hint appears.
    let frame = await openTab(page, working);
    await expect(frame.locator("#fetch")).toHaveText("data:ok");
    // Its webfont and crossorigin image, neither granted, were requested; in
    // Chromium the font as a CORS request from the opaque page (Origin: null).
    // They fail and the site still works, so they must not raise the hint.
    await expect.poll(async () => {
      const log = (await (await page.request.get(`http://127.0.0.1:${appPort}/__log`)).json()) as { path: string; origin: string }[];
      return ["/ok/f.woff2", "/ok/i.png"].every((p) => log.some((e) => e.path === p));
    }).toBe(true);
    if (info.project.name === "chromium") {
      const log = (await (await page.request.get(`http://127.0.0.1:${appPort}/__log`)).json()) as { path: string; origin: string }[];
      expect(log.some((e) => e.path === "/ok/f.woff2" && e.origin === "null"), "Chromium fetched the font in CORS mode").toBe(true);
    }
    await page.waitForTimeout(1500);
    await expect(page.locator(".af-webpane-notice")).toHaveCount(0);

    // A plain static server's answer carries no grant: the fetch fails and the
    // pane names the cause and the fix.
    frame = await openTab(page, broken);
    await expect(frame.locator("#fetch")).toHaveText("fetch-failed");
    const hint = page.locator(".af-webpane-notice[data-kind='blocked']");
    await expect(hint).toBeVisible();
    await expect(hint).toContainText("own requests");
    await expect(hint.locator("code").first()).toHaveText("af config set network.tab_origin_ports 9100-9119");
    await expect(hint.locator("code").nth(1)).toContainText("tailscale serve");
    await expect(hint).not.toContainText(String(appPort), { useInnerText: true });
    await shoot(page, info, "after-hint");

    // Dismissed, it stays gone for this tab, across a reload of the page. The
    // daemon publishes a tab's event at most every 20 seconds, so wait that out:
    // the reload below DOES bring the event again, and the dismissal is what
    // keeps the hint away.
    await hint.locator(".af-webpane-notice-dismiss").click();
    await expect(page.locator(".af-webpane-notice")).toHaveCount(0);
    await page.waitForTimeout(21_000);
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    frame = await openTab(page, broken);
    await expect(frame.locator("#fetch")).toHaveText("fetch-failed");
    await page.waitForTimeout(1500);
    await expect(page.locator(".af-webpane-notice")).toHaveCount(0);
    // With the hint dismissed the pane is what master shows for this tab today:
    // a page whose data never arrives, and nothing saying why.
    await shoot(page, info, "before-mirror");
  } finally {
    for (const n of [broken, working]) deleteTab(n);
  }
});
