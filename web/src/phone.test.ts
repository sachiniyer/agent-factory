import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { PHONE_MEDIA_QUERY } from "./phone.js";

interface Viewport { width: number; height: number; coarse: boolean }

/** Evaluates the query's own grammar — comma-separated ORs of `and`-joined
 *  (max-width|max-height: Npx) and (pointer: coarse) — so a table of devices
 *  pins what it decides. Anything else in the query fails loudly. */
function matches(query: string, v: Viewport): boolean {
  return query.split(",").some((clause) => clause.trim().split(" and ").every((feature) => {
    const m = feature.trim().match(/^\((max-width|max-height|pointer): ([a-z0-9]+)\)$/);
    assert.ok(m, `unparsed feature ${feature}`);
    if (m[1] === "pointer") return v.coarse === (m[2] === "coarse");
    const limit = Number(m[2].replace(/px$/, ""));
    return (m[1] === "max-width" ? v.width : v.height) <= limit;
  }));
}

const phone = (width: number, height: number, coarse: boolean) => matches(PHONE_MEDIA_QUERY, { width, height, coarse });

test("#6406 a phone is a phone in both orientations", () => {
  for (const [w, h] of [[390, 844], [844, 390], [375, 667], [667, 375], [932, 430], [320, 568], [568, 320]]) {
    assert.equal(phone(w, h, true), true, `${w}x${h} touch`);
  }
});

test("#6406 tablets and short desktop windows keep the layout they had", () => {
  // Width alone still decides at or under 768px, touch or not: a narrow
  // desktop window and a small tablet in portrait were phones before too.
  assert.equal(phone(768, 1024, true), true, "768x1024 tablet portrait");
  assert.equal(phone(700, 400, false), true, "700px desktop window");
  for (const [w, h, coarse, what] of [
    [1024, 768, true, "tablet landscape"], [1180, 820, true, "tablet landscape"], [820, 1180, true, "tablet portrait"],
    [1280, 400, false, "short desktop window"], [900, 400, false, "short narrow-ish desktop window"],
    [1366, 1024, true, "large tablet landscape"],
  ] as const) {
    assert.equal(phone(w, h, coarse), false, `${w}x${h} ${what}`);
  }
});

test("#6406 a soft keyboard that shrinks the layout viewport does not flip the layout", () => {
  // Chrome and iOS Safari shrink only the visual viewport, which no media
  // query reads; a resizes-content browser shrinks the layout one. Either way
  // a tablet typing in landscape stays desktop, and a phone stays a phone.
  assert.equal(phone(1180, 820 - 380, true), false, "tablet landscape, keyboard up");
  assert.equal(phone(1024, 768 - 340, true), false, "tablet landscape, keyboard up");
  assert.equal(phone(390, 844 - 336, true), true, "phone portrait, keyboard up");
  assert.equal(phone(844, 390 - 200, true), true, "phone landscape, keyboard up");
});

test("#6406 every phone @media block in styles.css is the shared query or its complement", () => {
  const css = readFileSync(fileURLToPath(new URL("./styles.css", import.meta.url)), "utf8");
  const phoneBlocks = [...css.matchAll(/@media ([^{]*(?:768|769|960)[^{]*)\{/g)].map((m) => m[1].trim());
  assert.ok(phoneBlocks.length > 10, `found ${phoneBlocks.length} phone blocks`);
  const [narrow, sideways] = PHONE_MEDIA_QUERY.split(", ");
  const complement = `not (${narrow} or (${sideways}))`;
  for (const query of phoneBlocks) {
    assert.ok(query === PHONE_MEDIA_QUERY || query === complement, `@media ${query} is not the phone query`);
  }
});
