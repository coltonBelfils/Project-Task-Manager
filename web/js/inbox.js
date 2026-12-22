import { api } from './api.js';
import { clearDraft } from './drafts.js';
import { confirmStale, el, renderMarkdownDOM, showToast } from './utils.js';

export async function renderInboxView(container, state, cb) {
  container.replaceChildren(el('p', { class: 'muted', text: 'Loading user tasks...' }));
  const projScope = state.scopeAllProjects ? '' : (state.activeProjectKey || '');
  const items = await api.getUserQueue(projScope);

  const frag = document.createDocumentFragment();
  if (state.activeProjectKey) {
    const scopeBar = el('div', { class: 'filter-bar' }, [
      el('label', { class: 'checkbox-inline' }, [
        el('input', {
          type: 'checkbox',
          checked: state.scopeAllProjects,
          onChange: async (e) => {
            state.scopeAllProjects = e.target.checked;
            await renderInboxView(container, state, cb);
          },
        }),
        `All projects (uncheck for ${state.activeProjectKey} only)`,
      ]),
    ]);
    frag.append(scopeBar);
  }

  if (!items.length) {
    frag.append(el('div', { class: 'card' }, [
      el('h3', { text: 'Nothing waiting on you' }),
      el('p', { class: 'muted', text: 'All open user decisions and manual tasks are resolved or waiting on upstream prerequisites.' }),
    ]));
    container.replaceChildren(frag);
    return;
  }
  for (const item of items) {
    const card = el('div', { class: 'card inbox-card' });
    const head = el('div', { style: 'display:flex;justify-content:space-between;align-items:center;gap:8px;' }, [
      el('div', { style: 'display:flex;align-items:center;gap:8px;' }, [
        el('span', { class: 'mono', text: item.key }),
        el('strong', { text: item.title }),
        el('span', { class: 'badge badge-user', text: item.kind }),
      ]),
      el('div', { style: 'display:flex;gap:6px;align-items:center;' }, [
        item.waiting_tasks?.length
          ? el('span', { class: 'badge badge-wip', text: `Blocks ${item.waiting_tasks.length} task(s)` })
          : null,
        el('button', { type: 'button', class: 'btn-xs', text: 'Inspect', onClick: () => cb.selectTask(item.key) }),
      ]),
    ]);
    card.append(head);

    if (item.edited_by) {
      card.append(el('p', {
        class: 'muted',
        text: `Text changed by ${item.edited_by}, ${new Date(item.edited_at).toLocaleString()}. Inspect shows the old text in the comments.`,
      }));
    }

    if (item.description) {
      const desc = el('div', { class: 'markdown-body', style: 'margin-top:8px;' });
      desc.append(renderMarkdownDOM(item.description));
      card.append(desc);
    }

    if (item.waiting_tasks?.length) {
      const waitWrap = el('div', { class: 'chip-list', style: 'margin-top:8px;' }, [
        el('span', { class: 'muted', text: 'Waiting:' }),
        ...item.waiting_tasks.slice(0, 8).map((w) => el('button', {
          type: 'button',
          class: 'chip',
          text: `${w.key}: ${w.title}`,
          onClick: () => cb.selectTask(w.key),
        })),
      ]);
      card.append(waitWrap);
    }

    const form = el('form', {
      class: 'resolve-inline',
      onSubmit: async (e) => {
        e.preventDefault();
        const val = e.target.elements.resolution.value.trim();
        if (!val) return;
        try {
          const res = await confirmStale((ack) => api.resolveTask(item.key, val, ack));
          if (!res) return;
          clearDraft(`resolve:${item.key}`);
          const unblocked = res.newly_unblocked?.length ? ` (${res.newly_unblocked.length} unblocked)` : '';
          showToast(`Resolved ${item.key}${unblocked}`);
          await cb.refresh();
        } catch (err) {
          showToast(err.message, true);
        }
      },
    }, [
      el('input', { name: 'resolution', dataset: { draft: `resolve:${item.key}` }, placeholder: 'Enter your decision or completion note...' }),
      el('button', { type: 'submit', class: 'btn btn-primary', text: 'Resolve & Unblock' }),
    ]);
    card.append(form);
    frag.append(card);
  }
  container.replaceChildren(frag);
}
