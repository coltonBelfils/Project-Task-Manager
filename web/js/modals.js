import { api } from './api.js';
import { el, setupDialogLightDismissFallback, showToast } from './utils.js';

let flagTargetKey = '';
let splitTargetKey = '';

export function initModals(state, cb) {
  for (const dlg of document.querySelectorAll('dialog')) {
    setupDialogLightDismissFallback(dlg);
  }
  for (const btn of document.querySelectorAll('[data-close-dialog]')) {
    btn.addEventListener('click', () => {
      document.getElementById(btn.dataset.closeDialog)?.close();
    });
  }

  // New Project form
  document.getElementById('form-project').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    try {
      const proj = await api.createProject({
        name: fd.get('name'),
        key: fd.get('key'),
        root_path: fd.get('root_path'),
        description: fd.get('description'),
      });
      e.target.reset();
      document.getElementById('dialog-project').close();
      cb.switchProject(proj.key);
      cb.switchTab('tree');
      showToast(`Created project ${proj.key}`);
    } catch (err) {
      showToast(err.message, true);
    }
  });

  // New Task form
  document.getElementById('form-task').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    const projKey = fd.get('project_key');
    const files = String(fd.get('file_refs') || '').split(',').map((s) => s.trim()).filter(Boolean);
    const deps = String(fd.get('depends_on') || '').split(',').map((s) => s.trim()).filter(Boolean);
    try {
      const task = await api.createTask(projKey, {
        parent: fd.get('parent'),
        title: fd.get('title'),
        owner_role: fd.get('owner_role'),
        kind: fd.get('kind'),
        priority: Number(fd.get('priority')),
        difficulty: fd.get('difficulty') || '',
        description: fd.get('description'),
        acceptance_criteria: fd.get('acceptance_criteria'),
        file_refs: files,
        depends_on: deps,
      });
      e.target.reset();
      document.getElementById('dialog-task').close();
      cb.switchProject(projKey);
      cb.selectTask(task.key);
      await cb.refresh();
      showToast(`Created ${task.key}`);
    } catch (err) {
      showToast(err.message, true);
    }
  });

  // Flag Needs Update form
  document.getElementById('form-flag-update').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    try {
      const res = await api.flagUpdate(flagTargetKey, {
        reason: fd.get('reason'),
        cascade_dependents: fd.get('cascade_dependents') === 'on',
        include_done: fd.get('include_done') === 'on',
      });
      e.target.reset();
      document.getElementById('dialog-flag-update').close();
      showToast(`Flagged ${res.flagged_keys?.length || 1} task(s) as needs_update`);
      await cb.refresh();
    } catch (err) {
      showToast(err.message, true);
    }
  });

  // Split Task form
  document.getElementById('form-split').addEventListener('submit', async (e) => {
    e.preventDefault();
    const fd = new FormData(e.target);
    const into = String(fd.get('titles') || '').split('\n').map((s) => s.trim()).filter(Boolean);
    try {
      const children = await api.splitTask(splitTargetKey, into, fd.get('chain') === 'on');
      e.target.reset();
      document.getElementById('dialog-split').close();
      showToast(`Created ${children.length} subtasks under ${splitTargetKey}`);
      await cb.refresh();
    } catch (err) {
      showToast(err.message, true);
    }
  });

  // Command Palette search
  const cmdInput = document.getElementById('cmd-input');
  const cmdResults = document.getElementById('cmd-results');
  let timer;
  cmdInput.addEventListener('input', () => {
    clearTimeout(timer);
    timer = setTimeout(() => renderCmdResults(cmdInput.value), 120);
  });

  async function renderCmdResults(q) {
    cmdResults.replaceChildren();
    const views = [
      { label: 'Go to: All Projects Dashboard', fn: () => cb.switchTab('dashboard') },
      { label: 'Go to: Needs You (User Inbox)', fn: () => cb.switchTab('inbox') },
      { label: 'Go to: Task Outline', fn: () => cb.switchTab('tree') },
      { label: 'Go to: Needs Update Triage', fn: () => cb.switchTab('stale') },
      { label: 'Go to: Dependency Graph', fn: () => cb.switchTab('graph') },
      { label: 'Action: Create New Task', fn: () => openTaskModal(state, '') },
      { label: 'Action: Create New Project', fn: () => openProjectModal() },
    ];
    for (const v of views) {
      if (!q || v.label.toLowerCase().includes(q.toLowerCase())) {
        cmdResults.append(el('button', {
          type: 'button',
          class: 'cmd-item',
          text: v.label,
          onClick: () => { document.getElementById('dialog-cmd').close(); v.fn(); },
        }));
      }
    }
    if (q.trim()) {
      const hits = await api.search(q.trim(), '');
      for (const t of hits.slice(0, 12)) {
        cmdResults.append(el('button', {
          type: 'button',
          class: 'cmd-item',
          onClick: () => {
            document.getElementById('dialog-cmd').close();
            cb.switchProject(t.project_key);
            cb.selectTask(t.key);
          },
        }, [
          el('span', {}, [el('strong', { class: 'mono', text: t.key }), ' — ', t.title]),
          el('span', { class: 'badge badge-neutral', text: t.status }),
        ]));
      }
    }
  }

  state._renderCmdInitial = () => renderCmdResults('');
}

export function openProjectModal() {
  document.getElementById('dialog-project').showModal();
}

export function openTaskModal(state, parentKey = '') {
  const sel = document.getElementById('task-modal-project');
  sel.replaceChildren();
  for (const p of state.projects) {
    sel.append(el('option', { value: p.key, text: `${p.key} — ${p.name}`, selected: p.key === state.activeProjectKey }));
  }
  if (!state.projects.length) {
    showToast('Create a project first.', true);
    openProjectModal();
    return;
  }
  document.getElementById('task-modal-parent').value = parentKey || '';
  document.getElementById('dialog-task').showModal();
}

export function openFlagUpdateModal(task) {
  flagTargetKey = task.key;
  const openKids = task.children_open || 0;
  document.getElementById('flag-update-preview').textContent =
    openKids > 0
      ? `Flagging ${task.key} will also recursively mark ${openKids} direct open subtask(s) (and their descendants) as needs_update.`
      : `Flagging leaf task ${task.key} as needs_update.`;
  document.getElementById('dialog-flag-update').showModal();
}

export function openSplitModal(task) {
  splitTargetKey = task.key;
  document.getElementById('split-target-label').textContent = `Splitting ${task.key}: ${task.title}`;
  document.getElementById('dialog-split').showModal();
}

export function openCommandPalette(state) {
  const dlg = document.getElementById('dialog-cmd');
  const inp = document.getElementById('cmd-input');
  inp.value = '';
  state._renderCmdInitial?.();
  dlg.showModal();
  inp.focus();
}
