// Only the user's own input freezes voice input's open words (#8797).

import { test } from "node:test";
import assert from "node:assert/strict";

import { isUserInput } from "./user-input.js";

test("isUserInput: keys, pastes, the soft keyboard and clicks are the user's", () => {
  for (const data of ["a", "\r", "\x7f", "\x1b[A", "\x1b[200~text\x1b[201~", "héllo", "\x03"]) assert.equal(isUserInput(data, false), true, JSON.stringify(data));
  assert.equal(isUserInput("\x1b[<0;10;5M", false), true, "SGR left press");
  assert.equal(isUserInput("\x1b[<0;10;5m", false), true, "SGR release");
  assert.equal(isUserInput("\x1b[32;10;5M", false), true, "URXVT press");
  assert.equal(isUserInput("\x1b[M !!", false), true, "X10 press");
});

test("isUserInput: the terminal's own replies and wheel or motion reports are not", () => {
  for (const data of [
    "\x1b[12;40R", "\x1b[?1;2c", "\x1b[>0;276;0c", "\x1b[0n", "\x1b[8;24;80t", "\x1b[?2004;1$y", "\x1b[I", "\x1b[O",
    "\x1b]11;rgb:1e1e/1e1e/1e1e\x1b\\", "\x1b]10;rgb:ffff/ffff/ffff\x07", "\x1bP1$r0m\x1b\\",
    "\x1b[<64;10;5M", "\x1b[<65;10;5M", "\x1b[<32;10;5M", "\x1b[96;10;5M", "\x1b[M`!!",
  ]) assert.equal(isUserInput(data, false), false, JSON.stringify(data));
});

test("isUserInput: a marked key counts whatever its bytes (Ctrl+F3 looks like a cursor report)", () => {
  assert.equal(isUserInput("\x1b[1;5R", true), true);
  assert.equal(isUserInput("\x1b[1;5R", false), false);
});
