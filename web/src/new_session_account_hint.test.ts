// The new-session modal's submit-disable / hint agreement (#4033 regression):
// `syncSubmitState` disables Create when a retained named account pick cannot be
// verified against a resolvable agent. The hint that explains that block used to
// fire only for the load-failure sub-case (accountsFailed || programCatalog ===
// null), leaving the catalog-loaded-but-no-default sub-case unexplained — the
// account field read "Use daemon default" with the benign ambient note while
// Create stayed greyed out. These tests pin the agreement: every disable arm
// that does not clear on its own must surface a reason, and the reason must match
// the remedy (reopen for a load failure; pick a Program / re-pick for no default).
import assert from "node:assert/strict";
import test from "node:test";
import type { CreateSessionInput } from "./api.js";
import type { BackendCatalog } from "./backends.js";
import { FakeEvent, type FakeElement, installFakeDom } from "./fakedom.js";
import { newSessionModal } from "./modals.js";
import type { ProgramCatalog } from "./programs.js";
import type { AccountsResponse } from "./types.js";

const REGISTRY: AccountsResponse = {
  agents: ["claude", "codex"],
  defaults: { claude: "work", codex: "ops" },
  entries: [
    { agent: "claude", name: "personal", dir: "/accounts/personal", registration_only: false, logged_in: true },
    { agent: "claude", name: "work", dir: "/accounts/work", registration_only: false, logged_in: true },
    { agent: "codex", name: "ops", dir: "/accounts/ops", registration_only: false, logged_in: true },
  ],
};

const CATALOG_NO_DEFAULT: ProgramCatalog = {
  programs: [{ name: "claude" }, { name: "codex" }],
  default: "",
};

const CATALOG_DEFAULT_CLAUDE: ProgramCatalog = {
  programs: [{ name: "claude" }, { name: "codex" }],
  default: "claude",
};

const BACKENDS: BackendCatalog = {
  backends: [{ name: "local", label: "This machine", status: "available" }],
  default: "local",
  default_status: "available",
};

const flush = (): Promise<void> => new Promise((resolve) => setTimeout(resolve, 0));

function field(root: FakeElement, label: string): FakeElement {
  const el = root.querySelector(`[aria-label="${label}"]`);
  assert.ok(el, `no field labelled ${label}`);
  return el;
}

function accountHint(root: FakeElement): FakeElement {
  const h = root.querySelector(".af-account-hint");
  assert.ok(h, "account hint not found");
  return h;
}

function confirmBtn(root: FakeElement): FakeElement {
  // The confirm button is the af-primary in the modal footer (h() sets `type` as a
  // property, not an attribute, so [type="submit"] does not match in the fake DOM).
  const b = root.querySelector(".af-modal-foot .af-primary");
  assert.ok(b, "confirm button not found");
  return b;
}

const REPO_DEFAULT_REMEDY =
  "The picked account cannot be verified while Repo default is selected: pick a specific Program, or re-pick the account.";
const REOPEN_REMEDY = "Cannot verify the selected account. Reopen this form to try again.";

interface OpenOpts {
  registry?: AccountsResponse;
  catalog?: ProgramCatalog;
  projects?: string[];
  defaultProject?: string | null;
  loadPrograms?: (repoPath: string) => Promise<ProgramCatalog>;
  loadAccounts?: (repoPath: string) => Promise<AccountsResponse>;
}

function openModal(opts: OpenOpts = {}) {
  const { restore } = installFakeDom();
  const submitted: CreateSessionInput[] = [];
  const handle = newSessionModal(opts.projects ?? ["/repo"], opts.defaultProject ?? "/repo", {
    onSubmit: (values) => submitted.push(values),
    onCancel: () => {},
    loadBackends: () => Promise.resolve(BACKENDS),
    loadPrograms: opts.loadPrograms ?? (() => Promise.resolve(opts.catalog ?? CATALOG_NO_DEFAULT)),
    loadAccounts: opts.loadAccounts ?? (() => Promise.resolve(opts.registry ?? REGISTRY)),
    suggestName: () => Promise.resolve(""),
  });
  return { restore, root: handle.el as unknown as FakeElement, submitted };
}

test("Create is disabled with the repo-default remedy when a retained named pick cannot be verified under Repo default with no daemon default", async (t) => {
  const { restore, root } = openModal({ catalog: CATALOG_NO_DEFAULT });
  t.after(restore);
  await flush();

  // Pick a named account under a concrete Program.
  const program = field(root, "Program");
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  const account = field(root, "Account");
  account.value = "work";
  account.dispatchEvent(new FakeEvent("change"));

  // Switch Program back to Repo default in a project whose catalog reports no default.
  program.value = "";
  program.dispatchEvent(new FakeEvent("change"));

  // The account select now holds only the ambient row, but the named pick is retained
  // and unverifiable, so Create must stay disabled — and the reason must be shown.
  assert.equal(account.value, "", "the named choice is hidden, not dropped");
  assert.equal(confirmBtn(root).disabled, true, "Create must be disabled for the unverifiable retained pick");
  assert.equal(accountHint(root).textContent, REPO_DEFAULT_REMEDY,
    "the hint must name the cause and remedy, not the benign ambient note");
});

test("a retained named pick stays enabled when Repo default still resolves to an agent (daemon default present)", async (t) => {
  const { restore, root, submitted } = openModal({ catalog: CATALOG_DEFAULT_CLAUDE });
  t.after(restore);
  await flush();

  const program = field(root, "Program");
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  const account = field(root, "Account");
  account.value = "work";
  account.dispatchEvent(new FakeEvent("change"));

  program.value = "";
  program.dispatchEvent(new FakeEvent("change"));

  assert.equal(account.value, "work", "the named pick is retained across the program switch");
  assert.equal(confirmBtn(root).disabled, false, "Create stays enabled when Repo default resolves to an agent");
  assert.equal(accountHint(root).textContent, "", "no blocking reason is announced when the pick is verifiable");

  field(root, "Session title").value = "demo";
  const form = root.querySelector("form");
  assert.ok(form, "modal form not found");
  form.dispatchEvent(new FakeEvent("submit"));
  assert.equal(submitted.length, 1, "a verifiable retained pick must still create");
  assert.equal(submitted[0].account, "work");
});

test("without a named pick, Create stays enabled in a no-default project and shows only the ambient note", async (t) => {
  const { restore, root } = openModal({ catalog: CATALOG_NO_DEFAULT });
  t.after(restore);
  await flush();

  const program = field(root, "Program");
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  program.value = "";
  program.dispatchEvent(new FakeEvent("change"));

  assert.equal(confirmBtn(root).disabled, false, "no retained pick means nothing to verify, so Create is enabled");
  assert.equal(accountHint(root).textContent, "The daemon default, if any, applies.",
    "the ambient note is correct and is not displaced by a blocking reason that does not apply");
});

test("a failed program catalog keeps the Reopen-the-form message for a retained pick", async (t) => {
  // The catalog-load failure is a different remedy (reopen) from the no-default case
  // (pick a Program): the original load-failure arm must remain intact.
  const { restore, root } = openModal({
    projects: ["/repoA", "/repoB"],
    defaultProject: "/repoA",
    loadPrograms: (repoPath) => repoPath === "/repoA"
      ? Promise.resolve(CATALOG_DEFAULT_CLAUDE)
      : Promise.reject(new Error("catalog unreachable")),
    loadAccounts: () => Promise.resolve(REGISTRY),
  });
  t.after(restore);
  await flush();

  // repoA: pick work under claude (named choice now pending).
  const program = field(root, "Program");
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  const account = field(root, "Account");
  account.value = "work";
  account.dispatchEvent(new FakeEvent("change"));

  // Switch to repoB whose program catalog rejects.
  const project = field(root, "Project");
  project.value = "/repoB";
  project.dispatchEvent(new FakeEvent("change"));
  await flush();

  assert.equal(confirmBtn(root).disabled, true);
  assert.equal(accountHint(root).textContent, REOPEN_REMEDY,
    "a load failure still shows the reopen remedy, not the repo-default one");
});

test("while accounts load, the wait reason is not clobbered by the repo-default remedy even with Program on Repo default", async (t) => {
  // The catalog loaded with no default and Program is on Repo default, but accounts
  // are still pending: the disable is transient (loading) and the hint must keep the
  // wait message, not jump to the repo-default remedy. Once accounts land, the
  // unverifiable-pick state is genuine and the remedy fires.
  let resolveAccountsB: (r: AccountsResponse) => void = () => {};
  const { restore, root } = openModal({
    projects: ["/repoA", "/repoB"],
    defaultProject: "/repoA",
    loadPrograms: (repoPath) => Promise.resolve(repoPath === "/repoA" ? CATALOG_DEFAULT_CLAUDE : CATALOG_NO_DEFAULT),
    loadAccounts: (repoPath) => repoPath === "/repoA"
      ? Promise.resolve(REGISTRY)
      : new Promise<AccountsResponse>((res) => { resolveAccountsB = res; }),
  });
  t.after(restore);
  await flush();

  const program = field(root, "Program");
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  const account = field(root, "Account");
  account.value = "work";
  account.dispatchEvent(new FakeEvent("change"));

  // Switch to repoB (no default); programs resolve fast, accounts stay pending.
  const project = field(root, "Project");
  project.value = "/repoB";
  project.dispatchEvent(new FakeEvent("change"));
  await flush();

  // Drive Program onto Repo default while accounts are still loading.
  program.value = "";
  program.dispatchEvent(new FakeEvent("change"));

  assert.equal(confirmBtn(root).disabled, true);
  assert.equal(accountHint(root).textContent, "Wait for the account policy to load.",
    "the loading wait reason wins over the repo-default remedy while accounts are still pending");

  // Once accounts land, the unverifiable retained pick is a real, persistent block.
  resolveAccountsB(REGISTRY);
  await flush();
  assert.equal(confirmBtn(root).disabled, true);
  assert.equal(accountHint(root).textContent, REPO_DEFAULT_REMEDY);
});

test("picking a concrete Program again lifts the block after the no-default disable", async (t) => {
  // The remedy the hint names must actually work.
  const { restore, root, submitted } = openModal({ catalog: CATALOG_NO_DEFAULT });
  t.after(restore);
  await flush();

  const program = field(root, "Program");
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  const account = field(root, "Account");
  account.value = "work";
  account.dispatchEvent(new FakeEvent("change"));
  program.value = "";
  program.dispatchEvent(new FakeEvent("change"));
  assert.equal(confirmBtn(root).disabled, true);

  // Re-pick a concrete Program: the retained named account is verifiable again.
  program.value = "claude";
  program.dispatchEvent(new FakeEvent("change"));
  assert.equal(confirmBtn(root).disabled, false, "picking a concrete Program lifts the no-default block");
  assert.equal(account.value, "work", "the retained pick is restored to the field");

  field(root, "Session title").value = "demo";
  const form = root.querySelector("form");
  assert.ok(form, "modal form not found");
  form.dispatchEvent(new FakeEvent("submit"));
  assert.equal(submitted.length, 1);
  assert.equal(submitted[0].account, "work");
});
