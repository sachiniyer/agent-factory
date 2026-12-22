// Tests for the single-project IA core (redesign PR2): deriving the switcher's
// project summaries (from sessions AND tasks), scoping a session list to one project,
// picking a sensible default, and reconciling the selection when the session/task set
// changes. Pure like sessions.ts / nav.ts — no DOM, no daemon — so the derivation and
// fallback rules are pinned independently of the shell wiring.

import { test } from "node:test";
import assert from "node:assert/strict";

import {
  defaultProject,
  deleteProjectStatement,
  pickerProjects,
  projectMeta,
  projectName,
  projectDeletionBreakdown,
  projectSummaries,
  reconcileProject,
  sameDeleteProjectStatement,
  scopeToProject,
} from "./project.js";
import { deleteProjectMessage } from "./modals.js";
import { pickSelection } from "./sessions.js";
import { isArchived } from "./status.js";
import { Liveness, type SessionData, type TaskData } from "./types.js";

function sess(title: string, over: Partial<SessionData> = {}): SessionData {
  return { title, branch: "b", liveness: Liveness.Ready, ...over };
}

/** A live "working" session (a spinning status dot). */
function working(title: string, root: string, created = "2026-01-01T00:00:00Z"): SessionData {
  return sess(title, { id: title, worktree: { repo_path: root }, liveness: Liveness.Running, created_at: created });
}

/** A live "ready" session. */
function ready(title: string, root: string, created = "2026-01-01T00:00:00Z"): SessionData {
  return sess(title, { id: title, worktree: { repo_path: root }, liveness: Liveness.Ready, created_at: created });
}

/** An archived session. */
function archived(title: string, root: string, created = "2026-01-01T00:00:00Z"): SessionData {
  return sess(title, { id: title, worktree: { repo_path: root }, liveness: Liveness.Archived, created_at: created });
}

/** A task in a project. */
function task(id: string, root: string, created = "2026-01-01T00:00:00Z"): TaskData {
  return { id, prompt: "p", project_path: root, program: "", enabled: true, created_at: created };
}

test("projectName: the repo basename is the compact switcher label", () => {
  assert.equal(projectName("/home/me/src/agent-factory"), "agent-factory");
  assert.equal(projectName("/home/me/src/agent-factory/"), "agent-factory", "trailing slash trimmed");
});

test("projectSummaries: groups by repo root, sorted by path, with counts", () => {
  const s = projectSummaries(
    [working("a", "/repos/b"), ready("c", "/repos/a"), working("d", "/repos/b"), archived("e", "/repos/b")],
    [],
  );
  assert.deepEqual(
    s.map((p) => p.root),
    ["/repos/a", "/repos/b"],
    "sorted by path",
  );
  const b = s[1];
  assert.equal(b?.liveCount, 2, "two live sessions in /repos/b (the archived one excluded from live)");
  assert.equal(b?.workingCount, 2, "both live /repos/b sessions are working");
  assert.equal(b?.totalCount, 3, "totalCount includes the archived row");
});

test("projectSummaries: an ARCHIVED-only repo is NOT a project (matches the daemon's live-only contract)", () => {
  const s = projectSummaries([archived("gone", "/repos/shelved")], []);
  assert.equal(s.length, 0, "an all-archived repo with no tasks drops out — no stale entry / no-op delete");
});

test("projectSummaries: a TASK-only repo IS a project (Fix 1: reachable via its tasks)", () => {
  const s = projectSummaries([], [task("t1", "/repos/tasked")]);
  assert.equal(s.length, 1, "a repo with a task but no session still lists as a project");
  assert.equal(s[0]?.liveCount, 0);
  assert.equal(s[0]?.taskCount, 1);
  assert.equal(projectMeta(s[0]!), "1 task");
});

test("projectSummaries: a repo counted once whether it has sessions, tasks, or both", () => {
  const s = projectSummaries([ready("a", "/repos/x")], [task("t1", "/repos/x"), task("t2", "/repos/x")]);
  assert.equal(s.length, 1);
  assert.equal(s[0]?.liveCount, 1);
  assert.equal(s[0]?.taskCount, 2);
});

test("projectSummaries: sessions/tasks without a repo root are skipped", () => {
  assert.equal(projectSummaries([sess("orphan", { id: "1" })], [task("t", "")]).length, 0);
});

test("projectMeta: the cross-project glance pluralizes and shows the working count", () => {
  assert.equal(projectMeta(projectSummaries([ready("a", "/r")], [])[0]!), "1 session");
  assert.equal(projectMeta(projectSummaries([ready("a", "/r"), ready("b", "/r")], [])[0]!), "2 sessions");
  assert.equal(
    projectMeta(projectSummaries([working("a", "/r"), ready("b", "/r")], [])[0]!),
    "2 sessions · 1 working",
  );
});

test("pickerProjects: the UNION of session repos and task repos, sorted (a task-only repo is targetable)", () => {
  const roots = pickerProjects(
    [ready("a", "/repos/sess"), archived("b", "/repos/arch")],
    [task("t1", "/repos/tasked"), task("t2", "/repos/sess")],
  );
  assert.deepEqual(
    roots,
    ["/repos/arch", "/repos/sess", "/repos/tasked"],
    "includes the task-only repo AND an archived-only session repo, deduped + sorted",
  );
  assert.deepEqual(pickerProjects([], []), [], "nothing to target with no sessions and no tasks");
});

test("scopeToProject: only the selected repo's sessions (live + archived); null → none", () => {
  const all = [ready("a", "/x"), ready("b", "/y"), archived("c", "/x")];
  assert.deepEqual(
    scopeToProject(all, "/x").map((s) => s.title),
    ["a", "c"],
    "includes the archived row of the scoped repo",
  );
  assert.deepEqual(scopeToProject(all, null), [], "no project selected scopes to nothing");
});

test("defaultProject: the most-recently-active (latest created_at) live session's repo", () => {
  const all = [
    ready("old", "/repos/old", "2026-01-01T00:00:00Z"),
    ready("new", "/repos/new", "2026-06-01T00:00:00Z"),
  ];
  assert.equal(defaultProject(all, []), "/repos/new");
  assert.equal(defaultProject([], []), null, "no sessions, no tasks → no default");
});

test("defaultProject: falls back to a task-only project when nothing is live", () => {
  // An archived-only repo is NOT a project, so the default lands on the task project.
  assert.equal(defaultProject([archived("a", "/repos/shelved")], [task("t", "/repos/tasked")]), "/repos/tasked");
});

test("reconcileProject: keeps a still-valid current selection", () => {
  const all = [ready("a", "/x"), ready("b", "/y")];
  assert.equal(reconcileProject(all, [], null, "/y"), "/y", "current wins when still a real project");
});

test("reconcileProject: resumes the persisted choice when current is stale/absent", () => {
  const all = [ready("a", "/x"), ready("b", "/y")];
  assert.equal(reconcileProject(all, [], "/y", null), "/y", "persisted resumes on a fresh load");
  assert.equal(reconcileProject(all, [], "/y", "/gone"), "/y", "a vanished current falls back to persisted");
});

test("reconcileProject: a persisted task-only project resolves once its tasks load", () => {
  // Before tasks load (tasks=[]) the persisted task-only repo isn't valid yet, so it
  // falls back; once the tasks arrive it becomes selectable and persisted wins.
  assert.equal(reconcileProject([ready("a", "/x")], [], "/tasked", null), "/x", "falls back before tasks load");
  assert.equal(
    reconcileProject([ready("a", "/x")], [task("t", "/tasked")], "/tasked", null),
    "/tasked",
    "resolves to the task-only project once its task is known",
  );
});

test("reconcileProject: falls back to the default when neither current nor persisted is valid", () => {
  const all = [ready("a", "/x", "2026-01-01T00:00:00Z"), ready("b", "/y", "2026-06-01T00:00:00Z")];
  assert.equal(reconcileProject(all, [], "/gone", "/also-gone"), "/y", "the most-recently-active project");
  assert.equal(reconcileProject([], [], "/gone", "/gone"), null, "no projects → null");
});

test("reconcileProject: a project whose last live session archived AND has no tasks drops (goes away)", () => {
  // Deleting a project archives its live sessions; with no tasks it is no longer a
  // project, so the selection falls back — the "actually goes away" delete behavior.
  const before = [ready("a", "/x"), ready("b", "/y", "2026-06-01T00:00:00Z")];
  assert.equal(reconcileProject(before, [], null, "/x"), "/x");
  const afterDelete = [archived("a", "/x"), ready("b", "/y", "2026-06-01T00:00:00Z")];
  assert.equal(reconcileProject(afterDelete, [], null, "/x"), "/y", "the archived-only /x is gone; falls back to /y");
});

// --- the deep-link visit hold (#6178 / #6209 / #7057) ------------------------
//
// A deep link (#/session/<id>) to an archived session in a repo with no live
// session, no task, and no registration adopts that archived row, selects it, and
// switches the project to its repo (resolveArchivedRoute + resolveRoute). The #1735
// rule excludes an archived-only repo from the switcher (projectSummaries), so
// without a hold the next projection commit's reconcileProject demotes the scope and
// applySessions' scope-drop clears the selection the visit just built — silently
// losing the deep link (and, via the render's hash sync, erasing #/session/<id>).
// reconcileProject's visitedRoot holds the visit: the repo stays the scoped project
// (so the row stays selected and visible) without ever appearing in the switcher.

test("reconcileProject: a visited archived-only root is held for the visit, not demoted", () => {
  const sessions = [archived("a", "/repo-a")];
  // Without the visit the repo is invalid and reconciles away (#1735 demotion).
  assert.equal(reconcileProject(sessions, [], "/repo-a", "/repo-a"), null, "no visit ⇒ archived-only demoted");
  assert.equal(reconcileProject(sessions, [], null, "/repo-a"), null, "current only is also demoted");
  // With the visit, both the current and the persisted choice hold.
  assert.equal(reconcileProject(sessions, [], null, "/repo-a", [], "/repo-a"), "/repo-a", "the visited current holds");
  assert.equal(reconcileProject(sessions, [], "/repo-a", null, [], "/repo-a"), "/repo-a", "the visited persisted holds");
  assert.equal(
    reconcileProject(sessions, [], "/repo-a", "/repo-a", [], "/repo-a"),
    "/repo-a",
    "both current and persisted hold",
  );
});

test("reconcileProject: visitedRoot holds only the visited repo, not an unrelated archived-only one", () => {
  // visitedRoot names ONE repo the visit is on; it must not make a DIFFERENT
  // archived-only repo valid. A current/persisted pointing at /other (also
  // archived-only, not the visit) still demotes, exactly as the delete flow requires.
  const sessions = [archived("a", "/repo-a"), archived("b", "/other")];
  assert.equal(
    reconcileProject(sessions, [], null, "/other", [], "/repo-a"),
    null,
    "an unvisited current /other still demotes",
  );
  assert.equal(
    reconcileProject(sessions, [], "/other", null, [], "/repo-a"),
    null,
    "an unvisited persisted /other still demotes",
  );
});

test("reconcileProject: visitedRoot holds the reconcile but does NOT list the repo in the switcher", () => {
  // The hold is reconcile-only. projectSummaries (the switcher's source) takes no
  // visitedRoot and still excludes the archived-only repo, so the menu never shows a
  // stale entry whose delete would be a silent no-op (#1735).
  assert.equal(projectSummaries([archived("a", "/repo-a")], []).length, 0, "the switcher still hides it");
  assert.equal(
    reconcileProject([archived("a", "/repo-a")], [], null, "/repo-a", [], "/repo-a"),
    "/repo-a",
    "but the reconcile holds it as the scoped project",
  );
});

test("applySessions selection contract: a deep-link visit survives the resync; a delete does not", () => {
  // Replicates applySessions' exact reconcile + scope-drop steps against the REAL
  // reconcileProject and pickSelection (isArchived), isolating the deep-link visit
  // hold from the daemon/stream wiring index.ts can't be imported without. A visit
  // (visitId set to the archived row) holds its repo and selection across a snapshot
  // commit; the SAME projection WITHOUT a visit (a row that was live and got archived
  // by a delete, never deep-linked) demotes and clears, exactly as the delete flow
  // must — so the hold cannot mask the #1735 "actually goes away" behavior.
  const repoA = [archived("arch-a", "/repo-a", "2026-01-01T00:00:00Z")];
  const twoRepos = [
    archived("arch-a", "/repo-a", "2026-01-01T00:00:00Z"),
    ready("live", "/repo-b", "2026-06-01T00:00:00Z"),
  ];

  /** applySessions' selection-reconcile steps, with `visitId` simulating the tracker. */
  function apply(
    sessions: SessionData[],
    persisted: string | null,
    current: string | null,
    prevSel: string | null,
    visit: string | null,
  ): { selectedProject: string | null; selectedId: string | null; visitId: string | null } {
    const selectedId = pickSelection(sessions, prevSel);
    const visited = visit && selectedId === visit ? sessions.find((s) => s.id === visit && isArchived(s)) : null;
    const visitedRoot = visited?.worktree?.repo_path ?? null;
    const selectedProject = reconcileProject(sessions, [], persisted, current, [], visitedRoot);
    let sel = selectedId;
    if (sel) {
      const s = sessions.find((x) => x.id === sel);
      if (s && s.worktree?.repo_path !== selectedProject) sel = null;
    }
    return { selectedProject, selectedId: sel, visitId: visitedRoot ? visit : null };
  }

  // 1. Deep-link visit to an archived-only repo. switchProject persisted and set the
  //    repo as current; the visit target is selected. The resync commits while the
  //    visit is active: scope + selection HOLD, and the visit persists to the next
  //    commit. (Before the fix: selectedProject=null, selectedId=null — the bug.)
  const held = apply(repoA, "/repo-a", "/repo-a", "arch-a", "arch-a");
  assert.equal(held.selectedProject, "/repo-a", "the visited repo stays scoped");
  assert.equal(held.selectedId, "arch-a", "the visited row stays selected");
  assert.equal(held.visitId, "arch-a", "the visit persists to the next commit");
  // A second projection commit (a later event/resync) still holds.
  const heldAgain = apply(repoA, "/repo-a", "/repo-a", held.selectedId, held.visitId);
  assert.equal(heldAgain.selectedId, "arch-a", "the visit holds across a second projection commit");

  // 2. The SAME archived-only projection but with no visit (the row was live and got
  //    archived by a delete, never deep-linked): demote and clear, as #1735 expects.
  const demoted = apply(repoA, "/repo-a", "/repo-a", "arch-a", null);
  assert.equal(demoted.selectedProject, null, "no visit ⇒ the archived-only repo demotes");
  assert.equal(demoted.selectedId, null, "no visit ⇒ the selection is cleared");
  assert.equal(demoted.visitId, null, "no visit is tracked");

  // 3. With a second valid project, the no-visit demotion lands on it (the delete
  //    flow's "actually goes away"), while the visit never exposes /repo-a to the
  //    switcher.
  const demotedWithOther = apply(twoRepos, "/repo-a", "/repo-a", "arch-a", null);
  assert.notEqual(demotedWithOther.selectedProject, "/repo-a", "no visit ⇒ reconciles OFF the archived-only repo");
  assert.equal(demotedWithOther.selectedId, null, "the stale selection clears");

  // 4. The visit ends when the selection moves off the visited row (a rail click to
  //    another session): the next commit no longer holds /repo-a, and visitId clears.
  const movedOn = apply(twoRepos, "/repo-b", "/repo-b", "live", "arch-a");
  assert.notEqual(movedOn.selectedProject, "/repo-a", "moving off the visit drops the hold");
  assert.equal(movedOn.selectedId, "live", "the new selection is kept on its own (valid) repo");
  assert.equal(movedOn.visitId, null, "the visit ends with the selection");

  // 5. The visit ends when the visited row is killed (removed from the projection).
  const killed = apply([], "/repo-a", "/repo-a", "arch-a", "arch-a");
  assert.equal(killed.selectedId, null, "killed row's selection is cleared");
  assert.equal(killed.visitId, null, "the visit ends when its row is gone");
});

// --- the #2456 registry union -----------------------------------------------
//
// projectSummaries / pickerProjects take a third input: the roots the daemon's project
// registry carries (listProjects). A registered root is ALWAYS a project even with no
// session and no task — this is what makes a freshly "+ Add project"ed empty repo show
// in the switcher and be creatable-into before any session exists.

test("projectSummaries: a registered-but-sessionless repo IS a project (the empty add lands)", () => {
  const s = projectSummaries([], [], ["/repos/fresh"]);
  assert.equal(s.length, 1, "the registered repo is a project on its own");
  assert.equal(s[0]!.root, "/repos/fresh");
  assert.equal(s[0]!.liveCount, 0);
  assert.equal(s[0]!.totalCount, 0);
  assert.equal(s[0]!.taskCount, 0);
  assert.equal(projectMeta(s[0]!), "no sessions yet", "the empty project reads its zero-state glance");
});

test("projectSummaries: a registered repo with ONLY archived sessions is still a project", () => {
  // Registration is a durable opt-in that OUTRANKS the archived-only exclusion: an
  // archived-only repo normally drops, but once registered it stays (with its archived
  // session counted in totalCount).
  const withRegistry = projectSummaries([archived("old", "/repos/shelved")], [], ["/repos/shelved"]);
  assert.equal(withRegistry.length, 1, "the registration keeps the archived-only repo listed");
  assert.equal(withRegistry[0]!.liveCount, 0);
  assert.equal(withRegistry[0]!.totalCount, 1, "the archived session still counts toward the total");
  // Without the registration it would drop, exactly as before.
  assert.equal(projectSummaries([archived("old", "/repos/shelved")], []).length, 0);
});

test("projectSummaries: registered roots union with session/task roots, deduped and sorted", () => {
  const s = projectSummaries([ready("a", "/repos/b")], [task("t", "/repos/c")], ["/repos/a", "/repos/b"]);
  assert.deepEqual(
    s.map((p) => p.root),
    ["/repos/a", "/repos/b", "/repos/c"],
    "a registered root already backed by a session (/repos/b) is not duplicated; the union is sorted",
  );
});

test("pickerProjects: a registered-but-sessionless repo is a valid new-session / new-task target", () => {
  assert.deepEqual(
    pickerProjects([], [], ["/repos/fresh"]),
    ["/repos/fresh"],
    "without this, the New session modal would refuse to create into the repo the user just added",
  );
  assert.deepEqual(
    pickerProjects([ready("a", "/repos/x")], [], ["/repos/x", "/repos/y"]),
    ["/repos/x", "/repos/y"],
    "session and registered roots union, deduped and sorted",
  );
});

test("reconcileProject: a registered-only current selection is NOT reconciled away", () => {
  // The user adds a project, it becomes the selection; with no session or task it must
  // remain valid, or the very next reconcile (a session event elsewhere) would kick
  // them off the project they just added.
  assert.equal(
    reconcileProject([ready("a", "/repos/x")], [], null, "/repos/fresh", ["/repos/fresh"]),
    "/repos/fresh",
    "the registered current stays selected",
  );
  assert.equal(
    reconcileProject([ready("a", "/repos/x")], [], "/repos/fresh", null, ["/repos/fresh"]),
    "/repos/fresh",
    "a persisted registered choice resumes on load",
  );
});

test("defaultProject: with only registered roots (no sessions, no tasks), opens on the first by path", () => {
  assert.equal(
    defaultProject([], [], ["/repos/z", "/repos/a"]),
    "/repos/a",
    "a client with only registered empty projects still opens on one rather than null",
  );
  // A live session still wins the default over a registered-only repo.
  assert.equal(
    defaultProject([ready("s", "/repos/live", "2026-06-01T00:00:00Z")], [], ["/repos/a"]),
    "/repos/live",
    "the most-recently-active live session's repo is still the preferred default",
  );
});

test("project deletion counts only this root's non-archived regular and external sessions", () => {
  const sessions = [
    sess("regular", { worktree: { repo_path: "/a" } }),
    sess("here", { worktree: { repo_path: "/a", external_worktree: true } }),
    sess("legacy-external", { worktree: { repo_path: "/a", external_worktree: true } }),
    sess("archived", { liveness: Liveness.Archived, worktree: { repo_path: "/a", external_worktree: true } }),
    sess("other", { worktree: { repo_path: "/b", external_worktree: true } }),
  ];
  assert.deepEqual(projectDeletionBreakdown(sessions, "/a"), { sessionCount: 1, inPlaceCount: 2 });
  assert.deepEqual(projectDeletionBreakdown(sessions, "/empty"), { sessionCount: 0, inPlaceCount: 0 });
});

// #7201: the delete-project confirmation states its counts as the terms of a
// destructive action, so it states only counts an open, re-read, complete
// projection observed — otherwise a reason, and never "No live sessions".
test("delete-project statement states counts only from an observed, complete projection", () => {
  const sessions = [
    sess("regular", { worktree: { repo_path: "/a" } }),
    sess("here", { worktree: { repo_path: "/a", external_worktree: true } }),
  ];
  const view = { sessions, live: "open", skippedRepos: [] };
  assert.deepEqual(deleteProjectStatement(view, true, "/a"), { checked: true, sessionCount: 1, inPlaceCount: 1 });
  assert.deepEqual(deleteProjectStatement(view, true, "/empty"), { checked: true, sessionCount: 0, inPlaceCount: 0 });

  for (const live of ["connecting", "reconnecting"]) {
    assert.deepEqual(deleteProjectStatement({ ...view, live }, true, "/a"),
      { checked: false, reason: "the live connection is down" }, `stream ${live}`);
    // An empty-looking project is exactly the case a stale list would call idle.
    assert.equal(deleteProjectStatement({ ...view, live }, true, "/empty").checked, false, `stream ${live}, empty`);
  }
  assert.deepEqual(deleteProjectStatement(view, false, "/a"),
    { checked: false, reason: "the session list is still catching up with the daemon" },
    "an open stream whose re-read has not landed is not observed yet");
  assert.deepEqual(deleteProjectStatement({ ...view, skippedRepos: [{ repo_id: "x" }] }, true, "/a"),
    { checked: false, reason: "the daemon could not load 1 repo, so some sessions are hidden" });
  assert.deepEqual(deleteProjectStatement({ ...view, skippedRepos: [{ repo_id: "x" }, { repo_id: "y" }] }, true, "/empty"),
    { checked: false, reason: "the daemon could not load 2 repos, so some sessions are hidden" },
    "a skip anywhere makes every project's count unreliable, as in the TUI (#6986)");
});

test("delete-project statements compare by what they say", () => {
  const counts = (sessionCount: number, inPlaceCount: number) => ({ checked: true as const, sessionCount, inPlaceCount });
  const unchecked = (reason: string) => ({ checked: false as const, reason });
  assert.equal(sameDeleteProjectStatement(counts(1, 0), counts(1, 0)), true);
  assert.equal(sameDeleteProjectStatement(counts(1, 0), counts(2, 0)), false);
  assert.equal(sameDeleteProjectStatement(counts(1, 0), counts(1, 1)), false);
  assert.equal(sameDeleteProjectStatement(unchecked("a"), unchecked("a")), true);
  assert.equal(sameDeleteProjectStatement(unchecked("a"), unchecked("b")), false);
  assert.equal(sameDeleteProjectStatement(unchecked("a"), counts(0, 0)), false);
  assert.equal(sameDeleteProjectStatement(counts(0, 0), unchecked("a")), false);
});

test("the delete-project message states no count for an unchecked statement", () => {
  const message = deleteProjectMessage({ checked: false, reason: "the live connection is down" });
  assert.equal(message, "Could not check live sessions — the live connection is down. You can delete once the session counts are current.");
  assert.doesNotMatch(message, /No live sessions|Archive|ended permanently/);

  assert.match(deleteProjectMessage({ checked: true, sessionCount: 0, inPlaceCount: 0 }), /^No live sessions to archive\./);
  assert.match(deleteProjectMessage({ checked: true, sessionCount: 1, inPlaceCount: 0 }), /^Archive 1 session and remove the project\./);
  const mixed = deleteProjectMessage({ checked: true, sessionCount: 2, inPlaceCount: 1 });
  assert.match(mixed, /^1 in-place session is ended permanently/);
  assert.match(mixed, /Archive 2 regular sessions/);
});
