import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';

const [modulePath, boardLink, token, memberLink] = process.argv.slice(2);
const { chromium } = await import(pathToFileURL(modulePath).href);
const browser = await chromium.launch({
   args: process.platform === 'darwin' ? ['--single-process'] : [],
});
try {
   const page = await browser.newPage({ locale: 'zh-CN' });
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
   const board = page.getByRole('region', { name: '执行阶段看板' });
   const ended = board.getByRole('region', { name: '已结束', exact: true });
   const passed = ended.getByRole('button', { name: /^预览 member-(0[1-9]|1[0-3])$/ });
   await passed.first().waitFor();
   const expand = ended.getByRole('button', { name: /^展开其余/ });
   assert.equal(await expand.getAttribute('aria-expanded'), 'false');
   await expand.click();
   assert.equal(await passed.count(), 13);
   const heading = await ended.getByRole('heading').boundingBox();
   assert.ok(await ended.locator(':scope > div').evaluate((stack) => {
      stack.scrollTop = stack.scrollHeight;
      return stack.scrollTop > 0;
   }));
   assert.deepEqual(await ended.getByRole('heading').boundingBox(), heading);
   assert.equal(await board.getByRole('region', { name: '校验中' }).locator(':scope > div').evaluate((stack) => stack.scrollTop), 0);

   await page.getByRole('button', { name: '显示', exact: true }).click();
   await page.getByLabel('分组', { exact: true }).selectOption('parent');
   await page.keyboard.press('Escape');
   const lane = page.getByRole('region', { name: 'flow-large' });
   const header = lane.locator(':scope > div').filter({ has: page.getByRole('button', { name: 'flow-large', exact: true }) });
   await header.getByText('计划子任务 15 · 已通过 13', { exact: true }).waitFor();
   await lane.getByRole('button', { name: '预览 member-14' }).waitFor();
   await lane.getByRole('button', { name: '预览 member-15' }).waitFor();
   assert.equal((await page.goto(memberLink)).status(), 200);
   await page.getByRole('heading', { name: 'member-14' }).waitFor();
   await page.getByText('等待父任务登记', { exact: true }).waitFor();
   assert.equal((await page.reload()).status(), 200);
   await page.getByText('等待父任务登记', { exact: true }).waitFor();
   assert.deepEqual(offOrigin, []);
   console.log('Circle rendered all 13 passed cards in an independently scrolling column, the 13/15 parent lane and the awaiting-registration member deep link.');
} finally {
   await browser.close();
}
