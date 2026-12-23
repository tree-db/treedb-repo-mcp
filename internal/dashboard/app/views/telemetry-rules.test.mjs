import test from 'node:test';
import assert from 'node:assert/strict';

import { fmtCost } from './telemetry-format.js';
import { summarizeCall } from './telemetry-rules.js';

test('fmtCost shows a dash when no cost was reported', () => {
  for (const missing of [0, undefined, null, '', -1, NaN, Infinity]) {
    assert.equal(fmtCost(missing), '—', String(missing));
  }
  assert.equal(fmtCost(18.28), '$18.280');
  assert.equal(fmtCost(0.0042), '$0.0042');
  assert.equal(fmtCost(1.23, true), '~$1.230');
  assert.equal(fmtCost(0, true), '—');
});

test('summarizeCall gives one short line and never throws', () => {
  const q = (o, extra) => summarizeCall({ query_preview: JSON.stringify(o), ...extra });
  assert.equal(q({ repo: 'example/engine', query: 'leaf  page\ncache', top_k: 5 }), 'leaf page cache');
  assert.equal(q({ repo: 'example/engine', names: ['Open', 'Close'] }), 'Open, Close');
  assert.equal(q({ paths: [{ path: 'a.go', start_line: 1 }, 'b.go'] }), 'a.go, b.go');
  assert.equal(q({ query: '', repo: 'example/engine' }), 'example/engine');
  assert.equal(q({ limit: 5 }), '{"limit":5}');

  const cut = '{"repo":"example/engine","query":"leaf pa';
  assert.equal(summarizeCall({ query_preview: cut }), cut);
  assert.equal(summarizeCall({ query_preview: cut, args_sanitized: '{"query":"leaf page"}' }), 'leaf page');

  assert.equal(q({ query: 'x' }, { is_error: true, error_msg: 'deadline exceeded' }), 'deadline exceeded · x');
  assert.equal(summarizeCall({ is_error: true, error_msg: 'boom' }), 'boom');
  for (const empty of [{}, null, { query_preview: '  ' }, { query_preview: 'null' }.missing]) {
    assert.equal(summarizeCall(empty), '—');
  }
  const long = summarizeCall({ query_preview: 'word '.repeat(80) });
  assert.ok(long.length <= 120 && long.endsWith('…'), long);
});
