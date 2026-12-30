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
import { atOldest, findCount, findNote, isFindChord, type FindState } from "./terminal_find_words.js";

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
  // The current match, by a marker on its line so a trim of the oldest lines
  // moves it rather than leaving it pointing at another line.
  let current: { marker: IMarker | undefined; y: number; x: number } | null = null;
  // The top line of the view the bar holds; output must not move it.
  let pin: IMarker | undefined;

  const lineMarker = (y: number): IMarker | undefined => {
    const b = term.buffer.active;
    return b.type === "normal" ? term.registerMarker(y - (b.baseY + b.cursorY)) : undefined;
  };
  const remember = (): void => {
    current?.marker?.dispose();
    const sel = term.getSelectionPosition();
    current = sel ? { marker: lineMarker(sel.start.y), y: sel.start.y, x: sel.start.x } : null;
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
    if (query !== "") {
      // No wrap: at either end the bar stays put, and says so at the oldest.
      if (how === "older" && atOldest(results)) { paint(); return; }
      if (how === "newer" && results.count > 0 && results.count < LIMIT && results.index === results.count - 1) { paint(); return; }
    }
    stepping = true;
    try {
      if (how === "newer") addon.findNext(query, options);
      else addon.findPrevious(query, { ...options, incremental: how === "typed" });
    } finally {
      stepping = false;
    }
    if (query === "") results = { index: -1, count: 0 };
    remember();
    pinView();
    paint();
  };

  const subs: IDisposable[] = [
    addon.onDidChangeResults((r) => {
      results = { index: r.resultIndex, count: r.resultCount };
      // A recount after new output (the addon reruns on every write) keeps the
      // match it was on; when it cannot, say so instead of moving silently.
      if (!stepping && current) {
        const sel = term.getSelectionPosition();
        const y = current.marker ? (current.marker.isDisposed ? -1 : current.marker.line) : current.y;
        if (!sel || sel.start.y !== y || sel.start.x !== current.x) lost = true;
        remember();
      }
      paint();
    }),
    term.onWriteParsed(() => {
      if (pin && !pin.isDisposed && term.buffer.active.viewportY !== pin.line) term.scrollToLine(pin.line);
    }),
    // Typing into the terminal follows its output again.
    term.onData(() => { pin?.dispose(); pin = undefined; }),
    term.buffer.onBufferChange(() => paint()),
  ];
  const repin = (): void => { requestAnimationFrame(() => { if (!closed) pinView(); }); };
  const listen = new AbortController();
  for (const type of ["wheel", "touchend", "pointerup"]) {
    h.host.addEventListener(type, repin, { capture: true, passive: true, signal: listen.signal });
  }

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
    } else if (e.key === "Enter" && e.target === input && !e.isComposing) {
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
    close: (refocus) => {
      if (closed) return;
      closed = true;
      listen.abort();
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
