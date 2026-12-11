// Renders an HTML file to a PNG using a headless Chromium via Playwright.
// Used by scripts/screenshot.sh to turn an ansi2html terminal capture into
// an image. Not meant to be run directly.
//
// Usage: node render_html.js <html-file> <png-file> <width> <height>
const { chromium } = require('playwright');

async function main() {
  const [, , htmlPath, pngPath, widthArg, heightArg] = process.argv;
  if (!htmlPath || !pngPath) {
    console.error('usage: render_html.js <html-file> <png-file> [width] [height]');
    process.exit(1);
  }
  const width = parseInt(widthArg, 10) || 900;
  const height = parseInt(heightArg, 10) || 620;

  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_PATH || undefined;
  const browser = await chromium.launch({ executablePath });
  const page = await browser.newPage({ viewport: { width, height } });
  await page.goto(`file://${htmlPath}`);
  // A fixed line height keeps rows on the grid when an emoji falls back to a
  // taller font; without it the box borders drift apart on those rows.
  await page.addStyleTag({ content: 'pre, pre * { font-family: Menlo, "DejaVu Sans Mono", monospace; line-height: 21px; }' });
  // Chromium draws emoji and the state dot at their font's own width, not the
  // cells a terminal gives them (two for an emoji, one for the dot), so pin
  // each to its cell count to keep the columns aligned.
  await page.evaluate(() => {
    const glyph = /((?:\p{Extended_Pictographic}|⬤)️?)/u;
    const walker = document.createTreeWalker(document.querySelector('pre'), NodeFilter.SHOW_TEXT);
    const nodes = [];
    while (walker.nextNode()) nodes.push(walker.currentNode);
    for (const node of nodes) {
      const parts = node.data.split(glyph);
      if (parts.length === 1) continue;
      node.replaceWith(...parts.map((part, i) => {
        if (i % 2 === 0) return document.createTextNode(part);
        const cell = document.createElement('span');
        cell.textContent = part;
        cell.style.cssText = `position:relative;z-index:1;display:inline-block;text-align:center;width:${part.startsWith('⬤') ? 1 : 2}ch`;
        return cell;
      }));
    }
  });
  await page.screenshot({ path: pngPath, fullPage: true });
  await browser.close();
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
