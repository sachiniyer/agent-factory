// Moving a session between backends from the web (#8656) — the web half of the
// TUI's move row in the hand-off picker. The dialog opens at once and asks the
// daemon's CheckSessionMove before it offers anything: refusals are listed and
// nothing can be confirmed; a move back's ignored files get the deliberate
// question (listed, "deleted with the sandbox", cancel focused), unless there
// are more than the dialog lists, when it points to the command instead;
// otherwise the plain confirmation. The daemon's answers are rendered as text
// only.
//
// A lazy chunk, dist/lazy/move-modal.js (built by build.mjs), loaded by
// move_modal_slot.ts the first time a move dialog opens: it is needed only
// after a click. The chunk also carries the daemon calls (move_api.ts) and
// running the confirmed move (move_run.ts); the shell hands in what reports.

export { checkSessionMove, moveSession } from "./move_api.js";
export { runMove } from "./move_run.js";

import type { CheckSessionMoveResult } from "./move_api.js";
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

/** What the dialog offers for a check's answer: refused; more ignored files
 *  than it can list for consent, left to the command; a discard question; or
 *  the plain move. Pure, so the copy and the rule are testable without a DOM. */
export function moveDecision(res: CheckSessionMoveResult): "refused" | "too-many" | "discard" | "move" {
  if ((res.refusals ?? []).length > 0) return "refused";
  const ignored = (res.ignored ?? []).length;
  if (ignored > MOVE_LIST_CAP) return "too-many";
  return ignored > 0 ? "discard" : "move";
}

/** s as one POSIX shell word, so a pasted command names exactly this title. */
export function shellQuote(s: string): string {
  return `'${s.replace(/'/g, `'\\''`)}'`;
}

/** What the dialog says when a move back has more ignored entries than it can
 *  list for consent: how many, and the commands that list them all and that
 *  move anyway. */
export function tooManyIgnoredText(sessionTitle: string, count: number): string {
  const command = `af sessions handoff ${shellQuote(sessionTitle)} --backend local`;
  return `${sessionTitle} has ${count} ignored files or folders in the sandbox, more than this dialog can list for you to confirm. `
    + "They do not move; a move back deletes them with the sandbox. "
    + `To see them all: ${command} --dry-run. To move back once you have copied out what you need, deleting the rest: ${command} --discard-ignored.`;
}

/** Whether the dialog keeps its paragraph on how the move works. Not when
 *  nothing will move from the dialog — refused, or left to the command: the
 *  paragraph describes a move that will not happen, and on a phone it pushes
 *  the buttons away from the reasons. The TUI dialog replaces it the same way. */
export function moveDetailShown(decision: ReturnType<typeof moveDecision>): boolean {
  return decision === "discard" || decision === "move";
}

/** A move back's account of what it does, files outside the repository included. */
export const MOVE_BACK_DETAIL = "It takes a few minutes. af stops the idle agent in the sandbox, brings its work and conversation here and verifies them, then starts the agent in a local worktree on the same branch and deletes the sandbox. Files outside the repository in the sandbox (its home directory, /tmp) do not move and are deleted with it. A failure leaves the session in the sandbox.";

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
    ? MOVE_BACK_DETAIL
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
    const decision = moveDecision(res);
    detail.hidden = !moveDetailShown(decision);
    switch (decision) {
      case "refused":
        status.textContent = `${sessionTitle} cannot move ${back ? "back to local" : `to ${destination}`}:`;
        showList(res.refusals);
        queueMicrotask(() => cancelBtn.focus());
        return;
      case "too-many":
        // A confirm here would consent to names the list does not show.
        status.textContent = tooManyIgnoredText(sessionTitle, res.ignored.length);
        queueMicrotask(() => cancelBtn.focus());
        return;
      case "discard":
        discard = res.ignored;
        status.textContent = "These files git ignores in the sandbox do not move; they are deleted with the sandbox. Copy out any you need first.";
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
