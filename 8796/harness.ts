// Capture harness for the #8796 stills: the real notifications control and its
// real dialog, in the real app-bar tools menu, with the real stylesheet, at a
// phone's width. The state comes from the control's injectable environment,
// so no browser feature or daemon is needed. Run by capture.mjs.

import { appbarControls } from "../../src/components.js";
import { NotificationsControl, type NotifyDevice, type NotifyEnv } from "../../src/notifications.js";

const base: NotifyEnv = {
  secure: true, serviceWorker: true, pushManager: true, standaloneProp: false, standalone: false,
  permission: "default", subscribed: false,
};
const envs: Record<string, NotifyEnv> = {
  off: base,
  on: { ...base, permission: "granted", subscribed: true },
  blocked: { ...base, permission: "denied" },
  "home-screen": { ...base, pushManager: false, standaloneProp: true, permission: "unavailable" },
  unsupported: { ...base, secure: false, pushManager: false, serviceWorker: false, permission: "unavailable" },
  unconfirmed: { ...base, permission: "granted", subscribed: true },
};

const params = new URLSearchParams(location.search);
const state = params.get("state") ?? "off";
document.documentElement.setAttribute("data-af-theme", params.get("theme") ?? "dark");

// "unconfirmed": subscribed, and the daemon could not be reached to confirm
// it (file:// has no /v1). Every other state skips the daemon (no token).
const sub = { options: { applicationServerKey: null }, toJSON: () => ({}), unsubscribe: async () => true } as unknown as PushSubscription;
const device: NotifyDevice = {
  env: async () => envs[state]!,
  current: async () => (envs[state]!.subscribed ? sub : null),
  subscribe: async () => sub,
  requestPermission: async () => "default",
  badge: () => {},
};
const control = new NotificationsControl({
  token: () => (state === "unconfirmed" ? "t" : null),
  open: (m) => document.body.append(m.el),
  close: () => document.querySelector(".af-modal-backdrop")?.remove(),
  device,
});

const bar = document.createElement("header");
bar.className = "af-appbar";
const title = document.createElement("strong");
title.textContent = "Agent Factory";
title.style.gridArea = "project";
const tools = appbarControls([control.el]);
bar.append(title, tools.el);
const app = document.createElement("div");
app.className = "af-app";
app.style.minHeight = "100vh";
app.append(bar);
document.body.append(app);
(window as unknown as { ready: Promise<unknown> }).ready = control.refresh().then(() => control.healing);
