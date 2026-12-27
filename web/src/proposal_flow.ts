// The proposal dialog's flow: the modal (proposal_modal.ts), the
// start/attach/detach verbs and the one submit path. Part of the session
// dialogs' lazy chunk (session_dialogs.ts, #8899); the shell hands in what
// reports.

import { errorText } from "./api.js";
import type { ModalHandle } from "./components.js";
import { attachProposal, detachProposal, listProposals, startProposal, type ProposalSummary } from "./proposal_api.js";
import { proposalModal } from "./proposal_modal.js";

export interface ProposalFlow {
  sessionTitle: string;
  sessionId: string;
  /** Optimistic attachment seed from the session's Docs tabs. */
  attached: string[];
  token: () => string | null;
  modal: () => ModalHandle | null;
  openModal: (m: ModalHandle) => void;
  closeModal: () => void;
  requestResync: () => void;
  surfaceNotice: (message: string) => void;
  committed: (e: unknown) => boolean;
  surfaceCommitted: (e: unknown) => void;
}

/** Opens the proposal modal for one session and runs its three verbs. */
export function openProposal(d: ProposalFlow): void {
  const sessionId = d.sessionId;
  // One submit path for the three verbs: busy the modal, run the RPC, and close
  // on success — the roster event that repaints is the same one every tab
  // mutation relies on. A committed-but-unacked reply takes the doHandoff path
  // (close, resync, confirm notice) so a retry never double-submits; every other
  // failure reopens the modal's error line with the daemon's words and the
  // typed slug still there.
  const run = (verb: (tok: string) => Promise<ProposalSummary | { slug: string; detached: boolean }>, describe: (r: ProposalSummary | { slug: string; detached: boolean }) => string | null): void => {
    // `=== null` not `!tok`: "" is the authorized-tokenless credential (#1696).
    const tok = d.token();
    if (tok === null || !d.modal()) {
      return;
    }
    const m = d.modal() as ModalHandle;
    m.setBusy(true);
    void verb(tok).then((r) => {
      if (d.modal() === m) d.closeModal();
      d.requestResync();
      const note = describe(r);
      if (note !== null) d.surfaceNotice(note);
    }).catch((e) => {
      if (d.committed(e)) {
        if (d.modal() === m) d.closeModal();
        d.requestResync();
        d.surfaceCommitted(e);
        return;
      }
      m.setBusy(false);
      m.setError(errorText(e));
    });
  };

  // The verb's reply carries tab_error when the attach succeeded but the Docs
  // tab could not open — a partial outcome the user must see (the agent is
  // attached and can see the docs; the human's editor just did not appear) —
  // and rules_delivery for what the daemon's briefing of the agent did (#6755):
  // anything short of "delivered" (including an older daemon's silent ignore of
  // deliver_rules, which leaves it undefined) must surface rather than imply
  // the agent was briefed.
  const attachNote = (verbName: string) => (r: ProposalSummary | { slug: string; detached: boolean }): string | null => {
    if (!("docs" in r)) {
      return null; // The detach shape; the verbs that carry this note are start/attach.
    }
    const notes: string[] = [];
    if (r.tabError !== "") {
      notes.push(`the Docs tab did not open: ${r.tabError}`);
    }
    switch (r.rulesDelivery) {
      case "delivered":
        break;
      case "unconfirmed":
        notes.push("the working rules were sent to the agent but its pane did not confirm them — they may still have landed");
        break;
      case "held":
        notes.push(`the working rules are still owed to the agent: ${r.rulesError || "its pane cannot take them yet"}`);
        break;
      case "failed":
        notes.push(`the working rules could not reach the agent: ${r.rulesError || "delivery failed"}`);
        break;
      default:
        notes.push(`the agent was not briefed — this daemon predates rules delivery; run "af proposal attach" inside the session to show it the rules`);
    }
    return notes.length ? `${verbName} — ${notes.join("; ")}` : null;
  };

  // null is logged out (reject), "" is the authorized-tokenless credential (#1696).
  const loadProposalList = (): Promise<ProposalSummary[]> => {
    const tok = d.token();
    return tok === null ? Promise.reject(new Error("not authorized")) : listProposals(sessionId, tok);
  };

  d.openModal(proposalModal({
    sessionTitle: d.sessionTitle,
    sessionId,
    attached: d.attached,
    loadProposals: loadProposalList,
    onStart: (slug) => run((tok) => startProposal(sessionId, slug, tok), attachNote("Proposal started")),
    onAttach: (slug) => run((tok) => attachProposal(sessionId, slug, tok), attachNote("Attached")),
    onDetach: () => run((tok) => detachProposal(sessionId, tok), () => null),
    onCancel: d.closeModal,
  }));
}
