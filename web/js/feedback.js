import { api } from './api.js';
import { clearDraft } from './drafts.js';
import { button, runAction, select } from './ui.js';
import { el, showToast } from './utils.js';

const STATUSES = ['new', 'acknowledged', 'planned', 'done', 'wont_fix', 'duplicate'];
const CATEGORIES = ['ergonomics', 'efficiency', 'missing_capability', 'docs', 'error_message', 'bug', 'praise', 'other'];

// View state survives the re-renders that every live change triggers, and so do the triage notes
// being typed: their fields carry a data-draft id (drafts.js).
const view = {
  filters: { status: 'open', category: '', tool: '' },
  selected: new Set(),
  promoteTo: '', // project of the new task
  openContext: new Set(),
};

function statusBadgeClass(status) {
  switch (status) {
    case 'new': return 'badge-user';
    case 'acknowledged': return 'badge-agent';
    case 'planned': return 'badge-wip';
    case 'done': return 'badge-done';
    default: return 'badge-neutral';
  }
}

function filterBar(cb) {
  const filter = (name) => (v) => {
    view.filters[name] = v.trim();
    cb.redraw();
  };
  const toolInput = el('input', {
    placeholder: 'Tool (e.g. ptm_add)',
    value: view.filters.tool,
    'aria-label': 'Filter by tool',
    dataset: { draft: 'feedback-tool' },
    onChange: (e) => filter('tool')(e.target.value),
  });
  return el('div', { class: 'filter-bar' }, [
    select([['open', 'Open'], ['all', 'All'], ...STATUSES], view.filters.status, filter('status'), { 'aria-label': 'Filter by status' }),
    select([['', 'Any category'], ...CATEGORIES], view.filters.category, filter('category'), { 'aria-label': 'Filter by category' }),
    toolInput,
  ]);
}

function promoteBar(state, cb, entries) {
  const ids = [...view.selected].filter((id) => entries.some((e) => e.id === id && !e.task_ref));
  if (!ids.length) return null;
  if (!view.promoteTo) view.promoteTo = state.activeProjectKey || state.projects[0]?.key || '';
  const titleInput = el('input', {
    placeholder: 'Task title (default: first summary)',
    'aria-label': 'Task title',
    dataset: { draft: 'feedback-promote' },
  });
  return el('div', { class: 'card feedback-promote' }, [
    el('strong', { text: `Promote ${ids.length} selected to a task in` }),
    select(state.projects.filter((p) => !p.archived).map((p) => [p.key, `${p.key} · ${p.name}`]), view.promoteTo,
      (v) => { view.promoteTo = v; }, { 'aria-label': 'Project for the new task' }),
    titleInput,
    button('Create task', () => runAction(cb, async () => {
      const res = await api.promoteFeedback(ids, view.promoteTo, titleInput.value.trim());
      showToast(`Created ${res.task.key} from ${res.feedback.length} feedback item(s)`);
      view.selected.clear();
      clearDraft('feedback-promote');
    }), 'btn btn-primary'),
  ]);
}

function entryCard(e, cb, showUser) {
  const checkbox = el('input', {
    type: 'checkbox',
    'aria-label': `Select feedback ${e.id}`,
    disabled: Boolean(e.task_ref),
    onChange: (ev) => {
      if (ev.target.checked) view.selected.add(e.id); else view.selected.delete(e.id);
      cb.redraw();
    },
  });
  checkbox.checked = view.selected.has(e.id);

  const meta = [e.category, e.severity !== 'medium' ? e.severity : null, e.count > 1 ? `reported ${e.count}×` : null,
    showUser && e.user_handle ? e.user_handle : null, e.client_name ? `${e.client_name} ${e.client_version || ''}`.trim() : null,
    e.project_key || null, new Date(e.created_at).toLocaleString()].filter(Boolean).join(' · ');

  const body = [];
  for (const [label, text] of [['Details', e.details], ['Suggestion', e.suggestion], ['Example', e.example]]) {
    if (text) body.push(el('div', { class: 'feedback-field' }, [el('span', { class: 'muted', text: `${label}: ` }), text]));
  }
  if (e.context) {
    const det = el('details', {
      onToggle: (ev) => { if (ev.target.open) view.openContext.add(e.id); else view.openContext.delete(e.id); },
    }, [
      el('summary', { class: 'muted', text: 'Captured context' }),
      el('pre', { text: JSON.stringify(e.context, null, 2) }),
    ]);
    det.open = view.openContext.has(e.id);
    body.push(det);
  }

  const noteInput = el('input', {
    placeholder: 'Triage note',
    value: e.triage_note || '',
    'aria-label': `Triage note for feedback ${e.id}`,
    dataset: { draft: `feedback-note:${e.id}`, draftKeep: '' },
  });
  const statusSelect = select(STATUSES, e.status, null,
    { 'aria-label': `Status of feedback ${e.id}`, dataset: { draft: `feedback-status:${e.id}`, draftKeep: '' } });
  const triage = el('form', {
    class: 'resolve-inline',
    onSubmit: async (ev) => {
      ev.preventDefault();
      await runAction(cb, async () => {
        await api.triageFeedback(e.id, { status: statusSelect.value, triage_note: noteInput.value });
        clearDraft(`feedback-note:${e.id}`);
        clearDraft(`feedback-status:${e.id}`);
        showToast(`Feedback #${e.id} updated`);
      });
    },
  }, [
    statusSelect,
    noteInput,
    el('button', { type: 'submit', class: 'btn', text: 'Save' }),
  ]);

  return el('div', { class: `card feedback-card status-${e.status}` }, [
    el('div', { class: 'feedback-head' }, [
      checkbox,
      el('span', { class: 'mono', text: `#${e.id}` }),
      el('span', { class: `badge ${statusBadgeClass(e.status)}`, text: e.status }),
      el('strong', { text: e.summary }),
      e.task_ref ? el('button', { type: 'button', class: 'chip', text: e.task_ref, onClick: () => cb.selectTask(e.task_ref) }) : null,
    ]),
    el('div', { class: 'muted', text: meta }),
    ...body,
    e.triage_note ? el('div', { class: 'muted', text: `Note: ${e.triage_note}` }) : null,
    triage,
  ]);
}

export async function renderFeedbackView(container, state, cb) {
  const entries = await cb.load.listFeedback(view.filters);
  // Drop selections of entries that are gone from this list.
  const ids = new Set(entries.map((e) => e.id));
  for (const id of [...view.selected]) if (!ids.has(id)) view.selected.delete(id);

  const showUser = new Set(entries.map((e) => e.user_id)).size > 1;
  const frag = document.createDocumentFragment();
  frag.append(filterBar(cb));
  const bar = promoteBar(state, cb, entries);
  if (bar) frag.append(bar);

  if (!entries.length) {
    frag.append(el('div', { class: 'card' }, [
      el('h3', { text: 'No feedback here' }),
      el('p', { class: 'muted', text: 'Agents send feedback about ptm with the ptm_feedback tool; it shows up here for triage.' }),
    ]));
    container.replaceChildren(frag);
    return;
  }

  const groups = new Map();
  for (const e of entries) {
    const k = e.tool || 'General';
    if (!groups.has(k)) groups.set(k, []);
    groups.get(k).push(e);
  }
  const ordered = [...groups.entries()].sort((a, b) =>
    b[1].reduce((n, e) => n + e.count, 0) - a[1].reduce((n, e) => n + e.count, 0));
  for (const [tool, list] of ordered) {
    const reports = list.reduce((n, e) => n + e.count, 0);
    frag.append(el('h3', { class: 'feedback-group', text: `${tool} · ${list.length} item(s), ${reports} report(s)` }));
    for (const e of list) frag.append(entryCard(e, cb, showUser));
  }
  container.replaceChildren(frag);
}
