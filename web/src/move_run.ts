// Running a confirmed move between backends (#8656) and reporting how it
// ended, wherever the user is by then. Part of the move dialog's lazy chunk
// (move_modal.ts re-exports it): the shell hands in the functions that report,
// so a move that outlives its dialog is still reported in the notices.

import { errorText, isMutationCommittedError, isMutationOutcomeUncertain } from "./api.js";
import { MoveHeldError, type MoveResult } from "./move_api.js";

/** Where a failed move is reported (#8656 7b review). The move takes minutes,
 *  so its dialog may be gone (Esc, a backdrop tap) by the time it fails: a
 *  committed move is a confirmed outcome; a reply that never came (a dropped
 *  connection, a backgrounded phone) is an uncertain one, never a failure; a
 *  real failure goes to its dialog while it is open, else to the notices. */
export function moveFailureRoute(committed: boolean, uncertain: boolean, dialogOpen: boolean): "confirmed" | "uncertain" | "dialog" | "failed" {
  if (committed) return "confirmed";
  if (uncertain) return "uncertain";
  return dialogOpen ? "dialog" : "failed";
}

/** What running a confirmed move touches, so the path index.ts takes is the
 *  path a test drives. */
export interface MoveRun {
  move: () => Promise<MoveResult>;
  dialogOpen: () => boolean;
  closeDialog: () => void;
  setBusy: (busy: boolean) => void;
  setError: (message: string) => void;
  resync: () => void;
  outcome: (e: unknown, kind: "confirmed" | "held" | "uncertain" | "failed") => void;
  done: (res: MoveResult) => void;
}

/** Runs a confirmed move and reports how it ended, wherever the user is by then. */
export async function runMove(r: MoveRun): Promise<void> {
  r.setBusy(true);
  try {
    const res = await r.move();
    if (r.dialogOpen()) r.closeDialog();
    r.done(res);
  } catch (e) {
    if (e instanceof MoveHeldError) {
      // Committed, so the row resyncs; but nothing runs, so it is a problem
      // reported in the notices, never a completion and never the dialog's error.
      if (r.dialogOpen()) r.closeDialog();
      r.resync();
      r.outcome(e, "held");
      return;
    }
    const route = moveFailureRoute(isMutationCommittedError(e), isMutationOutcomeUncertain(e), r.dialogOpen());
    if (route === "dialog") {
      r.setBusy(false);
      r.setError(errorText(e));
      return;
    }
    if (r.dialogOpen()) r.closeDialog();
    if (route === "failed") {
      r.outcome(e, "failed");
      return;
    }
    r.resync();
    r.outcome(route === "uncertain"
      ? new Error(`The move response could not confirm the outcome; the session's row shows where it runs. ${errorText(e)}`)
      : e, route);
  }
}
