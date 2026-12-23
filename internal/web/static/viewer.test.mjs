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
  const stageListeners = new Map();
  const captured = new Set();
  const stageClasses = new Set();
  const stage = {
    getAttribute: (k) => (k === 'data-viewer-key' ? 'rec-1:att-1' : null),
    addEventListener: (evt, fn) => { stageListeners.set(evt, fn); },
    classList: { toggle(c, on) { if (on) stageClasses.add(c); else stageClasses.delete(c); }, add(c) { stageClasses.add(c); }, remove(c) { stageClasses.delete(c); } },
    setPointerCapture: (id) => { captured.add(id); },
    hasPointerCapture: (id) => captured.has(id),
    releasePointerCapture: (id) => { captured.delete(id); },
  };
  let dragPrevented = false;
  const img = {
    style: {},
    draggable: true,
    addEventListener: (evt, fn) => {
      if (evt === 'dragstart') fn({ preventDefault: () => { dragPrevented = true; } });
    },
  };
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
    assert.equal(img.draggable, false);
    assert.equal(dragPrevented, true);
    assert.equal(stageClasses.has('is-pannable'), false);
    handlers.get('click:zoom-in')();
    assert.equal(stageClasses.has('is-pannable'), true);
    // Right-button mouse press must not initiate panning.
    stageListeners.get('pointerdown')({ pointerType: 'mouse', button: 2, pointerId: 9, clientX: 10, clientY: 10 });
    assert.equal(stageClasses.has('is-dragging'), false);
    // Primary left-button drag updates pan and releases capture cleanly on pointerup / cancel.
    let pdPrevented = false;
    stageListeners.get('pointerdown')({ pointerType: 'mouse', button: 0, pointerId: 1, clientX: 100, clientY: 120, preventDefault: () => { pdPrevented = true; } });
    assert.equal(pdPrevented, true);
    assert.equal(stageClasses.has('is-dragging'), true);
    assert.equal(captured.has(1), true);
    stageListeners.get('pointermove')({ pointerId: 1, clientX: 140, clientY: 95 });
    stageListeners.get('pointerup')({ pointerId: 1 });
    assert.equal(stageClasses.has('is-dragging'), false);
    assert.equal(captured.has(1), false);
    handlers.get('click:rotate')();
    handlers.get('click:evidence')();
    assert.equal(grid.getAttribute('data-active-pane'), 'evidence');
    assert.equal(store.get('records.pane.rec-1'), 'evidence');
    assert.equal(unsavedInput.value, 'edited unsaved title');
    const saved = JSON.parse(store.get('records.viewer.rec-1:att-1'));
    assert.equal(saved.zoom, 1.25);
    assert.equal(saved.panX, 40);
    assert.equal(saved.panY, -25);
    assert.equal(saved.rotate, 90);
    // Cancel also ends drag and releases capture.
    stageListeners.get('pointerdown')({ pointerType: 'mouse', button: 0, pointerId: 2, clientX: 10, clientY: 10, preventDefault: () => {} });
    assert.equal(stageClasses.has('is-dragging'), true);
    stageListeners.get('pointercancel')({ pointerId: 2 });
    assert.equal(stageClasses.has('is-dragging'), false);
    assert.equal(captured.has(2), false);
    handlers.get('click:details')();
    assert.equal(grid.getAttribute('data-active-pane'), 'details');
    assert.equal(unsavedInput.value, 'edited unsaved title');
  } finally {
    globalThis.window = prevWindow;
    globalThis.document = prevDoc;
  }
});
