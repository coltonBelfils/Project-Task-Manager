import { api } from './api.js';
import { clearDraft } from './drafts.js';
import { button, runAction, taskLink } from './ui.js';
import { el, showToast } from './utils.js';

// Reports whose captured context is open. It survives the re-renders that every live change triggers.
const openContext = new Set();

const SEVERITY_BADGE = { high: 'badge-blocked', medium: 'badge-stale', low: 'badge-neutral' };

const reasonDraft = (key) => `feedback-reason:${key}`;

// Sends the user's review of a task. True means it was recorded.
export const reviewTask = (key, accept, reason, cb) => runAction(cb, async () => {
  await api.reviewTask(key, accept, reason);
  clearDraft(reasonDraft(key));
  showToast(accept ? `Accepted ${key}. It is ready to work on.` : `Rejected ${key}`);
});

function reviewForm({ task }, cb) {
  const reason = el('input', {
    name: 'reason', placeholder: 'Reason (needed to reject)', 'aria-label': `Reason for ${task}`, dataset: { draft: reasonDraft(task), draftKeep: '' },
  });
  const review = (accept) => {
    const text = reason.value.trim();
    if (!accept && !text) {
      showToast('Say why you reject it.', true);
      reason.focus();
      return;
    }
    reviewTask(task, accept, text, cb);
  };
  return el('div', { class: 'resolve-inline' }, [
    reason,
    button('Accept', () => review(true), 'btn btn-primary', { 'aria-label': `Accept ${task}` }),
    button('Reject', () => review(false), 'btn', { 'aria-label': `Reject ${task}` }),
  ]);
}

function capturedContext({ id, context }) {
  const details = el('details', {
    onToggle: (ev) => { if (ev.target.open) openContext.add(id); else openContext.delete(id); },
  }, [
    el('summary', { class: 'muted', text: 'Captured context' }),
    el('pre', { text: JSON.stringify(context, null, 2) }),
  ]);
  details.open = openContext.has(id);
  return details;
}

function reportCard(r, state, cb) {
  const meta = [
    `from ${r.reporter}`, r.author_name, `${r.client_name || ''} ${r.client_version || ''}`.trim(),
    r.project_key && `working in ${r.project_key}`, new Date(r.created_at).toLocaleString(),
  ].filter(Boolean).join(' · ');
  return el('div', { class: 'card feedback-card' }, [
    el('div', { class: 'feedback-head' }, [
      r.task ? el('span', { class: 'tree-key', text: r.task }) : null,
      el('span', { class: 'badge badge-neutral', text: r.category }),
      el('span', { class: `badge ${SEVERITY_BADGE[r.severity] || 'badge-neutral'}`, text: r.severity }),
      r.count > 1 ? el('span', { class: 'badge badge-wip', text: `Reported ${r.count}×` }) : null,
      r.task ? taskLink(r.task, state, cb, r.summary, { class: 'feedback-title' }) : el('strong', { text: r.summary }),
    ]),
    el('div', { class: 'muted', text: meta }),
    ...[['Details', r.details], ['Suggestion', r.suggestion], ['Example', r.example]].filter(([, text]) => text)
      .map(([label, text]) => el('div', { class: 'feedback-field' }, [el('span', { class: 'muted', text: `${label}: ` }), text])),
    r.context ? capturedContext(r) : null,
    r.task ? reviewForm(r, cb)
      : el('p', { class: 'muted', text: 'You can review this once the project that receives feedback exists: the one with key PTM, or $PTM_FEEDBACK_PROJECT.' }),
  ]);
}

export async function renderFeedbackView(container, state, cb) {
  const reports = await cb.load.listFeedback();
  const frag = document.createDocumentFragment();
  if (!reports.length) {
    frag.append(el('div', { class: 'card' }, [
      el('h3', { text: 'Nothing to review' }),
      el('p', { class: 'muted', text: 'Agents report what slows them down in ptm with the ptm_feedback tool. Each report waits here until you accept it as a task or reject it.' }),
    ]));
  }
  const groups = new Map();
  for (const r of reports) {
    const tool = r.tool || 'General';
    groups.set(tool, [...(groups.get(tool) || []), r]);
  }
  const total = (list) => list.reduce((n, r) => n + r.count, 0);
  for (const [tool, list] of [...groups].sort((a, b) => total(b[1]) - total(a[1]))) {
    frag.append(el('h3', { class: 'feedback-group', text: `${tool} · ${list.length} to review, reported ${total(list)}×` }));
    for (const r of list) frag.append(reportCard(r, state, cb));
  }
  container.replaceChildren(frag);
}
