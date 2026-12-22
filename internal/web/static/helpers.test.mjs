import test from 'node:test';
import assert from 'node:assert/strict';
import {
  esc,
  expOf,
  formatMinor,
  minorToInput,
  inputToMinor,
  buildGroupTreeRows,
  buildPartyOptions,
  buildGroupShorthandMembers,
  buildSplitParticipants,
  addSplitParticipants,
  removeSplitParticipant,
  buildSplitMembers,
  upsertAllocationList,
  deriveReviewActions,
  buildAIQueueRequest,
  renderPermissionFields,
  renderRedirectURIRows,
  authMethodLabel,
  credentialBoundaryText,
  buildConnectionDiagnostics,
  isCSRFError,
  classifySessionTransition,
  shouldReloadOnSessionTransition,
  renderValidationCard,
  parseDeepLink,
  renderAttachEvidenceBanner,
} from './helpers.js';

test('currency formatting and parsing across exponents', () => {
  assert.equal(expOf('AUD'), 2);
  assert.equal(expOf('jpy'), 0);
  assert.equal(expOf('KWD'), 3);

  assert.equal(formatMinor(8640, 'AUD'), 'AUD 86.40');
  assert.equal(formatMinor(-150, 'USD'), '-USD 1.50');
  assert.equal(formatMinor(1200, 'JPY'), 'JPY 1200');
  assert.equal(formatMinor(null, 'AUD'), '—');

  assert.equal(minorToInput(8640, 'AUD'), '86.40');
  assert.equal(minorToInput(1200, 'JPY'), '1200');
  assert.equal(minorToInput(null, 'AUD'), '');

  assert.equal(inputToMinor('86.40', 'AUD'), 8640);
  assert.equal(inputToMinor('-5.25', 'AUD'), -525);
  assert.equal(inputToMinor('1200', 'JPY'), 1200);
  assert.equal(inputToMinor('', 'AUD'), null);
  assert.ok(Number.isNaN(inputToMinor('12.345', 'AUD')));
  assert.equal(inputToMinor('12.345', 'KWD'), 12345);
});

test('esc escapes HTML special characters', () => {
  assert.equal(esc('<script>"\'&'), '&lt;script&gt;&quot;&#39;&amp;');
  assert.equal(esc(null), '');
});

test('buildGroupTreeRows preserves parent-child depth ordering', () => {
  const groups = [
    { id: 'p', display_name: 'Personal', parent_id: null },
    { id: 'h', display_name: 'Household', parent_id: null },
    { id: 'k', display_name: 'Kitchen', parent_id: 'h' },
    { id: 'a', display_name: 'Appliances', parent_id: 'k' },
  ];
  const rows = buildGroupTreeRows(groups);
  assert.deepEqual(
    rows.map((r) => [r.group.id, r.depth]),
    [
      ['p', 0],
      ['h', 0],
      ['k', 1],
      ['a', 2],
    ],
  );
});

test('buildPartyOptions and buildSplitMembers reflect scope and viewer', () => {
  const actor = { account_id: 'acc-1', display_name: 'You' };
  const ctx = {
    groups: [
      {
        id: 'grp-1',
        display_name: 'With Alex',
        members: [
          { account_id: 'acc-1', party_kind: 'member', party_id: 'acc-1', display_name: 'You' },
          { account_id: 'acc-2', party_kind: 'member', party_id: 'acc-2', display_name: 'Alex' },
        ],
      },
    ],
    contacts: [{ id: 'ct-1', display_name: 'Sam' }],
  };
  const groupCase = { scope: { kind: 'group', group_id: 'grp-1' } };

  const opts = buildPartyOptions(groupCase, actor, ctx);
  assert.equal(opts.some((o) => o.key === 'member:acc-1' && o.label === 'You (You)'), true);
  assert.equal(opts.some((o) => o.key === 'member:acc-2' && o.label === 'Alex'), true);
  assert.equal(opts.some((o) => o.key === 'group:grp-1'), true);
  assert.equal(opts.some((o) => o.key === 'contact:ct-1'), true);
  assert.equal(opts.at(-1).key, 'unknown:');

  const members = buildSplitMembers(groupCase, actor, ctx);
  assert.deepEqual(
    members.map((m) => m.label),
    ['You (You)', 'Alex'],
  );
  assert.deepEqual(buildSplitMembers({ scope: { kind: 'uncategorized' } }, actor, ctx), []);

  // Filing-independent helpers: group shorthand, proposed contacts, add/remove participants.
  const privCase = {
    scope: { kind: 'uncategorized' },
    facts: {
      lines: [{ id: 'ln-1', description: 'Dinner', allocations: [] }],
      proposed_contacts: [{ temp_id: 'prop-1', display_name: 'Pat' }],
    },
  };
  const privOpts = buildPartyOptions(privCase, actor, ctx);
  assert.equal(privOpts.some((o) => o.key === 'contact:prop-1' && o.label === 'Pat (Proposed contact)'), true);

  const expanded = buildGroupShorthandMembers('grp-1', actor, ctx);
  assert.deepEqual(expanded.map((m) => m.key), ['member:acc-1', 'member:acc-2']);
  assert.equal(privCase.scope.kind, 'uncategorized');

  addSplitParticipants(privCase.facts, 'whole', [
    ...expanded,
    { kind: 'contact', id: 'ct-1', key: 'contact:ct-1' },
    { kind: 'contact', id: 'prop-1', key: 'contact:prop-1' },
  ]);
  assert.equal(privCase.facts.split_enabled, true);
  assert.equal(privCase.facts.allocations.length, 4);
  // Adding the same participant again does not duplicate.
  addSplitParticipants(privCase.facts, 'whole', [{ kind: 'contact', id: 'ct-1', key: 'contact:ct-1' }]);
  assert.equal(privCase.facts.allocations.length, 4);

  const active = buildSplitParticipants(privCase, actor, ctx);
  assert.deepEqual(active.map((p) => p.label), ['You (You)', 'Alex', 'Sam (Contact)', 'Pat (Proposed contact)']);

  removeSplitParticipant(privCase.facts, 'whole', 'member:acc-2');
  assert.equal(privCase.facts.allocations.length, 3);
  assert.equal(buildSplitParticipants(privCase, actor, ctx).some((p) => p.key === 'member:acc-2'), false);
  // Per-line add/remove keeps existing line structure intact.
  privCase.facts.allocations = [];
  addSplitParticipants(privCase.facts, 'per_line', [{ kind: 'member', id: 'acc-1' }, { kind: 'contact', id: 'ct-1' }]);
  assert.equal(privCase.facts.lines[0].allocations.length, 2);
  removeSplitParticipant(privCase.facts, 'per_line', 'contact:ct-1');
  assert.equal(privCase.facts.lines[0].allocations.length, 1);
});

test('upsertAllocationList adds and updates entries for whole and line scopes', () => {
  const list = upsertAllocationList([], 'member:acc-1', 'percent', '60');
  upsertAllocationList(list, 'member:acc-1', null, '70');
  upsertAllocationList(list, 'member:acc-2', 'percent', '30', 'line-1');
  assert.equal(list.length, 2);
  assert.equal(list[0].method, 'percent');
  assert.equal(list[0].value, '70');
  assert.equal(list[1].line_id, 'line-1');
});

test('deriveReviewActions covers Issue #12 triage, waiting, release, redo, and human_only matrix', () => {
  // 1. Fresh Normal capture waiting in AI queue -> no Request AI redo, no duplicate Add button, explicit Approve & skip AI.
  const freshNormal = deriveReviewActions({
    processing_mode: 'normal',
    approval_state: 'draft',
    ai_released: true,
    has_ai_proposal: false,
    ai_status: 'queued',
    pending_ai_task: { id: 't1', kind: 'triage', state: 'queued' },
  });
  assert.match(freshNormal.statusBanner, /Awaiting initial AI/);
  assert.deepEqual(freshNormal.primaryAction, { id: 'saveDraftNextBtn', label: 'Save draft & next', kind: 'save_draft_next' });
  assert.deepEqual(
    freshNormal.secondaryActions.map((a) => a.id),
    ['approveSkipAIBtn'],
  );
  assert.equal(freshNormal.requiresSkipAIOnApprove, true);

  // Initial AI processing in progress and released human-first use the same primary action.
  for (const processing_mode of ['normal', 'human_first']) {
    const waiting = deriveReviewActions({
      processing_mode,
      approval_state: 'draft',
      ai_released: true,
      has_ai_proposal: false,
      ai_status: 'in_progress',
      pending_ai_task: { id: 't1', kind: 'triage', state: 'leased' },
    });
    assert.equal(waiting.primaryAction?.id, 'saveDraftNextBtn');
    assert.equal(waiting.secondaryActions[0]?.id, 'approveSkipAIBtn');
  }

  // 2. Normal unapproved without open task or AI proposal -> offers Add to AI queue + Approve & skip AI.
  const unqueuedNormal = deriveReviewActions({
    processing_mode: 'normal',
    approval_state: 'pending_review',
    ai_released: true,
    has_ai_proposal: false,
    ai_status: 'not_queued',
    pending_ai_task: null,
  });
  assert.equal(unqueuedNormal.primaryAction?.label, 'Add to AI queue');
  assert.equal(unqueuedNormal.secondaryActions[0]?.label, 'Approve & skip AI');

  // 3. Human-first unreleased -> primary Release to AI & next + explicit Approve & skip AI.
  const hfUnreleased = deriveReviewActions({
    processing_mode: 'human_first',
    approval_state: 'draft',
    ai_released: false,
    has_ai_proposal: false,
    ai_status: 'awaiting_release',
  });
  assert.equal(hfUnreleased.primaryAction?.id, 'releaseAINextBtn');
  assert.equal(hfUnreleased.primaryAction?.label, 'Release to AI & next');
  assert.equal(hfUnreleased.secondaryActions[0]?.id, 'approveSkipAIBtn');

  // 4. Human-only -> only Approve & next, never AI buttons.
  const humanOnly = deriveReviewActions({
    processing_mode: 'human_only',
    approval_state: 'pending_review',
    has_ai_proposal: false,
    ai_status: 'disabled',
  });
  assert.equal(humanOnly.primaryAction?.id, 'approveBtn');
  assert.equal(humanOnly.secondaryActions.length, 0);
  assert.equal(humanOnly.requiresSkipAIOnApprove, false);

  // 5. After actual AI proposal -> Approve & next + Request AI redo.
  const withProposal = deriveReviewActions({
    processing_mode: 'normal',
    approval_state: 'pending_review',
    ai_released: true,
    has_ai_proposal: true,
    has_pending_proposal: true,
    ai_status: 'proposal_ready',
    validation: { discrepancies: [{ code: 'mismatch' }] },
  });
  assert.equal(withProposal.primaryAction?.id, 'approveBtn');
  assert.equal(withProposal.secondaryActions[0]?.label, 'Request AI redo');
  assert.equal(withProposal.showOverride, true);
  assert.equal(withProposal.requiresSkipAIOnApprove, false);

  // 6. Approved record -> Approve & next + Request AI enhancement.
  const approved = deriveReviewActions({
    processing_mode: 'normal',
    approval_state: 'approved',
    has_ai_proposal: true,
    ai_status: 'processed',
  });
  assert.equal(approved.secondaryActions[0]?.label, 'Request AI enhancement');
});

test('buildAIQueueRequest preserves the existing initial task unless facts or feedback change', () => {
  const c = {
    revision_id: 'r1',
    facts: { vendor_name: 'Example', lines: [{ description: 'Item' }] },
  };
  const draft = structuredClone(c.facts);
  assert.deepEqual(buildAIQueueRequest(c, draft, '  '), { base_revision_id: 'r1' });
  assert.deepEqual(buildAIQueueRequest(c, draft, '  Check the date  '), {
    base_revision_id: 'r1',
    comment: 'Check the date',
  });
  draft.lines[0].description = 'Corrected item';
  assert.deepEqual(buildAIQueueRequest(c, draft, 'Check the date'), {
    base_revision_id: 'r1',
    facts: draft,
    comment: 'Check the date',
  });
  assert.equal(c.facts.lines[0].description, 'Item');
});

test('permission controls keep group, Uncategorized and persistent OAuth access independent', () => {
  const policy = {
    stories: [{ id: 'process_inbox', label: 'Process receipts', description: 'Process evidence', restrictions: 'No approval', scopes: ['cases:read'], implemented: true, default: true }],
    agent_scopes: ['cases:read', 'human:approve'],
    oauth_scopes: ['cases:read', 'attachments:read', 'offline_access'],
  };
  const groups = [{ id: 'g1', display_name: 'Household' }];
  const manual = renderPermissionFields(policy, 't', groups);
  assert.match(manual, /id="tDataAccessAll" checked/);
  assert.match(manual, /Access all my groups, contacts and merchants/);
  assert.doesNotMatch(manual, /name="tGroupMode"|class="t-group"|id="tUncat"/);
  assert.match(manual, /class="t-story" value="process_inbox" checked/);
  assert.doesNotMatch(manual, /human:approve|tOffline/);
  // Raw machine scopes appear only inside the Advanced <details> disclosure.
  const beforeAdvanced = manual.split('<details>')[0];
  assert.doesNotMatch(beforeAdvanced, /<code>cases:read<\/code>/);

  const oauth = renderPermissionFields(policy, 'oc', groups, true);
  assert.match(oauth, /id="ocDataAccessAll" checked/);
  assert.match(oauth, /id="ocOffline"/);
  assert.doesNotMatch(oauth, /class="oc-scope" value="offline_access"/);

  // Edit mode preserves an existing restricted boundary without silently expanding it.
  const edit = renderPermissionFields(policy, 'eoc', groups, true, {
    scopes: ['cases:read', 'attachments:read', 'offline_access'],
    group_access_mode: 'selected',
    allowed_group_ids: ['g1'],
    allow_uncategorized: true,
    offline_access: true,
  });
  assert.match(edit, /id="eocDataAccessAll"\s*>/);
  assert.doesNotMatch(edit, /id="eocDataAccessAll" checked/);
  assert.match(edit, /id="eocLegacyBoundary"/);
  assert.match(edit, /data-group-mode="selected"/);
  assert.match(edit, /data-group-ids="g1"/);
  assert.match(edit, /data-allow-uncat="true"/);
  assert.match(edit, /id="eocOffline" checked/);
  assert.match(edit, /class="eoc-scope" value="attachments:read" checked/);
  assert.doesNotMatch(edit, /class="eoc-scope" value="cases:read" checked/);

  assert.equal(credentialBoundaryText({ group_access_mode: 'all', allowed_group_ids: [], allow_uncategorized: true }, groups), 'All my groups, contacts and merchants (incl. private)');
  assert.equal(credentialBoundaryText({ group_access_mode: 'none', allowed_group_ids: [], allow_uncategorized: true }, groups), 'No groups / Uncategorized allowed');
  assert.equal(credentialBoundaryText({ group_access_mode: 'selected', allowed_group_ids: ['g1'], allow_uncategorized: false }, groups), 'Household / No Uncategorized');
  assert.equal(credentialBoundaryText({ allowed_group_ids: [], allow_uncategorized: false }, groups), 'All accessible groups / No Uncategorized');
});

test('authMethodLabel and renderRedirectURIRows produce friendly labels and separate inputs', () => {
  assert.equal(authMethodLabel('none'), 'Public sign-in (PKCE, no secret)');
  assert.equal(authMethodLabel('client_secret_basic'), 'Confidential app (HTTP Basic secret)');
  assert.equal(authMethodLabel('client_secret_post'), 'Confidential app (POST secret)');

  const rows = renderRedirectURIRows('oc', ['https://a.example/cb1', 'https://b.example/cb2']);
  assert.equal((rows.match(/class="oc-redirect-uri"/g) || []).length, 2);
  assert.equal((rows.match(/data-remove-redirect-row="oc"/g) || []).length, 2);
  assert.match(rows, /https:\/\/a\.example\/cb1/);
  assert.match(rows, /https:\/\/b\.example\/cb2/);
});

test('buildConnectionDiagnostics distinguishes OAuth disabled, manual OAuth, and DCR URL-only onboarding', () => {
  const disabled = buildConnectionDiagnostics({ enabled: false, allow_dcr: false }, 'http://127.0.0.1:8080');
  assert.equal(disabled.enabled, false);
  assert.equal(disabled.recommendedMethod, 'local_or_configure');
  assert.match(disabled.statusSummary, /RECORDS_PUBLIC_URL/);
  assert.equal(disabled.mcpUrl, 'http://127.0.0.1:8080/mcp');
  assert.equal(disabled.openApiUrl, 'http://127.0.0.1:8080/openapi.yaml');

  const manual = buildConnectionDiagnostics({ enabled: true, allow_dcr: false, public_url: 'https://records.example.com/', mcp_url: 'https://records.example.com/mcp' });
  assert.equal(manual.recommendedMethod, 'manual_oauth');
  assert.equal(manual.mcpUrl, 'https://records.example.com/mcp');
  assert.equal(manual.discoveryUrls.protectedResource, 'https://records.example.com/.well-known/oauth-protected-resource/mcp');
  assert.equal(manual.diagnosticCommands.length, 3);

  const dcr = buildConnectionDiagnostics({ enabled: true, allow_dcr: true, public_url: 'https://records.example.com', mcp_url: 'https://records.example.com/mcp' });
  assert.equal(dcr.recommendedMethod, 'dcr_url_only');
  assert.match(dcr.statusSummary, /sign-in and consent/);
  assert.equal(dcr.cimdSupported, false);
  assert.match(disabled.diagnosticCommands[0].expected, /404/);
  assert.match(dcr.diagnosticCommands[2].expected, /WWW-Authenticate resource_metadata/);
  const proxied = buildConnectionDiagnostics({ enabled: true, allow_dcr: true, public_url: "https://records.example.com/service's" }, "http://127.0.0.1:8080");
  assert.equal(proxied.browserUrl, "http://127.0.0.1:8080");
  assert.equal(proxied.mcpUrl, "https://records.example.com/service's/mcp");
  assert.match(proxied.diagnosticCommands[0].command, /service'"'"'s/);
});

test('isCSRFError and classifySessionTransition handle multi-tab session refresh', () => {
  assert.equal(isCSRFError({ status: 403, code: 'csrf_invalid', message: 'invalid or missing CSRF token' }), true);
  assert.equal(isCSRFError({ status: 403, code: 'forbidden', message: 'invalid or missing CSRF token' }), true);
  assert.equal(isCSRFError({ status: 403, code: 'forbidden', message: 'human access required' }), false);
  assert.equal(isCSRFError({ status: 401, code: 'csrf_invalid', message: 'invalid or missing CSRF token' }), false);

  const accA = { authenticated: true, actor: { account_id: 'a' } };
  const accB = { authenticated: true, actor: { account_id: 'b' } };
  const anon = { authenticated: false };
  assert.equal(classifySessionTransition(accA, accA), 'same');
  assert.equal(classifySessionTransition(accA, anon), 'logged_out');
  assert.equal(classifySessionTransition(accA, accB), 'account_switched');
  assert.equal(classifySessionTransition(anon, accA), 'logged_in');
  assert.equal(classifySessionTransition(anon, anon), 'same');

  assert.equal(shouldReloadOnSessionTransition('logged_out'), true);
  assert.equal(shouldReloadOnSessionTransition('account_switched'), true);
  assert.equal(shouldReloadOnSessionTransition('same'), false);
  assert.equal(shouldReloadOnSessionTransition('logged_in'), false);
});

test('renderValidationCard displays advisory completeness warnings separately from errors and discrepancies', () => {
  const clean = renderValidationCard({ validation: { valid: true } });
  assert.match(clean, /Validation clean\./);

  const warnOnly = renderValidationCard({
    validation: {
      valid: true,
      warnings: [{ code: 'missing_line_items', category: 'completeness', message: 'No purchased lines were extracted' }],
    },
  });
  assert.doesNotMatch(warnOnly, /Validation clean/);
  assert.match(warnOnly, /Advisory completeness warnings \(does not block approval\):/);
  assert.match(warnOnly, /missing_line_items/);
  assert.doesNotMatch(warnOnly, /callout danger/);
  assert.doesNotMatch(warnOnly, /callout warn/);

  const combined = renderValidationCard({
    financial_unresolved: true,
    validation: {
      blocking_errors: ['bad <currency>'],
      discrepancies: [{ code: 'line_total_mismatch', message: 'Mismatch', expected: 'AUD 10.00', observed: 'AUD 9.00' }],
      warnings: [{ code: 'partial_itemisation', message: 'Some lines <missing>' }],
    },
  });
  assert.doesNotMatch(combined, /Validation clean/);
  assert.match(combined, /unresolved financial discrepancies/);
  assert.match(combined, /Blocking errors:/);
  assert.match(combined, /bad &lt;currency&gt;/);
  assert.match(combined, /Discrepancies:/);
  assert.match(combined, /line_total_mismatch/);
  assert.match(combined, /expected AUD 10\.00, observed AUD 9\.00/);
  assert.match(combined, /Advisory completeness warnings \(does not block approval\):/);
  assert.match(combined, /partial_itemisation/);
  assert.match(combined, /Some lines &lt;missing&gt;/);
  assert.equal((combined.match(/class="callout/g) || []).length, 4);
});

test('parseDeepLink and renderAttachEvidenceBanner handle attach-to-case fallback', () => {
  assert.equal(parseDeepLink(''), null);
  assert.equal(parseDeepLink('?action=attach'), null);
  assert.deepEqual(parseDeepLink('?case=abc-123'), { caseId: 'abc-123', attachMode: false });
  assert.deepEqual(parseDeepLink('?case=abc-123&action=attach'), { caseId: 'abc-123', attachMode: true });

  const missing = renderAttachEvidenceBanner({ id: 'c1', attachments: [] }, true);
  assert.match(missing, /Original receipt not attached yet\./);
  assert.match(missing, /without creating a duplicate/);
  assert.match(missing, /id="attachOriginalBannerInput"/);

  // Ordinary intentionally facts-only cases outside attach mode do not warn.
  assert.equal(renderAttachEvidenceBanner({ id: 'c1', attachments: [] }, false), '');

  // Preview-only cases must still report the original as missing in both modes.
  const previewAttach = renderAttachEvidenceBanner({ id: 'c1', attachments: [{ id: 'p1', role: 'preview' }] }, true);
  assert.match(previewAttach, /Original receipt not attached yet \(preview only\)\./);
  assert.match(previewAttach, /id="attachOriginalBannerInput"/);
  const previewNormal = renderAttachEvidenceBanner({ id: 'c1', attachments: [{ id: 'p1', role: 'preview' }] }, false);
  assert.match(previewNormal, /Preview attached, but original receipt is missing\./);
  assert.match(previewNormal, /id="attachOriginalBannerInput"/);

  // Mixed original + preview in attach mode counts originals and previews separately.
  const mixed = renderAttachEvidenceBanner({ id: 'c1', attachments: [{ id: 'o1', role: 'original' }, { id: 'p1', role: 'preview' }] }, true);
  assert.match(mixed, /Original evidence attached \(1 original file, 1 preview\)\./);
  assert.match(mixed, /Attach another scan\/page/);

  const attachedMode = renderAttachEvidenceBanner({ id: 'c1', attachments: [{ id: 'a1', role: 'original' }] }, true);
  assert.match(attachedMode, /Original evidence attached \(1 original file\)\./);
  assert.match(attachedMode, /Attach another scan\/page/);

  assert.equal(renderAttachEvidenceBanner({ id: 'c1', attachments: [{ id: 'a1', role: 'original' }] }, false), '');
});
