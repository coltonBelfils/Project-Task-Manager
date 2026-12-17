import { api, connectSSE, initLogin } from './api.js';
import { state, setActiveProject, setActiveTab } from './state.js';
import { el, showToast } from './utils.js';
import { renderDashboard } from './dashboard.js';
import { renderTreeView } from './tree.js';
import { renderInboxView } from './inbox.js';
import { renderStaleView } from './stale.js';
import { renderGraphView } from './graph.js';
import { renderNotesView } from './notes.js';
import { renderFeedbackView } from './feedback.js';
import { renderTeamView } from './team.js';
import { renderDispatchView } from './dispatch.js';
import { swapKeepingDrafts } from './drafts.js';
import { openInspector, closeInspector } from './inspector.js';
import {
  initModals,
  openProjectModal,
  openTaskModal,
  openFlagUpdateModal,
  openSplitModal,
  openCommandPalette,
} from './modals.js';

const cb = {
  refresh,
  selectTask: async (key) => {
    if (state.activeTab === 'tree') {
      for (const row of document.querySelectorAll('.tree-row[data-task-key]')) {
        row.classList.toggle('selected', row.dataset.taskKey === key);
      }
    }
    await openInspector(key, state, cb);
  },
  switchProject: (key) => {
    setActiveProject(key);
    renderSidebar();
  },
  goToTask: async (key, projectKey) => {
    if (projectKey !== state.activeProjectKey) {
      cb.switchProject(projectKey);
      await renderMain();
    }
    await cb.selectTask(key);
  },
  switchTab: async (tab) => {
    setActiveTab(tab);
    renderSidebar();
    await renderMain();
  },
  openNewTask: (parentKey = '') => openTaskModal(state, parentKey),
  openProjectModal: () => openProjectModal(),
  openFlagUpdate: (task) => openFlagUpdateModal(task),
  openSplit: (task) => openSplitModal(task),
};

async function refresh() {
  state.projects = await api.listProjects();
  if (state.projects.length > 0 && !state.projects.some((p) => p.key === state.activeProjectKey)) {
    setActiveProject(state.projects[0].key);
  } else if (state.projects.length === 0 && state.activeProjectKey) {
    setActiveProject('');
  }
  renderSidebar();
  await renderMain();
  if (state.selectedTaskKey) {
    await openInspector(state.selectedTaskKey, state, cb);
  }
}

function renderSidebar() {
  for (const btn of document.querySelectorAll('.nav-item')) {
    btn.classList.toggle('active', btn.dataset.tab === state.activeTab);
  }

  let totalUser = 0;
  let totalStale = 0;
  for (const p of state.projects) {
    totalUser += p.ready_user || 0;
    totalStale += p.needs_update_count || 0;
  }

  const userBadge = document.getElementById('nav-user-badge');
  userBadge.textContent = String(totalUser);
  userBadge.classList.toggle('hidden', totalUser === 0);

  const staleBadge = document.getElementById('nav-stale-badge');
  staleBadge.textContent = String(totalStale);
  staleBadge.classList.toggle('hidden', totalStale === 0);

  const projList = document.getElementById('project-list');
  projList.replaceChildren();
  for (const p of state.projects) {
    const btn = el('button', {
      type: 'button',
      class: `proj-btn ${p.key === state.activeProjectKey ? 'active' : ''}`,
      onClick: async () => {
        setActiveProject(p.key);
        if (state.activeTab === 'dashboard') setActiveTab('tree');
        renderSidebar();
        await renderMain();
      },
    }, [
      el('span', { class: 'proj-key', text: p.key }),
      el('span', { class: 'proj-name', text: p.name }),
      el('span', { class: 'proj-counts' }, [
        p.ready_user > 0 ? el('span', { class: 'badge badge-user', text: String(p.ready_user) }) : null,
        p.needs_update_count > 0 ? el('span', { class: 'badge badge-stale', text: String(p.needs_update_count) }) : null,
      ]),
    ]);
    projList.append(btn);
  }
}

// The project that views and search are scoped to; '' means all projects.
function searchScope() {
  if (state.activeTab === 'dashboard' || state.activeTab === 'feedback') return '';
  if ((state.activeTab === 'inbox' || state.activeTab === 'stale') && state.scopeAllProjects) return '';
  return state.activeProjectKey || '';
}

let mainSeq = 0;

// Each render fills its own container off-screen and is shown only if no newer render has
// started, so a slow response never replaces a newer view.
async function renderMain() {
  const seq = ++mainSeq;
  const container = el('div');
  const show = () => {
    if (seq === mainSeq) swapKeepingDrafts(document.getElementById('main-content'), container);
  };
  const titleEl = document.getElementById('view-title');
  const subEl = document.getElementById('view-subtitle');

  const activeProj = state.projects.find((p) => p.key === state.activeProjectKey);
  subEl.textContent = activeProj ? `${activeProj.key} · ${activeProj.name}` : 'All Projects';

  if (state.filters.query && state.activeTab !== 'tree') {
    titleEl.textContent = `Search: "${state.filters.query}"`;
    const scope = searchScope();
    if (!scope) subEl.textContent = 'All Projects';
    try {
      const hits = await api.search(state.filters.query, scope);
      const list = el('div', { class: 'tree-list' });
      if (!hits.length) {
        list.append(el('p', { class: 'muted', text: 'No matching tasks found.' }));
      } else {
        for (const t of hits) {
          list.append(el('div', { class: 'tree-row', onClick: () => cb.selectTask(t.key) }, [
            el('span', { class: `status-dot ${t.status}` }),
            el('span', { class: 'tree-key', text: t.key }),
            el('span', { class: 'tree-title', text: t.title }),
            el('span', { class: 'badge badge-neutral', text: t.status }),
          ]));
        }
      }
      container.replaceChildren(list);
      show();
    } catch (err) {
      if (seq === mainSeq) showToast(err.message, true);
    }
    return;
  }

  try {
    switch (state.activeTab) {
      case 'inbox':
        titleEl.textContent = 'Needs You';
        subEl.textContent = 'Tasks and decisions waiting on user input';
        await renderInboxView(container, state, cb);
        break;
      case 'tree':
        titleEl.textContent = 'Task Outline';
        await renderTreeView(container, state, cb);
        break;
      case 'stale':
        titleEl.textContent = 'Needs Update';
        subEl.textContent = 'Stale subtrees grouped by originating root';
        await renderStaleView(container, state, cb);
        break;
      case 'graph':
        titleEl.textContent = 'Dependency Graph';
        await renderGraphView(container, state, cb);
        break;
      case 'notes':
        titleEl.textContent = 'Notes';
        await renderNotesView(container, state, cb);
        break;
      case 'team':
        titleEl.textContent = 'Agent Team';
        await renderTeamView(container, state, cb);
        break;
      case 'dispatch':
        titleEl.textContent = 'Dispatch';
        await renderDispatchView(container, state, cb);
        break;
      case 'feedback':
        titleEl.textContent = 'Agent Feedback';
        subEl.textContent = 'What agents say would make ptm better, grouped by tool';
        await renderFeedbackView(container, state, cb);
        break;
      default:
        titleEl.textContent = 'All Projects';
        subEl.textContent = `${state.projects.length} project(s)`;
        await renderDashboard(container, state, cb);
        break;
    }
    show();
  } catch (err) {
    if (seq === mainSeq) showToast(err.message, true);
  }
}

// Color-scheme toggle following modern-web-guidance dark-mode-toggle pattern
function initThemeToggle() {
  const meta = document.querySelector('meta[name="color-scheme"]');
  const btn = document.getElementById('theme-toggle');
  const systemDark = () => window.matchMedia('(prefers-color-scheme: dark)').matches;

  btn.addEventListener('click', () => {
    const cur = meta.content === 'dark' || meta.content === 'light'
      ? meta.content
      : (systemDark() ? 'dark' : 'light');
    const target = cur === 'dark' ? 'light' : 'dark';
    const sys = systemDark() ? 'dark' : 'light';
    try {
      if (target === sys) {
        localStorage.removeItem('color-scheme');
        meta.content = 'light dark';
      } else {
        localStorage.setItem('color-scheme', target);
        meta.content = target;
      }
    } catch {
      meta.content = target;
    }
  });

  window.addEventListener('storage', (e) => {
    if (e.key === 'color-scheme') {
      meta.content = e.newValue === 'light' || e.newValue === 'dark' ? e.newValue : 'light dark';
    }
  });
}

function initEvents() {
  for (const btn of document.querySelectorAll('.nav-item')) {
    btn.addEventListener('click', () => cb.switchTab(btn.dataset.tab));
  }
  document.getElementById('btn-new-project').addEventListener('click', () => openProjectModal());
  document.getElementById('btn-quick-add').addEventListener('click', () => openTaskModal(state, ''));
  document.getElementById('btn-cmd-palette').addEventListener('click', () => openCommandPalette(state));

  const searchInp = document.getElementById('global-search');
  let searchTimer;
  searchInp.addEventListener('input', () => {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(() => {
      state.filters.query = searchInp.value.trim();
      renderMain();
    }, 150);
  });

  document.addEventListener('keydown', (e) => {
    const dialogOpen = Boolean(document.querySelector('dialog[open]'));
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault();
      if (!dialogOpen) openCommandPalette(state);
      return;
    }
    if (dialogOpen || e.metaKey || e.ctrlKey || e.altKey) return;
    const tag = document.activeElement?.tagName;
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return;
    if (e.key === 'n') {
      e.preventDefault();
      openTaskModal(state, '');
    } else if (e.key === '/') {
      e.preventDefault();
      searchInp.focus();
    } else if (e.key === 'Escape' && state.selectedTaskKey) {
      closeInspector(state);
    }
  });

  // Replacing a field mid-composition would break IME input, so live updates wait for it.
  let composing = false;
  document.addEventListener('compositionstart', () => { composing = true; });
  document.addEventListener('compositionend', () => { composing = false; });

  let sseTimer;
  const liveRefresh = () => {
    clearTimeout(sseTimer);
    sseTimer = setTimeout(() => {
      if (composing) liveRefresh();
      else refresh().catch((err) => showToast(err.message, true));
    }, 120);
  };
  connectSSE(
    liveRefresh,
    (status) => {
      const ind = document.getElementById('sse-indicator');
      const lbl = document.getElementById('sse-label');
      ind.className = `sse-status ${status}`;
      lbl.textContent = status === 'connected' ? 'Live sync' : 'Reconnecting...';
    }
  );
}

initThemeToggle();
initModals(state, cb);
initLogin();
initEvents();
refresh().catch((err) => {
  if (err.code !== 'UNAUTHORIZED') showToast(err.message, true);
});
