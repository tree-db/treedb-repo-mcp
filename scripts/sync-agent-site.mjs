// Sync public TreeDB.ai UI design assets from tree-db/treedb-site's tracked
// packages/ui/manifest.json. Neither daemon needs Node or a CDN at run time.
import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import {
  existsSync,
  lstatSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  realpathSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs';
import { dirname, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';
import assert from 'node:assert/strict';

const pin = 'e069095f1d13231d90011edd0318732c21bdecb2';
export { pin as TREEDB_SITE_PIN };
export const MANIFEST_REL_PATH = 'packages/ui/manifest.json';
export const EXPECTED_SCHEMA_VERSION = 1;
export const EXPECTED_PACKAGE = '@tree-db/ui';

const SCRIPT_PATH = import.meta.filename ?? (import.meta.url.startsWith('file:') ? fileURLToPath(import.meta.url) : '');
const SCRIPT_DIR = import.meta.dirname ?? (SCRIPT_PATH ? dirname(SCRIPT_PATH) : process.cwd());
const DEFAULT_TARGET = resolve(SCRIPT_DIR, '../internal/dashboard/site');
const SHA256_RE = /^[0-9a-f]{64}$/;

function isPlainObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function sha256Hex(buf) {
  return createHash('sha256').update(buf).digest('hex');
}

function assertSafeSourceRelPath(relPath) {
  assert.equal(typeof relPath, 'string', `invalid manifest relative path: ${String(relPath)}`);
  assert.ok(
    relPath.length > 0 && !relPath.includes('\0') && !relPath.includes('\\') && !relPath.startsWith('/') && !relPath.endsWith('/'),
    `invalid relative path in manifest: ${relPath}`,
  );
  const parts = relPath.split('/');
  for (const part of parts) {
    assert.ok(part.length > 0 && part !== '.' && part !== '..', `path traversal rejected in manifest: ${relPath}`);
  }
}

function assertSafeTargetFileName(name) {
  assert.equal(typeof name, 'string', `invalid target filename: ${String(name)}`);
  assert.ok(
    name.length > 0 &&
      !name.includes('\0') &&
      !name.includes('/') &&
      !name.includes('\\') &&
      name !== '.' &&
      name !== '..' &&
      !name.startsWith('.'),
    `invalid siteAssets target filename: ${name}`,
  );
}

function readVerifiedSourceFile(sourceReal, relPath) {
  assertSafeSourceRelPath(relPath);
  const candidate = resolve(sourceReal, relPath);
  assert.ok(existsSync(candidate), `missing treedb-site file: ${relPath}`);
  const real = realpathSync(candidate);
  assert.ok(real.startsWith(sourceReal + sep), `symlink escapes treedb-site root: ${relPath}`);
  assert.ok(statSync(real).isFile(), `expected regular file in treedb-site: ${relPath}`);
  return readFileSync(real);
}

export function loadAndVerifyManifest(sourceDir) {
  const sourceAbs = resolve(sourceDir);
  assert.ok(existsSync(sourceAbs) && statSync(sourceAbs).isDirectory(), `treedb-site directory not found: ${sourceAbs}`);
  const sourceReal = realpathSync(sourceAbs);

  const manifestBytes = readVerifiedSourceFile(sourceReal, MANIFEST_REL_PATH);
  let manifest;
  try {
    manifest = JSON.parse(manifestBytes.toString('utf8'));
  } catch (err) {
    throw new Error(`failed to parse ${MANIFEST_REL_PATH}: ${err instanceof Error ? err.message : String(err)}`);
  }

  assert.ok(isPlainObject(manifest), `${MANIFEST_REL_PATH} must contain a JSON object`);
  assert.equal(
    manifest.schemaVersion,
    EXPECTED_SCHEMA_VERSION,
    `unsupported ${MANIFEST_REL_PATH} schemaVersion: ${String(manifest.schemaVersion)} (expected ${EXPECTED_SCHEMA_VERSION})`,
  );
  assert.equal(
    manifest.package,
    EXPECTED_PACKAGE,
    `unexpected ${MANIFEST_REL_PATH} package: ${String(manifest.package)} (expected ${EXPECTED_PACKAGE})`,
  );
  assert.ok(isPlainObject(manifest.files) && Object.keys(manifest.files).length > 0, `${MANIFEST_REL_PATH} files table is empty`);
  assert.ok(
    isPlainObject(manifest.siteAssets) && Object.keys(manifest.siteAssets).length > 0,
    `${MANIFEST_REL_PATH} siteAssets map is empty`,
  );

  const verifiedFiles = new Map();
  for (const [relPath, entry] of Object.entries(manifest.files)) {
    assertSafeSourceRelPath(relPath);
    assert.ok(isPlainObject(entry), `manifest.files[${relPath}] must be an object`);
    assert.ok(
      typeof entry.sha256 === 'string' && SHA256_RE.test(entry.sha256),
      `manifest.files[${relPath}].sha256 must be a 64-char lowercase hex digest`,
    );
    const buf = readVerifiedSourceFile(sourceReal, relPath);
    if (entry.bytes !== undefined) {
      assert.ok(
        typeof entry.bytes === 'number' && Number.isSafeInteger(entry.bytes) && entry.bytes >= 0,
        `manifest.files[${relPath}].bytes must be a non-negative integer`,
      );
      assert.equal(
        buf.byteLength,
        entry.bytes,
        `${relPath}: byte length mismatch (expected ${entry.bytes}, got ${buf.byteLength})`,
      );
    }
    const actualSha = sha256Hex(buf);
    assert.equal(
      actualSha,
      entry.sha256,
      `${relPath}: sha256 mismatch (expected ${entry.sha256}, got ${actualSha})`,
    );
    verifiedFiles.set(relPath, buf);
  }

  for (const [destName, srcRelPath] of Object.entries(manifest.siteAssets)) {
    assertSafeTargetFileName(destName);
    assertSafeSourceRelPath(srcRelPath);
    assert.ok(
      verifiedFiles.has(srcRelPath),
      `siteAssets[${destName}] references ${srcRelPath}, which is missing from manifest.files`,
    );
  }

  return { manifest, verifiedFiles };
}

function verifyGitHead(sourceDir) {
  const head = execFileSync('git', ['-C', sourceDir, 'rev-parse', 'HEAD'], { encoding: 'utf8' }).trim();
  assert.equal(head, pin, `treedb-site HEAD mismatch: expected ${pin}, got ${head}`);
}

function verifyGitClean(sourceDir, trackedPaths) {
  const status = execFileSync(
    'git',
    ['-C', sourceDir, 'status', '--porcelain', '--', ...trackedPaths],
    { encoding: 'utf8' },
  ).trim();
  assert.equal(status, '', `treedb-site has uncommitted changes in synced UI kit paths:\n${status}`);
}

export function syncAgentSite({
  sourceDir,
  targetDir = DEFAULT_TARGET,
  check = false,
  requireGitPin = true,
}) {
  assert.ok(typeof sourceDir === 'string' && sourceDir.length > 0, 'treedb-site source directory is required');
  const sourceAbs = resolve(sourceDir);

  if (requireGitPin) {
    verifyGitHead(sourceAbs);
  }

  const { manifest, verifiedFiles } = loadAndVerifyManifest(sourceAbs);

  if (requireGitPin) {
    verifyGitClean(sourceAbs, [MANIFEST_REL_PATH, ...Object.keys(manifest.files)]);
  }

  const targetAbs = resolve(targetDir);
  if (!check) {
    mkdirSync(targetAbs, { recursive: true });
  }
  assert.ok(existsSync(targetAbs) && statSync(targetAbs).isDirectory(), `target directory not found: ${targetAbs}`);
  const targetReal = realpathSync(targetAbs);

  const assetNames = Object.keys(manifest.siteAssets).sort();
  for (const name of assetNames) {
    const srcRelPath = manifest.siteAssets[name];
    const expected = verifiedFiles.get(srcRelPath);
    const dest = resolve(targetReal, name);
    assert.ok(dest.startsWith(targetReal + sep), `target path escapes destination directory: ${name}`);

    if (check) {
      assert.ok(existsSync(dest), `missing synced asset: ${name}`);
      assert.ok(lstatSync(dest).isFile(), `synced asset must be a regular file: ${name}`);
      const actual = readFileSync(dest);
      assert.ok(actual.equals(expected), `${name} differs from TreeDB.ai packages/ui manifest`);
    } else {
      if (existsSync(dest)) {
        assert.ok(lstatSync(dest).isFile(), `refusing to overwrite non-regular target file: ${name}`);
      }
      writeFileSync(dest, expected);
    }
  }

  if (check) {
    assert.deepEqual(
      readdirSync(targetReal).sort(),
      assetNames,
      'target directory file list differs from manifest.siteAssets',
    );
  } else {
    const expectedSet = new Set(assetNames);
    for (const existing of readdirSync(targetReal)) {
      if (!expectedSet.has(existing)) {
        rmSync(resolve(targetReal, existing), { recursive: true, force: true });
      }
    }
  }

  return { pin, assetNames };
}

function parseCliArgs(argv) {
  let check = false;
  let sourceDir = '';
  for (const arg of argv) {
    if (arg === '--check') {
      check = true;
    } else if (arg.startsWith('-')) {
      throw new Error(`unknown argument: ${arg}`);
    } else if (!sourceDir) {
      sourceDir = arg;
    } else {
      throw new Error(`unexpected extra argument: ${arg}`);
    }
  }
  if (!sourceDir) {
    throw new Error('usage: node scripts/sync-agent-site.mjs [--check] <treedb-site-dir>');
  }
  return { check, sourceDir };
}

if (SCRIPT_PATH && process.argv[1] && resolve(process.argv[1]) === SCRIPT_PATH) {
  const { check, sourceDir } = parseCliArgs(process.argv.slice(2));
  syncAgentSite({ sourceDir, check, requireGitPin: true });
}
