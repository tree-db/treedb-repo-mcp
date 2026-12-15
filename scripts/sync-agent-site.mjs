// Import only public design assets. Neither daemon needs Node or a CDN at run time.
import { execFileSync } from 'node:child_process';
import { mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';
import assert from 'node:assert/strict';

const pin = 'c10390799af047c26a358f1dcc85d86ec43cdf8d';
const dir = resolve(process.argv.at(-1));
const check = process.argv.includes('--check');
const target = 'internal/dashboard/site';
const source = name => readFileSync(resolve(dir, name));
assert.equal(execFileSync('git', ['-C', dir, 'rev-parse', 'HEAD'], {encoding:'utf8'}).trim(), pin);
execFileSync('git', ['-C', dir, 'diff', '--exit-code', 'HEAD', '--', 'public', 'src/agents/AgentSite.astro', 'src/studio/agents/Icon.astro']);
const { variables, presets, lightPresets } = await import(pathToFileURL(resolve(dir, 'public/agent-palette/theme.js')));
const theme = (mode, colors) => ':root[data-theme=' + mode + '] {\n  color-scheme: ' + mode + ';\n' +
  Object.entries(variables(colors.cyber)).map(([key, value]) => '  '+key+': '+value+';').join('\n') + '\n}\n';

if (!check) mkdirSync(target, { recursive:true });
const names = [];
function emit(name, bytes) {
  names.push(name);
  const dest = target + '/' + name;
  if (check) assert.ok(readFileSync(dest).equals(Buffer.from(bytes)), name + ' differs from TreeDB.ai');
  else writeFileSync(dest, bytes);
}
emit('site.css', source('public/agent-home/site.css'));
emit('studio.css', source('public/agent-palette/studio.css'));
emit('theme.css', theme('dark',presets) + theme('light',lightPresets));
emit('LICENSE.txt', source('LICENSE'));
for (const name of ['fonts.css','font-licenses.txt','space-grotesk.woff2','ibm-plex-mono.woff2',
  'source-sans-400.woff2','source-sans-600.woff2','source-sans-700.woff2']) {
  emit(name, source('public/agent-palette/'+name));
}
// Share the exact SVG icon paths from TreeDB.ai Palette Studio (src/studio/agents/Icon.astro).
const iconAstro = source('src/studio/agents/Icon.astro').toString();
const iconMapMatch = iconAstro.match(/const paths = (\{[\s\S]*?\});/);
assert.ok(iconMapMatch, 'Icon.astro paths map changed');
emit('icons.mjs', '// Generated from TreeDB.ai src/studio/agents/Icon.astro by scripts/sync-agent-site.mjs.\nexport const ICON_PATHS = ' + iconMapMatch[1] + ';\n');
// Use the site's own brand component, including its wordmark and adaptive tree.
const astro = source('src/agents/AgentSite.astro').toString();
const brand = astro.match(/<a class="brand" href=\{home\}[^>]*>[\s\S]*?<\/a>/)?.[0];
assert.ok(brand?.includes('set:html={tree}'), 'AgentSite.astro brand changed');
const tree = source('public/treedb-logo-light.svg').toString()
  .replace(/[ \t]+$/gm,'').replaceAll('#2d9e2c','var(--brand-green)').replaceAll('#1d6b1c','var(--text)');
emit('brand.html',brand.replace('{home}','"https://treedb.ai/"').replace('set:html={tree} />','>'+tree+'</svg>')+'\n');
if (check) assert.deepEqual(readdirSync(target).sort(), names.sort());
