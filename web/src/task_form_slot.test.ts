// The task form is a lazy chunk (#8798's bundle budget): pins that it opens
// once loaded, at once afterwards, not at all when no longer wanted, and that a
// failed load says so and is retried by the next click.

import { test } from "node:test";
import assert from "node:assert/strict";

import { TASK_FORM_FAILED, type TaskFormModule, taskFormLoader } from "./task_form_slot.js";

const fake = {} as TaskFormModule;
const tick = () => new Promise((r) => setTimeout(r, 0));

test("task form: opens after the first load, then at once; one load serves", async () => {
  let loads = 0;
  const load = taskFormLoader(async () => { loads++; return fake; });
  const opened: TaskFormModule[] = [];
  load((m) => opened.push(m), () => true, () => assert.fail("failed"));
  assert.equal(opened.length, 0, "waits for the chunk");
  await tick();
  assert.deepEqual(opened, [fake]);
  load((m) => opened.push(m), () => true, () => assert.fail("failed"));
  assert.equal(opened.length, 2, "synchronously once loaded");
  assert.equal(loads, 1);
});

test("task form: not opened when no longer wanted by the time it loads", async () => {
  const load = taskFormLoader(async () => fake);
  let opened = 0;
  load(() => opened++, () => false, () => assert.fail("failed"));
  await tick();
  assert.equal(opened, 0);
});

test("task form: a failed load says so, and the next click fetches again", async () => {
  let loads = 0;
  const load = taskFormLoader(async () => { loads++; if (loads === 1) throw new Error("offline"); return fake; });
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
  assert.match(TASK_FORM_FAILED, /^[A-Z][^.]* — [^.]*retry\.$/);
});
