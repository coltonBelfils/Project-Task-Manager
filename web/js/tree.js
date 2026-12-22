import { api } from './api.js';
import { clearDraft } from './drafts.js';
import { checkbox, runAction, select } from './ui.js';
import { el, makeTaskBadges } from './utils.js';

function matches(node, f) {
  if (f.status === 'open' && (node.status === 'done' || node.status === 'cancelled')) return false;
  if (f.status === 'blocked') {
    const isBlocked = node.status === 'blocked'
      || node.effective_state === 'blocked_by_deps'
      || node.effective_state === 'blocked_external';
    if (!isBlocked) return false;
  } else if (f.status !== 'open' && f.status !== 'all' && node.status !== f.status) {
    return false;
  }
  if (f.owner && node.owner_role !== f.owner) return false;
  if (f.kind && node.kind !== f.kind) return false;
  if (f.difficulty && (node.difficulty || '') !== f.difficulty) return false;
  if (f.staleOnly && !node.needs_update) return false;
  if (f.readyOnly && node.effective_state !== 'ready') return false;
  if (f.query) {
    const q = f.query.toLowerCase();
    if (!node.key.toLowerCase().includes(q) && !node.title.toLowerCase().includes(q)) return false;
  }
  return true;
}

// The keys to show: tasks that match the filters, and every parent above one.
export function computeVisibleSet(roots, filters) {
  const visible = new Set();
  const visit = (node) => {
    let childVisible = false;
    for (const child of node.children || []) {
      if (visit(child)) childVisible = true;
    }
    const ok = matches(node, filters) || childVisible;
    if (ok) visible.add(node.key);
    return ok;
  };
  for (const r of roots) visit(r);
  return visible;
}

export async function renderTreeView(container, state, cb) {
  if (!state.activeProjectKey) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Select or create a project in the sidebar to view its task outline.' }));
    return;
  }

  const tree = await cb.load.getTree(state.activeProjectKey);

  const projectKey = state.activeProjectKey;
  const quickAddId = `quick-add:${projectKey}`;
  const frag = document.createDocumentFragment();

  // Filter bar
  const bar = el('div', { class: 'filter-bar' });
  const filter = (name, label, options) => select(options, state.filters[name], (v) => { state.filters[name] = v; drawList(); }, { 'aria-label': `${label} filter` });
  const only = (name, label) => checkbox(label, state.filters[name], (on) => { state.filters[name] = on; drawList(); });
  bar.append(
    filter('status', 'Status', [['open', 'Open tasks'], ['all', 'All statuses'], ['todo', 'Todo'], ['in_progress', 'In Progress'],
      ['blocked', 'Blocked'], ['done', 'Done'], ['cancelled', 'Cancelled']]),
    filter('owner', 'Owner', [['', 'All owners'], ['agent', 'Agent only'], ['user', 'User only']]),
    filter('kind', 'Kind', [['', 'All kinds'], ['task', 'Task'], ['decision', 'Decision'], ['question', 'Question'], ['bug', 'Bug'],
      ['chore', 'Chore'], ['epic', 'Epic']]),
    filter('difficulty', 'Difficulty', [['', 'All difficulties'], ['trivial', 'Trivial'], ['easy', 'Easy'], ['medium', 'Medium'],
      ['hard', 'Hard'], ['expert', 'Expert']]),
    only('staleOnly', 'Needs Update'),
    only('readyOnly', 'Ready Leaves'),
  );
  frag.append(bar);

  // Quick inline add at root
  const inlineWrap = el('form', {
    class: 'resolve-inline',
    style: 'margin-bottom:12px;',
    onSubmit: async (e) => {
      e.preventDefault();
      const title = e.target.elements.title.value.trim();
      if (!title) return;
      await runAction(cb, async () => {
        await api.createTask(projectKey, { title });
        clearDraft(quickAddId);
      });
    },
  }, [
    el('input', { name: 'title', dataset: { draft: quickAddId }, placeholder: `Quick add task to ${projectKey}...` }),
    el('button', { type: 'submit', class: 'btn btn-primary', text: 'Add' }),
  ]);
  frag.append(inlineWrap);

  const listWrap = el('div', { class: 'tree-list' });
  frag.append(listWrap);
  container.replaceChildren(frag);

  function drawList() {
    listWrap.replaceChildren();
    const visible = computeVisibleSet(tree, state.filters);
    let count = 0;

    function renderNode(node, depth) {
      if (!visible.has(node.key)) return;
      count++;
      const hasKids = (node.children || []).some((c) => visible.has(c.key));
      const collapsed = state.collapsedKeys.has(node.key);

      const row = el('div', {
        class: `tree-row ${state.selectedTaskKey === node.key ? 'selected' : ''} ${node.needs_update ? 'is-stale' : ''} ${node.owner_role === 'user' ? 'is-user' : ''}`,
        dataset: { taskKey: node.key },
        style: `margin-left:${depth * 22}px`,
        onClick: () => cb.selectTask(node.key),
      });

      const toggle = el('button', {
        type: 'button',
        class: 'tree-toggle',
        text: hasKids ? (collapsed ? '▸' : '▾') : '·',
        title: hasKids ? 'Expand/collapse subtasks' : 'Leaf task',
        onClick: (e) => {
          e.stopPropagation();
          if (!hasKids) return;
          if (collapsed) state.collapsedKeys.delete(node.key);
          else state.collapsedKeys.add(node.key);
          drawList();
        },
      });

      const dot = el('span', { class: `status-dot ${node.status}`, title: node.effective_state });
      const keySpan = el('span', { class: 'tree-key', text: node.key });
      const titleSpan = el('span', {
        class: `tree-title ${node.status === 'done' || node.status === 'cancelled' ? 'done' : ''}`,
        text: node.title,
      });

      const meta = el('div', { class: 'tree-meta' });
      if (!node.is_leaf) {
        meta.append(el('span', { class: 'progress-pill', text: `${node.children_done}/${node.children_total}` }));
      }
      meta.append(...makeTaskBadges(node));
      meta.append(el('button', {
        type: 'button',
        class: 'btn-xs',
        text: '+Sub',
        title: `Add subtask under ${node.key}`,
        onClick: (e) => {
          e.stopPropagation();
          cb.openNewTask(node.key);
        },
      }));

      row.append(toggle, dot, keySpan, titleSpan, meta);
      listWrap.append(row);

      if (hasKids && !collapsed) {
        for (const child of node.children) {
          renderNode(child, depth + 1);
        }
      }
    }

    for (const root of tree) {
      renderNode(root, 0);
    }
    if (count === 0) {
      listWrap.append(el('p', { class: 'muted', text: 'No tasks match the current filters.' }));
    }
  }

  drawList();
}
