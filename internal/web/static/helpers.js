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
  add('unknown', '', 'Unknown');
  return out;
}

export function buildSplitMembers(c, authActor, ctx) {
  if (!c || c.scope?.kind !== 'group') return [];
  const g = (ctx?.groups || []).find((x) => x.id === c.scope.group_id);
  if (!g) return [];
  return (g.members || []).map((m) => ({
    kind: m.party_kind,
    id: m.party_id,
    label: m.account_id === authActor?.account_id ? `${m.display_name} (You)` : m.display_name,
    key: `${m.party_kind}:${m.party_id}`,
  }));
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

/**
 * Builds credential-free AI connection metadata and diagnostic checks for the AI Connections & MCP page.
 * @param {object} oauthStatus - auth.oauth object from /api/v1/auth/status
 * @param {string} currentOrigin - window.location.origin fallback for display only
 */
export function buildConnectionDiagnostics(oauthStatus, currentOrigin = '') {
  const oauth = oauthStatus || {};
  const enabled = Boolean(oauth.enabled && oauth.public_url);
  const allowDCR = Boolean(enabled && oauth.allow_dcr);
  const base = (enabled ? String(oauth.public_url) : String(currentOrigin || 'http://127.0.0.1:8080')).replace(/\/+$/, '');
  const mcpUrl = enabled && oauth.mcp_url ? String(oauth.mcp_url) : `${base}/mcp`;
  const prmUrl = `${base}/.well-known/oauth-protected-resource/mcp`;
  const asUrl = `${base}/.well-known/oauth-authorization-server`;
  const openApiUrl = `${base}/openapi.yaml`;

  let recommendedMethod = 'local_or_configure';
  let statusSummary = 'Remote OAuth discovery is disabled because RECORDS_PUBLIC_URL is not configured. Set RECORDS_PUBLIC_URL to your public HTTPS origin and restart Records.';
  if (enabled && allowDCR) {
    recommendedMethod = 'dcr_url_only';
    statusSummary = 'Automatic URL-only OAuth onboarding (DCR) is enabled. Registration is NOT anonymous access — interactive user sign-in and consent are always required.';
  } else if (enabled) {
    recommendedMethod = 'manual_oauth';
    statusSummary = 'OAuth 2.1 discovery is enabled for pre-registered clients (manual App ID and Client Secret). Automatic DCR is disabled.';
  }

  return {
    enabled,
    allowDCR,
    recommendedMethod,
    statusSummary,
    browserUrl: base,
    openApiUrl,
    mcpUrl,
    discoveryUrls: {
      protectedResource: prmUrl,
      authorizationServer: asUrl,
      openidConfiguration: `${base}/.well-known/openid-configuration`,
    },
    diagnosticCommands: [
      { label: 'Protected resource metadata (RFC 9728)', command: `curl -fsS ${prmUrl}` },
      { label: 'Authorization server metadata (RFC 8414)', command: `curl -fsS ${asUrl}` },
      { label: 'Unauthenticated /mcp 401 challenge', command: `curl -sS -i -X POST ${mcpUrl} -H "Content-Type: application/json" -d '{}'` },
    ],
  };
}
