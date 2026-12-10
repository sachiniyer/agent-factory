// The `?` keys overlay (#8270): a static legend of the web client's keyboard
// model — the browser surface's analogue of the TUI's `?` help (app/help.go,
// KeyHelp in keys/keys.go). Every row renders from nav.ts's KEY_BINDINGS, the
// SAME table decideKey dispatches on, so the legend cannot drift from the real
// bindings the way the docs table could; this file owns only presentation
// (group titles come from KEY_GROUPS, each kbd label from the chords).
//
// Built on the shared modalChrome: the backdrop click cancels, the document-
// level Tab trap contains focus inside the card, and role="dialog" +
// aria-modal + the title's aria-label come free — the accessibility contract
// the overlay owes is the one every modal already keeps. `?` also closes it —
// the toggle the keyboard user expects — which decideKey deliberately does NOT
// do: while a modal owns the keyboard a `?` must type into the form, so the
// overlay listens for `?` itself rather than teaching the key table about it.

import { h } from "./dom.js";
import { modalChrome, type ModalHandle } from "./components.js";
import { KEY_BINDINGS, KEY_GROUPS, type KeyBinding } from "./nav.js";

/** The kbd labels one row renders: its `display` override when set (the 1–9
 *  range reads better than nine digits), else one label per chord. */
function bindingLabels(binding: KeyBinding): string[] {
  return binding.display ?? binding.chords.map((chord) => chord.label ?? chord.key);
}

/** One group of the overlay: a section heading plus one row per binding —
 *  kbd(s) on the left, the description on the right. */
function keysGroup(id: string, title: string): HTMLElement | null {
  const rows = KEY_BINDINGS.filter((binding) => binding.group === id);
  if (rows.length === 0) {
    return null;
  }
  const list = h("div", { class: "af-keys-rows" });
  for (const row of rows) {
    const chords = h("span", { class: "af-keys-chords" });
    bindingLabels(row).forEach((label, i) => {
      if (i > 0) {
        chords.append(h("span", { class: "af-keys-sep", ariaHidden: "true" }, "·"));
      }
      chords.append(h("kbd", { class: "af-keys-kbd" }, label));
    });
    list.append(h("div", { class: "af-keys-row" }, chords, h("span", { class: "af-keys-desc" }, row.description)));
  }
  return h("section", { class: "af-keys-group" }, h("h3", { class: "af-keys-group-title" }, title), list);
}

/** Builds the keys overlay. onCancel is index.ts's closeModal, which detaches
 *  the backdrop and restores the focus the open captured. */
export function keysOverlay(onCancel: () => void): ModalHandle {
  const { handle, body, cancelBtn, confirmBtn } = modalChrome({
    title: "Keyboard shortcuts",
    confirmLabel: "Close",
    confirmClass: "af-primary",
    onCancel,
  });
  // A static legend needs one footer action, not a cancel/confirm pair.
  cancelBtn.hidden = true;
  confirmBtn.addEventListener("click", (event) => {
    event.preventDefault();
    onCancel();
  });

  for (const group of KEY_GROUPS) {
    const section = keysGroup(group.id, group.title);
    if (section) {
      body.append(section);
    }
  }

  // `?` toggles the overlay closed. It lives here and NOT in decideKey: the
  // modal-owned branch forwards `?` to whatever field has focus, which is
  // correct for every OTHER modal — only this one's own key should toggle it.
  // The listener hangs on the overlay root (the backdrop wraps the card): a `?`
  // keydown on anything inside bubbles up to it.
  const onQuestionMark = (event: KeyboardEvent) => {
    if (event.key !== "?") {
      return;
    }
    event.preventDefault();
    event.stopPropagation();
    onCancel();
  };
  handle.el.addEventListener("keydown", onQuestionMark);
  const innerClose = handle.close.bind(handle);
  handle.close = () => {
    handle.el.removeEventListener("keydown", onQuestionMark);
    innerClose();
  };
  return handle;
}
