import { execFileSync } from 'node:child_process';
import { mkdir, mkdtemp, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright-core';

const source = new URL('./ato-animated.html', import.meta.url);
const out = path.resolve(process.argv[2] ?? fileURLToPath(new URL('../assets/', import.meta.url)));
const browser = await chromium.launch({ executablePath: process.env.CHROME_BIN || chromium.executablePath() });
const fps = 20;
const frameCount = 48; // The arrow follows its SVG path in 2.4 seconds.
const diagrams = ['architecture', 'lifecycle', 'dag-cluster'];

try {
  await mkdir(out, { recursive: true });
  for (const colorScheme of ['light', 'dark']) {
    const page = await browser.newPage({ viewport: { width: 1440, height: 800 }, colorScheme, reducedMotion: 'no-preference' });
    // The bundled page has local font fallbacks, so exports can run offline.
    await page.route(/^https?:/, route => route.abort());
    for (const diagram of diagrams) {
      const url = new URL(source);
      url.hash = diagram;
      await page.goto(url.href);
      await page.waitForSelector(`nav a.on[href="#${diagram}"]`, { state: 'attached' });
      await page.addStyleTag({ content: 'nav { display: none } main { min-height: 0 }' });
      await page.waitForFunction(() => {
        const motion = document.querySelector('animateMotion');
        return motion && motion.getAttribute('path') && document.querySelector('.react-flow__node');
      });
      await page.evaluate(async () => {
        await document.fonts.ready;
        await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)));
        for (const svg of document.querySelectorAll('.react-flow svg')) svg.pauseAnimations();
        for (const animation of document.getAnimations()) animation.pause();
      });
      const frames = await mkdtemp(path.join(tmpdir(), 'ato-diagram-'));
      try {
        for (let frame = 0; frame < frameCount; frame++) {
          await page.evaluate(seconds => {
            for (const svg of document.querySelectorAll('.react-flow svg')) svg.setCurrentTime(seconds);
            for (const animation of document.getAnimations()) animation.currentTime = seconds * 1000;
          }, frame / fps);
          await page.locator('main').screenshot({ path: path.join(frames, `${String(frame).padStart(3, '0')}.png`) });
        }
        const output = path.join(out, `ato-${diagram}-${colorScheme}.gif`);
        execFileSync(process.env.FFMPEG || 'ffmpeg', [
          '-hide_banner', '-loglevel', 'error', '-y', '-framerate', String(fps),
          '-i', path.join(frames, '%03d.png'), '-filter_complex',
          'split[a][b];[a]palettegen[p];[b][p]paletteuse=dither=bayer:diff_mode=rectangle',
          '-loop', '0', output,
        ], { stdio: 'inherit' });
        console.log(output);
      } finally {
        await rm(frames, { recursive: true, force: true });
      }
    }
    await page.close();
  }
} finally {
  await browser.close();
}
