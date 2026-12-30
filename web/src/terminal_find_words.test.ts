// Find in a terminal (#8954): the chord, the newest-first count and the words.
import assert from "node:assert/strict";
import { test } from "node:test";
import { atOldest, findCount, findNote, isFindChord, newestFirst, wrapped, type FindState } from "./terminal_find_words.js";

const key = (k: string, mods: Partial<{ ctrlKey: boolean; shiftKey: boolean; altKey: boolean; metaKey: boolean }> = {}) =>
  ({ key: k, ctrlKey: false, shiftKey: false, altKey: false, metaKey: false, ...mods });

test("Ctrl+Shift+F and Cmd+F open find; plain Ctrl+F stays the program's", () => {
  assert.equal(isFindChord(key("F", { ctrlKey: true, shiftKey: true })), true);
  assert.equal(isFindChord(key("f", { metaKey: true })), true);
  assert.equal(isFindChord(key("F", { metaKey: true, shiftKey: true })), true);
  assert.equal(isFindChord(key("f", { ctrlKey: true })), false);
  assert.equal(isFindChord(key("f")), false);
  assert.equal(isFindChord(key("F", { shiftKey: true })), false);
  assert.equal(isFindChord(key("f", { ctrlKey: true, shiftKey: true, altKey: true })), false);
  assert.equal(isFindChord(key("f", { ctrlKey: true, metaKey: true })), false);
  assert.equal(isFindChord(key("g", { ctrlKey: true, shiftKey: true })), false);
});

test("the place counts from the newest match", () => {
  // The addon counts from the oldest: its last index is the newest match.
  assert.equal(newestFirst(6, 7), 1);
  assert.equal(newestFirst(5, 7), 2);
  assert.equal(newestFirst(0, 7), 7);
  assert.equal(newestFirst(-1, 7), 0);
  assert.equal(newestFirst(7, 7), 0);
  assert.equal(atOldest({ index: 0, count: 7 }), true);
  assert.equal(atOldest({ index: 1, count: 7 }), false);
  assert.equal(atOldest({ index: 0, count: 0 }), false);
});

const base: FindState = { query: "error", count: 7, index: 5, limit: 1000, fullScreen: false, lost: false };

test("the count reads '2 of 7', newest first", () => {
  assert.equal(findCount(base), "2 of 7");
  assert.equal(findCount({ ...base, index: 6 }), "1 of 7");
  assert.equal(findCount({ ...base, index: 0 }), "7 of 7");
  assert.equal(findCount({ ...base, query: "" }), "");
  assert.equal(findCount({ ...base, count: 0, index: -1 }), "No matches");
  assert.equal(findCount({ ...base, index: -1 }), "7 matches");
  assert.equal(findCount({ ...base, count: 1500, index: 0, limit: 5000 }), "1,500 of 1,500");
});

test("past the counting limit the place is unknown, so only the size is said", () => {
  assert.equal(findCount({ ...base, count: 1000, index: 999 }), "1,000+ matches");
  assert.equal(findCount({ ...base, count: 1000, index: -1 }), "1,000+ matches");
  assert.equal(findCount({ ...base, count: 999, index: 0 }), "999 of 999");
});

test("the note says what the count cannot", () => {
  assert.equal(findNote(base), "");
  assert.equal(findNote({ ...base, query: "" }), "");
  assert.equal(findNote({ ...base, index: 0 }), "Oldest match in the lines this browser holds");
  assert.equal(findNote({ ...base, count: 0, index: -1 }), "Searched every line this browser holds");
  // A full-screen program: not just "no matches".
  assert.equal(findNote({ ...base, count: 0, index: -1, fullScreen: true }), "A full-screen program keeps its own history · only its screen is searched");
  assert.equal(findNote({ ...base, fullScreen: true }), "A full-screen program keeps its own history · only its screen is searched");
  // Losing the match is said first: it is the one thing the user did not do.
  assert.equal(findNote({ ...base, lost: true, fullScreen: true }), "The match you were on is gone · new output replaced it");
});

test("the words follow the copy conventions", () => {
  const states: FindState[] = [base, { ...base, index: 0 }, { ...base, count: 0 }, { ...base, fullScreen: true }, { ...base, lost: true }];
  for (const s of states) {
    for (const text of [findCount(s), findNote(s)]) {
      assert.ok(!text.includes("..."), text);
      assert.ok(!/\b[A-Z]{2,}\b/.test(text), text);
    }
  }
});

test("a step that goes round the end is seen from the selection alone", () => {
  // Newer from the newest match: the addon wraps to the oldest, earlier in the buffer.
  assert.equal(wrapped("newer", { x: 0, y: 1200 }, { x: 0, y: 3 }), true);
  assert.equal(wrapped("newer", { x: 0, y: 3 }, { x: 0, y: 40 }), false);
  // Older from the oldest: the addon wraps to the newest, later in the buffer.
  assert.equal(wrapped("older", { x: 0, y: 3 }, { x: 0, y: 1200 }), true);
  assert.equal(wrapped("older", { x: 0, y: 40 }, { x: 0, y: 3 }), false);
  // Two matches on one line are ordered by column.
  assert.equal(wrapped("older", { x: 10, y: 5 }, { x: 2, y: 5 }), false);
  assert.equal(wrapped("older", { x: 2, y: 5 }, { x: 10, y: 5 }), true);
  assert.equal(wrapped("newer", { x: 10, y: 5 }, { x: 2, y: 5 }), true);
  // A single match stays where it is: no wrap either way.
  assert.equal(wrapped("older", { x: 4, y: 9 }, { x: 4, y: 9 }), false);
  assert.equal(wrapped("newer", { x: 4, y: 9 }, { x: 4, y: 9 }), false);
});
