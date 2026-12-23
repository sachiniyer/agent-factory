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
  setTimer: (run: () => void, ms: number) => unknown;
  clearTimer: (timer: unknown) => void;
}

/** Where recognised text goes: one terminal, fixed at start. */
export interface VoiceTarget {
  paste(text: string): void;
  notice(message: string): void;
  focus(): void;
}

export type VoiceState = "idle" | "starting" | "listening" | "finishing";

export const VOICE_INSECURE = "Voice input needs https or localhost — open af over https to use the microphone.";
export const VOICE_UNSUPPORTED = "This browser has no speech recognition — use Chrome, Edge or Safari for voice input.";
export const VOICE_PRIVACY = "Your browser may send audio to its maker to turn it into text.";
export const VOICE_SILENT = "Voice input stopped — the browser stopped answering.";
/** How long "Finishing" waits for the last result after the button is clicked. */
export const FINISH_MS = 3000;
/** How long a recogniser may go without any event before af stops trusting it. */
export const SILENT_MS = 30000;

/** The one actionable sentence for a recognition error, or "" for an ordinary stop. */
export function voiceErrorMessage(error: string): string {
  switch (error) {
    case "not-allowed": return "Microphone blocked — allow it for this site in the browser's settings, then try again.";
    case "audio-capture": return "No microphone found — connect one and try again.";
    case "network": return "Speech service unreachable — this browser needs a network connection for voice input.";
    case "service-not-allowed":
    case "language-not-supported": return "This browser cannot recognise speech in this language — try another browser.";
    default: return "";
  }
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

  /** "" when voice input can start here, else why not, in one sentence. */
  unavailable(): string {
    if (this.host.create) return "";
    return this.host.secure ? VOICE_UNSUPPORTED : VOICE_INSECURE;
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
    if (state === "listening") this.finish();
    else if (state === "idle") void this.start(target);
    else this.abort();
    target.focus();
  }

  async start(target: VoiceTarget): Promise<void> {
    this.abort();
    const why = this.unavailable();
    if (why) { target.notice(why); return; }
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
    recogniser.onresult = (event) => {
      if (generation !== this.generation) return;
      for (let i = event.resultIndex; i < event.results.length; i++) {
        const result = event.results[i];
        if (!result?.isFinal || inserted.has(i)) continue;
        inserted.add(i);
        const text = sanitiseSpeech(result[0]?.transcript ?? "");
        if (!text) continue;
        target.paste(wrote ? ` ${text}` : text);
        wrote = true;
      }
      if (this.current === "listening") this.arm(SILENT_MS, () => { target.notice(VOICE_SILENT); this.abort(); });
    };
    recogniser.onerror = (event) => {
      if (generation !== this.generation) return;
      const message = voiceErrorMessage(event.error);
      if (message) target.notice(message);
      this.abort();
    };
    recogniser.onend = () => { if (generation === this.generation) this.abort(); };
    try {
      recogniser.start();
    } catch {
      target.notice(voiceErrorMessage("audio-capture"));
      this.abort();
      return;
    }
    this.set("listening");
    this.arm(SILENT_MS, () => { target.notice(VOICE_SILENT); this.abort(); });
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
  const sw = window as unknown as SpeechWindow;
  const Ctor = sw.SpeechRecognition ?? sw.webkitSpeechRecognition;
  const available = sw.SpeechRecognition?.available;
  const storage = (): Storage | null => { try { return window.localStorage; } catch { return null; } };
  const voice = shared = new VoiceInput({
    create: Ctor ? () => new Ctor() : undefined,
    available: available ? (options) => available.call(sw.SpeechRecognition, options) : undefined,
    secure: window.isSecureContext,
    lang: navigator.language || "en-US",
    confirmPrivacy: (message) => privacyPrompt(message),
    remembered: () => storage()?.getItem(PRIVACY_KEY) === "1",
    remember: () => { try { storage()?.setItem(PRIVACY_KEY, "1"); } catch { /* asked again next time */ } },
    setTimer: (run, ms) => window.setTimeout(run, ms),
    clearTimer: (timer) => window.clearTimeout(timer as number),
  });
  window.addEventListener("pagehide", () => voice.abort());
  document.addEventListener("visibilitychange", () => { if (document.hidden) voice.abort(); });
  // Window capture runs before the app's document-level key handling and
  // xterm's textarea, so this Esc never reaches the agent.
  window.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && voice.escape()) { event.preventDefault(); event.stopImmediatePropagation(); }
  }, true);
  return voice;
}

const LABELS: Record<VoiceState, string> = { idle: "Dictate", starting: "Starting…", listening: "Listening", finishing: "Finishing…" };

/** The toggle, bound to whichever terminal `target()` names when pressed. */
export function voiceButton(className: string, target: () => VoiceTarget | null): { button: HTMLButtonElement; dispose(): void } {
  const voice = voiceInput();
  const button = document.createElement("button");
  button.type = "button";
  button.className = className;
  button.setAttribute("aria-label", "Voice input");
  const why = voice.unavailable();
  if (why) button.setAttribute("aria-description", why);
  const paint = (): void => {
    const state = voice.state(target());
    button.textContent = LABELS[state];
    button.dataset.state = state;
    button.setAttribute("aria-pressed", String(state !== "idle"));
    button.title = why || (state === "idle" ? "Type what you say into this session · Never submitted" : "Stop voice input · Esc");
  };
  // A pressed mouse button must not take the keyboard from the terminal.
  button.addEventListener("mousedown", (event) => event.preventDefault());
  button.addEventListener("click", () => {
    const t = target();
    if (t) voice.toggle(t);
  });
  const unsubscribe = voice.subscribe(paint);
  paint();
  return { button, dispose: unsubscribe };
}
