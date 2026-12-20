import { expect, test, type APIRequestContext } from "@playwright/test";
import type { SessionData } from "../src/types.js";

// Pins the deep-link-to-archived-session-in-a-fully-archived-project fix (#6178 /
// #6209 / #7057). Before the fix, opening #/session/<id> for an archived session in
// a repo with NO live session, NO task, and NO registration (the post-#1735-delete
// condition the harness seeds as MOCK_ARCH / SESSION_ARCH) visibly worked — the row
// was adopted, highlighted, and revealed — and then silently broke moments later: the
// websocket's onopen resync ran applySessions, whose reconcileProject demoted the
// archived-only repo (#1735 rule that an archived-only repo is not a project) and
// whose scope-drop then nulled the selection the visit just built, and the render's
// hash-sync erased #/session/<id> — so the recipient was left on a re-scoped rail
// with an empty pane, no message, and a tab whose reload no longer re-resolved.
//
// The fix holds the visit: the visited session's repo is treated as valid for the
// reconcile while the visit is the current selection (reconcileProject's visitedRoot),
// without ever listing the repo in the switcher (projectSummaries is unchanged). This
// spec proves the visit survives the deterministic onopen resync end to end.

async function snapshot(request: APIRequestContext): Promise<SessionData[]> {
  const response = await request.post("/v1/Snapshot", { data: { repo_id: "" } });
  expect(response.ok()).toBeTruthy();
  const body = await response.json();
  return body.data.instances;
}

const fragment = (id: string) => `#/session/${encodeURIComponent(id)}`;

test("a deep link to an archived session in a fully-archived repo HOLDS the visit through the resync", async ({ page, request, browserName }) => {
  test.skip(browserName === "webkit", "the #1735 archived-only-repo fixture is chromium-only");
  const all = await snapshot(request);
  const archOnly = all.find((s) => s.title === (process.env.AF_WEB_SESSION_ARCH_ONLY ?? "shelved-archonly"));
  const liveA = all.find((s) => s.title === (process.env.AF_WEB_SESSION_A ?? "probe-a"));
  expect(archOnly?.id, "AF_WEB_SESSION_ARCH_ONLY fixture must be seeded").toBeTruthy();
  expect(liveA?.id, "AF_WEB_SESSION_A fixture must be seeded").toBeTruthy();

  // Open the deep link to the archived session in the fully-archived repo. The row is
  // adopted and the visit built immediately: it is highlighted and selected.
  await page.goto("/" + fragment(archOnly!.id));
  await expect(page.locator(".af-row-selected.af-row-archived")).toContainText(archOnly!.title!);
  await expect(page).toHaveURL(new RegExp(fragment(archOnly!.id) + "$"));

  // The websocket's onopen resync fires ~150ms after open; give it a generous window.
  // If the bug were present, the selection and the #/session/<id> fragment would be
  // GONE by now (the resync's applySessions would have demoted the archived-only repo
  // and cleared the selection, and the render's hash-sync would have erased the URL).
  await page.waitForTimeout(2000);

  // The visit STILL HOLDS through the resync: the archived row is still highlighted and
  // the URL still carries the deep-link fragment.
  await expect(page.locator(".af-row-selected.af-row-archived")).toContainText(archOnly!.title!,
    { timeout: 5000 });
  await expect(page).toHaveURL(new RegExp(fragment(archOnly!.id) + "$"));

  // The switcher does NOT list the visited archived-only repo: projectSummaries (its
  // source) is unchanged by the fix, so the #1735 exclusion still hides the repo —
  // only the reconcile holds it as the scoped project, never the menu.
  await page.locator(".af-project-switch").click();
  await expect(page.locator(".af-project-menu .af-project-item")
    .filter({ hasText: "mock-repo-archived" }))
    .toHaveCount(0, { timeout: 5000 });
  await page.keyboard.press("Escape");

  // Reload re-resolves the visit: the hash was preserved, so a plain reload re-runs
  // resolveRoute against #/session/<id> and re-establishes the visit.
  await page.reload();
  await expect(page.locator(".af-row-selected.af-row-archived")).toContainText(archOnly!.title!);
  await expect(page).toHaveURL(new RegExp(fragment(archOnly!.id) + "$"));

  // The visit ends cleanly when the selection moves to a live session in another
  // project. The rail is scoped to the visited repo (mock-repo-archived), so a rail
  // click on a live session elsewhere is unavailable; navigate via a hashchange,
  // which re-runs resolveRoute, switches the project, and ends the archived visit.
  await page.evaluate((hash) => { location.hash = hash; }, fragment(liveA!.id));
  await expect(page.locator(".af-term-title")).toHaveText(liveA!.title!);
  await expect(page.locator(".af-row-selected.af-row-archived")).toHaveCount(0);
});
