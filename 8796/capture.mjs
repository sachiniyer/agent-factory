// Captures web/design/8796/*.png: every state of the notifications control,
// at 390 px, dark and light — the menu with the button, then its dialog.
//   node design/8796/capture.mjs        (from web/, after npm run build)
import { build } from "esbuild";
import { chromium } from "playwright";
import { mkdtempSync, writeFileSync, copyFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";

const here = fileURLToPath(new URL(".", import.meta.url));
const dir = mkdtempSync(join(tmpdir(), "af-8796-"));
await build({ entryPoints: [join(here, "harness.ts")], bundle: true, format: "iife", outfile: join(dir, "harness.js"), loader: { ".css": "empty" } });
copyFileSync(join(here, "../../dist/af-web.css"), join(dir, "af-web.css"));
writeFileSync(join(dir, "index.html"), `<!doctype html><meta name="viewport" content="width=device-width,initial-scale=1"><link rel="stylesheet" href="af-web.css"><body><script src="harness.js"></script></body>`);

const browser = await chromium.launch();
for (const theme of ["dark", "light"]) {
  for (const state of ["off", "on", "unconfirmed", "blocked", "home-screen", "unsupported"]) {
    const page = await browser.newPage({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 2, colorScheme: theme });
    await page.goto(`file://${dir}/index.html?state=${state}&theme=${theme}`);
    await page.evaluate(() => window.ready);
    await page.click(".af-appbar-more");
    await page.waitForSelector(".af-appbar-tools .af-notify", { state: "visible" });
    await page.screenshot({ path: join(here, `${state}-menu-${theme}.png`), clip: { x: 0, y: 0, width: 390, height: 260 } });
    await page.click(".af-notify");
    await page.waitForSelector(".af-modal-card");
    await page.screenshot({ path: join(here, `${state}-dialog-${theme}.png`) });
    await page.close();
  }
}
await browser.close();
console.log("captured into", here);
