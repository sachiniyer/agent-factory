// What counts as the user's own input to a terminal (#8797). Voice input
// freezes the words it is still correcting when the user types, pastes, uses
// the key bar or clicks: never for what the terminal sends by itself — replies
// to the application's queries, focus reports, wheel and motion reports.

// Replies xterm sends unasked by the user: cursor position, device
// attributes and status, window reports, mode reports, focus in/out.
// eslint-disable-next-line no-control-regex
const REPLY = /^\x1b\[(?:[\d;?>=]*[Rcnt]|\?[\d;]*\$y|[IO])$/;
// OSC (colours, clipboard) and DCS (DECRQSS, XTGETTCAP) replies.
// eslint-disable-next-line no-control-regex
const STRING_REPLY = /^\x1b[\]P][\s\S]*(?:\x07|\x1b\\)$/;
// A mouse report: SGR (CSI < b;x;y M/m), URXVT (CSI b;x;y M) or the default
// X10 encoding (CSI M and three bytes, offset by 32).
// eslint-disable-next-line no-control-regex
const SGR_MOUSE = /^\x1b\[<(\d+);\d+;\d+[Mm]$/;
// eslint-disable-next-line no-control-regex
const URXVT_MOUSE = /^\x1b\[(\d+);\d+;\d+M$/;
// eslint-disable-next-line no-control-regex
const X10_MOUSE = /^\x1b\[M([\s\S])[\s\S]{2}$/;

/** A mouse button code is a click unless it carries the wheel (64) or the
 *  motion (32) bit. */
function click(button: number): boolean {
  return (button & 64) === 0 && (button & 32) === 0;
}

/** Whether `data`, leaving a terminal, is the user's own input. `marked`: a
 *  key or the key bar marked this emission as the user's, whatever its bytes
 *  (Ctrl+F3 can send what looks like a cursor report). */
export function isUserInput(data: string, marked: boolean): boolean {
  if (marked) return true;
  if (REPLY.test(data) || STRING_REPLY.test(data)) return false;
  const sgr = SGR_MOUSE.exec(data);
  if (sgr) return click(Number(sgr[1]));
  const urxvt = URXVT_MOUSE.exec(data);
  if (urxvt) return click(Number(urxvt[1]) - 32);
  const x10 = X10_MOUSE.exec(data);
  if (x10) return click(x10[1].charCodeAt(0) - 32);
  // Unmarked text: a phone's soft keyboard, an IME commit, a native paste.
  return true;
}
