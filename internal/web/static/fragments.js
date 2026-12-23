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

  document.addEventListener('input', (e) => {
    const inp = e.target;
    if (!inp || !inp.hasAttribute?.('data-filter-list')) return;
    const list = document.getElementById(inp.getAttribute('data-filter-list'));
    if (!list) return;
    const q = String(inp.value || '').trim().toLowerCase();
    list.querySelectorAll('[data-filter-item]').forEach((el) => {
      const txt = String(el.getAttribute('data-filter-item') || '').toLowerCase();
      el.classList.toggle('hidden', q !== '' && !txt.includes(q));
    });
  });

  document.addEventListener('click', (e) => {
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
  initEvidenceViewer();
}

initFragmentEnhancement();
