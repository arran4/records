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
