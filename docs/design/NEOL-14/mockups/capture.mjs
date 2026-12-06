// Regenerates the NEOL-14 annotated mockups.
// Usage: node docs/design/NEOL-14/mockups/capture.mjs
// Requires the repo's Playwright install (pnpm exec node ...) and Chromium.
import { chromium } from "playwright";
import { fileURLToPath, pathToFileURL } from "node:url";
import { dirname, join } from "node:path";

const here = dirname(fileURLToPath(import.meta.url));
const pageUrl = pathToFileURL(join(here, "mockup.html")).href;

const browser = await chromium.launch({ channel: "chrome" });
const page = await browser.newPage({
  viewport: { width: 1140, height: 1200 },
  deviceScaleFactor: 2,
});
await page.goto(pageUrl, { waitUntil: "networkidle" });
await page.evaluate(() => document.fonts.ready);

const frames = await page.locator("[data-frame]").evaluateAll((nodes) =>
  nodes.map((node) => node.getAttribute("data-frame")),
);

for (const name of frames) {
  const frame = page.locator(`[data-frame="${name}"]`);
  await frame.screenshot({ path: join(here, `${name}.png`) });
  console.log(`wrote ${name}.png`);
}

await browser.close();
