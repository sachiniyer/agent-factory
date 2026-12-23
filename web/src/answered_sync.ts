// Keeps the selected session's answered `af ask` questions current (#8448
// follow-up, the per-session history). It reads only the selected session —
// its title as the asker, its created_at as the floor (questions.ts
// listAnsweredQuestions says why) — and commits the result for the question
// panel's "Answered questions (N)" list.
//
// This file is in the startup bundle, which esbuild emits unminified and with
// comments kept, so the notes live here:
//
//   - note(): index.ts calls it on every store change; a new selection drops the
//     previous session's history (on the next microtask) and reads the new one.
//   - refresh(): the 15 s questions poll and a successful answer call it too.
//   - Fencing: a read that completes after the selection moved, after a newer
//     read started, after reset(), or under another token commits nothing, so
//     one session's history never shows on another.
//   - A failed read keeps what is on screen; commits happen only on a change.

import { listAnsweredQuestions, type AnsweredHistory } from "./questions.js";
import type { SessionData } from "./types.js";

export interface AnsweredSyncDeps {
  readToken(): string | null;
  selected(): SessionData | null;
  commit(history: AnsweredHistory | null): void;
  list?: typeof listAnsweredQuestions;
}

function keyOf(s: SessionData | null): string {
  if (!s?.id || !s.worktree?.repo_path) return "";
  return `${s.id}\u0000${s.title}\u0000${s.created_at ?? ""}\u0000${s.worktree.repo_path}`;
}

function sigOf(h: AnsweredHistory | null): string {
  return h ? `${h.sessionId}:${h.total}:${h.questions.map((q) => q.id).join(",")}` : "";
}

export class AnsweredSync {
  private key = "";
  private shown = "";
  private read = 0;
  private conn = 0;

  constructor(private readonly deps: AnsweredSyncDeps) {}

  note(): void {
    const key = keyOf(this.deps.selected());
    if (key === this.key) return;
    this.key = key;
    // The clear is deferred: note() runs inside a store notification, and a
    // commit from there would re-enter it.
    queueMicrotask(() => {
      if (this.key === key) this.put(null);
    });
    if (key !== "") void this.refresh();
  }

  async refresh(): Promise<void> {
    const tok = this.deps.readToken();
    const sel = this.deps.selected();
    const key = keyOf(sel);
    if (tok === null || key === "" || !sel?.id) return;
    const read = ++this.read;
    const conn = this.conn;
    let got: { questions: AnsweredHistory["questions"]; total: number };
    try {
      got = await (this.deps.list ?? listAnsweredQuestions)(sel.worktree!.repo_path!, sel.title, sel.id, sel.created_at, tok);
    } catch {
      return;
    }
    if (read !== this.read || conn !== this.conn || this.deps.readToken() !== tok || keyOf(this.deps.selected()) !== key) return;
    this.put(got.total > 0 ? { sessionId: sel.id, total: got.total, questions: got.questions } : null);
  }

  reset(): void {
    this.conn++;
    this.key = "";
    this.put(null);
  }

  private put(h: AnsweredHistory | null): void {
    const sig = sigOf(h);
    if (sig === this.shown) return;
    this.shown = sig;
    this.deps.commit(h);
  }
}
