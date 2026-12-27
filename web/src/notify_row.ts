// "Notifications on this device" (#8901): the Configuration view's row for the
// device's notifications — its state, turning them on or off, the test, and the
// help for iPhone, blocked and unsupported browsers. It is in the lazy
// Configuration chunk; the control it drives (notifications.ts) is in the
// startup bundle, so the badge and the first-tap question work with this view
// never opened.
//
// Everything here reads the control's local state: a slow daemon never delays
// the row. An action's outcome, or its error, shows in the row itself.

import { h } from "./dom.js";
import type { NotifyHandle, NotifyState, NotifyView } from "./notifications.js";

/** The words each state shows: the row's status and its explanation. */
export function notifyCopy(state: NotifyState, secure: boolean, asksOnTap = false): { status: string; text: string; steps?: string[] } {
  switch (state) {
    case "on":
      return { status: "On", text: "This device is notified when a session starts to need you, and the app icon shows how many do." };
    case "off":
      return asksOnTap
        ? { status: "Not asked yet", text: "Notifications are on by default: Agent Factory asks this browser for permission at your next tap in the app." }
        : { status: "Off", text: "Get a notification on this device when a session starts to need you, and a count on the app icon." };
    case "blocked":
      return { status: "Blocked", text: "Notifications are blocked for this site. Allow them in the browser's site settings, then come back here." };
    case "home-screen":
      return {
        status: "Needs the home screen",
        text: "On iPhone and iPad, notifications work only in the app added to your home screen:",
        steps: ["Tap Share in the browser.", "Choose Add to Home Screen.", "Open Agent Factory from your home screen; it asks for permission at your first tap there."],
      };
    case "unsupported":
      return {
        status: "Not available",
        text: secure
          ? "This browser cannot show notifications from a web app."
          : "Notifications need a secure connection: open Agent Factory over HTTPS (or on localhost).",
      };
  }
}

const unconfirmedText = "Agent Factory could not confirm this device — try again.";

/** The row, kept up to date by the control. One element for the life of the
 *  view: the Configuration view re-mounts it on each of its rebuilds. */
export class NotifyRow {
  readonly el: HTMLElement;
  private note = "";
  private error = "";
  private busy = false;

  constructor(private readonly control: NotifyHandle) {
    this.el = h("div", { class: "af-config-row af-notify-row" });
    control.watch(() => {
      // A result belongs to the state it was shown in: once the state moves on
      // without a click (a refresh, another tab), it is stale.
      if (!this.busy) { this.note = ""; this.error = ""; }
      this.paint();
    });
    this.paint();
  }

  private paint(): void {
    // Keyboard focus on a row button survives the rebuild: it moves to the
    // button with the same label, else the row's first button.
    const focused = this.el.contains(document.activeElement) ? (document.activeElement as HTMLElement).textContent : null;
    this.build();
    if (focused !== null) {
      const buttons = Array.from(this.el.querySelectorAll("button")) as HTMLElement[];
      (buttons.find((b) => b.textContent === focused) ?? buttons[0])?.focus();
    }
  }

  private build(): void {
    const v: NotifyView = this.control.view();
    const copy = notifyCopy(v.state, v.secure, v.choice === null);
    const status = v.unconfirmed ? "Not confirmed" : copy.status;
    this.el.dataset.state = v.state;

    const label = h(
      "div",
      { class: "af-config-label" },
      h("span", { class: "af-config-key" }, "Notifications on this device"),
      h("span", { class: "af-config-purpose" }, v.unconfirmed ? unconfirmedText : copy.text),
    );
    if (copy.steps) label.append(h("ol", { class: "af-notify__steps" }, ...copy.steps.map((s) => h("li", {}, s))));
    if (v.state === "on" && !v.unconfirmed) {
      label.append(h("span", { class: "af-config-purpose" }, "A request answered elsewhere lowers the count when you next open the app."));
    }

    const buttons: HTMLElement[] = [];
    if (v.state === "off") {
      // The question is asked inside turnOn, synchronously from this tap.
      buttons.push(this.button("Turn on", "af-primary", () => this.control.turnOn()));
    } else if (v.state === "on") {
      buttons.push(v.unconfirmed
        ? this.button("Try again", "af-primary", () => this.control.confirm())
        : this.button("Send a test", "af-ghost", () => this.control.test()));
      buttons.push(this.button("Turn off", "af-ghost af-notify__off", () => this.control.turnOff()));
    }
    const statusEl = h("span", { class: "af-notify__status" }, status);
    const result = this.error
      ? [h("p", { class: "af-config-error af-notify__result", role: "alert" }, this.error)]
      : this.note ? [h("p", { class: "af-config-notice af-notify__result", role: "status" }, this.note)] : [];
    this.el.replaceChildren(label, h("div", { class: "af-config-control af-notify__control" }, statusEl, ...buttons), ...result);
  }

  private button(text: string, cls: string, action: () => Promise<string>): HTMLElement {
    const b = h("button", { type: "button", class: cls }, text) as HTMLButtonElement;
    // Not disabled while busy: a disabled button drops keyboard focus. The
    // click handler ignores taps until the action settles.
    b.setAttribute("aria-disabled", String(this.busy));
    b.addEventListener("click", () => {
      if (this.busy) return;
      // Called before anything else, so the browser's question still counts
      // as asked from the tap.
      const done = action();
      this.busy = true;
      this.note = "";
      this.error = "";
      this.paint();
      void done.then(
        (note) => { this.note = note; },
        (err: unknown) => { this.error = err instanceof Error ? err.message : String(err); },
      ).finally(() => {
        this.busy = false;
        this.paint();
      });
    });
    return b;
  }
}
