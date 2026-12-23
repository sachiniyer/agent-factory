// Voice input (#8736): pins what reaches the terminal (final results only, as
// plain words, once each, never a newline), when listening stops, and what is
// dropped after a stop — against a fake recogniser, with no browser microphone.

import { test } from "node:test";
import assert from "node:assert/strict";

import {
  FINISH_MS, type Recogniser, SILENT_MS, type SpeechHost, VOICE_INSECURE, VOICE_PRIVACY, VOICE_SILENT, VOICE_UNSUPPORTED,
  VoiceInput, type VoiceTarget, sanitiseSpeech, voiceErrorMessage,
} from "./voice-input.js";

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
  start(): void { this.started++; }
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

function rig(opts: { create?: boolean; secure?: boolean; available?: string; remembered?: boolean; confirm?: boolean } = {}) {
  const recognisers: FakeRecogniser[] = [];
  const timers: { run: () => void; ms: number; live: boolean }[] = [];
  const prompts: string[] = [];
  let remembered = opts.remembered ?? true;
  const host: SpeechHost = {
    create: opts.create === false ? undefined : () => { const r = new FakeRecogniser(); recognisers.push(r); return r; },
    available: opts.available ? async () => opts.available! : undefined,
    secure: opts.secure ?? true,
    lang: "en-GB",
    confirmPrivacy: async (message) => { prompts.push(message); return opts.confirm ?? true; },
    remembered: () => remembered,
    remember: () => { remembered = true; },
    setTimer: (run, ms) => { const t = { run, ms, live: true }; timers.push(t); return t; },
    clearTimer: (t) => { (t as { live: boolean }).live = false; },
  };
  const voice = new VoiceInput(host);
  const target = (): VoiceTarget & { pasted: string[]; notices: string[]; focused: number } => {
    const t = { pasted: [] as string[], notices: [] as string[], focused: 0,
      paste(text: string) { t.pasted.push(text); }, notice(m: string) { t.notices.push(m); }, focus() { t.focused++; } };
    return t;
  };
  /** Fires the newest live timer of `ms`. */
  const fire = (ms: number): void => {
    const t = timers.filter(x => x.live && x.ms === ms).at(-1);
    assert.ok(t, `a live ${ms}ms timer`);
    t.live = false;
    t.run();
  };
  return { voice, target, recognisers, prompts, fire, isRemembered: () => remembered };
}

test("sanitiseSpeech: controls and newlines become single spaces; nothing can submit", () => {
  assert.equal(sanitiseSpeech("  hello\r\nworld\x1b[A\x03 \x7f\u0085end x\t "), "hello world [A end x");
  assert.equal(sanitiseSpeech("\n\r"), "");
  for (let c = 0; c < 0x20; c++) assert.doesNotMatch(sanitiseSpeech(`a${String.fromCharCode(c)}b`), /[\x00-\x1f]/);
});

test("unavailable: an insecure page and an unsupported browser each say why", () => {
  assert.equal(rig({ create: false, secure: false }).voice.unavailable(), VOICE_INSECURE);
  assert.equal(rig({ create: false, secure: true }).voice.unavailable(), VOICE_UNSUPPORTED);
  assert.equal(rig().voice.unavailable(), "");
  const { voice, target } = rig({ create: false, secure: false });
  const t = target();
  voice.toggle(t);
  assert.deepEqual(t.notices, [VOICE_INSECURE]);
  assert.equal(voice.state(), "idle");
});

test("start: continuous, final results only, browser language; the button hands focus back", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  voice.toggle(t);
  await Promise.resolve();
  const r = recognisers[0];
  assert.equal(r.started, 1);
  assert.equal(r.continuous, true);
  assert.equal(r.interimResults, false);
  assert.equal(r.lang, "en-GB");
  assert.equal(r.processLocally, undefined);
  assert.equal(voice.state(t), "listening");
  assert.equal(t.focused, 1);
  r.say("hel", false);
  assert.deepEqual(t.pasted, []);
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
    assert.deepEqual(t.notices, [voiceErrorMessage(error)]);
    assert.match(t.notices[0], /^[A-Z].* — .*\.$/);
    assert.equal(voice.state(), "idle");
  }
  assert.equal(voiceErrorMessage("no-speech"), "");
  assert.equal(voiceErrorMessage("aborted"), "");
});

test("an end without a click returns to idle (Chrome Android ends after each utterance)", async () => {
  const { voice, target, recognisers } = rig();
  const t = target();
  await voice.start(t);
  recognisers[0].say("done");
  recognisers[0].onend?.();
  assert.equal(voice.state(), "idle");
  assert.deepEqual(t.pasted, ["done"]);
});

test("a silent recogniser (no events, no end) does not claim to listen forever", async () => {
  const { voice, target, recognisers, fire } = rig();
  const t = target();
  await voice.start(t);
  recognisers[0].say("still here");
  fire(SILENT_MS);
  assert.equal(voice.state(), "idle");
  assert.deepEqual(t.notices, [VOICE_SILENT]);
  assert.equal(recognisers[0].aborted, 1);
});
