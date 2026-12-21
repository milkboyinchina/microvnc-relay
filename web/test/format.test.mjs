// node:test coverage for the pure formatting/validation helpers (plan D15).
// Run from the repository root: node --test web/test/
import test from 'node:test';
import assert from 'node:assert/strict';

import {
  formatBytes,
  formatDuration,
  isReverseOnlyMode2,
  isValidDeviceID,
  renderRTTBadge,
  shortID,
} from '../dist/util.js';

test('formatBytes scales to binary units', () => {
  assert.equal(formatBytes(0), '0 B');
  assert.equal(formatBytes(undefined), '0 B');
  assert.equal(formatBytes(512), '512 B');
  assert.equal(formatBytes(1024), '1 KB');
  assert.equal(formatBytes(1536), '1.5 KB');
  assert.equal(formatBytes(1024 * 1024), '1 MB');
  assert.equal(formatBytes(1024 ** 3), '1 GB');
});

test('formatDuration renders s / m / h', () => {
  assert.equal(formatDuration(0), '0s');
  assert.equal(formatDuration(-5), '0s');
  assert.equal(formatDuration(45), '45s');
  assert.equal(formatDuration(90), '1m 30s');
  assert.equal(formatDuration(3661), '1h 1m 1s');
});

test('renderRTTBadge is empty for missing values and grades the rest', () => {
  const empty = '<span class="text-muted">-</span>';
  assert.equal(renderRTTBadge(undefined), empty);
  assert.equal(renderRTTBadge(null), empty);
  assert.equal(renderRTTBadge(0), empty);
  assert.equal(renderRTTBadge(-3), empty);

  const fast = renderRTTBadge(10);
  assert.match(fast, /rtt-val fast/);
  assert.match(fast, /10\.0 ms/);
  assert.match(fast, /sr-only"> \(fast\)/);

  // 50 ms is still fast; > 50 is medium; > 150 is slow.
  assert.match(renderRTTBadge(50), /rtt-val fast/);
  assert.match(renderRTTBadge(100), /rtt-val med/);
  assert.match(renderRTTBadge(100), /\(medium\)/);
  assert.match(renderRTTBadge(150), /rtt-val med/);
  assert.match(renderRTTBadge(151), /rtt-val slow/);
  assert.match(renderRTTBadge(151), /\(slow\)/);
});

test('isValidDeviceID mirrors the server slug pattern', () => {
  assert.equal(isValidDeviceID('pi2-workbench'), true);
  assert.equal(isValidDeviceID('a'), true);
  assert.equal(isValidDeviceID('a'.repeat(64)), true);
  assert.equal(isValidDeviceID('a'.repeat(65)), false);
  assert.equal(isValidDeviceID('Pi2'), false, 'uppercase is rejected');
  assert.equal(isValidDeviceID('-leading-dash'), false);
  assert.equal(isValidDeviceID('pi/2'), false, 'slashes break the route');
  assert.equal(isValidDeviceID(''), false);
});

test('shortID truncates only long ids', () => {
  assert.equal(shortID('short'), 'short');
  assert.equal(shortID(''), '');
  assert.equal(shortID(null), '');
  const long = 'abcdefghijklmnopqrs'; // 19 chars
  assert.equal(shortID(long), `${long.slice(0, 18)}…`);
});

test('isReverseOnlyMode2 requires a Mode 2 id and no virtual port', () => {
  assert.equal(isReverseOnlyMode2(0, 1234), true);
  assert.equal(isReverseOnlyMode2(5910, 1234), false);
  assert.equal(isReverseOnlyMode2(0, 0), false);
  assert.equal(isReverseOnlyMode2('0', '5'), true);
  assert.equal(isReverseOnlyMode2('5910', '5'), false);
});
