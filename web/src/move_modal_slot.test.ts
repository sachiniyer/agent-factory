// The move dialog is a lazy chunk (#8656, the shell's bundle budget): pins that
// it opens once loaded, at once afterwards, not at all when no longer wanted
// (another modal opened, or the connection changed, while it loaded), and that
// a failed load says so and is retried by the next click. The loader is the
// task form's (chunk_loader.ts).

import { test } from "node:test";
import assert from "node:assert/strict";

import { MOVE_DIALOG_FAILED, type MoveModalModule, moveModalLoader } from "./move_modal_slot.js";

const fake = {} as MoveModalModule;
const tick = () => new Promise((r) => setTimeout(r, 0));

test("move dialog: opens after the first load, then at once; one load serves", async () => {
  let loads = 0;
  const load = moveModalLoader(async () => { loads++; return fake; });
  const opened: MoveModalModule[] = [];
  load((m) => opened.push(m), () => true, () => assert.fail("failed"));
  assert.equal(opened.length, 0, "waits for the chunk");
  await tick();
  assert.deepEqual(opened, [fake]);
  load((m) => opened.push(m), () => true, () => assert.fail("failed"));
  assert.equal(opened.length, 2, "synchronously once loaded");
  assert.equal(loads, 1);
});

test("move dialog: not opened when no longer wanted by the time it loads", async () => {
  const load = moveModalLoader(async () => fake);
  let opened = 0;
  load(() => opened++, () => false, () => assert.fail("failed"));
  await tick();
  assert.equal(opened, 0);
});

test("move dialog: a failed load says so, and the next click fetches again", async () => {
  let loads = 0;
  const load = moveModalLoader(async () => { loads++; if (loads === 1) throw new Error("offline"); return fake; });
  let failed = 0;
  let opened = 0;
  load(() => opened++, () => true, () => failed++);
  await tick();
  assert.equal(failed, 1);
  assert.equal(opened, 0);
  load(() => opened++, () => true, () => failed++);
  await tick();
  assert.equal(loads, 2, "retried");
  assert.equal(opened, 1);
  assert.match(MOVE_DIALOG_FAILED, /^[A-Z][^.]* — [^.]*retry\.$/);
});
