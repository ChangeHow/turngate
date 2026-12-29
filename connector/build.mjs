import { copyFile, readFile, mkdir, writeFile } from 'node:fs/promises';
import { existsSync } from 'node:fs';
import { execFileSync } from 'node:child_process';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';
import { ChevronDown, Download, Eye, EyeOff, Pencil, RefreshCw } from 'lucide-react';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import brands from './brands/icons.json' with { type: 'json' };

const root = fileURLToPath(new URL('.', import.meta.url));
const source = JSON.parse(await readFile(new URL('package.json', import.meta.url), 'utf8'));
const release = process.argv.includes('--release');
const dist = join(root, release ? 'release' : 'dist');
// Never publish files left by an earlier build.
if (release) await mkdir(dist);
const compiler = join(root, 'node_modules/typescript/bin/tsc');
for (const project of ['tsconfig.json', 'page/tsconfig.json']) {
  execFileSync(process.execPath, [compiler, '--project', project, '--outDir', dist], { cwd: root, stdio: 'inherit' });
}
await mkdir(join(dist, 'page'), { recursive: true });
function compressHelper(file, target = {}) {
  execFileSync('go', ['-C', 'compress', 'build', '-trimpath', '-buildvcs=false', '-ldflags=-s -w', '-o', join(dist, file), '.'],
    { cwd: root, stdio: 'inherit', env: { ...process.env, CGO_ENABLED: '0', ...target } });
}
if (release) {
  for (const GOOS of ['darwin', 'linux']) {
    for (const GOARCH of ['arm64', 'amd64']) {
      compressHelper(`bin/turngate-compress-${GOOS}-${GOARCH === 'amd64' ? 'x64' : GOARCH}`, { GOOS, GOARCH });
    }
  }
} else {
  compressHelper('turngate-compress');
}

const svg = Icon => renderToStaticMarkup(createElement(Icon, { 'aria-hidden': true }));
const icons = Object.fromEntries(Object.entries({ ChevronDown, Download, Eye, EyeOff, Pencil, RefreshCw }).map(([name, icon]) => [name, svg(icon)]));
await copyFile(join(root, 'turngate.svg'), join(dist, 'turngate.svg'));
for (const file of ['index.html', 'style.css']) await copyFile(join(root, 'page', file), join(dist, 'page', file));
await build({
  absWorkingDir: root, entryPoints: ['page/main.ts'], outfile: join(dist, 'page/app.js'),
  bundle: true, minify: true, format: 'esm',
  define: { __ICONS__: JSON.stringify(icons), __BRAND_ICONS__: JSON.stringify(brands) },
});

const go = args => execFileSync('go', ['-C', 'compress', ...args], { cwd: root, encoding: 'utf8' }).trim();
const goroot = go(['env', 'GOROOT']);
// Homebrew keeps the Go license one directory above libexec.
const goLicense = join(goroot, 'LICENSE');
const licenses = {
  'Magpie Connector (page components and styles)': join(root, 'LICENSE.magpie'),
  '@lobehub/icons (OpenAI, Z.ai, DeepSeek)': join(root, 'brands', 'LICENSE'),
  ...Object.fromEntries(['@openchamber/sdk', '@thilakbhat/heatmap-ui', 'react', 'react-dom', 'scheduler', 'lucide-react', 'zod']
    .map(pkg => [pkg, join(root, 'node_modules', pkg, 'LICENSE')])),
  'Go runtime': existsSync(goLicense) ? goLicense : join(goroot, '..', 'LICENSE'),
  'github.com/klauspost/compress': join(go(['list', '-m', '-f', '{{.Dir}}', 'github.com/klauspost/compress']), 'LICENSE'),
};
const notices = await Promise.all(Object.entries(licenses).map(async ([name, file]) => `${name}\n${await readFile(file, 'utf8')}`));
await writeFile(join(dist, 'THIRD_PARTY_NOTICES'), notices.join('\n'));

// Install only this directory: no compiler, source tree, runtime dependency, or lifecycle script is needed.
const manifest = Object.fromEntries(['name', 'version', 'private', 'type', 'description', 'engines', 'openchamber']
  .map(key => [key, source[key]]));
await writeFile(join(dist, 'package.json'), `${JSON.stringify(manifest, null, 2)}\n`);
