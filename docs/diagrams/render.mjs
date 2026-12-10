import { mkdirSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createServer } from 'vite';
import { chromium } from 'playwright-core';

const root = fileURLToPath(new URL('.', import.meta.url));
const outDir = process.argv[2]
  ? path.resolve(process.argv[2])
  : fileURLToPath(new URL('../assets/', import.meta.url));

const JOBS = [
  { key: 'architecture', file: 'ato-architecture.png', width: 1320, height: 540 },
  { key: 'lifecycle', file: 'ato-task-lifecycle.png', width: 1360, height: 490 },
  { key: 'dag-cluster', file: 'ato-parent-child-dependencies.png', width: 1340, height: 520 },
];

mkdirSync(outDir, { recursive: true });

const server = await createServer({
  root,
  server: { host: '127.0.0.1', port: 0 },
  logLevel: 'error',
});
await server.listen();
const addr = server.httpServer.address();
const baseUrl = `http://127.0.0.1:${addr.port}`;

const browser = await chromium.launch({
  executablePath: process.env.CHROME_BIN || chromium.executablePath(),
  headless: true,
  args: ['--no-sandbox', '--disable-gpu'],
});

try {
  for (const job of JOBS) {
    const context = await browser.newContext({
      viewport: { width: job.width, height: job.height },
      deviceScaleFactor: 2,
    });
    const page = await context.newPage();
    await page.goto(`${baseUrl}/?diagram=${job.key}`, { waitUntil: 'networkidle' });
    await page.waitForFunction(() => window.__RF_READY__ === true, undefined, { timeout: 15000 });
    await page.waitForTimeout(250);
    const outPath = path.join(outDir, job.file);
    await page.screenshot({ path: outPath, type: 'png' });
    console.log('Rendered:', outPath);
    await context.close();
  }
} finally {
  await browser.close();
  await server.close();
}
