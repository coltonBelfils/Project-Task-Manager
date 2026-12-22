// What a live change event makes out of date: the project counts in the sidebar, the page being
// shown, and the open task. Changes from another process carry no details, so they mean all three.

export const ALL = { projects: true, view: true, task: true };
const NONE = { projects: false, view: false, task: false };

export const mergeScopes = (a, b) => ({ projects: a.projects || b.projects, view: a.view || b.view, task: a.task || b.task });

export function scopeOf(ev, state) {
  const { source, action = '', key = '' } = ev;
  const tab = state.activeTab;
  if (source !== 'api') return ALL;
  const ownPage = (...tabs) => ({ ...NONE, view: tabs.includes(tab) });

  if (action === 'feedback_updated') return ownPage('feedback');
  if (action === 'model_profile') return ownPage('dispatch', 'dashboard');
  if (action === 'comment_added') return { ...NONE, view: tab === 'dashboard', task: key === state.selectedTaskKey };
  if (action !== 'team_release-task') { // that one changes a task
    for (const [prefix, page] of [['note_', 'notes'], ['team_', 'team'], ['dispatch_', 'dispatch']]) {
      if (action.startsWith(prefix)) return key === state.activeProjectKey ? ownPage(page) : NONE;
    }
  }
  // Tasks of different projects can depend on each other, so a change to any task may show on any
  // page that lists tasks.
  if (/^(task|tasks|dep|ref|stale_rule|project|flagged|cleared|team)_/.test(action)) {
    return { projects: true, view: tab !== 'notes' && tab !== 'feedback', task: true };
  }
  return ALL;
}
