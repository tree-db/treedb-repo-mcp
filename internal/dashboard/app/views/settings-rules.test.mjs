import test from 'node:test';
import assert from 'node:assert/strict';

import { notesFor, outcomeOf, placeOf, RULES } from './settings-rules.js';

test('an alert opens its page inside the dashboard', () => {
  assert.deepEqual(placeOf('?issue=00ab&view=issues'), { view: 'issues', subview: '', window: undefined, repo: '', params: { issue: '00ab' } });
  assert.deepEqual(placeOf('?view=home&window=24h'), { view: 'home', subview: '', window: '24h', repo: '', params: {} });
  assert.equal(placeOf(''), null);
  assert.equal(placeOf(undefined), null);
});

test('the log says what became of a message', () => {
  const at = 1_800_000_000;
  assert.deepEqual(outcomeOf({ state: 'sent', attempts: 1 }).detail, '');
  assert.equal(outcomeOf({ state: 'sent', attempts: 3 }).detail, 'after 3 attempts');
  assert.equal(outcomeOf({ state: 'failed', attempts: 5, error: 'the target answered 500' }).detail, 'the target answered 500, 5 attempts');
  assert.equal(outcomeOf({ state: 'pending', attempts: 1, error: 'no answer in time', next_at: at + 300 }, at * 1000).detail, 'no answer in time, next attempt in 5 minutes');
  assert.equal(outcomeOf({ state: 'pending', attempts: 1, error: 'no answer in time', next_at: at }, at * 1000).detail, 'no answer in time, next attempt soon');
  assert.equal(outcomeOf({ state: 'pending', attempts: 0, next_at: at }, at * 1000).detail, '');
  assert.equal(outcomeOf({ state: 'muted', attempts: 0 }).label, 'Muted');
});

test('a rule that could not be checked is named', () => {
  assert.equal(notesFor({ configured: true, incomplete: [] }), '');
  assert.match(notesFor({ configured: true, incomplete: ['new_error', 'daily_cost'] }), /New errors, Cost per day\.$/);
  assert.equal(notesFor({ configured: true, problem: 'no address', incomplete: ['new_error'] }), '');
});

test('rules name their limit when they are on', () => {
  assert.match(RULES.error_rate.about({ on: true, limit: 12.5 }), /^12\.5% or more/);
  assert.match(RULES.daily_cost.about({ on: true, limit: 1500 }), /\$1,500$/);
  assert.doesNotMatch(RULES.daily_cost.about({ on: false }), /undefined|NaN/);
});
