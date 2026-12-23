// Tests for the write-side lifecycle callers (#1592 Phase 5 follow-up): they must
// send the session's STABLE id as the primary lookup key, not just the title. The
// daemon resolves the action target by id first, so a cross-repo duplicate title
// can't make a web kill/archive hit the wrong session. These pin the id in
// the request body without a daemon (fetch is stubbed).

import { test, afterEach } from "node:test";
import assert from "node:assert/strict";

import {
  ApiError,
  archiveSession,
  closeTab,
  createSession,
  type CreateSessionInput,
  createTab,
  errorText,
  fetchArchivedPage,
  fetchSessionSnapshot,
  fetchSessionsById,
  fetchSnapshot,
  fetchEditorPortOrigin,
  fetchPreviewOrigin,
  handoffSession,
  isMutationCommittedError,
  isMutationOutcomeUncertain,
  isProjectReboundError,
  PROJECT_REBOUND_ERROR_CODE,
  killSession,
  listBackends,
  listDirectory,
  listPrograms,
  listProjects,
  probeWebTab,
  reapConfigAssistant,
  registerProject,
  registerProjectURL,
  looksLikeGitURL,
  rebindProject,
  removeTask,
  renameTab,
  reorderTab,
  restoreSession,
  resumeFromLimit,
  spawnConfigAssistant,
  suggestSessionName,
  triggerTask,
  updateTask,
} from "./api.js";
import type { TaskData } from "./types.js";

interface Captured {
  url: string;
  body: Record<string, unknown>;
  auth: string | undefined;
  /** The X-AF-Client-Version header value (undefined if never set), captured so the
   *  tolerant-decode opt-in can be pinned — see the "marks every request" tests. */
  clientVersion: string | undefined;
  calls: number;
}

// Stubs global.fetch, capturing the last request (and a call count) and returning a
// 200 {data,error} envelope. Returns the capture box the test asserts against.
function stubFetch(): Captured {
  const cap: Captured = { url: "", body: {}, auth: undefined, clientVersion: undefined, calls: 0 };
  (globalThis as { fetch: unknown }).fetch = async (url: string, init: RequestInit): Promise<Response> => {
    cap.calls += 1;
    cap.url = url;
    cap.body = JSON.parse(String(init.body));
    const h = init.headers as Record<string, string>;
    cap.auth = h.Authorization;
    cap.clientVersion = h["X-AF-Client-Version"];
    return {
      ok: true,
      status: 200,
      statusText: "OK",
      json: async () => ({
        data: {
          ok: true,
          name: "shell",
          to_account: typeof cap.body.account === "string" ? cap.body.account.trim() : undefined,
        },
        error: null,
      }),
    } as unknown as Response;
  };
  return cap;
}

afterEach(() => {
  delete (globalThis as { fetch?: unknown }).fetch;
});

// --- X-AF-Client-Version: opts the browser into the daemon's tolerant decode -------
//
// The daemon decodes a header-less body with DisallowUnknownFields and rejects an
// additive field it does not declare (`unknown field "<name>"`, #1273), so without
// this header a newer SPA against an older daemon fails on every Snapshot that carries
// `lazy_archive`/`statuses`/`ids` — the additive fallback the rest of this file's
// comments presuppose. The header's PRESENCE is the discriminator; the value is
// a constant.

test("af() marks every request as an af client via X-AF-Client-Version", async () => {
  const cap = stubFetch();
  await fetchSnapshot("tok");
  assert.equal(cap.clientVersion, "web",
    "af() must send X-AF-Client-Version so the daemon uses its tolerant decoder, not DisallowUnknownFields");
  assert.equal(cap.url, "/v1/Snapshot");
  assert.equal(cap.auth, "Bearer tok");
});

test("af() sends X-AF-Client-Version on the additive Snapshot-family calls that rely on tolerant decode", async () => {
  // `/v1/Snapshot` is the route the bug is on: fetchSessionSnapshot sends
  // `lazy_archive`, fetchArchivedPage sends `statuses`/`newest_first`/`limit`/`before`/
  // `project_path`, and fetchSessionsById sends `ids` — all additive, all 400 fodder
  // under strict decode against a pre-#6199 daemon. Each must carry the header.
  for (const call of [
    () => fetchSessionSnapshot("tok"),
    () => fetchArchivedPage("tok", { project: null, before: null }),
  ]) {
    const cap = stubFetch();
    await call();
    assert.equal(cap.clientVersion, "web",
      `${cap.url} must send X-AF-Client-Version so its additive fields degrade, not 400`);
  }
  const cap = stubFetch();
  await fetchSessionsById("tok", ["id-1", "id-2"]);
  assert.equal(cap.clientVersion, "web",
    "/v1/Snapshot (by id) must send X-AF-Client-Version so `ids` is tolerated by an older daemon");
  assert.deepEqual(cap.body.ids, ["id-1", "id-2"]);
});

test("af() sends X-AF-Client-Version even when no token is set (loopback sentinel)", async () => {
  // An empty token sends no Authorization (the #1696 sentinel), but the version header
  // still rides along — a token is orthogonal to which decoder the daemon uses, and a
  // loopback browser talking to a pre-#6199 daemon needs the tolerant path just as
  // much as an authed one.
  const cap = stubFetch();
  await fetchSnapshot("");
  assert.equal(cap.clientVersion, "web",
    "af() must send X-AF-Client-Version on the no-token path too");
  assert.equal(cap.auth, undefined, "the empty-token sentinel still sends no Authorization");
});

test("Snapshot carries daemon identity and lifecycle admission timing with its rows", async () => {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => ({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        instances: [{ id: "session" }],
        operation_lock_timeout_ms: 30_000,
        operation_clock_ms: 12_345,
        boot_id: "daemon-a",
      },
      error: null,
    }),
  }) as unknown as Response;
  const snapshot = await fetchSessionSnapshot("tok");
  assert.equal(snapshot.sessions[0]?.id, "session");
  assert.equal(snapshot.operationLockTimeoutMs, 30_000);
  assert.equal(snapshot.operationClockMs, 12_345);
  assert.equal(snapshot.daemonBootId, "daemon-a");
  // A healthy daemon omits skipped_repos (omitempty on the Go side), so the web
  // decodes nothing here — no incompleteness notice. Guards the happy path against
  // a regression that would render a spurious "sessions hidden" banner (#4742).
  assert.deepEqual(snapshot.skippedRepos, undefined);
});

test("Snapshot carries the daemon's startup-skipped repos so the rail can surface them (#4742)", async () => {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => ({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        instances: [{ id: "survivor" }],
        skipped_repos: [
          { repo_id: "abc123", reason: "corrupted-instances-json" },
          { repo_id: "def456", reason: "rows-failed-to-load", failed_rows: 3 },
        ],
      },
      error: null,
    }),
  }) as unknown as Response;
  const snapshot = await fetchSessionSnapshot("tok");
  // The incompleteness channel must be plumbed through verbatim: the rail renders
  // its notice from these, and the daemon's reason codes are the contract. Before
  // the fix the web decoded only `instances` and silently dropped the skip set.
  assert.equal(snapshot.sessions[0]?.id, "survivor");
  assert.equal(snapshot.skippedRepos?.length, 2);
  assert.deepEqual(snapshot.skippedRepos?.[0], { repo_id: "abc123", reason: "corrupted-instances-json" });
  assert.deepEqual(snapshot.skippedRepos?.[1], { repo_id: "def456", reason: "rows-failed-to-load", failed_rows: 3 });
});

// The backend-on-create contract (#1933). The daemon already accepted `backend`;
// these pin that the web now sends it — and, just as load-bearing, that it stays
// ABSENT when the user made no choice.

/** A create form submission with no backend chosen (the default state). */
function createInput(over: Partial<CreateSessionInput> = {}): CreateSessionInput {
  return { title: "feature", repoPath: "/repos/af", program: "", prompt: "", ...over };
}

for (const backend of ["local", "docker", "ssh", "hook"]) {
  test(`createSession sends backend=${backend} when the user picks it`, async () => {
    const cap = stubFetch();
    await createSession(createInput({ backend }), "tok");
    assert.equal(cap.url, "/v1/CreateSession");
    assert.equal(cap.body.backend, backend, "an explicit choice must reach the daemon verbatim, as `af sessions create --backend` does");
    assert.equal(cap.body.repo_path, "/repos/af");
  });
}

test("createSession sends a listed-host row as `host` and no backend", async () => {
  // A host pick IS the ssh placement (#5571 W6.3): the daemon refuses a host paired
  // with any other backend, so the web must send the name alone.
  const cap = stubFetch();
  await createSession(createInput({ backend: "host:box1" }), "tok");

  assert.equal(cap.body.host, "box1");
  assert.equal("backend" in cap.body, false, "the host: prefix is a UI encoding and must never reach the daemon as a backend");
});

test("createSession omits backend entirely when the user chose the repo default", async () => {
  // This is the subtle half. Sending "local" here would look equivalent and is
  // not: an explicit backend WINS over the repo's `backend` config key, so a repo
  // configured for docker would silently create local sessions from the web while
  // the CLI honoured docker. Absent is the only encoding of "let the repo decide".
  const cap = stubFetch();
  await createSession(createInput({ backend: "" }), "tok");

  assert.equal("backend" in cap.body, false, "no choice must send NO backend key, not an explicit local");
});

test("createSession omits backend when the field is absent altogether", async () => {
  const cap = stubFetch();
  await createSession(createInput(), "tok");

  assert.equal("backend" in cap.body, false, "an undefined backend is the same 'let the repo decide' as an empty one");
});

// The account-on-create contract (#3844), the same shape one level over. The
// daemon has accepted `account` since #3051 and the web never sent it, so a session
// could only be scoped to a credential identity from the CLI.

for (const account of ["work", "personal"]) {
  test(`createSession sends account=${account} when the user picks it`, async () => {
    const cap = stubFetch();
    await createSession(createInput({ account }), "tok");

    assert.equal(cap.body.account, account, "an explicit choice must reach the daemon verbatim, as `af sessions create --account` does");
  });
}

test("createSession omits account entirely when the user left it on the ambient identity", async () => {
  // Same subtlety as the backend default, with a sharper edge: an account name sent
  // on every create would pin every session to whichever identity the form happened
  // to resolve, and an account name that does not exist is a refused create. Absent
  // is the only encoding of "run as the agent's own login".
  const cap = stubFetch();
  await createSession(createInput({ account: "" }), "tok");

  assert.equal("account" in cap.body, false, "no choice must send NO account key");
});

test("createSession omits account when the field is absent altogether", async () => {
  const cap = stubFetch();
  await createSession(createInput(), "tok");

  assert.equal("account" in cap.body, false, "an undefined account is the same ambient identity as an empty one");
});

// The standing constraint of the accounts epic (#3388): no credential material
// crosses this transport, in either direction. An account is a DIRECTORY NAME, so
// the create body may gain that one string and nothing else.
test("a scoped create carries a name and nothing else new", async () => {
  const cap = stubFetch();
  await createSession(createInput({ account: "work" }), "tok");

  assert.deepEqual(
    Object.keys(cap.body).sort(),
    ["account", "program", "prompt", "repo_path", "title_base", "validate_first"],
    "the account field adds a name to the request and nothing that could carry a secret",
  );
});

// #6404: the web create asks the daemon to refuse a missing agent before it
// creates anything, the same check `af sessions create` and the TUI run.
test("createSession asks the daemon to validate before creating", async () => {
  const cap = stubFetch();
  await createSession(createInput(), "tok");
  assert.equal(cap.body.validate_first, true);
});

// The checkout-on-create contract (#8449): `af sessions create --here`.
test("createSession sends in_place only when the user asks for the project checkout", async () => {
  const on = stubFetch();
  await createSession(createInput({ inPlace: true }), "tok");
  assert.equal(on.body.in_place, true, "the checkout option must reach the daemon as in_place, as --here does");
  assert.equal("backend" in on.body, false, "the option picks no backend: the repo's config still decides, as with --here");

  for (const inPlace of [false, undefined]) {
    const off = stubFetch();
    await createSession(createInput({ inPlace }), "tok");
    assert.equal("in_place" in off.body, false, "an untouched option must send no in_place key");
  }
});

test("listBackends asks the daemon for the picked repo's catalog", async () => {
  const cap = stubFetch();
  await listBackends("/repos/af", "tok");

  assert.equal(cap.url, "/v1/ListBackends");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.repo_path, "/repos/af", "availability and the default are per-repo facts");
});

// #1934: the verb re-delivers a PROMPT into a pane, so it must key by stable id
// like kill/archive — not by title like restore. A title-resolved misroute here
// types someone's instruction into an unrelated repo's agent.
test("resumeFromLimit posts the stable id, so a duplicate title cannot misroute the prompt", async () => {
  const cap = stubFetch();
  await resumeFromLimit("id-repoB", "feature", "tok");

  assert.equal(cap.url, "/v1/ResumeFromLimit");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.id, "id-repoB", "the daemon resolves by id first");
  assert.equal(cap.body.title, "feature", "the title still rides along for the event and the title-only fallback");
  assert.equal(cap.body.repo_id, "", "an all-repos web client scopes by id, not repo");
});

test("resumeFromLimit resolves the queue note for a committed handoff transfer", async () => {
  // A startup-unknown handoff at its limit: the daemon transfers the mission
  // into the stored prompt (the scheduled limit retry owns it), restarts
  // nothing, and answers ok:true with a queue reason. The click must surface
  // that note, not read the committed transfer as a failure (#6928 review MED).
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> =>
    ({
      ok: true,
      status: 200,
      statusText: "OK",
      json: async () => ({
        data: {
          ok: true,
          reason: "the pending mission was queued — resume the session (the c key, or 'af sessions retry-limit') to send it; automatic retry is off",
        },
        error: null,
      }),
    }) as unknown as Response;

  assert.equal(
    await resumeFromLimit("id-repoB", "feature", "tok"),
    "the pending mission was queued — resume the session (the c key, or 'af sessions retry-limit') to send it; automatic retry is off",
  );
});

test("resumeFromLimit rejects the daemon's no-op outcome", async () => {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> =>
    ({
      ok: true,
      status: 200,
      statusText: "OK",
      json: async () => ({ data: { ok: false, reason: "another operation owns the retry" }, error: null }),
    }) as unknown as Response;

  await assert.rejects(
    resumeFromLimit("id-repoB", "feature", "tok"),
    /another operation owns the retry/,
    "a successful HTTP envelope must not turn a daemon no-op into a successful web action",
  );
});

test("resumeFromLimit surfaces a successful response's committed settlement warning", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: true,
        code: "mutation_committed",
        warning: "mission delivered; settlement pending",
      },
      error: null,
    }),
  });

  const err = await resumeFromLimit("id-repoB", "feature", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 200);
  assert.equal(err.code, "mutation_committed");
  assert.match(err.message, /settlement pending/);
  assert.equal(isMutationCommittedError(err), true);
});

test("resumeFromLimit surfaces a not-performed resume's committed rebuild warning, not the generic no-op reason", async () => {
  // The respawn-rebuilt-then-failed path (daemon/limit.go) returns ok:false with a
  // committed mutation warning: the rebuild mutated durable state even though the
  // resume did not complete. The web must surface that committed warning rather
  // than the ok:false "another operation owns its retry" reason, which would hide
  // an unsafe-to-repeat committed mutation behind a generic retryable no-op.
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: false,
        reason: "the session changed or another operation owns its retry",
        code: "mutation_committed",
        warning: "re-spawn for \"feature\" failed: the worktree at /repo/feature was rebuilt before the failure; the rebuilt state is recorded — retry the resume",
      },
      error: null,
    }),
  });

  const err = await resumeFromLimit("id-repoB", "feature", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError, "a committed mutation must surface as ApiError, not a plain Error");
  assert.equal(err.status, 200);
  assert.equal(err.code, "mutation_committed");
  assert.match(err.message, /was rebuilt before the failure/);
  assert.doesNotMatch(err.message, /another operation owns/);
  assert.equal(isMutationCommittedError(err), true);
});

// #2013: a handoff STOPS a live agent and starts another, so it must key by stable
// id like kill/archive — a title-resolved misroute would tear down an unrelated
// repo's agent. `brief` is deliberately never sent from the web (the mission
// defaults to the session's stored prompt; `af sessions handoff --brief` is the
// inline-override surface), so this pins its ABSENCE as much as the id's presence.
test("handoffSession posts the stable id and target agent, and never a brief", async () => {
  const cap = stubFetch();
  await handoffSession("id-repoB", "feature", "gemini", "tok");

  assert.equal(cap.url, "/v1/HandoffSessionV2",
    "the mutation endpoint itself proves the receiving daemon supports account-aware admission");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.id, "id-repoB", "the daemon resolves by id first, so a duplicate title cannot misroute the swap");
  assert.equal(cap.body.title, "feature", "the title rides along for the event and the title-only fallback");
  assert.equal(cap.body.to, "gemini", "the picked agent is the incoming program");
  assert.equal(cap.body.repo_id, "", "an all-repos web client scopes by id, not repo");
  assert.equal("brief" in cap.body, false, "the web never sends a brief — the mission defaults to the stored prompt");
});

test("handoffSession refuses a daemon without the version-bound mutation endpoint", async () => {
  stubFetchResponse({
    ok: false,
    status: 404,
    statusText: "Not Found",
    json: async () => ({ data: null, error: { message: 'unknown route "/v1/HandoffSessionV2"', daemon_rejected: true } }),
  });

  const err = await handoffSession("id", "worker", "codex", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 404);
  assert.equal(err.daemonRejected, true, "the absent route proves no handoff handler ran");
  assert.match(err.message, /account-aware handoff endpoint/);
  assert.match(err.message, /handoff was not sent/);
});

test("handoffSession preserves uncertainty when an intermediary substitutes a 404", async () => {
  stubFetchResponse({
    ok: false,
    status: 404,
    statusText: "Not Found",
    json: async () => ({ data: null, error: { message: "proxy could not read the upstream response" } }),
  });

  const err = await handoffSession("id", "worker", "codex", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 404);
  assert.equal(err.daemonRejected, false);
  assert.equal(isMutationOutcomeUncertain(err), true);
  assert.match(err.message, /proxy could not read the upstream response/);
  assert.doesNotMatch(err.message, /handoff was not sent/);
});

test("listPrograms asks the daemon for the agent catalog (#1970)", async () => {
  const cap = stubFetch();
  await listPrograms("/repos/af", "tok");

  assert.equal(cap.url, "/v1/ListPrograms");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.repo_path, "/repos/af", "the repo sharpens which program 'repo default' resolves to");
});

// Unlike listBackends, a repo-less request is legitimate: the agent enum is global,
// so a form with no project picked yet still gets the list. Sending the field as ""
// rather than omitting it keeps the wire shape uniform — the daemon treats an empty
// repo_path as "no repo context" and answers with the global default.
test("listPrograms works with no repo picked", async () => {
  const cap = stubFetch();
  await listPrograms("", "tok");

  assert.equal(cap.url, "/v1/ListPrograms");
  assert.equal(cap.body.repo_path, "");
});

// The autocreate-name suggestion (#2470). The daemon owns the wordlist, so the web
// asks for one name and renders it; it sends no arguments (the suggestion is
// repo-agnostic) and reads `name` out of the envelope.
test("suggestSessionName asks the daemon and returns the name", async () => {
  const cap = stubFetch(); // envelope data carries name: "shell"
  const name = await suggestSessionName("tok");

  assert.equal(cap.url, "/v1/SuggestSessionName");
  assert.equal(cap.auth, "Bearer tok");
  assert.deepEqual(cap.body, {}, "the suggestion takes no arguments");
  assert.equal(name, "shell", "the resolved name is read from the envelope");
});



test("killSession posts the stable id as the primary key alongside the title", async () => {
  const cap = stubFetch();
  await killSession("id-repoB", "feature", "tok");
  assert.equal(cap.url, "/v1/KillSession");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.id, "id-repoB", "id must be sent so the daemon resolves by id, not title");
  assert.equal(cap.body.title, "feature");
  assert.equal(cap.body.repo_id, "", "web is an all-repos client; repo_id stays empty");
});

test("archiveSession posts the stable id alongside the title", async () => {
  const cap = stubFetch();
  await archiveSession("id-repoB", "feature", "tok");
  assert.equal(cap.url, "/v1/ArchiveSession");
  assert.equal(cap.body.id, "id-repoB");
  assert.equal(cap.body.title, "feature");
  assert.equal(cap.body.repo_id, "");
});

// Restore is retained intent too: the confirmation may outlive the row it names,
// so it sends the same stable session id as archive/kill and cannot retarget a
// same-title replacement before the user confirms.
test("restoreSession pins the stable session and daemon identities", async () => {
  const cap = stubFetch();
  await restoreSession("id-repoB", "feature", "tok", "daemon-a");
  assert.equal(cap.url, "/v1/RestoreSession", "must hit the same route af sessions restore / the TUI `r` use");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.id, "id-repoB", "id must be sent so title reuse cannot redirect the restore");
  assert.equal(cap.body.title, "feature");
  assert.equal(cap.body.repo_id, "", "web is an all-repos client; repo_id stays empty, as it does for archive/kill");
  assert.equal(cap.body.expected_daemon_boot_id, "daemon-a",
    "a restarted daemon must refuse the stale request before restore admission");
});

test("restoreSession omits the daemon pin when an older Snapshot supplied none", async () => {
  const cap = stubFetch();
  await restoreSession("id-repoB", "feature", "tok");
  assert.equal("expected_daemon_boot_id" in cap.body, false,
    "legacy daemons must receive the request body they already understand");
});

test("createTab / closeTab post the stable id alongside the title", async () => {
  const cap = stubFetch();
  await createTab("id-repoB", "feature", "tok");
  assert.equal(cap.url, "/v1/CreateTab");
  assert.equal(cap.body.id, "id-repoB", "CreateTab must resolve by id, not the cross-repo title");
  assert.equal(cap.body.title, "feature");
  assert.equal(cap.body.repo_id, "");
  assert.equal(cap.body.shell, true, "the web `t` creates a $SHELL tab, like the TUI");

  await closeTab("id-repoB", "feature", "shell", "tab-abc", "tok");
  assert.equal(cap.url, "/v1/CloseTab");
  assert.equal(cap.body.id, "id-repoB");
  assert.equal(cap.body.tab_name, "shell");
  assert.equal(cap.body.repo_id, "");
});

test("createTab / closeTab FAIL CLOSED on a missing id — no title-scoped request", async () => {
  const cap = stubFetch();
  // A session with no stable id (a legacy/disk-only row) must NOT be tab-mutated by
  // an all-repo title match — the #1678 cross-repo landmine. Both refuse BEFORE any
  // request, so the daemon never sees an empty id to title-resolve.
  await assert.rejects(
    () => createTab("", "feature", "tok"),
    (e: unknown) => e instanceof ApiError && /no stable id/.test((e as ApiError).message),
    "createTab with an empty id must reject",
  );
  await assert.rejects(
    () => closeTab("", "feature", "shell", "tab-abc", "tok"),
    (e: unknown) => e instanceof ApiError && /no stable id/.test((e as ApiError).message),
    "closeTab with an empty id must reject",
  );
  assert.equal(cap.calls, 0, "no request may be issued for a tab op with a missing id");
});

// --- tab rename/reorder/close carry the STABLE tab id (#1929, #1971) -------
//
// The daemon resolves the tab id-first and falls back to the name/index path, so these
// send `tab_id` alongside the name the fallback still needs. Name-keying alone is what
// makes a rename/reorder racy: the name is the very thing a rename CHANGES, and a
// concurrent one from another window (or the CLI) leaves this request naming a tab that
// no longer exists — or, worse, a different tab that has since taken the name.
//
// Close carries it for the same reason and one more: it is the DESTRUCTIVE verb, so its
// misroute kills a tmux session rather than mislabelling a tab (#1971).

test("renameTab posts the stable tab id alongside the current name (#1929)", async () => {
  const cap = stubFetch();
  await renameTab("id-repoB", "feature", "alpha", "storefront", "tab-abc", "tok");
  assert.equal(cap.url, "/v1/RenameTab");
  assert.equal(cap.body.id, "id-repoB");
  assert.equal(cap.body.tab_id, "tab-abc", "the daemon must be able to resolve the tab by identity, not name");
  assert.equal(cap.body.tab_name, "alpha", "the name stays for the daemon's documented fallback path");
  assert.equal(cap.body.new_name, "storefront");
});

test("reorderTab posts the stable tab id alongside the current name (#1929)", async () => {
  const cap = stubFetch();
  await reorderTab("id-repoB", "feature", "alpha", 3, "tab-abc", "tok");
  assert.equal(cap.url, "/v1/ReorderTab");
  assert.equal(cap.body.id, "id-repoB");
  assert.equal(cap.body.tab_id, "tab-abc");
  assert.equal(cap.body.tab_name, "alpha");
  assert.equal(cap.body.new_index, 3, "the wire field is new_index; `index` is what comes BACK");
});

test("renameTab / reorderTab omit tab_id for a legacy tab that has none (#1929)", async () => {
  // A pre-#1738 record carries no stable id. Sending "" is the documented fallback —
  // the daemon resolves by name/index exactly as it does today — NOT a bug, and NOT a
  // reason to refuse: unlike the session id (whose absence is the #1678 cross-repo
  // landmine that makes closeTab fail closed), a tab name is only ever resolved WITHIN
  // an already-id-resolved session, so the blast radius is that one session's own bar.
  const cap = stubFetch();
  await renameTab("id-repoB", "feature", "alpha", "storefront", "", "tok");
  assert.equal(cap.body.tab_id, "", "an absent tab id is the empty string — the daemon's name fallback");
  assert.equal(cap.body.tab_name, "alpha", "…and the name path still carries the rename");
  assert.equal(cap.calls, 1, "a legacy tab is still renameable — the missing id must not refuse it");

  await reorderTab("id-repoB", "feature", "alpha", 3, "", "tok");
  assert.equal(cap.body.tab_id, "");
  assert.equal(cap.body.tab_name, "alpha");
  assert.equal(cap.calls, 2);

  await closeTab("id-repoB", "feature", "alpha", "", "tok");
  assert.equal(cap.body.tab_id, "", "a legacy tab must still be closable by name");
  assert.equal(cap.body.tab_name, "alpha");
  assert.equal(cap.calls, 3);
});

test("closeTab posts the stable tab id alongside the current name (#1971)", async () => {
  const cap = stubFetch();
  await closeTab("id-repoB", "feature", "alpha", "tab-abc", "tok");
  assert.equal(cap.url, "/v1/CloseTab");
  assert.equal(cap.body.id, "id-repoB");
  assert.equal(
    cap.body.tab_id,
    "tab-abc",
    "close must resolve by identity: a freed name is reissued to the next tab, so name-keying kills the wrong tmux session",
  );
  assert.equal(cap.body.tab_name, "alpha", "the name stays for the daemon's documented fallback path");
});

// --- task mutations (#1592 Phase 5 PR8) ------------------------------------

/** A TaskData record as the tasks pane displays it — the record whose project
 *  binding every mutation must pin (#3230). */
function displayedTask(overrides: Partial<TaskData> = {}): TaskData {
  return {
    id: "t-abc123",
    prompt: "do it",
    cron_expr: "0 0 * * *",
    project_path: "/repo/one",
    program: "claude",
    enabled: true,
    created_at: "2026-01-01T00:00:00Z",
    ...overrides,
  };
}

test("updateTask posts a field-level patch keyed by the stable id", async () => {
  const cap = stubFetch();
  await updateTask(displayedTask(), { enabled: false }, "tok");
  assert.equal(cap.url, "/v1/UpdateTask");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.id, "t-abc123", "the daemon resolves the task by its unique id, not its name");
  const sent = cap.body.update as Record<string, unknown>;
  assert.equal(sent.enabled, false, "the enable/disable toggle rides UpdateTask as an `enabled`-only patch");
  // A toggle must carry ONLY the flipped field — never the rest of a cached task
  // that could clobber a concurrent edit (#1700).
  assert.deepEqual(Object.keys(sent), ["enabled"], "the toggle patch carries only the enabled field");
});

test("triggerTask / removeTask post the stable id", async () => {
  const cap = stubFetch();
  await triggerTask(displayedTask(), "tok");
  assert.equal(cap.url, "/v1/TriggerTask");
  assert.equal(cap.body.id, "t-abc123");

  await removeTask(displayedTask(), "tok");
  assert.equal(cap.url, "/v1/RemoveTask");
  assert.equal(cap.body.id, "t-abc123");
});

test("triggerTask surfaces a committed run's warning instead of plain success (#5762)", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    json: async () => ({
      data: { ok: true, code: "mutation_committed", warning: "session created, but its start could not be confirmed" },
      error: null,
    }),
  });
  const err = await triggerTask(displayedTask(), "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError, "a committed run must reject, not resolve as success");
  assert.equal(isMutationCommittedError(err), true);
  assert.match((err as ApiError).message, /start could not be confirmed/);
});

test("task mutations pin the displayed record's project binding (#3230)", async () => {
  const cap = stubFetch();
  const pinned = { enforce: true, project_path: "/repo/one" };
  // A request whose expect is absent decodes daemon-side as the zero-value
  // task.ProjectExpectation — "no expectation" — which disables the admission
  // check entirely. That is the exact request shape the web sent before this
  // fix, letting a stale action delete or run a task another client rebound.
  await updateTask(displayedTask(), { enabled: false }, "tok");
  assert.deepEqual(cap.body.expect, pinned, "update must pin the binding the pane displayed");

  await triggerTask(displayedTask(), "tok");
  assert.deepEqual(cap.body.expect, pinned, "run-now must pin the binding the pane displayed");

  await removeTask(displayedTask(), "tok");
  assert.deepEqual(cap.body.expect, pinned, "remove — the destructive verb — must pin the binding the pane displayed");

  // A task displayed as unbound pins the UNBOUND binding: enforce stays true,
  // because expecting project_path "" is distinct from having no expectation
  // (task.ProjectExpectation.Enforce exists precisely for this).
  await removeTask(displayedTask({ project_path: "" }), "tok");
  assert.deepEqual(cap.body.expect, { enforce: true, project_path: "" });
});

test("updateTask / triggerTask / removeTask FAIL CLOSED on a missing task id", async () => {
  const cap = stubFetch();
  // A task with no id must NOT be mutated by a daemon first-match on another task —
  // the task analogue of the #1678 id-scoping class. Each refuses BEFORE any request.
  await assert.rejects(
    () => updateTask(displayedTask({ id: "" }), { enabled: false }, "tok"),
    (e: unknown) => e instanceof ApiError && /no stable id/.test((e as ApiError).message),
    "updateTask with an empty id must reject",
  );
  await assert.rejects(
    () => triggerTask(displayedTask({ id: "" }), "tok"),
    (e: unknown) => e instanceof ApiError && /no stable id/.test((e as ApiError).message),
    "triggerTask with an empty id must reject",
  );
  await assert.rejects(
    () => removeTask(displayedTask({ id: "" }), "tok"),
    (e: unknown) => e instanceof ApiError && /no stable id/.test((e as ApiError).message),
    "removeTask with an empty id must reject",
  );
  assert.equal(cap.calls, 0, "no request may be issued for a task mutation with a missing id");
});

// --- error rendering ------------------------------------------------------
//
// The daemon marshals the envelope's error as an OBJECT ({"message":"..."},
// apiproto.EnvelopeError), but this client used to type it as a string and pass it
// straight to `new ApiError(status, env.error)`. That coerced the object via
// String(), so every error surface — the login screen, the modals, the tab toast —
// rendered the literal text "[object Object]" instead of what went wrong. These
// pin the wire shape and the extraction, because the old tests only ever mocked
// `error: null` and so never touched the error path at all.

/** Stubs fetch with one canned response, for the error paths. */
function stubFetchResponse(resp: { ok: boolean; status: number; statusText?: string; json: () => Promise<unknown> }): void {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> =>
    ({ statusText: "", ...resp }) as unknown as Response;
}

test("an envelope error object renders its message, never [object Object]", async () => {
  stubFetchResponse({
    ok: false,
    status: 400,
    statusText: "Bad Request",
    json: async () => ({ data: null, error: { message: "session \"nope\" not found" } }),
  });
  const err = await killSession("id", "nope", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 400);
  assert.equal(err.message, 'session "nope" not found');
  assert.doesNotMatch(err.message, /\[object Object\]/);
});

test("an envelope error preserves its machine-readable outcome code", async () => {
  stubFetchResponse({
    ok: false,
    status: 500,
    statusText: "Internal Server Error",
    json: async () => ({
      data: null,
      error: {
        message: "task update committed, but schedule refresh failed",
        code: "mutation_committed",
      },
    }),
  });
  const err = await updateTask(displayedTask({ id: "t-committed" }), { enabled: false }, "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.code, "mutation_committed");
  assert.equal(isMutationCommittedError(err), true);
});

test("archiveSession surfaces a successful response's committed hook warning", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: true,
        archived_path: "/archive/worker",
        warning: 'archive committed, but on-archive hook "prune" failed',
      },
      error: null,
    }),
  });
  const err = await archiveSession("id", "worker", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 200);
  assert.equal(err.code, "mutation_committed");
  assert.match(err.message, /on-archive hook/);
  assert.equal(isMutationCommittedError(err), true);
});

test("handoffSession surfaces a successful response's committed settlement warning", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: true,
        from: "claude",
        to: "claude",
        from_account: "work",
        to_account: "personal",
        head_sha: "abc123",
        warning: "handoff delivered, but completion has a pending settlement",
        code: "mutation_committed",
      },
      error: null,
    }),
  });
  const err = await handoffSession("id", "worker", "claude", "tok", "personal").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 200);
  assert.equal(err.code, "mutation_committed");
  assert.match(err.message, /pending settlement/);
  assert.equal(isMutationCommittedError(err), true);
});

test("handoffSession accepts the canonical account echoed by the daemon", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: { ok: true, from: "claude", to: "claude", to_account: "personal" },
      error: null,
    }),
  });

  const result = await handoffSession("id", "worker", "claude", "tok", " personal ");
  assert.equal(result.to_account, "personal");
});

for (const echoed of ["", "work"]) {
  test(`handoffSession treats an ${echoed ? "incorrect" : "absent"} account echo as committed`, async () => {
    stubFetchResponse({
      ok: true,
      status: 200,
      statusText: "OK",
      json: async () => ({
        data: { ok: true, from: "claude", to: "codex", ...(echoed ? { to_account: echoed } : {}) },
        error: null,
      }),
    });

    const err = await handoffSession("id", "worker", "codex", "tok", "personal").then(
      () => null,
      (e: unknown) => e,
    );
    assert.ok(err instanceof ApiError);
    assert.equal(err.code, "mutation_committed");
    assert.match(err.message, /did not honor the requested account/);
    assert.match(err.message, /resulting credential identity is unknown/);
    assert.match(err.message, /source account label may have carried across agent namespaces/);
    assert.doesNotMatch(err.message, /ambient identity/);
  });
}

test("handoffSession surfaces an off-box indeterminate swap's warning without the older-daemon mismatch", async () => {
  // The daemon's committed off-box indeterminate shape (#5945): the swap's
  // host response was lost, so the daemon asserts NEITHER account, leaves the
  // row fenced, and reports its own accurate warning. The client must surface
  // that warning alone — not append the "older daemon did not honor the
  // requested account" diagnosis, which is false here (the daemon served
  // HandoffSessionV2 and tried the account; the outcome is unknown, not
  // refused) and contradicts the daemon's warning in the same message.
  const warning = 'handing "worker" off to account "personal": the host\'s account could not be established after the swap: the account scope on the host is in an unknown state (the call failed: context deadline exceeded) — the row stays fenced until a daemon restart reconciles the swap or `af sessions kill worker` removes it; no other verb lifts this fence (#7797)';
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: true,
        from: "claude",
        to: "claude",
        code: "mutation_committed",
        warning,
      },
      error: null,
    }),
  });

  const err = await handoffSession("id", "worker", "claude", "tok", "personal").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 200);
  assert.equal(err.code, "mutation_committed");
  assert.equal(isMutationCommittedError(err), true);
  assert.equal(err.message, warning);
  assert.doesNotMatch(err.message, /did not honor the requested account/);
  assert.doesNotMatch(err.message, /older daemon/);
  assert.doesNotMatch(err.message, /resulting credential identity is unknown/);
  assert.doesNotMatch(err.message, /runtime was already restarted/);
});

test("handoffSession surfaces a committed warning alone even when to_account echoes a different account", async () => {
  // No current path produces a committed+warning response that echoes a
  // DIFFERENT account, but the exemption must surface the daemon's warning
  // alone rather than the mismatch join for that shape too — safe, and the
  // daemon's warning is always the truer statement on a committed outcome.
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: true,
        from: "claude",
        to: "claude",
        to_account: "work",
        code: "mutation_committed",
        warning: "the swap committed but its follow-up could not be confirmed",
      },
      error: null,
    }),
  });

  const err = await handoffSession("id", "worker", "claude", "tok", "personal").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.code, "mutation_committed");
  assert.equal(err.message, "the swap committed but its follow-up could not be confirmed");
  assert.doesNotMatch(err.message, /did not honor the requested account/);
});

test("restoreSession surfaces a successful response's durable archive warning", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({
      data: {
        ok: true,
        worktree_path: "/worktrees/worker",
        warning: 'restore completed with an incomplete archive: skipped "private/credential"',
      },
      error: null,
    }),
  });
  const err = await restoreSession("id", "worker", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 200);
  assert.equal(err.code, "mutation_committed");
  assert.match(err.message, /incomplete archive/);
  assert.equal(isMutationCommittedError(err), true);
});

test("a 200 carrying an envelope error still surfaces the real message", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    statusText: "OK",
    json: async () => ({ data: null, error: { message: "tab cap reached" } }),
  });
  const err = await createTab("id", "s", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.message, "tab cap reached");
});

test("a string-shaped envelope error is still rendered (wire tolerance)", async () => {
  // Not the daemon's shape, but an older daemon or a proxy could send it. The unwrap
  // is liberal on purpose — the alternative is an unreadable error surface.
  stubFetchResponse({
    ok: false,
    status: 400,
    statusText: "Bad Request",
    json: async () => ({ data: null, error: "legacy string error" }),
  });
  const err = await killSession("id", "s", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.message, "legacy string error");
});

test("an error with no usable message falls back to the status line", async () => {
  stubFetchResponse({
    ok: false,
    status: 503,
    statusText: "Service Unavailable",
    json: async () => ({ data: null, error: {} }),
  });
  const err = await killSession("id", "s", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.message, "503 Service Unavailable");
  assert.doesNotMatch(err.message, /\[object Object\]|undefined/);
});

test("a non-JSON error body falls back to the status line", async () => {
  stubFetchResponse({
    ok: false,
    status: 502,
    statusText: "Bad Gateway",
    json: async () => {
      throw new SyntaxError("Unexpected token < in JSON");
    },
  });
  const err = await killSession("id", "s", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.message, "502 Bad Gateway");
});

test("a transport failure names the cause and stays readable", async () => {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => {
    throw new TypeError("Failed to fetch");
  };
  const err = await killSession("id", "s", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 0);
  assert.equal(err.message, "cannot reach the daemon: Failed to fetch");
  assert.doesNotMatch(err.message, /\[object Object\]|undefined/);
});

test("errorText extracts a readable string from every throwable shape", () => {
  assert.equal(errorText(new Error("boom")), "boom");
  assert.equal(errorText(new ApiError(401, "unauthorized")), "unauthorized");
  assert.equal(errorText("plain string"), "plain string");
  // The envelope error object — the exact shape that produced "[object Object]".
  assert.equal(errorText({ message: "from the envelope" }), "from the envelope");
  // No message anywhere: JSON is still more useful than "[object Object]".
  assert.equal(errorText({ code: 7 }), '{"code":7}');
  // Nothing usable at all falls back rather than rendering "undefined".
  assert.equal(errorText(undefined), "unknown error");
  assert.equal(errorText(null), "unknown error");
  assert.equal(errorText({}), "unknown error");
  assert.equal(errorText(new Error("")), "unknown error");
  assert.equal(errorText(undefined, "custom fallback"), "custom fallback");
  // A circular object cannot be JSON'd — must not throw, must not leak the coercion.
  const circular: Record<string, unknown> = {};
  circular.self = circular;
  assert.equal(errorText(circular), "unknown error");
});

// --- probeWebTab: the out-of-band web-tab health probe (#1813 / Codex P2) ------
//
// It reports "dead" for exactly the states the designed fallback exists for — a 502/504
// the DAEMON generated (marked as its own, #1909), a transport failure, and (Codex P2) a
// probe that never answers within the timeout — and "ok" for everything else, since any
// other answer means the dev server itself answered and its page should render.

/** Stubs global.fetch with one that resolves to `status` plus `headers`, honoring an
 *  abort signal. Real `Response`s always carry a Headers object, so the stub does too:
 *  the probe reads the #1909 marker off it. */
function stubProbeStatus(status: number, headers: Record<string, string> = {}): void {
  (globalThis as { fetch: unknown }).fetch = async (_url: string, init: RequestInit): Promise<Response> => {
    if (init.signal?.aborted) {
      throw new DOMException("aborted", "AbortError");
    }
    return { status, headers: new Headers(headers) } as unknown as Response;
  };
}

/** The marker the daemon sets on a 502 IT generated (daemon/webtab_proxy.go). */
const AF_ERR = { "x-af-webtab-error": "upstream-unreachable" };

test("probeWebTab: a 502/504 the DAEMON generated is dead (#1909)", async () => {
  // Marked = af's own ErrorHandler replaced the response because the dev server never
  // answered. This is the state the dead-server fallback exists for.
  for (const s of [502, 504]) {
    stubProbeStatus(s, AF_ERR);
    assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 1000), "dead", `af-generated ${s} must be dead`);
  }
});

test("probeWebTab: an UPSTREAM's own 502/504 means the app answered — render its page (#1909)", async () => {
  // The #1909 bug: the proxy forwards upstream statuses unchanged, so an app that
  // serves its own 502 (a framework proxy whose backend is down, a gateway error page)
  // looked exactly like af's. Keying on the bare status suppressed the app's real page
  // and showed af's dead-server fallback instead. The marker's ABSENCE is what says
  // "the app answered".
  for (const s of [502, 504]) {
    stubProbeStatus(s); // no marker: af did not generate this
    assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 1000), "ok", `upstream-generated ${s} must render`);
  }
});

test("probeWebTab: the marker is keyed on presence, not value, and read case-insensitively", async () => {
  // The daemon may add a second failure reason without a client change, and header
  // names are case-insensitive on the wire — a probe that matched one exact spelling
  // would silently stop recognizing af's own failures.
  stubProbeStatus(502, { "X-AF-Webtab-Error": "some-future-reason" });
  assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 1000), "dead");
});

test("probeWebTab: any other status means the dev server answered — render it", async () => {
  for (const s of [200, 204, 404, 500, 503]) {
    stubProbeStatus(s);
    assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 1000), "ok", `status ${s} must be ok`);
  }
});

test("probeWebTab: the probe does not follow redirects — it cannot be steered off-origin", async () => {
  // fetch FOLLOWS redirects by default, so a preview that answers with a redirect to a
  // cross-origin destination (an OAuth/SSO login is the everyday case) made the PARENT
  // document's probe follow it off-origin — the probe steerable by the very thing it
  // probes, subverting the same-origin assumption it rests on. Worse, if the final
  // origin disallows CORS the fetch rejects and we report the dev server dead, though
  // the frame would have followed that redirect happily.
  let seenRedirect: RequestRedirect | undefined;
  (globalThis as { fetch: unknown }).fetch = async (_url: string, init: RequestInit): Promise<Response> => {
    seenRedirect = init.redirect;
    return { status: 200, headers: new Headers() } as unknown as Response;
  };
  await probeWebTab("/v1/webtab/s/t/", "", 1000);
  assert.equal(seenRedirect, "manual", "the probe must not follow a redirect the probed server chose");
});

test("probeWebTab: a redirect is an ANSWERING server — ok, and the frame follows it itself", async () => {
  // Under redirect:"manual" the browser hands back an opaque-redirect response: status
  // 0, empty headers. It is not a failure — the server answered — and the frame is
  // entitled to follow the redirect on its own, which is what a real preview does.
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> =>
    ({ status: 0, type: "opaqueredirect", headers: new Headers() }) as unknown as Response;
  assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 1000), "ok", "a redirecting server is alive");
});

test("probeWebTab: a transport failure is unreachable, not dead (#3239)", async () => {
  // The fetch rejected before the deadline: the browser never reached the daemon, so
  // nothing was observed about the dev server behind it. Reporting this as "dead"
  // routed it to the dev-server fallback copy — blaming a hop that was never asked.
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => {
    throw new TypeError("Failed to fetch");
  };
  assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 1000), "unreachable");
});

test("probeWebTab: a fetch that never resolves is aborted at the timeout and reported dead (Codex P2)", async () => {
  // The exact bug: a target that ACCEPTS the connection but never sends headers. The
  // stub honors the AbortController signal the probe arms; without the timeout this
  // promise would hang forever (and the pane would stay blank).
  (globalThis as { fetch: unknown }).fetch = (_url: string, init: RequestInit): Promise<Response> =>
    new Promise((_resolve, reject) => {
      init.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      // never resolves otherwise
    });
  const started = Date.now();
  assert.equal(await probeWebTab("/v1/webtab/s/t/", "", 30), "dead");
  assert.ok(Date.now() - started < 2000, "must resolve at the timeout, not hang");
});

test("probeWebTab: the token rides the Authorization header, never the URL", async () => {
  let seenAuth: string | undefined;
  let seenUrl = "";
  (globalThis as { fetch: unknown }).fetch = async (url: string, init: RequestInit): Promise<Response> => {
    seenUrl = url;
    seenAuth = (init.headers as Record<string, string>).Authorization;
    return { status: 200 } as unknown as Response;
  };
  await probeWebTab("/v1/webtab/s/t/", "secret-tok", 1000);
  assert.equal(seenAuth, "Bearer secret-tok", "the probe is the parent's request — header, not ?access_token");
  assert.ok(!seenUrl.includes("secret-tok"), "the token must never appear in the probe URL");
});

// --- registerProject: the web add-project affordance (#2456) -------------------
//
// The web is inherently the REMOTE client: the path names a directory on the
// daemon host, which the daemon resolves and validates. So the client sends it
// VERBATIM (no local resolution) and surfaces the daemon's rejection inline.

test("registerProject sends the path verbatim to RegisterProject", async () => {
  const cap = stubFetch();
  await registerProject("~/repos/new", "tok");
  assert.ok(cap.url.endsWith("/v1/RegisterProject"), `posted to ${cap.url}`);
  assert.equal(cap.body.path, "~/repos/new", "the path is forwarded unchanged for the daemon to resolve");
  assert.equal(cap.auth, "Bearer tok");
});

test("registerProject returns the daemon's resolved project", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    json: async () => ({
      data: {
        ok: true,
        project: {
          id: "prj_00000000000000000000000000000000",
          checkout_id: "chk_00000000000000000000000000000000",
          root: "/resolved/repo",
          relative_root: ".",
          path_exists: true,
        },
      },
      error: null,
    }),
  });
  const project = await registerProject("/some/repo", "tok");
  assert.equal(project.id, "prj_00000000000000000000000000000000");
  assert.equal(project.root, "/resolved/repo");
  assert.equal(project.path_exists, true);
});

test("registerProject surfaces a non-git path error for inline display", async () => {
  // Model the daemon's REAL status: a non-git path decodes fine as a body, so the
  // failure comes from the HANDLER, which rpcHandler maps to 500 (only a malformed
  // body is 400). The modal renders this via errorText — the daemon's own message,
  // never the login-framed "Login failed:" (index.ts openAddProject, #2543 P1).
  stubFetchResponse({
    ok: false,
    status: 500,
    statusText: "Internal Server Error",
    json: async () => ({ data: null, error: { message: "resolve git common directory: not a git repository" } }),
  });
  const err = await registerProject("/tmp/not-a-repo", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 500);
  assert.match(err.message, /not a git repository/);
  assert.doesNotMatch(err.message, /\[object Object\]/);
  // The message the modal actually renders is the daemon's, NOT wrapped in a login
  // prefix — the exact P1 regression #2543 fixed (describeError -> errorText).
  assert.equal(errorText(err), "resolve git common directory: not a git repository");
  assert.doesNotMatch(errorText(err), /Login failed/);
});

// --- registerProjectURL + looksLikeGitURL: add-project by git URL --------------
//
// W9.10 / project.add.url: the same RegisterProject RPC's `url` half — the
// daemon clones on ITS host and registers the checkout. looksLikeGitURL is the
// ROUTING mirror of internal/projectclone.LooksLikeURL (which picks `url` vs
// `path` on the CLI and TUI); the verdict stays the daemon's Validate, which is
// why file:// still routes as a URL — it must reach the refusal that owns it.

test("registerProjectURL sends the url field, not path, to RegisterProject", async () => {
  const cap = stubFetch();
  await registerProjectURL("https://github.com/owner/repo", "tok");
  assert.ok(cap.url.endsWith("/v1/RegisterProject"), `posted to ${cap.url}`);
  assert.equal(cap.body.url, "https://github.com/owner/repo");
  assert.equal(cap.body.path, undefined, "exactly one of path/url is given — sending both is refused");
  assert.equal(cap.auth, "Bearer tok");
});

test("registerProjectURL returns the daemon's registered project and surfaces its refusal", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    json: async () => ({
      data: {
        ok: true,
        project: {
          id: "prj_00000000000000000000000000000000",
          checkout_id: "chk_00000000000000000000000000000000",
          root: "/daemon/projects/repo",
          relative_root: ".",
          path_exists: true,
        },
      },
      error: null,
    }),
  });
  const project = await registerProjectURL("git@github.com:owner/repo.git", "tok");
  assert.equal(project.root, "/daemon/projects/repo");

  stubFetchResponse({
    ok: false,
    status: 500,
    statusText: "Internal Server Error",
    json: async () => ({ data: null, error: { message: "project git URL must not embed a password" } }),
  });
  const err = await registerProjectURL("https://u:p@x/o/r", "tok").then(() => null, (e: unknown) => e);
  assert.ok(err instanceof ApiError);
  assert.match(err.message, /must not embed a password/);
});

test("looksLikeGitURL mirrors the projectclone.LooksLikeURL routing table", () => {
  // The Go table (internal/projectclone TestLooksLikeURLRoutesPathsAndURLs):
  // every surface routes on the same rule so the same input cannot become a
  // path on one surface and a clone on another.
  for (const u of ["https://x/y", "file:///etc", "ssh://h/p", "git@github.com:o/r.git"]) {
    assert.equal(looksLikeGitURL(u), true, u);
  }
  for (const p of [".", "./repo", "/srv/repo", "~/repo", "repo", "C:repo", "a:b"]) {
    assert.equal(looksLikeGitURL(p), false, p);
  }
});

// --- rebindProject: the web rebind affordance (project.rebind parity) ----------
//
// Same wire contract as registerProject: the path names a directory on the
// daemon host, sent VERBATIM for the daemon to resolve; the stable id is what
// moves. The daemon's rejection (unknown id, path owned by another project)
// surfaces inline.

test("rebindProject posts id + verbatim path to RebindProject", async () => {
  const cap = stubFetch();
  await rebindProject("prj_0123456789abcdef0123456789abcdef", "~/repos/moved", "tok");
  assert.ok(cap.url.endsWith("/v1/RebindProject"), `posted to ${cap.url}`);
  assert.equal(cap.body.id, "prj_0123456789abcdef0123456789abcdef");
  assert.equal(cap.body.path, "~/repos/moved", "the path is forwarded unchanged for the daemon to resolve");
  assert.equal(cap.auth, "Bearer tok");
});

test("rebindProject sends the observed pair as expected_root + expected_checkout_id", async () => {
  const cap = stubFetch();
  await rebindProject("prj_0123456789abcdef0123456789abcdef", "/new", "tok", "/old", "chk_observed");
  assert.ok(
    cap.url.endsWith("/v1/RebindProjectGuarded"),
    `a guarded send hits the guarded route — the route is the capability check (#4888 review), posted to ${cap.url}`,
  );
  assert.equal(cap.body.expected_root, "/old", "the daemon compares the registry against the root the UI showed (#4822)");
  assert.equal(
    cap.body.expected_checkout_id,
    "chk_observed",
    "the checkout half is what catches a same-path reclone the root spelling cannot (#4822 spec)",
  );
});

test("rebindProject omits the precondition when no pair was observed", async () => {
  const cap = stubFetch();
  await rebindProject("prj_0123456789abcdef0123456789abcdef", "/new", "tok");
  assert.ok(!("expected_root" in cap.body), "no observed root sends no precondition, not an empty one");
  assert.ok(
    !("expected_checkout_id" in cap.body),
    "no observed checkout sends no field — an empty one would be a guard that cannot hold",
  );
});

test("a project_rebound refusal classifies as a definitive rebind conflict", async () => {
  stubFetchResponse({
    ok: false,
    status: 409,
    json: async () => ({
      data: null,
      error: { message: "project prj_A was rebound elsewhere", code: PROJECT_REBOUND_ERROR_CODE, daemon_rejected: true },
    }),
  });
  const err = await rebindProject("prj_A", "/new", "tok", "/old").catch((e: unknown) => e);
  assert.ok(isProjectReboundError(err), "the code identifies the conflict");
  assert.equal(isMutationOutcomeUncertain(err), false, "a conflict is a refusal, not an unknown outcome");
});

test("rebindProject translates the guarded route's marked 404 into the upgrade remedy", async () => {
  stubFetchResponse({
    ok: false,
    status: 404,
    statusText: "Not Found",
    json: async () => ({
      data: null,
      error: { message: 'unknown route "/v1/RebindProjectGuarded"', daemon_rejected: true },
    }),
  });
  const err = await rebindProject("prj_A", "/new", "tok", "/old").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 404);
  assert.equal(err.daemonRejected, true, "the absent route proves no guarded handler ran");
  assert.match(err.message, /predates guarded rebinds/);
  assert.match(err.message, /upgrade it, or rebind from the daemon host/);
});

test("rebindProject keeps an unmarked 404 unconfirmed rather than unsupported", async () => {
  stubFetchResponse({
    ok: false,
    status: 404,
    statusText: "Not Found",
    json: async () => ({ data: null, error: { message: "proxy could not read the upstream response" } }),
  });
  const err = await rebindProject("prj_A", "/new", "tok", "/old").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 404);
  assert.equal(err.daemonRejected, false);
  assert.equal(isMutationOutcomeUncertain(err), true, "an intermediary's 404 never claims route absence");
  assert.doesNotMatch(err.message, /predates guarded rebinds/);
});

test("rebindProject returns the rebound project", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    json: async () => ({
      data: {
        ok: true,
        project: {
          id: "prj_0123456789abcdef0123456789abcdef",
          checkout_id: "chk_00000000000000000000000000000000",
          root: "/new/checkout",
          relative_root: ".",
          path_exists: true,
        },
      },
      error: null,
    }),
  });
  const project = await rebindProject("prj_0123456789abcdef0123456789abcdef", "/new/checkout", "tok");
  assert.equal(project.id, "prj_0123456789abcdef0123456789abcdef", "the stable id survives the move");
  assert.equal(project.root, "/new/checkout");
});

test("rebindProject surfaces a daemon rejection for inline display", async () => {
  stubFetchResponse({
    ok: false,
    status: 500,
    statusText: "Internal Server Error",
    json: async () => ({ data: null, error: { message: "path is already bound to another project" } }),
  });
  const err = await rebindProject("prj_0123456789abcdef0123456789abcdef", "/tmp/taken", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(errorText(err), "path is already bound to another project");
});

// --- listProjects: the registry read half of the #2456 union -------------------
//
// The client ∪s these roots with the projects it derives from live sessions + tasks,
// so a registered-but-sessionless project still shows in the switcher and is
// creatable-into. See project.test.ts for the union derivation itself.

test("listProjects reads the registry with an empty body", async () => {
  const cap = stubFetch();
  await listProjects("tok");
  assert.ok(cap.url.endsWith("/v1/ListProjects"), `posted to ${cap.url}`);
  assert.deepEqual(cap.body, {}, "ListProjects takes no arguments — the body is empty");
  assert.equal(cap.auth, "Bearer tok");
});

test("listProjects returns the daemon's registered projects", async () => {
  stubFetchResponse({
    ok: true,
    status: 200,
    json: async () => ({
      data: {
        projects: [
          { id: "prj_1", checkout_id: "chk_1", root: "/repos/a", relative_root: ".", path_exists: true },
          { id: "prj_2", checkout_id: "chk_2", root: "/repos/b", relative_root: ".", path_exists: false },
        ],
      },
      error: null,
    }),
  });
  const projects = await listProjects("tok");
  assert.equal(projects.length, 2);
  assert.deepEqual(
    projects.map((p) => p.root),
    ["/repos/a", "/repos/b"],
    "the roots the union consumes come back intact",
  );
  assert.equal(projects[1]!.path_exists, false, "a registered repo whose path is gone still reports");
});

test("listProjects tolerates a null/absent projects array", async () => {
  // The daemon marshals an empty registry as `null` (a nil Go slice), so the client
  // must read that as [] rather than crash the switcher's union on `null.map`.
  stubFetchResponse({
    ok: true,
    status: 200,
    json: async () => ({ data: { projects: null }, error: null }),
  });
  assert.deepEqual(await listProjects("tok"), [], "an empty registry is an empty list, not a throw");
});

// --- config assistant (#2467) ----------------------------------------------

test("spawnConfigAssistant POSTs /v1/config-assistant with an empty body and the bearer token", async () => {
  const cap = stubFetch();
  await spawnConfigAssistant("tok-1");
  assert.equal(cap.url, "/v1/config-assistant", "posts to the config-assistant route");
  assert.deepEqual(cap.body, {}, "the body is empty — the daemon builds the whole request server-side");
  assert.equal(cap.auth, "Bearer tok-1");
});

test("spawnConfigAssistant surfaces a 409 as a retryable ApiError (create raced a reap)", async () => {
  stubFetchResponse({
    ok: false,
    status: 409,
    statusText: "Conflict",
    json: async () => ({ data: null, error: { message: "config assistant creation was aborted; retry" } }),
  });
  const err = await spawnConfigAssistant("tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 409, "the pane retries the POST on a 409, so the status must survive");
});

test("spawnConfigAssistant surfaces a 503 (assistant absent from this build)", async () => {
  stubFetchResponse({
    ok: false,
    status: 503,
    statusText: "Service Unavailable",
    json: async () => ({ data: null, error: { message: "config assistant is not available in this build" } }),
  });
  const err = await spawnConfigAssistant("tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 503);
});

test("reapConfigAssistant issues a DELETE to /v1/config-assistant with the bearer token", async () => {
  let method = "";
  let url = "";
  let auth: string | undefined;
  let contentType: string | undefined;
  let body: unknown;
  (globalThis as { fetch: unknown }).fetch = async (u: string, init: RequestInit): Promise<Response> => {
    method = String(init.method);
    url = u;
    auth = (init.headers as Record<string, string>).Authorization;
    contentType = (init.headers as Record<string, string>)["Content-Type"];
    body = init.body;
    return { ok: true, status: 200, statusText: "OK", json: async () => ({ data: {}, error: null }) } as unknown as Response;
  };
  await reapConfigAssistant("tok-2");
  assert.equal(method, "DELETE");
  assert.equal(url, "/v1/config-assistant");
  assert.equal(auth, "Bearer tok-2");
  assert.equal(contentType, "application/json", "the daemon's TCP listener refuses an untyped DELETE");
  assert.equal(body, "{}");
});

test("reapConfigAssistant throws ApiError on a non-2xx so a caller that cares can see it", async () => {
  stubFetchResponse({
    ok: false,
    status: 500,
    statusText: "Internal Server Error",
    json: async () => ({ data: null, error: { message: "reap failed" } }),
  });
  const err = await reapConfigAssistant("tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError);
  assert.equal(err.status, 500);
});

test("reapConfigAssistant omits the Authorization header for a tokenless client", async () => {
  let hadAuth = true;
  (globalThis as { fetch: unknown }).fetch = async (_u: string, init: RequestInit): Promise<Response> => {
    hadAuth = "Authorization" in (init.headers as Record<string, string>);
    return { ok: true, status: 200, statusText: "OK", json: async () => ({ data: {}, error: null }) } as unknown as Response;
  };
  await reapConfigAssistant("");
  assert.equal(hadAuth, false, 'a tokenless ("") client sends no Authorization header (#1696)');
});

// --- the Add-project picker's read (#2788) ---------------------------------

test("listDirectory asks the daemon to browse a path on ITS filesystem", async () => {
  const cap = stubFetch();
  await listDirectory("/work", "tok");

  assert.equal(cap.url, "/v1/ListDirectory");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.body.path, "/work", "the path is sent verbatim — the daemon owns resolution");
});

test("listDirectory sends an empty path to mean 'start at the daemon's home'", async () => {
  const cap = stubFetch();
  await listDirectory("", "tok");
  assert.equal(cap.body.path, "", "the browser has no idea what the daemon host's home is");
});

test("listDirectory REJECTS a refused directory rather than resolving to an empty listing", async () => {
  // The whole point of the endpoint's error contract. If this ever resolved, the
  // picker would render "No subdirectories here." over a directory it was simply
  // not allowed to read — a confident wrong answer about the user's own disk.
  stubFetchResponse({
    ok: false,
    status: 500,
    statusText: "Internal Server Error",
    json: async () => ({ data: null, error: { message: "cannot read /work/locked: permission denied" } }),
  });
  const err = await listDirectory("/work/locked", "tok").then(
    () => null,
    (e: unknown) => e,
  );
  assert.ok(err instanceof ApiError, "a refusal must reach the caller as an error");
  assert.equal(err.message, "cannot read /work/locked: permission denied", "the daemon's own reason, verbatim");
});

// --- fetchPreviewOrigin (#1856 step 3b) -------------------------------------
//
// The per-tab preview origin is an ENHANCEMENT over the same-origin mirror every
// release before this one used. So the contract that matters most is what happens
// when it is unavailable: every failure mode must resolve to "", which the caller
// reads as "keep the mirror". A throw, or a stray undefined, would cost the user a
// working preview to gain a nicer one.

/** Stubs global.fetch with a single canned response for the preview-auth probe. */
function stubPreviewAuth(resp: Partial<Response> & { json?: () => Promise<unknown> }): { url: string; auth?: string } {
  const cap: { url: string; auth?: string } = { url: "" };
  (globalThis as { fetch: unknown }).fetch = async (url: string, init: RequestInit): Promise<Response> => {
    cap.url = url;
    cap.auth = (init.headers as Record<string, string> | undefined)?.Authorization;
    return resp as unknown as Response;
  };
  return cap;
}

test("fetchPreviewOrigin returns the daemon's origin and sends the bearer", async () => {
  const cap = stubPreviewAuth({
    ok: true,
    status: 200,
    json: async () => ({ data: { origin: "http://afabc.localhost:8444" }, error: null }),
  });
  assert.equal(await fetchPreviewOrigin("sess 1", "tab/2", "tok"), "http://afabc.localhost:8444");
  assert.equal(cap.url, "/v1/preview-auth?session=sess%201&tab=tab%2F2", "ids must be encoded, not concatenated");
  assert.equal(cap.auth, "Bearer tok");
});

test("fetchPreviewOrigin omits Authorization for a tokenless client", async () => {
  const cap = stubPreviewAuth({
    ok: true,
    status: 200,
    json: async () => ({ data: { origin: "http://afabc.localhost:8444" }, error: null }),
  });
  await fetchPreviewOrigin("s", "t", "");
  assert.equal(cap.auth, undefined, "an empty token is the no-credential sentinel, not a bogus 'Bearer '");
});

test("fetchPreviewOrigin: an unbound preview listener yields '' — the mirror stands", async () => {
  stubPreviewAuth({ ok: true, status: 200, json: async () => ({ data: { origin: "" }, error: null }) });
  assert.equal(await fetchPreviewOrigin("s", "t", "tok"), "");
});

test("fetchPreviewOrigin: every failure degrades to '' rather than throwing", async () => {
  // A non-2xx (an older daemon with no such route, a 401).
  stubPreviewAuth({ ok: false, status: 404, json: async () => ({ data: null, error: "unknown route" }) });
  assert.equal(await fetchPreviewOrigin("s", "t", "tok"), "");

  // A 200 whose envelope carries an error.
  stubPreviewAuth({ ok: true, status: 200, json: async () => ({ data: null, error: "boom" }) });
  assert.equal(await fetchPreviewOrigin("s", "t", "tok"), "");

  // A body that is not the expected shape.
  stubPreviewAuth({ ok: true, status: 200, json: async () => ({ data: {}, error: null }) });
  assert.equal(await fetchPreviewOrigin("s", "t", "tok"), "");

  // A transport failure.
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => {
    throw new TypeError("network down");
  };
  assert.equal(await fetchPreviewOrigin("s", "t", "tok"), "");
});

test("create refusal provenance distinguishes daemon rejection from lost or gateway replies", async () => {
  for (const status of [400, 500, 503]) {
    stubFetchResponse({ ok: false, status, json: async () => ({ data: null, error: { message: "refused", daemon_rejected: true } }) });
    await assert.rejects(createSession(createInput(), "tok"), error =>
      error instanceof ApiError && error.daemonRejected && error.message === "refused");
  }
  for (const status of [502, 504]) {
    stubFetchResponse({ ok: false, status, json: async () => { throw new SyntaxError("truncated gateway response"); } });
    await assert.rejects(createSession(createInput(), "tok"), error =>
      error instanceof ApiError && !error.daemonRejected);
  }
  (globalThis as { fetch: unknown }).fetch = async () => { throw new TypeError("response lost"); };
  await assert.rejects(createSession(createInput(), "tok"), error =>
    error instanceof ApiError && !error.daemonRejected && isMutationOutcomeUncertain(error));
});


test("JSON gateway error envelopes cannot establish rejection or committed mutation outcomes", async () => {
  for (const status of [502, 504]) {
    for (const code of [undefined, "mutation_committed"]) {
      stubFetchResponse({ ok: false, status, json: async () => ({
        data: null, error: { message: "Upstream response unavailable", code, daemon_rejected: true },
      }) });
      await assert.rejects(archiveSession("stable-id", "session", "tok"), error => {
        assert.ok(error instanceof ApiError);
        assert.equal(error.daemonRejected, false);
        assert.equal(error.message, "Upstream response unavailable");
        assert.equal(isMutationOutcomeUncertain(error), true);
        assert.equal(isMutationCommittedError(error), false);
        return true;
      });
    }
  }
});

test("structured daemon lifecycle refusals remain definitive and retryable", async () => {
  for (const status of [400, 500, 503]) {
    stubFetchResponse({ ok: false, status, json: async () => ({
      data: null, error: { message: "The daemon refused the operation", daemon_rejected: true },
    }) });
    await assert.rejects(killSession("stable-id", "session", "tok"), error => {
      assert.ok(error instanceof ApiError);
      assert.equal(error.daemonRejected, true);
      assert.equal(isMutationOutcomeUncertain(error), false);
      return true;
    });
  }
});

for (const status of [500, 503]) {
  test(`an unmarked JSON ${status} proxy reply leaves the mutation outcome uncertain`, async () => {
    stubFetchResponse({ ok: false, status, json: async () => ({
      data: null, error: { message: "Upstream response unavailable" },
    }) });
    await assert.rejects(createSession(createInput(), "tok"), error => {
      assert.ok(error instanceof ApiError);
      assert.equal(error.daemonRejected, false);
      assert.equal(isMutationOutcomeUncertain(error), true);
      return true;
    });
  });
}

test("only a boolean daemon marker establishes rejection, and committed outcomes still win", async () => {
  for (const daemon_rejected of [false, "true", 1]) {
    stubFetchResponse({ ok: false, status: 503, json: async () => ({
      data: null, error: { message: "unknown origin", daemon_rejected },
    }) });
    await assert.rejects(archiveSession("stable-id", "session", "tok"), error => {
      assert.ok(error instanceof ApiError);
      assert.equal(error.daemonRejected, false);
      assert.equal(isMutationOutcomeUncertain(error), true);
      return true;
    });
  }
  for (const status of [500, 502, 504]) {
    stubFetchResponse({ ok: false, status, json: async () => ({
      data: null, error: { message: "committed", daemon_rejected: true, code: "mutation_committed" },
    }) });
    await assert.rejects(archiveSession("stable-id", "session", "tok"), error => {
      assert.ok(error instanceof ApiError);
      assert.equal(error.daemonRejected, false);
      assert.equal(isMutationOutcomeUncertain(error), true);
      return true;
    });
  }
});

test("handoffSession sends an operator-selected account with optional agent", async () => {
 const cap = stubFetch();
 await handoffSession("id", "feature", "", "tok", "personal");
 assert.equal(cap.body.account, "personal");
 assert.equal(cap.body.to, "");
});

// --- fetchEditorPortOrigin (W5.2) -------------------------------------------

test("fetchEditorPortOrigin POSTs with the bearer and returns origin and bootstrap URL", async () => {
  const cap: { url: string; method?: string; auth?: string; contentType?: string; body?: unknown } = { url: "" };
  (globalThis as { fetch: unknown }).fetch = async (url: string, init: RequestInit): Promise<Response> => {
    cap.url = url;
    cap.method = init.method;
    cap.auth = (init.headers as Record<string, string> | undefined)?.Authorization;
    cap.contentType = (init.headers as Record<string, string> | undefined)?.["Content-Type"];
    cap.body = init.body;
    return {
      ok: true,
      status: 200,
      json: async () => ({
        data: { origin: "https://box.ts.net:9100", bootstrap_url: "https://box.ts.net:9100/_af/editor-bootstrap?t=x" },
        error: null,
      }),
    } as unknown as Response;
  };
  const got = await fetchEditorPortOrigin("sess 1", "tok");
  assert.deepEqual(got, {
    origin: "https://box.ts.net:9100",
    bootstrapUrl: "https://box.ts.net:9100/_af/editor-bootstrap?t=x",
  });
  assert.equal(cap.url, "/v1/editor-origin?session=sess%201");
  assert.equal(cap.method, "POST", "minting allocates, so it must not be a GET");
  assert.equal(cap.auth, "Bearer tok");
  assert.equal(cap.contentType, "application/json", "the daemon's TCP listener refuses an untyped POST");
  assert.equal(cap.body, "{}");
});

test("fetchEditorPortOrigin is null when the feature is off or the call fails", async () => {
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> =>
    ({ ok: false, status: 404, json: async () => ({ error: "off" }) }) as unknown as Response;
  assert.equal(await fetchEditorPortOrigin("s", ""), null);
  (globalThis as { fetch: unknown }).fetch = async (): Promise<Response> => {
    throw new Error("network");
  };
  assert.equal(await fetchEditorPortOrigin("s", ""), null);
});
