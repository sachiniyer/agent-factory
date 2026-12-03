// Manual-smoke scenario (#4033 regression), automated against the real built bundle
// served by the daemon in the web-selftest container: a named account picked under a
// concrete Program, then Program switched back to "Repo default" in a repo whose
// program catalog reports no default. Pins that Create is disabled WITH the explanatory
// hint (role="status"), and that re-picking a concrete Program lifts the block and
// restores the retained pick to the field + the wire.
import { test, expect, type Page, type Locator } from "@playwright/test";

const NO_DEFAULT_CATALOG = { programs: [{ name: "claude" }, { name: "codex" }], default: "" };
const WITH_DEFAULT_CATALOG = { programs: [{ name: "claude" }, { name: "codex" }], default: "claude" };
const REGISTRY = {
  agents: ["claude", "codex"],
  defaults: { claude: "work", codex: "ops" },
  entries: [
    { agent: "claude", name: "work", dir: "/accounts/work", registration_only: false, logged_in: true },
    { agent: "claude", name: "personal", dir: "/accounts/personal", registration_only: false, logged_in: true },
    { agent: "codex", name: "ops", dir: "/accounts/ops", registration_only: false, logged_in: true },
  ],
};

const REPO_DEFAULT_REMEDY =
  "The picked account cannot be verified while Repo default is selected: pick a specific Program, or re-pick the account.";

async function openNewSession(page: Page): Promise<Locator> {
  await page.goto("/");
  await page.locator(".af-rail-new").click();
  return page.getByRole("dialog");
}

// Program lives inside the defaults <details>, which starts closed: open it once and
// keep it observable, so selectOption never waits on a hidden select.
async function ensureDefaultsOpen(modal: Locator): Promise<void> {
  const details = modal.locator(".af-defaults");
  if (await details.getAttribute("open") === null) {
    await modal.locator(".af-defaults summary").click();
  }
  await expect(details).toHaveAttribute("open", "");
}

async function programOf(modal: Locator): Promise<Locator> {
  await ensureDefaultsOpen(modal);
  const program = modal.getByLabel("Program", { exact: true });
  await expect(program).toBeVisible();
  return program;
}

async function accountOf(modal: Locator): Promise<Locator> {
  // The account block lives in the open defaults OR (when a hint forces it) in the
  // account slot below, so reveal it either way.
  const account = modal.getByLabel("Account", { exact: true });
  if (!await account.isVisible()) await modal.locator(".af-defaults summary").click();
  await expect(account).toBeVisible();
  return account;
}

test("a retained named pick under Repo default with no daemon default disables Create and shows the remedy, then lifts on re-pick", async ({ page }) => {
  await page.route("**/v1/ListPrograms", route => route.fulfill({ json: { data: NO_DEFAULT_CATALOG, error: null } }));
  await page.route("**/v1/ListAccounts", route => route.fulfill({ json: { data: REGISTRY, error: null } }));
  await page.route("**/v1/CreateSession", route => route.fulfill({ json: { data: null, error: { message: "captured" } } }));

  const modal = await openNewSession(page);
  const program = await programOf(modal);
  const account = await accountOf(modal);

  // Pick a named account under a concrete Program.
  await program.selectOption("claude");
  await account.selectOption("work");
  await expect(account).toHaveValue("work");

  // Switch Program back to Repo default (""), the no-default catalog.
  await program.selectOption("");
  await expect(account).toHaveValue("");
  await expect(account.locator("option")).toHaveCount(1);
  // Create is disabled, and the account hint names the cause + remedy (not the benign note).
  const create = modal.getByRole("button", { name: "Create", exact: true });
  await expect(create).toBeDisabled();
  await expect(modal.locator(".af-account-hint")).toHaveText(REPO_DEFAULT_REMEDY);

  // Re-pick a concrete Program: the retained named account is verifiable again.
  await program.selectOption("claude");
  await expect(create).toBeEnabled();
  await expect(account).toHaveValue("work");
  await expect(modal.locator(".af-account-hint")).toHaveText("");

  // Submit reaches CreateSession with the retained account on the wire.
  await modal.getByLabel("Session title", { exact: true }).fill("hint-repro-probe");
  const request = page.waitForRequest("**/v1/CreateSession");
  await create.click();
  expect((await request).postDataJSON().account).toBe("work");
});

test("a retained named pick stays enabled when Repo default resolves to an agent (daemon default present)", async ({ page }) => {
  await page.route("**/v1/ListPrograms", route => route.fulfill({ json: { data: WITH_DEFAULT_CATALOG, error: null } }));
  await page.route("**/v1/ListAccounts", route => route.fulfill({ json: { data: REGISTRY, error: null } }));

  const modal = await openNewSession(page);
  const program = await programOf(modal);
  const account = await accountOf(modal);
  await program.selectOption("claude");
  await account.selectOption("work");
  await program.selectOption("");

  const create = modal.getByRole("button", { name: "Create", exact: true });
  await expect(create).toBeEnabled();
  await expect(account).toHaveValue("work");
  await expect(modal.locator(".af-account-hint")).toHaveText("");
});
