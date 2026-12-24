/** The app's short alert toast (af-copy-hint), for any condition that must
 *  not pass silently: the terminal's own, and voice input's where there is no
 *  terminal to carry it. */
export function flashNotice(message: string): void {
  try {
    const hint = document.createElement("div");
    hint.className = "af-copy-hint";
    hint.textContent = message;
    hint.setAttribute("role", "alert");
    document.body.appendChild(hint);
    window.setTimeout(() => hint.remove(), 2500);
  } catch {
    // If even the DOM cue fails there is nothing further to do.
  }
}
