// Find in a terminal (#8954): the chord that opens the box and the words the box
// shows. Pure, so the shell can import the chord without the lazy chunk
// (terminal_find.ts) and the tests can pin the wording.

/** Ctrl+Shift+F, or Cmd+F (Meta), while a terminal has the keyboard. Plain
 *  Ctrl+F is not this: it stays the program's. */
export function isFindChord(ev: { key: string; ctrlKey: boolean; shiftKey: boolean; altKey: boolean; metaKey: boolean }): boolean {
  if (ev.key.toLowerCase() !== "f" || ev.altKey) return false;
  return ev.metaKey ? !ev.ctrlKey : ev.ctrlKey && ev.shiftKey;
}

/** What the box knows about the search. `index` is the search addon's result
 *  index, counted from the oldest match, or -1 when the current match is not
 *  among the counted ones. `limit` is how many matches the addon counts. */
export interface FindState {
  query: string;
  count: number;
  index: number;
  limit: number;
  /** A full-screen program holds the terminal (the alternate screen). */
  fullScreen: boolean;
  /** The match the box was on went away without a step from the user. */
  lost: boolean;
}

/** The current match's place counted from the newest, 1 for the newest; 0 when
 *  there is no current match the addon counted. */
export function newestFirst(index: number, count: number): number {
  return index < 0 || index >= count ? 0 : count - index;
}

/** The current match is the oldest one the browser holds. */
export function atOldest(s: Pick<FindState, "index" | "count">): boolean {
  return s.count > 0 && s.index === 0;
}

function many(n: number): string {
  return n.toLocaleString("en-US");
}

/** The short count beside the box: "2 of 7". */
export function findCount(s: FindState): string {
  if (s.query === "") return "";
  if (s.count === 0) return "No matches";
  // The addon counts from the oldest and stops at its limit, so past it the
  // newest match's place is unknown: say how many, not where.
  if (s.count >= s.limit) return `${many(s.limit)}+ matches`;
  const at = newestFirst(s.index, s.count);
  return at === 0 ? `${many(s.count)} matches` : `${many(at)} of ${many(s.count)}`;
}

/** The line under the box when there is more to say than the count. */
export function findNote(s: FindState): string {
  if (s.query === "") return "";
  if (s.lost) return "The match you were on is gone · new output replaced it";
  if (s.fullScreen) return "A full-screen program keeps its own history · only its screen is searched";
  if (s.count === 0) return "Searched every line this browser holds";
  if (atOldest(s)) return "Oldest match in the lines this browser holds";
  return "";
}

/** A buffer position, as xterm's selection reports it. */
export interface Cell { x: number; y: number }

/** Whether a step went round the end: the addon wraps, the bar does not. An
 *  older step that lands later in the buffer, or a newer one that lands
 *  earlier, went past the oldest or the newest match. Read from the selection,
 *  so it holds past the addon's counting limit too. */
export function wrapped(how: "older" | "newer", from: Cell, to: Cell): boolean {
  const later = to.y > from.y || (to.y === from.y && to.x > from.x);
  const earlier = to.y < from.y || (to.y === from.y && to.x < from.x);
  return how === "older" ? later : earlier;
}
