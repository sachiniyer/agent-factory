// The rail as a tree (#8899): a session an agent created sits under its creator,
// folded by default. The daemon computes `shown_under` on read — the nearest
// ancestor that is not archived — so this only nests the rows it is given.
//
// Pure apart from the fold store at the bottom, so the rules are unit-tested
// (session_tree.test.ts) without a DOM.

import { hasAttention, isArchived } from "./status.js";
import type { SessionData } from "./types.js";

/** One drawn rail row. */
export interface TreeRow {
  session: SessionData;
  /** 0 at the top layer. */
  depth: number;
  /** How many sessions sit below this row at any depth, folded or not. */
  below: number;
  /** Whether the rows below are drawn. False for a row with nothing below. */
  open: boolean;
  /** Whether a session below this row needs the person. */
  belowNeedsYou: boolean;
}

/** Each row's parent id among `list`, "" for the top layer. A live row nests
 *  under the live row its `shown_under` names; a name that is not in the list,
 *  an archived row (the archived group stays flat), itself, or a loop puts the
 *  row at the top layer, so every row is drawn exactly once. */
export function treeParents(list: readonly SessionData[]): Map<string, string> {
  const live = new Set<string>();
  for (const s of list) if (s.id && !isArchived(s)) live.add(s.id);
  const named = new Map<string, string>();
  for (const s of list) {
    if (!s.id) continue;
    const up = s.shown_under ?? "";
    named.set(s.id, live.has(s.id) && live.has(up) && up !== s.id ? up : "");
  }
  // A row whose chain comes back to itself is in a loop: the whole loop goes to
  // the top layer, and rows hanging off it stay under their parents.
  const parents = new Map(named);
  for (const id of named.keys()) {
    let at = named.get(id) ?? "";
    for (let steps = 0; at !== "" && steps <= named.size; steps++) {
      if (at === id) {
        parents.set(id, "");
        break;
      }
      at = named.get(at) ?? "";
    }
  }
  return parents;
}

/** The ids above `id`, nearest first. */
export function ancestorsOf(parents: ReadonlyMap<string, string>, id: string | null): string[] {
  const out: string[] = [];
  let at = id ? parents.get(id) ?? "" : "";
  while (at !== "" && !out.includes(at)) {
    out.push(at);
    at = parents.get(at) ?? "";
  }
  return out;
}

/** What decides which rows are open. */
export interface FoldInput {
  /** Rows the person opened on this device. */
  open: ReadonlySet<string>;
  /** Rows the person folded while the selection was what it is now: they stay
   *  folded even though the selection would open them. */
  folded: ReadonlySet<string>;
  /** The selected session, whose ancestors open (a deep link selects too). */
  selectedId: string | null;
  /** True while the status filter hides a live state: every visible row is a
   *  match, so every row opens rather than hide a match in a fold. */
  revealAll: boolean;
}

/** The rows to draw, in order: `list` (already ordered and filtered) nested by
 *  treeParents, siblings in list order, rows under a folded row left out. */
export function sessionTree(list: readonly SessionData[], fold: FoldInput): TreeRow[] {
  const parents = treeParents(list);
  const children = new Map<string, SessionData[]>();
  const top: SessionData[] = [];
  for (const s of list) {
    const up = s.id ? parents.get(s.id) ?? "" : "";
    if (up === "") top.push(s);
    else children.set(up, [...(children.get(up) ?? []), s]);
  }
  const revealed = new Set(ancestorsOf(parents, fold.selectedId));
  const isOpen = (id: string) =>
    !fold.folded.has(id) && (fold.revealAll || fold.open.has(id) || revealed.has(id));
  const rows: TreeRow[] = [];
  // Returns [sessions below, any of them needs you].
  const walk = (s: SessionData, depth: number, drawn: boolean): [number, boolean] => {
    const kids = (s.id && children.get(s.id)) || [];
    const open = kids.length > 0 && isOpen(s.id ?? "");
    const row: TreeRow = { session: s, depth, below: 0, open, belowNeedsYou: false };
    if (drawn) rows.push(row);
    for (const kid of kids) {
      const [n, needs] = walk(kid, depth + 1, drawn && open);
      row.below += 1 + n;
      row.belowNeedsYou ||= needs || hasAttention(kid);
    }
    return [row.below, row.belowNeedsYou];
  };
  for (const s of top) walk(s, 0, true);
  return rows;
}

/** The sessions "Move under…" offers for `id`: the project's live sessions
 *  other than itself and the rows below it. The daemon refuses a loop anyway;
 *  this only keeps the list honest. */
export function moveTargets(sessions: readonly SessionData[], id: string): SessionData[] {
  const parents = treeParents(sessions);
  return sessions.filter((s) => s.id && !isArchived(s) && s.id !== id && !ancestorsOf(parents, s.id).includes(id));
}

/** The rows folded against the selection's own opening: only while the
 *  selection is still the one they were folded under. index.ts drops them once
 *  the selection moves, so coming back does not fold the row again (#8906). */
export function heldFolds(held: { selectedId: string | null; ids: readonly string[] } | undefined, selectedId: string | null): readonly string[] {
  return held && held.selectedId === selectedId ? held.ids : [];
}

/** Whether a held fold is stale: the selection moved since it was folded. */
export function foldOutlived(held: { selectedId: string | null } | undefined, selectedId: string | null): boolean {
  return held !== undefined && held.selectedId !== selectedId;
}

// --- the fold store: rows opened on this device ----------------------------

const TREE_KEY = "af-tree-open";

/** The ids opened on this device. Never throws: folding is a convenience. */
export function loadTreeOpen(): string[] {
  try {
    const stored: unknown = JSON.parse(localStorage.getItem(TREE_KEY) ?? "[]");
    return Array.isArray(stored) ? stored.filter((v): v is string => typeof v === "string") : [];
  } catch {
    return [];
  }
}

/** Saves the opened ids, dropping those that name no session any more. */
export function persistTreeOpen(open: readonly string[], sessions: readonly SessionData[]): string[] {
  const known = new Set(sessions.map((s) => s.id));
  const kept = open.filter((id) => known.has(id));
  try {
    localStorage.setItem(TREE_KEY, JSON.stringify(kept));
  } catch {
    // Best effort, like the status filter.
  }
  return kept;
}
