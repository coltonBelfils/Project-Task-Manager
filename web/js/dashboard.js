import { api } from './api.js';
import { el, relTime } from './utils.js';

export async function renderDashboard(container, state, cb) {
  container.replaceChildren(el('p', { class: 'muted', text: 'Loading dashboard...' }));
  const [projects, activity] = await Promise.all([
    api.listProjects(),
    api.getActivity('', 20),
  ]);
  state.projects = projects;

  const frag = document.createDocumentFragment();
  if (projects.length === 0) {
    frag.append(el('div', { class: 'card' }, [
      el('h2', { text: 'Welcome to ptm' }),
      el('p', { class: 'muted', text: 'Create your first project to track atomic tasks, dependencies, user decisions, and needs_update trees.' }),
      el('button', { class: 'btn btn-primary', text: '+ Create Project', onClick: () => cb.openProjectModal() }),
    ]));
    container.replaceChildren(frag);
    return;
  }

  const grid = el('div', { class: 'card-grid' });
  for (const p of projects) {
    const card = el('div', {
      class: 'card proj-card',
      onClick: () => {
        cb.switchProject(p.key);
        cb.switchTab('tree');
      },
    }, [
      el('div', { class: 'proj-card-head' }, [
        el('strong', { text: p.name }),
        el('span', { class: 'proj-key', text: p.key }),
      ]),
      p.root_path ? el('div', { class: 'muted mono', text: p.root_path }) : null,
      el('div', { class: 'stat-row' }, [
        el('span', { class: 'badge badge-agent', text: `Ready (Agent): ${p.ready_agent}` }),
        p.ready_user > 0 ? el('span', { class: 'badge badge-user', text: `Needs You: ${p.ready_user}` }) : null,
        p.needs_update_count > 0 ? el('span', { class: 'badge badge-stale', text: `Needs Update: ${p.needs_update_count}` }) : null,
        p.in_progress_count > 0 ? el('span', { class: 'badge badge-wip', text: `In Progress: ${p.in_progress_count}` }) : null,
        el('span', { class: 'badge badge-done', text: `Done: ${p.done_count}/${p.total_tasks}` }),
      ]),
    ]);
    grid.append(card);
  }
  frag.append(grid);

  frag.append(el('h3', { text: 'Recent Activity' }));
  if (!activity.length) {
    frag.append(el('p', { class: 'muted', text: 'No activity recorded yet.' }));
  } else {
    const actList = el('div', { class: 'card' });
    for (const ev of activity) {
      actList.append(el('div', {
        style: 'display:flex;justify-content:space-between;padding:5px 0;border-bottom:1px solid var(--border);gap:10px;',
      }, [
        el('div', {}, [
          el('span', { class: `badge ${ev.actor_role === 'user' ? 'badge-user' : 'badge-neutral'}`, text: ev.actor_role }),
          ' ',
          ev.task_key ? el('a', {
            href: '#task-' + ev.task_key,
            class: 'mono',
            text: ev.task_key,
            onClick: (e) => { e.preventDefault(); cb.selectTask(ev.task_key); },
          }) : el('span', { class: 'mono', text: ev.project_key }),
          ' ',
          el('span', { text: ev.action.replaceAll('_', ' ') }),
        ]),
        el('span', { class: 'muted', text: relTime(ev.created_at) }),
      ]));
    }
    frag.append(actList);
  }

  container.replaceChildren(frag);
}
