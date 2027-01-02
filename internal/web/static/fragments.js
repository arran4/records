// Progressive HTML fragment enhancement for server-rendered Records pages.
// All links and forms work natively without JavaScript; this module intercepts
// same-origin [data-fragment] navigations and submissions to swap #app-main.
import { initEvidenceViewer } from './viewer.js';

export function shouldInterceptLink(href, origin, opts = {}) {
  if (!href) return false;
  if (opts.metaKey || opts.ctrlKey || opts.shiftKey || opts.altKey) return false;
  if (opts.button && opts.button !== 0) return false;
  if (opts.target && opts.target !== '_self') return false;
  if (opts.hasDownload) return false;
  try {
    const url = new URL(href, origin);
    if (url.origin !== origin) return false;
    if (url.pathname.startsWith('/api/') || url.pathname.startsWith('/oauth/') || url.pathname.startsWith('/assets/')) {
      return false;
    }
    return true;
  } catch {
    return false;
  }
}

export function buildFormURL(action, origin, entries) {
  const url = new URL(action || '/', origin);
  const params = new URLSearchParams();
  for (const [k, v] of entries || []) {
    if (typeof v === 'string' && v !== '') {
      params.append(k, v);
    }
  }
  url.search = params.toString();
  return url.toString();
}

export function buildInitialFileGroups(count, mode) {
  const n = Math.max(0, Number(count) || 0);
  if (n === 0) return [];
  if (mode === 'single') {
    return [Array.from({ length: n }, (_, i) => i)];
  }
  return Array.from({ length: n }, (_, i) => [i]);
}

export function moveFileBetweenGroups(groups, fromGroup, fromIdx, toGroup) {
  const next = groups.map((g) => g.slice());
  if (!next[fromGroup] || fromIdx < 0 || fromIdx >= next[fromGroup].length) return next;
  const [fileIdx] = next[fromGroup].splice(fromIdx, 1);
  if (toGroup === -1) {
    next.push([fileIdx]);
  } else if (next[toGroup]) {
    next[toGroup].push(fileIdx);
  } else {
    next.push([fileIdx]);
  }
  return next.filter((g) => g.length > 0);
}

export function reorderFileInGroup(groups, groupIdx, fromIdx, delta) {
  const next = groups.map((g) => g.slice());
  const g = next[groupIdx];
  if (!g || fromIdx < 0 || fromIdx >= g.length) return next;
  const target = fromIdx + delta;
  if (target < 0 || target >= g.length) return next;
  const tmp = g[fromIdx];
  g[fromIdx] = g[target];
  g[target] = tmp;
  return next;
}

export function applyPayerPreset(input, amountStr) {
  if (!input) return '';
  const val = String(amountStr ?? '').trim();
  input.value = val;
  if (typeof input.focus === 'function') input.focus();
  return val;
}

export function extractFragmentMeta(html) {
  const s = String(html || '');
  const titleMatch = s.match(/data-page-title="([^"]*)"/);
  const navMatch = s.match(/data-active-nav="([^"]*)"/);
  return {
    title: titleMatch ? decodeBasicEntities(titleMatch[1]) : '',
    activeNav: navMatch ? navMatch[1] : '',
  };
}

function decodeBasicEntities(s) {
  return s
    .replaceAll('&amp;', '&')
    .replaceAll('&lt;', '<')
    .replaceAll('&gt;', '>')
    .replaceAll('&quot;', '"')
    .replaceAll('&#39;', "'");
}

export function getCopyButtonText(btn) {
  if (!btn || typeof btn.getAttribute !== 'function') return '';
  return btn.getAttribute('data-copy-text') || '';
}

export function shouldShowLiveBanner(eventData, currentPath) {
  if (!eventData || typeof eventData !== 'object') return false;
  if (eventData.type !== 'record_updated' && eventData.type !== 'notification') return false;
  if (!currentPath || typeof currentPath !== 'string') return true;
  // Always show a non-intrusive refresh hint; never auto-reload or overwrite forms.
  return true;
}

export function isSameRecordPath(fromPath, toPath) {
  const recBase = (p) => {
    const m = String(p || '').match(/^\/records\/([^/]+)(?:\/(?:draft|review|evidence|attachments|scope|processing-mode|comments|information-requests|archive|dismiss|restore)(?:\/.*)?$|$)/);
    return m && m[1] !== 'new' ? m[1] : '';
  };
  const a = recBase(fromPath);
  const b = recBase(toPath);
  return a !== '' && a === b;
}

export function shouldRenderErrorFragment(status, fragmentHeader) {
  return status >= 400 && status < 600 && fragmentHeader === 'main';
}

export function shouldSuppressEnterKey(target) {
  if (!target || typeof target.hasAttribute !== 'function') return false;
  return target.hasAttribute('data-picker-search');
}

export function matchPickerItem(label, query) {
  const q = String(query || '').trim().toLowerCase();
  if (q === '') return true;
  return String(label || '').toLowerCase().includes(q);
}

function captureFocusKey() {
  const el = document.activeElement;
  if (!el || el === document.body || el === document.documentElement) return null;
  if (el.id) return { id: el.id };
  const name = el.getAttribute?.('name');
  if (name) return { name, value: el.getAttribute?.('value') ?? '' };
  return null;
}

function restoreFocusKey(target, key) {
  if (!key || !target) return false;
  let el = key.id ? document.getElementById(key.id) : null;
  if (!el && key.name) {
    const candidates = target.querySelectorAll?.(`[name="${key.name.replaceAll('"', '\\"')}"]`) || [];
    for (const c of candidates) {
      if ((c.getAttribute?.('value') ?? '') === key.value) {
        el = c;
        break;
      }
    }
    if (!el && candidates.length === 1) el = candidates[0];
  }
  if (el && typeof el.focus === 'function') {
    el.focus({ preventScroll: true });
    return true;
  }
  return false;
}

function initFragmentEnhancement() {
  if (typeof window === 'undefined' || typeof document === 'undefined') return;
  const main = () => document.getElementById('app-main');
  const errBox = () => document.getElementById('fragment-error');

  let activeController = null;

  function showError(msg) {
    const el = errBox();
    if (!el) return;
    el.textContent = msg;
    el.classList.remove('hidden');
  }

  function clearError() {
    const el = errBox();
    if (!el) return;
    el.textContent = '';
    el.classList.add('hidden');
  }

  function updateActiveNav(activeNav) {
    document.querySelectorAll('[data-nav-key]').forEach((el) => {
      el.classList.toggle('active', Boolean(activeNav) && el.getAttribute('data-nav-key') === activeNav);
    });
  }

  async function loadFragment(url, { method = 'GET', body = null, push = true } = {}) {
    const target = main();
    if (!target) {
      window.location.assign(url);
      return;
    }
    if (activeController) activeController.abort();
    const controller = new AbortController();
    activeController = controller;
    clearError();
    target.setAttribute('aria-busy', 'true');

    try {
      const resp = await fetch(url, {
        method,
        body,
        credentials: 'same-origin',
        headers: { 'X-Records-Fragment': 'main' },
        signal: controller.signal,
      });

      const finalURL = resp.url || url;
      let parsedFinal;
      try {
        parsedFinal = new URL(finalURL, window.location.origin);
      } catch {
        window.location.assign(url);
        return;
      }

      // Auth redirect or non-fragment response falls back cleanly to a full navigation.
      if (
        parsedFinal.pathname === '/login' ||
        parsedFinal.pathname === '/bootstrap' ||
        resp.headers.get('X-Records-Fragment') !== 'main'
      ) {
        window.location.assign(finalURL);
        return;
      }

      const isFrag = resp.headers.get('X-Records-Fragment') === 'main';
      if (!resp.ok && !shouldRenderErrorFragment(resp.status, isFrag ? 'main' : '')) {
        showError(`Request failed (${resp.status}). Please try again.`);
        return;
      }

      const sameRecord = isSameRecordPath(window.location.pathname, parsedFinal.pathname);
      const preserveViewport = sameRecord || (method === 'POST' && parsedFinal.pathname.startsWith('/records/'));
      const savedScrollX = preserveViewport ? window.scrollX : 0;
      const savedScrollY = preserveViewport ? window.scrollY : 0;
      const savedFocus = preserveViewport ? captureFocusKey() : null;

      const html = await resp.text();
      const tmp = document.createElement('div');
      tmp.innerHTML = html;
      const incoming = tmp.querySelector('#app-main') || tmp;
      const meta = extractFragmentMeta(html);

      target.innerHTML = incoming.innerHTML;
      if (meta.title) document.title = meta.title;
      updateActiveNav(meta.activeNav);
      if (push) {
        const isDraftActionPath = /\/records\/[^/]+\/draft$/.test(parsedFinal.pathname);
        if (isDraftActionPath && sameRecord) {
          // Keep the canonical /records/{id} URL in history so Refresh reloads cleanly.
        } else {
          window.history.pushState({ recordsFragment: true }, '', finalURL);
        }
      }
      initEvidenceViewer();
      initParticipantPickers();
      initMultiFileCapture();
      if (preserveViewport) {
        window.scrollTo(savedScrollX, savedScrollY);
        restoreFocusKey(target, savedFocus);
      } else {
        window.scrollTo(0, 0);
        target.focus({ preventScroll: false });
      }
    } catch (err) {
      if (err && err.name === 'AbortError') return;
      showError('Network error while loading page. Please try again.');
    } finally {
      if (activeController === controller) activeController = null;
      target.removeAttribute('aria-busy');
    }
  }

  function initParticipantPickers() {
    document.querySelectorAll('[data-participant-picker]').forEach((details) => {
      details.classList.add('is-modal');
      if (details.dataset.pickerBound === '1') return;
      details.dataset.pickerBound = '1';
      details.addEventListener('toggle', () => {
        if (details.open) {
          const search = details.querySelector('[data-picker-search]');
          if (search && typeof search.focus === 'function') search.focus({ preventScroll: true });
        }
      });
    });
  }

  function clearPickerStaged(picker) {
    const staged = picker?.querySelector('[data-picker-staged]');
    if (staged) {
      staged.innerHTML = '';
      staged.classList.add('hidden');
    }
    const inline = picker?.querySelector('[data-picker-create-inline]');
    if (inline) {
      inline.classList.add('hidden');
      inline.querySelectorAll('input').forEach((i) => { i.value = ''; });
    }
  }

  function stagePickerContact(picker) {
    const nameEl = picker?.querySelector('[data-picker-draft-name]');
    const name = String(nameEl?.value || '').trim();
    if (!name) {
      if (nameEl && typeof nameEl.focus === 'function') nameEl.focus();
      return false;
    }
    const email = String(picker.querySelector('[data-picker-draft-email]')?.value || '').trim();
    const phone = String(picker.querySelector('[data-picker-draft-phone]')?.value || '').trim();
    const notes = String(picker.querySelector('[data-picker-draft-notes]')?.value || '').trim();
    const staged = picker.querySelector('[data-picker-staged]');
    if (!staged) return false;
    const row = document.createElement('div');
    row.className = 'picker-item row';
    row.style.cssText = 'justify-content:flex-start;gap:8px;padding:4px 8px;border:1px solid var(--accent);border-radius:6px';
    row.setAttribute('data-picker-staged-row', '1');
    const lbl = document.createElement('span');
    lbl.style.flex = '1';
    lbl.textContent = email ? `${name} (${email})` : name;
    const badge = document.createElement('span');
    badge.className = 'tag warn';
    badge.textContent = 'New contact';
    const rm = document.createElement('button');
    rm.type = 'button';
    rm.className = 'plain';
    rm.setAttribute('data-picker-unstage', '1');
    rm.setAttribute('aria-label', `Remove staged contact ${name}`);
    rm.textContent = '×';
    row.appendChild(lbl);
    row.appendChild(badge);
    row.appendChild(rm);
    const fields = [
      ['staged_contact_name', name],
      ['staged_contact_email', email],
      ['staged_contact_phone', phone],
      ['staged_contact_notes', notes],
    ];
    for (const [fn, fv] of fields) {
      const h = document.createElement('input');
      h.type = 'hidden';
      h.name = fn;
      h.value = fv;
      row.appendChild(h);
    }
    staged.appendChild(row);
    staged.classList.remove('hidden');
    const inline = picker.querySelector('[data-picker-create-inline]');
    if (inline) {
      inline.classList.add('hidden');
      inline.querySelectorAll('input').forEach((i) => { i.value = ''; });
    }
    const search = picker.querySelector('[data-picker-search]');
    if (search) {
      search.value = '';
      search.dispatchEvent(new Event('input', { bubbles: true }));
      if (typeof search.focus === 'function') search.focus({ preventScroll: true });
    }
    return true;
  }

  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      document.querySelectorAll('[data-participant-picker][open]').forEach((d) => {
        clearPickerStaged(d);
        d.open = false;
      });
      return;
    }
    if (e.key !== 'Enter') return;
    const target = e.target;
    if (shouldSuppressEnterKey(target)) {
      e.preventDefault();
      return;
    }
    if (target?.closest?.('[data-picker-create-inline]')) {
      e.preventDefault();
      stagePickerContact(target.closest('[data-participant-picker]'));
      return;
    }
    const nameAttr = target?.getAttribute?.('name') || '';
    if (nameAttr.startsWith('inline_contact_')) {
      e.preventDefault();
      const picker = target.closest?.('[data-participant-picker]');
      const form = target.form;
      const nameInput = picker?.querySelector('input[name="inline_contact_name"]');
      const createBtn = picker?.querySelector('button[value="create_inline_contact"]');
      if (nameInput && nameInput.value.trim() && form && createBtn && typeof form.requestSubmit === 'function') {
        form.requestSubmit(createBtn);
      } else if (nameInput && typeof nameInput.focus === 'function') {
        nameInput.focus();
      }
    }
  });

  document.addEventListener('change', (e) => {
    const sel = e.target;
    if (!sel || !sel.hasAttribute?.('data-auto-submit')) return;
    const actionVal = sel.getAttribute('data-auto-submit');
    const form = sel.form;
    if (!form || !actionVal) return;
    const btn = form.querySelector(`button[name="submit_action"][value="${actionVal}"]`);
    if (btn && typeof form.requestSubmit === 'function') {
      form.requestSubmit(btn);
    }
  });

  document.addEventListener('input', (e) => {
    const inp = e.target;
    if (!inp) return;
    if (inp.hasAttribute?.('data-picker-search')) {
      const picker = inp.closest?.('[data-participant-picker]');
      if (!picker) return;
      const q = String(inp.value || '').trim();
      const expanded = picker.dataset.pickerExpanded === '1';
      let visible = 0;
      picker.querySelectorAll('[data-picker-item]').forEach((el) => {
        const isOverflow = el.hasAttribute('data-picker-overflow');
        const match = matchPickerItem(el.getAttribute('data-picker-item'), q);
        const show = q !== '' ? match : (!isOverflow || expanded);
        el.classList.toggle('hidden', !show);
        if (show) visible++;
      });
      const showAllBtn = picker.querySelector('[data-picker-show-all]');
      if (showAllBtn) showAllBtn.classList.toggle('hidden', q !== '' || expanded);
      const empty = picker.querySelector('[data-picker-empty]');
      if (empty) empty.classList.toggle('hidden', visible > 0);
      const createLabel = picker.querySelector('[data-picker-create-label]');
      if (createLabel) {
        createLabel.textContent = q ? `+ Create new contact "${q}"` : '+ Create new contact';
      }
      return;
    }
    if (!inp.hasAttribute?.('data-filter-list')) return;
    const list = document.getElementById(inp.getAttribute('data-filter-list'));
    if (!list) return;
    const q = String(inp.value || '').trim().toLowerCase();
    list.querySelectorAll('[data-filter-item]').forEach((el) => {
      const txt = String(el.getAttribute('data-filter-item') || '').toLowerCase();
      el.classList.toggle('hidden', q !== '' && !txt.includes(q));
    });
  });

  document.addEventListener('click', (e) => {
    const closeBtn = e.target.closest?.('[data-picker-close]');
    if (closeBtn) {
      const picker = closeBtn.closest?.('[data-participant-picker]');
      if (picker) {
        clearPickerStaged(picker);
        picker.open = false;
      }
      return;
    }
    const showAllBtn = e.target.closest?.('[data-picker-show-all]');
    if (showAllBtn) {
      const picker = showAllBtn.closest?.('[data-participant-picker]');
      if (picker) {
        picker.dataset.pickerExpanded = '1';
        picker.querySelectorAll('[data-picker-overflow]').forEach((el) => el.classList.remove('hidden'));
        showAllBtn.classList.add('hidden');
      }
      return;
    }
    const createRow = e.target.closest?.('[data-picker-create-row]');
    if (createRow) {
      const picker = createRow.closest?.('[data-participant-picker]');
      const inline = picker?.querySelector('[data-picker-create-inline]');
      const search = picker?.querySelector('[data-picker-search]');
      const nameEl = picker?.querySelector('[data-picker-draft-name]');
      if (inline) inline.classList.remove('hidden');
      if (nameEl) {
        if (!nameEl.value.trim() && search && search.value.trim()) {
          nameEl.value = search.value.trim();
        }
        if (typeof nameEl.focus === 'function') nameEl.focus();
      }
      return;
    }
    const createCancel = e.target.closest?.('[data-picker-create-cancel]');
    if (createCancel) {
      const inline = createCancel.closest?.('[data-picker-create-inline]');
      if (inline) {
        inline.classList.add('hidden');
        inline.querySelectorAll('input').forEach((i) => { i.value = ''; });
      }
      return;
    }
    const stageBtn = e.target.closest?.('[data-picker-stage-btn]');
    if (stageBtn) {
      stagePickerContact(stageBtn.closest?.('[data-participant-picker]'));
      return;
    }
    const unstageBtn = e.target.closest?.('[data-picker-unstage]');
    if (unstageBtn) {
      const staged = unstageBtn.closest?.('[data-picker-staged]');
      const row = unstageBtn.closest?.('[data-picker-staged-row]');
      if (row) row.remove();
      if (staged && staged.children.length === 0) staged.classList.add('hidden');
      return;
    }
    const presetBtn = e.target.closest?.('[data-payer-preset-amount]');
    if (presetBtn) {
      const modal = presetBtn.closest?.('[data-payer-modal]');
      const input = modal?.querySelector('[data-payer-amount-input]');
      applyPayerPreset(input, presetBtn.getAttribute('data-payer-preset-amount'));
      return;
    }
    const copyBtn = e.target.closest?.('button[data-copy-text]');
    if (copyBtn) {
      const text = getCopyButtonText(copyBtn);
      if (!text) return;
      const origLabel = copyBtn.getAttribute('data-copy-label') || copyBtn.textContent;
      copyBtn.setAttribute('data-copy-label', origLabel);
      const showCopied = (label) => {
        copyBtn.textContent = label;
        copyBtn.setAttribute('aria-live', 'polite');
        window.setTimeout(() => { copyBtn.textContent = origLabel; }, 1800);
      };
      if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
        navigator.clipboard.writeText(text).then(
          () => showCopied('Copied!'),
          () => showCopied('Copy failed — open prompt text'),
        );
      } else {
        showCopied('Open prompt text below to copy');
      }
      return;
    }
    const link = e.target.closest?.('a[data-fragment]');
    if (!link) return;
    if (
      !shouldInterceptLink(link.href, window.location.origin, {
        metaKey: e.metaKey,
        ctrlKey: e.ctrlKey,
        shiftKey: e.shiftKey,
        altKey: e.altKey,
        button: e.button,
        target: link.target,
        hasDownload: link.hasAttribute('download'),
      })
    ) {
      return;
    }
    e.preventDefault();
    loadFragment(link.href, { push: true });
  });

  document.addEventListener('submit', (e) => {
    const form = e.target;
    if (!(form instanceof HTMLFormElement) || !form.hasAttribute('data-fragment')) return;
    const method = (form.method || 'GET').toUpperCase();
    const action = form.getAttribute('action') || window.location.href;
    if (method === 'GET') {
      e.preventDefault();
      const fd = new FormData(form);
      if (e.submitter && e.submitter.name) {
        fd.append(e.submitter.name, e.submitter.value);
      }
      const url = buildFormURL(action, window.location.origin, [...fd.entries()]);
      loadFragment(url, { push: true });
      return;
    }
    if (method === 'POST') {
      e.preventDefault();
      const fd = new FormData(form);
      if (e.submitter && e.submitter.name) {
        fd.append(e.submitter.name, e.submitter.value);
      }
      loadFragment(action, { method: 'POST', body: fd, push: true });
    }
  });

  window.addEventListener('popstate', () => {
    loadFragment(window.location.href, { push: false });
  });

  if (typeof BroadcastChannel === 'function') {
    try {
      const ch = new BroadcastChannel('records_auth');
      ch.addEventListener('message', (e) => {
        if (e.data?.type === 'session_changed') {
          window.location.reload();
        }
      });
    } catch { /* ignore */ }
  }
  // Non-intrusive authenticated SSE invalidation hints (never auto-reloads or overwrites forms).
  const liveBanner = document.getElementById('live-update-banner');
  const liveRefreshBtn = document.getElementById('live-update-refresh');
  if (liveBanner && typeof EventSource === 'function') {
    if (liveRefreshBtn) {
      liveRefreshBtn.addEventListener('click', () => {
        liveBanner.classList.add('hidden');
        loadFragment(window.location.href, { push: false });
      });
    }
    try {
      const es = new EventSource('/api/v1/events');
      es.addEventListener('hint', (evt) => {
        try {
          const data = JSON.parse(evt.data || '{}');
          if (shouldShowLiveBanner(data, window.location.pathname)) {
            liveBanner.classList.remove('hidden');
          }
        } catch { /* ignore malformed hint */ }
      });
    } catch { /* ignore unsupported SSE */ }
  }
  function initMultiFileCapture() {
    document.querySelectorAll('[data-capture-form]').forEach((form) => {
      if (form.dataset.captureBound === '1') return;
      form.dataset.captureBound = '1';
      const fileInput = form.querySelector('[data-capture-files]');
      const workbench = form.querySelector('[data-capture-workbench]');
      const modeSel = form.querySelector('[data-capture-mode]');
      const cardsEl = form.querySelector('[data-capture-cards]');
      const newDrop = form.querySelector('[data-capture-new-drop]');
      const groupsInput = form.querySelector('[data-capture-groups-input]');
      const summaryEl = form.querySelector('[data-capture-summary]');
      const submitBtn = form.querySelector('[data-capture-submit]');
      if (!fileInput || !workbench || !modeSel || !cardsEl || !groupsInput) return;

      let files = [];
      let groups = [];
      let objectURLs = [];
      let dragState = null;

      function revokeURLs() {
        for (const u of objectURLs) {
          try { URL.revokeObjectURL(u); } catch { /* ignore */ }
        }
        objectURLs = [];
      }

      function syncHidden() {
        groupsInput.value = files.length >= 2 ? JSON.stringify(groups) : '';
        if (summaryEl) {
          summaryEl.textContent = `Creating ${groups.length} record(s) from ${files.length} file(s)`;
        }
        if (submitBtn) {
          submitBtn.textContent = files.length >= 2 ? `Capture ${groups.length} record(s)` : 'Capture';
        }
      }

      function renderCards() {
        cardsEl.innerHTML = '';
        if (files.length < 2) {
          workbench.classList.add('hidden');
          syncHidden();
          return;
        }
        workbench.classList.remove('hidden');
        syncHidden();
        groups.forEach((fileIndices, gIdx) => {
          const card = document.createElement('div');
          card.className = 'card pad stack';
          card.style.gap = '6px';
          card.setAttribute('data-capture-card', String(gIdx));
          card.addEventListener('dragover', (ev) => ev.preventDefault());
          card.addEventListener('drop', (ev) => {
            ev.preventDefault();
            if (!dragState || dragState.fromGroup === gIdx) return;
            modeSel.value = 'manual';
            groups = moveFileBetweenGroups(groups, dragState.fromGroup, dragState.fromIdx, gIdx);
            dragState = null;
            renderCards();
          });

          const head = document.createElement('div');
          head.className = 'row wrap';
          head.style.justifyContent = 'space-between';
          const title = document.createElement('strong');
          title.textContent = `Record ${gIdx + 1} (${fileIndices.length} file${fileIndices.length === 1 ? '' : 's'})`;
          head.appendChild(title);
          card.appendChild(head);

          fileIndices.forEach((fIdx, pos) => {
            const f = files[fIdx];
            const row = document.createElement('div');
            row.className = 'row wrap';
            row.style.cssText = 'gap:8px;align-items:center;padding:4px 6px;border:1px solid var(--line);border-radius:5px;background:var(--pane)';
            row.draggable = true;
            row.addEventListener('dragstart', () => { dragState = { fromGroup: gIdx, fromIdx: pos }; });
            row.addEventListener('dragend', () => { dragState = null; });

            if (f && f.type && f.type.startsWith('image/') && typeof URL?.createObjectURL === 'function') {
              const img = document.createElement('img');
              const u = URL.createObjectURL(f);
              objectURLs.push(u);
              img.src = u;
              img.alt = f.name;
              img.style.cssText = 'width:40px;height:40px;object-fit:cover;border-radius:4px';
              row.appendChild(img);
            } else {
              const badge = document.createElement('span');
              badge.className = 'tag';
              badge.textContent = f?.type?.includes('pdf') ? 'PDF' : 'FILE';
              row.appendChild(badge);
            }

            const nameSpan = document.createElement('span');
            nameSpan.style.flex = '1';
            nameSpan.textContent = `Page ${pos + 1}: ${f?.name || 'file'}`;
            row.appendChild(nameSpan);

            const mkBtn = (label, aria, onClick) => {
              const b = document.createElement('button');
              b.type = 'button';
              b.className = 'btn';
              b.style.cssText = 'padding:2px 6px;font-size:12px';
              b.textContent = label;
              b.setAttribute('aria-label', aria);
              b.addEventListener('click', onClick);
              return b;
            };
            if (pos > 0) {
              row.appendChild(mkBtn('↑', `Move ${f?.name} up`, () => {
                groups = reorderFileInGroup(groups, gIdx, pos, -1);
                renderCards();
              }));
            }
            if (pos < fileIndices.length - 1) {
              row.appendChild(mkBtn('↓', `Move ${f?.name} down`, () => {
                groups = reorderFileInGroup(groups, gIdx, pos, 1);
                renderCards();
              }));
            }
            if (groups.length > 1) {
              const nextG = (gIdx + 1) % groups.length;
              row.appendChild(mkBtn(`→ R${nextG + 1}`, `Move ${f?.name} to Record ${nextG + 1}`, () => {
                modeSel.value = 'manual';
                groups = moveFileBetweenGroups(groups, gIdx, pos, nextG);
                renderCards();
              }));
            }
            if (fileIndices.length > 1) {
              row.appendChild(mkBtn('Split', `Split ${f?.name} into new record card`, () => {
                modeSel.value = 'manual';
                groups = moveFileBetweenGroups(groups, gIdx, pos, -1);
                renderCards();
              }));
            }
            card.appendChild(row);
          });
          cardsEl.appendChild(card);
        });
      }

      if (newDrop) {
        newDrop.addEventListener('dragover', (ev) => ev.preventDefault());
        newDrop.addEventListener('drop', (ev) => {
          ev.preventDefault();
          if (!dragState) return;
          modeSel.value = 'manual';
          groups = moveFileBetweenGroups(groups, dragState.fromGroup, dragState.fromIdx, -1);
          dragState = null;
          renderCards();
        });
      }

      fileInput.addEventListener('change', () => {
        revokeURLs();
        files = Array.from(fileInput.files || []);
        const m = modeSel.value === 'single' ? 'single' : 'individual';
        groups = buildInitialFileGroups(files.length, m);
        renderCards();
      });

      modeSel.addEventListener('change', () => {
        if (modeSel.value === 'manual') return;
        groups = buildInitialFileGroups(files.length, modeSel.value);
        renderCards();
      });
    });
  }

  initEvidenceViewer();
  initParticipantPickers();
  initMultiFileCapture();
}

initFragmentEnhancement();
