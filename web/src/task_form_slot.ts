// The main bundle's side of the task form: loads the lazy chunk
// dist/lazy/task-form.js (task_form.ts, built by build.mjs) the first time a
// task form opens. Keep this module small: the form lives in the chunk.

export type TaskFormModule = typeof import("./task_form.js");

/** Says a task form that could not load, and how to try again. */
export const TASK_FORM_FAILED = "Couldn't load the task form — check the connection and click again to retry.";

function importTaskForm(): Promise<TaskFormModule> {
  // A computed specifier keeps esbuild from inlining the chunk here.
  return import(new URL("./lazy/task-form.js", import.meta.url).href) as Promise<TaskFormModule>;
}

/** One loader for the page. `open` runs at once when the chunk is loaded,
 *  else after the first load if `stillWanted()` holds then (no other modal
 *  opened, the connection is the same). A failed load calls `failed` and is
 *  forgotten, so the next click fetches again. */
export function taskFormLoader(load: () => Promise<TaskFormModule> = importTaskForm) {
  let loaded: TaskFormModule | null = null;
  let loading: Promise<TaskFormModule> | null = null;
  return (open: (m: TaskFormModule) => void, stillWanted: () => boolean, failed: () => void): void => {
    if (loaded) { open(loaded); return; }
    if (!loading) {
      loading = load().then((m) => (loaded = m), (e: unknown) => {
        loading = null;
        throw e;
      });
    }
    loading.then((m) => { if (stillWanted()) open(m); }, failed);
  };
}
