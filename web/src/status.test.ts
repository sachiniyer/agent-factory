// Tests for the status-dot + title mapping (#1592 Phase 5 PR3). Every Liveness value
// and every in-flight op maps to the same state bucket and the same [lost]/
// [deleting]/[limit]/[remote] title prefix as ui/tree/render.go; only the glyphs
// differ (see status.ts).

import { test } from "node:test";
import { readFileSync } from "node:fs";
import assert from "node:assert/strict";

import type { IconName } from "./icon.js";
import {
  AGENT_CONFIG_SKIPPED_PREFIX,
  agentConfigSkippedText,
  archiveWarningText,
  attentionReason,
  attentionWords,
  otherAttentionCount,
  callbackUnavailableText,
  canHandoff,
  canProposal,
  type DotKind,
  idleReasonDetail,
  isArchived,
  isCreating,
  isLimitReached,
  isPendingAgentHandoffDeliveryUnconfirmed,
  isPendingAgentHandoffDeliveryConfirmable,
  isPendingManualHandoffDeliveryUnconfirmed,
  isPendingSwapDeliveryConfirmable,
  isWorking,
  type OperatorKind,
  operatorKind,
  rowDot,
  rowStatus,
  rowTitleParts,
  pausedDetail,
  setupRunningDetail,
  killPendingDetail,
  unreachableDetail,
  sessionWarningText,
  SETUP_HOOK_FAILED_PREFIX,
  setupHookFailedText,
  ACCOUNT_REFRESH_PREFIX,
  accountRefreshText,
} from "./status.js";
import { InFlightOp, Liveness, Status, type SessionData } from "./types.js";

/** The row's whole text: its prefixes, then the name, as the rail renders them. */
function rowTitle(s: SessionData): string {
  const { prefixes, name } = rowTitleParts(s);
  return prefixes.map((p) => p.text).join("") + name;
}

function sess(over: Partial<SessionData> = {}): SessionData {
  return { title: "s", branch: "b", ...over };
}

test("idle detail renders only mechanical reason values and observed churn age", () => {
  const now = new Date("2026-08-10T15:00:00Z");
  assert.equal(
    idleReasonDetail(
      sess({
        idle_reason: "settled-after-pane-change",
        last_pane_churn_at: "2026-08-10T12:50:00Z",
      }),
      now,
    ),
    "pane changed · 2h ago",
  );
  assert.equal(
    idleReasonDetail(sess({ idle_reason: "something-later" as never, last_pane_churn_at: "bad" }), now),
    "",
  );
  assert.equal(
    idleReasonDetail(
      sess({
        liveness: Liveness.Lost,
        idle_reason: "restore-gave-up",
        lost_restore_failure: { attempts: 6, error: "agent exited at startup" },
      }),
      now,
    ),
    "restore gave up after 6 attempts: agent exited at startup",
  );
  // A did-not-finish archive fence shows the durable sentence itself — "archive
  // did not finish", not a restore give-up that never ran — the same projection
  // session.LostRestoreFailure.Detail uses (#7755 R5).
  assert.equal(
    idleReasonDetail(
      sess({
        liveness: Liveness.Lost,
        idle_reason: "restore-gave-up",
        lost_restore_failure: {
          attempts: 1,
          error: "archive did not finish — retry the archive, or restore the session to resume it: pane processes 1234 are still alive after bounded teardown",
          kind: "archive-did-not-finish",
        },
      }),
      now,
    ),
    "archive did not finish — retry the archive, or restore the session to resume it: pane processes 1234 are still alive after bounded teardown",
  );
  // A committed account swap retired after its replacement kept dying shows
  // its own sentence too, never "restore gave up after 3 attempts" (#8498).
  const swapFailed =
    'account swap from claude account "a" to claude account "b" did not finish — its replacement failed 3 times after the runtime was lost';
  assert.equal(
    idleReasonDetail(
      sess({
        liveness: Liveness.Lost,
        idle_reason: "restore-gave-up",
        lost_restore_failure: { attempts: 3, error: swapFailed, kind: "account-swap-did-not-finish" },
      }),
      now,
    ),
    swapFailed,
  );
  assert.equal(
    idleReasonDetail(
      sess({
        liveness: Liveness.Lost,
        idle_reason: "restore-waiting-on-environment",
        lost_restore_wait: { attempts: 3, error: "no space left on device" },
      }),
      now,
    ),
    "restore is waiting on the environment (3 environmental failures): no space left on device",
  );
});

test("operator status groups every mechanical idle reason by the action it needs", () => {
  const cases: Array<[string, Partial<SessionData>, OperatorKind]> = [
    ["running", { liveness: Liveness.Running }, "working"],
    ["in-flight", { liveness: Liveness.Ready, in_flight_op: InFlightOp.Restoring }, "working"],
    ["usage limit", { liveness: Liveness.LimitReached, idle_reason: "usage-limit" }, "waiting-limit"],
    ["process exited", { liveness: Liveness.Lost, idle_reason: "process-exited" }, "broken"],
    ["restore gave up", { liveness: Liveness.Lost, idle_reason: "restore-gave-up" }, "broken"],
    ["prompt absent", { liveness: Liveness.Ready, idle_reason: "prompt-not-delivered" }, "broken"],
    ["recreate notice", { liveness: Liveness.Ready, idle_reason: "recreate-pending" }, "needs-you"],
    ["delivery unknown", { liveness: Liveness.Ready, idle_reason: "delivery-unconfirmed" }, "needs-you"],
    ["no pane change", { liveness: Liveness.Ready, idle_reason: "no-pane-change-since-delivery" }, "needs-you"],
    ["settled after churn", { liveness: Liveness.Ready, idle_reason: "settled-after-pane-change" }, "needs-you"],
    ["ready without evidence", { liveness: Liveness.Ready }, "needs-you"],
    ["archived history", { liveness: Liveness.Archived }, "archived"],
  ];
  for (const [name, data, want] of cases) {
    assert.equal(operatorKind(sess(data)), want, name);
  }
});

test("an in-flight operation wins over stale idle evidence", () => {
  assert.equal(
    operatorKind(
      sess({
        liveness: Liveness.Ready,
        in_flight_op: InFlightOp.Restoring,
        idle_reason: "prompt-not-delivered",
      }),
    ),
    "working",
  );
});

test("liveness → dot kind follows render.go's TOTAL switch", () => {
  const cases: Array<[number, DotKind, IconName | null]> = [
    [Liveness.Ready, "ready", null],
    [Liveness.Lost, "lost", "circle-dashed"],
    [Liveness.Dead, "dead", "circle"],
    [Liveness.Archived, "archived", "archive"],
    [Liveness.LimitReached, "limit", "diamond"],
    [Liveness.Running, "working", "loader-circle"],
    [Liveness.Unset, "working", "loader-circle"], // stray zero renders like Running (render.go:297)
  ];
  for (const [lv, kind, icon] of cases) {
    const st = rowStatus(sess({ liveness: lv }));
    assert.equal(st.kind, kind, `liveness ${lv} → ${kind}`);
    assert.equal(st.icon, icon, `liveness ${lv} icon`);
  }
});

test("an idle Ready row is blank; a working row draws a circle", () => {
  assert.equal(isWorking(sess({ liveness: Liveness.Running })), true);
  assert.equal(isWorking(sess({ liveness: Liveness.Unset })), true);
  assert.equal(isWorking(sess({ liveness: Liveness.Ready })), false);
  assert.equal(isWorking(sess({ liveness: Liveness.Lost })), false);
  assert.equal(rowDot(sess({ liveness: Liveness.Ready })), null);
  assert.deepEqual(rowDot(sess({ liveness: Liveness.Running })), { icon: "loader-circle", kind: "working" });
});

test("a Ready row whose idle reason is Broken or a limit keeps a glyph", () => {
  assert.deepEqual(rowDot(sess({ liveness: Liveness.Ready, idle_reason: "prompt-not-delivered" })), {
    icon: "circle",
    kind: "dead",
  });
  assert.deepEqual(rowDot(sess({ liveness: Liveness.Ready, idle_reason: "usage-limit" })), {
    icon: "diamond",
    kind: "limit",
  });
  assert.equal(rowDot(sess({ liveness: Liveness.Ready, idle_reason: "settled-after-pane-change" })), null);
});

test("an attention request draws the attention dot over working and idle rows only", () => {
  const attention = { reason: " pick A or B ", set_at: "2026-10-20T12:00:00Z" };
  for (const liveness of [Liveness.Running, Liveness.Ready]) {
    const s = sess({ liveness, attention });
    assert.deepEqual(rowDot(s), { icon: "circle", kind: "attention" });
    assert.equal(operatorKind(s), "attention");
    assert.equal(attentionReason(s), "pick A or B");
  }
  const lost = sess({ liveness: Liveness.Lost, attention });
  assert.equal(rowDot(lost)?.kind, "lost", "a stale request never hides a broken row");
  assert.equal(operatorKind(lost), "broken");
  assert.equal(attentionReason(lost), "");
});

test("any in-flight op overlays the liveness and reads as working", () => {
  for (const op of [InFlightOp.Creating, InFlightOp.Killing, InFlightOp.Archiving, InFlightOp.Restoring]) {
    // Even a Ready liveness reads as working while an op is in flight (render.go:280).
    const st = rowStatus(sess({ liveness: Liveness.Ready, in_flight_op: op }));
    assert.equal(st.kind, "working", `op ${op} → working`);
    assert.equal(isWorking(sess({ liveness: Liveness.Ready, in_flight_op: op })), true);
  }
});

test("isCreating distinguishes the daemon create operation from other working states", () => {
  assert.equal(isCreating(sess({ in_flight_op: InFlightOp.Creating })), true);
  assert.equal(isCreating(sess({ liveness: Liveness.Running })), false, "a running agent is working, not creating");
  assert.equal(isCreating(sess({ in_flight_op: InFlightOp.Killing })), false);
  assert.equal(isCreating(sess({ in_flight_op: InFlightOp.Archiving })), false);
  assert.equal(isCreating(sess({ in_flight_op: InFlightOp.Restoring })), false);
});

test("liveness absent falls back to the legacy status int", () => {
  assert.equal(rowStatus(sess({ status: Status.Ready })).kind, "ready");
  assert.equal(rowStatus(sess({ status: Status.Lost })).kind, "lost");
  assert.equal(rowStatus(sess({ status: Status.Dead })).kind, "dead");
  assert.equal(rowStatus(sess({ status: Status.Archived })).kind, "archived");
  assert.equal(rowStatus(sess({ status: Status.Running })).kind, "working");
});

test("title prefixes match render.go precedence", () => {
  // [lost] on a Lost row (render.go:315).
  assert.equal(rowTitle(sess({ title: "w", liveness: Liveness.Lost })), "[lost] w");
  // [deleting] while killing/archiving preserves the independent [lost] marker.
  assert.equal(
    rowTitle(sess({ title: "w", liveness: Liveness.Lost, in_flight_op: InFlightOp.Killing })),
    "[deleting] [lost] w",
  );
  assert.equal(rowTitle(sess({ title: "w", in_flight_op: InFlightOp.Archiving })), "[deleting] w");
  // Archived carries NO word prefix (render.go:326-338) — the icon + dimming say it.
  assert.equal(rowTitle(sess({ title: "w", liveness: Liveness.Archived })), "w");
  assert.equal(
    rowTitle(sess({ title: "w", archive_warning: "complete original tree retained at /retained/source" })),
    "[archive incomplete] w",
    "a recovered incomplete session must remain visibly exceptional in the web rail",
  );
  // [remote] is applied first, inside lifecycle prefixes.
  assert.equal(
    rowTitle(sess({ title: "w", liveness: Liveness.Lost, backend_type: "remote" })),
    "[lost] [remote] w",
  );
  assert.equal(
    rowTitle(
      sess({
        title: "w",
        model_change: { before: "gpt-5.6-sol max", after: "gpt-5.6-luna low" },
      }),
    ),
    "[model changed] w",
    "a model change is visible even when the liveness remains healthy",
  );
  assert.equal(
    rowTitle(
      sess({
        title: "w",
        liveness: Liveness.Lost,
        backend_type: "remote",
        model_change: { before: "gpt-5.6-sol max", after: "gpt-5.6-luna low" },
      }),
    ),
    "[model changed] [lost] [remote] w",
    "the diagnostic remains outermost when state and backend prefixes coexist",
  );
  // [unreachable] is a complete-pair-only, static marker — it sits just inside
  // [model changed], mirroring render.go (#5571 W1.3).
  assert.equal(
    rowTitle(sess({
      title: "w", liveness: Liveness.Lost, backend_type: "remote",
      unreachable: { since: "2026-08-10T12:00:00Z", error: "dial tcp: i/o timeout" },
    })),
    "[unreachable] [lost] [remote] w",
  );
  assert.equal(
    rowTitle(sess({ title: "w", unreachable: { error: "no since" } })),
    "w",
    "a half-formed projection earns no marker",
  );
});

test("unreachable detail mirrors the TUI outage line", () => {
  const now = new Date("2026-08-10T15:00:00Z");
  assert.equal(
    unreachableDetail(
      sess({ unreachable: { since: "2026-08-10T14:57:00Z", error: "ssh: connection reset" } }),
      now,
    ),
    "unreachable 3m ago · ssh: connection reset",
  );
  assert.equal(unreachableDetail(sess({}), now), "");
  assert.equal(
    unreachableDetail(sess({ unreachable: { since: "bad", error: "down" } }), now),
    "",
    "an unparseable since renders nothing rather than half a claim",
  );
});

test("paused/resuming markers and detail mirror the TUI pause line", () => {
  const now = new Date("2026-12-10T15:00:00Z");
  // The markers are static text in the same slot as [unreachable]; resuming
  // wins while the wake is in flight (render.go, #5571 W11).
  assert.equal(
    rowTitle(sess({
      title: "w", backend_type: "remote",
      paused: { since: "2026-12-10T14:40:00Z", reason: "idle for 15m" },
    })),
    "[paused] [remote] w",
  );
  assert.equal(
    rowTitle(sess({
      title: "w", backend_type: "remote",
      paused: { since: "2026-12-10T14:40:00Z", reason: "idle for 15m" },
      resuming: true,
    })),
    "[resuming] [remote] w",
    "the in-flight wake names which way the state is moving",
  );
  assert.equal(
    pausedDetail(
      sess({ paused: { since: "2026-12-10T14:40:00Z", reason: "idle for 15m" } }),
      now,
    ),
    "paused 20m ago · idle for 15m",
  );
  assert.equal(
    pausedDetail(
      sess({ paused: { since: "2026-12-10T14:40:00Z" }, resuming: true }),
      now,
    ),
    "resuming paused sandbox",
    "the transition detail never shows the stale reason",
  );
  assert.equal(pausedDetail(sess({}), now), "");
  assert.equal(
    setupRunningDetail(sess({ setup_running: { since: "2026-12-10T14:53:00Z", output: ["npm ci", "added 812 packages"] } }), now),
    "setup running 7m · added 812 packages",
    "an off-box setup still running names its age and last output line (#5571 W2.6)",
  );
  assert.equal(setupRunningDetail(sess({ setup_running: { since: "2026-12-10T14:53:00Z" } }), now), "setup running 7m");
  assert.equal(setupRunningDetail(sess({}), now), "");
  assert.equal(
    pausedDetail(sess({ paused: { since: "bad" } }), now),
    "",
    "an unparseable since renders nothing rather than half a claim",
  );
});

// The Go renderer reads the same issue fixtures: changing either surface's
// prefix semantics alone fails its tests.
const titleFixtures: (Partial<SessionData> & { name: string; expected: string })[] = JSON.parse(
  readFileSync(new URL("../../ui/tree/testdata/title_prefixes.json", import.meta.url), "utf8"),
);
for (const { name, expected, ...state } of titleFixtures) {
  test(`shared TUI title fixture: ${name}`, () => {
    assert.equal(rowTitle(sess({ title: "alpha", ...state })), expected);
  });
}

// Cross both axes and backend kind: single-axis checks missed #4038.
// Expected prefix pairs follow ui/tree/render.go's independent prepend order.
for (const [liveness, titles] of [
  [Liveness.Ready, ["alpha", "[deleting] alpha", "[deleting] alpha"]],
  [Liveness.Lost, ["[lost] alpha", "[deleting] [lost] alpha", "[deleting] [lost] alpha"]],
  [Liveness.LimitReached, ["[limit] alpha", "[limit] [deleting] alpha", "[limit] [deleting] alpha"]],
] as const) {
  for (const [index, in_flight_op] of [InFlightOp.None, InFlightOp.Killing, InFlightOp.Archiving].entries()) {
    for (const backend_type of ["local", "remote"] as const) {
      test(`render.go title parity: liveness=${liveness}, op=${in_flight_op}, backend=${backend_type}`, () => {
        const expected = titles[index].replace("alpha", backend_type === "remote" ? "[remote] alpha" : "alpha");
        assert.equal(rowTitle(sess({ title: "alpha", liveness, in_flight_op, backend_type })), expected);
        assert.equal(
          rowTitle(sess({
            title: "alpha", liveness, in_flight_op, backend_type,
            archive_warning: "retained source",
            model_change: { before: "old", after: "new" },
          })),
          `[model changed] [archive incomplete] ${expected}`,
        );
      });
    }
  }
}

test("archive warning retains the daemon's source location for the persistent banner", () => {
  const warning = "restore completed with an incomplete archive: complete original tree retained at /retained/source";
  assert.equal(archiveWarningText(sess({ archive_warning: warning })), warning);
  assert.equal(archiveWarningText(sess({ archive_warning: "   " })), "");
});

test("callback warning renders under the shared prefix (#5571 W3.1)", () => {
  const reason = "the listener moved while the sandbox was being provisioned";
  assert.equal(
    callbackUnavailableText(sess({ callback_unavailable: reason })),
    `af callback unavailable: ${reason}`,
  );
  assert.equal(callbackUnavailableText(sess({ callback_unavailable: "   " })), "");
  assert.equal(callbackUnavailableText(sess({})), "");
});

test("agent-config skip list renders under the shared prefix (#6337)", () => {
  const entries = [
    "claude:CLAUDE.md: stat /home/op/.claude/CLAUDE.md: no such file or directory",
    "claude:.claude.json: /home/op/.claude.json is 99999999 bytes, over the 67108864-byte bound",
  ];
  assert.equal(
    agentConfigSkippedText(sess({ agent_config_skipped: entries })),
    `${AGENT_CONFIG_SKIPPED_PREFIX}${entries.join("; ")}`,
  );
  // Blank entries and surrounding whitespace never reach the banner.
  assert.equal(
    agentConfigSkippedText(sess({ agent_config_skipped: ["  claude:CLAUDE.md: missing  ", "   "] })),
    `${AGENT_CONFIG_SKIPPED_PREFIX}claude:CLAUDE.md: missing`,
  );
  assert.equal(agentConfigSkippedText(sess({ agent_config_skipped: [] })), "");
  assert.equal(agentConfigSkippedText(sess({})), "");
});

test("the persistent banner joins archive and callback warnings without dropping either", () => {
  const session = sess({
    archive_warning: "restore completed with an incomplete archive",
    callback_unavailable: "require_token is false",
  });
  assert.equal(
    sessionWarningText(session),
    "restore completed with an incomplete archive · af callback unavailable: require_token is false",
  );
  // One notice alone renders bare — no dangling separator.
  assert.equal(sessionWarningText(sess({ callback_unavailable: "x" })), "af callback unavailable: x");
  assert.equal(sessionWarningText(sess({ archive_warning: "y" })), "y");
  assert.equal(sessionWarningText(sess({})), "");
});

test("the persistent banner joins every session warning kind (#6337)", () => {
  const session = sess({
    archive_warning: "restore completed with an incomplete archive",
    callback_unavailable: "require_token is false",
    agent_config_skipped: ["claude:CLAUDE.md: missing"],
  });
  assert.equal(
    sessionWarningText(session),
    "restore completed with an incomplete archive · af callback unavailable: require_token is false · af agent config skipped: claude:CLAUDE.md: missing",
  );
  // The skip notice alone renders bare too.
  assert.equal(
    sessionWarningText(sess({ agent_config_skipped: ["claude:CLAUDE.md: missing"] })),
    "af agent config skipped: claude:CLAUDE.md: missing",
  );
});

test("setup-hook failure renders under the shared prefix (#6667)", () => {
  assert.equal(
    setupHookFailedText(sess({ setup_hook_failed: "entry 1 failed: exit status 3" })),
    `${SETUP_HOOK_FAILED_PREFIX}entry 1 failed: exit status 3`,
  );
  assert.equal(setupHookFailedText(sess({ setup_hook_failed: "   " })), "");
  assert.equal(setupHookFailedText(sess({})), "");
});

test("the persistent banner includes a setup-hook failure with the other notices", () => {
  assert.equal(
    sessionWarningText(
      sess({
        callback_unavailable: "require_token is false",
        setup_hook_failed: "entry 1 failed: exit status 3",
      }),
    ),
    "af callback unavailable: require_token is false · af setup hook failed: entry 1 failed: exit status 3",
  );
});

test("the broker's account-refresh verdict renders under the shared prefix (#8340)", () => {
  assert.equal(ACCOUNT_REFRESH_PREFIX, "af account ");
  assert.equal(
    accountRefreshText(sess({ account_refresh: "login required: log in again with af accounts login claude work" })),
    "af account login required: log in again with af accounts login claude work",
  );
  assert.equal(accountRefreshText(sess({ account_refresh: "  " })), "");
  assert.equal(accountRefreshText(sess({})), "");
  assert.equal(
    sessionWarningText(
      sess({
        setup_hook_failed: "entry 1 failed: exit status 3",
        account_refresh: "refresh failed: the token endpoint did not answer",
      }),
    ),
    "af setup hook failed: entry 1 failed: exit status 3 · af account refresh failed: the token endpoint did not answer",
  );
});


test("[limit] badge shows the reset time like render.go's limitBadgePrefix", () => {
  const noReset = rowTitle(sess({ title: "w", liveness: Liveness.LimitReached }));
  assert.equal(noReset, "[limit] w");
  const withReset = rowTitle(
    sess({ title: "w", liveness: Liveness.LimitReached, limit_reset_at: isoTodayAt(15, 0) }),
  );
  assert.match(withReset, /^\[limit\] resets 3pm w$/);
  const withMinutes = rowTitle(
    sess({ title: "w", liveness: Liveness.LimitReached, limit_reset_at: isoTodayAt(15, 4) }),
  );
  assert.match(withMinutes, /^\[limit\] resets 3:04pm w$/);
});

test("rowTitleParts keeps the name apart from the badges so the rail can shrink them first (#8712)", () => {
  const limited = sess({
    title: "fix-auth-bug",
    liveness: Liveness.LimitReached,
    limit_reset_at: isoTodayAt(15, 0),
    paused: { since: "2026-01-01T00:00:00Z" },
    backend_type: "remote",
  });
  assert.deepEqual(rowTitleParts(limited), {
    prefixes: [{ text: "[paused] " }, { text: "[limit] " }, { text: "resets 3pm ", reset: true }, { text: "[remote] " }],
    name: "fix-auth-bug",
  });
  assert.deepEqual(rowTitleParts(sess({ title: "w", liveness: Liveness.LimitReached })), {
    prefixes: [{ text: "[limit] " }],
    name: "w",
  });
  assert.deepEqual(rowTitleParts(sess({ title: "w" })), { prefixes: [], name: "w" });
});

test("isArchived reads the liveness (and the legacy fallback)", () => {
  assert.equal(isArchived(sess({ liveness: Liveness.Archived })), true);
  assert.equal(isArchived(sess({ liveness: Liveness.Ready })), false);
  assert.equal(isArchived(sess({ status: Status.Archived })), true);
});

// isLimitReached gates the web's Retry action (#1934). It is the predicate that
// decides whether a stuck session offers a way out at all, so its edges matter more
// than a boolean helper's usually would.
test("isLimitReached reads the liveness, so Retry appears exactly when the session is parked", () => {
  assert.equal(isLimitReached(sess({ liveness: Liveness.LimitReached })), true);
  assert.equal(isLimitReached(sess({ liveness: Liveness.Ready })), false);
  assert.equal(isLimitReached(sess({ liveness: Liveness.Running })), false);
  assert.equal(isLimitReached(sess({ liveness: Liveness.Archived })), false);
  assert.equal(isLimitReached(sess({ liveness: Liveness.Lost })), false);
  assert.equal(isLimitReached(sess()), false, "a projection with no liveness is not limit-blocked");
});

// The reset timestamp is NOT the signal, and conflating them breaks both ways.
// A session can be limit-blocked before its reset time has been parsed (the banner
// matched, the time did not), and a RESUMED session keeps its stale limit_reset_at
// in the projection — so keying the button off the timestamp would hide Retry on a
// genuinely parked session and show it on a running one.
test("isLimitReached ignores limit_reset_at, which outlives the state it described", () => {
  assert.equal(
    isLimitReached(sess({ liveness: Liveness.LimitReached })),
    true,
    "parked with no parsed reset time still offers Retry",
  );
  assert.equal(
    isLimitReached(sess({ liveness: Liveness.Ready, limit_reset_at: "2026-07-18T15:04:00Z" })),
    false,
    "a resumed session carrying a stale reset time must not offer Retry",
  );
});

test("pending manual handoff retry reads mission-scoped delivery evidence", () => {
  const pending = {
    manual: true,
    replacement_panes_started: true,
    mission_delivery_status: "could-not-confirm" as const,
  };
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Running,
      pending_account_swap: pending,
      last_prompt_delivery_status: "not-delivered",
    })),
    true,
    "an unrelated prompt verdict must not withdraw the handoff retry",
  );
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Ready,
      pending_account_swap: { ...pending, mission_delivery_status: "not-delivered" },
    })),
    false,
  );
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Ready,
      pending_account_swap: { manual: true, replacement_panes_started: true },
    })),
    false,
    "an unattempted mission stays on the automatic recovery path",
  );
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Ready,
      startup_state_unknown: true,
      pending_account_swap: pending,
    })),
    true,
    "the committed-swap bypass resends past the startup gate — the explicit retry is the inspection the marker waits for",
  );
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.LimitReached,
      pending_account_swap: pending,
    })),
    true,
    "a manual swap parked at the wall is an honest resend — the resume re-pastes the mission",
  );
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Dead,
      startup_state_unknown: true,
      pending_account_swap: pending,
    })),
    false,
    "startup-unknown must not lift the dead-row guard — the daemon will not act on a dead row",
  );
  assert.equal(
    isPendingManualHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Running,
      user_killed: true,
      pending_account_swap: pending,
    })),
    false,
    "a retained kill tombstone must hide the manual handoff Retry action",
  );
});

test("pending agent handoff retry is hidden by a retained kill tombstone", () => {
  assert.equal(
    isPendingAgentHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Ready,
      user_killed: true,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "could-not-confirm",
    })),
    false,
  );
});

// #4429: a startup-unknown row is the wedge this issue reported — previously
// inert, now the explicit retry's own readiness wait re-proves the binding.
// Dead liveness still refuses: restore owns a runtime that no longer exists.
test("pending agent handoff retry admits startup-unknown rows but not dead ones", () => {
  assert.equal(
    isPendingAgentHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Running,
      in_flight_op: InFlightOp.Replacing,
      startup_state_unknown: true,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "sent-unverified",
    })),
    true,
    "the wedge's own shape must offer its exit",
  );
  assert.equal(
    isPendingAgentHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Lost,
      startup_state_unknown: true,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "sent-unverified",
    })),
    false,
    "a lost runtime has no pane to resend into",
  );
  assert.equal(
    isPendingAgentHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.LimitReached,
      startup_state_unknown: true,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "sent-unverified",
    })),
    true,
    "at the wall the daemon still ADMITS the retry — its limit arm transfers the mission to scheduled retry; the resend-vs-resume split is presentation",
  );
  assert.equal(
    isPendingAgentHandoffDeliveryUnconfirmed(sess({
      liveness: Liveness.Running,
      pending_handoff_mission: "continue the inherited work",
      pending_handoff_delivery_status: "not-delivered",
    })),
    false,
    "positive non-delivery stays owned by automatic recovery",
  );
});

test("confirmable pending deliveries mirror the session predicates", () => {
  const mission = {
    pending_handoff_mission: "continue the inherited work",
  };
  // Ambiguous and delivered verdicts confirm; delivered covers the crash window
  // between a confirmed send and its clearing settle.
  for (const status of ["sent-unverified", "could-not-confirm", "delivered"] as const) {
    assert.equal(
      isPendingAgentHandoffDeliveryConfirmable(sess({
        ...mission,
        liveness: Liveness.Running,
        pending_handoff_delivery_status: status,
      })),
      true,
      `${status} is confirmable`,
    );
  }
  assert.equal(
    isPendingAgentHandoffDeliveryConfirmable(sess({
      ...mission,
      liveness: Liveness.Running,
      pending_handoff_delivery_status: "not-delivered",
    })),
    false,
    "automatic recovery owns a mission proven absent",
  );
  assert.equal(
    isPendingAgentHandoffDeliveryConfirmable(sess({
      ...mission,
      liveness: Liveness.Running,
      in_flight_op: InFlightOp.Archiving,
      pending_handoff_delivery_status: "sent-unverified",
    })),
    false,
    "an unrelated in-flight op owns the row",
  );
  // The account-swap half: an orphaned OpRespawning fence does not block it.
  assert.equal(
    isPendingSwapDeliveryConfirmable(sess({
      liveness: Liveness.Ready,
      in_flight_op: InFlightOp.Respawning,
      pending_account_swap: {
        manual: true,
        replacement_panes_started: true,
        mission_delivery_status: "sent-unverified",
      },
    })),
    true,
  );
  assert.equal(
    isPendingSwapDeliveryConfirmable(sess({
      liveness: Liveness.Ready,
      pending_account_swap: {
        manual: true,
        replacement_panes_started: true,
        mission_delivery_status: "not-delivered",
      },
    })),
    false,
    "not-delivered belongs to the resend path",
  );
  // Either swap kind is attestable (#6767): an automatic notice whose
  // re-verification window closed unanswered still owns the operator exit.
  assert.equal(
    isPendingSwapDeliveryConfirmable(sess({
      liveness: Liveness.Ready,
      pending_account_swap: {
        manual: false,
        replacement_panes_started: true,
        mission_delivery_status: "sent-unverified",
      },
    })),
    true,
    "an ambiguous automatic notice stays confirmable",
  );
});

// canHandoff gates the web's Handoff action (#2013). It reads the daemon-projected
// can_handoff decision rather than re-deriving the handoff rule from
// backend_type/liveness — a second copy of that rule in the browser is how the
// picker's "who can be replaced" would drift from the daemon's same-agent guard.
test("canHandoff reads the daemon's projected decision, so the button appears exactly when the daemon allows it", () => {
  assert.equal(canHandoff(sess({ can_handoff: true })), true);
  assert.equal(canHandoff(sess({ can_handoff: false })), false);
});

// Fails CLOSED, like can_kill: an older daemon that omits the field, or any
// projection without it, offers no Handoff — never a button that submits to a
// daemon that cannot service it.
test("canHandoff fails closed when the projection omits the field", () => {
  assert.equal(canHandoff(sess()), false, "no can_handoff field must offer nothing, not everything");
  assert.equal(
    canHandoff(sess({ liveness: Liveness.Ready })),
    false,
    "the web must not INFER handoff-capability from liveness — that is the daemon's decision to project",
  );
});

// canProposal gates the web's Proposal action (#6753). It mirrors the daemon's
// own refuseOffBox check (proposal/service.go): a session whose workspace is
// off-box — docker/ssh/sandbox, projected as backend_type — is refused because
// the agent inside it cannot open the proposal docs on the daemon host, while a
// local-worktree session keeps its proposals on this daemon. Archived sessions
// cannot resolve the session_id at all.
test("canProposal refuses only the two shapes the daemon cannot service", () => {
  assert.equal(canProposal(sess({ liveness: Liveness.Ready })), true);
  assert.equal(canProposal(sess({ placement: { kind: "remote", host: "box" }, backend_type: "local" })), true,
    "the gate reads the workspace (backend_type), not placement — refuseOffBox keys on workspace ownership");
  for (const b of ["docker", "ssh", "sandbox", "remote"]) {
    assert.equal(canProposal(sess({ backend_type: b })), false, `off-box backend ${b}`);
  }
  assert.equal(canProposal(sess({ liveness: Liveness.Archived })), false, "an archived session is not loaded");
  assert.equal(canProposal(sess({ status: Status.Archived })), false);
});

/** Builds an RFC3339 timestamp for today at the given local hour/min so the
 *  formatLimitReset "same day → bare clock" branch is exercised deterministically. */
function isoTodayAt(hour: number, min: number): string {
  const d = new Date();
  d.setHours(hour, min, 0, 0);
  return d.toISOString();
}

test("rowTitle prefixes [remote] for every off-box backend like the TUI (#4336)", () => {
  for (const b of ["docker", "ssh", "sandbox", "remote"]) {
    assert.equal(rowTitle(sess({ title: "w", backend_type: b })), "[remote] w", b);
  }
  assert.equal(rowTitle(sess({ title: "w", backend_type: "local" })), "w");
  assert.equal(rowTitle(sess({ title: "w" })), "w");
});

test("otherAttentionCount counts only other live sessions asking for the user (#6405)", () => {
  const asking = { reason: "x", set_at: "2026-10-20T12:00:00Z" };
  const sessions = [
    sess({ id: "a", liveness: Liveness.Ready, attention: asking }),
    sess({ id: "b", liveness: Liveness.Running, attention: asking }),
    sess({ id: "c", liveness: Liveness.Ready }),
  ];
  assert.equal(otherAttentionCount(sessions, "a"), 1);
  assert.equal(otherAttentionCount(sessions, null), 2);
  assert.equal(otherAttentionCount(sessions, "c"), 2);
});

test("attentionWords states the count in words (#6405)", () => {
  assert.equal(attentionWords(0), "");
  assert.equal(attentionWords(1), "1 session needs attention");
  assert.equal(attentionWords(3), "3 sessions need attention");
});

test("a pending kill shows its own state, not the liveness it outdates (#8381)", () => {
  const now = new Date("2026-12-12T12:00:00Z");
  for (const liveness of [Liveness.Ready, Liveness.Lost, Liveness.LimitReached]) {
    const s = sess({
      liveness,
      user_killed: true,
      unreachable: { since: "2026-12-12T00:00:00Z", error: "down" },
    });
    assert.equal(rowTitle(s), "[kill pending] s");
    assert.equal(rowStatus(s).kind, "dead");
    assert.equal(operatorKind(s), "broken");
    assert.notEqual(rowDot(s)?.icon, "loader-circle", "a pending kill is not progress");
  }
  // An archived row stays in its section, and an op on the row is newer news.
  assert.equal(rowStatus(sess({ liveness: Liveness.Archived, user_killed: true })).kind, "archived");
  const retrying = sess({ liveness: Liveness.Lost, user_killed: true, in_flight_op: InFlightOp.Killing });
  assert.equal(rowStatus(retrying).kind, "working");
  assert.equal(killPendingDetail(retrying, now), "");
});

test("pending-kill detail says how the retries go and names the way out (#8381)", () => {
  const now = new Date("2026-12-12T12:00:00Z");
  const since = "2026-12-12T00:00:00Z";
  const detail = (kill_pending?: SessionData["kill_pending"]): string =>
    killPendingDetail(sess({ user_killed: true, kill_pending }), now);
  assert.equal(detail({ since, state: "recorded", failures: 0 }), "kill pending for 12h");
  assert.equal(
    detail({ since, state: "retrying", failures: 1, last_cause: "timed out" }),
    "kill retrying · 1 failed attempt in 12h · timed out",
  );
  assert.equal(
    detail({ since, state: "failing", failures: 118, last_cause: "timed out", remedy: "run `af x`" }),
    "kill keeps failing · 118 failed attempts in 12h · run `af x` · timed out",
  );
  assert.equal(detail({ state: "stopped", failures: 2 }), "kill stopped · 2 failed attempts");
  // An older daemon sends only the tombstone; a newer one may add a state.
  assert.equal(detail(), "kill pending");
  assert.equal(detail({ state: "someday", failures: 2 }), "kill retrying · 2 failed attempts");
  assert.equal(killPendingDetail(sess({}), now), "");
});
