// "Tell the agent" (#8952): a small text box over the bottom of a web tab that
// sends what the user types to the session's agent through /v1/SendPrompt, with
// one line in front naming the tab, so a page can be talked about without
// leaving it.
//
// A lazy chunk (lazy/tell-agent.js): the shell draws only the bar's button and
// loads this on its first click. Everything the shell already carries — the
// daemon call, the page's one voice input — comes in through TellDeps rather
// than an import, which would bundle a second copy here (and, for voice input,
// a second microphone singleton).
//
// The framed page has no way in: there is no message listener, and the box
// takes its tab's name and address from the snapshot the shell holds.

import type { VoiceTarget } from "./voice-input.js";

/** What the shell hands the box. */
export interface TellDeps {
  /** The tab's name and stored target, both written by an agent. */
  name: string;
  address: string;
  /** The session and tab the draft belongs to. */
  key: string;
  /** /v1/SendPrompt for this session; rejects with the daemon's message. */
  send(prompt: string): Promise<{ status?: string }>;
  voiceButton(className: string, target: () => VoiceTarget | null): { button: HTMLButtonElement; dispose(): void };
  /** voice-input.ts graphemes: what one of voice input's backspaces removes. */
  graphemes(text: string): string[];
  /** The box closed, by the user or because its pane went away. */
  onClose(): void;
}

export interface TellHandle {
  /** Where dictation types while the box is open. */
  target: VoiceTarget;
  close(): void;
}

/** The longest name and address the prefix carries, in code points. */
export const NAME_MAX = 80;
export const ADDRESS_MAX = 300;

/** Drafts by session and tab, for as long as the page is open. */
const drafts = new Map<string, string>();

// C0 and C1 controls, DEL, format characters (bidi overrides, zero-width
// joiners) and the line and paragraph separators: nothing in the prefix may
// start a line or reorder what the agent reads.
// eslint-disable-next-line no-control-regex
const UNPRINTABLE = /[\p{Cc}\p{Cf}\u2028\u2029]/gu;

/** Agent-written text as one bounded line. */
export function oneLine(text: string, max: number): string {
  const flat = text.replace(UNPRINTABLE, " ").replace(/\s+/g, " ").trim();
  const chars = Array.from(flat);
  return chars.length <= max ? flat : chars.slice(0, max - 1).join("").trimEnd() + "…";
}

/** The stored target without its user:password part; query and fragment stay. */
export function displayAddress(address: string): string {
  const raw = address.trim();
  try {
    const url = new URL(raw);
    url.username = "";
    url.password = "";
    return url.href;
  } catch {
    // Not a URL the browser parses: drop anything that looks like userinfo.
    return raw.replace(/^((?:[a-z][a-z\d+.-]*:)?\/\/)?[^/?#@]*@/i, "$1");
  }
}

/** The line in front of every message. */
export function tellPrefix(name: string, address: string): string {
  const tab = oneLine(name.replace(/"/g, "'"), NAME_MAX);
  const at = oneLine(displayAddress(address), ADDRESS_MAX) || "no address";
  return tab ? `About the web tab "${tab}" (opened at ${at}):` : `About a web tab (opened at ${at}):`;
}

/** The phrase the daemon puts in every refusal made before anything was sent. */
export const NOT_DELIVERED_MARKER = "prompt not delivered";
const UNCONFIRMED = "Sent, but af could not confirm delivery · check the Agent tab before sending it again";

export type TellOutcome = { status: string } | { error: string };

/** How the box words a send's result, and whether the text goes. */
export function tellResult(outcome: TellOutcome): { text: string; clear: boolean } {
  if ("error" in outcome) {
    // Only the daemon's own pre-flight refusals prove nothing reached the
    // agent: they carry its "prompt not delivered" marker (daemon/delivery.go
    // notDeliveredMarker). A failure after the send began, or a lost reply,
    // may have landed, as the CLI's could-not-confirm says for the same errors.
    if (outcome.error.includes(NOT_DELIVERED_MARKER)) return { text: `Not delivered · ${outcome.error}`, clear: false };
    return { text: `${UNCONFIRMED}${outcome.error ? ` · ${outcome.error}` : ""}`, clear: false };
  }
  switch (outcome.status) {
    case "delivered":
      return { text: "Delivered to the agent", clear: true };
    case "not-delivered":
      return { text: "Not delivered · the agent's input box did not take it — your text is still here", clear: false };
    default:
      // sent-unverified, could-not-confirm, and anything a newer daemon adds:
      // none of them claims delivery.
      return { text: UNCONFIRMED, clear: false };
  }
}

/** Shown once a send has waited this long. The browser cannot tell a send the
 *  daemon holds for a host that is not answering from one still being
 *  delivered and checked, so the words claim neither. */
export const HELD_MS = 3000;
export const HELD_TEXT = "Waiting for the session to answer…";

/** A tab's send, which outlives the box that started it: a box opened while
 *  it is in flight shows it sending, with Send off, and then its result. */
interface SendState {
  busy: boolean;
  status: string;
  /** The text that went, once delivered: an open box clears it if unchanged. */
  cleared: string | null;
  listeners: Set<() => void>;
}
const sends = new Map<string, SendState>();

export function sendState(key: string): SendState {
  let state = sends.get(key);
  if (!state) sends.set(key, (state = { busy: false, status: "", cleared: null, listeners: new Set() }));
  return state;
}

function update(state: SendState, change: Partial<SendState>): void {
  Object.assign(state, change);
  for (const listener of state.listeners) listener();
}

/** Sends `message` for the tab `key`, unless one is already in flight there. */
export async function sendFor(key: string, message: string, d: TellDeps): Promise<void> {
  const state = sendState(key);
  if (state.busy) return;
  update(state, { busy: true, status: "Sending…", cleared: null });
  const held = setTimeout(() => { if (state.busy) update(state, { status: HELD_TEXT }); }, HELD_MS);
  let result: { text: string; clear: boolean };
  try {
    const reply = await d.send(`${tellPrefix(d.name, d.address)}\n${message}`);
    result = tellResult({ status: reply.status ?? "" });
  } catch (e) {
    result = tellResult({ error: e instanceof Error ? e.message : String(e) });
  }
  clearTimeout(held);
  // Only the text that went: anything typed since stays.
  if (result.clear && drafts.get(key)?.trim() === message) drafts.delete(key);
  update(state, { busy: false, status: result.text, cleared: result.clear ? message : null });
}

export function openTellBox(host: HTMLElement, d: TellDeps): TellHandle {
  const box = document.createElement("div");
  box.className = "af-tell";
  box.setAttribute("role", "group");
  box.setAttribute("aria-label", "Tell the agent");
  const text = document.createElement("textarea");
  text.className = "af-input af-tell-text";
  text.rows = 2;
  text.placeholder = "Tell the agent about this page…";
  text.setAttribute("aria-label", "Message to the agent about this page");
  text.setAttribute("enterkeyhint", "send");
  text.value = drafts.get(d.key) ?? "";
  const status = document.createElement("p");
  status.className = "af-tell-status";
  status.setAttribute("role", "status");
  const actions = document.createElement("div");
  actions.className = "af-tell-actions";
  const close = document.createElement("button");
  close.type = "button";
  close.className = "af-ghost af-tell-close";
  close.textContent = "Close";
  close.title = "Close · Esc · the draft stays";
  const send = document.createElement("button");
  send.type = "button";
  send.className = "af-primary af-tell-send";
  send.textContent = "Send";
  send.title = "Send · Enter · Shift+Enter for a new line";

  // Voice input's view of the box (voice-input.ts VoiceTarget): it types at
  // the caret and only ever erases what it typed; the user's own keys, clicks
  // and edits freeze that text.
  let marks = 0;
  let dictated = false;
  const userInput = (): void => { marks += 1; dictated = false; };
  const caret = (): number => text.selectionStart ?? text.value.length;
  const changed = (): void => {
    if (text.value === "") drafts.delete(d.key);
    else drafts.set(d.key, text.value);
  };
  const target: VoiceTarget = {
    paste(words) {
      text.setRangeText(words, caret(), text.selectionEnd ?? caret(), "end");
      dictated = true;
      changed();
    },
    erase(count) {
      const end = caret();
      const before = d.graphemes(text.value.slice(0, end));
      const keep = before.slice(0, Math.max(0, before.length - count)).join("").length;
      text.setRangeText("", keep, end, "end");
      changed();
    },
    mark: () => marks,
    lineStart: () => { const at = caret(); return at === 0 || text.value[at - 1] === "\n"; },
    notice: (message) => { status.textContent = message; },
    focus: () => text.focus(),
    // Recognition is not available here: the box is already a text field, so
    // the keyboard's own dictation key works in it.
    sheet: () => {
      text.focus();
      status.textContent = "Use your keyboard's dictation to speak into the box · nothing is sent until you press Send";
    },
    continues: () => dictated,
  };
  text.addEventListener("input", () => { userInput(); changed(); });
  text.addEventListener("pointerdown", userInput);

  let closed = false;
  const state = sendState(d.key);
  const paint = (): void => {
    send.disabled = state.busy;
    status.textContent = state.status;
    if (state.cleared !== null && text.value.trim() === state.cleared) {
      text.value = "";
      userInput();
    }
    state.cleared = null;
  };
  state.listeners.add(paint);
  paint();
  // Sending is the user's own input, as Enter is in a terminal: voice input
  // freezes what it typed, so what goes is what was on screen, a late
  // correction of it is dropped, and listening goes on with the next words.
  const submit = (): void => {
    userInput();
    const message = text.value.trim();
    if (message !== "") void sendFor(d.key, message, d);
  };

  const handle: TellHandle = {
    target,
    close() {
      if (closed) return;
      closed = true;
      changed();
      state.listeners.delete(paint);
      for (const off of cleanup) off();
      box.remove();
      d.onClose();
    },
  };
  text.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") userInput();
    // Safari fires the Enter that commits an IME conversion after
    // compositionend, with isComposing false and keyCode 229.
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
      e.preventDefault();
      submit();
    } else if (e.key === "Escape") {
      e.preventDefault();
      handle.close();
    }
    // The box's keys are the box's: none reaches the app's own shortcuts.
    e.stopPropagation();
  });
  // Send turns itself off while the message goes, and a disabled button drops
  // focus to the page, where the next key would reach the app: hand it back.
  send.addEventListener("click", () => { submit(); text.focus(); });
  close.addEventListener("click", () => handle.close());
  const voice = d.voiceButton("af-ghost af-term-voice af-tell-voice", () => (closed ? null : target));
  const cleanup = [voice.dispose];
  actions.append(voice.button, close, send);
  box.append(text, status, actions);
  host.append(box);
  text.focus();
  text.setSelectionRange(text.value.length, text.value.length);
  return handle;
}
