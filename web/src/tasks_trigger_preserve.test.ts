// Regression coverage for the web arm of #8242: an untouched re-save must not
// rewrite a non-canonical-but-equivalent stored cron spelling (leading zeros,
// dow 7, unsorted day list) or trim a stored watch command's surrounding
// whitespace, emitting a spurious cron_expr/watch_cmd patch. The edit form
// (web/src/index.ts openEditTask) now sends these fields as `undefined` when
// semantically unchanged, mirroring the `host` field's existing conditional and
// the TUI's preservedCron/preservedWatch (ui/task_pane.go).
//
// patchedCronExpr/patchedWatchCmd/patchedTargetSession are the pure helpers
// behind the call site; the surface-parity field audit (parity/honesty_test.go)
// still derives their reach because the keys stay present in the updateTask
// literal.
import assert from "node:assert/strict";
import test from "node:test";

import { patchedCronExpr, patchedTargetSession, patchedWatchCmd } from "./tasks.js";

test("patchedCronExpr: an untouched non-canonical cron is left alone (undefined)", () => {
  // The picker regenerates the canonical form; the stored non-canonical spelling
  // must be preserved as undefined so the daemon leaves the stored bytes alone.
  assert.equal(patchedCronExpr("cron", "5 4 * * *", "05 04 * * *"), undefined);
  assert.equal(patchedCronExpr("cron", "0 */3 * * *", "00 */3 * * *"), undefined);
  assert.equal(patchedCronExpr("cron", "*/5 * * * *", "*/05 * * * *"), undefined);
  assert.equal(patchedCronExpr("cron", "0 9 * * 0", "0 9 * * 7"), undefined);
  assert.equal(patchedCronExpr("cron", "0 9 * * 1,2", "0 9 * * 2,1"), undefined);
  // Canonical self is also unchanged.
  assert.equal(patchedCronExpr("cron", "0 9 * * *", "0 9 * * *"), undefined);
  // A Custom cron stored with surrounding whitespace (legacy data, a
  // hand-edited tasks.json — the picker trims on the way out) must round-trip
  // its stored bytes: the regenerated trimmed form is equivalent, so no patch.
  assert.equal(patchedCronExpr("cron", "0 9 * * 1-5", "  0 9 * * 1-5  "), undefined);
  assert.equal(patchedCronExpr("cron", "0 9 * * 1-5", "0 9 * * 1-5\t"), undefined);
});

test("patchedCronExpr: a genuinely changed cron rides the patch", () => {
  assert.equal(patchedCronExpr("cron", "0 10 * * *", "0 9 * * *"), "0 10 * * *");
  assert.equal(patchedCronExpr("cron", "0 9 * * 1", "0 9 * * *"), "0 9 * * 1");
  // Empty stored (a watch/none task switched to cron) sends the generated cron.
  assert.equal(patchedCronExpr("cron", "0 9 * * *", ""), "0 9 * * *");
});

test("patchedCronExpr: shedding the cron trigger clears it only when it was set", () => {
  // Switching to watch/none: clear only when the task actually carried a cron.
  assert.equal(patchedCronExpr("watch", "", "0 9 * * *"), "");
  assert.equal(patchedCronExpr("none", "", "0 9 * * 7"), "");
  // Already empty -> no-op (undefined), so the patch carries no cron_expr.
  assert.equal(patchedCronExpr("watch", "", ""), undefined);
  assert.equal(patchedCronExpr("none", "", ""), undefined);
});

test("patchedWatchCmd: an untouched watch with surrounding whitespace is left alone", () => {
  // Stored with surrounding whitespace (legacy data / hand-edited tasks.json);
  // submit trims, but a no-op save must not rewrite the stored bytes.
  assert.equal(patchedWatchCmd("watch", "tail -F x", "  tail -F x  "), undefined);
  // Canonical self is also unchanged.
  assert.equal(patchedWatchCmd("watch", "tail -F x", "tail -F x"), undefined);
  // Both empty -> no-op.
  assert.equal(patchedWatchCmd("watch", "", ""), undefined);
});

test("patchedWatchCmd: a genuinely changed watch rides the patch", () => {
  assert.equal(patchedWatchCmd("watch", "tail -F new", "tail -F old"), "tail -F new");
  // Empty stored (switching to watch, new command) sends the generated value.
  assert.equal(patchedWatchCmd("watch", "tail -F x", ""), "tail -F x");
});

test("patchedWatchCmd: shedding the watch trigger clears it only when it was set", () => {
  assert.equal(patchedWatchCmd("cron", "", "tail -F x"), "");
  assert.equal(patchedWatchCmd("none", "", "tail -F x"), "");
  assert.equal(patchedWatchCmd("cron", "", ""), undefined);
});

// `target_session` follows the same changed-gate rule the trigger fields got,
// but with a RAW byte comparison rather than a trimmed one. The form seeds the
// field VERBATIM from the stored value but submit trims, so an untouched re-save
// on a padded stored target (" mysession ") would otherwise feed the
// trimmed-submitter ("mysession") in unconditionally — the daemon stores the
// raw bytes and compares byte-wise for its retarget heuristic
// (CanonicalTargetSession preserves non-blank values verbatim), rewriting the
// stored bytes (silently redirecting the next fire to the trimmed title — which
// then misses the original session) AND resetting TargetLostRefusals on a no-op
// (#8150). The helper compares the field's RAW (untrimmed) form value to the
// stored bytes: a byte-equal value is a true no-op (omit the key), while any
// byte-difference — including an explicit whitespace-only retarget that a
// trimmed comparison would wrongly collapse to equal — rides the patch with the
// submit-trimmed value.
test("patchedTargetSession: an untouched target is left alone (undefined)", () => {
  // The field is seeded VERBATIM, so an untouched save leaves the raw form value
  // byte-equal to the stored bytes — even when the stored target carries
  // surrounding whitespace (a deliberately first-class state — CLI and TUI ship
  // it verbatim, and TestPaddedTargetSessionSurvivesWriteVerbatim pins it as a
  // legal, distinct session). Submit trims, but a byte-equal raw value is a true
  // no-op: omit the key so the daemon leaves the stored bytes AND
  // TargetLostRefusals alone (#8150). A touch that lands back on the stored
  // value is byte-equal too, so it is also a no-op.
  assert.equal(patchedTargetSession(" mysession ", " mysession "), undefined);
  assert.equal(patchedTargetSession("  mysession  ", "  mysession  "), undefined);
  assert.equal(patchedTargetSession("mysession", "mysession"), undefined);
  assert.equal(patchedTargetSession("", ""), undefined);
  assert.equal(patchedTargetSession("   ", "   "), undefined);
});

test("patchedTargetSession: an explicit whitespace retarget rides the patch", () => {
  // The case the review flagged: a task aimed at " mysession " whose operator
  // deliberately strips the padding to retarget onto "mysession". These are
  // DISTINCT targets under task.CanonicalTargetSession (non-blank values are
  // preserved byte-for-byte), so a trimmed-only comparison would collapse them
  // onto an untouched no-op and silently drop the retarget. The raw byte
  // comparison sees the difference and ships the submit-trimmed value.
  assert.equal(patchedTargetSession("mysession", " mysession "), "mysession");
  assert.equal(patchedTargetSession(" mysession ", "mysession"), "mysession");
});

test("patchedTargetSession: a genuinely changed target rides the patch", () => {
  // A real retarget ships the submit-trimmed value.
  assert.equal(patchedTargetSession("newsession", "oldsession"), "newsession");
  assert.equal(patchedTargetSession("mysession", " mysession  old "), "mysession");
  // Empty stored (switching from no-target to a target) sends the new value.
  assert.equal(patchedTargetSession("mysession", ""), "mysession");
  // Clearing an existing target (stored nonempty, submit empty) emits "".
  assert.equal(patchedTargetSession("", "mysession"), "");
  assert.equal(patchedTargetSession("", " mysession "), "");
  // An all-whitespace stored value canonicalizes to "" (CanonicalTargetSession),
  // so clearing it lands on the same canonical target — harmless to send.
  assert.equal(patchedTargetSession("", "   "), "");
});
