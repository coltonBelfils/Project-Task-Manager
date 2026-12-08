export const state = {
  projects: [],
  activeProjectKey: localStorage.getItem('ptm.activeProject') || '',
  activeTab: localStorage.getItem('ptm.activeTab') || 'dashboard',
  scopeAllProjects: true,
  selectedTaskKey: '',
  editingDescOf: '', // task whose description editor is open
  treeNodes: [],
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
  searchResults: null,
};

export function setActiveProject(key) {
  state.activeProjectKey = key;
  localStorage.setItem('ptm.activeProject', key);
}

export function setActiveTab(tab) {
  state.activeTab = tab;
  localStorage.setItem('ptm.activeTab', tab);
}
