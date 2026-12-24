// One page-wide loader for a lazy chunk the shell opens on a click (#8798's
// task form, #8656's move dialog). Shared, so every chunk retries and drops a
// stale open the same way.

/** `open` runs at once when the chunk is loaded, else after the first load if
 *  `stillWanted()` holds then (no other modal opened, the connection is the
 *  same). A failed load calls `failed` and is forgotten, so the next click
 *  fetches again. */
export function chunkLoader<M>(load: () => Promise<M>) {
  let loaded: M | null = null;
  let loading: Promise<M> | null = null;
  return (open: (m: M) => void, stillWanted: () => boolean, failed: () => void): void => {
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

/** Imports the lazy chunk at `path`, a dist path relative to the shell such
 *  as "./lazy/task-form.js". A computed specifier keeps esbuild from inlining
 *  the chunk into the shell. */
export function importLazyChunk<M>(path: string): Promise<M> {
  return import(new URL(path, import.meta.url).href) as Promise<M>;
}
