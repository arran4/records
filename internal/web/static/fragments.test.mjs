import test from 'node:test';
import assert from 'node:assert/strict';
import {
  shouldInterceptLink,
  buildFormURL,
  extractFragmentMeta,
  getCopyButtonText,
  shouldShowLiveBanner,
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
