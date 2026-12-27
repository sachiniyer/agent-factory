// The Configuration view's slot (#8901): the view is a lazy chunk, so the
// slot keeps every update until the chunk arrives and replays the last one,
// and a failed load says so with a way to try again.

import { test } from "node:test";
import assert from "node:assert/strict";

import { installFakeDom, type FakeElement } from "./fakedom.js";
import { ConfigSlot, CONFIG_VIEW_FAILED, type ConfigModule } from "./config_slot.js";
import { chunkLoader } from "./chunk_loader.js";
import type { ConfigActions } from "./config.js";

const tick = () => new Promise((r) => setTimeout(r, 0));

function fakeModule(updates: unknown[][]) {
  class ConfigPane {
    readonly el: HTMLElement;
    constructor(_a: ConfigActions) { this.el = document.createElement("section"); }
    update(...args: unknown[]): void { updates.push(args); }
  }
  return { ConfigPane } as unknown as ConfigModule;
}

test("the chunk loads on the first show, and the latest update is replayed into it", async () => {
  const dom = installFakeDom();
  try {
    const updates: unknown[][] = [];
    let loads = 0;
    const slot = new ConfigSlot({} as ConfigActions, chunkLoader(async () => { loads++; return fakeModule(updates); }));
    const parent = document.createElement("div");
    parent.append(slot.el);
    const placeholder = slot.el;
    slot.update(...([["first"]] as unknown as Parameters<ConfigSlot["update"]>));
    slot.update(...([["second"]] as unknown as Parameters<ConfigSlot["update"]>));
    assert.equal(loads, 0, "nothing fetched while the view is closed");
    slot.setHidden(false);
    await tick();
    assert.equal(loads, 1);
    assert.notEqual(slot.el, placeholder, "the pane took the placeholder's place");
    assert.equal((parent as unknown as FakeElement).children[0], slot.el as unknown as FakeElement);
    assert.deepEqual(updates, [[["second"]]], "only the latest state is replayed");
    slot.setHidden(true);
    assert.equal(slot.el.hidden, true);
    slot.setHidden(false);
    assert.equal(loads, 1, "loaded once");
  } finally { dom.restore(); }
});

test("a failed load says so, and Try again fetches again", async () => {
  const dom = installFakeDom();
  try {
    let fail = true;
    const slot = new ConfigSlot({} as ConfigActions, chunkLoader(async () => {
      if (fail) throw new Error("offline");
      return fakeModule([]);
    }));
    const parent = document.createElement("div");
    parent.append(slot.el);
    slot.setHidden(false);
    await tick(); await tick();
    const el = slot.el as unknown as FakeElement;
    assert.match(el.textContent, new RegExp(CONFIG_VIEW_FAILED.slice(0, 20)));
    fail = false;
    el.querySelector("button")!.click();
    await tick(); await tick();
    assert.ok(!(slot.el as unknown as FakeElement).textContent.includes("Couldn't load"), "the view replaced the failure");
  } finally { dom.restore(); }
});
