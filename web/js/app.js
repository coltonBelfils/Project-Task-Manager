import { api, connectSSE, initLogin, readsWith } from './api.js';
import { state, routeOf, setActiveProject, setActiveTab } from './state.js';
import { TABS, coversAllProjects, formatRoute, parseRoute } from './router.js';
import { ALL, mergeScopes, scopeOf } from './live.js';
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
import { markFocus, restoreFocus, swapKeepingDrafts } from './drafts.js';
import { taskRow } from './ui.js';
import { openInspector, closeInspector } from './inspector.js';
import {
  initModals,
  openProjectModal,
  openTaskModal,
  openFlagUpdateModal,
  openSplitModal,
  openCommandPalette,
} from './modals.js';

const VIEWS = {
  dashboard: renderDashboard,
  inbox: renderInboxView,
  tree: renderTreeView,
  stale: renderStaleView,
  graph: renderGraphView,
  notes: renderNotesView,
  team: renderTeamView,
  dispatch: renderDispatchView,
  feedback: renderFeedbackView,
};

const SUBTITLES = {
  dashboard: () => `${state.projects.length} project(s)`,
  inbox: () => 'Tasks and decisions waiting on user input',
  stale: () => 'Stale subtrees grouped by originating root',
  feedback: () => 'What agents say would make ptm better, waiting for you to accept or reject',
};

const mainContent = document.getElementById('main-content');
const drawer = document.getElementById('inspector-drawer');

// What the views can ask of the app. Each render also gets cb.load: the API's reads, cancelled
// when that render is no longer wanted.
const cb = {
  go,
  refresh: () => refresh(),
  redraw: renderMain, // the page only, for a change of its own settings
  selectTask,
  closeTask,
  switchTab: (tab) => go({ tab }),
  openNewTask: (parentKey = '') => openTaskModal(state, parentKey),
  openProjectModal: () => openProjectModal(),
  openFlagUpdate: (task) => openFlagUpdateModal(task),
  openSplit: (task) => openSplitModal(task),
};

// Opening a task moves the focus to it, and closing it moves the focus back to what opened it.
let openedFrom = null;

function selectTask(key) {
  openedFrom = markFocus(mainContent) || openedFrom;
  const opened = go({ task: key });
  drawer.focus({ preventScroll: true });
  return opened;
}

function closeTask() {
  const inside = drawer.contains(document.activeElement);
  const closed = go({ task: '' });
  if (inside) restoreFocus(mainContent, openedFrom);
  openedFrom = null;
  return closed;
}

// Makes the address bar match the page.
function syncAddress(replace) {
  const url = formatRoute(routeOf(state));
  if (url !== location.pathname + location.search) history[replace ? 'replaceState' : 'pushState'](null, '', url);
}

// Every change of page, project or open task goes through here, so that each is a step in the
// browser history. to holds what changes: { tab, project, all, task }. replace leaves no step
// behind; reload also fetches the project list, for a change that was just written.
async function go(to, { replace = false, reload = false } = {}) {
  if (to.project !== undefined) setActiveProject(to.project);
  if (to.tab !== undefined) setActiveTab(to.tab);
  if (to.all !== undefined) state.scopeAllProjects = to.all;
  if (to.task !== undefined) state.selectedTaskKey = to.task;
  syncAddress(replace);
  if (reload) {
    await refresh();
    return;
  }
  renderSidebar();
  const samePage = to.project === undefined && to.tab === undefined && to.all === undefined;
  await Promise.all([samePage ? null : renderMain(), to.task === undefined ? null : renderTask()]);
}

// What the address asks for, as go() takes it. Parts it does not mention stay as they are.
function routeFromAddress() {
  const route = parseRoute(location.pathname, location.search);
  if (!route) return { task: '' };
  const { tab, project, all, task } = route;
  return {
    tab,
    task,
    ...(project ? { project } : {}),
    ...(coversAllProjects(tab, true) && !coversAllProjects(tab, false) ? { all } : {}),
  };
}

let projectsSeq = 0;

async function loadProjects() {
  const seq = ++projectsSeq;
  const projects = await api.listProjects();
  if (seq !== projectsSeq) return; // a newer list is on its way
  state.projects = projects;
  if (projects.some((p) => p.key === state.activeProjectKey)) return;
  if (state.activeProjectKey && projects.length) showToast(`There is no project ${state.activeProjectKey}. Showing ${projects[0].key}.`, true);
  setActiveProject(projects[0]?.key || '');
  syncAddress(true);
}

// Fetches what scope names again. Never rejects: a failure becomes a toast.
async function refresh(scope = ALL) {
  try {
    if (scope.projects) {
      await loadProjects();
      renderSidebar();
    }
    await Promise.all([scope.view ? renderMain() : null, scope.task ? renderTask() : null]);
  } catch (err) {
    reportLoadError(err);
  }
}

// A missing sign-in opens its own dialog.
function reportLoadError(err) {
  if (err.code !== 'UNAUTHORIZED') showToast(err.message, true);
}

async function renderTask() {
  for (const row of document.querySelectorAll('.tree-row[data-task-key]')) {
    row.classList.toggle('selected', row.dataset.taskKey === state.selectedTaskKey);
  }
  if (state.selectedTaskKey) await openInspector(state.selectedTaskKey, state, cb);
  else closeInspector(state);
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
      onClick: () => go({ project: p.key, tab: state.activeTab === 'dashboard' ? 'tree' : state.activeTab }),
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

let rendering = new AbortController();

// Each render fills its own container off-screen. A newer render cancels it, so a slow response
// never replaces a newer page.
async function renderMain() {
  rendering.abort();
  rendering = new AbortController();
  const { signal } = rendering;
  const view = { ...cb, load: readsWith(signal) };
  const container = el('div');
  const { query } = state.filters;
  const searching = query && state.activeTab !== 'tree';
  const scope = coversAllProjects(state.activeTab, state.scopeAllProjects) ? '' : state.activeProjectKey;
  const project = state.projects.find((p) => p.key === state.activeProjectKey);
  const ofProject = project ? `${project.key} · ${project.name}` : 'All Projects';

  const title = searching ? `Search: "${query}"` : TABS.find((t) => t.id === state.activeTab).title;
  document.getElementById('view-title').textContent = title;
  document.title = `${title} · ptm`;
  document.getElementById('view-subtitle').textContent = searching
    ? (scope ? ofProject : 'All Projects')
    : SUBTITLES[state.activeTab]?.() ?? ofProject;

  try {
    if (searching) await renderSearch(container, query, scope, view);
    else await VIEWS[state.activeTab](container, state, view);
  } catch (err) {
    if (!signal.aborted) reportLoadError(err);
    return;
  }
  if (!signal.aborted) swapKeepingDrafts(mainContent, container);
}

async function renderSearch(container, query, scope, { load }) {
  const hits = await load.search(query, scope);
  container.append(el('div', { class: 'tree-list' }, hits.length
    ? hits.map((t) => taskRow(t, state, cb, {
      before: [el('span', { class: `status-dot ${t.status}` })],
      after: [el('span', { class: 'badge badge-neutral', text: t.status })],
    }))
    : el('p', { class: 'muted', text: 'No matching tasks found.' })));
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
  document.getElementById('btn-cmd-palette').addEventListener('click', () => openCommandPalette());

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
      if (!dialogOpen) openCommandPalette();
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
      cb.closeTask();
    }
  });

  // Replacing a field mid-composition would break IME input, so live updates wait for it.
  let composing = false;
  document.addEventListener('compositionstart', () => { composing = true; });
  document.addEventListener('compositionend', () => { composing = false; });

  window.addEventListener('popstate', () => go(routeFromAddress(), { replace: true }));

  // Changes that come in a burst are fetched together, and one fetch at a time: a busy project
  // must not keep cancelling the page it is trying to show.
  let pending = null;
  let timer = 0;
  let running = false;
  const refreshSoon = () => {
    timer ||= setTimeout(async () => {
      timer = 0;
      if (composing || running) {
        refreshSoon();
        return;
      }
      const scope = pending;
      pending = null;
      running = true;
      await refresh(scope);
      running = false;
    }, 120);
  };
  connectSSE(
    (event) => {
      const scope = scopeOf(event, state);
      if (!scope.projects && !scope.view && !scope.task) return;
      pending = pending ? mergeScopes(pending, scope) : scope;
      refreshSoon();
    },
    (status, label = status === 'connected' ? 'Live sync' : 'Reconnecting...') => {
      document.getElementById('sse-indicator').className = `sse-status ${status}`;
      document.getElementById('sse-label').textContent = label;
    }
  );
}

if (!VIEWS[state.activeTab]) setActiveTab('dashboard');
initThemeToggle();
initModals(state, cb);
initLogin();
initEvents();
// An address without a page (/) opens the last one.
go(routeFromAddress(), { replace: true, reload: true });
