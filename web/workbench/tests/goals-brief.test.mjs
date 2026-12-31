import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const options = { skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 40_000 };
const origin = 'https://ato.invalid';
const base = '/local/workbench/board/';
const api = '/local/workbench/api/v1/';
const release = new URL('../release/', import.meta.url);
const task = suffix => 'task-' + suffix.padStart(32, '0');
const original = task('1');
const workflow = task('2');
const member = task('3');
const standalone = task('4');
const unpublished = 'raw private test content';
const latest = `dag:${workflow}:12`;
const first = `dag:${workflow}:9`;
const otherEvent = `sqlite:${standalone}:4`;
const change = (event_id, task_id, kind, state) => ({ event_id, task_id, kind, state, at: '2026-01-02T12:03:01Z' });
const checkpoint = change(latest, member, 'member_checkpoint', 'passed');
const check = change(otherEvent, standalone, 'checks_finished', 'passed');
const result = data => ({ json: { schema_version: 1, ok: true, data } });
const denied = {
   status: 403, json: { schema_version: 1, ok: false, error: { code: 'FORBIDDEN', message: unpublished } },
};
const card = {
   task_id: standalone, root_task_id: standalone, title: 'Fixture board task', kind: 'standalone', display_phase: 'running', responsible: 'worker',
};
const brief = {
   considered: 3, omitted: 1, unknown: 1, partial: true,
   tasks: [
      { task_id: workflow, state: 'running', activity: 'unknown', action: 'acceptance', action_task_id: member,
         objective: 'Keep exports available during the migration.', event_id: latest },
      { task_id: standalone, state: 'queued', event_id: otherEvent },
   ],
};

function goal(selected) {
   return {
      task_id: selected, anchor_task_id: original, objective: 'Keep exports available during the migration.',
      tasks: [
         { task_id: original, status: 'completed', archived: true, decisions: [{ kind: 'supersede', history_receipt_id: 17 }] },
         { task_id: workflow, status: 'running' },
         { task_id: task('8'), status: 'passed', run_id: 'run-sample', generation: 2 },
         { task_id: task('9'), status: 'completed' },
         { task_id: member, status: 'awaiting_acceptance' },
      ],
      edges: [
         { kind: 'continues', from_task_id: original, to_task_id: workflow },
         { kind: 'workflow_member', from_task_id: workflow, to_task_id: member },
         { kind: 'workflow_member', from_task_id: workflow, to_task_id: task('8') },
      ],
      alignment: { unmapped_items: [{ source: 'current_criterion', task_id: member, id: 'new-fields', guidance: 'operator_scope_check' }] },
      criteria: [
         { id: 'export-behavior', kind: 'command', state: 'final_pending', description: 'Exports open after migration.',
            checks: [unpublished], evidence: [
               { task_id: member, criterion_id: 'regression', state: 'passed', contribution: true, receipt_id: 'check-23', run_id: 'run-proof', product_id: 'product-proof' },
               { task_id: task('8'), criterion_id: 'sample', state: 'passed', contribution: true, receipt_id: 'check-sample', run_id: 'run-sample', generation: 2 },
               { task_id: task('8'), criterion_id: 'previous', state: 'passed', contribution: true, receipt_id: 'old-proof', run_id: 'run-old', generation: 1 },
               { task_id: task('8'), criterion_id: 'unbound', state: 'passed', receipt_id: 'no-generation', run_id: 'run-sample' },
               { task_id: task('9'), criterion_id: 'legacy', state: 'passed', receipt_id: 'no-current-run', run_id: 'run-prior' },
               { task_id: original, criterion_id: 'export-behavior', state: 'stale', receipt_id: 'check-12' },
            ] },
         { id: 'signoff', kind: 'manual', state: 'uncovered', evidence: [] },
      ],
   };
}

async function withBoard(run, { viewport } = {}) {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const context = await browser.newContext({ locale: 'en-GB', viewport: viewport || { width: 1280, height: 900 } });
      const page = await context.newPage();
      page.setDefaultTimeout(5000);
      const errors = [];
      const calls = [];
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/');
      page.on('pageerror', error => errors.push(error.message));
      let handle = () => ({ status: 404 });
      await context.route('**/*', async route => {
         const url = new URL(route.request().url());
         if (url.origin !== origin) return route.abort();
         const { pathname, searchParams } = url;
         if (pathname.startsWith(api)) {
            const path = pathname.slice(api.length);
            calls.push({ method: route.request().method(), path, query: Object.fromEntries(searchParams) });
            if (path === 'execution-board') return route.fulfill(result({
               snapshot_sequence: 1, assigned_count: 0,
               groups: [{ project_id: null, root: card, members: [], root_matched: true,
                  summary: { matched_count: 1, total_count: 1 }, final_acceptance: null }],
               filters: { projects: [], display_phases: [], nodes: [] },
            }));
            if (path === `tasks/${standalone}`) return route.fulfill(result({ task_id: standalone, role: 'standalone', status: 'running' }));
            const response = await handle(path, searchParams);
            // Chromium can cancel a delayed read when the user switches task.
            return route.fulfill(response).catch(error => {
               if (!error.message.includes('Invalid InterceptionId') && !error.message.includes('Target closed')) throw error;
            });
         }
         if (pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(base.length), release)) });
         return route.fulfill({ contentType: 'text/html', body: html });
      });

      await run({ page, context, calls, handleWith: callback => { handle = callback; } });
      assert.ok(calls.every(({ method }) => method === 'GET'));
      assert.deepEqual(errors, []);
   } finally {
      await browser.close();
   }
}

test('packaged Workbench follows brief, goal coverage, change evidence and archived tasks', options, () =>
   withBoard(async ({ page, calls, handleWith }) => {
      const archived = { task_id: original, status: 'completed',
         history: { archived: true, intent: { action: 'supersede', replacement_task_id: workflow, reason: unpublished } } };
      const inherited = { task_id: member, parent_task_id: workflow, status: 'awaiting_acceptance',
         history: { archived: true, inherited_archive: true } };
      handleWith((path, query) => {
         if (path === 'brief') return result(query.has('expand') ? { ...brief, omitted: 0,
            tasks: [...brief.tasks, { task_id: task('6'), state: 'completed' }] } : brief);
         if (path.endsWith('/goal')) return result(goal(path.split('/')[1]));
         if (path === `tasks/${workflow}/events/${latest}`) return result({ ...checkpoint, facts: { generation: 2 } });
         if (path === `tasks/${standalone}/events/${otherEvent}`) return result({ ...check, facts: { passed: true, command: unpublished } });
         if (path === `tasks/${workflow}/changes`) {
            return result(query.get('since') === '0' ? { task_id: workflow, has_more: true, next_cursor: first,
               events: [change(first, member, 'member_checkpoint', 'verifying')] }
               : { task_id: workflow, has_more: false, next_cursor: latest, events: [checkpoint] });
         }
         if (path === `tasks/${member}/changes`) return result({ task_id: member, events: [], next_cursor: '0' });
         if (path === 'tasks') {
            switch (query.get('history_view')) {
               case 'archived': return result(query.has('cursor') ? { tasks: [inherited] } : { tasks: [archived], next_cursor: original });
               case 'pending-acceptance': return result({ tasks: [{ ...inherited, pending_acceptance: true }] });
               default: return result({ tasks: [archived, inherited] });
            }
         }
         return { status: 404 };
      });

      await page.goto(origin + base);
      await page.getByRole('button', { name: 'Preview Fixture board task' }).waitFor();
      const trigger = page.getByRole('button', { name: 'Goals & brief' });
      await trigger.press('Enter');
      const panel = page.getByRole('dialog', { name: 'Goals & brief' });
      await panel.getByText('At least 3 visible groups considered · 1 omitted · 1 unresolved').waitFor();
      await panel.getByRole('button', { name: 'Expand brief' }).press('Enter');
      await panel.getByRole('button', { name: task('6'), exact: true }).waitFor();

      const rowFor = id => panel.getByRole('listitem').filter({ has: page.getByRole('button', { name: id, exact: true }) });
      await rowFor(standalone).getByRole('button', { name: 'Latest change' }).press('Enter');
      const evidence = panel.getByRole('region', { name: 'Change evidence' });
      await evidence.getByText('Check result · Passed').waitFor();
      assert.equal(await panel.getByText(unpublished).count(), 0);
      await panel.getByRole('button', { name: 'Brief', exact: true }).press('Enter');
      await rowFor(workflow).getByRole('button', { name: 'Latest change' }).press('Enter');
      await evidence.getByText('Generation 2').waitFor();
      await evidence.getByText(member, { exact: false }).waitFor();
      await panel.getByRole('button', { name: 'Browse change history' }).click();
      await panel.getByText('Member checkpoint', { exact: false }).waitFor();
      await panel.getByRole('button', { name: 'Next page' }).click();
      await panel.getByText('Member checkpoint · Passed', { exact: true }).waitFor();
      assert.ok(calls.some(({ path, query }) => path.endsWith('/changes') && query.since === first));
      await panel.getByRole('button', { name: 'Change evidence' }).press('Enter');
      await evidence.getByText('Generation 2').waitFor();

      await panel.getByRole('button', { name: 'Goal', exact: true }).click();
      await panel.getByText('Original acceptance criteria').waitFor();
      const planning = panel.getByRole('region', { name: 'Before planning more work' });
      await planning.getByRole('button', { name: /sample · check-sample/ }).waitFor();
      await planning.getByRole('button', { name: /new-fields/ }).waitFor();
      assert.doesNotMatch(await planning.textContent(), /check-12|check-23|old-proof|no-generation|no-current-run/);
      await panel.locator('summary', { hasText: 'export-behavior' }).press('Enter');
      await panel.getByText('Exports open after migration.', { exact: true }).waitFor();
      await panel.getByText('Receipt check-23', { exact: true }).waitFor();
      await panel.getByText('Awaiting final evidence', { exact: true }).waitFor();
      await panel.getByText('Stale', { exact: true }).waitFor();
      await panel.getByText('Uncovered', { exact: true }).waitFor();
      assert.equal(await panel.getByText(unpublished).count(), 0);
      await panel.getByRole('button', { name: member, exact: true }).click();
      await panel.getByText('Selected task ' + member, { exact: true }).waitFor();
      await panel.getByRole('button', { name: 'Recent changes', exact: true }).click();
      await panel.getByText('No visible changes on this page.').waitFor();
      assert.ok(calls.some(({ path, query }) => path === `tasks/${member}/changes` && query.since === '0'));

      await panel.getByRole('button', { name: 'History', exact: true }).click();
      await panel.getByRole('button', { name: 'Replacement ' + workflow }).waitFor();
      const views = panel.getByRole('combobox', { name: 'History view' });
      await views.selectOption('archived');
      await panel.getByRole('button', { name: 'Next page' }).click();
      await panel.getByText('Awaiting acceptance at origin · Archived by workflow', { exact: true }).waitFor();
      await views.selectOption('pending-acceptance');
      await panel.getByText('Archived by workflow', { exact: false }).waitFor();
      assert.ok(calls.some(({ path, query }) => path === 'tasks' && query.history_view === 'archived' && query.cursor === original));
      assert.ok(calls.some(({ path, query }) => path === 'tasks' && query.history_view === 'pending-acceptance' && !query.cursor));
      assert.equal(await panel.getByText(unpublished).count(), 0);
      await page.keyboard.press('Escape');
      await panel.waitFor({ state: 'hidden' });
      await page.waitForFunction(button => document.activeElement === button, await trigger.elementHandle());
   })
);

test('packaged Workbench isolates delayed and denied reads, reconnects, and supports older and empty responses on mobile', options, () =>
   withBoard(async ({ page, context, calls, handleWith }) => {
      let mode = 'legacy';
      let releaseGoal;
      const delayed = new Promise(resolve => { releaseGoal = resolve; });
      handleWith(async (path, query) => {
         if (path === 'brief') return result({ tasks: mode === 'empty' ? [] : brief.tasks.map(({ task_id, state }) => ({ task_id, state })) });
         if (path === `tasks/${workflow}/goal`) {
            await delayed;
            return result({ ...goal(workflow), objective: unpublished });
         }
         if (path === `tasks/${standalone}/goal`) {
            return mode === 'denied' ? denied : result(mode === 'legacy'
               ? { task_id: standalone, anchor_task_id: standalone, objective: 'Old projection objective.' }
               : { task_id: standalone, anchor_task_id: standalone, objective: 'Reconnected goal.' });
         }
         if (path === `tasks/${standalone}/changes`) {
            if (mode === 'legacy') return { status: 404 };
            return result(query.get('since') === '0'
               ? { task_id: standalone, events: [change(otherEvent, standalone, 'task_created')], next_cursor: otherEvent, has_more: true }
               : { task_id: standalone, events: [], gap: { reason: 'cursor_missing' }, resync_required: true });
         }
         if (path === `tasks/${standalone}/events/${otherEvent}`) return denied;
         if (path === 'tasks') return result({ tasks: [{ task_id: original, status: 'completed' }] });
         return { status: 404 };
      });
      await page.goto(origin + base);
      await page.getByRole('button', { name: 'Preview Fixture board task' }).waitFor();
      const trigger = page.getByRole('button', { name: 'Goals & brief' });
      await trigger.press('Enter');
      const panel = page.getByRole('dialog', { name: 'Goals & brief' });
      const box = await panel.boundingBox();
      assert.ok(box.x >= 0 && box.x + box.width <= 390);
      const requested = page.waitForRequest(request => new URL(request.url()).pathname === api + `tasks/${workflow}/goal`);
      await panel.getByRole('button', { name: workflow, exact: true }).press('Enter');
      await requested;
      await panel.getByText('Loading…', { exact: true }).waitFor();
      await page.waitForFunction(() => document.activeElement?.textContent === 'Goal');
      assert.ok(calls.some(({ path }) => path === `tasks/${workflow}/goal`));
      await panel.getByRole('button', { name: 'Brief', exact: true }).press('Enter');
      await panel.getByRole('button', { name: standalone, exact: true }).press('Enter');
      await panel.getByText('Old projection objective.', { exact: true }).waitFor();
      releaseGoal();
      await panel.getByText('No original acceptance criteria are available.').waitFor();

      await panel.getByRole('button', { name: 'Recent changes', exact: true }).click();
      await panel.getByText('This workbench API does not provide this view.').waitFor();
      await panel.getByRole('button', { name: 'History', exact: true }).click();
      await panel.getByText('No visible tasks in this history view.').waitFor();
      assert.equal(await panel.getByText(original).count(), 0);
      await panel.getByRole('button', { name: 'Goal', exact: true }).click();
      await panel.getByText('Old projection objective.', { exact: true }).waitFor();

      mode = 'denied';
      await context.setOffline(true);
      await context.setOffline(false);
      await panel.getByText('Sign in or check your workbench permissions.').waitFor();
      assert.equal(await panel.getByText('Old projection objective.').count(), 0);
      assert.equal(await panel.getByText(unpublished).count(), 0);

      mode = 'current';
      await panel.getByRole('button', { name: 'Refresh', exact: true }).click();
      await panel.getByText('Reconnected goal.', { exact: true }).waitFor();
      await panel.getByRole('button', { name: 'Recent changes', exact: true }).click();
      await panel.getByRole('button', { name: 'Next page' }).click();
      await panel.getByText('The change cursor is no longer valid.').waitFor();
      await panel.getByRole('button', { name: 'Replay from the start' }).press('Enter');
      await panel.getByRole('button', { name: 'Change evidence' }).press('Enter');
      await panel.getByText('Sign in or check your workbench permissions.').waitFor();
      assert.equal(await panel.getByText(otherEvent).count(), 0);

      await panel.getByRole('button', { name: 'Goal', exact: true }).click();
      await panel.getByRole('button', { name: 'Open task details' }).click();
      await page.waitForURL(origin + base + 'tasks/' + standalone);
      await panel.waitFor({ state: 'hidden' });
      await trigger.press('Enter');
      await panel.getByText('Reconnected goal.', { exact: true }).waitFor();
      await page.keyboard.press('Escape');
      await panel.waitFor({ state: 'hidden' });
      await page.goBack();
      await page.waitForURL(origin + base);

      mode = 'empty';
      await page.getByRole('combobox', { name: 'Interface language' }).selectOption('zh-CN');
      await page.getByRole('button', { name: '目标与简报' }).press('Enter');
      const mobile = page.getByRole('dialog', { name: '目标与简报' });
      await mobile.getByText('简报中没有可见任务。').waitFor();
      assert.equal(await mobile.getByRole('button', { name: '目标', exact: true }).isDisabled(), true);
      await mobile.getByRole('button', { name: '历史', exact: true }).press('Enter');
      await mobile.getByText('此历史视图中没有可见任务。').waitFor();
      assert.equal(await mobile.getByText(unpublished).count(), 0);
   }, { viewport: { width: 390, height: 760 } })
);

test('brief qualifies recorded containment with its commit, time and scope, and downgrades incomplete proof', options, () =>
   withBoard(async ({ page, handleWith }) => {
      const source_commit = 'a'.repeat(40);
      const observed_at = '2026-01-02T12:00:00Z';
      const observation = { state: 'verified', remote_head: 'b'.repeat(40), observed_at };
      const reminder = { source_commit, target_ref: 'refs/heads/docs', state: 'verified', guidance: 'verified' };
      handleWith(path => path === 'brief' ? result({ tasks: [{ task_id: standalone, state: 'completed',
         delivery_reminders: [{ ...reminder, latest_observation: observation }, { ...reminder, target_ref: 'refs/heads/release',
            latest_observation: { ...observation, observed_at: undefined } }] }] }) : { status: 404 });
      await page.goto(origin + base);
      await page.getByRole('button', { name: 'Goals & brief' }).press('Enter');
      const brief = page.getByRole('dialog', { name: 'Goals & brief' });
      const complete = brief.locator('li').filter({ hasText: 'refs/heads/docs' }).last();
      await complete.getByText(/Stored observation recorded containment/).waitFor();
      assert.match(await complete.innerText(), new RegExp(source_commit));
      assert.match(await complete.innerText(), /2026/);
      assert.match(await complete.innerText(), /Current run, product and remote binding unverified/);
      const partial = brief.locator('li').filter({ hasText: 'refs/heads/release' }).last();
      assert.match(await partial.innerText(), /Delivery proof insufficient/);
      assert.doesNotMatch(await partial.innerText(), /Contained in target branch/);
   }));
