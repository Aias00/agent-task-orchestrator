import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import test from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const release = new URL('../release/', import.meta.url);
const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const origin = 'https://ato.invalid';
const mount = '/workbench/board/';
const task = 'task-fixture';
const run = 'run-fixture';

test('task drawer, review decision, input, stop, resume and read-only controls in Chromium', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium',
}, async () => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   try {
      const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1280, height: 900 } });
      page.setDefaultTimeout(6000);
      const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', mount + 'assets/');
      const writes = [];
      const occurrence = { version: 1, kind: 'answer', task_id: task, run_id: run, question_id: 'question', occurrence_id: 'occurrence' };
      let enabled = true;
      let state = 'blocked';
      let question = true;
      let runID = run;
      await page.route(origin + '/**', (route) => {
         const req = route.request();
         const { pathname } = new URL(req.url());
         const ok = (data) => route.fulfill({ json: { schema_version: 1, ok: true, data } });
         const control = { Task: { ID: task }, State: 'applied' };
         if (req.method() === 'POST') {
            const body = req.postDataJSON();
            writes.push({ pathname, key: req.headers()['idempotency-key'], body });
            if (pathname.endsWith('/board/tasks')) return ok({ task_id: task });
            if (pathname.endsWith('/answer')) {
               question = false;
               return ok({ ...control, Detail: { decision: { version: 1, receipt_id: 'decision', state: 'recorded', occurrence } } });
            }
            if (pathname.endsWith('/stop')) state = 'stopped';
            if (pathname.endsWith('/resume')) { state = 'running'; runID = 'run-' + writes.length; }
            if (pathname.endsWith('/inputs')) return ok({ TaskID: task, ID: 'input', Revision: 1 });
            return ok(control);
         }
         if (pathname.endsWith('/execution-board')) {
            const card = { task_id: task, root_task_id: task, run_id: runID, title: 'Browser fixture', kind: 'standalone',
               raw_status: state, display_phase: question ? 'needs_input' : state, assigned_to_me: question, can_resume_after_answer: question && enabled,
               questions: question ? [{ question_id: 'question', occurrence_id: 'occurrence' }] : [],
               allowed_actions: enabled ? question ? ['answer', 'stop', 'input_add'] : state === 'stopped' ? ['resume'] : ['stop', 'input_add'] : ['inspect'] };
            return ok({ groups: [{ root: card, members: [], summary: {} }], filters: {}, assigned_count: Number(question && enabled), snapshot_sequence: writes.length + 1 });
         }
         if (pathname.endsWith('/repositories')) return ok({ repositories: [{ alias: 'demo' }] });
         if (pathname.endsWith('/inbox')) return ok({ task_id: task, requests: [
            { request_id: 'question', task_id: task, question: 'Round 1 of 1. Latest review has 2 findings.', kind: 'review_budget', occurrence },
         ] });
         if (pathname.endsWith('/inputs')) return ok({ task_id: task, stored_revision: 0, inputs: [] });
         if (pathname.endsWith('/trace')) return ok({ task_id: task, run_id: runID, trace_version: 1, source_instance: 'fixture', events: [] });
         if (pathname.endsWith('/activity/stream')) return route.fulfill({ status: 503, body: '' });
         if (pathname.endsWith('/activity')) return ok({ summary: { status: state, current_action: 'Review fixture', review_trend: [] }, events: [], has_more: false });
         if (pathname.includes('/api/')) return ok({ task_id: task, run_id: runID, status: state, role: 'standalone' });
         if (pathname.startsWith(mount + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(pathname.slice(mount.length), release)) });
         const flags = ['actions', 'submit'].map((key) => '<meta name="ato-board-' + key + '" content="' + enabled + '">').join('');
         return route.fulfill({ contentType: 'text/html', body: html.replace('</head>', flags + '</head>') });
      });
      const button = (name) => page.getByRole('button', { name, exact: true });
      await page.goto(origin + mount);
      await button('Create task').click();
      const drawer = page.getByRole('dialog', { name: 'Create task' });
      await drawer.getByLabel('Repository alias').selectOption('demo');
      await drawer.getByLabel('Task objective').fill('Repair fixture');
      await drawer.getByLabel('Authorized changes').fill('Fixture files only');
      await drawer.getByLabel('Manual acceptance criterion').fill('Inspect fixture');
      await drawer.getByLabel('Review mode').selectOption('panel');
      const rounds = drawer.getByRole('spinbutton');
      assert.equal(await rounds.inputValue(), '10');
      await drawer.getByRole('button', { name: 'Deep · 5' }).click();
      assert.equal(await rounds.inputValue(), '5');
      await rounds.fill('3');
      await drawer.getByRole('button', { name: 'Create task' }).click();
      await page.waitForURL('**/tasks/' + task);
      assert.equal(writes[0].body.spec.reviewer.max_review_rounds, 3);
      assert.equal(writes[0].body.spec.reviewer.members.length, 2);
      assert.equal(writes[0].body.repo, 'demo');
      await page.getByText('Round 1 of 1. Latest review has 2 findings.').waitFor();
      await button('Stop rework').waitFor();
      await page.getByRole('textbox', { name: 'Answer', exact: true }).fill('+2');
      await button('Grant rounds and resume').click();
      await button('Stop task').waitFor();
      assert.equal(writes[1].body.answer, '+2');
      assert.deepEqual(writes[2].body.expected_binding, { run_id: run, generation: null, control_epoch: null, only_if_blocked: true });
      const input = page.getByRole('textbox', { name: 'Additional task input' });
      await input.waitFor();
      await button('Additional task input').click();
      assert.equal(await input.evaluate((el) => el === document.activeElement), true);
      await input.fill('Check the fixture again');
      await button('Append input').click();
      await page.waitForFunction(() => document.querySelector('textarea[id^="input-"]')?.value === '');
      assert.equal(writes.at(-1).body.text, 'Check the fixture again');
      await button('Stop task').click();
      await button('Resume execution').click();
      await button('Stop task').waitFor();
      assert.deepEqual(writes.slice(-2).map((w) => w.pathname.split('/').pop()), ['stop', 'resume']);
      assert.ok(writes.every((w) => w.key));
      assert.equal(new Set(writes.map((w) => w.key)).size, writes.length);

      enabled = false;
      await page.reload();
      await page.getByText('Read-only access').waitFor();
      assert.equal(await button('Stop task').count(), 0);
      assert.equal(await button('Append input').count(), 0);
      await page.goto(origin + mount);
      await page.getByText('Browser fixture').first().waitFor();
      assert.equal(await button('Create task').count(), 0);
   } finally {
      await browser.close();
   }
});
