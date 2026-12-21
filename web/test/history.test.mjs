// node:test coverage for the 24 h history aggregation (plan D2/D15).
// Run from the repository root: node --test web/test/
import test from 'node:test';
import assert from 'node:assert/strict';

import {
  HISTORY_MAX_BARS,
  aggregateHistoryBuckets,
} from '../dist/util.js';

test('aggregateHistoryBuckets handles empty input', () => {
  assert.deepEqual(aggregateHistoryBuckets([]), []);
  assert.deepEqual(aggregateHistoryBuckets(null), []);
  assert.deepEqual(aggregateHistoryBuckets(undefined), []);
  assert.deepEqual(aggregateHistoryBuckets('nope'), []);
});

test('aggregateHistoryBuckets folds six 1-minute slots into one epoch-aligned bar', () => {
  const buckets = [
    { timestamp: 0, rx_bytes: 1, tx_bytes: 2 },
    { timestamp: 60, rx_bytes: 3, tx_bytes: 4 },
    { timestamp: 359, rx_bytes: 5, tx_bytes: 6 },
    { timestamp: 360, rx_bytes: 7, tx_bytes: 8 },
  ];
  assert.deepEqual(aggregateHistoryBuckets(buckets), [
    { timestamp: 0, rx_bytes: 9, tx_bytes: 12 },
    { timestamp: 360, rx_bytes: 7, tx_bytes: 8 },
  ]);
});

test('aggregateHistoryBuckets stays oldest-first even for unsorted input', () => {
  const buckets = [
    { timestamp: 720, rx_bytes: 3, tx_bytes: 0 },
    { timestamp: 0, rx_bytes: 1, tx_bytes: 0 },
    { timestamp: 360, rx_bytes: 2, tx_bytes: 0 },
  ];
  assert.deepEqual(
    aggregateHistoryBuckets(buckets).map((b) => b.timestamp),
    [0, 360, 720]
  );
});

test('aggregateHistoryBuckets keeps only the newest HISTORY_MAX_BARS groups', () => {
  const buckets = Array.from({ length: 300 }, (_, i) => ({
    timestamp: i * 360,
    rx_bytes: 1,
    tx_bytes: 2,
  }));
  const bars = aggregateHistoryBuckets(buckets);
  assert.equal(bars.length, HISTORY_MAX_BARS);
  assert.equal(bars[0].timestamp, (300 - HISTORY_MAX_BARS) * 360);
  assert.equal(bars[bars.length - 1].timestamp, 299 * 360);
  assert.equal(bars[0].rx_bytes, 1);
  assert.equal(bars[0].tx_bytes, 2);
});

test('aggregateHistoryBuckets tolerates nulls and string counters', () => {
  const bars = aggregateHistoryBuckets([
    null,
    { timestamp: '60', rx_bytes: '10', tx_bytes: '20' },
    { timestamp: 120 },
  ]);
  assert.deepEqual(bars, [{ timestamp: 0, rx_bytes: 10, tx_bytes: 20 }]);
});

test('aggregateHistoryBuckets honours custom slot/target widths', () => {
  const buckets = [
    { timestamp: 0, rx_bytes: 1, tx_bytes: 0 },
    { timestamp: 30, rx_bytes: 1, tx_bytes: 0 },
    { timestamp: 60, rx_bytes: 1, tx_bytes: 0 },
  ];
  // 30 s slots, 60 s target: two groups of two and one.
  assert.deepEqual(
    aggregateHistoryBuckets(buckets, 30, 60).map((b) => [b.timestamp, b.rx_bytes]),
    [
      [0, 2],
      [60, 1],
    ]
  );
  // A target smaller than the slot is clamped to the slot.
  assert.deepEqual(
    aggregateHistoryBuckets(buckets, 60, 1).map((b) => b.timestamp),
    [0, 60]
  );
});
