import { api, readsWith } from './api.js';
import { askBlock, askConfirm, askText, confirmStale } from './ask.js';
import { clearDraft, isDirty, isSwapping, swapKeepingDrafts } from './drafts.js';
import { button, select, taskLink } from './ui.js';
import { reviewTask } from './feedback.js';
import { renderMarkdownDOM } from './markdown.js';
import { el, makeTaskBadges, relTime, showToast } from './utils.js';

const KINDS = ['task', 'decision', 'question', 'bug', 'chore', 'epic'];
const PRIORITIES = [['0', 'P0 Critical'], ['1', 'P1 High'], ['2', 'P2 Medium'], ['3', 'P3 Low']];
const DIFFICULTIES = [['', 'Unset'], ['trivial', 'Trivial'], ['easy', 'Easy'], ['medium', 'Medium'], ['hard', 'Hard'], ['expert', 'Expert']];
const RELATIONS = ['related', 'see_also', 'supersedes', 'informed_by', 'duplicates', 'discovered_from'];

let loading = new AbortController();

export function closeInspector(state) {
  loading.abort();
  state.selectedTaskKey = '';
  document.getElementById('inspector-drawer').classList.add('hidden');
}

// Loads the task into the drawer. Opening another task, or closing the drawer, cancels it.
export async function openInspector(taskKey, state, cb) {
  loading.abort();
  loading = new AbortController();
  const { signal } = loading;
  const body = document.getElementById('inspector-body');
  document.getElementById('inspector-drawer').classList.remove('hidden');
  const reloading = body.dataset.taskKey === taskKey;
  if (!reloading) {
    state.editingDescOf = '';
    delete body.dataset.taskKey;
    body.replaceChildren(el('p', { class: 'muted', text: `Loading ${taskKey}...` }));
  }

  let detail;
  try {
    detail = await readsWith(signal).getTask(taskKey);
  } catch (err) {
    if (signal.aborted) return;
    if (reloading && err.code !== 'NOT_FOUND') {
      showToast(err.message, true); // keep the panel, and anything typed in it
      return;
    }
    delete body.dataset.taskKey;
    body.replaceChildren(
      el('div', { class: 'inspector-header' }, [el('p', { class: 'muted', text: err.message }), closeButton(cb)]),
    );
    return;
  }
  if (signal.aborted) return;

  const ctx = { detail, state, cb, ...taskEditing(detail, cb) };
  const content = document.createDocumentFragment();
  content.append(...[header, blockedBanner, staleBanner, actions, quickFields, description, filesAndTags,
    subtasks, relations, staleRules, comments, history].map((section) => section(ctx)).filter(Boolean));
  const conflicts = swapKeepingDrafts(body, content);
  body.dataset.taskKey = taskKey;
  if (conflicts.length) body.querySelector('.inspector-header').after(conflictBanner(conflicts, ctx));
}

// How the sections change the task: act runs any action, update saves fields, saveOnBlur makes a
// text field that saves itself, addForm a small form that adds something to the task.
function taskEditing(detail, cb) {
  const draftId = (field) => `${field}:${detail.key}`;

  // Run an API action, then refresh. Errors become a toast; true means the action worked.
  async function act(fn) {
    try {
      await fn();
    } catch (err) {
      const stale = err.code === 'VERSION_MISMATCH';
      showToast(stale ? `${detail.key} changed elsewhere, so nothing was saved. Loaded the latest version.` : err.message, true);
      if (stale) await cb.refresh();
      return false;
    }
    await cb.refresh();
    return true;
  }

  // Optimistic concurrency: refuse to overwrite edits made since this panel loaded.
  const update = (payload) => api.updateTask(detail.key, { ...payload, expected_version: detail.version });

  // Save a field when focus leaves it, if it changed. send(value) returns the request, or
  // something falsy when there is nothing to save. The old value comes back on failure.
  const saveOnBlur = (send) => async (e) => {
    const field = e.target;
    if (isSwapping() || !isDirty(field)) return;
    const saved = field.defaultValue;
    const request = send(field.value);
    if (!request) {
      field.value = saved;
      return;
    }
    // Count the text as saved while the request runs, so a live update does not treat it as a draft.
    const typed = field.value;
    field.defaultValue = typed;
    field.value = typed;
    if (!(await act(() => request))) {
      field.defaultValue = saved;
      field.value = saved;
    }
  };

  // fields are el() nodes with a name; submit(values) sends them. Their drafts go once it worked.
  const addForm = (fields, buttonText, buttonClass, submit) => el('form', {
    class: 'resolve-inline',
    onSubmit: async (e) => {
      e.preventDefault();
      const values = Object.fromEntries([...new FormData(e.target)].map(([k, v]) => [k, v.trim()]));
      if (!values[fields[0].name]) return;
      await act(async () => {
        await submit(values);
        for (const f of fields) if (f.dataset.draft) clearDraft(f.dataset.draft);
      });
    },
  }, [...fields, el('button', { type: 'submit', class: buttonClass, text: buttonText })]);

  return { draftId, act, update, saveOnBlur, addForm };
}

const closeButton = (cb) => el('button', { type: 'button', class: 'icon-btn', text: '✕', title: 'Close inspector', 'aria-label': 'Close inspector', onClick: () => cb.closeTask() });

const headRow = (...children) => el('div', { style: 'display:flex;justify-content:space-between;align-items:center;gap:8px;' }, children);

function header({ detail, cb, draftId, saveOnBlur, update }) {
  return el('div', { class: 'inspector-header' }, [
    el('div', { style: 'flex:1;min-width:0;' }, [
      el('div', { style: 'display:flex;align-items:center;gap:6px;margin-bottom:6px;flex-wrap:wrap;' }, [
        el('span', { class: 'mono', style: 'font-weight:700;', text: detail.key }),
        ...makeTaskBadges(detail),
      ]),
      el('input', {
        type: 'text',
        value: detail.title,
        'aria-label': 'Title',
        style: 'font-weight:600;font-size:15px;',
        dataset: { draft: draftId('title') },
        onBlur: saveOnBlur((val) => val.trim() && update({ title: val.trim() })),
      }),
    ]),
    closeButton(cb),
  ]);
}

// External block (with optional review date)
function blockedBanner({ detail }) {
  if (detail.status !== 'blocked') return null;
  const due = detail.review_after && detail.review_after <= new Date().toISOString().slice(0, 10);
  return el('div', { class: 'stale-banner' }, [
    el('strong', { text: due ? 'Blocked (due for review)' : 'Blocked' }),
    el('div', { style: 'margin-top:4px;', text: detail.blocked_reason || 'No reason given' }),
    detail.review_after ? el('div', { class: 'muted', text: `Review after ${detail.review_after}` }) : null,
    detail.wait_check?.last_error ? el('div', { class: 'muted', text: `ptm cannot check this wait (${detail.wait_check.failures} failed): ${detail.wait_check.last_error}` }) : null,
  ]);
}

function staleBanner({ detail, act }) {
  if (!detail.needs_update) return null;
  const clearThis = () => act(async () => {
    await api.clearUpdate(detail.key, { recursive: false });
    showToast(`Cleared needs_update on ${detail.key}`);
  });
  const clearTree = () => act(async () => {
    const r = await api.clearUpdate(detail.key, { recursive: true });
    showToast(`Cleared ${r.cleared_keys?.length || 0} task(s)`);
  });
  return el('div', { class: 'stale-banner' }, [
    headRow(
      el('strong', { text: `Needs Update (${detail.needs_update_source || 'direct'})` }),
      el('div', { style: 'display:flex;gap:6px;' }, [
        button('Clear This', clearThis, 'btn-xs'),
        detail.is_leaf ? null : button('Clear Tree', clearTree, 'btn-xs'),
      ]),
    ),
    detail.needs_update_origin_key && detail.needs_update_origin_key !== detail.key
      ? el('div', { class: 'muted', text: `Inherited from ${detail.needs_update_origin_key}` })
      : null,
    el('div', { style: 'margin-top:4px;', text: detail.needs_update_reason }),
  ]);
}

function conflictBanner(conflicts, { detail, state, cb }) {
  const names = conflicts.map((n) => n.dataset.draft.split(':')[0].replace('_', ' ')).join(', ');
  return el('div', { class: 'stale-banner' }, [
    el('strong', { text: `Changed elsewhere while you were editing: ${names}` }),
    el('div', { style: 'margin:4px 0;', text: 'Your unsaved text is still here. Saving it replaces the newer version.' }),
    button('Discard my edits', () => {
      for (const n of conflicts) n.value = n.defaultValue;
      state.editingDescOf = '';
      openInspector(detail.key, state, cb);
    }, 'btn-xs'),
  ]);
}

function actions({ detail, cb, act }) {
  const { key } = detail;
  const openKids = detail.children_open || 0;
  const closed = detail.status === 'done' || detail.status === 'cancelled';

  const done = async () => {
    if (openKids > 0 && !await askConfirm({
      title: `Complete ${key} and its subtasks?`, message: `${key} still has ${openKids} open subtask(s). They will ALL be marked done too.`, ok: 'Complete all',
    })) return;
    const resolution = await askText({ title: `Complete ${key}`, label: 'Resolution or outcome (optional)', value: detail.resolution || '', ok: 'Complete' });
    if (resolution === null) return;
    await act(async () => {
      const res = await confirmStale((ack) => api.doneTask(key, {
        resolution, by_user: true, complete_children: openKids > 0, ack_stale: ack,
      }));
      if (res) showToast(`Completed ${key}`);
    });
  };
  const block = async () => {
    const wait = await askBlock(key);
    if (wait) await act(() => api.blockTask(key, wait));
  };
  const cancel = async () => {
    const reason = await askText({
      title: `Cancel ${key}`,
      message: openKids > 0 ? `${key} still has ${openKids} open subtask(s). They will ALL be cancelled too.` : '',
      label: 'Why? (optional)',
      ok: openKids > 0 ? 'Cancel all of them' : 'Cancel task',
      danger: true,
    });
    if (reason === null) return;
    await act(async () => {
      const res = await api.cancelTask(key, reason);
      const waiting = res.impacted_dependents.map((d) => d.key).join(', ');
      showToast(`Cancelled ${key}${waiting ? `. Still waiting on it: ${waiting}` : ''}`);
    });
  };
  const remove = async () => {
    const kids = detail.children?.length || 0;
    const deps = detail.dependents?.filter((d) => d.status !== 'done' && d.status !== 'cancelled').length || 0;
    const message = [
      'This cannot be undone.',
      kids > 0 ? `It also deletes its ${kids} subtask(s) and everything under them.` : '',
      deps > 0 ? `${deps} open task(s) depend on it and will lose that dependency.` : '',
    ].filter(Boolean).join('\n\n');
    if (!await askConfirm({ title: `Permanently delete ${key}?`, message, ok: 'Delete', danger: true })) return;
    try {
      const res = await api.deleteTask(key, kids > 0);
      if (res?.impacted_dependents?.length) {
        showToast(`Removed dependency on ${key} from: ${res.impacted_dependents.map((d) => d.key).join(', ')}`);
      }
    } catch (err) {
      showToast(err.message, true);
      return;
    }
    await cb.go({ task: '' }, { replace: true, reload: true });
  };

  const reopen = () => act(async () => {
    const res = await api.reopenTask(key);
    if (res?.dependents?.length) {
      showToast(`These depend on ${key} and may need another look: ${res.dependents.map((d) => d.key).join(', ')}`);
    }
  });

  if (detail.review) {
    const reject = async () => {
      const reason = await askText({ title: `Reject ${key}`, label: 'Why?', required: true, ok: 'Reject', danger: true });
      if (reason !== null) await reviewTask(key, false, reason, cb);
    };
    return el('div', { style: 'display:flex;flex-wrap:wrap;gap:6px;margin-top:10px;' }, [
      button('Accept', () => reviewTask(key, true, '', cb), 'btn btn-primary'),
      button('Reject', reject),
      button('Delete', remove, 'btn btn-danger'),
    ]);
  }

  return el('div', { style: 'display:flex;flex-wrap:wrap;gap:6px;margin-top:10px;' }, [
    detail.status === 'todo' && detail.is_leaf ? button('Start', () => act(() => confirmStale((ack) => api.startTask(key, ack)))) : null,
    ...(closed ? [button('Reopen', reopen)] : [
      button(detail.owner_role === 'user' ? 'Resolve' : 'Mark Done', done, 'btn btn-primary'),
      detail.status === 'blocked' ? button('Unblock', () => act(() => api.unblockTask(key))) : button('Block', block),
      button('Cancel Task', cancel),
    ]),
    button('Flag Needs Update', () => cb.openFlagUpdate(detail)),
    button('Split', () => cb.openSplit(detail)),
    button('Delete', remove, 'btn btn-danger'),
  ]);
}

function quickFields({ detail, draftId, act, update, saveOnBlur }) {
  // A refused change puts the old choice back.
  const choice = (label, field, options, read = (v) => v) => {
    const previous = String(detail[field] ?? '');
    return el('label', {}, [label, select(options, previous, async (v, e) => {
      if (!await act(() => update({ [field]: read(v) }))) e.target.value = previous;
    })]);
  };
  return el('div', { class: 'inspector-controls' }, [
    choice('Owner', 'owner_role', [['agent', 'Agent'], ['user', 'User']]),
    choice('Kind', 'kind', KINDS),
    choice('Priority', 'priority', PRIORITIES, Number),
    choice('Difficulty', 'difficulty', DIFFICULTIES),
    el('label', {}, ['Parent Key', el('input', {
      type: 'text',
      value: detail.parent_key || '',
      placeholder: 'none (top-level)',
      dataset: { draft: draftId('parent') },
      onBlur: saveOnBlur((val) => val.trim() !== (detail.parent_key || '') && api.moveTask(detail.key, val.trim() || 'none')),
    })]),
  ]);
}

// Description, acceptance criteria and resolution: shown as text, or as an editor.
function description(ctx) {
  const { detail, state } = ctx;
  const section = el('div', { class: 'inspector-section' });
  const draw = () => {
    const editing = state.editingDescOf === detail.key;
    const toggle = () => {
      state.editingDescOf = editing ? '' : detail.key;
      draw();
    };
    section.replaceChildren(
      headRow(el('h3', { text: 'Description & Acceptance Criteria' }), button(editing ? 'Preview' : 'Edit', toggle, 'btn-xs')),
      ...(editing ? descriptionEditor(ctx) : descriptionText(detail)),
    );
  };
  draw();
  return section;
}

function descriptionText(detail) {
  return [
    el('div', { class: 'markdown-body' }, renderMarkdownDOM(detail.description)),
    detail.acceptance_criteria ? el('h4', { text: 'Acceptance criteria' }) : null,
    detail.acceptance_criteria ? el('div', { class: 'markdown-body' }, renderMarkdownDOM(detail.acceptance_criteria)) : null,
    detail.resolution ? el('div', { style: 'margin-top:8px;padding:8px;border-radius:6px;background:var(--done-soft);' }, [
      el('h4', { text: 'Resolution' }),
      el('div', { class: 'markdown-body' }, renderMarkdownDOM(detail.resolution)),
    ]) : null,
  ].filter(Boolean);
}

function descriptionEditor({ detail, state, draftId, act, update }) {
  const text = el('textarea', { rows: 4, placeholder: 'Markdown description...', 'aria-label': 'Description', text: detail.description || '', dataset: { draft: draftId('description') } });
  const acceptance = el('textarea', { rows: 3, placeholder: 'Acceptance criteria...', 'aria-label': 'Acceptance criteria', style: 'margin-top:6px;', text: detail.acceptance_criteria || '', dataset: { draft: draftId('acceptance') } });
  // On failure the editor stays open with the text in it.
  const save = () => act(async () => {
    const payload = {};
    if (isDirty(text)) payload.description = text.value;
    if (isDirty(acceptance)) payload.acceptance_criteria = acceptance.value;
    if (Object.keys(payload).length) await update(payload);
    state.editingDescOf = '';
  });
  return [text, acceptance, button('Save', save, 'btn btn-primary', { style: 'margin-top:6px;' })];
}

function filesAndTags({ detail, draftId, update, saveOnBlur }) {
  const saveList = (field, separator) => saveOnBlur((val) => {
    const next = val.split(separator).map((s) => s.trim()).filter(Boolean);
    return JSON.stringify(next) !== JSON.stringify(detail[field] || []) && update({ [field]: next });
  });
  const files = detail.file_refs || [];
  return el('div', { class: 'inspector-section' }, [
    el('h3', { text: 'Files & Tags' }),
    el('label', { class: 'muted' }, ['File refs (one per line)',
      el('textarea', { rows: Math.max(2, files.length), text: files.join('\n'), dataset: { draft: draftId('file_refs') }, onBlur: saveList('file_refs', '\n') })]),
    el('label', { class: 'muted', style: 'margin-top:6px;display:block;' }, ['Tags (comma-separated)',
      el('input', { type: 'text', value: (detail.tags || []).join(', '), dataset: { draft: draftId('tags') }, onBlur: saveList('tags', ',') })]),
  ]);
}

function subtasks({ detail, cb }) {
  return el('div', { class: 'inspector-section' }, [
    headRow(
      el('h3', { text: `Subtasks (${detail.children_done}/${detail.children_total})` }),
      button('+ Add Subtask', () => cb.openNewTask(detail.key), 'btn-xs'),
    ),
    detail.children?.length
      ? el('div', { style: 'display:flex;flex-direction:column;gap:4px;' }, detail.children.map((c) => el('button', {
        type: 'button',
        class: 'tree-row',
        onClick: () => cb.selectTask(c.key),
      }, [
        el('span', { class: `status-dot ${c.status}` }),
        el('span', { class: 'tree-key', text: c.key }),
        el('span', { class: 'tree-title', text: c.title }),
      ])))
      : el('p', { class: 'muted', text: 'Leaf task (no subtasks).' }),
  ]);
}

// A chip that opens another task, with a button that removes the link to it.
const linkChip = ({ state, cb, act }, key, text, removeTitle, remove, attrs = {}) => el('span', { class: 'chip', ...attrs }, [
  taskLink(key, state, cb, text),
  button('×', () => act(remove), '', { title: removeTitle, 'aria-label': `${removeTitle} ${key}` }),
]);

function relations(ctx) {
  const { detail, cb, draftId, addForm } = ctx;
  const refs = detail.references || [];
  const backRefs = detail.referenced_by || [];
  return el('div', { class: 'inspector-section' }, [
    el('h3', { text: 'Dependencies & References' }),
    el('div', { class: 'chip-list' }, (detail.dependencies || []).map((d) =>
      linkChip(ctx, d.key, `${d.key} (${d.status})`, 'Remove dependency', () => api.removeDep(detail.key, d.key)))),
    addForm([
      el('input', { name: 'dep', dataset: { draft: draftId('dep') }, 'aria-label': 'Depends on', placeholder: 'Add dependency key (e.g. LOW-5)' }),
    ], '+ Dep', 'btn-xs', ({ dep }) => api.addDep(detail.key, dep)),
    detail.dependents?.length ? el('div', { class: 'chip-list', style: 'margin-top:8px;' }, [
      el('span', { class: 'muted', text: 'Blocks:' }),
      ...detail.dependents.map((d) => button(d.key, () => cb.selectTask(d.key), 'chip')),
    ]) : null,
    refs.length || backRefs.length ? el('div', { class: 'chip-list', style: 'margin-top:8px;' }, [
      el('span', { class: 'muted', text: 'Refs:' }),
      ...refs.map((r) => linkChip(ctx, r.to_key, `${r.relation_type} -> ${r.to_key}`, 'Remove reference', () => api.removeRef(detail.key, r.to_key, r.relation_type))),
      ...backRefs.map((r) => button(`${r.from_key} (${r.relation_type})`, () => cb.selectTask(r.from_key), 'chip')),
    ]) : null,
    addForm([
      el('input', { name: 'to', dataset: { draft: draftId('ref') }, 'aria-label': 'Reference to', placeholder: 'Reference key (e.g. LOW-9)' }),
      select(RELATIONS, 'related', null, { name: 'type', 'aria-label': 'Kind of reference', style: 'width:auto;', dataset: { draft: draftId('ref_type') } }),
    ], '+ Ref', 'btn-xs', ({ to, type }) => api.addRef(detail.key, to, type, '')),
  ]);
}

// Completion-triggered staleness rules
function staleRules(ctx) {
  const { detail, draftId, addForm } = ctx;
  const chip = (text, otherKey, r) => linkChip(ctx, otherKey, text, 'Remove rule', () => api.removeStaleRule(r.target_key, r.when_key), { title: r.reason || '' });
  return el('div', { class: 'inspector-section' }, [
    el('h3', { text: 'Staleness Rules' }),
    el('div', { class: 'chip-list' }, [
      ...(detail.stale_when || []).map((r) => chip(`Stale when ${r.when_key} is done`, r.when_key, r)),
      ...(detail.makes_stale || []).map((r) => chip(`Makes ${r.target_key} stale when done`, r.target_key, r)),
    ]),
    addForm([
      el('input', { name: 'when', dataset: { draft: draftId('rule_when') }, 'aria-label': 'Stale when this task is done', placeholder: 'Needs update when this is done (e.g. LOW-5)' }),
      el('input', { name: 'reason', dataset: { draft: draftId('rule_reason') }, 'aria-label': 'Why it goes stale', placeholder: 'Why (optional)' }),
    ], '+ Rule', 'btn-xs', ({ when, reason }) => api.addStaleRule(detail.key, when, reason)),
  ]);
}

function comments({ detail, draftId, addForm }) {
  const list = detail.comments || [];
  return el('div', { class: 'inspector-section' }, [
    el('h3', { text: `Comments (${list.length})` }),
    ...list.map((c) => el('div', { style: 'padding:6px 0;border-bottom:1px solid var(--border);' }, [
      headRow(
        el('span', { class: `badge ${c.author_role === 'user' ? 'badge-user' : 'badge-agent'}`, text: c.author_name || c.author_role }),
        el('span', { class: 'muted', text: relTime(c.created_at) }),
      ),
      el('div', { class: 'markdown-body', style: 'margin-top:4px;' }, renderMarkdownDOM(c.body)),
    ])),
    addForm([
      el('input', { name: 'body', dataset: { draft: draftId('comment') }, 'aria-label': 'Comment', placeholder: 'Add comment...' }),
    ], 'Post', 'btn', ({ body }) => api.addComment(detail.key, body)),
  ]);
}

const words = (name) => name.replaceAll('_', ' ');
const heading = (name) => words(name).replace(/^./, (c) => c.toUpperCase());

// What happened to a task, newest first, with the text its updates replaced.
export function historyList(events) {
  if (!events.length) return el('p', { class: 'muted', text: 'No activity recorded.' });
  return el('div', {}, events.map(({ action, payload, actor_role: role, actor_name: name, created_at: at }) => el('div', { style: 'padding:6px 0;border-bottom:1px solid var(--border);' }, [
    headRow(
      el('span', {}, [
        el('span', { class: `badge ${role === 'user' ? 'badge-user' : 'badge-agent'}`, text: name || role }),
        ` ${words(action)}${payload?.fields?.length ? `: ${payload.fields.map(words).join(', ')}` : ''}`,
      ]),
      el('span', { class: 'muted', text: relTime(at) }),
    ),
    ...Object.entries(payload?.previous || {}).map(([field, was]) => el('details', {}, [
      el('summary', { class: 'muted', text: `${heading(field)} before` }),
      el('pre', { style: 'white-space:pre-wrap;overflow-wrap:anywhere;', text: [was].flat().join('\n') || '(empty)' }),
    ])),
  ])));
}

// The history loads when it is opened, and stays open while the panel refreshes.
function history({ detail, state }) {
  const list = el('div');
  const box = el('details', {
    class: 'inspector-section',
    onToggle: async () => {
      state.historyOf = box.open ? detail.key : '';
      if (!box.open) return;
      try {
        list.replaceChildren(historyList(await api.getTaskActivity(detail.key)));
      } catch (err) {
        list.replaceChildren(el('p', { class: 'muted', text: err.message }));
      }
    },
  }, [el('summary', {}, [el('strong', { text: 'History' })]), list]);
  box.open = state.historyOf === detail.key;
  return box;
}
