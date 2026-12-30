import test from "node:test";
import assert from "node:assert/strict";
import { keys, summarize, regressions, bundleBytes } from "./check.mjs";
const row = value => Object.fromEntries(keys.map(k => [k, value]));
const budgets = () => Object.fromEntries(keys.map(k => [k, { baseline: 10, margin: 2 }]));
test("mean at budget passes; one metric above budget fails", () => {
  const metrics = summarize([row(11), row(12), row(13)]);
  assert.deepEqual(regressions(metrics, budgets()), []);
  metrics.echo_ms.mean += .001;
  assert.deepEqual(regressions(metrics, budgets()), ["echo_ms"]);
  assert.equal(metrics.rail_ms.min, 11);
  assert.equal(metrics.rail_ms.max, 13);
  assert.equal(metrics.rail_ms.stddev, Math.sqrt(2 / 3));
});
test("partial, corrupt and absent observations cannot silently turn green", () => {
  assert.throws(() => summarize([row(1), row(1)]));
  for (const bad of [undefined, NaN, Infinity, -1, "1"]) {
    assert.throws(() => summarize([row(1), { ...row(1), echo_ms: bad }, row(1)]));
  }
  assert.throws(() => regressions(summarize([row(1), row(1), row(1)]), {}));
  const b = budgets(); b.echo_ms.margin = -1;
  assert.throws(() => regressions(summarize([row(1), row(1), row(1)]), b));
});
test("lazy bundles are measured apart from the shell", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("aaaa")], ["lazy/docs-editor.js", Buffer.from("bb")], ["icons/x.css", Buffer.from("c")]]);
  assert.equal(sum.raw_bytes, 5);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.ok(sum.gzip_bytes > 0 && sum.lazy_gzip_bytes > 0);
});

test("the mermaid chunk is measured apart from the Docs lazy bundle", () => {
  const sum = bundleBytes([["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/mermaid.js", Buffer.from("bbbbb")]]);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.mermaid_raw_bytes, 5);
  assert.equal(sum.raw_bytes, 0);
  assert.ok(sum.mermaid_gzip_bytes > 0);
});

test("the mermaid frame document still measures as mermaid (#6669)", () => {
  // The renderer ships as lazy/mermaid-frame.html now — still the lazy
  // mermaid* payload, so it must still land under mermaid_, not vanish.
  const sum = bundleBytes([["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/mermaid-frame.html", Buffer.from("bbbbb")]]);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.mermaid_raw_bytes, 5);
  assert.equal(sum.raw_bytes, 0);
});

test("the codeblocks chunk is measured apart from the Docs lazy bundle", () => {
  const sum = bundleBytes([["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/codeblocks.js", Buffer.from("bbb")]]);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.codeblocks_raw_bytes, 3);
  assert.equal(sum.mermaid_raw_bytes, 0);
  assert.ok(sum.codeblocks_gzip_bytes > 0);
});

test("the task form chunk is measured apart from the Docs lazy bundle and the shell (#8798)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/task-form.js", Buffer.from("bbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.taskform_raw_bytes, 4);
  assert.ok(sum.taskform_gzip_bytes > 0);
});

test("the move dialog chunk is measured apart from the Docs lazy bundle and the shell (#8656)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/move-modal.js", Buffer.from("bbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.movemodal_raw_bytes, 4);
  assert.ok(sum.movemodal_gzip_bytes > 0);
});

test("the mail list chunk is measured apart from the Docs lazy bundle and the shell (#8235)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/mail-list.js", Buffer.from("bbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.maillist_raw_bytes, 4);
  assert.ok(sum.maillist_gzip_bytes > 0);
});

test("the Configuration view chunk is measured apart from the Docs lazy bundle and the shell (#8901)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/config-view.js", Buffer.from("bbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.configview_raw_bytes, 4);
  assert.ok(sum.configview_gzip_bytes > 0);
});

test("the image paste chunk is measured apart from the Docs lazy bundle and the shell (#8902)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/image-paste.js", Buffer.from("bbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.imagepaste_raw_bytes, 3);
  assert.ok(sum.imagepaste_gzip_bytes > 0);
});

test("the session dialogs chunk is measured apart from the Docs lazy bundle and the shell (#8899)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/session-dialogs.js", Buffer.from("bbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.sessiondialogs_raw_bytes, 4);
  assert.ok(sum.sessiondialogs_gzip_bytes > 0);
});

test("the tell-the-agent chunk is measured apart from the Docs lazy bundle and the shell (#8952)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/tell-agent.js", Buffer.from("bbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.tellagent_raw_bytes, 4);
  assert.ok(sum.tellagent_gzip_bytes > 0);
});

test("the terminal find chunk is measured apart from the Docs lazy bundle and the shell (#8954)", () => {
  const sum = bundleBytes([["af-web.js", Buffer.from("a")], ["lazy/docs-editor.js", Buffer.from("aa")], ["lazy/terminal-find.js", Buffer.from("bbbbb")]]);
  assert.equal(sum.raw_bytes, 1);
  assert.equal(sum.lazy_raw_bytes, 2);
  assert.equal(sum.terminalfind_raw_bytes, 5);
  assert.ok(sum.terminalfind_gzip_bytes > 0);
});
