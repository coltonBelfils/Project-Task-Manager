// Browsers have localStorage; the unit tests do not.
const store = globalThis.localStorage;

export const state = {
  projects: [],
  activeProjectKey: store?.getItem('ptm.activeProject') || '',
  activeTab: store?.getItem('ptm.activeTab') || 'dashboard',
  scopeAllProjects: true,
  selectedTaskKey: '',
  editingDescOf: '', // task whose description editor is open
  collapsedKeys: new Set(),
  filters: {
    status: 'open', // open | all | todo | in_progress | blocked | done | cancelled
    owner: '',
    kind: '',
    difficulty: '',
    staleOnly: false,
    readyOnly: false,
    query: '',
  },
};

// Views register what they must forget when another project is chosen: a picked task, a plan, a
// recipient. What belongs to the user rather than the project (filters, open sections) stays.
const resets = [];
export const onProjectChange = (reset) => resets.push(reset);

export function setActiveProject(key) {
  if (key === state.activeProjectKey) return;
  state.activeProjectKey = key;
  store?.setItem('ptm.activeProject', key);
  for (const reset of resets) reset();
}

export function setActiveTab(tab) {
  state.activeTab = tab;
  store?.setItem('ptm.activeTab', tab);
}

export const routeOf = (s) => ({ tab: s.activeTab, project: s.activeProjectKey, all: s.scopeAllProjects, task: s.selectedTaskKey });
