// The shell's side of the Configuration view (#8901): loads the lazy chunk
// dist/lazy/config-view.js (config.ts, built by build.mjs) the first time the
// view is shown, so the startup bundle carries none of it. Keep this module
// small: the view lives in the chunk.
//
// Until the chunk arrives the slot shows an empty section in the view's place;
// every update is kept and replayed into the pane once it exists, so the view
// opens on the current state.

import { chunkLoader, importLazyChunk } from "./chunk_loader.js";
import { h } from "./dom.js";
import type { ConfigActions, ConfigPane } from "./config.js";

export type ConfigModule = typeof import("./config.js");
type UpdateArgs = Parameters<ConfigPane["update"]>;

/** Says a view that could not load, and how to try again. */
export const CONFIG_VIEW_FAILED = "Couldn't load Configuration — check the connection and try again.";

/** One loader for the page (chunk_loader.ts). */
export function configViewLoader(load = () => importLazyChunk<ConfigModule>("./lazy/config-view.js")) {
  return chunkLoader(load);
}

export class ConfigSlot {
  private readonly placeholder: HTMLElement;
  private pane: ConfigPane | null = null;
  private args: UpdateArgs | null = null;

  constructor(
    private readonly actions: ConfigActions,
    private readonly load = configViewLoader(),
  ) {
    this.placeholder = h("section", { class: "af-config" });
    this.placeholder.setAttribute("aria-label", "Config");
    this.placeholder.hidden = true;
  }

  /** The view's element: the placeholder until the chunk has loaded. */
  get el(): HTMLElement {
    return this.pane?.el ?? this.placeholder;
  }

  update(...args: UpdateArgs): void {
    this.args = args;
    this.pane?.update(...args);
  }

  /** Shows or hides the view; the first show fetches the chunk. */
  setHidden(hidden: boolean): void {
    this.el.hidden = hidden;
    if (!hidden && !this.pane) this.fetch();
  }

  private fetch(): void {
    this.placeholder.replaceChildren(h("p", { class: "af-config-empty", role: "status" }, "Loading…"));
    // Like the other lazy chunks, the URL is unversioned: a daemon upgraded under
    // an open page serves the new view to the old shell until a reload.
    this.load((m) => {
      if (this.pane) return;
      const pane = new m.ConfigPane(this.actions);
      pane.el.hidden = this.placeholder.hidden;
      if (this.args) pane.update(...this.args);
      this.placeholder.parentNode?.insertBefore(pane.el, this.placeholder);
      this.placeholder.remove();
      this.pane = pane;
    }, () => true, () => {
      const retry = h("button", { type: "button", class: "af-ghost" }, "Try again");
      retry.addEventListener("click", () => this.fetch());
      this.placeholder.replaceChildren(h("p", { class: "af-config-empty", role: "alert" }, CONFIG_VIEW_FAILED), retry);
    });
  }
}
