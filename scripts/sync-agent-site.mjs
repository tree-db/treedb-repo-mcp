// Sync public TreeDB.ai UI design assets from tree-db/treedb-site's tracked
// packages/ui/manifest.json. Neither daemon needs Node or a CDN at run time.
import { execFileSync } from 'node:child_process';
import { createHash, randomBytes } from 'node:crypto';
import {
  closeSync,
  constants as fsConstants,
  existsSync,
  lstatSync,
  mkdirSync,
  openSync,
  readFileSync,
  readdirSync,
  realpathSync,
  renameSync,
  statSync,
  unlinkSync,
  writeFileSync,
} from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, parse, relative, resolve, sep } from 'node:path';
import { fileURLToPath } from 'node:url';
import assert from 'node:assert/strict';

const pin = 'e069095f1d13231d90011edd0318732c21bdecb2';
export { pin as TREEDB_SITE_PIN };
export const MANIFEST_REL_PATH = 'packages/ui/manifest.json';
export const EXPECTED_SCHEMA_VERSION = 1;
export const EXPECTED_PACKAGE = '@tree-db/ui';

const SCRIPT_PATH = import.meta.filename ?? (import.meta.url.startsWith('file:') ? fileURLToPath(import.meta.url) : '');
const SCRIPT_DIR = import.meta.dirname ?? (SCRIPT_PATH ? dirname(SCRIPT_PATH) : process.cwd());
const REPO_ROOT = resolve(SCRIPT_DIR, '..');
const DEFAULT_TARGET = resolve(REPO_ROOT, 'internal/dashboard/site');
const SHA256_RE = /^[0-9a-f]{64}$/;
const NOFOLLOW_FLAG = fsConstants.O_NOFOLLOW ?? 0;
const GIT_SHOW_MAX_BUFFER = 64 * 1024 * 1024;
const DARWIN_SYSTEM_SYMLINKS = new Set(['/tmp', '/var', '/etc']);

function isPlainObject(value) {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

function sha256Hex(buf) {
  return createHash('sha256').update(buf).digest('hex');
}

function lstatIfExists(filePath) {
  try {
    return lstatSync(filePath);
  } catch (err) {
    if (err && typeof err === 'object' && 'code' in err && err.code === 'ENOENT') {
      return null;
    }
    throw err;
  }
}

function readRegularFileNoFollow(filePath) {
  const fd = openSync(filePath, fsConstants.O_RDONLY | NOFOLLOW_FLAG);
  try {
    return readFileSync(fd);
  } finally {
    closeSync(fd);
  }
}

function writeRegularFileAtomic(targetReal, name, bytes) {
  const dest = resolve(targetReal, name);
  const tmpName = `.sync-tmp-${process.pid}-${randomBytes(8).toString('hex')}`;
  const tmpPath = resolve(targetReal, tmpName);
  assert.ok(tmpPath.startsWith(targetReal + sep), `temp path escapes destination directory: ${tmpName}`);
  let created = false;
  let fd;
  try {
    fd = openSync(
      tmpPath,
      fsConstants.O_WRONLY | fsConstants.O_CREAT | fsConstants.O_EXCL | NOFOLLOW_FLAG,
      0o644,
    );
    created = true;
    writeFileSync(fd, bytes);
    closeSync(fd);
    fd = undefined;
    renameSync(tmpPath, dest);
    created = false;
  } finally {
    if (fd !== undefined) {
      closeSync(fd);
    }
    if (created) {
      try {
        unlinkSync(tmpPath);
      } catch {
        // Best-effort cleanup of temp file on error.
      }
    }
  }
}

function assertNoSymlinkUnderBase(baseDir, targetAbs) {
  const rel = relative(baseDir, targetAbs);
  if (!rel || rel.startsWith('..') || rel.includes(`..${sep}`)) {
    return false;
  }
  let cur = baseDir;
  for (const seg of rel.split(sep)) {
    if (!seg) continue;
    cur = resolve(cur, seg);
    const st = lstatIfExists(cur);
    if (st === null) {
      break;
    }
    assert.ok(!st.isSymbolicLink(), `refusing symlinked path component in target directory: ${cur}`);
    assert.ok(st.isDirectory(), `expected directory in target path: ${cur}`);
  }
  return true;
}

function assertNoSymlinkComponentsFromRoot(absPath) {
  const { root } = parse(absPath);
  const rest = absPath.slice(root.length);
  const segments = rest ? rest.split(sep).filter(Boolean) : [];
  let cur = root;
  for (const seg of segments) {
    cur = resolve(cur, seg);
    const st = lstatIfExists(cur);
    if (st === null) {
      break;
    }
    if (st.isSymbolicLink()) {
      if (process.platform === 'darwin' && DARWIN_SYSTEM_SYMLINKS.has(cur)) {
        continue;
      }
      assert.fail(`refusing symlinked path component in target directory: ${cur}`);
    }
    assert.ok(st.isDirectory(), `expected directory in target path: ${cur}`);
  }
}

function validateAndPrepareTargetDir(targetDir, check) {
  const targetAbs = resolve(targetDir);
  const isDefaultTarget = targetAbs === DEFAULT_TARGET;
  const underRepoRoot = assertNoSymlinkUnderBase(REPO_ROOT, targetAbs);

  if (!underRepoRoot) {
    const tmpBase = resolve(tmpdir());
    const underTmpDir = assertNoSymlinkUnderBase(tmpBase, targetAbs);
    if (!underTmpDir) {
      assertNoSymlinkComponentsFromRoot(targetAbs);
    }
  }

  const existingStat = lstatIfExists(targetAbs);
  if (existingStat !== null) {
    assert.ok(!existingStat.isSymbolicLink(), `refusing symlinked target directory: ${targetAbs}`);
    assert.ok(existingStat.isDirectory(), `target path is not a directory: ${targetAbs}`);
  } else {
    assert.ok(!check, `target directory not found: ${targetAbs}`);
    mkdirSync(targetAbs, { recursive: true });
    const createdStat = lstatSync(targetAbs);
    assert.ok(!createdStat.isSymbolicLink() && createdStat.isDirectory(), `target path is not a real directory: ${targetAbs}`);
  }

  const targetReal = realpathSync(targetAbs);
  if (isDefaultTarget || underRepoRoot) {
    const repoReal = realpathSync(REPO_ROOT);
    assert.ok(
      targetReal.startsWith(repoReal + sep),
      `target directory escapes repository root: ${targetAbs} -> ${targetReal}`,
    );
  }
  return targetReal;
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

function readCommittedGitBlob(sourceReal, relPath) {
  const treeLine = execFileSync('git', ['-C', sourceReal, 'ls-tree', 'HEAD', '--', relPath], {
    encoding: 'utf8',
  }).trim();
  assert.ok(
    treeLine.startsWith('100644 blob ') || treeLine.startsWith('100755 blob '),
    `expected committed regular blob in treedb-site HEAD for ${relPath}, got: ${treeLine || '<missing>'}`,
  );
  return execFileSync('git', ['-C', sourceReal, 'show', `HEAD:${relPath}`], {
    maxBuffer: GIT_SHOW_MAX_BUFFER,
  });
}

function readVerifiedSourceFile(sourceReal, relPath, { useGitBlobs = false } = {}) {
  assertSafeSourceRelPath(relPath);
  const candidate = resolve(sourceReal, relPath);
  assert.ok(existsSync(candidate), `missing treedb-site file: ${relPath}`);
  const real = realpathSync(candidate);
  assert.ok(real.startsWith(sourceReal + sep), `symlink escapes treedb-site root: ${relPath}`);
  assert.ok(statSync(real).isFile(), `expected regular file in treedb-site: ${relPath}`);
  if (useGitBlobs) {
    return readCommittedGitBlob(sourceReal, relPath);
  }
  return readFileSync(real);
}

export function loadAndVerifyManifest(sourceDir, { useGitBlobs = false } = {}) {
  const sourceAbs = resolve(sourceDir);
  assert.ok(existsSync(sourceAbs) && statSync(sourceAbs).isDirectory(), `treedb-site directory not found: ${sourceAbs}`);
  const sourceReal = realpathSync(sourceAbs);

  const manifestBytes = readVerifiedSourceFile(sourceReal, MANIFEST_REL_PATH, { useGitBlobs });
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
    const buf = readVerifiedSourceFile(sourceReal, relPath, { useGitBlobs });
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

function verifyGitHead(sourceDir, expectedPin) {
  const head = execFileSync('git', ['-C', sourceDir, 'rev-parse', 'HEAD'], { encoding: 'utf8' }).trim();
  assert.equal(head, expectedPin, `treedb-site HEAD mismatch: expected ${expectedPin}, got ${head}`);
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
  expectedPin = pin,
}) {
  assert.ok(typeof sourceDir === 'string' && sourceDir.length > 0, 'treedb-site source directory is required');
  const sourceAbs = resolve(sourceDir);

  if (requireGitPin) {
    verifyGitHead(sourceAbs, expectedPin);
    verifyGitClean(sourceAbs, [MANIFEST_REL_PATH]);
  }

  const { manifest, verifiedFiles } = loadAndVerifyManifest(sourceAbs, { useGitBlobs: requireGitPin });

  if (requireGitPin) {
    verifyGitClean(sourceAbs, [MANIFEST_REL_PATH, ...Object.keys(manifest.files)]);
  }

  const targetReal = validateAndPrepareTargetDir(targetDir, check);
  const assetNames = Object.keys(manifest.siteAssets).sort();
  const expectedSet = new Set(assetNames);

  // Preflight existing target directory entries before writing anything.
  // Never recursively delete unknown local files or directories.
  const existingEntries = readdirSync(targetReal).sort();
  const unexpected = existingEntries.filter((entry) => !expectedSet.has(entry));
  assert.equal(
    unexpected.length,
    0,
    `unexpected entries in target directory (${targetReal}): ${unexpected.join(', ')}; remove them explicitly before syncing`,
  );

  // Preflight every destination path with lstat (catching dangling symlinks and non-regular files)
  // before mutating any file on disk.
  const destEntries = assetNames.map((name) => {
    const dest = resolve(targetReal, name);
    assert.ok(dest.startsWith(targetReal + sep), `target path escapes destination directory: ${name}`);
    const st = lstatIfExists(dest);
    if (st !== null) {
      assert.ok(!st.isSymbolicLink(), `refusing symlinked target file: ${name}`);
      assert.ok(st.isFile(), `target path must be a regular file: ${name}`);
    } else if (check) {
      assert.fail(`missing synced asset: ${name}`);
    }
    return {
      name,
      dest,
      expected: verifiedFiles.get(manifest.siteAssets[name]),
    };
  });

  if (check) {
    for (const { name, dest, expected } of destEntries) {
      const actual = readRegularFileNoFollow(dest);
      assert.ok(actual.equals(expected), `${name} differs from TreeDB.ai packages/ui manifest`);
    }
    assert.deepEqual(
      existingEntries,
      assetNames,
      'target directory file list differs from manifest.siteAssets',
    );
  } else {
    for (const { name, expected } of destEntries) {
      writeRegularFileAtomic(targetReal, name, expected);
    }
  }

  return { pin: expectedPin, assetNames };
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
