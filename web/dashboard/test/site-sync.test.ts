import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import {
  existsSync,
  linkSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { afterEach, describe, expect, test } from 'vitest';

import {
  BRAND_ARIA_LABEL,
  BRAND_HOME_URL,
  BRAND_HTML,
  BRAND_TEMPLATE_ID,
  cloneBrandTemplate,
} from '../src/shared/brand';
import { ICON_NAMES, ICON_PATHS, iconPath } from '../src/shared/icons';

const REPO_ROOT = resolve(import.meta.dirname, '../../..');
const SYNC_SCRIPT = resolve(REPO_ROOT, 'scripts/sync-agent-site.mjs');
const CI_WORKFLOW = resolve(REPO_ROOT, '.github/workflows/ci.yml');
const QUALIFY_WORKFLOW = resolve(REPO_ROOT, '.github/workflows/qualify-engine.yml');
const SITE_DIR = resolve(REPO_ROOT, 'internal/dashboard/site');

const EXPECTED_SITE_PIN = 'e069095f1d13231d90011edd0318732c21bdecb2';
const RETIRED_SITE_PIN = 'c10390799af047c26a358f1dcc85d86ec43cdf8d';

function sha256(buf: Buffer | string): string {
  return createHash('sha256').update(buf).digest('hex');
}

function extractWorkflowSiteRef(workflowText: string, workflowName: string): string {
  const match = workflowText.match(
    /repository:\s*tree-db\/treedb-site\r?\n\s*ref:\s*([0-9a-f]{40})\b/,
  );
  if (!match) {
    throw new Error(`could not locate tree-db/treedb-site ref in ${workflowName}`);
  }
  return match[1];
}

const tempDirs: string[] = [];

function makeTempDir(prefix: string): string {
  const dir = mkdtempSync(join(tmpdir(), prefix));
  tempDirs.push(dir);
  return dir;
}

function writeFile(root: string, relPath: string, content: string | Buffer): Buffer {
  const full = join(root, relPath);
  mkdirSync(dirname(full), { recursive: true });
  const buf = Buffer.isBuffer(content) ? content : Buffer.from(content, 'utf8');
  writeFileSync(full, buf);
  return buf;
}

interface FixtureOptions {
  schemaVersion?: unknown;
  pkgName?: unknown;
  extraFiles?: Record<string, string>;
  mutateManifest?: (manifest: Record<string, unknown>) => void;
}

function createSiteFixture(opts: FixtureOptions = {}) {
  const sourceDir = makeTempDir('treedb-site-src-');
  const targetDir = makeTempDir('treedb-site-dst-');

  const filesMap: Record<string, string> = {
    LICENSE: 'Apache-2.0\n',
    'packages/ui/brand.html': '<a class="brand" href="https://treedb.ai/"><span>TreeDB<span>.ai</span></span></a>\n',
    'packages/ui/brand.mjs': 'export const DEFAULT_BRAND_HOME = "https://treedb.ai/";\n',
    'packages/ui/icons.mjs': 'export const ICON_PATHS = { check: "m4 12 5 5L20 6" };\n',
    'packages/ui/theme.css': ':root[data-theme=dark] { --accent-ink: #0f0; }\n',
    'public/agent-home/site.css': '.topbar { display: flex; }\n',
    ...(opts.extraFiles ?? {}),
  };

  const manifestFiles: Record<string, { sha256: string; bytes: number }> = {};
  for (const [relPath, text] of Object.entries(filesMap)) {
    const buf = writeFile(sourceDir, relPath, text);
    manifestFiles[relPath] = { sha256: sha256(buf), bytes: buf.byteLength };
  }

  const manifest: Record<string, unknown> = {
    schemaVersion: opts.schemaVersion ?? 1,
    package: opts.pkgName ?? '@tree-db/ui',
    preset: 'cyber',
    siteAssets: {
      'LICENSE.txt': 'LICENSE',
      'brand.html': 'packages/ui/brand.html',
      'icons.mjs': 'packages/ui/icons.mjs',
      'site.css': 'public/agent-home/site.css',
      'theme.css': 'packages/ui/theme.css',
    },
    files: manifestFiles,
  };
  if (opts.mutateManifest) {
    opts.mutateManifest(manifest);
  }
  writeFile(sourceDir, 'packages/ui/manifest.json', JSON.stringify(manifest, null, 2) + '\n');
  return { sourceDir, targetDir, manifest };
}

afterEach(() => {
  while (tempDirs.length > 0) {
    const dir = tempDirs.pop()!;
    rmSync(dir, { recursive: true, force: true });
  }
});

describe('scripts/sync-agent-site.mjs contract', () => {
  test('retires .astro regex scraping and reads packages/ui/manifest.json with SHA-256 verification', () => {
    const src = readFileSync(SYNC_SCRIPT, 'utf8');
    expect(src).not.toContain('.astro');
    expect(src).not.toContain('AgentSite.astro');
    expect(src).not.toContain('Icon.astro');
    expect(src).not.toContain('.match(');
    expect(src).toContain('packages/ui/manifest.json');
    expect(src).toContain('sha256');
  });

  test('synchronizes all three treedb-site commit SHA pins identically', () => {
    const syncSrc = readFileSync(SYNC_SCRIPT, 'utf8');
    const ciSrc = readFileSync(CI_WORKFLOW, 'utf8');
    const qualifySrc = readFileSync(QUALIFY_WORKFLOW, 'utf8');

    const pinMatch = syncSrc.match(/const\s+pin\s*=\s*['"]([0-9a-f]{40})['"]/);
    expect(pinMatch, 'scripts/sync-agent-site.mjs must declare a 40-char hex pin constant').not.toBeNull();
    const syncPin = pinMatch![1];
    const ciPin = extractWorkflowSiteRef(ciSrc, '.github/workflows/ci.yml');
    const qualifyPin = extractWorkflowSiteRef(qualifySrc, '.github/workflows/qualify-engine.yml');

    expect(syncPin).toBe(EXPECTED_SITE_PIN);
    expect(ciPin).toBe(syncPin);
    expect(qualifyPin).toBe(syncPin);

    for (const text of [syncSrc, ciSrc, qualifySrc]) {
      expect(text).not.toContain(RETIRED_SITE_PIN);
    }
  });

  test('enforces manifest SHA-256 verification and fails closed on tampering or invalid manifests', async () => {
    const mod = await import('../../../scripts/sync-agent-site.mjs');
    expect(typeof mod.syncAgentSite).toBe('function');
    expect(mod.TREEDB_SITE_PIN).toBe(EXPECTED_SITE_PIN);

    // 1. Happy path: sync then --check passes.
    const happy = createSiteFixture();
    mod.syncAgentSite({ sourceDir: happy.sourceDir, targetDir: happy.targetDir, check: false, requireGitPin: false });
    expect(() =>
      mod.syncAgentSite({ sourceDir: happy.sourceDir, targetDir: happy.targetDir, check: true, requireGitPin: false }),
    ).not.toThrow();

    // 2. Tampered source asset (same length or different length) fails closed on SHA-256 check.
    writeFile(happy.sourceDir, 'packages/ui/icons.mjs', 'export const ICON_PATHS = { check: "m4 12 5 5L20 7" };\n');
    expect(() =>
      mod.syncAgentSite({ sourceDir: happy.sourceDir, targetDir: happy.targetDir, check: true, requireGitPin: false }),
    ).toThrow(/sha256/i);

    // 3. Tampered non-siteAsset tracked in manifest.files also fails closed.
    const tamperExport = createSiteFixture();
    mod.syncAgentSite({
      sourceDir: tamperExport.sourceDir,
      targetDir: tamperExport.targetDir,
      check: false,
      requireGitPin: false,
    });
    writeFile(tamperExport.sourceDir, 'packages/ui/brand.mjs', 'export const DEFAULT_BRAND_HOME = "https://evil.example/";\n');
    expect(() =>
      mod.syncAgentSite({
        sourceDir: tamperExport.sourceDir,
        targetDir: tamperExport.targetDir,
        check: true,
        requireGitPin: false,
      }),
    ).toThrow(/sha256|byte length/i);

    // 4. Tampered destination file in targetDir fails closed.
    const tamperDest = createSiteFixture();
    mod.syncAgentSite({
      sourceDir: tamperDest.sourceDir,
      targetDir: tamperDest.targetDir,
      check: false,
      requireGitPin: false,
    });
    writeFile(tamperDest.targetDir, 'theme.css', ':root { --accent-ink: red; }\n');
    expect(() =>
      mod.syncAgentSite({
        sourceDir: tamperDest.sourceDir,
        targetDir: tamperDest.targetDir,
        check: true,
        requireGitPin: false,
      }),
    ).toThrow(/differs/i);

    // 5. Extra untracked file in targetDir fails closed.
    const extraDest = createSiteFixture();
    mod.syncAgentSite({
      sourceDir: extraDest.sourceDir,
      targetDir: extraDest.targetDir,
      check: false,
      requireGitPin: false,
    });
    writeFile(extraDest.targetDir, 'stale.css', 'body {}\n');
    expect(() =>
      mod.syncAgentSite({
        sourceDir: extraDest.sourceDir,
        targetDir: extraDest.targetDir,
        check: true,
        requireGitPin: false,
      }),
    ).toThrow();

    // 6. Missing manifest.json fails closed.
    const missingManifest = makeTempDir('treedb-site-missing-');
    expect(() =>
      mod.syncAgentSite({ sourceDir: missingManifest, targetDir: happy.targetDir, check: true, requireGitPin: false }),
    ).toThrow(/manifest\.json/i);

    // 7. Unknown schemaVersion fails closed.
    const badSchema = createSiteFixture({ schemaVersion: 99 });
    expect(() =>
      mod.syncAgentSite({ sourceDir: badSchema.sourceDir, targetDir: badSchema.targetDir, check: true, requireGitPin: false }),
    ).toThrow(/schemaVersion/i);

    // 8. Path traversal in manifest.files fails closed.
    const traversal = createSiteFixture({
      mutateManifest(m) {
        const files = m.files as Record<string, unknown>;
        files['../escape.txt'] = { sha256: '0'.repeat(64), bytes: 1 };
      },
    });
    expect(() =>
      mod.syncAgentSite({ sourceDir: traversal.sourceDir, targetDir: traversal.targetDir, check: true, requireGitPin: false }),
    ).toThrow(/invalid|traversal|relative/i);

    // 9. Path traversal / dotfile in siteAssets target name fails closed.
    const badTargetName = createSiteFixture({
      mutateManifest(m) {
        const assets = m.siteAssets as Record<string, string>;
        assets['../escape.css'] = 'packages/ui/theme.css';
      },
    });
    expect(() =>
      mod.syncAgentSite({
        sourceDir: badTargetName.sourceDir,
        targetDir: badTargetName.targetDir,
        check: true,
        requireGitPin: false,
      }),
    ).toThrow(/invalid|target/i);

    // 10. siteAssets entry missing from manifest.files fails closed.
    const unverifiedAsset = createSiteFixture({
      mutateManifest(m) {
        const assets = m.siteAssets as Record<string, string>;
        assets['unverified.txt'] = 'public/unverified.txt';
      },
    });
    writeFile(unverifiedAsset.sourceDir, 'public/unverified.txt', 'hello\n');
    expect(() =>
      mod.syncAgentSite({
        sourceDir: unverifiedAsset.sourceDir,
        targetDir: unverifiedAsset.targetDir,
        check: true,
        requireGitPin: false,
      }),
    ).toThrow(/manifest\.files/i);

    // 11. Symlink escaping sourceDir fails closed.
    const outsideDir = makeTempDir('treedb-site-outside-');
    const outsideFile = join(outsideDir, 'secret.txt');
    writeFileSync(outsideFile, 'secret\n');
    const symlinked = createSiteFixture({
      mutateManifest(m) {
        const files = m.files as Record<string, unknown>;
        files['public/link.txt'] = { sha256: sha256('secret\n'), bytes: 7 };
      },
    });
    mkdirSync(join(symlinked.sourceDir, 'public'), { recursive: true });
    symlinkSync(outsideFile, join(symlinked.sourceDir, 'public/link.txt'));
    expect(() =>
      mod.syncAgentSite({
        sourceDir: symlinked.sourceDir,
        targetDir: symlinked.targetDir,
        check: true,
        requireGitPin: false,
      }),
    ).toThrow(/escapes|outside|symlink/i);
  });

  test('rejects symlinked destination directories, dangling destination symlinks, and unexpected entries without destructive deletes', async () => {
    const mod = await import('../../../scripts/sync-agent-site.mjs');

    // 1. Symlinked destination directory, existing target below symlink, and missing target
    //    whose nearest existing parent sits below a symlink are all rejected before any write.
    const symlinkTargetFixture = createSiteFixture();
    const realOutsideTarget = makeTempDir('treedb-site-real-dst-');
    const existingSubTarget = join(realOutsideTarget, 'sub', 'existing-out');
    mkdirSync(existingSubTarget, { recursive: true });
    const linkParent = makeTempDir('treedb-site-link-parent-');
    const symlinkTarget = join(linkParent, 'site-link');
    symlinkSync(realOutsideTarget, symlinkTarget);

    expect(() =>
      mod.syncAgentSite({
        sourceDir: symlinkTargetFixture.sourceDir,
        targetDir: symlinkTarget,
        check: false,
        requireGitPin: false,
      }),
    ).toThrow(/symlinked (target directory|path component)/i);
    expect(readdirSync(realOutsideTarget)).toEqual(['sub']);

    expect(() =>
      mod.syncAgentSite({
        sourceDir: symlinkTargetFixture.sourceDir,
        targetDir: join(symlinkTarget, 'sub', 'existing-out'),
        check: false,
        requireGitPin: false,
      }),
    ).toThrow(/symlinked path component/i);
    expect(readdirSync(existingSubTarget)).toEqual([]);

    expect(() =>
      mod.syncAgentSite({
        sourceDir: symlinkTargetFixture.sourceDir,
        targetDir: join(symlinkTarget, 'sub', 'missing-out'),
        check: false,
        requireGitPin: false,
      }),
    ).toThrow(/symlinked path component/i);
    expect(existsSync(join(realOutsideTarget, 'sub', 'missing-out'))).toBe(false);

    // 2. Dangling destination symlink rejected without creating external target or writing siblings.
    const danglingFixture = createSiteFixture();
    const outsideDir = makeTempDir('treedb-site-dangling-out-');
    const externalFile = join(outsideDir, 'must-not-be-created.css');
    symlinkSync(externalFile, join(danglingFixture.targetDir, 'theme.css'));

    expect(() =>
      mod.syncAgentSite({
        sourceDir: danglingFixture.sourceDir,
        targetDir: danglingFixture.targetDir,
        check: false,
        requireGitPin: false,
      }),
    ).toThrow(/symlinked target file/i);
    expect(existsSync(externalFile)).toBe(false);
    expect(existsSync(join(danglingFixture.targetDir, 'LICENSE.txt'))).toBe(false);

    // 3. Atomic temp+rename replaces hard-linked destination files without mutating external hard link.
    const hardlinkFixture = createSiteFixture();
    const hardlinkOutsideDir = makeTempDir('treedb-site-hardlink-out-');
    const externalHardlink = join(hardlinkOutsideDir, 'shared-inode.css');
    writeFileSync(externalHardlink, 'original external content\n');
    linkSync(externalHardlink, join(hardlinkFixture.targetDir, 'theme.css'));

    mod.syncAgentSite({
      sourceDir: hardlinkFixture.sourceDir,
      targetDir: hardlinkFixture.targetDir,
      check: false,
      requireGitPin: false,
    });
    expect(readFileSync(join(hardlinkFixture.targetDir, 'theme.css'), 'utf8')).toBe(
      ':root[data-theme=dark] { --accent-ink: #0f0; }\n',
    );
    expect(readFileSync(externalHardlink, 'utf8')).toBe('original external content\n');

    // 4. Unexpected files and directories in destination fail closed without deleting them.
    const unexpectedFixture = createSiteFixture();
    mod.syncAgentSite({
      sourceDir: unexpectedFixture.sourceDir,
      targetDir: unexpectedFixture.targetDir,
      check: false,
      requireGitPin: false,
    });
    const unexpectedFile = join(unexpectedFixture.targetDir, 'notes.txt');
    const unexpectedNestedFile = join(unexpectedFixture.targetDir, 'local-dir', 'keep.txt');
    writeFileSync(unexpectedFile, 'keep me\n');
    mkdirSync(dirname(unexpectedNestedFile), { recursive: true });
    writeFileSync(unexpectedNestedFile, 'nested keep\n');

    expect(() =>
      mod.syncAgentSite({
        sourceDir: unexpectedFixture.sourceDir,
        targetDir: unexpectedFixture.targetDir,
        check: false,
        requireGitPin: false,
      }),
    ).toThrow(/unexpected entries[\s\S]*local-dir[\s\S]*notes\.txt/i);
    expect(readFileSync(unexpectedFile, 'utf8')).toBe('keep me\n');
    expect(readFileSync(unexpectedNestedFile, 'utf8')).toBe('nested keep\n');
  });

  test('syncs and verifies cleanly from a clean core.autocrlf=true CRLF git checkout and enforces LF via .gitattributes', async () => {
    const mod = await import('../../../scripts/sync-agent-site.mjs');

    const gitattrs = readFileSync(resolve(REPO_ROOT, '.gitattributes'), 'utf8');
    for (const rule of [
      'internal/dashboard/site/*.css text eol=lf',
      'internal/dashboard/site/*.html text eol=lf',
      'internal/dashboard/site/*.mjs text eol=lf',
      'internal/dashboard/site/*.txt text eol=lf',
    ]) {
      expect(gitattrs).toContain(rule);
    }

    const crlfFixture = createSiteFixture({
      extraFiles: {
        'packages/ui/theme.css': ':root[data-theme=dark] {\n  --accent-ink: #0f0;\n}\n',
      },
    });
    const git = (...args: string[]) =>
      execFileSync('git', ['-C', crlfFixture.sourceDir, ...args], { encoding: 'utf8' });

    git('init');
    git('config', 'user.name', 'Test User');
    git('config', 'user.email', 'test@example.com');
    git('config', 'core.autocrlf', 'false');
    git('add', '.');
    git('commit', '-m', 'init ui kit');
    const headSha = git('rev-parse', 'HEAD').trim();

    // Simulate a clean Windows CRLF working-tree checkout.
    git('config', 'core.autocrlf', 'true');
    rmSync(join(crlfFixture.sourceDir, 'LICENSE'), { force: true });
    rmSync(join(crlfFixture.sourceDir, 'packages'), { recursive: true, force: true });
    rmSync(join(crlfFixture.sourceDir, 'public'), { recursive: true, force: true });
    git('checkout', '--', '.');

    expect(readFileSync(join(crlfFixture.sourceDir, 'packages/ui/theme.css'), 'utf8')).toContain('\r\n');
    expect(git('status', '--porcelain').trim()).toBe('');

    mod.syncAgentSite({
      sourceDir: crlfFixture.sourceDir,
      targetDir: crlfFixture.targetDir,
      check: false,
      requireGitPin: true,
      expectedPin: headSha,
    });
    const syncedTheme = readFileSync(join(crlfFixture.targetDir, 'theme.css'), 'utf8');
    expect(syncedTheme).toBe(':root[data-theme=dark] {\n  --accent-ink: #0f0;\n}\n');
    expect(syncedTheme).not.toContain('\r\n');

    expect(() =>
      mod.syncAgentSite({
        sourceDir: crlfFixture.sourceDir,
        targetDir: crlfFixture.targetDir,
        check: true,
        requireGitPin: true,
        expectedPin: headSha,
      }),
    ).not.toThrow();
  });

  test('CLI fails closed when git checkout pin check fails or site dir argument is omitted', () => {
    const nonGit = createSiteFixture();
    expect(() =>
      execFileSync(process.execPath, [SYNC_SCRIPT, '--check', nonGit.sourceDir], {
        cwd: REPO_ROOT,
        stdio: 'pipe',
      }),
    ).toThrow();

    expect(() =>
      execFileSync(process.execPath, [SYNC_SCRIPT, '--check'], {
        cwd: REPO_ROOT,
        stdio: 'pipe',
      }),
    ).toThrow();
  });
});

describe('shared UI kit typed imports', () => {
  test('icons.ts exports canonical ICON_PATHS from internal/dashboard/site/icons.mjs with no inline SVG map', () => {
    expect(ICON_NAMES.length).toBeGreaterThan(10);
    expect(iconPath('warning')).toBe(ICON_PATHS.warning);
    expect(iconPath('sun')).toBe(ICON_PATHS.sun);

    const iconsSrc = readFileSync(resolve(REPO_ROOT, 'web/dashboard/src/shared/icons.ts'), 'utf8');
    expect(iconsSrc).toContain('internal/dashboard/site/icons.mjs');
    expect(iconsSrc).not.toContain('m12 3 10 17H2L12 3Z');

    const formatSrc = readFileSync(resolve(REPO_ROOT, 'web/dashboard/src/shared/format.ts'), 'utf8');
    expect(formatSrc).toContain('internal/dashboard/site/icons.mjs');
    expect(formatSrc).not.toContain('m12 3 10 17H2L12 3Z');
  });

  test('brand.ts consumes synced internal/dashboard/site/brand.html and clones brand template safely', () => {
    const diskBrand = readFileSync(resolve(SITE_DIR, 'brand.html'), 'utf8').trim();
    expect(BRAND_HTML).toBe(diskBrand);
    expect(BRAND_HTML).toContain(BRAND_HOME_URL);
    expect(BRAND_HTML).toContain(BRAND_ARIA_LABEL);
    expect(BRAND_HTML).toContain('var(--brand-green)');

    document.body.innerHTML = '';
    expect(cloneBrandTemplate(document)).toBeNull();

    document.body.innerHTML = `<template id="${BRAND_TEMPLATE_ID}">${BRAND_HTML}</template>`;
    const frag = cloneBrandTemplate(document);
    expect(frag).not.toBeNull();
    const link = frag!.querySelector('a.brand');
    expect(link?.getAttribute('href')).toBe(BRAND_HOME_URL);
    expect(link?.querySelector('svg')).not.toBeNull();
  });
});
