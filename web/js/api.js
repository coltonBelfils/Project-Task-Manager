// Identifies this page in change events, so it can ignore the echo of its own writes.
// (crypto.randomUUID needs HTTPS, and ptm is often served over plain HTTP.)
const CLIENT_ID = Math.random().toString(36).slice(2) + Date.now().toString(36);

// Opens the sign-in dialog. Signing in reloads the page, so every view starts as that user.
function showLogin() {
  const dialog = document.getElementById('dialog-login');
  if (!dialog.open) dialog.showModal();
}

export function initLogin() {
  const form = document.getElementById('form-login');
  const error = document.getElementById('login-error');
  document.getElementById('dialog-login').addEventListener('cancel', (e) => e.preventDefault());
  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    error.textContent = '';
    try {
      await request('POST', '/api/v1/login', { token: form.elements.token.value.trim() });
      location.reload();
    } catch (err) {
      error.textContent = err.code === 'UNAUTHORIZED' ? 'That token was not accepted.' : err.message;
    }
  });
  document.getElementById('btn-logout').addEventListener('click', async () => {
    await request('POST', '/api/v1/logout', {});
    location.reload();
  });
}

async function request(method, path, body) {
  const opts = {
    method,
    headers: { 'Content-Type': 'application/json', 'X-PTM-Client': CLIENT_ID },
  };
  if (body !== undefined) {
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(path, opts);
  const json = await resp.json().catch(() => ({ ok: false, error: { message: resp.statusText } }));
  if (!resp.ok || !json.ok) {
    const err = new Error(json?.error?.message || `HTTP ${resp.status}`);
    err.code = json?.error?.code;
    err.hint = json?.error?.hint;
    if (err.code === 'UNAUTHORIZED') showLogin();
    // Archived projects are read-only: every toast that shows err.message should also say how to undo it.
    if (err.code === 'PROJECT_ARCHIVED' && err.hint) err.message += `. ${err.hint}`;
    throw err;
  }
  return json.data;
}

export const api = {
  listProjects: () => request('GET', '/api/v1/projects'),
  createProject: (data) => request('POST', '/api/v1/projects', data),
  getTree: (key) => request('GET', `/api/v1/projects/${encodeURIComponent(key)}/tree`),
  getGraph: (key) => request('GET', `/api/v1/projects/${encodeURIComponent(key)}/graph`),
  getNext: (key, limit = 0) => request('GET', `/api/v1/projects/${encodeURIComponent(key)}/next${limit ? `?limit=${limit}` : ''}`),
  getTask: (key) => request('GET', `/api/v1/tasks/${encodeURIComponent(key)}`),
  getContext: (key) => request('GET', `/api/v1/tasks/${encodeURIComponent(key)}/context`),
  createTask: (projKey, data) => request('POST', `/api/v1/projects/${encodeURIComponent(projKey)}/tasks`, data),
  updateTask: (key, data) => request('PATCH', `/api/v1/tasks/${encodeURIComponent(key)}`, data),
  deleteTask: (key, cascade = false) => request('DELETE', `/api/v1/tasks/${encodeURIComponent(key)}?cascade=${cascade}`),
  startTask: (key, ackStale = false) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/start`, { ack_stale: ackStale }),
  doneTask: (key, body = {}) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/done`, body),
  resolveTask: (key, resolution, ackStale = false) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/resolve`, { resolution, by_user: true, ack_stale: ackStale }),
  addStaleRule: (key, when, reason) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/invalidation-rules`, { when, reason }),
  removeStaleRule: (key, when) => request('DELETE', `/api/v1/tasks/${encodeURIComponent(key)}/invalidation-rules/${encodeURIComponent(when)}`),
  blockTask: (key, reason) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/block`, { reason }),
  unblockTask: (key) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/unblock`, {}),
  cancelTask: (key, reason) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/cancel`, { reason }),
  reopenTask: (key) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/reopen`, {}),
  moveTask: (key, parent) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/move`, { parent }),
  splitTask: (key, into, chain) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/split`, { into, chain }),
  addComment: (key, body) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/comments`, { body }),
  flagUpdate: (key, body) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/flag-update`, body),
  clearUpdate: (key, body) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/clear-update`, body),
  addDep: (key, depends_on) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/dependencies`, { depends_on }),
  removeDep: (key, depKey) => request('DELETE', `/api/v1/tasks/${encodeURIComponent(key)}/dependencies/${encodeURIComponent(depKey)}`),
  addRef: (key, to, relation_type, note) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/references`, { to, relation_type, note }),
  removeRef: (key, to, type) => request('DELETE', `/api/v1/tasks/${encodeURIComponent(key)}/references?to=${encodeURIComponent(to)}&type=${encodeURIComponent(type || '')}`),
  getUserQueue: (projKey = '') => request('GET', `/api/v1/user-queue${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
  getStale: (projKey = '') => request('GET', `/api/v1/stale${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
  search: (q, projKey = '') => request('GET', `/api/v1/search?q=${encodeURIComponent(q)}${projKey ? `&project=${encodeURIComponent(projKey)}` : ''}`),
  listNotes: (key) => request('GET', `/api/v1/projects/${encodeURIComponent(key)}/notes?archived=1`),
  addNote: (key, note) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes`, note),
  updateNote: (key, id, patch) => request('PATCH', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}`, patch),
  archiveNote: (key, id, expected_updated_at) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}/archive`, { expected_updated_at }),
  listFeedback: (f = {}) => {
    const q = new URLSearchParams();
    for (const [k, v] of Object.entries(f)) if (v) q.set(k, v);
    return request('GET', `/api/v1/feedback${q.toString() ? `?${q}` : ''}`);
  },
  triageFeedback: (id, body) => request('PATCH', `/api/v1/feedback/${encodeURIComponent(id)}`, body),
  promoteFeedback: (ids, project, title) => request('POST', '/api/v1/feedback/promote', { ids, project, title }),
  getTeam: (key) => request('GET', `/api/v1/projects/${encodeURIComponent(key)}/team`),
  teamAction: (key, action, body) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/team/${action}`, body),
  getEfficiency: (projKey = '') => request('GET', `/api/v1/efficiency${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
  getCostReport: (projKey = '') => request('GET', `/api/v1/cost${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
  listTierChanges: (status = '') => request('GET', `/api/v1/expense-tier-changes${status ? `?status=${encodeURIComponent(status)}` : ''}`),
  decideTierChange: (id, approve) => request('POST', `/api/v1/expense-tier-changes/${encodeURIComponent(id)}/decision`, { approve }),
  dispatchPlan: (projKey, task, target = {}) => {
    const q = new URLSearchParams({ task });
    for (const [k, v] of Object.entries(target)) if (v !== undefined && v !== '') q.set(k, String(v));
    return request('GET', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/plan?${q}`);
  },
  dispatchRunsList: (projKey, limit = 50) => request('GET', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/runs?limit=${limit}`),
  dispatchRuns: (projKey, body) => request('POST', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/runs`, body),
  dispatchRequests: (projKey) => request('GET', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/requests?limit=20`),
  dispatchSettings: (projKey) => request('GET', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/settings`),
  patchDispatchSettings: (projKey, patch) => request('PATCH', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/settings`, patch),
  dispatchRunAction: (id, action, body = {}) => request('POST', `/api/v1/dispatch/runs/${encodeURIComponent(id)}/${action}`, body),
  dispatchMachines: () => request('GET', '/api/v1/dispatch/machines'),
  dispatchModels: (projKey = '') => request('GET', `/api/v1/dispatch/models${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
  saveDispatchModel: (profile) => request('PUT', '/api/v1/dispatch/models', profile),
  getActivity: (projKey = '', limit = 25) => request('GET', `/api/v1/activity?limit=${limit}${projKey ? `&project=${encodeURIComponent(projKey)}` : ''}`),
};

export function connectSSE(onChange, onStatus) {
  let es;
  let retryMs = 1000;

  function connect() {
    es = new EventSource('/api/v1/events');
    es.addEventListener('ready', () => {
      retryMs = 1000;
      onStatus('connected');
    });
    es.addEventListener('change', (e) => {
      let ev;
      try {
        ev = JSON.parse(e.data);
      } catch {
        ev = { source: 'external' };
      }
      if (ev.client !== CLIENT_ID) onChange(ev);
    });
    es.onerror = () => {
      onStatus('error');
      es.close();
      setTimeout(connect, retryMs);
      retryMs = Math.min(retryMs * 2, 10000);
    };
  }
  connect();
  return () => es && es.close();
}
