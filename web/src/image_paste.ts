// Pasting an image into a session (#8902). A terminal carries text only, so the
// browser hands the image to the daemon (POST /v1/PasteImage), af saves it on
// the machine where the agent runs, and this pastes the saved file's path into
// the agent's input box through the terminal's ordinary paste path — bracketed,
// never submitted. Claude Code and Codex attach an image when a paste is
// nothing but its path; other agents get the path as text.
//
// A lazy chunk (lazy/image-paste.js): the shell only notices that an image was
// pasted, dropped or picked and loads this the first time one is.

/** Where an image goes and how its path comes back into the terminal. */
export interface ImageTarget {
  sessionId: string;
  token: string;
  /** The terminal's paste path (keybar sendPaste): one bracketed paste per call. */
  paste(text: string): void;
  notice(message: string): void;
  /** Still the same live terminal: nothing is uploaded or pasted for a closed pane. */
  live(): boolean;
}

/** Mirrors session.MaxPastedImageBytes; the daemon checks again. */
export const MAX_IMAGE_BYTES = 10 << 20;
const IMAGE_TYPES = ["image/png", "image/jpeg", "image/gif", "image/webp"];
export const NOT_AN_IMAGE = "Not an image: af takes PNG, JPEG, GIF or WebP";
export const TOO_LARGE = "The image is larger than 10 MiB";
/** Images handed over for a pane that has since closed are named, never
 *  dropped silently (#8927): a phone's picker can outlast its tab. */
export const PANE_CLOSED = "Image not pasted · its tab is no longer open";

/**
 * The path as one shell word in a form both Claude Code and Codex read as a
 * path. Codex attaches only when its shlex parse yields exactly one word, and
 * both accept a quoted path (terminals quote dropped files). So a plain path
 * stays bare; one with a space or other shell character is single-quoted; one
 * with an apostrophe but no other quoting hazard is double-quoted, the form
 * terminals use for such names; anything else is single-quoted with each
 * apostrophe spelled '\''.
 */
export function shellWord(path: string): string {
  if (/^[\w@%+=:,./-]+$/.test(path)) return path;
  if (!path.includes("'")) return `'${path}'`;
  if (!/["\\$`!]/.test(path)) return `"${path}"`;
  return `'${path.replaceAll("'", "'\\''")}'`;
}

/** Why af would refuse this file, before any upload; "" when it may go. A file
 *  the browser gave no type goes up: the daemon checks content either way. */
export function refusal(file: { type: string; size: number }): string {
  if (file.type !== "" && !IMAGE_TYPES.includes(file.type)) return NOT_AN_IMAGE;
  if (file.size > MAX_IMAGE_BYTES) return TOO_LARGE;
  return "";
}

/** The file's bytes as base64, the JSON body's form for []byte. Chunked so a
 *  10 MiB image never builds one huge argument list. */
export async function base64(file: Blob): Promise<string> {
  const bytes = new Uint8Array(await file.arrayBuffer());
  let binary = "";
  for (let i = 0; i < bytes.length; i += 0x8000) binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(binary);
}

/** Uploads one image and answers its saved path, or throws with the daemon's words. */
export async function upload(file: Blob, target: ImageTarget, post: typeof fetch = fetch): Promise<string> {
  const headers: Record<string, string> = { "Content-Type": "application/json", "X-AF-Client-Version": "web" };
  if (target.token !== "") headers.Authorization = `Bearer ${target.token}`;
  const resp = await post("/v1/PasteImage", {
    method: "POST",
    headers,
    body: JSON.stringify({ id: target.sessionId, data: await base64(file) }),
  });
  let env: { data?: { path?: string }; error?: unknown } | null = null;
  try { env = await resp.json(); } catch { /* the status line below speaks instead */ }
  const error = env?.error;
  if (!resp.ok || error) {
    const text = typeof error === "string" ? error : (error as { message?: string } | null)?.message;
    throw new Error(text || `${resp.status} ${resp.statusText}`.trim());
  }
  const path = env?.data?.path;
  if (!path) throw new Error("af saved the image but did not say where");
  return path;
}

/** One queue per terminal (its target): two quick pastes or drops keep their
 *  order instead of landing in the order their uploads finish. */
const queues = new WeakMap<ImageTarget, Promise<void>>();
function enqueue(target: ImageTarget, job: () => Promise<void>): Promise<void> {
  const next = (queues.get(target) ?? Promise.resolve()).then(job, job);
  queues.set(target, next);
  return next;
}

/**
 * Sends each image in order and pastes each saved path as its own paste, so
 * every path is alone in its paste — the form both agents attach. A refused or
 * failed image is named in a notice and the rest still go. Queued behind the
 * same terminal's earlier pastes.
 */
export function pasteImages(files: File[], target: ImageTarget, post: typeof fetch = fetch): Promise<void> {
  return enqueue(target, () => sendImages(files, target, post));
}

async function sendImages(files: File[], target: ImageTarget, post: typeof fetch): Promise<void> {
  const closed = (): void => target.notice(PANE_CLOSED);
  for (const file of files) {
    if (!target.live()) return closed();
    const why = refusal(file);
    if (why) { target.notice(why); continue; }
    try {
      const path = await upload(file, target, post);
      if (!target.live()) return closed();
      target.paste(shellWord(path));
    } catch (e) {
      if (!target.live()) return closed();
      target.notice(`Image not pasted · ${e instanceof Error ? e.message : String(e)}`);
    }
  }
}

/**
 * The phone Paste key's image half: the clipboard held no text. Reads image
 * items where the browser allows it; with none to read it opens the Paste
 * sheet, where the user can paste text or choose a photo.
 *
 * `owned` is the text read's focus rule, checked once when the read settles:
 * a pane that lost the keyboard meanwhile gets neither images nor a sheet.
 * Once the upload has started, the path still goes to this pane — the one
 * the person pasted into — even if they have moved on.
 */
export function pasteClipboardImages(target: ImageTarget, sheet?: () => void, owned: () => boolean = () => true, clipboard: Clipboard | undefined = navigator.clipboard): Promise<void> {
  // The read itself starts at once (still near the tap); only its upload waits
  // its turn behind the terminal's earlier pastes.
  // The focus rule is checked the moment the read settles, not when its turn comes.
  const read = readClipboardImages(clipboard).then((files) => (target.live() && owned() ? files : null));
  return enqueue(target, async () => {
    const files = await read;
    if (!files || !target.live()) return;
    if (files.length) await sendImages(files, target, fetch);
    else sheet?.();
  });
}

async function readClipboardImages(clipboard: Clipboard | undefined): Promise<File[]> {
  const files: File[] = [];
  if (!clipboard?.read) return files;
  try {
    for (const item of await clipboard.read()) {
      const type = item.types.find((t) => IMAGE_TYPES.includes(t));
      if (type) files.push(new File([await item.getType(type)], "image", { type }));
    }
  } catch {
    return []; // denied, or the browser reads text only
  }
  return files;
}
