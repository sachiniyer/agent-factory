// Voice input (#8736): the browser's own SpeechRecognition types what the user
// says into one terminal, through the same paste path as the Paste key, and never
// submits it. Recognised text is stripped of every control character and
// newline, so it can neither press Enter nor drive the terminal.
//
// Words are typed while the user speaks (#8797). Recognisers revise the words
// they have not finalised, so each new version is applied as the smallest edit:
// keep the common start, backspace over the rest, paste the new end. The rule
// that keeps this safe: af only ever deletes characters voice input itself typed
// for text that is not final yet. The user's own input to that terminal — a
// key, a paste, Enter, the phone's key bar, a click — freezes that text: it
// stays as typed and nothing of it is deleted any more. Later versions skip as
// many words as were typed and go on with the rest, after Enter on a fresh
// line. What the terminal sends by itself (query replies, focus and wheel
// reports) freezes nothing. A final result closes its text for good. Backspaces count
// graphemes, the backspace is the only control byte this ever sends, and edits
// come at most every EDIT_MS, always ending on the newest version. Unsettled
// text is typed only up to its first grapheme of several code points (earlyText),
// so one backspace removes exactly one code point in every program.
//
// The microphone stays on until it is turned off (#8798): when the browser ends
// recognition by itself, after a pause, af starts it again, so silence is not a
// failure. Restarts are spaced out, and a recogniser that keeps ending at once,
// or will not start again without a tap, stops with a notice. After a pause of
// QUIET_MS a phrase needs MIN_WORDS words before any of it is typed, so noise
// stays out; after IDLE_MS without words the microphone turns off.
//
// The terminal is fixed when listening starts. The button stops gracefully: the
// last word, which usually arrives just after the click, is still inserted while
// the button reads "Finishing". Every other stop — Esc, a session or tab switch,
// a disconnect, a hidden page — aborts, keeps the words already typed, and
// cancels a pending restart.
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
  onresult: ((event: { resultIndex: number; results: ArrayLike<ArrayLike<{ transcript: string; confidence?: number }> & { isFinal: boolean }> }) => void) | null;
  onerror: ((event: { error: string }) => void) | null;
  onend: (() => void) | null;
  start(): void;
  stop(): void;
  abort(): void;
}

/** The facts voice input keeps per browser. */
export type VoiceFact = "privacy-noted" | "failed" | "worked";

export interface SpeechHost {
  /** SpeechRecognition or webkitSpeechRecognition; absent when unsupported or
   *  outside a secure context (the interface is [SecureContext]). */
  create?: () => Recogniser;
  /** SpeechRecognition.available, where the browser offers on-device recognition. */
  available?: (options: { langs: string[]; processLocally: boolean }) => Promise<string>;
  secure: boolean;
  lang: string;
  /** A touch device: its on-screen keyboard has a dictation key, and focusing
   *  the terminal raises that keyboard over the screen. */
  touch: boolean;
  /** Asks once per browser before audio may leave the device; `signal` closes
   *  the question unanswered. */
  confirmPrivacy: (message: string, signal: AbortSignal) => Promise<boolean>;
  store: { get(fact: VoiceFact): boolean; set(fact: VoiceFact, on: boolean): void };
  now: () => number;
  setTimer: (run: () => void, ms: number) => unknown;
  clearTimer: (timer: unknown) => void;
}

/** Where recognised text goes: one terminal, fixed at start. */
export interface VoiceTarget {
  paste(text: string): void;
  /** Sends `count` backspaces: voice input's own corrections (#8797). */
  erase(count: number): void;
  /** Counts the user's own input to this terminal: keys, pastes, the key
   *  bar, mouse clicks. Not voice input's own, and not what the terminal
   *  sends by itself (replies to queries, focus and wheel reports). */
  mark(): number;
  /** The user's last input ended a line (Enter): the next words start it. */
  lineStart(): boolean;
  notice(message: string): void;
  focus(): void;
  /** Opens the text sheet, synchronously (iOS raises the keyboard only then). */
  sheet(copy: SheetCopy): void;
  /** The last thing this terminal received was dictation, with no key since:
   *  the next dictation starts with a space. */
  continues(): boolean;
}

export type VoiceState = "idle" | "starting" | "listening" | "finishing";

const INSTEAD = " — tap the microphone again to dictate with the keyboard instead.";
const AGAIN = " — tap the microphone to start again.";
export const VOICE_INSECURE = "Speech recognition needs https or localhost — tap to dictate with the keyboard instead.";
export const VOICE_UNSUPPORTED = "This browser has no speech recognition — tap to dictate with the keyboard instead.";
export const VOICE_FAILED = "Speech recognition failed in this browser — tap to dictate with the keyboard, or try voice again from there.";
export const VOICE_PRIVACY = "Your browser may send audio to its maker to turn it into text.";
export const VOICE_NO_TERMINAL = "Voice input types into a terminal — select a session's terminal tab to use it.";
export const VOICE_BLOCKED = "Microphone blocked — allow it for this site in the browser's settings, or tap the microphone again to dictate with the keyboard instead.";
export const VOICE_SILENT = "Voice input stopped answering";
export const VOICE_ENDED = "This browser ended voice input";
export const VOICE_IDLE = "Voice input turned off after 10 minutes without words";
export const VOICE_EMPTY = "Voice input ended without hearing anything";
/** The least time between two interim edits (#8797): a few a second, the
 *  newest version always last. A final result is typed at once. */
export const EDIT_MS = 250;
/** How long "Finishing" waits for the last result after the button is clicked. */
export const FINISH_MS = 3000;
/** How long a recogniser, in a browser where recognition never worked, may go
 *  without any event at all before af stops trusting it. */
export const SILENT_MS = 30000;
/** The wait before restarting a recogniser that ended by itself; doubled for
 *  each quick empty end in a row. */
export const RESTART_MS = 250;
/** Quick empty ends in a row that stop listening: a recogniser that keeps
 *  ending at once must not loop. */
export const QUICK_ENDS = 3;
/** Within this long of the last typed words everything heard goes in; after
 *  a longer pause a phrase needs MIN_WORDS words first. */
export const QUIET_MS = 10_000;
export const MIN_WORDS = 3;
/** After a pause, a final phrase shorter than MIN_WORDS is still typed when
 *  the browser is at least this confident of it: "yes" after an agent's turn. */
export const CONFIDENT = 0.8;
/** After a pause, a short final phrase the browser is not sure of. */
export function voiceUnsure(heard: string): string {
  return `Heard "${sanitiseSpeech(heard)}" · after a pause, say three words or tap the microphone again`;
}
/** Without typed words for this long, the microphone turns off. */
export const IDLE_MS = 10 * 60_000;
/** An end by itself this soon after the start, with nothing heard, is a quick
 *  empty end (the reported iOS failure); QUICK_ENDS in a row count as broken. */
export const EMPTY_END_MS = 2000;

/** Why recognition stopped, and whether the cause passes (a pause, a network
 *  outage) or will repeat on the next tap (a blocked or missing microphone, a
 *  browser that will not recognise). "" for an ordinary stop. */
export function voiceErrorReason(error: string): { reason: string; passing: boolean } {
  switch (error) {
    case "network": return { reason: "This browser's speech service is unreachable", passing: true };
    case "not-allowed": return { reason: VOICE_BLOCKED, passing: false };
    case "audio-capture": return { reason: "No microphone found", passing: false };
    case "service-not-allowed":
    case "language-not-supported": return { reason: "This browser won't recognise speech here", passing: false };
    default: return { reason: "", passing: true };
  }
}

/** The one actionable sentence for a stop. A passing cause, once recognition
 *  has worked here, only asks for another tap; anything else leads to the
 *  dictation sheet on the next tap. */
export function voiceStopMessage(reason: string, soft: boolean): string {
  if (reason === VOICE_BLOCKED) return reason;
  return reason + (soft ? AGAIN : INSTEAD);
}

/** Recognised text as plain words: every C0/C1 control, DEL and line or
 *  paragraph separator becomes a space, so nothing inserted can submit a line
 *  or reach the terminal as a key. */
export function sanitiseSpeech(text: string): string {
  // eslint-disable-next-line no-control-regex
  return text.replace(/[\u0000-\u001f\u007f-\u009f\u2028\u2029]/g, " ").replace(/\s+/g, " ").trim();
}

type GraphemeSegmenter = { segment(text: string): Iterable<{ segment: string }> };
let segmenter: GraphemeSegmenter | null | undefined;

/** What one backspace removes, in order: grapheme clusters where the browser
 *  can segment them, so an accented letter, a combining mark or an emoji
 *  sequence is one; code points otherwise. */
export function graphemes(text: string): string[] {
  if (segmenter === undefined) {
    const Segmenter = (Intl as unknown as { Segmenter?: new (locale: undefined, options: { granularity: "grapheme" }) => GraphemeSegmenter }).Segmenter;
    segmenter = Segmenter ? new Segmenter(undefined, { granularity: "grapheme" }) : null;
  }
  return segmenter ? Array.from(segmenter.segment(text), (s) => s.segment) : Array.from(text);
}

/** The smallest edit from `typed` to `want`: keep the common start, erase the
 *  rest of `typed`, insert the rest of `want`. */
export function voiceEdit(typed: string, want: string): { erase: number; insert: string } {
  const a = graphemes(typed);
  const b = graphemes(want);
  let same = 0;
  while (same < a.length && same < b.length && a[same] === b[same]) same += 1;
  return { erase: a.length - same, insert: b.slice(same).join("") };
}

type SpeechResults = ArrayLike<ArrayLike<{ transcript: string; confidence?: number }> & { isFinal: boolean }>;

// Scripts written without spaces between words.
const UNSPACED = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\p{Script=Thai}\p{Script=Lao}\p{Script=Khmer}\p{Script=Myanmar}]/u;
type WordSegmenter = { segment(text: string): Iterable<{ segment: string }> };
let wordSegmenter: WordSegmenter | null | undefined;

/** Cleaned text as the words voice counts, each but the first carrying the
 *  space before it, if any: joined, they give the text back exactly. Text in
 *  a script without spaces is split with Intl.Segmenter's words, or into code
 *  points where the browser has no segmenter. */
export function speechWords(text: string): string[] {
  const words: string[] = [];
  for (const chunk of text.split(" ")) {
    if (!chunk) continue;
    let parts = [chunk];
    if (UNSPACED.test(chunk)) {
      if (wordSegmenter === undefined) {
        const Segmenter = (Intl as unknown as { Segmenter?: new (locale: undefined, options: { granularity: "word" }) => WordSegmenter }).Segmenter;
        wordSegmenter = Segmenter ? new Segmenter(undefined, { granularity: "word" }) : null;
      }
      parts = wordSegmenter ? Array.from(wordSegmenter.segment(chunk), (s) => s.segment) : Array.from(chunk);
    }
    parts.forEach((part, i) => words.push(i === 0 && words.length > 0 ? ` ${part}` : part));
  }
  return words;
}

/** The words as typed, from the first: its own space dropped. */
function joinWords(words: string[]): string {
  return words.join("").replace(/^ /, "");
}

/** A recogniser's results as one run of words (speechWords), and how many of
 *  them are settled: the leading results that are final. Chrome on Android is
 *  reported to deliver growing versions as separate results, each marked final
 *  with confidence 0 ("hi", "hi there", "hi there how"): such a result counts
 *  as unsettled, and one that the next result starts with is replaced by it. */
export function runWords(results: SpeechResults): { words: string[]; settled: number; final: boolean; confidence: number[] } {
  const texts: { text: string; final: boolean; confidence: number }[] = [];
  for (let i = 0; i < results.length; i++) {
    const result = results[i];
    const best = result?.[0];
    // NFC: an accented letter is then one code point wherever it can be.
    texts.push({ text: sanitiseSpeech(best?.transcript ?? "").normalize("NFC"), final: Boolean(result?.isFinal) && best?.confidence !== 0, confidence: best?.confidence ?? 0 });
  }
  const run: string[] = [];
  // Each word's result's confidence: none counts as 0.
  const confidence: number[] = [];
  let settled = 0;
  let settling = true;
  texts.forEach(({ text, final, confidence: sure }, i) => {
    const next = texts[i + 1];
    if (!final && text !== "" && next && (next.text === text || next.text.startsWith(text + " "))) return;
    if (!final) settling = false;
    if (text) run.push(text);
    for (let n = speechWords(text).length; n > 0; n--) confidence.push(sure);
    if (settling) settled = speechWords(run.join(" ")).length;
  });
  return { words: speechWords(run.join(" ")), settled, final: settling, confidence };
}

/** The start of unsettled text that may be typed early: up to the first
 *  grapheme of more than one code point (an emoji sequence, an Indic
 *  conjunct). Programs disagree on whether one backspace removes such a
 *  grapheme or one code point of it, so what follows waits for the final
 *  result, which is never corrected. Every backspace then removes one code
 *  point, however the program counts. */
export function earlyText(text: string): string {
  let out = "";
  for (const g of graphemes(text)) {
    if (Array.from(g).length > 1) break;
    out += g;
  }
  return out;
}

export class VoiceInput {
  private target: VoiceTarget | null = null;
  private recogniser: Recogniser | null = null;
  private current: VoiceState = "idle";
  private generation = 0;
  /** finish: the graceful stop's limit. watch: a new browser's first event.
   *  edit: the pending interim edit. restart: the next run. idle: no words for
   *  IDLE_MS. Every stop clears them all. */
  private timers: Partial<Record<"finish" | "watch" | "edit" | "restart" | "idle", unknown>> = {};
  private closePrompt: (() => void) | null = null;
  private readonly listeners = new Set<() => void>();

  constructor(private readonly host: SpeechHost) {}

  /** "" when recognition can start here, else why the button opens the text
   *  sheet instead, in one sentence. */
  unavailable(): string {
    if (!this.host.create) return this.host.secure ? VOICE_UNSUPPORTED : VOICE_INSECURE;
    return this.host.store.get("failed") ? VOICE_FAILED : "";
  }

  /** The state as seen from `target`'s button: idle unless it is the one listening. */
  state(target?: VoiceTarget | null): VoiceState {
    return target === undefined || target === this.target ? this.current : "idle";
  }

  subscribe(listener: () => void): () => void {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  }

  /** The button: start, or stop gracefully when this target is listening. A
   *  stop hands the keyboard back to the terminal, so Enter is there; a start
   *  does so only off a phone, where it would raise the on-screen keyboard
   *  over the screen. */
  toggle(target: VoiceTarget): void {
    const state = this.state(target);
    if (state === "idle" && this.unavailable()) { this.openSheet(target); return; }
    if (state === "listening") this.finish();
    else if (state === "idle") void this.start(target);
    else this.abort();
    if (state !== "idle" || !this.host.touch) target.focus();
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
      retry: this.host.create ? { label: "Try voice again", run: () => { this.host.store.set("failed", false); void this.start(target); } } : undefined,
    });
  }

  async start(target: VoiceTarget): Promise<void> {
    this.abort();
    if (!this.host.create) { this.openSheet(target); return; }
    const { host } = this;
    const generation = this.generation;
    this.target = target;
    this.set("starting");
    // On-device only where the language is already installed: install() would
    // download a language pack unasked, and processLocally without one fails
    // with service-not-allowed.
    let local = false;
    try {
      local = await host.available?.({ langs: [host.lang], processLocally: true }) === "available";
    } catch { /* the browser's default, behind the notice below */ }
    if (generation !== this.generation) return;
    if (!local && !host.store.get("privacy-noted")) {
      const asked = new AbortController();
      this.closePrompt = () => asked.abort();
      const ok = await host.confirmPrivacy(VOICE_PRIVACY, asked.signal);
      if (generation !== this.generation) return;
      this.closePrompt = null;
      if (!ok) { this.abort(); return; }
      host.store.set("privacy-noted", true);
      if (!host.touch) target.focus();
    }
    const recogniser = host.create!();
    this.recogniser = recogniser;
    recogniser.lang = host.lang;
    recogniser.continuous = true;
    recogniser.interimResults = true;
    if (local) recogniser.processLocally = true;
    // The run's text as words, across all its results. Words before `closed`
    // are done with: final and typed, or frozen. `typed` is what voice typed
    // for the open words after them, `lead` its leading space. `mark` is the
    // terminal's count of the user's own input when voice last looked.
    // `wrote` says the next new text needs a leading space.
    let closed = 0;
    let typed = "";
    let lead = "";
    let mark = target.mark();
    let lastEdit = -Infinity;
    let wrote = target.continues();
    let heard = false;
    let startedAt = 0;
    let runs = 0;
    let quickEnds = 0;
    let lastWords = host.now();
    // The unsure notice was shown in this pause.
    let unsureSaid = false;
    // Words heard after a pause and still held back by the threshold: said
    // when the run ends or the microphone is turned off, never lost silently.
    let held = "";
    const sayHeld = (): void => {
      if (held !== "" && !unsureSaid) target.notice(voiceUnsure(held));
      if (held !== "") unsureSaid = true;
      held = "";
    };
    const awake = (): void => this.arm("idle", IDLE_MS, () => { target.notice(voiceStopMessage(VOICE_IDLE, true)); this.abort(); });
    // Present but broken must not leave a dead button: unless the cause passes
    // and recognition has worked here, remember the failure, so the next tap
    // opens the sheet (it cannot open from here, outside a tap, and still
    // raise the iOS keyboard).
    const fail = (reason: string, passing: boolean): void => {
      const soft = passing && host.store.get("worked");
      if (!soft) host.store.set("failed", true);
      target.notice(voiceStopMessage(reason, soft));
      this.abort();
    };
    // The user's own input since voice last looked freezes the open text: it
    // stays as typed and nothing of it is deleted. Later versions skip as many
    // words as were typed and go on with the rest; after Enter, with no
    // leading space.
    const sync = (): void => {
      if (target.mark() === mark) return;
      mark = target.mark();
      closed += speechWords(typed.replace(/^ /, "")).length;
      typed = "";
      if (target.lineStart()) wrote = false;
    };
    let latest: SpeechResults | null = null;
    // Brings the terminal to the newest results: settled words at once,
    // other versions at most every EDIT_MS, the newest always last.
    const apply = (now: boolean): void => {
      if (!latest) return;
      held = "";
      sync();
      const { words, settled, final, confidence } = runWords(latest);
      const open = words.slice(closed);
      const settles = settled > closed;
      // After a pause, a phrase needs MIN_WORDS words before any of it is
      // typed. A shorter one that settles goes in if the browser is confident
      // of it; otherwise it is said once per pause, not typed.
      if (typed === "" && open.length > 0 && open.length < MIN_WORDS && host.now() - lastWords > QUIET_MS) {
        if (settled < words.length) { held = joinWords(open); return; }
        if (!confidence.slice(closed).every((sure) => sure >= CONFIDENT)) {
          if (!unsureSaid) target.notice(voiceUnsure(joinWords(open)));
          unsureSaid = true;
          closed = words.length;
          return;
        }
      }
      // An empty version erases nothing: wait for the next one, or the final.
      if (open.length === 0) {
        // An empty final leaves what was typed for it, as typed; the run's
        // words, and so `closed`, do not include it.
        if (final && typed !== "") typed = "";
        return;
      }
      if (!settles && !now && host.now() - lastEdit < EDIT_MS) {
        this.armEdit(lastEdit + EDIT_MS - host.now(), () => apply(true));
        return;
      }
      // A new start gets a space after earlier text, unless it continues a
      // word run without spaces (a freeze inside Chinese, say).
      if (typed === "") lead = wrote && (closed === 0 || open[0].startsWith(" ")) ? " " : "";
      // Settled words are typed whole; the unsettled rest only as far as it
      // can be taken back exactly (earlyText).
      const fixed = Math.max(0, Math.min(settled, words.length) - closed);
      const head = fixed > 0 ? lead + joinWords(open.slice(0, fixed)) : "";
      const rest = earlyText(fixed > 0 ? open.slice(fixed).join("") : joinWords(open));
      const want = (fixed > 0 ? head + rest : lead + rest).replace(/ +$/, "");
      if (want === "" && typed === "") return;
      const { erase, insert } = voiceEdit(typed, want);
      if (erase > 0) target.erase(erase);
      if (insert !== "") target.paste(insert);
      if (erase > 0 || insert !== "") {
        typed = want;
        if (want === "") lead = "";
        wrote = true;
        lastEdit = host.now();
        mark = target.mark();
        host.store.set("worked", true);
        host.store.set("failed", false);
        lastWords = host.now();
        unsureSaid = false;
        awake();
      }
      if (settles) {
        closed += fixed;
        typed = typed.slice(head.length);
        lead = typed.startsWith(" ") ? " " : "";
      }
    };
    recogniser.onresult = (event) => {
      if (generation !== this.generation) return;
      this.clear("watch");
      heard = true;
      latest = event.results;
      apply(false);
    };
    recogniser.onerror = (event) => {
      if (generation !== this.generation) return;
      this.clear("watch");
      const { reason, passing } = voiceErrorReason(event.error);
      // no-speech, aborted: the end follows, and listening goes on.
      if (!reason) return;
      // A browser that wants a new tap for each start refuses a restart.
      if (runs > 0 && (event.error === "not-allowed" || event.error === "service-not-allowed")) {
        target.notice(voiceStopMessage(VOICE_ENDED, true));
        this.abort();
        return;
      }
      fail(reason, passing);
    };
    const begin = (): boolean => {
      try { recogniser.start(); } catch { return false; }
      startedAt = host.now();
      heard = false;
      return true;
    };
    // The browser ended recognition by itself, after a pause: start it again.
    // A quick empty end, the reported iOS failure, is retried later each time;
    // QUICK_ENDS in a row stop, remembered as broken where recognition never
    // worked.
    recogniser.onend = () => {
      if (generation !== this.generation) return;
      this.clear("watch");
      if (this.timers.edit !== undefined) { this.clear("edit"); apply(true); }
      sayHeld();
      if (this.current !== "listening") { this.abort(); return; }
      // Words left open stay as typed; the next run counts its results from 0.
      closed = 0;
      typed = "";
      latest = null;
      quickEnds = !heard && host.now() - startedAt < EMPTY_END_MS ? quickEnds + 1 : 0;
      if (quickEnds >= QUICK_ENDS) { fail(VOICE_EMPTY, host.store.get("worked")); return; }
      this.arm("restart", RESTART_MS * 2 ** quickEnds, () => {
        runs += 1;
        if (!begin()) { target.notice(voiceStopMessage(VOICE_ENDED, true)); this.abort(); }
      });
    };
    if (!begin()) {
      fail(voiceErrorReason("audio-capture").reason, false);
      return;
    }
    this.set("listening");
    awake();
    // Where recognition never worked, a recogniser that never answers at all
    // is broken. Silence after any answer is only a pause.
    if (!host.store.get("worked")) this.arm("watch", SILENT_MS, () => fail(VOICE_SILENT, false));
  }

  /** The graceful stop: results already spoken still arrive, then idle. */
  finish(): void {
    if (this.current !== "listening" || !this.recogniser) return;
    // Between two runs there is nothing left to wait for.
    if (this.timers.restart !== undefined) { this.abort(); return; }
    this.set("finishing");
    try { this.recogniser.stop(); } catch { this.abort(); return; }
    this.clear("idle");
    this.arm("finish", FINISH_MS, () => this.abort());
  }

  /** Stops at once and drops anything still in flight, the privacy question
   *  included. */
  abort(): void {
    this.generation += 1;
    // Every stop leaves the words already typed: a pending correction and a
    // pending restart go.
    for (const timer of Object.values(this.timers)) this.host.clearTimer(timer);
    this.timers = {};
    const close = this.closePrompt;
    this.closePrompt = null;
    close?.();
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
    // Repaint either way: the button is unavailable while no terminal is shown.
    for (const listener of this.listeners) listener();
  }

  /** Something now covers the terminal or hides the button (a dialog, a
   *  sheet, the phone drawer): a microphone never stays on out of sight. The
   *  privacy notice that start() itself opens is the one exception. */
  covered(): void {
    if (this.current !== "idle" && !this.closePrompt) this.abort();
  }

  /** Its terminal closed or disconnected. */
  release(target: VoiceTarget): void {
    if (this.target === target) this.abort();
  }

  /** Esc while listening only stops listening; the caller swallows the key so
   *  it never reaches the agent as an interrupt. Not inside an open dialog:
   *  that Esc belongs to the dialog. */
  escape(inDialog = false): boolean {
    if (inDialog || (this.current !== "listening" && this.current !== "finishing")) return false;
    this.abort();
    return true;
  }

  private arm(slot: keyof VoiceInput["timers"], ms: number, run: () => void): void {
    this.clear(slot);
    const generation = this.generation;
    this.timers[slot] = this.host.setTimer(() => {
      delete this.timers[slot];
      if (generation === this.generation) run();
    }, Math.max(0, ms));
  }

  private clear(slot: keyof VoiceInput["timers"]): void {
    const timer = this.timers[slot];
    if (timer === undefined) return;
    this.host.clearTimer(timer);
    delete this.timers[slot];
  }

  /** One pending interim edit at a time; the newest results are read when it
   *  runs. */
  private armEdit(ms: number, run: () => void): void {
    if (this.timers.edit === undefined) this.arm("edit", ms, run);
  }

  private set(state: VoiceState): void {
    if (this.current === state) return;
    this.current = state;
    for (const listener of this.listeners) listener();
  }
}

// --- browser glue -------------------------------------------------------------

let privacyPrompt: (message: string, signal: AbortSignal) => Promise<boolean> = async () => false;
let shared: VoiceInput | undefined;

/** index.ts supplies the modal that asks before audio may leave the device. */
export function setVoicePrivacyPrompt(prompt: (message: string, signal: AbortSignal) => Promise<boolean>): void {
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
    touch: sw.matchMedia?.("(pointer: coarse)").matches ?? false,
    confirmPrivacy: (message, signal) => privacyPrompt(message, signal),
    store: {
      get: (fact) => storage()?.getItem(`af.voice.${fact}`) === "1",
      // Unsaved facts are only asked or tried again next time.
      set: (fact, on) => { try { if (on) storage()?.setItem(`af.voice.${fact}`, "1"); else storage()?.removeItem(`af.voice.${fact}`); } catch { /* see above */ } },
    },
    now: () => Date.now(),
    setTimer: (run, ms) => setTimeout(run, ms),
    clearTimer: (timer) => clearTimeout(timer as ReturnType<typeof setTimeout>),
  });
  if (typeof window === "undefined" || typeof document === "undefined") return voice;
  window.addEventListener("pagehide", () => voice.abort());
  // A microphone never stays on out of sight: any dialog or sheet over the
  // terminal stops it. Watched only while busy, so idle costs nothing.
  const dialogs = typeof MutationObserver === "undefined" ? null : new MutationObserver(() => {
    if (document.querySelector('[aria-modal="true"]')) voice.covered();
  });
  voice.subscribe(() => {
    if (voice.state() === "idle") dialogs?.disconnect();
    else dialogs?.observe(document.body, { childList: true, subtree: true });
  });
  document.addEventListener("visibilitychange", () => { if (document.hidden) voice.abort(); });
  // Window capture runs before the app's document-level key handling and
  // xterm's textarea, so this Esc never reaches the agent.
  window.addEventListener("keydown", (event) => {
    const inDialog = Boolean((event.target as Element | null)?.closest?.('[aria-modal="true"]'));
    if (event.key === "Escape" && voice.escape(inDialog)) { event.preventDefault(); event.stopImmediatePropagation(); }
  }, true);
  return voice;
}

/** A short notice where there is no terminal to carry it. */
function toast(message: string): void {
  const hint = document.createElement("div");
  hint.className = "af-copy-hint";
  hint.textContent = message;
  hint.setAttribute("role", "alert");
  document.body.appendChild(hint);
  setTimeout(() => hint.remove(), 2500);
}

const LABELS: Record<VoiceState, string> = { idle: "Voice", starting: "Starting…", listening: "Listening", finishing: "Finishing…" };

/** The toggle, bound to whichever terminal `target()` names when pressed: a
 *  microphone and a static word. Every word sits in one grid cell, only the
 *  current one visible, so the button is as wide as the longest in every
 *  state and never moves its neighbours; the phone shows the microphone alone.
 *  With no terminal shown it is aria-disabled, not disabled, so it stays
 *  reachable and a click says why. */
export function voiceButton(className: string, target: () => VoiceTarget | null): { button: HTMLButtonElement; dispose(): void } {
  const voice = voiceInput();
  const button = document.createElement("button");
  button.type = "button";
  button.className = className;
  const words = document.createElement("span");
  words.className = "af-voice-words";
  const word = new Map<VoiceState, HTMLElement>();
  for (const state of Object.keys(LABELS) as VoiceState[]) {
    const span = document.createElement("span");
    span.textContent = LABELS[state];
    word.set(state, span);
    words.append(span);
  }
  button.append(icon("mic"), words);
  const paint = (): void => {
    const t = target();
    const state = voice.state(t);
    const why = t ? voice.unavailable() : VOICE_NO_TERMINAL;
    for (const [s, span] of word) span.setAttribute("data-current", String(s === state));
    button.setAttribute("aria-label", state === "idle" ? "Voice input" : `Voice input — ${LABELS[state]}`);
    button.setAttribute("aria-disabled", String(!t));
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
    else toast(VOICE_NO_TERMINAL);
    paint();
  });
  const unsubscribe = voice.subscribe(paint);
  paint();
  return { button, dispose: unsubscribe };
}
