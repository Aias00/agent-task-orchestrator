import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';

const [modulePath, boardLink, token, memberLink] = process.argv.slice(2);
const { chromium } = await import(pathToFileURL(modulePath).href);
const browser = await chromium.launch({
   args: process.platform === 'darwin' ? ['--single-process'] : [],
});
try {
   const page = await browser.newPage();
   page.setDefaultTimeout(8000);
   const offOrigin = [];
   const origin = new URL(boardLink).origin;
   await page.route('**/*', (route) => {
      if (new URL(route.request().url()).origin === origin) return route.continue();
      offOrigin.push(route.request().url());
      return route.abort('blockedbyclient');
   });
   assert.equal((await page.goto(boardLink)).status(), 401);
   await page.getByLabel('个人凭据').fill(token);
   await Promise.all([page.waitForURL(boardLink), page.getByRole('button', { name: '登录' }).click()]);
   const lane = page.getByRole('region', { name: 'flow-large' });
   await lane.getByText('计划子任务 15 · 已通过 13', { exact: true }).waitFor();
   await lane.getByRole('button', { name: '预览 member-14' }).waitFor();
   await lane.getByRole('button', { name: '预览 member-15' }).waitFor();
   assert.equal((await page.goto(memberLink)).status(), 200);
   await page.getByRole('heading', { name: 'member-14' }).waitFor();
   await page.getByText('等待父任务登记', { exact: true }).waitFor();
   assert.equal((await page.reload()).status(), 200);
   await page.getByText('等待父任务登记', { exact: true }).waitFor();
   assert.deepEqual(offOrigin, []);
   console.log('Circle rendered 13/15 and the awaiting-registration member deep link using only same-origin requests.');
} finally {
   await browser.close();
}
