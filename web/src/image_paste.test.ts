import test from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";

import { base64, MAX_IMAGE_BYTES, NOT_AN_IMAGE, PANE_CLOSED, pasteClipboardImages, pasteImages, refusal, shellWord, TOO_LARGE, type ImageTarget } from "./image_paste.js";

// The quoted form must be ONE word to a POSIX shell parser — what Codex's
// shlex reads — and must name the same path. sh's own parse is the oracle.
function shWords(word: string): string[] {
  const out = execFileSync("sh", ["-c", `for w in ${word}; do printf '%s\\0' "$w"; done`], { encoding: "utf8" });
  return out.split("\0").slice(0, -1);
}

test("a plain path stays bare", () => {
  for (const path of ["/root/.agent-factory/af-images/sid-1/image-0123abcd.png", "/home/u/.af-sessions/x.Ab12/af-images/image-ff.webp", "/tmp/a+b@c%d=e,f:g/image-1.jpg"]) {
    assert.equal(shellWord(path), path);
  }
});

test("a path that needs quoting becomes one shell word naming the same path", () => {
  const cases: [string, string][] = [
    ["/home/u/My AF home/af-images/sid/image-1.png", "'/home/u/My AF home/af-images/sid/image-1.png'"],
    ["/home/o'brien/af-images/sid/image-1.png", `"/home/o'brien/af-images/sid/image-1.png"`],
    ["/home/o'brien \"q\"/image-1.png", "'/home/o'\\''brien \"q\"/image-1.png'"],
    ["/srv/$HOME `x` \\ !/image-1.gif", "'/srv/$HOME `x` \\ !/image-1.gif'"],
    ["/srv/it's $5/image-1.gif", "'/srv/it'\\''s $5/image-1.gif'"],
  ];
  for (const [path, want] of cases) {
    const word = shellWord(path);
    assert.equal(word, want, path);
    assert.deepEqual(shWords(word), [path], `${word} must parse as exactly the path`);
  }
});

test("refusal checks type and size before any upload; an untyped file goes up", () => {
  assert.equal(refusal({ type: "image/png", size: 10 }), "");
  assert.equal(refusal({ type: "", size: 10 }), "");
  assert.equal(refusal({ type: "image/svg+xml", size: 10 }), NOT_AN_IMAGE);
  assert.equal(refusal({ type: "text/plain", size: 10 }), NOT_AN_IMAGE);
  assert.equal(refusal({ type: "image/jpeg", size: MAX_IMAGE_BYTES + 1 }), TOO_LARGE);
});

test("base64 matches Node's encoding, past one chunk", async () => {
  const bytes = new Uint8Array(0x8000 * 2 + 7).map((_, i) => (i * 31) & 0xff);
  assert.equal(await base64(new Blob([bytes])), Buffer.from(bytes).toString("base64"));
});

function target(over: Partial<ImageTarget> = {}) {
  const pastes: string[] = [];
  const notices: string[] = [];
  let sheets = 0;
  const t: ImageTarget = {
    sessionId: "sid 1", token: "tok",
    paste: (text) => pastes.push(text), notice: (m) => notices.push(m), live: () => true,
    ...over,
  };
  return { t, pastes, notices, sheet: () => { sheets += 1; }, sheets: () => sheets };
}

const png = (name: string) => new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], name, { type: "image/png" });

test("several images: one upload and one paste per path, in order, each its own paste", async () => {
  const bodies: { id: string; data: string }[] = [];
  const headers: Record<string, string>[] = [];
  // The first upload answers last: the order of the pastes must still be the files'.
  const delays = [30, 0, 10];
  const post = (async (_url: string, init: RequestInit) => {
    const n = bodies.length;
    bodies.push(JSON.parse(String(init.body)));
    headers.push(init.headers as Record<string, string>);
    await new Promise((r) => setTimeout(r, delays[n]));
    const path = n === 1 ? `/home/My AF/af-images/sid/image-${n}.png` : `/af/af-images/sid/image-${n}.png`;
    return new Response(JSON.stringify({ data: { path }, error: null }), { status: 200 });
  }) as typeof fetch;
  const { t, pastes, notices } = target();
  await pasteImages([png("a.png"), png("b b.png"), png("c.png")], t, post);
  assert.deepEqual(pastes, ["/af/af-images/sid/image-0.png", "'/home/My AF/af-images/sid/image-1.png'", "/af/af-images/sid/image-2.png"]);
  assert.deepEqual(notices, []);
  assert.equal(bodies.length, 3);
  assert.equal(bodies[0]!.id, "sid 1");
  assert.equal(bodies[0]!.data, Buffer.from([0x89, 0x50, 0x4e, 0x47]).toString("base64"));
  assert.equal(headers[0]!.Authorization, "Bearer tok");
  assert.equal(headers[0]!["X-AF-Client-Version"], "web");
});

test("a refused or failed image is named and the rest still go; the client's name is never sent", async () => {
  let calls = 0;
  const post = (async (_url: string, init: RequestInit) => {
    calls += 1;
    assert.ok(!String(init.body).includes("evil"), "the client's file name never reaches the daemon");
    if (calls === 1) return new Response(JSON.stringify({ data: null, error: { message: "this sandbox runs an older af that cannot take an image" } }), { status: 500 });
    return new Response(JSON.stringify({ data: { path: "/p/image-2.png" }, error: null }), { status: 200 });
  }) as typeof fetch;
  const { t, pastes, notices } = target({ token: "" });
  await pasteImages([new File(["x"], "evil.txt", { type: "text/plain" }), png("evil.png"), png("ok.png")], t, post);
  assert.deepEqual(pastes, ["/p/image-2.png"]);
  assert.deepEqual(notices, [NOT_AN_IMAGE, "Image not pasted · this sandbox runs an older af that cannot take an image"]);
});

test("a terminal closed during the upload gets no paste, and says so once (#8927)", async () => {
  let live = true;
  const post = (async () => { live = false; return new Response(JSON.stringify({ data: { path: "/p/i.png" } }), { status: 200 }); }) as typeof fetch;
  const { t, pastes, notices } = target({ live: () => live });
  await pasteImages([png("a.png"), png("b.png")], t, post);
  assert.deepEqual(pastes, []);
  assert.deepEqual(notices, [PANE_CLOSED]);
});

test("the Paste key's image half reads clipboard images, else opens the sheet", async () => {
  const none = target();
  await pasteClipboardImages(none.t, none.sheet, undefined, undefined);
  assert.equal(none.sheets(), 1, "no clipboard.read: the sheet");

  const denied = target();
  await pasteClipboardImages(denied.t, denied.sheet, undefined, { read: () => Promise.reject(new Error("denied")) } as unknown as Clipboard);
  assert.equal(denied.sheets(), 1, "a denied read: the sheet");

  const textOnly = target();
  await pasteClipboardImages(textOnly.t, textOnly.sheet, undefined, { read: async () => [{ types: ["text/plain"], getType: async () => new Blob(["x"]) }] } as unknown as Clipboard);
  assert.equal(textOnly.sheets(), 1, "no image item: the sheet");
});

test("nothing is uploaded for a terminal that is already closed (Codex on #8908)", async () => {
  let calls = 0;
  const post = (async () => { calls += 1; return new Response("{}", { status: 200 }); }) as typeof fetch;
  const { t, pastes, notices } = target({ live: () => false });
  await pasteImages([png("a.png"), png("b.png")], t, post);
  assert.equal(calls, 0, "a disposed pane's handler must not upload a copy");
  assert.deepEqual(pastes, []);
  // A phone's picker can outlast its tab (#8927): picked images are named, not dropped.
  assert.deepEqual(notices, [PANE_CLOSED]);

  const closed = target({ live: () => false });
  await pasteClipboardImages(closed.t, closed.sheet, undefined, undefined);
  assert.equal(closed.sheets(), 0, "and opens no sheet for it");
});

// Codex on #8908: the clipboard image read keeps the text read's focus rule,
// checked once when the read settles; after that the upload's path still goes
// to the pane the person pasted into.
test("the Paste key's image read checks focus once, after the read and before the upload", async (t) => {
  const uploads: string[] = [];
  const realFetch = globalThis.fetch;
  globalThis.fetch = (async () => {
    uploads.push("upload");
    return new Response(JSON.stringify({ data: { path: "/p/image-1.png" } }), { status: 200 });
  }) as typeof fetch;
  t.after(() => { globalThis.fetch = realFetch; });
  const imageClipboard = { read: async () => [{ types: ["image/png"], getType: async () => new Blob([new Uint8Array([0x89])], { type: "image/png" }) }] } as unknown as Clipboard;
  const noImage = { read: async () => [] } as unknown as Clipboard;

  // Focus moved away while the read was in flight: no upload, no sheet.
  const left = target();
  await pasteClipboardImages(left.t, left.sheet, () => false, imageClipboard);
  assert.deepEqual(uploads, []);
  assert.deepEqual(left.pastes, []);
  const leftEmpty = target();
  await pasteClipboardImages(leftEmpty.t, leftEmpty.sheet, () => false, noImage);
  assert.equal(leftEmpty.sheets(), 0, "no sheet over a pane the person left");

  // Focused when the read settles, gone while the upload runs: the path still
  // goes to this pane — the focus check runs once, not again before the paste.
  let focused = true;
  let checks = 0;
  const stayed = target();
  const owned = () => { checks += 1; const was = focused; focused = false; return was; };
  await pasteClipboardImages(stayed.t, stayed.sheet, owned, imageClipboard);
  assert.deepEqual(uploads, ["upload"]);
  assert.deepEqual(stayed.pastes, ["/p/image-1.png"]);
  assert.equal(checks, 1);
});

// Independent review of #8908, nit 1: two quick pastes into one terminal keep
// their order even when the first upload is the slower one; another terminal
// is not held up by them.
test("pastes into one terminal keep their order; other terminals do not wait", async () => {
  const gates: Array<() => void> = [];
  const post = (async (_url: string, init: RequestInit) => {
    const n = gates.length;
    await new Promise<void>((r) => gates.push(r));
    const id = JSON.parse(String(init.body)).id as string;
    return new Response(JSON.stringify({ data: { path: `/p/${id}-${n}.png` } }), { status: 200 });
  }) as typeof fetch;
  const one = target({ sessionId: "one" });
  const other = target({ sessionId: "other" });
  const first = pasteImages([png("a.png")], one.t, post);
  const second = pasteImages([png("b.png")], one.t, post);
  const elsewhere = pasteImages([png("c.png")], other.t, post);
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(gates.length, 2, "the second paste into the same terminal waits for the first; the other terminal's upload starts");
  gates[1]!(); // the other terminal's upload finishes first
  await elsewhere;
  assert.deepEqual(other.pastes, ["/p/other-1.png"]);
  gates[0]!();
  await new Promise((r) => setTimeout(r, 10));
  gates[2]!();
  await Promise.all([first, second]);
  assert.deepEqual(one.pastes, ["/p/one-0.png", "/p/one-2.png"]);
});

// Review on #8929: picked files for a pane that stopped while the chunk was
// loading still reach pasteImages, so the user is told, not left guessing.
test("files handed over while the chunk loads are named when the pane has closed (#8927)", async () => {
  const { imagePasteHandler } = await import("./image_paste_slot.js");
  const { chunkLoader } = await import("./chunk_loader.js");
  let arrive!: () => void;
  const loaded = new Promise<void>((resolve) => { arrive = resolve; });
  const load = chunkLoader(async () => { await loaded; return import("./image_paste.js"); });
  let live = true;
  const { t, pastes, notices, sheet, sheets } = target({ live: () => live });
  const images = imagePasteHandler(load, t);
  images([png("a.png")]);
  // The Paste key's clipboard fallback, by contrast, keeps the pane's rule.
  images(undefined, sheet);
  live = false; // the pane closes before the chunk arrives
  arrive();
  await new Promise((r) => setTimeout(r, 20));
  assert.deepEqual(pastes, []);
  assert.deepEqual(notices, [PANE_CLOSED]);
  assert.equal(sheets(), 0, "no sheet for a closed pane");
});
