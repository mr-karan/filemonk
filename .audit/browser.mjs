// bun ../.audit/browser.mjs PATH... (run in ui/): page load as alex in Chromium, plain and as a slow phone on slow 4G.
import { createRequire } from 'node:module';
const { chromium } = createRequire(process.cwd() + '/package.json')('@playwright/test');
const base = process.env.FM_URL, user = process.env.FM_USER || 'alex';
const runs = Number(process.env.RUNS || 3), limit = 180000;
const modes = { desktop: null, 'slow phone': { cpu: 6, latency: 150, down: 1.6e6 / 8, up: 0.75e6 / 8 } };
for (const path of process.argv.slice(2)) for (const [mode, t] of Object.entries(modes)) {
  const out = [];
  for (let i = 0; i < runs; i++) {
    const browser = await chromium.launch();
    try {
      const page = await (await browser.newContext()).newPage();
      page.setDefaultTimeout(limit);
      await page.goto(base + '/login');
      await page.fill('input[name=email]', `${user}@example.com`); await page.fill('input[name=password]', 'devpass123');
      await Promise.all([page.waitForURL(u => !u.pathname.startsWith('/login')), page.press('input[name=password]', 'Enter')]);
      const cdp = await page.context().newCDPSession(page);
      await cdp.send('Performance.enable'); await cdp.send('Network.enable');
      let bytes = 0; cdp.on('Network.loadingFinished', e => { bytes += e.encodedDataLength; });
      if (t) {
        await cdp.send('Emulation.setCPUThrottlingRate', { rate: t.cpu });
        await cdp.send('Network.emulateNetworkConditions', { offline: false, latency: t.latency, downloadThroughput: t.down, uploadThroughput: t.up });
      }
      const start = Date.now();
      await page.goto(base + path, { waitUntil: 'load', timeout: limit });
      await page.evaluate(() => new Promise(r => requestAnimationFrame(() => setTimeout(r, 0))));
      const ready = Date.now() - start;
      const m = Object.fromEntries((await cdp.send('Performance.getMetrics')).metrics.map(x => [x.name, x.value]));
      const fcp = await page.evaluate(() => performance.getEntriesByName('first-contentful-paint')[0]?.startTime ?? -1);
      out.push({ ready, fcp: Math.round(fcp), bytes, nodes: m.Nodes, listeners: m.JSEventListeners, heapMB: +(m.JSHeapUsedSize / 1e6).toFixed(1), scriptMs: Math.round(m.ScriptDuration * 1000), layoutMs: Math.round((m.LayoutDuration + m.RecalcStyleDuration) * 1000) });
    } catch (e) { out.push({ ready: Infinity, error: String(e).split('\n')[0] }); }
    await browser.close();
  }
  out.sort((a, b) => a.ready - b.ready);
  console.log(path, '|', mode, '|', JSON.stringify(out[Math.floor(out.length / 2)]));
}
