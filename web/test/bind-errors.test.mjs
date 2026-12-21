// node:test coverage for the bind-error banner signature (plan D10/D15).
// Run from the repository root: node --test web/test/
import test from 'node:test';
import assert from 'node:assert/strict';

import { bindErrorSignature } from '../dist/util.js';

test('bindErrorSignature is empty without errors', () => {
  assert.equal(bindErrorSignature({}), '');
  assert.equal(bindErrorSignature(null), '');
  assert.equal(bindErrorSignature(undefined), '');
  assert.equal(bindErrorSignature({ dev: '' }), '', 'empty messages are ignored');
});

test('bindErrorSignature is order-independent', () => {
  const a = bindErrorSignature({ one: 'addr in use', two: 'permission denied' });
  const b = bindErrorSignature({ two: 'permission denied', one: 'addr in use' });
  assert.equal(a, b);
});

test('bindErrorSignature changes when an error changes or appears', () => {
  const base = bindErrorSignature({ one: 'addr in use' });
  assert.notEqual(base, bindErrorSignature({ one: 'permission denied' }));
  assert.notEqual(base, bindErrorSignature({ one: 'addr in use', two: 'x' }));
  assert.notEqual(base, bindErrorSignature({ other: 'addr in use' }));
});
