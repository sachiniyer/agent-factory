// The session dialogs' lazy chunk, dist/lazy/session-dialogs.js (built by
// build.mjs): hand-off, proposal and "Move under…" (#8899). Each is needed only
// after a click on its action, so they left the shell to make room for the rail
// tree; session_dialogs_slot.ts loads this the first time one opens.

export { handoffModal } from "./modals.js";
export { openProposal } from "./proposal_flow.js";
export { reparentModal, reparentSession } from "./reparent_modal.js";
