import test from 'node:test';
import assert from 'node:assert/strict';
import { clampZoom, rotateStep, formatTransform, initEvidenceViewer } from './viewer.js';

test('clampZoom bounds zoom within safe range', () => {
  assert.equal(clampZoom(0.1), 0.5);
  assert.equal(clampZoom(1.25), 1.25);
  assert.equal(clampZoom(10), 4.0);
  assert.equal(clampZoom('bad'), 1);
});

test('rotateStep wraps cleanly modulo 360', () => {
  assert.equal(rotateStep(0, 90), 90);
  assert.equal(rotateStep(270, 90), 0);
  assert.equal(rotateStep(0, -90), 270);
});

test('formatTransform produces deterministic CSS transform string', () => {
  assert.equal(
    formatTransform({ zoom: 1.5, panX: 10, panY: -20, rotate: 90 }),
    'translate(10px, -20px) scale(1.5) rotate(90deg)',
  );
});

test('initEvidenceViewer persists zoom/rotation and pane switch without altering unsaved inputs', () => {
  const store = new Map();
  const mockSessionStorage = {
    getItem: (k) => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => { store.set(k, String(v)); },
  };
  const handlers = new Map();
  const mkBtn = (attrs) => {
    const classes = new Set();
    return {
      attrs: new Map(Object.entries(attrs)),
      classes,
      getAttribute(k) { return this.attrs.get(k) ?? null; },
      setAttribute(k, v) { this.attrs.set(k, String(v)); },
      classList: { toggle(c, on) { if (on) classes.add(c); else classes.delete(c); } },
      addEventListener(evt, fn) { handlers.set(evt + ':' + (attrs['data-pane-tab'] || attrs['data-viewer-action']), fn); },
    };
  };
  const grid = {
    attrs: new Map([['data-record-id', 'rec-1'], ['data-active-pane', 'details']]),
    getAttribute(k) { return this.attrs.get(k) ?? null; },
    setAttribute(k, v) { this.attrs.set(k, String(v)); },
  };
  const tabEvidence = mkBtn({ 'data-pane-tab': 'evidence' });
  const tabDetails = mkBtn({ 'data-pane-tab': 'details' });
  const btnZoomIn = mkBtn({ 'data-viewer-action': 'zoom-in' });
  const btnRotate = mkBtn({ 'data-viewer-action': 'rotate' });
  const stage = {
    getAttribute: (k) => (k === 'data-viewer-key' ? 'rec-1:att-1' : null),
    addEventListener: () => {},
  };
  const img = { style: {} };
  const label = { textContent: '' };
  const unsavedInput = { value: 'edited unsaved title' };

  const prevWindow = globalThis.window;
  const prevDoc = globalThis.document;
  globalThis.window = { sessionStorage: mockSessionStorage };
  globalThis.document = {
    querySelector: (sel) => (sel === '[data-review-grid]' ? grid : sel === '[data-viewer-stage]' ? stage : null),
    querySelectorAll: (sel) => (sel === '[data-pane-tab]' ? [tabEvidence, tabDetails] : sel === '[data-viewer-action]' ? [btnZoomIn, btnRotate] : []),
    getElementById: (id) => (id === 'evidence-img' ? img : id === 'viewer-zoom-label' ? label : null),
  };
  try {
    initEvidenceViewer();
    handlers.get('click:zoom-in')();
    handlers.get('click:rotate')();
    handlers.get('click:evidence')();
    assert.equal(grid.getAttribute('data-active-pane'), 'evidence');
    assert.equal(store.get('records.pane.rec-1'), 'evidence');
    assert.equal(unsavedInput.value, 'edited unsaved title');
    const saved = JSON.parse(store.get('records.viewer.rec-1:att-1'));
    assert.equal(saved.zoom, 1.25);
    assert.equal(saved.rotate, 90);
    handlers.get('click:details')();
    assert.equal(grid.getAttribute('data-active-pane'), 'details');
    assert.equal(unsavedInput.value, 'edited unsaved title');
  } finally {
    globalThis.window = prevWindow;
    globalThis.document = prevDoc;
  }
});
