// #8656 PR 7b: the web's backend move. No DOM, as in the rest of web/src/*.test.ts:
// the dialog's rule and the API calls are pinned through their pure halves and a
// stubbed fetch.
import { test } from "node:test";
import assert from "node:assert/strict";

import { ApiError, MUTATION_COMMITTED_ERROR_CODE } from "./api.js";
import { checkSessionMove, heldCause, moveSession } from "./move_api.js";
import { moveTargetOption } from "./backends.js";
import { MOVE_BACK_DETAIL, MOVE_LIST_CAP, moveDecision, moveDetailShown, moveListLines, shellQuote, tooManyIgnoredText } from "./move_modal.js";
import { type MoveRun, moveFailureRoute, runMove } from "./move_run.js";
import { appendMutationOutcome } from "./recovery.js";
import { handoffActionVisible } from "./status.js";
import type { SessionData } from "./types.js";

function capture(data: unknown = { ok: true, refusals: [], ignored: [] }): { url: string; body: Record<string, unknown> } {
  const cap = { url: "", body: {} as Record<string, unknown> };
  (globalThis as { fetch: unknown }).fetch = async (url: string, init: RequestInit): Promise<Response> => {
    cap.url = url;
    cap.body = JSON.parse(String(init.body));
    return { ok: true, status: 200, statusText: "OK", json: async () => ({ data, error: null }) } as unknown as Response;
  };
  return cap;
}

test("a hook session the daemon marks move_to=local shows the action; nothing else changes", () => {
  const base = { title: "w" } as SessionData;
  assert.equal(handoffActionVisible({ ...base, move_to: "local" }), true);
  assert.equal(handoffActionVisible({ ...base, can_handoff: true }), true);
  assert.equal(handoffActionVisible(base), false, "no move and no swap: no action");
});

test("the move target comes from the catalog: an available option it marks, by its own name", () => {
  assert.equal(moveTargetOption([{ name: "hook", label: "Remote sandbox (hook)", status: "available" }]), null);
  assert.equal(moveTargetOption([{ name: "hook", label: "L", status: "unavailable", move_target: true }]), null);
  assert.equal(moveTargetOption([{ name: "hook", label: "L", status: "available", move_target: true }])?.name, "hook");
});

test("the dialog refuses on any refusal, asks about ignored files, and moves otherwise", () => {
  assert.equal(moveDecision({ ok: true, refusals: ["its agent is working"], ignored: [".env"] }), "refused");
  assert.equal(moveDecision({ ok: true, refusals: [], ignored: [".env"] }), "discard");
  assert.equal(moveDecision({ ok: true, refusals: [], ignored: [] }), "move");
});

test("past what the dialog lists, it asks no consent and points to the command", () => {
  const names = (n: number) => Array.from({ length: n }, (_, i) => `f${i}.log`);
  assert.equal(moveDecision({ ok: true, refusals: [], ignored: names(MOVE_LIST_CAP) }), "discard", "the whole list is shown");
  assert.equal(moveDecision({ ok: true, refusals: [], ignored: names(MOVE_LIST_CAP + 1) }), "too-many");
  const text = tooManyIgnoredText("fix auth", 51);
  assert.match(text, /fix auth has 51 ignored files or folders in the sandbox, more than this dialog can list/);
  assert.match(text, /af sessions handoff 'fix auth' --backend local --dry-run/);
  assert.match(text, /af sessions handoff 'fix auth' --backend local --discard-ignored/);
});

test("the command names the title as one shell word, whatever it holds", () => {
  assert.equal(shellQuote("it's $(x) `y`"), `'it'\\''s $(x) \`y\`'`);
});

test("a long refusal is listed whole, remedy last", () => {
  const long = "the sandbox's ref(s) refs/tags/wip point at a tree or a blob, not a commit, so af cannot tell whether a remote outside the sandbox has it, and this repository has no such ref at the same object; turn it into a commit and push it, or delete the ref in the sandbox";
  assert.deepEqual(moveListLines([long]), [long]);
});

test("a move back says files outside the repository go with the sandbox", () => {
  assert.match(MOVE_BACK_DETAIL, /Files outside the repository in the sandbox \(its home directory, \/tmp\) do not move and are deleted with it\./);
});

test("a long list is capped, saying how many more", () => {
  const many = Array.from({ length: MOVE_LIST_CAP + 3 }, (_, i) => `f${i}`);
  const lines = moveListLines(many);
  assert.equal(lines.length, MOVE_LIST_CAP + 1);
  assert.equal(lines[lines.length - 1], "and 3 more");
  assert.deepEqual(moveListLines(["a"]), ["a"]);
});

test("checkSessionMove asks the read-only check by stable id", async () => {
  const cap = capture({ ok: true, refusals: [], ignored: [".env"] });
  const res = await checkSessionMove("id-1", "w", "local", "tok");
  assert.equal(cap.url, "/v1/CheckSessionMove");
  assert.deepEqual(cap.body, { id: "id-1", title: "w", repo_id: "", backend: "local" });
  assert.deepEqual(res.ignored, [".env"]);
});

test("moveSession sends the list the user confirmed, and no discard without one", async () => {
  let cap = capture({ ok: true, workspace: "/wt/w" });
  await moveSession("id-1", "w", "local", [".env", "node_modules/"], "tok");
  assert.equal(cap.url, "/v1/HandoffSessionBackend");
  assert.equal(cap.body.discard_ignored, true);
  assert.deepEqual(cap.body.discard_ignored_paths, [".env", "node_modules/"]);

  cap = capture({ ok: true, workspace: "/wt/w" });
  await moveSession("id-1", "w", "hook", [], "tok");
  assert.equal("discard_ignored" in cap.body, false);
  assert.equal("discard_ignored_paths" in cap.body, false);
});

test("an older daemon without the move routes says so; nothing was changed", async () => {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => ({
    ok: false, status: 404, statusText: "Not Found",
    json: async () => ({ data: null, error: { message: 'unknown route "/v1/CheckSessionMove"', daemon_rejected: true } }),
  }) as unknown as Response;
  const err = await checkSessionMove("id-1", "w", "local", "tok").then(() => null, (e: unknown) => e);
  assert.ok(err instanceof ApiError);
  assert.match(err.message, /upgrade it/);
  assert.match(err.message, /nothing was changed/);
});

test("a failed move is reported where the user will see it, and an unconfirmed one is never called failed", () => {
  assert.equal(moveFailureRoute(true, false, true), "confirmed", "committed: the session moved");
  assert.equal(moveFailureRoute(false, true, true), "uncertain", "a dropped reply is not a failure");
  assert.equal(moveFailureRoute(false, true, false), "uncertain");
  assert.equal(moveFailureRoute(false, false, true), "dialog", "a failure with its dialog open stays in it");
  assert.equal(moveFailureRoute(false, false, false), "failed", "after Esc, the notices carry it");
});

// The path openMoveModal runs once the move is confirmed (#8656 7b review): the
// dialog can be gone by the time a minutes-long move answers.
function recordRun(move: () => Promise<never | { ok: boolean }>, open: boolean) {
  const log = { closed: 0, resync: 0, busy: [] as boolean[], errors: [] as string[], outcomes: [] as string[], done: 0 };
  const run: MoveRun = {
    move: move as unknown as MoveRun["move"],
    dialogOpen: () => open,
    closeDialog: () => { log.closed++; open = false; },
    setBusy: (b) => log.busy.push(b),
    setError: (m) => log.errors.push(m),
    resync: () => log.resync++,
    outcome: (_e, kind) => log.outcomes.push(kind),
    done: () => log.done++,
  };
  return { run, log };
}

test("a move that fails after its dialog closed is reported in the notices, not the detached dialog", async () => {
  const refused = new ApiError(409, "session \"w\" is busy with another operation", undefined, true);
  const { run, log } = recordRun(() => Promise.reject(refused), false);
  await runMove(run);
  assert.deepEqual(log.outcomes, ["failed"]);
  assert.deepEqual(log.errors, [], "nothing is written into a dialog nobody sees");
});

test("a move whose reply never came is an unconfirmed outcome with a resync, even with the dialog open", async () => {
  const { run, log } = recordRun(() => Promise.reject(new TypeError("Failed to fetch")), true);
  await runMove(run);
  assert.deepEqual(log.outcomes, ["uncertain"]);
  assert.equal(log.resync, 1);
  assert.equal(log.closed, 1);
  assert.deepEqual(log.errors, [], "never reported as a failure");
});

test("a refused move with its dialog open stays in the dialog; a committed one is confirmed", async () => {
  let r = recordRun(() => Promise.reject(new ApiError(400, "refused", undefined, true)), true);
  await runMove(r.run);
  assert.deepEqual(r.log.errors, ["refused"]);
  assert.deepEqual(r.log.busy, [true, false]);
  assert.deepEqual(r.log.outcomes, []);

  r = recordRun(() => Promise.reject(new ApiError(200, "moved; the brief was not confirmed", MUTATION_COMMITTED_ERROR_CODE)), true);
  await runMove(r.run);
  assert.deepEqual(r.log.outcomes, ["confirmed"]);
  assert.equal(r.log.resync, 1);

  r = recordRun(() => Promise.resolve({ ok: true }), true);
  await runMove(r.run);
  assert.equal(r.log.done, 1);
  assert.equal(r.log.closed, 1);
});

test("the paragraph on how the move works shows only when the dialog can move", () => {
  const names = (n: number) => Array.from({ length: n }, (_, i) => `f${i}`);
  const shown = (res: Parameters<typeof moveDecision>[0]) => moveDetailShown(moveDecision(res));
  assert.equal(shown({ ok: true, refusals: [], ignored: [] }), true, "ready to move");
  assert.equal(shown({ ok: true, refusals: [], ignored: [".env"] }), true, "asks about the ignored files");
  assert.equal(shown({ ok: true, refusals: ["its agent is working"], ignored: [] }), false, "refused: nothing moves");
  assert.equal(shown({ ok: true, refusals: [], ignored: names(MOVE_LIST_CAP + 1) }), false, "left to the command");
});

// The three ways a move can commit (#8656 7b review, P2), through the same
// path the dialog runs: the daemon's reply, moveSession, then runMove.
async function commitWith(data: unknown, open: boolean) {
  capture(data);
  const errs: unknown[] = [];
  const { run, log } = recordRun(() => moveSession("id-1", "w", "local", [], "tok") as never, open);
  run.outcome = (e, kind) => { errs.push(e); log.outcomes.push(kind); };
  await runMove(run);
  return { log, errs };
}

test("a move that committed is told apart: moved, moved with a warning, or held", async () => {
  let r = await commitWith({ ok: true, workspace: "/wt/w" }, true);
  assert.equal(r.log.done, 1, "moved: reported done");
  assert.deepEqual(r.log.outcomes, []);

  r = await commitWith({ ok: true, workspace: "/wt/w", warning: "tearing the sandbox down failed; af retries it in the background" }, true);
  assert.equal(r.log.done, 0);
  assert.deepEqual(r.log.outcomes, ["confirmed"], "moved with a warning: it runs here");
  assert.equal(r.log.resync, 1);

  for (const open of [true, false]) {
    r = await commitWith({ ok: true, workspace: "", warning: HELD_WARNING }, open);
    assert.equal(r.log.done, 0, "held: never a success");
    assert.deepEqual(r.log.outcomes, ["held"], `held, dialog ${open ? "open" : "closed"}: reported as held`);
    assert.deepEqual(r.log.errors, [], "not left in the dialog");
    assert.equal(r.log.resync, 1);
    assert.equal(r.log.closed, open ? 1 : 0);
    const message = String((r.errs[0] as Error).message);
    assert.match(message, /^The move of w is held: no agent runs until its sandbox is confirmed gone; af keeps retrying, and kill still works\./);
    assert.ok(message.endsWith(" Pause_cmd exited 1; the sandbox could not be confirmed gone"), "the daemon's cause is kept");
    assert.equal(message.match(/no agent runs/g)?.length, 1, "said once");
  }
});

// daemon/move.go's hold, word for word (move.Held).
const HELD_WARNING = "move rollback pending: no agent runs for \"w\" until the sandbox is confirmed gone; `af sessions kill` still works: pause_cmd exited 1; the sandbox could not be confirmed gone";

test("a held move's notice keeps only the daemon's cause, else the whole warning", () => {
  assert.equal(heldCause(HELD_WARNING), "Pause_cmd exited 1; the sandbox could not be confirmed gone");
  assert.equal(heldCause("something else went wrong"), "Something else went wrong");
});

test("a held move outranks a completed or failed one in the merged notice", () => {
  assert.equal(appendMutationOutcome({ kind: "confirmed", detail: "a" }, { kind: "held", detail: "b" }).kind, "held");
  assert.equal(appendMutationOutcome({ kind: "held", detail: "a" }, { kind: "failed", detail: "b" }).kind, "held");
  assert.equal(appendMutationOutcome({ kind: "held", detail: "a" }, { kind: "uncertain", detail: "b" }).kind, "uncertain");
});
