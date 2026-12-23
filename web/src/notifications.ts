// Phone notifications and the app-icon badge (#8796).
//
// The daemon sends a Web Push when a session starts to need the user; this file
// is the device's half: the opt-in control, the subscription, and the badge
// while the app is open. The worker's half (push, notificationclick) is in sw.js.
//
// Nothing is contacted until the user turns notifications on from a tap, and
// permission is asked only from that tap (iOS refuses it otherwise). The state
// is read from FEATURES, never the browser's name:
//
//   - not supported: no secure context, no service worker, or no PushManager
//     (and not the iPhone case below);
//   - needs the home screen: an iPhone/iPad browser tab. WebKit exposes
//     navigator.standalone there, and push exists only for a web app added to
//     the home screen and opened from it;
//   - blocked: the user denied permission; only the browser's settings undo it;
//   - on: this browser holds a push subscription;
//   - off: everything is in place and it is not on.

import { af } from "./api.js";
import { h } from "./dom.js";
import { icon } from "./icon.js";
import { modalChrome, type ModalHandle } from "./components.js";

export type NotifyState = "unsupported" | "home-screen" | "blocked" | "off" | "on";

/** What the browser offers, read by readNotifyEnv; pure input to notifyState. */
export interface NotifyEnv {
  secure: boolean;
  serviceWorker: boolean;
  pushManager: boolean;
  /** WebKit's navigator.standalone exists (iPhone/iPad) */
  standaloneProp: boolean;
  /** running as an installed web app */
  standalone: boolean;
  permission: NotificationPermission | "unavailable";
  subscribed: boolean;
}

export function notifyState(env: NotifyEnv): NotifyState {
  if (env.secure && env.serviceWorker && !env.pushManager && env.standaloneProp && !env.standalone) return "home-screen";
  if (!env.secure || !env.serviceWorker || !env.pushManager || env.permission === "unavailable") return "unsupported";
  if (env.permission === "denied") return "blocked";
  return env.subscribed && env.permission === "granted" ? "on" : "off";
}

/** The words each state shows: the control's status line and the dialog text. */
export function notifyCopy(state: NotifyState, secure: boolean): { status: string; text: string; steps?: string[] } {
  switch (state) {
    case "on":
      return { status: "On", text: "This device is notified when a session starts to need you, and the app icon shows how many do." };
    case "off":
      return { status: "Off", text: "Get a notification on this device when a session starts to need you, and a count on the app icon. Nothing is sent until you turn it on." };
    case "blocked":
      return { status: "Blocked", text: "Notifications are blocked for this site. Allow them in the browser's site settings, then come back here." };
    case "home-screen":
      return {
        status: "Needs the home screen",
        text: "On iPhone and iPad, notifications work only in the app added to your home screen:",
        steps: ["Tap Share in the browser.", "Choose Add to Home Screen.", "Open Agent Factory from your home screen, then turn notifications on there."],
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

/** Decodes the VAPID key for PushManager.subscribe. */
export function base64UrlToBytes(s: string): Uint8Array<ArrayBuffer> {
  const pad = "=".repeat((4 - (s.length % 4)) % 4);
  const bin = atob((s + pad).replace(/-/g, "+").replace(/_/g, "/"));
  const out = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

/** Whether a subscription was made under this key. */
export function sameKey(have: ArrayBuffer | null | undefined, want: Uint8Array): boolean {
  if (!have) return false;
  const a = new Uint8Array(have);
  return a.length === want.length && a.every((b, i) => b === want[i]);
}

async function currentSubscription(): Promise<PushSubscription | null> {
  if (!("serviceWorker" in navigator)) return null;
  const reg = await navigator.serviceWorker.getRegistration();
  return (await reg?.pushManager?.getSubscription()) ?? null;
}

export async function readNotifyEnv(): Promise<NotifyEnv> {
  const nav = navigator as Navigator & { standalone?: boolean };
  let subscribed = false;
  try {
    subscribed = (await currentSubscription()) !== null;
  } catch {
    // An unreadable registration reads as off.
  }
  return {
    secure: window.isSecureContext,
    serviceWorker: "serviceWorker" in navigator,
    pushManager: "PushManager" in window,
    standaloneProp: "standalone" in nav,
    standalone: nav.standalone === true || matchMedia("(display-mode: standalone)").matches,
    permission: typeof Notification === "undefined" ? "unavailable" : Notification.permission,
    subscribed,
  };
}

interface SubscriptionJSON { endpoint?: string; keys?: Record<string, string> }

/** The control in the app bar's tools, and the dialog it opens. Built once, at
 *  the composition root, like the install affordance: it outlives the shell. */
export class NotificationsControl {
  readonly el: HTMLElement;
  private readonly statusEl: HTMLElement;
  private state: NotifyState = "unsupported";
  private secure = true;
  private healed = false;

  constructor(private readonly opts: {
    token: () => string | null;
    open: (modal: ModalHandle) => void;
    close: () => void;
    env?: () => Promise<NotifyEnv>;
  }) {
    this.statusEl = h("span", { class: "af-notify__status" });
    const sep = h("span", { class: "af-notify__sep" }, " · ");
    sep.setAttribute("aria-hidden", "true");
    const btn = h("button", { type: "button", class: "af-ghost af-notify" }, icon("bell"), h("span", {}, "Notifications"), sep, this.statusEl);
    btn.addEventListener("click", () => void this.openDialog());
    this.el = btn;
    void this.refresh();
  }

  getState(): NotifyState { return this.state; }

  /** Re-reads the state. When this browser is subscribed, the subscription is
   *  sent again once per app open, so a daemon that lost it learns it back. */
  async refresh(): Promise<NotifyState> {
    const env = await (this.opts.env ?? readNotifyEnv)();
    this.secure = env.secure;
    this.state = notifyState(env);
    const copy = notifyCopy(this.state, this.secure);
    this.statusEl.textContent = copy.status;
    this.el.dataset.state = this.state;
    if (this.state === "on" && !this.healed && this.opts.token() !== null) {
      this.healed = true;
      await this.heal().catch(() => { this.healed = false; });
    }
    return this.state;
  }

  /** Once per app open: subscribed under the daemon's current key, and the
   *  daemon told about it, so a lost store or a replaced key heals itself.
   *  Permission is already granted, so re-subscribing asks nothing. */
  private async heal(): Promise<void> {
    let sub = await currentSubscription();
    if (!sub) return;
    const { public_key: key } = await af<{ public_key: string }>("NotificationsKey", {}, this.opts.token() ?? "");
    const want = base64UrlToBytes(key);
    if (!sameKey(sub.options.applicationServerKey, want)) {
      await sub.unsubscribe();
      const reg = await navigator.serviceWorker.ready;
      sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: want });
    }
    await this.send(sub);
  }

  private async send(sub: PushSubscription): Promise<void> {
    const json = sub.toJSON() as SubscriptionJSON;
    await af("NotificationsSubscribe", { endpoint: json.endpoint, keys: { p256dh: json.keys?.p256dh, auth: json.keys?.auth } }, this.opts.token() ?? "");
  }

  private async openDialog(): Promise<void> {
    await this.refresh();
    const state = this.state;
    const copy = notifyCopy(state, this.secure);
    const primary = state === "off" ? "Turn on" : state === "on" ? "Send a test notification" : "";
    const { handle, body, confirmBtn, cancelBtn } = modalChrome({
      title: "Notifications",
      confirmLabel: primary || "Close",
      confirmClass: "af-primary",
      onCancel: () => this.opts.close(),
    });
    handle.el.dataset.notifyState = state;
    body.append(h("p", { class: "af-modal-text" }, copy.text));
    if (copy.steps) body.append(h("ol", { class: "af-notify__steps" }, ...copy.steps.map((s) => h("li", {}, s))));
    if (state === "on") {
      body.append(h("p", { class: "af-modal-text af-notify__note" },
        "A request answered elsewhere lowers the count when you next open the app."));
      const off = h("button", { type: "button", class: "af-ghost af-notify__off" }, "Turn off");
      off.addEventListener("click", () => void this.run(handle, () => this.turnOff(), "Notifications are off for this device."));
      cancelBtn.before(off);
    }
    cancelBtn.textContent = "Close";
    if (!primary) {
      confirmBtn.hidden = true;
    }
    confirmBtn.addEventListener("click", (e) => {
      e.preventDefault();
      if (state === "off") {
        // Ask from the tap itself, before any await: iOS refuses otherwise.
        const asked = Notification.requestPermission();
        void this.run(handle, () => this.turnOn(asked), "");
      } else if (state === "on") {
        void this.run(handle, () => this.test(), "");
      } else {
        this.opts.close();
      }
    });
    this.opts.open(handle);
  }

  /** Runs one action with the dialog busy; on success reopens it in the new
   *  state (with a note), on failure shows the error in place. */
  private async run(handle: ModalHandle, action: () => Promise<string>, done: string): Promise<void> {
    handle.setBusy(true);
    handle.setError(null);
    try {
      const note = (await action()) || done;
      handle.setBusy(false);
      this.opts.close();
      await this.openDialog();
      if (note) document.querySelector<HTMLElement>(".af-modal-card .af-modal-body")?.append(h("p", { class: "af-modal-text af-notify__result", role: "status" }, note));
    } catch (err) {
      handle.setBusy(false);
      handle.setError(err instanceof Error ? err.message : String(err));
      await this.refresh();
    }
  }

  private async turnOn(asked: Promise<NotificationPermission>): Promise<string> {
    const permission = await asked;
    if (permission !== "granted") {
      await this.refresh();
      throw new Error(permission === "denied" ? "Notifications were blocked. Allow them in the browser's site settings." : "Notifications were not allowed.");
    }
    const token = this.opts.token() ?? "";
    const { public_key: key } = await af<{ public_key: string }>("NotificationsKey", {}, token);
    const reg = await navigator.serviceWorker.ready;
    let sub = await reg.pushManager.getSubscription();
    if (!sub) sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: base64UrlToBytes(key) });
    await this.send(sub);
    this.healed = true;
    return "Notifications are on. Send a test to check this device.";
  }

  private async turnOff(): Promise<string> {
    const sub = await currentSubscription();
    if (sub) {
      const endpoint = sub.endpoint;
      await sub.unsubscribe();
      await af("NotificationsUnsubscribe", { endpoint }, this.opts.token() ?? "");
    }
    setBadge(0);
    return "";
  }

  private async test(): Promise<string> {
    const sub = await currentSubscription();
    if (!sub) throw new Error("This device is no longer subscribed. Turn notifications on again.");
    const r = await af<{ sent: boolean; error?: string }>("NotificationsTest", { endpoint: sub.endpoint }, this.opts.token() ?? "");
    if (!r.sent) throw new Error(`The test was not sent: ${r.error ?? "unknown error"}.`);
    return "Test sent. It should arrive within a few seconds.";
  }
}

let lastBadge = -1;

/** Sets the app-icon badge where the browser has one. Called with the count of
 *  sessions that need the user whenever the sessions change and when the page
 *  becomes visible, so a request answered elsewhere lowers it on the next open. */
export function setBadge(count: number): void {
  const nav = navigator as Navigator & { setAppBadge?: (n?: number) => Promise<void>; clearAppBadge?: () => Promise<void> };
  if (count === lastBadge || !nav.setAppBadge) return;
  lastBadge = count;
  const done = count > 0 ? nav.setAppBadge(count) : nav.clearAppBadge?.();
  void done?.catch(() => { lastBadge = -1; });
}

/** Forgets the last badge written, so the next setBadge writes it again: the
 *  worker may have changed it while the page was hidden. */
export function resetBadgeMemo(): void {
  lastBadge = -1;
}
