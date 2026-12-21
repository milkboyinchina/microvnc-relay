// node:test coverage for the table filter/sort helpers (plan D14/D15).
// Run from the repository root: node --test web/test/
import test from 'node:test';
import assert from 'node:assert/strict';

import { filterRows, nextSortState, sortRows } from '../dist/util.js';

const rows = [
  { id: 'pi2-workbench', name: 'Workbench', mode: 'Mode 1' },
  { id: 'lab-zero', name: 'Lab Zero', mode: 'Mode 2' },
  { id: 'att-10', name: 'Attic Ten', mode: 'Mode 1 + 2' },
];

test('filterRows returns a fresh copy for a blank query', () => {
  const copy = filterRows(rows, '', ['id', 'name']);
  assert.deepEqual(copy, rows);
  assert.notEqual(copy, rows);
  assert.deepEqual(filterRows(rows, '   ', ['id']), rows);
  assert.deepEqual(filterRows(null, 'x', ['id']), []);
});

test('filterRows matches any field, case-insensitively', () => {
  assert.deepEqual(
    filterRows(rows, 'LAB', ['id', 'name']).map((r) => r.id),
    ['lab-zero']
  );
  assert.deepEqual(
    filterRows(rows, 'mode 2', ['mode']).map((r) => r.id),
    ['lab-zero']
  );
  assert.deepEqual(filterRows(rows, 'nope', ['id', 'name']), []);
});

test('filterRows treats missing fields as empty strings', () => {
  assert.deepEqual(
    filterRows([{ id: 'a' }], 'x', ['missing']),
    []
  );
});

test('sortRows copies and keeps input order without a key', () => {
  const copy = sortRows(rows, '');
  assert.deepEqual(copy, rows);
  assert.notEqual(copy, rows);
  assert.deepEqual(sortRows(null, 'id'), []);
});

test('sortRows compares numbers numerically and strings naturally', () => {
  const numeric = [{ n: 10 }, { n: 2 }, { n: 1 }];
  assert.deepEqual(sortRows(numeric, 'n').map((r) => r.n), [1, 2, 10]);
  assert.deepEqual(sortRows(numeric, 'n', 'desc').map((r) => r.n), [10, 2, 1]);

  const natural = [{ s: 'item10' }, { s: 'item2' }, { s: 'Item1' }];
  assert.deepEqual(
    sortRows(natural, 's').map((r) => r.s),
    ['Item1', 'item2', 'item10']
  );
});

test('sortRows is stable for equal keys', () => {
  const input = [
    { k: 'b', tag: 'first' },
    { k: 'a', tag: 'second' },
    { k: 'b', tag: 'third' },
  ];
  assert.deepEqual(
    sortRows(input, 'k').map((r) => r.tag),
    ['second', 'first', 'third']
  );
});

test('sortRows puts missing fields last in both directions', () => {
  const input = [{ id: 'b' }, { id: 'a' }, {}];
  assert.deepEqual(sortRows(input, 'id').map((r) => r.id), ['a', 'b', undefined]);
  assert.deepEqual(sortRows(input, 'id', 'desc').map((r) => r.id), ['b', 'a', undefined]);
});

test('nextSortState starts ascending, then toggles', () => {
  assert.deepEqual(nextSortState(null, 'name'), { key: 'name', dir: 'asc' });
  assert.deepEqual(nextSortState({ key: 'name', dir: 'asc' }, 'name'), {
    key: 'name',
    dir: 'desc',
  });
  assert.deepEqual(nextSortState({ key: 'name', dir: 'desc' }, 'name'), {
    key: 'name',
    dir: 'asc',
  });
  assert.deepEqual(nextSortState({ key: 'name', dir: 'desc' }, 'host'), {
    key: 'host',
    dir: 'asc',
  });
});
