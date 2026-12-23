// Moving a session between backends from the web (#8656) — the web half of the
// TUI's move row in the hand-off picker. The dialog opens at once and asks the
// daemon's CheckSessionMove before it offers anything: refusals are listed and
// nothing can be confirmed; a move back's ignored files get the deliberate
// question (listed, "deleted with the sandbox", cancel focused); otherwise the
// plain confirmation. The daemon's answers are rendered as text only.

import { type CheckSessionMoveResult, type MoveResult, errorText, isMutationCommittedError, isMutationOutcomeUncertain } from "./api.js";
import { modalChrome, type ModalHandle } from "./components.js";
import { h } from "./dom.js";
import { asForm } from "./modals.js";

/** How many of a sandbox-chosen list the dialog shows, as the CLI and TUI do. */
export const MOVE_LIST_CAP = 50;

/** The first MOVE_LIST_CAP entries, then how many more. */
export function moveListLines(items: string[]): string[] {
  const shown = items.slice(0, MOVE_LIST_CAP);
  const more = items.length - shown.length;
  return more > 0 ? [...shown, `and ${more} more`] : shown;
}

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
  outcome: (e: unknown, kind: "confirmed" | "uncertain" | "failed") => void;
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

/** What the dialog offers for a check's answer: refused, a discard question,
 *  or the plain move. Pure, so the copy and the rule are testable without a DOM. */
export function moveDecision(res: CheckSessionMoveResult): "refused" | "discard" | "move" {
  if ((res.refusals ?? []).length > 0) return "refused";
  return (res.ignored ?? []).length > 0 ? "discard" : "move";
}

export function moveModal(
  sessionTitle: string,
  /** The daemon's name for the destination, sent back as `backend`. */
  backend: string,
  /** The destination as people read it: "local", or the catalog's label. */
  destination: string,
  callbacks: {
    check: () => Promise<CheckSessionMoveResult>;
    onSubmit: (discard: string[]) => void;
    onCancel: () => void;
  },
): ModalHandle {
  const back = backend === "local";
  const { handle, body, confirmBtn, cancelBtn } = modalChrome({
    title: back ? `Move ${sessionTitle} back to local` : `Move ${sessionTitle} to ${destination}`,
    confirmLabel: "Move",
    confirmClass: "af-primary",
    onCancel: callbacks.onCancel,
  });
  const status = h("p", { class: "af-modal-hint", role: "status" }, "Checking whether it can move…");
  const detail = h("p", { class: "af-modal-text" }, back
    ? "It takes a few minutes. af stops the idle agent in the sandbox, brings its work and conversation here and verifies them, then starts the agent in a local worktree on the same branch and deletes the sandbox. A failure leaves the session in the sandbox."
    : "It takes minutes. af stops the idle agent, provisions the sandbox, copies the branch, the uncommitted work and the conversation there and verifies them, then starts the agent there. The local worktree is kept, moved aside. A failure leaves the session here.");
  const list = h("ul", { class: "af-modal-text" });
  list.hidden = true;
  body.append(status, list, detail);
  confirmBtn.disabled = true;
  let discard: string[] = [];

  const showList = (items: string[]): void => {
    // <bdi>: a sandbox-chosen name with bidi controls stays inside its own entry,
    // so one file cannot read as another in the list being consented to.
    list.replaceChildren(...moveListLines(items).map((line) => h("li", {}, h("bdi", {}, line))));
    list.hidden = false;
  };
  void callbacks.check().then((res) => {
    switch (moveDecision(res)) {
      case "refused":
        status.textContent = `${sessionTitle} cannot move ${back ? "back to local" : `to ${destination}`}:`;
        showList(res.refusals);
        queueMicrotask(() => cancelBtn.focus());
        return;
      case "discard":
        discard = res.ignored;
        status.textContent = "These files git ignores in the sandbox do not move; they are deleted with the sandbox. Copy out any you need first."
          + (res.ignored.length > MOVE_LIST_CAP ? ` For the full list: af sessions handoff ${sessionTitle} --backend local --dry-run.` : "");
        showList(res.ignored);
        confirmBtn.textContent = "Delete them and move";
        confirmBtn.className = "af-danger";
        confirmBtn.disabled = false;
        // The deliberate question: cancel has the focus, so enter does not delete.
        queueMicrotask(() => cancelBtn.focus());
        return;
      case "move":
        status.textContent = "It can move.";
        confirmBtn.disabled = false;
        queueMicrotask(() => confirmBtn.focus());
    }
  }).catch((e: unknown) => {
    status.textContent = "";
    handle.setError(`Could not check whether it can move: ${e instanceof Error ? e.message : String(e)}`);
  });

  asForm(handle.el.firstElementChild as HTMLElement, () => {
    if (!confirmBtn.disabled) callbacks.onSubmit(discard);
  });
  return handle;
}
