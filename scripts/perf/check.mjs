import assert from "node:assert/strict";
import { gzipSync } from "node:zlib";
export const keys = ["raw_bytes", "gzip_bytes", "lazy_raw_bytes", "lazy_gzip_bytes", "mermaid_raw_bytes", "mermaid_gzip_bytes", "codeblocks_raw_bytes", "codeblocks_gzip_bytes", "taskform_raw_bytes", "taskform_gzip_bytes", "movemodal_raw_bytes", "movemodal_gzip_bytes", "maillist_raw_bytes", "maillist_gzip_bytes", "configview_raw_bytes", "configview_gzip_bytes", "imagepaste_raw_bytes", "imagepaste_gzip_bytes", "sessiondialogs_raw_bytes", "sessiondialogs_gzip_bytes", "tellagent_raw_bytes", "tellagent_gzip_bytes", "terminalfind_raw_bytes", "terminalfind_gzip_bytes", "first_terminal_ms", "echo_ms", "rail_ms", "load_shift", "snapshot_shift", "frame_ms", "key_render_ms"];

export function summarize(runs) {
  assert.equal(runs.length, 3, "exactly three runs required");
  return Object.fromEntries(keys.map(key => {
    const samples = runs.map(r => r[key]);
    assert(samples.every(v => Number.isFinite(v) && v >= 0), `invalid/missing ${key}`);
    const mean = samples.reduce((a, b) => a + b, 0) / 3;
    return [key, { samples, mean, min: Math.min(...samples), max: Math.max(...samples),
      stddev: Math.sqrt(samples.reduce((s, v) => s + (v - mean) ** 2, 0) / 3) }];
  }));
}

export function budgetFor(budgets, key) {
  const b = budgets[key];
  assert(b && Number.isFinite(b.baseline) && b.baseline >= 0 && Number.isFinite(b.margin) && b.margin >= 0, `invalid/missing budget ${key}`);
  return b.baseline + b.margin;
}

export function regressions(metrics, budgets) {
  return keys.filter(key => {
    assert(Number.isFinite(metrics[key]?.mean), `missing metric ${key}`);
    return metrics[key].mean > budgetFor(budgets, key);
  });
}

// Files under lazy/ load on demand (the Docs tab), not with the shell, so they
// get their own budget instead of hiding inside the shell's. lazy/mermaid-*
// (#6642, served as the self-contained frame document since #6669) is lazier
// still — it loads only when a doc holds a ```mermaid block and dwarfs the
// editor — and lazy/codeblocks.js (#6731) likewise fetches only when a doc
// holds a fenced block with a language, so each is measured under its own
// pair of keys rather than inside the Docs chunk's. lazy/task-form.js (#8798)
// loads the first time a task form opens; it left the shell to make room
// there, and its own pair keeps the Docs chunk's budget as tight as it was.
// lazy/move-modal.js (#8656) is the same: the move dialog loads the first time
// one opens, under its own pair, and so does lazy/mail-list.js (#8235), loaded
// the first time "Mail from agents" opens, and lazy/config-view.js (#8901), the
// Configuration view, loaded the first time it is shown. lazy/image-paste.js
// (#8902) loads the first time an image is pasted, dropped or picked, and
// lazy/session-dialogs.js (#8899) the first time a hand-off, proposal or "Move
// under…" dialog opens, and lazy/tell-agent.js (#8952) the first time a web
// tab's "Tell the agent" box opens, and lazy/terminal-find.js (#8954) the
// first time a terminal's find bar opens; each under its own pair.
export function bundleBytes(files) {
  const sum = { raw_bytes: 0, gzip_bytes: 0, lazy_raw_bytes: 0, lazy_gzip_bytes: 0, mermaid_raw_bytes: 0, mermaid_gzip_bytes: 0, codeblocks_raw_bytes: 0, codeblocks_gzip_bytes: 0, taskform_raw_bytes: 0, taskform_gzip_bytes: 0, movemodal_raw_bytes: 0, movemodal_gzip_bytes: 0, maillist_raw_bytes: 0, maillist_gzip_bytes: 0, configview_raw_bytes: 0, configview_gzip_bytes: 0, imagepaste_raw_bytes: 0, imagepaste_gzip_bytes: 0, sessiondialogs_raw_bytes: 0, sessiondialogs_gzip_bytes: 0, tellagent_raw_bytes: 0, tellagent_gzip_bytes: 0, terminalfind_raw_bytes: 0, terminalfind_gzip_bytes: 0 };
  for (const [path, bytes] of files) {
    const parts = path.split(/[\\/]/);
    const prefix = parts[0] === "lazy" ? (parts[1].startsWith("mermaid") ? "mermaid_" : parts[1].startsWith("codeblocks") ? "codeblocks_" : parts[1].startsWith("task-form") ? "taskform_" : parts[1].startsWith("move-modal") ? "movemodal_" : parts[1].startsWith("mail-list") ? "maillist_" : parts[1].startsWith("config-view") ? "configview_" : parts[1].startsWith("image-paste") ? "imagepaste_" : parts[1].startsWith("session-dialogs") ? "sessiondialogs_" : parts[1].startsWith("tell-agent") ? "tellagent_" : parts[1].startsWith("terminal-find") ? "terminalfind_" : "lazy_") : "";
    sum[`${prefix}raw_bytes`] += bytes.length;
    sum[`${prefix}gzip_bytes`] += gzipSync(bytes, { level: 9 }).length;
  }
  return sum;
}
