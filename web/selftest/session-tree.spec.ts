import { test, expect, type Page } from "@playwright/test";

// #8899: the rail as a tree, against the real daemon. "Move under…" sends
// ReparentSession for real; the daemon's shown_under then nests the row, folded
// by default, with the count on its parent. The test restores the top layer
// through the same route, so later specs see the rail they expect.

const A = process.env.AF_WEB_SESSION_A ?? "probe-a";
const B = process.env.AF_WEB_SESSION_B ?? "probe-b";

/** Whether B is drawn right after `act`, read in the same task as the gesture,
 *  so no later event can repaint the rail first (#8906): a fold must repaint at
 *  once. Returns B's presence after each act, in order. */
function drawnAfter(page: Page, acts: Array<"click" | "ArrowRight" | "ArrowLeft">): Promise<boolean[]> {
  return page.evaluate(({ a, b, acts }) => {
    const rowOf = (title: string) => [...document.querySelectorAll<HTMLElement>(".af-rail-list .af-row")]
      .find((r) => r.querySelector(".af-row-name")?.textContent === title);
    return acts.map((act) => {
      if (act === "click") rowOf(a)!.querySelector<HTMLButtonElement>(".af-row-fold")!.click();
      else (document.activeElement ?? document.body).dispatchEvent(new KeyboardEvent("keydown", { key: act, bubbles: true, cancelable: true }));
      return rowOf(b) !== undefined;
    });
  }, { a: A, b: B, acts });
}

const row = (page: Page, title: string) =>
  page.locator(".af-rail-list .af-row").filter({ has: page.locator(".af-row-name", { hasText: new RegExp(`^${title}$`) }) });

test("8899: Move under… nests a session under another for real, folded, and back to the top layer", async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const b = snapshot.data.instances.find((s: { title: string }) => s.title === B);
  expect(b?.id).toBeTruthy();
  // Start with nothing opened, once: the reload below must keep the opening.
  await page.addInitScript(() => {
    if (sessionStorage.getItem("af-8899-fresh") !== null) return;
    sessionStorage.setItem("af-8899-fresh", "1");
    localStorage.removeItem("af-tree-open");
  });
  await page.goto("/");
  await page.locator("#app[data-af-resync-settled]").waitFor();
  try {
    await expect(row(page, B)).toHaveCount(1);
    await row(page, B).hover();
    await row(page, B).getByRole("button", { name: `Actions for ${B}`, exact: true }).click();
    await page.getByRole("button", { name: `Move “${B}” under another session`, exact: true }).click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByRole("combobox", { name: "Under" })).toHaveValue("");
    await dialog.getByRole("combobox", { name: "Under" }).selectOption({ label: A });
    await dialog.getByRole("button", { name: "Move", exact: true }).click();
    await expect(dialog).toHaveCount(0);

    // The daemon moved it: B is folded away under A, whose control says so.
    const fold = row(page, A).locator(".af-row-fold");
    await expect(fold).toHaveAttribute("aria-expanded", "false");
    await expect(fold).toHaveAccessibleName(`Show 1 session under ${A}`);
    await expect(row(page, B)).toHaveCount(0);
    const after = await (await request.post("/v1/Snapshot", { data: {} })).json();
    const moved = after.data.instances.find((s: { id: string }) => s.id === b.id);
    expect(moved.parent).toBe(A);

    // The fold button opens and folds at once, then opens again; the opening
    // shows it one level in and survives a reload.
    expect(await drawnAfter(page, ["click", "click", "click"])).toEqual([true, false, true]);
    expect(await row(page, B).evaluate((el) => (el as HTMLElement).style.getPropertyValue("--af-depth"))).toBe("1");
    await page.reload();
    await page.locator("#app[data-af-resync-settled]").waitFor();
    await expect(row(page, B)).toHaveCount(1);

    // ← and → on the selected parent fold and open it at once (Ctrl+] hands
    // the keyboard back to the rail after the click attaches A).
    await row(page, A).click();
    await expect(row(page, A)).toHaveClass(/af-row-selected/);
    await page.keyboard.press("Control+]");
    await expect(page.locator(".af-kb-rail")).toHaveCount(1);
    expect(await drawnAfter(page, ["ArrowLeft", "ArrowRight", "ArrowLeft"])).toEqual([false, true, false]);
    // The real key path agrees.
    await page.keyboard.press("ArrowRight");
    await expect(row(page, B)).toHaveCount(1);
  } finally {
    const back = await request.post("/v1/ReparentSession", { data: { id: b.id, title: B, repo_id: "", top: true } });
    expect(back.ok()).toBe(true);
  }
  await expect(row(page, B)).toHaveCount(1);
  await expect(row(page, A).locator(".af-row-fold")).toHaveCount(0);
});
