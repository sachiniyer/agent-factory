// Unit coverage for tabBarSig (#1737 follow-up). The signature decides WHEN the tab
// bar is rebuilt: it must change when anything the bar DRAWS changes (tab set, active
// index, shown-in-a-pane set, manageability) and must NOT change on an unrelated
// session-status snapshot. That second property is the fix — a status-only rebuild
// would replaceChildren() the bar and destroy the button a user just grabbed to drag a
// freshly-created tab, aborting the native HTML5 drag mid-gesture.

import { test } from "node:test";
import assert from "node:assert/strict";

import {
  canManageTabs,
  restoreRequiresConfirmation,
  documentTitle,
  refreshIdleReasonAges,
  retryActionForSession,
  markDeliveredActionForSession,
  isActionableSession,
  isKillableSession,
  isOpenableSession,
  sessionRow,
  skippedRepoReasonLabel,
  skippedRepoRepairHint,
  SKIPPED_REPO_REASON,
  supportsTabManagement,
  tabBarSig,
  tabCreationUnavailableReason,
  canCreateTabKind,
  canCloseTabs,
  canMutateTabRoster,
  offeredNewTabKinds,
} from "./ui.js";
import type { AppState } from "./ui.js";
import { InFlightOp, Liveness, type SessionData } from "./types.js";
import { OptimisticSessions } from "./optimistic.js";

// Minimal DOM for sessionRow units (the same hand-rolled approach as
// phone-header.test.ts): createElement/createElementNS feed h() and icon(),
// and click() runs a row's onclick the way real activation does.
class RowElement extends EventTarget {
  children: RowElement[] = [];
  className = "";
  textContent = "";
  onclick: ((e: Event) => void) | null = null;
  dataset: Record<string, string> = {};
  attrs = new Map<string, string>();
  constructor(readonly tagName = "div") { super(); }
  append(...children: (RowElement | string)[]) {
    for (const child of children) {
      if (typeof child === "string") this.textContent += child;
      else this.children.push(child);
    }
  }
  replaceChildren() { this.children = []; this.textContent = ""; }
  setAttribute(k: string, v: string) { this.attrs.set(k, v); }
  getAttribute(k: string) { return this.attrs.get(k) ?? null; }
  removeAttribute(k: string) { this.attrs.delete(k); }
  click() { this.onclick?.(new Event("click")); this.dispatchEvent(new Event("click")); }
}
Object.assign(globalThis, {
  document: Object.assign(new EventTarget(), {
    createElement: (tag: string) => new RowElement(tag),
    createElementNS: (_ns: string, tag: string) => new RowElement(tag),
  }),
});

function sess(over: Partial<SessionData> = {}): SessionData {
  return { id: "a", title: "s", branch: "b", ...over };
}

/** A row under the given projection, with a counting open spy and inert actions. */
function row(over: Partial<SessionData> = {}) {
  const open = { calls: 0 };
  const el = sessionRow(
    sess(over),
    false,
    () => { open.calls += 1; },
    () => new RowElement() as unknown as HTMLElement,
  ) as unknown as RowElement;
  return { el, open };
}

/** A minimal AppState carrying only the fields tabBarSig reads. */
function state(over: Partial<AppState> = {}): AppState {
  return {
    selectedId: "a",
    sessions: [sess({ tabs: [{ name: "agent", kind: 0 }] })],
    activeTab: 0,
    shownTabs: [0],
    ...over,
  } as AppState;
}

test("relative idle ages refresh without a session event", () => {
  const row = {
    dataset: {
      idleTitleBase: "worker — Ready",
      idleTitleModel: "",
      idleTitleArchive: "; archive incomplete",
    },
    title: "",
    setAttribute(name: string, value: string) {
      if (name === "title") this.title = value;
    },
  };
  const idle = {
    dataset: {
      idleReason: "settled-after-pane-change",
      paneChurnAt: "2026-08-10T12:50:00Z",
    },
    textContent: "pane changed · <1m ago",
    closest: () => row,
  };
  const root = { querySelectorAll: () => [idle] };

  refreshIdleReasonAges(root as unknown as ParentNode, new Date("2026-08-10T15:00:00Z"));
  assert.equal(idle.textContent, "pane changed · 2h ago");
  assert.equal(row.title, "worker — Ready; pane changed · 2h ago; archive incomplete");
});

test("rail actionability is granted only by the daemon projection (#2234)", () => {
  assert.equal(
    isActionableSession(sess({ lifecycle_action: "archive" })),
    true,
    "a stable row with the projected verb is actionable",
  );
  assert.equal(
    isActionableSession(sess()),
    false,
    "the browser must not infer an action from a settled-looking row",
  );
  assert.equal(
    isActionableSession(sess({ id: undefined, lifecycle_action: "archive" })),
    false,
    "a malformed id-less capability fails closed",
  );
});

test("the reserved root agent is openable without a lifecycle verb (#5406)", () => {
  // The daemon withholds archive/restore from root by design, so a healthy root
  // projects can_kill and is_root but no lifecycle_action. It must still open.
  const root = { is_root: true, can_kill: true };
  assert.equal(isOpenableSession(sess(root)), true, "healthy root opens");
  assert.equal(isActionableSession(sess(root)), false, "root still gets no archive/restore verb");
  assert.equal(isOpenableSession(sess({ lifecycle_action: "archive" })), true, "actionable rows still open");
  assert.equal(isOpenableSession(sess({ can_kill: true })), false, "a non-root row without a verb stays inert");
  for (const [name, over] of Object.entries({
    "id-less": { id: undefined },
    creating: { in_flight_op: InFlightOp.Creating },
    "kill pending": { user_killed: true },
    "startup unknown": { startup_state_unknown: true },
    "account swap": { pending_account_swap: {} },
    unreachable: { unreachable: { since: "2026-10-28T00:00:00Z", error: "x" } },
  }) as Array<[string, Partial<SessionData>]>) {
    assert.equal(isOpenableSession(sess({ ...root, ...over })), false, `root fails closed: ${name}`);
  }
});

test("root is not openable while any op is in flight; idle root and non-root rows unchanged (#6104)", () => {
  const root = { is_root: true, can_kill: true };
  assert.equal(isOpenableSession(sess(root)), true, "idle root opens");
  for (const [name, op] of Object.entries(InFlightOp)) {
    if (op === InFlightOp.None) continue;
    assert.equal(isOpenableSession(sess({ ...root, in_flight_op: op })), false, `root with ${name} in flight`);
  }
  // The real optimistic projection of a root delete / archive: it sets the op and
  // clears the verbs but not user_killed, so the op itself must fence the row.
  for (const kind of ["kill", "archive"] as const) {
    const model = new OptimisticSessions();
    const row = sess({ ...root, liveness: Liveness.Ready, worktree: { repo_path: "/repo" } });
    model.reset([row]);
    assert.ok(model.begin(kind, row));
    const projected = model.project()[0];
    assert.equal(projected.user_killed, undefined);
    assert.equal(isOpenableSession(projected), false, `root ${kind} pending`);
  }
  // Non-root rows keep routing through isActionableSession.
  assert.equal(isOpenableSession(sess({ lifecycle_action: "archive" })), true);
  assert.equal(isOpenableSession(sess({ lifecycle_action: "archive", in_flight_op: InFlightOp.Killing })), true,
    "a non-root row is unchanged by this fence (its verbs are cleared by the projection)");
});

test("a live session stays openable through its agent tab's restore (#8053)", () => {
  // OpRestoring withholds lifecycle_action because the op fence refuses a
  // competing mutation — not because the row stopped being a live session.
  // The restore respawns only the agent tab while sibling tabs keep their
  // live panes and streams; unbinding the row here is what tore a shell pane
  // down mid-keystroke and swallowed the input typed into it.
  for (const lv of ["Lost", "Dead"] as const) {
    assert.equal(
      isOpenableSession(sess({ liveness: Liveness[lv], in_flight_op: InFlightOp.Restoring })),
      true,
      `a ${lv} row stays openable through its own restore`,
    );
  }
  // Root gets the same exception — its agent tab restores the same way.
  assert.equal(
    isOpenableSession(
      sess({ is_root: true, liveness: Liveness.Lost, in_flight_op: InFlightOp.Restoring }),
    ),
    true,
    "a lost root under its own restore stays openable",
  );
  // An archived row's restore is the shelved-record case — nothing under it is
  // live — so it stays inert.
  assert.equal(
    isOpenableSession(sess({ liveness: Liveness.Archived, in_flight_op: InFlightOp.Restoring })),
    false,
    "an archived row's restore stays inert",
  );
  // A restore projected on a row that never went lost stays fenced (the daemon
  // only raises OpRestoring on Lost/Archived rows — fail closed on a shape it
  // does not emit).
  assert.equal(
    isOpenableSession(sess({ liveness: Liveness.Ready, in_flight_op: InFlightOp.Restoring })),
    false,
    "a Ready row carrying OpRestoring stays fenced",
  );
  // Every OTHER op still fences a lost row.
  for (const [name, op] of Object.entries(InFlightOp)) {
    if (op === InFlightOp.None || op === InFlightOp.Restoring) continue;
    assert.equal(
      isOpenableSession(sess({ liveness: Liveness.Lost, in_flight_op: op })),
      false,
      `a Lost row with ${name} in flight stays fenced`,
    );
  }
  // The same durable causes that fence root still fence a restoring row.
  for (const [name, over] of Object.entries({
    "id-less": { id: undefined },
    "kill pending": { user_killed: true },
    "startup unknown": { startup_state_unknown: true },
    "account swap": { pending_account_swap: {} },
    unreachable: { unreachable: { since: "2026-10-28T00:00:00Z", error: "x" } },
  }) as Array<[string, Partial<SessionData>]>) {
    assert.equal(
      isOpenableSession(
        sess({ liveness: Liveness.Lost, in_flight_op: InFlightOp.Restoring, ...over }),
      ),
      false,
      `a restoring row fails closed: ${name}`,
    );
  }
  // Openable does not grow a verb — the op fence still withholds the lifecycle
  // action until the restore completes.
  assert.equal(
    isActionableSession(sess({ liveness: Liveness.Lost, in_flight_op: InFlightOp.Restoring })),
    false,
    "the restore fence still withholds the lifecycle verbs",
  );
});

test("a restoring row stays clickable and reads working, not inert (#8053)", () => {
  const { el, open } = row({ liveness: Liveness.Lost, in_flight_op: InFlightOp.Restoring });
  assert.equal(el.dataset.state, "working", "the op still reads as working");
  assert.notEqual(el.getAttribute("aria-disabled"), "true", "the row must not read as disabled");
  assert.ok(!el.className.includes("af-row-inert"), "the row must not be styled inert");
  el.click();
  assert.equal(open.calls, 1, "a click still opens the row mid-restore");
});

test("a healthy root row is clickable and carries no lifecycle controls (#5406)", () => {
  const { el, open } = row({ is_root: true, can_kill: true });
  assert.notEqual(el.getAttribute("aria-disabled"), "true", "root must not read as disabled");
  assert.ok(!el.className.includes("af-row-inert"), "root must not be styled inert");
  el.click();
  assert.equal(open.calls, 1, "a click on root reaches the open callback");
});

test("kill addressability is independent and fails closed", () => {
  assert.equal(
    isKillableSession(sess({ can_kill: true })),
    true,
    "a stable row with the projected teardown capability is killable",
  );
  assert.equal(
    isKillableSession(sess({ lifecycle_action: "archive" })),
    false,
    "the lifecycle verb must not implicitly grant teardown",
  );
  assert.equal(
    isKillableSession(sess({ id: undefined, can_kill: true })),
    false,
    "an id-less teardown capability fails closed",
  );
});

test("a managed-but-inert row is marked disabled and explains itself (#4394)", () => {
  // can_kill without lifecycle_action — the observed shape: a pending account
  // swap suppresses the verb while teardown stays available. Before the fix the
  // row took NEITHER branch — no click handler AND no aria-disabled — so it
  // drew its Kill button, looked live, and silently swallowed every click.
  const { el, open } = row({ can_kill: true, pending_account_swap: {} });
  assert.equal(el.getAttribute("aria-disabled"), "true", "an inert row must not read as live");
  const actions = el.children[el.children.length - 1];
  assert.equal(
    actions.getAttribute("aria-disabled"),
    "false",
    "the row's disabled marker must not read onto its live Delete control",
  );
  el.click();
  assert.equal(open.calls, 0, "a click on an inert row must not reach the open callback");
  assert.match(
    el.getAttribute("title") ?? "",
    /cannot be opened · account swap in progress/,
    "the title names why the row cannot be opened",
  );
});

test("the inert reason names the suppressing condition the daemon projected", () => {
  // Killable without the verb means lifecycleActionFor withheld it for one of
  // the durable causes still on the wire; each gets its own short reason, and
  // an unrecognized cause still refuses out loud rather than going silent.
  for (const [over, reason] of [
    // A kill tombstone is durable intent, not an active operation: a failed
    // teardown leaves it as the retry handle, so the reason says pending.
    [{ user_killed: true }, "cannot be opened · kill pending"],
    [{ startup_state_unknown: true }, "cannot be opened · startup could not be confirmed"],
    [{ pending_account_swap: {} }, "cannot be opened · account swap in progress"],
    [{}, "cannot be opened"],
  ] as const) {
    const { el, open } = row({ can_kill: true, ...over });
    assert.equal(el.getAttribute("aria-disabled"), "true", `${reason}: still marked inert`);
    el.click();
    assert.equal(open.calls, 0, `${reason}: no open on click`);
    assert.match(el.getAttribute("title") ?? "", new RegExp(reason));
  }
});

test("an actionable row still opens on click and carries no disabled marker", () => {
  const { el, open } = row({ lifecycle_action: "archive", can_kill: true });
  assert.equal(el.getAttribute("aria-disabled"), null);
  assert.doesNotMatch(el.getAttribute("title") ?? "", /cannot be opened/);
  el.click();
  assert.equal(open.calls, 1, "the fix must not disable a row that CAN open");
});

test("the selected row is the rail's Tab stop; others carry no tabindex (#6409)", () => {
  const noActions = () => new RowElement() as unknown as HTMLElement;
  const { el } = row({ lifecycle_action: "archive", can_kill: true });
  assert.equal(el.getAttribute("tabindex"), null, "an unselected row is as unfocusable as a plain li");
  const selected = sessionRow(sess({ lifecycle_action: "archive", can_kill: true }), true, () => {}, noActions);
  assert.equal(selected.getAttribute("tabindex"), "0", "the selected row carries the listbox's one stop");
  const reused = sessionRow(sess({ lifecycle_action: "archive", can_kill: true }), false, () => {}, noActions, selected);
  assert.equal(reused.getAttribute("tabindex"), null, "a reused element loses the stop on deselection");
});

test("each rail option names its state in visually hidden text", () => {
  const hidden = (el: RowElement): string[] => [
    ...(el.className === "af-visually-hidden" ? [el.textContent.trim()] : []),
    ...el.children.flatMap(hidden),
  ];
  const cases: Array<[Partial<SessionData>, string]> = [
    [{ liveness: Liveness.Ready }, "Idle"],
    [{ liveness: Liveness.Running }, "Working"],
    [{ liveness: Liveness.Ready, attention: { set_at: "2026-10-22T00:00:00Z" } }, "Needs attention"],
    [{ liveness: Liveness.Archived }, "Archived"],
  ];
  for (const [over, label] of cases) {
    assert.deepEqual(hidden(row(over).el), [label]);
  }
});

test("an unmanaged inert row stays disabled without a managed-row reason", () => {
  // A creating row has no session yet and no Kill button — the pre-existing
  // aria-disabled case the fix must not regress or over-explain.
  const { el, open } = row({ in_flight_op: InFlightOp.Creating });
  assert.equal(el.getAttribute("aria-disabled"), "true");
  el.click();
  assert.equal(open.calls, 0);
  assert.doesNotMatch(el.getAttribute("title") ?? "", /cannot be opened/);
});

test("Retry names an ambiguous handoff separately from a usage-limit retry", () => {
  assert.deepEqual(
    retryActionForSession(sess({
      liveness: Liveness.Running,
      pending_account_swap: {
        manual: true,
        replacement_panes_started: true,
        mission_delivery_status: "could-not-confirm",
      },
    })),
    {
      kind: "handoff",
      label: "Retry handoff",
      title: "Retry the handoff after inspecting the pane",
    },
  );
  assert.deepEqual(
    retryActionForSession(sess({
      liveness: Liveness.Running,
      in_flight_op: InFlightOp.Replacing,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "sent-unverified",
    })),
    {
      kind: "handoff",
      label: "Retry handoff",
      title: "Retry the handoff after inspecting the pane",
    },
  );
  assert.deepEqual(
    retryActionForSession(sess({
      liveness: Liveness.Running,
      in_flight_op: InFlightOp.Replacing,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "could-not-confirm",
      startup_state_unknown: true,
    })),
    {
      kind: "handoff",
      label: "Retry handoff",
      title: "Retry the handoff after inspecting the pane",
    },
    "a startup-unknown ambiguous row is the #4429 wedge — the explicit retry's " +
    "own readiness wait re-proves the binding before the composer is touched",
  );
  assert.deepEqual(
    retryActionForSession(sess({
      liveness: Liveness.LimitReached,
      in_flight_op: InFlightOp.Replacing,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "could-not-confirm",
      startup_state_unknown: true,
    })),
    {
      kind: "handoff",
      label: "Queue for limit resume",
      title: "Queue the pending mission — it sends when the agent resumes",
    },
    "a startup-unknown handoff at its limit is queued into the scheduled " +
    "retry, not resent — the label must say so (#6928 review MED)",
  );
  assert.deepEqual(
    retryActionForSession(sess({ liveness: Liveness.LimitReached })),
    { kind: "limit", label: "Retry limit", title: "Retry after the usage limit" },
  );
  assert.equal(retryActionForSession(sess({ liveness: Liveness.Ready })), null);
});

test("Mark delivered is offered exactly for confirmable pending deliveries", () => {
  // The #4429 wedge: ambiguous verdict + fence + startup-unknown — the row no
  // supported verb used to reach.
  assert.deepEqual(
    markDeliveredActionForSession(sess({
      liveness: Liveness.Running,
      in_flight_op: InFlightOp.Replacing,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "sent-unverified",
      startup_state_unknown: true,
    })),
    {
      kind: "handoff",
      label: "Mark delivered",
      title: "The pane already shows the mission landed — retire it without resending",
    },
  );
  // The account-swap sibling's orphaned-respawn shape.
  assert.deepEqual(
    markDeliveredActionForSession(sess({
      liveness: Liveness.Ready,
      in_flight_op: InFlightOp.Respawning,
      pending_account_swap: {
        manual: true,
        replacement_panes_started: true,
        mission_delivery_status: "could-not-confirm",
      },
    })),
    {
      kind: "handoff",
      label: "Mark delivered",
      title: "The pane already shows the mission landed — retire it without resending",
    },
  );
  // Positive non-delivery belongs to automatic recovery, not an attestation.
  assert.equal(
    markDeliveredActionForSession(sess({
      liveness: Liveness.Running,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "not-delivered",
    })),
    null,
  );
  // A lost runtime has no pane the mission could have landed in.
  assert.equal(
    markDeliveredActionForSession(sess({
      liveness: Liveness.Lost,
      startup_state_unknown: true,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "sent-unverified",
    })),
    null,
  );
  assert.equal(markDeliveredActionForSession(sess({ liveness: Liveness.Ready })), null);
});

test("an unrelated status/title snapshot on the selected session keeps the SAME sig", () => {
  const base = state();
  // Same tabs, active, shown — only the liveness + title changed (a rail event). The
  // bar draws none of that, so it must NOT be rebuilt (no drag-breaking churn).
  const churned = state({
    sessions: [sess({ tabs: [{ name: "agent", kind: 0 }], liveness: Liveness.Running, title: "s (working)" })],
  });
  assert.equal(tabBarSig(base), tabBarSig(churned));
});

test("an unrelated OTHER session appearing/updating keeps the SAME sig", () => {
  const base = state();
  const withNeighbor = state({
    sessions: [
      sess({ tabs: [{ name: "agent", kind: 0 }] }),
      sess({ id: "z", title: "other", tabs: [{ name: "agent", kind: 0 }] }),
    ],
  });
  assert.equal(tabBarSig(base), tabBarSig(withNeighbor));
});

test("creating a tab on the selected session CHANGES the sig (a real rebuild)", () => {
  const one = state();
  const two = state({
    sessions: [sess({ tabs: [{ name: "agent", kind: 0 }, { name: "shell", kind: 1 }] })],
  });
  assert.notEqual(tabBarSig(one), tabBarSig(two));
});

test("moving the active tab or the shown-set CHANGES the sig", () => {
  const twoTabs = { tabs: [{ name: "agent", kind: 0 }, { name: "shell", kind: 1 }] };
  const base = state({ sessions: [sess(twoTabs)] });
  assert.notEqual(tabBarSig(base), tabBarSig(state({ sessions: [sess(twoTabs)], activeTab: 1 })));
  assert.notEqual(tabBarSig(base), tabBarSig(state({ sessions: [sess(twoTabs)], shownTabs: [0, 1] })));
});

test("a tab's exit stamp CHANGES the sig — the strip must rebuild into/out of dead (#7944)", () => {
  const live = { tabs: [{ name: "agent", kind: 0 }, { name: "shell", kind: 1 }] };
  const dead = { tabs: [{ name: "agent", kind: 0 }, { name: "shell", kind: 1, exit: { status_known: false } }] };
  const liveSig = tabBarSig(state({ sessions: [sess(live)] }));
  const deadSig = tabBarSig(state({ sessions: [sess(dead)] }));
  assert.notEqual(liveSig, deadSig, "a stamped shell must rebuild the bar into the dead class");
  // And back again: a daemon-cleared stamp (the shell was respawned or the
  // absence was superseded) must rebuild the bar back to live in one event.
  assert.notEqual(deadSig, tabBarSig(state({ sessions: [sess(live)] })));
});

test("the shown-set sig is order-independent (a set, not a list)", () => {
  const twoTabs = { tabs: [{ name: "agent", kind: 0 }, { name: "shell", kind: 1 }] };
  assert.equal(
    tabBarSig(state({ sessions: [sess(twoTabs)], shownTabs: [0, 1] })),
    tabBarSig(state({ sessions: [sess(twoTabs)], shownTabs: [1, 0] })),
  );
});

test("manageability (local vs remote) is part of the sig — the + / × affordances differ", () => {
  const tabs = { tabs: [{ name: "agent", kind: 0 }] };
  assert.notEqual(
    tabBarSig(state({ sessions: [sess({ ...tabs, backend_type: "local" })] })),
    tabBarSig(state({ sessions: [sess({ ...tabs, backend_type: "remote" })] })),
  );
});

test("canManageTabs: an archived session is inert — its + / × are withdrawn (#1809)", () => {
  // Archive PRESERVES web tabs so a restore can render them again, which made an
  // archived session the first one to carry a closable (non-agent) tab. The daemon
  // refuses CreateTab/CloseTab on one, and the × specifically would strip the very
  // URL the archive kept — so the affordances must not be offered at all.
  assert.equal(canManageTabs(sess({ backend_type: "local" })), true, "a live local session manages tabs");
  assert.equal(
    canManageTabs(sess({ backend_type: "local", liveness: Liveness.Archived })),
    false,
    "an archived session is inert",
  );
  assert.equal(canManageTabs(sess({ backend_type: "remote" })), false, "remote tabs stay config-fixed");
});

test("supportsTabManagement: every off-box runtime is withdrawn, not just the hook one (#1874)", () => {
  // This predicate used to read `backend_type !== "remote"`, which named the hook
  // runtime only — so docker/ssh sessions were offered a + and an "Open in VS
  // Code" item that could not work: every Add*Tab path needs a daemon-side git
  // worktree an off-box workspace does not have. The daemon rejects the call, so
  // the affordance could only ever produce an error toast.
  for (const backend_type of ["docker", "ssh", "remote"]) {
    assert.equal(
      supportsTabManagement(sess({ backend_type })),
      false,
      `${backend_type} runs off-box and cannot spawn a tab`,
    );
  }
});

test("supportsTabManagement: local and legacy records keep tab management", () => {
  assert.equal(supportsTabManagement(sess({ backend_type: "local" })), true, "a local session manages tabs");
  // backend_type is omitempty, so a pre-#1592 record carries none. It is a local
  // session; defaulting it to off-box would strip the + from every legacy row.
  assert.equal(supportsTabManagement(sess({})), true, "a record with no backend_type is local");
});

test("tab creation always explains archived, off-box, and full states (#2077)", () => {
  assert.equal(tabCreationUnavailableReason(sess({ backend_type: "local" })), null);
  assert.equal(
    tabCreationUnavailableReason(sess({ backend_type: "local", liveness: Liveness.Archived })),
    "Restore this session to create tabs",
  );
  assert.equal(tabCreationUnavailableReason(sess({ backend_type: "docker" })), "Docker sessions have a fixed tab list");
  assert.equal(tabCreationUnavailableReason(sess({ backend_type: "ssh" })), "SSH sessions have a fixed tab list");
  assert.equal(tabCreationUnavailableReason(sess({ backend_type: "remote" })), "Remote sessions have a fixed tab list");
  assert.equal(
    tabCreationUnavailableReason(sess({ backend_type: "remote", liveness: Liveness.Archived })),
    "Archived · Remote sessions have a fixed tab list",
    "restoring an off-box session must not falsely promise that tab creation will become available",
  );
  assert.equal(
    tabCreationUnavailableReason(sess({ backend_type: "local" })),
    null,
    "a local session offers tab creation at any count — the nine-tab cap is gone (#3023)",
  );
});

test("archiving the selected session changes the sig — the bar must rebuild to drop the × (#1809)", () => {
  // The sig gates the rebuild, so if archiving didn't change it the bar would keep
  // rendering a live × over an archived session's preserved web tab.
  const tabs = {
    tabs: [
      { name: "agent", kind: 0 },
      { name: "webpreview", kind: 3, url: "http://localhost:3000" },
    ],
  };
  assert.notEqual(
    tabBarSig(state({ sessions: [sess({ ...tabs, backend_type: "local" })] })),
    tabBarSig(state({ sessions: [sess({ ...tabs, backend_type: "local", liveness: Liveness.Archived })] })),
  );
});

test("no selection collapses to the empty sig", () => {
  assert.equal(tabBarSig(state({ selectedId: null })), "");
});

test("the signature is delimiter-safe: a tab name containing separators can't hide a change", () => {
  // A naive `${kind}:${name}` joined by "|" would collide these two DIFFERENT tab sets
  // into the same string ("1:a|1:b") — suppressing a required rebuild and leaving a
  // stale tab bar. A structured signature must tell them apart.
  const oneTab = state({ sessions: [sess({ tabs: [{ name: "a|1:b", kind: 1 }] })] });
  const twoTabs = state({ sessions: [sess({ tabs: [{ name: "a", kind: 1 }, { name: "b", kind: 1 }] })] });
  assert.notEqual(tabBarSig(oneTab), tabBarSig(twoTabs));
});

test("the signature is delimiter-safe: a name mimicking the field separators still changes the sig", () => {
  const plain = state({ sessions: [sess({ tabs: [{ name: "t", kind: 1 }] })] });
  // A name crafted to look like the trailing sig fields must not collide with any real
  // active/shown/manageability combination.
  const tricky = state({ sessions: [sess({ tabs: [{ name: 't"::0::[0]::true', kind: 1 }] })] });
  assert.notEqual(tabBarSig(plain), tabBarSig(tricky));
});

// Unit coverage for documentTitle (#1826 item 2). The browser tab was a static
// "Agent Factory" on every screen, so a pinned or backgrounded tab said nothing about
// what it held. The title names the selected session and its project, and degrades
// cleanly when there is no selection.

/** A session rooted in a repo, the shape documentTitle reads. */
function inRepo(title: string, root: string): SessionData {
  return { id: title, title, branch: "b", worktree: { repo_path: root } };
}

test("documentTitle: a selected session names itself and its project", () => {
  const s = state({
    selectedId: "api",
    sessions: [inRepo("api", "/home/u/code/agent-factory")],
    selectedProject: "/home/u/code/agent-factory",
  });
  assert.equal(documentTitle(s), "api — agent-factory · Agent Factory");
});

test("documentTitle: with no selection the scoped project still qualifies the tab", () => {
  const s = state({
    selectedId: null,
    sessions: [inRepo("api", "/home/u/code/agent-factory")],
    selectedProject: "/home/u/code/agent-factory",
  });
  assert.equal(documentTitle(s), "agent-factory · Agent Factory");
});

test("documentTitle: with neither a selection nor a project it is the bare app name", () => {
  const s = state({ selectedId: null, sessions: [], selectedProject: null });
  assert.equal(documentTitle(s), "Agent Factory");
});

// The title must name the project the session actually LIVES in. The two only differ
// transiently (a selection surviving a project switch), but naming the scope there
// would caption the session with a repo it isn't in.
test("documentTitle: the session's own repo wins over the scoped project", () => {
  const s = state({
    selectedId: "api",
    sessions: [inRepo("api", "/home/u/code/agent-factory")],
    selectedProject: "/home/u/code/other-repo",
  });
  assert.equal(documentTitle(s), "api — agent-factory · Agent Factory");
});

test("tab kinds come from the daemon's projection, not from backend_type (#3060)", () => {
  // The whole point: the client reads the daemon's per-kind verdict. An off-box
  // session whose daemon ALLOWS a web tab must be offered one, even though the old
  // backend_type rule would have refused every kind.
  const offBoxButWebAllowed = sess({
    backend_type: "ssh",
    tab_kinds: [
      { kind: "shell", allowed: false, reason: "needs a local worktree" },
      { kind: "web", allowed: true },
    ],
  });
  assert.equal(canCreateTabKind(offBoxButWebAllowed, "web"), true, "the daemon said yes; the UI must offer it");
  assert.equal(canCreateTabKind(offBoxButWebAllowed, "shell"), false);
  // supportsTabManagement is scoped to what the web can OFFER: the menu has no
  // entry for `web`, so allowing only that kind must not light up the control or
  // the `t` shortcut — both would lead to a create the per-kind check rejects.
  assert.equal(
    supportsTabManagement(offBoxButWebAllowed),
    false,
    "the daemon allows a kind this UI cannot offer, so the new-tab control stays withdrawn",
  );

  // And a LOCAL session whose daemon refuses everything is refused, which the old
  // rule could not express at all.
  const localButRefused = sess({
    backend_type: "local",
    tab_kinds: [
      { kind: "shell", allowed: false, reason: "some future reason" },
      { kind: "web", allowed: false, reason: "some future reason" },
    ],
  });
  assert.equal(supportsTabManagement(localButRefused), false, "backend_type says local; the daemon says no");
});

test("a pre-#3060 daemon falls back to the backend_type rule it actually enforces", () => {
  // No tab_kinds at all. Falling back is the SAFE direction: that daemon enforces
  // exactly the old rule, so the affordances still match its answer.
  assert.equal(supportsTabManagement(sess({ backend_type: "local" })), true);
  assert.equal(supportsTabManagement(sess({ backend_type: "ssh" })), false);
  assert.equal(canCreateTabKind(sess({ backend_type: "docker" }), "web"), false);
  // A record with no backend_type is a pre-#1592 local session.
  assert.equal(supportsTabManagement(sess({})), true, "a legacy row must not lose tab management");
});

test("closing follows the roster verdict, which is what the daemon actually enforces (#3060)", () => {
  // An off-box session that can create nothing can still close a tab it already
  // has — the daemon's CloseTab refuses only the agent tab.
  const offBox = sess({ backend_type: "ssh" });
  assert.equal(supportsTabManagement(offBox), false, "creates nothing");
  assert.equal(
    canCloseTabs(offBox),
    false,
    "and cannot close either: CloseTab opens with tabMutationTarget, which refuses TabManagement=false",
  );
  // Archived is the one case the daemon genuinely refuses.
  assert.equal(canCloseTabs(sess({ backend_type: "local", liveness: Liveness.Archived })), false);
});

test("each affordance asks its OWN daemon verdict (#3060)", () => {
  // The shared cause of the review round: one bool stood in for four different
  // daemon rules — create (per kind), close (no backend gate), and roster mutation
  // (Capabilities.TabManagement). A session can legitimately answer these
  // differently, and every combination below is one the daemon can produce.
  const createsNothingButHasTabs = sess({
    backend_type: "ssh",
    tab_kinds: [
      { kind: "shell", allowed: false, reason: "needs a local worktree" },
      { kind: "web", allowed: false, reason: "not restored on the sandbox path" },
    ],
    tab_roster_mutable: false,
  });
  assert.equal(supportsTabManagement(createsNothingButHasTabs), false);
  assert.equal(
    canCloseTabs(createsNothingButHasTabs),
    false,
    "closing is the ROSTER verdict: CloseTab delegates to tabMutationTarget, which this session fails",
  );
  assert.equal(canMutateTabRoster(createsNothingButHasTabs), false, "but its roster is fixed");

  // A metadata kind opening up must NOT drag rename/reorder open with it: those
  // still enter tabMutationTarget, which gates on TabManagement.
  const webAllowedOffBox = sess({
    backend_type: "ssh",
    tab_kinds: [
      { kind: "shell", allowed: false, reason: "needs a local worktree" },
      { kind: "web", allowed: true },
    ],
    tab_roster_mutable: false,
  });
  assert.equal(canCreateTabKind(webAllowedOffBox, "web"), true);
  assert.equal(canCreateTabKind(webAllowedOffBox, "shell"), false);
  assert.equal(
    canMutateTabRoster(webAllowedOffBox),
    false,
    "rename/reorder still hit tabMutationTarget, which the daemon refuses here",
  );
});

test("the create refusal is the daemon's own text, not a backend guess (#3060)", () => {
  const refused = sess({
    backend_type: "local",
    tab_kinds: [{ kind: "web", allowed: false, reason: "see #3062: not restored on the sandbox recovery path" }],
  });
  assert.equal(
    tabCreationUnavailableReason(refused),
    "see #3062: not restored on the sandbox recovery path",
    "the daemon names the requirement actually unmet; a client cannot know it",
  );
  // Archived still wins: the daemon refuses creation there for its own reason.
  assert.match(
    tabCreationUnavailableReason(sess({ backend_type: "local", liveness: Liveness.Archived })) ?? "",
    /Restore this session/,
  );
});

test("the tab-bar sig changes when WHICH kind is creatable changes (#3060)", () => {
  // Both snapshots allow something, so createReason is null in each and every other
  // value in the signature is equal. Only the SET differs. Without it in the sig the
  // bar does not rebuild, and the menu keeps offering the kind that just became
  // refused while omitting the one that just became available.
  const shellOnly = state({
    sessions: [
      sess({
        id: "a",
        tabs: [{ name: "agent", kind: 0 }],
        tab_kinds: [
          { kind: "shell", allowed: true },
          { kind: "vscode", allowed: false, reason: "no worktree to read" },
        ],
      }),
    ],
  });
  const vscodeOnly = state({
    sessions: [
      sess({
        id: "a",
        tabs: [{ name: "agent", kind: 0 }],
        tab_kinds: [
          { kind: "shell", allowed: false, reason: "no worktree to spawn in" },
          { kind: "vscode", allowed: true },
        ],
      }),
    ],
  });

  assert.equal(
    tabCreationUnavailableReason(vscodeOnly.sessions[0]),
    tabCreationUnavailableReason(shellOnly.sessions[0]),
    "premise: creation is available in both, so the reason cannot distinguish them",
  );
  assert.notEqual(tabBarSig(shellOnly), tabBarSig(vscodeOnly), "the bar must rebuild when the menu's kinds change");
});

test("restore skips confirmation only for known local backends (#4017)", () => {
  for (const backend_type of [undefined, "", "local"]) {
    assert.equal(restoreRequiresConfirmation(sess({ backend_type })), false);
  }
  for (const backend_type of ["docker", "ssh", "sandbox", "remote", "future-backend"]) {
    assert.equal(restoreRequiresConfirmation(sess({ backend_type })), true);
  }
});

test("an archived session offers no new-tab kinds even when its tab_kinds allow them", () => {
  const tab_kinds = [{ kind: "shell", allowed: true }, { kind: "vscode", allowed: true }];
  assert.deepEqual(offeredNewTabKinds(sess({ backend_type: "local", tab_kinds })), ["shell", "vscode"]);
  assert.deepEqual(
    offeredNewTabKinds(sess({ backend_type: "local", liveness: Liveness.Archived, tab_kinds })),
    [],
    "the daemon refuses CreateTab on an archived session, so t/T must stay inert",
  );
});

// The skipped-repo reason/repair-hint helpers (#4742). The daemon stamps stable
// reason codes (daemon/snapshot.go); the web must NOT reclassify them. The repair
// hints mirror api/skipped_repos.go verbatim so the web sends the operator to the
// SAME remedy the CLI does — a different hint here would drift the moment the CLI's
// is refined. An unknown/empty reason is treated as corrupted, which is all an
// older daemon ever sent.

test("skippedRepoReasonLabel names each daemon reason and falls back to corrupted for unknown/empty (#4742)", () => {
  assert.match(skippedRepoReasonLabel(SKIPPED_REPO_REASON.corrupted), /corrupted/i);
  assert.match(skippedRepoReasonLabel(SKIPPED_REPO_REASON.unreadable), /could not be read/);
  assert.match(skippedRepoReasonLabel(SKIPPED_REPO_REASON.newerSchema), /newer af/);
  assert.match(skippedRepoReasonLabel(SKIPPED_REPO_REASON.rowsFailed), /could not be loaded/);
  // An older daemon sent an empty reason; an unknown value is a future daemon's.
  // Both must render as corrupted rather than as a missing/blank notice.
  assert.match(skippedRepoReasonLabel(undefined), /corrupted/);
  assert.match(skippedRepoReasonLabel(""), /corrupted/);
  assert.match(skippedRepoReasonLabel("future-reason"), /corrupted/);
});

test("skippedRepoRepairHint sends the operator to the same remedy as the CLI for each reason (#4742)", () => {
  // Verbatim mirror of api/skipped_repos.go's four hints — drift is the bug.
  assert.equal(skippedRepoRepairHint(SKIPPED_REPO_REASON.unreadable),
    "Make the file(s) readable by the user the af daemon runs as (check ownership, permissions and the disk), then restart the daemon so it re-reads them; do not delete them, they hold the hidden sessions.");
  assert.match(skippedRepoRepairHint(SKIPPED_REPO_REASON.newerSchema), /Upgrade af to a version that understands the newer state file/);
  assert.match(skippedRepoRepairHint(SKIPPED_REPO_REASON.rowsFailed), /Restore or delete the sessions the daemon could not load/);
  assert.match(skippedRepoRepairHint(SKIPPED_REPO_REASON.rowsFailed), /af sessions kill/,
    "the remedy must name the verb that exists; `af sessions delete` is not a command (#6791)");
  assert.match(skippedRepoRepairHint(SKIPPED_REPO_REASON.corrupted), /Stop the af daemon, copy the corrupt file/);
  // Unknown/empty → the corrupted remedy (the older-daemon default), never blank.
  assert.equal(skippedRepoRepairHint(undefined), skippedRepoRepairHint(SKIPPED_REPO_REASON.corrupted));
  assert.equal(skippedRepoRepairHint(""), skippedRepoRepairHint(SKIPPED_REPO_REASON.corrupted));
  assert.equal(skippedRepoRepairHint("future-reason"), skippedRepoRepairHint(SKIPPED_REPO_REASON.corrupted));
});

test("each known reason gets a distinct label and hint, so the notice can tell failures apart", () => {
  const reasons = Object.values(SKIPPED_REPO_REASON);
  const labels = new Set(reasons.map(skippedRepoReasonLabel));
  const hints = new Set(reasons.map(skippedRepoRepairHint));
  // Four distinct codes → four distinct labels and four distinct hints. A collapsed
  // notice would send every failure to the same remedy, which is the class of bug
  // the per-reason split exists to prevent (#4783, #4876).
  assert.equal(labels.size, reasons.length, "each reason has a unique label");
  assert.equal(hints.size, reasons.length, "each reason has a unique repair hint");
});


