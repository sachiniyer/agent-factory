// The attach terminal (#1592 Phase 5 PR4) — THE flagship: a live xterm.js pane
// over the daemon's binary WS PTY stream (session/ptybroker.go, daemon/ws_pty.go).
// It makes the web app a SECOND, non-Go client of the same multi-writer PTY plane
// the TUI/apiclient speak: it decodes the opcode-framed binary protocol with the
// TS codec (frame.ts, byte-identical to agentproto/frame.go) and renders it into
// xterm, sends keystrokes back as OpInput, and drives OpResize from a FitAddon.
//
// The three hard parts the plan calls out (design §4) are all handled here:
//
//   - Multi-writer resize (§4.1). The stream accepts INPUT/RESIZE from ANY
//     subscriber; the ONE cross-client conflict — size — is resolved server-side
//     by last-resize-wins with an authoritative MsgResize echo. So this client
//     drives resize from its own FitAddon but ALSO obeys the server's echo: on a
//     MsgResize it resizes xterm to the echoed size, never assuming its local fit
//     stuck (another tab may have resized after it).
//
//   - Reconnect + replay (§4.2/§4.3). The stream is a bounded ring with
//     ?since=<seq> replay. A browser WebSocket cannot read the X-Af-Stream-Seq
//     handshake header, so the broker also emits the start seq in-band as the
//     first frame (OpHello, PR1). This client seeds its absolute cursor from that
//     hello, advances it by each OpPTYOut's byte count (OpRepaint is per-subscriber
//     and NOT counted — design §4.2), and on any drop reconnects with
//     ?since=<cursor> to replay exactly the gap: no full re-render, no lost or
//     doubled bytes. Re-seeding the cursor from every hello also absorbs a ring
//     eviction (the broker clamps a too-old ?since up to its retained base).
//
//   - Keepalive (§4.4). The broker pings each subscriber; browsers answer WS pings
//     at the protocol layer, so there is no client keepalive to write — only the
//     reconnect loop for a socket that actually drops.
//
// It stays self-contained for the daemon's `default-src 'self'` CSP: xterm's JS is
// bundled by esbuild and its CSS is imported here so esbuild folds it into the
// same-origin dist/af-web.css — no CDN, no off-origin fetch. (xterm's DOM renderer
// injects dynamic <style> elements for glyph dimensions and theme colors, which a
// bare `default-src 'self'` blocks; the served policy adds `style-src 'self'
// 'unsafe-inline'` to permit them while keeping every FETCH same-origin — see
// daemon/webserve.go.)

import { isUserInput } from "./user-input.js";
import { TerminalKeybar } from "./terminal-keybar.js";
import { voiceInput, type VoiceTarget } from "./voice-input.js";
import { FitAddon } from "@xterm/addon-fit";
import { type IMarker, type ITheme, Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { copyText, handleClipboardKeydown, handleTerminalCopy } from "./clipboard.js";
import { flashNotice } from "./flash_notice.js";
import { chunkLoader, importLazyChunk } from "./chunk_loader.js";
import { imagePasteHandler } from "./image_paste_slot.js";
import { icon } from "./icon.js";
import { isFindChord } from "./terminal_find_words.js";
import type { FindBar } from "./terminal_find.js";
import { decode, encode, inputFrame, Op, resizeFrame } from "./frame.js";
import { MidLineHold, type HoldAction } from "./delivery_hold.js";
import { PendingInput } from "./pending_input.js";
import {
  hasVisibleTerminalGeometry,
  shouldRefitVisibleTerminal,
  shouldRestoreViewport,
  terminalUserScrollPlan,
  type TerminalUserScrollSource,
  viewportAnchorLine,
  viewportMarkerOffset,
} from "./terminal-geometry.js";
import {
  historyWheelPlan,
  invertTerminalMouseOverride,
  lineContentColumns,
  terminalCellAtPoint,
  terminalMouseOverride,
  terminalMouseOverrideHeld,
  type TerminalMouseOverride,
  type TerminalWordRange,
  textFromCells,
  TOUCH_LONG_PRESS_MS,
  touchPressStillHeld,
  touchScrollClaimsGesture,
  wordRangeAtColumn,
  wrappedCellPosition,
} from "./terminal-mouse.js";
import { TouchScroll } from "./touch-scroll.js";
import type { StreamEndpoint } from "./stream_endpoint.js";
import { terminalSurface } from "./components.js";
import { currentXtermTheme } from "./theme.js";
import { terminalLinkHandler } from "./terminal_links.js";
import {
  stepTerminalFontSize,
  subscribeTerminalFontSizes,
  terminalFontSizeFor,
} from "./terminal-font.js";
import { phoneMedia } from "./phone.js";

// ── #6964 stray-writer trace (opt-in diagnostics) ─────────────────────────────
// The shared PTY is last-resize-wins, so ONE stray OpResize — from any client's
// fit machinery, or adopted broker-side — un-writes a concession, and the echo
// it produces names no author. A page opts in by setting window.__afTermDiag
// (the selftest installs it with addInitScript before the bundle's first fit);
// every arm, delivery, decision and write of this terminal's resize machinery
// then lands on window.__afTermTrace with a performance.now() stamp and the
// stack-trimmed call site, so a late write names the code that produced it.
// Production never sets the flag: diag() reads one property and returns.
interface TermDiagEntry {
  t: number;
  id: number;
  ev: string;
  d?: unknown;
  site: string;
}
interface TermDiagHost {
  __afTermDiag?: boolean;
  __afTermTrace?: TermDiagEntry[];
}
let termDiagSeq = 0;
const TERM_DIAG_LIMIT = 4000;

/** Trims an Error stack to the three frames under diag(): [0] is "Error",
 *  [1] termDiagSite, [2] diag() itself — what follows is the event's call site,
 *  which is what names the armer behind an arm or the signal behind a fit. */
function termDiagSite(): string {
  const stack = new Error().stack ?? "";
  return stack
    .split("\n")
    .slice(3, 6)
    .map((line) => line.trim().replace(/^at /, "").replace(/\s*\(.*$/, ""))
    .join("<-");
}

/** The attach terminal's connection state, surfaced for a small status line. */
export type TerminalStatus = "connecting" | "open" | "reconnecting" | "exited";

export interface TerminalCallbacks {
  /** Fired on every connection-state change, for the pane's status indicator. */
  /** `retryAt` (epoch ms) accompanies a "reconnecting" that has an attempt scheduled (#6430). */
  onStatus(status: TerminalStatus, retryAt?: number): void;
  /** Fired when the terminal gains/loses the keyboard (xterm's helper textarea
   *  focus/blur), so index.ts can keep its nav-vs-terminal mode (#1693) in sync
   *  with real DOM focus — e.g. a mouse click straight into the terminal. */
  onFocusChange(focused: boolean): void;
  /** Fired when the user's mid-line state changes what should happen to the
   *  daemon's pause lease (#3024). The terminal knows whether a line is partially
   *  typed; only its owner knows which session to address, so the RPC lives there.
   *  Optional: a pane with no session identity (the config assistant) simply omits
   *  it and no lease is taken. */
  onDeliveryHold?(action: HoldAction): void;
  /** A session tab's terminal offers find (#8954); the bar goes in its pane,
   *  just before the host. Without it the chord stays the program's. */
  offersFind?: boolean;
  /** The find bar gained or lost the keyboard: its pane becomes the focused one
   *  (without the terminal taking the keyboard), and voice input re-reads its target. */
  onFindFocus?(focused: boolean): void;
}

/** Monotonic milliseconds for the delivery-hold deadlines (#3024).
 *
 *  performance.now() rather than Date.now() because these are DURATIONS, and a
 *  wall clock can move. A backward correction while the user composes makes the
 *  next timestamp earlier than the last renew, so the renew stops firing and the
 *  daemon's three-second lease lapses over a live draft; a large forward jump makes
 *  tick() read a just-touched draft as idle and drop the hold. Neither is exotic on
 *  a VM whose host corrects its clock. performance.now() is monotonic and immune to
 *  both. Falls back to Date.now() only where performance is absent, which no
 *  supported browser is — the fallback exists so a non-browser test context cannot
 *  crash on it. */
function holdClockMs(): number {
  return typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now();
}

const BACKOFF_BASE_MS = 500;
const BACKOFF_MAX_MS = 10_000;
// Debounce the fit→OpResize send so dragging a window edge sends one resize on
// settle, not one per animation frame. The server echoes the winning size back.
const RESIZE_DEBOUNCE_MS = 120;

/** The timer twin every scheduled activation fit arms alongside its rAF. rAF
 *  callbacks starve outright on a page the compositor has parked — exactly the
 *  state a multi-client strand needs repair during — while timers still fire
 *  (throttled, not dropped), so the reclaim cannot be lost with the frame. */
const VISIBLE_FIT_TIMER_MS = 250;

/** Bound on how many delivered attempts a scheduled fit may retry when xterm
 *  cannot yet measure the host (metrics mid-invalidation, element mid-move).
 *  The no-polling design still holds: a genuinely hidden pane reports settled
 *  and the intersection observer owns its retry — this covers only a host that
 *  HAS geometry whose measurement failed transiently. */
const VISIBLE_FIT_MAX_ATTEMPTS = 60;

/** A foreign authoritative echo that repeats the same grid inside this window is
 *  an insistent writer — a live peer whose host genuinely disagrees, or the
 *  broker re-adopting a pane's tmux-measured size on every repaint capture.
 *  Last-resize-wins lets it prevail rather than ping-ponging resize frames
 *  between clients forever. The same grid repeated after the window is a fresh
 *  contest: one stale write must not strand an active pane's grid for good. */
const FOREIGN_ECHO_YIELD_MS = 1500;

// How many wrapped rows either side of the pressed one a long press will read. It
// bounds work done synchronously in touchstart for EVERY touch; see snapshotPress.
const TOUCH_PRESS_MAX_ROWS = 32;

// The default cell pitch halves at the phone breakpoint (#5492): 13px gives a
// ~390px viewport only ~50 columns, so agent TUIs wrap or truncate; at phone
// pixel densities 6.5px stays legible. The breakpoint is the ONE the mobile
// layout already uses — phone.ts's PHONE_MEDIA_QUERY, which ui.ts,
// terminal-keybar.ts, and appbarControls() hold too — so the terminal crosses
// with the rest of the shell rather than on a width of its own.
//
// Since #5500 those defaults are only the fallback: the persisted
// web.terminal_font_size_* config values (already landed by the time a
// terminal is constructed — connect() awaits the config read) are what this
// returns, and terminal-font.ts holds them and the shared subscription.

/** The xterm font size for a viewport's device class — the persisted value,
 *  or the #5492 defaults when the config carries none. */
export function terminalFontSize(phone: boolean): number {
  return terminalFontSizeFor(phone);
}

/** A long press resolved at touchstart: the flattened wrapped block, the index the
 *  finger landed on, and the grid it was all read against. */
interface TouchPressSnapshot {
  cells: string[];
  index: number;
  firstRow: number;
  cols: number;
  bufferType: "normal" | "alternate";
}

interface PendingViewportAnchor {
  /** A marker follows the actual line while inactive output shifts the buffer. */
  marker: IMarker | null;
  /** Absolute fallback for a buffer where xterm cannot register a marker. */
  line: number;
  /** A reader already at the bottom should follow new output to the new bottom. */
  atBottom: boolean;
}

// Pointer-input design notes. The bundle is built unminified and ships comments
// inside class bodies against the perf gzip budget (events.ts documents the same
// convention), so the long explanations for the pointer handlers live here at
// module level, where the bundler drops them; the members keep one-line
// pointers.
//
// Touch scrolling (#2681/#2682/#4982): application mouse mode switches xterm's
// OWN touch scrolling off — both of its touch listeners return early while
// mouse events are active — and nothing takes over: the finger is on the
// screen, and the .xterm-viewport holding the scrollback is that screen's
// SIBLING, so the browser has no ancestor to pan. A phone loses scrollback
// entirely the moment an agent enables mouse tracking, and unlike the wheel
// (#2681) it has no modifier to escape with. So af scrolls history itself: on
// the NORMAL buffer a claimed one-finger drag moves xterm's scrollback
// (touchScrollClaimsGesture, sub-row travel carried in
// scrollRem). The drag is terminal-owned, the tap still reaches the
// application — only the move is ever cancelled, never the touchstart a tap's
// compatibility mouse events depend on.
//
// On the ALTERNATE buffer there is no scrollback for that path to move, so when
// the application owns the wheel — applicationOwnsWheel: VT200, drag, or
// any-event, never DECSET 9/X10 which cannot report wheel — the claimed drag is
// delivered to the application as wheel reports instead, one report per whole
// line of travel (#4982). The reports are NOT encoded here: reportTouchWheel
// dispatches one synthetic WheelEvent per line — deltaMode DOM_DELTA_LINE,
// coordinates at the finger — on term.element, where xterm bound its reporting
// wheel listener for the active protocol. The bytes therefore travel the same
// sendEvent → CoreMouseService.triggerMouseEvent chain a real wheel takes:
// protocol gating, encoding (SGR 1006, the X10/UTF-8 legacy form, pixel
// coords), and the reported cell are whatever xterm resolves — button 64 up /
// 65 down by construction, indistinguishable from a wheel since one DOM event
// per line is the wheel's own cadence. The plan's sign convention is already
// the wheel's: a finger moving UP the screen (positive lines) is wheel-down, a
// downward finger wheel-up. onWheel ignores the untrusted synthetics so the
// bridge is never read as a user scroll (no viewport reconcile, no escape-hint
// flash).
//
// Click-vs-selection modifier inversion (#2787): the inversion runs in the
// CAPTURE phase on the pane host, so it lands before both of xterm's mousedown
// listeners — they sit on xterm's own element, a descendant — and therefore
// before either reads the modifier. Mousedown ONLY: mouseup carries xterm's
// alt-click-moves-cursor gesture, which reads the same altKey, so a synthetic
// Option there would fire cursor-movement sequences into the PTY on every plain
// click — and it is unnecessary besides, since xterm registers its PTY
// mouseup/mousedrag forwarders inside the mousedown branch the inversion
// already diverts, and the selection drag that replaces it is driven by
// document listeners that read no modifier at all. Mouse pointers ONLY: the
// inversion trades a plain click for a selection and hands the click back
// behind a modifier — a trade a touch device cannot take, because it has no
// modifier to hold, so inverting a tap would leave a phone with NO way to click
// a mouse-driven TUI at all; touch does not need the trade either, its drag
// (scroll) and tap (click) already separating without one. Once a mouse drag is
// handed off, onHandedOffDragModifier keeps stripping the modifier from
// move/release — xterm forwards those from document-level listeners and encodes
// each event's OWN modifiers into the report, so stripping only the mousedown
// would hand a mouse-aware TUI an incoherent sequence: an unmodified press
// followed by a Shift/Alt-flagged drag and release. The modifier is af's escape
// hatch, not input the user aimed at the application, so it must not arrive as
// a modified-click binding — and it strips only while a handed-off drag is in
// flight, because with the modifier NOT held the drag is a selection whose
// mouseup must keep its true altKey for alt-click-moves-cursor.

/** Pasting an image (#8902) is a lazy chunk, loaded the first time one is pasted,
 *  dropped or picked. */
const loadImagePaste = chunkLoader(() => importLazyChunk<typeof import("./image_paste.js")>("./lazy/image-paste.js"));

/** Find in a terminal (#8954) is a lazy chunk, loaded the first time a find bar opens. */
const loadFind = chunkLoader(() => importLazyChunk<typeof import("./terminal_find.js")>("./lazy/terminal-find.js"));

/** Takes an image pasted with no text beside it (text wins) or dropped on
 *  `host`, until `signal` aborts (#8902). Only a Files transfer is taken, so a
 *  tab drag (its own MIME type) never collides with the split's drop zones. */
export function takeImages(host: EventTarget, signal: AbortSignal, images: (files: File[]) => void): void {
  const take = (e: Event): void => {
    const d = (e as ClipboardEvent).clipboardData ?? (e as DragEvent).dataTransfer;
    if (!d?.types.includes("Files") || (e.type == "paste" && d.getData("text"))) return;
    e.preventDefault();
    // A taken paste must not reach xterm's own listeners below: xterm ignores
    // defaultPrevented and would send an empty bracketed paste first, which
    // Claude Code reads as "use your own clipboard".
    if (e.type != "dragover") { e.stopImmediatePropagation(); images([...d.files]); }
  };
  for (const t of ["paste", "dragover", "drop"]) host.addEventListener(t, take, { capture: true, signal });
}

/**
 * One live attach terminal bound to a container element. Construct it with the
 * bearer token and a StreamEndpoint (which daemon PTY to render), and it owns
 * everything from there: the xterm instance, the WS to the endpoint's URL, the
 * fit/resize wiring, and a self-healing reconnect loop. Call dispose() to tear it
 * all down (on selection/tab change, logout, or closing the config-assistant pane).
 * One instance per attached endpoint — selecting a different session OR switching
 * tabs disposes this and builds a fresh one, so scrollback and the replay cursor
 * (which are per-tab on the broker) never bleed across tabs (#1592 Phase 5 PR7).
 */
export class AttachTerminal {
  private readonly term: Terminal;
  private readonly fit: FitAddon;
  private readonly keybar: TerminalKeybar;
  /** Voice input (#8736) types into this terminal through the Paste key's path. */
  /** The last input was dictation (#8736): set after its paste, whose onData
   *  fires synchronously, and cleared by any later input. */
  private dictated = false;
  /** Counts the user's own input to the terminal (#8797, isUserInput): voice
   *  input freezes the words it is still correcting when this moves. */
  private inputSeq = 0;
  /** The user's last input ended a line: voice's next words get no leading space. */
  private lineStart = false;
  private userInputSent(data: string): void {
    this.dictated = false;
    this.inputSeq += 1;
    this.lineStart = /[\r\n]$/.test(data);
  }
  readonly voiceTarget: VoiceTarget = {
    paste: (text) => { this.keybar.sendPaste(text, true); this.dictated = true; },
    erase: (count) => { this.keybar.sendErase(count); this.dictated = true; },
    mark: () => this.inputSeq,
    lineStart: () => this.lineStart,
    continues: () => this.dictated,
    notice: (message) => flashNotice(message),
    focus: () => this.focus(),
    sheet: (copy) => this.keybar.openDictationSheet(copy),
  };
  /** The phone's Add photo button (#8927): picked images go up and their paths
   *  are pasted into this terminal; null where it takes no images. */
  photoTarget(): ((files: File[]) => void) | null {
    const images = this.keybar.images;
    return images ? (files) => images(files) : null;
  }
  private readonly enc = new TextEncoder();
  /** The open find bar (#8954), and whether it holds the keyboard. While it
   *  does, the terminal is not refit: the soft keyboard and the keybar it hides
   *  must not resize the program's terminal, and dictation has no target. */
  private findBar: FindBar | null = null;
  private findFocused = false;
  /** Set by dispose. Not `stopped`: an exited terminal still holds its lines. */
  private disposed = false;
  /** Whether this terminal offers find: a session tab's, not the config assistant's. */
  get findable(): boolean { return this.cb.offersFind === true; }
  findHasFocus(): boolean { return this.findFocused; }
  /** Opens the find bar, or gives an open one the keyboard. Sends nothing to
   *  the program. */
  /** Keys typed between the chord and the bar's first appearance, while its
   *  chunk loads: they belong to the box, never to the program. null when no
   *  load is pending. */
  private findTyped: string | null = null;
  openFind(): void {
    if (!this.findable || this.disposed) return;
    if (this.findBar) { this.findBar.focus(); return; }
    if (this.findTyped === null) this.findTyped = "";
    loadFind((m) => {
      this.findBar = m.openFindBar({
        term: this.term,
        host: this.container,
        icon: (name) => icon(name),
        onFocusChange: (focused) => {
          this.findFocused = focused;
          if (focused) voiceInput().release(this.voiceTarget);
          else this.scheduleVisibleFit();
          this.cb.onFindFocus?.(focused);
        },
        onClose: (refocus) => {
          this.findBar = null;
          if (refocus && !this.disposed) this.focus();
        },
      });
      const typed = this.findTyped ?? "";
      this.findTyped = null;
      this.findBar.focus();
      if (typed) this.findBar.type(typed);
    }, () => !this.disposed && !this.findBar && this.findTyped !== null, () => {
      this.findTyped = null;
      flashNotice("Could not load find · try again");
    });
  }
  /** Aborted on dispose: removes the image paste/drop listeners (#8902) and the
   *  paste one held for find (#8956). */
  private readonly imageListeners = new AbortController();
  // Type-ahead: what was typed while the socket was down, replayed on open
  // (#2811). Held here rather than dropped in send().
  private readonly pendingInput = new PendingInput();
  /** Mid-line tracking for the delivery hold (#3024). See delivery_hold.ts — the
   *  hold POLICY is the daemon's; this only reports whether a line is in progress. */
  private readonly midLine = new MidLineHold();
  private midLineTimer: number | null = null;
  private readonly ro: ResizeObserver;
  private readonly io: IntersectionObserver;
  private readonly diagId = ++termDiagSeq;
  // The app's one phone breakpoint — ui.ts, terminal-keybar.ts, and
  // appbarControls() hold the same query. It picks the halved default pitch
  // (#5492) at construction, and its "change" listener re-fits across it.
  private readonly phone = phoneMedia();

  private ws: WebSocket | null = null;
  private stopped = false;
  private everOpened = false;
  private retry = 0;
  private initialConnectStarted = false;
  private reconnectTimer: number | null = null;
  private resizeTimer: number | null = null;
  private visibleFitFrame: number | null = null;
  private visibleFitTimer: number | null = null;
  private visibleFitAttempts = 0;
  /** Stamped into every armed fit delivery and advanced on each concession.
   *  cancelVisibleFitFrame clears the armed handles, but a callback the browser
   *  already dispatched — an rAF mid-flight, a debounce timer on its way to the
   *  queue — cannot be recalled: it lands ~one frame after the yield and would
   *  refit the emulator off the authoritative grid and write the conceded size
   *  back out (#6964). A delivery stamped before the concession does nothing at
   *  all: it must not even touch the pair's handles, which may already point at
   *  newer work. */
  private fitEpoch = 0;
  /** Whether this page is currently unpaintable, detected the only way the
   *  platform exposes it: a scheduled fit whose armed rAF never ran and whose
   *  250ms timer had to deliver instead. An occluded page keeps
   *  visibilityState='visible' while its frames starve — document.hidden is
   *  not a sufficient probe — so the starved frame IS the parked signal. A
   *  parked page must never write the shared PTY grid: with no user present its
   *  resizes cannot be activations, and a parked client stealing the grid is
   *  the multi-window hazard the reclaim semantics exist to prevent. Cleared by
   *  any genuinely page-coupled signal — a delivered frame, an observer
   *  callback, window focus, or a TRUSTED input event.
   *
   *  Null until the first probe delivery classifies the page — UNKNOWN, not
   *  "not parked": a socket that opens inside the probe window (the onopen
   *  force-resize included) must not let a write through on the default, or a
   *  terminal constructed on an occluded page would stamp its grid onto the
   *  shared PTY before its frames had a chance to starve. Every signal that
   *  writes a boolean here IS itself a classification. */
  private parked: boolean | null = null;
  private viewportRestoreFrame: number | null = null;
  private readonly mouseOverride: TerminalMouseOverride;
  private readonly mouseCaptureHint: HTMLDivElement;
  private readonly pointerHint: string;
  private readonly wheelHint: string;
  private mouseCaptureHintTimer: number | null = null;
  private mouseOverrideKeyHeld = false;
  private handedOffDrag = false;
  private historyWheelRemainder = 0;
  private scrollRem = 0;
  private readonly fling = TouchScroll(holdClockMs);
  // Coast ticks that applied scroll px, mirrored onto the host as
  // data-af-coast-applied, with the count at the last stop beside it as
  // data-af-coast-stop-count. The selftest's mid-coast press asserts the stop
  // against these rather than scrollTop: xterm flushes scrollLines to the DOM a
  // painted frame after the buffer moves, so a press-time DOM read sits a whole
  // coast tick stale — the master sighting measured 68px, exactly one tick that
  // was applied BEFORE the stop landed (#5020).
  private coastApplied = 0;
  private coastStopCount = 0;
  private coastLiveStops = 0;
  // Where the gesture started, and whether it has since travelled far enough to be a
  // scroll rather than a tap. Until it has, the touch is left entirely alone. The
  // origin serves the long press too (#2849): both gestures are decided against the
  // point the finger went down on, by the same threshold.
  private touchOriginX = 0;
  private touchOriginY = 0;
  private scrollClaimed = false;
  // The pending long press, and whether it has already acted on this gesture — a copy
  // has to swallow the compatibility click the same touch would otherwise fire.
  private touchLongPressTimer: number | null = null;
  private touchCopyFired = false;
  // The cell the finger went down on, resolved AT TOUCHSTART and in absolute buffer
  // coordinates. Resolving it when the timer fires would read the viewport half a
  // second later, and under live output the row the finger is on has scrolled by
  // then — copying whatever slid beneath it instead of what was pressed.
  // The press, READ WHEN THE FINGER LANDS: the whole wrapped block it fell in, and
  // where in that block it fell. Resolving the text at touchstart instead of when the
  // timer fires is what makes the copy immune to everything the terminal can do
  // during the hold — a trim, an in-place rewrite by a progress bar, an
  // alternate-screen TUI scrolling underneath, a reflow. Each of those was a separate
  // way to copy the wrong text while looking like it worked; none of them can reach a
  // snapshot. What is resolved late is only the HIGHLIGHT, which is cosmetic and is
  // skipped when the live grid no longer matches.
  private touchPress: TouchPressSnapshot | null = null;
  private touchPressMarker: IMarker | null = null;
  // One-shot, armed by a recognised press: it suppresses the menu THAT touch provokes
  // and nothing else — a keyboard menu (Shift+F10, the Menu key, assistive tech)
  // arrives with no pointer event to re-scope it.
  private suppressNextContextMenu = false;
  // Text the press selected, waiting for the finger to lift. The clipboard write has
  // to happen in the touchend handler: Safari only honours it from a trusted
  // user-gesture task, and a setTimeout callback is not one.
  private touchCopyPending: string | null = null;
  // Whether the gesture in flight came from a finger, read off the pointer event that
  // precedes the browser's compatibility mouse events (onPointerDown).
  private lastPointerWasTouch = false;
  // Incremented only by an actual user scroll input while a peer-owned anchor is
  // pending. Output and resize reflows can move viewportY too, so position deltas
  // alone do not prove that a user intended to override the saved reading line.
  private userScrollRevision = 0;

  // The absolute replay cursor: seeded from OpHello, advanced by OpPTYOut byte
  // counts (never by OpRepaint). `seeded` gates whether a reconnect can pass a
  // real ?since; the first connect omits it (live tail + a fresh-screen repaint).
  private cursor = 0n;
  private seeded = false;
  // The last size we told the server, so we don't re-send an unchanged fit and so
  // an authoritative echo that matches is a no-op.
  private lastRows = 0;
  private lastCols = 0;
  // A force write that could not leave — dropped before the parked
  // classification landed, or withheld by a parked/hidden page — is still owed
  // as a CLAIM, not just as a size: the flush that eventually carries it is an
  // ordinary deduped write, and applyEchoedSize credits lastRows/lastCols from
  // every echo. When the subscribe replay carries the same grid the claim was
  // about to assert (the pane's own fit already matched the authority), the
  // credit lands first and the deferred write dedups to nothing — the claim
  // evaporates without a frame ever reaching the broker (#6635, run
  // 42361281090: B's subscribe claim never produced its echo). The flag rides
  // onto the next write attempt and survives until ANY frame leaves, a yield
  // concedes it, or a new socket starts the epoch over.
  private owedForceResize = false;
  // When this pane last re-contested each foreign authoritative grid. A repeat
  // of the same foreign grid inside FOREIGN_ECHO_YIELD_MS is an insistent
  // writer and wins unchallenged; anything else gets one reclaim. The history
  // is per-grid, not last-only: alternating peers (three visible clients
  // fitting the shared PTY to different hosts) would otherwise overwrite each
  // other's contest record and reclaim every echo — an indefinite resize
  // ping-pong. Entries older than the window are pruned on each use.
  private contestedEchoes = new Map<string, number>();
  // Whether this connection has consumed its subscribe admission — the FIRST
  // delivered echo after (re)connect, divergent or not. The broker replays the
  // current authority to every fresh subscriber, so that echo is the grid the
  // world already had, not a contested answer to a claim this pane had not yet
  // made. Recording it would let the peer's FIRST real answer to our claim read
  // as a repeat inside the yield window — the activation would stand down to
  // the grid it was meant to take (#6635, the #2347 recurrence). Spending it
  // only on a divergent echo has the mirror defect: a pane that already owns
  // the authority sees its replay as a no-op, so the peer's first real write
  // takes the admission's pass instead, leaves the contest record un-seeded,
  // and the peer's counter reads as a fresh sighting this pane re-claims —
  // landing on the peer as the repeat it then yields to (#6635, the
  // 2026-11-06 recurrence).
  private admittedEcho = false;
  // A peer resize can temporarily collapse this client's scrollback (for example,
  // 60 lines fit in a peer's 111-row grid). Anchor the actual visible buffer line,
  // not a one-time distance from the bottom: output can keep arriving while this
  // client is inactive. Null means no peer-owned grid is pending reconciliation.
  private pendingViewport: PendingViewportAnchor | null = null;
  private exited = false;
  private unsubscribeFontSizes: (() => void) | null = null;

  // A peer is allowed to resize the one shared PTY and every client obeys that
  // authoritative echo. When this window becomes active again, its visible host
  // becomes the local writer: refit once instead of leaving a peer-sized emulator in
  // an unchanged container until the user physically resizes the window (#2347).
  //
  // A user-coupled activation does two things, not one: it un-parks the page
  // AND starts a new contest epoch. contestedEchoes timestamps are wall-clock
  // only, so a foreign grid echoed again inside FOREIGN_ECHO_YIELD_MS reads as
  // an insistent writer no matter when the sighting was recorded — including
  // sightings from BEFORE this activation, which are not answers to the claim
  // it is about to produce but the previous contest's echoes arriving late.
  // Counting them stands the fresh activation down to the very write it was
  // meant to take (#6635, run 42370084465: the counter-echo landed ~16ms after
  // the activation claim, ~820ms after the pre-claim sighting, and the yield
  // branch stranded the pane on the peer's rows). Only signals the platform
  // ties to a user qualify — trusted input, window focus, a real visibility
  // or phone-boundary change. Observer and layout deliveries (Intersection-
  // Observer, ResizeObserver, the scheduled-fit pair) wake a page without
  // user intent and must not erase a concession another client just won.
  private noteActivation(): void {
    this.diag("activate");
    this.parked = false;
    this.contestedEchoes.clear();
  }
  private readonly onWindowFocus = (): void => {
    this.diag("sig-wfocus");
    this.noteActivation();
    this.scheduleVisibleFit();
  };
  private readonly onWindowBlur = (): void => {
    // A modifier released in another tab/window never sends this terminal keyup.
    this.mouseOverrideKeyHeld = false;
    // Nor does a button released there send this window a mouseup, which would
    // otherwise strand the drag's document listeners until the next release.
    this.endHandedOffDrag();
  };
  private readonly onVisibilityChange = (): void => {
    if (document.visibilityState === "visible") {
      this.diag("sig-vis");
      this.noteActivation();
      this.scheduleVisibleFit();
    } else {
      this.mouseOverrideKeyHeld = false;
    }
  };
  // A crossing of the phone boundary re-picks the default pitch (#5492) —
  // a phone rotated, or a desktop window dragged narrow and back.
  private readonly onPhoneChange = (): void => {
    this.diag("sig-phone");
    // A media-query change cannot evaluate without layout — the page is awake,
    // and the viewport change that triggered it is a real user resize.
    this.noteActivation();
    this.applyDeviceFontSize();
  };
  // Entering a pane is the earliest reliable activation signal for side-by-side
  // clients: reconcile before the wheel gesture arrives so xterm can consume that
  // first gesture rather than making the user scroll twice.
  private readonly onPointerEnter = (event: PointerEvent): void => {
    this.diag("sig-enter", { trusted: event.isTrusted });
    if (event.isTrusted) {
      this.noteActivation();
    }
    this.fitVisibleHost();
  };
  // A scroll can target an already-focused window after another client resized the
  // PTY without the pointer ever leaving this pane. Capture repairs that less-common
  // path; pointer entry above handles the ordinary first gesture. The pending-peer
  // gate makes every ordinary input a no-op before even measuring layout.
  private readonly onWheel = (event: WheelEvent): void => {
    if (!event.isTrusted) {
      // The touch→wheel bridge's synthetics are not a user scroll (#4982).
      return;
    }
    this.noteActivation();
    // A real wheel is a new scroll intent — the coast must not fight it.
    this.stopCoast();
    this.handleUserScroll("wheel");
    if (
      !terminalMouseOverrideHeld(event, this.mouseOverride) &&
      !this.mouseOverrideKeyHeld &&
      this.applicationOwnsWheel()
    ) {
      this.showMouseCaptureHint(this.wheelHint);
    }
  };
  private readonly onTouchStart = (event: TouchEvent): void => {
    // Eligibility is settled once, at the start of the gesture. A touch whose target
    // is the viewport itself is a scrollbar drag the browser already handles — the
    // same discriminator onPointerDown reads below, and taking it over would scroll
    // BACKWARDS, since a thumb follows the finger while the content opposes it.
    const onScrollbar = event.target === this.container.querySelector(".xterm-viewport");
    const press = event.touches.length === 1 && !onScrollbar ? event.touches[0] : null;
    // Finger-down is tap-to-stop (#5020).
    this.stopCoast();
    this.touchOriginX = press?.clientX ?? 0;
    this.touchOriginY = press?.clientY ?? 0;
    this.scrollRem = 0;
    this.scrollClaimed = false;
    if (press) this.fling.push(press.clientY);
    // Through the shared discard, so a press the timer already staged loses its
    // SELECTION too. A second finger arriving on a held press lands here, and a
    // pinch that left the highlight behind would be claiming a copy that never
    // happened — in application mouse mode nothing else would clear it.
    this.cancelTouchLongPress();
    this.discardPendingTouchCopy();
    this.disposeTouchPressMarker();
    this.touchPress = press ? this.snapshotPress(press.clientX, press.clientY) : null;
    if (this.touchPress) {
      this.touchPressMarker = this.registerPressMarker(this.touchPress.firstRow);
      this.startTouchLongPress();
    }
  };
  private readonly onTouchEnd = (): void => {
    this.cancelTouchLongPress();
    this.suppressNextContextMenu = false;
    this.disposeTouchPressMarker();
    // Browsers that DO deliver a lift copy here; the ones that answer a held touch
    // with a compatibility click instead have already copied there. Whichever runs
    // first consumes the pending text, so the copy happens exactly once.
    this.flushTouchCopy();
    // Only claimed drags coast; a stale frame is harmless — tick() reads real dt.
    if (this.scrollClaimed && this.fling.release()) window.requestAnimationFrame(this.onCoastFrame);
  };
  /**
   * The browser taking the gesture away — and the ONLY signal it gives when it does.
   *
   * A press that turns into a scroll is not delivered as touchmove here: recording a
   * real one gives `touchstart` then `pointercancel`, with no move in between, so a
   * discard wired to movement never runs and the staged copy would land on the lift
   * of a gesture the user finished as a scroll. A cancel is therefore a takeover, and
   * a takeover drops both the copy and the selection that promised it.
   */
  private readonly onTouchCancel = (): void => {
    // The browser owns the gesture now; its samples must not seed a later one.
    this.stopCoast();
    this.scrollClaimed = false;
    this.cancelTouchLongPress();
    this.suppressNextContextMenu = false;
    this.disposeTouchPressMarker();
    this.discardPendingTouchCopy();
  };

  /** Writes the text a recognised press staged, once, from whichever trusted event
   *  the browser actually delivered. */
  private flushTouchCopy(): void {
    const pending = this.touchCopyPending;
    this.touchCopyPending = null;
    if (pending !== null) {
      this.copyToClipboard(pending);
    }
  }
  // …and the menu that cancellation was announcing is not wanted either: it would
  // cover the selection with an OS menu whose Copy acts on a DOM selection xterm
  // never makes (#2849). Suppressed ONLY for a press af has already acted on, so a
  // desktop right-click keeps the browser's menu.
  private readonly onContextMenu = (event: MouseEvent): void => {
    // ONE SHOT, consumed here. Anything longer-lived suppresses menus this gesture
    // never provoked: a right-click after a touch copy on a touchscreen laptop, and —
    // since they arrive with no pointer event at all — a keyboard menu from Shift+F10,
    // the Menu key, or assistive technology, whose Copy route is the very thing the
    // rest of this file is trying to give people.
    if (!this.suppressNextContextMenu) {
      return;
    }
    this.suppressNextContextMenu = false;
    event.preventDefault();
  };
  private readonly onTouchMove = (event: TouchEvent): void => {
    if (event.isTrusted) {
      this.noteActivation();
    }
    this.handleUserScroll("touch");
    const touch = event.touches[0];
    const moved = event.touches.length !== 1 ||
      !touchPressStillHeld(this.touchOriginX, this.touchOriginY, touch?.clientX, touch?.clientY);
    if (moved) {
      // The finger left the spot it pressed on, so this gesture is a scroll (or a
      // pinch) rather than a press. Both readings cannot be live at once — and that
      // includes a press the timer ALREADY recognised: without discarding it, a
      // slow-starting scroll would still overwrite the clipboard on lift with a token
      // the user has since scrolled away from.
      this.cancelTouchLongPress();
      this.discardPendingTouchCopy();
    }
    if (!this.fling.active) {
      return;
    }
    if (event.touches.length !== 1) {
      // A second finger arrived: hand the REST of this gesture to the browser rather
      // than scrolling by a pinch's motion or by the distance it covered untracked.
      // Unclaiming it also keeps its lift from starting a coast it never drove.
      this.stopCoast();
      this.scrollClaimed = false;
      return;
    }
    const y = touch.clientY;
    // Sample every move, claimed or not: the estimator needs the approach in the slop.
    const px = this.fling.push(y);
    if (!this.scrollClaimed) {
      if (!touchScrollClaimsGesture(this.touchOriginY, y)) {
        // Still within a tap's wobble. Leaving the event ALONE is the point: claiming
        // it would cancel the touch, and a cancelled touch fires no compatibility
        // mouse events — so an unsteady tap would stop reaching the application while
        // a perfectly still one kept working.
        return;
      }
      this.scrollClaimed = true;
    }
    // Once claimed, the origin fields track the live finger — reports carry the
    // cell under it, and at lift they hold the release cell for the coast.
    this.touchOriginX = touch.clientX;
    this.touchOriginY = y;
    this.applyTouchScrollPx(px);
    // Claim the pan. Left to the browser it chains out to the document, which toggles
    // the URL bar, resizes .af-app and refits the terminal mid-gesture (#2493) — and
    // an uncancelled drag can still synthesize the compatibility mouse events the
    // application would read as a drag it never got the button press for. The stop
    // also hides the move from xterm's own touch listener, whose 1:1 native scroll
    // would double ours whenever no application owns the mouse.
    event.preventDefault();
    event.stopPropagation();
  };
  /** Every browser-initiated copy over the terminal (#2831) — the chord, macOS
   *  Edit → Copy, right-click → Copy, assistive tech. The decision is in
   *  clipboard.ts; this only supplies xterm's selection and the fallback ladder. */
  private readonly onCopy = (event: ClipboardEvent): void => {
    handleTerminalCopy(event, {
      hasSelection: () => this.term.hasSelection(),
      getSelection: () => this.term.getSelection(),
      copy: (text) => this.copyToClipboard(text),
    });
  };
  private readonly onPointerDown = (event: PointerEvent): void => {
    // A pointer event always precedes its compatibility mouse counterpart — for a tap
    // the browser fires pointerdown at touch-down and mousedown only after the finger
    // lifts — so this is what tells onMouseDownCapture below whether the click it is
    // about to rewrite came from a finger.
    this.lastPointerWasTouch = event.pointerType === "touch";
    // A press is an activation wherever it lands: a click-to-focus on an
    // already-hovered pane produces no fresh pointerenter, so the contest
    // epoch must be marked here or a stale yield window can stand the
    // reclaim down (#6635).
    if (event.isTrusted) {
      this.noteActivation();
    }
    // Any fresh pointer press is new scroll intent: a mouse/pen down on a hybrid
    // device, or a second finger, must not fight a touch flick still coasting.
    this.stopCoast();
    // The xterm screen is a sibling of its scrollable viewport. A pointer whose
    // target is the viewport itself is therefore a scrollbar/track gesture, while
    // an ordinary terminal click targets the screen and keeps the saved anchor.
    const viewport = this.container.querySelector(".xterm-viewport");
    if (event.target === viewport) {
      this.handleUserScroll("scrollbar");
      return;
    }
    // Both halves of the hint are desktop advice a finger cannot take: the drag it
    // describes scrolls history here rather than selecting (#2682), and there is no
    // modifier to hold for the app clicks it offers — a tap gives those directly.
    if (event.pointerType === "touch") {
      return;
    }
    if (!terminalMouseOverrideHeld(event, this.mouseOverride) && this.applicationOwnsMouse()) {
      this.showMouseCaptureHint(this.pointerHint);
    }
  };
  // Click/selection modifier inversion (#2787) — the module note above the class.
  private readonly onMouseDownCapture = (event: MouseEvent): void => {
    if (this.lastPointerWasTouch && this.touchCopyFired) {
      // The compatibility click the press still owed. Two things happen here.
      //
      // It is SWALLOWED: it would reach a mouse-aware application as a press the user
      // never aimed at it, and would clear the selection that says what was copied.
      //
      // And it is where the COPY happens, because it is the one trusted user-gesture
      // event the browser reliably delivers at the end of a long press. Recording
      // what actually arrives for a held touch gives `touchstart` and then this — no
      // touchend, no touchcancel, no contextmenu — so a copy wired to a lift waits
      // for an event that never comes, which is exactly what CI reported three times:
      // selection painted, no failure toast, clipboard untouched. A mousedown is also
      // a better home than a lift for Safari's rule that the write be made from a
      // user gesture. A gesture that became a scroll synthesizes no click at all, so
      // this cannot resurrect a copy the scroll already discarded.
      event.preventDefault();
      event.stopPropagation();
      // Disarmed HERE as well as on a lift: this browser sends neither touchend nor
      // touchcancel for a held touch, so the places that used to clear it are never
      // reached and the one-shot would stay armed for the next keyboard menu.
      this.suppressNextContextMenu = false;
      this.flushTouchCopy();
      return;
    }
    if (!this.applicationOwnsMouse() || this.lastPointerWasTouch) {
      // Outside application mouse mode a plain drag already selects, and the
      // modifier keeps its xterm meaning (Shift extends an existing selection). A
      // touch has no modifier to invert or to hand a drag off with, per the note
      // above, so it leaves here too.
      return;
    }
    // Held → this drag is being handed to the application, and the REST of it has
    // to stay consistent with the press it is about to receive.
    const handedOff = terminalMouseOverrideHeld(event, this.mouseOverride);
    invertTerminalMouseOverride(event, this.mouseOverride);
    if (handedOff) {
      this.beginHandedOffDrag();
    }
  };
  // Strips the escape modifier from a handed-off drag (#2787) — module note above.
  private readonly onHandedOffDragModifier = (event: MouseEvent): void => {
    if (terminalMouseOverrideHeld(event, this.mouseOverride)) {
      invertTerminalMouseOverride(event, this.mouseOverride);
    }
    if (event.type === "mouseup") {
      this.endHandedOffDrag();
    }
  };

  private handleUserScroll(source: TerminalUserScrollSource): void {
    if (this.pendingViewport === null) {
      return;
    }
    this.diag("sig-scroll", { src: source });
    const plan = terminalUserScrollPlan(source,
      this.visibleFitFrame !== null || this.visibleFitTimer !== null);
    if (plan.cancelScheduledVisibleFit) {
      this.cancelTouchLongPress();
      this.disposeTouchPressMarker();
      this.cancelVisibleFitFrame();
    }
    this.fitVisibleHost();
    // fitVisibleHost schedules from the pre-input revision. xterm consumes the
    // user gesture after this capture listener, so the deferred callback sees a
    // newer explicit intent and leaves that first gesture authoritative.
    this.userScrollRevision += 1;
  }

  constructor(
    private readonly container: HTMLElement,
    private readonly token: string,
    private readonly endpoint: StreamEndpoint,
    private readonly cb: TerminalCallbacks,
  ) {
    this.diag("ctor", { cls: container.className });
    this.mouseOverride = terminalMouseOverride(navigator.platform);
    this.term = new Terminal({
      allowProposedApi: true,
      cursorBlink: true,
      fontFamily: 'ui-monospace, SFMono-Regular, "SF Mono", Menlo, Consolas, monospace',
      // Half the desktop pitch at phone width (#5492); the "change" listener
      // below re-picks it if the viewport crosses the breakpoint.
      fontSize: terminalFontSize(this.phone.matches),
      // Born in the active theme (theme.ts derives the xterm palette from the same
      // tokens as the CSS chrome); setTheme() re-applies live on a toggle.
      theme: terminalSurface(container, currentXtermTheme()),
      // The stream is the source of truth; local echo/scrollback beyond the ring is
      // fine but the server never sees our convert-eol, so leave it raw.
      scrollback: 5000,
      // Names Option as macOS's force-selection modifier (Shift is xterm's built-in
      // choice elsewhere), giving onMouseDownCapture ONE bit to invert on every
      // platform. It also keeps Option out of xterm's block-select gesture, which
      // would otherwise fire on the inverted bit.
      macOptionClickForcesSelection: true,
      // Opens OSC 8 links without xterm's default confirm() warning, and shows the
      // real URL as a tooltip on hover (terminal_links.ts).
      linkHandler: terminalLinkHandler(
        (url, target, features) => window.open(url, target, features),
        (tip) => (tip ? container.setAttribute("title", tip) : container.removeAttribute("title")),
      ),
    });
    this.fit = new FitAddon();
    this.term.loadAddon(this.fit);
    this.term.open(container);
    this.keybar = new TerminalKeybar(container,
      (data) => (this.stopCoast(), this.term.input(data, true)),
      // The Paste keybar key (#5380): term.paste, not a bare input write, so an
      // app that enabled bracketed paste sees the same ESC[200~ … ESC[201~
      // block a desktop Ctrl+V produces — and the delivery hold reads the
      // PASTE_START wrapper as a draft (web/src/delivery_hold.ts).
      (data) => (this.stopCoast(), this.term.paste(data)),
      () => { this.diag("sig-keybar"); this.scheduleVisibleFit(); }, () => this.term.modes.applicationCursorKeysMode,
      // The keybar's A−/A+ keys step the device class's shared size (#5500) —
      // this terminal is one subscriber among the panes that pick it up.
      stepTerminalFontSize);
    // An image pasted (with no text beside it — text wins), dropped, or picked
    // on the phone (#8902) goes to the daemon, which saves it where the agent
    // runs; its path comes back through the Paste key's path. Only a Files drag
    // is taken, so a tab drag (its own MIME type) never collides.
    // The listeners go with this terminal (dispose aborts them): a pane that
    // switches tabs builds a new terminal on the same container.
    const sessionId = endpoint.imageSession;
    if (sessionId) {
      const target = { sessionId, token, paste: (t: string) => this.keybar.sendPaste(t), notice: flashNotice, live: () => !this.stopped };
      const images = this.keybar.images = imagePasteHandler(loadImagePaste, target);
      takeImages(container, this.imageListeners.signal, images);
    }
    // While find's chunk loads, a paste (the context menu's: keys are held
    // below) is the box's, not the program's (#8956). Capture, before xterm's.
    container.addEventListener("paste", (e) => {
      if (this.findTyped === null) return;
      e.preventDefault();
      e.stopImmediatePropagation();
      this.findTyped += (e as ClipboardEvent).clipboardData?.getData("text/plain") ?? "";
    }, { capture: true, signal: this.imageListeners.signal });
    // A stepped or re-read font size refits through the same path a breakpoint
    // crossing takes: new metrics → fit → OpResize, so the PTY's grid follows.
    this.unsubscribeFontSizes = subscribeTerminalFontSizes(() => this.applyDeviceFontSize());
    this.mouseCaptureHint = document.createElement("div");
    this.mouseCaptureHint.className = "af-mouse-capture-hint";
    this.mouseCaptureHint.setAttribute("role", "status");
    this.mouseCaptureHint.setAttribute("aria-live", "polite");
    this.mouseCaptureHint.setAttribute("aria-hidden", "true");
    // Two messages, because the pointer and the wheel now sit on opposite sides of
    // the modifier: a drag is terminal-owned by default (#2787) while the wheel stays
    // application-owned (#2681). One combined line would have to describe both
    // directions at once, and the hint exists precisely to say which gesture the user
    // just lost.
    this.pointerHint = `App mouse active · Drag selects · Hold ${this.mouseOverride} for app clicks`;
    this.wheelHint = `App mouse active · Hold ${this.mouseOverride} to scroll history`;
    this.term.element?.append(this.mouseCaptureHint);

    // xterm normally forwards every wheel to a mouse-aware application and cancels
    // browser scrollback. The modifier instead scrolls terminal history (#2681). The
    // wheel is deliberately NOT inverted alongside the drag: an agent TUI that turns
    // mouse mode on is usually doing it to own the wheel, and taking scroll away from
    // it by default would break the pane it draws.
    this.term.attachCustomWheelEventHandler((event) => this.handleHistoryWheel(event));

    // Report focus/blur of xterm's helper textarea so index.ts can track which pane
    // owns the keyboard (#1693) even when the user clicks straight into the terminal
    // rather than pressing Enter. Guarded on `stopped` so the blur that dispose()
    // triggers (tearing the textarea down) doesn't fire a spurious mode change.
    const textarea = this.term.textarea;
    if (textarea) {
      textarea.addEventListener("focus", () => {
        if (!this.stopped) {
          this.keybar.setFocused(true);
          this.cb.onFocusChange(true);
        }
      });
      textarea.addEventListener("blur", () => {
        this.mouseOverrideKeyHeld = false;
        if (!this.stopped) {
          this.keybar.setFocused(false);
          this.cb.onFocusChange(false);
        }
      });
      // Phone soft-keyboard and IME input arrive as beforeinput on xterm's helper
      // textarea — keydown-less, so the key handler above never sees it. Synthetic
      // wheel reports are DOM WheelEvents and can never fire this (#5020).
      textarea.addEventListener("beforeinput", () => this.stopCoast());
    }

    // Keystrokes → OpInput. xterm hands us the terminal's outgoing byte string
    // (regular chars and key escape sequences alike); UTF-8 encode it so a typed
    // multibyte char reaches the PTY as the same bytes a real terminal would send.
    this.term.onKey(({ domEvent }) => this.keybar.markUserInput(domEvent));
    this.term.onData((data) => {
      const source = this.keybar.inputSource();
      if (source !== "voice" && isUserInput(data, source !== undefined)) this.userInputSent(data);
      this.sendInput(this.keybar.transform(data));
    });
    // Mouse reports in xterm's DEFAULT encoding (wheel/click without SGR 1006)
    // leave on the binary channel — a byte string, one char per byte.
    this.term.onBinary((data) => {
      if (isUserInput(data, false)) this.userInputSent(data);
      this.sendBinary(data);
    });
    // An app can leave the alternate screen mid-coast — possibly ANSWERING our
    // own wheel reports: the ?1049l parses inside a write() frame whenever it
    // does, and the momentum must die with the buffer it was emitted on rather
    // than keep scrolling the restored normal buffer. The event fires with the
    // switch itself, so the write queue's timing is not the question.
    this.term.buffer.onBufferChange(() => this.stopCoast());

    // Modified input + clipboard decisions (see clipboard.ts): intercept the key
    // BEFORE xterm turns it into input. Bare Shift+Enter emits LF only for the
    // invariant agent tab at index 0; shell/process tabs and plain Enter retain
    // xterm's CR. Ctrl+C copies a present selection (else interrupts),
    // Ctrl+Shift+C is explicit copy, Cmd+C copies a present selection (macOS, and
    // never an interrupt — #2787), and Ctrl+V defers to native paste. False
    // suppresses xterm's own handling.
    this.term.attachCustomKeyEventHandler((ev) => {
      // A key press interrupts a coast — and the on-screen key bar is a key press a
      // DOM keydown never sees, so it stops the same way at its own site. onData
      // cannot serve: it also fires for synthetic mouse reports (#5020).
      if (ev.type === "keydown") {
        this.stopCoast();
      }
      // Find (#8954): Ctrl+Shift+F, or Cmd+F, opens the bar; plain Ctrl+F is
      // the program's. Never input, and the browser's own find stays shut.
      // While find's chunk loads, no key reaches the program: characters are
      // held for the box, Escape gives up on the bar, and every other key
      // (Enter included) is dropped. A failed load releases input at once.
      if (this.findTyped !== null) {
        if (ev.type === "keydown") {
          if (ev.key === "Escape") this.findTyped = null;
          else if (ev.key === "Backspace") this.findTyped = this.findTyped.slice(0, -1);
          else if (ev.key.length === 1 && !ev.ctrlKey && !ev.metaKey && !ev.altKey) this.findTyped += ev.key;
          ev.preventDefault();
          this.keybar.markKeydownSuppressed(ev);
        }
        return false;
      }
      if (this.findable && isFindChord(ev)) {
        if (ev.type === "keydown") {
          ev.preventDefault();
          this.keybar.markKeydownSuppressed(ev);
          this.openFind();
        }
        return false;
      }
      const overrideKey = this.mouseOverride === "Option" ? "Alt" : "Shift";
      if (ev.key === overrideKey) {
        this.mouseOverrideKeyHeld = ev.type !== "keyup";
      }
      const accepted = handleClipboardKeydown(ev, {
        composerNewline: this.endpoint.composerNewline,
        hasSelection: () => this.term.hasSelection(),
        getSelection: () => this.term.getSelection(),
        clearSelection: () => this.term.clearSelection(),
        copy: (text) => this.copyToClipboard(text),
        // Public Terminal.input(..., true) is xterm's genuine-user-input path:
        // it scrolls to bottom and clears selection, then fires onData above.
        // The keybar holds ordinary bytes behind a pending IME commit and sends
        // signal bytes such as the interrupt at once (#4151).
        sendUserInput: (text) => this.keybar.sendCustomUserInput(text, ev),
      });
      // Xterm runs this handler before CompositionHelper.keydown. Its later
      // capture listener must not infer that a rejected key finalized the IME.
      if (!accepted) this.keybar.markKeydownSuppressed(ev);
      return accepted;
    });

    // Re-fit + re-announce size whenever the container changes (window resize,
    // rail collapse, devtools). Debounced; the server echo reconciles multi-writer.
    // An observer delivery cannot happen on a page that is not being painted —
    // both are rendering-step signals, so either one clears the parked flag.
    this.ro = new ResizeObserver(() => {
      this.diag("sig-ro");
      this.parked = false;
      this.scheduleFit();
    });
    this.ro.observe(container);

    // ResizeObserver alone cannot express two important transitions:
    //   * xterm is opened before its first painted cell metrics exist, even when the
    //     host already has its final border-box; and
    //   * a peer's authoritative resize changes xterm's grid, not this host's box.
    // Intersection/activation schedule a one-frame-later fit at those boundaries.
    // A zero-size hidden pane is rejected by fitVisibleHost and refit when it
    // intersects; the scheduled attempt retries only a measurable host that
    // still cannot be read, never a hidden one — it is not a poller.
    this.io = new IntersectionObserver((entries) => {
      if (entries.some((entry) => entry.target === container && entry.isIntersecting)) {
        this.diag("sig-io");
        this.parked = false;
        this.scheduleVisibleFit();
      }
    });
    this.io.observe(container);
    window.addEventListener("focus", this.onWindowFocus);
    window.addEventListener("blur", this.onWindowBlur);
    document.addEventListener("visibilitychange", this.onVisibilityChange);
    this.phone.addEventListener("change", this.onPhoneChange);
    container.addEventListener("pointerenter", this.onPointerEnter);
    container.addEventListener("wheel", this.onWheel, { capture: true, passive: true });
    container.addEventListener("touchstart", this.onTouchStart, { capture: true, passive: true });
    // Capture, so the drag is resolved before xterm's own touch listeners (which sit
    // on a descendant) see it, and NON-passive, because claiming the pan means
    // calling preventDefault — a passive listener's is ignored outright.
    container.addEventListener("touchmove", this.onTouchMove, { capture: true, passive: false });
    // A finger lifted or a gesture the system took over both end the press.
    container.addEventListener("touchend", this.onTouchEnd, { capture: true, passive: true });
    container.addEventListener("touchcancel", this.onTouchCancel, { capture: true, passive: true });
    container.addEventListener("pointercancel", this.onTouchCancel, { capture: true, passive: true });
    container.addEventListener("contextmenu", this.onContextMenu);
    container.addEventListener("pointerdown", this.onPointerDown, true);
    container.addEventListener("mousedown", this.onMouseDownCapture, true);
    // Bubbles from xterm's focused helper textarea, so this one listener catches
    // the copy chord AND every menu/context-menu copy aimed at the terminal (#2831).
    container.addEventListener("copy", this.onCopy);
    // A mounted host often already has cell metrics. Start its attach without
    // waiting for another animation frame; unmeasurable hosts still retry below.
    this.fitVisibleHost();
    this.scheduleVisibleFit();
  }

  /** Permanently closes the terminal: stops the reconnect loop, drops the socket,
   *  disconnects the observer, and disposes xterm (freeing its DOM/renderer). */
  dispose(): void {
    this.stopped = true;
    this.disposed = true;
    this.findBar?.close(false);
    this.imageListeners.abort();
    voiceInput().release(this.voiceTarget);
    this.keybar.dispose();
    // Hand the lease back before this pane stops existing (#3024).
    this.releaseMidLine();
    this.pendingInput.clear();
    if (this.mouseCaptureHintTimer !== null) {
      window.clearTimeout(this.mouseCaptureHintTimer);
      this.mouseCaptureHintTimer = null;
    }
    if (this.reconnectTimer !== null) {
      window.clearTimeout(this.reconnectTimer);
      this.reconnectTimer = null;
    }
    if (this.resizeTimer !== null) {
      window.clearTimeout(this.resizeTimer);
      this.resizeTimer = null;
    }
    this.cancelVisibleFitFrame();
    this.clearPendingViewport();
    this.stopCoast();
    this.ro.disconnect();
    this.io.disconnect();
    window.removeEventListener("focus", this.onWindowFocus);
    window.removeEventListener("blur", this.onWindowBlur);
    document.removeEventListener("visibilitychange", this.onVisibilityChange);
    this.phone.removeEventListener("change", this.onPhoneChange);
    this.container.removeEventListener("pointerenter", this.onPointerEnter);
    this.container.removeEventListener("wheel", this.onWheel, true);
    this.container.removeEventListener("touchstart", this.onTouchStart, true);
    this.container.removeEventListener("touchmove", this.onTouchMove, true);
    this.container.removeEventListener("touchend", this.onTouchEnd, true);
    this.container.removeEventListener("touchcancel", this.onTouchCancel, true);
    this.container.removeEventListener("pointercancel", this.onTouchCancel, true);
    this.container.removeEventListener("contextmenu", this.onContextMenu);
    this.container.removeEventListener("pointerdown", this.onPointerDown, true);
    this.container.removeEventListener("mousedown", this.onMouseDownCapture, true);
    this.container.removeEventListener("copy", this.onCopy);
    this.endHandedOffDrag();
    this.unsubscribeFontSizes?.();
    this.unsubscribeFontSizes = null;
    this.closeSocket();
    // term.dispose() never calls the link handler's leave(), so drop a link
    // tooltip the pointer was resting on.
    this.container.removeAttribute("title");
    // xterm's Viewport queues work it never cancels — a setTimeout in its
    // constructor and an rAF in reset() — and those callbacks reach
    // syncScrollArea(), which reads a renderer that dispose() already tore
    // down (xtermjs/xterm.js#5011). Draining a task and then a frame before
    // disposing lets every callback queued ahead of ours fire while the
    // renderer still exists, so no ordering can hand it a dead one (#6588).
    // The fallback timer covers a parked page whose rAF is starved; a second
    // dispose() is a no-op.
    const term = this.term;
    term.element?.remove();
    window.setTimeout(() => {
      window.requestAnimationFrame(() => term.dispose());
      window.setTimeout(() => term.dispose(), 200);
    }, 0);
  }

  private applicationOwnsMouse(): boolean {
    return this.term.modes.mouseTrackingMode !== "none";
  }

  private applicationOwnsWheel(): boolean {
    const mode = this.term.modes.mouseTrackingMode;
    // DECSET 9/X10 reports button-down only. xterm keeps wheel events for
    // scrollback there; VT200, drag, and any-event modes report wheel input.
    return mode !== "none" && mode !== "x10";
  }

  private applyTouchScrollPx(px: number): void {
    // px -> rows: scrollLines, or app-owned wheel reports targeted at the cell the
    // finger currently holds — touchOrigin tracks the live touch once claimed, so
    // at lift it already carries the release cell for the coast (#5020).
    const plan = historyWheelPlan(
      { deltaMode: 0, deltaY: px },
      this.term.rows,
      this.rowHeight(),
      this.scrollRem,
    );
    this.scrollRem = plan.remainder;
    if (plan.lines === 0) return;
    if (this.term.buffer.active.type !== "alternate" || !this.applicationOwnsWheel()) {
      this.term.scrollLines(plan.lines);
      return;
    }
    const element = this.term.element;
    if (!element) {
      return;
    }
    // Plan sign is the wheel's: finger up is wheel-down (65), down is up (64).
    // One WheelEvent per line; see the module note.
    const deltaY = Math.sign(plan.lines);
    for (let i = Math.abs(plan.lines); i > 0; i -= 1) {
      element.dispatchEvent(
        new WheelEvent("wheel", {
          bubbles: true,
          cancelable: true,
          clientX: this.touchOriginX,
          clientY: this.touchOriginY,
          deltaMode: WheelEvent.DOM_DELTA_LINE,
          deltaY,
        }),
      );
    }
  }

  /** Every way a coast dies — a fresh wheel or key, a press, a second finger,
   *  output on a followed tail, a buffer switch, dispose — funnels through here
   *  so the stop records how many coast ticks had applied when it landed. The
   *  frame the coast already queued still fires, but tick() reads the cleared
   *  velocity and returns null: nothing applies past the recorded count. */
  private stopCoast(): void {
    // Read before stop() clears it: whether momentum was still live when THIS
    // stop landed, so a press arriving after natural decay is not mistaken for
    // one that interrupted a coast.
    const live = this.fling.coasting;
    this.fling.stop();
    if (live) {
      this.coastLiveStops += 1;
      this.container.dataset.afCoastLiveStops = String(this.coastLiveStops);
    }
    // onMessage calls this for every PTY frame on a followed tail, so the
    // attribute write happens only when a coast actually applied since the
    // last recorded stop — an unchanged dataset write still costs a DOM
    // mutation per output frame.
    if (this.coastStopCount === this.coastApplied) return;
    this.coastStopCount = this.coastApplied;
    this.container.dataset.afCoastStopCount = String(this.coastStopCount);
  }

  private readonly onCoastFrame = (): void => {
    const px = this.fling.tick();
    if (px === null) return;
    this.applyTouchScrollPx(px);
    this.container.dataset.afCoastApplied = String(++this.coastApplied);
    window.requestAnimationFrame(this.onCoastFrame);
  };

  /** Tracks the modifier strip on the document for exactly the life of one
   *  handed-off drag — xterm registers its own forwarders the same way, and events
   *  can leave this pane mid-drag, so the pane host is not a wide enough net. */
  private beginHandedOffDrag(): void {
    if (this.handedOffDrag) {
      return;
    }
    this.handedOffDrag = true;
    document.addEventListener("mousemove", this.onHandedOffDragModifier, true);
    document.addEventListener("mouseup", this.onHandedOffDragModifier, true);
  }

  private endHandedOffDrag(): void {
    if (!this.handedOffDrag) {
      return;
    }
    this.handedOffDrag = false;
    document.removeEventListener("mousemove", this.onHandedOffDragModifier, true);
    document.removeEventListener("mouseup", this.onHandedOffDragModifier, true);
  }

  private showMouseCaptureHint(message: string): void {
    this.mouseCaptureHint.textContent = message;
    this.mouseCaptureHint.classList.add("af-visible");
    this.mouseCaptureHint.setAttribute("aria-hidden", "false");
    if (this.mouseCaptureHintTimer !== null) {
      window.clearTimeout(this.mouseCaptureHintTimer);
    }
    this.mouseCaptureHintTimer = window.setTimeout(() => {
      this.mouseCaptureHint.classList.remove("af-visible");
      this.mouseCaptureHint.setAttribute("aria-hidden", "true");
      this.mouseCaptureHintTimer = null;
    }, 4_000);
  }

  /**
   * The long press — the ONLY way to copy anything out of this terminal on a touch
   * device (#2849), where all three of the usual routes are closed: xterm's rows are
   * `user-select: none` so the browser can never build a DOM selection to long-press
   * on, xterm's own selection is driven from mouse events a finger never sends, and
   * every branch of clipboard.ts needs a Ctrl or Cmd that no phone has.
   *
   * So af makes the selection itself and copies it through the same never-silent
   * ladder the keyboard path uses. The selection xterm then paints IS the feedback:
   * it names exactly what landed on the clipboard, which is the one thing #2787's
   * silent failure could not do.
   */
  private startTouchLongPress(): void {
    this.touchLongPressTimer = window.setTimeout(() => {
      this.touchLongPressTimer = null;
      this.selectTouchWord();
    }, TOUCH_LONG_PRESS_MS);
  }

  private cancelTouchLongPress(): void {
    if (this.touchLongPressTimer !== null) {
      window.clearTimeout(this.touchLongPressTimer);
      this.touchLongPressTimer = null;
    }
  }

  /** Drops a copy the press had already staged, and the selection that promised it,
   *  so the gesture leaves nothing behind claiming it copied something. */
  private discardPendingTouchCopy(): void {
    if (this.touchCopyPending === null && !this.touchCopyFired) {
      return;
    }
    this.touchCopyPending = null;
    this.touchCopyFired = false;
    this.term.clearSelection();
  }

  /** Marks the pressed row so a scrollback trim during the hold moves the anchor with
   *  the text. Alternate buffers cannot register markers, hence the null. */
  private registerPressMarker(row: number): IMarker | null {
    const buffer = this.term.buffer.active;
    try {
      return this.term.registerMarker(row - (buffer.baseY + buffer.cursorY));
    } catch {
      return null;
    }
  }

  private disposeTouchPressMarker(): void {
    this.touchPressMarker?.dispose();
    this.touchPressMarker = null;
  }

  /**
   * Turns the snapshot into a selection and a staged copy.
   *
   * The TEXT comes from the snapshot, so it is what was under the finger when it
   * landed. The HIGHLIGHT needs the live buffer and is therefore conditional: it is
   * skipped, not guessed, when the grid has moved out from under the press.
   */
  private selectTouchWord(): void {
    const press = this.touchPress;
    if (!press) {
      return;
    }
    const range = wordRangeAtColumn(press.cells, press.index) ?? { start: 0, length: lineContentColumns(press.cells) };
    if (range.length === 0) {
      return; // a press on genuinely empty screen
    }
    const text = textFromCells(press.cells, range);
    if (text.trim() === "") {
      return;
    }
    // A marker reporting -1 has been disposed — the block was trimmed away — and a
    // different buffer or width means the row and column no longer name what they
    // named when the finger landed. The copy is unaffected either way.
    //
    // And even when all three agree, the CELLS can have been rewritten in place by a
    // progress display or a TUI: the row still exists, at the same index, the same
    // width, in the same buffer, holding different text. Highlighting there would
    // point at the replacement while the clipboard holds the original — the selection
    // is this gesture's only statement about what was copied, so it must not make a
    // false one. Reading the live range back and comparing is what makes the highlight
    // an assertion rather than an assumption.
    // An alternate buffer cannot register a marker at all, so a marker-only rule would
    // skip the highlight in every full-screen TUI — the most common agent pane there
    // is — leaving the copy silent. Fall back to the row the snapshot was taken at:
    // the live-text comparison below is what actually protects the highlight, and it
    // is just as strict against a raw row as against a marked one.
    const anchorRow = this.touchPressMarker !== null ? this.touchPressMarker.line : press.firstRow;
    if (anchorRow >= 0 && press.bufferType === this.term.buffer.active.type && press.cols === this.term.cols) {
      const at = wrappedCellPosition(range.start, press.cols);
      if (this.liveTextAt(anchorRow, range, press.cols) === text) {
        this.term.select(at.col, anchorRow + at.row, range.length);
      } else {
        // Declining to paint is not enough when something is ALREADY painted: a
        // selection made earlier (a modifier drag in a mouse-aware TUI, which xterm
        // does not clear for a touch) would survive and be read as naming what was
        // just copied.
        this.term.clearSelection();
      }
    } else {
      this.term.clearSelection();
    }
    // Marked BEFORE the lift: the compatibility click this touch still owes is what
    // would otherwise reach the application and clear the selection just painted.
    this.touchCopyFired = true;
    this.suppressNextContextMenu = true;
    this.touchCopyPending = text;
  }

  /** The text the live buffer currently holds where a snapshot's range sits, or null
   *  if that no longer resolves. Used to check the highlight before painting it. */
  private liveTextAt(firstRow: number, range: TerminalWordRange, cols: number): string | null {
    const firstNeeded = Math.floor(range.start / cols);
    const lastNeeded = Math.floor((range.start + range.length - 1) / cols);
    // The SAME flatten the snapshot used, wrap padding included. Reconstructing it by
    // hand here once left the live text unable to equal the snapshot across a padded
    // wrap, which silently withheld the highlight in exactly the CJK case the padding
    // rule exists for.
    const cells = this.flattenRows(firstRow + firstNeeded, firstRow + lastNeeded, cols);
    if (cells === null) {
      return null;
    }
    return textFromCells(cells, { start: range.start - firstNeeded * cols, length: range.length });
  }

  /**
   * Reads the press: the wrapped block under the finger, flattened one entry per
   * column, plus where in it the finger landed.
   *
   * Everything the copy needs is taken HERE, while the finger is still going down.
   * The alternative — keeping coordinates and reading the buffer when the timer fires
   * — has to survive every mutation that can happen in 500ms, and each one is its own
   * way to copy real text from the wrong place: a full ring trimming the pressed line
   * or the earlier rows of its wrapped block, a progress bar rewriting the line in
   * place, an alternate-screen TUI scrolling, a peer's resize reflowing the grid. A
   * snapshot is immune to all of them at once.
   */
  private snapshotPress(x: number, y: number): TouchPressSnapshot | null {
    const rowsEl = this.container.querySelector<HTMLElement>(".xterm-rows");
    if (!rowsEl) {
      return null;
    }
    const cols = this.term.cols;
    const cell = terminalCellAtPoint(x, y, rowsEl.getBoundingClientRect(), cols, this.term.rows);
    if (!cell) {
      return null;
    }
    const buffer = this.term.buffer.active;
    const pressedRow = buffer.viewportY + cell.row;
    if (pressedRow < 0 || pressedRow >= buffer.length) {
      return null;
    }
    let cells = this.flattenRows(pressedRow, pressedRow, cols);
    if (cells === null) {
      return null;
    }
    let first = pressedRow;
    let last = pressedRow;
    let index = cell.col;

    // The walk follows the PRESSED TOKEN, not the row edges. A soft-wrapped line is
    // several buffer rows and a phone is about forty columns wide, so the URLs and
    // paths this gesture exists for wrap — but only the token under the finger has
    // any claim on the neighbouring rows. Walking on whatever happens to sit at an
    // edge drags in unrelated text, and on a long wrapped line it runs to the cap and
    // throws the whole press away.
    //
    // Bounded, and the bound is not decoration: this runs synchronously in touchstart
    // for EVERY touch, taps and scrolls included, and one long wrapped logical line
    // can be the entire 5000-row scrollback. Following the token keeps the cost
    // proportional to what is being copied instead of to the line it sits in.
    const reaches = (): TerminalWordRange | null => wordRangeAtColumn(cells as string[], index);
    if (reaches() !== null) {
      while (
        first > 0 &&
        pressedRow - first < TOUCH_PRESS_MAX_ROWS &&
        buffer.getLine(first)?.isWrapped === true &&
        reaches()?.start === 0
      ) {
        const previous = this.flattenRows(first - 1, first - 1, cols);
        if (previous === null) {
          return null;
        }
        cells = previous.concat(cells as string[]);
        index += cols;
        first -= 1;
      }
      while (
        last + 1 < buffer.length &&
        last - pressedRow < TOUCH_PRESS_MAX_ROWS &&
        buffer.getLine(last + 1)?.isWrapped === true &&
        (() => {
          const range = reaches();
          return range !== null && range.start + range.length === (cells as string[]).length;
        })()
      ) {
        const next = this.flattenRows(last + 1, last + 1, cols);
        if (next === null) {
          return null;
        }
        cells = (cells as string[]).concat(next);
        last += 1;
      }
      // A token still running at the edge of the last row taken is a token that did
      // not fit the bound — and the part that fit is a fragment, which is the failure
      // this gesture keeps having to avoid. The same is true of a wrapped block whose
      // earlier rows were trimmed away, leaving a suffix at row 0.
      const range = reaches();
      if (range === null) {
        return null;
      }
      // Refuse only when the token runs off the top of what was taken INTO a wrapped
      // predecessor — i.e. more of it exists above and did not fit. A token that
      // simply begins at column 0 of a line that nothing wraps into is complete.
      if (range.start === 0 && first > 0 && buffer.getLine(first)?.isWrapped === true) {
        return null;
      }
      if (range.start + range.length === (cells as string[]).length && last + 1 < buffer.length && buffer.getLine(last + 1)?.isWrapped === true) {
        return null;
      }
    } else {
      // A press on blank space copies the LINE, so here the whole wrapped block is the
      // subject and an edge-pruned fragment would quietly copy part of it.
      while (first > 0 && pressedRow - first < TOUCH_PRESS_MAX_ROWS && buffer.getLine(first)?.isWrapped === true) {
        first -= 1;
      }
      while (last + 1 < buffer.length && last - pressedRow < TOUCH_PRESS_MAX_ROWS && buffer.getLine(last + 1)?.isWrapped === true) {
        last += 1;
      }
      if (buffer.getLine(first)?.isWrapped === true) {
        return null; // a suffix, not a line
      }
      if (last + 1 < buffer.length && buffer.getLine(last + 1)?.isWrapped === true) {
        return null; // capped mid-line
      }
      cells = this.flattenRows(first, last, cols);
      if (cells === null) {
        return null;
      }
      index = (pressedRow - first) * cols + cell.col;
    }
    return { cells, index, firstRow: first, cols, bufferType: buffer.type };
  }

  /**
   * Flattens buffer rows to ONE ENTRY PER COLUMN, so an index is a column.
   * translateToString would collapse a wide character into a single index and quietly
   * shift every column after it.
   *
   * Shared by the snapshot and by the live check that guards the highlight: two
   * copies of this drifted apart once already, and a difference between them reads as
   * "the text changed" — which silently withholds the only feedback this gesture has.
   */
  private flattenRows(firstRow: number, lastRow: number, cols: number): string[] | null {
    const buffer = this.term.buffer.active;
    const cells: string[] = [];
    for (let row = firstRow; row <= lastRow; row += 1) {
      const line = buffer.getLine(row);
      if (!line) {
        return null;
      }
      for (let col = 0; col < cols; col += 1) {
        const buffered = line.getCell(col);
        cells.push(buffered === undefined ? " " : buffered.getWidth() === 0 ? "" : buffered.getChars() || " ");
      }
      // A wide glyph that will not fit the last cell is pushed to the next row, and
      // the cell it vacated is left NULL — code 0, which is not a space anybody typed
      // (code 32). Flattened to " " it splits an unbroken CJK or emoji token exactly
      // at the wrap; read as structure, the token survives and a real trailing space
      // still separates words.
      // The lookahead is BOUNDED: xterm's store is circular, so getLine(buffer.length)
      // aliases to the first retained row rather than answering undefined, and a
      // wrapped row there would make an ordinary null cell at the bottom of the buffer
      // look like wrap padding.
      if (row + 1 < buffer.length && buffer.getLine(row + 1)?.isWrapped === true && line.getCell(cols - 1)?.getCode() === 0) {
        cells[cells.length - 1] = "";
      }
    }
    return cells;
  }

  /** The painted height of one terminal row, which turns a pixel-denominated gesture
   *  into rows. Falls back to a font-size estimate before the first row exists. */
  private rowHeight(): number {
    const renderedRow = this.container.querySelector<HTMLElement>(".xterm-rows > div");
    return renderedRow?.getBoundingClientRect().height ?? (this.term.options.fontSize ?? terminalFontSizeFor(this.phone.matches)) * 1.2;
  }

  private handleHistoryWheel(event: WheelEvent): boolean {
    // Chromium's wheel event can omit modifier flags even while the keyboard key
    // remains down (notably through automation and trackpad momentum). xterm sees
    // the matching keydown/up, so retain that state as the authoritative fallback.
    if (
      !this.applicationOwnsWheel() ||
      (!terminalMouseOverrideHeld(event, this.mouseOverride) && !this.mouseOverrideKeyHeld)
    ) {
      return true;
    }

    const plan = historyWheelPlan(event, this.term.rows, this.rowHeight(), this.historyWheelRemainder);
    this.historyWheelRemainder = plan.remainder;
    if (plan.lines !== 0) {
      this.term.scrollLines(plan.lines);
    }
    event.preventDefault();
    return false;
  }

  /** Gives the terminal the keyboard (focuses xterm's helper textarea) so typed
   *  keys reach the agent — the attach half of the #1693 nav/attach model. */
  focus(): void {
    this.diag("sig-focus");
    this.fitVisibleHost();
    this.term.focus();
  }

  /** Reconciles this terminal after an app-shell layout/visibility transition.
   *  Coalesced onto the next painted frame so CSS has settled; the measurable-host
   *  gate in fitVisibleHost keeps hidden or zero-sized panes inert. */
  refit(): void {
    this.diag("sig-refit");
    this.scheduleVisibleFit();
  }

  /** Takes the keyboard away from the terminal (blurs it) so document-level rail
   *  navigation gets the keys again — the Escape/back-to-nav half of #1693. */
  blur(): void {
    this.term.blur();
  }

  /** Re-applies an xterm palette live (a theme toggle): xterm repaints the canvas
   *  from the new ITheme, so an open terminal switches light/dark without a
   *  reconnect or losing scrollback. */
  setTheme(theme: ITheme): void {
    this.term.options.theme = terminalSurface(this.container, theme);
  }

  // --- socket lifecycle ------------------------------------------------------

  private connect(): void {
    if (this.stopped) {
      return;
    }
    this.diag("connect");
    this.cb.onStatus(this.everOpened ? "reconnecting" : "connecting");
    // Reconnects replay the gap from our cursor; the first connect omits ?since so
    // the broker starts at the live tail and sends a one-shot screen repaint. The
    // endpoint owns the URL shape (session tab vs the bare config assistant); the
    // reconnect/replay/resize machinery below is identical for either.
    const url = this.endpoint.url(this.token, this.seeded ? this.cursor : null);
    let ws: WebSocket;
    try {
      ws = new WebSocket(url);
    } catch {
      this.scheduleReconnect();
      return;
    }
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    // A new socket is a new contest epoch: the first delivered echo on it is
    // the subscribe admission, and sighting history from the dead connection
    // cannot say whether a grid is being insisted on now. The claim ledger
    // restarts too — a force write still owed from the old socket is owed to
    // the dead connection, and onopen's own force-send re-raises it if the
    // classification withholds again.
    this.contestedEchoes.clear();
    this.admittedEcho = false;
    this.owedForceResize = false;

    ws.onopen = () => {
      this.retry = 0;
      this.everOpened = true;
      this.exited = false;
      this.diag("open");
      this.cb.onStatus("open");
      // Push our current size on (re)connect so a server that came up after us, or
      // a resize we did while disconnected, is reflected. The echo reconciles it.
      // Only a pane with a measurable host owns a grid to assert: a session-first
      // sibling hidden under CSS carries a stale emulator size, and force-sending
      // it would revert the ACTIVE pane's grid through the broker's
      // last-resize-wins echo (#6215). Its ordinary activation refit claims the
      // grid when it becomes visible again.
      if (this.container.clientWidth > 0 && this.container.clientHeight > 0) {
        this.sendResize(this.term.rows, this.term.cols, true);
      }
      // …then hand over anything typed before this socket existed. After the size
      // so a full-screen program sizes itself before the keystrokes arrive.
      this.flushPendingInput();
    };

    ws.onmessage = (e) => this.onMessage(e.data);
    ws.onclose = () => this.scheduleReconnect();
    ws.onerror = () => {
      // onerror precedes onclose; close so a half-open socket funnels through the
      // single reconnect path rather than hanging.
      try {
        ws.close();
      } catch {
        // already closing
      }
    };
  }

  /** Starts the first connection only after a real visible-host fit. Reconnects
   * continue through connect() directly once this boundary has been crossed. */
  private connectAfterInitialFit(): void {
    if (this.initialConnectStarted || this.stopped) {
      return;
    }
    this.initialConnectStarted = true;
    // Let SplitView finish assigning this terminal before onStatus can re-enter
    // its store subscriber. This still starts the socket before the next paint.
    queueMicrotask(() => this.connect());
  }

  private onMessage(data: unknown): void {
    if (typeof data === "string") {
      this.onControl(data);
      return;
    }
    if (!(data instanceof ArrayBuffer)) {
      return;
    }
    let frame;
    try {
      frame = decode(new Uint8Array(data));
    } catch {
      return; // a malformed frame is dropped, not fatal to the stream
    }
    switch (frame.op) {
      case Op.Hello:
        // Seed (or re-seed) the absolute cursor. On reconnect the broker returns
        // the actual replay start (clamped up if our ?since fell out of the ring),
        // so trusting the hello keeps ?since arithmetic correct across evictions.
        this.cursor = frame.seq;
        this.seeded = true;
        break;
      case Op.PTYOut: {
        // Followed-tail output interrupts the coast; alt repaints are exempt.
        // !active is the coast: coasting means the gesture's samples are gone —
        // and stopping an idle fling is free either way.
        const buf = this.term.buffer.active;
        if (!this.fling.active && buf.type === "normal" && buf.viewportY >= buf.baseY) {
          this.stopCoast();
        }
        this.term.write(frame.data);
        this.cursor += BigInt(frame.data.length);
        break;
      }
      case Op.Repaint:
        // Rendered like output but NOT counted toward the cursor — a repaint is a
        // per-subscriber screen snapshot, outside the ring's monotonic seq.
        this.term.write(frame.data);
        break;
      default:
        // OpInput/OpResize are client→server; never expected inbound. Ignore.
        break;
    }
  }

  private onControl(text: string): void {
    let msg: { type?: string; rows?: number; cols?: number; code?: number };
    try {
      msg = JSON.parse(text);
    } catch {
      return;
    }
    if (msg.type === "resize" && typeof msg.rows === "number" && typeof msg.cols === "number") {
      // Authoritative last-resize-wins echo: obey it verbatim, even if it differs
      // from our own fit (another client may have resized). This is a local resize
      // ONLY — it must not loop back out as an OpResize.
      this.applyEchoedSize(msg.rows, msg.cols);
    } else if (msg.type === "exit") {
      this.exited = true;
      // Whatever is still held was typed at a PTY that has now exited; delivering
      // it to anything later would type into a program the user never saw.
      this.pendingInput.clear();
      // …and the draft it was protecting died with it, so stop renewing the lease
      // rather than suppressing the poll to the idle bound over a PTY that is gone.
      this.releaseMidLine();
      const code = typeof msg.code === "number" ? msg.code : 0;
      this.term.write(`\r\n\x1b[38;5;244m[agent exited (code ${code})]\x1b[0m\r\n`);
      this.cb.onStatus("exited");
      this.stopped = true; // a dead PTY won't come back on this session; stop retrying
      voiceInput().release(this.voiceTarget);
      this.closeSocket();
    }
  }

  private scheduleReconnect(): void {
    if (this.stopped || this.reconnectTimer !== null) {
      return;
    }
    this.ws = null;
    // Dictation is for a live session: a lost connection stops it.
    voiceInput().release(this.voiceTarget);
    const delay = Math.min(BACKOFF_BASE_MS * 2 ** this.retry, BACKOFF_MAX_MS);
    this.cb.onStatus("reconnecting", Date.now() + delay);
    this.retry += 1;
    this.reconnectTimer = window.setTimeout(() => {
      this.reconnectTimer = null;
      this.connect();
    }, delay);
  }

  private closeSocket(): void {
    const ws = this.ws;
    if (!ws) {
      return;
    }
    // Drop handlers first so closing doesn't schedule a reconnect.
    ws.onopen = null;
    ws.onmessage = null;
    ws.onclose = null;
    ws.onerror = null;
    try {
      ws.close();
    } catch {
      // already closing
    }
    this.ws = null;
  }

  // --- resize ----------------------------------------------------------------

  /** Re-derives the default pitch from the phone breakpoint (#5492). A real
   *  crossing re-assigns xterm's fontSize — its option setter re-measures cell
   *  metrics synchronously — then refits on the next painted frame, where the
   *  changed grid goes out as an ordinary OpResize. The size guard keeps a
   *  repeated call from scheduling a no-op fit. */
  private applyDeviceFontSize(): void {
    const size = terminalFontSize(this.phone.matches);
    if (this.term.options.fontSize === size) {
      return;
    }
    this.diag("sig-font", { size });
    this.term.options.fontSize = size;
    this.scheduleVisibleFit();
  }

  /** Fits on the next painted frame, after visibility/layout changes have settled.
   *  Repeated activation signals coalesce into one scheduled attempt; unlike the
   *  resize debounce, this is not a time guess and never repeats on its own.
   *
   *  The attempt is delivered two ways: the frame, and a timer armed beside it.
   *  A page the compositor has parked — exactly what a stranded multi-client pane
   *  looks like, with a peer's tab holding the screen — starves rAF outright, and
   *  a frame that never fires would leave visibleFitFrame set forever, coalescing
   *  every later activation into a no-op. The timer still fires on that page, so
   *  the reclaim cannot be lost with the frame. */
  private scheduleVisibleFit(): void {
    if (this.stopped) {
      return;
    }
    this.visibleFitAttempts = VISIBLE_FIT_MAX_ATTEMPTS;
    this.queueVisibleFit();
  }

  /** Arms the delivery pair. The frame side is RE-armed, not trusted: an armed
   *  handle is only a promise — the callback can already have been eaten by a
   *  parked epoch, leaving a latched handle that would suppress every later
   *  trigger — the strand. cancelAnimationFrame on a dead handle is a no-op,
   *  and re-requesting a live one just moves the fit to the next frame. The
   *  timer side coalesces: one live timer is enough to verify the frame. */
  private queueVisibleFit(): void {
    if (this.stopped) {
      return;
    }
    this.diag("arm-pair", { attempts: this.visibleFitAttempts });
    const epoch = this.fitEpoch;
    if (this.visibleFitFrame !== null) {
      window.cancelAnimationFrame(this.visibleFitFrame);
    }
    this.visibleFitFrame = window.requestAnimationFrame(() => this.onVisibleFit(true, epoch));
    if (this.visibleFitTimer === null) {
      this.visibleFitTimer = window.setTimeout(() => this.onVisibleFit(false, epoch), VISIBLE_FIT_TIMER_MS);
    }
  }

  /** Arms ONLY the frame probe — the wake detector for a resize this page is
   *  not allowed to write yet. A parked or hidden page defers rAF until it
   *  paints again, so a queued frame costs nothing while withheld and its
   *  delivery IS the reactivation. The timer twin is never armed here: on a
   *  withheld write its delivery can change nothing — it would fit, suppress,
   *  and re-arm forever, a perpetual 250ms poll on a dormant page.
   *
   *  The probe carries a fit budget too: a transient measurement bail on the
   *  wake frame must retry through the delivery pair like any scheduled fit.
   *  Seeding here covers the arms that happen outside a fit — a suppressed
   *  force-send on a parked page — where no budget is running; a fit that
   *  withholds mid-flight instead preserves its own, because onVisibleFit no
   *  longer zeroes the attempts while a probe is armed. Without either, the
   *  first wake bail decremented below zero and stranded the owed write until
   *  an unrelated activation signal. A live budget is left alone: the probe
   *  borrows it rather than extending it. */
  private armWakeProbe(): void {
    if (this.stopped) {
      return;
    }
    this.diag("arm-wake");
    if (this.visibleFitAttempts <= 0) {
      this.visibleFitAttempts = VISIBLE_FIT_MAX_ATTEMPTS;
    }
    if (this.visibleFitFrame !== null) {
      window.cancelAnimationFrame(this.visibleFitFrame);
    }
    const epoch = this.fitEpoch;
    this.visibleFitFrame = window.requestAnimationFrame(() => this.onVisibleFit(true, epoch));
  }

  /** Whichever of the twin triggers delivers first runs the fit and drops the
   *  other. The channel the delivery arrived on is the parked detector: the
   *  timer only wins when the frame armed beside it starved, so a timer
   *  delivery marks the page parked and this fit writes nothing. A fit that
   *  still cannot measure the host retries within the attempt budget — a
   *  transient bail used to be FINAL, which is how one bad instant could strand
   *  the pane on a peer's grid permanently. */
  private onVisibleFit(deliveredByFrame: boolean, epoch: number): void {
    // A delivery stamped before the latest concession does NOTHING: the claim
    // it carried was forfeited, so it may not write, refit, reclassify the
    // page, or clear the pair's handles — which by now may hold newer work.
    if (epoch !== this.fitEpoch) {
      this.diag("stale-fit", { epoch, fitEpoch: this.fitEpoch });
      return;
    }
    this.parked = !deliveredByFrame;
    if (this.visibleFitTimer !== null) {
      window.clearTimeout(this.visibleFitTimer);
      this.visibleFitTimer = null;
    }
    if (this.visibleFitFrame !== null) {
      window.cancelAnimationFrame(this.visibleFitFrame);
      this.visibleFitFrame = null;
    }
    if (this.stopped) {
      return;
    }
    const settled = this.fitVisibleHost();
    this.diag("fire", { ch: deliveredByFrame ? "raf" : "timer", ok: settled });
    if (settled || --this.visibleFitAttempts <= 0 || this.container.isConnected === false) {
      // A frame still armed is the wake probe a withheld write queued inside
      // this fit — its delivery retries a transient bail through the delivery
      // pair like any scheduled fit, so the budget it runs on is preserved
      // rather than zeroed with this fit's. Nothing armed means truly done.
      if (this.visibleFitFrame === null) {
        this.visibleFitAttempts = 0;
      }
      return;
    }
    this.queueVisibleFit();
  }

  /** Drops activation work queued before a direct user scroll. Leaving that frame
   * alive lets it run after the input fit and rebase the restore onto the new user
   * revision, which makes the first gesture appear inert. */
  private cancelVisibleFitFrame(): void {
    this.diag("cancel");
    this.visibleFitAttempts = 0;
    if (this.visibleFitTimer !== null) {
      window.clearTimeout(this.visibleFitTimer);
      this.visibleFitTimer = null;
    }
    if (this.visibleFitFrame === null) {
      return;
    }
    window.cancelAnimationFrame(this.visibleFitFrame);
    this.visibleFitFrame = null;
  }

  /** Reconciles xterm's grid with this host only when the host is measurable and the
   *  FitAddon proposes a real change. A peer-owned MsgResize remains authoritative
   *  while this client is inactive; activation/wheel makes this client the newest
   *  writer once, without a resize-echo ping-pong between visible clients.
   *
   *  Returns whether the pane reached a settled answer — measured the host and
   *  either fit or decided no fit was due. False means the measurement itself
   *  failed (xterm metrics mid-invalidation, the element mid-move, a detach
   *  between proposal and fit): a transient the scheduled path retries within
   *  its attempt budget. A zero-size pane reports settled — it is genuinely
   *  hidden, and the intersection observer already owns refitting it when it
   *  comes back. */
  private fitVisibleHost(): boolean {
    if (this.stopped) {
      return true;
    }
    // The find bar holds the keyboard (#8954): the box the terminal sits in may
    // change under a soft keyboard, but searching must not resize the program.
    // Losing the keyboard schedules the fit owed.
    if (this.findFocused) {
      return true;
    }
    const host = { width: this.container.clientWidth, height: this.container.clientHeight };
    this.diag("fit", { w: host.width, h: host.height });
    if (host.width <= 0 || host.height <= 0) {
      return true;
    }
    let proposed;
    try {
      proposed = this.fit.proposeDimensions();
    } catch {
      return false; // xterm has not painted metrics yet, or the element detached
    }
    if (proposed === undefined) {
      return false;
    }
    const needsFit = shouldRefitVisibleTerminal(host, { rows: this.term.rows, cols: this.term.cols }, proposed);
    if (needsFit) {
      try {
        this.fit.fit();
      } catch {
        return false; // detached between proposal and fit
      }
    }
    // Deduped internally: a no-op when the PTY already knows this grid. The
    // important case is a grid that diverged while this page was parked — a
    // parked fit is local-only (sendResize refuses the wire write), so the
    // first fit after an unpark must flush the owed resize even when xterm
    // itself needed no refit.
    this.sendResize(this.term.rows, this.term.cols, false);
    // A second peer can already have returned xterm to this host's local grid. No
    // fit is needed in that case, but its reflow still displaced the saved line.
    this.scheduleViewportRestore(this.term.rows, this.term.cols);
    this.connectAfterInitialFit();
    return true;
  }

  /** Restores the pre-peer reading position after xterm has rendered its new grid.
   *  resize() schedules the buffer reflow: reading baseY synchronously after fit can
   *  still see the peer-collapsed zero. The next painted frame is the first settled
   *  value. A newer peer grid cancels this frame and leaves the anchor pending for
   *  the next local activation. */
  private scheduleViewportRestore(rows: number, cols: number): void {
    if (this.pendingViewport === null) {
      return;
    }
    this.cancelViewportRestoreFrame();
    const scheduledUserScroll = this.userScrollRevision;
    this.viewportRestoreFrame = window.requestAnimationFrame(() => {
      this.viewportRestoreFrame = null;
      this.diag("vp-fire", { r: rows, c: cols });
      if (this.stopped || this.term.rows !== rows || this.term.cols !== cols) {
        return;
      }
      const anchor = this.pendingViewport;
      if (anchor === null) {
        return;
      }
      const buffer = this.term.buffer.active;
      if (
        !shouldRestoreViewport({
          scheduledUserScroll,
          currentUserScroll: this.userScrollRevision,
        })
      ) {
        this.clearPendingViewport();
        return;
      }
      const target = viewportAnchorLine(
        {
          atBottom: anchor.atBottom,
          markerLine: anchor.marker?.line ?? null,
          fallbackLine: anchor.line,
        },
        buffer.baseY,
      );
      this.clearPendingViewport();
      this.term.scrollToLine(Math.max(0, target));
    });
  }

  private cancelViewportRestoreFrame(): void {
    if (this.viewportRestoreFrame !== null) {
      window.cancelAnimationFrame(this.viewportRestoreFrame);
      this.viewportRestoreFrame = null;
    }
  }

  private clearPendingViewport(): void {
    this.cancelViewportRestoreFrame();
    this.pendingViewport?.marker?.dispose();
    this.pendingViewport = null;
  }

  private scheduleFit(): void {
    this.diag("arm-ro");
    const epoch = this.fitEpoch;
    if (this.resizeTimer !== null) {
      window.clearTimeout(this.resizeTimer);
    }
    this.resizeTimer = window.setTimeout(() => {
      this.resizeTimer = null;
      this.diag("fire-ro");
      // The debounce is armed on an observer signal, not through the pair — a
      // concession cannot recall it by handle either, so it carries the same
      // epoch: a delivery queued before the yield must not fit the pane's
      // former grid back over the one just conceded.
      if (this.stopped || epoch !== this.fitEpoch) {
        return;
      }
      // A resize that lands while xterm cannot measure (renderer metrics mid-
      // invalidation, the element mid-move) gets no second observer event: the
      // box has already changed. Dropping the failed fit here left the old grid in
      // place until an unrelated signal (#6215, a phone's keyboard open/close). A
      // failed measurement hands off to the scheduled path's retry budget.
      if (!this.fitVisibleHost()) {
        this.scheduleVisibleFit();
      }
    }, RESIZE_DEBOUNCE_MS);
  }

  /** Sends an OpResize for the given size unless it's unchanged. `force` re-sends
   *  even an unchanged size (used on connect to (re)assert our size to the server).
   *  A parked page never writes the shared grid: its fit still runs so xterm's
   *  DOM stays honest, but no OpResize may leave — an unpainted page's resize
   *  cannot be an activation, and it must not steal a live visible peer's grid.
   *  document.visibilityState covers hidden pages; `parked` covers occluded
   *  pages that still report 'visible' while their frames starve.
   *
   *  An owed write re-arms only a channel that can change its outcome.
   *  Withheld on a parked/hidden page, that is the frame probe alone — its
   *  delivery IS the reactivation, and it costs nothing while queued. The
   *  timer twin is never armed for a withheld write (each tick would just
   *  fit-and-withhold again — a perpetual poll), and a dead socket arms
   *  nothing at all: the connect path force-sends the current size on open.
   *  lastRows/lastCols are only credited once send() reports the frame
   *  actually left — crediting a dropped write would erase the divergence
   *  marker and silence every later attempt (the phantom-sent strand). */
  private sendResize(rows: number, cols: number, force: boolean): void {
    if (rows <= 0 || cols <= 0) {
      return;
    }
    // Before the first probe delivery, parked is UNKNOWN — this may be an
    // occluded page still reporting visibilityState='visible'. The write
    // defers to whichever twin delivers first: that fit carries or withholds
    // the size. Nothing extra is armed (the constructor's pair already is),
    // and lastRows/lastCols stay un-credited so the classified fit converges
    // on its own — except a force write, whose claim semantics the deferred
    // deduped flush would lose to an intervening echo credit (the field note).
    if (this.parked === null) {
      this.owedForceResize ||= force;
      this.diag("send", { r: rows, c: cols, f: force, out: "unclassified" });
      return;
    }
    if (this.parked ||
        (typeof document !== "undefined" && document.visibilityState !== "visible")) {
      this.owedForceResize ||= force;
      this.diag("send", { r: rows, c: cols, f: force, out: "withheld" });
      this.retryOwedResize(rows, cols);
      return;
    }
    force ||= this.owedForceResize;
    if (!force && rows === this.lastRows && cols === this.lastCols) {
      this.diag("send", { r: rows, c: cols, f: force, out: "dedupe" });
      return;
    }
    if (this.send(encode(resizeFrame(rows, cols)))) {
      this.lastRows = rows;
      this.lastCols = cols;
      this.owedForceResize = false;
      this.diag("send", { r: rows, c: cols, f: force, out: "wire" });
      return;
    }
    this.diag("send", { r: rows, c: cols, f: force, out: "dropped" });
    // The socket could not carry the frame. It stays owed — lastSent is
    // deliberately NOT touched — and the connect path force-sends the current
    // size on open: socket-open is the only channel that can change this
    // outcome, so nothing here is armed — a dead socket never polls.
  }

  /** Keeps the wake probe armed while a resize is owed — withheld by a
   *  parked/hidden page. Self-limiting: the check re-reads the divergence,
   *  so a converged grid stops re-arming — UNLESS the owed write is a claim,
   *  which has no wire-visible effect to converge against and must still
   *  reach the broker (owedForceResize). Re-arms ONLY the frame probe —
   *  the channel whose delivery can change the outcome; arming the timer
   *  would just fit-and-withhold again on every tick. */
  private retryOwedResize(rows: number, cols: number): void {
    if (this.owedForceResize || rows !== this.lastRows || cols !== this.lastCols) {
      this.armWakeProbe();
    }
  }

  /** Applies the server's authoritative size to xterm without echoing it back out
   *  as an OpResize (which would ping-pong). Records it as our last-known size so a
   *  later identical local fit doesn't re-send. */
  private applyEchoedSize(rows: number, cols: number): void {
    this.diag("echo", { r: rows, c: cols });
    this.lastRows = rows;
    this.lastCols = cols;
    // The subscribe admission is spent by the first DELIVERED echo — the
    // broker's replay of the authority the PTY already had — whether or not it
    // moves this emulator. A pane that already owns the grid sees its replay
    // as a no-op; leaving the flag to a divergent echo would hand it to the
    // peer's first real write, which then takes the free pass without seeding
    // the contest record.
    const admitted = this.admittedEcho;
    this.admittedEcho = true;
    if (rows === this.term.rows && cols === this.term.cols) {
      return;
    }
    // Capture only the FIRST peer-owned resize in a run. Further peer echoes may
    // already have collapsed/reflowed the buffer, but the first boundary still
    // knows where this client was reading in its own grid. The active-host fit
    // consumes and clears this value before its own echo comes back.
    if (this.pendingViewport === null) {
      const buffer = this.term.buffer.active;
      const atBottom = buffer.viewportY >= buffer.baseY;
      let marker: IMarker | null = null;
      if (!atBottom) {
        try {
          marker = this.term.registerMarker(viewportMarkerOffset(buffer));
        } catch {
          // Alternate buffers cannot register markers; the absolute line below
          // is still safer than a bottom distance that grows stale with output.
        }
      }
      this.pendingViewport = { marker, line: buffer.viewportY, atBottom };
      this.diag("vp-cap", { atBottom });
    }
    if (this.container.clientWidth <= 0 || this.container.clientHeight <= 0) {
      // A pane that cannot be measured cannot contest: the echo applies
      // verbatim, wire authority with no live host to answer for it.
      this.diag("echo-hidden", { r: rows, c: cols });
      this.applyForeignEchoToEmulator(rows, cols);
      return;
    }
    // A measurable visible host owns its grid, so a contested echo never
    // resizes the emulator: the same-task reassert refits to the local grid
    // anyway, and the foreign grid it carried is never painted (#6215) — the
    // resize was pure churn, an invisible grow↔shrink pair that drags the
    // buffer's scrollback into the screen and back, where a badly timed shrink
    // can drop it for good (#6964). The foreign grid reaches the emulator only
    // when the pane CONCEDES to it — or while the host cannot be measured at
    // this instant, where the retry pair owns the reclaim and the echo applies
    // verbatim until it lands. The contest bookkeeping is unchanged: the same
    // foreign grid echoed again inside the yield window is an insistent
    // writer and last-resize-wins lets it prevail rather than ping-pong.
    //
    // Except the admission echo itself: the broker's replay of the authority
    // the PTY already had, delivered before our claim could possibly be on
    // the wire. It earns the same refit, but it is no sighting of a
    // contested write: counting it makes the peer's first real answer to our
    // claim look like a repeat, and the activation yields to the grid it was
    // meant to take (#6635).
    if (!admitted) {
      this.diag("echo-admit", { r: rows, c: cols });
      if (!this.reassertHostFit()) {
        this.applyForeignEchoToEmulator(rows, cols);
      }
      return;
    }
    const now = Date.now();
    const key = `${rows}x${cols}`;
    const last = this.contestedEchoes.get(key);
    if (last === undefined || now - last >= FOREIGN_ECHO_YIELD_MS) {
      for (const [k, at] of this.contestedEchoes) {
        if (now - at >= FOREIGN_ECHO_YIELD_MS) {
          this.contestedEchoes.delete(k);
        }
      }
      this.contestedEchoes.set(key, now);
      this.diag("echo-contest", { key, dt: last === undefined ? -1 : Math.round(now - last) });
      if (!this.reassertHostFit()) {
        this.applyForeignEchoToEmulator(rows, cols);
      }
      return;
    }
    this.diag("echo-yield", { key, dt: Math.round(now - last) });
    // The pane yielded to an insistent writer: the foreign grid is
    // authoritative now, and this is the only place it reaches the emulator.
    // Whatever is still armed — the deferred wire half of a forfeited
    // reclaim, a parked page's wake probe, an rAF or debounce callback the
    // browser already dispatched — was queued to re-assert the grid just
    // conceded. Delivered now it would refit the emulator off the
    // authoritative grid and write the conceded size back out — as would a
    // force write still owed from before the concession. The epoch advances
    // with the concession: anything stamped before it dies on arrival.
    this.cancelVisibleFitFrame();
    this.fitEpoch += 1;
    this.owedForceResize = false;
    this.applyForeignEchoToEmulator(rows, cols);
  }

  /** Applies a foreign grid the pane has accepted as authoritative — the
   *  yielded concession, a pane too hidden to contest, or the transient
   *  apply while an unmeasurable host's reclaim retries through the pair. A
   *  contested echo never reaches this: reassertHostFit refits the emulator
   *  in the same task, so resizing here would only churn the buffer. */
  private applyForeignEchoToEmulator(rows: number, cols: number): void {
    this.cancelViewportRestoreFrame();
    try {
      this.term.resize(cols, rows);
    } catch {
      // ignore an out-of-range size from a racing peer
    }
  }

  /** Re-asserts this host's fit after a foreign echo moved the emulator — in
   *  the same task, not on a scheduled frame. A measurable visible host owns
   *  its grid, so the emulator is refit before the echo handler returns and
   *  the foreign size is never painted: a grid that does not fit its host is
   *  not merely ugly for a frame, it is a lie anything can read (the #6215
   *  flake sampled one as this pane's own baseline). A host that cannot be
   *  measured at this instant — xterm's metrics mid-invalidation, the element
   *  mid-move — falls back to the scheduled-fit pair, which retries within
   *  its attempt budget like any other failed measurement.
   *
   *  The wire reclaim is a different matter: a stale `parked === false`
   *  cannot clear it. Every flag-clearing signal is trusted input or a
   *  rendering-step delivery — neither can arrive on an occluded page — but
   *  a resize echo is a NETWORK event and can land exactly there, where
   *  visibilityState still reads 'visible' and frames have already starved.
   *  Writing on that stale 'live' would resize the shared PTY out from under
   *  the active peer — the violation the parked latch exists to prevent. So
   *  a `false` reading is downgraded to unclassified before the fit: the
   *  local refit still runs at once, while the write defers to the delivery
   *  pair, whose first delivery classifies the page and flushes whatever is
   *  owed (a starved twin marks the page parked and the wake probe alone
   *  owns the flush — never a timer poll). */
  private reassertHostFit(): boolean {
    this.diag("reassert", { parked: this.parked });
    if (this.parked === false) {
      this.parked = null;
    }
    const settled = this.fitVisibleHost();
    if (!settled || this.parked === null) {
      // An unmeasured host retries through the pair as before; a write
      // deferred by the unclassified latch arms nothing of its own —
      // sendResize trusts "the constructor's pair" — so this path owes the
      // classification pair explicitly: its delivery both classifies the
      // page and carries the withheld grid out.
      this.scheduleVisibleFit();
    }
    return settled;
  }

  /** Appends one #6964 trace entry when the page opted in — see the module
   *  header above. Every arm, delivery, decision and write of the resize
   *  machinery funnels here so a late OpResize names its producer. */
  private diag(ev: string, d?: unknown): void {
    const w = (globalThis as { window?: TermDiagHost }).window;
    if (w === undefined || w.__afTermDiag !== true) {
      return;
    }
    const trace = w.__afTermTrace ?? (w.__afTermTrace = []);
    if (trace.length >= TERM_DIAG_LIMIT) {
      return;
    }
    trace.push({ t: holdClockMs(), id: this.diagId, ev, d, site: termDiagSite() });
  }

  /** Writes a frame if the socket can carry one right now. Returns whether it
   *  went out, so the ONE caller whose payload must not be lost — typed input —
   *  can hold it instead of dropping it (#2811). */
  private send(bytes: Uint8Array): boolean {
    const ws = this.ws;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(bytes);
      return true;
    }
    return false;
  }

  // --- input & clipboard -----------------------------------------------------

  /** Sends text to the PTY as OpInput — the single input path shared by typed
   *  keys (onData) and the Ctrl+C interrupt (clipboard.ts). UTF-8 encoded so a
   *  multibyte char reaches the PTY as the same bytes a real terminal would send.
   *
   *  Anything typed while the socket is not OPEN is HELD, not dropped (#2811).
   *  That window is open for the whole of every fresh tab — the pane mounts and
   *  the user can type before the WebSocket finishes connecting — and again for
   *  every reconnect gap. Dropping there did not merely lose keystrokes: the
   *  surviving tail of a half-sent command line still reached the shell, so a
   *  `for i in …; do printf …; done` arrived as `-mode-%s\n' "$i"; done` and left
   *  the shell at a continuation prompt having run nothing. A real terminal keeps
   *  type-ahead in the tty queue; this is the same guarantee, one layer up.
   *
   *  Resize is deliberately NOT held: onopen re-sends the current size on every
   *  (re)connect, so a queued resize would be a stale duplicate of a value the
   *  socket already re-announces. */
  private sendInput(text: string): void {
    const frame = encode(inputFrame(this.enc.encode(text)));
    if (this.send(frame)) {
      // Noted only once the bytes are actually on the wire. A commit that never
      // reached the PTY must not end the hold: see the queued path below.
      this.noteMidLine(text);
      return;
    }
    if (this.stopped || this.exited) {
      // No socket is coming: this terminal is disposed or its PTY exited. Holding
      // would grow for the life of the page and could only ever be delivered to a
      // program the user never typed at.
      return;
    }
    // Queued rather than delivered, which changes what this input MEANS. The PTY
    // still holds whatever was typed before the stream dropped, and this chunk —
    // Enter included — has not reached it. Processing a commit here would end the
    // hold over a line that is still sitting in the PTY: the lease would lapse
    // three seconds later, an automated delivery would append to that partial
    // line, and the queued Enter would submit the splice on reconnect. So the
    // hold is extended and the commit is deliberately not read.
    if (!this.pendingInput.push(frame)) {
      // Refused by the cap — a socket that is not coming back. Say so rather than
      // losing it quietly a second time, which is the whole defect this fixes.
      //
      // Recorded ONLY on a successful enqueue: a rejected frame never reaches the
      // PTY, so noting its commit would let the later flush end the hold over the
      // partial text that WAS accepted, and an automated delivery could append to
      // and submit it.
      flashNotice("Terminal disconnected — typing was not delivered");
      return;
    }
    this.noteQueuedInput(text);
  }

  // The byte twin of sendInput for xterm's onBinary channel: the report string
  // carries one char per byte (DEFAULT mouse encoding), so it encodes latin-1 —
  // a UTF-8 pass would split every byte ≥ 0x80. Same held-not-dropped contract,
  // minus the draft bookkeeping, which reads text.
  private sendBinary(data: string): void {
    const bytes = new Uint8Array(data.length);
    for (let i = 0; i < data.length; i += 1) {
      bytes[i] = data.charCodeAt(i);
    }
    const frame = encode(inputFrame(bytes));
    if (this.send(frame) || this.stopped || this.exited) {
      return;
    }
    if (!this.pendingInput.push(frame)) {
      flashNotice("Terminal disconnected — typing was not delivered");
    }
  }

  /** Hands the PTY everything typed while the socket was down, in order, then
   *  empties the queue. Called from onopen, so it covers the first connect and
   *  every reconnect alike. A frame that cannot go out even now is put back, so a
   *  socket that dies mid-flush loses nothing. */
  private flushPendingInput(): void {
    const frames = this.pendingInput.drain();
    const hadQueued = frames.length > 0;
    for (let i = 0; i < frames.length; i++) {
      if (this.send(frames[i])) {
        continue;
      }
      // The socket died mid-flush. Put this frame back AND everything after it,
      // in order, so the next open resumes exactly where this stopped — requeuing
      // only the failed one would drop the rest of the command line, which is the
      // very corruption being fixed.
      for (let j = i; j < frames.length; j++) {
        this.pendingInput.push(frames[j]);
      }
      return;
    }
    // Everything the queue was holding is now on the wire, so a commit that was
    // waiting in it has finally reached the PTY (#3025 review). Applying it here
    // rather than when it was typed is the whole point: until this moment the line
    // was still sitting unsubmitted in the PTY and the hold was protecting it.
    if (hadQueued) {
      this.midLine.noteFlushed(holdClockMs());
      this.dispatchHold("none");
    }
  }

  /** Feeds one chunk of USER input to the mid-line tracker and acts on its verdict.
   *
   *  Only real user input reaches here: sendInput is the single path shared by
   *  typed keys and the Ctrl+C interrupt, and the held type-ahead flush goes
   *  straight out through send() rather than back through this. Feeding it the
   *  flush would be wrong twice over — it would re-note input already noted, and
   *  it would take a lease on the daemon in response to our own replay. */
  private noteMidLine(text: string): void {
    if (!this.cb.onDeliveryHold) {
      return; // this pane's owner takes no lease; do not even track
    }
    this.dispatchHold(this.midLine.noteInput(text, holdClockMs()));
  }

  /** Extends the hold for input that was QUEUED rather than delivered, without
   *  reading a commit out of it. What is uncommitted is a property of the PTY, and
   *  bytes that never arrived cannot have committed anything there. */
  private noteQueuedInput(text: string): void {
    if (!this.cb.onDeliveryHold) {
      return;
    }
    this.dispatchHold(this.midLine.noteQueued(text, holdClockMs()));
  }


  /** Applies a hold verdict: keeps the renew timer running while a line is
   *  uncommitted, and hands each pause to the owner that knows which session to
   *  address.
   *
   *  There is no release verb. The lease is a single per-session expiry with no
   *  owner (daemon/manager_status.go), so resuming from here would revoke an
   *  attached TUI's claim, or another window's, and re-open the window #1638
   *  closed. Ceasing to renew costs at most one lease of extra hold and cannot
   *  revoke anyone else's protection — see delivery_hold.ts. */
  private dispatchHold(action: HoldAction): void {
    if (!this.midLine.holding) {
      this.stopMidLineTimer();
    } else if (this.midLineTimer === null) {
      // A renew cadence, not a hold duration: the bound on how long a delivery can
      // be held belongs to the daemon's lease and to MidLineHold's idle release,
      // never to this timer. It exists so a slowly-composed line stays protected
      // between keystrokes.
      this.midLineTimer = window.setInterval(() => {
        this.dispatchHold(this.midLine.tick(holdClockMs()));
      }, 500);
    }
    if (action === "pause") {
      this.cb.onDeliveryHold?.(action);
    }
  }

  private stopMidLineTimer(): void {
    if (this.midLineTimer !== null) {
      window.clearInterval(this.midLineTimer);
      this.midLineTimer = null;
    }
  }

  /** Drops this terminal's hold for a teardown that makes the question moot.
   *  Deliberately sends nothing: the lease is left to expire rather than cleared,
   *  because this browser may not be its only holder. */
  private releaseMidLine(): void {
    this.stopMidLineTimer();
    this.midLine.release();
  }

  /** Copies text to the system clipboard, never silently. localhost is a secure
   *  context, so navigator.clipboard.writeText works; but if it is missing (a
   *  non-secure origin behind a proxy) or rejects, fall back to the legacy
   *  execCommand path, and only if THAT fails surface a visible hint — a copy that
   *  silently fails is worse than none (the user pastes stale content unaware). */
  private copyToClipboard(text: string): void {
    if (text === "") {
      return; // nothing selected — an explicit copy of nothing is a no-op
    }
    void copyText(text).then((ok) => {
      if (!ok) this.flashCopyHint();
    });
  }

  /** Last-resort visible cue when BOTH clipboard paths fail, so the copy is never
   *  silently dropped. An app-level "clipboard unavailable" condition (not
   *  pane-specific), so it is a viewport-fixed toast appended to document.body —
   *  matching the app's own af-toast pattern and, by living outside the pane tree,
   *  never clipped by a split pane's overflow:hidden or anchored to a transformed
   *  ancestor. Its component class resolves entirely through the app's semantic
   *  tokens, so it follows the active light/dark/custom theme. */
  private flashCopyHint(): void {
    flashNotice("Copy failed — clipboard unavailable");
  }

}
