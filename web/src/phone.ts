// The one phone breakpoint (#6406). Every layout, terminal-pitch and keybar
// decision that asks "is this a phone?" asks this query, and every phone
// @media block in styles.css spells it out verbatim (CSS cannot import it;
// phone.test.ts pins the two together).
//
// A phone held upright is narrow; held sideways it is wide but short (844x390,
// 667x375). Width alone sent the sideways phone to the desktop layout: rail,
// app bar and pane header left the terminal 64% of the height and no keybar.
// So the second clause asks for a touch screen in a short viewport. It leaves
// out every short desktop window (a mouse is not coarse) and every tablet,
// whose landscape height is well over 500px. The width cap is for a browser
// whose soft keyboard shrinks the layout viewport (interactive-widget
// resizes-content): a 1180x820 tablet with its keyboard up can drop under
// 500px tall, and must not flip to the phone layout while the user types. The
// widest phone on its side is ~956px; the narrowest tablet ~1024px.
export const PHONE_MEDIA_QUERY =
  "(max-width: 768px), (pointer: coarse) and (max-height: 500px) and (max-width: 960px)";

/** The live phone query, for callers that listen for crossings. */
export function phoneMedia(): MediaQueryList {
  return window.matchMedia(PHONE_MEDIA_QUERY);
}

/** Whether this viewport is a phone right now. No matchMedia (a non-browser
 *  test context) reads as desktop. */
export function isPhone(): boolean {
  return typeof window !== "undefined" && typeof window.matchMedia === "function" &&
    window.matchMedia(PHONE_MEDIA_QUERY).matches;
}
