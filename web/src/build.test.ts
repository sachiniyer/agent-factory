// Coverage for the build's reproducibility wipe (feat: PWA follow-up).
//
// build.mjs wipes dist/ before regenerating it, so the committed output is a pure
// function of src/ and never carries an orphan from a renamed or deleted source. The
// icon set is the file that makes this matter — it is discovered by readdir, so a
// renamed icon would otherwise linger in dist/ and stay embedded and served. This runs
// the real build against a planted stale file and asserts it is gone.
//
// The build is deterministic, so regenerating dist/ here just reproduces the committed
// bytes — the test leaves the tree clean apart from removing the stale file it planted.

import { test } from "node:test";
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, readFileSync, readdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

// build.mjs uses paths relative to the web/ root (its own directory), so run it there.
const webRoot = dirname(dirname(fileURLToPath(import.meta.url)));

// #4116: the worker's cache name is stamped by the daemon when it serves the file
// (web/embed.go), so the committed copy must be the source, placeholder and all. A
// build that wrote the stamp back in would reintroduce a committed line whose right
// value, after any merge of two shell changes, is one neither branch has.
test("the build copies the service worker verbatim, leaving its cache name for the daemon to stamp", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const source = readFileSync(join(webRoot, "src", "sw.js"), "utf8");
  const built = readFileSync(join(webRoot, "dist", "sw.js"), "utf8");
  assert.ok(source.includes("__AF_SHELL_VERSION__"), "src/sw.js must name its cache with the placeholder");
  assert.ok(built === source, "dist/sw.js must be byte-identical to src/sw.js");
});

test("the build wipes stale dist artifacts so the embedded set is a pure function of src", () => {
  const stale = join(webRoot, "dist", "icons", "__stale_regression__.png");
  writeFileSync(stale, "stale");
  try {
    execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
    assert.ok(!existsSync(stale), "build must clear a stale file left in dist/icons, not carry it forward");
    // And it is a wipe-then-regenerate, not a wipe: the real set is back afterwards.
    assert.ok(existsSync(join(webRoot, "dist", "icons", "icon.svg")), "build must regenerate the icon set");
    assert.ok(existsSync(join(webRoot, "dist", "af-web.js")), "build must regenerate the bundle");
    assert.ok(existsSync(join(webRoot, "dist", "sw.js")), "build must regenerate the worker");
  } finally {
    // Belt and suspenders: if the build failed to wipe (the bug this guards), don't
    // leave the planted file behind to pollute the committed tree.
    rmSync(stale, { force: true });
  }
});

// The Docs tab's CodeMirror bundle loads on demand (docs_tab.ts). The shell must not
// carry it, and must not import anything at startup: the service worker caches only
// the shell files, so a static import of another file breaks the offline shell.
// #6731: the Docs build shares its CodeMirror core with the code-fence grammars
// through esbuild splitting, so CodeMirror itself may live in the chunk-*.js both
// entries import — the docs set is docs-editor.js plus those chunks.
test("the Docs editor is a separate lazy bundle that the shell does not import", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const lazy = readFileSync(join(webRoot, "dist", "lazy", "docs-editor.js"), "utf8");
  const docsSet =
    lazy +
    readdirSync(join(webRoot, "dist", "lazy"))
      .filter((f) => f.startsWith("chunk-") && f.endsWith(".js"))
      .map((f) => readFileSync(join(webRoot, "dist", "lazy", f), "utf8"))
      .join("");
  assert.ok(shell.includes('"./lazy/docs-editor.js"'), "the shell must load the Docs bundle by its path");
  assert.doesNotMatch(shell, /^\s*import\s[^(]/m, "the shell must have no static imports");
  assert.ok(!shell.includes("cm-scroller"), "CodeMirror must not be in the shell");
  assert.ok(docsSet.includes("cm-scroller"), "CodeMirror must be in the Docs lazy set");
  assert.match(lazy, /export\s*\{[^}]*DocsPane/, "the Docs bundle must export DocsPane");
});

// The task form is a lazy chunk (#8798's bundle budget): needed only after a
// click on Add task or Edit, so the shell names it and does not carry it.
test("the task form is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "task-form.js"), "utf8");
  assert.ok(shell.includes('"./lazy/task-form.js"'), "the shell must load the task form by its path");
  assert.ok(!shell.includes("af-weekday-on"), "the schedule picker must not be in the shell");
  assert.ok(chunk.includes("af-weekday-on"), "the schedule picker must be in the chunk");
  assert.match(chunk, /export\s*\{[^}]*addTaskModal/, "the chunk must export addTaskModal");
  assert.match(chunk, /export\s*\{[^}]*editTaskModal/, "the chunk must export editTaskModal");
});

// The move dialog is a lazy chunk (#8656, the shell's bundle budget): needed
// only after a click on Handoff or Move, so the shell names it and does not
// carry it, nor the move's daemon calls; the shell keeps the notices.
test("the move dialog is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "move-modal.js"), "utf8");
  assert.ok(shell.includes('"./lazy/move-modal.js"'), "the shell must load the move dialog by its path");
  assert.ok(!shell.includes("Delete them and move"), "the dialog must not be in the shell");
  assert.ok(chunk.includes("Delete them and move"), "the dialog must be in the chunk");
  assert.ok(!shell.includes("HandoffSessionBackend"), "the move's daemon calls must not be in the shell");
  assert.ok(chunk.includes("HandoffSessionBackend"), "the move's daemon calls must be in the chunk");
  assert.ok(shell.includes("Move held"), "the shell still renders a held move's notice");
  assert.match(chunk, /export\s*\{[^}]*moveModal/, "the chunk must export moveModal");
});

// The "Mail from agents" list is a lazy chunk (#8235, the shell's bundle
// budget): needed only after a click on its button, so the shell names it and
// carries neither its rendering nor its read.
test("the mail list is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "mail-list.js"), "utf8");
  assert.ok(shell.includes('"./lazy/mail-list.js"'), "the shell must load the mail list by its path");
  assert.ok(!shell.includes("No mail from agents in this project."), "the list must not be in the shell");
  assert.ok(chunk.includes("No mail from agents in this project."), "the list must be in the chunk");
  assert.ok(!shell.includes("ListMail"), "the read must not be in the shell");
  assert.ok(chunk.includes("ListMail"), "the read must be in the chunk");
  assert.match(chunk, /export\s*\{[^}]*MailList/, "the chunk must export MailList");
});

// The Configuration view is a lazy chunk (#8901, the shell's bundle budget):
// needed only once the view is shown, so the shell names it and carries
// neither the view nor its notifications row. The control the row drives
// stays in the shell, so the badge and the first-tap question work without it.
test("the Configuration view is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "config-view.js"), "utf8");
  assert.ok(shell.includes('"./lazy/config-view.js"'), "the shell must load the view by its path");
  for (const text of ["Notifications on this device", "Forget the token saved in this browser"]) {
    assert.ok(!shell.includes(text), `${text}: must not be in the shell`);
    assert.ok(chunk.includes(text), `${text}: must be in the chunk`);
  }
  assert.ok(shell.includes("NotificationsSubscribe"), "the control stays in the shell");
  assert.ok(shell.includes("af.notifications"), "the stored choice is read by the shell");
  assert.match(chunk, /export\s*\{[^}]*ConfigPane/, "the chunk must export ConfigPane");
});

// Pasting an image (#8902) is a lazy chunk: needed only once an image is
// pasted, dropped or picked, so the shell names it and carries neither the
// upload nor the path quoting.
test("image paste is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const image = readFileSync(join(webRoot, "dist", "lazy", "image-paste.js"), "utf8");
  assert.ok(shell.includes('"./lazy/image-paste.js"'), "the shell must load image paste by its path");
  assert.ok(!shell.includes("/v1/PasteImage"), "the upload must not be in the shell");
  assert.ok(image.includes("/v1/PasteImage"), "the upload must be in the chunk");
  assert.match(image, /export\s*\{[^}]*pasteImages/, "the chunk must export pasteImages");
});

// The hand-off, proposal and "Move under…" dialogs are one lazy chunk (#8899,
// the shell's bundle budget, which the rail tree needed): each is needed only
// after a click, so the shell names the chunk and carries none of them.
test("the session dialogs are a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "session-dialogs.js"), "utf8");
  assert.ok(shell.includes('"./lazy/session-dialogs.js"'), "the shell must load the dialogs by their path");
  for (const marker of ["ReparentSession", "The sessions below it move with it.", "StartProposal", "this daemon predates rules delivery", "Pick an agent to hand off to."]) {
    assert.ok(!shell.includes(marker), `${marker} must not be in the shell`);
    assert.ok(chunk.includes(marker), `${marker} must be in the chunk`);
  }
  assert.match(chunk, /export\s*\{[^}]*handoffModal/, "the chunk must export handoffModal");
  assert.match(chunk, /export\s*\{[^}]*openProposal/, "the chunk must export openProposal");
  assert.match(chunk, /export\s*\{[^}]*reparentModal/, "the chunk must export reparentModal");
});

// The "Tell the agent" box (#8952) is a lazy chunk: needed only after a click
// on a web tab's button, so the shell names it and carries only the button.
// The chunk takes the shell's voice input rather than bundling a second one.
test("the tell-the-agent box is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "tell-agent.js"), "utf8");
  assert.ok(shell.includes('"./lazy/tell-agent.js"'), "the shell must load the box by its path");
  for (const marker of ["About the web tab", "Delivered to the agent"]) {
    assert.ok(!shell.includes(marker), `${marker} must not be in the shell`);
    assert.ok(chunk.includes(marker), `${marker} must be in the chunk`);
  }
  assert.ok(!chunk.includes("af.voice."), "the chunk must not bundle its own voice input");
  assert.ok(!chunk.includes("addEventListener(\"message\""), "the framed page must have no way to reach the box");
  assert.match(chunk, /export\s*\{[^}]*openTellBox/, "the chunk must export openTellBox");
});

// Find in a terminal (#8954) is a lazy chunk: the search addon and the bar load
// the first time a find bar opens, so the shell names the chunk and carries
// only the chord check and the menu entry.
test("terminal find is a separate lazy chunk that the shell does not carry", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const chunk = readFileSync(join(webRoot, "dist", "lazy", "terminal-find.js"), "utf8");
  assert.ok(shell.includes('"./lazy/terminal-find.js"'), "the shell must load find by its path");
  for (const marker of ["Find in terminal", "Oldest match in the lines this browser holds", "highlightLimit"]) {
    assert.ok(!shell.includes(marker), `${marker} must not be in the shell`);
    assert.ok(chunk.includes(marker), `${marker} must be in the chunk`);
  }
  assert.match(chunk, /export\s*\{[^}]*openFindBar/, "the chunk must export openFindBar");
});

// #6642 + #6669: a ```mermaid fence renders through mermaid 12, which is far
// too big for either the shell or the Docs bundle — so it ships as its own
// lazy DOCUMENT, dist/lazy/mermaid-frame.html, the whole library inlined into
// the page the sandboxed render frame navigates to. The frame fetches
// nothing of its own: nothing for an authenticating proxy to refuse, no CSP
// URL-source for an IPv6 or proxied origin to spell.
test("the Mermaid renderer is its own frame document, outside the shell and the Docs bundle", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const docs = readFileSync(join(webRoot, "dist", "lazy", "docs-editor.js"), "utf8");
  const frameDoc = join(webRoot, "dist", "lazy", "mermaid-frame.html");
  assert.ok(existsSync(frameDoc), "the Mermaid frame document must be built into dist/lazy");
  assert.ok(!shell.includes("mermaid"), "the shell must carry no Mermaid");
  assert.ok(docs.includes('"./mermaid-frame.html"'), "the Docs bundle must name the document it navigates to");
  assert.ok(!docs.includes("dagre"), "the Docs bundle must not bundle the Mermaid library");
  const html = readFileSync(frameDoc, "utf8");
  assert.ok(html.includes("dagre"), "the Mermaid library must live in the frame document");
  // #6943: every byte in the frame document is parsed on every page load, so
  // the vendored ELK layout engine (elkjs — af pins layout to dagre and a
  // doc that asks for elk gets dagre) and the KaTeX package ($$ labels get
  // their TeX source from the stub) are resolved out of the bundle. The
  // org.eclipse.elk namespace marks elkjs internals; renderToString is the
  // only KaTeX API the label pipeline calls.
  assert.ok(!html.includes("org.eclipse.elk"), "the ELK layout engine must not be in the frame document");
  assert.ok(!html.includes("KaTeX parse error"), "the KaTeX package must not be in the frame document");
  assert.ok(!html.includes("katex-html"), "KaTeX's rendered-markup classes must not be in the frame document");
  assert.ok(!html.includes("nonce="), "the script element carries no nonce — the CSP authorizes it by sha256");
  // The sidecar is what the daemon's script-src names: the sha256 of the
  // script ELEMENT's text, recomputed here from the file — never trusted from
  // the builder's own pipeline.
  const openTag = `<script type="module">`;
  const scriptText = html.slice(
    html.indexOf(openTag) + openTag.length,
    html.lastIndexOf("</script>"),
  );
  const sidecar = readFileSync(join(webRoot, "dist", "lazy", "mermaid-frame.sha256"), "utf8").trim();
  assert.equal(
    sidecar,
    createHash("sha256").update(scriptText, "utf8").digest("base64"),
    "mermaid-frame.sha256 must hash the exact script text the CSP's hash source names",
  );
  assert.strictEqual(
    (html.match(/<\/script/g) ?? []).length,
    1,
    "exactly one </script — the module's own close tag; an unescaped close inside the inlined code would end it early",
  );
  assert.ok(
    !readdirSync(join(webRoot, "dist", "lazy")).some((f) => f.startsWith("mermaid") && f.endsWith(".js")),
    "no mermaid-*.js files remain — the frame fetches zero subresources",
  );
});

// #6731: the syntax grammars for ``` fences render through dist/lazy/codeblocks.js,
// fetched by the Docs bundle by URL only when a previewed doc's fence names a
// language — never the shell, never eagerly. It shares the Docs build's esbuild
// splitting so the CodeMirror core both need is not duplicated across the two.
test("the code-fence grammars are their own lazy chunk, outside the shell and named by the Docs bundle", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const shell = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  const docs = readFileSync(join(webRoot, "dist", "lazy", "docs-editor.js"), "utf8");
  const entry = join(webRoot, "dist", "lazy", "codeblocks.js");
  assert.ok(existsSync(entry), "the codeblocks entry chunk must be built into dist/lazy");
  assert.ok(docs.includes("./codeblocks.js"), "the Docs bundle must name the chunk it lazy-loads");
  assert.ok(!shell.includes("codeblocks"), "the shell must carry no codeblock grammar chunk");
  assert.match(readFileSync(entry, "utf8"), /export\s*\{[^}]*highlightRanges/, "the entry must export the highlighter");
});

// Two consecutive builds must reproduce dist/af-web.js byte-for-byte, the property the
// `make web-build && git status --porcelain -- web/dist` gate relies on. Nothing in it
// may be derived from the whole bundle: such a line changes on every web edit, so any
// two open web PRs conflict on it (#4116).
test("the bundle is reproducible and carries no per-build stamp", () => {
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const first = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");
  execFileSync("node", ["build.mjs"], { cwd: webRoot, stdio: "pipe" });
  const second = readFileSync(join(webRoot, "dist", "af-web.js"), "utf8");

  assert.equal(first, second, "a rebuild must reproduce dist/af-web.js byte-for-byte");
  assert.match(first, /CLIENT_VERSION = "web";/, "the client version af() sends must be a constant, not a stamp");
});
