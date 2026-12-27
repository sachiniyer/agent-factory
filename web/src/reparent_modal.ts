// "Move under…" (#8899): moves a session, with every session below it, under
// another session of its project or to the top layer. One native select — the
// phone's own picker — listing "Top layer" and the project's live sessions
// other than this one and those below it; the daemon refuses a loop anyway, and
// its refusal is shown as it says it.
//
// Part of the session dialogs' lazy chunk (session_dialogs.ts): needed only
// after a click.

import { af } from "./api.js";
import { field, modalChrome, type ModalHandle } from "./components.js";
import { h } from "./dom.js";
import { asForm } from "./modals.js";
import type { SessionData } from "./types.js";

/** The value the select gives the top layer: no session id is empty. */
export const TOP_LAYER = "";

/** The ReparentSession body: exactly one of parent_id or top (#8899 contract). */
export function reparentBody(session: { id: string; title: string }, parentId: string): Record<string, unknown> {
  const target = parentId === TOP_LAYER ? { top: true } : { parent_id: parentId };
  return { id: session.id, title: session.title, repo_id: "", ...target };
}

/** Moves `session` under `parentId`, or to the top layer for TOP_LAYER. */
export async function reparentSession(session: { id: string; title: string }, parentId: string, token: string): Promise<SessionData> {
  const res = await af<{ instance: SessionData }>("ReparentSession", reparentBody(session, parentId), token);
  return res.instance;
}

/** Whether Move may be pressed: not while a move is in flight (#8906), and not
 *  for where the session already sits. */
export function canMove(busy: boolean, chosen: string, current: string): boolean {
  return !busy && chosen !== current;
}

export function reparentModal(
  session: { id: string; title: string; shown_under?: string },
  /** The sessions it may go under, in rail order (session_tree.ts moveTargets). */
  targets: readonly SessionData[],
  callbacks: { onSubmit: (parentId: string) => void; onCancel: () => void },
): ModalHandle {
  const { handle, body, confirmBtn } = modalChrome({
    title: `Move ${session.title} under…`,
    confirmLabel: "Move",
    confirmClass: "af-primary",
    onCancel: callbacks.onCancel,
  });
  const current = session.shown_under ?? TOP_LAYER;
  const select = h("select", { class: "af-input", name: "parent" });
  select.append(h("option", { value: TOP_LAYER }, "Top layer"));
  for (const t of targets) select.append(h("option", { value: t.id ?? "" }, t.title));
  select.value = current;
  let busy = false;
  const sync = () => { confirmBtn.disabled = !canMove(busy, select.value, current); };
  select.addEventListener("change", sync);
  sync();
  // A pending move holds the choice: a change of target must not re-enable Move.
  const setBusy = handle.setBusy.bind(handle);
  handle.setBusy = (next: boolean) => {
    busy = next;
    select.disabled = next;
    setBusy(next);
    sync();
  };
  body.append(
    field("Under", select),
    h("p", { class: "af-modal-hint" }, "The sessions below it move with it."),
  );
  asForm(handle.el.firstElementChild as HTMLElement, () => {
    if (canMove(busy, select.value, current)) callbacks.onSubmit(select.value);
  });
  queueMicrotask(() => select.focus());
  return handle;
}
