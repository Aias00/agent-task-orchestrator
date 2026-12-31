import assert from 'node:assert/strict';
import test from 'node:test';
import { readFile } from 'node:fs/promises';
import { fileURLToPath, pathToFileURL } from 'node:url';

const playwright = process.env.ATO_BOARD_PLAYWRIGHT;
const release = new URL('../release/', import.meta.url);
const origin = 'https://ato.invalid';
const base = '/workbench/board/';
const api = '/workbench/api/v1/';

test('private plans require a current preview, explicit save and deliberate conflict resolution', {
   skip: !playwright && 'Set ATO_BOARD_PLAYWRIGHT to use Chromium', timeout: 60_000,
}, async t => {
   const { chromium } = await import(pathToFileURL(playwright).href);
   const browser = await chromium.launch({ args: process.platform === 'darwin' ? ['--single-process'] : [] });
   t.after(() => browser.close());
   const page = await browser.newPage({ locale: 'en-GB', viewport: { width: 1152, height: 800 } });
   page.setDefaultTimeout(5000);
   const html = (await readFile(new URL('index.html', release), 'utf8')).replaceAll('./assets/', base + 'assets/')
      .replace('name="ato-api-base" content=""', 'name="ato-api-base" content="' + api + '"')
      .replace('</head>', '<meta name="ato-board-validate" content="true"></head>');
   const project_id = 'project-plans';
   const errors = [], requests = [], saves = [];
   let access = true;
   page.on('pageerror', error => errors.push(String(error)));
   await page.route('**/*', async route => {
      const req = route.request();
      const url = new URL(req.url());
      if (url.origin !== origin) return route.abort();
      if (url.pathname.startsWith(base + 'assets/')) return route.fulfill({ path: fileURLToPath(new URL(url.pathname.slice(base.length), release)) });
      if (url.pathname.startsWith(base)) return route.fulfill({ contentType: 'text/html', body: html });
      const path = url.pathname.slice(api.length);
      const method = req.method();
      const body = req.postDataJSON();
      requests.push({ path, method, body });
      const ok = data => route.fulfill({ json: { schema_version: 1, ok: true, data } });
      if (path === 'board/capabilities') return ok({ can_act: false, can_control: false, can_submit: false, can_answer: false,
         can_read_drafts: access, can_save_drafts: access });
      if (path === 'execution-board') return ok({ groups: [], snapshot_sequence: 1, assigned_count: 0,
         filters: { projects: [project_id], display_phases: [], responsible: [], nodes: [] } });
      if (path === 'validate') return ok({ valid: true, repo: body.repo, backend: 'local', spec_sha256: String(body.spec.n),
         dependency_graph: { nodes: [{ child_key: 'bench', spec_sha256: String(body.spec.n), depends_on: [], deliverables: [] }], handoffs: [] } });
      if (path === 'board/me/drafts' && method === 'GET') return ok({ has_more: false, items: [
         { project_id: 'unrelated', id: 'other', revision: 2, title: 'Other project', objective: '' },
         { project_id, id: 'closed', revision: 2, title: 'Published', objective: '', published_issue: 'old' },
         { project_id, id: 'plan-id', revision: 1, title: 'Private one', objective: 'My objective', repo: 'demo', spec: { n: 1 } },
      ] });
      if (path === 'board/me/drafts' && method === 'POST') {
         const { draft } = body;
         saves.push({ draft, key: req.headers()['idempotency-key'] });
         if (saves.length === 1) return route.abort('failed');
         if (saves.length === 3) return route.fulfill({ status: 409, json: { schema_version: 1, ok: false,
            error: { code: 'STALE_REQUEST' }, data: { changed_fields: ['spec', 'source'], current: { ...draft,
               revision: 2, spec: { n: 8 }, source: 'another tab', messages: [{ id: 'private', text: 'retained' }] } } } });
         return ok({ ...draft, id: 'plan-id', revision: (draft.revision ?? 0) + 1 });
      }
      if (method !== 'GET') errors.push('Unexpected write to ' + path);
      return route.fulfill({ status: 404, json: {} });
   });
   const button = name => page.getByRole('button', { name, exact: true });
   const open = () => button('Dispatch preflight').click();
   await page.goto(origin + base + '?project_id=' + project_id);
   await open();
   const spec = page.getByLabel('Task spec JSON');
   const validate = () => button('Validate and preview').click();
   await page.getByLabel('Repository alias').fill('demo');
   await page.getByLabel('Plan title').fill('Private one');
   await spec.fill('{"n":1}');
   assert.equal(await button('Save private plan').isDisabled(), true);
   await validate();
   await page.getByText('bench', { exact: true }).waitFor();
   assert.equal(saves.length, 0);
   await button('Save private plan').click();
   await page.getByText(/Could not confirm the draft/).waitFor();
   await button('Save private plan').click();
   await page.getByText('Saved revision 1', { exact: true }).waitFor();
   assert.ok(saves[0].key);
   assert.deepEqual(saves[0], saves[1]);
   assert.equal(saves[0].draft.project_id, project_id);
   await button('Browse my drafts').click();
   await button('Private one · revision 1').click();
   assert.equal(await page.getByText(/Other project|Published ·/).count(), 0);
   await button('Replace editor contents').click();
   await spec.fill('{"n":2}');
   assert.equal(await button('Update private plan').isDisabled(), true);
   await validate();
   await button('Update private plan').click();
   await page.getByText(/The draft changed/).waitFor();
   assert.equal(await spec.inputValue(), '{"n":2}');
   assert.equal(await button('Update private plan').isDisabled(), true);
   await button('Keep edits for comparison').click();
   assert.equal(await button('Update private plan').isDisabled(), true);
   await validate();
   await button('Update private plan').click();
   await page.getByText('Saved revision 3', { exact: true }).waitFor();
   const last = saves.at(-1);
   assert.equal(last.draft.revision, 2);
   assert.equal(last.draft.source, 'another tab');
   assert.equal(last.draft.messages[0].text, 'retained');
   assert.equal(last.draft.spec.n, 2);
   assert.notEqual(last.key, saves[2].key);
   assert.deepEqual(requests.filter(r => r.path === 'validate').map(r => r.body.spec.n), [1, 2, 8, 2]);
   assert.ok(!JSON.stringify(await page.evaluate(() => ({ ...localStorage, ...sessionStorage }))).includes('Private one'));
   access = false;
   const revoked = page.waitForResponse(r => r.url().endsWith('board/capabilities'));
   await page.evaluate(() => window.dispatchEvent(new Event('focus')));
   await revoked;
   await spec.waitFor({ state: 'hidden' });
   await open();
   assert.equal(await spec.inputValue(), '');
   assert.equal(await page.getByLabel('Plan title').count(), 0);
   assert.equal(saves.length, 4);
   assert.deepEqual(errors, []);
});
