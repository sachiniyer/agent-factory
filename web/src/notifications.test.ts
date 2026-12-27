// Unit coverage for the notifications control's rules (#8796, #8901): which
// state a browser is in, read from features, the words each state shows, the
// stored choice, and the first-tap question.

import { test } from "node:test";
import assert from "node:assert/strict";

import { installFakeDom, type FakeElement } from "./fakedom.js";
import {
  adoptLegacyChoice, base64UrlToBytes, NotificationsControl, notifyState, sameKey,
  type ChoiceStore, type NotifyChoice, type NotifyDevice, type NotifyEnv,
} from "./notifications.js";
import { notifyCopy, NotifyRow } from "./notify_row.js";

const ready: NotifyEnv = {
  secure: true, serviceWorker: true, pushManager: true, standaloneProp: false, standalone: false,
  permission: "default", subscribed: false,
};

test("notifyState reads every state from features", () => {
  const cases: [Partial<NotifyEnv>, string][] = [
    [{}, "off"],
    [{ permission: "granted" }, "off"],
    [{ permission: "granted", subscribed: true }, "on"],
    [{ permission: "default", subscribed: true }, "off"],
    [{ permission: "denied" }, "blocked"],
    [{ permission: "denied", subscribed: true }, "blocked"],
    // An iPhone/iPad browser tab: WebKit's navigator.standalone, no PushManager.
    [{ pushManager: false, standaloneProp: true, permission: "unavailable" }, "home-screen"],
    // The same, added to the home screen: push is there.
    [{ standaloneProp: true, standalone: true }, "off"],
    [{ pushManager: false, standaloneProp: true, standalone: true, permission: "unavailable" }, "unsupported"],
    [{ secure: false }, "unsupported"],
    [{ secure: false, serviceWorker: false, pushManager: false, standaloneProp: true }, "unsupported"],
    [{ serviceWorker: false }, "unsupported"],
    [{ pushManager: false }, "unsupported"],
    [{ permission: "unavailable" }, "unsupported"],
  ];
  for (const [delta, want] of cases) {
    assert.equal(notifyState({ ...ready, ...delta }), want, JSON.stringify(delta));
  }
});

test("notifyCopy names each state in sentence case and explains the iPhone steps", () => {
  for (const state of ["on", "off", "blocked", "home-screen", "unsupported"] as const) {
    const copy = notifyCopy(state, true);
    assert.ok(copy.status && copy.text, state);
    assert.equal(copy.status[0], copy.status[0]!.toUpperCase(), state);
    assert.ok(!/\.\.\./.test(copy.text), "an ellipsis is …, never ...");
  }
  assert.equal(notifyCopy("home-screen", true).steps?.length, 3);
  assert.match(notifyCopy("home-screen", true).steps!.join(" "), /Add to Home Screen/);
  assert.match(notifyCopy("off", true, true).text, /on by default/);
  assert.match(notifyCopy("unsupported", false).text, /HTTPS/);
  assert.doesNotMatch(notifyCopy("unsupported", true).text, /HTTPS/);
});

test("base64UrlToBytes and sameKey round-trip a VAPID key", () => {
  const key = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4";
  const bytes = base64UrlToBytes(key);
  assert.equal(bytes.length, 65);
  assert.equal(bytes[0], 4);
  assert.ok(sameKey(bytes.slice().buffer, bytes));
  const other = bytes.slice();
  other[64] ^= 1;
  assert.ok(!sameKey(other.buffer, bytes));
  assert.ok(!sameKey(null, bytes));
});

// ---- The control (#8804, #8901): On means the daemon knows the device, the
// badge is written only while On, the row never waits on the network, and a
// device that never chose is asked once, from its first tap.

const KEY = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4";
const tick = () => new Promise((r) => setTimeout(r, 0));

function fakeDevice(start: { permission?: NotificationPermission | "unavailable"; subscribed?: boolean } = {}) {
  const d = {
    permission: start.permission ?? "default",
    sub: null as null | { endpoint: string; options: { applicationServerKey: ArrayBuffer }; toJSON(): unknown; unsubscribe(): Promise<boolean> },
    badges: [] as number[],
    asks: 0,
    answer: "granted" as NotificationPermission,
  };
  const make = (key: Uint8Array) => {
    const sub = {
      endpoint: "https://push.example.net/me",
      options: { applicationServerKey: key.slice().buffer },
      toJSON: () => ({ endpoint: "https://push.example.net/me", keys: { p256dh: "p", auth: "a" } }),
      unsubscribe: async () => { d.sub = null; return true; },
    };
    d.sub = sub;
    return sub;
  };
  if (start.subscribed) make(base64UrlToBytes(KEY));
  const device: NotifyDevice = {
    env: async () => ({ ...ready, permission: d.permission, subscribed: d.sub !== null }),
    current: async () => d.sub as unknown as PushSubscription | null,
    subscribe: async (key) => make(key) as unknown as PushSubscription,
    requestPermission: () => { d.asks++; d.permission = d.answer; return Promise.resolve(d.answer); },
    badge: (n) => { d.badges.push(n); },
  };
  return { d, device };
}

/** Answers each RPC from routes; a route that is a function's promise may never settle. */
function withDaemon(routes: Record<string, () => Promise<Response>>) {
  const orig = globalThis.fetch;
  globalThis.fetch = (async (url: string) => {
    const method = String(url).split("/").pop()!;
    const r = routes[method];
    if (!r) throw new Error(`unexpected ${method}`);
    return r();
  }) as typeof fetch;
  return () => { globalThis.fetch = orig; };
}
const ok = (data: unknown) => async () => new Response(JSON.stringify({ data }), { status: 200, headers: { "content-type": "application/json" } });
const fail = async () => new Response(JSON.stringify({ error: { message: "store unreadable" } }), { status: 500, headers: { "content-type": "application/json" } });
const never = () => new Promise<Response>(() => {});

function memoryChoice(start: NotifyChoice = null): ChoiceStore & { value: NotifyChoice } {
  const c = { value: start, get: () => c.value, set: (v: "on" | "off") => { c.value = v; } };
  return c;
}

function control(device: NotifyDevice, opts: { choice?: NotifyChoice; ready?: () => boolean } = {}) {
  const choices = memoryChoice(opts.choice === undefined ? "on" : opts.choice);
  const c = new NotificationsControl({ token: () => "t", ready: opts.ready ?? (() => true), device, choices });
  const row = new NotifyRow(c);
  return { c, choices, row: row.el as unknown as FakeElement };
}

async function settle() {
  for (let i = 0; i < 20; i++) await tick();
}

test("a subscribe the daemon refuses is undone: the state stays Off, the error in the row", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: fail });
  try {
    const { d, device } = fakeDevice();
    const { c, row } = control(device, { choice: "off" });
    await c.refresh();
    row.querySelector(".af-primary")!.click();
    assert.equal(d.asks, 1, "asked from the tap itself");
    await settle();
    assert.equal(d.sub, null, "the browser's subscription was removed again");
    assert.equal(c.getState(), "off");
    assert.match(row.textContent, /store unreadable/);
  } finally { restore(); dom.restore(); }
});

test("the badge is written only while On, and cleared once on leaving On", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: ok({}), NotificationsUnsubscribe: ok({}) });
  try {
    const { d, device } = fakeDevice({ permission: "granted" });
    const { c } = control(device, { choice: "off" });
    await c.refresh();
    c.setCount(3);
    c.setCount(4);
    assert.deepEqual(d.badges, [], "never written while Off");
    const on = fakeDevice({ permission: "granted", subscribed: true });
    const second = control(on.device);
    await second.c.refresh();
    second.c.setCount(2);
    assert.deepEqual(on.d.badges.slice(-1), [2]);
    on.d.sub = null; // turned off elsewhere
    await second.c.refresh();
    second.c.setCount(5);
    assert.deepEqual(on.d.badges.slice(-1), [0], "cleared once, then left alone");
  } finally { restore(); dom.restore(); }
});

test("the row paints from the local state while the daemon never answers", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: never, NotificationsSubscribe: never });
  try {
    const { device } = fakeDevice({ permission: "granted", subscribed: true });
    const { c, row } = control(device);
    await c.refresh(); // starts the confirmation, which never ends
    assert.equal(c.getState(), "on");
    assert.equal(row.dataset.state, "on");
    assert.match(row.textContent, /Notifications on this device/);
    assert.ok(row.querySelector(".af-notify__off"), "Turn off is offered");
  } finally { restore(); dom.restore(); }
});

test("a device the daemon could not confirm says so, not a plain On", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: fail });
  try {
    const { device } = fakeDevice({ permission: "granted", subscribed: true });
    const { c, row } = control(device);
    await c.refresh();
    await c.healing;
    assert.match(row.textContent, /could not confirm this device — try again/);
    assert.match(row.textContent, /Not confirmed/);
  } finally { restore(); dom.restore(); }
});

test("the first tap asks once, does not swallow the tap, and turns notifications on", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: ok({}) });
  try {
    const { d, device } = fakeDevice();
    const { c, choices } = control(device, { choice: null });
    await c.refresh();
    assert.equal(choices.value, null, "a question never answered records nothing");
    c.onTap(null);
    assert.equal(d.asks, 1, "asked synchronously, from the tap");
    c.onTap(null);
    assert.equal(d.asks, 1, "a second tap while the question is open asks nothing");
    await c.healing;
    assert.equal(c.getState(), "on");
    assert.equal(choices.value, "on");
    c.onTap(null);
    assert.equal(d.asks, 1);
  } finally { restore(); dom.restore(); }
});

test("a refused or dismissed question is remembered: never asked again, no error shown", async () => {
  for (const answer of ["denied", "default"] as const) {
    const dom = installFakeDom();
    try {
      const { d, device } = fakeDevice();
      d.answer = answer;
      const { c, choices, row } = control(device, { choice: null });
      await c.refresh();
      c.onTap(null);
      await c.healing;
      assert.equal(choices.value, "off", answer);
      assert.equal(row.querySelector(".af-config-error"), null, `${answer}: no error over the user's work`);
      await c.refresh();
      c.onTap(null);
      assert.equal(d.asks, 1, `${answer}: asked once`);
    } finally { dom.restore(); }
  }
});

test("no question on the login screen, nor from the row's own tap, nor once off", async () => {
  const dom = installFakeDom();
  try {
    let ready = false;
    const { d, device } = fakeDevice();
    const { c } = control(device, { choice: null, ready: () => ready });
    await c.refresh();
    c.onTap(null);
    assert.equal(d.asks, 0, "not before the app is shown");
    ready = true;
    const inRow = { closest: (sel: string) => (sel === ".af-notify-row" ? {} : null) };
    c.onTap(inRow as unknown as EventTarget);
    assert.equal(d.asks, 0, "a tap on the row is the row's");
    const off = fakeDevice();
    const second = control(off.device, { choice: "off" });
    await second.c.refresh();
    second.c.onTap(null);
    assert.equal(off.d.asks, 0, "a device that chose off is never asked");
  } finally { dom.restore(); }
});

test("a device from before #8901 keeps its choice: subscribed is on, granted or denied without one is off", async () => {
  assert.equal(adoptLegacyChoice("on", "granted"), "on");
  assert.equal(adoptLegacyChoice("off", "granted"), "off", "turned off in the old dialog");
  assert.equal(adoptLegacyChoice("blocked", "denied"), "off");
  assert.equal(adoptLegacyChoice("off", "default"), null, "never asked: asked once now");
  assert.equal(adoptLegacyChoice("home-screen", "unavailable"), null);
  assert.equal(adoptLegacyChoice("unsupported", "unavailable"), null);

  const dom = installFakeDom();
  try {
    const { d, device } = fakeDevice({ permission: "granted" });
    const { c, choices } = control(device, { choice: null });
    await c.refresh();
    assert.equal(choices.value, "off");
    c.onTap(null);
    await c.healing;
    assert.equal(d.asks, 0);
    assert.equal(d.sub, null, "an old Off is not turned back on");
  } finally { dom.restore(); }
});

test("chosen on, permission granted, subscription gone: subscribes again without asking", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: ok({}) });
  try {
    const { d, device } = fakeDevice({ permission: "granted" });
    const { c } = control(device, { choice: "on" });
    await c.refresh();
    await c.healing;
    assert.equal(d.asks, 0);
    assert.equal(c.getState(), "on");
  } finally { restore(); dom.restore(); }
});

test("Turn off in the row records off, so the next tap asks nothing", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: ok({}), NotificationsUnsubscribe: ok({}) });
  try {
    const { d, device } = fakeDevice({ permission: "granted", subscribed: true });
    const { c, choices, row } = control(device);
    await c.refresh();
    await c.healing;
    row.querySelector(".af-notify__off")!.click();
    await settle();
    assert.equal(c.getState(), "off");
    assert.equal(choices.value, "off");
    assert.match(row.textContent, /off for this device/);
    c.onTap(null);
    await c.refresh();
    assert.equal(d.sub, null, "stays off");
  } finally { restore(); dom.restore(); }
});

// ---- Review of #8903 (P2, P3 1, P3 3).

test("without storage the question is still asked once per page", async () => {
  const dom = installFakeDom();
  try {
    const { d, device } = fakeDevice();
    d.answer = "default"; // dismissed: permission stays default
    const keepsNothing: ChoiceStore = { get: () => null, set: () => {} };
    const c = new NotificationsControl({ token: () => "t", ready: () => true, device, choices: keepsNothing });
    await c.refresh();
    for (let i = 0; i < 4; i++) {
      c.onTap(null);
      await c.healing;
    }
    assert.equal(d.asks, 1);
  } finally { dom.restore(); }
});

test("a failed Turn on is not retried in the background, two taps run one turn-on, and a stale error leaves with the state", async () => {
  const dom = installFakeDom();
  let subscribes = 0;
  let failing = true;
  const restore = withDaemon({
    NotificationsKey: ok({ public_key: KEY }),
    NotificationsSubscribe: () => { subscribes++; return failing ? fail() : ok({})(); },
  });
  try {
    const { d, device } = fakeDevice();
    const { c, row } = control(device, { choice: "off" });
    await c.refresh();
    const first = c.turnOn();
    const second = c.turnOn();
    assert.equal(first, second, "the second tap joins the first");
    await first.catch(() => {});
    await settle();
    assert.equal(d.asks, 1);
    assert.equal(subscribes, 1, "one subscribe from one tap: no silent second try");
    assert.equal(c.getState(), "off");

    // The error shown in the row leaves once the state moves on without a click.
    row.querySelector(".af-primary")!.click();
    await settle();
    assert.match(row.textContent, /store unreadable/);
    // Another tab turns them on: this page's next refresh reads On.
    await device.subscribe(base64UrlToBytes(KEY));
    d.permission = "granted";
    await c.refresh();
    assert.equal(c.getState(), "on");
    assert.equal(row.querySelector(".af-config-error"), null);
  } finally { restore(); dom.restore(); }
});

test("the row keeps keyboard focus across its repaint, and does not repaint when nothing changed", async () => {
  const dom = installFakeDom();
  const restore = withDaemon({ NotificationsKey: ok({ public_key: KEY }), NotificationsSubscribe: ok({}), NotificationsTest: ok({ sent: true }) });
  try {
    const { device } = fakeDevice({ permission: "granted", subscribed: true });
    const { c, row } = control(device);
    await c.refresh();
    await c.healing;
    const test = row.querySelectorAll("button").find((b) => b.textContent === "Send a test")!;
    test.focus();
    test.click();
    await settle();
    const active = document.activeElement as unknown as FakeElement;
    assert.equal(active.textContent, "Send a test", "focus follows the rebuilt button");
    const before = row.querySelector(".af-notify__off");
    await c.refresh(); // nothing changed: e.g. coming back to the tab
    assert.equal(row.querySelector(".af-notify__off"), before, "no rebuild");
  } finally { restore(); dom.restore(); }
});
