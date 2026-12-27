import { test, expect, type APIRequestContext } from "@playwright/test";
import { quietSession } from "./quiet-session";
import { openAfterInitialResync } from "./initial-resync";

// The read-only "Mail from agents" list (#8235) in a real browser against the
// REAL daemon the harness boots. One quiet session mails the human over the
// same routes `af mail send` and `af mail done|failed` call, claiming its own
// session id (the harness created it from outside any session, so it reports
// to human). Every message is invented.
//
// What is pinned:
//   - the list opens from the top bar's button, newest first, with sender,
//     type and subject; a failed the agent sent itself shows;
//   - a row opens to its body, as text — markup in a body stays text;
//   - opening it marks nothing handled (an unhandled ListMail still has it all);
//   - Esc closes it and returns the focus to the button;
//   - at phone width the button gives way to the title, and the More menu's
//     entry opens the same list; Esc then focuses More.
const sender = quietSession("probe-quiet-mail");

interface Row {
  id: string;
  worktree?: { repo_path?: string };
}

async function row(request: APIRequestContext, id: string): Promise<Row> {
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const s = snapshot.data.instances.find((r: Row) => r.id === id);
  expect(s?.worktree?.repo_path, "the session row carries its project root").toBeTruthy();
  return s as Row;
}

async function post(request: APIRequestContext, path: string, data: unknown) {
  const got = await (await request.post(path, { data })).json();
  expect(got.error, `${path} succeeds`).toBeFalsy();
  return got.data;
}

async function unhandled(request: APIRequestContext, repoPath: string): Promise<number> {
  const got = await post(request, "/v1/ListMail", { repo_path: repoPath, unhandled: true });
  return (got.messages ?? []).length;
}

test("mail from agents: a top-bar button opens a read-only list, newest first, on desktop and phone", async ({ page, request }, info) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  const id = await sender.id(request);
  const session = await row(request, id);
  const repoPath = session.worktree!.repo_path!;

  await post(request, "/v1/SendMail", { session_id: id, to: "human", type: "status", subject: "Migrating the billing tables", body: "Step 2 of 4: copying invoices." });
  await post(request, "/v1/SendMail", { session_id: id, to: "human", type: "message", subject: "A note on the schema", body: "<b>bold?</b> <img src=x onerror=alert(1)>\nSecond line." });
  await post(request, "/v1/FinishDispatch", { session_id: id, type: "failed", summary: "The integration tests need a Postgres I cannot start." });
  const before = await unhandled(request, repoPath);
  expect(before, "the mail is stored, unhandled").toBeGreaterThanOrEqual(3);

  await openAfterInitialResync(page, () => sender.open(page, id));
  const button = page.locator(".af-term-mail");
  const list = page.locator(".af-mail-menu");
  await expect(button).toBeVisible();
  await expect(button).toHaveAttribute("aria-label", "Mail from agents");
  await expect(list).toBeHidden();

  await button.click();
  await expect(list).toBeVisible();
  await expect(list.locator(".af-mail-heading")).toHaveText("Mail from agents");
  const rows = list.locator(".af-mail-item").filter({ has: page.locator(".af-mail-meta", { hasText: sender.name }) });
  await expect(rows).toHaveCount(3);
  await expect(rows.nth(0).locator(".af-mail-meta")).toContainText(`${sender.name} · failed · `);
  await expect(rows.nth(0).locator(".af-mail-subject")).toHaveText("The integration tests need a Postgres I cannot start.");
  await expect(rows.nth(1).locator(".af-mail-subject")).toHaveText("A note on the schema");
  await expect(rows.nth(2).locator(".af-mail-meta")).toContainText(" · status · ");

  // A row opens to its body; markup in it stays text.
  await rows.nth(1).locator("summary").click();
  await expect(rows.nth(1).locator(".af-mail-body")).toHaveText("<b>bold?</b> <img src=x onerror=alert(1)>\nSecond line.");
  await expect(list.locator("img, b")).toHaveCount(0);
  await page.screenshot({ path: info.outputPath("mail-list-desktop.png") });

  expect(await unhandled(request, repoPath), "opening the list marks nothing handled").toBe(before);

  // Esc closes it, and the focus is back on the button.
  await page.keyboard.press("Escape");
  await expect(list).toBeHidden();
  await expect(button).toBeFocused();

  // A phone width: the button gives its room to the session title, and the
  // list opens from the app bar's More menu instead.
  await page.setViewportSize({ width: 320, height: 700 });
  await expect(button).toBeHidden();
  const title = await page.locator(".af-appbar .af-term-title").boundingBox();
  expect(title?.width ?? 0, "the session title keeps its room").toBeGreaterThan(0);
  await page.setViewportSize({ width: 390, height: 844 });
  const more = page.locator(".af-appbar-more");
  await more.click();
  await page.locator(".af-appbar-tools").getByRole("button", { name: "Mail from agents", exact: true }).click();
  await expect(list).toBeVisible();
  await expect(rows).toHaveCount(3);
  const box = await list.boundingBox();
  expect(box, "the list is laid out").not.toBeNull();
  expect(box!.x, "the list starts on screen").toBeGreaterThanOrEqual(0);
  expect(box!.x + box!.width, "the list ends on screen").toBeLessThanOrEqual(390);
  await page.screenshot({ path: info.outputPath("mail-list-phone.png") });
  await page.keyboard.press("Escape");
  await expect(list).toBeHidden();
  await expect(more, "the focus returns to a control that is shown").toBeFocused();
});
