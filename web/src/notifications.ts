// Phone notifications and the app-icon badge (#8796, #8901).
//
// The daemon sends a Web Push when a session starts to need the user; this file
// is the device's half that must be in the startup bundle: the state, the
// subscription, the first-tap question and the badge. The row that shows and
// changes the state lives in the lazy Configuration view (notify_row.ts); the
// worker's half (push, notificationclick) is in sw.js.
//
// On by default (#8901): a device that never chose is treated as wanting
// notifications, so af asks the browser once, from the first tap in the app
// (iOS accepts the question only synchronously from a tap). The choice is kept
// in this browser's localStorage under CHOICE_KEY; turning notifications off,
// refusing or dismissing the question records "off", and af never asks again.
// Before #8901 nothing was stored, so a device with no record is read from the
// browser once (adoptLegacyChoice): subscribed is "on", and permission granted
// or denied without a subscription is "off" (it was turned off, or refused).
//
// The state is read from FEATURES, never the browser's name:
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

/** The localStorage key holding this device's choice, "on" or "off" (#8901). */
export const CHOICE_KEY = "af.notifications";

export type NotifyChoice = "on" | "off" | null;

/** Where the choice is kept: a seam so tests need no localStorage. */
export interface ChoiceStore {
  get(): NotifyChoice;
  set(choice: "on" | "off"): void;
}

export const localChoice: ChoiceStore = {
  get: () => {
    try {
      const v = localStorage.getItem(CHOICE_KEY);
      return v === "on" || v === "off" ? v : null;
    } catch {
      return null;
    }
  },
  set: (choice) => {
    try {
      localStorage.setItem(CHOICE_KEY, choice);
    } catch {
      // A browser that keeps nothing asks again next time; nothing breaks.
    }
  },
};

/** The choice a device made before #8901, read once from the browser: nothing
 *  was stored then, so a subscription means on, and a permission answered
 *  without one means it was turned off or refused. A question never answered,
 *  or a browser that cannot have notifications, records nothing. */
export function adoptLegacyChoice(state: NotifyState, permission: NotifyEnv["permission"]): NotifyChoice {
  if (state === "on") return "on";
  if (state === "blocked" || (state === "off" && permission === "granted")) return "off";
  return null;
}

/** What the Configuration row shows: everything is local, nothing waits on
 *  the network. */
export interface NotifyView {
  state: NotifyState;
  /** On, but the daemon could not be told about this device at app open. */
  unconfirmed: boolean;
  /** The page is on HTTPS or localhost (names the cause when unsupported). */
  secure: boolean;
  /** This device's recorded choice; null: it never chose, so af will ask. */
  choice: NotifyChoice;
}

/** The control's verbs, as the Configuration row (notify_row.ts) uses them. */
export interface NotifyHandle {
  view(): NotifyView;
  /** One listener, called on every change; the latest row replaces the last. */
  watch(listener: (() => void) | null): void;
  /** Call from the tap itself: the question is asked before any await. */
  turnOn(): Promise<string>;
  turnOff(): Promise<string>;
  test(): Promise<string>;
  confirm(): Promise<string>;
}

/** The device's notifications: state, subscription, first-tap question and
 *  badge. Built once, at the composition root, like the install affordance: it
 *  outlives the shell, so the badge keeps working with the Configuration view
 *  never opened.
 *
 *  "On" means the daemon knows this device: a subscription the daemon refused
 *  is undone, and one it could not confirm says so. The badge is written only
 *  while on, and cleared once on leaving on. */
export class NotificationsControl implements NotifyHandle {
  private readonly device: NotifyDevice;
  private readonly choices: ChoiceStore;
  private state: NotifyState = "unsupported";
  private permission: NotifyEnv["permission"] = "unavailable";
  private secure = true;
  private healed = false;
  private unconfirmed = false;
  private resubscribed = false;
  /** Asked on this page: once per page open even when nothing can be stored. */
  private asked = false;
  /** The turn-on in flight, so two taps never run two against one subscription. */
  private enabling: Promise<string> | null = null;
  private lastView = "";
  private count = 0;
  private listener: (() => void) | null = null;
  /** The background work refresh or a tap started, if any; tests await it. */
  healing: Promise<void> = Promise.resolve();

  constructor(private readonly opts: {
    token: () => string | null;
    /** The app is past the login screen: no question is asked before. */
    ready: () => boolean;
    device?: NotifyDevice;
    choices?: ChoiceStore;
  }) {
    this.device = opts.device ?? browserDevice;
    this.choices = opts.choices ?? localChoice;
    void this.refresh();
  }

  getState(): NotifyState { return this.state; }

  view(): NotifyView {
    return { state: this.state, unconfirmed: this.state === "on" && this.unconfirmed, secure: this.secure, choice: this.choices.get() };
  }

  watch(listener: (() => void) | null): void { this.listener = listener; }

  /** The number of sessions that need the user. Shown on the icon only while
   *  notifications are on. */
  setCount(count: number): void {
    this.count = count;
    if (this.state === "on") this.device.badge(count);
  }

  /** Re-reads the state from the browser (local, no network). When this
   *  browser is subscribed, the daemon is told about it once per app open, in
   *  the background, so a daemon that lost it learns it back. A device whose
   *  choice is on but holds no subscription, with permission already granted,
   *  subscribes again without asking, once per app open. */
  async refresh(): Promise<NotifyState> {
    const env = await this.device.env();
    this.secure = env.secure;
    this.permission = env.permission;
    const state = notifyState(env);
    if (this.choices.get() === null) {
      const legacy = adoptLegacyChoice(state, env.permission);
      if (legacy) this.choices.set(legacy);
    }
    this.setState(state);
    if (this.opts.token() === null) return this.state;
    if (this.state === "on" && !this.healed) {
      this.healed = true;
      this.healing = this.heal().then(
        () => { this.unconfirmed = false; this.changed(); },
        () => { this.healed = false; this.unconfirmed = true; this.changed(); },
      );
    } else if (this.state === "off" && env.permission === "granted" && this.choices.get() === "on" && !this.resubscribed) {
      this.resubscribed = true;
      this.healing = this.quietly(Promise.resolve("granted"));
    }
    return this.state;
  }

  /** The first tap in the app (#8901): a device that never chose is asked
   *  once. Called from a capturing click listener, so the tap still does what
   *  it was meant to; the question is asked synchronously, before any await.
   *  A tap on the Configuration row itself is left to the row. */
  onTap(target: EventTarget | null): void {
    if (this.asked || this.state !== "off" || this.permission !== "default" || this.choices.get() !== null) return;
    if (!this.opts.ready() || this.opts.token() === null) return;
    if ((target as Element | null)?.closest?.(".af-notify-row")) return;
    // Recorded before asking, so a page that dies with the question open never
    // asks again; a yes turns it on.
    this.asked = true;
    this.choices.set("off");
    this.healing = this.quietly(this.device.requestPermission());
  }

  /** Turns on from a tap without a word on screen: a refusal or a failure
   *  leaves the state to the Configuration row. */
  private async quietly(asked: Promise<NotificationPermission>): Promise<void> {
    this.resubscribed = true;
    const run = this.enable(asked);
    this.enabling = run;
    try {
      await run;
    } catch {
      // Shown in Configuration, never over the user's work.
    } finally {
      this.enabling = null;
    }
    await this.refresh().catch(() => this.state);
  }

  private setState(next: NotifyState): void {
    const was = this.state;
    this.state = next;
    if (next !== "on") this.unconfirmed = false;
    if (was === "on" && next !== "on") this.device.badge(0);
    if (next === "on") this.device.badge(this.count);
    this.changed();
  }

  /** Tells the row, only when what it shows changed. */
  private changed(): void {
    const v = this.view();
    const key = `${v.state}|${v.unconfirmed}|${v.secure}|${v.choice}`;
    if (key === this.lastView) return;
    this.lastView = key;
    this.listener?.();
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

  /** Each verb re-reads the state when it settles, so the row repaints. */
  private async settle(action: Promise<string>): Promise<string> {
    try {
      return await action;
    } finally {
      await this.refresh().catch(() => this.state);
    }
  }

  turnOn(): Promise<string> {
    if (this.enabling) return this.enabling;
    // An explicit turn-on is this page's one try: a failure is shown, never
    // retried in the background by the refresh that follows.
    this.resubscribed = true;
    // Ask from the tap itself, before any await: iOS refuses otherwise.
    const asked = this.permission === "granted" ? Promise.resolve<NotificationPermission>("granted") : this.device.requestPermission();
    const run = this.settle(this.enable(asked)).finally(() => { this.enabling = null; });
    this.enabling = run;
    return run;
  }

  private async enable(asked: Promise<NotificationPermission>): Promise<string> {
    const permission = await asked;
    if (permission !== "granted") {
      this.choices.set("off");
      throw new Error(permission === "denied" ? "Notifications were blocked. Allow them in the browser's site settings." : "Notifications were not allowed.");
    }
    this.choices.set("on");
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

  confirm(): Promise<string> { return this.settle(this.confirmNow()); }
  turnOff(): Promise<string> { return this.settle(this.turnOffNow()); }
  test(): Promise<string> { return this.settle(this.testNow()); }

  private async confirmNow(): Promise<string> {
    await this.heal();
    this.healed = true;
    this.unconfirmed = false;
    return "This device is confirmed.";
  }

  private async turnOffNow(): Promise<string> {
    this.choices.set("off");
    const sub = await this.device.current();
    if (sub) {
      const endpoint = sub.endpoint;
      await sub.unsubscribe();
      await af("NotificationsUnsubscribe", { endpoint }, this.opts.token() ?? "");
    }
    return "Notifications are off for this device.";
  }

  private async testNow(): Promise<string> {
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
