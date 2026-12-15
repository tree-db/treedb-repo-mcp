import assert from 'node:assert/strict';
import test from 'node:test';
import { outcomes } from './outcomes.mjs';

const completed = (fields = {}) => ({
  status: 'done',
  repo: 'tree-db/treedb',
  agent_id: 'fixture-agent',
  task_ref: '#7',
  head_sha: '9abcd123',
  created_at: 100,
  work_summary: 'Completed the fixture work.',
  ...fields,
});

test('selects done reports and keeps the latest normalized duplicate with provenance', () => {
  const older = completed({ id: 'old', work_summary: 'Published the fix.\nTested both modes.' });
  const newer = completed({ id: 'new', created_at: 110, work_summary: ' Published the fix. Tested both modes. ' });
  const input = Object.freeze([
    older,
    completed({ status: 'working', created_at: 500 }),
    completed({ status: 'failed', created_at: 510 }),
    completed({ status: 'idle', created_at: 520 }),
    completed({ status: 'blocked', created_at: 530 }),
    completed({ status: undefined, created_at: 540 }),
    completed({ work_summary: ' \n ', summary: '\t' }),
    null,
    newer,
  ]);

  const result = outcomes(input);
  assert.equal(result.length, 1);
  assert.equal(result[0].turn, newer);
  assert.equal(result[0].report, newer.work_summary);
  assert.equal(result[0].title, 'Published the fix');
  assert.equal(input[0], older);
  assert.deepEqual(outcomes(null), []);
});

test('retains distinct projects, agents, tasks, commits, and report text', () => {
  const turns = [
    completed(),
    completed({ agent_id: 'another-agent', created_at: 150 }),
    completed({ task_ref: '#8', created_at: 140 }),
    completed({ head_sha: '89bcd123', created_at: 130 }),
    completed({ repo: 'example/another-project', created_at: 120 }),
    completed({ created_at: undefined, created_at_iso: '1970-01-01T00:02:40Z', work_summary: 'Completed the fixture work with a caveat.' }),
  ];

  assert.deepEqual(outcomes(turns).map(outcome => outcome.turn), [
    turns[5], turns[1], turns[2], turns[3], turns[4], turns[0],
  ]);
});

test('uses summary for older reports and the issue reference for a missing repo', () => {
  const turn = completed({
    repo: undefined,
    task_ref: 'https://github.com/tree-db/treedb/issues/123',
    work_summary: '  ',
    summary: '- Updated the KV API in the fixture.',
  });
  const [outcome] = outcomes([turn]);
  assert.equal(outcome.project, 'tree-db/treedb');
  assert.equal(outcome.subsystem, 'KV');
  assert.equal(outcome.component, 'KV API');
  assert.equal(outcome.title, 'Updated the KV API in the fixture.');
  assert.equal(outcome.report, turn.summary);
});

test('prefers focused path evidence over context for KV, documents, and column', () => {
  const turns = [
    completed({
      files_touched: ['engine/kv/api.go', 'docs/guides/kv.md'],
      work_summary: 'Document collections callers now reuse the fast path.',
      created_at: 103,
    }),
    completed({
      files_touched: ['collections/native_bulk_insert.go', 'collections/native_bulk_insert_test.go'],
      work_summary: 'Reused the KV API during insertion.',
      created_at: 102,
    }),
    completed({
      files_touched: ['internal/commitlog/command_frame_bson_columnar.go'],
      work_summary: 'Adjusted BSON encoding for the columnar WAL.',
      created_at: 101,
    }),
    completed({
      files_touched: ['internal/column_store/segment.go'],
      work_summary: 'Adjusted segment packing.',
    }),
  ];
  assert.deepEqual(outcomes(turns).map(({ subsystem, component }) => [subsystem, component]), [
    ['KV', 'KV API'], ['Documents', 'Collections'], ['Column', 'Columnar WAL'], ['Column', 'Column store'],
  ]);
});

test('uses conservative groups for mixed evidence, unfamiliar paths, and other projects', () => {
  const turns = [
    completed({ work_summary: 'Changed two subsystems.', files_touched: ['collections/api.go', './internal/tree/seek.go'] }),
    completed({ work_summary: 'Changed two engine packages.', files_touched: ['engine/kv/api.go', 'internal/tree/seek.go'] }),
    completed({ work_summary: 'Reviewed the KV API and document collections.' }),
    completed({ work_summary: 'Adjusted a configuration.', files_touched: ['docs/archive/collections/api.go', 'unknown.go'] }),
    completed({ work_summary: 'Compared key-value and column store terms.', files_touched: ['engine/kv/api.go'], repo: 'example/other' }),
    completed({ work_summary: 'Updated a dashboard.', files_touched: ['internal/dashboard/view.js'], repo: 'snissn/treedb-repo-mcp' }),
    completed({ work_summary: 'Updated a lookup.', files_touched: ['TreeDB/tree/lookup.go'], repo: 'snissn/gomap' }),
  ];
  assert.deepEqual(outcomes(turns).map(({ project, subsystem, component }) => [project, subsystem, component]), [
    ['tree-db/treedb', 'Mixed', 'Multiple components'],
    ['tree-db/treedb', 'KV', 'Multiple components'],
    ['tree-db/treedb', 'Mixed', 'Multiple components'],
    ['tree-db/treedb', 'General', 'Unclassified'],
    ['example/other', 'General', 'engine/kv'],
    ['tree-db/treedb-repo-mcp', 'Agent observability', 'Dashboard'],
    ['snissn/gomap', 'KV', 'B-tree'],
  ]);
});

test('keeps plain text and original markup from untrusted reports', () => {
  const report = '<img src=x onerror=alert(1)> & "quotes"\n<script>untrusted()</script>';
  const turn = completed({ work_summary: report, repo: 'javascript:example', task_ref: '<svg/onload=alert(1)>' });
  const [outcome] = outcomes([turn]);
  assert.equal(outcome.project, 'Unspecified project');
  assert.equal(outcome.report, report);
  assert.equal(outcome.title, '<img src=x onerror=alert(1)> & "quotes"');
  assert.equal(outcome.turn, turn);
});

test('keeps titles concise without truncating the original report', () => {
  const report = 'Refined prefix routing after the cache eviction test detected inconsistent fallback behavior when the fixture reopened a saved tree with many keys.';
  const [outcome] = outcomes([completed({ work_summary: report })]);
  assert.ok(outcome.title.endsWith('…'));
  assert.ok(outcome.title.length <= 100);
  assert.equal(outcome.report, report);
});

test('retains reported pairs, nearby metric labels, and approximate qualifiers', () => {
  const report = 'Ordered reads (~175.8 → ~151.1 ns/op); durable size: 7.4 GiB -> 5.1 GiB; p99 latency dropped from 12 ms to 8 ms. Fixture only, 5 trials.';
  const [outcome] = outcomes([completed({ work_summary: report })]);
  assert.deepEqual(outcome.measurements, [
    'Ordered reads (~175.8 → ~151.1 ns/op)',
    'durable size: 7.4 GiB -> 5.1 GiB',
    'p99 latency dropped from 12 ms to 8 ms',
  ]);
  assert.equal(outcome.report, report);
});

test('ignores mismatched units, unrelated numbers, unmarked ranges, and percentages without pairs', () => {
  const [outcome] = outcomes([completed({
    work_summary: 'PR #103 -> #109; 204 -> 400; from 15 ms to 1 s; from 1024 B to 1 KiB; 2 MB -> 3 MB/s; 12 ns/op vs 9 ns/op; 200 to 400 MB; speedup 2x; -17% to -22% ns/op; throughput ranges from 20 MB/s to 40 MB/s; sole allocation 0 allocs/op.',
  })]);
  assert.deepEqual(outcome.measurements, []);
});

test('accepts explicit before and after wording as well as compact units', () => {
  const [outcome] = outcomes([completed({
    work_summary: 'Latency before: 400µs, after: 300us. Allocations 3allocs/op->0allocs/op.',
  })]);
  assert.deepEqual(outcome.measurements, [
    'Latency before: 400µs, after: 300us',
    'Allocations 3allocs/op->0allocs/op',
  ]);
});

test('keeps plans, unrun benchmarks, ranges and configuration out of measured work', () => {
  for (const work_summary of [
    'Target p99 from 5 ms to 2 ms; benchmark not run.',
    'Adjusted heap size 8 GiB → 16 GiB.',
    'p99 range: 4 ms → 12 ms',
    'Expected reduction from 55 ns/op to 42 ns/op.',
    'Read time 150 ms → 80 ms. No benchmark performed.',
    'Implemented the new read path. Next steps: reduce latency from 20 ms to 10 ms.',
    'Will reduce lookup cost from 20 ns/op to 10 ns/op.',
    'The benchmark should improve from 20 ns/op to 10 ns/op.',
    'Follow-up:\n- Reduce p99 latency from 20 ms to 10 ms.',
    'Updated timeout from 5s to 2s.',
  ]) assert.deepEqual(outcomes([completed({work_summary})])[0].measurements,[],work_summary);
  const [item] = outcomes([completed({work_summary:'Measured latency from 20 ms to 10 ms; local only, 2 trials.'})]);
  assert.equal(item.measurements.length,1);
  assert.match(item.qualification,/local only, 2 trials/);
});

test('task groups need one unambiguous reference in the same project', () => {
  const task = (task_ref, repo='tree-db/treedb') => outcomes([completed({repo,task_ref})])[0].issue;
  for (const ref of ['#123','tree-db/treedb#123','https://github.com/tree-db/treedb/pull/123']) assert.equal(task(ref),'#123');
  for (const ref of ['#1 #2','another/repo#123','PR #123 fix','text','#0']) assert.equal(task(ref),'');
  assert.equal(task('#123',''),'');
});

test('retains measured results before a future work section', () => {
  const work_summary = 'Measured p99 from 12 ms to 8 ms. Next steps: optimize reads. Latency 8 ms → 5 ms.';
  assert.deepEqual(outcomes([completed({ work_summary })])[0].measurements, ['Measured p99 from 12 ms to 8 ms']);
});

test('classifies Windows paths before interpreting text, including generic projects', () => {
  const [tree, other] = outcomes([
    completed({files_touched:['.\\engine\\kv\\api.go'], work_summary:'Updated document collections.'}),
    completed({repo:'org/repo', files_touched:['.\\src\\ui\\app.js']}),
  ]);
  assert.deepEqual([tree.subsystem, tree.component, other.component], ['KV','KV API','src/ui']);
});

test('plan headings apply to the whole list without hiding preceding measurements', () => {
  for (const heading of ['Plan:', 'Targets:', '**Goals:**', '## Planned work', 'Proposed benchmarks:']) {
    const work_summary = 'Measured p99 from 12 ms to 8 ms.\n'+heading+'\n- Reduce latency from 20 ms to 10 ms.\n- Lookup 8 → 6 ns/op.';
    assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, ['Measured p99 from 12 ms to 8 ms'], heading);
  }
});

test('retains observations after technical prose containing heading words', () => {
  for (const text of ['Query plans: cached.', 'Execution plan: index scan.', 'Build targets: Linux and Windows.']) {
    const work_summary = text+' Measured p99 from 12 ms to 8 ms.';
    assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, ['Measured p99 from 12 ms to 8 ms'], text);
  }
});

test('inline future sections suppress subsequent bullets across punctuation and markup', () => {
  for (const heading of ['— next steps:', '– Plan:', '- **Targets:**', '| Goals:', '→ TODO:', '(follow-up):', 'and our next steps:', '• Future work:']) {
    const work_summary = 'Measured p99 from 12 ms to 8 ms. Completed work '+heading+'\n- Benchmark latency from 8 ms to 4 ms.\n- Lookup 8 → 6 ns/op.';
    assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, ['Measured p99 from 12 ms to 8 ms'], heading);
  }
});

test('distinguishes measured follow-ups from planned follow-ups', () => {
  for (const label of ['Benchmark follow-up:', 'Follow-up:', 'Follow up —', '**Follow-up:**\n-']) {
    const work_summary = label+' Measured p99 from 12 ms to 8 ms.\n- Reduce latency from 8 ms to 5 ms.';
    const [row] = outcomes([completed({work_summary})]);
    assert.equal(row.measurements.length, 1, label);
    assert.match(row.measurements[0], /Measured p99 from 12 ms to 8 ms/);
  }
  for (const label of ['Benchmark follow-up:', 'Follow-up:', 'Follow up —', '**Follow-up:**']) {
    const work_summary = label+'\n- Reduce latency from 20 ms to 10 ms.\n- Lookup 8 → 6 ns/op.';
    assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, [], label);
  }
});

test('each follow-up pair needs its own evidence, even within the same sentence', () => {
  const first = 'Follow-up: Measured p99 from 12 ms to 8 ms';
  for (const separator of ['; ', ', ', ' and ', ' then ', ' — ', '\n- ', '. ']) {
    for (const goal of ['reduce latency from 8 ms to 5 ms.', 'lookup 8 → 5 ns/op.']) {
      const work_summary = first+separator+goal;
      assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, [first], work_summary);
    }
  }
  const work_summary = first+'; observed throughput from 15 ops/s to 18 ops/s.';
  assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, [first,'observed throughput from 15 ops/s to 18 ops/s']);
});

test('imperative instructions in completed reports are not benchmark results', () => {
  for (const work_summary of ['Completed review; reduce latency from 8 ms to 5 ms.', 'Improve lookup from 8 ns/op to 4 ns/op.', 'Measured baseline; follow-up: reduce latency from 9 ms to 5 ms.']) {
    assert.deepEqual(outcomes([completed({work_summary})])[0].measurements, [], work_summary);
  }
});

test('emits structuredMeasurements alongside legacy measurements strings', () => {
  const report = 'Ordered reads (~175.8 → ~151.1 ns/op); durable size: 7.4 GiB -> 5.1 GiB; p99 latency dropped from 12 ms to 8 ms; Latency before: 400µs, after: 300us.';
  const [outcome] = outcomes([completed({ work_summary: report })]);
  assert.equal(outcome.measurements.length, 4);
  assert.deepEqual(outcome.structuredMeasurements, [
    {
      context: 'Ordered reads',
      before: '~175.8',
      after: '~151.1',
      unit: 'ns/op',
      raw: 'Ordered reads (~175.8 → ~151.1 ns/op)',
    },
    {
      context: 'durable size',
      before: '7.4',
      after: '5.1',
      unit: 'GiB',
      raw: 'durable size: 7.4 GiB -> 5.1 GiB',
    },
    {
      context: 'p99 latency dropped',
      before: '12',
      after: '8',
      unit: 'ms',
      raw: 'p99 latency dropped from 12 ms to 8 ms',
    },
    {
      context: 'Latency',
      before: '400',
      after: '300',
      unit: 'us',
      raw: 'Latency before: 400µs, after: 300us',
    },
  ]);

  const [unmeasured] = outcomes([completed({ work_summary: 'Completed cleanup with no benchmark numbers.' })]);
  assert.deepEqual(unmeasured.structuredMeasurements, []);
});

test('canonicalizes legacy snissn/* repo aliases to tree-db/*', () => {
  const cases = [
    ['snissn/treedb-site', 'tree-db/treedb-site'],
    ['snissn/treedb-strategy', 'tree-db/treedb-strategy'],
    ['snissn/JSONBench', 'tree-db/JSONBench'],
    ['snissn/jsonbench', 'tree-db/JSONBench'],
    ['tree-db/JSONBench', 'tree-db/JSONBench'],
    ['snissn/ClickBench', 'tree-db/ClickBench'],
    ['tree-db/ClickBench', 'tree-db/ClickBench'],
    ['snissn/go-crc32-asm', 'tree-db/go-crc32-asm'],
    ['snissn/treedb-repo-mcp', 'tree-db/treedb-repo-mcp'],
  ];
  for (const [inputRepo, expected] of cases) {
    const [outcome] = outcomes([completed({ repo: inputRepo, task_ref: `${inputRepo}#42`, work_summary: `Done in ${inputRepo}.` })]);
    assert.equal(outcome.project, expected, inputRepo);
    assert.equal(outcome.issue, '#42', inputRepo);
  }
});
