// The #8128 regression tests: editing a task that has NEITHER trigger must not
// invent one. The edit form's trigger select is tri-state (cron | watch |
// none); a triggerless task opens on "none" and a save that touches another
// field submits both cron and watchCmd EMPTY, so the stored draft stays
// triggerless — on the buggy form the picker's reset "0 9 * * *" silently
// became the task's cron. "none" is an edit-mode choice only: a created task
// is armed (enabled), which requires exactly one trigger.
import assert from "node:assert/strict";
import test from "node:test";
import type { HostOption } from "./backends.js";
import { FakeEvent, type FakeElement, installFakeDom } from "./fakedom.js";
import type { ProgramCatalog } from "./programs.js";
import type { AddTaskInput } from "./tasks.js";
import { addTaskModal, editTaskModal } from "./task_form.js";
import type { OnCompleteOption, TaskData } from "./types.js";

const PROGRAMS: ProgramCatalog = {
  programs: [{ name: "claude" }],
  default: "claude",
};
const ON_COMPLETE: OnCompleteOption[] = [{ value: "keep", hint: "" }];
const HOSTS: HostOption[] = [];

function taskData(over: Partial<TaskData>): TaskData {
  return {
    id: "abc12345",
    name: "someday",
    prompt: "do it",
    project_path: "/repo",
    program: "claude",
    enabled: false,
    created_at: "2026-01-01T00:00:00Z",
    ...over,
  };
}

function openEdit(task: TaskData) {
  const { restore } = installFakeDom();
  const submitted: AddTaskInput[] = [];
  const handle = editTaskModal(["/repo"], task, {
    onSubmit: (input) => submitted.push(input),
    onCancel: () => {},
    loadPrograms: () => Promise.resolve(PROGRAMS),
    loadOnComplete: () => Promise.resolve(ON_COMPLETE),
    loadHosts: () => Promise.resolve(HOSTS),
  });
  return { restore, root: handle.el as unknown as FakeElement, submitted };
}

function field(root: FakeElement, label: string): FakeElement {
  const el = root.querySelector(`[aria-label="${label}"]`);
  assert.ok(el, `no field labelled ${label}`);
  return el;
}

function submit(root: FakeElement): void {
  const form = root.querySelector("form");
  assert.ok(form, "modal form not found");
  form.dispatchEvent(new FakeEvent("submit"));
}

const flush = (): Promise<void> => new Promise((resolve) => setTimeout(resolve, 0));

test("a triggerless task opens on \"none\" and saves with no trigger", async (t) => {
  const { restore, root, submitted } = openEdit(taskData({}));
  t.after(restore);
  await flush();
  assert.equal(field(root, "Trigger type").value, "none",
    "a task with no trigger must open on \"none\", not the picker's reset cron");

  field(root, "Task name").value = "someday-renamed";
  submit(root);
  assert.equal(submitted.length, 1, "an untouched trigger must submit, not refuse");
  assert.equal(submitted[0].trigger, "none");
  assert.equal(submitted[0].cron, "", "a triggerless save must not emit a cron (#8128)");
  assert.equal(submitted[0].watchCmd, "", "a triggerless save must not emit a watch command (#8128)");
});

test("choosing \"none\" on an enabled task is refused, not bounced to the daemon", async (t) => {
  const { restore, root, submitted } = openEdit(taskData({ cron_expr: "0 9 * * *", enabled: true }));
  t.after(restore);
  await flush();
  const trigger = field(root, "Trigger type");
  assert.equal(trigger.value, "cron");
  trigger.value = "none";
  trigger.dispatchEvent(new FakeEvent("change"));

  submit(root);
  assert.equal(submitted.length, 0, "an enabled task may not save triggerless");
  const err = root.querySelector(".af-modal-error");
  assert.ok(err && err.hidden === false, "the refusal must surface as the modal error");
  assert.match(err.textContent ?? "", /enabled task needs a trigger/);
});

test("a disabled task can deliberately shed its trigger via \"none\"", async (t) => {
  const { restore, root, submitted } = openEdit(taskData({ cron_expr: "0 9 * * *" }));
  t.after(restore);
  await flush();
  const trigger = field(root, "Trigger type");
  trigger.value = "none";
  trigger.dispatchEvent(new FakeEvent("change"));

  submit(root);
  assert.equal(submitted.length, 1);
  assert.equal(submitted[0].trigger, "none");
  assert.equal(submitted[0].cron, "", "the clear must ride the patch explicitly");
  assert.equal(submitted[0].watchCmd, "");
});

test("the add form offers no \"none\" trigger — a created task is armed", async (t) => {
  const { restore } = installFakeDom();
  t.after(restore);
  const handle = addTaskModal(["/repo"], "/repo", {
    onSubmit: () => {},
    onCancel: () => {},
    loadPrograms: () => Promise.resolve(PROGRAMS),
    loadOnComplete: () => Promise.resolve(ON_COMPLETE),
    loadHosts: () => Promise.resolve(HOSTS),
  });
  const root = handle.el as unknown as FakeElement;
  await flush();
  const trigger = field(root, "Trigger type");
  const values = trigger.children.filter((c) => c.tagName === "OPTION").map((c) => c.value);
  assert.deepEqual(values, ["cron", "watch"],
    "create mode must not offer \"none\" — an enabled task needs a trigger (#8128)");
});
