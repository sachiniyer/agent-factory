// Unit coverage for the notifications control's rules (#8796): which state a
// browser is in, read from features, and the words each state shows.

import { test } from "node:test";
import assert from "node:assert/strict";

import { base64UrlToBytes, notifyCopy, notifyState, sameKey, type NotifyEnv } from "./notifications.js";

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
