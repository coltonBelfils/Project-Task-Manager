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

async function request(method, path, body, signal) {
  const opts = { method, signal, headers: { 'X-PTM-Client': CLIENT_ID } };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(path, opts);
  const json = await resp.json().catch((err) => {
    if (signal?.aborted) throw err;
    return { ok: false, error: { message: resp.statusText } };
  });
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

// Reads, cancelled when signal is aborted: a page that is left stops loading.
export function readsWith(signal) {
  const get = (path) => request('GET', path, undefined, signal);
  return {
    listProjects: () => get('/api/v1/projects'),
    getTree: (key) => get(`/api/v1/projects/${encodeURIComponent(key)}/tree`),
    getGraph: (key) => get(`/api/v1/projects/${encodeURIComponent(key)}/graph`),
    getNext: (key, limit = 0) => get(`/api/v1/projects/${encodeURIComponent(key)}/next${limit ? `?limit=${limit}` : ''}`),
    getTask: (key) => get(`/api/v1/tasks/${encodeURIComponent(key)}`),
    getUserQueue: (projKey = '') => get(`/api/v1/user-queue${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
    getStale: (projKey = '') => get(`/api/v1/stale${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
    search: (q, projKey = '') => get(`/api/v1/search?q=${encodeURIComponent(q)}${projKey ? `&project=${encodeURIComponent(projKey)}` : ''}`),
    listNotes: (key) => get(`/api/v1/projects/${encodeURIComponent(key)}/notes?archived=1`),
    listGlobalNotes: (projKey = '') => get(`/api/v1/notes?archived=1${projKey ? `&project=${encodeURIComponent(projKey)}` : ''}`),
    listFeedback: () => get('/api/v1/feedback'),
    getTeam: (key) => get(`/api/v1/projects/${encodeURIComponent(key)}/team`),
    getEfficiency: (projKey = '') => get(`/api/v1/efficiency${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
    getCostReport: (projKey = '') => get(`/api/v1/cost${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
    listTierChanges: (status = '') => get(`/api/v1/expense-tier-changes${status ? `?status=${encodeURIComponent(status)}` : ''}`),
    dispatchPlan: (projKey, task, target = {}) => {
      const q = new URLSearchParams({ task });
      for (const [k, v] of Object.entries(target)) if (v !== undefined && v !== '') q.set(k, String(v));
      return get(`/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/plan?${q}`);
    },
    dispatchRunsList: (projKey, limit = 50) => get(`/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/runs?limit=${limit}`),
    dispatchRequests: (projKey) => get(`/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/requests?limit=20`),
    dispatchSettings: (projKey) => get(`/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/settings`),
    dispatchMachines: () => get('/api/v1/dispatch/machines'),
    dispatchModels: (projKey = '') => get(`/api/v1/dispatch/models${projKey ? `?project=${encodeURIComponent(projKey)}` : ''}`),
    getTaskActivity: (key, limit = 100) => get(`/api/v1/activity?limit=${limit}&task=${encodeURIComponent(key)}`),
    getActivity: (projKey = '', limit = 25) => get(`/api/v1/activity?limit=${limit}${projKey ? `&project=${encodeURIComponent(projKey)}` : ''}`),
  };
}

export const api = {
  ...readsWith(),
  createProject: (data) => request('POST', '/api/v1/projects', data),
  createTask: (projKey, data) => request('POST', `/api/v1/projects/${encodeURIComponent(projKey)}/tasks`, data),
  updateTask: (key, data) => request('PATCH', `/api/v1/tasks/${encodeURIComponent(key)}`, data),
  deleteTask: (key, cascade = false) => request('DELETE', `/api/v1/tasks/${encodeURIComponent(key)}?cascade=${cascade}`),
  startTask: (key, ackStale = false) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/start`, { ack_stale: ackStale }),
  doneTask: (key, body = {}) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/done`, body),
  resolveTask: (key, resolution, ackStale = false) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/resolve`, { resolution, by_user: true, ack_stale: ackStale }),
  addStaleRule: (key, when, reason) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/invalidation-rules`, { when, reason }),
  removeStaleRule: (key, when) => request('DELETE', `/api/v1/tasks/${encodeURIComponent(key)}/invalidation-rules/${encodeURIComponent(when)}`),
  blockTask: (key, block) => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/block`, block), // { reason, wait_kind, wait_target }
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
  addNote: (key, note) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes`, note),
  updateNote: (key, id, patch) => request('PATCH', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}`, patch),
  archiveNote: (key, id, expected_updated_at) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}/archive`, { expected_updated_at }),
  restoreNote: (key, id, expected_updated_at) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}/restore`, { expected_updated_at }),
  addGlobalNote: (note) => request('POST', '/api/v1/notes', note),
  updateGlobalNote: (id, patch) => request('PATCH', `/api/v1/notes/${id}`, patch),
  archiveGlobalNote: (id, expected_updated_at) => request('POST', `/api/v1/notes/${id}/archive`, { expected_updated_at }),
  restoreGlobalNote: (id, expected_updated_at) => request('POST', `/api/v1/notes/${id}/restore`, { expected_updated_at }),
  resetGlobalNote: (id) => request('POST', `/api/v1/notes/${id}/reset`, {}),
  muteGlobalNote: (key, id) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}/mute`, {}),
  unmuteGlobalNote: (key, id) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/notes/${id}/unmute`, {}),
  reviewTask: (key, accept, reason = '') => request('POST', `/api/v1/tasks/${encodeURIComponent(key)}/review`, { accept, reason }),
  teamAction: (key, action, body) => request('POST', `/api/v1/projects/${encodeURIComponent(key)}/team/${action}`, body),
  decideTierChange: (id, approve) => request('POST', `/api/v1/expense-tier-changes/${encodeURIComponent(id)}/decision`, { approve }),
  dispatchRuns: (projKey, body) => request('POST', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/runs`, body),
  patchDispatchSettings: (projKey, patch) => request('PATCH', `/api/v1/projects/${encodeURIComponent(projKey)}/dispatch/settings`, patch),
  dispatchRunAction: (id, action, body = {}) => request('POST', `/api/v1/dispatch/runs/${encodeURIComponent(id)}/${action}`, body),
  saveDispatchModel: (profile) => request('PUT', '/api/v1/dispatch/models', profile),
};

// Follows the server's change events. onChange(event) also runs after a lost connection is back,
// for whatever changed meanwhile.
export function connectSSE(onChange, onStatus) {
  let retryMs = 1000;
  let lost = false;

  function connect() {
    const es = new EventSource('/api/v1/events');
    es.addEventListener('ready', () => {
      retryMs = 1000;
      onStatus('connected');
      if (lost) onChange({ source: 'external' });
      lost = false;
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
    es.onerror = async () => {
      es.close();
      lost = true;
      onStatus('error');
      // EventSource does not say why it failed. If the sign-in has ended, an ordinary request
      // opens the sign-in dialog; signing in reloads the page, so there is nothing to retry.
      try {
        await api.listProjects();
      } catch (err) {
        if (err.code === 'UNAUTHORIZED') {
          onStatus('error', 'Signed out');
          return;
        }
      }
      setTimeout(connect, retryMs);
      retryMs = Math.min(retryMs * 2, 10000);
    };
  }
  connect();
}
