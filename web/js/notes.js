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
  editors: new Map(), // note id, or "new:KEY" -> { base, values, saving }
};

onProjectChange(() => { view.query = ''; }); // open editors belong to their note and stay

const NEW_NOTE = { title: '', summary: '', body: '', tags: [], file_refs: [], pinned: false };
const splitList = (text, sep) => text.split(sep).map((s) => s.trim()).filter(Boolean);

// How each field is shown in the form, and how its text is read back.
const FIELDS = {
  title: { show: (n) => n.title, read: (v) => v },
  summary: { show: (n) => n.summary || '', read: (v) => v },
  body: { show: (n) => n.body || '', read: (v) => v },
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
  || [n.title, n.summary, n.body, ...(n.tags || []), ...(n.file_refs || [])].join('\n').toLowerCase().includes(query.toLowerCase());

function editorForm(id, note, project, redraw, cb) {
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
        if (isNew) await api.addNote(project, fields);
        else await api.updateNote(project, note.id, { ...fields, expected_updated_at: editor.base });
        view.editors.delete(id);
        showToast(isNew ? 'Note added' : `Note #${note.id} saved`);
        await cb.refresh();
      } catch (err) {
        editor.saving = false;
        showToast(err.message, true);
        // Shows the newer copy beside the text typed here.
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
      field('input', 'tags', 'Tags (comma-separated)', { autocomplete: 'off' }),
      field('textarea', 'file_refs', 'Files (one per line)', { rows: 2 }),
    ]),
    el('label', { class: 'checkbox-inline' }, [pinned, 'Pinned: every agent reads it at the start of a session']),
    el('div', { class: 'modal-footer' }, [
      el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: close }),
      el('button', { type: 'submit', class: 'btn btn-primary', disabled: changedElsewhere, text: isNew ? 'Add note' : 'Save' }),
    ]),
  ]);
  return el('div', { class: 'card note-card' }, form);
}

function noteCard(note, project, open, cb) {
  const change = async (request, done) => {
    if (!await runAction(cb, async () => {
      await request(project, note.id, note.updated_at);
      showToast(`Note #${note.id} ${done}`);
    })) await cb.refresh(); // it changed: show the newer copy
  };
  const action = (text, onClick) => button(text, onClick, 'btn-xs', { 'aria-label': `${text} note ${note.id}` });
  const archive = async () => {
    if (!await askConfirm({
      title: `Archive "${note.title}"?`, message: 'Agents will no longer see it. You can restore it under Show archived.', ok: 'Archive', danger: true,
    })) return;
    await change(api.archiveNote, 'archived');
  };
  return el('article', { class: `card note-card ${note.pinned ? 'is-pinned' : ''} ${note.archived ? 'is-archived' : ''}`, dataset: { noteId: note.id } }, [
    el('div', { class: 'note-head' }, [
      el('h3', { text: note.title }),
      note.pinned ? el('span', { class: 'badge badge-wip', text: 'Pinned' }) : null,
      note.archived ? el('span', { class: 'badge badge-neutral', text: 'Archived' }) : null,
      el('span', { class: 'note-actions' }, note.archived
        ? [action('Restore', () => change(api.restoreNote, 'restored'))]
        : [action('Edit', () => open(note.id, note.updated_at)), action('Archive', archive)]),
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
  if (!project) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Create a project first; its notes show here.' }));
    return;
  }
  // Archived notes are always loaded, so one archived while you edit it keeps its editor.
  const notes = await cb.load.listNotes(project);
  const newID = `new:${project}`;

  const draw = () => {
    const open = (id, base = '') => {
      view.editors.set(id, { base, values: {}, saving: false });
      draw();
      container.querySelector(`[data-note-form="${id}"] [name=title]`)?.focus();
    };
    const empty = el('p', { class: 'muted' });
    const cards = [];
    const applyFilter = () => {
      let shown = 0;
      for (const [node, note, editing] of cards) {
        const show = editing || ((view.showArchived || !note.archived) && matches(note, view.query.trim()));
        node.classList.toggle('hidden', !show);
        if (show) shown++;
      }
      empty.textContent = view.query.trim() ? 'No notes match.' : 'No notes yet. Notes are lasting facts about the project that agents read: conventions, gotchas, how to release.';
      empty.classList.toggle('hidden', shown > 0);
    };
    for (const note of notes) {
      const editing = view.editors.has(note.id);
      cards.push([editing ? editorForm(note.id, note, project, draw, cb) : noteCard(note, project, open, cb), note, editing]);
    }

    const filter = el('input', {
      type: 'search',
      placeholder: 'Filter notes...',
      'aria-label': 'Filter notes',
      value: view.query,
      onInput: (e) => { view.query = e.target.value; applyFilter(); },
    });
    const adding = view.editors.has(newID);
    container.replaceChildren(
      el('div', { class: 'filter-bar' }, [
        filter,
        checkbox('Show archived', view.showArchived, (on) => { view.showArchived = on; applyFilter(); }, { 'aria-label': 'Show archived notes' }),
        el('button', { type: 'button', class: 'btn btn-primary note-new', disabled: adding, text: '+ New Note', onClick: () => open(newID) }),
      ]),
      ...(adding ? [editorForm(newID, NEW_NOTE, project, draw, cb)] : []),
      ...cards.map(([node]) => node),
      empty,
    );
    applyFilter();
  };
  draw();
}
