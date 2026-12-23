// Progressive interactive receipt evidence viewer (#109).
// Keeps temporary view rotation strictly distinct from persisted derived transforms.

export const MIN_ZOOM = 0.5;
export const MAX_ZOOM = 4.0;

export function clampZoom(z) {
  const n = Number(z);
  if (!Number.isFinite(n)) return 1;
  return Math.min(MAX_ZOOM, Math.max(MIN_ZOOM, Math.round(n * 100) / 100));
}

export function rotateStep(deg, delta = 90) {
  const d = Number(deg) || 0;
  return (((d + delta) % 360) + 360) % 360;
}

export function formatTransform(state = {}) {
  const z = clampZoom(state.zoom ?? 1);
  const x = Number(state.panX) || 0;
  const y = Number(state.panY) || 0;
  const r = rotateStep(state.rotate ?? 0, 0);
  return `translate(${x}px, ${y}px) scale(${z}) rotate(${r}deg)`;
}

function loadState(key) {
  try {
    const raw = window.sessionStorage.getItem(key);
    if (!raw) return { zoom: 1, panX: 0, panY: 0, rotate: 0, fit: 'page' };
    const p = JSON.parse(raw);
    return {
      zoom: clampZoom(p.zoom ?? 1),
      panX: Number(p.panX) || 0,
      panY: Number(p.panY) || 0,
      rotate: rotateStep(p.rotate ?? 0, 0),
      fit: p.fit || 'page',
    };
  } catch {
    return { zoom: 1, panX: 0, panY: 0, rotate: 0, fit: 'page' };
  }
}

function saveState(key, state) {
  try {
    window.sessionStorage.setItem(key, JSON.stringify(state));
  } catch { /* ignore quota errors */ }
}

export function initEvidenceViewer() {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;

  // Responsive mobile Evidence / Details switcher preserving unsaved inputs.
  const grid = document.querySelector('[data-review-grid]');
  const tabBtns = document.querySelectorAll('[data-pane-tab]');
  if (grid && tabBtns.length > 0) {
    const paneKey = 'records.pane.' + (grid.getAttribute('data-record-id') || 'default');
    const applyPane = (pane) => {
      grid.setAttribute('data-active-pane', pane);
      tabBtns.forEach((b) => {
        const active = b.getAttribute('data-pane-tab') === pane;
        b.classList.toggle('active', active);
        b.setAttribute('aria-selected', active ? 'true' : 'false');
      });
    };
    try {
      applyPane(window.sessionStorage.getItem(paneKey) || 'details');
    } catch {
      applyPane('details');
    }
    tabBtns.forEach((btn) => {
      btn.addEventListener('click', () => {
        const pane = btn.getAttribute('data-pane-tab') || 'details';
        applyPane(pane);
        try { window.sessionStorage.setItem(paneKey, pane); } catch { /* ignore */ }
      });
    });
  }

  const stage = document.querySelector('[data-viewer-stage]');
  const img = document.getElementById('evidence-img');
  if (!stage || !img) return;

  const storageKey = 'records.viewer.' + (stage.getAttribute('data-viewer-key') || 'default');
  let state = loadState(storageKey);

  img.draggable = false;
  img.addEventListener?.('dragstart', (e) => e.preventDefault?.());

  const canPan = () => state.zoom > 1 || state.fit === 'actual' || state.fit === 'width';
  const label = document.getElementById('viewer-zoom-label');
  const apply = () => {
    if (state.fit === 'width') {
      img.style.maxWidth = 'none';
      img.style.width = '100%';
      img.style.maxHeight = 'none';
    } else if (state.fit === 'actual') {
      img.style.maxWidth = 'none';
      img.style.width = 'auto';
      img.style.maxHeight = 'none';
    } else {
      img.style.maxWidth = '100%';
      img.style.width = 'auto';
      img.style.maxHeight = '520px';
    }
    img.style.transform = formatTransform(state);
    img.style.transformOrigin = 'center center';
    stage.classList?.toggle('is-pannable', canPan());
    if (label) label.textContent = `${Math.round(state.zoom * 100)}%`;
    saveState(storageKey, state);
  };
  apply();

  document.querySelectorAll('[data-viewer-action]').forEach((btn) => {
    btn.addEventListener('click', () => {
      const act = btn.getAttribute('data-viewer-action');
      switch (act) {
        case 'zoom-in':
          state.zoom = clampZoom(state.zoom + 0.25);
          state.fit = 'custom';
          break;
        case 'zoom-out':
          state.zoom = clampZoom(state.zoom - 0.25);
          state.fit = 'custom';
          break;
        case 'fit-width':
          state.zoom = 1;
          state.panX = 0;
          state.panY = 0;
          state.fit = 'width';
          break;
        case 'fit-page':
          state.zoom = 1;
          state.panX = 0;
          state.panY = 0;
          state.fit = 'page';
          break;
        case 'actual':
          state.zoom = 1;
          state.panX = 0;
          state.panY = 0;
          state.fit = 'actual';
          break;
        case 'rotate':
          state.rotate = rotateStep(state.rotate, 90);
          break;
        case 'reset':
          state = { zoom: 1, panX: 0, panY: 0, rotate: 0, fit: 'page' };
          break;
      }
      apply();
    });
  });

  // Left-button pointer drag-to-pan when zoomed/enlarged so normal page scrolling is never hijacked.
  let dragging = false;
  let activePointerId = null;
  let startX = 0;
  let startY = 0;
  let origX = 0;
  let origY = 0;
  stage.addEventListener('pointerdown', (e) => {
    if (e.pointerType === 'mouse' && e.button !== 0) return;
    if (!canPan()) return;
    e.preventDefault?.();
    dragging = true;
    activePointerId = e.pointerId ?? null;
    startX = e.clientX;
    startY = e.clientY;
    origX = state.panX;
    origY = state.panY;
    stage.classList?.add('is-dragging');
    if (activePointerId !== null) stage.setPointerCapture?.(activePointerId);
  });
  stage.addEventListener('pointermove', (e) => {
    if (!dragging) return;
    if (activePointerId !== null && (e.pointerId ?? null) !== activePointerId) return;
    state.panX = origX + (e.clientX - startX);
    state.panY = origY + (e.clientY - startY);
    apply();
  });
  const endDrag = (e) => {
    if (!dragging) return;
    const pid = e?.pointerId ?? activePointerId;
    dragging = false;
    activePointerId = null;
    stage.classList?.remove('is-dragging');
    if (pid !== null && stage.hasPointerCapture?.(pid)) {
      stage.releasePointerCapture?.(pid);
    }
  };
  stage.addEventListener('pointerup', endDrag);
  stage.addEventListener('pointercancel', endDrag);
  stage.addEventListener('lostpointercapture', endDrag);
}
