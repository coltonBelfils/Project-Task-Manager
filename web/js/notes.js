import { api } from './api.js';
import { askConfirm } from './ask.js';
import { onProjectChange } from './state.js';
import { button, checkbox, runAction } from './ui.js';
import { renderMarkdownDOM } from './markdown.js';
import { el, relTime, showToast } from './utils.js';

// View state survives the re-renders that every live update triggers. An open editor keeps the
// text typed so far in `values` and the updated_at of the copy it started from in `base`; the
// server refuses to save over a newer copy.
const view = {
  query: '',
  showArchived: false,
  editors: new Map(), // note id, "new:KEY", or "new:global" -> { base, values, saving }
};

onProjectChange(() => { view.query = ''; }); // open editors belong to their note and stay

const NEW_NOTE = { title: '', summary: '', body: '', audience: 'all', tags: [], file_refs: [], pinned: false };
const splitList = (text, sep) => text.split(sep).map((s) => s.trim()).filter(Boolean);

const AUDIENCE_LABELS = {
  all: 'All agents',
  lead: 'Lead',
  worker: 'Workers',
  review: 'Reviewers',
};

const AUDIENCE_OPTIONS = [
  ['all', 'All agents'],
  ['lead', 'Lead / interactive sessions'],
  ['worker', 'Dispatched workers'],
  ['review', 'Dispatched reviewers'],
];

// How each field is shown in the form, and how its text is read back.
const FIELDS = {
  title: { show: (n) => n.title, read: (v) => v },
  summary: { show: (n) => n.summary || '', read: (v) => v },
  body: { show: (n) => n.body || '', read: (v) => v },
  audience: { show: (n) => n.audience || 'all', read: (v) => v },
  tags: { show: (n) => (n.tags || []).join(', '), read: (v) => splitList(v, ',') },
  file_refs: { show: (n) => (n.file_refs || []).join('\n'), read: (v) => splitList(v, '\n') },
  pinned: { show: (n) => Boolean(n.pinned), read: (v) => v },
};

// The fields whose text differs from the note, as the API takes them.
function changedFields(note, editor) {
  const out = {};
  for (const [name, value] of Object.entries(editor.values)) {
    if (value !== FIELDS[name].show(note)) out[name] = FIELDS[name].read(value);
  }
  return out;
}

const matches = (n, query) => !query
  || [n.title, n.summary, n.body, n.audience || '', n.builtin_key || '', ...(n.tags || []), ...(n.file_refs || [])]
    .join('\n').toLowerCase().includes(query.toLowerCase());

function editorForm(id, note, { project, isGlobal }, redraw, cb) {
  const editor = view.editors.get(id);
  const isNew = !note.id;
  const changedElsewhere = !isNew && note.updated_at !== editor.base;
  const value = (name) => (name in editor.values ? editor.values[name] : FIELDS[name].show(note));

  const field = (tag, name, label, attrs = {}) => {
    const saved = FIELDS[name].show(note);
    const node = el(tag, {
      name,
      dataset: { draft: `note-${name}:${id}` },
      onInput: (e) => { editor.values[name] = e.target.value; },
      ...attrs,
    });
    node.defaultValue = saved;
    node.value = value(name);
    return el('label', {}, [label, node]);
  };
  const audience = el('select', {
    name: 'audience',
    dataset: { draft: `note-audience:${id}` },
    onChange: (e) => { editor.values.audience = e.target.value; },
  }, AUDIENCE_OPTIONS.map(([val, text]) => {
    const opt = el('option', { value: val, text });
    if (value('audience') === val) opt.selected = true;
    return opt;
  }));
  audience.value = value('audience');

  const pinned = el('input', {
    type: 'checkbox',
    name: 'pinned',
    'aria-label': `Pin note ${id}`,
    onChange: (e) => { editor.values.pinned = e.target.checked; },
  });
  pinned.checked = value('pinned');

  const close = () => {
    view.editors.delete(id);
    redraw();
  };

  const form = el('form', {
    class: 'modal-form note-form',
    dataset: { noteForm: id },
    onSubmit: async (e) => {
      e.preventDefault();
      if (editor.saving) return;
      const fields = changedFields(note, editor);
      if (!isNew && !Object.keys(fields).length) {
        close();
        return;
      }
      editor.saving = true;
      try {
        if (isGlobal) {
          if (isNew) await api.addGlobalNote(fields);
          else await api.updateGlobalNote(note.id, { ...fields, expected_updated_at: editor.base });
        } else if (isNew) {
          await api.addNote(project, fields);
        } else {
          await api.updateNote(project, note.id, { ...fields, expected_updated_at: editor.base });
        }
        view.editors.delete(id);
        showToast(isNew ? (isGlobal ? 'Global note added' : 'Note added') : `Note #${note.id} saved`);
        await cb.refresh();
      } catch (err) {
        editor.saving = false;
        showToast(err.message, true);
        if (err.code === 'VERSION_MISMATCH') await cb.refresh();
      }
    },
  }, [
    changedElsewhere ? el('div', { class: 'stale-banner' }, [
      el('strong', { text: note.archived ? 'This note was archived while you were editing' : 'This note changed while you were editing' }),
      el('div', { class: 'note-conflict-text', text: 'Your edits are still here. Fields you have not edited show the new version.' }),
      el('details', {}, [
        el('summary', { text: 'Show the new version' }),
        el('strong', { text: note.title }),
        note.summary ? el('p', { text: note.summary }) : null,
        el('div', { class: 'note-body' }, renderMarkdownDOM(note.body)),
      ]),
      el('button', {
        type: 'button',
        class: 'btn-xs',
        text: 'Keep my edits',
        onClick: () => { editor.base = note.updated_at; redraw(); },
      }),
      ' ',
      el('button', { type: 'button', class: 'btn-xs', text: 'Discard my edits', onClick: close }),
    ]) : null,
    field('input', 'title', 'Title', { required: true, autocomplete: 'off' }),
    field('input', 'summary', 'Summary (one line, up to 160 characters; agents see it when the note is off their task)', { maxlength: 160, autocomplete: 'off' }),
    field('textarea', 'body', 'Text (Markdown)', { rows: 12 }),
    el('div', { class: 'field-row' }, [
      el('label', {}, ['Audience', audience]),
      field('input', 'tags', 'Tags (comma-separated)', { autocomplete: 'off' }),
      ...(isGlobal ? [] : [field('textarea', 'file_refs', 'Files (one per line)', { rows: 2 })]),
    ]),
    el('label', { class: 'checkbox-inline' }, [
      pinned,
      isGlobal ? 'Pinned: matching agents read it across all projects' : 'Pinned: every agent reads it at the start of a session',
    ]),
    el('div', { class: 'modal-footer' }, [
      el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: close }),
      el('button', { type: 'submit', class: 'btn btn-primary', disabled: changedElsewhere, text: isNew ? (isGlobal ? 'Add global note' : 'Add note') : 'Save' }),
    ]),
  ]);
  return el('div', { class: 'card note-card' }, form);
}

function noteCard(note, { project, isGlobal }, open, cb) {
  const change = async (fn, done) => {
    if (!await runAction(cb, async () => {
      await fn();
      showToast(`Note #${note.id} ${done}`);
    })) await cb.refresh();
  };
  const action = (text, onClick) => button(text, onClick, 'btn-xs', { 'aria-label': `${text} note ${note.id}` });
  const archive = async () => {
    const message = isGlobal
      ? 'Agents across all projects will no longer see it. You can restore it under Show archived.'
      : 'Agents will no longer see it. You can restore it under Show archived.';
    if (!await askConfirm({ title: `Archive "${note.title}"?`, message, ok: 'Archive', danger: true })) return;
    await change(
      () => (isGlobal ? api.archiveGlobalNote(note.id, note.updated_at) : api.archiveNote(project, note.id, note.updated_at)),
      'archived',
    );
  };
  const reset = async () => {
    if (!await askConfirm({
      title: `Reset "${note.title}" to ptm's default?`,
      message: 'Your edits to this built-in global note will be replaced with the current default shipped with ptm.',
      ok: 'Reset to default',
      danger: true,
    })) return;
    await change(() => api.resetGlobalNote(note.id), 'reset to default');
  };

  const actions = note.archived
    ? [
      action('Restore', () => change(
        () => (isGlobal ? api.restoreGlobalNote(note.id, note.updated_at) : api.restoreNote(project, note.id, note.updated_at)),
        'restored',
      )),
      ...(isGlobal && note.builtin_key ? [action('Reset to default', reset)] : []),
    ]
    : [
      action('Edit', () => open(note.id, note.updated_at)),
      ...(isGlobal && project
        ? [note.muted
          ? action(`Unmute in ${project}`, () => change(() => api.unmuteGlobalNote(project, note.id), `unmuted in ${project}`))
          : action(`Mute in ${project}`, () => change(() => api.muteGlobalNote(project, note.id), `muted in ${project}`))]
        : []),
      ...(isGlobal && note.builtin_key && note.customized ? [action('Reset to default', reset)] : []),
      action('Archive', archive),
    ];

  const classes = [
    'card note-card',
    note.pinned ? 'is-pinned' : '',
    note.archived ? 'is-archived' : '',
    isGlobal && note.muted ? 'is-muted' : '',
  ].filter(Boolean).join(' ');

  const aud = note.audience || 'all';
  return el('article', { class: classes, dataset: { noteId: note.id } }, [
    el('div', { class: 'note-head' }, [
      el('div', { class: 'note-title-wrap' }, [
        el('h3', { text: note.title }),
        isGlobal ? el('span', { class: 'badge badge-user', text: 'Global' }) : null,
        note.pinned ? el('span', { class: 'badge badge-wip', text: 'Pinned' }) : null,
        aud !== 'all' ? el('span', { class: 'badge badge-agent', text: AUDIENCE_LABELS[aud] || aud }) : null,
        isGlobal && note.builtin_key ? el('span', {
          class: `badge ${note.customized ? 'badge-stale' : 'badge-neutral'}`,
          text: note.customized ? 'Customized' : 'Built-in',
        }) : null,
        isGlobal && note.muted && project ? el('span', { class: 'badge badge-stale', text: `Muted in ${project}` }) : null,
        note.archived ? el('span', { class: 'badge badge-neutral', text: 'Archived' }) : null,
      ]),
      el('span', { class: 'note-actions' }, actions),
    ]),
    el('div', { class: 'muted note-meta', title: new Date(note.updated_at).toLocaleString() },
      [`#${note.id}`, `updated ${relTime(note.updated_at)}`, (note.tags || []).join(', ')].filter(Boolean).join(' · ')),
    note.summary ? el('p', { class: 'note-summary', text: note.summary }) : null,
    note.body ? el('div', { class: 'note-body' }, renderMarkdownDOM(note.body)) : null,
    note.file_refs?.length ? el('div', { class: 'chip-list' }, note.file_refs.map((f) => el('span', { class: 'chip mono', text: f }))) : null,
  ]);
}

export async function renderNotesView(container, state, cb) {
  const project = state.activeProjectKey;
  const [projectNotes, globalNotes] = await Promise.all([
    project ? cb.load.listNotes(project) : Promise.resolve([]),
    cb.load.listGlobalNotes(project || ''),
  ]);
  const newProjID = project ? `new:${project}` : '';
  const newGlobalID = 'new:global';

  const draw = () => {
    const open = (id, base = '') => {
      view.editors.set(id, { base, values: {}, saving: false });
      draw();
      container.querySelector(`[data-note-form="${id}"] [name=title]`)?.focus();
    };
    const buildSection = (notes, opts, emptyText) => {
      const empty = el('p', { class: 'muted' });
      const cards = notes.map((note) => {
        const editing = view.editors.has(note.id);
        return [editing ? editorForm(note.id, note, opts, draw, cb) : noteCard(note, opts, open, cb), note, editing];
      });
      const apply = () => {
        let shown = 0;
        for (const [node, note, editing] of cards) {
          const show = editing || ((view.showArchived || !note.archived) && matches(note, view.query.trim()));
          node.classList.toggle('hidden', !show);
          if (show) shown++;
        }
        empty.textContent = view.query.trim() ? 'No notes match.' : emptyText;
        empty.classList.toggle('hidden', shown > 0);
      };
      return { cards, empty, apply };
    };

    const projSec = project
      ? buildSection(projectNotes, { project, isGlobal: false }, 'No project notes yet. Add conventions, gotchas, or release steps specific to this project.')
      : null;
    const globalSec = buildSection(globalNotes, { project, isGlobal: true }, 'No global notes yet.');

    const applyFilter = () => {
      projSec?.apply();
      globalSec.apply();
    };

    const filter = el('input', {
      type: 'search',
      placeholder: 'Filter notes...',
      'aria-label': 'Filter notes',
      value: view.query,
      onInput: (e) => { view.query = e.target.value; applyFilter(); },
    });
    const addingProj = Boolean(newProjID && view.editors.has(newProjID));
    const addingGlobal = view.editors.has(newGlobalID);

    container.replaceChildren(
      el('div', { class: 'filter-bar' }, [
        filter,
        checkbox('Show archived', view.showArchived, (on) => { view.showArchived = on; applyFilter(); }, { 'aria-label': 'Show archived notes' }),
        el('div', { class: 'note-new-actions' }, [
          project ? el('button', { type: 'button', class: 'btn btn-primary', disabled: addingProj, text: '+ New Project Note', onClick: () => open(newProjID) }) : null,
          el('button', { type: 'button', class: project ? 'btn' : 'btn btn-primary', disabled: addingGlobal, text: '+ New Global Note', onClick: () => open(newGlobalID) }),
        ]),
      ]),
      ...(projSec ? [
        el('section', { class: 'notes-section' }, [
          el('div', { class: 'notes-section-head' }, [
            el('h2', { text: `Project Notes (${project})` }),
          ]),
          ...(addingProj ? [editorForm(newProjID, NEW_NOTE, { project, isGlobal: false }, draw, cb)] : []),
          ...projSec.cards.map(([node]) => node),
          projSec.empty,
        ]),
      ] : []),
      el('section', { class: 'notes-section' }, [
        el('div', { class: 'notes-section-head' }, [
          el('h2', { text: 'Shared Across All Projects' }),
          el('p', { class: 'muted notes-section-sub', text: 'Shared across all your projects. Mute a note per project, or edit and reset built-in craft standards anytime.' }),
        ]),
        ...(addingGlobal ? [editorForm(newGlobalID, NEW_NOTE, { project, isGlobal: true }, draw, cb)] : []),
        ...globalSec.cards.map(([node]) => node),
        globalSec.empty,
      ]),
    );
    applyFilter();
  };
  draw();
}
