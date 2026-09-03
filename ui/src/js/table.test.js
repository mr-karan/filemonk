import { describe, expect, test } from 'bun:test';
import { compareValues, directionalCompare, rowMatches } from './table.js';

// A row is only ever read through `dataset` and `textContent`, so a plain
// object stands in for one without needing a DOM.
const row = (dataset, textContent = '') => ({ dataset, textContent });

const sorted = (values) => values.slice().sort(compareValues);

describe('compareValues', () => {
  test('sorts strings case-insensitively', () => {
    expect(sorted(['delta', 'Alpha', 'charlie', 'Bravo'])).toEqual([
      'Alpha',
      'Bravo',
      'charlie',
      'delta',
    ]);
  });

  test('sorts numbers numerically, not lexically', () => {
    // The bug this exists to prevent: "10" < "9" as strings.
    expect(sorted(['9', '10', '100', '2'])).toEqual(['2', '9', '10', '100']);
  });

  test('sorts byte counts numerically', () => {
    expect(sorted(['1024', '512', '1048576'])).toEqual(['512', '1024', '1048576']);
  });

  test('sorts ISO timestamps chronologically', () => {
    expect(
      sorted(['2026-08-31T09:00:00Z', '2026-01-05T23:59:59Z', '2026-08-31T08:00:00Z']),
    ).toEqual(['2026-01-05T23:59:59Z', '2026-08-31T08:00:00Z', '2026-08-31T09:00:00Z']);
  });

  test('puts empty values last when ascending', () => {
    expect(sorted(['b', '', 'a'])).toEqual(['a', 'b', '']);
  });

  test('treats null and undefined as empty', () => {
    expect(compareValues(null, 'a')).toBeGreaterThan(0);
    expect(compareValues(undefined, 'a')).toBeGreaterThan(0);
    expect(compareValues(null, undefined)).toBe(0);
  });

  test('is symmetric and returns 0 for equal values', () => {
    expect(compareValues('a', 'a')).toBe(0);
    expect(Math.sign(compareValues('a', 'b'))).toBe(-Math.sign(compareValues('b', 'a')));
  });

  test('orders mixed numeric strings naturally', () => {
    expect(sorted(['file10.txt', 'file9.txt', 'file1.txt'])).toEqual([
      'file1.txt',
      'file9.txt',
      'file10.txt',
    ]);
  });
});

describe('directionalCompare', () => {
  const order = (values, dir) => values.slice().sort((a, b) => directionalCompare(a, b, dir));

  test('ascending matches compareValues', () => {
    expect(order(['delta', 'Alpha', 'charlie'], 'asc')).toEqual(['Alpha', 'charlie', 'delta']);
  });

  test('descending reverses non-blank values', () => {
    expect(order(['a', 'c', 'b'], 'desc')).toEqual(['c', 'b', 'a']);
  });

  test('keeps blanks last in both directions', () => {
    // The regression this exists for: negating the comparator floated every
    // "never signed in" row to the top of a descending sort.
    expect(order(['b', '', 'a'], 'asc')).toEqual(['a', 'b', '']);
    expect(order(['b', '', 'a'], 'desc')).toEqual(['b', 'a', '']);
  });

  test('keeps several blanks last, descending', () => {
    const out = order(['2026-01-01', '', '2026-06-01', undefined, '2026-03-01'], 'desc');
    expect(out.slice(0, 3)).toEqual(['2026-06-01', '2026-03-01', '2026-01-01']);
    expect(out.slice(3).every(isBlankish)).toBe(true);
  });

  test('defaults to ascending', () => {
    expect(directionalCompare('a', 'b')).toBe(directionalCompare('a', 'b', 'asc'));
  });

  test('treats an unknown direction as ascending', () => {
    expect(directionalCompare('a', 'b', 'sideways')).toBeLessThan(0);
  });

  test('numeric columns reverse correctly', () => {
    expect(order(['9', '10', '2'], 'desc')).toEqual(['10', '9', '2']);
  });
});

const isBlankish = (v) => v === undefined || v === null || v === '';

describe('rowMatches', () => {
  test('matches everything when there is no query and no facet', () => {
    expect(rowMatches(row({ search: 'ada' }), [], {})).toBe(true);
  });

  test('matches a token against data-search', () => {
    const r = row({ search: 'ada lovelace ada@example.com' });
    expect(rowMatches(r, ['lovelace'], {})).toBe(true);
    expect(rowMatches(r, ['babbage'], {})).toBe(false);
  });

  test('requires every token, in any order', () => {
    const r = row({ search: 'ada lovelace ada@example.com' });
    expect(rowMatches(r, ['ada', 'lovelace'], {})).toBe(true);
    expect(rowMatches(r, ['lovelace', 'ada'], {})).toBe(true);
    expect(rowMatches(r, ['ada', 'babbage'], {})).toBe(false);
  });

  test('matches an email fragment', () => {
    const r = row({ search: 'ada lovelace ada@example.com' });
    expect(rowMatches(r, ['@example.com'], {})).toBe(true);
  });

  test('falls back to row text when data-search is absent', () => {
    const r = row({}, 'Ada Lovelace  ada@example.com');
    expect(rowMatches(r, ['lovelace'], {})).toBe(true);
    expect(rowMatches(r, ['babbage'], {})).toBe(false);
  });

  test('tokens are matched lowercase against a lowercased haystack', () => {
    // The component lowercases the query before calling in; the haystack is
    // lowercased here. A caller passing an uppercase token gets no match,
    // which is why the component must keep doing the lowering.
    expect(rowMatches(row({ search: 'Ada Lovelace' }), ['ada'], {})).toBe(true);
  });

  test('a facet must equal the row attribute exactly', () => {
    const r = row({ search: 'x', type: 'admin' });
    expect(rowMatches(r, [], { type: 'admin' })).toBe(true);
    expect(rowMatches(r, [], { type: 'member' })).toBe(false);
    // Not a substring match: "adm" must not match "admin".
    expect(rowMatches(r, [], { type: 'adm' })).toBe(false);
  });

  test('an empty facet value means no constraint', () => {
    const r = row({ search: 'x', type: 'admin' });
    expect(rowMatches(r, [], { type: '' })).toBe(true);
    expect(rowMatches(r, [], { type: null })).toBe(true);
    expect(rowMatches(r, [], { type: undefined })).toBe(true);
  });

  test('facets combine with each other and with the query', () => {
    const r = row({ search: 'ada lovelace', type: 'admin', status: 'joined' });
    expect(rowMatches(r, ['ada'], { type: 'admin', status: 'joined' })).toBe(true);
    expect(rowMatches(r, ['ada'], { type: 'admin', status: 'pending' })).toBe(false);
    expect(rowMatches(r, ['babbage'], { type: 'admin', status: 'joined' })).toBe(false);
  });

  test('a facet on an attribute the row lacks excludes it', () => {
    expect(rowMatches(row({ search: 'x' }), [], { type: 'admin' })).toBe(false);
  });

  test('tolerates a row with no dataset', () => {
    expect(rowMatches({ textContent: 'ada' }, ['ada'], {})).toBe(true);
  });
});
