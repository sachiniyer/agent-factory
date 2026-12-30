// Find in a terminal (#8954): the bar, and @xterm/addon-search behind it. A lazy
// chunk (dist/lazy/terminal-find.js), loaded by terminal.ts the first time a
// terminal's find bar opens.
//
// The bar sits in the pane, beside the xterm host and not in it, so nothing typed, pasted or
// dropped into it reaches the terminal's own listeners — or the program.
// It searches the lines the browser holds (xterm's scrollback), never asks the
// daemon for anything, and changes nothing the program sees.
//
// The addon counts matches only through xterm's decoration API (the
// `decorations` option): that is what feeds onDidChangeResults. It counts from
// the oldest match and stops at LIMIT. findPrevious from no selection starts at
// the bottom, so the first match is the newest.

import { SearchAddon, type ISearchOptions } from "@xterm/addon-search";
import type { IDisposable, IMarker, Terminal } from "@xterm/xterm";
import { TERMINAL_ANSI } from "./terminal_ansi.js";
import { isUserInput } from "./user-input.js";
import { atOldest, findCount, findNote, isFindChord, wrapped, type Cell, type FindState } from "./terminal_find_words.js";

export const LIMIT = 1000;

export interface FindHost {
  term: Terminal;
  /** xterm's host. The bar goes just before it, in its pane (positioned); a
   *  scroll in it is the user's, and moves the place the bar holds the view at. */
  host: HTMLElement;
  icon(name: "chevron-up" | "chevron-down" | "x"): Element;
  /** The bar gained or lost the keyboard. */
  onFocusChange(focused: boolean): void;
  /** The bar is gone. `refocus`: give the terminal the keyboard back. */
  onClose(refocus: boolean): void;
}

export interface FindBar {
  focus(): void;
  /** Puts text typed before the bar existed into the box, and searches it. */
  type(text: string): void;
  close(refocus: boolean): void;
}

function button(cls: string, label: string, title: string, glyph: Element): HTMLButtonElement {
  const b = document.createElement("button");
  b.type = "button";
  b.className = `af-ghost af-find-btn ${cls}`;
  b.title = title;
  b.setAttribute("aria-label", label);
  b.append(glyph);
  return b;
}

export function openFindBar(h: FindHost): FindBar {
  const { term } = h;
  const addon = new SearchAddon({ highlightLimit: LIMIT });
  term.loadAddon(addon);
  // 0.15 re-runs the search 200 ms after each write, starting from whatever
  // is selected and leaving a match selected: it would replace a selection the
  // user made while the bar is open, and Cmd+C would copy the match. That
  // re-run is off (a private method of the exactly pinned version); the bar
  // recounts itself when output pauses and puts the user's selection back.
  (addon as unknown as { _updateMatches(): void })._updateMatches = () => {};
  // Every match is outlined in the palette's yellow, which reads against the
  // terminal's background; the current one is filled with the other theme's
  // yellow, which reads under the terminal's text.
  const light = term.options.theme?.yellow !== TERMINAL_ANSI.dark.yellow;
  const mark = (light ? TERMINAL_ANSI.light.yellow : TERMINAL_ANSI.dark.yellow) as string;
  const fill = (light ? TERMINAL_ANSI.dark.yellow : TERMINAL_ANSI.light.yellow) as string;
  const options: ISearchOptions = {
    caseSensitive: false,
    regex: false,
    wholeWord: false,
    decorations: { matchBorder: mark, matchOverviewRuler: mark, activeMatchBackground: fill, activeMatchBorder: mark, activeMatchColorOverviewRuler: mark },
  };

  const bar = document.createElement("div");
  bar.className = "af-find";
  bar.setAttribute("role", "search");
  const row = document.createElement("div");
  row.className = "af-find-row";
  const input = document.createElement("input");
  input.type = "text";
  input.className = "af-input af-find-input";
  input.placeholder = "Find";
  input.setAttribute("aria-label", "Find in terminal");
  input.autocomplete = "off";
  input.spellcheck = false;
  input.setAttribute("autocapitalize", "off");
  input.setAttribute("autocorrect", "off");
  input.enterKeyHint = "search";
  const count = document.createElement("span");
  count.className = "af-find-count";
  count.setAttribute("role", "status");
  count.setAttribute("aria-live", "polite");
  const older = button("af-find-older", "Older match", "Older match (Enter)", h.icon("chevron-up"));
  const newer = button("af-find-newer", "Newer match", "Newer match (Shift+Enter)", h.icon("chevron-down"));
  const close = button("af-find-close", "Close find", "Close find (Escape)", h.icon("x"));
  const note = document.createElement("div");
  note.className = "af-find-note";
  note.hidden = true;
  row.append(input, count, older, newer, close);
  bar.append(row, note);
  h.host.before(bar);

  let results = { index: -1, count: 0 };
  let lost = false;
  let stepping = false;
  let focused = false;
  let closed = false;
  // A new bar starts at the newest match, whatever is selected: the addon
  // starts from a selection, such as the match an earlier bar left selected.
  let fresh = true;
  // The current match, by a marker on its line so a trim of the oldest lines
  // moves it rather than leaving it pointing at another line; its end as rows
  // below its start and a column.
  let current: { marker: IMarker | undefined; y: number; x: number; rows: number; endX: number } | null = null;
  // The top line of the view the bar holds; output must not move it.
  let pin: IMarker | undefined;
  // How far the terminal is lifted on a phone so the current match clears the
  // soft keyboard (px); the terminal is not refit while the bar has it.
  let shift = 0;
  let recountTimer = 0;

  const lineMarker = (y: number): IMarker | undefined => {
    const b = term.buffer.active;
    return b.type === "normal" ? term.registerMarker(y - (b.baseY + b.cursorY)) : undefined;
  };
  const remember = (): void => {
    current?.marker?.dispose();
    const sel = term.getSelectionPosition();
    current = sel ? { marker: lineMarker(sel.start.y), y: sel.start.y, x: sel.start.x, rows: sel.end.y - sel.start.y, endX: sel.end.x } : null;
  };
  /** The current match's line now, or -1 once its line has left the buffer. */
  const currentLine = (): number =>
    !current ? -1 : current.marker ? (current.marker.isDisposed ? -1 : current.marker.line) : current.y;
  /** Whether a selection is the bar's own: the current match, not the user's,
   *  which may start where it does and end further on (#8956). */
  const isCurrent = (sel: { start: Cell; end: Cell } | undefined): boolean =>
    !!sel && !!current && sel.start.y === currentLine() && sel.start.x === current.x &&
    sel.end.y - sel.start.y === current.rows && sel.end.x === current.endX;
  /** Selects the current match again, so the addon steps from it and not from
   *  a selection the user made; with no current match, from the newest. */
  const anchor = (query: string): void => {
    const at = currentLine();
    if (current && at >= 0) term.select(current.x, at, query.length);
    else term.clearSelection();
  };
  /** Puts back a selection the bar is not entitled to: the user's, or none. */
  const restore = (sel: { start: Cell; end: Cell } | undefined): void => {
    if (!sel) { term.clearSelection(); return; }
    term.select(sel.start.x, sel.start.y, (sel.end.y - sel.start.y) * term.cols + sel.end.x - sel.start.x);
  };
  const setShift = (px: number): void => {
    if (px === shift) return;
    shift = px;
    const el = term.element;
    if (el) el.style.transform = px ? `translateY(${-px}px)` : "";
  };
  /** On a phone the bar sits over the bottom of the terminal, and the soft
   *  keyboard under it; xterm still counts those rows as on screen, so the
   *  addon does not scroll to a match there. Scroll it about a third of the way
   *  down the rows left above the bar, and where the terminal cannot scroll
   *  that far (its newest lines), lift the terminal instead — moved, not
   *  refit. Elsewhere the bar covers nothing and this does nothing. */
  const reveal = (): void => {
    const screen = term.element?.querySelector(".xterm-screen");
    const sel = term.getSelectionPosition();
    if (closed || !screen || !sel || getComputedStyle(bar).position !== "fixed") { setShift(0); return; }
    const box = screen.getBoundingClientRect();
    const cell = box.height / term.rows;
    const rows = cell > 0 ? Math.floor((bar.getBoundingClientRect().top - (box.top + shift)) / cell) : 0;
    if (rows <= 0) { setShift(0); return; }
    const b = term.buffer.active;
    const third = Math.floor(rows / 3);
    let at = sel.start.y - b.viewportY;
    if (at >= rows) {
      const lines = Math.min(at - third, b.baseY - b.viewportY);
      if (lines > 0) { term.scrollLines(lines); at -= lines; }
    }
    setShift(at >= rows ? (at - third) * cell : 0);
  };
  const pinView = (): void => {
    pin?.dispose();
    pin = lineMarker(term.buffer.active.viewportY);
  };
  const state = (): FindState => ({
    query: input.value,
    count: results.count,
    index: results.index,
    limit: LIMIT,
    fullScreen: term.buffer.active.type === "alternate",
    lost,
  });
  const paint = (): void => {
    const s = state();
    count.textContent = findCount(s);
    const text = findNote(s);
    note.textContent = text;
    note.hidden = text === "";
  };

  const step = (how: "older" | "newer" | "typed"): void => {
    const query = input.value;
    lost = false;
    // No wrap: at either end the bar stays put, and says so at the oldest.
    if (query !== "" && how === "older" && atOldest(results)) { paint(); return; }
    if (how === "typed" && fresh && query !== "") { term.clearSelection(); fresh = false; }
    else if (query !== "" && !isCurrent(term.getSelectionPosition())) anchor(query);
    const from = how === "typed" ? undefined : term.getSelectionPosition()?.start;
    stepping = true;
    try {
      if (how === "newer") addon.findNext(query, options);
      else addon.findPrevious(query, { ...options, incremental: how === "typed" });
      // Past the counting limit the place is unknown, so the ends are found
      // from the selection: a step that went round is stepped back, which
      // goes round again to the match it left.
      const to = term.getSelectionPosition()?.start;
      if (how !== "typed" && from && to && wrapped(how, from, to)) {
        if (how === "newer") addon.findPrevious(query, options);
        else addon.findNext(query, options);
      }
    } finally {
      stepping = false;
    }
    if (query === "") results = { index: -1, count: 0 };
    remember();
    reveal();
    pinView();
    paint();
  };

  /** A recount after output pauses: new counts, the same current match (or a
   *  note that it is gone), no scroll, and the selection left as it was. */
  const recount = (): void => {
    const query = input.value;
    if (closed || query === "") return;
    const before = term.getSelectionPosition();
    const ours = isCurrent(before);
    const had = current !== null;
    const at = currentLine();
    anchor(query);
    // Forget the cached search so the addon highlights and counts again, and
    // its cached line text (refreshed only on a line feed or cursor move, so a
    // line rewritten in place would be searched as it was): private, like the
    // override above.
    (addon as unknown as { _destroyLinesCache(): void })._destroyLinesCache();
    addon.clearDecorations();
    stepping = true;
    try {
      // noScroll is honoured by 0.15 but missing from its typings.
      addon.findPrevious(query, { ...options, incremental: true, noScroll: true } as ISearchOptions);
    } finally {
      stepping = false;
    }
    const now = term.getSelectionPosition();
    if (had) lost = lost || at < 0 || !now || now.start.y !== at || now.start.x !== current!.x;
    remember();
    if (!ours) restore(before);
    reveal();
    // Keep the hold only if there is one: once the user types into the
    // terminal it follows output again, and a recount must not stop that.
    if (pin) pinView();
    paint();
  };
  const scheduleRecount = (): void => {
    window.clearTimeout(recountTimer);
    recountTimer = window.setTimeout(recount, 200);
  };

  const subs: IDisposable[] = [
    addon.onDidChangeResults((r) => {
      results = { index: r.resultIndex, count: r.resultCount };
      paint();
    }),
    term.onWriteParsed(() => {
      if (pin && !pin.isDisposed && term.buffer.active.viewportY !== pin.line) term.scrollToLine(pin.line);
      // Trailing, like the addon's own: a terminal that never pauses is not
      // recounted until it does.
      scheduleRecount();
    }),
    // Typing into the terminal follows its output again; the terminal's own
    // replies, such as to a cursor position query, are not typing (#8956).
    term.onData((data) => { if (isUserInput(data, false)) { pin?.dispose(); pin = undefined; } }),
    term.onResize(() => scheduleRecount()),
    term.buffer.onBufferChange(() => { paint(); scheduleRecount(); }),
  ];
  // The soft keyboard opening moves the bar up after it has focus.
  const vv = window.visualViewport;
  const onViewport = (): void => { requestAnimationFrame(() => { if (!closed) { reveal(); pinView(); } }); };
  const repin = (): void => { requestAnimationFrame(() => { if (!closed) pinView(); }); };
  const listen = new AbortController();
  for (const type of ["wheel", "touchend", "pointerup"]) {
    h.host.addEventListener(type, repin, { capture: true, passive: true, signal: listen.signal });
  }
  vv?.addEventListener("resize", onViewport, { signal: listen.signal });
  // On a phone, going back to the terminal to type closes the bar: it would
  // sit over the keybar (same place, above it), and the lift would leave the
  // terminal the user types into moved up. close() drops the lift.
  term.textarea?.addEventListener("focus", () => {
    if (getComputedStyle(bar).position === "fixed") api.close(false);
  }, { signal: listen.signal });

  // The pane takes a mousedown outside its xterm host as a click on its chrome
  // and keeps the keyboard where it was; the bar's controls need theirs.
  bar.addEventListener("mousedown", (e) => e.stopPropagation());
  bar.addEventListener("focusin", () => {
    if (!focused) { focused = true; h.onFocusChange(true); }
  });
  bar.addEventListener("focusout", (e) => {
    if (focused && !bar.contains(e.relatedTarget as Node | null)) { focused = false; h.onFocusChange(false); }
  });
  bar.addEventListener("keydown", (e) => {
    e.stopPropagation();
    if (e.key === "Escape") {
      e.preventDefault();
      api.close(true);
    } else if (e.key === "Enter" && e.target === input && !e.isComposing && e.keyCode !== 229) {
      // WebKit sends the Enter that commits an IME conversion after
      // compositionend, with isComposing false but keyCode 229.
      e.preventDefault();
      step(e.shiftKey ? "newer" : "older");
    } else if (isFindChord(e)) {
      e.preventDefault();
      input.select();
    }
  });
  input.addEventListener("input", () => step("typed"));
  older.addEventListener("click", () => step("older"));
  newer.addEventListener("click", () => step("newer"));
  close.addEventListener("click", () => api.close(true));

  pinView();
  paint();

  const api: FindBar = {
    focus: () => { input.focus(); input.select(); },
    type: (text) => { input.value = text; step("typed"); },
    close: (refocus) => {
      if (closed) return;
      closed = true;
      listen.abort();
      window.clearTimeout(recountTimer);
      setShift(0);
      for (const s of subs) s.dispose();
      pin?.dispose();
      current?.marker?.dispose();
      // Takes the match highlights with it; the selection on the match stays,
      // so Cmd+C still copies it.
      addon.dispose();
      bar.remove();
      if (focused) { focused = false; h.onFocusChange(false); }
      h.onClose(refocus);
    },
  };
  return api;
}
