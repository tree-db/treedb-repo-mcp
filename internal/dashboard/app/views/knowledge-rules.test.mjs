import test from 'node:test';
import assert from 'node:assert/strict';

import { buildActivityLogURL, buildMemoriesURL, VALID_KINDS, VALID_TIERS, VALID_VERIFICATIONS } from './knowledge-rules.js';

const asked = (path) => { const u = new URL(path, 'http://localhost'); return [u.pathname, Object.fromEntries(u.searchParams)]; };
const values = (options) => options.map((o) => o.value);

test('the filters offer what the server knows', () => {
  assert.deepEqual(values(VALID_KINDS), ['architecture', 'invariant', 'decision', 'gotcha', 'runbook', 'preference', 'fact', 'procedure']);
  assert.deepEqual(values(VALID_TIERS), ['', 'semantic', 'episodic', 'procedural', 'handoff'], 'the server finds nothing for "all"');
  assert.deepEqual(values(VALID_VERIFICATIONS), ['', 'owner_confirmed', 'test_verified', 'pr_merged', 'unverified']);
});

test('entries are asked for with every filter, and never with a tier that the server does not know', () => {
  assert.deepEqual(asked(buildMemoriesURL({ repo: 'org/one', kind: 'fact', tier: 'semantic', verification: 'pr_merged', staleOnly: true }, ' leaf ')),
    ['/api/memories', { repo: 'org/one', kind: 'fact', tier: 'semantic', verification: 'pr_merged', stale_only: 'true', q: 'leaf', limit: '200' }]);
  for (const tier of ['', 'all']) assert.deepEqual(asked(buildMemoriesURL({ tier }, '')), ['/api/memories', { limit: '200' }]);
});

test('the activity log follows the project, the window, the text and its filters', () => {
  const state = { repo: 'org/one', window: '7d', search: ' leaf ' };
  const all = { repo: 'org/one', type: 'embed', status: 'done', agent: 'a', window: '7d', q: 'leaf', limit: '200' };
  assert.deepEqual(asked(buildActivityLogURL({ type: 'embed', status: 'done', agent: 'a' }, state)), ['/api/activity-log', all]);
  assert.deepEqual(asked(buildActivityLogURL({ type: 'embed', status: 'done', agent: 'a' }, state, { csv: true })), ['/api/activity-log', { ...all, format: 'csv' }]);
  assert.deepEqual(asked(buildActivityLogURL({}, { window: 'all' })), ['/api/activity-log', { limit: '200' }]);
  assert.deepEqual(asked(buildActivityLogURL({ type: 'embed' }, { mode: 'memory-serve' })), ['/api/activity-log', { limit: '200' }], 'nothing is embedded there');
});
