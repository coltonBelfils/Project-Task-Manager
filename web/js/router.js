// The pages, and the address each one has: /projects/KEY/TAB for a page about one project, /TAB
// for one about all of them, and ?task=KEY while a task is open beside it.

export const TABS = [
  { id: 'dashboard', title: 'All Projects', palette: 'All Projects Dashboard', scope: 'all' },
  { id: 'inbox', title: 'Needs You', palette: 'Needs You (User Inbox)', scope: 'either' },
  { id: 'tree', title: 'Task Outline', scope: 'project' },
  { id: 'stale', title: 'Needs Update', palette: 'Needs Update Triage', scope: 'either' },
  { id: 'graph', title: 'Dependency Graph', scope: 'project' },
  { id: 'notes', title: 'Notes', scope: 'project' },
  { id: 'team', title: 'Agent Team', scope: 'project' },
  { id: 'dispatch', title: 'Dispatch', scope: 'project' },
  { id: 'feedback', title: 'Agent Feedback', scope: 'all' },
];

const tabOf = (id) => TABS.find((t) => t.id === id);

// Whether a page shows all projects: some always do, and some can ("either", the user's choice).
export function coversAllProjects(tab, scopeAll) {
  const scope = tabOf(tab)?.scope;
  return scope === 'all' || (scope === 'either' && scopeAll);
}

// Returns { tab, project, all, task }, or null for an address that names no page. An empty
// project means the address does not say which one.
export function parseRoute(pathname, search = '') {
  let parts;
  try {
    parts = pathname.split('/').filter(Boolean).map(decodeURIComponent);
  } catch {
    return null; // malformed % escape
  }
  const task = (new URLSearchParams(search).get('task') || '').trim().toUpperCase();
  if (parts.length === 1 && tabOf(parts[0])) return { tab: parts[0], project: '', all: true, task };
  if (parts[0] !== 'projects' || parts.length < 2 || parts.length > 3) return null;
  const tab = tabOf(parts[2])?.scope === 'all' ? '' : tabOf(parts[2])?.id;
  return { tab: tab || 'tree', project: parts[1].toUpperCase(), all: false, task };
}

export function formatRoute({ tab, project, all, task }) {
  const path = !project || coversAllProjects(tab, all) ? `/${tab}` : `/projects/${encodeURIComponent(project)}/${tab}`;
  return task ? `${path}?task=${encodeURIComponent(task)}` : path;
}
