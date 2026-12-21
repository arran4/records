let csrfToken = '';

export function setCSRF(token) {
  csrfToken = token || '';
}

export class APIError extends Error {
  constructor(status, code, message, details) {
    super(message || code || `HTTP ${status}`);
    this.status = status;
    this.code = code;
    this.details = details || {};
  }
}

export async function req(method, path, body = undefined) {
  const headers = {};
  let payload = body;
  if (body !== undefined && !(body instanceof FormData)) {
    headers['Content-Type'] = 'application/json';
    payload = JSON.stringify(body);
  }
  if (method !== 'GET' && method !== 'HEAD' && csrfToken) {
    headers['X-CSRF-Token'] = csrfToken;
  }
  const resp = await fetch(path, {
    method,
    headers,
    body: payload,
    credentials: 'same-origin',
  });
  const text = await resp.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = text; }
  }
  if (!resp.ok) {
    throw new APIError(
      resp.status,
      data?.code || 'request_failed',
      data?.message || resp.statusText,
      data?.details || {}
    );
  }
  return data;
}

export const api = {
  authStatus: () => req('GET', '/api/v1/auth/status'),
  bootstrap: (b) => req('POST', '/api/v1/auth/bootstrap', b),
  login: (b) => req('POST', '/api/v1/auth/login', b),
  logout: () => req('POST', '/api/v1/auth/logout', {}),
  listUsers: () => req('GET', '/api/v1/auth/users'),
  createUser: (b) => req('POST', '/api/v1/auth/users', b),

  listTokens: () => req('GET', '/api/v1/tokens'),
  createToken: (b) => req('POST', '/api/v1/tokens', b),
  revokeToken: (id) => req('DELETE', `/api/v1/tokens/${encodeURIComponent(id)}`),
  listPermissions: () => req('GET', '/api/v1/permissions'),
  rotateToken: (id) => req('POST', `/api/v1/tokens/${encodeURIComponent(id)}/rotate`, {}),

  listOAuthClients: () => req('GET', '/api/v1/oauth/clients'),
  createOAuthClient: (b) => req('POST', '/api/v1/oauth/clients', b),
  updateOAuthClient: (id, b) => req('PATCH', `/api/v1/oauth/clients/${encodeURIComponent(id)}`, b),
  revokeOAuthClient: (id) => req('DELETE', `/api/v1/oauth/clients/${encodeURIComponent(id)}`),
  rotateOAuthClientSecret: (id, revokeGrants = true) => req('POST', `/api/v1/oauth/clients/${encodeURIComponent(id)}/rotate-secret`, { revoke_grants: revokeGrants }),
  listOAuthGrants: () => req('GET', '/api/v1/oauth/grants'),
  revokeOAuthGrant: (id) => req('DELETE', `/api/v1/oauth/grants/${encodeURIComponent(id)}`),

  getContext: () => req('GET', '/api/v1/context'),
  listGroups: () => req('GET', '/api/v1/groups'),
  createGroup: (b) => req('POST', '/api/v1/groups', b),
  addGroupMember: (gid, b) => req('POST', `/api/v1/groups/${encodeURIComponent(gid)}/members`, b),
  getLedger: (gid) => req('GET', `/api/v1/groups/${encodeURIComponent(gid)}/ledger`),
  recordRepayment: (gid, b) => req('POST', `/api/v1/groups/${encodeURIComponent(gid)}/repayments`, b),

  createContact: (b) => req('POST', '/api/v1/contacts', b),
  createVendor: (b) => req('POST', '/api/v1/vendors', b),
  createVendorLocation: (vid, b) => req('POST', `/api/v1/vendors/${encodeURIComponent(vid)}/locations`, b),
  upsertNote: (b) => req('POST', '/api/v1/notes', b),
  upsertRule: (b) => req('POST', '/api/v1/rules', b),

  listCases: (params = {}) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== null && v !== '') qs.set(k, String(v));
    }
    return req('GET', `/api/v1/cases?${qs.toString()}`);
  },
  captureMultipart: (formData) => req('POST', '/api/v1/cases', formData),
  captureJSON: (b) => req('POST', '/api/v1/cases', b),
  getCase: (id) => req('GET', `/api/v1/cases/${encodeURIComponent(id)}`),
  getHistory: (id) => req('GET', `/api/v1/cases/${encodeURIComponent(id)}/history`),
  getRevisions: (id) => req('GET', `/api/v1/cases/${encodeURIComponent(id)}/revisions`),
  attachFile: (id, formData) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/attachments`, formData),
  addComment: (id, comment) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/comments`, { comment }),
  saveDraft: (id, b) => req('PATCH', `/api/v1/cases/${encodeURIComponent(id)}/draft`, b),
  moveScope: (id, b) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/scope`, b),
  setProcessingMode: (id, mode) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/processing-mode`, { processing_mode: mode }),
  queueAI: (id, b) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/queue-ai`, b),
  needsInfo: (id, b) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/needs-information`, b),
  approve: (id, b) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/approve`, b),
  archive: (id, b) => req('POST', `/api/v1/cases/${encodeURIComponent(id)}/archive`, b),

  listAssets: (params = {}) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(params)) {
      if (v !== undefined && v !== null && v !== '') qs.set(k, String(v));
    }
    return req('GET', `/api/v1/assets?${qs.toString()}`);
  },
  createAsset: (b) => req('POST', '/api/v1/assets', b),
};
