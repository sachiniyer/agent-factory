// Task rules the task list (tasks.ts) and the task form (task_form.ts, a lazy
// chunk) share. A leaf module: importing it pulls nothing else into the chunk.

/** The consequence line beside the delivery picker — the twin of
 *  task.DeliverHint. */
export function deliverHint(value: string): string {
  switch (value) {
    case "mail":
      return "Stores the prompt as af mail; the session is told to run af mail check once it is idle.";
    case "prompt":
      return "Types the prompt into the target session.";
  }
  // task.DeliverDefaultSummary, pinned by TestDeliverDefaultSummaryIsSharedByEverySurface.
  return "Mailed when the target is an existing claude session af can wake (on this machine, or in a sandbox that supports it), otherwise typed into it (a missing target is created with the prompt).";
}

/** Why a delivery choice cannot be saved, or null. Mail needs a session to
 *  wait in (task.validateDeliver). */
export function deliverRefusal(deliver: string, targetSession: string): string | null {
  return deliver === "mail" && targetSession.trim() === "" ? "Mail delivery needs a target session." : null;
}

/** Targeted tasks reuse a session, so a spawned-session policy cannot apply. */
export function onCompleteUnavailableReason(targetSession: string): string | null {
  return targetSession.trim() ? "Target session will be reused." : null;
}

/** THE one predicate for "can this task shape carry a concurrency cap" on the
 *  web (#4180) — the browser twin of task.CapUnavailableReason, pinned to it by
 *  the shared vectors in task/testdata/cap_vectors.json (the same
 *  shared-source-of-truth contract as the schedule module). The cap bounds the
 *  sessions a watch task spawns per event: cron fires already coalesce, and
 *  deliveries into a named session already serialize, so those shapes show the
 *  reason in place of the input rather than offering a value ValidateTrigger
 *  would refuse. Reason order is part of the contract: a shape failing both
 *  rules reports the trigger. The "none" arm is web-side only — the shared
 *  vectors cover the is_watch shapes the Go twin can express (#8128). */
export function capUnavailableReason(trigger: "cron" | "watch" | "none", targetSession: string): string | null {
  if (trigger === "none") {
    return "The task has no trigger.";
  }
  if (trigger !== "watch") {
    return "Cron fires already coalesce.";
  }
  if (targetSession.trim() !== "") {
    return "Deliveries into one session already serialize.";
  }
  return null;
}

/** The browser twin of task.ParseCapInput: empty means 0 (unlimited — the
 *  stored default), and anything else must be a non-negative integer within the
 *  ceiling both surfaces share (task.MaxCapValue = Number.MAX_SAFE_INTEGER —
 *  above it the two sides could not represent the same digits identically).
 *  Pinned by task/testdata/cap_vectors.json. Returns null for a refusal. */
export function parseCapInput(raw: string): number | null {
  const v = raw.trim();
  if (v === "") {
    return 0;
  }
  if (!/^[+-]?\d+$/.test(v)) {
    return null;
  }
  const n = Number(v);
  if (n < 0 || !Number.isSafeInteger(n)) {
    return null;
  }
  // Go's strconv.Atoi("-0") is +0 while Number("-0") is -0 — same digits, two
  // zeroes, and the vectors say the shared answer is the positive one.
  return n === 0 ? 0 : n;
}

/** Two digits, zero-padded: clock fields in the list and the task form. */
export function pad2(n: number): string {
  return String(n).padStart(2, "0");
}
