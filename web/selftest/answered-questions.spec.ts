import { test, expect, type APIRequestContext, type Page } from "@playwright/test";
import { quietSession } from "./quiet-session";
import { openAfterInitialResync } from "./initial-resync";

// The answered-questions list (#8448 follow-up, #8666) in a real browser against
// the REAL daemon the harness boots. One session asks the human several
// questions over the same AskQuestion route `af ask` calls, claiming its own
// session id; the spec answers each as the human (no session id, scoped by the
// project), exactly as the web's own answer card does. A second session never
// asks anything.
//
// Both run on quiet sessions: asking the human raises "needs you", and on the
// shared `cat` sessions a stray pane echo could clear that request mid-spec — it
// does not matter to the list, but it would churn the rail this spec clicks.
//
// What is pinned:
//   - the list is collapsed at first and reads "Answered questions (N)";
//     opened, it shows each question, its answer and who answered, newest first;
//   - with more entries than fit, the panel scrolls (its 45vh cap) and the
//     terminal below it stays visible;
//   - a session with no history shows no panel at all;
//   - selecting the other session never shows the first one's list, not even
//     for one frame (a MutationObserver watches the switch).
const asker = quietSession("probe-quiet-answered");
const empty = quietSession("probe-quiet-answered-empty");

const COUNT = 12;

interface Row {
  id: string;
  title: string;
  worktree?: { repo_path?: string };
}

async function row(request: APIRequestContext, id: string): Promise<Row> {
  const snapshot = await (await request.post("/v1/Snapshot", { data: {} })).json();
  const s = snapshot.data.instances.find((r: Row) => r.id === id);
  expect(s?.worktree?.repo_path, "the session row carries its project root").toBeTruthy();
  return s as Row;
}

async function askAndAnswer(request: APIRequestContext, session: Row, n: number) {
  const asked = await (
    await request.post("/v1/AskQuestion", {
      data: {
        session_id: session.id,
        question: `History question ${n}?`,
        header: `Q${n}`,
        options: [{ label: "Postgres" }, { label: "SQLite" }],
        allow_other: true,
      },
    })
  ).json();
  expect(asked.error, `question ${n} is stored`).toBeFalsy();
  const choice = n % 2 === 0 ? "Postgres" : "SQLite";
  const answered = await (
    await request.post("/v1/AnswerQuestion", {
      data: { repo_path: session.worktree!.repo_path, id: asked.data.id, choices: [choice] },
    })
  ).json();
  expect(answered.error, `question ${n} is answered by the human`).toBeFalsy();
}

async function railRow(page: Page, title: string) {
  return page.locator(".af-row").filter({ has: page.locator(".af-row-title", { hasText: new RegExp(`^${title}$`) }) });
}

test("a session's answered questions: collapsed, newest first, scrollable, and never shown on another session", async ({ page, request }, info) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  const askerID = await asker.id(request);
  const emptyID = await empty.id(request);
  const session = await row(request, askerID);
  for (let n = 1; n <= COUNT; n++) await askAndAnswer(request, session, n);

  // A session with no history shows no panel at all.
  await openAfterInitialResync(page, () => empty.open(page, emptyID));
  await expect(page.locator(".af-answered")).toHaveCount(0);
  await expect(page.locator(".af-questions")).toHaveCount(0);

  await openAfterInitialResync(page, () => asker.open(page, askerID));
  const list = page.locator(".af-answered");
  await expect(list).toHaveCount(1);
  const summary = list.locator(".af-answered-summary");
  await expect(summary).toHaveText(`Answered questions (${COUNT})`);
  // Collapsed at first: the entries are in a closed <details>, so not visible.
  await expect(list).not.toHaveAttribute("open", "");
  await expect(list.locator(".af-answered-entry").first()).toBeHidden();

  await summary.click();
  await expect(list).toHaveAttribute("open", "");
  const entries = list.locator(".af-answered-entry");
  await expect(entries).toHaveCount(COUNT);
  // Newest first, each with its question, its answer and who answered.
  const first = entries.first();
  await expect(first.locator(".af-question-text")).toHaveText(`History question ${COUNT}?`);
  await expect(first.locator(".af-answered-answer")).toHaveText(COUNT % 2 === 0 ? "Postgres" : "SQLite");
  await expect(first.locator(".af-question-from")).toContainText("Answered by human");
  await expect(entries.last().locator(".af-question-text")).toHaveText("History question 1?");

  // More than fits: the panel scrolls inside its cap, and the terminal is still
  // on screen below it with real height.
  const panel = page.locator(".af-questions");
  const fit = await panel.evaluate((el) => ({ scroll: el.scrollHeight, client: el.clientHeight, bottom: el.getBoundingClientRect().bottom }));
  expect(fit.scroll, "the history overflows the panel").toBeGreaterThan(fit.client);
  expect(fit.client, "the panel keeps to its 45vh cap").toBeLessThanOrEqual(Math.ceil(720 * 0.45) + 1);
  const term = await page.locator(".af-term-host").boundingBox();
  expect(term, "the terminal host is laid out").not.toBeNull();
  expect(term!.height, "the terminal keeps real height under the panel").toBeGreaterThan(100);
  expect(term!.y, "the terminal sits below the panel").toBeGreaterThanOrEqual(fit.bottom - 1);
  await expect(page.locator(".af-term-host")).toBeVisible();
  await page.screenshot({ path: info.outputPath("answered-questions.png") });

  // Switch in-app to the empty session. Record, for every DOM change during the
  // switch, whether an answered list existed while the header named the empty
  // session: it must never happen, not even for one frame.
  await page.evaluate((emptyTitle) => {
    const w = window as unknown as { __afLeak: boolean; __afObs: MutationObserver };
    w.__afLeak = false;
    const check = () => {
      const title = document.querySelector(".af-term-title")?.textContent ?? "";
      if (title === emptyTitle && document.querySelector(".af-answered")) w.__afLeak = true;
    };
    w.__afObs = new MutationObserver(check);
    w.__afObs.observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true });
  }, empty.name);
  await (await railRow(page, empty.name)).locator(".af-row-title").click();
  await expect(page.locator(".af-term-title")).toHaveText(empty.name);
  // Long enough for the selection's own read and one more settle; the 15 s poll
  // is covered by the observer staying armed until the assertion below.
  await page.waitForTimeout(2_000);
  await expect(page.locator(".af-answered")).toHaveCount(0);
  expect(await page.evaluate(() => (window as unknown as { __afLeak: boolean }).__afLeak), "the first session's list never shows on the other session").toBe(false);
  await page.screenshot({ path: info.outputPath("answered-questions-other-session.png") });

  // And back: the history returns for its own session.
  await (await railRow(page, asker.name)).locator(".af-row-title").click();
  await expect(page.locator(".af-term-title")).toHaveText(asker.name);
  await expect(page.locator(".af-answered-summary")).toHaveText(`Answered questions (${COUNT})`);
});
