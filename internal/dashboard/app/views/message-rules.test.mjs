import test from 'node:test';
import assert from 'node:assert/strict';

import { buildMessagesPath } from './message-rules.js';

test('the request for messages follows the filters, and leaves out the window for all', () => {
  const p1 = buildMessagesPath({
    state: { repo: 'tree-db/treedb', window: '24h', search: 'urgent fix' },
  }, {
    priority: 'urgent',
    agent: 'codex-185',
    threadId: 'thr-9',
    includeExpired: true,
  });
  const u1 = new URL(p1, 'http://localhost');
  assert.equal(u1.pathname, '/api/messages');
  assert.equal(u1.searchParams.get('limit'), '100');
  assert.equal(u1.searchParams.get('repo'), 'tree-db/treedb');
  assert.equal(u1.searchParams.get('window'), '24h');
  assert.equal(u1.searchParams.get('priority'), 'urgent');
  assert.equal(u1.searchParams.get('agent_id'), 'codex-185');
  assert.equal(u1.searchParams.get('thread_id'), 'thr-9');
  assert.equal(u1.searchParams.get('q'), 'urgent fix');
  assert.equal(u1.searchParams.get('include_expired'), 'true');

  // Must omit window when window === 'all'
  const p2 = buildMessagesPath({
    state: { repo: '', window: 'all', search: '' },
  }, {
    priority: 'all',
    agent: '',
    threadId: '',
    includeExpired: false,
  });
  const u2 = new URL(p2, 'http://localhost');
  assert.equal(u2.searchParams.get('limit'), '100');
  assert.equal(u2.searchParams.has('window'), false);
  assert.equal(u2.searchParams.has('priority'), false);
  assert.equal(u2.searchParams.has('include_expired'), false);
});
