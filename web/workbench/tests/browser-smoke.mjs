import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';

const [modulePath, boardURL, credential, parent, member, standalone, run, questionTask, occurrence] = process.argv.slice(2);
const { chromium } = await import(pathToFileURL(modulePath).href);
const browser = await chromium.launch({
   // The Darwin worker sandbox disallows the Mach port used by Chromium's
   // renderer subprocess. The inherited worker sandbox stays in effect.
   args: process.platform === 'darwin' ? ['--single-process'] : [],
});
const page = await browser.newPage({ reducedMotion: 'reduce' });
const responses = [];
const pageErrors = [];
const consoleErrors = [];
const externalRequests = [];
try {
   const origin = new URL(boardURL).origin;
   await page.route('**/*', (route) => {
      if (new URL(route.request().url()).origin === origin) return route.continue();
      externalRequests.push(route.request().url());
      return route.abort('blockedbyclient');
   });
   page.on('response', (response) => responses.push([new URL(response.url()).pathname, response.status()]));
   page.setDefaultTimeout(8000);
   page.on('console', (entry) => { if (entry.type() === 'error') consoleErrors.push(entry.text()); });
   const writes = [];
   page.on('pageerror', (error) => pageErrors.push(error.message));
   page.on('request', (request) => {
      if (request.url().includes('/workbench/api/v1/') && request.method() !== 'GET') writes.push(request.url());
   });

   assert.equal((await page.goto(boardURL)).status(), 401);
   await page.getByLabel('个人凭据').fill(credential);
   await Promise.all([page.waitForURL(boardURL), page.getByRole('button', { name: '登录' }).click()]);

   const lane = page.getByRole('region', { name: 'Synthetic release' });
   await lane.getByText('并发上限 2').waitFor();
   await lane.getByRole('button', { name: '预览 Prepare inputs' }).waitFor();
   const trigger = lane.getByRole('button', { name: '预览 Package release' });
   await trigger.waitFor();
   assert.equal(await trigger.getAttribute('draggable'), null);
   await lane.getByText('等待 prepare', { exact: true }).waitFor();
   await lane.getByRole('button', { name: 'Synthetic release', exact: true }).click();
   await trigger.waitFor({ state: 'hidden' });
   await lane.getByRole('button', { name: 'Synthetic release', exact: true }).click();
   await trigger.focus();
   await trigger.press('Space');

   const peek = page.getByRole('dialog');
   await peek.getByRole('heading', { name: 'Package release' }).waitFor();
   await peek.getByText('等待前置交付', { exact: false }).waitFor();
   const peekHref = await peek.getByRole('link', { name: '完整详情' }).getAttribute('href');
   assert.equal(new URL(peekHref, boardURL).pathname, new URL('tasks/' + parent + '/' + member, boardURL).pathname);
   assert.ok(await peek.evaluate((node) => parseFloat(getComputedStyle(node).animationDuration) < 0.001));
   await page.keyboard.press('Escape');
   await peek.waitFor({ state: 'hidden' });
   await page.waitForFunction(() => document.activeElement?.getAttribute('aria-label') === '预览 Package release');
   await page.getByRole('tab', { name: '列表' }).click();
   await trigger.waitFor();

   const conditional = page.waitForResponse((res) =>
      res.url().endsWith('/workbench/api/v1/execution-board') && res.status() === 304);
   await page.getByRole('button', { name: '刷新', exact: true }).click();
   await conditional;
   await trigger.click();
   await peek.getByRole('link', { name: '完整详情' }).click();
   assert.equal((await page.reload()).status(), 200);
   await page.getByRole('heading', { name: 'Package release' }).waitFor();
   await page.getByText('等待前置交付', { exact: false }).waitFor();
   await page.getByRole('link', { name: '返回执行任务' }).click();

   await page.getByRole('button', { name: '预览 Synthetic observed run' }).click();
   const runHref = await peek.getByRole('link', { name: '完整详情' }).getAttribute('href');
   assert.equal(new URL(runHref, boardURL).searchParams.get('run'), run);
   await peek.getByRole('link', { name: '完整详情' }).click();
   await page.getByRole('heading', { name: '运行时间线与 Trace' }).waitFor();
   await page.getByRole('button', { name: '加载更多事件' }).click();
   await page.getByText('fixture_retained_event', { exact: false }).waitFor();
   await page.getByRole('heading', { name: 'Token 用量' }).waitFor();
   await page.getByRole('region', { name: '运行证据' }).getByText('0', { exact: true }).waitFor();
   await page.getByText('exit 7', { exact: false }).waitFor();
   await page.getByText('CHECKS_FAILED', { exact: false }).first().waitFor();
   assert.doesNotMatch(await page.locator('body').innerText(), /synthetic-private-(event-body|command-output)/);
   assert.equal((await page.reload()).status(), 200);
   await page.getByRole('heading', { name: '运行时间线与 Trace' }).waitFor();
   await page.getByText('exit 7', { exact: false }).waitFor();
   assert.deepEqual(writes, []);
   assert.ok(!responses.some(([path]) => path.endsWith('/inbox')));

   const notification = new URL(boardURL.replace(/\/$/, ''));
   notification.search = new URLSearchParams({ task_id: questionTask, occurrence_id: occurrence });
   assert.equal((await page.goto(notification.href)).status(), 200);
   const questionText = 'Please answer the synthetic question.';
   await page.getByText(questionText, { exact: true }).waitFor();
   await page.waitForFunction((text) => document.activeElement?.textContent?.includes(text), questionText);
   await page.getByRole('button', { name: /待我处理/ }).getByLabel('1 个当前问题').waitFor();
   await page.getByLabel('答复', { exact: true }).fill('synthetic answer');
   await page.getByRole('button', { name: '提交答复' }).click();
   await page.getByText('已落账', { exact: true }).waitFor();
   await page.getByRole('button', { name: /待我处理/ }).getByLabel('0 个当前问题').waitFor();
   assert.equal(writes.length, 1);
   assert.match(writes[0], new RegExp(questionTask + '/questions/.+/answer$'));
   assert.equal((await page.reload()).status(), 200);
   await page.getByText('问题已落账', { exact: true }).waitFor();

   await page.context().clearCookies();
   const denied = page.waitForResponse((res) => res.url().includes('/workbench/api/v1/') && res.status() === 401);
   await page.getByRole('button', { name: '刷新', exact: true }).click();
   await denied;
   await page.getByText('问题已落账', { exact: true }).waitFor({ state: 'hidden' });
   assert.equal(page.url(), notification.href);
   assert.deepEqual(pageErrors, []);
   assert.deepEqual(externalRequests, []);
   console.log('Go/Vite browser smoke passed with only same-origin requests: board and trace navigation, ETag, question notification and answer, session revocation.');
} catch (error) {
   console.error('Smoke page:', page.url(), await page.locator('body').innerText(), responses.slice(-12), pageErrors, consoleErrors);
   throw error;
} finally {
   await browser.close();
}
