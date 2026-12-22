export const esc = (s) =>
  String(s ?? '').replace(/[&<>"']/g, (c) => ({
    '&': '&amp;',
    '<': '&lt;',
    '>': '&gt;',
    '"': '&quot;',
    "'": '&#39;',
  }[c]));

export const CURRENCY_EXP = {
  JPY: 0,
  KRW: 0,
  VND: 0,
  KWD: 3,
  BHD: 3,
  OMR: 3,
  JOD: 3,
};

export const expOf = (c) => CURRENCY_EXP[(c || 'AUD').toUpperCase()] ?? 2;

export function formatMinor(minor, currency = 'AUD') {
  if (minor === null || minor === undefined) return '—';
  const exp = expOf(currency);
  const neg = minor < 0;
  const abs = Math.abs(Number(minor));
  const div = Math.pow(10, exp);
  const whole = Math.floor(abs / div);
  const frac = exp > 0 ? '.' + String(abs % div).padStart(exp, '0') : '';
  return `${neg ? '-' : ''}${currency} ${whole}${frac}`;
}

export function minorToInput(minor, currency = 'AUD') {
  if (minor === null || minor === undefined) return '';
  const exp = expOf(currency);
  const neg = minor < 0;
  const abs = Math.abs(Number(minor));
  const div = Math.pow(10, exp);
  const whole = Math.floor(abs / div);
  const frac = exp > 0 ? '.' + String(abs % div).padStart(exp, '0') : '';
  return `${neg ? '-' : ''}${whole}${frac}`;
}

export function inputToMinor(str, currency = 'AUD') {
  const s = String(str ?? '').trim();
  if (!s) return null;
  const exp = expOf(currency);
  const m = s.match(/^(-?)(\d+)(?:\.(\d+))?$/);
  if (!m) return NaN;
  const neg = m[1] === '-';
  const whole = Number(m[2]);
  const fracRaw = m[3] || '';
  if (fracRaw.length > exp) return NaN;
  const frac = Number(fracRaw.padEnd(exp, '0') || '0');
  const total = whole * Math.pow(10, exp) + frac;
  return neg ? -total : total;
}

export function buildGroupTreeRows(groups, parentId = null, depth = 0) {
  const children = (groups || []).filter((g) => (g.parent_id || null) === parentId);
  const rows = [];
  for (const g of children) {
    rows.push({ group: g, depth });
    rows.push(...buildGroupTreeRows(groups, g.id, depth + 1));
  }
  return rows;
}

export function buildPartyOptions(c, authActor, ctx) {
  const out = [];
  const seen = new Set();
  const add = (kind, id, label) => {
    const k = `${kind}:${id}`;
    if (seen.has(k)) return;
    seen.add(k);
    out.push({ kind, id, label, key: k });
  };
  if (authActor) add('member', authActor.account_id, `${authActor.display_name} (You)`);
  if (c?.scope?.kind === 'group') {
    const g = (ctx?.groups || []).find((x) => x.id === c.scope.group_id);
    if (g) {
      for (const m of g.members || []) {
        add(m.party_kind, m.party_id, m.display_name);
      }
      add('group', g.id, `${g.display_name} (Group)`);
    }
  }
  for (const ct of ctx?.contacts || []) {
    add('contact', ct.id, `${ct.display_name} (Contact)`);
  }
  for (const pc of c?.facts?.proposed_contacts || []) {
    if (!pc.resolved_contact_id && pc.temp_id && pc.display_name) {
      add('contact', pc.temp_id, `${pc.display_name} (Proposed contact)`);
    }
  }
  add('unknown', '', 'Unknown');
  return out;
}

export function buildGroupShorthandMembers(groupId, authActor, ctx) {
  if (!groupId) return [];
  const g = (ctx?.groups || []).find((x) => x.id === groupId);
  if (!g) return [];
  return (g.members || []).map((m) => ({
    kind: m.party_kind,
    id: m.party_id,
    label: m.account_id === authActor?.account_id ? `${m.display_name} (You)` : m.display_name,
    key: `${m.party_kind}:${m.party_id}`,
  }));
}

function resolveParticipantLabel(ref, authActor, ctx, proposedByTempId) {
  if (ref.kind === 'member' && ref.id === authActor?.account_id) {
    return `${authActor.display_name} (You)`;
  }
  if (ref.kind === 'contact') {
    const pc = proposedByTempId.get(ref.id);
    if (pc) return `${pc.display_name} (Proposed contact)`;
    const ct = (ctx?.contacts || []).find((x) => x.id === ref.id);
    if (ct) return `${ct.display_name} (Contact)`;
  }
  for (const g of ctx?.groups || []) {
    if (ref.kind === 'group' && g.id === ref.id) return `${g.display_name} (Group)`;
    const m = (g.members || []).find((x) => x.party_kind === ref.kind && x.party_id === ref.id);
    if (m) return m.account_id === authActor?.account_id ? `${m.display_name} (You)` : m.display_name;
  }
  return ref.label || ref.id || 'Unknown';
}

export function buildSplitParticipants(c, authActor, ctx) {
  const f = c?.facts;
  if (!f) return [];
  const proposedByTempId = new Map(
    (f.proposed_contacts || [])
      .filter((pc) => !pc.resolved_contact_id && pc.temp_id && pc.display_name)
      .map((pc) => [pc.temp_id, pc]),
  );
  const out = [];
  const seen = new Set();
  const pushRef = (ref) => {
    if (!ref?.kind || !ref?.id) return;
    const key = `${ref.kind}:${ref.id}`;
    if (seen.has(key)) return;
    seen.add(key);
    out.push({
      kind: ref.kind,
      id: ref.id,
      label: resolveParticipantLabel(ref, authActor, ctx, proposedByTempId),
      key,
    });
  };
  for (const a of f.allocations || []) pushRef(a.participant);
  for (const ln of f.lines || []) {
    for (const a of ln.allocations || []) pushRef(a.participant);
  }
  return out;
}

export function addSplitParticipants(facts, allocScope, participants) {
  if (!facts) return facts;
  facts.split_enabled = true;
  const list = Array.isArray(participants) ? participants : [];
  if (allocScope === 'whole') {
    facts.allocations = Array.isArray(facts.allocations) ? facts.allocations : [];
    for (const p of list) {
      const key = p.key || `${p.kind}:${p.id}`;
      if (!facts.allocations.some((x) => `${x.participant?.kind}:${x.participant?.id}` === key)) {
        facts.allocations.push({
          participant: { kind: p.kind, id: p.id },
          method: 'shares',
          value: '1',
        });
      }
    }
  } else {
    facts.lines = Array.isArray(facts.lines) ? facts.lines : [];
    for (const ln of facts.lines) {
      ln.allocations = Array.isArray(ln.allocations) ? ln.allocations : [];
      for (const p of list) {
        const key = p.key || `${p.kind}:${p.id}`;
        if (!ln.allocations.some((x) => `${x.participant?.kind}:${x.participant?.id}` === key)) {
          ln.allocations.push({
            participant: { kind: p.kind, id: p.id },
            line_id: ln.id,
            method: 'shares',
            value: '1',
          });
        }
      }
    }
  }
  return facts;
}

export function removeSplitParticipant(facts, allocScope, partyKey) {
  if (!facts || !partyKey) return facts;
  const keep = (x) => `${x.participant?.kind}:${x.participant?.id}` !== partyKey;
  if (allocScope === 'whole') {
    facts.allocations = (facts.allocations || []).filter(keep);
  } else {
    for (const ln of facts.lines || []) {
      ln.allocations = (ln.allocations || []).filter(keep);
    }
  }
  return facts;
}

export function buildSplitMembers(c, authActor, ctx) {
  if (c?.scope?.kind === 'group') {
    const members = buildGroupShorthandMembers(c.scope.group_id, authActor, ctx);
    if (members.length) return members;
  }
  return buildSplitParticipants(c, authActor, ctx);
}

export function upsertAllocationList(allocs, partyKey, method, value, lineId = null) {
  const [kind, id] = partyKey.split(':');
  const next = Array.isArray(allocs) ? allocs : [];
  let entry = next.find((x) => `${x.participant?.kind}:${x.participant?.id}` === partyKey);
  if (!entry) {
    entry = {
      participant: { kind, id },
      method: method || 'shares',
      value: value ?? '0',
      ...(lineId ? { line_id: lineId } : {}),
    };
    next.push(entry);
  }
  if (method !== null) entry.method = method;
  if (value !== null) entry.value = value;
  return next;
}

// A queue request includes only changed facts. With no changes or feedback, QueueAI
// keeps the existing initial task (including a worker's current lease).
export function buildAIQueueRequest(c, draftFacts, comment = '') {
  const request = { base_revision_id: c.revision_id };
  if (draftFacts != null && JSON.stringify(draftFacts) !== JSON.stringify(c.facts)) {
    request.facts = draftFacts;
  }
  const feedback = comment.trim();
  if (feedback) request.comment = feedback;
  return request;
}

export function deriveReviewActions(c) {
  if (!c) {
    return {
      statusBanner: null,
      primaryAction: null,
      secondaryActions: [],
      showOverride: false,
      requiresSkipAIOnApprove: false,
    };
  }
  const mode = c.processing_mode || 'normal';
  const appState = c.approval_state || 'draft';
  const isApproved = appState === 'approved' || appState === 'approved_with_discrepancy';
  const isArchived = appState === 'archived';
  const hasAIProposal = Boolean(c.has_ai_proposal);
  const aiStatus = c.ai_status || 'not_queued';
  const activeTask = c.pending_ai_task || null;
  const hasDiscrepancies = (c.validation?.discrepancies?.length || 0) > 0;

  if (isArchived) {
    return {
      statusBanner: 'Archived case (original evidence and revisions preserved).',
      primaryAction: null,
      secondaryActions: [],
      showOverride: false,
      requiresSkipAIOnApprove: false,
    };
  }

  if (mode === 'human_only') {
    return {
      statusBanner: 'Human-only mode: concealed from AI agents.',
      primaryAction: { id: 'approveBtn', label: 'Approve & next', kind: 'approve' },
      secondaryActions: [],
      showOverride: hasDiscrepancies,
      requiresSkipAIOnApprove: false,
    };
  }

  if (isApproved) {
    const taskActive = aiStatus === 'queued' || aiStatus === 'in_progress';
    return {
      statusBanner: taskActive
        ? aiStatus === 'in_progress'
          ? 'AI enhancement is in progress.'
          : 'Queued for AI enhancement.'
        : null,
      primaryAction: { id: 'approveBtn', label: 'Approve & next', kind: 'approve' },
      secondaryActions: taskActive
        ? []
        : [{ id: 'queueAIBtn', label: 'Request AI enhancement', kind: 'queue_ai' }],
      showOverride: hasDiscrepancies,
      requiresSkipAIOnApprove: false,
    };
  }

  if (!hasAIProposal) {
    if (mode === 'human_first' && !c.ai_released) {
      return {
        statusBanner: 'Held in Human-first mode until released to AI.',
        primaryAction: { id: 'releaseAINextBtn', label: 'Release to AI & next', kind: 'release_ai' },
        secondaryActions: [{ id: 'approveSkipAIBtn', label: 'Approve & skip AI', kind: 'approve_skip_ai' }],
        showOverride: hasDiscrepancies,
        requiresSkipAIOnApprove: true,
      };
    }

    if (activeTask || aiStatus === 'queued' || aiStatus === 'in_progress') {
      const waitMsg =
        aiStatus === 'in_progress'
          ? 'Initial AI processing is in progress.'
          : 'Awaiting initial AI processing.';
      return {
        statusBanner: waitMsg,
        primaryAction: { id: 'saveDraftNextBtn', label: 'Save draft & next', kind: 'save_draft_next' },
        secondaryActions: [{ id: 'approveSkipAIBtn', label: 'Approve & skip AI', kind: 'approve_skip_ai' }],
        showOverride: hasDiscrepancies,
        requiresSkipAIOnApprove: true,
      };
    }

    return {
      statusBanner: 'Initial AI processing has not been queued yet.',
      primaryAction: { id: 'queueAIBtn', label: 'Add to AI queue', kind: 'queue_ai' },
      secondaryActions: [{ id: 'approveSkipAIBtn', label: 'Approve & skip AI', kind: 'approve_skip_ai' }],
      showOverride: hasDiscrepancies,
      requiresSkipAIOnApprove: true,
    };
  }

  const redoActive = Boolean(activeTask) || aiStatus === 'queued' || aiStatus === 'in_progress';
  return {
    statusBanner: redoActive
      ? aiStatus === 'in_progress'
        ? 'AI redo is in progress.'
        : 'AI redo is queued.'
      : null,
    primaryAction: { id: 'approveBtn', label: 'Approve & next', kind: 'approve' },
    secondaryActions: redoActive
      ? []
      : [{ id: 'queueAIBtn', label: 'Request AI redo', kind: 'queue_ai' }],
    showOverride: hasDiscrepancies,
    requiresSkipAIOnApprove: false,
  };
}

export function authMethodLabel(method) {
  switch (method) {
    case 'none':
      return 'Public sign-in (PKCE, no secret)';
    case 'client_secret_basic':
      return 'Confidential app (HTTP Basic secret)';
    case 'client_secret_post':
      return 'Confidential app (POST secret)';
    default:
      return String(method || 'Unknown');
  }
}

export function renderRedirectURIRows(prefix, uris = ['']) {
  const list = Array.isArray(uris) && uris.length ? uris : [''];
  return list.map((uri, idx) => `
    <div class="redirect-uri-row" data-redirect-row="${esc(prefix)}">
      <input type="url" class="${esc(prefix)}-redirect-uri" value="${esc(uri)}" placeholder="https://oauth-redirect.googleusercontent.com/r/..." aria-label="Redirect URI ${idx + 1}">
      <button type="button" data-remove-redirect-row="${esc(prefix)}">Remove</button>
    </div>`).join('');
}

export function renderPermissionFields(policy, prefix, groups, oauth = false, initial = null) {
  const scopes = (oauth ? policy.oauth_scopes : policy.agent_scopes).filter((scope) => scope !== 'human:approve' && scope !== 'offline_access');
  const stories = policy.stories || [];
  const initScopes = new Set(initial?.scopes || []);
  const checkedStories = new Set();
  const coveredByStories = new Set();
  if (initial) {
    for (const story of stories) {
      if (story.implemented && story.scopes?.length && story.scopes.every((sc) => initScopes.has(sc))) {
        checkedStories.add(story.id);
        for (const sc of story.scopes) coveredByStories.add(sc);
      }
    }
  } else {
    for (const story of stories) {
      if (story.implemented && story.default) checkedStories.add(story.id);
    }
  }
  const groupMode = initial?.group_access_mode || (initial ? 'none' : 'all');
  const selectedGroups = Array.isArray(initial?.allowed_group_ids) ? initial.allowed_group_ids : [];
  const allowUncat = initial ? Boolean(initial.allow_uncategorized) : true;
  const allDataChecked = initial ? (groupMode === 'all' && allowUncat) : true;
  const hasLegacyRestriction = Boolean(initial && !allDataChecked && (groupMode !== 'none' || allowUncat));
  const legacyText = hasLegacyRestriction ? credentialBoundaryText(initial, groups) : '';
  const offlineChecked = Boolean(initial?.offline_access || (initial && initScopes.has('offline_access')));

  return `
    <div class="stack" style="gap:6px">
      <small><b>What this assistant can do</b></small>
      ${stories.map((story) => `
        <label class="check-row" style="font-size:0.86rem">
          <input type="checkbox" class="${prefix}-story" value="${esc(story.id)}" ${story.implemented ? (checkedStories.has(story.id) ? 'checked' : '') : 'disabled'}>
          <span><strong>${esc(story.label)}</strong>${story.implemented ? '' : ' (planned)'} — ${esc(story.description)}<br><small>${esc(story.restrictions)}</small></span>
        </label>`).join('')}
    </div>
    <div class="stack" style="gap:6px">
      <small><b>Data access</b></small>
      <label class="check-row" style="font-size:0.86rem">
        <input type="checkbox" id="${prefix}DataAccessAll" ${allDataChecked ? 'checked' : ''}>
        <span><strong>Access all my groups, contacts and merchants</strong><br><small>Includes your own private Uncategorized records and groups you can access, within your account's visibility rights. Human-only and unreleased human-first records remain concealed.</small></span>
      </label>
      ${hasLegacyRestriction ? `<div class="callout" id="${prefix}LegacyBoundary" data-group-mode="${esc(groupMode)}" data-group-ids="${esc(selectedGroups.join(','))}" data-allow-uncat="${allowUncat ? 'true' : 'false'}"><small><strong>Existing restricted boundary preserved:</strong> ${esc(legacyText)}. Leave the box above unchecked to keep this restriction, or check it to explicitly broaden access.</small></div>` : ''}
      ${oauth ? `<label class="check-row"><input type="checkbox" id="${prefix}Offline" ${offlineChecked ? 'checked' : ''}> <span>Allow persistent OAuth access if consented (offline_access)</span></label>` : ''}
    </div>
    <details>
      <summary>Advanced: extra or custom machine scopes</summary>
      <div class="row wrap" style="gap:10px;margin-top:6px">
        ${scopes.map((scope) => `<label class="check-row"><input type="checkbox" class="${prefix}-scope" value="${esc(scope)}" ${initial && initScopes.has(scope) && !coveredByStories.has(scope) ? 'checked' : ''}> <code>${esc(scope)}</code></label>`).join('')}
      </div>
    </details>`;
}

export function credentialBoundaryText(credential, groups) {
  const mode = credential.group_access_mode;
  const groupNames = (credential.allowed_group_ids || []).map((id) => groups.find((group) => group.id === id)?.display_name || id);
  if ((mode === 'all' || (!mode && groupNames.length === 0)) && credential.allow_uncategorized) {
    return 'All my groups, contacts and merchants (incl. private)';
  }
  const groupAccess = mode === 'none' ? 'No groups' : groupNames.length ? groupNames.join(', ') : 'All accessible groups';
  return `${groupAccess} / ${credential.allow_uncategorized ? 'Uncategorized allowed' : 'No Uncategorized'}`;
}

/**
 * Builds credential-free AI connection metadata and diagnostic checks for the AI Connections & MCP page.
 * @param {object} oauthStatus - auth.oauth object from /api/v1/auth/status
 * @param {string} currentOrigin - window.location.origin fallback for display only
 */
export function buildConnectionDiagnostics(oauthStatus, currentOrigin = '') {
  const oauth = oauthStatus || {};
  const enabled = Boolean(oauth.enabled && oauth.public_url);
  const allowDCR = Boolean(enabled && oauth.allow_dcr);
  const cimdSupported = Boolean(enabled && oauth.cimd_supported);
  const browserUrl = String(currentOrigin || oauth.public_url || 'http://127.0.0.1:8080').replace(/\/+$/, '');
  const base = enabled ? String(oauth.public_url).replace(/\/+$/, '') : browserUrl;
  const mcpUrl = enabled && oauth.mcp_url ? String(oauth.mcp_url) : `${base}/mcp`;
  const prmUrl = `${base}/.well-known/oauth-protected-resource/mcp`;
  const asUrl = `${base}/.well-known/oauth-authorization-server`;
  const openApiUrl = `${base}/openapi.yaml`;
  // Quote even configured paths so pasting commands into a shell treats URLs as data.
  const quote = (value) => "'" + value.replaceAll("'", "'\"'\"'") + "'";

  let recommendedMethod = 'local_or_configure';
  let statusSummary = 'Remote OAuth discovery is disabled because RECORDS_PUBLIC_URL is unset. Set it to your public HTTPS URL and restart Records.';
  if (enabled && (allowDCR || cimdSupported)) {
    recommendedMethod = 'dcr_url_only';
    statusSummary = 'Automatic OAuth registration establishes the client identity. User sign-in and consent are required for data access.';
  } else if (enabled) {
    recommendedMethod = 'manual_oauth';
    statusSummary = 'OAuth discovery is enabled for pre-registered clients. Automatic registration is disabled.';
  }
  const metadataExpected = enabled ? 'HTTP 200, JSON metadata' : 'HTTP 404 while OAuth is disabled';
  return {
    enabled, allowDCR, cimdSupported, recommendedMethod, statusSummary,
    browserUrl, openApiUrl, mcpUrl,
    discoveryUrls: {
      protectedResource: prmUrl,
      authorizationServer: asUrl,
      openidConfiguration: `${base}/.well-known/openid-configuration`,
    },
    diagnosticCommands: [
      { label: 'Protected resource metadata (RFC 9728)', command: `curl -sS -i -- ${quote(prmUrl)}`, expected: metadataExpected },
      { label: 'Authorization server metadata (RFC 8414)', command: `curl -sS -i -- ${quote(asUrl)}`, expected: metadataExpected },
      { label: 'Unauthenticated MCP challenge', command: `curl -sS -i -X POST -H "Content-Type: application/json" -d '{}' -- ${quote(mcpUrl)}`, expected: enabled ? 'HTTP 401 with WWW-Authenticate resource_metadata' : 'HTTP 401; OAuth discovery is disabled' },
    ],
  };
}

/**
 * Reports whether an API error represents a rejected/stale CSRF token.
 * @param {any} err
 */
export function isCSRFError(err) {
  if (!err || err.status !== 403) return false;
  if (err.code === 'csrf_invalid') return true;
  return /invalid or missing csrf token/i.test(String(err.message || ''));
}

/**
 * Classifies how browser authentication state changed across tabs.
 * @param {object|null} prevAuth
 * @param {object|null} nextAuth
 * @returns {'same'|'logged_out'|'account_switched'|'logged_in'}
 */
export function classifySessionTransition(prevAuth, nextAuth) {
  const wasAuth = Boolean(prevAuth?.authenticated);
  const isAuth = Boolean(nextAuth?.authenticated);
  if (!wasAuth && isAuth) return 'logged_in';
  if (wasAuth && !isAuth) return 'logged_out';
  if (wasAuth && isAuth) {
    const prevID = prevAuth?.actor?.account_id || '';
    const nextID = nextAuth?.actor?.account_id || '';
    if (prevID && nextID && prevID !== nextID) return 'account_switched';
  }
  return 'same';
}

/**
 * Reports whether a session transition must reload the document so all prior
 * account-specific state, cached records, dialogs, and pending operations are discarded.
 * @param {'same'|'logged_out'|'account_switched'|'logged_in'} transition
 */
export function shouldReloadOnSessionTransition(transition) {
  return transition === 'logged_out' || transition === 'account_switched';
}

/**
 * Renders the validation summary card for a case, separating blocking errors,
 * financial/completeness discrepancies, and advisory completeness warnings.
 * @param {object} c
 */
export function renderValidationCard(c) {
  const v = c?.validation || {};
  const errs = v.blocking_errors || [];
  const discs = v.discrepancies || [];
  const warns = v.warnings || [];
  if (!errs.length && !discs.length && !warns.length && !c?.financial_unresolved) {
    return `<div class="callout"><b>Validation clean.</b> Save draft to recompute after edits.</div>`;
  }
  return `
    <div class="card pad stack">
      <h3>Validation &amp; completeness</h3>
      ${c?.financial_unresolved ? `<div class="callout danger">This approved split record has unresolved financial discrepancies and is excluded from authoritative group balances until corrected.</div>` : ''}
      ${errs.length ? `<div class="callout danger"><b>Blocking errors:</b><ul>${errs.map((e) => `<li>${esc(e)}</li>`).join('')}</ul></div>` : ''}
      ${discs.length ? `<div class="callout warn"><b>Discrepancies:</b><ul style="margin:6px 0 0 18px">${discs.map((d) => `<li><b>${esc(d.code)}:</b> ${esc(d.message)} ${d.expected ? `(expected ${esc(d.expected)}, observed ${esc(d.observed)})` : ''}</li>`).join('')}</ul></div>` : ''}
      ${warns.length ? `<div class="callout"><b>Advisory completeness warnings (does not block approval):</b><ul style="margin:6px 0 0 18px">${warns.map((w) => `<li><b>${esc(w.code)}:</b> ${esc(w.message)}</li>`).join('')}</ul></div>` : ''}
    </div>
  `;
}

/**
 * Parses deep-link query parameters for opening a case (optionally in attach mode).
 * @param {string} search
 * @returns {{ caseId: string, attachMode: boolean } | null}
 */
export function parseDeepLink(search) {
  const params = new URLSearchParams(search || '');
  const caseId = (params.get('case') || '').trim();
  if (!caseId) return null;
  return {
    caseId,
    attachMode: params.get('action') === 'attach',
  };
}

/**
 * Renders the mobile-friendly attach-original-receipt banner on a case detail view.
 * @param {object} c
 * @param {boolean} attachMode
 */
export function renderAttachEvidenceBanner(c, attachMode) {
  const atts = c?.attachments || [];
  const originals = atts.filter((a) => a.role === 'original');
  const previews = atts.filter((a) => a.role === 'preview');
  if (originals.length === 0) {
    if (!attachMode && previews.length === 0) {
      return '';
    }
    let heading = 'Original receipt not attached yet.';
    if (attachMode && previews.length > 0) {
      heading = 'Original receipt not attached yet (preview only).';
    } else if (!attachMode && previews.length > 0) {
      heading = 'Preview attached, but original receipt is missing.';
    }
    return `
      <div class="callout warn" style="margin-bottom:12px;display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:10px">
        <div><b>${heading}</b> Upload the original photo or PDF here to attach it to this case without creating a duplicate. Your extracted facts and review status will be preserved.</div>
        <label class="btn primary" style="cursor:pointer;display:inline-flex;align-items:center;gap:6px"><input type="file" id="attachOriginalBannerInput" accept="image/*,application/pdf" class="hidden">Attach original receipt</label>
      </div>
    `;
  }
  if (attachMode) {
    const previewSuffix = previews.length ? `, ${previews.length} preview${previews.length === 1 ? '' : 's'}` : '';
    return `
      <div class="callout" style="margin-bottom:12px;display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:10px">
        <div><b>Original evidence attached (${originals.length} original file${originals.length === 1 ? '' : 's'}${previewSuffix}).</b> All extracted facts are preserved.</div>
        <label class="btn" style="cursor:pointer;display:inline-flex;align-items:center;gap:6px"><input type="file" id="attachOriginalBannerInput" accept="image/*,application/pdf" class="hidden">Attach another scan/page</label>
      </div>
    `;
  }
  return '';
}
