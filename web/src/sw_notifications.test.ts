// The service worker's push and notificationclick handlers (#8796), run from
// the real src/sw.js in a VM with a stub `self`: what is shown, what is
// badged, and where a tap goes. Objects made inside the VM belong to its realm,
// so they are compared as JSON.

import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";

type Listener = (event: any) => void;

function loadWorker(windows: any[] = []) {
  const listeners: Record<string, Listener> = {};
  const shown: any[] = [];
  const opened: string[] = [];
  const badges: (number | "clear")[] = [];
  const self = {
    location: { origin: "https://af.example.ts.net" },
    registration: {
      scope: "https://af.example.ts.net/",
      showNotification: async (title: string, opts: any) => { shown.push({ title, ...opts }); },
    },
    clients: {
      matchAll: async () => windows,
      openWindow: async (url: string) => { opened.push(url); },
      claim: async () => {},
    },
    skipWaiting: () => {},
    addEventListener: (type: string, fn: Listener) => { listeners[type] = fn; },
  };
  const navigator = {
    setAppBadge: async (n: number) => { badges.push(n); },
    clearAppBadge: async () => { badges.push("clear"); },
  };
  runInNewContext(readFileSync(new URL("./sw.js", import.meta.url), "utf8"), {
    self, navigator, URL, caches: {}, fetch: () => Promise.reject(new Error("no network")), Promise, console,
  });
  const fire = async (type: string, event: any) => {
    let done: Promise<unknown> = Promise.resolve();
    listeners[type]!({ ...event, waitUntil: (p: Promise<unknown>) => { done = p; } });
    await done;
  };
  return { listeners, shown, opened, badges, fire };
}

const push = (payload: unknown) => ({ data: { json: () => (typeof payload === "string" ? JSON.parse(payload) : payload) } });

test("a push shows the session's notification and sets the badge", async () => {
  const w = loadWorker();
  await w.fire("push", push({ v: 1, session: "s-1", title: "alpha", body: "please look", badge: 3 }));
  assert.equal(w.shown.length, 1);
  assert.equal(w.shown[0].title, "alpha");
  assert.equal(w.shown[0].body, "please look");
  assert.equal(w.shown[0].tag, "af-session-s-1");
  assert.equal(JSON.stringify(w.shown[0].data), JSON.stringify({ session: "s-1" }));
  assert.deepEqual(w.badges, [3]);

  await w.fire("push", push({ v: 1, title: "2 sessions need you", body: "a · b", badge: 0 }));
  assert.equal(w.shown[1].tag, "af-sessions");
  assert.deepEqual(w.badges, [3, "clear"]);
});

test("a push that cannot be read still shows a notification", async () => {
  const w = loadWorker();
  await w.fire("push", { data: { json: () => { throw new SyntaxError("bad"); } } });
  assert.equal(w.shown.length, 1, "every push must show one, or the permission can be withdrawn");
  assert.equal(w.shown[0].title, "Agent Factory");
  assert.deepEqual(w.badges, []);
});

test("a tap with no app open opens the session, on this origin, from its id", async () => {
  const w = loadWorker();
  const note = { close: () => {}, data: { session: "s/../../evil?x#y" } };
  await w.fire("notificationclick", { notification: note });
  assert.equal(w.opened.length, 1);
  const url = new URL(w.opened[0]!);
  assert.equal(url.origin, "https://af.example.ts.net");
  assert.equal(url.pathname, "/");
  assert.equal(url.hash, "#/session/" + encodeURIComponent("s/../../evil?x#y"));
});

test("a tap with the app open focuses it and asks it to show the session", async () => {
  const messages: unknown[] = [];
  let focused = false;
  const win = { url: "https://af.example.ts.net/#/session/other", focus: async () => { focused = true; }, postMessage: (m: unknown) => messages.push(m) };
  const w = loadWorker([win]);
  await w.fire("notificationclick", { notification: { close: () => {}, data: { session: "s-1" } } });
  assert.ok(focused);
  assert.equal(JSON.stringify(messages), JSON.stringify([{ type: "af-open-session", session: "s-1" }]));
  assert.equal(w.opened.length, 0, "never a second window");
});

test("a rejected focus() still shows the session: the message goes first", async () => {
  const order: string[] = [];
  const win = {
    url: "https://af.example.ts.net/",
    focus: async () => { order.push("focus"); throw new Error("not allowed to focus"); },
    postMessage: (m: { session: string }) => { order.push(`post:${m.session}`); },
  };
  const w = loadWorker([win]);
  await w.fire("notificationclick", { notification: { close: () => {}, data: { session: "s-1" } } });
  assert.deepEqual(order, ["post:s-1", "focus"]);
  assert.equal(w.opened.length, 0);
});

test("when both the message and focus() fail, the session opens in a new window", async () => {
  const win = {
    url: "https://af.example.ts.net/",
    focus: async () => { throw new Error("no"); },
    postMessage: () => { throw new Error("gone"); },
  };
  const w = loadWorker([win]);
  await w.fire("notificationclick", { notification: { close: () => {}, data: { session: "s-1" } } });
  assert.equal(w.opened.length, 1);
  assert.equal(new URL(w.opened[0]!).hash, "#/session/s-1");
});

test("a tap picks the app's window, the focused one first, never a /v1 page", async () => {
  const seen: string[] = [];
  const win = (url: string, focused: boolean) => ({
    url, focused, focus: async () => {}, postMessage: () => { seen.push(url); },
  });
  const w = loadWorker([
    win("https://af.example.ts.net/v1/webtab/s-1/dev/", true), // a preview, focused
    win("https://af.example.ts.net/app.js", false),
    win("https://other.example/#/session/x", true),
    win("https://af.example.ts.net/#/session/a", false),
    win("https://af.example.ts.net/tasks", true),
  ]);
  await w.fire("notificationclick", { notification: { close: () => {}, data: { session: "s-1" } } });
  assert.deepEqual(seen, ["https://af.example.ts.net/tasks"]);
  assert.equal(w.opened.length, 0);
});

test("with only /v1 pages open, a tap opens the app", async () => {
  const w = loadWorker([{ url: "https://af.example.ts.net/v1/webtab/s-1/dev/", focused: true, focus: async () => {}, postMessage: () => {} }]);
  await w.fire("notificationclick", { notification: { close: () => {}, data: { session: "s-1" } } });
  assert.equal(w.opened.length, 1);
});
