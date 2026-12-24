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

/** The browser's push and badge features, as the control uses them: a seam,
 *  so tests drive the control without a service worker. */
export interface NotifyDevice {
  env(): Promise<NotifyEnv>;
  current(): Promise<PushSubscription | null>;
  subscribe(key: Uint8Array<ArrayBuffer>): Promise<PushSubscription>;
  requestPermission(): Promise<NotificationPermission>;
  badge(count: number): void;
}

export const browserDevice: NotifyDevice = {
  env: readNotifyEnv,
  current: currentSubscription,
  subscribe: async (key) => (await navigator.serviceWorker.ready).pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key }),
  requestPermission: () => Notification.requestPermission(),
  badge: setBadge,
};

const unconfirmedText = "Agent Factory could not confirm this device — try again.";

/** The control in the app bar's tools, and the dialog it opens. Built once, at
 *  the composition root, like the install affordance: it outlives the shell.
 *
 *  "On" means the daemon knows this device: a subscription the daemon refused
 *  is undone, and one it could not confirm says so. The badge is written only
 *  while on, and cleared once on leaving on. Nothing here waits on the network
 *  before the dialog opens. */
export class NotificationsControl {
  readonly el: HTMLElement;
  private readonly statusEl: HTMLElement;
  private readonly device: NotifyDevice;
  private state: NotifyState = "unsupported";
  private secure = true;
  private healed = false;
  private unconfirmed = false;
  private count = 0;
  /** The background confirmation started by refresh, if any; tests await it. */
  healing: Promise<void> = Promise.resolve();

  constructor(private readonly opts: {
    token: () => string | null;
    open: (modal: ModalHandle) => void;
    close: () => void;
    device?: NotifyDevice;
  }) {
    this.device = opts.device ?? browserDevice;
    this.statusEl = h("span", { class: "af-notify__status" });
    const sep = h("span", { class: "af-notify__sep" }, " · ");
    sep.setAttribute("aria-hidden", "true");
    // On a desktop bar the button is the bell alone, named by aria-label and
    // titled with its state; the words show in the phone's More menu (styles.css).
    const btn = h("button", { type: "button", class: "af-ghost af-notify" }, icon("bell"), h("span", { class: "af-notify__label" }, "Notifications"), sep, this.statusEl);
    btn.addEventListener("click", () => this.openDialog());
    this.el = btn;
    void this.refresh();
  }

  getState(): NotifyState { return this.state; }

  /** The number of sessions that need the user. Shown on the icon only while
   *  notifications are on. */
  setCount(count: number): void {
    this.count = count;
    if (this.state === "on") this.device.badge(count);
  }

  /** Re-reads the state from the browser (local, no network). When this
   *  browser is subscribed, the daemon is told about it once per app open, in
   *  the background, so a daemon that lost it learns it back. */
  async refresh(): Promise<NotifyState> {
    const env = await this.device.env();
    this.secure = env.secure;
    this.setState(notifyState(env));
    if (this.state === "on" && !this.healed && this.opts.token() !== null) {
      this.healed = true;
      this.healing = this.heal().then(
        () => { this.unconfirmed = false; this.paint(); },
        () => { this.healed = false; this.unconfirmed = true; this.paint(); },
      );
    }
    return this.state;
  }

  private setState(next: NotifyState): void {
    const was = this.state;
    this.state = next;
    if (next !== "on") this.unconfirmed = false;
    if (was === "on" && next !== "on") this.device.badge(0);
    if (next === "on") this.device.badge(this.count);
    this.paint();
  }

  private paint(): void {
    const status = this.state === "on" && this.unconfirmed ? "Not confirmed" : notifyCopy(this.state, this.secure).status;
    this.statusEl.textContent = status;
    this.el.title = `Notifications · ${status}`;
    this.el.setAttribute("aria-label", `Notifications: ${status}`);
    this.el.dataset.state = this.state;
  }

  /** Subscribed under the daemon's current key, and the daemon told about it,
   *  so a lost store or a replaced key heals itself. Permission is already
   *  granted, so re-subscribing asks nothing. */
  private async heal(): Promise<void> {
    const sub = await this.device.current();
    if (!sub) return;
    await this.send(await this.underKey(sub));
  }

  /** The subscription, made again under the daemon's key if it differs. */
  private async underKey(sub: PushSubscription | null): Promise<PushSubscription> {
    const { public_key: key } = await af<{ public_key: string }>("NotificationsKey", {}, this.opts.token() ?? "");
    const want = base64UrlToBytes(key);
    if (sub && sameKey(sub.options.applicationServerKey, want)) return sub;
    if (sub) await sub.unsubscribe();
    return this.device.subscribe(want);
  }

  private async send(sub: PushSubscription): Promise<void> {
    const json = sub.toJSON() as SubscriptionJSON;
    await af("NotificationsSubscribe", { endpoint: json.endpoint, keys: { p256dh: json.keys?.p256dh, auth: json.keys?.auth } }, this.opts.token() ?? "");
  }

  /** Opens from the state already known: a slow daemon never delays the tap. */
  openDialog(note = ""): void {
    const state = this.state;
    const unconfirmed = state === "on" && this.unconfirmed;
    const copy = notifyCopy(state, this.secure);
    const primary = state === "off" ? "Turn on" : unconfirmed ? "Try again" : state === "on" ? "Send a test notification" : "";
    const { handle, body, confirmBtn, cancelBtn } = modalChrome({
      title: "Notifications",
      confirmLabel: primary || "Close",
      confirmClass: "af-primary",
      onCancel: () => this.opts.close(),
    });
    handle.el.dataset.notifyState = state;
    body.append(h("p", { class: "af-modal-text" }, unconfirmed ? unconfirmedText : copy.text));
    if (copy.steps) body.append(h("ol", { class: "af-notify__steps" }, ...copy.steps.map((s) => h("li", {}, s))));
    if (state === "on") {
      if (!unconfirmed) {
        body.append(h("p", { class: "af-modal-text af-notify__note" },
          "A request answered elsewhere lowers the count when you next open the app."));
      }
      const off = h("button", { type: "button", class: "af-ghost af-notify__off" }, "Turn off");
      off.addEventListener("click", () => void this.run(handle, () => this.turnOff(), "Notifications are off for this device."));
      cancelBtn.parentNode?.insertBefore(off, cancelBtn);
    }
    if (note) body.append(h("p", { class: "af-modal-text af-notify__result", role: "status" }, note));
    cancelBtn.textContent = "Close";
    if (!primary) {
      confirmBtn.hidden = true;
    }
    confirmBtn.addEventListener("click", (e) => {
      e.preventDefault();
      if (state === "off") {
        // Ask from the tap itself, before any await: iOS refuses otherwise.
        const asked = this.device.requestPermission();
        void this.run(handle, () => this.turnOn(asked), "");
      } else if (unconfirmed) {
        void this.run(handle, () => this.confirm(), "This device is confirmed.");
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
      await this.refresh();
      handle.setBusy(false);
      this.opts.close();
      this.openDialog(note);
    } catch (err) {
      handle.setBusy(false);
      handle.setError(err instanceof Error ? err.message : String(err));
      await this.refresh();
    }
  }

  private async turnOn(asked: Promise<NotificationPermission>): Promise<string> {
    const permission = await asked;
    if (permission !== "granted") {
      throw new Error(permission === "denied" ? "Notifications were blocked. Allow them in the browser's site settings." : "Notifications were not allowed.");
    }
    const sub = await this.underKey(await this.device.current());
    try {
      await this.send(sub);
    } catch (err) {
      // The daemon does not know this device: a subscription left in place
      // would read On while nothing ever arrives.
      await sub.unsubscribe().catch(() => {});
      throw err;
    }
    this.healed = true;
    this.unconfirmed = false;
    return "Notifications are on. Send a test to check this device.";
  }

  private async confirm(): Promise<string> {
    await this.heal();
    this.healed = true;
    this.unconfirmed = false;
    return "";
  }

  private async turnOff(): Promise<string> {
    const sub = await this.device.current();
    if (sub) {
      const endpoint = sub.endpoint;
      await sub.unsubscribe();
      await af("NotificationsUnsubscribe", { endpoint }, this.opts.token() ?? "");
    }
    return "";
  }

  private async test(): Promise<string> {
    const sub = await this.device.current();
    if (!sub) throw new Error("This device is no longer subscribed. Turn notifications on again.");
    const r = await af<{ sent: boolean; error?: string }>("NotificationsTest", { endpoint: sub.endpoint }, this.opts.token() ?? "");
    if (!r.sent) throw new Error(`The test was not sent: ${r.error ?? "unknown error"}.`);
    return "Test sent. It should arrive within a few seconds.";
  }
}

let lastBadge = -1;

/** Writes the app-icon badge where the browser has one, skipping a repeat. */
export function setBadge(count: number): void {
  const nav = navigator as Navigator & { setAppBadge?: (n?: number) => Promise<void>; clearAppBadge?: () => Promise<void> };
  if (count === lastBadge || !nav.setAppBadge) return;
  lastBadge = count;
  const done = count > 0 ? nav.setAppBadge(count) : nav.clearAppBadge?.();
  void done?.catch(() => { lastBadge = -1; });
}

/** Forgets the last badge written, so the next write happens: the worker may
 *  have changed it while the page was hidden. */
export function resetBadgeMemo(): void {
  lastBadge = -1;
}
