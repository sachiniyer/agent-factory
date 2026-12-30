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

export type TellOutcome = { status: string } | { error: string };

/** How the box words a send's result, and whether the text goes. */
export function tellResult(outcome: TellOutcome): { text: string; clear: boolean } {
  if ("error" in outcome) {
    return { text: `Not delivered · ${outcome.error || "the daemon refused the message"}`, clear: false };
  }
  switch (outcome.status) {
    case "delivered":
      return { text: "Delivered to the agent", clear: true };
    case "not-delivered":
      return { text: "Not delivered · the agent's input box did not take it — your text is still here", clear: false };
    default:
      // sent-unverified, could-not-confirm, and anything a newer daemon adds:
      // none of them claims delivery.
      return { text: "Sent, but af could not confirm delivery · check the Agent tab before sending it again", clear: false };
  }
}

/** Shown once a send has waited this long: the daemon holds a send to a host
 *  that is not answering, and sends nothing until it does. */
export const HELD_MS = 3000;
export const HELD_TEXT = "Waiting for the session to answer · nothing has been sent yet";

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

  let busy = false;
  let closed = false;
  const submit = async (): Promise<void> => {
    const message = text.value.trim();
    if (busy || message === "") return;
    busy = true;
    send.disabled = true;
    status.textContent = "Sending…";
    const held = setTimeout(() => { if (busy) status.textContent = HELD_TEXT; }, HELD_MS);
    let result: { text: string; clear: boolean };
    try {
      const reply = await d.send(`${tellPrefix(d.name, d.address)}\n${message}`);
      result = tellResult({ status: reply.status ?? "" });
    } catch (e) {
      result = tellResult({ error: e instanceof Error ? e.message : String(e) });
    }
    clearTimeout(held);
    busy = false;
    send.disabled = false;
    // Only the text that went: anything typed since stays.
    if (result.clear && drafts.get(d.key)?.trim() === message) drafts.delete(d.key);
    if (closed) return;
    status.textContent = result.text;
    if (result.clear && text.value.trim() === message) text.value = "";
  };

  const handle: TellHandle = {
    target,
    close() {
      if (closed) return;
      closed = true;
      changed();
      for (const off of cleanup) off();
      box.remove();
      d.onClose();
    },
  };
  text.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") userInput();
    if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      void submit();
    } else if (e.key === "Escape") {
      e.preventDefault();
      handle.close();
    }
    // The box's keys are the box's: none reaches the app's own shortcuts.
    e.stopPropagation();
  });
  send.addEventListener("click", () => void submit());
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
