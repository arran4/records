import test from 'node:test';
import assert from 'node:assert/strict';
import { clampZoom, rotateStep, formatTransform } from './viewer.js';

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
