// The TypeScript half of the cross-language schedule contract (#2057 phase 2).
//
// It validates web/src/schedule.ts against the SAME fixture the Go test uses —
// schedule/testdata/vectors.json, read straight across the repo root, NOT a copy —
// so the browser picker and the TUI picker are pinned to identical cron generation,
// identical plain-English previews, and identical parse rules, and cannot silently
// diverge. The Go half is schedule/schedule_test.go: TestVectors — same file, same
// assertions, same per-vector rules (documented in the fixture's own `_readme`).
// This is the arrangement frame.test.ts already uses for the wire codec, and the
// #1970 shared-source-of-truth pattern the issue calls for.
//
// If you change one implementation's behavior, this test is what fails until the
// vectors and the other implementation agree. Go is canonical: fix the TS, or
// change the vectors and BOTH implementations together.

import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

import { SCHEDULE_TYPE_OPTIONS, type Schedule, type ScheduleType, cron, cronEquivalent, describe, parseCron, previewIsRedundant } from "./schedule.js";

const here = dirname(fileURLToPath(import.meta.url));
// web/src → repo-root/schedule/testdata/vectors.json (single source of truth,
// shared verbatim with schedule/schedule_test.go).
const FIXTURE_PATH = join(here, "..", "..", "schedule", "testdata", "vectors.json");

/** Overrides the default parseCron expectation for a vector; any absent field falls
 *  back to the vector's own cron/schedule (see the fixture's schema note). */
interface ParseExpect {
  cron?: string;
  ok?: boolean;
  schedule?: Schedule;
}

interface Vector {
  name: string;
  schedule?: Schedule;
  cron?: string;
  human?: string;
  parse?: ParseExpect;
}

function loadVectors(): Vector[] {
  // A missing/unreadable fixture must FAIL, never skip: the whole point of this
  // test is that it breaks when the TS and Go models drift, so it may not quietly
  // pass with nothing loaded.
  const raw = readFileSync(FIXTURE_PATH, "utf8");
  const parsed = JSON.parse(raw) as { vectors?: Vector[] };
  const vectors = parsed.vectors ?? [];
  assert.ok(vectors.length > 0, `no vectors loaded from ${FIXTURE_PATH}`);
  return vectors;
}

/** Fills in the zero values Go's struct has but the JSON omits (`omitempty`), so a
 *  parsed schedule and an expected one compare exactly the way Go's
 *  reflect.DeepEqual compares them. parseCron never returns an empty-but-present
 *  weekday list, so collapsing absent → [] loses nothing the Go test enforces. */
function canonical(s: Schedule): Required<Schedule> {
  return {
    type: s.type,
    interval: s.interval ?? 0,
    hour: s.hour ?? 0,
    minute: s.minute ?? 0,
    weekdays: s.weekdays ?? [],
    dayOfMonth: s.dayOfMonth ?? 0,
    raw: s.raw ?? "",
  };
}

const VECTORS = loadVectors();

for (const v of VECTORS) {
  test(`vectors: ${v.name}`, () => {
    if (v.schedule !== undefined && v.cron !== undefined) {
      assert.equal(cron(v.schedule), v.cron, `cron() for ${v.name}`);
    }
    if (v.schedule !== undefined && v.human !== undefined) {
      assert.equal(describe(v.schedule), v.human, `describe() for ${v.name}`);
    }

    // parseCron: input and expectations default to the vector, with the optional
    // parse block overriding — the same resolution the Go test does.
    const input = v.parse?.cron ?? v.cron;
    if (input === undefined) {
      return;
    }
    const expectOk = v.parse?.ok ?? true;
    const expected = v.parse?.schedule ?? v.schedule;

    const got = parseCron(input);
    assert.equal(got.ok, expectOk, `parseCron(${JSON.stringify(input)}) ok`);
    if (expected !== undefined) {
      assert.deepStrictEqual(
        canonical(got.schedule),
        canonical(expected),
        `parseCron(${JSON.stringify(input)}) schedule`,
      );
    }
  });
}

// A vector file that lost its coverage would let the parity test pass vacuously for
// a whole schedule type. Pin that every type the picker offers is actually exercised
// by at least one cron-generating vector.
test("the shared vectors cover every schedule type", () => {
  const covered = new Set<ScheduleType>();
  for (const v of VECTORS) {
    if (v.schedule !== undefined && v.cron !== undefined) {
      covered.add(v.schedule.type);
    }
  }
  for (const opt of SCHEDULE_TYPE_OPTIONS) {
    assert.ok(covered.has(opt.type), `no cron vector covers the "${opt.type}" schedule type`);
  }
});

// The structural round-trip the picker depends on: an existing task re-opens as its
// matching preset. Mirrors Go's TestParseCronRoundTrip.
test("parseCron(cron(s)) round-trips every preset", () => {
  const presets: Schedule[] = [
    { type: "everyNMinutes", interval: 1 },
    { type: "everyNMinutes", interval: 45 },
    { type: "everyNMinutes", interval: 59 }, // upper bound still a preset
    { type: "everyNHours", interval: 1 },
    { type: "everyNHours", interval: 8 },
    { type: "everyNHours", interval: 23 }, // upper bound still a preset
    { type: "hourly", minute: 0 },
    { type: "hourly", minute: 17 },
    { type: "daily", hour: 0, minute: 0 },
    { type: "daily", hour: 23, minute: 59 },
    { type: "weekly", hour: 9, minute: 30, weekdays: [1] },
    { type: "weekly", hour: 7, minute: 0, weekdays: [0, 6] },
    { type: "monthly", hour: 12, minute: 0, dayOfMonth: 1 },
    { type: "monthly", hour: 6, minute: 15, dayOfMonth: 28 },
  ];
  for (const s of presets) {
    const expr = cron(s);
    const got = parseCron(expr);
    assert.ok(got.ok, `parseCron(${expr}) must recognize a preset`);
    assert.deepStrictEqual(canonical(got.schedule), canonical(s), `round-trip of ${expr}`);
  }
});

// The best-effort contract: anything that is not one of the emitted shapes returns
// {custom, raw} with ok=false so the UI drops into the raw-cron editor. Mirrors Go's
// TestParseCronUnrecognizedFallsBackToCustom.
test("an unrecognized expression falls back to custom, preserving the raw text", () => {
  for (const expr of [
    "0 9 * * 1-5", // weekday range (we emit comma lists)
    "*/7 9-17 * * *", // hour range
    "15 */3 * * *", // minute + hour-step combination we never emit
    "0 0 1,15 * *", // day-of-month list
    "0 0 * JAN *", // named month
    "@daily", // descriptor
    "0 0", // too few fields
    "*/60 * * * *", // minute step at/over field size — clamps if parsed, so custom
    "0 */24 * * *", // hour step at/over field size — custom, not clamped to */23
  ]) {
    const got = parseCron(expr);
    assert.equal(got.ok, false, `parseCron(${expr}) ok must be false`);
    assert.deepStrictEqual(canonical(got.schedule), canonical({ type: "custom", raw: expr }));
  }
});

// TS's Number()/parseInt() accept shapes Go's strconv.Atoi rejects ("5x", " 5",
// "0x10", ""). Left unguarded, those would parse into presets the Go model calls
// custom — a drift the vectors alone don't cover, since they can't enumerate every
// malformed field.
test("loose numeric fields Go rejects stay custom, not a silently-accepted preset", () => {
  for (const expr of [
    "5x * * * *", // parseInt would take the "5"
    "0x10 * * * *", // Number() would take 16
    "5. * * * *", // Number() would take 5
    "1e2 * * * *", // Number() would take 100
    "*/5x * * * *", // the step form, same trap
    "0 9 * * 1,2x", // a bad member of a weekday list
  ]) {
    const got = parseCron(expr);
    assert.equal(got.ok, false, `parseCron(${expr}) ok must be false`);
    assert.equal(got.schedule.type, "custom");
    assert.equal(got.schedule.raw, expr);
  }
});

// Normalization the cron field and the description both depend on. Mirrors Go's
// TestWeekdayOrderIsSundayFirstAndDeduped.
test("weekdays are deduped and ordered Sunday-first regardless of input order", () => {
  const s: Schedule = { type: "weekly", hour: 9, minute: 0, weekdays: [3, 0, 1, 3] };
  assert.equal(cron(s), "0 9 * * 0,1,3");
  assert.equal(describe(s), "Every week on Sun, Mon, Wed at 9:00 AM");
});

/**
 * #2812: with Custom selected, the modal showed the same expression three times
 * — the field the user types into, the plain-English line ("Custom: 0 0 1 1 *"),
 * and the read-only "Generated cron". For every preset the pair is the point:
 * describe() is English and cron() is the generated expression, so the two
 * differ and reading them together is what lets a user trust what gets saved.
 * For Custom they collapse onto the input above.
 *
 * Derived from the VALUES rather than testing `type === "custom"`, so a future
 * schedule kind whose preview collapses the same way is covered without another
 * edit here — and so a change that makes Custom's describe() say something real
 * turns the preview back on by itself.
 */
test("previewIsRedundant hides only a preview that echoes its own input", () => {
  assert.equal(previewIsRedundant({ type: "custom", raw: "0 0 1 1 *" }), true);
  assert.equal(previewIsRedundant({ type: "custom", raw: "  0 0 1 1 *  " }), true,
    "surrounding whitespace does not make an echo informative");
  assert.equal(previewIsRedundant({ type: "custom", raw: "0 0 1" }), true,
    "a half-typed expression is still an echo of the field above");
  assert.equal(previewIsRedundant({ type: "custom", raw: "" }), true,
    "an empty Custom field has nothing to preview at all");
  assert.equal(previewIsRedundant({ type: "custom" }), true);
});

test("previewIsRedundant keeps every preset's preview, which is not an echo", () => {
  const presets: Schedule[] = [
    { type: "everyNMinutes", interval: 15 },
    { type: "everyNHours", interval: 2 },
    { type: "hourly", minute: 30 },
    { type: "daily", hour: 9, minute: 0 },
    { type: "weekly", hour: 9, minute: 0, weekdays: [1, 3] },
    { type: "monthly", hour: 9, minute: 0, dayOfMonth: 1 },
  ];
  for (const s of presets) {
    assert.equal(previewIsRedundant(s), false, `${s.type} preview carries plain English the inputs do not`);
    assert.notEqual(describe(s), cron(s), `${s.type}: the two halves must differ for the pairing to be worth showing`);
  }
});

// cronEquivalent is the semantic equality the task editor's trigger-preservation
// relies on (#8242): a non-canonical-but-valid stored cron and the picker's
// canonical regeneration must compare as equivalent, so an untouched re-save
// never rewrites the stored bytes or emits a spurious cron_expr patch. Mirrors
// Go's schedule.EquivalentCron (schedule/equivalent_test.go).
test("cronEquivalent: a non-canonical spelling equals its canonical form", () => {
  const cases: { name: string; a: string; b: string; want: boolean }[] = [
    { name: "identical", a: "0 9 * * *", b: "0 9 * * *", want: true },
    { name: "both empty", a: "", b: "", want: true },

    // Each reproduction from the bug report's evidence table. The picker's
    // canonical regeneration (b) must be equivalent to the stored (a).
    { name: "leading-zero minute/hour -> daily", a: "05 04 * * *", b: "5 4 * * *", want: true },
    { name: "zero-padded minute on every-N-hours", a: "00 */3 * * *", b: "0 */3 * * *", want: true },
    { name: "zero-padded step", a: "*/05 * * * *", b: "*/5 * * * *", want: true },
    { name: "dow 7 is Sunday", a: "0 9 * * 7", b: "0 9 * * 0", want: true },
    { name: "unsorted dow list", a: "0 9 * * 2,1", b: "0 9 * * 1,2", want: true },
    { name: "sun+sat display-order vs sorted", a: "0 9 * * 6,0", b: "0 9 * * 0,6", want: true },

    // Genuinely different schedules are NOT equivalent.
    { name: "different minute", a: "0 9 * * *", b: "5 9 * * *", want: false },
    { name: "different hour", a: "0 9 * * *", b: "0 10 * * *", want: false },
    { name: "daily vs weekly", a: "0 9 * * *", b: "0 9 * * 1", want: false },
    { name: "every-5 vs every-10 minutes", a: "*/5 * * * *", b: "*/10 * * * *", want: false },
    { name: "different weekdays", a: "0 9 * * 1", b: "0 9 * * 2", want: false },

    // Empty is equivalent only to itself.
    { name: "empty vs cron", a: "", b: "0 9 * * *", want: false },
    { name: "cron vs empty", a: "0 9 * * *", b: "", want: false },
    { name: "whitespace-only vs cron", a: "   ", b: "0 9 * * *", want: false },

    // Two Custom expressions are equivalent when their trimmed raw text matches;
    // a custom form is not silently equated to a preset that parses to the same
    // schedule (the picker's Custom raw is the user's expression verbatim, not a
    // canonicalization).
    { name: "custom identical", a: "0 9 * * 1-5", b: "0 9 * * 1-5", want: true },
    { name: "custom vs preset-different-raw", a: "0 9 * * 1-5", b: "0 9 * * 1,2,3,4,5", want: false },

    // A Custom cron stored with surrounding whitespace (legacy data, a
    // hand-edited tasks.json — the picker trims on the way out) is equivalent
    // to its trimmed regeneration, so an untouched save round-trips the stored
    // bytes (#8604). Mirrors the watch arm's patchedWatchCmd trim.
    { name: "padded custom -> trimmed", a: "  0 9 * * 1-5  ", b: "0 9 * * 1-5", want: true },
    { name: "leading-space custom -> trimmed", a: " 0 9 * * 1-5", b: "0 9 * * 1-5", want: true },
    { name: "trailing-space custom -> trimmed", a: "0 9 * * 1-5\t", b: "0 9 * * 1-5", want: true },
    // Internal whitespace is NOT normalized — only surrounding, matching the
    // watch arm's `stored.trim() === generated.trim()` treatment.
    { name: "internal-whitespace custom stays distinct", a: "0  9 * * 1-5", b: "0 9 * * 1-5", want: false },
  ];
  for (const c of cases) {
    assert.equal(cronEquivalent(c.a, c.b), c.want, `${c.name}: cronEquivalent(${JSON.stringify(c.a)}, ${JSON.stringify(c.b)})`);
    assert.equal(cronEquivalent(c.b, c.a), c.want, `${c.name}: cronEquivalent must be symmetric`);
  }
});
