import { api } from './api.js';
import { el, showToast } from './utils.js';

const STATUSES = ['new', 'acknowledged', 'planned', 'done', 'wont_fix', 'duplicate'];
const CATEGORIES = ['ergonomics', 'efficiency', 'missing_capability', 'docs', 'error_message', 'bug', 'praise', 'other'];

// View state survives the re-renders that every SSE change triggers, so a triage note being
// typed or a promotion selection is not wiped by an unrelated update (see PTM-35).
const view = {
  filters: { status: 'open', category: '', tool: '' },
  selected: new Set(),
  drafts: new Map(), // id -> { status, note }
  promote: { project: '', title: '' },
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

function select(options, value, onChange, attrs = {}) {
  const s = el('select', { ...attrs, onChange: (e) => onChange(e.target.value) });
  for (const opt of options) {
    const [v, label] = Array.isArray(opt) ? opt : [opt, opt];
    const o = el('option', { value: v, text: label });
    if (v === value) o.selected = true;
    s.append(o);
  }
  return s;
}

function filterBar(container, state, cb) {
  const rerender = () => renderFeedbackView(container, state, cb);
  const toolInput = el('input', {
    placeholder: 'Tool (e.g. ptm_add)',
    value: view.filters.tool,
    'aria-label': 'Filter by tool',
    onChange: (e) => { view.filters.tool = e.target.value.trim(); rerender(); },
  });
  return el('div', { class: 'filter-bar' }, [
    select([['open', 'Open'], ['all', 'All'], ...STATUSES], view.filters.status,
      (v) => { view.filters.status = v; rerender(); }, { 'aria-label': 'Filter by status' }),
    select([['', 'Any category'], ...CATEGORIES], view.filters.category,
      (v) => { view.filters.category = v; rerender(); }, { 'aria-label': 'Filter by category' }),
    toolInput,
  ]);
}

function promoteBar(container, state, cb, entries) {
  const ids = [...view.selected].filter((id) => entries.some((e) => e.id === id && !e.task_ref));
  if (!ids.length) return null;
  if (!view.promote.project) view.promote.project = state.activeProjectKey || state.projects[0]?.key || '';
  const titleInput = el('input', {
    placeholder: 'Task title (default: first summary)',
    value: view.promote.title,
    'aria-label': 'Task title',
    onInput: (e) => { view.promote.title = e.target.value; },
  });
  return el('div', { class: 'card feedback-promote' }, [
    el('strong', { text: `Promote ${ids.length} selected to a task in` }),
    select(state.projects.filter((p) => !p.archived).map((p) => [p.key, `${p.key} · ${p.name}`]), view.promote.project,
      (v) => { view.promote.project = v; }, { 'aria-label': 'Project for the new task' }),
    titleInput,
    el('button', {
      type: 'button',
      class: 'btn btn-primary',
      text: 'Create task',
      onClick: async () => {
        try {
          const res = await api.promoteFeedback(ids, view.promote.project, view.promote.title.trim());
          showToast(`Created ${res.task.key} from ${res.feedback.length} feedback item(s)`);
          view.selected.clear();
          view.promote.title = '';
          await cb.refresh();
        } catch (err) {
          showToast(err.message, true);
        }
      },
    }),
  ]);
}

function entryCard(e, container, state, cb, showUser) {
  const draft = view.drafts.get(e.id) || { status: e.status, note: e.triage_note || '' };
  const setDraft = (patch) => view.drafts.set(e.id, { ...(view.drafts.get(e.id) || draft), ...patch });

  const checkbox = el('input', {
    type: 'checkbox',
    'aria-label': `Select feedback ${e.id}`,
    disabled: Boolean(e.task_ref),
    onChange: (ev) => {
      if (ev.target.checked) view.selected.add(e.id); else view.selected.delete(e.id);
      renderFeedbackView(container, state, cb);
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
    value: draft.note,
    'aria-label': `Triage note for feedback ${e.id}`,
    onInput: (ev) => setDraft({ note: ev.target.value }),
  });
  const triage = el('form', {
    class: 'resolve-inline',
    onSubmit: async (ev) => {
      ev.preventDefault();
      const d = view.drafts.get(e.id) || draft;
      try {
        await api.triageFeedback(e.id, { status: d.status, triage_note: d.note });
        view.drafts.delete(e.id);
        showToast(`Feedback #${e.id} updated`);
        await cb.refresh();
      } catch (err) {
        showToast(err.message, true);
      }
    },
  }, [
    select(STATUSES, draft.status, (v) => setDraft({ status: v }), { 'aria-label': `Status of feedback ${e.id}` }),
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
    e.triage_note && !view.drafts.has(e.id) ? el('div', { class: 'muted', text: `Note: ${e.triage_note}` }) : null,
    triage,
  ]);
}

export async function renderFeedbackView(container, state, cb) {
  // Keep focus (and the caret) in the field being edited across a re-render.
  const active = container.contains(document.activeElement) ? document.activeElement : null;
  const focusLabel = active?.getAttribute('aria-label');
  const caret = active && 'selectionStart' in active ? active.selectionStart : null;
  if (!container.childElementCount) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Loading feedback...' }));
  }
  const entries = await api.listFeedback(view.filters);
  // Drop selections and drafts for entries that are gone from this list.
  const ids = new Set(entries.map((e) => e.id));
  for (const id of [...view.selected]) if (!ids.has(id)) view.selected.delete(id);

  const showUser = new Set(entries.map((e) => e.user_id)).size > 1;
  const frag = document.createDocumentFragment();
  frag.append(filterBar(container, state, cb));
  const bar = promoteBar(container, state, cb, entries);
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
    for (const e of list) frag.append(entryCard(e, container, state, cb, showUser));
  }
  container.replaceChildren(frag);
  if (focusLabel) {
    const again = [...container.querySelectorAll('[aria-label]')].find((n) => n.getAttribute('aria-label') === focusLabel);
    if (again) {
      again.focus();
      if (caret !== null && 'setSelectionRange' in again) {
        try { again.setSelectionRange(caret, caret); } catch { /* not a text field */ }
      }
    }
  }
}
