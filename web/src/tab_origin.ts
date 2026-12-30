// A tab's own origin on the shared port pool, and the notices a web pane shows
// about it (#8816). A lazy chunk, dist/lazy/tab-origin.js (built by build.mjs),
// loaded by split.ts the first time a pane may use a pool port or has something
// to say. Kept out of the shell, whose bundle budget is nearly spent.
//
// The pool is network.tab_origin_ports. Each VS Code editor (per session) and
// each local web tab gets one port of it, so a remote viewer, for example Brave
// on an iPhone behind tailscale serve, sees every tab on a real origin of its
// own: the page's own fetch() works, so does localStorage, and absolute asset
// paths resolve. Where the pool is off, full or not reachable, the pane stays on
// the shared mirror, and a notice names the next step.

import { previewOriginSrc } from "./tabaddr.js";

/** The daemon's response envelope, as far as this chunk reads it. Local rather
 *  than imported, so the chunk does not pull api.ts in. */
interface Envelope<T> {
  data?: T | null;
  error?: { message?: string; code?: string } | null;
}

/** Where a pane should load, and what it should tell the user. */
export interface PortOriginResult {
  /** The frame's src: a single-use bootstrap URL on the tab's own origin, or ""
   *  to stay on the mirror. */
  src: string;
  /** What "Open" should hand the user instead of its own link, or "": an
   *  editor's port origin, or a *.localhost preview. A web tab's Open link
   *  already leads to its port (GET /v1/tab-open, #8941). */
  open: string;
  /** A notice for the pane, or null. */
  notice: TabNotice | null;
}

/** A pane notice: one or two plain sentences and the commands to copy. */
export interface TabNotice {
  kind: "pool-full" | "unreachable" | "blocked";
  text: string;
  commands: string[];
}

/** The pool a hint suggests when none is configured. */
const SUGGESTED_POOL = "9100-9119";

/** The `tailscale serve` line that exposes `pool` the way `loc` reached af. */
export function serveCommand(pool: string, loc: { protocol: string } = globalThis.location ?? { protocol: "https:" }): string {
  const flag = loc.protocol === "https:" ? "--https" : "--http";
  const parts: string[] = [];
  for (const raw of pool.split(",")) {
    const part = raw.trim();
    const [lo, hi] = part.split("-").map((s) => s.trim());
    if (!lo || !/^\d+$/.test(lo) || (hi !== undefined && !/^\d+$/.test(hi))) continue;
    parts.push(hi !== undefined ? `$(seq ${lo} ${hi})` : lo);
  }
  if (parts.length === 0) return "";
  return `for p in ${parts.join(" ")}; do tailscale serve --bg ${flag}=$p 127.0.0.1:$p; done`;
}

/** The notice for a pool with no port to give. `webServed` is the daemon's
 *  other reason, an editor's only: every port it could take has served a web
 *  tab, which an editor never reuses, so archiving does not help. */
export function poolFullNotice(isEditor: boolean, webServed = false): TabNotice {
  if (webServed) {
    return {
      kind: "pool-full",
      text: "Every port in network.tab_origin_ports that this editor could use has served a web tab, and an editor never reuses one, so it is on the shared address. Widen the pool, then reload.",
      commands: [],
    };
  }
  return {
    kind: "pool-full",
    text: `Every port in network.tab_origin_ports belongs to a live tab, so this ${isEditor ? "editor" : "tab"} is on the shared address. Widen the pool, or archive sessions you are done with, then reload.`,
    commands: [],
  };
}

/** The notice for a port this browser cannot reach. */
export function unreachableNotice(origin: string, isEditor: boolean): TabNotice {
  let port = "";
  try {
    port = new URL(origin).port;
  } catch {
    // keep the port empty
  }
  const which = port !== "" ? `port ${port}` : "its port";
  return {
    kind: "unreachable",
    text: `This ${isEditor ? "editor" : "tab"}'s own address (${which}) is not reachable from this browser, so it is on the shared address. Expose the pool the way you expose af, then reload.`,
    commands: port !== "" ? [serveCommand(port)] : [],
  };
}

/** The hint for a page whose own requests were refused on the mirror. `pool`
 *  is network.tab_origin_ports as the daemon reported it. */
export function blockedNotice(pool: string): TabNotice {
  if (pool.trim() === "") {
    return {
      kind: "blocked",
      text: "This page's own requests to its server are being refused: on the shared address it has no origin of its own. Give each tab its own address, then reload.",
      commands: [`af config set network.tab_origin_ports ${SUGGESTED_POOL}`, serveCommand(SUGGESTED_POOL)],
    };
  }
  return {
    kind: "blocked",
    text: "This page's own requests to its server are being refused: it is on the shared address, not its own. Expose the pool the way you expose af, then reload.",
    commands: [serveCommand(pool)].filter((c) => c !== ""),
  };
}

/** The tab target's own path, query and fragment, which a web tab's bootstrap
 *  enters at. */
function targetPath(target: string): string {
  try {
    const u = new URL(target);
    return u.pathname + u.search + u.hash;
  } catch {
    return "/";
  }
}

export interface PortOriginOptions {
  isEditor: boolean;
  sessionId: string;
  tabId: string;
  target: string;
  token: string;
  fresh: boolean;
  /** The reachability probe; editorOriginReachable unless a test swaps it. */
  reachable?: (origin: string, fresh: boolean) => Promise<boolean>;
}

/** Set once a port of the default pool proved unreachable from this page
 *  (#8944): nobody exposes the default pool mid-session, so every later pane and
 *  editor load goes straight to the mirror, with no mint and no probe wait. A
 *  reload tries again. Never set for an explicit pool, which may be exposed
 *  later (framedReachable caches only a success for that reason). */
let defaultPoolUnreachable = false;

/**
 * Asks the daemon for this tab's pool port (POST /v1/editor-origin for an editor,
 * POST /v1/tab-origin for a web tab), behind the operator token. Each call mints
 * a new single-use bootstrap URL, so the result must not be cached or replayed.
 * Every failure keeps the mirror: this path only ever improves on it.
 */
export async function portOrigin(o: PortOriginOptions): Promise<PortOriginResult> {
  const none: PortOriginResult = { src: "", open: "", notice: null };
  if (defaultPoolUnreachable) return none;
  const q = `session=${encodeURIComponent(o.sessionId)}`;
  const url = o.isEditor ? `/v1/editor-origin?${q}` : `/v1/tab-origin?${q}&tab=${encodeURIComponent(o.tabId)}`;
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  if (o.token !== "") headers.Authorization = `Bearer ${o.token}`;
  let env: Envelope<{ origin?: string; bootstrap_url?: string; reason?: string; default_pool?: boolean }>;
  try {
    const resp = await fetch(url, { method: "POST", headers, body: "{}", cache: "no-store" });
    env = await resp.json();
  } catch {
    return none;
  }
  if (env?.error?.code === "port_pool_full") return { ...none, notice: poolFullNotice(o.isEditor, env.data?.reason === "web_served") };
  const origin = env?.data?.origin;
  const boot = env?.data?.bootstrap_url;
  if (env?.error != null || !origin || !boot) return none;
  // A default pool's port (#8944) was never exposed on purpose: unreachable, the
  // tab stays on the mirror as it did before that pool, with nothing to fix.
  if (!(await (o.reachable ?? editorOriginReachable)(origin, o.fresh))) {
    if (!env.data?.default_pool) return { ...none, notice: unreachableNotice(origin, o.isEditor) };
    defaultPoolUnreachable = true;
    return none;
  }
  if (o.isEditor) return { src: boot, open: origin, notice: null };
  return { src: `${boot}&next=${encodeURIComponent(targetPath(o.target))}`, open: "", notice: null };
}

const DISMISSED_KEY = "af.tabNotices.dismissed";

function dismissed(): string[] {
  try {
    const v = JSON.parse(localStorage.getItem(DISMISSED_KEY) ?? "[]");
    return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
  } catch {
    return [];
  }
}

/** Whether the user dismissed `kind` for this tab. */
export function isDismissed(kind: TabNotice["kind"], tabId: string): boolean {
  return dismissed().includes(`${kind}:${tabId}`);
}

function remember(kind: TabNotice["kind"], tabId: string): void {
  const key = `${kind}:${tabId}`;
  const list = dismissed().filter((k) => k !== key);
  list.push(key);
  try {
    // Bounded: tab ids are never reused, so old entries only cost space.
    localStorage.setItem(DISMISSED_KEY, JSON.stringify(list.slice(-200)));
  } catch {
    // Storage full or blocked: the notice may come back on the next load.
  }
}

/** Shows `notice` in the pane's notice slot, unless the user dismissed it for
 *  this tab. A static notice: it says its piece and stays until dismissed or
 *  replaced. */
export function showNotice(slot: HTMLElement, notice: TabNotice | null, tabId: string): void {
  if (notice === null || isDismissed(notice.kind, tabId)) {
    if (notice === null) {
      slot.replaceChildren();
      slot.hidden = true;
    }
    return;
  }
  const box = document.createElement("div");
  box.className = "af-webpane-notice";
  box.setAttribute("role", "status");
  box.dataset.kind = notice.kind;
  const text = document.createElement("p");
  text.textContent = notice.text;
  box.append(text);
  for (const cmd of notice.commands) {
    const code = document.createElement("code");
    code.textContent = cmd;
    box.append(code);
  }
  const close = document.createElement("button");
  close.type = "button";
  close.className = "af-ghost af-webpane-notice-dismiss";
  close.textContent = "Dismiss";
  close.addEventListener("click", (e) => {
    e.stopPropagation();
    remember(notice.kind, tabId);
    slot.replaceChildren();
    slot.hidden = true;
  });
  box.append(close);
  slot.replaceChildren(box);
  slot.hidden = false;
}

// --- the preview listener's *.localhost origins (#1856), kept out of the shell
// so the shell bundle stays within its budget (#8816) ---------------------------

/**
 * Asks the daemon for a web tab's own PREVIEW ORIGIN (#1856 step 3b), or "" when
 * there is none.
 *
 * A per-tab preview origin is `http://af<label>.localhost:<preview_port>`, where the
 * tab's dev server owns the origin ROOT — so the app's ABSOLUTE-path assets resolve
 * (the thing the `/v1/webtab/` mirror structurally cannot do, #1811) and each tab is
 * a genuinely distinct origin, which is what makes a cross-tab read impossible: the
 * preview listener answers no `Access-Control-Allow-Origin`, ever.
 *
 * The origin IS the credential. Its host label is an unguessable per-tab HMAC the
 * preview listener verifies, so this endpoint — behind the daemon bearer on the
 * CONTROL origin — is the only way to obtain one. Nothing is appended to the src to
 * authenticate it, and deliberately so: the per-tab origin is cross-site with the
 * SPA, and a cross-site frame's cookies are exactly what a browser may decline to
 * send.
 *
 * "" is the everyday answer, not an error: `preview_listen_addr` is empty by default,
 * so unless an operator opted in there is no preview listener, and the caller keeps
 * the same-origin sandboxed mirror. A transport/auth failure returns "" too — this is
 * an ENHANCEMENT path that degrades to the mirror, so a failure here must never cost
 * the user their preview.
 */
export async function fetchPreviewOrigin(sessionId: string, tabId: string, token: string): Promise<string> {
  const url = `/v1/preview-auth?session=${encodeURIComponent(sessionId)}&tab=${encodeURIComponent(tabId)}`;
  const headers: Record<string, string> = {};
  if (token !== "") {
    headers.Authorization = `Bearer ${token}`;
  }
  try {
    const resp = await fetch(url, { method: "GET", headers, cache: "no-store" });
    if (!resp.ok) {
      return "";
    }
    const env = (await resp.json()) as Envelope<{ origin?: string }>;
    if (env?.error != null) {
      return "";
    }
    return env?.data?.origin ?? "";
  } catch {
    return "";
  }
}

/** The reserved hostname the daemon answers on the preview port with a tiny page
 *  that posts back to its parent. Mirrors daemon/preview_origin.go
 *  previewProbeLabel/previewProbeMessage. */
const PREVIEW_PROBE_HOST = "afprobe.localhost";
export const PREVIEW_PROBE_MESSAGE = "af-preview-origin-ok";
export const EDITOR_PROBE_MESSAGE = "af-editor-origin-ok";
const EDITOR_PROBE_PATH = "/_af/editor-probe";

/** How long to wait for the probe frame to report. */
const PREVIEW_PROBE_MS = 2500;

/** Memoized per preview PORT, not per tab: reachability is a property of the port
 *  and the browser, identical for every tab on it, so one probe answers for the
 *  whole page. Keyed on the port so a `preview_listen_addr` change (applied live,
 *  #2480) is re-probed rather than inheriting the old answer. */
const previewReachable = new Map<string, Promise<boolean>>();

/** Whether THIS BROWSER can actually reach the preview port behind `origin`
 *  (#1856 step 3b) — the only question that decides whether a per-tab origin is
 *  usable, and one no server-side signal can answer.
 *
 *  The daemon cannot distinguish a same-machine browser from one at the far end of
 *  `ssh -L 8443:127.0.0.1:8443 remote`: both arrive on loopback and both see a
 *  loopback `location`, yet only the first can reach the preview port (the tunnel
 *  usually forwards 8443 alone). Guessing costs the user a working preview. The
 *  same probe covers Safari, which does not resolve *.localhost at all, without
 *  sniffing a user agent — and it correctly says YES when someone HAS forwarded the
 *  preview port too.
 *
 *  It is a FRAMED probe rather than a fetch because the SPA's CSP is
 *  `default-src 'self'`: every fetch/XHR/WebSocket to another origin is blocked,
 *  while `frame-src ... http:` is already permissive for web tabs. The frame is
 *  sandboxed to scripts only (an opaque origin, no same-origin grant), the daemon's
 *  page posts one fixed secret-free string, and the message is accepted only from
 *  the exact frame this created — so nothing else on the page can forge a yes.
 *
 *  Fails CLOSED: any timeout, error, or unexpected sender leaves the pane on the
 *  same-origin mirror, which needs no extra origin.
 *
 *  `fresh` is the user-initiated ↻ / Retry path (threaded from `load(true)` the same
 *  way it nulls `previewSrcOnce`): it bypasses the cache and re-probes this port. See
 *  the cache note below for why a cached `true` cannot be trusted across that gesture. */
export function previewOriginReachable(origin: string, fresh = false): Promise<boolean> {
  let port: string;
  try {
    port = new URL(origin).port;
  } catch {
    return Promise.resolve(false);
  }
  return framedReachable(port, `http://${PREVIEW_PROBE_HOST}:${port}/`, PREVIEW_PROBE_MESSAGE, fresh);
}

/** Whether THIS BROWSER can reach a W5.2 editor-port origin (#6002). Same framed
 *  probe and fail-closed contract as `previewOriginReachable`, against the editor
 *  listener's own probe page; keyed on the full origin (scheme+host+port), since
 *  that listener sits on the front-door host and may be https. */
export function editorOriginReachable(origin: string, fresh = false): Promise<boolean> {
  let key: string;
  try {
    key = "editor:" + new URL(origin).origin;
  } catch {
    return Promise.resolve(false);
  }
  // allow-same-origin: the probe page is the daemon's own, on an origin separate
  // from the web UI, and it must round-trip a cookie the way the tab's own frame
  // will (#8819), which an opaque-origin frame cannot.
  return framedReachable(key, new URL(EDITOR_PROBE_PATH, origin).href, EDITOR_PROBE_MESSAGE, fresh, "allow-scripts allow-same-origin");
}

function framedReachable(port: string, probeSrc: string, probeMessage: string, fresh: boolean, sandbox = "allow-scripts"): Promise<boolean> {
  if (fresh) {
    previewReachable.delete(port);
  } else {
    const cached = previewReachable.get(port);
    if (cached !== undefined) {
      return cached;
    }
  }
  // Only a SUCCESS is cached; a failure is evicted below so the next ↻ re-probes.
  // A cached false is sticky in the worst way: the everyday causes are transient —
  // the operator has not forwarded the port yet, the listener is mid-rebind, the
  // hidden frame timed out once under load — and every one of them resolves without
  // the page reloading. Retry already clears the per-pane origin and re-fetches
  // /v1/preview-auth, so a remembered "unreachable" would silently pin the pane to
  // the mirror until a full SPA reload, which is the one thing the user has no reason
  // to think of doing.
  // Keyed on the PORT, so a listener that moved is a different key and gets its own
  // probe; only a listener that came back on the SAME port reuses this answer, which
  // is the case where the answer is still true.
  const probe = new Promise<boolean>((resolve) => {
    const frame = document.createElement("iframe");
    frame.setAttribute("sandbox", sandbox);
    frame.setAttribute("referrerpolicy", "no-referrer");
    frame.setAttribute("aria-hidden", "true");
    frame.style.display = "none";
    let done = false;
    const finish = (ok: boolean): void => {
      if (done) {
        return;
      }
      done = true;
      window.clearTimeout(timer);
      window.removeEventListener("message", onMessage);
      frame.remove();
      if (!ok && previewReachable.get(port) === probe) {
        previewReachable.delete(port);
      }
      resolve(ok);
    };
    const onMessage = (e: MessageEvent): void => {
      // Only the frame we just created may answer, and only with the fixed string.
      if (e.source === frame.contentWindow && e.data === probeMessage) {
        finish(true);
      }
    };
    const timer = window.setTimeout(() => finish(false), PREVIEW_PROBE_MS);
    window.addEventListener("message", onMessage);
    // No `load` handler: a browser that cannot resolve the name still fires load on
    // its own error page, so the POSTED MESSAGE is the only trustworthy signal.
    frame.src = probeSrc;
    document.body.appendChild(frame);
  });
  previewReachable.set(port, probe);
  return probe;
}


/** What ownOrigin decided. */
export interface OwnOrigin extends PortOriginResult {
  /** Whether src is a single-use pool bootstrap, which must be re-asked on every
   *  load rather than replayed. */
  bootstrap: boolean;
}

/** Which origin of its own a proxied tab gets: the preview listener's *.localhost
 *  one when this browser is on the daemon's machine and can reach it; otherwise a
 *  port of network.tab_origin_ports, or of the default pool (#8944). src "" keeps
 *  the mirror. */
export async function ownOrigin(o: Omit<PortOriginOptions, "reachable"> & { sameMachine: boolean }): Promise<OwnOrigin> {
  if (o.sameMachine) {
    const origin = await fetchPreviewOrigin(o.sessionId, o.tabId, o.token);
    // The daemon says a per-tab origin EXISTS; only the browser can say whether it
    // is REACHABLE from here. Under `ssh -L 8443:127.0.0.1:8443 remote` this page's
    // location is loopback while the preview port is on the far end and
    // unforwarded, and Safari does not resolve *.localhost at all.
    if (origin !== "" && (await previewOriginReachable(origin, o.fresh))) {
      const src = previewOriginSrc(origin, o.target);
      return { src, open: src, notice: null, bootstrap: false };
    }
  }
  const r = await portOrigin(o);
  return { ...r, bootstrap: r.src !== "" };
}
