// The shell's side of pasting an image (#8902): the handler a session terminal
// hands its keybar, its drop zone and the phone's Add photo button (#8927),
// which loads the lazy image-paste chunk on first use.

import type { ImageTarget } from "./image_paste.js";

type ImagePasteModule = typeof import("./image_paste.js");
/** A chunkLoader for the image-paste chunk: (open, stillWanted, failed). */
export type ImagePasteLoad = (open: (m: ImagePasteModule) => void, stillWanted: () => boolean, failed: () => void) => void;

/**
 * Images the user handed over (pasted, dropped or picked) always reach
 * pasteImages once the chunk is in, which names a pane that closed meanwhile
 * instead of dropping them silently (#8927). Without files it is the Paste
 * key's fallback, which keeps the pane's own rule: nothing for a closed pane.
 * `sheet` opens the keybar's sheet with the tap's own gesture (#5428), also if
 * the chunk cannot load.
 */
export function imagePasteHandler(load: ImagePasteLoad, target: ImageTarget) {
  return (files?: File[], sheet?: () => void, owned?: () => boolean): void => load(
    (m) => void (files ? m.pasteImages(files, target) : m.pasteClipboardImages(target, sheet, owned)),
    files ? () => true : target.live,
    sheet ?? (() => target.notice("Image paste did not load")));
}
