import { api } from './api.js';
import { el, makeTaskBadges, relTime, renderMarkdownDOM, showToast } from './utils.js';

export function closeInspector(state) {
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

  state.selectedTaskKey = taskKey;
  drawer.classList.remove('hidden');
  body.replaceChildren(el('p', { class: 'muted', text: `Loading ${taskKey}...` }));

  let detail;
  try {
    detail = await api.getTask(taskKey);
  } catch (err) {
    body.replaceChildren(el('p', { class: 'muted', text: err.message }));
    return;
  }

  const frag = document.createDocumentFragment();

  // Header
  const titleInput = el('input', {
    type: 'text',
    value: detail.title,
    style: 'font-weight:600;font-size:15px;',
    onBlur: async () => {
      const next = titleInput.value.trim();
      if (next && next !== detail.title) {
        await runUpdate({ title: next });
      }
    },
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
            onClick: async () => {
              await api.clearUpdate(detail.key, { recursive: false });
              showToast(`Cleared needs_update on ${detail.key}`);
              await cb.refresh();
            },
          }),
          !detail.is_leaf ? el('button', {
            type: 'button',
            class: 'btn-xs',
            text: 'Clear Tree',
            onClick: async () => {
              const r = await api.clearUpdate(detail.key, { recursive: true });
              showToast(`Cleared ${r.cleared_keys?.length || 0} task(s)`);
              await cb.refresh();
            },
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
      onClick: async () => {
        let ack = false;
        if (detail.needs_update) {
          ack = confirm(`${detail.key} is flagged Needs Update (${detail.needs_update_reason || 'no reason given'}). Start anyway?`);
          if (!ack) return;
        }
        try { await api.startTask(detail.key, ack); await cb.refresh(); }
        catch (err) { showToast(err.message, true); }
      },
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
        try {
          await api.doneTask(detail.key, { resolution: resText, by_user: true, complete_children: !detail.is_leaf && openKids > 0 });
          showToast(`Completed ${detail.key}`);
          await cb.refresh();
        } catch (err) {
          showToast(err.message, true);
        }
      },
    }));
  } else {
    actions.append(el('button', {
      type: 'button',
      class: 'btn',
      text: 'Reopen',
      onClick: async () => {
        try { await api.reopenTask(detail.key); await cb.refresh(); }
        catch (err) { showToast(err.message, true); }
      },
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
    el('label', {}, ['Owner', el('select', { onChange: (e) => runUpdate({ owner_role: e.target.value }) }, [
      el('option', { value: 'agent', text: 'Agent', selected: detail.owner_role === 'agent' }),
      el('option', { value: 'user', text: 'User', selected: detail.owner_role === 'user' }),
    ])]),
    el('label', {}, ['Kind', el('select', { onChange: (e) => runUpdate({ kind: e.target.value }) },
      ['task', 'decision', 'question', 'bug', 'chore', 'epic'].map((k) =>
        el('option', { value: k, text: k, selected: detail.kind === k })
      )
    )]),
    el('label', {}, ['Priority', el('select', { onChange: (e) => runUpdate({ priority: Number(e.target.value) }) },
      [[0, 'P0 Critical'], [1, 'P1 High'], [2, 'P2 Medium'], [3, 'P3 Low']].map(([p, lbl]) =>
        el('option', { value: p, text: lbl, selected: detail.priority === p })
      )
    )]),
    el('label', {}, ['Difficulty', el('select', { onChange: (e) => runUpdate({ difficulty: e.target.value }) },
      [['', 'Unset'], ['trivial', 'Trivial'], ['easy', 'Easy'], ['medium', 'Medium'], ['hard', 'Hard'], ['expert', 'Expert']].map(([d, lbl]) =>
        el('option', { value: d, text: lbl, selected: (detail.difficulty || '') === d })
      )
    )]),
    el('label', {}, ['Parent Key', el('input', {
      type: 'text',
      value: detail.parent_key || '',
      placeholder: 'none (top-level)',
      onBlur: async (e) => {
        const val = e.target.value.trim();
        if (val !== (detail.parent_key || '')) {
          try {
            await api.moveTask(detail.key, val || 'none');
            await cb.refresh();
          } catch (err) {
            showToast(err.message, true);
          }
        }
      },
    })]),
  ]);
  frag.append(controls);

  // Description + Acceptance + Resolution
  let editDesc = false;
  const descSec = el('div', { class: 'inspector-section' });
  const renderDesc = () => {
    descSec.replaceChildren(el('div', { style: 'display:flex;justify-content:space-between;align-items:center;' }, [
      el('h3', { text: 'Description & Acceptance Criteria' }),
      el('button', { type: 'button', class: 'btn-xs', text: editDesc ? 'Preview' : 'Edit', onClick: () => { editDesc = !editDesc; renderDesc(); } }),
    ]));
    if (editDesc) {
      const taDesc = el('textarea', { rows: 4, placeholder: 'Markdown description...' });
      taDesc.value = detail.description || '';
      const taAcc = el('textarea', { rows: 3, placeholder: 'Acceptance criteria...', style: 'margin-top:6px;' });
      taAcc.value = detail.acceptance_criteria || '';
      const saveBtn = el('button', {
        type: 'button',
        class: 'btn btn-primary',
        style: 'margin-top:6px;',
        text: 'Save',
        onClick: async () => {
          await runUpdate({ description: taDesc.value, acceptance_criteria: taAcc.value });
          editDesc = false;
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
      onBlur: (e) => {
        const arr = e.target.value.split('\n').map((s) => s.trim()).filter(Boolean);
        runUpdate({ file_refs: arr });
      },
    }),
    el('label', { class: 'muted', style: 'margin-top:6px;display:block;', text: 'Tags (comma-separated)' }),
    el('input', {
      type: 'text',
      value: (detail.tags || []).join(', '),
      onBlur: (e) => {
        const arr = e.target.value.split(',').map((s) => s.trim()).filter(Boolean);
        runUpdate({ tags: arr });
      },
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
        el('button', { type: 'button', text: '×', title: 'Remove dependency', onClick: async () => { await api.removeDep(detail.key, d.key); await cb.refresh(); } }),
      ])),
    ]),
    el('form', {
      class: 'resolve-inline',
      onSubmit: async (e) => {
        e.preventDefault();
        const val = e.target.elements.dep.value.trim();
        if (!val) return;
        try {
          await api.addDep(detail.key, val);
          await cb.refresh();
        } catch (err) {
          showToast(err.message, true);
        }
      },
    }, [
      el('input', { name: 'dep', placeholder: 'Add dependency key (e.g. LOW-5)' }),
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
        el('button', { type: 'button', text: '×', onClick: async () => { await api.removeRef(detail.key, r.to_key, r.relation_type); await cb.refresh(); } }),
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
        try {
          await api.addRef(detail.key, to, rt, '');
          await cb.refresh();
        } catch (err) {
          showToast(err.message, true);
        }
      },
    }, [
      el('input', { name: 'to', placeholder: 'Reference key (e.g. LOW-9)' }),
      el('select', { name: 'rt', style: 'width:auto;' }, ['related', 'see_also', 'supersedes', 'informed_by', 'duplicates', 'discovered_from'].map((t) => el('option', { value: t, text: t }))),
      el('button', { type: 'submit', class: 'btn-xs', text: '+ Ref' }),
    ]),
  ]);
  frag.append(relSec);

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
        await api.addComment(detail.key, bodyTxt);
        await cb.refresh();
      },
    }, [
      el('input', { name: 'body', placeholder: 'Add comment...' }),
      el('button', { type: 'submit', class: 'btn', text: 'Post' }),
    ]),
  ]);
  frag.append(comSec);

  body.replaceChildren(frag);

  async function runUpdate(payload) {
    try {
      // Optimistic concurrency: refuse to overwrite edits made since this panel loaded.
      await api.updateTask(detail.key, { ...payload, expected_version: detail.version });
      await cb.refresh();
    } catch (err) {
      showToast(err.code === 'VERSION_MISMATCH' ? `${detail.key} changed elsewhere; reloaded the latest version.` : err.message, true);
      if (err.code === 'VERSION_MISMATCH') await cb.refresh();
    }
  }
}
