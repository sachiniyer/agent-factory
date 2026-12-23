// The daemon calls behind moving a session between backends (#8656): the
// read-only check and the move. Only the move dialog's lazy chunk imports this
// (move_modal.ts), so the shell does not carry it.

import { ApiError, af, type HandoffResult, MUTATION_COMMITTED_ERROR_CODE } from "./api.js";

/** The daemon's CheckSessionMove answer (#8656): every reason the move would be
 *  refused — text for people, not codes — and a move back's ignored files. */
export interface CheckSessionMoveResult {
  ok: boolean;
  refusals: string[];
  ignored: string[];
}

const BACKEND_MOVE_UNSUPPORTED =
  "Daemon does not serve moving a session between backends (likely an older daemon — upgrade it); nothing was changed";

/** A route an older daemon does not serve, said as such: nothing ran. */
function moveRouteMissing(e: unknown): unknown {
  return e instanceof ApiError && e.status === 404 && e.daemonRejected
    ? new ApiError(404, BACKEND_MOVE_UNSUPPORTED, e.code, true)
    : e;
}

/** Asks whether a session can move to `backend` now, moving nothing (#8656). */
export async function checkSessionMove(id: string, title: string, backend: string, token: string): Promise<CheckSessionMoveResult> {
  try {
    return await af<CheckSessionMoveResult>("CheckSessionMove", { id, title, repo_id: "", backend }, token);
  } catch (e) {
    throw moveRouteMissing(e);
  }
}

/** A backend move's reply (#8656): where the session runs now. */
export interface MoveResult extends HandoffResult {
  workspace?: string;
  conversation?: { carried?: boolean; carry_failure?: string };
}

/** The daemon's hold says what MoveHeldError says, then the cause
 *  (daemon/move.go, move.Held): only the cause is kept, so the notice reads
 *  once. A warning of another shape is kept whole. */
const HELD_PREFIX = "`af sessions kill` still works: ";

export function heldCause(warning: string): string {
  const at = warning.indexOf(HELD_PREFIX);
  const cause = at < 0 ? warning : warning.slice(at + HELD_PREFIX.length);
  return cause.charAt(0).toUpperCase() + cause.slice(1);
}

/** A move that committed but is held (#8656): the daemon answered with a
 *  warning and no workspace, as the TUI tells it apart (handleMoveDone). The
 *  session runs nowhere until its sandbox is confirmed gone; the daemon keeps
 *  retrying the teardown. Committed, so the row resyncs, but never a success. */
export class MoveHeldError extends ApiError {
  constructor(title: string, warning: string) {
    super(200, `The move of ${title} is held: no agent runs until its sandbox is confirmed gone; af keeps retrying, and kill still works. ${heldCause(warning)}`, MUTATION_COMMITTED_ERROR_CODE);
    this.name = "MoveHeldError";
  }
}

/** Moves a session to `backend` (#8656), keeping its row; it takes minutes.
 *  `discard` is a move back's ignored files the user confirmed deleting, exactly
 *  as the check listed them: if they changed since, the daemon refuses again. A
 *  move that committed with a warning (the session moved; a follow-up failed)
 *  throws the committed error, as handoffSession does; one that committed with a
 *  warning and no workspace is held, and throws MoveHeldError. */
export async function moveSession(id: string, title: string, backend: string, discard: string[], token: string): Promise<MoveResult> {
  let result: MoveResult;
  try {
    result = await af<MoveResult>("HandoffSessionBackend", {
      id, title, repo_id: "", backend,
      ...(discard.length > 0 ? { discard_ignored: true, discard_ignored_paths: discard } : {}),
    }, token);
  } catch (e) {
    throw moveRouteMissing(e);
  }
  if (result.warning) {
    if (!result.workspace) throw new MoveHeldError(title, result.warning);
    throw new ApiError(200, result.warning, result.code || MUTATION_COMMITTED_ERROR_CODE);
  }
  return result;
}
