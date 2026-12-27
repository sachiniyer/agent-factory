// The read-only list of mail agents sent to the human (#8235, owner decision
// 2026-12-27) — a LAZY chunk, built into dist/lazy/mail-list.js by build.mjs
// and loaded the first time the session top bar's "Mail from agents" button
// opens, so the startup bundle does not carry it.
//
// It reads, and only reads: ListMail as the human (no session_id, scoped by the
// project's repo root), never CheckMail, so opening it marks nothing handled
// and sends nothing. It reads when opened and again when reopened; nothing
// polls, counts or notifies.
//
//   - ListMail's `limit` keeps the OLDEST matching messages (mail.Store.List
//     walks oldest first and stops at the limit), and most of a busy project's
//     mail to human is the daemon's automatic notices this list leaves out. A
//     limit sent before the filter could return only notices and show an empty
//     list, so the read sends none and filters here.
//   - Left out: mail the daemon sent itself (`from` is "daemon" — the "ended
//     without reporting" failure, the idle-without-done status, the
//     unreachable/reachable-again status). A session's title cannot be
//     "daemon" as a mail identity (the daemon refuses it), so the sender field
//     alone tells them apart, and a `failed` an agent sent itself still shows.
//     Also left out: questions, which have their own cards and answered list.
//   - Bodies are untrusted: they are set as text (h() children are text nodes),
//     never parsed as HTML.
//   - Fencing: a read that lands after the list closed, after a newer read, or
//     after the project or token on screen changed commits nothing.

import { af, ApiError } from "./api.js";
import { h } from "./dom.js";
import { formatTime } from "./time.js";

/** One stored message as ListMail returns it (mail.Message's JSON tags). */
export interface MailMessage {
  id: string;
  from: string;
  to: string;
  type: string;
  recipients?: string[];
  subject?: string;
  body?: string;
  reply_to?: string;
  created_at: string;
}

/** The sender the daemon stamps on its own notices (mail/address.go). */
const DAEMON_SENDER = "daemon";

/** What the list shows: mail an agent sent, minus questions, newest first.
 *  Ties on the instant keep the daemon's (oldest-first) order reversed. */
export function agentMail(messages: readonly MailMessage[]): MailMessage[] {
  return messages
    .map((m, i) => ({ m, i }))
    .filter(({ m }) => m.from !== DAEMON_SENDER && m.from !== "human" && m.type !== "question")
    .sort((a, b) => (Date.parse(b.m.created_at) || 0) - (Date.parse(a.m.created_at) || 0) || b.i - a.i)
    .map(({ m }) => m);
}

/** Reads every message to the human in the project at `repoPath`. */
export async function readHumanMail(repoPath: string, token: string): Promise<MailMessage[]> {
  const r = await af<{ messages?: MailMessage[] }>("ListMail", { repo_path: repoPath }, token);
  return r?.messages ?? [];
}

/** An older daemon answers an unknown route with this 404 (daemon/httpserver.go). */
export function isRouteMissing(e: unknown): boolean {
  return e instanceof ApiError && e.status === 404 && e.message.includes("unknown route");
}

export const MAIL_TITLE = "Mail from agents";
export const MAIL_EMPTY = "No mail from agents in this project.";
export const MAIL_FAILED = "Could not load mail. Close and open this list to try again.";
export const MAIL_UNSUPPORTED = "This daemon does not serve mail. Upgrade af to see mail from agents.";

const CSS = `
.af-mail-heading{margin:0;color:var(--af-ink);font-size:var(--af-type-body);font-weight:600}
.af-mail-note{margin:0;color:var(--af-ink-muted);font-size:var(--af-type-caption)}
.af-mail-items{display:flex;flex-direction:column;gap:var(--af-space-2);margin:0;padding:0;list-style:none;color:var(--af-ink);font-size:var(--af-type-body)}
.af-mail-item{border:calc(var(--af-space-1) * 0.25) solid var(--af-border);border-radius:var(--af-radius-control);background:var(--af-surface-raised);line-height:1.5}
.af-mail-item>summary{display:flex;flex-direction:column;gap:var(--af-space-1);padding:var(--af-space-2) var(--af-space-3);cursor:pointer;list-style:none}
.af-mail-item>summary::-webkit-details-marker{display:none}
.af-mail-meta{color:var(--af-ink-muted);font-size:var(--af-type-caption);overflow-wrap:anywhere}
.af-mail-subject{overflow-wrap:anywhere}
.af-mail-body{margin:0;padding:0 var(--af-space-3) var(--af-space-2);font-family:inherit;white-space:pre-wrap;overflow-wrap:anywhere}
`;

function installCSS(): void {
  if (typeof document !== "undefined" && document.head && !document.getElementById("af-mail-css")) {
    document.head.append(h("style", { id: "af-mail-css" }, CSS));
  }
}

/** One row: sender · type · time over the subject; it opens to the body. */
export function mailEntry(m: MailMessage, now: Date = new Date()): HTMLElement {
  const subject = m.subject?.trim() || (m.body ?? "").split("\n")[0].trim() || "(no subject)";
  const summary = h("summary", {},
    h("span", { class: "af-mail-meta" }, `${m.from} · ${m.type} · ${formatTime(m.created_at, now)}`),
    h("span", { class: "af-mail-subject" }, subject));
  const item = h("details", { class: "af-mail-item" }, summary,
    h("pre", { class: "af-mail-body" }, m.body?.trim() ? m.body : "(no body)"));
  item.dataset.mailId = m.id;
  return h("li", {}, item);
}

/** The list's contents for a read's outcome. */
export function mailContent(got: { messages: readonly MailMessage[] } | { error: unknown }): HTMLElement[] {
  installCSS();
  const heading = h("h2", { class: "af-mail-heading" }, MAIL_TITLE);
  if ("error" in got) {
    return [heading, h("p", { class: "af-mail-note" }, isRouteMissing(got.error) ? MAIL_UNSUPPORTED : MAIL_FAILED)];
  }
  const shown = agentMail(got.messages);
  if (shown.length === 0) return [heading, h("p", { class: "af-mail-note" }, MAIL_EMPTY)];
  const items = h("ul", { class: "af-mail-items" });
  for (const m of shown) items.append(mailEntry(m));
  return [heading, items];
}

export interface MailListDeps {
  read?: typeof readHumanMail;
}

/** Fills one disclosure panel. open() reads afresh; close() fences off any read
 *  still in flight. `current()` says whether the panel is still open on the
 *  same project and token — false drops the result. */
export class MailList {
  private read = 0;

  constructor(private readonly panel: HTMLElement, private readonly deps: MailListDeps = {}) {}

  async open(repoPath: string, token: string, current: () => boolean): Promise<void> {
    const read = ++this.read;
    installCSS();
    this.panel.replaceChildren(h("h2", { class: "af-mail-heading" }, MAIL_TITLE), h("p", { class: "af-mail-note" }, "Loading…"));
    let got: { messages: MailMessage[] } | { error: unknown };
    try {
      got = { messages: await (this.deps.read ?? readHumanMail)(repoPath, token) };
    } catch (error) {
      got = { error };
    }
    if (read !== this.read || !current()) return;
    this.panel.replaceChildren(...mailContent(got));
  }

  close(): void {
    this.read++;
  }
}
