import { existsSync, readdirSync, readFileSync } from 'node:fs';
import { dirname, isAbsolute, relative, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('../', import.meta.url));
const files = [
  ...readdirSync(root).filter(name => /^README.*\.md$/.test(name)),
  ...readdirSync(resolve(root, 'docs'), { recursive: true })
    .filter(name => name.endsWith('.md')).map(name => 'docs/' + name),
  'examples/cluster/README.md',
  'packaging/go/README.md',
];

for (const file of files) {
  const markdown = readFileSync(resolve(root, file), 'utf8')
    .replace(/^ {0,3}(`{3,}|~{3,})[^\n]*\n[\s\S]*?^ {0,3}\1[ \t]*$/gm, '')
    .replace(/<!--[^]*?-->/g, '')
    .replace(/`+[^`\n]*`+/g, '');
  const links = /\]\(\s*(?:<([^>\n]+)>|([^\s)]+))|^ {0,3}\[[^\]\n]+\]:\s*(?:<([^>\n]+)>|(\S+))|\b(?:href|src|srcset)="([^"]+)"/gm;
  for (const match of markdown.matchAll(links)) {
    const link = match.slice(1).find(value => value !== undefined);
    if (/^(?:[\w+.-]+:|\/\/|#|\/)/.test(link)) continue;
    let target;
    try {
      target = resolve(root, dirname(file), decodeURIComponent(link.split(/[?#]/, 1)[0]));
      const location = relative(root, target);
      if (!isAbsolute(location) && location !== '..' && !location.startsWith('../') && existsSync(target)) continue;
    } catch {
      // Report invalid URL escapes alongside missing local targets.
    }
    console.error(`${file}: unresolved relative link ${link}`);
    process.exitCode = 1;
  }
}
