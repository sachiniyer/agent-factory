import { chromium } from "playwright";
import { readFileSync, existsSync } from "node:fs";
import { join, extname } from "node:path";
const dist = new URL("./dist/", import.meta.url).pathname;
const out = process.argv[2];
const widths = (process.argv[3] ?? "1280,769").split(",").map(Number);
const types = { ".html": "text/html", ".js": "text/javascript", ".css": "text/css", ".png": "image/png", ".svg": "image/svg+xml", ".webmanifest": "application/manifest+json" };
const ROOT = "/work/todo-cli";
const inst = (id, title, liveness) => ({ id, title, branch: `demo/${title}`, created_at: "2026-12-23T10:00:00Z", updated_at: "2026-12-23T10:00:00Z", liveness, in_flight_op: 0, program: "claude", worktree: { repo_path: ROOT, branch_name: `demo/${title}` } });
const answers = {
  Snapshot: { instances: [inst("s1", "add-json-export", 2), inst("s2", "fix-empty-add", 2), inst("s3", "document-cli", 2)], boot_id: "b" },
  ListProjects: { projects: [{ id: "p1", checkout_id: "c1", root: ROOT, relative_root: "", path_exists: true }] },
};
const browser = await chromium.launch();
for (const theme of ["light", "dark"]) for (const width of widths) {
  const ctx = await browser.newContext({ viewport: { width, height: 400 }, deviceScaleFactor: 2, colorScheme: theme, serviceWorkers: "block" });
  await ctx.grantPermissions(["notifications"], { origin: "https://af.test" });
  await ctx.addInitScript(([t, r]) => { localStorage.setItem("af-theme", t); localStorage.setItem("af-project", r); localStorage.setItem("af.token", "demo-token"); }, [theme, ROOT]);
  const page = await ctx.newPage();
  page.on("pageerror", (e) => console.log("pageerror", e.message));
  await page.routeWebSocket(/\/v1\//, () => {});
  await page.route("https://af.test/**", async (route) => {
    const u = new URL(route.request().url());
    if (u.pathname.startsWith("/v1/")) {
      const m = u.pathname.slice(4);
      return route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ data: answers[m] ?? {} }) });
    }
    let p = join(dist, u.pathname === "/" ? "index.html" : u.pathname);
    if (!existsSync(p)) p = join(dist, "index.html");
    return route.fulfill({ status: 200, contentType: types[extname(p)] ?? "application/octet-stream", body: readFileSync(p) });
  });
  await page.goto("https://af.test/");
  if (process.argv[4]) await page.addStyleTag({ content: process.argv[4] });
  await page.waitForTimeout(3000); await page.screenshot({ path: join(out, "debug.png") });
  await page.waitForSelector(".af-appbar", { timeout: 5000 });
  await page.waitForTimeout(1500);
  await page.screenshot({ path: join(out, `bar-${width}-${theme}.png`), clip: { x: 0, y: 0, width, height: 140 } });
  console.log(width, theme, await page.evaluate(() => JSON.stringify({ phase: !!document.querySelector(".af-app"), notify: document.querySelector(".af-notify")?.textContent, bar: document.querySelector(".af-appbar")?.getBoundingClientRect().height })));
  await ctx.close();
}
await browser.close();
