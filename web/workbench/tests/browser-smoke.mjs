import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';

const [modulePath, boardURL, credential, parent, member, standalone, run, questionTask, occurrence, readerCredential, acceptanceTask] = process.argv.slice(2);
const { chromium } = await import(pathToFileURL(modulePath).href);
const browser = await chromium.launch({
   // The Darwin worker sandbox disallows the Mach port used by Chromium's
   // renderer subprocess. The inherited worker sandbox stays in effect.
   args: process.platform === 'darwin' ? ['--single-process'] : [],
});
const wide = { width: 1680, height: 960 };
const page = await browser.newPage({ viewport: wide, reducedMotion: 'reduce', colorScheme: 'light', locale: 'en-GB' });
const responses = [];
const pageErrors = [];
const consoleErrors = [];
const externalRequests = [];
const phaseNames = ['等待中', '执行中', '校验中', '待处理', '已结束'];
const board = page.getByRole('region', { name: '执行阶段看板' });
const column = (name) => board.getByRole('region', { name, exact: true });
const screenshotDir = process.env.ATO_BOARD_SCREENSHOTS_DIR;
const zhLanguage = '界面语言';
const enLanguage = 'Interface language';
const repoHref = 'https://github.com/Aias00/agent-task-orchestrator';

async function changeLanguage(name, value, scope = page) {
   const selector = scope.getByRole('combobox', { name, exact: true });
   await selector.selectOption(value);
   await page.waitForFunction((locale) => document.documentElement.lang === locale, value);
}

async function screenshot(name) {
   if (!screenshotDir) return;
   await mkdir(screenshotDir, { recursive: true });
   await page.evaluate(() => document.fonts.ready);
   await page.screenshot({ path: join(screenshotDir, name + '.png'), animations: 'disabled' });
}

async function groupBy(value) {
   await page.getByRole('button', { name: '显示', exact: true }).click();
   await page.getByLabel('分组', { exact: true }).selectOption(value);
   await page.keyboard.press('Escape');
}

async function login(token) {
   assert.equal((await page.goto(boardURL)).status(), 401);
   await page.getByLabel('个人凭据').fill(token);
   await Promise.all([page.waitForURL(boardURL), page.getByRole('button', { name: '登录' }).click()]);
}

async function checkRunAdvance() {
   const nextRun = 'run-00000000000000000000000000000003';
   const olderRuns = ['run-fixture-history-a', 'run-fixture-history-b'];
   const stages = [
      { run, phase: 'running', status: 'running', actions: ['inspect', 'stop'] },
      { run: nextRun, phase: 'passed', status: 'completed', actions: ['inspect'] },
   ];
   let stage = 0;
   let snapshotOffset = 0;
   const peekChecks = new Map();
   let markOldRequest;
   let releaseOldRequest;
   const oldRequest = new Promise((resolve) => { markOldRequest = resolve; });
   const release = new Promise((resolve) => { releaseOldRequest = resolve; });
   const traceRequests = [];
   const usageRequests = [];
   const api = '**/workbench/api/v1/';
   const boardPattern = api + 'execution-board*';
   const taskPattern = api + 'tasks/' + standalone + '**';
   const reply = (route, data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
   const mockBoard = async (route) => {
      const version = stage;
      const { run, phase, status, actions } = stages[version];
      // Use the actual authorized projection with a controlled snapshot sequence.
      const { 'if-none-match': ignored, ...headers } = route.request().headers();
      const response = await route.fetch({ headers });
      const { data } = await response.json();
      const card = data.groups.find(({ root }) => root.task_id === standalone)?.root;
      if (card) Object.assign(card, { run_id: run, display_phase: phase, raw_status: status, allowed_actions: actions });
      data.snapshot_sequence += version + snapshotOffset;
      await reply(route, data);
   };
   const mockTask = async (route) => {
      const url = new URL(route.request().url());
      const { run: active, status } = stages[stage];
      const task_id = standalone;
      const section = url.searchParams.get('section');
      if (url.pathname.endsWith('/' + task_id)) {
         return reply(route, { task_id, run_id: active, role: 'standalone', status });
      }
      if (section === 'checks') {
         const delay = peekChecks.get(active);
         if (delay) {
            delay.started.resolve();
            await delay.release.promise;
         }
         return reply(route, { task_id, run_id: active, check_id: active === run ? 'fixture-check-A' : 'fixture-check-B',
            state: 'finished', result: { event_id: active === run ? 510 : 520, passed: active !== run } });
      }
      if (section === 'run_usage') {
         const index = active === run ? 0 : 1;
         const cursor = url.searchParams.get('cursor');
         if (cursor) {
            usageRequests.push(cursor);
            return reply(route, { task_id, runs: [{ run_id: olderRuns[index] }] });
         }
         return reply(route, { task_id, runs: [{ run_id: active, input_tokens: index ? 223 : 111 }], next_cursor: 701 + index });
      }
      if (url.pathname.endsWith('/trace')) {
         const run_id = url.searchParams.get('run_id');
         const cursor = url.searchParams.get('page_cursor');
         traceRequests.push([run_id, cursor]);
         const isA = run_id === run;
         if (isA && cursor) {
            markOldRequest();
            await release;
         }
         const letter = isA ? 'A' : 'B';
         const id = (isA ? 510 : 520) + Number(Boolean(cursor));
         const source_instance = 'local';
         return reply(route, { task_id, run_id, trace_version: 1, source_instance,
            checkpoint_cursor: 'checkpoint-' + letter,
            events: [{ id, run_id, kind: 'fixture_run_' + letter + (cursor ? '_paged' : '_initial'), created_at: 200,
               evidence_ref: { task_id, run_id, source_instance, event_id: id } }] });
      }
      return route.fallback();
   };

   await page.route(boardPattern, mockBoard);
   await page.route(taskPattern, mockTask);
   try {
      await page.clock.install();
      const deep = new URL('tasks/' + standalone, boardURL);
      const original = new URL('/local/tasks/' + standalone, boardURL);
      await page.goto(deep.href);
      const evidence = page.getByRole('region', { name: '运行证据' });
      const properties = page.getByRole('complementary', { name: '任务属性' });
      const legacy = page.getByRole('link', { name: '查看原任务页', exact: true });
      const assertOriginal = async () => assert.equal(new URL(await legacy.getAttribute('href'), boardURL).href, original.href);
      await evidence.getByText('fixture_run_A_initial', { exact: false }).waitFor();
      await evidence.getByText('fixture-check-A', { exact: false }).waitFor();
      await evidence.getByText('111', { exact: true }).waitFor();
      await properties.getByText('执行中', { exact: true }).waitFor();
      await assertOriginal();
      const eventTime = evidence.locator('time').first();
      const localizedDate = (locale) => page.evaluate((lang) => new Date(200_000).toLocaleString(lang), locale);
      assert.equal(await eventTime.textContent(), await localizedDate('zh-CN'));
      await changeLanguage(zhLanguage, 'en');
      const englishEvidence = page.getByRole('region', { name: 'Run evidence' });
      await englishEvidence.getByText('fixture_run_A_initial', { exact: false }).waitFor();
      assert.equal(await englishEvidence.locator('time').first().textContent(), await localizedDate('en'));
      assert.equal(await page.getByRole('link', { name: 'View original task page' }).getAttribute('href'), original.pathname);
      assert.equal(page.url(), deep.href);
      assert.deepEqual(traceRequests, [[run, null]]);
      await changeLanguage(enLanguage, 'zh-CN');
      await page.getByRole('button', { name: '更多运行' }).click();
      await page.getByRole('link', { name: olderRuns[0], exact: true }).waitFor();

      const canceled = page.waitForEvent('requestfailed', { predicate: (request) =>
         new URL(request.url()).searchParams.get('page_cursor') === 'checkpoint-A' });
      await page.getByRole('button', { name: '更新 Trace' }).click();
      await oldRequest;
      stage = 1;
      await page.clock.fastForward(16_000);
      await evidence.getByText('fixture_run_B_initial', { exact: false }).waitFor();
      await evidence.getByText('fixture-check-B', { exact: false }).waitFor();
      await evidence.getByText('223', { exact: true }).waitFor();
      await canceled;
      releaseOldRequest();
      assert.equal(page.url(), deep.href);
      await properties.getByText('completed', { exact: true }).waitFor();
      await assertOriginal();
      await page.getByRole('button', { name: '更新 Trace' }).click();
      await evidence.getByText('fixture_run_B_paged', { exact: false }).waitFor();
      await page.getByRole('button', { name: '更多运行' }).click();
      await page.getByRole('link', { name: olderRuns[1], exact: true }).waitFor();
      assert.doesNotMatch(await evidence.innerText(), /fixture_run_A|fixture-check-A|\b111\b|run-fixture-history-a/);
      assert.deepEqual(traceRequests, [[run, null], [run, 'checkpoint-A'], [nextRun, null], [nextRun, 'checkpoint-B']]);
      assert.deepEqual(usageRequests, ['701', '702']);

      await legacy.click();
      assert.equal(page.url(), original.href);
      await page.getByRole('heading', { name: 'ATO 任务', exact: true }).waitFor();
      await page.getByRole('button', { name: '停止任务' }).waitFor();
      await page.getByRole('link', { name: '取回任务产物' }).waitFor();
      const acceptanceOriginal = new URL('/local/tasks/' + acceptanceTask, boardURL);
      assert.equal((await page.goto(acceptanceOriginal.href)).status(), 200);
      await page.getByRole('button', { name: '确认验收当前产物' }).waitFor();
      console.log('Current-run deep link: polling replaced Trace, checks, Tokens and both cursors, and canceled the stale request. Alice can access stop, artifact retrieval and manual acceptance on the original pages.');

      stage = 0;
      await page.goto(boardURL);
      // Exercise the fallback link field without requiring the host clipboard.
      await page.evaluate(() => Object.defineProperty(navigator, 'clipboard', {
         value: { writeText: async () => { throw new Error('Clipboard unavailable in fixture'); } },
      }));
      await page.getByRole('button', { name: '预览 Synthetic observed run' }).click();
      const peek = page.getByRole('dialog');
      const titleLink = peek.getByRole('heading', { name: 'Synthetic observed run' }).getByRole('link');
      const fullLink = peek.getByRole('link', { name: '完整详情' });
      const copy = peek.getByRole('button', { name: '复制链接' });
      const linkField = peek.getByRole('textbox', { name: '任务链接' });
      const hrefFor = (id) => {
         const url = new URL(deep);
         url.searchParams.set('run', id);
         return url.href;
      };
      const assertPeekBinding = async (id, phase) => {
         await peek.getByText(id, { exact: true }).waitFor();
         await peek.getByText(phase, { exact: true }).waitFor();
         for (const link of [titleLink, fullLink]) {
            assert.equal(new URL(await link.getAttribute('href'), boardURL).href, hrefFor(id));
         }
      };
      const delayCheck = (id) => {
         const delay = { started: Promise.withResolvers(), release: Promise.withResolvers() };
         peekChecks.set(id, delay);
         return delay;
      };
      await assertPeekBinding(run, '执行中');
      await peek.getByText('检查失败 · fixture-check-A', { exact: true }).waitFor();
      await copy.click();
      assert.equal(await linkField.inputValue(), hrefFor(run));

      const oldCheck = delayCheck(run);
      snapshotOffset++;
      await page.clock.fastForward(16_000);
      await oldCheck.started.promise;
      // Peek hides the previous evidence while the next authorized read is pending.
      await peek.getByText('正在读取交接证据…', { exact: true }).waitFor();
      assert.doesNotMatch(await peek.innerText(), /fixture-check-A/);
      const canceledCheck = page.waitForEvent('requestfailed', { predicate: (request) =>
         new URL(request.url()).searchParams.get('section') === 'checks' });
      const nextCheck = delayCheck(nextRun);
      stage = 1;
      await page.clock.fastForward(16_000);
      await nextCheck.started.promise;
      await canceledCheck;
      oldCheck.release.resolve();
      await peek.getByText('正在读取交接证据…', { exact: true }).waitFor();
      assert.equal(await peek.getByText('检查失败 · fixture-check-A', { exact: true }).count(), 0);
      assert.equal(await linkField.count(), 0);
      await copy.click();
      assert.equal(await linkField.inputValue(), hrefFor(nextRun));
      peekChecks.delete(nextRun);
      nextCheck.release.resolve();
      await assertPeekBinding(nextRun, '已通过');
      await peek.getByText('检查通过 · fixture-check-B', { exact: true }).waitFor();
      assert.doesNotMatch(await peek.innerText(), /fixture-check-A/);
      await fullLink.click();
      assert.equal(page.url(), hrefFor(nextRun));
      await page.getByRole('region', { name: '运行证据' }).getByText('fixture_run_B_initial', { exact: false }).waitFor();
      console.log('Open Peek: the run, phase, both detail links and copied URL followed A → B, and A checks were cleared and canceled while B checks loaded.');
   } finally {
      releaseOldRequest();
      for (const delay of peekChecks.values()) delay.release.resolve();
      await page.unroute(boardPattern, mockBoard);
      await page.unroute(taskPattern, mockTask);
   }
}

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

   await login(credential);
   await page.getByRole('heading', { name: 'Execution tasks', exact: true }).waitFor();
   assert.equal(await page.locator('html').getAttribute('lang'), 'en');
   assert.equal(await page.title(), 'ATO Execution Workbench');
   const favicon = await page.locator('head link[rel="icon"]').evaluate(link => link.href);
   assert.equal(new URL(favicon).origin, new URL(boardURL).origin);
   const iconResponse = await page.request.get(favicon);
   assert.equal(iconResponse.status(), 200);
   assert.equal(iconResponse.headers()['content-type'], 'image/png');
   assert.deepEqual((await iconResponse.body()).subarray(0, 8), Buffer.from('89504e470d0a1a0a', 'hex'));
   assert.equal(await page.getByRole('link', { name: 'ATO GitHub repository' }).getAttribute('href'), repoHref);
   await changeLanguage(enLanguage, 'zh-CN');
   assert.equal(await page.title(), 'ATO 执行工作台');

   const queued = column('等待中').getByRole('button', { name: '预览 Prepare inputs' });
   const waiting = column('等待中').getByRole('button', { name: '预览 Package release' });
   await queued.waitFor();
   await waiting.waitFor();
   await column('待处理').getByRole('button', { name: '预览 Synthetic observed run' }).waitFor();
   assert.equal(await page.getByRole('region', { name: '父任务泳道看板' }).count(), 0);
   assert.deepEqual(await board.getByRole('region').evaluateAll((nodes) => nodes.map((node) => node.getAttribute('aria-label'))), phaseNames);
   const geometry = await board.getByRole('region').evaluateAll((nodes) => nodes.map((node) => ({
      column: node.getBoundingClientRect().toJSON(), header: node.firstElementChild.getBoundingClientRect().toJSON(),
      scroll: getComputedStyle(node.lastElementChild).overflowY,
   })));
   for (const { column, header, scroll } of geometry) {
      assert.equal(column.width, 256);
      assert.equal(header.height, 50);
      assert.equal(header.y, geometry[0].header.y);
      assert.equal(scroll, 'auto');
   }
   assert.equal(geometry[1].column.left - geometry[0].column.right, 12);
   const [first, second] = await Promise.all([queued.boundingBox(), waiting.boundingBox()]);
   assert.equal(first.x, second.x);
   assert.ok(first.y + first.height <= second.y || second.y + second.height <= first.y);
   assert.equal(Number(await column('已结束').getByTitle('本页卡片数').textContent()), 0);
   await screenshot('circle-ato-board-default');
   console.log('Default board rendered: five 256px columns, 50px headers with aligned tops, 12px gutters, independent scroll areas and vertically stacked cards.');

   async function dragAcrossCards() {
      const x = first.x;
      const y = Math.min(first.y, second.y);
      await page.mouse.move(x - 4, y - 4);
      await page.mouse.down();
      await page.mouse.move(x + first.width - 4, Math.max(first.y + first.height, second.y + second.height) + 2, { steps: 10 });
      await page.mouse.up();
   }
   const selectedCards = board.locator('[data-selected="true"]');
   const beforeSelection = await queued.evaluate((node) => getComputedStyle(node).boxShadow);
   await dragAcrossCards();
   assert.deepEqual(await selectedCards.evaluateAll((nodes) => nodes.map((node) => node.getAttribute('aria-label')).sort()),
      ['预览 Package release', '预览 Prepare inputs']);
   assert.notEqual(await queued.evaluate((node) => getComputedStyle(node).boxShadow), beforeSelection);
   assert.equal(await page.getByRole('dialog').count(), 0);
   await screenshot('circle-ato-board-selection');
   await page.keyboard.press('Escape');
   assert.equal(await selectedCards.count(), 0);
   await dragAcrossCards();
   assert.equal(await selectedCards.count(), 2);
   await page.mouse.click(first.x - 4, first.y + 4);
   assert.equal(await selectedCards.count(), 0);
   assert.deepEqual(writes, []);

   await page.getByRole('button', { name: '搜索', exact: true }).click();
   const search = page.getByRole('searchbox', { name: '搜索任务' });
   await search.fill('no-such-ato-fixture');
   await search.press('Enter');
   await page.getByText('暂无符合条件的任务。', { exact: true }).waitFor();
   assert.deepEqual(await board.getByTitle('本页卡片数').allTextContents(), ['0', '0', '0', '0', '0']);
   await search.press('Escape');
   await queued.waitFor();
   await search.press('Escape');

   await page.getByRole('combobox', { name: '全部阶段' }).click();
   await page.getByRole('option', { name: '等待前置', exact: true }).click();
   await queued.waitFor({ state: 'hidden' });
   await waiting.waitFor();
   const filteredURL = page.url();
   await changeLanguage(zhLanguage, 'en');
   await page.getByRole('combobox', { name: 'All phases' }).getByText('Waiting for dependencies', { exact: true }).waitFor();
   const filteredBoard = page.getByRole('region', { name: 'Execution phases board' });
   await filteredBoard.getByRole('button', { name: 'Preview Package release' }).waitFor();
   assert.equal(await filteredBoard.getByRole('button', { name: 'Preview Prepare inputs' }).count(), 0);
   assert.equal(page.url(), filteredURL);
   await changeLanguage(enLanguage, 'zh-CN');
   assert.deepEqual(await board.getByTitle('本页卡片数').allTextContents(), ['2', '0', '0', '0', '0']);
   await page.getByRole('combobox', { name: '全部阶段' }).click();
   await page.getByRole('option', { name: '全部阶段', exact: true }).click();
   await queued.waitFor();

   const cardBackground = () => queued.evaluate((node) => getComputedStyle(node).backgroundColor);
   const lightCard = await cardBackground();
   await queued.hover();
   assert.notEqual(await cardBackground(), lightCard);
   await page.getByRole('button', { name: '深色主题' }).click();
   assert.equal(await page.locator('html').evaluate((node) => getComputedStyle(node).colorScheme), 'dark');
   assert.notEqual(await cardBackground(), lightCard);
   const desktopLogo = page.locator('[data-slot="sidebar-header"] svg[viewBox="0 0 32 32"]');
   assert.equal((await desktopLogo.boundingBox()).width, 24);
   await page.getByRole('button', { name: '浅色主题' }).click();
   await page.setViewportSize({ width: 390, height: 844 });
   await changeLanguage(zhLanguage, 'en');
   assert.equal(await page.getByRole('link', { name: 'ATO GitHub repository' }).getAttribute('href'), repoHref);
   const mobileLogo = page.locator('header span[aria-hidden="true"] svg[viewBox="0 0 32 32"]');
   assert.equal((await mobileLogo.boundingBox()).width, 20);
   await changeLanguage(enLanguage, 'zh-CN');
   await page.getByRole('button', { name: '切换工作空间侧栏' }).click();
   await page.getByRole('dialog').getByRole('button', { name: '执行任务', exact: true }).waitFor();
   await page.getByRole('dialog').getByRole('button', { name: '关闭工作空间侧栏' }).click();
   assert.ok(await board.evaluate((node) => node.scrollWidth > node.clientWidth));
   assert.equal(await page.evaluate(() => document.documentElement.scrollWidth), 390);
   const attention = column('待处理').getByRole('button', { name: '预览 Synthetic observed run' });
   await attention.scrollIntoViewIfNeeded();
   const beforeDetail = await board.evaluate((node) => node.scrollLeft);
   assert.ok(beforeDetail > 0);
   await attention.click();
   await page.getByRole('dialog').getByRole('link', { name: '完整详情' }).click();
   const mobileMain = page.getByRole('article', { name: '任务详情正文' });
   const mobileProperties = page.getByRole('complementary', { name: '任务属性' });
   await mobileProperties.waitFor();
   const mobileStack = await mobileMain.evaluate((article) => {
      const body = article.getBoundingClientRect();
      const rail = article.nextElementSibling.getBoundingClientRect();
      return { left: rail.left - body.left, gap: rail.top - body.bottom };
   });
   assert.deepEqual(mobileStack, { left: 0, gap: 0 });
   await page.goBack();
   await attention.waitFor();
   assert.equal(await board.evaluate((node) => node.scrollLeft), beforeDetail);
   await page.setViewportSize(wide);

   await groupBy('parent');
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
   const peekURL = page.url();
   await changeLanguage(zhLanguage, 'en', peek);
   await peek.getByRole('heading', { name: 'Package release' }).waitFor();
   assert.equal(await peek.getByRole('link', { name: 'Full details' }).getAttribute('href'), peekHref);
   assert.equal(page.url(), peekURL);
   await changeLanguage(enLanguage, 'zh-CN', peek);
   assert.equal(new URL(peekHref, boardURL).pathname, new URL('tasks/' + parent + '/' + member, boardURL).pathname);
   assert.ok(await peek.evaluate((node) => parseFloat(getComputedStyle(node).animationDuration) < 0.001));
   await page.keyboard.press('Escape');
   await peek.waitFor({ state: 'hidden' });
   await page.waitForFunction(() => document.activeElement?.getAttribute('aria-label') === '预览 Package release');
   await page.getByRole('tab', { name: '列表' }).click();
   await trigger.getByText(/^等待 prepare(?: · .+)?$/).waitFor();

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
   const article = page.getByRole('article', { name: '任务详情正文' });
   const properties = page.getByRole('complementary', { name: '任务属性' });
   const [bodyBox, propertiesBox] = await Promise.all([article.boundingBox(), properties.boundingBox()]);
   assert.equal(propertiesBox.width, 320);
   assert.equal(bodyBox.x + bodyBox.width, propertiesBox.x);
   assert.equal(bodyBox.y, propertiesBox.y);
   assert.equal(bodyBox.height, propertiesBox.height);
   const content = await article.getByRole('heading', { name: 'Synthetic observed run' }).evaluate((node) => {
      const parent = node.parentElement;
      const css = getComputedStyle(parent);
      return { width: parent.clientWidth, inset: parseInt(css.paddingLeft, 10), top: parseInt(css.paddingTop, 10) };
   });
   assert.deepEqual(content, { width: 768, inset: 32, top: 40 });
   await screenshot('circle-ato-detail-wide');
   console.log('Wide task detail rendered: 768px centered content with 32×40px inset and a separate 320px properties rail aligned at the top.');
   await page.getByRole('button', { name: '加载更多事件' }).click();
   await page.getByText('fixture_retained_event', { exact: false }).waitFor();
   await page.getByRole('heading', { name: 'Token 用量' }).waitFor();
   await page.getByRole('region', { name: '运行证据' }).getByText('0', { exact: true }).waitFor();
   await page.getByText('退出码 7', { exact: false }).waitFor();
   await article.getByRole('region', { name: '运行证据' }).getByText('CHECKS_FAILED', { exact: false }).first().waitFor();
   assert.doesNotMatch(await page.locator('body').innerText(), /synthetic-private-(event-body|command-output)/);
   assert.equal((await page.reload()).status(), 200);
   await page.getByRole('heading', { name: '运行时间线与 Trace' }).waitFor();
   await page.getByText('退出码 7', { exact: false }).waitFor();
   assert.deepEqual(writes, []);
   assert.ok(!responses.some(([path]) => path.endsWith('/inbox')));

   await checkRunAdvance();
   assert.deepEqual(writes, []);
   await page.goto(new URL(runHref, boardURL).href);
   await page.getByRole('link', { name: '返回执行任务' }).click();
   await page.getByRole('tab', { name: '看板' }).click();
   await groupBy('none');
   await queued.waitFor();
   await page.route('**/workbench/api/v1/execution-board*', async (route) => {
      const url = new URL(route.request().url());
      if (!url.searchParams.has('root_task_id')) url.searchParams.set('limit', '1');
      await route.fallback({ url: url.href });
   });
   await page.reload();
   const pages = page.getByRole('navigation', { name: '任务分页' });
   await pages.getByRole('button', { name: '下一页' }).waitFor();
   const count = () => board.getByTitle('本页卡片数').allTextContents();
   const titles = () => board.getByRole('button', { name: /^预览 / })
      .evaluateAll((nodes) => nodes.map((node) => node.getAttribute('aria-label')));
   const firstCounts = await count();
   const firstPage = await titles();
   assert.ok(firstPage.length > 0);
   await pages.getByRole('button', { name: '下一页' }).click();
   await page.waitForFunction(() => !document.querySelector('nav[aria-label="任务分页"] button')?.disabled);
   assert.equal((await count()).length, 5);
   assert.notDeepEqual(await titles(), firstPage);
   await pages.getByRole('button', { name: '上一页' }).click();
   await page.waitForFunction(() => document.querySelector('nav[aria-label="任务分页"] button:last-child')?.disabled === false);
   assert.deepEqual(await count(), firstCounts);
   assert.deepEqual(await titles(), firstPage);
   await page.unroute('**/workbench/api/v1/execution-board*');

   const notification = new URL(boardURL.replace(/\/$/, ''));
   notification.search = new URLSearchParams({ task_id: questionTask, occurrence_id: occurrence });
   assert.equal((await page.goto(notification.href)).status(), 200);
   const questionText = 'Please answer the synthetic question.';
   await page.getByText(questionText, { exact: true }).waitFor();
   await page.waitForFunction((text) => document.activeElement?.textContent?.includes(text), questionText);
   await page.getByRole('button', { name: /待我处理/ }).getByLabel('2 项待办').waitFor();
   await page.getByLabel('答复', { exact: true }).fill('synthetic answer');
   const questionURL = page.url();
   await changeLanguage(zhLanguage, 'en');
   await page.getByRole('button', { name: /My inbox/ }).getByLabel('2 action items').waitFor();
   assert.equal(await page.getByLabel('Answer', { exact: true }).inputValue(), 'synthetic answer');
   assert.equal(page.url(), questionURL);
   await page.getByRole('button', { name: 'Submit answer' }).click();
   await page.getByText('Answer recorded', { exact: true }).waitFor();
   await changeLanguage(enLanguage, 'zh-CN');
   await page.getByText('已落账', { exact: true }).waitFor();
   await page.getByRole('button', { name: /待我处理/ }).getByLabel('1 项待办').waitFor();
   assert.equal(writes.length, 1);
   assert.match(writes[0], new RegExp(questionTask + '/questions/.+/answer$'));
   assert.equal((await page.reload()).status(), 200);
   async function checkSignOut(recorded, refresh, message) {
      const receipt = page.getByText(recorded, { exact: true });
      await receipt.waitFor();
      await page.context().clearCookies();
      const denied = page.waitForResponse(res => res.url().includes('/workbench/api/v1/') && res.status() === 401);
      await page.getByRole('button', { name: refresh, exact: true }).click();
      await denied;
      await page.getByRole('alert').getByText(message, { exact: true }).waitFor();
      assert.equal(await receipt.count(), 0);
      assert.equal(await page.getByRole('article').count(), 0);
      assert.equal(page.url(), notification.href);
   }
   await checkSignOut('问题已落账', '刷新', '请登录或核对执行工作台权限。');
   await login(credential);
   await changeLanguage(zhLanguage, 'en');
   await page.goto(notification.href);
   await checkSignOut('The question has a recorded answer', 'Refresh', 'Sign in or check your workbench permissions.');
   assert.equal(writes.length, 1);
   await login(readerCredential);
   await changeLanguage(enLanguage, 'zh-CN');
   assert.equal((await page.goto(new URL('tasks/' + acceptanceTask, boardURL).href)).status(), 200);
   await page.getByRole('complementary', { name: '任务属性' }).getByText('awaiting_acceptance', { exact: true }).waitFor();
   assert.equal(await page.getByRole('link', { name: /前往原入口验收/ }).count(), 0);
   const legacyResponse = page.waitForResponse(new URL('/local/tasks/' + acceptanceTask, boardURL).href);
   await page.getByRole('link', { name: '查看原任务页', exact: true }).click();
   assert.equal((await legacyResponse).status(), 200);
   await page.getByRole('heading', { name: 'ATO 任务', exact: true }).waitFor();
   assert.match(await page.locator('header form').innerText(), /\breader\b/);
   await page.getByText(/^awaiting_acceptance ·/).waitFor();
   assert.equal(await page.locator('button[name="action"]').filter({ hasText: /停止任务|提交回答|确认验收/ }).count(), 0);
   console.log('Read-only session: the pending acceptance task opened on the original page without stop, answer or acceptance controls.');

   assert.deepEqual(pageErrors, []);
   assert.deepEqual(externalRequests, []);
   console.log('Go/Vite browser smoke passed: default columns, empty filters, pagination, dark/mobile, parent lanes, focus, Trace, answers and session revocation.');
} catch (error) {
   console.error('Smoke page:', page.url(), await page.locator('body').innerText(), responses.slice(-12), pageErrors, consoleErrors);
   throw error;
} finally {
   await browser.close();
}
