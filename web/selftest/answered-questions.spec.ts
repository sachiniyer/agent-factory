import { test, expect, type APIRequestContext, type Page } from "@playwright/test";
import { quietSession } from "./quiet-session";
import { openAfterInitialResync } from "./initial-resync";

// The answered-questions list (#8448 follow-up, #8666, #8793) in a real browser against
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
//   - nothing sits between the session header and its terminal at rest: the
//     history opens only from the top bar's "Answered questions (N)" button;
//   - pressed, the list opens OVER the terminal (which keeps its size), shows
//     each question, its answer and who answered, newest first, and scrolls
//     inside its cap; pressing again or Esc closes it;
//   - a session with no history has no button;
//   - Esc closes it with the focus in the terminal too, and a question that
//     arrives while it is open closes it so its card shows;
//   - selecting the other session never shows the first one's list or button,
//     not even for one frame (a MutationObserver watches the switch), and the
//     list is closed when the first session is selected again.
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

test("a session's answered questions: a top-bar button opens them over the terminal, and never on another session", async ({ page, request }, info) => {
  await page.setViewportSize({ width: 1280, height: 720 });
  const askerID = await asker.id(request);
  const emptyID = await empty.id(request);
  const session = await row(request, askerID);
  for (let n = 1; n <= COUNT; n++) await askAndAnswer(request, session, n);

  // A session with no history has no button and no panel.
  await openAfterInitialResync(page, () => empty.open(page, emptyID));
  await expect(page.locator(".af-term-answered")).toBeHidden();
  await expect(page.locator(".af-questions")).toHaveCount(0);

  await openAfterInitialResync(page, () => asker.open(page, askerID));
  const button = page.locator(".af-term-answered");
  await expect(button).toBeVisible();
  await expect(button).toHaveAttribute("aria-label", `Answered questions (${COUNT})`);
  await expect(button).toHaveAttribute("title", `Answered questions (${COUNT})`);
  // At rest nothing sits between the header and the terminal.
  await expect(page.locator(".af-questions")).toHaveCount(0);
  const list = page.locator(".af-answered-menu");
  await expect(list).toBeHidden();
  const termBefore = await page.locator(".af-term-host").boundingBox();

  await button.click();
  await expect(list).toBeVisible();
  await expect(list.locator(".af-answered-heading")).toHaveText(`Answered questions (${COUNT})`);
  const entries = list.locator(".af-answered-entry");
  await expect(entries).toHaveCount(COUNT);
  // Newest first, each with its question, its answer and who answered.
  const first = entries.first();
  await expect(first.locator(".af-question-text")).toHaveText(`History question ${COUNT}?`);
  await expect(first.locator(".af-answered-answer")).toHaveText(COUNT % 2 === 0 ? "Postgres" : "SQLite");
  await expect(first.locator(".af-question-from")).toContainText("Answered by human");
  await expect(entries.last().locator(".af-question-text")).toHaveText("History question 1?");

  // It opens over the terminal: the terminal keeps its box, and the list
  // scrolls inside its own cap.
  const termOpen = await page.locator(".af-term-host").boundingBox();
  expect(termOpen, "the terminal host is laid out").not.toBeNull();
  expect(termOpen!.y, "the terminal is not pushed down").toBe(termBefore!.y);
  expect(termOpen!.height, "the terminal is not resized").toBe(termBefore!.height);
  const fit = await list.evaluate((el) => ({ scroll: el.scrollHeight, client: el.clientHeight }));
  expect(fit.scroll, "the history overflows the list").toBeGreaterThan(fit.client);
  expect(fit.client, "the list keeps to its cap").toBeLessThanOrEqual(Math.ceil(720 * 0.7) + 1);
  await page.screenshot({ path: info.outputPath("answered-questions.png") });

  // Pressing again closes it, and so does Esc.
  await button.click();
  await expect(list).toBeHidden();
  await button.click();
  await expect(list).toBeVisible();
  await page.keyboard.press("Escape");
  await expect(list).toBeHidden();
  // Esc closes it wherever the focus is — here inside the terminal, as after a
  // click in WebKit, which does not focus the button — and the terminal keeps
  // the focus (the key never reaches it).
  await button.click();
  await expect(list).toBeVisible();
  const terminal = page.locator(".af-pane-host .xterm-helper-textarea").first();
  await terminal.focus();
  await page.keyboard.press("Escape");
  await expect(list).toBeHidden();
  await expect(terminal).toBeFocused();

  // Open it, then switch in-app to the empty session. Record, for every DOM
  // change during the switch, whether the button or an open list existed while
  // the header named the empty session: it must never happen, not even for one
  // frame.
  await button.click();
  await expect(list).toBeVisible();
  await page.evaluate((emptyTitle) => {
    const w = window as unknown as { __afLeak: boolean; __afObs: MutationObserver };
    w.__afLeak = false;
    const shown = (sel: string) => {
      const el = document.querySelector<HTMLElement>(sel);
      return !!el && el.offsetParent !== null;
    };
    const check = () => {
      const title = document.querySelector(".af-term-title")?.textContent ?? "";
      if (title === emptyTitle && (shown(".af-term-answered") || shown(".af-answered-menu"))) w.__afLeak = true;
    };
    w.__afObs = new MutationObserver(check);
    w.__afObs.observe(document.body, { subtree: true, childList: true, characterData: true, attributes: true });
  }, empty.name);
  await (await railRow(page, empty.name)).locator(".af-row-title").click();
  await expect(page.locator(".af-term-title")).toHaveText(empty.name);
  // Long enough for the selection's own read and one more settle; the 15 s poll
  // is covered by the observer staying armed until the assertion below.
  await page.waitForTimeout(2_000);
  await expect(page.locator(".af-term-answered")).toBeHidden();
  expect(await page.evaluate(() => (window as unknown as { __afLeak: boolean }).__afLeak), "the first session's history never shows on the other session").toBe(false);
  await page.screenshot({ path: info.outputPath("answered-questions-other-session.png") });

  // And back: the button returns for its own session, with the list closed.
  await (await railRow(page, asker.name)).locator(".af-row-title").click();
  await expect(page.locator(".af-term-title")).toHaveText(asker.name);
  await expect(button).toHaveAttribute("aria-label", `Answered questions (${COUNT})`);
  await expect(list).toBeHidden();

  // A question that arrives while the list is open closes it, so its card is
  // not hidden under the list.
  await button.click();
  await expect(list).toBeVisible();
  const asked = await (
    await request.post("/v1/AskQuestion", {
      data: { session_id: session.id, question: "One more question?", options: [{ label: "Yes" }, { label: "No" }] },
    })
  ).json();
  expect(asked.error, "the new question is stored").toBeFalsy();
  await expect(page.locator(".af-question").filter({ hasText: "One more question?" })).toBeVisible();
  await expect(list).toBeHidden();
});
