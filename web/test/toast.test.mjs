// node:test coverage for the bounded toast stack (plan D12/D15).
// Run from the repository root: node --test web/test/
import test from 'node:test';
import assert from 'node:assert/strict';

import {
  MAX_VISIBLE_TOASTS,
  planToastStack,
  toastKey,
} from '../dist/util.js';

test('toastKey distinguishes message and type', () => {
  assert.equal(toastKey('saved', 'success'), toastKey('saved', 'success'));
  assert.notEqual(toastKey('saved', 'success'), toastKey('saved', 'error'));
  assert.notEqual(toastKey('saved', 'success'), toastKey('other', 'success'));
  assert.equal(toastKey('saved'), toastKey('saved', 'success'), 'success is the default');
});

test('planToastStack pushes a new toast', () => {
  const plan = planToastStack([], { key: 'a', message: 'A' });
  assert.equal(plan.entries.length, 1);
  assert.equal(plan.entries[0].key, 'a');
  assert.equal(plan.entries[0].count, 1);
  assert.equal(plan.target, plan.entries[0]);
  assert.equal(plan.duplicate, false);
  assert.equal(plan.evicted, null);
});

test('planToastStack collapses a duplicate key and counts it', () => {
  const first = planToastStack([], { key: 'a', message: 'A' });
  const second = planToastStack(first.entries, { key: 'a', message: 'A' });
  assert.equal(second.entries.length, 1);
  assert.equal(second.entries[0].count, 2);
  assert.equal(second.duplicate, true);
  assert.equal(second.evicted, null);
  // The original entry object is not mutated.
  assert.equal(first.entries[0].count, 1);
});

test('planToastStack caps the stack and evicts the oldest', () => {
  let entries = [];
  for (const key of ['a', 'b', 'c']) {
    entries = planToastStack(entries, { key }).entries;
  }
  const plan = planToastStack(entries, { key: 'd' });
  assert.equal(plan.entries.length, MAX_VISIBLE_TOASTS);
  assert.equal(plan.evicted.key, 'a');
  assert.deepEqual(plan.entries.map((e) => e.key), ['b', 'c', 'd']);
});

test('planToastStack honours a custom cap and preserves extra fields', () => {
  const node = { marker: true };
  const first = planToastStack([], { key: 'a', node });
  assert.equal(first.entries[0].node, node, 'extra fields survive');
  const second = planToastStack(first.entries, { key: 'b' }, 1);
  assert.equal(second.entries.length, 1);
  assert.equal(second.evicted.key, 'a');
  // A non-positive cap falls back to the default.
  const fallback = planToastStack(first.entries, { key: 'b' }, 0);
  assert.equal(fallback.entries.length, 2);
});
