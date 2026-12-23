// Voice input (#8736): the browser's own SpeechRecognition types what the user
// says into one terminal, through the same paste path as the Paste key, and never
// submits it. Only final results are inserted, stripped of every control
// character and newline, so recognised text can neither press Enter nor drive the
// terminal.
//
// The terminal is fixed when listening starts. The button stops gracefully: the
// last word, which usually arrives just after the click, is still inserted while
// the button reads "Finishing". Every other stop — Esc, a session or tab switch,
// a disconnect, a hidden page, a silent recogniser — aborts and drops what is
// pending.
//
// Where recognition is missing (no constructor, or a plain-http page), or has
// failed here before (Brave's desktop API has no service behind it; an iOS
// browser may lack Apple's speech permission), the button opens a text sheet
// instead: the phone keyboard's own dictation key works there with no page
// microphone and no https, and Insert takes the same cleaned paste path.

import type { SheetCopy } from "./terminal-keybar.js";
import { icon } from "./icon.js";

/** The slice of SpeechRecognition this module uses, so tests can fake it. */
export interface Recogniser {
  lang: string;
  continuous: boolean;
  interimResults: boolean;
  processLocally?: boolean;
  onresult: ((event: { resultIndex: number; results: ArrayLike<ArrayLike<{ transcript: string }> & { isFinal: boolean }> }) => void) | null;
  onerror: ((event: { error: string }) => void) | null;
  onend: (() => void) | null;
  start(): void;
  stop(): void;
  abort(): void;
}

export interface SpeechHost {
  /** SpeechRecognition or webkitSpeechRecognition; absent when unsupported or
   *  outside a secure context (the interface is [SecureContext]). */
  create?: () => Recogniser;
  /** SpeechRecognition.available, where the browser offers on-device recognition. */
  available?: (options: { langs: string[]; processLocally: boolean }) => Promise<string>;
  secure: boolean;
  lang: string;
  /** Asks once per browser before audio may leave the device. */
  confirmPrivacy: (message: string) => Promise<boolean>;
  remembered: () => boolean;
  remember: () => void;
  /** Whether recognition failed at run time in this browser before. */
  failedBefore: () => boolean;
  rememberFailure: (failed: boolean) => void;
  /** Whether recognition ever gave a result in this browser: once it has, a
   *  later stop is a pause or an outage, never a broken browser. */
  workedBefore: () => boolean;
  rememberWorked: () => void;
  /** A touch device, whose on-screen keyboard has a dictation key. */
  touch: boolean;
  setTimer: (run: () => void, ms: number) => unknown;
  clearTimer: (timer: unknown) => void;
}

/** Where recognised text goes: one terminal, fixed at start. */
export interface VoiceTarget {
  paste(text: string): void;
  notice(message: string): void;
  focus(): void;
  /** Opens the text sheet, synchronously (iOS raises the keyboard only then). */
  sheet(copy: SheetCopy): void;
}

export type VoiceState = "idle" | "starting" | "listening" | "finishing";

const INSTEAD = " — tap the microphone again to dictate with the keyboard instead.";
const AGAIN = " — tap the microphone to start again.";
export const VOICE_INSECURE = "Speech recognition needs https or localhost — tap to dictate with the keyboard instead.";
export const VOICE_UNSUPPORTED = "This browser has no speech recognition — tap to dictate with the keyboard instead.";
export const VOICE_FAILED = "Speech recognition failed in this browser — tap to dictate with the keyboard, or try voice again from there.";
export const VOICE_PRIVACY = "Your browser may send audio to its maker to turn it into text.";
export const VOICE_SILENT = "Voice input stopped answering";
export const VOICE_EMPTY = "Voice input ended without hearing anything";
export const VOICE_NO_TERMINAL = "Voice input types into a terminal — select a session's terminal tab to use it.";
/** How long "Finishing" waits for the last result after the button is clicked. */
export const FINISH_MS = 3000;
/** How long a recogniser may go without any event before af stops trusting it. */
export const SILENT_MS = 30000;

/** What went wrong with recognition, or "" for an ordinary stop (no-speech,
 *  aborted). */
export function voiceErrorReason(error: string): string {
  switch (error) {
    case "not-allowed": return "Microphone blocked for this site";
    case "audio-capture": return "No microphone found";
    case "network": return "This browser's speech service is unreachable";
    case "service-not-allowed":
    case "language-not-supported": return "This browser won't recognise speech here";
    default: return "";
  }
}

/** The one actionable sentence for a stop with `reason`. Where recognition has
 *  never worked, the next tap opens the dictation sheet; where it has, this was
 *  a pause or a passing outage, and the next tap simply listens again. */
export function voiceStopMessage(reason: string, workedBefore: boolean): string {
  return reason + (workedBefore ? AGAIN : INSTEAD);
}

/** Recognised text as plain words: every C0/C1 control, DEL and line or
 *  paragraph separator becomes a space, so nothing inserted can submit a line
 *  or reach the terminal as a key. */
export function sanitiseSpeech(text: string): string {
  // eslint-disable-next-line no-control-regex
  return text.replace(/[\u0000-\u001f\u007f-\u009f\u2028\u2029]/g, " ").replace(/\s+/g, " ").trim();
}

export class VoiceInput {
  private target: VoiceTarget | null = null;
  private recogniser: Recogniser | null = null;
  private current: VoiceState = "idle";
  private generation = 0;
  private timer: unknown = null;
  private readonly listeners = new Set<() => void>();

  constructor(private readonly host: SpeechHost) {}

  /** "" when recognition can start here, else why the button opens the text
   *  sheet instead, in one sentence. */
  unavailable(): string {
    if (!this.host.create) return this.host.secure ? VOICE_UNSUPPORTED : VOICE_INSECURE;
    return this.host.failedBefore() ? VOICE_FAILED : "";
  }

  /** The state as seen from `target`'s button: idle unless it is the one listening. */
  state(target?: VoiceTarget | null): VoiceState {
    return target === undefined || target === this.target ? this.current : "idle";
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  }

  /** The button: start, or stop gracefully when this target is listening. The
   *  keyboard goes back to the terminal either way, so Enter sends. */
  toggle(target: VoiceTarget): void {
    const state = this.state(target);
    if (state === "idle" && this.unavailable()) { this.openSheet(target); return; }
    if (state === "listening") this.finish();
    else if (state === "idle") void this.start(target);
    else this.abort();
    target.focus();
  }

  /** The fallback: the keyboard's own dictation into a text sheet. */
  openSheet(target: VoiceTarget): void {
    this.abort();
    target.sheet({
      title: "Dictate",
      hint: this.host.touch
        ? "Tap the microphone on your keyboard and speak, then tap Insert — nothing is sent until you press Enter."
        : "Start your system's dictation (Windows key+H, or the Dictation shortcut on a Mac) and speak, then click Insert — nothing is sent until you press Enter.",
      label: "Text to insert",
      placeholder: "Speak or type here",
      send: "Insert",
      clean: sanitiseSpeech,
      prose: true,
      retry: this.host.create ? { label: "Try voice again", run: () => { this.host.rememberFailure(false); void this.start(target); } } : undefined,
    });
  }

  async start(target: VoiceTarget): Promise<void> {
    this.abort();
    if (!this.host.create) { this.openSheet(target); return; }
    const generation = this.generation;
    this.target = target;
    this.set("starting");
    // On-device only where the language is already installed: install() would
    // download a language pack unasked, and processLocally without one fails
    // with service-not-allowed.
    let local = false;
    try {
      local = await this.host.available?.({ langs: [this.host.lang], processLocally: true }) === "available";
    } catch { /* the browser's default, behind the notice below */ }
    if (generation !== this.generation) return;
    if (!local && !this.host.remembered()) {
      const ok = await this.host.confirmPrivacy(VOICE_PRIVACY);
      if (generation !== this.generation) return;
      if (!ok) { this.abort(); return; }
      this.host.remember();
      target.focus();
    }
    const recogniser = this.host.create!();
    this.recogniser = recogniser;
    recogniser.lang = this.host.lang;
    recogniser.continuous = true;
    recogniser.interimResults = false;
    if (local) recogniser.processLocally = true;
    // Each final result is inserted once, by index: some Android browsers
    // deliver the same final result again in a later event.
    const inserted = new Set<number>();
    let wrote = false;
    let heard = false;
    // Present but broken must not leave a dead button: remember the failure,
    // so the next tap opens the sheet directly (it cannot open from here,
    // outside a tap, and still raise the iOS keyboard).
    const fail = (reason: string): void => {
      const worked = this.host.workedBefore();
      if (!worked) this.host.rememberFailure(true);
      target.notice(voiceStopMessage(reason, worked));
      this.abort();
    };
    recogniser.onresult = (event) => {
      if (generation !== this.generation) return;
      heard = true;
      for (let i = event.resultIndex; i < event.results.length; i++) {
        const result = event.results[i];
        if (!result?.isFinal || inserted.has(i)) continue;
        inserted.add(i);
        const text = sanitiseSpeech(result[0]?.transcript ?? "");
        if (!text) continue;
        if (!wrote) this.host.rememberWorked();
        target.paste(wrote ? ` ${text}` : text);
        wrote = true;
      }
      if (this.current === "listening") this.arm(SILENT_MS, () => fail(VOICE_SILENT));
    };
    recogniser.onerror = (event) => {
      if (generation !== this.generation) return;
      heard = true;
      const reason = voiceErrorReason(event.error);
      if (reason) fail(reason);
      else this.abort();
    };
    // An end with no result and no error, before any stop was asked for, is
    // the reported iOS failure (the session ends at once and hears nothing).
    recogniser.onend = () => {
      if (generation !== this.generation) return;
      if (!heard && this.current === "listening") fail(VOICE_EMPTY);
      else this.abort();
    };
    try {
      recogniser.start();
    } catch {
      fail(voiceErrorReason("audio-capture"));
      return;
    }
    this.set("listening");
    this.arm(SILENT_MS, () => fail(VOICE_SILENT));
  }

  /** The graceful stop: results already spoken still arrive, then idle. */
  finish(): void {
    if (this.current !== "listening" || !this.recogniser) return;
    this.set("finishing");
    try { this.recogniser.stop(); } catch { this.abort(); return; }
    this.arm(FINISH_MS, () => this.abort());
  }

  /** Stops at once and drops anything still in flight. */
  abort(): void {
    this.generation += 1;
    if (this.timer !== null) this.host.clearTimer(this.timer);
    this.timer = null;
    const recogniser = this.recogniser;
    this.recogniser = null;
    this.target = null;
    if (recogniser) {
      recogniser.onresult = recogniser.onerror = recogniser.onend = null;
      try { recogniser.abort(); } catch { /* already ended */ }
    }
    this.set("idle");
  }

  /** The active session and tab now show `target` (null for none): listening
   *  for any other terminal stops. */
  shown(target: VoiceTarget | null): void {
    if (this.target && this.target !== target) this.abort();
    // Repaint either way: the button is disabled while no terminal is shown.
    for (const listener of this.listeners) listener();
  }

  /** Its terminal closed or disconnected. */
  release(target: VoiceTarget): void {
    if (this.target === target) this.abort();
  }

  /** Esc while listening only stops listening; the caller swallows the key so
   *  it never reaches the agent as an interrupt. Not while the privacy notice is
   *  open: that is the notice's own Esc. */
  escape(): boolean {
    if (this.current !== "listening" && this.current !== "finishing") return false;
    this.abort();
    return true;
  }

  private arm(ms: number, run: () => void): void {
    if (this.timer !== null) this.host.clearTimer(this.timer);
    const generation = this.generation;
    this.timer = this.host.setTimer(() => { if (generation === this.generation) run(); }, ms);
  }

  private set(state: VoiceState): void {
    if (this.current === state) return;
    this.current = state;
    for (const listener of this.listeners) listener();
  }
}

// --- browser glue -------------------------------------------------------------

const PRIVACY_KEY = "af.voice.privacy-noted";
const FAILED_KEY = "af.voice.failed";
const WORKED_KEY = "af.voice.worked";
let privacyPrompt: (message: string) => Promise<boolean> = async () => false;
let shared: VoiceInput | undefined;

/** index.ts supplies the modal that asks before audio may leave the device. */
export function setVoicePrivacyPrompt(prompt: (message: string) => Promise<boolean>): void {
  privacyPrompt = prompt;
}

type SpeechWindow = { SpeechRecognition?: (new () => Recogniser) & { available?: SpeechHost["available"] }; webkitSpeechRecognition?: new () => Recogniser };

/** The page's one voice input: one terminal listens at a time. */
export function voiceInput(): VoiceInput {
  if (shared) return shared;
  // globalThis, not window: split.ts and terminal.ts reach this from node
  // unit tests too, where there is no window and nothing to listen with.
  const sw = globalThis as unknown as SpeechWindow & Partial<Window>;
  const Ctor = sw.SpeechRecognition ?? sw.webkitSpeechRecognition;
  const available = sw.SpeechRecognition?.available;
  const storage = (): Storage | null => { try { return sw.localStorage ?? null; } catch { return null; } };
  const voice = shared = new VoiceInput({
    create: Ctor ? () => new Ctor() : undefined,
    available: available ? (options) => available.call(sw.SpeechRecognition, options) : undefined,
    secure: sw.isSecureContext ?? false,
    lang: sw.navigator?.language || "en-US",
    confirmPrivacy: (message) => privacyPrompt(message),
    remembered: () => storage()?.getItem(PRIVACY_KEY) === "1",
    remember: () => { try { storage()?.setItem(PRIVACY_KEY, "1"); } catch { /* asked again next time */ } },
    failedBefore: () => storage()?.getItem(FAILED_KEY) === "1",
    workedBefore: () => storage()?.getItem(WORKED_KEY) === "1",
    rememberWorked: () => { try { storage()?.setItem(WORKED_KEY, "1"); storage()?.removeItem(FAILED_KEY); } catch { /* treated as new next time */ } },
    touch: sw.matchMedia?.("(pointer: coarse)").matches ?? false,
    rememberFailure: (failed) => {
      try { if (failed) storage()?.setItem(FAILED_KEY, "1"); else storage()?.removeItem(FAILED_KEY); } catch { /* tries voice again next time */ }
    },
    setTimer: (run, ms) => setTimeout(run, ms),
    clearTimer: (timer) => clearTimeout(timer as ReturnType<typeof setTimeout>),
  });
  if (typeof window === "undefined" || typeof document === "undefined") return voice;
  window.addEventListener("pagehide", () => voice.abort());
  document.addEventListener("visibilitychange", () => { if (document.hidden) voice.abort(); });
  // Window capture runs before the app's document-level key handling and
  // xterm's textarea, so this Esc never reaches the agent.
  window.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && voice.escape()) { event.preventDefault(); event.stopImmediatePropagation(); }
  }, true);
  return voice;
}

const LABELS: Record<VoiceState, string> = { idle: "", starting: "Starting…", listening: "Listening", finishing: "Finishing…" };

/** The toggle, bound to whichever terminal `target()` names when pressed: a
 *  microphone, and a static word while it is busy. */
export function voiceButton(className: string, target: () => VoiceTarget | null): { button: HTMLButtonElement; dispose(): void } {
  const voice = voiceInput();
  const button = document.createElement("button");
  button.type = "button";
  button.className = className;
  button.setAttribute("aria-label", "Voice input");
  const label = document.createElement("span");
  button.append(icon("mic"), label);
  const paint = (): void => {
    const t = target();
    const state = voice.state(t);
    const why = t ? voice.unavailable() : VOICE_NO_TERMINAL;
    button.disabled = !t;
    label.textContent = LABELS[state];
    button.setAttribute("data-state", state);
    button.setAttribute("aria-pressed", String(state !== "idle"));
    if (why) button.setAttribute("aria-description", why);
    else button.removeAttribute("aria-description");
    button.title = state !== "idle" ? "Stop voice input · Esc" : why || "Type what you say into this session · Never submitted";
  };
  // A pressed mouse button must not take the keyboard from the terminal.
  button.addEventListener("mousedown", (event) => event.preventDefault());
  button.addEventListener("click", () => {
    const t = target();
    if (t) voice.toggle(t);
    paint();
  });
  const unsubscribe = voice.subscribe(paint);
  paint();
  return { button, dispose: unsubscribe };
}
