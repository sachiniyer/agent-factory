// The app's "needs you" count against the cases the daemon's badge count is
// tested on (daemon/testdata/needs_you.json, daemon/web_notify_count_test.go):
// the icon and the open app use one rule (#8796).

import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

import { markOpenQuestions, matchQuestions, type QuestionView } from "./questions.js";
import { hasAttention } from "./status.js";
import type { SessionData } from "./types.js";

interface Row { repo: string; id: string; title: string; liveness: number; in_flight_op?: number; user_killed?: boolean; attention?: boolean }
interface Q { repo: string; from: string; from_session_id?: string; to: string }
const fx = JSON.parse(readFileSync(new URL("../../daemon/testdata/needs_you.json", import.meta.url), "utf8")) as {
  cases: { name: string; sessions: Row[]; questions: Q[]; want: number }[];
};

test("the app counts the daemon's needs-you cases the same", () => {
  assert.ok(fx.cases.length > 0);
  for (const c of fx.cases) {
    const sessions = c.sessions.map((r) => ({
      id: r.id, title: r.title, branch: "b", created_at: "2026-12-23T00:00:00Z",
      liveness: r.liveness, in_flight_op: r.in_flight_op ?? 0, user_killed: r.user_killed,
      attention: r.attention ? { reason: "look", set_at: "2026-12-23T00:00:00Z" } : undefined,
      worktree: { repo_path: r.repo },
    }) as unknown as SessionData);
    const byRepo = new Map<string, QuestionView[]>();
    c.questions.forEach((q, i) => {
      const v = { id: `q${i}`, repo_id: q.repo, from: q.from, from_session_id: q.from_session_id, to: q.to, created_at: `2026-12-23T00:00:0${i}Z`,
        question: "?", options: [], multi: false, allow_other: true, state: "open", answer: null } as QuestionView;
      byRepo.set(q.repo, [...(byRepo.get(q.repo) ?? []), v]);
    });
    const marked = markOpenQuestions(sessions, matchQuestions(sessions, byRepo));
    assert.equal(marked.filter(hasAttention).length, c.want, c.name);
  }
});
