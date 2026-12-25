import assert from "node:assert/strict";
import test from "node:test";
import { buildTask, deliverHint, deliverRefusal, type AddTaskInput } from "./tasks.js";

const input: AddTaskInput = {
  name: "Nightly", projectPath: "/repo", trigger: "cron", cron: "0 9 * * *",
  watchCmd: "", prompt: "Work", targetSession: "lane", program: "",
};

test("buildTask leaves the mode to the default and forwards a choice", () => {
  assert.equal(buildTask(input).deliver, "");
  assert.equal(buildTask({ ...input, deliver: "mail" }).deliver, "mail");
  assert.equal(buildTask({ ...input, deliver: "prompt" }).deliver, "prompt");
});

test("mail delivery is refused without a target session", () => {
  assert.equal(deliverRefusal("mail", "lane"), null);
  assert.equal(deliverRefusal("", ""), null);
  assert.match(deliverRefusal("mail", "  ")!, /needs a target session/);
});

test("the hint names what each mode does", () => {
  assert.match(deliverHint("mail"), /af mail check/);
  assert.match(deliverHint("prompt"), /Types the prompt/);
  assert.match(deliverHint(""), /existing claude session af can wake \(on this machine, or in a sandbox that supports it\), otherwise typed/);
});
