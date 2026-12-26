// Prints the licences of everything that ends up in the program. Usage: node notices.mjs <built immich checkout>
import { execFileSync } from 'node:child_process';
import { existsSync, readFileSync, readdirSync } from 'node:fs';
import path from 'node:path';

const immich = process.argv[2];
const root = path.join(import.meta.dirname, '..');
const groups = new Map(); // text -> names, so that a licence shared by many packages is printed once
const add = (name, text) => groups.set(text, [...(groups.get(text) ?? []), name]);
const textsIn = (dir) =>
  readdirSync(dir)
    .filter((file) => /^(licen[cs]e|copying|notice)/i.test(file) && !/\.(js|ts|json)$/i.test(file))
    .sort()
    .map((file) => readFileSync(path.join(dir, file), 'utf8').replaceAll('\r\n', '\n').trim())
    .join('\n\n');

// Go modules; the Go runtime and standard library have the same licence as golang.org/x
for (const file of readdirSync(path.join(root, 'vendor'), { recursive: true }).sort()) {
  if (path.basename(file) === 'LICENSE') {
    const dir = path.dirname(file);
    add(dir.replaceAll('\\', '/'), textsIn(path.join(root, 'vendor', dir)));
  }
}
add('heic.wasm', readFileSync(path.join(root, 'licenses/heic-wasm.txt'), 'utf8').trim());
add('Fonts', readFileSync(path.join(root, 'licenses/fonts.txt'), 'utf8').trim());

// npm packages: the dependencies of the web app and the build tools that leave code in it
const list = (...args) =>
  Object.values(
    JSON.parse(
      execFileSync('pnpm', ['--config.engine-strict=false', '--filter', 'immich-web', 'licenses', 'list', ...args, '--json'], {
        cwd: immich,
        encoding: 'utf8',
        maxBuffer: 1 << 28,
        shell: process.platform === 'win32',
      }),
    ),
  ).flat();
const tools = new Set(['svelte', '@sveltejs/kit', 'vite', 'tailwindcss']);
const packages = new Map();
for (const p of [...list('--prod'), ...list('--dev').filter((p) => tools.has(p.name))]) {
  if (!p.name.startsWith('@futo-org/')) {
    packages.set(p.name, p); // FUTO Backups is removed by patch.mjs
  }
}
if (packages.size < 50 || !packages.has('svelte')) {
  throw new Error(`only ${packages.size} npm packages found`);
}
for (const [name, p] of [...packages].sort(([a], [b]) => (a < b ? -1 : 1))) {
  const text = p.paths.filter((dir) => dir && existsSync(dir)).map(textsIn).find(Boolean);
  const author = p.author ? `, ${p.author}` : '';
  add(`${name} ${p.versions.join(', ')}`, text ?? `Licence: ${p.license}${author}${p.homepage ? ` (${p.homepage})` : ''}`);
}

for (const [text, names] of groups) {
  console.log(`${'='.repeat(72)}\n${names.join('\n')}\n\n${text}\n`);
}
