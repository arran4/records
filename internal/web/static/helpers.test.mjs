import test from 'node:test';
import assert from 'node:assert/strict';
import {
  esc,
  expOf,
  formatMinor,
  minorToInput,
  inputToMinor,
  buildGroupTreeRows,
  buildPartyOptions,
  buildSplitMembers,
  upsertAllocationList,
} from './helpers.js';

test('currency formatting and parsing across exponents', () => {
  assert.equal(expOf('AUD'), 2);
  assert.equal(expOf('jpy'), 0);
  assert.equal(expOf('KWD'), 3);

  assert.equal(formatMinor(8640, 'AUD'), 'AUD 86.40');
  assert.equal(formatMinor(-150, 'USD'), '-USD 1.50');
  assert.equal(formatMinor(1200, 'JPY'), 'JPY 1200');
  assert.equal(formatMinor(null, 'AUD'), '—');

  assert.equal(minorToInput(8640, 'AUD'), '86.40');
  assert.equal(minorToInput(1200, 'JPY'), '1200');
  assert.equal(minorToInput(null, 'AUD'), '');

  assert.equal(inputToMinor('86.40', 'AUD'), 8640);
  assert.equal(inputToMinor('-5.25', 'AUD'), -525);
  assert.equal(inputToMinor('1200', 'JPY'), 1200);
  assert.equal(inputToMinor('', 'AUD'), null);
  assert.ok(Number.isNaN(inputToMinor('12.345', 'AUD')));
  assert.equal(inputToMinor('12.345', 'KWD'), 12345);
});

test('esc escapes HTML special characters', () => {
  assert.equal(esc('<script>"\'&'), '&lt;script&gt;&quot;&#39;&amp;');
  assert.equal(esc(null), '');
});

test('buildGroupTreeRows preserves parent-child depth ordering', () => {
  const groups = [
    { id: 'p', display_name: 'Personal', parent_id: null },
    { id: 'h', display_name: 'Household', parent_id: null },
    { id: 'k', display_name: 'Kitchen', parent_id: 'h' },
    { id: 'a', display_name: 'Appliances', parent_id: 'k' },
  ];
  const rows = buildGroupTreeRows(groups);
  assert.deepEqual(
    rows.map((r) => [r.group.id, r.depth]),
    [
      ['p', 0],
      ['h', 0],
      ['k', 1],
      ['a', 2],
    ],
  );
});

test('buildPartyOptions and buildSplitMembers reflect scope and viewer', () => {
  const actor = { account_id: 'acc-1', display_name: 'You' };
  const ctx = {
    groups: [
      {
        id: 'grp-1',
        display_name: 'With Alex',
        members: [
          { account_id: 'acc-1', party_kind: 'member', party_id: 'acc-1', display_name: 'You' },
          { account_id: 'acc-2', party_kind: 'member', party_id: 'acc-2', display_name: 'Alex' },
        ],
      },
    ],
    contacts: [{ id: 'ct-1', display_name: 'Sam' }],
  };
  const groupCase = { scope: { kind: 'group', group_id: 'grp-1' } };

  const opts = buildPartyOptions(groupCase, actor, ctx);
  assert.equal(opts.some((o) => o.key === 'member:acc-1' && o.label === 'You (You)'), true);
  assert.equal(opts.some((o) => o.key === 'member:acc-2' && o.label === 'Alex'), true);
  assert.equal(opts.some((o) => o.key === 'group:grp-1'), true);
  assert.equal(opts.some((o) => o.key === 'contact:ct-1'), true);
  assert.equal(opts.at(-1).key, 'unknown:');

  const members = buildSplitMembers(groupCase, actor, ctx);
  assert.deepEqual(
    members.map((m) => m.label),
    ['You (You)', 'Alex'],
  );
  assert.deepEqual(buildSplitMembers({ scope: { kind: 'uncategorized' } }, actor, ctx), []);
});

test('upsertAllocationList adds and updates entries for whole and line scopes', () => {
  const list = upsertAllocationList([], 'member:acc-1', 'percent', '60');
  upsertAllocationList(list, 'member:acc-1', null, '70');
  upsertAllocationList(list, 'member:acc-2', 'percent', '30', 'line-1');
  assert.equal(list.length, 2);
  assert.equal(list[0].method, 'percent');
  assert.equal(list[0].value, '70');
  assert.equal(list[1].line_id, 'line-1');
});
