// The main bundle's side of the task form: loads the lazy chunk
// dist/lazy/task-form.js (task_form.ts, built by build.mjs) the first time a
// task form opens. Keep this module small: the form lives in the chunk.

import { chunkLoader, importLazyChunk } from "./chunk_loader.js";

export type TaskFormModule = typeof import("./task_form.js");

/** Says a task form that could not load, and how to try again. */
export const TASK_FORM_FAILED = "Couldn't load the task form — check the connection and click again to retry.";

/** One loader for the page (chunk_loader.ts). */
export function taskFormLoader(load = () => importLazyChunk<TaskFormModule>("./lazy/task-form.js")) {
  return chunkLoader(load);
}
