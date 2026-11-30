/** Rebuild a menu's children without dropping keyboard focus from the old row.
 *  Captures the focused control's key (via `keyOf`) before `replaceChildren` and
 *  re-focuses the matching replacement after — or `fallback` if focus has left the
 *  menu, the menu is no longer rendered, or the focused control has no key or
 *  replacement. Mirrors the rail-row capture/restore (#6409, #6684) for the rail's
 *  popover menus. */
export function replaceMenuChildrenPreservingFocus(
  menu: HTMLElement,
  children: HTMLElement[],
  fallback: HTMLElement,
  keyOf: (el: HTMLElement) => string | undefined,
  selector: string,
): void {
  const active = menu.ownerDocument.activeElement as HTMLElement | null;
  // "Focus was elsewhere before the rebuild" is unrelated to "focus is on an
  // in-menu child": only the latter is detached by replaceChildren, so only it
  // must be restored (to a matching control or the fallback). The two cases used
  // to share one `key === undefined` early-return, which dropped a focused
  // in-menu child that carries no key — the filter menu's "Reset to default"
  // footer button (no data-kind) — to <body> while the menu stayed open, leaving
  // Escape (bound on filterWrap) unreachable (#1914/#8001).
  const wasInMenu = active != null && menu.contains(active);
  const key = wasInMenu ? keyOf(active) : undefined;
  menu.replaceChildren(...children);
  // Focus was outside the menu — nothing was detached, so leave it untouched.
  if (!wasInMenu) return;
  // Ask whether the menu renders, not whether it is `hidden`: the phone More panel
  // inlines it with `display: flex !important` while the attribute stays set, so a
  // live refresh there must keep the keyboard user on the row (#4817). A focused
  // in-menu child with no key to match (e.g. the filter menu's Reset button) also
  // lands on the fallback rather than dropping to <body>.
  if (key === undefined || menu.getClientRects().length === 0) {
    fallback.focus({ preventScroll: true });
    return;
  }
  const replacement = Array.from(menu.querySelectorAll<HTMLElement>(selector))
    .find(control => keyOf(control) === key && !(control as HTMLButtonElement).disabled);
  (replacement ?? fallback).focus({ preventScroll: true });
}

/** Rebuild live project counts without dropping keyboard focus with the old row. */
export function replaceProjectMenuChildren(menu: HTMLElement, children: HTMLElement[], fallback: HTMLElement): void {
  replaceMenuChildrenPreservingFocus(menu, children, fallback, el => el.dataset.projectFocus, "[data-project-focus]");
}

/** Rebuild the rail's status-filter menu without dropping keyboard focus from the
 *  focused checkbox. A live session event (status flip, archive, create) or a
 *  direct click rebuilds the menu in place; without capture/restore the focused
 *  `<button role="checkbox">` is detached and `document.activeElement` falls to
 *  `<body>`, stranding keyboard/AT users in the open menu (#1914). */
export function replaceFilterMenuChildren(menu: HTMLElement, children: HTMLElement[], fallback: HTMLElement): void {
  replaceMenuChildrenPreservingFocus(menu, children, fallback, el => el.dataset.kind, ".af-filter-item");
}
