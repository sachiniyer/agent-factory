import { test } from "node:test";
import assert from "node:assert/strict";
import { AppShell, type AppState } from "./ui.js";
import type { SessionData } from "./types.js";

test("fallback header rebuilds its callback when a safety projection changes", () => {
  let callbacks: (() => boolean)[] = [];
  const shell = {
    headActionSig: "",
    headActions: { hidden: true, replaceChildren: (...next: (() => boolean)[]) => { callbacks = next; } },
    sessionActionButtons: (session: SessionData) => [() => session.title === "coordinator"],
  };
  const patch = (AppShell.prototype as unknown as {
    patchHeadActions: (state: AppState, session: SessionData) => void;
  }).patchHeadActions;
  const state = { sessions: [], selectedProject: null } as unknown as AppState;
  const session: SessionData = { id: "s-id", title: "worker", branch: "main", can_kill: true };
  patch.call(shell, state, session);
  const before = callbacks[0];
  assert.equal(before(), false);
  patch.call(shell, state, { ...session, title: "coordinator" });
  assert.notEqual(callbacks[0], before, "a new projection must replace the captured callback");
  assert.equal(callbacks[0](), true);
  const titled = callbacks[0];
  patch.call(shell, state, { ...session, title: "coordinator" });
  assert.equal(callbacks[0], titled, "identical safety projections retain the controls");
});

test("a selected row folded away keeps its actions in the header (#8906)", () => {
  let shown: unknown[] = [];
  const shell = {
    headActionSig: "",
    headActions: { hidden: true, replaceChildren: (...next: unknown[]) => { shown = next; } },
    sessionActionButtons: () => ["actions"],
  };
  const patch = (AppShell.prototype as unknown as {
    patchHeadActions: (state: AppState, session: SessionData) => void;
  }).patchHeadActions;
  const repo = { repo_path: "/r" };
  const lead: SessionData = { id: "lead", title: "lead", branch: "b", liveness: 2, can_kill: true, worktree: repo };
  const kid: SessionData = { id: "kid", title: "kid", branch: "b", liveness: 2, can_kill: true, worktree: repo, shown_under: "lead" };
  const filter = { attention: true, "needs-you": true, working: true, "waiting-limit": true, broken: true, archived: false };
  const base = { sessions: [lead, kid], selectedProject: "/r", selectedId: "kid", statusFilter: filter };
  patch.call(shell, base as unknown as AppState, kid);
  assert.equal(shell.headActions.hidden, true, "the open row carries the menu");
  patch.call(shell, { ...base, treeFolded: { selectedId: "kid", ids: ["lead"] } } as unknown as AppState, kid);
  assert.equal(shell.headActions.hidden, false, "folded away, the header carries it");
  assert.deepEqual(shown, ["actions"]);
});
