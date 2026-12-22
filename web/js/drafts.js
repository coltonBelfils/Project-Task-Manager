// Live updates re-render views while someone may be typing. Editable fields carry a
// data-draft id; swapKeepingDrafts replaces the content and puts unsaved input, focus and
// the caret back into the fields with the same id. A field that also has data-draft-keep gets its
// unsaved input back after its view was left and opened again.

let swapping = false;

// Removing a focused field fires its blur event. Save-on-blur handlers check this so a
// re-render never saves half-typed text.
export const isSwapping = () => swapping;

const norm = (s) => s.replace(/\r\n?/g, '\n');
const isTick = (n) => n.type === 'checkbox' || n.type === 'radio';

// What a field holds, and what it held when it was rendered (the saved value).
const current = (n) => (isTick(n) ? n.checked : norm(n.value));
function saved(n) {
  if (isTick(n)) return n.defaultChecked;
  if (n.tagName !== 'SELECT') return norm(n.defaultValue);
  const options = [...n.options];
  return (options.find((o) => o.defaultSelected) || options[0])?.value ?? '';
}
function fill(n, value) {
  if (isTick(n)) n.checked = value;
  else n.value = value;
}

export const isDirty = (field) => current(field) !== saved(field);

const fieldId = (n) => n.dataset?.draft || n.getAttribute?.('aria-label') || '';

const kept = new Map(); // drafts of data-draft-keep fields that are not on the page now

// Returns the fields whose saved value changed underneath an unsaved draft.
export function swapKeepingDrafts(root, content) {
  const drafts = new Map(kept);
  const keep = new Set(kept.keys());
  for (const n of root.querySelectorAll('[data-draft]')) {
    if (!isDirty(n)) continue;
    drafts.set(n.dataset.draft, { value: current(n), base: saved(n), conflict: 'conflict' in n.dataset });
    if ('draftKeep' in n.dataset) keep.add(n.dataset.draft);
  }
  const active = root.contains(document.activeElement) ? document.activeElement : null;
  const focus = active && fieldId(active)
    ? { id: fieldId(active), start: active.selectionStart, end: active.selectionEnd }
    : null;

  swapping = true;
  try {
    root.replaceChildren(content);
  } finally {
    swapping = false;
  }

  const conflicts = [];
  for (const n of root.querySelectorAll('[data-draft]')) {
    const d = drafts.get(n.dataset.draft);
    if (!d) continue;
    keep.delete(n.dataset.draft); // it is on the page again
    fill(n, d.value);
    if (isDirty(n) && (d.conflict || d.base !== saved(n))) {
      n.dataset.conflict = '';
      conflicts.push(n);
    }
  }
  kept.clear();
  for (const id of keep) kept.set(id, drafts.get(id));

  if (focus) {
    const again = [...root.querySelectorAll('[data-draft], [aria-label]')].find((n) => fieldId(n) === focus.id);
    again?.focus({ preventScroll: true });
    if (again && typeof focus.start === 'number') {
      try { again.setSelectionRange(focus.start, focus.end); } catch { /* not a text field */ }
    }
  }
  return conflicts;
}

// Forget a draft once it is saved. Looks the field up again because a live update may have
// replaced it while the request was running.
export function clearDraft(id) {
  kept.delete(id);
  for (const n of document.querySelectorAll('[data-draft]')) {
    if (n.dataset.draft === id) fill(n, saved(n));
  }
}
