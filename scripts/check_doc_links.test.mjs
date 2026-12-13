import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import test from 'node:test';

test('document link checks skip dependencies at every depth and still report project links', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'ato-doc-links-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const script = join(root, 'scripts/check_doc_links.mjs');
  mkdirSync(dirname(script));
  copyFileSync(new URL('./check_doc_links.mjs', import.meta.url), script);
  const write = (path, content) => {
    const file = join(root, path);
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, content);
  };
  const check = () => spawnSync(process.execPath, [script], { encoding: 'utf8' });
  write('examples/cluster/README.md', '');
  write('packaging/go/README.md', '');
  write('docs/guide/README.md', '[Read more](../index.md)');
  write('docs/index.md', '');
  write('docs/node_modules/package/README.md', '[Dependency](missing-root.md)');
  write('docs/guide/tools/node_modules/dependency/README.md', '[Dependency](missing-nested.md)');
  const clean = check();
  assert.equal(clean.status, 0, clean.stderr);
  assert.equal(clean.stderr, '');

  write('docs/guide/README.md', '[Broken project link](missing-project.md)');
  const broken = check();
  assert.equal(broken.status, 1);
  assert.equal(broken.stderr.trim(), 'docs/guide/README.md: unresolved relative link missing-project.md');
});
