// The split-pane view (feat(web): drag-and-drop split tabs) — the imperative half of
// the per-instance split layout, the way terminal.ts is the imperative half of the
// single attach terminal it generalizes. It owns:
//
//   - a per-instance layout TREE (layout.ts): which tabs are shown, split how, at
//     what ratios. The default is a single leaf, so a session that is never split
//     renders exactly like the pre-split single terminal.
//   - one live AttachTerminal PER LEAF: multiple concurrent xterms, each with its own
//     WS to /v1/sessions/{id}/stream?tab=<idx>, each self-healing + fit/resizing
//     independently. The daemon's ptyBroker already supports N concurrent
//     subscribers, so this is purely a client-side layout feature.
//   - drag-and-drop splitting: dropping a tab (dragged from the tab bar) on a pane's
//     edge splits in that direction with the dragged tab in the new pane; dropping on
//     the center replaces the pane's tab. Drop zones are shown on dragover. Dropping a
//     pane's OWN tab on its edge is the one exception: the dragged tab stays put and
//     the new half opens a DIFFERENT tab (companionTab), because one tab cannot fill
//     both halves — see the drop handler (#1901).
//   - a draggable divider per split to resize (persists the ratio), a × to close a
//     pane (collapsing its split so the sibling fills), and click-to-focus.
//
// Focus is per-pane and feeds the #1694 nav model: the FOCUSED pane owns the keyboard
// (its status shows in the pane header, keys go to it), and index.ts wires an Alt+j/k
// cycle + Alt+w close through here. Retained layouts are kept per session in memory,
// so switching instances shows each instance's own split; the live terminals exist
// only for the currently-shown instance (rebuilt from the retained tree on return),
// mirroring how the single terminal was disposed+rebuilt on every selection change.

import { paneChrome } from "./components.js";
import { voiceInput, type VoiceTarget } from "./voice-input.js";

import {
  closeLeaf,
  companionTab,
  type DragPayload,
  type TabDropResult,
  type Edge,
  findLeaf,
  findSplitById,
  fitToSize,
  focusSuccessorAfterDrop,
  invisiblePaneCount,
  type LayoutNode,
  type LeafNode,
  leafCount,
  leaves,
  minSubtreeSize,
  PANE_DIVIDER_PX,
  PANE_MIN_HEIGHT_PX,
  PANE_MIN_WIDTH_PX,
  remapByIdentity,
  replaceTab,
  resolveDragTab,
  sameLayout,
  sameTabs,
  setRatio,
  siblingSubtreeOf,
  singleLeaf,
  synthIdentities,
  type SplitNode,
  splitLeaf,
  TAB_DND_MIME,
  tabsRebound,
  validate,
} from "./layout.js";
import { fetchEditorPortOrigin, fetchPreviewOrigin, pauseStatusPoll, probeWebTab } from "./api.js";
import type { HoldAction } from "./delivery_hold.js";
import { isProposalView, placeNewDocsTabs, rebindTab, showTab } from "./docs_autosplit.js";
import { mountDocsTab } from "./docs_tab.js";
import { icon } from "./icon.js";
// isLoopbackWebUrl is deliberately NOT imported any more: #1817 folded that test into
// iframeIsProxied, which also answers it for a vscode tab (always proxied, and with no
// target to classify). Calling it directly here would re-fork the question.
import {
  cacheBustedWebSrc,
  canUsePreviewOrigin,
  iframeIdentity,
  iframeIsProxied,
  iframeRoute,
  blockedWebTargetMessage,
  type IframeSpec,
  nextReloadNonce,
  paneAddressUsesOrdinal,
  previewOriginSrc,
  webProxyPath,
  webSandbox,
} from "./tabaddr.js";
import { tabIcon, tabLabel } from "./tablabel.js";
import { sessionStreamEndpoint } from "./stream_endpoint.js";
import { AttachTerminal, type TerminalStatus } from "./terminal.js";
import { currentXtermTheme } from "./theme.js";
import { TabKind } from "./types.js";
import { isPhone } from "./phone.js";

/** How close (as a fraction of the pane) to an edge the pointer must be for the drop
 *  to split rather than replace — the outer 30% band on each side is an edge zone. */
const EDGE_BAND = 0.3;

export interface SplitCallbacks {
  /** The FOCUSED pane's connection state, for the pane-header status line. */
  onStatus(status: TerminalStatus, retryAt?: number): void;
  /** Real DOM focus of any pane's terminal, for the nav-vs-terminal mode (#1693):
   *  true when a pane's xterm gains the keyboard, false when focus leaves every pane. */
  onFocusChange(focused: boolean): void;
  /** The layout mirror the store keeps for the tab bar: which tab the focused pane
   *  shows (activeTab), which tabs are shown across all panes, and the pane count.
   *  Fired only on a real change, so it can safely write the store without looping. */
  onLayout(info: { focusedTab: number; shownTabs: number[]; openTabs: number[]; paneCount: number }): void;
}

/** One live pane: its persistent DOM (reused across tree re-renders so the xterm is
 *  never torn down by a sibling's split) and the terminal bound to its current tab. */
interface Pane {
  leafId: string;
  container: HTMLElement;
  host: HTMLElement;
  label: HTMLElement;
  /** The decorative kind icon beside the label (#1813) — the same pair the tab bar
   *  draws, from the same two functions (tablabel.ts). */
  glyph: HTMLElement;
  overlay: HTMLElement;
  term: AttachTerminal | null;
  tab: number;
  // The tab IDENTITY this pane's terminal/iframe was actually built against. The
  // ordinal alone is not enough to tell whether a pane is still showing the tab it
  // was built for: a close+create elsewhere can swap a DIFFERENT tab into the same
  // index, leaving the pane attached to a dead tab_id (#1779). Reconcile compares
  // this against the current identity at pane.tab and rebuilds on a mismatch.
  identity: string;
  status: TerminalStatus;
  /** epoch ms of the next reconnect attempt while `status` is "reconnecting" (#6430) */
  retryAt?: number;
  // A web/iframe pane (TabKind.Web) has no AttachTerminal: it mounts an iframe in
  // `host` instead. webUrl is the target currently mounted (so reconcile can tell
  // a same-tab no-op from a target change), and webDispose tears down the iframe's
  // listeners/timers. Both null for a terminal pane.
  webUrl: string | null;
  webDispose: (() => void) | null;
  // Whether the mounted web pane is the ARCHIVED placeholder rather than a live
  // frame (#1809 follow-up). reconcile compares it against the session's current
  // archived state so an archive/restore that leaves the tab list untouched still
  // swaps the pane — without it, neither the target nor the tab index changes and
  // the rebuild guard would keep a live iframe on an archived session.
  webArchived: boolean;
  // Rebuild if a new snapshot changes the daemon proxy decision.
  iframeProxied?: boolean;
}

function el(tag: string, cls: string): HTMLElement {
  const node = document.createElement(tag);
  node.className = cls;
  return node;
}

/** The delay before an unresponsive DIRECT external frame reveals its fallback.
 *  Overridable via window.__afWebtabFallbackMs for deterministic tests. */
function webFallbackMs(): number {
  const override = (globalThis as { __afWebtabFallbackMs?: number }).__afWebtabFallbackMs;
  return typeof override === "number" ? override : 2500;
}

/** The reserved hostname the daemon answers on the preview port with a tiny page
 *  that posts back to its parent. Mirrors daemon/preview_origin.go
 *  previewProbeLabel/previewProbeMessage. */
const PREVIEW_PROBE_HOST = "afprobe.localhost";
export const PREVIEW_PROBE_MESSAGE = "af-preview-origin-ok";
export const EDITOR_PROBE_MESSAGE = "af-editor-origin-ok";
const EDITOR_PROBE_PATH = "/_af/editor-probe";

/** How long to wait for the probe frame to report. Overridable for tests. */
function previewProbeMs(): number {
  const override = (globalThis as { __afPreviewProbeMs?: number }).__afPreviewProbeMs;
  return typeof override === "number" ? override : 2500;
}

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
 *  same-origin mirror, which is the behavior every release before this one had.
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
  return framedReachable(key, new URL(EDITOR_PROBE_PATH, origin).href, EDITOR_PROBE_MESSAGE, fresh);
}

/** What the pane tells the user when the editor port cannot be reached and the
 *  same-origin mirror is used instead. */
export function editorOriginUnreachableMessage(origin: string): string {
  let port = "";
  try {
    port = new URL(origin).port;
  } catch {
    // fall through with an empty port
  }
  const which = port !== "" ? `port ${port}` : "the editor port";
  return `This editor's own address (${which}) is not reachable from this browser, so it is shown on the shared address instead. Expose ${which} the same way as the af port (for example \`tailscale serve --tcp=${port} tcp://127.0.0.1:${port}\`).`;
}

function framedReachable(port: string, probeSrc: string, probeMessage: string, fresh: boolean): Promise<boolean> {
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
    frame.setAttribute("sandbox", "allow-scripts");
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
    const timer = window.setTimeout(() => finish(false), previewProbeMs());
    window.addEventListener("message", onMessage);
    // No `load` handler: a browser that cannot resolve the name still fires load on
    // its own error page, so the POSTED MESSAGE is the only trustworthy signal.
    frame.src = probeSrc;
    document.body.appendChild(frame);
  });
  previewReachable.set(port, probe);
  return probe;
}

/** A retained layout, plus the tab identities its leaf ordinals were bound against.
 *
 *  The two are inseparable, which is why they are one record. A leaf holds an
 *  ORDINAL, and an ordinal only names a tab RELATIVE to the identity list current
 *  when it was bound. Retaining the tree alone leaves a value that silently decays:
 *  once that session's roster shifts, every ordinal in it points somewhere new.
 *  The shown session was already remapped on each setSession (#1779), but a session
 *  the user isn't looking at had no such path — and #1815 made an out-of-band close
 *  reach the client live, so its retained panes could be rebound to a neighbouring
 *  tab on return (post-merge Codex finding). Keeping the ids with the tree makes
 *  "remap before you read it" checkable rather than remembered. */
interface RetainedLayout {
  tree: LayoutNode;
  ids: string[];
}

/** The host[:port] of a web-tab target ("localhost:3300"), for the dead-server
 *  message (#1813) — the part a developer acts on. Falls back to the raw target if
 *  it does not parse; the daemon normalizes every URL it stores, so that cannot
 *  reach here, but an error message is the wrong place to throw. */
function hostLabel(target: string): string {
  try {
    return new URL(target).host;
  } catch {
    return target;
  }
}

/**
 * The fallback line for a failed web-tab probe, attributed to the hop that failed
 * (#3239). "dead" means the probe got through and nothing usable answered behind the
 * daemon, so the copy names the dev server. "unreachable" means the browser never
 * reached the daemon, which observed nothing about the dev server — so the copy names
 * the daemon and leaves the dev server out of it.
 */
export function probeFallbackMsg(health: "dead" | "unreachable", host: string): string {
  return health === "unreachable"
    ? `Could not reach the daemon to check ${host}.`
    : `No dev server is answering at ${host} yet.`;
}

export class SplitView {
  // Retained layout per session id (in-memory; a nice-to-have to persist across
  // reload is out of scope for v1). Keyed by the stable session id.
  private readonly trees = new Map<string, RetainedLayout>();
  private readonly panes = new Map<string, Pane>();

  private sessionId: string | null = null;
  private token: string | null = null;
  private tabCount = 1;
  // The instance's ordered tab identities (ui.tabIdentity), kept current on every
  // store update. A drop compares its drag-time snapshot against this to detect a
  // mid-drag tab-set change (concurrent close/create/reorder) and cancel.
  private tabIds: string[] = [];
  // The REAL daemon tab ids ("" where a tab has none), parallel to tabIds. Kept
  // apart from the identity list because only these may cross the wire as a
  // ?tab_id= or be trusted as a collision-proof identity (#1779) — see ui.tabRealId.
  private tabRealIds: string[] = [];
  // Per-tab-index iframe target for web tabs (TabKind.Web); undefined for a
  // terminal tab. Parallel to the tab list, refreshed on every setSession, so
  // reconcile can mount an iframe for a web leaf without extra plumbing.
  private tabTargets: (string | undefined)[] = [];
  private tabWebProxied: (boolean | undefined)[] = [];
  // The kind of each tab, parallel to tabIds — kept because the tab identity is now
  // the opaque stable id (#1738), which no longer encodes the kind the way the old
  // "kind:name" identity did. webTargetAt reads it to tell a web/iframe tab from a
  // terminal one.
  private tabKinds: number[] = [];
  // Each tab's NAME, parallel to tabIds — what the pane headers render (with the
  // kind, through tablabel.ts). Before #1813 the panes had no access to this at all
  // and drew a positional "Tab N" instead: an ordinal that says nothing when several
  // panes are open, which is the only time a pane header is read.
  private tabNames: string[] = [];
  // Whether the shown session is archived (#1809 follow-up). An archived session is
  // inert: the daemon refuses to proxy its preserved web tab, so the pane renders an
  // archived placeholder instead of a frame that could only fail — or, worse, could
  // proxy a stale loopback port that now hosts something else.
  private archived = false;
  private tree: LayoutNode | null = null;
  private focusedId: string | null = null;

  // The tree the CURRENT split DOM was built from, so reconcile can tell a real
  // layout change from a resync that left the layout alone (#1815 scroll fix).
  //
  // Re-inserting a pane's container — even the very same element, into the very
  // same parent — detaches it, and the browser drops the scroll offset of every
  // scrollable descendant on detach. xterm keeps its own scroll position (ydisp)
  // but its .xterm-viewport silently rewinds to 0, and a viewport pinned at the
  // top emits no scroll event, so wheel-up goes dead until the next chunk of
  // output resyncs it — i.e. exactly while a quiet pane is being read.
  //
  // Compared with sameLayout, NOT by reference: a fresh root does not imply a
  // changed layout. setRatio rebuilds every SplitNode it walks, so persisting a
  // divider drag produces a new root for a layout already on screen, and a
  // reference check would rebuild on the next resync — the same rewind, one
  // gesture later. The stale nodes the live dividers still capture are harmless
  // because buildDivider re-resolves its split from the CURRENT tree on each
  // pointerdown (findSplitById), so the in-place ratio write lands on the live
  // node — and onUp aliases builtTree back to the post-setRatio tree, keeping
  // sameLayout closed across consecutive drags. Without that, a second drag would
  // mutate only the stale captured node, diverging builtTree from tree mid-gesture
  // and flipping the very gate this field exists to guard (#6555).
  private builtTree: LayoutNode | null = null;

  // The tree after the pane-minimum fit (#6429): the layout the DOM is asked to
  // show, equal to `tree` minus whichever leaves the host cannot give
  // PANE_MIN_WIDTH_PX/PANE_MIN_HEIGHT_PX. `tree` itself is untouched — the
  // hidden panes keep their terminals and come back the moment the host grows,
  // the same way the TUI keeps its pane bindings across a "too narrow" span.
  // null until the first fit, in which case the full tree is the display one.
  private displayTree: LayoutNode | null = null;

  // The ".af-split-narrow" notice shown while the fit hides panes — the visible,
  // deliberate half of the degradation. Created lazily on the first hide.
  private narrowEl: HTMLElement | null = null;

  // The root element the current DOM was built from — the element buildNode
  // returned for this.tree's root. syncFitHidden walks it in parallel with the
  // tree to hide/show nodes in place (#6555).
  private builtRootEl: HTMLElement | null = null;

  // One ResizeObserver-detected host resize is one refit, however many entries
  // the observer batches.
  private refitQueued = false;

  // Set when focusPane lands on a leaf the fit hid: the queued reconcile
  // un-hides it, and the keyboard handoff (refocus) must happen AFTER that,
  // not at the call site — pane.term.focus() on a display:none container
  // silently no-ops, leaving the highlight and the keyboard on different
  // panes (#6562). Consumed by the refit's run().
  private pendingRefocus = false;

  // Counts explicit layout/focus mutations, for the stale-async guard — see
  // layoutGeneration(), which is the documented contract.
  private layoutGen = 0;

  // Debounces the "focus left every pane" report so a click that moves focus A→B
  // (blur A, then focus B) doesn't flap the nav mode through rail and back.
  private blurTimer: number | null = null;

  // Whether one of this view's panes currently holds the keyboard in its xterm
  // textarea — the DOM-focus half of the #1693 nav/terminal model, mirrored here so
  // reconcile() can tell whether a focused-pane rebuild happened while the operator
  // was keyboard-attached (store.focus="terminal"). Maintained alongside the
  // onFocusChange echoes in onPaneFocus: set true when any pane's textarea gains
  // focus, false when the debounced-blur corrector finds focus left every pane.
  // Teardown resets it: a disposed terminal suppresses its own blur (terminal.ts
  // sets stopped before xterm tears the textarea down), so the callback alone would
  // leave it stale-true across a session switch and arm a spurious refocus.
  private termHoldsFocus = false;

  // The session and leaf whose terminal held the keyboard when a deselect tore
  // the view down — the only memory that the keyboard was interrupted rather
  // than deliberately detached, since the disposed terminal's suppressed blur
  // never reaches onPaneFocus. The different-session branch consumes it: when
  // the SAME session is re-shown right after (its row flapped unopenable
  // mid-op and came back — a fenced row can still deselect for an op's
  // duration: the live-session restore #8053 kept bound is out, but an
  // unreachable or swap-owned row's restore, a respawn, or a teardown gap
  // still is), the rebuilt pane gets the keyboard back instead of leaving
  // it silently on document.body while store.focus still reads "terminal"
  // (#8053). Null when the deselected view had no terminal attached — a
  // detached (rail-mode) operator is never re-attached.
  private interruptedTermFocus: { sessionId: string; leafId: string | null } | null = null;

  // Last values reported via onLayout, so a no-op reconcile never re-fires it (which
  // would re-enter the store→rerender→setSession loop).
  private lastFocusedTab = -1;
  private lastShown = "";
  private lastPaneCount = 0;

  // The tabs this session's focus has passed through, most-recent FIRST, as stable
  // daemon ids — what a self-split prefers to open in its new half (#1901), so the
  // pane you get back is the tab you were last on rather than an arbitrary neighbour.
  //
  // By id, never ordinal: the roster shifts underneath (#1779), so an ordinal
  // remembered across a close would name a different tab by the time it is read — the
  // misroute the stable id exists to prevent. A tab with no daemon id simply never
  // enters the list; the next-in-order fallback still covers it.
  private tabMru: string[] = [];
  // The stable id of the tab lastFocusedTab named WHEN IT WAS RECORDED. Resolving that
  // ordinal later would ask the current roster about a past position and get the wrong
  // tab, so the id is captured at the same moment as the ordinal.
  private lastFocusedTabId = "";

  // Docs tabs already auto-split once this page load, keyed by session and tab
  // identity, so a split the user closes is not put back.
  private readonly docsPlaced = new Set<string>();
  // The divider ratio of each session's proposal view, so the view comes back as
  // the user left it.
  private readonly proposalRatios = new Map<string, number>();

  constructor(
    private readonly host: HTMLElement,
    private readonly cb: SplitCallbacks,
    private readonly narrow: () => boolean = isPhone,
  ) {
    // A host resize is the only fit input that never arrives through a commit or
    // a session update — the window shrinking under a fixed layout is exactly
    // the #6429 sliver case. The guard is for the node unit tests, which stage a
    // host-less SplitView and never drive reconcile(). The observer watches only
    // the host box, and the fit mutates children, never the host, so the
    // callback cannot retrigger itself.
    if (this.host && typeof ResizeObserver === "function") {
      new ResizeObserver(() => this.scheduleRefit()).observe(this.host);
    }
  }

  /**
   * Shows `sessionId`'s layout, building/rebuilding terminals as needed. Called on
   * every selection/tab change: a NEW session rebuilds from its retained tree (or a
   * fresh single leaf bound to `initialTab`); the SAME session only re-validates the
   * tree against the current tab list (a tab closed elsewhere). Cheap on a no-op.
   */
  setSession(
    sessionId: string | null,
    token: string | null,
    tabIds: string[],
    initialTab: number,
    tabTargets: (string | undefined)[] = [],
    tabKinds: number[] = [],
    tabRealIds: string[] = [],
    archived = false,
    tabNames: string[] = [],
    tabWebProxied: (boolean | undefined)[] = [],
  ): void {
    this.token = token;
    // Snapshot what the panes are currently bound to BEFORE overwriting it, so the
    // same-session branch can tell an identity change from a no-op (#1779).
    const prevIds = this.tabIds;
    const prevKinds = this.tabKinds;
    const prevTargets = this.tabTargets;
    const prevWebProxied = this.tabWebProxied;
    const prevNames = this.tabNames;
    this.tabIds = tabIds;
    this.tabRealIds = tabRealIds;
    this.tabTargets = tabTargets;
    this.tabWebProxied = tabWebProxied;
    this.tabKinds = tabKinds;
    this.tabNames = tabNames;
    // An archive/restore of the SHOWN session must re-render its web panes even when
    // the tab list is identical (#1809 follow-up) — archiving a session whose only
    // extra tab is a web tab leaves the count untouched, so the same-session path
    // below would otherwise see an unchanged tree and skip the swap.
    const archivedChanged = archived !== this.archived;
    this.archived = archived;
    const tabCount = tabIds.length > 0 ? tabIds.length : 1;
    const nextSynth = synthIdentities(tabKinds, tabNames);
    if (sessionId === null || token === null) {
      // A disposed terminal's blur is suppressed, so the deselect never reports
      // that the keyboard was interrupted — record it here, BEFORE teardown
      // clears the mirror, so re-showing the same session can hand it back.
      this.captureInterruptedTermFocus();
      this.teardown();
      this.sessionId = null;
      this.tree = null;
      // Deselect is a session boundary too: the history belongs to the session being
      // left, so it must not survive to the next selection (which may not go through
      // the different-session branch first). report() then reinitializes from the empty
      // tree — lastFocusedTabId back to "".
      this.forgetFocusHistory();
      this.report();
      return;
    }
    if (sessionId === this.sessionId) {
      // Same session: reconcile the retained tree against a possibly-changed tab list.
      this.tabCount = tabCount;
      const before = this.tree;
      // Move each leaf to wherever ITS tab now sits BEFORE anything reads the tree
      // (#1779). A leaf holds an ordinal, but the pane holds a TAB; once the list
      // shifts, reconciling from the stale ordinal would rebind the pane to whatever
      // tab took that slot — the misroute this whole change exists to close. A pane
      // whose tab merely MOVED then finds its identity already matching and is left
      // streaming untouched; only a genuinely replaced tab rebuilds.
      const settled = remapByIdentity(this.tree ?? singleLeaf(initialTab), prevIds, tabIds, nextSynth);
      this.tree = this.placeDocs(sessionId, validate(settled, tabCount), tabIds, tabKinds);
      // Always re-retain: `ids` must track the roster even when the remap left the
      // tree identical, or the record would claim ordinals were bound against a list
      // that has since moved on — the decay the record exists to prevent.
      this.retain(sessionId, this.tree, tabIds);
      // Reconcile on a changed tab IDENTITY, not just a changed tree (#1779) — see
      // tabsRebound. reconcile() is a no-op per pane whose identity still matches,
      // so an unrelated snapshot still costs nothing. An archive/restore flip (#1809)
      // is a third trigger: it changes what a web pane may RENDER without touching
      // any identity, so neither the tree nor tabsRebound would catch it.
      const rebound = tabsRebound(prevIds, prevKinds, prevTargets, tabIds, tabKinds, tabTargets);
      // A RENAME (#1813) is the fourth trigger, and it is its own case for the same
      // reason the archive flip is: it changes what a pane RENDERS while touching
      // nothing any other check looks at. The tree is identical, no identity or
      // target moved, so both `before !== this.tree` and tabsRebound say "nothing to
      // do" — and the header would keep the old name until something unrelated
      // happened to force a reconcile. Reconciling here is cheap and rebuilds
      // nothing: every pane's identity still matches, so the pass falls through to
      // the label refresh at the end and stops.
      const renamed = !sameTabs(prevNames, tabNames);
      const proxyChanged = tabWebProxied.some((value, idx) => value !== prevWebProxied[idx]) ||
        prevWebProxied.length !== tabWebProxied.length;
      if (before !== this.tree || rebound || archivedChanged || renamed || proxyChanged) {
        this.reconcile();
        this.report();
      }
      return;
    }
    // A different session: drop the old session's live terminals (its tree stays
    // retained) and build the new one's.
    this.teardown();
    // The focus history describes the session being LEFT: its ids name that session's
    // tabs, so carrying them over would have the new session's first self-split prefer
    // a tab that isn't its own (preferredTabs would resolve them against the wrong
    // roster). "Previously focused" is scoped to the session, so it starts empty here.
    this.forgetFocusHistory();
    this.sessionId = sessionId;
    this.tabCount = tabCount;
    // Remap the retained tree onto the CURRENT roster before validating it. Its
    // ordinals were bound against the tab list as it stood when the user last looked
    // at this session; anything that changed the roster since (an agent's tab-create,
    // another window's close — now delivered live by #1815) moved the tabs out from
    // under them. validate() alone only clamps a too-high ordinal, so a pane would
    // come back bound to whatever tab slid into its slot.
    this.tree = this.placeDocs(
      sessionId,
      validate(this.retainedTree(sessionId, tabIds, nextSynth) ?? singleLeaf(initialTab), tabCount),
      tabIds,
      tabKinds,
    );
    this.retain(sessionId, this.tree, tabIds);
    // Was this show the same session a deselect just interrupted mid-keystroke?
    // Consumed regardless, so a stale record can never arm a later show.
    const interrupted = this.takeInterruptedTermFocus(sessionId);
    // Focus the first pane of the newly shown session by default — or, when the
    // deselect interrupted THIS session while its terminal held the keyboard,
    // the pane the keyboard was actually in, so a multi-pane layout cannot
    // re-attach the operator to a sibling's PTY (#8053).
    this.focusedId = this.reselectFocusedLeaf(interrupted);
    this.reconcile();
    // A deselect interrupted THIS session mid-keystroke: its terminal held the
    // keyboard, the suppressed blur left DOM focus on document.body, and
    // store.focus still reads "terminal" — the same desync
    // reEngageFocusAfterRebuild closes for a same-session rebuild. Hand the
    // rebuilt pane the keyboard, but only while focus still sits where the
    // teardown parked it: an operator who moved it into a control during the
    // gap is not yanked back.
    if (interrupted && this.focusParkedOnBody()) {
      this.reEngageFocusedPane();
    }
    this.report();
  }

  /** The tab `sessionId` will actually be shown on once selected: the focused pane's
   *  tab for the session already on screen, the retained layout's first pane for one
   *  shown before (setSession focuses exactly that leaf), and 0 for a session never
   *  shown — it gets a fresh single leaf.
   *
   *  Selection asks this instead of asserting 0. Trees are RETAINED across session
   *  switches, so "reset activeTab to 0 on select" states something about a pane that
   *  already disagrees — and report(), the only writer of activeTab, dedups on the
   *  focused tab, so a re-entry that settles on the SAME index never corrects it. The
   *  bar then highlights Agent over a pane showing tab N, and the next close computes
   *  its shift from the stale 0 and yanks the pane to Agent (#1855). Reading the
   *  settled tab keeps the store's claim and the pane's binding the same statement. */
  settledTab(sessionId: string, tabIds: string[], nextSynth?: readonly string[]): number {
    if (sessionId === this.sessionId) {
      if (!this.tree || !this.focusedId) {
        return 0;
      }
      // The store can receive a reordered roster before setSession gets its turn in
      // rerender. Resolve the focused leaf against that incoming identity list now;
      // reading its old ordinal would briefly name a neighbour and make observers
      // mistake a roster repaint for a user focus change.
      const remapped = remapByIdentity(this.tree, this.tabIds, tabIds, nextSynth);
      return findLeaf(remapped, this.focusedId)?.tab ?? 0;
    }
    // Read the REMAPPED tree, exactly as setSession will: this answers "which tab will
    // that pane show once selected?", and the two must agree or the bar highlights one
    // tab while the pane binds another (#1855). Passing the same ids setSession gets is
    // what keeps the answers identical.
    const retained = this.retainedTree(sessionId, tabIds, nextSynth);
    return retained ? (leaves(retained)[0]?.tab ?? 0) : 0;
  }

  /** The retained tree for `sessionId`, remapped onto `tabIds` — the only supported
   *  way to read one. Returns null for a session never shown. */
  private retainedTree(sessionId: string, tabIds: string[], nextSynth?: readonly string[]): LayoutNode | null {
    const rec = this.trees.get(sessionId);
    if (!rec) {
      return null;
    }
    return remapByIdentity(rec.tree, rec.ids, tabIds, nextSynth);
  }

  private placeDocs(sessionId: string, tree: LayoutNode, tabIds: string[], tabKinds: number[]): LayoutNode {
    const key = (identity: string) => `${sessionId}\u0000${identity}`;
    return placeNewDocsTabs(tree, tabIds, tabKinds, this.docsPlaced, key, this.narrow());
  }

  /** Retains `tree` for `sessionId` together with the identities it is bound against. */
  private retain(sessionId: string, tree: LayoutNode, ids: string[]): void {
    this.trees.set(sessionId, { tree, ids });
  }

  /** Rebinds the FOCUSED pane to show `tab` (a 1-9 key or a tab-bar click on the
   *  focused pane). No-op without a focused pane. Does not steal DOM focus. */
  setFocusedTab(tab: number): void {
    if (this.showTab(tab)) {
      this.commit();
    }
  }

  /** setFocusedTab for the post-await apply of an awaited tab mutation
   *  (index.ts guardedTabRebind). The landing is identical — retain, reconcile,
   *  report — but it does NOT count toward layoutGeneration: that counter answers
   *  "did the user move the layout during my await?", and a gesture's own write
   *  landing is not the user moving anything. Counting it made every awaited
   *  mutation veto the next gesture pinned while it was in flight — a create
   *  issued while an earlier close was still settling refused its own rebind and
   *  left the pane on the old tab (#5061). The caller instead sequences
   *  overlapping awaited gestures by issue order, so a stale apply still refuses
   *  to clobber a NEWER one that already landed (rebindTargetAfterAwait). */
  setFocusedTabAwaited(tab: number): void {
    if (this.showTab(tab, true)) {
      this.land();
    }
  }

  /** Applies docs_autosplit's showTab rule to the tree and focus; false without a
   *  focused pane. */
  private showTab(tab: number, awaited = false): boolean {
    if (!this.tree || !this.focusedId) {
      return false;
    }
    const ratio = (this.sessionId && this.proposalRatios.get(this.sessionId)) || 0.5;
    // An awaited mutation's rebind is bookkeeping: it must not re-lay-out a view the tab already shows.
    const apply = awaited ? rebindTab : showTab;
    const prev = this.focusedId;
    const next = apply(this.tree, this.focusedId, tab, this.tabKinds, this.narrow(), ratio);
    this.tree = next.tree;
    this.focusedId = next.focus;
    // The focused pane's status becomes the header status. showTab re-points
    // focusedId directly — e.g. clicking an already-mounted Docs tab in a
    // proposal view keeps the tree but moves focus to the Docs leaf, and
    // reconcile is a no-op when the tree is unchanged, so the store would
    // otherwise keep the PREVIOUS pane's status (a stuck "reconnecting").
    // Publish only on a real focus move; the unchanged-tree path returns the
    // same focus and the awaited rebind's "already shows tab" branch does too.
    if (this.focusedId !== prev) {
      this.publishFocusedStatus();
    }
    return true;
  }

  /** Gives the keyboard to the focused pane's terminal (attach), returning whether
   *  a terminal actually took it. False means there was nothing to focus: a web or
   *  VS Code tab renders an iframe and carries no term (mountWebPane leaves
   *  pane.term null), as does an empty tree. Callers that put the app into
   *  "terminal" mode MUST honor a false return and fall back — see focusTerminal()
   *  in index.ts — or the app claims the keyboard is in a terminal that does not
   *  exist and swallows every rail key until Escape. */
  focus(): boolean {
    const pane = this.focusedId ? this.panes.get(this.focusedId) : null;
    if (!pane?.term) {
      return false;
    }
    pane.term.focus();
    return true;
  }

  /** Hands the keyboard to the focused pane, or takes it away from EVERY pane when
   *  that pane has no terminal to hand it to (a web/VS Code tab is an iframe).
   *
   *  The else-branch is load-bearing, and every internal "focus the pane we just moved
   *  to" site must go through here rather than calling focus() bare. Without it, focus()
   *  silently no-ops and the PREVIOUSLY focused pane's xterm keeps DOM focus: the header
   *  highlights the pane the user cycled TO while their keystrokes still reach the agent
   *  they cycled AWAY from — a silent wrong target, which is worse than the silent
   *  no-target focusTerminal() used to produce. blur() reports out through
   *  onFocusChange(false), which is how this class asks index.ts for rail mode: SplitView
   *  owns no store, so it cannot call focusRail() itself — the callback IS that path. */
  private refocus(): void {
    if (!this.focus()) {
      this.blur();
    }
  }

  /** The focused pane's terminal as a voice-input target; null for a web or VS
   *  Code pane, which has no terminal to type into. */
  focusedVoiceTarget(): VoiceTarget | null {
    return (this.focusedId ? this.panes.get(this.focusedId)?.term?.voiceTarget : null) ?? null;
  }

  /** Takes the keyboard away from every pane (back to rail nav). */
  blur(): void {
    // An explicit blur revokes a queued keyboard handoff (#6576): a detach,
    // view switch, or rail exit issued while a refit frame is still pending
    // must win over the deferred refocus — deferred focus never overrides a
    // later user choice.
    this.pendingRefocus = false;
    // The same for a pending flap resume (#8053): a Ctrl+] (or view switch)
    // issued during the deselected gap is an explicit detach, so the re-show
    // must not re-attach the terminal — DOM focus stays on document.body
    // through it, which focusParkedOnBody alone cannot tell from the flap.
    this.interruptedTermFocus = null;
    for (const pane of this.panes.values()) {
      pane.term?.blur();
    }
  }

  /** Re-applies the active xterm theme to every live pane (a theme toggle). New
   *  panes already pick it up via terminal.ts's currentXtermTheme(); this repaints
   *  the ones already open, including split panes. */
  applyTheme(): void {
    const theme = currentXtermTheme();
    for (const pane of this.panes.values()) {
      pane.term?.setTheme(theme);
    }
  }

  /** Refit every live terminal after app chrome changes the pane's usable surface.
   *  Web/VS Code leaves have no terminal and are intentionally inert. */
  refit(): void {
    for (const pane of this.panes.values()) {
      pane.term?.refit();
    }
  }

  /** Moves pane focus by `delta` (wrapping) and attaches the newly focused pane. */
  cyclePane(delta: 1 | -1): void {
    if (!this.tree) {
      return;
    }
    // Cycle the FULL tree, not just the visible leaves: a pane the fit hid
    // (#6429) is not gone — focusing it makes it the protected leaf, and the
    // next reconcile un-hides it (the same way the TUI restores a pane when
    // focus moves to it). Cycling only the visible set would strand focus on
    // narrow hosts, and on the phone-collapse layout it would break Alt+j/k
    // entirely — exactly one pane is ever mounted there.
    const ids = leaves(this.tree).map((l) => l.id);
    if (ids.length <= 1) {
      this.refocus();
      return;
    }
    const cur = this.focusedId ? ids.indexOf(this.focusedId) : -1;
    const next = ids[(cur + delta + ids.length) % ids.length];
    if (next) {
      this.focusPane(next);
      this.refocus();
    }
  }

  /** Closes the focused pane, collapsing its split. No-op when it is the only pane
   *  (a session always shows at least one terminal — close the TAB instead). */
  closeFocusedPane(): void {
    if (this.focusedId) {
      this.closePane(this.focusedId);
    }
  }

  /** Whether the layout currently has more than one pane. */
  isSplit(): boolean {
    return this.tree ? leafCount(this.tree) > 1 : false;
  }

  /** Tears down every live terminal, clears the host, AND drops the retained
   *  per-instance trees (logout). Keeping the trees across a logout would leave them
   *  pointing at torn-down panes, so a re-login would resurrect a stale split instead
   *  of the single-leaf default — so a fresh login starts clean. (Instance→instance
   *  switches never call this; they go through setSession, which keeps the trees.) */
  dispose(): void {
    this.teardown();
    this.trees.clear();
    this.sessionId = null;
    this.tree = null;
    // Logout forgets the interrupted-focus record too: a later login's re-show
    // of the same session is a fresh session switch, not a flap (#8053).
    this.interruptedTermFocus = null;
    // Reset the onLayout dedup trackers so the first select after a fresh login always
    // re-reports its (single-leaf) layout to the store.
    this.lastFocusedTab = -1;
    this.lastShown = "";
    this.lastPaneCount = 0;
    this.forgetFocusHistory();
  }

  /** How many EXPLICIT layout/focus mutations have been committed — a tab rebind
   *  (a 1-9 key or a tab-bar click), a drag-drop split, a pane close, or a change
   *  of WHICH PANE is focused (a click into another pane, Alt+j/k). Deliberately
   *  NOT bumped by setSession's roster reconcile, which only remaps each pane to
   *  follow its own tab and expresses no user intent.
   *
   *  That split is the point: an async caller which computes a tab index from a
   *  PRE-await snapshot (see index.ts closeSessionTab) captures this first and
   *  applies its result only if the value still matches. A slow close then can't
   *  clobber a tab the user selected while it was in flight — their newer intent
   *  wins — while the roster event that races the same close still passes the
   *  guard, because it bumps nothing.
   *
   *  Deliberately NOT bumped either by an awaited mutation's own apply
   *  (setFocusedTabAwaited): that landing IS the gesture's write, not newer intent
   *  formed during its await. Counting it made every awaited rebind veto the next
   *  one pinned while it was in flight — the close-then-create flake of #5061.
   *  Overlapping awaited gestures order among themselves on the caller's issue
   *  sequence instead (rebindTargetAfterAwait's rebindSeq/newestAppliedSeq).
   *
   *  Pane focus counts because the guarded write (setFocusedTab) targets the
   *  FOCUSED pane: an index computed against the pane that issued the close is
   *  meaningless once a different pane holds focus, and applying it there would
   *  rebind the pane the user just picked (post-merge Codex finding on #1815). */
  layoutGeneration(): number {
    return this.layoutGen;
  }

  // --- internal: mutation commit --------------------------------------------

  /** Persists the current tree for the session, re-renders, and reports the layout.
   *  Every explicit layout/focus mutation funnels through here, which is what makes
   *  it the one place to count them (see layoutGeneration). */
  private commit(): void {
    this.layoutGen++;
    this.land();
  }

  /** The landing write half of commit() — retain, reconcile, report — shared with
   *  setFocusedTabAwaited, whose landings must not count toward the generation:
   *  they are a gesture's own awaited write completing, not the user moving the
   *  layout (#5061). */
  private land(): void {
    if (this.sessionId && this.tree) {
      this.retain(this.sessionId, this.tree, this.tabIds);
    }
    this.reconcile();
    this.report();
  }

  private closePane(leafId: string): void {
    if (!this.tree) {
      return;
    }
    // The sibling subtree that closeLeaf will substitute into the freed space — read
    // on the tree BEFORE the close, since closeLeaf preserves the sibling's reference
    // as it collapses the parent. null only for a single-leaf tree, which closeLeaf
    // rejects as the un-closable last pane. Computed here so the focus re-point below
    // names the pane that GREW into the closed pane's region rather than the leftmost
    // leaf of the WHOLE tree — which, for a nested close inside a non-leftmost branch,
    // lives in an unrelated root branch and would intercept the keystrokes.
    const siblingSubtree = siblingSubtreeOf(this.tree, leafId);
    const next = closeLeaf(this.tree, leafId);
    if (next === null) {
      return; // the last pane can't be closed
    }
    this.tree = next;
    // Re-point focus if the closed pane held it: to the first leaf of the sibling
    // subtree that expanded to fill the closed pane's space. Falls back to the new
    // tree's first leaf only when no sibling exists (a single-leaf tree, which
    // closeLeaf already rejected above, so the fallback is defensive). The previous
    // leaves(this.tree)[0] formula picked the leftmost leaf of the whole tree; for a
    // nested close in a non-leftmost branch that is an unrelated pane, and
    // reconcile()'s validity guard (it only re-routes an INVALID focusedId) never
    // corrected it — so refocus() handed the keyboard to the wrong terminal.
    const heldFocus = this.focusedId === leafId;
    if (heldFocus) {
      const fallback = leaves(this.tree)[0]?.id ?? null;
      this.focusedId = (siblingSubtree ? leaves(siblingSubtree)[0]?.id : null) ?? fallback;
      // The focused pane's status becomes the header status. publishFocusedStatus
      // before commit(): the successor already has a live terminal that never
      // re-emits a status event, and the trailing refocus() cannot re-publish it
      // (focusPane early-returns because focusedId was just re-pointed), so
      // without this the store keeps the CLOSED pane's status (e.g. a stuck
      // "reconnecting" + stale retryAt).
      this.publishFocusedStatus();
    }
    this.commit();
    this.refocus();
    if (heldFocus && this.termHoldsFocus) {
      const focused = this.focusedId ? this.panes.get(this.focusedId) : null;
      if (!focused?.term) {
        this.cb.onFocusChange(false);
        this.termHoldsFocus = false;
      }
    }
  }

  // --- internal: reconcile tree → DOM + terminals ---------------------------

  private teardown(): void {
    for (const pane of this.panes.values()) {
      pane.term?.dispose();
      pane.webDispose?.();
    }
    this.panes.clear();
    this.host.replaceChildren();
    this.host.classList.remove("af-split-multi");
    this.focusedId = null;
    // Disposing a terminal suppresses its blur (terminal.ts sets stopped before xterm
    // tears the textarea down), so onPaneFocus never runs here — reset the DOM-focus
    // mirror ourselves, or it would stay stale-true into the next session's first
    // reconcile and trip spurious refocus in reEngageFocusAfterRebuild().
    this.termHoldsFocus = false;
    // The DOM is gone, so the next reconcile must build it whatever the tree says.
    this.builtTree = null;
    this.displayTree = null;
    this.builtRootEl = null;
    this.pendingRefocus = false;
  }

  /** Coalesces ResizeObserver entries into at most one refit per frame: the
   *  report follows so a resize that hid or restored panes updates the strip's
   *  shown-tabs mirror the same pass. */
  private scheduleRefit(): void {
    if (this.refitQueued) {
      return;
    }
    this.refitQueued = true;
    const run = (): void => {
      this.refitQueued = false;
      this.reconcile();
      this.report();
      // The keyboard handoff that could not land before the refit (#6562):
      // the focused pane is rendered now, so focus() can finally take.
      if (this.pendingRefocus) {
        this.pendingRefocus = false;
        this.refocus();
      }
    };
    if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(run);
    } else {
      setTimeout(run, 0);
    }
  }

  /** Applies the fit's hide/show state to the BUILT DOM in place (#6555). The
   *  wrappers always mirror the full retained tree, so a leaf the fit dropped is
   *  still mounted — it just gets display:none, and a split whose every leaf is
   *  hidden collapses whole, divider included. Nothing is detached or reparented:
   *  re-inserting an <iframe> would destroy its browsing context, so Web/VS Code
   *  panes keep their document across any number of refits. The DOM children of a
   *  split wrap are exactly [a, divider, b] — the shape buildNode appends — so the
   *  walk mirrors the tree node-for-node. */
  private syncFitHidden(fit: { tree: LayoutNode; hidden: string[] }): void {
    if (!this.tree || !this.builtRootEl) {
      return;
    }
    const hiddenIds = new Set(fit.hidden);
    const walk = (node: LayoutNode, el: HTMLElement): boolean => {
      if (node.kind === "leaf") {
        const hidden = hiddenIds.has(node.id);
        el.classList.toggle("af-pane-hidden", hidden);
        return hidden;
      }
      const aEl = el.children[0] as HTMLElement | undefined;
      const divider = el.children[1] as HTMLElement | undefined;
      const bEl = el.children[2] as HTMLElement | undefined;
      if (!aEl || !divider || !bEl) {
        return false;
      }
      const hiddenA = walk(node.a, aEl);
      const hiddenB = walk(node.b, bEl);
      const hidden = hiddenA && hiddenB;
      // A fully-hidden side drops out of flex with display:none — but the
      // visible sibling must not keep its "ratio 1 0" basis: when the sum of
      // a container's flex-grows is under 1 each item claims only grow × the
      // free space rather than a normalized share, so a lone 0.5 would leave
      // the pane visibly shrunk with half the wrap unallocated. Give the whole
      // side to whichever child survived. Writes are guarded — assigning
      // style.flex records a DOM mutation even when the value is unchanged.
      const wantA = hiddenB ? "1 1 0" : `${node.ratio} 1 0`;
      const wantB = hiddenA ? "1 1 0" : `${1 - node.ratio} 1 0`;
      if (aEl.style.flex !== wantA) {
        aEl.style.flex = wantA;
      }
      if (bEl.style.flex !== wantB) {
        bEl.style.flex = wantB;
      }
      el.classList.toggle("af-split-hidden", hidden);
      divider.classList.toggle("af-divider-hidden", hiddenA || hiddenB);
      return hidden;
    };
    walk(this.tree, this.builtRootEl);
  }

  /** Keeps the ".af-split-narrow" notice in step with the fit on EVERY pass
   *  (#6556): the hidden count can change while the visible tree does not (a
   *  split opened into an already-narrow host, a hidden leaf closed), and a
   *  refit never rebuilds — so the notice mounts, unmounts, and rewrites its
   *  count here rather than inside the rebuild gate. The text write is guarded:
   *  assigning textContent records a DOM mutation even when nothing changed. */
  private syncNarrowNotice(fit: { hidden: string[] }): void {
    if (!this.host) {
      return;
    }
    const hidden = this.invisiblePanes(fit);
    if (hidden === 0) {
      this.narrowEl?.remove();
      return;
    }
    if (!this.narrowEl) {
      this.narrowEl = el("div", "af-split-narrow");
    }
    const text = `${hidden} pane${hidden === 1 ? "" : "s"} hidden — too narrow; resize or close a pane`;
    if (this.narrowEl.textContent !== text) {
      this.narrowEl.textContent = text;
    }
    if (this.narrowEl.parentElement !== this.host) {
      this.host.prepend(this.narrowEl);
    }
  }

  /** Panes invisible under the narrow-layout rules (#6589): the fit's dropped
   *  leaves in every band, plus every non-focused leaf in the session-first
   *  band, where the ≤768px CSS hides them outright. */
  private invisiblePanes(fit: { hidden: string[] }): number {
    return this.tree
      ? invisiblePaneCount(
          fit.hidden,
          leaves(this.tree).map((l) => l.id),
          this.focusedId,
          this.narrow(),
        )
      : fit.hidden.length;
  }

  /** Brings the live panes + DOM in line with the current tree: disposes gone panes,
   *  (re)creates terminals whose tab changed, rebuilds the split wrappers (reusing
   *  the persistent pane containers so surviving xterms are only reparented, never
   *  recreated), and refreshes focus/head chrome. */
  private reconcile(): void {
    if (!this.tree || !this.sessionId || this.token === null) {
      return;
    }
    const desired = leaves(this.tree);
    const wanted = new Set(desired.map((l) => l.id));

    // Whether the FOCUSED pane was dropped this pass — its leaf closed by a pure-shrink
    // remapByIdentity (a dead pane whose tab was the highest-ordinal one) or by
    // validate's dedup. The disposed terminal suppresses its blur, so without an
    // explicit re-engage the keyboard would be left on document.body while store.focus
    // still reads "terminal" (the same desync reEngageFocusAfterRebuild corrects for
    // a rebuilt focused pane). Tracked separately from focusedRebuilt: a dropped pane
    // is gone, so the rebuild loop below never marks it rebuilt (focusedRebuilt stays
    // false) and the rebuild path alone would miss it — focus would silently move to
    // desired[0] without re-attaching the keyboard.
    const focusedDropped = this.focusedId !== null && !wanted.has(this.focusedId);

    // Whether the keyboard is in the focused pane's terminal as the pass starts. Building the new tree
    // can reparent a pane that is kept (a split added around it), and moving a node blurs the textarea
    // inside it without any rebuild or drop to mark it: that loss is undone below, for a user who had
    // the keyboard and not for one who had left it.
    const heldPane = this.focusedId !== null && wanted.has(this.focusedId) ? this.panes.get(this.focusedId) : undefined;
    const heldKeyboard = this.termHoldsFocus && !!heldPane?.term && heldPane.container.contains(document.activeElement);

    // Drop panes no longer in the tree.
    for (const [id, pane] of this.panes) {
      if (!wanted.has(id)) {
        pane.term?.dispose();
        pane.webDispose?.();
        this.panes.delete(id);
      }
    }

    // Ensure a container exists for every desired leaf (DOM only, no terminal yet).
    for (const leaf of desired) {
      if (!this.panes.has(leaf.id)) {
        this.panes.set(leaf.id, this.createPane(leaf));
      }
    }

    // Keep a valid focus.
    if (!this.focusedId || !wanted.has(this.focusedId)) {
      // A focused leaf dropped out-of-band hands the keyboard to the pane that grew
      // into its region (closePane's sibling rule, #5983), read from the tree the DOM
      // was last built from — never the root-first leaf of an unrelated branch.
      const successor =
        this.focusedId && this.builtTree
          ? focusSuccessorAfterDrop(this.builtTree, this.focusedId, wanted)
          : null;
      this.focusedId = successor ?? desired[0]?.id ?? null;
      // The focused pane's status becomes the header status. The successor already
      // has a live terminal that never re-emits a status event on a no-rebuild pass,
      // so without this the store keeps the DROPPED pane's status (e.g. a stale
      // "reconnecting" + retryAt). A newly-built successor self-publishes too, so a
      // redundant publish here is harmless; only the no-rebuild case needs it.
      this.publishFocusedStatus();
    }

    // Fit the layout to the host (#6429): leaves the floors cannot hold drop
    // out of the DISPLAY tree only — their panes and terminals stay live so
    // output keeps streaming into them, and a host that grows back restores
    // the exact layout, the same bindings the TUI keeps under "too narrow".
    // An unmeasurable host (display:none session view, or the null a unit test
    // stages) skips the fit and shows everything, as it always has.
    const hostW = this.host ? this.host.clientWidth : 0;
    const hostH = this.host ? this.host.clientHeight : 0;
    let fit =
      hostW > 0 && hostH > 0
        ? fitToSize(this.tree, hostW, hostH, this.focusedId)
        : { tree: this.tree, hidden: [] as string[] };
    // The hidden-pane notice is a real flex row whose height the fit must pay
    // for (#6561): mounted after the fact it shrinks every surviving pane
    // below the floor the fit just verified. When a pass decides leaves must
    // hide, mount/update the notice now — before the fit's result is applied —
    // measure its rendered height, and refit against what remains. Everything
    // stays inside this synchronous pass, so there is no paint and no flicker.
    if (this.invisiblePanes(fit) > 0) {
      this.syncNarrowNotice(fit);
      const noticeH = this.narrowEl?.offsetHeight ?? 0;
      if (noticeH > 0 && noticeH < hostH) {
        fit = fitToSize(this.tree, hostW, hostH - noticeH, this.focusedId);
      }
    }
    this.displayTree = fit.tree;

    // Rebuild the split wrappers, inserting the persistent containers. Containers now
    // in the live DOM have real dimensions for the FitAddon.
    //
    // ONLY when the layout actually changed: re-inserting one that is already on
    // screen would detach every live pane and silently rewind its xterm viewport to
    // the top, killing wheel-scroll on a session.updated that touched nothing this
    // pane shows (a tab created in another window, #1812/#1815) — see builtTree.
    // The DOM mirrors the full retained tree, never the fit's display tree (#6555):
    // a mere resize crossing the hidden/visible threshold must not reparent pane
    // containers at all — re-inserting an <iframe> destroys its browsing context,
    // reloading Web/VS Code panes and losing their state. Hide/restore is applied
    // as CSS on the live tree by syncFitHidden below.
    if (!sameLayout(this.tree, this.builtTree)) {
      const rootEl = this.buildNode(this.tree);
      rootEl.style.flex = "1 1 0";
      this.host.replaceChildren(rootEl);
      this.builtTree = this.tree;
      this.builtRootEl = rootEl;
    }
    this.syncFitHidden(fit);
    this.syncNarrowNotice(fit);

    // "Multi" follows the RETAINED layout, not the visible set (#6563): the
    // pane heads carry the close button, and hiding them the moment the fit
    // leaves one visible pane removes the only touch route to close a pane —
    // the same gate the phone menu's "Hide pane" reads through paneCount.
    const multi = desired.length > 1;
    this.host.classList.toggle("af-split-multi", multi);

    // Whether the FOCUSED pane's terminal/iframe was torn down and rebuilt this
    // pass. An out-of-band roster change (#1815) can rebuild the pane whose
    // terminal held the keyboard: reconcile disposes the DOM-focused AttachTerminal
    // and constructs a new one, but the old terminal's blur is suppressed during
    // dispose, so no onFocusChange(false) fires to correct store.focus, and the new
    // terminal never auto-focuses — leaving store.focus="terminal" pinned against a
    // DOM that fell back to document.body. Tracking the rebuild lets
    // reEngageFocusAfterRebuild() re-attach the new terminal (or correct to rail
    // when it became a web pane) so the keyboard model matches reality again.
    let focusedRebuilt = false;

    // (Re)create terminals for panes whose bound tab changed (or are brand new).
    for (const leaf of desired) {
      const pane = this.panes.get(leaf.id);
      if (!pane) {
        continue;
      }
      const spec = this.iframeSpecAt(leaf.tab);
      // The identity now living at this leaf's ordinal. remapByIdentity has already
      // moved the leaf to follow its own tab, so a mismatch here means a genuinely
      // DIFFERENT tab occupies this pane's slot — not merely that ordinals shifted.
      const identity = this.tabIds[leaf.tab] ?? "";
      const realId = this.tabRealIds[leaf.tab] ?? "";
      // Rebuild when what the pane ADDRESSES changes — never merely because its tab's
      // ordinal moved (#1779). A different tab in the slot always rebuilds; a shifted
      // ordinal rebuilds only when the pane's address actually embeds that ordinal
      // (see paneAddressUsesOrdinal), which is exactly when the old address would now
      // point at another tab.
      const moved = pane.tab !== leaf.tab;
      const staleAddress =
        pane.identity !== identity || (moved && paneAddressUsesOrdinal(spec ? spec.target : null, realId));
      const docsSlug = this.docsSlugAt(leaf.tab);
      if (docsSlug !== null) {
        // A Docs tab is addressed by its proposal, not by an ordinal, so a moved
        // tab is followed rather than rebuilt; a rebuild would drop the editor's
        // cursor and undo history.
        const docsIdentity = `docs:${docsSlug}`;
        if (pane.term || pane.webUrl !== docsIdentity || pane.identity !== identity) {
          if (this.focusedId === leaf.id) {
            focusedRebuilt = true;
          }
          pane.term?.dispose();
          pane.term = null;
          pane.webDispose?.();
          pane.host.replaceChildren();
          pane.tab = leaf.tab;
          pane.identity = identity;
          pane.webUrl = docsIdentity;
          pane.webArchived = this.archived;
          pane.webDispose = mountDocsTab(pane.host, { sessionId: this.sessionId, slug: docsSlug, token: this.token });
          pane.status = "open";
          this.onPaneStatus(leaf.id, "open");
        } else if (moved) {
          pane.tab = leaf.tab;
        }
      } else if (spec !== null) {
        // A web/vscode tab: mount an iframe instead of an xterm. Rebuilding reloads
        // the frame and drops the dev server's in-page state — or a VS Code pane's
        // unsaved buffers — so it happens only on a real change: a different tab
        // here, a changed target, or a flip of the session's ARCHIVED state (#1809),
        // which swaps a live frame for the inert placeholder and back WITHOUT
        // changing the target, the ordinal, or the identity, so no other term here
        // would catch it. A merely-MOVED tab is not a real change any more: an
        // iframe pane's src encodes no ordinal (proxied → /v1/webtab/{session}/
        // {tabId}/…, #1810; external → the target URL), so it is followed rather
        // than rebuilt.
        if (
          pane.term ||
          pane.webUrl !== iframeIdentity(spec) ||
          pane.iframeProxied !== ((this.tabRealIds[leaf.tab] ?? "") !== "" && iframeIsProxied(spec)) ||
          staleAddress ||
          pane.webArchived !== this.archived
        ) {
          if (this.focusedId === leaf.id) {
            focusedRebuilt = true;
          }
          pane.term?.dispose();
          pane.term = null;
          pane.webDispose?.();
          pane.host.replaceChildren();
          pane.tab = leaf.tab;
          pane.identity = identity;
          this.mountWebPane(pane, spec, realId);
          pane.status = "open";
          this.onPaneStatus(leaf.id, "open");
        } else if (moved) {
          // The same tab, merely at a new ordinal, addressed by a URL that does not
          // encode one: follow it without touching the live frame.
          pane.tab = leaf.tab;
        }
      } else if (!pane.term || staleAddress) {
        if (this.focusedId === leaf.id) {
          focusedRebuilt = true;
        }
        pane.term?.dispose();
        pane.webDispose?.();
        pane.webUrl = null;
        pane.host.replaceChildren();
        pane.tab = leaf.tab;
        pane.identity = identity;
        pane.status = "connecting";
        // Address the stream by the tab's REAL daemon id (#1738) at this ordinal, so
        // a reorder/close resolves to the right PTY server-side. It must come from
        // tabRealIds, NOT tabIds: the identity list carries a synthesized `kind:name`
        // for an id-less tab, and sending that as ?tab_id= is an unknown id the
        // daemon 404s — breaking a legacy tab that attaches fine by ordinal (#1779).
        // "" is the honest "no id", which makes AttachTerminal fall back to ?tab=.
        pane.term = new AttachTerminal(
          pane.host,
          this.token,
          sessionStreamEndpoint(this.sessionId, realId, leaf.tab),
          {
            onStatus: (s, retryAt) => this.onPaneStatus(leaf.id, s, retryAt),
            onFocusChange: (f) => this.onPaneFocus(leaf.id, f),
            // Only the AGENT tab (#3025 review): an automated DeliverPrompt reaches
            // the session through its agent server, so a half-typed command in an
            // auxiliary shell has nothing to collide with — and pausing the
            // session-wide lease for it would defer a delivery aimed at a different
            // PTY, postponing a cron run to its next tick for no reason.
            ...(leaf.tab === 0 ? { onDeliveryHold: (action: HoldAction) => this.holdDeliveries(action) } : {}),
          },
        );
      } else if (moved) {
        // The same tab, merely at a new ordinal, streamed by ?tab_id=: the terminal's
        // captured ordinal is inert (terminal.ts sends tab_id OR tab, never both), so
        // follow the tab without tearing down a live stream and its scrollback.
        pane.tab = leaf.tab;
      }
      pane.container.classList.toggle("af-pane-multi", multi);
      // Publish WHAT this pane is bound to, alongside data-leaf's WHERE. The header
      // cannot answer it, before #1813 or after: an ordinal shifted with the roster
      // (#1779), and a name is a display string a rename can change out from under an
      // assertion — so the one question a split has to settle, are these two halves on
      // DIFFERENT tabs? (#1901), stays unobservable without this. "" for a legacy tab
      // with no daemon id: the honest answer, and the same one AttachTerminal falls
      // back on.
      pane.container.setAttribute("data-tab-id", realId);
      // The header names the TAB, not its position (#1813). Refreshed on EVERY
      // reconcile rather than only when a pane is created or rebound: a rename
      // changes this string and nothing else, so a label written once at build time
      // would keep showing the old name for the life of the pane.
      const named = { name: this.tabNames[leaf.tab] ?? "", kind: this.tabKinds[leaf.tab] ?? TabKind.Agent };
      pane.glyph.replaceChildren(icon(tabIcon(named.kind)));
      pane.label.textContent = tabLabel(named);
    }

    this.applyFocusClass();
    this.reEngageFocusAfterRebuild(focusedRebuilt, focusedDropped);
    if (heldKeyboard && !focusedRebuilt && !focusedDropped && heldPane && !heldPane.container.contains(document.activeElement)) {
      this.refocus();
    }
  }

  /** Re-attaches the keyboard after reconcile rebuilt the FOCUSED pane, or closed it
   *  and re-pointed focus at a survivor, correcting the desync where `store.focus`
   *  stays "terminal" while DOM focus fell back to `document.body` (a disposed
   *  terminal's blur is suppressed, so nothing else reports the loss).
   *
   *  Gated on a focused-pane change AND `termHoldsFocus` so it only fires when the
   *  operator was keyboard-attached at the moment of the change: a passive repaint
   *  (rename, archive flip on a sibling, proxy change) that reaches a user who
   *  DELIBERATELY detached to rail via Ctrl+] does not rebuild or close the focused
   *  pane (so `focusedRebuilt`/`focusedDropped` are both false), and a same-session
   *  change that happens to reach a rail-mode user is skipped by `termHoldsFocus` —
   *  neither yanks a detached operator back into "terminal" without intent.
   *
   *  `focusedRebuilt`: the focused pane's terminal/iframe was torn down and rebuilt
   *  this pass (an out-of-band close slid a different tab into its ordinal). The new
   *  terminal never auto-focuses, so refocus() hands it the keyboard.
   *
   *  `focusedDropped`: the focused pane was CLOSED this pass (a pure-shrink
   *  remapByIdentity evicted a dead pane that happened to hold focus, or validate's
   *  dedup dropped it) and focus was re-pointed at the first survivor. The closed
   *  terminal's blur was suppressed, so without an explicit re-engage the keyboard
   *  would stay on `document.body` while `store.focus` still reads "terminal" — the
   *  same desync as the rebuild case. Mirrors closePane's explicit refocus on a
   *  user-initiated close.
   *
   *  Both outcomes land the same way, and each is the correct one:
   *
   *    - The new focused pane has a TERMINAL: refocus() → focus() focuses its
   *      textarea, whose focus listener echoes onPaneFocus(_, true), re-confirming
   *      store.focus="terminal" against the now-DOM-focal textarea. The desync is
   *      undone.
   *    - The new focused pane is a WEB/VS Code pane (no terminal to hand the
   *      keyboard to): DOM focus is on document.body and no textarea blur can arm
   *      onPaneFocus's corrector, so report the loss ourselves — store.focus lands
   *      on "rail", which is the right mode when the focused pane ceases to be a
   *      terminal.
   *
   *  Split out from reconcile() so the boolean contract is unit-testable without a
   *  DOM/xterm/WS (split_focus.test.ts stages the pane map directly); the end-to-end
   *  behavior is pinned by the Playwright selftest. */
  private reEngageFocusAfterRebuild(focusedRebuilt: boolean, focusedDropped = false): void {
    if ((!focusedRebuilt && !focusedDropped) || !this.termHoldsFocus) {
      return;
    }
    this.reEngageFocusedPane();
  }

  /** The outcome half of reEngageFocusAfterRebuild: the focused pane gets the
   *  keyboard back when it has a terminal, else the suppressed blur is reported
   *  so store.focus lands on "rail" (the right mode when the focused pane ceases
   *  to be a terminal) instead of staying pinned on a dead "terminal". setSession
   *  also calls it directly for the deselect→reselect flap (#8053): there the
   *  same desync stands, but the reEngageFocusAfterRebuild gate does not reach
   *  it — teardown cleared termHoldsFocus during the gap. */
  private reEngageFocusedPane(): void {
    const focused = this.focusedId ? this.panes.get(this.focusedId) : null;
    if (focused?.term) {
      this.refocus();
    } else {
      this.cb.onFocusChange(false);
      this.termHoldsFocus = false;
    }
  }

  /** Records that the session about to be torn down held the keyboard, and in
   *  which pane. Called by setSession's deselect branch BEFORE teardown clears
   *  termHoldsFocus; the disposed terminal's blur is suppressed, so without
   *  this record the interruption is invisible to the re-show (#8053).
   *  Deliberately does NOT clear an existing record on a no-op deselect: a
   *  second setSession(null) during the same unbound gap (syncSplit runs on
   *  every store change) has nothing attached, and overwriting with null would
   *  forget the interruption before the session comes back. */
  private captureInterruptedTermFocus(): void {
    if (this.termHoldsFocus && this.sessionId) {
      this.interruptedTermFocus = { sessionId: this.sessionId, leafId: this.focusedId };
    }
  }

  /** Answers whether `sessionId` is the session the last deselect interrupted
   *  mid-keystroke, and clears the record either way — consumption is
   *  unconditional so a stale record cannot arm a later, unrelated show. */
  private takeInterruptedTermFocus(sessionId: string): { leafId: string | null } | null {
    const record = this.interruptedTermFocus?.sessionId === sessionId ? { leafId: this.interruptedTermFocus.leafId } : null;
    this.interruptedTermFocus = null;
    return record;
  }

  /** The leaf the newly shown session's focus should start on: the leaf the
   *  keyboard was interrupted in when this show re-selects that same session
   *  and the leaf survived the gap, else the tree's first leaf (#8053). */
  private reselectFocusedLeaf(interrupted: { leafId: string | null } | null): string | null {
    if (interrupted?.leafId && this.tree && findLeaf(this.tree, interrupted.leafId)) {
      return interrupted.leafId;
    }
    return this.tree ? (leaves(this.tree)[0]?.id ?? null) : null;
  }

  /** Whether DOM focus still sits where a teardown leaves it — parked on
   *  document.body (or nowhere) — rather than on a control the operator chose
   *  during the deselect gap (#8053). */
  private focusParkedOnBody(): boolean {
    return document.activeElement === null || document.activeElement === document.body;
  }

  private createPane(leaf: LeafNode): Pane {
    const container = el("div", "af-pane");
    container.setAttribute("data-leaf", leaf.id);
    const { head, glyph, label } = paneChrome(() => this.closePane(leaf.id));

    const paneHost = el("div", "af-pane-host");
    const overlay = el("div", "af-drop-overlay");
    container.append(head, paneHost, overlay);

    // Click-to-focus (#1694): mousedown fires before xterm's textarea focus, so the
    // pane is the focused one by the time keys flow.
    container.addEventListener("mousedown", (e) => {
      this.onPaneMouseDown(leaf.id);
      // A header click lands on non-focusable chrome, whose default action would
      // blur the textarea refocus() just focused. Keep the keyboard where we put it.
      if (!paneHost.contains(e.target as Node | null)) {
        e.preventDefault();
      }
    });

    const pane: Pane = {
      leafId: leaf.id,
      container,
      host: paneHost,
      label,
      glyph,
      overlay,
      term: null,
      tab: -1,
      // No tab bound yet; tab:-1 already forces the first reconcile to build one.
      identity: "",
      status: "connecting",
      webUrl: null,
      webDispose: null,
      webArchived: false,
    };
    this.wireDrop(pane);
    return pane;
  }

  /** What the tab at `idx` should render as an iframe, or null when it is a
   *  terminal tab. See IframeSpec. Confirms the kind from the parallel tabKinds list (the identity
   *  is now the opaque stable id, #1738) so a stale/mismatched tabTargets entry can
   *  never turn a terminal tab into an iframe.
   *
   *  A vscode tab deliberately carries NO target: its editor is a daemon-managed
   *  per-session code-server on an ephemeral port, so the only address is the
   *  daemon proxy path, which is derived from the session + tab, not stored. */
  /** The proposal slug of the Docs tab at `idx`, or null for any other kind.
   *  syncSplit passes a Docs tab's slug in the target list. */
  private docsSlugAt(idx: number): string | null {
    if (idx < 0 || idx >= this.tabIds.length || this.tabKinds[idx] !== TabKind.Docs) {
      return null;
    }
    return this.tabTargets[idx] ?? "";
  }

  private iframeSpecAt(idx: number): IframeSpec | null {
    if (idx < 0 || idx >= this.tabIds.length) {
      return null;
    }
    const kind = this.tabKinds[idx];
    if (kind === TabKind.Web) {
      return { kind: TabKind.Web, target: this.tabTargets[idx] ?? "", web_proxied: this.tabWebProxied[idx] };
    }
    if (kind === TabKind.VSCode) {
      return { kind: TabKind.VSCode, target: "" };
    }
    return null;
  }

  /** Mounts an iframe for a web tab into pane.host and records its teardown on the
   *  pane. A loopback target is loaded through the same-origin daemon proxy
   *  (/v1/webtab/...), which makes a localhost dev-server preview work even for a
   *  REMOTE viewer and sidesteps X-Frame-Options; an external URL is iframed
   *  directly (best-effort). A reload control and an "open in new tab" affordance
   *  are always present; for a direct external frame a load-timeout reveals a
   *  fallback when embedding is blocked. */
  private mountWebPane(pane: Pane, spec: IframeSpec, realId: string): void {
    const target = spec.target;
    const isVSCode = spec.kind === TabKind.VSCode;
    pane.webUrl = iframeIdentity(spec);
    pane.webArchived = this.archived;
    const sessionId = this.sessionId ?? "";
    // Proxied THROUGH the daemon, addressed by the tab's stable id (#1810). realId is
    // required: the proxy route has no ordinal form to fall back to, and every live
    // tab carries an id (the daemon backfills one on load), so an id-less tab is
    // unreachable in practice.
    //
    // A vscode tab is always proxied by kind — its code-server is loopback-only and
    // there is no target to classify — but it needs the id just the same, and unlike
    // a web tab it has NO direct-frame degradation: with no id there is no address at
    // all, which the unaddressable branch below renders honestly rather than as a
    // blank pane.
    const proxied = realId !== "" && iframeIsProxied(spec);
    pane.iframeProxied = proxied;
    // An archived session is inert (#1809 follow-up), so the frame is never pointed
    // at the target: the daemon refuses to proxy an archived session's tab, and for
    // a DIRECT external tab there is no daemon in the path to refuse — the frame
    // would load the live site out of a session the user has shelved. Blanking src
    // here (rather than only overlaying the placeholder) is what guarantees no
    // request is issued either way — including the spawn a vscode tab's first
    // request would otherwise trigger.
    const src = this.archived ? "" : proxied ? webProxyPath(sessionId, realId, target, this.token) : target;
    // The "open externally" href: for a proxied local preview or editor, the
    // same-origin proxy path (works for the remote viewer); for an external tab, the
    // site URL. Computed from the target rather than reused from `src`, which an
    // archived session deliberately blanks — the two only coincide while the session
    // is live. The archived branch below withdraws this link outright, so it is never
    // the thing that reaches an inert session's target.
    const openHref = proxied ? webProxyPath(sessionId, realId, target, this.token) : target;

    const wrap = el("div", "af-webpane");
    if (iframeRoute(spec) === "blocked") {
      const refusal = el("div", "af-webpane-fallback af-webpane-dead");
      const message = el("div", "af-webpane-fallback-msg");
      message.textContent = blockedWebTargetMessage(target);
      refusal.append(message);
      wrap.append(refusal);
      pane.host.replaceChildren(wrap);
      pane.webDispose = null;
      return;
    }

    const bar = el("div", "af-webpane-bar");
    const reload = document.createElement("button");
    reload.type = "button";
    // Reload and open are the same KIND of control — a quiet secondary action on a
    // thin bar — so they share the app's ghost idiom (.af-ghost, as used by the
    // modal/terminal/task actions) and differ only in their glyph. The semantic
    // .af-webpane-* class stays as the identity hook for CSS and the driver test.
    reload.className = "af-ghost af-webpane-reload";
    reload.title = "Reload";
    reload.setAttribute("aria-label", isVSCode ? "Reload VS Code" : "Reload web tab");
    reload.append(icon("reload"));
    const urlText = el("span", "af-webpane-url");
    // A vscode tab has no URL worth showing (an ephemeral loopback port the user
    // can neither predict nor use); name what the pane IS instead.
    urlText.textContent = isVSCode ? "VS Code — session worktree" : target || "(no URL)";
    urlText.title = urlText.textContent;
    const open = document.createElement("a");
    open.className = "af-ghost af-webpane-open";
    open.href = openHref;
    open.target = "_blank";
    open.rel = "noopener noreferrer";
    open.append("Open", icon("external-link"));
    bar.append(reload, urlText, open);

    const frame = document.createElement("iframe");
    frame.className = "af-webframe";
    // The sandbox differs by kind, because WHAT is framed differs:
    //
    // A web tab frames an ARBITRARY target (an agent-supplied dev server, or any
    // external site), so it gets no allow-same-origin: it runs with an opaque
    // origin and cannot reach the parent SPA or read its bearer token, while
    // scripts/forms still run for a functional preview.
    //
    // A vscode tab frames a process the DAEMON ITSELF spawned — a code-server on
    // this session's worktree — and VS Code cannot run under an opaque origin
    // (localStorage, workers, and its service worker all require a real one). Be
    // precise about what this costs: allow-scripts + allow-same-origin on
    // same-origin content is effectively NO sandbox — the frame can reach the
    // parent. That is acceptable here only because the content is not
    // user-supplied and is already strictly more privileged than the SPA:
    // code-server runs as the user with a terminal and arbitrary code execution,
    // so anything able to serve through this frame already owns the machine. The
    // boundary is that the daemon controls what is served here, not the sandbox.
    //
    // A web tab on its OWN preview origin (#1856) is the third case, and load()
    // re-sets the attribute for it just before navigating (see webSandbox): there the
    // frame is CROSS-origin to the SPA, so allow-same-origin gives the dev server a
    // real origin of its own — localStorage, its own cookies, service workers — while
    // still leaving it unable to reach this document or its token. It is set at
    // navigation time rather than here because which origin a frame ends up on is not
    // known until the daemon has been asked, and the fallback must not carry it.
    frame.setAttribute("sandbox", webSandbox(isVSCode, false));
    // The editor needs the clipboard for copy/paste to behave like a real VS Code;
    // an arbitrary framed site does not get it.
    if (isVSCode) {
      frame.setAttribute("allow", "clipboard-read; clipboard-write");
    }
    frame.setAttribute("referrerpolicy", "no-referrer");
    // The src is assigned by load() below, never here: a PROXIED frame must not be
    // pointed at its target until the probe says the target is alive (#1813).

    const fallback = el("div", "af-webpane-fallback");
    fallback.hidden = true;
    const fbMsg = el("div", "af-webpane-fallback-msg");
    fbMsg.textContent = "This site can't be embedded (it blocks framing).";
    const fbLink = document.createElement("a");
    fbLink.className = "af-webpane-fallback-link";
    fbLink.href = openHref;
    fbLink.target = "_blank";
    fbLink.rel = "noopener noreferrer";
    fbLink.append("Open in a new tab", icon("external-link"));
    // The retry affordance, shown ONLY in the dead-server state (#1813) — the other
    // fallbacks (archived, no-URL, blocked embedding) have nothing to retry: they
    // resolve by restoring a session, fixing a record, or leaving the frame.
    const fbRetry = document.createElement("button");
    fbRetry.type = "button";
    fbRetry.className = "af-ghost af-webpane-fallback-retry";
    fbRetry.textContent = "Retry";
    fbRetry.hidden = true;
    fallback.append(fbMsg, fbLink, fbRetry);

    wrap.append(bar, frame, fallback);
    pane.host.replaceChildren(wrap);

    // An ARCHIVED session's web tab is preserved but inert (#1809 follow-up): the
    // URL survives archive so a restore can render it again, but until then there is
    // nothing legitimate to show. The target is a bare loopback address from
    // whenever the tab was created — its dev server is long gone and the port may
    // now host something else — so the pane says so instead of framing it, and the
    // "open ↗" escape hatch is withdrawn (it would only hit the refusing proxy, or
    // reach a port that is no longer the preview). Checked before the no-URL case:
    // "restore it" is the actionable message for either.
    if (this.archived) {
      fallback.classList.add("af-webpane-archived");
      // Name what the pane actually is: this branch fences a VS Code pane too, and
      // "this web tab" would be wrong for one.
      fbMsg.textContent = isVSCode
        ? "This session is archived. Restore it to open VS Code."
        : "This session is archived. Restore it to load this web tab.";
      fbLink.hidden = true;
      open.hidden = true;
      // ↻ is withdrawn wherever it cannot act, on the same principle as the links
      // above: a control that is present and does nothing teaches the user the app is
      // broken and gives them nothing to act on. Here there is deliberately nothing to
      // reload — src is blanked above and the frame is never pointed anywhere — and
      // this branch returns before the click listener is even attached, so the button
      // is inert in the most literal sense. This hides rather than disables because
      // the message right above already carries the real next step ("Restore it"); a
      // disabled button could only repeat it somewhere less discoverable.
      reload.hidden = true;
      fallback.hidden = false;
      frame.hidden = true;
      pane.webDispose = null;
      return;
    }

    // Nothing addressable to frame — render a clean fallback rather than a blank
    // pane. The two kinds fail differently: a WEB tab has no target (a malformed
    // request, or an older persisted record), while a VSCODE tab has no target BY
    // DESIGN and instead needs the tab id its proxy path is keyed by (#1810). The id
    // is backfilled when the daemon loads the record, so a reload is the real fix.
    const unaddressable = isVSCode ? realId === "" : target.trim() === "";
    if (unaddressable) {
      fbMsg.textContent = isVSCode
        ? "This VS Code tab can't be addressed yet. Reload the page."
        : "This web tab has no URL.";
      fbLink.hidden = true;
      open.hidden = true;
      // Nothing addressable ⇒ nothing to reload, and (as in the archived branch) no
      // listener is attached past this return anyway. Note the VS Code message asks
      // for a reload of the PAGE, not of this pane: ↻ re-runs load() with the same
      // captured — still empty — id, so it could never be the fix it appears to
      // offer. The page reload is what re-fetches a snapshot with the id backfilled.
      reload.hidden = true;
      fallback.hidden = false;
      frame.hidden = true;
      pane.webDispose = null;
      return;
    }

    // --- load + health -------------------------------------------------------
    //
    // A PROXIED tab is health-checked from the PARENT before the frame is pointed at
    // it (#1813). The frame's origin is opaque (no allow-same-origin, above), so this
    // document can read neither its content nor its status, and `load` fires even for
    // a 502 — which is exactly how a dead dev server came to render the daemon's raw
    // JSON error envelope as the "preview". Probing first means the frame is never
    // pointed at a target already known to be down, so there is no JSON to paint
    // over: the failure state is structural. The probe is one same-origin request to
    // a loopback dev server, so the healthy path pays an RTT of single-digit ms.
    //
    // A DIRECT external tab cannot be probed — it is cross-origin, and a no-cors
    // fetch would hide the status anyway — so it keeps the load-timeout it has always
    // had, and only that.
    // Both are WEB-tab concerns and deliberately skip a VS CODE pane, which #1817
    // already owns end to end — I looked before wiring, and it needs neither:
    //
    //   - The dead-server PROBE exists for a race a vscode tab does not have. A web
    //     tab points at a dev server someone else started, so "the tab exists before
    //     the port answers" is its normal first state. A vscode tab's editor is spawned
    //     BY the daemon, on demand, and ensureVSCodeServer blocks until it is up.
    //   - #1817's failure states are already DESIGNED and already render in the pane:
    //     the daemon serves an HTML notice (install hint / "VS Code is still starting…"
    //     with a self-refresh / exited-while-starting) at 503. 503 is not in the probe's
    //     dead set {502,504}, so those pass through untouched even where the probe does
    //     run — but probing first would still delay them behind a round trip for no gain.
    //   - showProbeFailure() names a host taken from the target, and a vscode tab has
    //     NO target by design (its editor is an ephemeral loopback port resolved at
    //     proxy time). Pointing this at one renders "answering at  yet" — an empty host.
    //
    // The residue is a vscode socket that dies AFTER a successful spawn: the proxy's
    // ErrorHandler is kind-agnostic, so that 502s into the frame as a raw envelope —
    // #1817's pre-existing behavior, not something this change introduces or should
    // silently redesign mid-rebase. Reported as a follow-up.
    const webProxied = proxied && !isVSCode;
    // Whether this pane may be moved onto the tab's OWN origin. Deliberately NOT
    // webProxied: that flag scopes the dead-server probe and the cache buster, both of
    // which are web-tab concerns, while the origin move covers BOTH kinds — and the
    // editor is the kind that most needs it (#2743). A vscode tab's editor keeps its
    // workbench state, including terminal history, in origin-scoped browser
    // IndexedDB, so every session's editor sharing the SPA's origin means every
    // session's editor shares that history.
    //
    // The archived fence still applies through `proxied`'s own caller: an archived
    // session never reaches load() at all.
    const mayUsePreviewOrigin = proxied && realId !== "";
    const probePath = webProxied ? webProxyPath(sessionId, realId, target, null) : "";
    let disposed = false;
    // Supersedes an in-flight probe: a slow answer from an earlier attempt must never
    // overwrite what a later Retry concluded.
    let probeSeq = 0;

    const showProbeFailure = (health: "dead" | "unreachable"): void => {
      fallback.classList.add("af-webpane-dead");
      fbMsg.textContent = probeFallbackMsg(health, hostLabel(target));
      // BOTH open links are withdrawn in either failure state — they point at the same
      // proxied URL the probe just failed on, so following either would open a new tab
      // showing the daemon's raw 502 JSON (dead) or the browser's own connection error
      // (unreachable), the exact thing this fallback replaces (Codex P3). The bar's
      // `open` is the one the fallback's fbLink already hides for its own reason; the
      // two must move together here. Retry stands in for both.
      fbLink.hidden = true;
      open.hidden = true;
      fbRetry.hidden = false;
      fallback.hidden = false;
      frame.hidden = true;
      // Drop the src so a frame from an earlier healthy load isn't left mounted (and
      // still fetching) behind the fallback after its server dies.
      frame.removeAttribute("src");
    };

    const showFrame = (): void => {
      fallback.classList.remove("af-webpane-dead");
      fallback.hidden = true;
      fbRetry.hidden = true;
      // Restore the bar's open link showProbeFailure withdrew: a live frame's proxied
      // URL is now worth opening again.
      open.hidden = false;
      frame.hidden = false;
    };

    // The external-tab surface (item A / Sachin): a direct external target is never
    // shown inline. We cannot tell a working embed from the browser's own
    // X-Frame-Options refusal — both fire the iframe `load` event and the frame's
    // opaque origin is unreadable — and the refusal page is the one thing Sachin ruled
    // out ("NEVER the browser's raw refusal"). So the designed fallback IS the surface:
    // a calm one-liner plus a WORKING open link, shown persistently, with the frame
    // never given a src. The bar's `open` link stays live too — here it is the GOOD
    // escape, not a route to a 502 — so this deliberately does not touch it.
    const showExternalFallback = (): void => {
      fallback.classList.add("af-webpane-external");
      fbMsg.textContent = "This site may block embedding.";
      fbLink.hidden = false;
      fbLink.replaceChildren("Open it in a new tab", icon("external-link"));
      fbRetry.hidden = true;
      // ↻ is withdrawn here for the same reason fbRetry is, and it is the same
      // judgement: this state is not a failure to recover from but the DESIGNED
      // surface, and the frame is deliberately never navigated — so "reload" names
      // nothing. Pressing it re-ran load(), which landed right back on this card:
      // no fetch, no navigation, no visible change, no explanation. The escape that
      // does work is the open link (this card's, and the bar's `open` — which this
      // branch deliberately leaves live, unlike showProbeFailure).
      //
      // Never restored: `external` is fixed for the life of this render (a target is
      // proxied or it is not), so this state never transitions to a live frame. The
      // pane is rebuilt from scratch if the tab's address ever changes.
      reload.hidden = true;
      fallback.hidden = false;
      frame.hidden = true;
    };

    // A direct external target (non-loopback web) is never proxied, so it is the one
    // case where the browser's own X-Frame-Options refusal could reach the pane.
    // Item A routes it to the persistent fallback instead of the frame.
    const external = !proxied;

    // The tab's OWN preview origin (#1856 step 3b), resolved lazily and at most once
    // per mount: "" means there is none and the mirror src stands. Memoized on the
    // PROMISE, not the value, so a Retry racing the first load cannot issue a second
    // /v1/preview-auth round trip or pick a different answer than the frame already
    // navigated to.
    //
    // It is asked for only when this page could actually reach one. A remote viewer
    // (the SPA served from anything but a loopback address) would resolve an
    // af….localhost name to its OWN machine, so it keeps the same-origin sandboxed
    // mirror — unchanged from every release before this one, and the only thing that
    // works through a single forwarded port.
    let previewSrcOnce: Promise<string> | null = null;
    // The editor-port origin (W5.2) answers with a SINGLE-USE bootstrap URL, so it is
    // re-asked on every load; its plain origin is what "Open" should hand the user.
    let editorPortBootstrap = false;
    let editorPortOpenHref = "";
    const resolvePreviewSrc = (fresh: boolean): Promise<string> => {
      if (fresh || editorPortBootstrap) {
        // A user-initiated ↻ / Retry re-asks. An editor-port bootstrap URL is
        // single-use (W5.2), so it is never replayed: every load asks again. `preview_listen_addr` applies LIVE
        // (#2480), so between two loads of the SAME pane the listener may have moved
        // port or been turned off — and a cached answer would keep pointing the frame
        // at a dead port instead of falling back to the mirror or picking up the new
        // one. Re-asking is what ↻ already means for the liveness probe and the cache
        // buster; the origin is the third thing "give me the current page" covers.
        previewSrcOnce = null;
        editorPortBootstrap = false;
        editorPortOpenHref = "";
      }
      if (previewSrcOnce === null && isVSCode && mayUsePreviewOrigin && !this.archived && !canUsePreviewOrigin(window.location)) {
        // A remote viewer resolves *.localhost to its own machine, so the per-session
        // label cannot partition its editor storage. When the operator declared a port
        // pool, the editor gets its own port on the front-door host instead.
        previewSrcOnce = fetchEditorPortOrigin(sessionId, this.token ?? "").then(async (r) => {
          if (r === null) {
            return "";
          }
          // The daemon allocated a port; only the browser can say whether it can
          // reach it (#6002). Unreachable keeps the same-origin mirror and says why.
          if (!(await editorOriginReachable(r.origin, fresh))) {
            console.warn(editorOriginUnreachableMessage(r.origin));
            return "";
          }
          editorPortBootstrap = true;
          editorPortOpenHref = r.origin;
          return r.bootstrapUrl;
        });
      }
      if (previewSrcOnce === null) {
        previewSrcOnce =
          mayUsePreviewOrigin && !this.archived && canUsePreviewOrigin(window.location)
            ? fetchPreviewOrigin(sessionId, realId, this.token ?? "").then(async (origin) => {
                if (origin === "") {
                  return "";
                }
                // The daemon says a per-tab origin EXISTS; only the browser can say
                // whether it is REACHABLE from here. Under
                // `ssh -L 8443:127.0.0.1:8443 remote` this page's location is
                // loopback while the preview port is on the far end and unforwarded,
                // and Safari does not resolve *.localhost at all. Both look identical
                // from the daemon, and getting either wrong would abandon a working
                // mirror for a frame that loads nothing.
                return (await previewOriginReachable(origin, fresh)) ? previewOriginSrc(origin, target) : "";
              })
            : Promise.resolve("");
      }
      return previewSrcOnce;
    };

    const load = async (bust = false): Promise<void> => {
      const seq = ++probeSeq;
      if (webProxied) {
        const health = await probeWebTab(probePath, this.token ?? "", webFallbackMs());
        if (disposed || seq !== probeSeq) {
          return; // torn down, or a newer Retry owns this pane now
        }
        if (health === "dead" || health === "unreachable") {
          showProbeFailure(health);
          return;
        }
      }
      if (external) {
        // Never point an external frame at its target (item A): a browser refusal and
        // a working embed are indistinguishable here, and only the refusal is
        // forbidden, so the fallback is the whole surface and no external request is
        // made. The frame keeps no src.
        showExternalFallback();
        return;
      }
      // Which origin this frame will sit on. Resolved AFTER the liveness probe, which
      // deliberately keeps using the same-origin mirror path: that request is the
      // PARENT's and must stay readable by it, and it is exactly the route that stays
      // available when there is no preview origin.
      const previewSrc = await resolvePreviewSrc(bust);
      if (disposed || seq !== probeSeq) {
        return; // torn down, or a newer Retry owns this pane now
      }
      const base = previewSrc !== "" ? previewSrc : src;
      // The frame's sandbox follows the origin it is about to load, never the other
      // way round: allow-same-origin is granted ONLY for a cross-origin per-tab
      // preview, where it cannot reach this document. On the same-origin mirror the
      // frame keeps its opaque origin, which is what has always kept an agent-supplied
      // dev server away from the SPA's bearer token.
      frame.setAttribute("sandbox", webSandbox(isVSCode, previewSrc !== ""));
      // Both open affordances follow the frame: a per-tab preview origin is the
      // address that actually renders the app correctly, so "Open" must hand the user
      // that one rather than the mirror it was built from.
      if (previewSrc !== "") {
        const openTo = editorPortOpenHref !== "" ? editorPortOpenHref : previewSrc;
        open.href = openTo;
        fbLink.href = openTo;
      } else {
        open.href = openHref;
        fbLink.href = openHref;
      }
      showFrame();
      // A user-initiated reload of a PROXIED target is cache-busted (#1900): without
      // it, re-assigning the same URL may be answered from the browser's HTTP cache
      // (or an intermediary's) with exactly the stale page ↻ exists to escape. Built
      // from the pristine `base` each time — the mirror src, or this tab's own preview
      // origin — so the param is replaced, not accumulated.
      //
      // The value comes from the module-scope nextReloadNonce(), never a counter local
      // to this mount: the browser's cache outlives the pane, so a per-mount sequence
      // re-issues `_afreload=1` after every remount and gets answered from the entry the
      // FIRST ↻ of the previous mount created. The INITIAL mount still never busts —
      // that is `bust`, an argument, not the counter's starting value — so a fresh
      // preview's address stays clean.
      //
      // External targets are deliberately excluded — a presigned / CDN-token URL signs
      // over its query string, so a param would break the signature and 403 a preview
      // that works today. They fall back to the re-assign trick below, which is all
      // they ever had.
      //
      // A VS CODE pane is excluded for its own reason (see webProxied): the param buys
      // nothing there — the editor is not the thing a developer is iterating on, and
      // its notices are already served no-store — while code-server does read its own
      // query string (?folder=…), so injecting one is unforced risk for no gain.
      const next = bust && webProxied ? cacheBustedWebSrc(base, nextReloadNonce()) : base;
      // Re-assigning src is what forces a reload (contentWindow.reload throws
      // cross-origin), but assigning a URL the frame ALREADY holds does not navigate —
      // so clear it first in exactly that case. A cache-busted URL always differs, so
      // it navigates on its own; this is the external/initial path. Never clear a
      // fresh frame: assigning "" resolves against the document's base URL and would
      // load the SPA into itself.
      if (frame.getAttribute("src") === next) {
        frame.src = "";
      }
      frame.src = next;
    };

    reload.addEventListener("click", (e) => {
      e.stopPropagation();
      if (src === "") {
        return;
      }
      // re-probes (↻ is the natural "is it up yet?" after a dead state) and
      // cache-busts (#1900) — the two halves of "give me the CURRENT page".
      void load(true);
    });
    fbRetry.addEventListener("click", (e) => {
      e.stopPropagation();
      void load(true);
    });

    // No iframe `load` listener and no load-timeout any more (item A). Both existed
    // only for a direct external frame: the timeout revealed the fallback when no load
    // arrived, and onLoad hid it when one did. But an X-Frame-Options block page FIRES
    // load, so onLoad was exactly what un-hid the fallback and showed the browser's raw
    // refusal — the bug Sachin filed. External tabs now show the fallback outright and
    // never point the frame at a target, so there is no load event to interpret and
    // nothing to time out. Proxied web/vscode frames never used either (the probe, and
    // the daemon's own 503 notice, are their liveness signals).
    pane.webDispose = (): void => {
      disposed = true;
    };

    void load();
  }

  private buildNode(node: LayoutNode): HTMLElement {
    if (node.kind === "leaf") {
      return this.panes.get(node.id)?.container ?? el("div", "af-pane");
    }
    const a = this.buildNode(node.a);
    const b = this.buildNode(node.b);
    a.style.flex = `${node.ratio} 1 0`;
    b.style.flex = `${1 - node.ratio} 1 0`;
    const divider = this.buildDivider(node, a, b);
    const wrap = el("div", `af-split af-split-${node.dir}`);
    wrap.append(a, divider, b);
    return wrap;
  }

  private buildDivider(node: SplitNode, aEl: HTMLElement, bEl: HTMLElement): HTMLElement {
    const divider = el("div", `af-divider af-divider-${node.dir}`);
    divider.setAttribute("role", "separator");
    divider.addEventListener("pointerdown", (e: PointerEvent) => {
      e.preventDefault();
      const parent = divider.parentElement;
      if (!parent) {
        return;
      }
      // Re-resolve the split node from the CURRENT tree so the in-place ratio write
      // stays on the live tree object. After a prior drag's setRatio rebuilt
      // this.tree with fresh split nodes, the node this closure captured (from
      // builtTree) is stale — mutating it would diverge builtTree from this.tree
      // and flip the sameLayout gate mid-gesture, rebuilding the split DOM during a
      // drag and detaching the divider (pointerup never fires, the ratio is not
      // persisted, and the af-resizing-* body classes stay stuck). findSplitById
      // returns null only when the split was closed out-of-band, in which case the
      // divider is no longer in the DOM and pointerdown cannot reach it — but the
      // fallback keeps the drag legal regardless.
      const live = this.tree ? findSplitById(this.tree, node.id) : null;
      const split = live ?? node;
      divider.setPointerCapture(e.pointerId);
      document.body.classList.add(split.dir === "row" ? "af-resizing-col" : "af-resizing-row");
      const rect = parent.getBoundingClientRect();
      // The floors are px, not fractions (#6429): a drag may shrink a side down
      // to its usable minimum — covering every leaf inside the subtree — but
      // never into a sliver. The wrapper's own box is fixed for the drag's life
      // (flex moves its children, not it), so the rect captured here stays valid.
      const leafMin = split.dir === "row" ? PANE_MIN_WIDTH_PX : PANE_MIN_HEIGHT_PX;
      // The clamp prices only the leaves the fit leaves VISIBLE (#6573): the
      // DOM is the retained tree since #6558, so split.a/split.b still carry
      // fit-hidden leaves — pricing their floors in deadlocks the drag (four
      // panes fit to two: each side's retained floor exceeds the whole span).
      const visibleRoot = this.displayTree ?? this.tree;
      const visible = visibleRoot ? new Set(leaves(visibleRoot).map((l) => l.id)) : undefined;
      const minA = minSubtreeSize(split.a, split.dir, leafMin, PANE_DIVIDER_PX, visible);
      const minB = minSubtreeSize(split.b, split.dir, leafMin, PANE_DIVIDER_PX, visible);
      const span = Math.max(1, (split.dir === "row" ? rect.width : rect.height) - PANE_DIVIDER_PX);
      const lo = minA / span;
      const hi = 1 - minB / span;
      const onMove = (ev: PointerEvent) => {
        const pos = split.dir === "row" ? ev.clientX - rect.left : ev.clientY - rect.top;
        const want = pos / span;
        // When even the minimums cannot coexist (the host shrank mid-gesture),
        // the drag cannot go anywhere legal — hold the last valid ratio.
        const clamped = lo <= hi ? Math.min(Math.min(hi, 0.9), Math.max(Math.max(lo, 0.1), want)) : split.ratio;
        // Mutate the live node's ratio in place and reflect it immediately; the
        // terminals' ResizeObservers re-fit on their own as the flex basis
        // changes. Because `split` was re-resolved from this.tree (which builtTree
        // aliases after a reconcile), the write lands on the same object both
        // reference — so sameLayout(tree, builtTree) stays true mid-gesture and a
        // reconcile cannot take the replaceChildren rebuild branch.
        split.ratio = clamped;
        aEl.style.flex = `${clamped} 1 0`;
        bEl.style.flex = `${1 - clamped} 1 0`;
      };
      const onUp = (ev: PointerEvent) => {
        divider.releasePointerCapture(ev.pointerId);
        divider.removeEventListener("pointermove", onMove);
        divider.removeEventListener("pointerup", onUp);
        divider.removeEventListener("pointercancel", onUp);
        document.body.classList.remove("af-resizing-col", "af-resizing-row");
        // Persist the final ratio into the retained tree by id. setRatio allocates
        // fresh split nodes, so this.tree no longer shares identity with the node
        // the drag just mutated — update builtTree to alias the new tree so the
        // next drag's re-resolve finds a node that IS the builtTree's node, keeping
        // sameLayout closed until a real layout change rebuilds the DOM.
        if (this.tree) {
          this.tree = setRatio(this.tree, split.id, split.ratio);
          this.builtTree = this.tree;
          if (this.sessionId && this.tree.kind === "split" && isProposalView(this.tree, this.tabKinds)) {
            this.proposalRatios.set(this.sessionId, this.tree.ratio);
          }
          if (this.sessionId) {
            this.retain(this.sessionId, this.tree, this.tabIds);
          }
        }
      };
      divider.addEventListener("pointermove", onMove);
      divider.addEventListener("pointerup", onUp);
      // A pointercancel (the browser taking over the gesture, or an accessibility
      // cancel) must run the same cleanup as pointerup: without it the body classes
      // and the move/up listeners would leak, pinning cursor: col/row-resize and
      // user-select: none over the entire app until another drag completed.
      divider.addEventListener("pointercancel", onUp);
    });
    return divider;
  }

  // --- internal: drag-and-drop ----------------------------------------------

  /** Parses a drag payload from the dataTransfer, or null if it is absent/malformed
   *  (a foreign drag, or a corrupt payload → the drop is a no-op). */
  private parseDrag(raw: string | undefined): DragPayload | null {
    if (!raw) {
      return null;
    }
    let parsed: unknown;
    try {
      parsed = JSON.parse(raw);
    } catch {
      return null;
    }
    if (
      typeof parsed === "object" &&
      parsed !== null &&
      typeof (parsed as DragPayload).index === "number" &&
      Array.isArray((parsed as DragPayload).tabs)
    ) {
      const p = parsed as DragPayload;
      return { id: typeof p.id === "string" ? p.id : undefined, index: p.index, tabs: p.tabs };
    }
    return null;
  }

  private wireDrop(pane: Pane): void {
    const isTabDrag = (e: DragEvent) => e.dataTransfer?.types.includes(TAB_DND_MIME) ?? false;
    pane.container.addEventListener("dragover", (e: DragEvent) => {
      if (!isTabDrag(e)) {
        return;
      }
      e.preventDefault(); // allow the drop
      if (e.dataTransfer) {
        e.dataTransfer.dropEffect = "move";
      }
      this.showZone(pane, this.zoneAt(pane.container, e.clientX, e.clientY));
    });
    pane.container.addEventListener("dragleave", (e: DragEvent) => {
      // Ignore leave events that only cross into a child of the pane.
      const to = e.relatedTarget as Node | null;
      if (to && pane.container.contains(to)) {
        return;
      }
      this.hideZone(pane);
    });
    pane.container.addEventListener("drop", (e: DragEvent) => {
      if (!isTabDrag(e)) {
        return;
      }
      e.preventDefault();
      this.hideZone(pane);
      const drag = this.parseDrag(e.dataTransfer?.getData(TAB_DND_MIME));
      if (!drag) {
        return;
      }
      this.applyTabDrop(pane, drag, e.clientX, e.clientY);
    });
  }

  /**
   * Lands a dragged tab on `pane` at a point — the shared body of a drop, whatever
   * delivered it. The HTML5 `drop` above calls it; so does a touch release
   * (dropTabAt), because a finger cannot start drag-and-drop at all (#2899). One body
   * rather than two: every rule below (id resolution, the #1901 self-split dedupe, the
   * focus choice) is a rule a second implementation would drift away from.
   */
  private applyTabDrop(pane: Pane, drag: DragPayload, clientX: number, clientY: number): boolean {
    if (!this.tree) {
      return false;
    }
    // Resolve the dragged tab to the ordinal it should bind — by its STABLE id when
    // it has one, else the guarded legacy index. See resolveDragTab; null cancels.
    const tab = resolveDragTab(drag, this.tabRealIds, this.tabIds, this.tabCount);
    if (tab === null) {
      return false;
    }
    const zone = this.zoneAt(pane.container, clientX, clientY);
    const shown = findLeaf(this.tree, pane.leafId)?.tab;
    // A center drop on the FOCUSED pane already showing the tab is a third no-op:
    // replaceTab would hand back this same tree and focus would not move, so
    // committing it would report a change that never happened — and dismiss a
    // disclosure the drop left untouched (#4434 review). On an unfocused pane the
    // tree still holds, but the drop moves focus there, so it falls through.
    if (zone === "center" && shown === tab && this.focusedId === pane.leafId) {
      return false;
    }
    // Dragging the pane's OWN tab onto its edge still splits — but the new half must
    // open a DIFFERENT tab (#1901). Binding the dragged tab on both sides is what the
    // one-tab-one-pane dedupe undoes, collapsing the split back to where it started.
    const onItsOwnPane = zone !== "center" && shown === tab;
    const opened = onItsOwnPane
      ? companionTab(this.tree, pane.leafId, tab, this.tabCount, this.preferredTabs())
      : tab;
    if (opened === null) {
      return false; // no other tab to fill the new half — leave the layout as it stands
    }
    this.tree = zone === "center" ? replaceTab(this.tree, pane.leafId, tab) : splitLeaf(this.tree, pane.leafId, zone, opened);
    // Focus the pane holding the tab that just landed — the NEW half (VS Code focuses
    // the new split). On a self-split that half holds the COMPANION: the dragged tab
    // never moved, so focusing it would hand focus back to the pane the user started
    // from and the new pane would open unfocused.
    const landed = leaves(this.tree).find((l) => l.tab === opened);
    if (landed) {
      this.focusedId = landed.id;
    }
    // The focused pane's status becomes the header status. publishFocusedStatus
    // before commit(): the no-rebuild center-drop successor already has a live
    // terminal that never re-emits a status event, and the trailing refocus()
    // cannot re-publish it (focusPane early-returns because focusedId was just
    // re-pointed), so without this the store keeps the PREVIOUS pane's status
    // (#4500 review). A no-op when the pane does not yet exist (the edge-split
    // path: the new half's AttachTerminal self-publishes "connecting"→"open").
    this.publishFocusedStatus();
    this.commit();
    this.refocus();
    return true;
  }

  /** The pane whose box contains a viewport point, or null. Used by the touch path,
   *  which has no browser hit-testing to route a drop for it. */
  private paneAtPoint(clientX: number, clientY: number): Pane | null {
    for (const pane of this.panes.values()) {
      const r = pane.container.getBoundingClientRect();
      if (r.width > 0 && r.height > 0 && clientX >= r.left && clientX <= r.right && clientY >= r.top && clientY <= r.bottom) {
        return pane;
      }
    }
    return null;
  }

  /** Shows the drop zone a touch release at this point would use, and clears every
   *  other pane's. Returns whether a pane is under the point at all. */
  showTabDropHintAt(clientX: number, clientY: number): boolean {
    const over = this.paneAtPoint(clientX, clientY);
    for (const pane of this.panes.values()) {
      if (pane !== over) {
        this.hideZone(pane);
      }
    }
    if (!over) {
      return false;
    }
    this.showZone(over, this.zoneAt(over.container, clientX, clientY));
    return true;
  }

  /** Clears any drop zone left showing by showTabDropHintAt. */
  clearTabDropHint(): void {
    for (const pane of this.panes.values()) {
      this.hideZone(pane);
    }
  }

  /** Lands a touch-dragged tab at a viewport point. `landed` reports whether a
   *  pane took it — false means the release was not over any pane, so the caller
   *  can treat it as a bar drop (reorder) instead. `changed` reports whether the
   *  layout actually committed; a landed drop can still be rejected inside
   *  applyTabDrop, and the caller keys any user-visible side effects off that. */
  dropTabAt(clientX: number, clientY: number, drag: DragPayload): TabDropResult {
    const pane = this.paneAtPoint(clientX, clientY);
    if (!pane) {
      return { landed: false, changed: false };
    }
    this.hideZone(pane);
    return { landed: true, changed: this.applyTabDrop(pane, drag, clientX, clientY) };
  }

  /** The drop zone for a pointer position over a pane: an edge (outer band) or the
   *  center. */
  private zoneAt(container: HTMLElement, x: number, y: number): Edge {
    const r = container.getBoundingClientRect();
    if (r.width === 0 || r.height === 0) {
      return "center";
    }
    const fx = (x - r.left) / r.width;
    const fy = (y - r.top) / r.height;
    const d = { left: fx, right: 1 - fx, top: fy, bottom: 1 - fy };
    const min = Math.min(d.left, d.right, d.top, d.bottom);
    if (min > EDGE_BAND) {
      return "center";
    }
    if (min === d.left) {
      return "left";
    }
    if (min === d.right) {
      return "right";
    }
    if (min === d.top) {
      return "top";
    }
    return "bottom";
  }

  private showZone(pane: Pane, zone: Edge): void {
    pane.overlay.className = `af-drop-overlay af-drop-show af-drop-${zone}`;
  }

  private hideZone(pane: Pane): void {
    pane.overlay.className = "af-drop-overlay";
  }

  // --- internal: focus + status ---------------------------------------------

  /** Click-to-focus (#1694, #4341). focusPane only moves the bookkeeping; the DOM
   *  focus handoff lives in refocus(), so a click that does not reach xterm's own
   *  textarea (the pane header) must go through both or the highlight and the
   *  keyboard disagree. A click on the pane that already holds focus is left to
   *  xterm: re-focusing here would steal the keyboard from rail mode on every
   *  click of an already-selected pane. */
  private onPaneMouseDown(leafId: string): void {
    if (this.focusedId === leafId) {
      return;
    }
    this.focusPane(leafId);
    this.refocus();
  }

  /** Publishes the FOCUSED pane's connection status as the header status — the
   *  invariant "The focused pane's status becomes the header status." `focusPane`
   *  calls this on an explicit focus move, and every OUT-OF-BAND `focusedId`
   *  re-point that bypasses `focusPane` (a tab drop, a pane close, a reconcile
   *  successor pick) must call it too. Those paths' trailing `refocus()` cannot
   *  rely on a focus echo to re-publish: `focusPane` early-returns once
   *  `focusedId` has been re-pointed to the leaf, and `onPaneFocus` only diverts
   *  to `focusPane` when focus DIFFERS — so the compensating publish never fires,
   *  and store.termStatus/termRetryAt would keep describing the PREVIOUS pane
   *  (e.g. a stuck "reconnecting" + stale retryAt) until some unrelated event
   *  churned it. The edge-split path self-corrects (a brand-new pane's
   *  AttachTerminal emits "connecting"→"open" with focus already re-pointed), so
   *  this is a no-op when the pane does not yet exist there. */
  private publishFocusedStatus(): void {
    const leafId = this.focusedId;
    if (!leafId) {
      return;
    }
    const pane = this.panes.get(leafId);
    if (pane) {
      this.cb.onStatus(pane.status, pane.status === "reconnecting" ? pane.retryAt : undefined);
    }
  }

  private focusPane(leafId: string): void {
    if (this.focusedId === leafId) {
      return;
    }
    this.focusedId = leafId;
    // A focus move is an explicit mutation for the stale-async guard, so count it
    // (see layoutGeneration). Not via commit(): the TREE is untouched here, and
    // reconciling/re-persisting it would be wasted work on every pane click. The
    // early return above means only a REAL change counts — re-focusing the pane
    // that already holds focus must not invalidate an in-flight close.
    this.layoutGen++;
    this.applyFocusClass();
    // Focus just moved to a leaf the fit hid (#6429): queue a refit so the
    // protected-leaf rule mounts it again — focus must always land on something
    // rendered. Not via commit(): the tree is untouched, and reconcile is far
    // more than a focus move needs when the focused pane is already visible.
    // The refocus() the caller is about to run cannot land yet (#6562): the
    // pane's textarea is not rendered, so focus() no-ops and the keyboard
    // would stay wherever it was — the intent is consumed after the refit.
    if (this.displayTree && !findLeaf(this.displayTree, leafId)) {
      this.pendingRefocus = true;
      this.scheduleRefit();
    }
    // The focused pane's status becomes the header status.
    this.publishFocusedStatus();
    this.report();
  }

  private applyFocusClass(): void {
    for (const [id, pane] of this.panes) {
      pane.container.classList.toggle("af-pane-focused", id === this.focusedId);
    }
  }

  /** Asks the daemon to hold automated deliveries while this session's user has a
   *  partially typed line in the agent tab (#3024).
   *
   *  The verdict comes from the terminal (it is the only thing that sees the
   *  keystrokes) and the session identity from here (the terminal has none), but
   *  the POLICY is neither of theirs: `deferWhileAttached` in daemon/delivery.go
   *  holds exactly the sessions whose pause lease is held, so taking the same lease
   *  the attached TUI takes is what makes the two surfaces behave alike — one
   *  implementation, nothing to drift.
   *
   *  TAKING ONLY. The lease is one expiry per session with no record of who holds
   *  it, so a resume from here would clear an attached TUI's claim, or another
   *  window's, and re-open the window #1638 closed until that holder's next
   *  heartbeat. Letting it lapse costs at most one lease of extra hold and revokes
   *  nobody. It also makes these requests idempotent and order-free — a pause only
   *  pushes the expiry out — so two arriving out of order do what either would.
   *
   *  Best-effort by the same contract the TUI's heartbeat states: a failed RPC is
   *  swallowed, and the worst case is that a delivery lands mid-line as it does
   *  today. Reporting it would be noise about a degraded nicety, mid-keystroke. */
  private holdDeliveries(action: HoldAction): void {
    if (action !== "pause") {
      return;
    }
    const sessionID = this.sessionId;
    const token = this.token;
    if (!sessionID || token === null) {
      return;
    }
    void pauseStatusPoll(sessionID, token).catch(() => {});
  }

  private onPaneStatus(leafId: string, status: TerminalStatus, retryAt?: number): void {
    const pane = this.panes.get(leafId);
    if (pane) {
      pane.status = status;
      pane.retryAt = status === "reconnecting" ? retryAt : undefined;
    }
    // A status flip moves a tab in or out of openTabs; report() dedups when it
    // does not. It must run before onStatus: that callback updates the store
    // synchronously, and a reader looking at openTabs on a session switch has
    // to see THIS session's layout, not the previous one's.
    this.report();
    if (leafId === this.focusedId) {
      this.cb.onStatus(status, retryAt);
    }
  }

  private onPaneFocus(leafId: string, focused: boolean): void {
    if (focused) {
      if (this.blurTimer !== null) {
        window.clearTimeout(this.blurTimer);
        this.blurTimer = null;
      }
      // A click straight into a pane makes it the focused one.
      if (this.focusedId !== leafId) {
        this.focusPane(leafId);
      }
      this.termHoldsFocus = true;
      this.cb.onFocusChange(true);
      return;
    }
    // A blur: only report "focus left the terminal" once we know no OTHER pane
    // grabbed it (the A→B handoff blurs A before focusing B).
    if (this.blurTimer !== null) {
      window.clearTimeout(this.blurTimer);
    }
    this.blurTimer = window.setTimeout(() => {
      this.blurTimer = null;
      const active = document.activeElement;
      const stillInPane = active ? [...this.panes.values()].some((p) => p.host.contains(active)) : false;
      if (!stillInPane) {
        this.termHoldsFocus = false;
        this.cb.onFocusChange(false);
      }
    }, 0);
  }

  /** Fires onLayout when the focused tab, the shown-tab set, or the pane count
   *  changed — never on a no-op, so writing the store from it can't loop. */
  private report(): void {
    // Keep the focused-tab-id accurate FIRST — before the dedup guard below can bail.
    // report() follows every reconcile() and is the sole caller of the pure-focus path
    // (focusPane), so this is the one funnel that sees every way the focused tab can
    // change (#1901 Codex).
    this.syncFocusedTabId();
    // Voice input follows the active session and tab, not DOM focus (#8736): the
    // button and the permission prompt both take focus without changing either.
    voiceInput().shown(this.focusedVoiceTarget());
    // shown/open count the panes actually on screen (#6429): a leaf the fit
    // hid keeps its terminal but is neither shown nor answerable from its own
    // pane — its tab answers through the strip like any unpinned tab.
    const display = this.displayTree ?? this.tree;
    const shownTabs = display ? leaves(display).map((l) => l.tab) : [];
    // A tab counts as answerable only while its pane's stream is open: a
    // connecting/reconnecting pane shows the Connecting placeholder, not the
    // agent's question, so attention acknowledgement keys off openTabs.
    const openTabs = display
      ? leaves(display)
          .filter((l) => this.panes.get(l.id)?.status === "open")
          .map((l) => l.tab)
      : [];
    const focusedTab = this.focusedId ? (findLeaf(this.tree ?? { kind: "leaf", id: "", tab: 0 }, this.focusedId)?.tab ?? 0) : 0;
    // paneCount answers "how many panes EXIST", not "how many are on screen"
    // (#6563): the fit may hide every sibling, and close affordances that gate
    // on the visible count would vanish exactly when the layout still needs
    // one — the retained leaf count is what closePane's availability follows.
    const paneCount = this.tree ? leaves(this.tree).length : 0;
    const shownKey = `${shownTabs.join(",")}|${openTabs.join(",")}`;
    if (focusedTab === this.lastFocusedTab && shownKey === this.lastShown && paneCount === this.lastPaneCount) {
      return;
    }
    this.lastFocusedTab = focusedTab;
    this.lastShown = shownKey;
    this.lastPaneCount = paneCount;
    this.cb.onLayout({ focusedTab, shownTabs, openTabs, paneCount });
  }

  /** Recomputes the focused pane's CURRENT tab id (by stable daemon id) and records the
   *  tab focus is LEAVING onto the MRU. THE funnel for keeping the focused-tab-id
   *  accurate, run at the TOP of report() — before its dedup guard — so it fires on
   *  every path report() covers: an explicit focus move (focusPane), a same-shape
   *  session switch, an in-place tab-identity update, and a tab change whose onLayout is
   *  deduped.
   *
   *  Recording only AFTER the dedup guard (the original #1901 code) saw just the first
   *  case. report() dedups on the focused ORDINAL, and a session switch or an identity
   *  swap leaves the ordinal put while the tab beneath it changes — so the id went stale
   *  and a self-split's "other side" pick read a neighbour, or a foreign session's tab
   *  (#1901 Codex findings 1-5). Reading the id from the live tree+roster here, every
   *  time, is what makes a stale value unrepresentable.
   *
   *  It is self-contained (reads the tree, not a passed ordinal) so a session switch's
   *  forgetFocusHistory()+reconcile()+report() reinitializes lastFocusedTabId to the NEW
   *  session's focused tab: the cleared "" makes the first sync a fresh start, never
   *  recorded as if the new tab were previously focused. */
  private syncFocusedTabId(): void {
    const focusedTab = this.focusedId
      ? (findLeaf(this.tree ?? { kind: "leaf", id: "", tab: 0 }, this.focusedId)?.tab ?? -1)
      : -1;
    const current = focusedTab >= 0 ? (this.tabRealIds[focusedTab] ?? "") : "";
    if (current === this.lastFocusedTabId) {
      return; // the focused tab's identity is unchanged — nothing to record
    }
    if (this.lastFocusedTabId !== "") {
      this.tabMru = [this.lastFocusedTabId, ...this.tabMru.filter((id) => id !== this.lastFocusedTabId)];
    }
    if (current !== "") {
      // A tab is not part of its own history: leaving it here would offer the tab the
      // pane already shows as that pane's own companion. companionTab rejects it on the
      // way out, but a preference list holding the CURRENT tab is a trap for the next
      // reader of preferredTabs, which reads as "where focus has been".
      this.tabMru = this.tabMru.filter((id) => id !== current);
    }
    this.lastFocusedTabId = current;
  }

  /** The recently-focused tabs as CURRENT ordinals, most-recent first. An id that no
   *  longer resolves (its tab was closed) drops out rather than binding a stranger. */
  private preferredTabs(): number[] {
    return this.tabMru.map((id) => this.tabRealIds.indexOf(id)).filter((i) => i >= 0);
  }

  /** Clears the focus history (a session switch, or a logout). Deliberately does NOT
   *  touch lastFocusedTab: that one is report()'s dedup key, and resetting it would
   *  re-fire onLayout for an unchanged layout — the store write #1855 turns on. */
  private forgetFocusHistory(): void {
    this.tabMru = [];
    this.lastFocusedTabId = "";
  }
}
