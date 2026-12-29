import { test, expect } from "@playwright/test";

for (const outcome of ["refused", "success", "warning", "failed-snapshot"]) {
  test(`restore fence: ${outcome} after disconnect`, async ({ page, request }) => {
    const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
    const session = snapshot.data.instances.find((s: { title: string }) =>
      s.title === (process.env.AF_WEB_SESSION_WEB_SHELVED ?? "probe-shelved"));
    expect(session?.id).toBeTruthy();
    session.backend_type = "local";
    await page.routeWebSocket("**/v1/events*", () => {});
    let snapshots = 0;
    let failSnapshot = false;
    await page.route("**/v1/Snapshot", route => {
      snapshots++;
      return failSnapshot ? route.abort("connectionfailed") : route.fulfill({ json: { data: { instances: [session] } } });
    });
    let release!: () => void;
    const pending = new Promise<void>(resolve => { release = resolve; });
    let restores = 0;
    await page.route("**/v1/RestoreSession", async route => {
      restores++;
      await pending;
      await route.fulfill({ json: outcome === "refused"
        ? { data: null, error: { message: "old connection restore refused", daemon_rejected: true } }
        : { data: outcome === "warning" ? { warning: "old connection restore warning" } : {} } });
    });
    await page.goto(`/#/session/${encodeURIComponent(session.id)}`);
    const row = page.locator(".af-row-selected");
    await row.getByRole("button", { name: `Actions for ${session.title}`, exact: true }).click();
    await row.getByRole("button", { name: `Restore session “${session.title}”`, exact: true }).click();
    await expect.poll(() => restores).toBe(1);
    await page.keyboard.press("Escape");
    if (outcome !== "failed-snapshot") {
      // Reconnect with the SAME tokenless credential: token equality is insufficient.
      // Log out lives in the Configuration view, a lazy chunk (#8901): open it first.
      // Reconnecting lands on Sessions again.
      await page.locator('.af-viewtab[data-view="config"]').click();
      await page.locator(".af-config-disconnect").click();
      await expect(page.locator(".af-login")).toBeVisible();
      await page.locator(".af-login button.af-primary").click();
      await expect(page.locator(".af-app")).toBeVisible();
      await expect(page.locator(".af-login")).toBeHidden();
      // Exclude the new connection's own scheduled Snapshot from completion effects.
      await expect(page.locator("#app")).toHaveAttribute("data-af-resync-settled", "");
    } else {
      failSnapshot = true;
    }
    const before = snapshots;
    const completed = page.waitForResponse("**/v1/RestoreSession");
    release();
    await completed;
    // Allow the 150ms resync debounce to fire, including stale completion side effects.
    await page.waitForTimeout(400);
    await expect(page.getByRole("dialog")).toBeHidden();
    await expect(page.getByText(/old connection restore/)).toBeHidden();
    if (outcome === "failed-snapshot") {
      expect(snapshots).toBeGreaterThan(before);
      await row.getByRole("button", { name: `Actions for ${session.title}`, exact: true }).click();
      const restore = row.getByRole("button", { name: `Restore session “${session.title}”`, exact: true });
      await expect(restore).toBeDisabled();
      await restore.evaluate((button: HTMLButtonElement) => button.click());
      expect(restores).toBe(1);
      await expect(page.getByRole("dialog")).toBeHidden();
    } else {
      await expect.poll(() => snapshots).toBeGreaterThan(before);
    }
  });
}

for (const outcome of ["committed", "uncertain", "lost", "dead", "relost", "sandbox"]) {
  test(`restore fence handles ${outcome} after the follow-up Snapshot`, async ({ page, request }) => {
    const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
    const session = snapshot.data.instances.find((s: { title: string }) =>
      s.title === (process.env.AF_WEB_SESSION_WEB_SHELVED ?? "probe-shelved"));
    expect(session?.id).toBeTruthy();
    session.backend_type = outcome === "sandbox" ? "docker" : "local";
    if (outcome === "lost" || outcome === "dead" || outcome === "relost") {
      session.liveness = outcome === "dead" ? 4 : 3;
      session.status = outcome === "dead" ? 4 : 5;
    }
    await page.routeWebSocket("**/v1/events*", () => {});
    let failSnapshot = false;
    let snapshots = 0;
    await page.route("**/v1/Snapshot", route => {
      snapshots++;
      return failSnapshot ? route.abort("connectionfailed") : route.fulfill({ json: { data: { instances: [session] } } });
    });
    let release!: () => void;
    const pending = new Promise<void>(resolve => { release = resolve; });
    let restores = 0;
    await page.route("**/v1/RestoreSession", async route => {
      restores++;
      await pending;
      if (outcome === "uncertain") return route.abort("connectionfailed");
      await route.fulfill({ json: { data: outcome === "committed" ? { warning: "restore completed with warning" } : {} } });
    });
    await page.goto(`/#/session/${encodeURIComponent(session.id)}`);
    await expect(page.locator("#app")).toHaveAttribute("data-af-resync-settled", "");
    const row = page.locator(".af-row-selected");
    const actions = row.getByRole("button", { name: `Actions for ${session.title}`, exact: true });
    const restore = row.getByRole("button", { name: `Restore session “${session.title}”`, exact: true });
    await actions.click();
    await restore.click();
    if (outcome === "sandbox") {
      expect(restores).toBe(0);
      await page.getByRole("dialog").getByRole("button", { name: "Restore", exact: true }).click();
    }
    await expect.poll(() => restores).toBe(1);
    await page.keyboard.press("Escape");
    failSnapshot = outcome !== "relost" && outcome !== "sandbox";
    const before = snapshots;
    release();
    await expect.poll(() => snapshots).toBeGreaterThan(before);
    if (outcome === "committed") await expect(page.getByText("Operation completed", { exact: true })).toBeVisible();
    if (outcome === "uncertain") await expect(page.getByText("Outcome not confirmed", { exact: true })).toBeVisible();
    await expect(page.getByRole("dialog")).toBeHidden();
    await actions.click();
    if (outcome === "relost" || outcome === "sandbox") {
      await expect(restore).toBeEnabled();
      expect(restores).toBe(1);
      return;
    }
    await expect(restore).toBeDisabled();
    await restore.evaluate((button: HTMLButtonElement) => button.click());
    expect(restores).toBe(1);
    await expect(page.getByRole("dialog")).toBeHidden();
  });
}

for (const surface of ["rail", "header", "header-pointer"]) {
test(`immediate restore ${surface} owns keyboard focus through progress, retry, and cancel`, async ({ page, request }) => {
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const session = snapshot.data.instances.find((s: { title: string }) =>
    s.title === (process.env.AF_WEB_SESSION_WEB_SHELVED ?? "probe-shelved"));
  expect(session?.id).toBeTruthy();
  session.backend_type = "local";
  await page.routeWebSocket("**/v1/events*", () => {});
  await page.route("**/v1/Snapshot", route => route.fulfill({ json: { data: { instances: [session] } } }));
  let release!: () => void;
  const pending = new Promise<void>(resolve => { release = resolve; });
  await page.route("**/v1/RestoreSession", async route => {
    await pending;
    await route.fulfill({ json: { error: { message: "restore refused for focus test", daemon_rejected: true } } });
  });
  await page.goto(`/#/session/${encodeURIComponent(session.id)}`);
  let actions = page.locator(".af-row-selected").getByRole("button", { name: `Actions for ${session.title}`, exact: true });
  if (surface.startsWith("header")) {
    await page.locator(".af-rail-filter").click();
    await page.locator('.af-filter-item[data-kind="archived"]').click();
    await page.locator(".af-rail-title").click();
    await expect(page.locator(".af-row-selected")).toHaveCount(0);
    await page.getByRole("button", { name: "More session actions", exact: true }).click();
    actions = page.locator(".af-term-actions").getByRole("button", { name: `Restore session “${session.title}”`, exact: true });
    await actions.focus();
  } else {
    await actions.focus();
    await page.keyboard.press("Enter");
    await page.keyboard.press("Tab");
  }
  await expect(page.getByRole("button", { name: `Restore session “${session.title}”`, exact: true })).toBeFocused();
  await page.keyboard.press("Enter");
  const dialog = page.getByRole("dialog");
  await expect(dialog).toBeFocused();
  await expect(dialog).toHaveAttribute("aria-busy", "true");
  await expect(dialog.getByRole("status")).toContainText("Restoring");
  await page.keyboard.press("Tab");
  await expect(dialog).toBeFocused();
  release();
  await expect(dialog.getByRole("button", { name: "Retry restore", exact: true })).toBeFocused();
  await expect(dialog).toHaveAttribute("aria-busy", "false");
  await expect(dialog).toContainText("restore refused for focus test");
  if (surface === "header") {
    await page.keyboard.press("Shift+Tab");
    await expect(dialog.getByRole("button", { name: "Cancel", exact: true })).toBeFocused();
    await page.keyboard.press("Enter");
  } else {
    await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  }
  await expect(dialog).toBeHidden();
  await expect(surface === "header-pointer"
    ? page.getByRole("button", { name: "More session actions", exact: true }) : actions).toBeFocused();
});

}
