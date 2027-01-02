import test from 'node:test';
import assert from 'node:assert/strict';
import {
  shouldInterceptLink,
  buildFormURL,
  extractFragmentMeta,
  getCopyButtonText,
  shouldShowLiveBanner,
  isSameRecordPath,
  shouldRenderErrorFragment,
  shouldSuppressEnterKey,
  matchPickerItem,
  buildInitialFileGroups,
  moveFileBetweenGroups,
  reorderFileInGroup,
  applyPayerPreset,
} from './fragments.js';

test('shouldInterceptLink allows same-origin page links and rejects unsafe cases', () => {
  const origin = 'https://records.example';
  assert.equal(shouldInterceptLink('https://records.example/records?q=milk', origin), true);
  assert.equal(shouldInterceptLink('/inbox?queue=human_review', origin), true);
  assert.equal(shouldInterceptLink('https://other.example/inbox', origin), false);
  assert.equal(shouldInterceptLink('/api/v1/cases', origin), false);
  assert.equal(shouldInterceptLink('/assets/styles.abc.css', origin), false);
  assert.equal(shouldInterceptLink('/inbox', origin, { metaKey: true }), false);
  assert.equal(shouldInterceptLink('/inbox', origin, { ctrlKey: true }), false);
  assert.equal(shouldInterceptLink('/inbox', origin, { button: 1 }), false);
  assert.equal(shouldInterceptLink('/inbox', origin, { target: '_blank' }), false);
  assert.equal(shouldInterceptLink('/inbox', origin, { hasDownload: true }), false);
});

test('buildFormURL omits empty values and preserves query parameters', () => {
  const url = buildFormURL('/records', 'https://records.example', [
    ['q', 'woolies'],
    ['document_kind', ''],
    ['split', 'true'],
  ]);
  assert.equal(url, 'https://records.example/records?q=woolies&split=true');
});

test('extractFragmentMeta decodes title and active nav key', () => {
  const meta = extractFragmentMeta('<div id="app-main" data-page-title="Q &amp; A — Records" data-active-nav="inbox"></div>');
  assert.deepEqual(meta, { title: 'Q & A — Records', activeNav: 'inbox' });
});

test('getCopyButtonText returns data-copy-text attribute value safely', () => {
  assert.equal(getCopyButtonText({ getAttribute: (k) => k === 'data-copy-text' ? 'Process record 123' : null }), 'Process record 123');
  assert.equal(getCopyButtonText(null), '');
  assert.equal(getCopyButtonText({ getAttribute: () => null }), '');
});

test('shouldShowLiveBanner only accepts lightweight update hint events', () => {
  assert.equal(shouldShowLiveBanner({ type: 'record_updated', record_id: 'r1', kind: 'approved' }, '/inbox'), true);
  assert.equal(shouldShowLiveBanner({ type: 'notification' }, '/records/r1'), true);
  assert.equal(shouldShowLiveBanner({ type: 'other' }, '/inbox'), false);
  assert.equal(shouldShowLiveBanner(null, '/inbox'), false);
});

test('isSameRecordPath identifies same-record updates and excludes unrelated navigation', () => {
  assert.equal(isSameRecordPath('/records/abc123', '/records/abc123/draft'), true);
  assert.equal(isSameRecordPath('/records/abc123/review', '/records/abc123'), true);
  assert.equal(isSameRecordPath('/records/abc123', '/records/abc123/attachments'), true);
  assert.equal(isSameRecordPath('/records/abc123', '/records/def456'), false);
  assert.equal(isSameRecordPath('/records/new', '/records/new'), false);
  assert.equal(isSameRecordPath('/inbox', '/records/abc123'), false);
});

test('shouldRenderErrorFragment renders 4xx/5xx HTML fragment bodies instead of generic errors', () => {
  assert.equal(shouldRenderErrorFragment(400, 'main'), true);
  assert.equal(shouldRenderErrorFragment(409, 'main'), true);
  assert.equal(shouldRenderErrorFragment(400, ''), false);
  assert.equal(shouldRenderErrorFragment(200, 'main'), false);
});

test('shouldSuppressEnterKey prevents search input Enter from submitting unrelated form actions', () => {
  assert.equal(shouldSuppressEnterKey({ hasAttribute: (a) => a === 'data-picker-search' }), true);
  assert.equal(shouldSuppressEnterKey({ hasAttribute: () => false }), false);
  assert.equal(shouldSuppressEnterKey(null), false);
});

test('matchPickerItem filters people, contacts, and groups case-insensitively', () => {
  assert.equal(matchPickerItem('Lunch Crew group', 'lunch'), true);
  assert.equal(matchPickerItem('Sam (Contact)', 'SAM'), true);
  assert.equal(matchPickerItem('Alex (Contact)', 'sam'), false);
  assert.equal(matchPickerItem('Alex (Contact)', ''), true);
});

test('multi-file capture grouping helpers support individual, single, merge, split, and reorder', () => {
  assert.deepEqual(buildInitialFileGroups(3, 'individual'), [[0], [1], [2]]);
  assert.deepEqual(buildInitialFileGroups(3, 'single'), [[0, 1, 2]]);
  // Merge 3 files into 2 cards: move file 2 into card 0.
  let g = buildInitialFileGroups(3, 'individual');
  g = moveFileBetweenGroups(g, 2, 0, 0);
  assert.deepEqual(g, [[0, 2], [1]]);
  // Reorder pages inside card 0.
  g = reorderFileInGroup(g, 0, 1, -1);
  assert.deepEqual(g, [[2, 0], [1]]);
  // Split file 0 back out to its own new card.
  g = moveFileBetweenGroups(g, 0, 1, -1);
  assert.deepEqual(g, [[2], [1], [0]]);
});

test('applyPayerPreset populates editable amount input and focuses without committing', () => {
  let focused = false;
  const input = { value: '', focus() { focused = true; } };
  assert.equal(applyPayerPreset(input, '15.00'), '15.00');
  assert.equal(input.value, '15.00');
  assert.equal(focused, true);
  assert.equal(applyPayerPreset(null, '15.00'), '');
});
