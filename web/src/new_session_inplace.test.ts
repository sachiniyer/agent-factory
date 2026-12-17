// The new-session modal's checkout option (#8449): the web half of
// `af sessions create --here`. Off by default; checking it is the only way the
// create asks for the project checkout.
import assert from "node:assert/strict";
import test from "node:test";
import type { CreateSessionInput } from "./api.js";
import type { BackendCatalog } from "./backends.js";
import { FakeEvent, type FakeElement, installFakeDom } from "./fakedom.js";
import { IN_PLACE_HINT, newSessionModal } from "./modals.js";
import type { ProgramCatalog } from "./programs.js";

const BACKENDS: BackendCatalog = {
  backends: [{ name: "local", label: "This machine", status: "available" }],
  default: "local",
  default_status: "available",
};
const PROGRAMS: ProgramCatalog = { programs: [{ name: "claude" }], default: "claude" };

function openModal() {
  const { restore } = installFakeDom();
  const submitted: CreateSessionInput[] = [];
  const handle = newSessionModal(["/repo"], "/repo", {
    onSubmit: (values) => submitted.push(values),
    onCancel: () => {},
    loadBackends: () => Promise.resolve(BACKENDS),
    loadPrograms: () => Promise.resolve(PROGRAMS),
    loadAccounts: () => Promise.resolve({ agents: [], defaults: {}, entries: [] }),
    suggestName: () => Promise.resolve(""),
  });
  return { restore, root: handle.el as unknown as FakeElement, submitted };
}

const flush = (): Promise<void> => new Promise((resolve) => setTimeout(resolve, 0));

function control(root: FakeElement, label: string): FakeElement {
  const el = root.querySelector(`[aria-label="${label}"]`);
  assert.ok(el, `no control labelled ${label}`);
  return el;
}

function submit(root: FakeElement): void {
  control(root, "Session title").value = "demo";
  const form = root.querySelector("form");
  assert.ok(form, "modal form not found");
  form.dispatchEvent(new FakeEvent("submit"));
}

test("the checkout option is offered, off by default, with a hint saying what it means", async (t) => {
  const { restore, root, submitted } = openModal();
  t.after(restore);
  await flush();
  const box = control(root, "Work in the project checkout");
  assert.equal(box.checked, false);
  assert.ok(root.textContent.includes(IN_PLACE_HINT), "the hint must sit with the option");
  assert.ok(!root.textContent.includes("Project checkout"), "the summary names it only when it is on");
  submit(root);
  assert.equal(submitted.length, 1);
  assert.equal(submitted[0].inPlace, false, "an untouched option creates a new worktree");
});

test("checking the option sends the create to the project checkout and says so in the summary", async (t) => {
  const { restore, root, submitted } = openModal();
  t.after(restore);
  await flush();
  const box = control(root, "Work in the project checkout");
  box.checked = true;
  box.dispatchEvent(new FakeEvent("change"));
  assert.ok(root.textContent.includes("Project checkout"), "the Defaults summary must show the choice");
  submit(root);
  assert.equal(submitted.length, 1);
  assert.equal(submitted[0].inPlace, true);
});
