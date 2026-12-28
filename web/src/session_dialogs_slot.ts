// The shell's side of the session dialogs (#8899): loads the lazy chunk
// dist/lazy/session-dialogs.js (session_dialogs.ts) the first time a hand-off,
// proposal or "Move under…" dialog opens. Keep this module small.

import { chunkLoader, importLazyChunk } from "./chunk_loader.js";

export type SessionDialogsModule = typeof import("./session_dialogs.js");

/** Says a dialog that could not load, and how to try again. */
export const SESSION_DIALOG_FAILED = "Couldn't load the dialog — check the connection and click again to retry.";

/** One loader for the page (chunk_loader.ts). */
export function sessionDialogsLoader(load = () => importLazyChunk<SessionDialogsModule>("./lazy/session-dialogs.js")) {
  return chunkLoader(load);
}
