// Voice input (#8736, #8797): pins what reaches the terminal (plain words typed
// as they are recognised, corrected by the smallest edit, never a newline, and
// never a deletion of anything voice did not type for a result still open),
// when listening stops, and what is dropped after a stop — against a fake
// recogniser and a fake terminal line, with no browser microphone.

import { test } from "node:test";
import assert from "node:assert/strict";

import {
  FINISH_MS, type Recogniser, SILENT_MS, type SpeechHost, VOICE_EMPTY, VOICE_FAILED, VOICE_INSECURE, VOICE_PRIVACY, VOICE_SILENT, VOICE_UNSUPPORTED,
  EMPTY_END_MS, VOICE_BLOCKED, VOICE_NO_TERMINAL, VoiceInput, type VoiceTarget, sanitiseSpeech, voiceErrorReason, voiceStopMessage,
  EDIT_MS, CONFIDENT, IDLE_MS, MIN_WORDS, voiceUnsure, QUICK_ENDS, QUIET_MS, RESTART_MS, VOICE_ENDED, VOICE_IDLE, earlyText, graphemes, runWords, speechWords, voiceEdit,
} from "./voice-input.js";
import type { SheetCopy } from "./terminal-keybar.js";

/** The notice for an error in a browser where recognition never worked. */
const broken = (error: string): string => voiceStopMessage(voiceErrorReason(error).reason, false);

class FakeRecogniser implements Recogniser {
  lang = "";
  continuous = false;
  interimResults = true;
  processLocally?: boolean;
  onresult: Recogniser["onresult"] = null;
  onerror: Recogniser["onerror"] = null;
  onend: Recogniser["onend"] = null;
  started = 0;
  stopped = 0;
  aborted = 0;
  /** The results list as the browser accumulates it. */
  results: { transcript: string; isFinal: boolean }[] = [];
  static throwOnStart = false;
  /** A browser that wants a new tap for each start. */
  throwOnRestart = false;
  /** A new run counts its results from 0, like a real restarted recogniser. */
  start(): void {
    this.started++;
    if (FakeRecogniser.throwOnStart || (this.throwOnRestart && this.started > 1)) throw new Error("InvalidStateError");
    this.results = [];
  }
  stop(): void { this.stopped++; }
  abort(): void { this.aborted++; }
  /** Delivers the list from `resultIndex`, like a real SpeechRecognitionEvent. */
  emit(resultIndex: number): void {
    const results = this.results.map(r => Object.assign([{ transcript: r.transcript }], { isFinal: r.isFinal }));
    this.onresult?.({ resultIndex, results });
  }
  say(transcript: string, isFinal = true): void {
    this.results.push({ transcript, isFinal });
    this.emit(this.results.length - 1);
  }
}

function rig(opts: { create?: boolean; secure?: boolean; available?: string; remembered?: boolean; confirm?: boolean; failed?: boolean; worked?: boolean; touch?: boolean } = {}) {
  const recognisers: FakeRecogniser[] = [];
  const timers: { run: () => void; ms: number; live: boolean }[] = [];
  const prompts: string[] = [];
  const facts = { "privacy-noted": opts.remembered ?? true, failed: opts.failed ?? false, worked: opts.worked ?? false };
  const clock = { now: 0 };
  const closed: number[] = [];
  const host: SpeechHost = {
    create: opts.create === false ? undefined : () => { const r = new FakeRecogniser(); recognisers.push(r); return r; },
    available: opts.available ? async () => opts.available! : undefined,
    secure: opts.secure ?? true,
    lang: "en-GB",
    confirmPrivacy: async (message, signal) => {
      prompts.push(message);
      signal.addEventListener("abort", () => closed.push(prompts.length));
      return opts.confirm ?? true;
    },
    store: { get: (fact) => facts[fact], set: (fact, on) => { facts[fact] = on; } },
    now: () => clock.now,
    touch: opts.touch ?? false,
    setTimer: (run, ms) => { const t = { run, ms, live: true }; timers.push(t); return t; },
    clearTimer: (t) => { (t as { live: boolean }).live = false; },
  };
  const voice = new VoiceInput(host);
  /** A terminal's input line as seen from here: pastes append, an erase
   *  removes that many graphemes, and type() is the user's own key or paste. */
  const target = (deleteBy: "codepoint" | "grapheme" = "codepoint"): VoiceTarget & { pasted: string[]; erased: number[]; screen: string; seq: number; lineStarts: boolean; notices: string[]; focused: number; sheets: SheetCopy[]; dictated: boolean; type(text: string): void; sent: string[] } => {
    const t = { pasted: [] as string[], erased: [] as number[], screen: "", seq: 0, sent: [] as string[], notices: [] as string[], focused: 0, sheets: [] as SheetCopy[], dictated: false,
      lineStarts: false,
      paste(text: string) { t.pasted.push(text); t.sent.push(text); t.screen += text; t.dictated = true; },
      erase(count: number) {
        t.erased.push(count); t.sent.push("\x7f".repeat(count));
        // One backspace is one code point, as in bash's readline; the
        // grapheme variant is a program that deletes whole clusters.
        const g = deleteBy === "grapheme" ? graphemes(t.screen) : Array.from(t.screen);
        t.screen = g.slice(0, Math.max(0, g.length - count)).join("");
        t.dictated = true;
      },
      mark() { return t.seq; },
      lineStart() { return t.lineStarts; },
      /** The user's own key or paste; Enter submits the line, like an agent's input box. */
      type(text: string) { t.sent.push(text); t.seq++; t.dictated = false; t.lineStarts = /[\r\n]$/.test(text); t.screen = t.lineStarts ? "" : t.screen + text; },
      notice(m: string) { t.notices.push(m); }, focus() { t.focused++; },
      sheet(copy: SheetCopy) { t.sheets.push(copy); }, continues() { return t.dictated; } };
    return t;
  };
  /** Fires the newest live timer of `ms`. */
  const fire = (ms: number): void => {
    const t = timers.filter(x => x.live && x.ms === ms).at(-1);
    assert.ok(t, `a live ${ms}ms timer`);
    t.live = false;
    t.run();
  };
  return { voice, target, recognisers, prompts, fire, hasFailed: () => facts.failed, hasWorked: () => facts.worked, isRemembered: () => facts["privacy-noted"], clock, closed };
}

test("sanitiseSpeech: controls and newlines become single spaces; nothing can submit", () => {
  assert.equal(sanitiseSpeech("  hello\r\nworld\x1b[A\x03 \x7f\u0085end x\t "), "hello world [A end x");
  assert.equal(sanitiseSpeech("\n\r"), "");
  for (let c = 0; c < 0x20; c++) assert.doesNotMatch(sanitiseSpeech(`a${String.fromCharCode(c)}b`), /[\x00-\x1f]/);
});

test("unavailable: an insecure page, an unsupported browser and an earlier failure each say why", () => {
  assert.equal(rig({ create: false, secure: false }).voice.unavailable(), VOICE_INSECURE);
  assert.equal(rig({ create: false, secure: true }).voice.unavailable(), VOICE_UNSUPPORTED);
  assert.equal(rig({ failed: true }).voice.unavailable(), VOICE_FAILED);
  assert.equal(rig().voice.unavailable(), "");
});

// The tap opens the sheet synchronously: iOS raises the keyboard only for a
// focus inside the tap itself.
for (const [name, opts, retry] of [
  ["no constructor (a browser without the API)", { create: false }, false],
  ["a plain-http page", { create: false, secure: false }, false],
  ["a browser where it failed before", { failed: true }, true],
] as const) {
  test(`fallback: ${name} opens the dictation sheet within the tap, needing no microphone`, () => {
    const { voice, target, recognisers, prompts } = rig(opts);
    const t = target();
    voice.toggle(t);
    assert.equal(t.sheets.length, 1, "opened synchronously");
    const sheet = t.sheets[0];
    assert.equal(sheet.title, "Dictate");
    assert.equal(sheet.send, "Insert");
    assert.match(sheet.hint, /^[A-Z][^.]*\.$/, "one sentence");
    assert.equal(sheet.clean?.("go\r\nrm -rf\x1b[A\x03"), "go rm -rf [A");
    assert.equal(Boolean(sheet.retry), retry);
    assert.deepEqual(recognisers, []);
    assert.deepEqual(prompts, []);
    assert.equal(voice.state(), "idle");
  });
}

test("fallback: Try voice again forgets the failure and starts recognition", async () => {
  const { voice, target, recognisers, hasFailed } = rig({ failed: true });
  const t = target();
  voice.toggle(t);
  t.sheets[0].retry!.run();
  await Promise.resolve();
  assert.equal(hasFailed(), false);
  assert.equal(recognisers[0].started, 1);
  assert.equal(voice.state(t), "listening");
});

test("present but broken: a run-time failure is remembered, so the next tap opens the sheet", async () => {
  for (const [why, breakIt, message] of [
    ["network (Brave desktop)", (r: FakeRecogniser) => r.onerror?.({ error: "network" }), broken("network")],
    ["service-not-allowed (an iOS browser without Apple's speech permission)", (r: FakeRecogniser) => r.onerror?.({ error: "service-not-allowed" }), broken("service-not-allowed")],
  ] as const) {
    const { voice, target, recognisers, hasFailed } = rig();
    const t = target();
    voice.toggle(t);
    await Promise.resolve();
    breakIt(recognisers[0]);
    assert.deepEqual(t.notices, [message], why);
    assert.match(message, /tap the microphone again/);
    assert.equal(hasFailed(), true, why);
    assert.equal(voice.state(), "idle");
    voice.toggle(t);
    assert.equal(t.sheets.length, 1, why);
    assert.equal(recognisers.length, 1, why);
  }
});

test("a start() that throws falls back the same way", async () => {
  const { voice, target, hasFailed } = rig();
  const t = target();
  FakeRecogniser.throwOnStart = true;
  try { await voice.start(t); } finally { FakeRecogniser.throwOnStart = false; }
  assert.deepEqual(t.notices, [broken("audio-capture")]);
  assert.equal(hasFailed(), true);
  assert.equal(voice.state(), "idle");
});

test("start: continuous, interim results on, browser language; the button hands focus back", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  voice.toggle(t);
  await Promise.resolve();
  const r = recognisers[0];
  assert.equal(r.started, 1);
  assert.equal(r.continuous, true);
  assert.equal(r.interimResults, true);
  assert.equal(r.lang, "en-GB");
  assert.equal(r.processLocally, undefined);
  assert.equal(voice.state(t), "listening");
  assert.equal(t.focused, 1);
  r.say("hel", false);
  assert.deepEqual(t.pasted, ["hel"], "words appear while they are spoken (#8797)");
});

test("spacing: one space between consecutive results, never doubled, none leading", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  await voice.start(t);
  const r = recognisers[0];
  r.say(" hello there ");
  r.say(" \n ");
  r.say("  how are you\n");
  assert.deepEqual(t.pasted, ["hello there", " how are you"]);
  assert.ok(t.pasted.every(p => !/\s\s|[\r\n]/.test(p)));
});

test("repeats: a final result delivered again (some Android browsers) is inserted once", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  await voice.start(t);
  const r = recognisers[0];
  r.say("one");
  r.say("two");
  r.emit(0);
  r.emit(1);
  r.results[2] = { transcript: "three", isFinal: false };
  r.emit(2);
  r.results[2].isFinal = true;
  r.emit(0);
  assert.deepEqual(t.pasted, ["one", " two", " three"]);
});

test("button stop is graceful: the last word, arriving after the click, is still inserted", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  await voice.start(t);
  const r = recognisers[0];
  r.say("first");
  voice.toggle(t);
  assert.equal(voice.state(t), "finishing");
  assert.equal(r.stopped, 1);
  assert.equal(r.aborted, 0);
  r.say("last");
  r.onend?.();
  assert.deepEqual(t.pasted, ["first", " last"]);
  assert.equal(voice.state(), "idle");
  r.say("late");
  assert.deepEqual(t.pasted, ["first", " last"]);
});

test("finishing gives up after a short timeout and drops anything later", async () => {
  const { voice, target, recognisers, fire } = rig();
  const t = target();
  await voice.start(t);
  voice.finish();
  fire(FINISH_MS);
  assert.equal(voice.state(), "idle");
  assert.equal(recognisers[0].aborted, 1);
  recognisers[0].say("after");
  assert.deepEqual(t.pasted, []);
});

for (const [name, stop] of [
  ["Esc", (v: VoiceInput) => assert.equal(v.escape(), true)],
  ["a session or tab switch", (v: VoiceInput) => v.shown(null)],
  ["a disconnect", (v: VoiceInput, t: VoiceTarget) => v.release(t)],
  ["a hidden page", (v: VoiceInput) => v.abort()],
] as const) {
  test(`${name} aborts and drops what is pending`, async () => {
    const { voice, target, recognisers } = rig();
    const t = target();
    await voice.start(t);
    const r = recognisers[0];
    stop(voice, t);
    assert.equal(voice.state(), "idle");
    assert.equal(r.aborted, 1);
    assert.equal(r.stopped, 0);
    r.say("pending");
    assert.deepEqual(t.pasted, []);
  });
}

test("the target is fixed: showing the same terminal keeps listening, another stops it", async () => {
  const { voice, target } = rig();
  const a = target();
  const b = target();
  await voice.start(a);
  voice.shown(a);
  assert.equal(voice.state(a), "listening");
  assert.equal(voice.state(b), "idle");
  voice.release(b);
  assert.equal(voice.state(a), "listening");
  voice.shown(b);
  assert.equal(voice.state(), "idle");
});

test("Esc is not consumed when idle, nor while the privacy notice is open", async () => {
  const { voice, target } = rig({ remembered: false });
  assert.equal(voice.escape(), false);
  let answer!: (ok: boolean) => void;
  const host = (voice as unknown as { host: SpeechHost }).host;
  host.confirmPrivacy = () => new Promise(resolve => { answer = resolve; });
  const started = voice.start(target());
  await Promise.resolve();
  assert.equal(voice.state(), "starting");
  assert.equal(voice.escape(), false);
  answer(false);
  await started;
  assert.equal(voice.state(), "idle");
});

test("privacy: asked once per browser before off-device listening; Cancel starts nothing", async () => {
  const cancelled = rig({ remembered: false, confirm: false });
  await cancelled.voice.start(cancelled.target());
  assert.deepEqual(cancelled.prompts, [VOICE_PRIVACY]);
  assert.equal(cancelled.recognisers.length, 0);
  assert.equal(cancelled.isRemembered(), false);

  const { voice, target, prompts, recognisers, isRemembered } = rig({ remembered: false });
  const t = target();
  await voice.start(t);
  assert.equal(recognisers[0].started, 1);
  assert.equal(isRemembered(), true);
  voice.abort();
  await voice.start(t);
  assert.equal(prompts.length, 1);
});

test("on-device: used, without a notice, only when the language is already installed", async () => {
  const local = rig({ available: "available", remembered: false });
  await local.voice.start(local.target());
  assert.equal(local.recognisers[0].processLocally, true);
  assert.deepEqual(local.prompts, []);

  const download = rig({ available: "downloadable", remembered: false });
  await download.voice.start(download.target());
  assert.equal(download.recognisers[0].processLocally, undefined);
  assert.deepEqual(download.prompts, [VOICE_PRIVACY]);
});

test("a stop during the on-device check starts nothing", async () => {
  const { voice, target, recognisers } = rig({ available: "available" });
  const t = target();
  const started = voice.start(t);
  voice.toggle(t);
  await started;
  assert.equal(recognisers.length, 0);
  assert.equal(voice.state(), "idle");
});

test("errors: one actionable sentence, then idle; no-speech and aborted stay quiet", async () => {
  for (const error of ["not-allowed", "network", "audio-capture", "service-not-allowed", "language-not-supported"]) {
    const { voice, target, recognisers } = rig();
    const t = target();
    await voice.start(t);
    recognisers[0].onerror?.({ error });
    assert.deepEqual(t.notices, [broken(error)]);
    assert.match(t.notices[0], /^[A-Z][^.]* — [^.]*\.$/);
    assert.equal(voice.state(), "idle");
  }
  assert.equal(voiceErrorReason("no-speech").reason, "");
  assert.equal(voiceErrorReason("aborted").reason, "");
  const quiet = rig();
  await quiet.voice.start(quiet.target());
  quiet.recognisers[0].onerror?.({ error: "no-speech" });
  quiet.recognisers[0].onend?.();
  assert.equal(quiet.hasFailed(), false, "a user who said nothing is not a broken browser");
});

test("an end without a click restarts listening (Chrome Android ends after each utterance) (#8798)", async () => {
  const { voice, target, recognisers, fire, clock } = rig();
  const t = target();
  await voice.start(t);
  const r = recognisers[0];
  r.say("done");
  clock.now += EMPTY_END_MS;
  r.onend?.();
  assert.equal(voice.state(t), "listening", "the button shows listening the whole time");
  fire(RESTART_MS);
  assert.equal(r.started, 2, "the same recogniser starts again");
  assert.deepEqual(t.notices, [], "with no notice");
  r.say("and more");
  assert.deepEqual(t.pasted, ["done", " and more"], "its results count from 0 again; the words follow after a space");
});

test("a silent recogniser that never worked here (no events, no end) falls back to the sheet", async () => {
  const { voice, target, recognisers, fire, hasFailed } = rig();
  const t = target();
  await voice.start(t);
  fire(SILENT_MS);
  assert.equal(voice.state(), "idle");
  assert.deepEqual(t.notices, [voiceStopMessage(VOICE_SILENT, false)]);
  assert.equal(recognisers[0].aborted, 1);
  assert.equal(hasFailed(), true);
  voice.toggle(t);
  assert.equal(t.sheets.length, 1, "the next tap does something useful");
});

test("a pause is not a failure: once anything was heard, silence never stops listening", async () => {
  const { voice, target, recognisers, clock } = rig();
  const t = target();
  await voice.start(t);
  recognisers[0].say("still here");
  clock.now += 5 * 60_000;
  assert.equal(voice.state(t), "listening");
  assert.deepEqual(t.notices, []);
  const worked = rig({ worked: true });
  const w = worked.target();
  await worked.voice.start(w);
  assert.throws(() => worked.fire(SILENT_MS), /a live 30000ms timer/, "no silence limit where recognition has worked");
});

test("one network error while offline, in a browser where recognition worked, is not remembered", async () => {
  const { voice, target, recognisers, hasFailed } = rig({ worked: true });
  const t = target();
  await voice.start(t);
  recognisers[0].onerror?.({ error: "network" });
  assert.deepEqual(t.notices, [voiceStopMessage(voiceErrorReason("network").reason, true)]);
  assert.equal(hasFailed(), false);
  voice.toggle(t);
  assert.deepEqual(t.sheets, []);
});

test("a result clears an earlier failure, so Try voice again that works sticks", async () => {
  const { voice, target, recognisers, hasFailed } = rig({ failed: true });
  const t = target();
  voice.toggle(t);
  t.sheets[0].retry!.run();
  await Promise.resolve();
  recognisers[0].say("works now");
  assert.equal(hasFailed(), false);
  assert.equal(voice.unavailable(), "");
});

test("the sheet: prose settings for spoken sentences; a desktop points to the system's dictation", () => {
  const phone = rig({ create: false, touch: true });
  const p = phone.target();
  phone.voice.toggle(p);
  assert.equal(p.sheets[0].prose, true);
  assert.match(p.sheets[0].hint, /^Tap the microphone on your keyboard/);
  const desk = rig({ create: false, touch: false });
  const d = desk.target();
  desk.voice.toggle(d);
  assert.match(d.sheets[0].hint, /^Start your system's dictation \(Windows key\+H, or the Dictation shortcut on a Mac\)/);
  assert.match(d.sheets[0].hint, /click Insert/);
});

test("no terminal shown: the reason is one sentence", () => {
  assert.match(VOICE_NO_TERMINAL, /^[A-Z][^.]* — [^.]*\.$/);
});

test("the button is aria-disabled, with its reason, while no terminal is shown, and repaints on a switch", async () => {
  const { installFakeDom } = await import("./fakedom.js");
  const dom = installFakeDom();
  try {
    const { voiceButton, voiceInput } = await import("./voice-input.js");
    let shown: VoiceTarget | null = null;
    const { button, dispose } = voiceButton("af-term-voice", () => shown);
    assert.equal(button.disabled, false, "aria-disabled keeps it reachable");
    assert.equal(button.getAttribute("aria-disabled"), "true");
    assert.equal(button.getAttribute("aria-description"), VOICE_NO_TERMINAL);
    assert.equal(button.getAttribute("aria-label"), "Voice input");
    shown = rig().target();
    voiceInput().shown(shown);
    assert.equal(button.getAttribute("aria-disabled"), "false");
    assert.equal(button.getAttribute("aria-pressed"), "false");
    dispose();
  } finally {
    dom.restore();
  }
});

test("a blocked or missing microphone, or a refusing browser, leads to the sheet even after voice has worked", async () => {
  for (const error of ["not-allowed", "audio-capture", "service-not-allowed"]) {
    const { voice, target, recognisers, hasFailed } = rig({ worked: true });
    const t = target();
    await voice.start(t);
    recognisers[0].onerror?.({ error });
    assert.equal(hasFailed(), true, error);
    if (error === "not-allowed") assert.deepEqual(t.notices, [VOICE_BLOCKED], "says where to allow it");
    else assert.match(t.notices[0], /tap the microphone again to dictate with the keyboard instead\.$/);
    voice.toggle(t);
    assert.equal(t.sheets.length, 1, `${error}: the next tap is not a loop`);
  }
  assert.match(VOICE_BLOCKED, /allow it for this site in the browser's settings/);
});

test("a recogniser that ends at once every time is retried, spaced out, then stopped; a slow end is a pause", async () => {
  const { voice, target, recognisers, hasFailed, fire } = rig();
  const t = target();
  await voice.start(t);
  const r = recognisers[0];
  r.onend?.();
  fire(RESTART_MS * 2);
  r.onend?.();
  fire(RESTART_MS * 4);
  assert.equal(r.started, 3, "two restarts, each later than the one before");
  assert.deepEqual(t.notices, []);
  r.onend?.();
  assert.equal(QUICK_ENDS, 3);
  assert.equal(voice.state(), "idle", "the third quick empty end in a row stops");
  assert.deepEqual(t.notices, [voiceStopMessage(VOICE_EMPTY, false)]);
  assert.equal(hasFailed(), true, "remembered where recognition never worked");
  voice.toggle(t);
  assert.equal(t.sheets.length, 1);

  const slow = rig();
  const s1 = slow.target();
  await slow.voice.start(s1);
  for (let i = 0; i < 5; i++) {
    slow.clock.now += EMPTY_END_MS;
    slow.recognisers[0].onend?.();
    slow.fire(RESTART_MS);
  }
  assert.equal(slow.recognisers[0].started, 6, "ends after two seconds are pauses, restarted every time");
  assert.equal(slow.hasFailed(), false);
  assert.deepEqual(s1.notices, []);

  const cancel = rig();
  const c = cancel.target();
  for (let i = 0; i < 2; i++) {
    cancel.voice.toggle(c);
    await Promise.resolve();
    cancel.voice.toggle(c);
    cancel.recognisers[i].onend?.();
  }
  assert.equal(cancel.hasFailed(), false, "a first-time user's quick tap-and-cancel is no failure");
  assert.deepEqual(c.notices, []);
});

test("spacing between two dictations: one space when the last input was dictation, none after a key", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  await voice.start(t);
  recognisers[0].say("hello there");
  voice.abort();
  await voice.start(t);
  recognisers[1].say("general kenobi");
  assert.deepEqual(t.pasted, ["hello there", " general kenobi"]);
  t.dictated = false; // a key in between
  await voice.start(t);
  recognisers[2].say("next");
  assert.equal(t.pasted.at(-1), "next");
});

test("Esc inside an open dialog belongs to the dialog", async () => {
  const { voice, target } = rig();
  await voice.start(target());
  assert.equal(voice.escape(true), false);
  assert.equal(voice.state(), "listening");
  assert.equal(voice.escape(), true);
});

test("a stop while the privacy question is open closes it", async () => {
  const { voice, target, closed } = rig({ remembered: false });
  const host = (voice as unknown as { host: SpeechHost }).host;
  const ask = host.confirmPrivacy;
  host.confirmPrivacy = (message, signal) => { void ask(message, signal); return new Promise(() => {}); };
  const t = target();
  void voice.start(t);
  await Promise.resolve();
  voice.shown(null);
  assert.deepEqual(closed, [1]);
  assert.equal(voice.state(), "idle");
});

test("on a phone, starting leaves the on-screen keyboard down; the stop tap brings the terminal back", async () => {
  const { voice, target } = rig({ touch: true });
  const t = target();
  voice.toggle(t);
  await Promise.resolve();
  assert.equal(voice.state(t), "listening");
  assert.equal(t.focused, 0);
  voice.toggle(t);
  assert.equal(t.focused, 1, "Enter is there after the stop");
});

test("once recognition has worked here, quick empty ends in a row are a passing cause", async () => {
  const { voice, target, recognisers, hasFailed, fire } = rig({ worked: true });
  const t = target();
  await voice.start(t);
  recognisers[0].onend?.();
  fire(RESTART_MS * 2);
  recognisers[0].onend?.();
  fire(RESTART_MS * 4);
  recognisers[0].onend?.();
  assert.equal(hasFailed(), false);
  assert.deepEqual(t.notices, [voiceStopMessage(VOICE_EMPTY, true)]);
  voice.toggle(t);
  assert.deepEqual(t.sheets, [], "the next tap listens again");
});

test("covered: a dialog, sheet or drawer over the terminal stops listening; the privacy notice does not", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  await voice.start(t);
  voice.covered();
  assert.equal(voice.state(), "idle");
  recognisers[0].say("behind the dialog");
  assert.deepEqual(t.pasted, [], "nothing typed while covered");
  voice.covered();
  assert.equal(voice.state(), "idle", "idle stays idle");

  const asking = rig({ remembered: false });
  const host = (asking.voice as unknown as { host: SpeechHost }).host;
  // The notice opens through the same overlay funnel, which calls covered().
  host.confirmPrivacy = () => { asking.voice.covered(); return new Promise(() => {}); };
  void asking.voice.start(asking.target());
  await Promise.resolve();
  assert.equal(asking.voice.state(), "starting", "its own notice does not stop it");
});

// --- typing while speaking (#8797) -------------------------------------------

/** Starts listening on a fresh rig and returns what the interim tests need.
 *  `revise` replaces the newest result's text, as a recogniser revises it. */
async function speaking(opts: Parameters<typeof rig>[0] = {}) {
  const r0 = rig(opts);
  const t = r0.target();
  await r0.voice.start(t);
  const r = r0.recognisers[0];
  const revise = (transcript: string, isFinal = false): void => {
    r.results[r.results.length - 1] = { transcript, isFinal };
    r.emit(r.results.length - 1);
  };
  /** Moves past the edit limit, so the next version is typed at once. */
  const later = (): void => { r0.clock.now += EDIT_MS; };
  return { ...r0, t, r, revise, later };
}

test("interim: a growing result is typed as it grows and ends as exactly the final text", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("hel", false);
  later(); revise("hello");
  later(); revise("hello wor");
  later(); revise("hello world", true);
  assert.deepEqual(t.pasted, ["hel", "lo", " wor", "ld"]);
  assert.deepEqual(t.erased, [], "growth never backspaces");
  assert.equal(t.screen, "hello world");
});

test("interim: a corrected ending is backspaced and retyped, nothing more", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("I'd like the cat", false);
  later(); revise("I'd like the cut");
  later(); revise("I'd like the cut please", true);
  assert.deepEqual(t.erased, [2]);
  assert.deepEqual(t.pasted, ["I'd like the cat", "ut", " please"]);
  assert.equal(t.screen, "I'd like the cut please");
});

test("interim: a correction in the middle keeps the common start and retypes the rest", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("send the file to bob", false);
  later(); revise("send a file to bob", true);
  assert.deepEqual(t.erased, [graphemes("the file to bob").length]);
  assert.deepEqual(t.pasted.at(-1), "a file to bob");
  assert.equal(t.screen, "send a file to bob");
});

test("freeze: a paste between two versions keeps what is typed, deletes nothing, and the rest still follows", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("hello wor", false);
  t.type(" [pasted]");
  later(); revise("hello wo");
  assert.deepEqual(t.erased, [], "the frozen words are never backspaced");
  later(); revise("hello world how are you", true);
  assert.deepEqual(t.erased, []);
  assert.equal(t.screen, "hello wor [pasted] how are you");
});

test("freeze: one ever-growing result with Enter in the middle types the words after it, on a fresh line", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("fix the tests", false);
  t.type("\r");
  assert.equal(t.screen, "", "Enter sent the line");
  later(); revise("fix the tests and then");
  later(); revise("fix the tests and then push");
  assert.equal(t.screen, "and then push", "no leading space after Enter");
  t.type("\r");
  later(); revise("fix the tests and then push and open a PR");
  later(); revise("fix the tests and then push and open a PR", true);
  assert.equal(t.screen, "and open a PR");
  assert.deepEqual(t.erased, []);
  assert.deepEqual(t.sent, ["fix the tests", "\r", "and then", " push", "\r", "and open a PR"]);
});

test("freeze: a key in the middle of a word keeps it, and the next words follow after a space", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("deploy the stag", false);
  t.type("X");
  later(); revise("deploy the staging server", true);
  assert.equal(t.screen, "deploy the stagX server", "the word at the seam may be dropped");
  assert.deepEqual(t.erased, []);
});

test("freeze: a revision before the seam changes nothing already typed", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("send the file", false);
  t.type(",");
  later(); revise("send a file to Bob", true);
  assert.equal(t.screen, "send the file, to Bob", "the frozen words stay; the word count decides the seam");
  assert.deepEqual(t.erased, []);
});

test("freeze: voice input's own edits never freeze", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("hello wor", false);
  later(); revise("hello world", false);
  later(); revise("hello word");
  assert.deepEqual(t.erased, [2], "its own correction still applies: voice's pastes moved no mark");
  assert.equal(t.screen, "hello word");
});

test("empty: an empty interim version erases nothing and the next version carries on", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("hello there", false);
  later(); revise("", false);
  assert.equal(t.screen, "hello there");
  later(); revise("hello there friend", true);
  assert.equal(t.screen, "hello there friend");
  assert.deepEqual(t.erased, []);
});

test("Android: growing versions delivered as final with confidence 0 are typed once, as one phrase", async () => {
  const { t, r, later } = await speaking();
  const deliver = (list: [string, boolean, number?][]): void => {
    r.onresult?.({ resultIndex: 0, results: list.map(([transcript, isFinal, confidence]) => Object.assign([{ transcript, confidence }], { isFinal })) });
  };
  // The sequence reported for Chrome on Android with continuous and interim results on.
  deliver([["hi", true, 0]]);
  later(); deliver([["hi", true, 0], ["hi there", true, 0]]);
  later(); deliver([["hi", true, 0], ["hi there", true, 0], ["hi there how", true, 0]]);
  later(); deliver([["hi", true, 0], ["hi there", true, 0], ["hi there how", true, 0], ["hi there how are you", true, 0.92]]);
  assert.equal(t.screen, "hi there how are you");
  assert.deepEqual(t.erased, []);
  assert.deepEqual(t.pasted, ["hi", " there", " how", " are you"]);
  // Settled: a later phrase follows after a space and leaves it alone.
  later(); deliver([["hi", true, 0], ["hi there", true, 0], ["hi there how", true, 0], ["hi there how are you", true, 0.92], ["fine", false]]);
  assert.equal(t.screen, "hi there how are you fine");
});

test("runWords: settled words are the leading finals; a replaced unsettled result is dropped", () => {
  const res = (list: [string, boolean, number?][]) => list.map(([transcript, isFinal, confidence]) => Object.assign([{ transcript, confidence }], { isFinal }));
  const shape = (results: Parameters<typeof runWords>[0]) => { const { words, settled, final } = runWords(results); return { words, settled, final }; };
  assert.deepEqual(runWords(res([["one two", true, 0.9], ["three", false]])).confidence, [0.9, 0.9, 0], "per word; none is 0");
  assert.deepEqual(shape(res([["one two", true], ["three", false]])), { words: ["one", " two", " three"], settled: 2, final: false });
  assert.deepEqual(shape(res([["hi", true, 0], ["hi there", true, 0]])), { words: ["hi", " there"], settled: 0, final: false });
  assert.deepEqual(shape(res([["hi", true, 0], ["hi there", true, 0.8]])), { words: ["hi", " there"], settled: 2, final: true });
  assert.deepEqual(shape(res([["the", false], ["theatre", false]])), { words: ["the", " theatre"], settled: 0, final: false }, "a whole word, not a prefix of one");
});

test("final: a final result delivered again changes nothing", async () => {
  const { t, r } = await speaking();
  r.say("deploy it");
  r.emit(0);
  r.emit(0);
  r.say("now");
  r.emit(0);
  assert.equal(t.screen, "deploy it now");
  assert.deepEqual(t.erased, []);
  assert.deepEqual(t.pasted, ["deploy it", " now"]);
});

for (const [stop, run] of [
  ["Esc", (s: Awaited<ReturnType<typeof speaking>>) => { assert.ok(s.voice.escape()); }],
  ["a session or tab switch", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.shown(s.target())],
  ["a closed terminal", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.release(s.t)],
  ["a dialog over the terminal", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.covered()],
  ["a recogniser error", (s: Awaited<ReturnType<typeof speaking>>) => s.r.onerror?.({ error: "network" })],
  ["ten minutes without words", (s: Awaited<ReturnType<typeof speaking>>) => { s.clock.now += IDLE_MS; s.fire(IDLE_MS); }],
] as const) {
  test(`stop: ${stop} leaves the words already typed and sends no more`, async () => {
    const s = await speaking({ worked: true });
    s.r.say("hello wor", false);
    s.revise("hello wxyz"); // within the edit limit: waits for its timer
    const sent = s.t.sent.length;
    run(s);
    assert.equal(s.voice.state(), "idle");
    for (const timer of [EDIT_MS, FINISH_MS]) { try { s.fire(timer); } catch { /* none left */ } }
    s.revise("hello world", true);
    assert.equal(s.t.sent.length, sent, "no backspace and no word after the stop");
    assert.equal(s.t.screen, "hello wor");
  });
}

test("stop: the graceful stop still takes the last correction", async () => {
  const { voice, t, r, revise, later } = await speaking();
  r.say("hello wor", false);
  voice.toggle(t);
  assert.equal(voice.state(t), "finishing");
  later(); revise("hello world", true);
  assert.equal(t.screen, "hello world");
  r.onend?.();
  assert.equal(voice.state(), "idle");
});

test("graphemes: a backspace removes a whole accented letter, combining mark or emoji", () => {
  const decomposed = "cafe\u0301";
  assert.equal(graphemes(decomposed).length, 4);
  assert.deepEqual(voiceEdit("cafe", decomposed), { erase: 1, insert: "e\u0301" });
  assert.deepEqual(voiceEdit("hi 👨‍👩‍👧 there", "hi 👍 there"), { erase: 7, insert: "👍 there" });
  assert.equal(graphemes("👨‍👩‍👧🇬🇧").length, 2);
  // Applying the edit to what is on screen always gives exactly the new text.
  for (const [from, to] of [["नमस्ते", "नमस्कार"], ["안녕하세요", "안녕히 가세요"], ["naïve résumé", "naïve resume"], ["👋🏽 hi", "👋🏿 hi"]]) {
    const { erase, insert } = voiceEdit(from, to);
    const kept = graphemes(from);
    assert.equal(kept.slice(0, kept.length - erase).join("") + insert, to, `${from} → ${to}`);
  }
});

for (const deleteBy of ["codepoint", "grapheme"] as const) {
  test(`graphemes: corrections over combining characters, emoji and Indic text end as exactly the final text (backspace deletes a ${deleteBy})`, async () => {
    for (const versions of [
      ["cafe", "cafe\u0301 👨‍👩‍👧", "cafe\u0301 👍"],
      ["नम", "नमस्ते", "नमस्कार दोस्त"],
      ["hi 👋🏽", "hi 👋🏿 there", "hi 👋🏿 there"],
      ["ok क", "ok कि", "ok किताब"],
    ]) {
      const s = rig();
      const t = s.target(deleteBy);
      await s.voice.start(t);
      const r = s.recognisers[0];
      r.results.push({ transcript: versions[0], isFinal: false });
      r.emit(0);
      for (const [i, v] of versions.slice(1).entries()) {
        s.clock.now += EDIT_MS;
        r.results[0] = { transcript: v, isFinal: i === versions.length - 2 };
        r.emit(0);
      }
      assert.equal(t.screen, versions.at(-1)!.normalize("NFC"), versions.join(" → "));
      // Every backspace removed a single-code-point grapheme typed early.
      for (const typed of t.pasted.slice(0, -1)) for (const g of graphemes(typed)) assert.equal(Array.from(g).length, 1, `${JSON.stringify(typed)} typed early`);
    }
  });
}

test("earlyText: unsettled text stops before the first grapheme of several code points", () => {
  assert.equal(earlyText("café ok"), "café ok");
  assert.equal(earlyText("cafe\u0301"), "caf", "not NFC: the whole decomposed é waits");
  assert.equal(earlyText("नमस्ते"), "नम");
  assert.equal(earlyText("hi 👍 there"), "hi 👍 there", "one code point");
  assert.equal(earlyText("hi 👨‍👩‍👧 there"), "hi ");
  assert.equal(earlyText("👋🏽"), "");
});

test("rate: interim edits come at most every EDIT_MS, end on the newest version, and nothing unchanged is sent", async () => {
  const { t, r, revise, clock, fire } = await speaking();
  r.say("one", false);
  clock.now += 10; revise("one two");
  clock.now += 10; revise("one two three");
  clock.now += 10; revise("one two three four");
  assert.deepEqual(t.pasted, ["one"], "the versions within EDIT_MS wait");
  clock.now = EDIT_MS;
  fire(EDIT_MS - 10); // armed by the first version that had to wait
  assert.deepEqual(t.pasted, ["one", " two three four"], "one edit, to the newest version");
  clock.now += EDIT_MS;
  revise("one two three four");
  assert.equal(t.sent.length, 2, "an unchanged version sends nothing");
});

test("speechWords: text without spaces is counted in words, and the words give the text back", () => {
  assert.deepEqual(speechWords("hello big world"), ["hello", " big", " world"]);
  const zh = speechWords("我们明天去北京");
  assert.ok(zh.length > 1, "Chinese is more than one word");
  assert.equal(zh.join(""), "我们明天去北京");
  const th = speechWords("ok สวัสดีครับ");
  assert.ok(th.length > 2);
  assert.equal(th.join(""), "ok สวัสดีครับ");
});

test("empty final: an open phrase that ends as an empty final keeps its text, and the next words still follow", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("hello");
  later(); r.say("uh", false);
  later(); revise("", true);
  assert.equal(t.screen, "hello uh", "nothing deleted");
  later(); r.say("what now", false);
  later(); revise("what now", true);
  assert.equal(t.screen, "hello uh what now");
  assert.deepEqual(t.erased, []);
});

test("freeze in text without spaces: after Enter, the rest of an ever-growing result still follows", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("我们明天", false);
  t.type("\r");
  later(); revise("我们明天去北京", false);
  later(); revise("我们明天去北京吧", true);
  assert.equal(t.screen, "去北京吧", "only the words typed before Enter are skipped, and no space starts the line");
  assert.deepEqual(t.erased, []);
});

test("freeze in text without spaces: after a key, the rest follows with no space put inside the sentence", async () => {
  const { t, r, revise, later } = await speaking();
  r.say("我们明天", false);
  t.type("，");
  later(); revise("我们明天去北京", true);
  assert.equal(t.screen, "我们明天，去北京");
});

// --- the microphone stays on (#8798) ------------------------------------------

/** Ends the current run as the browser does after a pause, and restarts it. */
function pause(s: Awaited<ReturnType<typeof speaking>>): void {
  s.clock.now += EMPTY_END_MS;
  s.r.onend?.();
  s.fire(RESTART_MS);
}

test("stays on: ends and restarts carry on typing, a pending correction is applied at the end, Enter leaves it on", async () => {
  const s = await speaking();
  s.r.say("first thing", false);
  s.revise("first things"); // within the edit limit: pending
  s.clock.now += EMPTY_END_MS;
  s.r.onend?.();
  assert.equal(s.t.screen, "first things", "the newest version is typed when the run ends");
  s.fire(RESTART_MS);
  assert.equal(s.r.started, 2);
  s.r.say("second", false);
  s.later(); s.revise("second thing", true);
  assert.equal(s.t.screen, "first things second thing");
  s.t.type("\r");
  pause(s);
  s.r.say("third");
  assert.equal(s.voice.state(s.t), "listening", "Enter sends and leaves the microphone on");
  assert.equal(s.t.screen, "third", "a new line starts without a space");
  assert.deepEqual(s.t.erased, []);
});

test("stays on: a restart that throws stops with a notice, and is no failure", async () => {
  const s = await speaking();
  s.r.throwOnRestart = true;
  s.r.say("hello");
  s.clock.now += EMPTY_END_MS;
  s.r.onend?.();
  s.fire(RESTART_MS);
  assert.equal(s.voice.state(), "idle");
  assert.deepEqual(s.t.notices, [voiceStopMessage(VOICE_ENDED, true)]);
  assert.match(s.t.notices[0], /tap the microphone to start again\.$/);
  assert.equal(s.hasFailed(), false);
  assert.equal(s.t.screen, "hello");
});

test("stays on: a restart refused for want of a tap stops softly; the same error on the first start is a blocked microphone", async () => {
  const s = await speaking();
  pause(s);
  s.r.onerror?.({ error: "not-allowed" });
  assert.equal(s.voice.state(), "idle");
  assert.deepEqual(s.t.notices, [voiceStopMessage(VOICE_ENDED, true)]);
  assert.equal(s.hasFailed(), false);
  const first = await speaking();
  first.r.onerror?.({ error: "not-allowed" });
  assert.deepEqual(first.t.notices, [VOICE_BLOCKED]);
});

test("stays on: no-speech and aborted errors do not stop; the end that follows restarts", async () => {
  const s = await speaking();
  s.r.onerror?.({ error: "no-speech" });
  assert.equal(s.voice.state(s.t), "listening");
  pause(s);
  assert.equal(s.r.started, 2);
  assert.deepEqual(s.t.notices, []);
});

test("threshold: right after the tap and within QUIET_MS of the last words, everything goes in", async () => {
  const s = await speaking();
  s.r.say("yes");
  s.clock.now += QUIET_MS;
  s.r.say("ok");
  pause(s);
  s.r.say("sure");
  assert.equal(s.t.screen, "yes ok sure");
});

test("threshold: after a longer pause a phrase needs three words; then all of it appears, and short noise never does", async () => {
  assert.equal(MIN_WORDS, 3);
  const s = await speaking();
  s.r.say("hello");
  s.clock.now += QUIET_MS + 1;
  s.r.say("uh", false);
  s.later(); s.revise("uh huh", false);
  assert.equal(s.t.screen, "hello", "two words wait");
  s.later(); s.revise("uh huh", true);
  assert.equal(s.t.screen, "hello", "and a two-word final of no stated confidence is not typed");
  assert.deepEqual(s.t.notices, [voiceUnsure("uh huh")], "but said");
  s.r.say("please", false);
  s.later(); s.revise("please run the", false);
  assert.equal(s.t.screen, "hello please run the", "three words: all of it");
  s.later(); s.revise("please run the tests", true);
  assert.equal(s.t.screen, "hello please run the tests");
  assert.deepEqual(s.t.erased, []);
});

test("threshold: text without spaces is counted in words", async () => {
  const s = await speaking();
  s.r.say("好");
  s.clock.now += QUIET_MS + 1;
  s.r.say("我们明天去北京");
  assert.equal(s.t.screen, "好 我们明天去北京");
});

test("ten minutes without words turn the microphone off and say so; words keep it on", async () => {
  const s = await speaking();
  s.clock.now += IDLE_MS - 1000;
  s.r.say("I am still here");
  assert.throws(() => s.fire(IDLE_MS + 1), /a live/);
  assert.equal(s.voice.state(s.t), "listening");
  pause(s);
  s.fire(IDLE_MS); // the newest idle timer, armed by those words
  assert.equal(s.voice.state(), "idle");
  assert.deepEqual(s.t.notices, [voiceStopMessage(VOICE_IDLE, true)]);
  assert.equal(s.t.screen, "I am still here");
});

for (const [stop, run] of [
  ["the button", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.toggle(s.t)],
  ["Esc", (s: Awaited<ReturnType<typeof speaking>>) => { assert.ok(s.voice.escape()); }],
  ["a session or tab switch", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.shown(s.target())],
  ["a closed terminal", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.release(s.t)],
  ["a dialog, the drawer or a hidden page", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.covered()],
  ["a page that goes away", (s: Awaited<ReturnType<typeof speaking>>) => s.voice.abort()],
] as const) {
  test(`stays on: ${stop} also cancels a pending restart`, async () => {
    const s = await speaking();
    s.r.say("hello");
    s.clock.now += EMPTY_END_MS;
    s.r.onend?.();
    run(s);
    assert.equal(s.voice.state(), "idle", "at once, not after a Finishing wait");
    assert.throws(() => s.fire(RESTART_MS), /a live/, "the restart is gone");
    assert.equal(s.r.started, 1);
    assert.equal(s.t.screen, "hello");
  });
}

/** Delivers one final result with a confidence, as the newest of the run. */
function sayFinal(s: Awaited<ReturnType<typeof speaking>>, transcript: string, confidence?: number): void {
  s.r.results.push({ transcript, isFinal: true });
  const results = s.r.results.map((x, i) => Object.assign([{ transcript: x.transcript, confidence: i === s.r.results.length - 1 ? confidence : 0.9 }], { isFinal: x.isFinal }));
  s.r.onresult?.({ resultIndex: results.length - 1, results });
}

test("threshold: after a pause, a short final the browser is confident of goes in", async () => {
  assert.equal(CONFIDENT, 0.8);
  const s = await speaking();
  sayFinal(s, "please run the tests", 0.9);
  s.clock.now += QUIET_MS + 1;
  sayFinal(s, "yes", 0.95);
  assert.equal(s.t.screen, "please run the tests yes");
  assert.deepEqual(s.t.notices, []);
});

for (const [what, confidence] of [["a low confidence", 0.3], ["no confidence at all", undefined]] as const) {
  test(`threshold: after a pause, a short final with ${what} gives a notice, once per pause, and is not typed`, async () => {
    const s = await speaking();
    sayFinal(s, "please run the tests", 0.9);
    s.clock.now += QUIET_MS + 1;
    sayFinal(s, "uh\r\n", confidence);
    sayFinal(s, "hm", confidence);
    assert.equal(s.t.screen, "please run the tests");
    assert.deepEqual(s.t.notices, ['Heard "uh" · after a pause, say three words or tap the microphone again'], "cleaned, and once");
    sayFinal(s, "deploy it now", confidence);
    assert.equal(s.t.screen, "please run the tests deploy it now", "three words still go in");
    s.clock.now += QUIET_MS + 1;
    sayFinal(s, "eh", confidence);
    assert.equal(s.t.notices.length, 2, "a new pause may say it again");
  });
}

for (const [ending, end] of [
  ["the run ends", (s: Awaited<ReturnType<typeof speaking>>) => { s.r.onend?.(); }],
  ["the button turns the microphone off", (s: Awaited<ReturnType<typeof speaking>>) => { s.voice.toggle(s.t); s.r.onend?.(); }],
] as const) {
  test(`threshold: a short final of confidence 0 after a pause waits, and is said when ${ending}`, async () => {
    const s = await speaking();
    sayFinal(s, "please run the tests", 0.9);
    s.clock.now += QUIET_MS + 1;
    sayFinal(s, "yes", 0);
    assert.deepEqual(s.t.notices, [], "unsettled (the Android rule): it waits");
    end(s);
    assert.equal(s.t.screen, "please run the tests", "nothing typed");
    assert.deepEqual(s.t.notices, [voiceUnsure("yes")]);
  });
}

test("threshold: no notice at the end when the words did go in", async () => {
  const s = await speaking();
  sayFinal(s, "please run the tests", 0.9);
  s.clock.now += QUIET_MS + 1;
  sayFinal(s, "yes", 0);
  // The browser's next version replaces it (Android): settled, and typed.
  const results = [["please run the tests", 0.9], ["yes", 0], ["yes go ahead", 0.9]].map(([transcript, confidence]) => Object.assign([{ transcript: transcript as string, confidence: confidence as number }], { isFinal: true }));
  s.r.onresult?.({ resultIndex: 2, results });
  s.r.onend?.();
  assert.deepEqual(s.t.notices, []);
  assert.equal(s.t.screen, "please run the tests yes go ahead");
  s.voice.toggle(s.t);
  assert.deepEqual(s.t.notices, []);
});

test("threshold: within QUIET_MS a short final goes in whatever its confidence", async () => {
  const s = await speaking();
  sayFinal(s, "ok", 0.1);
  s.clock.now += QUIET_MS;
  sayFinal(s, "yes", undefined);
  assert.equal(s.t.screen, "ok yes");
  assert.deepEqual(s.t.notices, []);
});
