import { api, setCSRF, APIError } from './api.js';
import {
  esc,
  formatMinor,
  minorToInput,
  inputToMinor,
  buildGroupTreeRows,
  buildPartyOptions,
  buildGroupShorthandMembers,
  buildSplitParticipants,
  addSplitParticipants,
  removeSplitParticipant,
  upsertAllocationList,
  deriveReviewActions,
  buildAIQueueRequest,
  buildConnectionDiagnostics,
  renderPermissionFields,
  renderRedirectURIRows,
  authMethodLabel,
  credentialBoundaryText,
  isCSRFError,
  classifySessionTransition,
  shouldReloadOnSessionTransition,
  renderValidationCard,
  parseDeepLink,
  renderAttachEvidenceBanner,
} from './helpers.js';

const $ = (s) => document.querySelector(s);

const state = {
  auth: null,
  context: { groups: [], contacts: [], vendors: [], notes: [], rules: [] },
  page: 'inbox', // home | inbox | records | inventory | uncat | group | detail | upload | contacts | vendors | rules | connections | settings
  pendingDeepLink: parseDeepLink(window.location.search),
  attachMode: false,
  showSplitPicker: false,
  scopeView: 'all', // all | uncategorized | group
  subTab: 'Inbox', // Inbox | Records | Inventory | Balances & payments | Rules & notes
  groupId: '',
  queueFilter: 'all_active',
  searchQuery: '',
  typeFilter: 'all',
  splitFilter: 'all',
  casesResult: { items: [], counts: {} },
  assets: [],
  ledger: null,
  tokens: [],
  oauthClients: [],
  oauthGrants: [],
  permissions: { stories: [], agent_scopes: [], oauth_scopes: [] },
  users: [],
  activeCase: null,
  activeHistory: [],
  activeRevisions: [],
  fileIndex: 0,
  draftFacts: null,
  draftComment: '',
  conflictNotice: '',
  allocScope: 'per_line', // per_line | whole
  editingOAuthClient: null,
  textPreviewCache: {},
};

let toastTimer;
function toast(msg) {
  const el = $('#toast');
  if (!el) return;
  el.textContent = msg;
  el.classList.remove('hidden');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.add('hidden'), 3600);
}

const authChannel = typeof BroadcastChannel === 'function' ? new BroadcastChannel('records_auth') : null;
let sessionSyncInFlight = null;

function notifySessionChanged() {
  try {
    authChannel?.postMessage({ type: 'session_changed' });
  } catch {
    // Ignore BroadcastChannel errors in restricted contexts.
  }
}

async function syncSessionState(silent = true) {
  if (sessionSyncInFlight) return sessionSyncInFlight;
  sessionSyncInFlight = (async () => {
    const prevAuth = state.auth;
    const st = await api.authStatus();
    const transition = classifySessionTransition(prevAuth, st);
    if (shouldReloadOnSessionTransition(transition)) {
      // Reload to discard all prior account-specific state, dialogs, and pending operations.
      setCSRF('');
      clearOpenDialogs();
      window.location.reload();
      return transition;
    }
    state.auth = st;
    setCSRF(st.csrf_token || '');
    if (transition === 'logged_in') {
      state.context = await api.getContext();
      await loadCurrentViewData();
      render();
    }
    return transition;
  })().finally(() => {
    sessionSyncInFlight = null;
  });
  return sessionSyncInFlight;
}

function handleErr(err) {
  if (err instanceof APIError) {
    if (err.status === 401) {
      if (state.auth?.authenticated) {
        setCSRF('');
        clearOpenDialogs();
        window.location.reload();
      } else toast(err.message);
      return;
    }
    if (isCSRFError(err)) {
      // Never replay the unsafe mutation silently; refresh CSRF/session state and preserve form inputs.
      syncSessionState(false)
        .then((transition) => {
          if (transition === 'same') {
            toast('Your session was refreshed in another tab. Please submit your action again.');
          }
        })
        .catch(() => {
          toast('Session refresh failed. Please reload and try again.');
        });
      return;
    }
    if (err.status === 409 && err.code === 'revision_conflict') {
      state.conflictNotice = `Revision conflict: another edit was saved (${err.details?.current_revision_id || 'newer revision'}). Reload latest revision before saving.`;
      render();
    }
    toast(err.message);
    return;
  }
  toast(err?.message || 'Unexpected error');
}

async function refreshAuthAndContext() {
  const st = await api.authStatus();
  state.auth = st;
  setCSRF(st.csrf_token || '');
  if (st.authenticated) {
    state.context = await api.getContext();
  }
}

async function loadCurrentViewData() {
  if (!state.auth?.authenticated) return;
  if (state.page === 'home') {
    state.casesResult = await api.listCases({ view: 'all', limit: 30 });
    state.assets = (await api.listAssets({ view: 'all' })).items || [];
  } else if (state.page === 'inbox') {
    state.casesResult = await api.listCases({ view: 'all', queue: state.queueFilter, q: state.searchQuery });
  } else if (state.page === 'records') {
    state.casesResult = await api.listCases({
      view: 'all',
      approval_state: 'filed',
      document_kind: ['receipt', 'invoice', 'document', 'message'].includes(state.typeFilter) ? state.typeFilter : '',
      split: state.splitFilter === 'split' ? 'true' : state.splitFilter === 'unsplit' ? 'false' : '',
      warranty: state.typeFilter === 'warranty' ? 'true' : '',
      q: state.searchQuery,
    });
  } else if (state.page === 'inventory') {
    state.assets = (await api.listAssets({ view: 'all', q: state.searchQuery })).items || [];
  } else if (state.page === 'uncat') {
    if (state.subTab === 'Inbox') {
      state.casesResult = await api.listCases({ view: 'uncategorized', queue: state.queueFilter, q: state.searchQuery });
    } else if (state.subTab === 'Records') {
      state.casesResult = await api.listCases({ view: 'uncategorized', approval_state: 'filed', q: state.searchQuery });
    } else if (state.subTab === 'Inventory') {
      state.assets = (await api.listAssets({ view: 'uncategorized', q: state.searchQuery })).items || [];
    }
  } else if (state.page === 'group' && state.groupId) {
    if (state.subTab === 'Inbox') {
      state.casesResult = await api.listCases({ view: 'group', group_id: state.groupId, queue: state.queueFilter, q: state.searchQuery });
    } else if (state.subTab === 'Records') {
      state.casesResult = await api.listCases({ view: 'group', group_id: state.groupId, approval_state: 'filed', q: state.searchQuery });
    } else if (state.subTab === 'Inventory') {
      state.assets = (await api.listAssets({ view: 'group', group_id: state.groupId, q: state.searchQuery })).items || [];
    } else if (state.subTab === 'Balances & payments') {
      state.ledger = await api.getLedger(state.groupId);
    }
  } else if (state.page === 'connections') {
    const [tRes, cRes, gRes, pRes] = await Promise.all([
      api.listTokens(),
      api.listOAuthClients(),
      api.listOAuthGrants(),
      api.listPermissions(),
    ]);
    state.tokens = tRes.items || [];
    state.oauthClients = cRes.items || [];
    state.oauthGrants = gRes.items || [];
    state.permissions = pRes || { stories: [], agent_scopes: [], oauth_scopes: [] };
  } else if (state.page === 'settings') {
    if (state.auth.actor?.is_admin) {
      const uRes = await api.listUsers();
      state.users = uRes.items || [];
    }
  }
}

async function openCase(id, opts = {}) {
  try {
    const [c, hist, revs] = await Promise.all([api.getCase(id), api.getHistory(id), api.getRevisions(id)]);
    state.activeCase = c;
    state.activeHistory = hist.items || [];
    state.activeRevisions = revs.items || [];
    state.attachMode = Boolean(opts.attachMode);
    state.showSplitPicker = false;
    state.fileIndex = 0;
    state.draftComment = '';
    state.conflictNotice = '';
    state.draftFacts = structuredClone(c.facts);
    if ((state.draftFacts.allocations || []).length > 0 || !(state.draftFacts.lines || []).length) {
      state.allocScope = 'whole';
    } else {
      state.allocScope = 'per_line';
    }
    state.page = 'detail';
    render();
    preloadTextPreview();
    return true;
  } catch (err) {
    if (!opts.silentError) handleErr(err);
    return false;
  }
}

async function resolvePendingDeepLink() {
  const dl = state.pendingDeepLink;
  if (!dl?.caseId) return false;
  state.pendingDeepLink = null;
  const ok = await openCase(dl.caseId, { attachMode: dl.attachMode, silentError: true });
  if (!ok) {
    if (window.location.search) {
      window.history.replaceState({}, '', window.location.pathname);
    }
    await navigate('inbox');
    toast('That record is unavailable or you do not have access to it.');
  }
  return true;
}

async function preloadTextPreview() {
  const c = state.activeCase;
  if (!c || !c.attachments?.length) return;
  const att = c.attachments[state.fileIndex] || c.attachments[0];
  if (!att) return;
  if ((att.mime_type.startsWith('text/') || att.mime_type === 'message/rfc822' || att.mime_type === 'application/json') && !state.textPreviewCache[att.id]) {
    try {
      const resp = await fetch(`/api/v1/cases/${encodeURIComponent(c.id)}/attachments/${encodeURIComponent(att.id)}/content`, { credentials: 'same-origin' });
      if (resp.ok) {
        state.textPreviewCache[att.id] = await resp.text();
        render();
      }
    } catch { /* ignore */ }
  }
}

function partyOptionsForCase(c) {
  return buildPartyOptions(c, state.auth?.actor, state.context);
}

function renderAuthScreen() {
  const isBoot = state.auth?.needs_bootstrap;
  return `
    <div class="auth-wrap">
      <div class="card pad stack auth-card">
        <div class="brand" style="padding:0">Records<small>${isBoot ? 'Initial installation setup' : 'Sign in to continue'}</small></div>
        <form id="authForm" class="stack">
          ${isBoot ? `<label class="field">Display name<input name="display_name" required placeholder="Alex"></label>` : ''}
          <label class="field">Email<input name="email" type="email" required placeholder="you@example.com"></label>
          <label class="field">Password<input name="password" type="password" required minlength="8"></label>
          <button type="submit" class="primary">${isBoot ? 'Create admin account & initialize' : 'Sign in'}</button>
        </form>
        <footer class="version-footer">Records ${esc(state.auth.version)}</footer>
      </div>
    </div>
  `;
}

function renderSidebar() {
  const groups = state.context.groups || [];
  const personal = groups.filter((g) => g.is_personal);
  const shared = groups.filter((g) => !g.is_personal);
  const tree = [...personal.map((g) => ({ group: g, depth: 0 })), ...buildGroupTreeRows(shared, null, 0)];
  const activeCount = state.casesResult?.counts?.all_active ?? '';

  return `
    <aside>
      <div class="brand">Records<small>${esc(state.auth.actor?.display_name || '')}</small></div>
      <div class="nav">
        <label>Workspace</label>
        <button data-nav="home" class="${state.page === 'home' ? 'active' : ''}">Overview</button>
        <button data-nav="inbox" class="${state.page === 'inbox' ? 'active' : ''}">All Inbox ${activeCount !== '' ? `<span class="count">${activeCount}</span>` : ''}</button>
        <button data-nav="records" class="${state.page === 'records' ? 'active' : ''}">All Records</button>
        <button data-nav="inventory" class="${state.page === 'inventory' ? 'active' : ''}">All Inventory</button>
        <button data-nav="uncat" class="${state.page === 'uncat' ? 'active' : ''}">Uncategorized</button>
      </div>
      <div class="nav">
        <label>Groups</label>
        ${tree.map(({ group, depth }) => `
          <button data-group="${group.id}" class="${depth > 0 ? `d${Math.min(depth, 3)}` : ''} ${state.page === 'group' && state.groupId === group.id ? 'active' : ''}">
            ${depth > 0 ? '└ ' : '◉ '}${esc(group.display_name)}
          </button>
        `).join('')}
      </div>
      <div class="nav">
        <label>Management</label>
        <button data-nav="contacts" class="${state.page === 'contacts' ? 'active' : ''}">Contacts</button>
        <button data-nav="vendors" class="${state.page === 'vendors' ? 'active' : ''}">Vendors & locations</button>
        <button data-nav="rules" class="${state.page === 'rules' ? 'active' : ''}">Rules & notes</button>
        <button data-nav="connections" class="${state.page === 'connections' ? 'active' : ''}">AI Connections &amp; MCP</button>
        <button data-nav="settings" class="${state.page === 'settings' ? 'active' : ''}">Settings</button>
      </div>
      <div class="foot">
        <button id="logoutBtn" style="width:100%">Sign out</button>
      </div>
    </aside>
  `;
}

function renderCaseTable(items) {
  return `
    <div class="card table">
      <table>
        <thead>
          <tr><th>Record</th><th>Date</th><th>Scope</th><th>Queues / State</th><th class="num">Total</th><th></th></tr>
        </thead>
        <tbody>
          ${items.length ? items.map((c) => {
            const title = c.facts?.vendor_name || c.capture_note || 'Untitled capture';
            const sub = [c.facts?.vendor_location_name, c.facts?.document_kind, `${(c.attachments || []).length} files`, c.facts?.split_enabled ? 'Split' : ''].filter(Boolean).join(' · ');
            const qTags = (c.queue_memberships || []).map((q) => `<span class="tag ${q}">${esc(q.replace('_', ' '))}</span>`).join(' ');
            const stTag = `<span class="tag ${esc(c.approval_state)}">${esc(c.approval_state.replaceAll('_', ' '))}</span>`;
            return `
              <tr>
                <td><strong>${esc(title)}</strong><small>${esc(sub)}</small></td>
                <td>${esc(c.facts?.record_date || c.created_at?.slice(0, 10) || '')}</td>
                <td>${esc(c.scope_display_name)}</td>
                <td>${stTag} ${qTags}</td>
                <td class="num">${formatMinor(c.facts?.total_minor, c.facts?.currency || 'AUD')}</td>
                <td><button data-open-case="${c.id}">Open →</button></td>
              </tr>
            `;
          }).join('') : `<tr><td colspan="6" class="empty">No matching cases.</td></tr>`}
        </tbody>
      </table>
    </div>
  `;
}

function renderQueueTabs(counts = {}) {
  const tabs = [
    ['all_active', `All active (${counts.all_active ?? 0})`],
    ['human_triage', `Human triage (${counts.human_triage ?? 0})`],
    ['human_review', `Human review (${counts.human_review ?? 0})`],
    ['ai_processing', `AI processing (${counts.ai_processing ?? 0})`],
    ['needs_information', `Needs info (${counts.needs_information ?? 0})`],
    ['history', `History (${counts.history ?? 0})`],
  ];
  return `
    <div class="tabs">
      ${tabs.map(([id, label]) => `<button data-qfilter="${id}" class="${state.queueFilter === id ? 'active' : ''}">${label}</button>`).join('')}
    </div>
  `;
}

function renderHome() {
  const items = state.casesResult?.items || [];
  const counts = state.casesResult?.counts || {};
  return `
    <div class="heading"><div><h1>Overview</h1><p>Accessible records, queues, and tracked assets.</p></div></div>
    <div class="grid">
      <div class="card pad"><small>Human review</small><div class="stat">${counts.human_review ?? 0}</div><button data-nav="inbox">Open inbox</button></div>
      <div class="card pad"><small>AI processing</small><div class="stat">${counts.ai_processing ?? 0}</div><small>Eligible queued/leased work</small></div>
      <div class="card pad"><small>Needs information</small><div class="stat">${counts.needs_information ?? 0}</div><small>Awaiting details</small></div>
      <div class="card pad"><small>Tracked assets</small><div class="stat">${state.assets.length}</div><button data-nav="inventory">Open inventory</button></div>
    </div>
    <div class="row" style="margin-bottom:10px"><h2>Recent cases</h2><button data-nav="records">View filed records</button></div>
    ${renderCaseTable(items.slice(0, 8))}
  `;
}

function renderInbox(titleText, subtitleText) {
  const items = state.casesResult?.items || [];
  const counts = state.casesResult?.counts || {};
  return `
    <div class="heading">
      <div><h1>${esc(titleText)}</h1><p>${esc(subtitleText)}</p></div>
      <button id="quickReviewBtn" class="primary">Start quick review</button>
    </div>
    ${renderQueueTabs(counts)}
    <div class="filters">
      <input id="searchBox" placeholder="Search merchant, branch, reference, label, or note" value="${esc(state.searchQuery)}">
    </div>
    ${renderCaseTable(items)}
  `;
}

function renderRecords(titleText, subtitleText) {
  const items = state.casesResult?.items || [];
  return `
    <div class="heading"><div><h1>${esc(titleText)}</h1><p>${esc(subtitleText)}</p></div></div>
    <div class="filters">
      <input id="searchBox" placeholder="Search merchant, branch, reference, or labels" value="${esc(state.searchQuery)}">
      <select id="typeFilter">
        <option value="all" ${state.typeFilter === 'all' ? 'selected' : ''}>All kinds</option>
        <option value="receipt" ${state.typeFilter === 'receipt' ? 'selected' : ''}>Receipts</option>
        <option value="invoice" ${state.typeFilter === 'invoice' ? 'selected' : ''}>Invoices</option>
        <option value="document" ${state.typeFilter === 'document' ? 'selected' : ''}>Documents</option>
        <option value="warranty" ${state.typeFilter === 'warranty' ? 'selected' : ''}>Warranty / assets</option>
      </select>
      <select id="splitFilter">
        <option value="all" ${state.splitFilter === 'all' ? 'selected' : ''}>Split & unsplit</option>
        <option value="split" ${state.splitFilter === 'split' ? 'selected' : ''}>Split only</option>
        <option value="unsplit" ${state.splitFilter === 'unsplit' ? 'selected' : ''}>Unsplit only</option>
      </select>
    </div>
    ${renderCaseTable(items)}
  `;
}

function renderAssetList(assets) {
  if (!assets.length) {
    return `<div class="card empty">No tracked assets in this scope. Promote a purchase line during review or add a standalone asset.</div>`;
  }
  return `
    <div class="card">
      ${assets.map((a) => `
        <div class="asset">
          <div class="asset-icon">▣</div>
          <div>
            <h3>${esc(a.name)} ${a.quantity && a.quantity !== '1' ? `<small>(×${esc(a.quantity)})</small>` : ''}</h3>
            <small>${esc([a.model, a.serial ? `SN: ${a.serial}` : '', a.vendor_name, a.vendor_location_name, `Scope: ${a.scope_display_name}`, `Owner: ${a.owner?.label || a.owner?.kind}`].filter(Boolean).join(' · '))}</small>
            <p>${a.warranty_until ? `Warranty until ${esc(a.warranty_until)}` : 'No warranty expiration recorded'} ${a.warranty_notes ? `<small>· ${esc(a.warranty_notes)}</small>` : ''}</p>
          </div>
          ${a.case_id ? `<button data-open-case="${a.case_id}">Evidence →</button>` : `<span class="tag">Standalone</span>`}
        </div>
      `).join('')}
    </div>
  `;
}

function renderInventory(titleText, subtitleText, scopeKind = 'uncategorized', groupId = '') {
  return `
    <div class="heading">
      <div><h1>${esc(titleText)}</h1><p>${esc(subtitleText)}</p></div>
      <button id="toggleStandaloneAsset" class="primary">+ Add standalone asset</button>
    </div>
    <div id="standaloneAssetForm" class="card pad stack hidden" style="margin-bottom:14px">
      <h3>New standalone inventory item</h3>
      <div class="fields">
        <label class="field">Item name<input id="saName" placeholder="e.g. Cordless drill"></label>
        <label class="field">Owner<select id="saOwner">
          <option value="member:${esc(state.auth.actor?.account_id)}">${esc(state.auth.actor?.display_name)} (You)</option>
          ${(state.context.contacts || []).map((c) => `<option value="contact:${c.id}">${esc(c.display_name)}</option>`).join('')}
          ${groupId ? `<option value="group:${groupId}">Group</option>` : ''}
          <option value="unknown:">Unknown</option>
        </select></label>
        <label class="field">Model<input id="saModel"></label>
        <label class="field">Serial<input id="saSerial"></label>
        <label class="field">Warranty until<input id="saWarranty" type="date"></label>
        <label class="field">Warranty notes<input id="saNotes"></label>
      </div>
      <div class="row"><button id="saveStandaloneAsset" class="primary" data-scope-kind="${scopeKind}" data-group-id="${groupId}">Save asset</button></div>
    </div>
    <div class="filters">
      <input id="searchBox" placeholder="Search asset, model, serial, vendor, branch, or owner" value="${esc(state.searchQuery)}">
    </div>
    ${renderAssetList(state.assets)}
  `;
}

function renderUncat() {
  const tabs = ['Inbox', 'Records', 'Inventory'];
  return `
    <div class="tabs">${tabs.map((t) => `<button data-subtab="${t}" class="${state.subTab === t ? 'active' : ''}">${t}</button>`).join('')}</div>
    ${state.subTab === 'Inbox' ? renderInbox('Uncategorized · Inbox', 'Private account-owned intake not filed into any group.') :
      state.subTab === 'Records' ? renderRecords('Uncategorized · Records', 'Filed private records outside groups.') :
      renderInventory('Uncategorized · Inventory', 'Private inventory items.', 'uncategorized', '')}
  `;
}

function renderGroup() {
  const g = (state.context.groups || []).find((x) => x.id === state.groupId);
  if (!g) return `<div class="empty">Group not found.</div>`;
  const tabs = ['Inbox', 'Records', 'Inventory', 'Balances & payments', 'Rules & notes'];
  const parent = g.parent_id ? (state.context.groups || []).find((x) => x.id === g.parent_id) : null;
  let body = '';
  if (state.subTab === 'Inbox') {
    body = renderInbox(`${g.display_name} · Inbox`, 'Group intake and review queue.');
  } else if (state.subTab === 'Records') {
    body = renderRecords(`${g.display_name} · Records`, 'Filed records scoped strictly to this group.');
  } else if (state.subTab === 'Inventory') {
    body = renderInventory(`${g.display_name} · Inventory`, 'Assets filed in this group (independent of legal owner).', 'group', g.id);
  } else if (state.subTab === 'Balances & payments') {
    const l = state.ledger;
    const members = (g.members || []).map((m) => ({ kind: m.party_kind, id: m.party_id, label: m.display_name }));
    body = `
      <div class="heading"><div><h1>${esc(g.display_name)} · Balances & payments</h1><p>Direct group ledger · per-currency · no parent/child propagation.</p></div></div>
      ${l?.unresolved_cases?.length ? `
        <div class="callout danger" style="margin-bottom:14px">
          <b>${l.unresolved_cases.length} unresolved discrepant split case(s) excluded from authoritative balance</b>
          <div style="margin-top:6px">
            ${l.unresolved_cases.map((u) => `<div><button class="plain" data-open-case="${u.case_id}">Open ${esc(u.vendor_name || u.case_id)} (${formatMinor(u.total_minor, u.currency)})</button></div>`).join('')}
          </div>
        </div>
      ` : ''}
      ${l?.note ? `<div class="callout warn" style="margin-bottom:14px">${esc(l.note)}</div>` : ''}
      <div class="grid">
        ${(l?.pairwise_summaries || []).map((p) => `
          <div class="card pad">
            <small>Direct settlement summary (${esc(p.currency)})</small>
            <div class="stat positive">${formatMinor(p.amount_minor, p.currency)}</div>
            <p>${esc(p.debtor.label)} owes ${esc(p.creditor.label)}</p>
          </div>
        `).join('')}
        ${(!l?.pairwise_summaries?.length && !l?.balances?.length) ? `<div class="card pad"><small>Status</small><div class="stat">Settled</div><p class="muted">No shared split balances yet.</p></div>` : ''}
      </div>
      ${l?.balances?.length ? `
        <div class="card table" style="margin-bottom:14px">
          <table>
            <thead><tr><th>Participant</th><th>Currency</th><th class="num">Contributed</th><th class="num">Allocated</th><th class="num">Repaid out</th><th class="num">Repaid in</th><th class="num">Net</th></tr></thead>
            <tbody>
              ${l.balances.map((b) => `
                <tr>
                  <td><strong>${esc(b.party.label)}</strong></td>
                  <td>${esc(b.currency)}</td>
                  <td class="num">${formatMinor(b.contributed_minor, b.currency)}</td>
                  <td class="num">${formatMinor(b.allocated_minor, b.currency)}</td>
                  <td class="num">${formatMinor(b.repaid_out_minor, b.currency)}</td>
                  <td class="num">${formatMinor(b.repaid_in_minor, b.currency)}</td>
                  <td class="num ${b.net_minor > 0 ? 'positive' : b.net_minor < 0 ? 'negative' : ''}"><strong>${formatMinor(b.net_minor, b.currency)}</strong></td>
                </tr>
              `).join('')}
            </tbody>
          </table>
        </div>
      ` : ''}
      <div class="card pad stack" style="margin-bottom:14px">
        <h3>Record repayment (separate event; never alters original funding)</h3>
        <div class="fields">
          <label class="field">From<select id="repFrom">${members.map((m) => `<option value="${m.kind}:${m.id}">${esc(m.label)}</option>`).join('')}</select></label>
          <label class="field">To<select id="repTo">${members.slice().reverse().map((m) => `<option value="${m.kind}:${m.id}">${esc(m.label)}</option>`).join('')}</select></label>
          <label class="field">Currency<input id="repCurrency" value="${esc(g.default_currency || 'AUD')}"></label>
          <label class="field">Amount<input id="repAmount" placeholder="6.70"></label>
          <label class="field">Reference<input id="repRef" placeholder="Bank transfer ref"></label>
          <label class="field">Note<input id="repNote" placeholder="Settled groceries"></label>
        </div>
        <div><button id="recordRepayBtn" class="primary">Record repayment</button></div>
      </div>
      <div class="card pad">
        <h3>Repayment history</h3>
        ${(l?.repayments || []).length ? l.repayments.map((r) => `
          <div class="rule"><strong>${esc(r.from.label)} → ${esc(r.to.label)} · ${formatMinor(r.amount_minor, r.currency)}</strong><small>${esc([r.repaid_at, r.reference, r.note].filter(Boolean).join(' · '))}</small></div>
        `).join('') : '<p class="muted" style="margin-top:8px">No repayments recorded yet.</p>'}
      </div>
    `;
  } else if (state.subTab === 'Rules & notes') {
    body = renderNotesAndRules(g.id, `${g.display_name} · Rules & notes`);
  }

  return `
    <div class="bread">Groups ${parent ? `/ ${esc(parent.display_name)} ` : ''}/ ${esc(g.display_name)} · <small>${(g.members || []).map((m) => esc(m.display_name)).join(', ')}</small></div>
    <div class="tabs">${tabs.map((t) => `<button data-subtab="${t}" class="${state.subTab === t ? 'active' : ''}">${t}</button>`).join('')}</div>
    ${body}
  `;
}

function renderUpload() {
  const groups = state.context.groups || [];
  return `
    <div class="heading"><div><h1>Capture documents</h1><p>Default intake is private Uncategorized unless you choose an authorized group.</p></div></div>
    <div class="card pad stack">
      <div class="drop" id="dropZone">
        <h3>Select one or more files</h3>
        <p class="muted" style="margin:6px 0">Images, PDFs, emails (.eml), CSV, or any document.</p>
        <input type="file" multiple id="uploadFiles">
      </div>
      <div class="fields">
        <label class="field">Destination scope
          <select id="uploadScope">
            <option value="uncategorized:">Uncategorized (Private)</option>
            ${groups.map((g) => `<option value="group:${g.id}">${esc(g.display_name)}${g.is_personal ? '' : ' (Shared/Group)'}</option>`).join('')}
          </select>
        </label>
        <label class="field">Processing mode
          <select id="uploadMode">
            <option value="normal">Normal (Human triage + AI eligible)</option>
            <option value="human_first">Human-first (Hold before releasing to AI)</option>
            <option value="human_only">Human-only (Never exposed to AI)</option>
          </select>
        </label>
        <label class="field full">
          <input type="checkbox" id="uploadSeparate" style="width:auto;display:inline;margin-right:6px">
          Create a separate case for each uploaded file (unchecked = group related files into one case)
        </label>
        <label class="field full">Capture note<textarea id="uploadNote" rows="3" placeholder="Optional context for human reviewer or external AI agent..."></textarea></label>
      </div>
      <div class="row"><button id="captureSubmitBtn" class="primary">Capture</button></div>
    </div>
  `;
}

function renderDetail() {
  const c = state.activeCase;
  const f = state.draftFacts;
  if (!c || !f) return `<div class="empty">No record selected.</div>`;

  const atts = c.attachments || [];
  const curAtt = atts[state.fileIndex] || atts[0];
  const partyOpts = partyOptionsForCase({ ...c, facts: f });
  const splitParticipants = buildSplitParticipants({ ...c, facts: f }, state.auth?.actor, state.context);
  const selectableParties = partyOpts.filter((p) => p.kind !== 'unknown' && p.id);
  const groups = state.context.groups || [];
  const unresolvedProposedContacts = (f.proposed_contacts || []).filter((pc) => !pc.resolved_contact_id && pc.display_name);
  const vendors = state.context.vendors || [];
  const cur = f.currency || 'AUD';

  let previewHTML = '<div class="empty">No attachments on this record.</div>';
  if (curAtt) {
    const contentURL = `/api/v1/cases/${encodeURIComponent(c.id)}/attachments/${encodeURIComponent(curAtt.id)}/content`;
    if (curAtt.mime_type.startsWith('image/')) {
      previewHTML = `<img src="${contentURL}" alt="${esc(curAtt.name)}">`;
    } else if (curAtt.mime_type === 'application/pdf') {
      previewHTML = `<iframe src="${contentURL}" title="${esc(curAtt.name)}"></iframe>`;
    } else if (curAtt.mime_type.startsWith('text/') || curAtt.mime_type === 'message/rfc822' || curAtt.mime_type === 'application/json') {
      previewHTML = `<pre>${esc(state.textPreviewCache[curAtt.id] || 'Loading text preview...')}</pre>`;
    } else {
      previewHTML = `<div class="card pad"><strong>No inline preview for ${esc(curAtt.mime_type)}</strong><p class="muted" style="margin-top:6px">Open or download original safely below.</p></div>`;
    }
  }

  const lines = f.lines || [];
  const funding = f.funding || [];
  const proposalsByLine = new Map((f.asset_proposals || []).map((p) => [p.line_id, p]));
  const totalFunding = funding.reduce((s, x) => s + (Number(x.amount_minor) || 0), 0);

  return `
    <div class="bread">
      <button id="backBtn">← Back</button> / Record <code>${esc(c.id)}</code> · Rev <code>${esc(c.revision_id.slice(0, 8))}</code>
    </div>
    <div class="heading">
      <div>
        <h1>${esc(f.vendor_name || c.capture_note || 'Record review')}</h1>
        <p>${esc(c.scope_display_name)} · Mode: <b>${esc(c.processing_mode)}</b> · ${atts.length} attachment(s)</p>
      </div>
      <div>
        <span class="tag ${esc(c.approval_state)}">${esc(c.approval_state.replaceAll('_', ' '))}</span>
        ${(c.queue_memberships || []).map((q) => `<span class="tag ${q}">${esc(q.replace('_', ' '))}</span>`).join(' ')}
      </div>
    </div>

    ${state.conflictNotice ? `<div class="callout danger" style="margin-bottom:12px"><b>${esc(state.conflictNotice)}</b> <button id="reloadCaseBtn" style="margin-left:8px">Reload latest</button></div>` : ''}
    ${c.suggested_scope ? `<div class="callout" style="margin-bottom:12px"><b>Agent suggested scope:</b> ${esc(c.suggested_scope.kind === 'group' ? (state.context.groups.find((g) => g.id === c.suggested_scope.group_id)?.display_name || c.suggested_scope.group_id) : 'Uncategorized')} <button id="applySuggestedScopeBtn" style="margin-left:8px">Apply move</button></div>` : ''}
    ${(c.questions || []).length ? `<div class="callout warn" style="margin-bottom:12px"><b>Agent questions:</b><ul style="margin:6px 0 0 18px">${c.questions.map((q) => `<li>${esc(q)}</li>`).join('')}</ul></div>` : ''}
    ${renderAttachEvidenceBanner(c, state.attachMode)}

    <div class="review-grid">
      <div class="card">
        <div class="section row"><h2>Evidence (${atts.length})</h2><label style="cursor:pointer"><input type="file" id="addCaseAttachment" class="hidden"><span class="tag">+ Attach file</span></label></div>
        <div class="filelist">
          ${atts.map((a, idx) => `
            <button data-file-idx="${idx}" class="file ${idx === state.fileIndex ? 'active' : ''}">
              <span class="ext">${esc(a.role)}</span>
              <span><b>${esc(a.name)}</b><small>${esc(a.mime_type)} · ${a.size_bytes} B</small></span>
            </button>
          `).join('')}
        </div>
        <div class="preview">${previewHTML}</div>
        ${curAtt ? `<div class="pad row wrap"><a href="/api/v1/cases/${encodeURIComponent(c.id)}/attachments/${encodeURIComponent(curAtt.id)}/content" target="_blank" rel="noopener">Open in new tab</a><a href="/api/v1/cases/${encodeURIComponent(c.id)}/attachments/${encodeURIComponent(curAtt.id)}/content?download=1">Download original</a></div>` : ''}
      </div>

      <div class="stack">
        <div class="card">
          <div class="section row"><h2>Record details & filing</h2>
            <select id="modeSelect" class="small-input">
              <option value="normal" ${c.processing_mode === 'normal' ? 'selected' : ''}>Mode: Normal</option>
              <option value="human_first" ${c.processing_mode === 'human_first' ? 'selected' : ''}>Mode: Human-first</option>
              <option value="human_only" ${c.processing_mode === 'human_only' ? 'selected' : ''}>Mode: Human-only</option>
            </select>
          </div>
          <div class="pad stack">
            <div class="fields">
              <label class="field">Document kind
                <select data-f="document_kind">
                  ${['receipt', 'invoice', 'message', 'document', 'other'].map((k) => `<option value="${k}" ${f.document_kind === k ? 'selected' : ''}>${k}</option>`).join('')}
                </select>
              </label>
              <label class="field">Filing scope
                <select id="scopeMoveSelect">
                  <option value="uncategorized:" ${c.scope.kind === 'uncategorized' ? 'selected' : ''}>Uncategorized (Private)</option>
                  ${(state.context.groups || []).map((g) => `<option value="group:${g.id}" ${c.scope.kind === 'group' && c.scope.group_id === g.id ? 'selected' : ''}>${esc(g.display_name)}</option>`).join('')}
                </select>
              </label>
              <label class="field">Vendor / merchant<input data-f="vendor_name" list="vendorList" value="${esc(f.vendor_name || '')}"></label>
              <label class="field">Branch / location<input data-f="vendor_location_name" value="${esc(f.vendor_location_name || '')}"></label>
              <label class="field">Record date<input data-f="record_date" type="date" value="${esc(f.record_date || '')}"></label>
              <label class="field">Payment date<input data-f="payment_date" type="date" value="${esc(f.payment_date || '')}"></label>
              <label class="field">Reference / invoice #<input data-f="reference" value="${esc(f.reference || '')}"></label>
              <label class="field">Currency<input data-f="currency" value="${esc(cur)}" maxlength="3"></label>
              <label class="field">Total (${esc(cur)})<input id="totalInput" value="${esc(minorToInput(f.total_minor, cur))}" placeholder="0.00"></label>
              <label class="field">Payment status
                <select data-f="payment_status">
                  ${['paid', 'unpaid', 'partial', 'unknown'].map((p) => `<option value="${p}" ${f.payment_status === p ? 'selected' : ''}>${p}</option>`).join('')}
                </select>
              </label>
              <label class="field">Payment method<input data-f="payment_method" value="${esc(f.payment_method || '')}" placeholder="Card, EFT, Cash..."></label>
              <label class="field">Labels (comma-separated)<input id="labelsInput" value="${esc((f.labels || []).join(', '))}"></label>
            </div>
            <datalist id="vendorList">${vendors.map((v) => `<option value="${esc(v.canonical_name)}">`).join('')}</datalist>
            ${c.capture_note ? `<div class="callout"><b>Capture note:</b> ${esc(c.capture_note)}</div>` : ''}
          </div>
        </div>

        <div class="card">
          <div class="section row"><h2>Itemized lines & asset promotion</h2><button id="addLineBtn">+ Line</button></div>
          <div class="pad stack">
            ${lines.length ? lines.map((ln, idx) => {
              const ap = proposalsByLine.get(ln.id);
              const isLinked = Boolean(ap?.asset_id);
              const promote = Boolean(ap?.promote);
              return `
                <div class="line-card stack">
                  <div class="row wrap">
                    <input class="small-input" style="flex:2;min-width:160px" data-ln-desc="${idx}" value="${esc(ln.description)}" placeholder="Item description">
                    <input class="small-input" style="width:70px" data-ln-qty="${idx}" value="${esc(ln.quantity || '1')}" placeholder="Qty">
                    <input class="small-input" style="width:110px" data-ln-total="${idx}" value="${esc(minorToInput(ln.line_total_minor, cur))}" placeholder="0.00">
                    <label style="white-space:nowrap"><input type="checkbox" data-ln-asset="${idx}" ${promote ? 'checked' : ''} ${isLinked ? 'disabled' : ''}> ${isLinked ? 'Asset linked' : 'Make asset'}</label>
                    <button data-ln-del="${idx}" title="Remove line">×</button>
                  </div>
                  ${promote ? `
                    <div class="fields" style="background:var(--pane);padding:8px;border-radius:5px;border:1px solid var(--line)">
                      <label class="field">Asset name<input data-ap-field="name" data-ap-line="${ln.id}" value="${esc(ap.name || ln.description)}"></label>
                      <label class="field">Owner (independent of group)<select data-ap-owner="${ln.id}">
                        ${partyOpts.map((p) => `<option value="${esc(p.key)}" ${`${ap.owner?.kind}:${ap.owner?.id || ''}` === p.key ? 'selected' : ''}>${esc(p.label)}</option>`).join('')}
                      </select></label>
                      <label class="field">Model<input data-ap-field="model" data-ap-line="${ln.id}" value="${esc(ap.model || '')}"></label>
                      <label class="field">Serial<input data-ap-field="serial" data-ap-line="${ln.id}" value="${esc(ap.serial || '')}"></label>
                      <label class="field">Warranty until<input data-ap-field="warranty_until" type="date" data-ap-line="${ln.id}" value="${esc(ap.warranty_until || '')}"></label>
                      <label class="field">Warranty notes<input data-ap-field="warranty_notes" data-ap-line="${ln.id}" value="${esc(ap.warranty_notes || '')}"></label>
                    </div>
                  ` : ''}
                  ${isLinked ? `<small class="positive">Promoted to inventory asset (${esc(ap.asset_id)})</small>` : ''}
                </div>
              `;
            }).join('') : `<p class="muted">No itemized lines yet. Add lines for receipts or purchases you want to itemize, split, or promote to inventory.</p>`}
          </div>
        </div>

        <div class="card">
          <div class="section row"><h2>Payments to merchant (funding)</h2>
            <div class="row">
              ${f.payment_status === 'paid' && !funding.length && f.total_minor ? `<button id="defaultPaidBtn">Default paid by You</button>` : ''}
              <button id="addPayerBtn">+ Payer</button>
            </div>
          </div>
          <div class="pad stack">
            ${funding.length ? funding.map((fn, idx) => `
              <div class="row wrap">
                <select class="small-input" data-fn-party="${idx}">
                  ${partyOpts.map((p) => `<option value="${esc(p.key)}" ${`${fn.payer?.kind}:${fn.payer?.id || ''}` === p.key ? 'selected' : ''}>${esc(p.label)}</option>`).join('')}
                </select>
                <input class="small-input" style="width:120px" data-fn-amt="${idx}" value="${esc(minorToInput(fn.amount_minor, cur))}" placeholder="0.00">
                <select class="small-input" data-fn-prov="${idx}">
                  ${['explicit', 'inferred', 'unknown'].map((pr) => `<option value="${pr}" ${(fn.provenance || 'explicit') === pr ? 'selected' : ''}>${pr}</option>`).join('')}
                </select>
                <button data-fn-del="${idx}">×</button>
              </div>
            `).join('') : `<p class="muted">${f.payment_status === 'unpaid' || f.payment_status === 'unknown' ? 'No payer recorded (not fabricated for unpaid/unknown invoices).' : 'No payer rows recorded.'}</p>`}
            <small>Funding total: <b>${formatMinor(totalFunding, cur)}</b> ${f.total_minor !== null && f.total_minor !== undefined ? `/ ${formatMinor(f.total_minor, cur)}` : ''}</small>
          </div>
        </div>

        <div class="card">
          <div class="section row">
            <h2>Optional expense allocation</h2>
            <div class="row wrap" style="gap:6px">
              ${f.split_enabled ? `<button id="clearSplitBtn">Remove split</button>` : ''}
              <button id="addSplitBtn">+ Add split with…</button>
            </div>
          </div>
          <div class="pad stack">
            ${unresolvedProposedContacts.length ? `<div class="callout warn"><b>Proposed new contact(s):</b> ${unresolvedProposedContacts.map((pc) => esc(pc.display_name)).join(', ')} — will be created (or matched without modifying existing contacts) only when you approve.</div>` : ''}
            ${!f.split_enabled && !state.showSplitPicker ? `<p class="muted">Not split. Splitting is independent of filing scope — you can split a private record with contacts, or add a group's members as shorthand without moving or disclosing this record.</p>` : `
              <div class="stack" style="gap:8px;padding:8px;border:1px solid var(--line);border-radius:5px;background:var(--pane)">
                <div class="row wrap" style="gap:6px;align-items:center">
                  <select id="splitAddPartySelect" class="small-input" aria-label="Add individual participant">
                    <option value="">Choose person or contact…</option>
                    ${selectableParties.map((p) => `<option value="${esc(p.key)}">${esc(p.label)}</option>`).join('')}
                  </select>
                  <button id="splitAddPartyBtn">+ Add person</button>
                </div>
                ${groups.length ? `
                  <div class="row wrap" style="gap:6px;align-items:center">
                    <select id="splitAddGroupSelect" class="small-input" aria-label="Add group members as shorthand">
                      <option value="">Choose group shorthand…</option>
                      ${groups.map((g) => `<option value="${esc(g.id)}">${esc(g.display_name)} (${(g.members || []).length} members)</option>`).join('')}
                    </select>
                    <button id="splitAddGroupBtn">+ Add group members</button>
                  </div>
                  <small class="muted">Shorthand only: adds group members as participants without moving or disclosing this record.</small>
                ` : ''}
              </div>
              ${f.split_enabled ? `
                <div class="row wrap">
                  <label class="muted">Allocation granularity:
                    <select id="allocScopeSelect" class="small-input">
                      <option value="per_line" ${state.allocScope === 'per_line' ? 'selected' : ''}>Per line item</option>
                      <option value="whole" ${state.allocScope === 'whole' ? 'selected' : ''}>Whole expense</option>
                    </select>
                  </label>
                  ${splitParticipants.length ? `<button id="initEqualSplitBtn">Equal shares</button>` : ''}
                </div>
                ${splitParticipants.length ? renderAllocationEditor(f, lines, splitParticipants, cur) : `<p class="muted">Add one or more people or a group shorthand above to configure shares.</p>`}
              ` : ''}
            `}
          </div>
        </div>

        ${renderValidationCard(c)}

        <div class="card pad stack">
          <div class="row"><h2>Comments & event timeline</h2><small>${state.activeHistory.length} events</small></div>
          <div class="stack">
            ${state.activeHistory.map((ev) => `
              <div class="timeline-item ${ev.type === 'comment' ? 'comment' : ''}">
                <strong>${esc(ev.type.replaceAll('_', ' '))}</strong> · <small>${esc(ev.actor_name)} (${esc(ev.actor_kind)}) · ${esc(ev.created_at.slice(0, 19).replace('T', ' '))}</small>
                ${ev.comment ? `<div style="margin-top:3px">${esc(ev.comment)}</div>` : ''}
              </div>
            `).join('')}
          </div>
          <label class="field">Comment / redo feedback<textarea id="commentInput" rows="2" placeholder="Add note, missing info request, or instructions for AI redo...">${esc(state.draftComment)}</textarea></label>
          <div class="row wrap">
            <button id="postCommentBtn">Add comment only</button>
          </div>
          <details>
            <summary>Immutable revisions & raw extraction (${state.activeRevisions.length})</summary>
            <div class="stack" style="margin-top:8px">
              ${state.activeRevisions.map((r) => `
                <div class="rule">
                  <b>Rev #${r.revision_number} (${esc(r.kind)})</b> · <small>${esc(r.id)} · ${esc(r.actor_kind)} ${r.model ? `· model: ${esc(r.model)}` : ''}</small>
                  ${r.raw_extraction ? `<pre style="margin-top:6px;font-size:11px;overflow:auto">${esc(JSON.stringify(r.raw_extraction, null, 2))}</pre>` : ''}
                </div>
              `).join('')}
            </div>
          </details>
        </div>

        <div class="card actions">
          ${(() => {
            const plan = deriveReviewActions(c);
            const btnHtml = (a, isPrimary) => `<button id="${esc(a.id)}"${isPrimary ? ' class="primary"' : ''}>${esc(a.label)}</button>`;
            return `
              <div class="row wrap" style="width:100%;justify-content:space-between;gap:8px">
                <div class="row wrap">
                  ${c.has_pending_proposal && c.approved_revision_id ? `<button id="rejectProposalBtn">Reject pending proposal</button>` : ''}
                  <button id="archiveBtn">Archive</button>
                  ${plan.statusBanner ? `<span class="tag">${esc(plan.statusBanner)}</span>` : ''}
                </div>
                <div class="right">
                  <button id="saveDraftBtn">Save draft</button>
                  <button id="skipBtn">Skip <kbd>J</kbd></button>
                  <button id="needsInfoBtn">Needs info</button>
                  ${plan.secondaryActions.map((a) => btnHtml(a, false)).join('')}
                  ${plan.primaryAction ? btnHtml(plan.primaryAction, true) : ''}
                  ${plan.showOverride ? `<button id="approveOverrideBtn" class="warn">Approve regardless</button>` : ''}
                </div>
              </div>
            `;
          })()}
        </div>
      </div>
    </div>
  `;
}

function renderAllocationEditor(f, lines, members, cur) {
  if (state.allocScope === 'whole') {
    const allocs = f.allocations || [];
    return `
      <div class="table">
        <table>
          <thead><tr><th>Participant</th><th>Method</th><th>Value (minor / % / weight)</th><th class="num">Resolved</th><th></th></tr></thead>
          <tbody>
            ${members.map((m) => {
              const a = allocs.find((x) => `${x.participant?.kind}:${x.participant?.id}` === m.key) || { method: 'shares', value: '1', resolved_minor: null };
              return `
                <tr>
                  <td><strong>${esc(m.label)}</strong></td>
                  <td><select class="small-input" data-wa-method="${esc(m.key)}">
                    ${['amount', 'percent', 'shares'].map((md) => `<option value="${md}" ${a.method === md ? 'selected' : ''}>${md}</option>`).join('')}
                  </select></td>
                  <td><input class="small-input" style="width:100px" data-wa-val="${esc(m.key)}" value="${esc(a.value)}"></td>
                  <td class="num">${formatMinor(a.resolved_minor, cur)}</td>
                  <td><button type="button" data-split-remove="${esc(m.key)}" title="Remove participant">×</button></td>
                </tr>
              `;
            }).join('')}
          </tbody>
        </table>
      </div>
    `;
  }

  if (!lines.length) {
    return `<p class="muted">Add itemized lines above or switch to Whole expense allocation.</p>`;
  }

  return `
    <div class="table">
      <table>
        <thead>
          <tr>
            <th>Item</th>
            <th class="num">Total</th>
            ${members.map((m) => `<th>${esc(m.label)} <button type="button" data-split-remove="${esc(m.key)}" title="Remove participant">×</button></th>`).join('')}
          </tr>
        </thead>
        <tbody>
          ${lines.map((ln, li) => `
            <tr>
              <td>${esc(ln.description)}</td>
              <td class="num">${formatMinor(ln.line_total_minor, cur)}</td>
              ${members.map((m) => {
                const a = (ln.allocations || []).find((x) => `${x.participant?.kind}:${x.participant?.id}` === m.key) || { method: 'shares', value: '0', resolved_minor: null };
                return `
                  <td>
                    <div class="row" style="gap:4px">
                      <select class="small-input" data-la-method="${li}|${esc(m.key)}">
                        ${['amount', 'percent', 'shares'].map((md) => `<option value="${md}" ${a.method === md ? 'selected' : ''}>${md}</option>`).join('')}
                      </select>
                      <input class="small-input" style="width:72px" data-la-val="${li}|${esc(m.key)}" value="${esc(a.value)}">
                    </div>
                    <small>${formatMinor(a.resolved_minor, cur)}</small>
                  </td>
                `;
              }).join('')}
            </tr>
          `).join('')}
        </tbody>
      </table>
    </div>
  `;
}

function renderContacts() {
  const contacts = state.context.contacts || [];
  return `
    <div class="heading"><div><h1>Contacts</h1><p>People and external counterparties available for group membership, funding, or asset ownership.</p></div></div>
    <div class="card pad stack" style="margin-bottom:14px">
      <h3>Add contact</h3>
      <div class="fields">
        <label class="field">Name<input id="cName" placeholder="Alex"></label>
        <label class="field">Email (optional)<input id="cEmail" placeholder="alex@example.com"></label>
        <label class="field full">Notes<input id="cNotes"></label>
      </div>
      <div><button id="createContactBtn" class="primary">Create contact</button></div>
    </div>
    <div class="card">
      ${contacts.map((c) => `<div class="rule"><h3>${esc(c.display_name)}</h3><small>${esc([c.email, c.notes, c.linked_account_id ? 'Linked local account' : ''].filter(Boolean).join(' · '))}</small></div>`).join('')}
    </div>
  `;
}

function renderVendors() {
  const vendors = state.context.vendors || [];
  return `
    <div class="heading"><div><h1>Vendors & locations</h1><p>Canonical merchants with aliases and store branches.</p></div></div>
    <div class="card pad stack" style="margin-bottom:14px">
      <h3>Add canonical vendor</h3>
      <div class="fields">
        <label class="field">Canonical name<input id="vName" placeholder="Woolworths"></label>
        <label class="field">Aliases (comma-separated)<input id="vAliases" placeholder="Woolies, Woolworths Supermarket"></label>
      </div>
      <div><button id="createVendorBtn" class="primary">Create vendor</button></div>
    </div>
    <div class="stack">
      ${vendors.length ? vendors.map((v) => `
        <div class="card pad stack">
          <div class="row"><h3>${esc(v.canonical_name)}</h3><small>Aliases: ${esc((v.aliases || []).join(', ') || 'none')}</small></div>
          <div>
            ${(v.locations || []).map((l) => `<span class="tag" style="margin-right:6px">${esc(l.display_name)} ${l.locality ? `(${esc(l.locality)})` : ''}</span>`).join('') || '<small class="muted">No locations yet.</small>'}
          </div>
          <div class="row wrap">
            <input class="small-input" placeholder="Branch name (e.g. Croydon)" data-loc-name="${v.id}">
            <input class="small-input" placeholder="Locality" data-loc-locality="${v.id}">
            <button data-add-loc="${v.id}">+ Branch</button>
          </div>
        </div>
      `).join('') : '<div class="card empty">No vendors defined yet.</div>'}
    </div>
  `;
}

function renderNotesAndRules(groupId = '', heading = 'Account rules & notes') {
  const notes = (state.context.notes || []).filter((n) => (groupId ? n.group_id === groupId : n.scope_kind === 'account'));
  const rules = (state.context.rules || []).filter((r) => (groupId ? r.group_id === groupId : r.scope_kind === 'account'));
  return `
    <div class="heading"><div><h1>${esc(heading)}</h1><p>Guidance and standing policies returned to authorized external agents via MCP/API.</p></div></div>
    <div class="grid">
      <div class="card pad stack">
        <h3>Context notes</h3>
        ${notes.map((n) => `<div class="rule"><b>${esc(n.title)}</b><p>${esc(n.body)}</p></div>`).join('') || '<p class="muted">No notes yet.</p>'}
        <input class="small-input" id="noteTitle" placeholder="Note title">
        <textarea class="small-input" id="noteBody" rows="3" placeholder="Context guidance..."></textarea>
        <button id="saveNoteBtn" data-gid="${esc(groupId)}" class="primary">Save note</button>
      </div>
      <div class="card pad stack">
        <h3>Standing rules</h3>
        ${rules.map((r) => `<div class="rule"><b>${esc(r.title)}</b><p>${esc(r.body)}</p></div>`).join('') || '<p class="muted">No rules yet.</p>'}
        <input class="small-input" id="ruleTitle" placeholder="Rule title">
        <textarea class="small-input" id="ruleBody" rows="3" placeholder="Rule guidance..."></textarea>
        <button id="saveRuleBtn" data-gid="${esc(groupId)}" class="primary">Save rule</button>
      </div>
    </div>
  `;
}

function readPermissionFields(prefix) {
  const checked = (suffix) => [...document.querySelectorAll(`.${prefix}-${suffix}:checked`)].map((element) => element.value);
  const scopes = checked('scope');
  if ($(`#${prefix}Offline`)?.checked) scopes.push('offline_access');
  const allChecked = Boolean($(`#${prefix}DataAccessAll`)?.checked);
  const legacy = $(`#${prefix}LegacyBoundary`);
  let groupMode = 'none';
  let allowedGroupIDs = [];
  let allowUncat = false;
  if (allChecked) {
    groupMode = 'all';
    allowUncat = true;
  } else if (legacy) {
    groupMode = legacy.dataset.groupMode || 'none';
    allowedGroupIDs = legacy.dataset.groupIds ? legacy.dataset.groupIds.split(',').filter(Boolean) : [];
    allowUncat = legacy.dataset.allowUncat === 'true';
  }
  return {
    permission_stories: checked('story'),
    scopes,
    group_access_mode: groupMode,
    allowed_group_ids: groupMode === 'selected' ? allowedGroupIDs : [],
    allow_uncategorized: allowUncat,
  };
}

function readRedirectURIs(prefix) {
  return [...document.querySelectorAll(`.${prefix}-redirect-uri`)]
    .map((el) => el.value.trim())
    .filter(Boolean);
}

function showSecretDialog(title, note, items) {
  const dialog = document.getElementById('credential-secret-dialog');
  if (!dialog) return;
  document.getElementById('credential-secret-title').textContent = title;
  document.getElementById('credential-secret-note').textContent = note;
  document.getElementById('credential-secret-fields').innerHTML = items.map((item) => `
    <div class="secret-row">
      <small><strong>${esc(item.label)}</strong></small>
      <div class="row wrap" style="gap:8px;align-items:center">
        <code>${esc(item.value)}</code>
        <button type="button" data-copy-text="${esc(item.value)}">Copy</button>
      </div>
    </div>`).join('');
  if (typeof dialog.showModal === 'function') dialog.showModal();
  else dialog.setAttribute('open', '');
}

function clearSecretDialog() {
  const fields = document.getElementById('credential-secret-fields');
  if (fields) fields.innerHTML = '';
}

function clearOpenDialogs() {
  clearSecretDialog();
  const secretDialog = document.getElementById('credential-secret-dialog');
  if (secretDialog?.open && typeof secretDialog.close === 'function') secretDialog.close();
  else secretDialog?.removeAttribute('open');

  state.editingOAuthClient = null;
  const editDialog = document.getElementById('edit-oauth-client-dialog');
  if (editDialog?.open && typeof editDialog.close === 'function') editDialog.close();
  else editDialog?.removeAttribute('open');
  const eocId = document.getElementById('eocId');
  if (eocId) eocId.value = '';
  const eocName = document.getElementById('eocName');
  if (eocName) eocName.value = '';
  const eocRedirects = document.getElementById('eocRedirectList');
  if (eocRedirects) eocRedirects.innerHTML = '';
  const eocPerms = document.getElementById('eocPermissionFields');
  if (eocPerms) eocPerms.innerHTML = '';
  const eocRevoke = document.getElementById('eocRevokeGrants');
  if (eocRevoke) eocRevoke.checked = false;
}

function openEditOAuthClientDialog(clientId) {
  const client = state.oauthClients.find((c) => c.id === clientId);
  if (!client || client.revoked_at || client.registration_source !== 'manual') return;
  const dialog = document.getElementById('edit-oauth-client-dialog');
  if (!dialog) return;
  state.editingOAuthClient = client;
  document.getElementById('eocId').value = client.id;
  document.getElementById('eocName').value = client.name || '';
  document.getElementById('eocRedirectList').innerHTML = renderRedirectURIRows('eoc', client.redirect_uris?.length ? client.redirect_uris : ['']);
  document.getElementById('eocPermissionFields').innerHTML = renderPermissionFields(state.permissions, 'eoc', state.context.groups || [], true, {
    scopes: client.scopes || [],
    group_access_mode: client.group_access_mode || 'none',
    allowed_group_ids: client.allowed_group_ids || [],
    allow_uncategorized: Boolean(client.allow_uncategorized),
    offline_access: (client.scopes || []).includes('offline_access'),
  });
  document.getElementById('eocRevokeGrants').checked = false;
  if (typeof dialog.showModal === 'function') dialog.showModal();
  else dialog.setAttribute('open', '');
}

function sortedUnique(arr) {
  return [...new Set((arr || []).filter(Boolean))].sort();
}

function expandedSelectedScopes(prefix) {
  const storyIds = new Set([...document.querySelectorAll(`.${prefix}-story:checked`)].map((el) => el.value));
  const out = new Set([...document.querySelectorAll(`.${prefix}-scope:checked`)].map((el) => el.value));
  for (const story of state.permissions?.stories || []) {
    if (storyIds.has(story.id)) {
      for (const sc of story.scopes || []) out.add(sc);
    }
  }
  if ($(`#${prefix}Offline`)?.checked) out.add('offline_access');
  return [...out].sort();
}

function renderConnections() {
  const groups = state.context.groups || [];
  const diag = buildConnectionDiagnostics(state.auth?.oauth, window.location.origin);
  return `
    <div class="stack">
      ${document.getElementById('ai-connections-start').innerHTML}
      <details id="oauth-connection-options" class="card pad stack">
        <summary>Manual OAuth &amp; existing connections</summary>
        <details ${diag.recommendedMethod === 'manual_oauth' ? 'open' : ''}>
          <summary>Manual OAuth client registration</summary>
          <div class="stack" style="margin-top:8px">
            <p>Use this fallback for an assistant that requires an existing App ID, such as a hosted OAuth connection configured manually. Enter each exact callback URI on its own row. Public sign-in needs no secret; confidential apps show their secret once in a modal.</p>
            <div class="fields">
              <label class="field">Client name<input id="ocName" placeholder="Gemini Connected App"></label>
              <label class="field">Authentication method<select id="ocAuthMethod"><option value="none">${esc(authMethodLabel('none'))}</option><option value="client_secret_basic">${esc(authMethodLabel('client_secret_basic'))}</option><option value="client_secret_post">${esc(authMethodLabel('client_secret_post'))}</option></select></label>
            </div>
            <div class="stack" style="gap:6px">
              <small><strong>Exact redirect URIs</strong></small>
              <div id="ocRedirectList" class="stack" style="gap:6px">${renderRedirectURIRows('oc', [''])}</div>
              <div><button type="button" data-add-redirect-row="oc">Add redirect URI</button></div>
            </div>
            ${renderPermissionFields(state.permissions, 'oc', groups, true)}
            <div><button id="createOAuthClientBtn" class="primary">Register OAuth client</button></div>
          </div>
        </details>
        <div class="table">
          <table>
            <thead><tr><th>Name</th><th>App ID (OAuth Client ID)</th><th>Source / Auth</th><th>Redirect URIs</th><th>Status</th><th></th></tr></thead>
            <tbody>
              ${state.oauthClients.map((c) => `
                <tr>
                  <td><strong>${esc(c.name)}</strong><br><small>${esc(credentialBoundaryText(c, groups))}</small></td>
                  <td><code>${esc(c.id)}</code> <button type="button" data-copy-text="${esc(c.id)}">Copy</button></td>
                  <td><small>${esc(c.registration_source)} / ${esc(authMethodLabel(c.token_endpoint_auth_method))}</small></td>
                  <td><small>${(c.redirect_uris || []).map((u) => `<code>${esc(u)}</code>`).join('<br>')}</small></td>
                  <td>${c.revoked_at ? `<span class="tag needs_information">Revoked</span>` : `<span class="tag approved">Active</span>`}</td>
                  <td class="row wrap" style="gap:6px">${c.revoked_at ? '' : `${c.registration_source === 'manual' ? `<button type="button" data-edit-oauth-client="${esc(c.id)}">Edit</button>` : ''}${c.token_endpoint_auth_method !== 'none' ? `<button type="button" data-rotate-oauth-client="${esc(c.id)}">Regenerate secret</button>` : ''}<button type="button" data-revoke-oauth-client="${esc(c.id)}">Revoke</button>`}</td>
                </tr>
              `).join('') || '<tr><td colspan="6" class="empty">No OAuth clients registered.</td></tr>'}
            </tbody>
          </table>
        </div>
        <h4>Active &amp; past OAuth grants</h4>
        <div class="table">
          <table>
            <thead><tr><th>Client</th><th>Uncat / Groups</th><th>Last used</th><th>Status</th><th></th></tr></thead>
            <tbody>
              ${state.oauthGrants.map((g) => `
                <tr>
                  <td><strong>${esc(g.client_name)}</strong><br><small><code>${esc(g.client_id)}</code></small></td>
                  <td><small>${esc(credentialBoundaryText(g, groups))}</small></td>
                  <td><small>${esc(g.last_used_at ? g.last_used_at.slice(0, 19).replace('T', ' ') : 'Never')}</small></td>
                  <td>${g.revoked_at ? `<span class="tag needs_information">Revoked</span>` : `<span class="tag approved">Active</span>`}</td>
                  <td>${g.revoked_at ? '' : `<button type="button" data-revoke-oauth-grant="${esc(g.id)}">Revoke</button>`}</td>
                </tr>
              `).join('') || '<tr><td colspan="5" class="empty">No OAuth grants issued yet.</td></tr>'}
            </tbody>
          </table>
        </div>
      </details>

      <details id="key-connection-options" class="card pad stack">
        <summary>API keys (agent tokens)</summary>
        <p>Use the MCP URL with an <code>Authorization: Bearer &lt;token&gt;</code> header for a trusted HTTP client. For local stdio MCP, set <code>RECORDS_AGENT_TOKEN</code> and run <code>records mcp --data-dir &lt;data-directory&gt;</code>. The full key is shown once in a modal.</p>
        <div class="fields">
          <label class="field">Token name<input id="tName" placeholder="Local coding agent"></label>
        </div>
        ${renderPermissionFields(state.permissions, 't', groups)}
        <div><button id="createTokenBtn" class="primary">Create agent token</button></div>
        <div class="table">
          <table>
            <thead><tr><th>Name</th><th>Prefix</th><th>Access boundary</th><th>Status</th><th></th></tr></thead>
            <tbody>
              ${state.tokens.map((t) => `
                <tr>
                  <td><strong>${esc(t.name)}</strong></td>
                  <td><code>${esc(t.token_prefix)}...</code></td>
                  <td><small>${esc(credentialBoundaryText(t, groups))}</small></td>
                  <td>${t.revoked_at ? `<span class="tag needs_information">Revoked</span>` : `<span class="tag approved">Active</span>`}</td>
                  <td class="row wrap" style="gap:6px">${t.revoked_at ? '' : `<button type="button" data-rotate-token="${esc(t.id)}">Regenerate</button><button type="button" data-revoke-token="${t.id}">Revoke</button>`}</td>
                </tr>
              `).join('') || '<tr><td colspan="5" class="empty">No agent tokens created.</td></tr>'}
            </tbody>
          </table>
        </div>
      </details>

      <details class="card pad stack">
        <summary>Connection addresses &amp; protocol diagnostics</summary>
        <div class="callout ${diag.enabled ? '' : 'warn'}">
          <strong>${diag.enabled ? ((diag.allowDCR || diag.cimdSupported) ? 'Automatic OAuth registration enabled' : 'OAuth discovery enabled') : 'Remote OAuth discovery disabled'}</strong><br>
          ${esc(diag.statusSummary)}
        </div>
        <div class="connection-addresses">
          ${[
            {label: diag.enabled ? 'Canonical public MCP URL' : 'MCP URL for this address', hint: 'Paste into the assistant', value: diag.mcpUrl, copy: 'Copy MCP URL'},
            {label: 'Web UI URL', hint: 'Current browser address', value: diag.browserUrl, copy: 'Copy web URL'},
            {label: 'REST OpenAPI URL', hint: 'REST API contract', value: diag.openApiUrl, copy: 'Copy OpenAPI URL'},
          ].map((address) => `<div class="connection-address"><div><strong>${esc(address.label)}</strong><br><small>${esc(address.hint)}</small></div><code>${esc(address.value)}</code><button type="button" data-copy-text="${esc(address.value)}">${esc(address.copy)}</button></div>`).join('')}
        </div>
        <small>${diag.enabled ? 'Unauthenticated <code>/mcp</code> requests should return HTTP <code>401</code> with the RFC 9728 <code>WWW-Authenticate: Bearer resource_metadata="..."</code> challenge. Discovery documents should return JSON.' : 'Discovery endpoints should return HTTP <code>404</code> while OAuth is disabled. The unauthenticated MCP endpoint should return <code>401</code>.'} Run the checks below without credentials.</small>
        <small>DCR: ${diag.allowDCR ? 'enabled' : 'disabled'} · Client ID Metadata Documents (CIMD): ${diag.cimdSupported ? 'enabled' : 'unsupported'}.</small>
        ${diag.diagnosticCommands.map((cmd) => `
          <div class="row wrap" style="justify-content:space-between;gap:8px;align-items:center">
            <div style="min-width:0;flex:1"><small><strong>${esc(cmd.label)}</strong></small><br><code style="word-break:break-all">${esc(cmd.command)}</code><br><small>${esc(cmd.expected)}</small></div>
            <button type="button" data-copy-text="${esc(cmd.command)}">Copy</button>
          </div>
        `).join('')}
        <small>Docs &amp; skill: <a href="https://github.com/arran4/records/blob/main/docs/setup.md" target="_blank" rel="noopener">Setup guide</a> &middot; <a href="https://github.com/arran4/records/blob/main/skills/records/SKILL.md" target="_blank" rel="noopener">Canonical Agent Skill</a> &middot; CLI: <code>records skill export</code> / <code>records skill install</code>.</small>
      </details>
    </div>
  `;
}

function renderSettings() {
  const groups = state.context.groups || [];
  const contacts = state.context.contacts || [];
  return `
    <div class="heading"><div><h1>Settings</h1><p>Manage groups and local user accounts. <button type="button" data-nav="connections">AI Connections &amp; MCP</button></p></div></div>
    <div class="stack">
      <div class="card pad stack">
        <h3>Create group (leave name empty for viewer-relative "With Alex")</h3>
        <div class="fields">
          <label class="field">Name (optional)<input id="gName" placeholder="Household (or leave empty for With ...)"></label>
          <label class="field">Parent group (optional)<select id="gParent"><option value="">Top-level</option>${groups.filter((g) => !g.is_personal).map((g) => `<option value="${g.id}">${esc(g.display_name)}</option>`).join('')}</select></label>
          <label class="field">Default currency<input id="gCurrency" value="AUD"></label>
          <label class="field">Initial contact member (optional)<select id="gContact"><option value="">None</option>${contacts.map((c) => `<option value="${c.id}">${esc(c.display_name)}</option>`).join('')}</select></label>
        </div>
        <div><button id="createGroupBtn" class="primary">Create group</button></div>
      </div>

      ${state.auth.actor?.is_admin ? `
        <div class="card pad stack">
          <h3>Create local user (Admin)</h3>
          <div class="fields">
            <label class="field">Display name<input id="uName" placeholder="Alex"></label>
            <label class="field">Email<input id="uEmail" type="email" placeholder="alex@example.com"></label>
            <label class="field">Password<input id="uPass" type="password" minlength="8"></label>
          </div>
          <div><button id="createUserBtn" class="primary">Create user</button></div>
          <small>Accounts: ${state.users.map((u) => esc(`${u.display_name} <${u.email}>`)).join(', ')}</small>
        </div>
      ` : ''}
    </div>
  `;
}

function render() {
  const root = $('#root');
  if (!state.auth) {
    root.innerHTML = `<div class="empty">Loading...</div>`;
    return;
  }
  if (!state.auth.authenticated) {
    root.innerHTML = renderAuthScreen();
    return;
  }

  let mainHTML = '';
  if (state.page === 'home') mainHTML = renderHome();
  else if (state.page === 'inbox') mainHTML = renderInbox('All Inbox', 'Independent work queues across all accessible scopes.');
  else if (state.page === 'records') mainHTML = renderRecords('All Records', 'Searchable filed records across accessible scopes.');
  else if (state.page === 'inventory') mainHTML = renderInventory('All Inventory', 'Warranty and asset records across accessible scopes.', 'uncategorized', '');
  else if (state.page === 'uncat') mainHTML = renderUncat();
  else if (state.page === 'group') mainHTML = renderGroup();
  else if (state.page === 'upload') mainHTML = renderUpload();
  else if (state.page === 'detail') mainHTML = renderDetail();
  else if (state.page === 'contacts') mainHTML = renderContacts();
  else if (state.page === 'vendors') mainHTML = renderVendors();
  else if (state.page === 'rules') mainHTML = renderNotesAndRules('', 'Account rules & notes');
  else if (state.page === 'connections') mainHTML = renderConnections();
  else if (state.page === 'settings') mainHTML = renderSettings();

  root.innerHTML = `
    <div class="app">
      ${renderSidebar()}
      <div class="body">
        <header class="top">
          <strong>${esc(state.page === 'group' ? (state.context.groups.find((g) => g.id === state.groupId)?.display_name || 'Group') : state.page.toUpperCase())}</strong>
          <div class="right">
            <a href="/openapi.yaml" target="_blank" rel="noopener"><small>OpenAPI</small></a>
            <button data-nav="upload" class="primary">+ Add record</button>
          </div>
        </header>
        <div class="mobile-nav">
          <button data-nav="home">Overview</button>
          <button data-nav="inbox">Inbox</button>
          <button data-nav="records">Records</button>
          <button data-nav="inventory">Inventory</button>
          <button data-nav="uncat">Uncategorized</button>
          <button data-nav="connections">AI &amp; MCP</button>
          <button data-nav="settings">Settings</button>
          <button id="mobileLogoutBtn">Sign out</button>
        </div>
        <main class="main">${mainHTML}</main>
        <footer class="version-footer">Records ${esc(state.auth.version)}</footer>
      </div>
    </div>
  `;
  const mcpURL = root.querySelector('[data-connection-url]');
  if (mcpURL) {
    const diag = buildConnectionDiagnostics(state.auth?.oauth, window.location.origin);
    mcpURL.textContent = diag.mcpUrl;
    const warn = root.querySelector('[data-connection-config-warning]');
    if (warn) warn.classList.toggle('hidden', diag.enabled);
  }
}

async function navigate(page, opts = {}) {
  if (page !== 'connections') {
    clearSecretDialog();
  }
  state.page = page;
  if (opts.groupId !== undefined) state.groupId = opts.groupId;
  if (opts.subTab !== undefined) state.subTab = opts.subTab;
  try {
    await loadCurrentViewData();
    render();
  } catch (err) {
    handleErr(err);
  }
}

document.addEventListener('submit', async (e) => {
  if (e.target.id === 'authForm') {
    e.preventDefault();
    const fd = new FormData(e.target);
    try {
      if (state.auth.needs_bootstrap) {
        await api.bootstrap({
          display_name: fd.get('display_name'),
          email: fd.get('email'),
          password: fd.get('password'),
        });
      } else {
        await api.login({ email: fd.get('email'), password: fd.get('password') });
      }
      await refreshAuthAndContext();
      notifySessionChanged();
      if (!(await resolvePendingDeepLink())) {
        await navigate('inbox');
      }
    } catch (err) {
      handleErr(err);
    }
    return;
  }
  if (e.target.id === 'editOAuthClientForm') {
    e.preventDefault();
    try {
      const orig = state.editingOAuthClient;
      const clientId = document.getElementById('eocId').value;
      const newName = document.getElementById('eocName').value.trim();
      const revokeGrants = document.getElementById('eocRevokeGrants').checked;
      const newURIs = readRedirectURIs('eoc');
      const perms = readPermissionFields('eoc');
      const newScopes = expandedSelectedScopes('eoc');

      const sameURIs = orig && JSON.stringify(sortedUnique(newURIs)) === JSON.stringify(sortedUnique(orig.redirect_uris));
      const sameScopes = orig && JSON.stringify(newScopes) === JSON.stringify(sortedUnique(orig.scopes));
      const sameGroupMode = orig && perms.group_access_mode === (orig.group_access_mode || 'none');
      const sameGroupIDs = orig && JSON.stringify(sortedUnique(perms.allowed_group_ids)) === JSON.stringify(sortedUnique(orig.allowed_group_ids));
      const sameUncat = orig && perms.allow_uncategorized === Boolean(orig.allow_uncategorized);

      const payload = { name: newName, revoke_grants: revokeGrants };
      if (!sameURIs) payload.redirect_uris = newURIs;
      if (!sameScopes) {
        payload.permission_stories = perms.permission_stories;
        payload.scopes = perms.scopes;
      }
      if (!sameGroupMode || !sameGroupIDs) {
        payload.group_access_mode = perms.group_access_mode;
        payload.allowed_group_ids = perms.allowed_group_ids;
      }
      if (!sameUncat) {
        payload.allow_uncategorized = perms.allow_uncategorized;
      }

      const res = await api.updateOAuthClient(clientId, payload);
      const dialog = document.getElementById('edit-oauth-client-dialog');
      if (dialog?.open) dialog.close();
      state.editingOAuthClient = null;
      const [cRes, gRes] = await Promise.all([api.listOAuthClients(), api.listOAuthGrants()]);
      state.oauthClients = cRes.items || [];
      state.oauthGrants = gRes.items || [];
      render();
      toast(res.grants_revoked ? 'OAuth client updated; existing grants revoked' : res.pending_codes_invalidated ? 'OAuth client updated; pending sign-ins cancelled' : 'OAuth client updated');
    } catch (err) {
      handleErr(err);
    }
  }
});

document.addEventListener('click', async (e) => {
  const btn = e.target.closest('button');
  if (!btn) return;
  const d = btn.dataset;

  try {
    if (d.connectionOpen) {
      const options = document.getElementById(d.connectionOpen);
      if (options) {
        options.open = true;
        options.scrollIntoView({block: 'start'});
        options.querySelector('summary')?.focus({preventScroll: true});
      }
      return;
    }
    if ('copyMcp' in d) {
      await navigator.clipboard.writeText(buildConnectionDiagnostics(state.auth?.oauth, window.location.origin).mcpUrl);
      toast('MCP URL copied.');
      return;
    }
    if ('checkMcp' in d) {
      const result = $('#root').querySelector('[data-connection-result]');
      const address = new URL(buildConnectionDiagnostics(state.auth?.oauth, window.location.origin).mcpUrl);
      if (address.origin !== window.location.origin) {
        result.textContent = 'Open this page at the public address to check it from your current browser.';
        return;
      }
      btn.disabled = true;
      result.textContent = 'Checking without credentials…';
      try {
        const response = await fetch(address, {credentials: 'omit', cache: 'no-store', signal: AbortSignal.timeout(8000)});
        const challenge = response.headers.get('www-authenticate') || '';
        result.textContent = response.status === 401 && /resource_metadata=/.test(challenge)
          ? 'Reached from this browser; Records is asking for OAuth sign-in. Your assistant still needs to connect.'
          : response.status === 401
            ? 'Reached from this browser; browser sign-in was not advertised. A scoped API key is the fallback.'
            : `Unexpected HTTP ${response.status} from this address. Check the connection details below.`;
      } catch {
        result.textContent = 'Could not reach the MCP endpoint from this browser.';
      } finally {
        btn.disabled = false;
      }
      return;
    }
    if (d.nav) {
      const sub = d.nav === 'uncat' ? 'Inbox' : state.subTab;
      await navigate(d.nav, { subTab: sub });
      return;
    }
    if (d.group) {
      await navigate('group', { groupId: d.group, subTab: 'Inbox' });
      return;
    }
    if (d.subtab) {
      await navigate(state.page, { subTab: d.subtab });
      return;
    }
    if (d.qfilter) {
      state.queueFilter = d.qfilter;
      await loadCurrentViewData();
      render();
      return;
    }
    if (d.openCase) {
      await openCase(d.openCase);
      return;
    }
    if (d.fileIdx !== undefined) {
      state.fileIndex = Number(d.fileIdx);
      render();
      preloadTextPreview();
      return;
    }
    if (d.lnDel !== undefined) {
      const idx = Number(d.lnDel);
      const removed = state.draftFacts.lines.splice(idx, 1)[0];
      if (removed) {
        state.draftFacts.asset_proposals = (state.draftFacts.asset_proposals || []).filter((p) => p.line_id !== removed.id);
      }
      render();
      return;
    }
    if (d.fnDel !== undefined) {
      state.draftFacts.funding.splice(Number(d.fnDel), 1);
      render();
      return;
    }
    if (d.splitRemove) {
      removeSplitParticipant(state.draftFacts, state.allocScope, d.splitRemove);
      render();
      return;
    }
    if (d.addLoc) {
      const vid = d.addLoc;
      const name = document.querySelector(`[data-loc-name="${vid}"]`)?.value.trim();
      const loc = document.querySelector(`[data-loc-locality="${vid}"]`)?.value.trim();
      if (!name) return toast('Branch name required');
      await api.createVendorLocation(vid, { display_name: name, locality: loc });
      state.context = await api.getContext();
      render();
      toast('Location added');
      return;
    }
    if (d.copyText !== undefined) {
      if (!navigator.clipboard) return toast('Clipboard unavailable. Select and copy the displayed value.');
      await navigator.clipboard.writeText(d.copyText);
      toast('Copied to clipboard');
      return;
    }
    if (d.addRedirectRow) {
      const list = document.getElementById(`${d.addRedirectRow}RedirectList`);
      if (list) {
        const idx = list.querySelectorAll('.redirect-uri-row').length + 1;
        const wrap = document.createElement('div');
        wrap.innerHTML = renderRedirectURIRows(d.addRedirectRow, ['']);
        const row = wrap.firstElementChild;
        row.querySelector('input').setAttribute('aria-label', `Redirect URI ${idx}`);
        list.appendChild(row);
        row.querySelector('input').focus();
      }
      return;
    }
    if (d.removeRedirectRow) {
      const row = btn.closest('.redirect-uri-row');
      const list = row?.parentElement;
      if (list && list.querySelectorAll('.redirect-uri-row').length > 1) {
        row.remove();
      } else if (row) {
        row.querySelector('input').value = '';
      }
      return;
    }
    if (d.editOauthClient) {
      openEditOAuthClientDialog(d.editOauthClient);
      return;
    }
    if (btn.id === 'editOAuthClientCancel') {
      const dialog = document.getElementById('edit-oauth-client-dialog');
      if (dialog?.open) dialog.close();
      state.editingOAuthClient = null;
      return;
    }
    if (d.rotateToken) {
      if (!window.confirm('Regenerate this agent token? The old token will stop working immediately.')) return;
      const res = await api.rotateToken(d.rotateToken);
      state.tokens = (await api.listTokens()).items || [];
      render();
      showSecretDialog('New agent API key (shown once)', 'The previous key was revoked immediately. Save the replacement key now.', [{ label: 'API key', value: res.token }]);
      toast('Agent token regenerated');
      return;
    }
    if (d.revokeToken) {
      await api.revokeToken(d.revokeToken);
      state.tokens = (await api.listTokens()).items || [];
      render();
      toast('Agent token revoked');
      return;
    }
    if (d.rotateOauthClient) {
      if (!window.confirm('Regenerate this OAuth client secret and revoke existing grants/tokens for it? The App ID stays the same.')) return;
      const res = await api.rotateOAuthClientSecret(d.rotateOauthClient, true);
      const [cRes, gRes] = await Promise.all([api.listOAuthClients(), api.listOAuthGrants()]);
      state.oauthClients = cRes.items || [];
      state.oauthGrants = gRes.items || [];
      render();
      showSecretDialog('New OAuth client secret (shown once)', 'Existing grants were revoked. Update your assistant with the new secret.', [
        { label: 'App ID (OAuth Client ID)', value: res.client.id },
        { label: 'Client Secret', value: res.client_secret },
      ]);
      toast('OAuth client secret regenerated');
      return;
    }
    if (d.revokeOauthClient) {
      await api.revokeOAuthClient(d.revokeOauthClient);
      const [cRes, gRes] = await Promise.all([api.listOAuthClients(), api.listOAuthGrants()]);
      state.oauthClients = cRes.items || [];
      state.oauthGrants = gRes.items || [];
      render();
      toast('OAuth client and grants revoked');
      return;
    }
    if (d.revokeOauthGrant) {
      await api.revokeOAuthGrant(d.revokeOauthGrant);
      state.oauthGrants = (await api.listOAuthGrants()).items || [];
      render();
      toast('OAuth grant revoked');
      return;
    }

    switch (btn.id) {
      case 'logoutBtn':
      case 'mobileLogoutBtn':
        await api.logout();
        notifySessionChanged();
        window.location.reload();
        break;
      case 'quickReviewBtn': {
        const list = state.casesResult?.items || [];
        const cand = list.find((x) => (x.queue_memberships || []).includes('human_review')) || list[0];
        if (cand) await openCase(cand.id);
        else toast('No active cases in this queue.');
        break;
      }
      case 'backBtn':
        await navigate(state.groupId ? 'group' : 'inbox');
        break;
      case 'captureSubmitBtn': {
        const files = [...($('#uploadFiles')?.files || [])];
        const scopeRaw = $('#uploadScope').value;
        const [sk, gid] = scopeRaw.split(':');
        if (sk === 'group') {
          const g = state.context.groups.find((x) => x.id === gid);
          if (g && !g.is_personal && !confirm(`Upload directly to group "${g.display_name}"? Members of this group will be able to see it.`)) {
            return;
          }
        }
        const fd = new FormData();
        fd.set('scope_kind', sk || 'uncategorized');
        if (gid) fd.set('group_id', gid);
        fd.set('processing_mode', $('#uploadMode').value);
        fd.set('capture_note', $('#uploadNote').value);
        fd.set('separate_cases', $('#uploadSeparate').checked ? 'true' : 'false');
        for (const f of files) fd.append('files', f);
        const res = await api.captureMultipart(fd);
        toast('Captured successfully');
        if (res.id) await openCase(res.id);
        else await navigate('inbox');
        break;
      }
      case 'reloadCaseBtn':
        if (state.activeCase) await openCase(state.activeCase.id);
        break;
      case 'applySuggestedScopeBtn': {
        const c = state.activeCase;
        if (!c?.suggested_scope) break;
        if (c.scope.kind === 'uncategorized' && c.suggested_scope.kind === 'group') {
          if (!confirm('Move this private case into the suggested shared group? All group members will gain access.')) break;
        }
        const updated = await api.moveScope(c.id, { base_revision_id: c.revision_id, scope: c.suggested_scope });
        await openCase(updated.id);
        toast('Scope updated');
        break;
      }
      case 'addLineBtn':
        state.draftFacts.lines = state.draftFacts.lines || [];
        state.draftFacts.lines.push({ id: crypto.randomUUID(), description: '', quantity: '1', line_total_minor: 0, allocations: [] });
        render();
        break;
      case 'defaultPaidBtn':
        state.draftFacts.funding = [{ payer: { kind: 'member', id: state.auth.actor.account_id }, amount_minor: state.draftFacts.total_minor || 0, provenance: 'explicit' }];
        render();
        break;
      case 'addPayerBtn':
        state.draftFacts.funding = state.draftFacts.funding || [];
        state.draftFacts.funding.push({ payer: { kind: 'member', id: state.auth.actor.account_id }, amount_minor: 0, provenance: 'explicit' });
        render();
        break;
      case 'addSplitBtn':
        state.showSplitPicker = true;
        render();
        break;
      case 'clearSplitBtn':
        state.draftFacts.split_enabled = false;
        state.draftFacts.allocations = [];
        for (const ln of state.draftFacts.lines || []) ln.allocations = [];
        state.showSplitPicker = false;
        render();
        break;
      case 'splitAddPartyBtn': {
        const key = $('#splitAddPartySelect')?.value;
        if (!key) return toast('Select a person or contact to add');
        const [kind, id] = key.split(':');
        if (!kind || !id) return toast('Select a valid person or contact');
        if (state.allocScope === 'per_line' && !(state.draftFacts.lines || []).length) {
          state.allocScope = 'whole';
        }
        addSplitParticipants(state.draftFacts, state.allocScope, [{ kind, id, key }]);
        state.showSplitPicker = true;
        render();
        break;
      }
      case 'splitAddGroupBtn': {
        const gid = $('#splitAddGroupSelect')?.value;
        if (!gid) return toast('Select a group to expand its members');
        const members = buildGroupShorthandMembers(gid, state.auth?.actor, state.context);
        if (!members.length) return toast('Selected group has no members');
        if (state.allocScope === 'per_line' && !(state.draftFacts.lines || []).length) {
          state.allocScope = 'whole';
        }
        addSplitParticipants(state.draftFacts, state.allocScope, members);
        state.showSplitPicker = true;
        render();
        toast(`Added ${members.length} participant(s) without changing filing scope`);
        break;
      }
      case 'initEqualSplitBtn': {
        const members = buildSplitParticipants({ ...state.activeCase, facts: state.draftFacts }, state.auth?.actor, state.context);
        if (state.allocScope === 'whole') {
          state.draftFacts.allocations = members.map((m) => ({ participant: { kind: m.kind, id: m.id }, method: 'shares', value: '1' }));
        } else {
          for (const ln of state.draftFacts.lines || []) {
            ln.allocations = members.map((m) => ({ participant: { kind: m.kind, id: m.id }, line_id: ln.id, method: 'shares', value: '1' }));
          }
        }
        render();
        break;
      }
      case 'postCommentBtn': {
        const comment = $('#commentInput').value.trim();
        if (!comment) return toast('Comment cannot be empty');
        await api.addComment(state.activeCase.id, comment);
        state.draftComment = '';
        await openCase(state.activeCase.id);
        toast('Comment added');
        break;
      }
      case 'saveDraftBtn':
      case 'saveDraftNextBtn': {
        const c = state.activeCase;
        const awaitingAI = deriveReviewActions(c).primaryAction?.id === 'saveDraftNextBtn';
        const comment = $('#commentInput')?.value || '';
        const advance = btn.id === 'saveDraftNextBtn';
        // QueueAI atomically saves edited facts/feedback and updates the task's
        // base revision. Saving via the plain draft endpoint would strand it.
        // With no edits or comment, the idempotent initial queue request keeps
        // an existing queued or leased task intact.
        btn.disabled = true;
        try {
          const updated = awaitingAI
            ? await api.queueAI(c.id, buildAIQueueRequest(c, state.draftFacts, comment))
            : await api.saveDraft(c.id, {
              base_revision_id: c.revision_id,
              comment,
              facts: state.draftFacts,
            });
          if (advance) await openNextOrInbox(updated.id);
          else await openCase(updated.id);
          toast(awaitingAI ? 'Draft saved — AI pending' : 'Draft saved');
        } finally {
          btn.disabled = false;
        }
        break;
      }
      case 'needsInfoBtn': {
        const updated = await api.needsInfo(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          comment: $('#commentInput')?.value || 'Needs additional information',
          facts: state.draftFacts,
        });
        await openCase(updated.id);
        toast('Marked needs information');
        break;
      }
      case 'queueAIBtn': {
        const updated = await api.queueAI(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          comment: ($('#commentInput')?.value || '').trim(),
          facts: state.draftFacts,
        });
        await openCase(updated.id);
        toast('Queued for AI processing');
        break;
      }
      case 'releaseAINextBtn': {
        const updated = await api.queueAI(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          comment: ($('#commentInput')?.value || '').trim(),
          facts: state.draftFacts,
        });
        toast('Released to AI');
        await openNextOrInbox(updated.id);
        break;
      }
      case 'approveSkipAIBtn': {
        if (!confirm('File this record now without waiting for AI processing?')) break;
        const saved = await api.saveDraft(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          facts: state.draftFacts,
        });
        const approved = await api.approve(saved.id, {
          base_revision_id: saved.revision_id,
          skip_ai: true,
        });
        toast(`Filed without AI in ${approved.scope_display_name}`);
        await openNextOrInbox(approved.id);
        break;
      }
      case 'approveBtn': {
        // Save any unsaved local edits first cleanly, then approve resulting revision.
        const saved = await api.saveDraft(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          facts: state.draftFacts,
        });
        const approved = await api.approve(saved.id, { base_revision_id: saved.revision_id });
        toast(`Filed in ${approved.scope_display_name}`);
        await openNextOrInbox(approved.id);
        break;
      }
      case 'approveOverrideBtn': {
        const reason = prompt('WARNING: Overriding discrepancies will record an audited override event, and any unresolved split will be excluded from authoritative group balances.\n\nEnter explicit reason for override:');
        if (!reason || !reason.trim()) break;
        const plan = deriveReviewActions(state.activeCase);
        const saved = await api.saveDraft(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          facts: state.draftFacts,
        });
        const approved = await api.approve(saved.id, {
          base_revision_id: saved.revision_id,
          override_discrepancies: true,
          skip_ai: plan.requiresSkipAIOnApprove,
          reason: reason.trim(),
        });
        toast('Approved with discrepancy override');
        await openNextOrInbox(approved.id);
        break;
      }
      case 'rejectProposalBtn': {
        const comment = $('#commentInput')?.value || 'Rejected pending proposal';
        const updated = await api.archive(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          action: 'reject_proposal',
          comment,
        });
        await openCase(updated.id);
        toast('Pending proposal rejected; approved state intact');
        break;
      }
      case 'archiveBtn': {
        if (!confirm('Archive this case? Original evidence and history are preserved.')) break;
        await api.archive(state.activeCase.id, {
          base_revision_id: state.activeCase.revision_id,
          action: 'archive',
          comment: $('#commentInput')?.value || '',
        });
        toast('Case archived');
        await navigate('inbox');
        break;
      }
      case 'skipBtn':
        await openNextOrInbox(state.activeCase.id);
        break;
      case 'toggleStandaloneAsset':
        $('#standaloneAssetForm')?.classList.toggle('hidden');
        break;
      case 'saveStandaloneAsset': {
        const name = $('#saName').value.trim();
        if (!name) return toast('Asset name required');
        const [ok, oid] = $('#saOwner').value.split(':');
        const sk = btn.dataset.scopeKind || 'uncategorized';
        const gid = btn.dataset.groupId || '';
        await api.createAsset({
          scope: { kind: sk, group_id: gid || undefined },
          owner: { kind: ok, id: oid || undefined },
          name,
          model: $('#saModel').value.trim(),
          serial: $('#saSerial').value.trim(),
          warranty_until: $('#saWarranty').value,
          warranty_notes: $('#saNotes').value.trim(),
        });
        await loadCurrentViewData();
        render();
        toast('Asset added');
        break;
      }
      case 'recordRepayBtn': {
        const [fk, fid] = $('#repFrom').value.split(':');
        const [tk, tid] = $('#repTo').value.split(':');
        const cur = $('#repCurrency').value.trim().toUpperCase() || 'AUD';
        const minor = inputToMinor($('#repAmount').value, cur);
        if (!minor || Number.isNaN(minor) || minor <= 0) return toast('Enter a valid positive amount');
        await api.recordRepayment(state.groupId, {
          from: { kind: fk, id: fid },
          to: { kind: tk, id: tid },
          currency: cur,
          amount_minor: minor,
          reference: $('#repRef').value.trim(),
          note: $('#repNote').value.trim(),
        });
        await loadCurrentViewData();
        render();
        toast('Repayment recorded');
        break;
      }
      case 'createContactBtn':
        await api.createContact({
          display_name: $('#cName').value,
          email: $('#cEmail').value,
          notes: $('#cNotes').value,
        });
        state.context = await api.getContext();
        render();
        toast('Contact created');
        break;
      case 'createVendorBtn':
        await api.createVendor({
          canonical_name: $('#vName').value,
          aliases: $('#vAliases').value.split(',').map((s) => s.trim()).filter(Boolean),
        });
        state.context = await api.getContext();
        render();
        toast('Vendor created');
        break;
      case 'saveNoteBtn':
        await api.upsertNote({
          group_id: btn.dataset.gid || undefined,
          title: $('#noteTitle').value,
          body: $('#noteBody').value,
        });
        state.context = await api.getContext();
        render();
        toast('Note saved');
        break;
      case 'saveRuleBtn':
        await api.upsertRule({
          group_id: btn.dataset.gid || undefined,
          title: $('#ruleTitle').value,
          body: $('#ruleBody').value,
        });
        state.context = await api.getContext();
        render();
        toast('Rule saved');
        break;
      case 'createGroupBtn': {
        const name = $('#gName').value.trim();
        const pid = $('#gParent').value;
        const cid = $('#gContact').value;
        await api.createGroup({
          name: name || undefined,
          parent_id: pid || undefined,
          default_currency: $('#gCurrency').value.trim() || 'AUD',
          members: cid ? [{ party_kind: 'contact', party_id: cid }] : [],
        });
        state.context = await api.getContext();
        render();
        toast('Group created');
        break;
      }
      case 'createTokenBtn': {
        const res = await api.createToken({
          name: $('#tName').value.trim() || 'Agent token',
          ...readPermissionFields('t'),
        });
        state.tokens = (await api.listTokens()).items || [];
        render();
        showSecretDialog('Copy API key now (shown once)', 'Save this Bearer token somewhere safe. It cannot be viewed again after closing this dialog.', [{ label: 'API key', value: res.token }]);
        toast('Agent token created');
        break;
      }
      case 'createOAuthClientBtn': {
        const redirectURIs = readRedirectURIs('oc');
        const res = await api.createOAuthClient({
          name: $('#ocName').value.trim(),
          redirect_uris: redirectURIs,
          token_endpoint_auth_method: $('#ocAuthMethod').value,
          ...readPermissionFields('oc'),
        });
        state.oauthClients = (await api.listOAuthClients()).items || [];
        render();
        const items = [{ label: 'App ID (OAuth Client ID)', value: res.client.id }];
        if (res.client_secret) items.push({ label: 'Client Secret', value: res.client_secret });
        showSecretDialog(
          res.client_secret ? 'Copy OAuth credentials now (secret shown once)' : 'Public OAuth application registered',
          res.client_secret ? 'Save the client secret somewhere safe. It cannot be viewed again after closing this dialog.' : 'This public client uses PKCE S256 with no client secret.',
          items,
        );
        toast('OAuth client registered');
        break;
      }
      case 'createUserBtn': {
        await api.createUser({
          display_name: $('#uName').value,
          email: $('#uEmail').value,
          password: $('#uPass').value,
        });
        state.users = (await api.listUsers()).items || [];
        render();
        toast('User created');
        break;
      }
    }
  } catch (err) {
    handleErr(err);
  }
});

async function openNextOrInbox(excludeId) {
  const res = await api.listCases({ view: 'all', queue: 'human_review', limit: 20 });
  const next = (res.items || []).find((x) => x.id !== excludeId);
  if (next) await openCase(next.id);
  else await navigate('inbox');
}

document.addEventListener('input', async (e) => {
  const t = e.target;
  if (t.id === 'searchBox') {
    state.searchQuery = t.value;
    await loadCurrentViewData();
    render();
    const box = $('#searchBox');
    if (box) { box.focus(); box.setSelectionRange(box.value.length, box.value.length); }
    return;
  }
  if (t.id === 'commentInput') {
    state.draftComment = t.value;
    return;
  }
  if (!state.draftFacts) return;
  const d = t.dataset;
  if (d.f) {
    state.draftFacts[d.f] = t.value;
  } else if (t.id === 'totalInput') {
    const m = inputToMinor(t.value, state.draftFacts.currency || 'AUD');
    if (!Number.isNaN(m)) state.draftFacts.total_minor = m;
  } else if (t.id === 'labelsInput') {
    state.draftFacts.labels = t.value.split(',').map((s) => s.trim()).filter(Boolean);
  } else if (d.lnDesc !== undefined) {
    state.draftFacts.lines[Number(d.lnDesc)].description = t.value;
  } else if (d.lnQty !== undefined) {
    state.draftFacts.lines[Number(d.lnQty)].quantity = t.value;
  } else if (d.lnTotal !== undefined) {
    const m = inputToMinor(t.value, state.draftFacts.currency || 'AUD');
    if (!Number.isNaN(m)) state.draftFacts.lines[Number(d.lnTotal)].line_total_minor = m;
  } else if (d.apField) {
    const ap = (state.draftFacts.asset_proposals || []).find((p) => p.line_id === d.apLine);
    if (ap) ap[d.apField] = t.value;
  } else if (d.fnAmt !== undefined) {
    const m = inputToMinor(t.value, state.draftFacts.currency || 'AUD');
    if (!Number.isNaN(m)) state.draftFacts.funding[Number(d.fnAmt)].amount_minor = m ?? 0;
  } else if (d.waVal) {
    setWholeAlloc(d.waVal, null, t.value);
  } else if (d.laVal) {
    const [li, pk] = d.laVal.split('|');
    setLineAlloc(Number(li), pk, null, t.value);
  }
});

function setWholeAlloc(partyKey, method, value) {
  state.draftFacts.allocations = upsertAllocationList(state.draftFacts.allocations, partyKey, method, value);
}

function setLineAlloc(lineIdx, partyKey, method, value) {
  const ln = state.draftFacts.lines[lineIdx];
  ln.allocations = upsertAllocationList(ln.allocations, partyKey, method, value, ln.id);
}

document.addEventListener('change', async (e) => {
  const t = e.target;
  try {
    if (t.id === 'typeFilter') {
      state.typeFilter = t.value;
      await loadCurrentViewData();
      render();
      return;
    }
    if (t.id === 'splitFilter') {
      state.splitFilter = t.value;
      await loadCurrentViewData();
      render();
      return;
    }
    if ((t.id === 'addCaseAttachment' || t.id === 'attachOriginalBannerInput') && t.files?.[0] && state.activeCase) {
      const fd = new FormData();
      fd.set('role', 'original');
      fd.set('base_revision_id', state.activeCase.revision_id);
      fd.set('file', t.files[0]);
      await api.attachFile(state.activeCase.id, fd);
      await openCase(state.activeCase.id, { attachMode: state.attachMode });
      toast('Original receipt attached');
      return;
    }
    if (t.id === 'modeSelect' && state.activeCase) {
      const updated = await api.setProcessingMode(state.activeCase.id, t.value);
      await openCase(updated.id);
      toast('Processing mode updated');
      return;
    }
    if (t.id === 'scopeMoveSelect' && state.activeCase) {
      const [sk, gid] = t.value.split(':');
      if (state.activeCase.scope.kind === 'uncategorized' && sk === 'group') {
        const g = state.context.groups.find((x) => x.id === gid);
        if (!g?.is_personal && !confirm(`Move private case into "${g?.display_name || 'group'}"? Group members will gain access to its metadata and attachments.`)) {
          render();
          return;
        }
      }
      const updated = await api.moveScope(state.activeCase.id, {
        base_revision_id: state.activeCase.revision_id,
        scope: { kind: sk, group_id: gid || undefined },
      });
      await openCase(updated.id);
      toast('Moved record scope');
      return;
    }
    if (t.id === 'allocScopeSelect') {
      const existingParticipants = buildSplitParticipants({ ...state.activeCase, facts: state.draftFacts }, state.auth?.actor, state.context);
      state.allocScope = t.value;
      if (t.value === 'whole') {
        for (const ln of state.draftFacts.lines || []) ln.allocations = [];
        if (existingParticipants.length) addSplitParticipants(state.draftFacts, 'whole', existingParticipants);
      } else {
        state.draftFacts.allocations = [];
        if (existingParticipants.length && (state.draftFacts.lines || []).length) {
          addSplitParticipants(state.draftFacts, 'per_line', existingParticipants);
        }
      }
      render();
      return;
    }
    const d = t.dataset;
    if (d.lnAsset !== undefined) {
      const ln = state.draftFacts.lines[Number(d.lnAsset)];
      state.draftFacts.asset_proposals = state.draftFacts.asset_proposals || [];
      let ap = state.draftFacts.asset_proposals.find((p) => p.line_id === ln.id);
      if (t.checked) {
        if (!ap) {
          ap = { line_id: ln.id, promote: true, name: ln.description || 'New asset', owner: { kind: 'member', id: state.auth.actor.account_id } };
          state.draftFacts.asset_proposals.push(ap);
        } else {
          ap.promote = true;
        }
      } else if (ap) {
        ap.promote = false;
      }
      render();
      return;
    }
    if (d.apOwner) {
      const [kind, id] = t.value.split(':');
      const ap = (state.draftFacts.asset_proposals || []).find((p) => p.line_id === d.apOwner);
      if (ap) ap.owner = { kind, id: id || undefined };
      return;
    }
    if (d.fnParty !== undefined) {
      const [kind, id] = t.value.split(':');
      state.draftFacts.funding[Number(d.fnParty)].payer = { kind, id: id || undefined };
      return;
    }
    if (d.fnProv !== undefined) {
      state.draftFacts.funding[Number(d.fnProv)].provenance = t.value;
      return;
    }
    if (d.waMethod) {
      setWholeAlloc(d.waMethod, t.value, null);
      return;
    }
    if (d.laMethod) {
      const [li, pk] = d.laMethod.split('|');
      setLineAlloc(Number(li), pk, t.value, null);
      return;
    }
  } catch (err) {
    handleErr(err);
  }
});

document.addEventListener('keydown', async (e) => {
  if (state.page === 'detail' && e.key.toLowerCase() === 'j' && !['INPUT', 'TEXTAREA', 'SELECT'].includes(e.target.tagName)) {
    e.preventDefault();
    await openNextOrInbox(state.activeCase?.id);
  }
});

document.getElementById('credential-secret-dialog')?.addEventListener('close', clearSecretDialog);

const handlePossibleSessionChange = () => {
  if (state.auth) {
    syncSessionState(true).catch(() => {});
  }
};
window.addEventListener('focus', handlePossibleSessionChange);
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible') handlePossibleSessionChange();
});
authChannel?.addEventListener('message', (e) => {
  if (e.data?.type === 'session_changed') handlePossibleSessionChange();
});

(async () => {
  try {
    await refreshAuthAndContext();
    if (state.auth?.authenticated) {
      if (await resolvePendingDeepLink()) {
        return;
      }
      if (window.location.pathname === '/app') {
        const qp = new URLSearchParams(window.location.search);
        const view = qp.get('view');
        const gid = qp.get('group');
        const allowedViews = new Set(['upload', 'inventory', 'contacts', 'vendors', 'rules', 'connections', 'settings', 'inbox', 'records', 'uncat']);
        if (gid) {
          state.page = 'group';
          state.groupId = gid;
        } else if (view && allowedViews.has(view)) {
          state.page = view;
        }
      }
      await loadCurrentViewData();
    }
    render();
  } catch (err) {
    $('#root').innerHTML = `<div class="empty">Failed to initialize: ${esc(err.message)}</div>`;
  }
})();
