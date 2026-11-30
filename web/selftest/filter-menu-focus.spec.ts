import { test, expect, type WebSocketRoute } from "@playwright/test";

// #1914: the rail's status-filter menu is rebuilt in place whenever the per-kind
// session counts change, so a live session event (status flip, archive, create)
// can rebuild it while the user has a filter checkbox focused. The rebuild used
// to end with a bare replaceChildren, detaching the focused checkbox and
// dropping document.activeElement to <body> — stranding keyboard/AT users in
// the open menu. The fix mirrors the project menu's capture/restore
// (replaceFilterMenuChildren in project-menu-focus.ts): before replaceChildren,
// capture the focused checkbox's data-kind; after, re-focus the matching
// rebuilt item (or fall back to the funnel button).
//
// The event is injected, not awaited from daemon timing, so the rebuild lands
// exactly while the checkbox holds focus — the same shape as
// project-menu-focus.spec.ts.
test("1914: a live refresh keeps focus on the filter checkbox after a rebuild", async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const session = snapshot.data.instances.find((s: { title: string }) =>
    s.title === (process.env.AF_WEB_SESSION_A ?? "probe-a"));
  expect(session?.id).toBeTruthy();
  let events!: WebSocketRoute;
  await page.routeWebSocket("**/v1/events*", socket => { events = socket; });
  await page.goto(`/#/session/${encodeURIComponent(session.id)}`);
  await page.locator("#app[data-af-resync-settled]").waitFor();

  // Open the filter menu and focus the Working checkbox.
  const funnel = page.locator(".af-rail-filter");
  await funnel.click();
  await expect(page.locator(".af-filter-menu")).toBeVisible();
  const working = page.locator('.af-filter-item[data-kind="working"]');
  await expect(working).toBeVisible();
  await working.focus();
  await expect(working).toBeFocused();
  // Mark the focused node so the barrier below proves the menu was rebuilt.
  await working.evaluate(el => { el.dataset.af1914Stale = ""; });

  // Flip the session from Running (liveness 1) to Dead (liveness 4): the
  // working count drops and the broken count rises, so the filter signature
  // changes and renderFilterMenu rebuilds the menu in place.
  const updated = { ...session, liveness: 4 };
  events.send(JSON.stringify({ type: "session.updated", data: updated }));
  // The rebuild replaced the focused checkbox — the stale marker is gone.
  await expect(page.locator("[data-af1914-stale]"), "the refresh replaced the focused checkbox").toHaveCount(0);
  // A fresh Working checkbox exists in the rebuilt menu.
  await expect(page.locator('.af-filter-item[data-kind="working"]')).toHaveCount(1);
  // Focus stayed on the rebuilt Working checkbox — it did NOT fall to <body>.
  await expect(working, "focus stays on the rebuilt filter checkbox").toBeFocused();
  await expect(page.locator("body")).not.toBeFocused();
  // Escape still works (the bug stranded focus on <body> where the keydown
  // never reached filterWrap's handler): the menu closes and focus returns to
  // the funnel button.
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-filter-menu"), "Escape dismisses the filter menu").toBeHidden();
  await expect(funnel, "focus returns to the funnel").toBeFocused();
});

// #1914 (click path): clicking a filter checkbox calls setStatusFilter
// synchronously, which triggers a store update → re-render → renderFilterMenu
// in the same call stack. The clicked button is destroyed and replaced with an
// unfocused twin — focus must stay on the rebuilt checkbox for the same kind.
test("1914: clicking a filter checkbox keeps focus on the rebuilt checkbox", async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/");
  await page.locator("#app[data-af-resync-settled]").waitFor();

  const funnel = page.locator(".af-rail-filter");
  await funnel.click();
  await expect(page.locator(".af-filter-menu")).toBeVisible();
  const working = page.locator('.af-filter-item[data-kind="working"]');
  await expect(working).toBeVisible();
  // Focus the checkbox, then click it — the click toggles the filter and
  // synchronously rebuilds the menu in the same call stack.
  await working.focus();
  await expect(working).toBeFocused();
  const wasChecked = await working.getAttribute("aria-checked");
  await working.click();
  // The menu stays open (clicking a filter item stopPropagation and leaves the
  // menu open). Focus must be on the rebuilt Working checkbox.
  await expect(page.locator(".af-filter-menu")).toBeVisible();
  const rebuilt = page.locator('.af-filter-item[data-kind="working"]');
  await expect(rebuilt).toBeVisible();
  await expect(rebuilt, "focus stays on the rebuilt checkbox after a click").toBeFocused();
  await expect(rebuilt).toHaveAttribute("aria-checked", wasChecked === "true" ? "false" : "true");
  // Restore the filter to its prior state so the shared page is left clean.
  await rebuilt.click();
  // Close the menu.
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-filter-menu")).toBeHidden();
});

// #8001: the menu's "Reset to default" footer button carries no key the focus
// helper recognized, so a rebuild while it held focus dropped document.activeElement
// to <body> with the menu still open and Escape (bound on filterWrap) unreachable.
// Keying the reset (data-kind="reset") and hardening the helper's keyless branch
// hands focus to the filter button fallback instead. This is the gap that let the
// #1914 helper ship: every existing spec exercised a keyed checkbox, never the
// keyless footer button. Two triggers — a keyboard Enter that calls
// resetStatusFilter (synchronous rebuild in the same call stack) and a live
// session.updated that changes per-kind counts while Reset is merely focused.
test("8001: keyboard-activating Reset hands focus to the funnel, not <body>", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.goto("/");
  await page.locator("#app[data-af-resync-settled]").waitFor();

  const funnel = page.locator(".af-rail-filter");
  await funnel.click();
  await expect(page.locator(".af-filter-menu")).toBeVisible();
  // Narrow the filter (toggle Working OFF) so Reset is ENABLED and focusable.
  const working = page.locator('.af-filter-item[data-kind="working"]');
  await working.click();
  await expect(working).toHaveAttribute("aria-checked", "false");
  const reset = page.locator(".af-filter-reset");
  await expect(reset).toBeEnabled();
  // Focus Reset and activate it by keyboard. resetStatusFilter rebuilds the menu
  // synchronously in the same call stack while the old reset button is focused.
  await reset.focus();
  await expect(reset).toBeFocused();
  await page.keyboard.press("Enter");
  // The menu stays open: the reset click stopPropagation and resetStatusFilter
  // never closes it.
  await expect(page.locator(".af-filter-menu")).toBeVisible();
  // Focus landed on the funnel fallback — NOT <body>.
  await expect(page.locator("body")).not.toBeFocused();
  await expect(funnel, "focus hands to the funnel after a reset-keyboard rebuild").toBeFocused();
  // Escape still closes the menu: pre-fix, focus stranded on <body> never reached
  // the filterWrap keydown handler, so the menu was undismissable by keyboard.
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-filter-menu"), "Escape dismisses the menu").toBeHidden();
  await expect(funnel).toBeFocused();
  // The filter is back to the default after a reset, so Reset is disabled again.
  await expect(page.locator(".af-filter-reset")).toBeDisabled();
});

test("8001: a live refresh while Reset holds focus hands focus to the funnel, not <body>", async ({ page, request }) => {
  await page.setViewportSize({ width: 1280, height: 800 });
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const session = snapshot.data.instances.find((s: { title: string }) =>
    s.title === (process.env.AF_WEB_SESSION_A ?? "probe-a"));
  expect(session?.id).toBeTruthy();
  let events!: WebSocketRoute;
  await page.routeWebSocket("**/v1/events*", socket => { events = socket; });
  await page.goto(`/#/session/${encodeURIComponent(session.id)}`);
  await page.locator("#app[data-af-resync-settled]").waitFor();

  const funnel = page.locator(".af-rail-filter");
  await funnel.click();
  await expect(page.locator(".af-filter-menu")).toBeVisible();
  // Narrow the filter (toggle Working OFF) so Reset is ENABLED and focusable.
  const working = page.locator('.af-filter-item[data-kind="working"]');
  await working.click();
  await expect(working).toHaveAttribute("aria-checked", "false");
  const reset = page.locator(".af-filter-reset");
  await expect(reset).toBeEnabled();
  await reset.focus();
  await expect(reset).toBeFocused();
  // Mark the focused reset so the barrier below proves the menu was rebuilt.
  await reset.evaluate(el => { el.dataset.af8001Stale = ""; });

  // Flip the session from Running (liveness 1) to Dead (liveness 4): the working
  // count drops and the broken count rises, so the filter signature changes and
  // renderFilterMenu rebuilds the menu in place while the reset button holds focus.
  const updated = { ...session, liveness: 4 };
  events.send(JSON.stringify({ type: "session.updated", data: updated }));
  // The rebuild replaced the focused reset button — the stale marker is gone.
  await expect(page.locator("[data-af8001-stale]"), "the refresh replaced the focused reset button").toHaveCount(0);
  // Focus landed on the funnel fallback — NOT <body>.
  await expect(page.locator("body")).not.toBeFocused();
  await expect(funnel, "focus hands to the funnel after a reset-focused rebuild").toBeFocused();
  // Escape still closes the menu.
  await page.keyboard.press("Escape");
  await expect(page.locator(".af-filter-menu")).toBeHidden();
  await expect(funnel).toBeFocused();
});
