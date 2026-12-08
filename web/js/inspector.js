import { api } from './api.js';
import { clearDraft, isDirty, isSwapping, swapKeepingDrafts } from './drafts.js';
import { confirmStale, el, makeTaskBadges, relTime, renderMarkdownDOM, showToast } from './utils.js';

let inspectSeq = 0;

export function closeInspector(state) {
  inspectSeq++;
  state.selectedTaskKey = '';
  document.getElementById('inspector-drawer').classList.add('hidden');
}

export async function openInspector(taskKey, state, cb) {
  const drawer = document.getElementById('inspector-drawer');
  const body = document.getElementById('inspector-body');
  if (!taskKey) {
    drawer.classList.add('hidden');
    return;
  }

  const seq = ++inspectSeq;
  state.selectedTaskKey = taskKey;
  drawer.classList.remove('hidden');
  const reloading = body.dataset.taskKey === taskKey;
  if (!reloading) {
    state.editingDescOf = '';
    delete body.dataset.taskKey;
    body.replaceChildren(el('p', { class: 'muted', text: `Loading ${taskKey}...` }));
  }

  let detail;
  try {
    detail = await api.getTask(taskKey);
  } catch (err) {
    if (seq !== inspectSeq) return;
    if (reloading && err.code !== 'NOT_FOUND') {
      showToast(err.message, true); // keep the panel, and anything typed in it
      return;
    }
    delete body.dataset.taskKey;
    body.replaceChildren(el('p', { class: 'muted', text: err.message }));
    return;
  }
  if (seq !== inspectSeq) return; // another task was selected meanwhile

  const draftId = (field) => `${field}:${detail.key}`;

  const frag = document.createDocumentFragment();

  // Header
  const titleInput = el('input', {
    type: 'text',
    value: detail.title,
    style: 'font-weight:600;font-size:15px;',
    dataset: { draft: draftId('title') },
    onBlur: saveOnBlur((val) => val.trim() && update({ title: val.trim() })),
  });

  frag.append(el('div', { class: 'inspector-header' }, [
    el('div', { style: 'flex:1;min-width:0;' }, [
      el('div', { style: 'display:flex;align-items:center;gap:6px;margin-bottom:6px;flex-wrap:wrap;' }, [
        el('span', { class: 'mono', style: 'font-weight:700;', text: detail.key }),
        ...makeTaskBadges(detail),
      ]),
      titleInput,
    ]),
    el('button', {
      type: 'button',
      class: 'icon-btn',
      text: '✕',
      title: 'Close inspector',
      onClick: () => closeInspector(state),
    }),
  ]));

  // External block (with optional review date)
  if (detail.status === 'blocked') {
    const due = detail.review_after && detail.review_after <= new Date().toISOString().slice(0, 10);
    frag.append(el('div', { class: 'stale-banner' }, [
      el('strong', { text: due ? 'Blocked (due for review)' : 'Blocked' }),
      el('div', { style: 'margin-top:4px;', text: detail.blocked_reason || 'No reason given' }),
      detail.review_after ? el('div', { class: 'muted', text: `Review after ${detail.review_after}` }) : null,
    ]));
  }

  // Staleness banner
  if (detail.needs_update) {
    frag.append(el('div', { class: 'stale-banner' }, [
      el('div', { style: 'display:flex;justify-content:space-between;align-items:center;gap:8px;' }, [
        el('strong', { text: `Needs Update (${detail.needs_update_source || 'direct'})` }),
        el('div', { style: 'display:flex;gap:6px;' }, [
          el('button', {
            type: 'button',
            class: 'btn-xs',
            text: 'Clear This',
            onClick: () => act(async () => {
              await api.clearUpdate(detail.key, { recursive: false });
              showToast(`Cleared needs_update on ${detail.key}`);
            }),
          }),
          !detail.is_leaf ? el('button', {
            type: 'button',
            class: 'btn-xs',
            text: 'Clear Tree',
            onClick: () => act(async () => {
              const r = await api.clearUpdate(detail.key, { recursive: true });
              showToast(`Cleared ${r.cleared_keys?.length || 0} task(s)`);
            }),
          }) : null,
        ]),
      ]),
      detail.needs_update_origin_key && detail.needs_update_origin_key !== detail.key
        ? el('div', { class: 'muted', text: `Inherited from ${detail.needs_update_origin_key}` })
        : null,
      el('div', { style: 'margin-top:4px;', text: detail.needs_update_reason }),
    ]));
  }

  // Action buttons
  const actions = el('div', { style: 'display:flex;flex-wrap:wrap;gap:6px;margin-top:10px;' });
  if (detail.status === 'todo' && detail.is_leaf) {
    actions.append(el('button', {
      type: 'button',
      class: 'btn',
      text: 'Start',
      onClick: () => act(() => confirmStale((ack) => api.startTask(detail.key, ack))),
    }));
  }
  if (detail.status !== 'done' && detail.status !== 'cancelled') {
    actions.append(el('button', {
      type: 'button',
      class: 'btn btn-primary',
      text: detail.owner_role === 'user' ? 'Resolve' : 'Mark Done',
      onClick: async () => {
        const openKids = detail.children_open || 0;
        if (!detail.is_leaf && openKids > 0 &&
            !confirm(`${detail.key} still has ${openKids} open subtask(s). Mark them ALL done too?`)) return;
        const resText = prompt('Resolution / outcome note (optional):', detail.resolution || '');
        if (resText === null) return;
        await act(async () => {
          const res = await confirmStale((ack) => api.doneTask(detail.key, {
            resolution: resText, by_user: true, complete_children: !detail.is_leaf && openKids > 0, ack_stale: ack,
          }));
          if (res) showToast(`Completed ${detail.key}`);
        });
      },
    }));
    actions.append(detail.status === 'blocked' ? el('button', {
      type: 'button',
      class: 'btn',
      text: 'Unblock',
      onClick: () => act(() => api.unblockTask(detail.key)),
    }) : el('button', {
      type: 'button',
      class: 'btn',
      text: 'Block',
      onClick: async () => {
        const reason = prompt(`What is ${detail.key} waiting for?`)?.trim();
        if (reason) await act(() => api.blockTask(detail.key, reason));
      },
    }));
    actions.append(el('button', {
      type: 'button',
      class: 'btn',
      text: 'Cancel Task',
      onClick: async () => {
        const openKids = detail.children_open || 0;
        if (openKids > 0 &&
            !confirm(`${detail.key} still has ${openKids} open subtask(s). Cancel them ALL too?`)) return;
        const reason = prompt(`Why cancel ${detail.key}? (optional)`);
        if (reason === null) return;
        await act(async () => {
          const res = await api.cancelTask(detail.key, reason);
          const waiting = res.impacted_dependents.map((d) => d.key).join(', ');
          showToast(`Cancelled ${detail.key}${waiting ? `. Still waiting on it: ${waiting}` : ''}`);
        });
      },
    }));
  } else {
    actions.append(el('button', {
      type: 'button',
      class: 'btn',
      text: 'Reopen',
      onClick: () => act(() => api.reopenTask(detail.key)),
    }));
  }
  actions.append(el('button', {
    type: 'button',
    class: 'btn',
    text: 'Flag Needs Update',
    onClick: () => cb.openFlagUpdate(detail),
  }));
  actions.append(el('button', {
    type: 'button',
    class: 'btn',
    text: 'Split',
    onClick: () => cb.openSplit(detail),
  }));
  actions.append(el('button', {
    type: 'button',
    class: 'btn btn-danger',
    text: 'Delete',
    onClick: async () => {
      const kids = detail.children?.length || 0;
      const deps = detail.dependents?.filter((d) => d.status !== 'done' && d.status !== 'cancelled').length || 0;
      let msg = `Permanently delete ${detail.key}?`;
      if (kids > 0) msg += `\n\nThis also deletes its ${kids} subtask(s) and everything under them.`;
      if (deps > 0) msg += `\n\n${deps} open task(s) depend on it and will lose that dependency.`;
      if (!confirm(msg)) return;
      try {
        const res = await api.deleteTask(detail.key, kids > 0);
        if (res?.impacted_dependents?.length) {
          showToast(`Removed dependency on ${detail.key} from: ${res.impacted_dependents.map((d) => d.key).join(', ')}`);
        }
        closeInspector(state);
        await cb.refresh();
      } catch (err) {
        showToast(err.message, true);
      }
    },
  }));
  frag.append(actions);

  // Quick fields
  const controls = el('div', { class: 'inspector-controls' }, [
    el('label', {}, ['Owner', el('select', { onChange: (e) => saveSelect(e, { owner_role: e.target.value }, detail.owner_role) }, [
      el('option', { value: 'agent', text: 'Agent', selected: detail.owner_role === 'agent' }),
      el('option', { value: 'user', text: 'User', selected: detail.owner_role === 'user' }),
    ])]),
    el('label', {}, ['Kind', el('select', { onChange: (e) => saveSelect(e, { kind: e.target.value }, detail.kind) },
      ['task', 'decision', 'question', 'bug', 'chore', 'epic'].map((k) =>
        el('option', { value: k, text: k, selected: detail.kind === k })
      )
    )]),
    el('label', {}, ['Priority', el('select', { onChange: (e) => saveSelect(e, { priority: Number(e.target.value) }, detail.priority) },
      [[0, 'P0 Critical'], [1, 'P1 High'], [2, 'P2 Medium'], [3, 'P3 Low']].map(([p, lbl]) =>
        el('option', { value: p, text: lbl, selected: detail.priority === p })
      )
    )]),
    el('label', {}, ['Difficulty', el('select', { onChange: (e) => saveSelect(e, { difficulty: e.target.value }, detail.difficulty || '') },
      [['', 'Unset'], ['trivial', 'Trivial'], ['easy', 'Easy'], ['medium', 'Medium'], ['hard', 'Hard'], ['expert', 'Expert']].map(([d, lbl]) =>
        el('option', { value: d, text: lbl, selected: (detail.difficulty || '') === d })
      )
    )]),
    el('label', {}, ['Parent Key', el('input', {
      type: 'text',
      value: detail.parent_key || '',
      placeholder: 'none (top-level)',
      dataset: { draft: draftId('parent') },
      onBlur: saveOnBlur((val) => val.trim() !== (detail.parent_key || '') && api.moveTask(detail.key, val.trim() || 'none')),
    })]),
  ]);
  frag.append(controls);

  // Description + Acceptance + Resolution
  const descSec = el('div', { class: 'inspector-section' });
  const renderDesc = () => {
    const editDesc = state.editingDescOf === detail.key;
    descSec.replaceChildren(el('div', { style: 'display:flex;justify-content:space-between;align-items:center;' }, [
      el('h3', { text: 'Description & Acceptance Criteria' }),
      el('button', { type: 'button', class: 'btn-xs', text: editDesc ? 'Preview' : 'Edit', onClick: () => { state.editingDescOf = editDesc ? '' : detail.key; renderDesc(); } }),
    ]));
    if (editDesc) {
      const taDesc = el('textarea', { rows: 4, placeholder: 'Markdown description...', text: detail.description || '', dataset: { draft: draftId('description') } });
      const taAcc = el('textarea', { rows: 3, placeholder: 'Acceptance criteria...', style: 'margin-top:6px;', text: detail.acceptance_criteria || '', dataset: { draft: draftId('acceptance') } });
      const saveBtn = el('button', {
        type: 'button',
        class: 'btn btn-primary',
        style: 'margin-top:6px;',
        text: 'Save',
        onClick: async () => {
          const payload = {};
          if (isDirty(taDesc)) payload.description = taDesc.value;
          if (isDirty(taAcc)) payload.acceptance_criteria = taAcc.value;
          // On failure the editor stays open with the text in it.
          await act(async () => {
            if (Object.keys(payload).length) await update(payload);
            state.editingDescOf = '';
          });
        },
      });
      descSec.append(taDesc, taAcc, saveBtn);
    } else {
      const md = el('div', { class: 'markdown-body' });
      md.append(renderMarkdownDOM(detail.description));
      descSec.append(md);
      if (detail.acceptance_criteria) {
        descSec.append(el('div', { class: 'muted', style: 'margin-top:6px;', text: `Acceptance: ${detail.acceptance_criteria}` }));
      }
      if (detail.resolution) {
        descSec.append(el('div', { style: 'margin-top:8px;padding:8px;border-radius:6px;background:var(--done-soft);' }, [
          el('strong', { text: 'Resolution: ' }),
          detail.resolution,
        ]));
      }
    }
  };
  renderDesc();
  frag.append(descSec);

  // File refs & Tags
  const metaSec = el('div', { class: 'inspector-section' }, [
    el('h3', { text: 'Files & Tags' }),
    el('label', { class: 'muted', text: 'File refs (one per line)' }),
    el('textarea', {
      rows: Math.max(2, (detail.file_refs || []).length),
      text: (detail.file_refs || []).join('\n'),
      dataset: { draft: draftId('file_refs') },
      onBlur: saveOnBlur((val) => saveList('file_refs', val.split('\n'))),
    }),
    el('label', { class: 'muted', style: 'margin-top:6px;display:block;', text: 'Tags (comma-separated)' }),
    el('input', {
      type: 'text',
      value: (detail.tags || []).join(', '),
      dataset: { draft: draftId('tags') },
      onBlur: saveOnBlur((val) => saveList('tags', val.split(','))),
    }),
  ]);
  frag.append(metaSec);

  // Subtasks
  const subSec = el('div', { class: 'inspector-section' }, [
    el('div', { style: 'display:flex;justify-content:space-between;align-items:center;' }, [
      el('h3', { text: `Subtasks (${detail.children_done}/${detail.children_total})` }),
      el('button', { type: 'button', class: 'btn-xs', text: '+ Add Subtask', onClick: () => cb.openNewTask(detail.key) }),
    ]),
  ]);
  if (detail.children?.length) {
    const chips = el('div', { style: 'display:flex;flex-direction:column;gap:4px;' });
    for (const c of detail.children) {
      chips.append(el('button', {
        type: 'button',
        class: 'tree-row',
        onClick: () => cb.selectTask(c.key),
      }, [
        el('span', { class: `status-dot ${c.status}` }),
        el('span', { class: 'tree-key', text: c.key }),
        el('span', { class: 'tree-title', text: c.title }),
      ]));
    }
    subSec.append(chips);
  } else {
    subSec.append(el('p', { class: 'muted', text: 'Leaf task (no subtasks).' }));
  }
  frag.append(subSec);

  // Dependencies & References
  const relSec = el('div', { class: 'inspector-section' }, [
    el('h3', { text: 'Dependencies & References' }),
    el('div', { class: 'chip-list' }, [
      ...(detail.dependencies || []).map((d) => el('span', { class: 'chip' }, [
        el('a', { href: '#task-' + d.key, class: 'mono', text: `${d.key} (${d.status})`, onClick: (e) => { e.preventDefault(); cb.selectTask(d.key); } }),
        el('button', { type: 'button', text: '×', title: 'Remove dependency', onClick: () => act(() => api.removeDep(detail.key, d.key)) }),
      ])),
    ]),
    el('form', {
      class: 'resolve-inline',
      onSubmit: async (e) => {
        e.preventDefault();
        const val = e.target.elements.dep.value.trim();
        if (!val) return;
        await act(async () => {
          await api.addDep(detail.key, val);
          clearDraft(draftId('dep'));
        });
      },
    }, [
      el('input', { name: 'dep', dataset: { draft: draftId('dep') }, placeholder: 'Add dependency key (e.g. LOW-5)' }),
      el('button', { type: 'submit', class: 'btn-xs', text: '+ Dep' }),
    ]),
    detail.dependents?.length ? el('div', { class: 'chip-list', style: 'margin-top:8px;' }, [
      el('span', { class: 'muted', text: 'Blocks:' }),
      ...detail.dependents.map((d) => el('button', { type: 'button', class: 'chip', text: d.key, onClick: () => cb.selectTask(d.key) })),
    ]) : null,
    detail.references?.length || detail.referenced_by?.length ? el('div', { class: 'chip-list', style: 'margin-top:8px;' }, [
      el('span', { class: 'muted', text: 'Refs:' }),
      ...(detail.references || []).map((r) => el('span', { class: 'chip' }, [
        el('a', { href: '#task-' + r.to_key, text: `${r.relation_type} -> ${r.to_key}`, onClick: (e) => { e.preventDefault(); cb.selectTask(r.to_key); } }),
        el('button', { type: 'button', text: '×', onClick: () => act(() => api.removeRef(detail.key, r.to_key, r.relation_type)) }),
      ])),
      ...(detail.referenced_by || []).map((r) => el('button', { type: 'button', class: 'chip', text: `${r.from_key} (${r.relation_type})`, onClick: () => cb.selectTask(r.from_key) })),
    ]) : null,
    el('form', {
      class: 'resolve-inline',
      onSubmit: async (e) => {
        e.preventDefault();
        const to = e.target.elements.to.value.trim();
        const rt = e.target.elements.rt.value;
        if (!to) return;
        await act(async () => {
          await api.addRef(detail.key, to, rt, '');
          clearDraft(draftId('ref'));
        });
      },
    }, [
      el('input', { name: 'to', dataset: { draft: draftId('ref') }, placeholder: 'Reference key (e.g. LOW-9)' }),
      el('select', { name: 'rt', style: 'width:auto;' }, ['related', 'see_also', 'supersedes', 'informed_by', 'duplicates', 'discovered_from'].map((t) => el('option', { value: t, text: t }))),
      el('button', { type: 'submit', class: 'btn-xs', text: '+ Ref' }),
    ]),
  ]);
  frag.append(relSec);

  // Completion-triggered staleness rules
  const ruleChip = (label, otherKey, r) => el('span', { class: 'chip', title: r.reason || '' }, [
    el('a', { href: '#task-' + otherKey, text: label, onClick: (e) => { e.preventDefault(); cb.selectTask(otherKey); } }),
    el('button', { type: 'button', text: '×', title: 'Remove rule', onClick: () => act(() => api.removeStaleRule(r.target_key, r.when_key)) }),
  ]);
  frag.append(el('div', { class: 'inspector-section' }, [
    el('h3', { text: 'Staleness Rules' }),
    el('div', { class: 'chip-list' }, [
      ...(detail.stale_when || []).map((r) => ruleChip(`Stale when ${r.when_key} is done`, r.when_key, r)),
      ...(detail.makes_stale || []).map((r) => ruleChip(`Makes ${r.target_key} stale when done`, r.target_key, r)),
    ]),
    el('form', {
      class: 'resolve-inline',
      onSubmit: async (e) => {
        e.preventDefault();
        const when = e.target.elements.when.value.trim();
        const reason = e.target.elements.reason.value.trim();
        if (!when) return;
        await act(async () => {
          await api.addStaleRule(detail.key, when, reason);
          clearDraft(draftId('rule_when'));
          clearDraft(draftId('rule_reason'));
        });
      },
    }, [
      el('input', { name: 'when', dataset: { draft: draftId('rule_when') }, placeholder: 'Needs update when this is done (e.g. LOW-5)' }),
      el('input', { name: 'reason', dataset: { draft: draftId('rule_reason') }, placeholder: 'Why (optional)' }),
      el('button', { type: 'submit', class: 'btn-xs', text: '+ Rule' }),
    ]),
  ]));

  // Comments
  const comSec = el('div', { class: 'inspector-section' }, [
    el('h3', { text: `Comments (${detail.comments?.length || 0})` }),
    ...(detail.comments || []).map((c) => el('div', { style: 'padding:6px 0;border-bottom:1px solid var(--border);' }, [
      el('div', { style: 'display:flex;justify-content:space-between;' }, [
        el('span', { class: `badge ${c.author_role === 'user' ? 'badge-user' : 'badge-agent'}`, text: c.author_name || c.author_role }),
        el('span', { class: 'muted', text: relTime(c.created_at) }),
      ]),
      el('div', { style: 'margin-top:4px;', text: c.body }),
    ])),
    el('form', {
      class: 'resolve-inline',
      onSubmit: async (e) => {
        e.preventDefault();
        const bodyTxt = e.target.elements.body.value.trim();
        if (!bodyTxt) return;
        await act(async () => {
          await api.addComment(detail.key, bodyTxt);
          clearDraft(draftId('comment'));
        });
      },
    }, [
      el('input', { name: 'body', dataset: { draft: draftId('comment') }, placeholder: 'Add comment...' }),
      el('button', { type: 'submit', class: 'btn', text: 'Post' }),
    ]),
  ]);
  frag.append(comSec);

  const conflicts = swapKeepingDrafts(body, frag);
  body.dataset.taskKey = taskKey;
  if (conflicts.length) {
    const names = conflicts.map((n) => n.dataset.draft.split(':')[0].replace('_', ' ')).join(', ');
    body.querySelector('.inspector-header').after(el('div', { class: 'stale-banner' }, [
      el('strong', { text: `Changed elsewhere while you were editing: ${names}` }),
      el('div', { style: 'margin:4px 0;', text: 'Your unsaved text is still here. Saving it replaces the newer version.' }),
      el('button', {
        type: 'button',
        class: 'btn-xs',
        text: 'Discard my edits',
        onClick: () => {
          for (const n of conflicts) n.value = n.defaultValue;
          state.editingDescOf = '';
          openInspector(taskKey, state, cb);
        },
      }),
    ]));
  }

  // Run an API action, then refresh. Errors become a toast; true means the action worked.
  async function act(fn) {
    try {
      await fn();
    } catch (err) {
      const stale = err.code === 'VERSION_MISMATCH';
      showToast(stale ? `${detail.key} changed elsewhere, so nothing was saved. Loaded the latest version.` : err.message, true);
      if (stale) await cb.refresh().catch(() => {});
      return false;
    }
    await cb.refresh().catch((err) => showToast(err.message, true));
    return true;
  }

  // Optimistic concurrency: refuse to overwrite edits made since this panel loaded.
  function update(payload) {
    return api.updateTask(detail.key, { ...payload, expected_version: detail.version });
  }

  function saveSelect(e, payload, previous) {
    const sel = e.target;
    return act(() => update(payload)).then((ok) => { if (!ok) sel.value = previous; });
  }

  function saveList(field, parts) {
    const next = parts.map((s) => s.trim()).filter(Boolean);
    return JSON.stringify(next) !== JSON.stringify(detail[field] || []) && update({ [field]: next });
  }

  // Save a field when focus leaves it, if it changed. send(value) returns the request, or
  // something falsy when there is nothing to save. The old value comes back on failure.
  function saveOnBlur(send) {
    return async (e) => {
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
  }
}
