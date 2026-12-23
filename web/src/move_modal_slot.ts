// The shell's side of the move dialog (#8656): loads the lazy chunk
// dist/lazy/move-modal.js (move_modal.ts, built by build.mjs) the first time a
// move dialog opens. Keep this module small: the dialog lives in the chunk.

import { chunkLoader } from "./chunk_loader.js";

export type MoveModalModule = typeof import("./move_modal.js");

/** Says a move dialog that could not load, and how to try again. */
export const MOVE_DIALOG_FAILED = "Couldn't load the move dialog — check the connection and click again to retry.";

function importMoveModal(): Promise<MoveModalModule> {
  // A computed specifier keeps esbuild from inlining the chunk here.
  return import(new URL("./lazy/move-modal.js", import.meta.url).href) as Promise<MoveModalModule>;
}

/** One loader for the page (chunk_loader.ts). */
export function moveModalLoader(load: () => Promise<MoveModalModule> = importMoveModal) {
  return chunkLoader(load);
}
