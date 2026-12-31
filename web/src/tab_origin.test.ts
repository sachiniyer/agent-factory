// tab_origin.ts (#8816): a tab's own origin on the shared port pool, and the
// notices a web pane shows about it.

import { test } from "node:test";
import assert from "node:assert/strict";
import { installFakeDom, FakeElement, FakeEvent } from "./fakedom.js";
import {
  blockedNotice,
  isDismissed,
  ownOrigin,
  poolFullNotice,
  portOrigin,
  serveCommand,
  showNotice,
  unreachableNotice,
  type PortOriginOptions,
} from "./tab_origin.js";

const https = { protocol: "https:" };

test("serveCommand exposes every part of the pool the way af is reached", () => {
  assert.equal(serveCommand("9100-9119", https), "for p in $(seq 9100 9119); do tailscale serve --bg --https=$p 127.0.0.1:$p; done");
  assert.equal(serveCommand("9100-9101, 9105", { protocol: "http:" }), "for p in $(seq 9100 9101) 9105; do tailscale serve --bg --http=$p 127.0.0.1:$p; done");
  assert.equal(serveCommand("nonsense", https), "");
});

test("the blocked hint names the cause and the commands for this machine", () => {
  const off = blockedNotice("");
  assert.equal(off.kind, "blocked");
  assert.match(off.text, /no origin of its own/);
  assert.match(off.text, /preview_listen_addr no longer serves web tabs/, "#8960: a viewer who relied on it is told why");
  assert.equal(off.commands[0], "af config set network.tab_origin_ports 9100-9119");
  assert.match(off.commands[1], /tailscale serve/);
  const set = blockedNotice("9300-9301");
  assert.deepEqual(set.commands.length, 1);
  assert.match(set.commands[0], /seq 9300 9301/);
  assert.doesNotMatch(set.text, /\?|https?:\/\//, "the hint carries no URL");
});

test("the pool-full and unreachable notices name what to do", () => {
  assert.match(poolFullNotice(false).text, /network\.tab_origin_ports/);
  assert.match(poolFullNotice(true).text, /editor/);
  const n = unreachableNotice("https://box.tailnet.ts.net:9303", false);
  assert.match(n.text, /port 9303/);
  assert.match(n.commands[0], /9303/);
});

function fetchStub(t: { after(fn: () => void): void }, answer: unknown, status = 200): { url: string; init?: RequestInit } {
  const cap: { url: string; init?: RequestInit } = { url: "" };
  const g = globalThis as { fetch: unknown };
  const prev = g.fetch;
  g.fetch = async (url: string, init: RequestInit): Promise<Response> => {
    cap.url = url;
    cap.init = init;
    return { ok: status < 400, status, json: async () => answer } as unknown as Response;
  };
  t.after(() => {
    g.fetch = prev;
  });
  return cap;
}

function opts(over: Partial<PortOriginOptions> = {}): PortOriginOptions {
  return {
    isEditor: false, sessionId: "s 1", tabId: "t1", target: "http://localhost:8000/app/view.html?x=1#f",
    token: "tok", fresh: false, reachable: async () => true, ...over,
  };
}

test("a web tab asks for its own port and enters at its target's path", async (t) => {
  const cap = fetchStub(t, { data: { origin: "https://box.ts.net:9100", bootstrap_url: "https://box.ts.net:9100/_af/editor-bootstrap?t=x" }, error: null });
  const r = await portOrigin(opts());
  assert.equal(cap.url, "/v1/tab-origin?session=s%201&tab=t1");
  assert.equal(cap.init?.method, "POST", "minting allocates, so it must not be a GET");
  assert.equal((cap.init?.headers as Record<string, string>).Authorization, "Bearer tok");
  assert.equal((cap.init?.headers as Record<string, string>)["Content-Type"], "application/json");
  assert.equal(r.src, "https://box.ts.net:9100/_af/editor-bootstrap?t=x&next=%2Fapp%2Fview.html%3Fx%3D1%23f");
  assert.equal(r.open, "", "a web tab's Open link already leads to its port (GET /v1/tab-open, #8941)");
  assert.equal(r.notice, null);
});

test("an editor asks the editor route and opens at its origin", async (t) => {
  const cap = fetchStub(t, { data: { origin: "https://box.ts.net:9100", bootstrap_url: "https://box.ts.net:9100/_af/editor-bootstrap?t=x" }, error: null });
  const r = await portOrigin(opts({ isEditor: true }));
  assert.equal(cap.url, "/v1/editor-origin?session=s%201");
  assert.equal(r.src, "https://box.ts.net:9100/_af/editor-bootstrap?t=x");
  assert.equal(r.open, "https://box.ts.net:9100");
});

test("a full pool keeps the mirror and says so", async (t) => {
  fetchStub(t, { data: { reason: "live_tabs" }, error: { message: "full", code: "port_pool_full" } }, 409);
  const r = await portOrigin(opts());
  assert.equal(r.src, "");
  assert.equal(r.notice?.kind, "pool-full");
  assert.match(r.notice?.text ?? "", /belongs to a live tab/);
  assert.match(r.notice?.text ?? "", /archive sessions/);
});

test("an editor refused because its ports served web tabs is told the true reason", async (t) => {
  fetchStub(t, { data: { reason: "web_served" }, error: { message: "full", code: "port_pool_full" } }, 409);
  const r = await portOrigin(opts({ isEditor: true }));
  assert.equal(r.src, "");
  assert.equal(r.notice?.kind, "pool-full");
  assert.match(r.notice?.text ?? "", /served a web tab/);
  assert.match(r.notice?.text ?? "", /Widen the pool/);
  assert.doesNotMatch(r.notice?.text ?? "", /belongs to a live tab|archive/, "neither would be true, nor help");
});

test("a pool that is off, or a failure, keeps the mirror silently", async (t) => {
  fetchStub(t, { data: null, error: { message: "off" } }, 404);
  assert.deepEqual(await portOrigin(opts()), { src: "", open: "", notice: null });
  const g = globalThis as { fetch: unknown };
  g.fetch = async () => {
    throw new Error("network");
  };
  assert.deepEqual(await portOrigin(opts()), { src: "", open: "", notice: null });
});

test("a port this browser cannot reach keeps the mirror and names the port", async (t) => {
  fetchStub(t, { data: { origin: "https://box.ts.net:9101", bootstrap_url: "https://box.ts.net:9101/_af/editor-bootstrap?t=x" }, error: null });
  const r = await portOrigin(opts({ reachable: async () => false }));
  assert.equal(r.src, "");
  assert.equal(r.notice?.kind, "unreachable");
  assert.match(r.notice?.text ?? "", /port 9101/);
});

test("an explicit pool's unreachable port is asked again on the next load", async (t) => {
  const cap = fetchStub(t, { data: { origin: "https://box.ts.net:9102", bootstrap_url: "https://box.ts.net:9102/_af/editor-bootstrap?t=x" }, error: null });
  await portOrigin(opts({ reachable: async () => false }));
  cap.url = "";
  const r = await portOrigin(opts({ reachable: async () => true }));
  assert.equal(cap.url, "/v1/tab-origin?session=s%201&tab=t1", "an explicit pool may be exposed later");
  assert.notEqual(r.src, "");
});

test("#8944: a same-machine editor with no preview origin asks for a pool port", async (t) => {
  const urls: string[] = [];
  const g = globalThis as { fetch: unknown };
  const prev = g.fetch;
  g.fetch = async (url: string): Promise<Response> => {
    urls.push(url);
    const body = url.startsWith("/v1/preview-auth")
      ? { data: null, error: { message: "off" } }
      : { data: { origin: "http://127.0.0.1:20100", bootstrap_url: "http://127.0.0.1:20100/_af/editor-bootstrap?t=x" }, error: null };
    return { ok: !url.startsWith("/v1/preview-auth"), status: 200, json: async () => body } as unknown as Response;
  };
  t.after(() => {
    g.fetch = prev;
  });
  const { reachable: _r, ...rest } = opts({ isEditor: true });
  void _r;
  // The probe needs a DOM; the editor's own port is only asked for here, which is
  // the change (#8944): before, a same-machine editor never asked.
  installFakeDom();
  const w = globalThis as { window?: unknown };
  const prevWindow = w.window;
  w.window = { setTimeout: () => 0, clearTimeout: () => {}, addEventListener: () => {}, removeEventListener: () => {} };
  const body = document.body as unknown as { appendChild?: unknown };
  body.appendChild ??= () => {};
  t.after(() => {
    w.window = prevWindow;
  });
  void ownOrigin({ ...rest, sameMachine: true });
  await new Promise((resolve) => setTimeout(resolve, 10));
  assert.deepEqual(urls, ["/v1/preview-auth?session=s%201&tab=t1", "/v1/editor-origin?session=s%201"]);
});

test("#8960: a same-machine web tab never asks for a preview origin, only its pool port", async (t) => {
  const urls: string[] = [];
  const g = globalThis as { fetch: unknown };
  const prev = g.fetch;
  g.fetch = async (url: string): Promise<Response> => {
    urls.push(url);
    return { ok: false, status: 404, json: async () => ({ data: null, error: { message: "off" } }) } as unknown as Response;
  };
  t.after(() => {
    g.fetch = prev;
  });
  const { reachable: _r, ...rest } = opts();
  void _r;
  assert.deepEqual(await ownOrigin({ ...rest, sameMachine: true }), { src: "", open: "", notice: null, bootstrap: false });
  assert.deepEqual(urls, ["/v1/tab-origin?session=s%201&tab=t1"]);
});

// Last in the file's pool tests: it sets the page-lifetime flag.
test("#8944: an unreachable port of the default pool keeps the mirror with no notice, and later loads skip the pool", async (t) => {
  const cap = fetchStub(t, { data: { origin: "http://localhost:20101", bootstrap_url: "http://localhost:20101/_af/editor-bootstrap?t=x", default_pool: true }, error: null });
  assert.deepEqual(await portOrigin(opts({ reachable: async () => false })), { src: "", open: "", notice: null });
  cap.url = "";
  let probed = false;
  for (const isEditor of [false, true]) {
    const r = await portOrigin(opts({ isEditor, reachable: async () => (probed = true) }));
    assert.deepEqual(r, { src: "", open: "", notice: null });
  }
  assert.equal(cap.url, "", "no further mint");
  assert.equal(probed, false, "no further probe wait");
});

function memoryStorage(t: { after(fn: () => void): void }): void {
  const prior = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  const m = new Map<string, string>();
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: (k: string) => m.get(k) ?? null, setItem: (k: string, v: string) => void m.set(k, v) },
  });
  t.after(() => {
    if (prior) Object.defineProperty(globalThis, "localStorage", prior);
    else delete (globalThis as Record<string, unknown>).localStorage;
  });
}

test("a dismissed notice does not come back for the same tab, and another tab still gets it", (t) => {
  memoryStorage(t);
  const dom = installFakeDom();
  t.after(dom.restore);
  const slot = dom.doc.createElement("div");
  slot.hidden = true;
  const notice = blockedNotice("");
  showNotice(slot as unknown as HTMLElement, notice, "tabA");
  assert.equal(slot.hidden, false);
  const box = slot.children[0] as FakeElement;
  assert.equal(box.getAttribute("role"), "status");
  const dismiss = box.children.find((c) => (c as FakeElement).className?.includes("af-webpane-notice-dismiss")) as FakeElement;
  dismiss.dispatchEvent(new FakeEvent("click"));
  assert.equal(slot.hidden, true);
  assert.equal(isDismissed("blocked", "tabA"), true);

  showNotice(slot as unknown as HTMLElement, notice, "tabA");
  assert.equal(slot.hidden, true, "no repeat for the same tab once dismissed");
  showNotice(slot as unknown as HTMLElement, notice, "tabB");
  assert.equal(slot.hidden, false, "another tab is not affected");
});
