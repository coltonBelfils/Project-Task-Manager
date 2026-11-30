import { api } from './api.js';
import { el, showToast } from './utils.js';

export async function renderStaleView(container, state, cb) {
  container.replaceChildren(el('p', { class: 'muted', text: 'Loading stale tasks...' }));
  const projScope = state.scopeAllProjects ? '' : (state.activeProjectKey || '');
  const groups = await api.getStale(projScope);

  const frag = document.createDocumentFragment();
  if (state.activeProjectKey) {
    const scopeBar = el('div', { class: 'filter-bar' }, [
      el('label', { class: 'checkbox-inline' }, [
        el('input', {
          type: 'checkbox',
          checked: state.scopeAllProjects,
          onChange: async (e) => {
            state.scopeAllProjects = e.target.checked;
            await renderStaleView(container, state, cb);
          },
        }),
        `All projects (uncheck for ${state.activeProjectKey} only)`,
      ]),
    ]);
    frag.append(scopeBar);
  }

  if (!groups.length) {
    frag.append(el('div', { class: 'card' }, [
      el('h3', { text: 'Everything is up to date' }),
      el('p', { class: 'muted', text: 'No tasks are currently flagged needs_update.' }),
    ]));
    container.replaceChildren(frag);
    return;
  }

  for (const g of groups) {
    const card = el('div', { class: 'card stale-group' });
    const originKey = g.origin?.key || g.tasks[0]?.key;
    const groupReason = g.origin?.needs_update_reason || g.tasks[0]?.needs_update_reason;
    const head = el('div', { style: 'display:flex;justify-content:space-between;align-items:center;gap:8px;margin-bottom:8px;' }, [
      el('div', {}, [
        el('span', { class: 'badge badge-stale', text: `Origin: ${originKey}` }),
        ' ',
        el('strong', { text: g.origin?.title || 'Stale Subtree' }),
        groupReason ? el('div', { class: 'muted', style: 'margin-top:4px;', text: `Reason: ${groupReason}` }) : null,
      ]),
      originKey ? el('button', {
        type: 'button',
        class: 'btn',
        text: 'Clear Subtree',
        onClick: async () => {
          try {
            const res = await api.clearUpdate(originKey, { recursive: true, note: 'Cleared via Web UI' });
            showToast(`Cleared ${res.cleared_keys?.length || 0} task(s)`);
            await cb.refresh();
          } catch (err) {
            showToast(err.message, true);
          }
        },
      }) : null,
    ]);
    card.append(head);

    const list = el('div', { class: 'tree-list' });
    for (const t of g.tasks) {
      list.append(el('div', {
        class: 'tree-row',
        onClick: () => cb.selectTask(t.key),
      }, [
        el('span', { class: 'tree-key', text: t.key }),
        el('span', { class: 'tree-title', text: t.title }),
        el('span', { class: 'badge badge-stale', text: t.needs_update_source || 'direct' }),
        el('button', {
          type: 'button',
          class: 'btn-xs',
          text: 'Clear',
          onClick: async (e) => {
            e.stopPropagation();
            try {
              await api.clearUpdate(t.key, { recursive: false });
              showToast(`Cleared ${t.key}`);
              await cb.refresh();
            } catch (err) {
              showToast(err.message, true);
            }
          },
        }),
      ]));
    }
    card.append(list);
    frag.append(card);
  }
  container.replaceChildren(frag);
}
