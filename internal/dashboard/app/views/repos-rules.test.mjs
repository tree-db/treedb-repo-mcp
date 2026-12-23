import test from 'node:test';
import assert from 'node:assert/strict';

import { syncLabel } from './repos-rules.js';

test('a project is called empty only when nothing else explains it', () => {
  const text = (r) => syncLabel(r).text;
  assert.deepEqual(syncLabel({ health: 'ready', files_indexed: 0 }), { text: 'Empty index', tone: 'warn' });
  for (const health of ['syncing', 'backfilling', 'error', 'failed']) assert.equal(text({ health, files_indexed: 0 }), 'up to date', health);
  assert.equal(text({ health: 'ready', files_indexed: 3 }), 'up to date');
  assert.equal(text({ files_indexed: 0, lag_commits: 2 }), '2 behind');
  assert.equal(text({ files_indexed: 0, lag_commits: 2, lag_unknown: true }), 'lag unknown');
});
