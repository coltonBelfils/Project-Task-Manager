import { api } from './api.js';
import { el, makeTaskBadges, showToast } from './utils.js';

export async function renderTreeView(container, state, cb) {
  if (!state.activeProjectKey) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Select or create a project in the sidebar to view its task outline.' }));
    return;
  }

  const tree = await api.getTree(state.activeProjectKey);
  state.treeNodes = tree;

  const frag = document.createDocumentFragment();

  // Filter bar
  const bar = el('div', { class: 'filter-bar' });
  const statusSel = el('select', { 'aria-label': 'Status filter', onChange: (e) => { state.filters.status = e.target.value; drawList(); } }, [
    el('option', { value: 'open', text: 'Open tasks', selected: state.filters.status === 'open' }),
    el('option', { value: 'all', text: 'All statuses', selected: state.filters.status === 'all' }),
    el('option', { value: 'todo', text: 'Todo', selected: state.filters.status === 'todo' }),
    el('option', { value: 'in_progress', text: 'In Progress', selected: state.filters.status === 'in_progress' }),
    el('option', { value: 'blocked', text: 'Blocked', selected: state.filters.status === 'blocked' }),
    el('option', { value: 'done', text: 'Done', selected: state.filters.status === 'done' }),
  ]);
  const ownerSel = el('select', { 'aria-label': 'Owner filter', onChange: (e) => { state.filters.owner = e.target.value; drawList(); } }, [
    el('option', { value: '', text: 'All owners', selected: state.filters.owner === '' }),
    el('option', { value: 'agent', text: 'Agent only', selected: state.filters.owner === 'agent' }),
    el('option', { value: 'user', text: 'User only', selected: state.filters.owner === 'user' }),
  ]);
  const diffSel = el('select', { 'aria-label': 'Difficulty filter', onChange: (e) => { state.filters.difficulty = e.target.value; drawList(); } }, [
    el('option', { value: '', text: 'All difficulties', selected: state.filters.difficulty === '' }),
    el('option', { value: 'trivial', text: 'Trivial', selected: state.filters.difficulty === 'trivial' }),
    el('option', { value: 'easy', text: 'Easy', selected: state.filters.difficulty === 'easy' }),
    el('option', { value: 'medium', text: 'Medium', selected: state.filters.difficulty === 'medium' }),
    el('option', { value: 'hard', text: 'Hard', selected: state.filters.difficulty === 'hard' }),
    el('option', { value: 'expert', text: 'Expert', selected: state.filters.difficulty === 'expert' }),
  ]);
  const staleChk = el('input', { type: 'checkbox', checked: state.filters.staleOnly, onChange: (e) => { state.filters.staleOnly = e.target.checked; drawList(); } });
  const readyChk = el('input', { type: 'checkbox', checked: state.filters.readyOnly, onChange: (e) => { state.filters.readyOnly = e.target.checked; drawList(); } });

  bar.append(
    statusSel,
    ownerSel,
    diffSel,
    el('label', { class: 'checkbox-inline' }, [staleChk, 'Needs Update']),
    el('label', { class: 'checkbox-inline' }, [readyChk, 'Ready Leaves']),
  );
  frag.append(bar);

  // Quick inline add at root
  const inlineWrap = el('form', {
    class: 'resolve-inline',
    style: 'margin-bottom:12px;',
    onSubmit: async (e) => {
      e.preventDefault();
      const input = e.target.elements.title;
      const title = input.value.trim();
      if (!title) return;
      try {
        await api.createTask(state.activeProjectKey, { title });
        input.value = '';
        await cb.refresh();
      } catch (err) {
        showToast(err.message, true);
      }
    },
  }, [
    el('input', { name: 'title', placeholder: `Quick add task to ${state.activeProjectKey}...` }),
    el('button', { type: 'submit', class: 'btn btn-primary', text: 'Add' }),
  ]);
  frag.append(inlineWrap);

  const listWrap = el('div', { class: 'tree-list' });
  frag.append(listWrap);
  container.replaceChildren(frag);

  function matchesFilters(node) {
    const f = state.filters;
    let selfMatch = true;
    if (f.status === 'open' && (node.status === 'done' || node.status === 'cancelled')) selfMatch = false;
    else if (f.status !== 'open' && f.status !== 'all' && node.status !== f.status) selfMatch = false;
    if (f.owner && node.owner_role !== f.owner) selfMatch = false;
    if (f.difficulty && (node.difficulty || '') !== f.difficulty) selfMatch = false;
    if (f.staleOnly && !node.needs_update) selfMatch = false;
    if (f.readyOnly && node.effective_state !== 'ready') selfMatch = false;
    if (f.query) {
      const q = f.query.toLowerCase();
      if (!node.key.toLowerCase().includes(q) && !node.title.toLowerCase().includes(q)) selfMatch = false;
    }
    const matchingChildren = (node.children || []).filter(hasMatchingDescendant);
    return selfMatch || matchingChildren.length > 0;
  }

  function hasMatchingDescendant(node) {
    return matchesFilters(node);
  }

  function drawList() {
    listWrap.replaceChildren();
    let count = 0;

    function renderNode(node, depth) {
      if (!matchesFilters(node)) return;
      count++;
      const hasKids = node.children && node.children.length > 0;
      const collapsed = state.collapsedKeys.has(node.key);

      const row = el('div', {
        class: `tree-row ${state.selectedTaskKey === node.key ? 'selected' : ''} ${node.needs_update ? 'is-stale' : ''} ${node.owner_role === 'user' ? 'is-user' : ''}`,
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
