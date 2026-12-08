// Live updates re-render views while someone may be typing. Editable fields carry a
// data-draft id; swapKeepingDrafts replaces the content and puts unsaved text, focus and
// the caret back into the fields with the same id.

let swapping = false;

// Removing a focused field fires its blur event. Save-on-blur handlers check this so a
// re-render never saves half-typed text.
export const isSwapping = () => swapping;

const norm = (s) => s.replace(/\r\n?/g, '\n');
export const isDirty = (field) => norm(field.value) !== norm(field.defaultValue);

const fieldId = (n) => n.dataset?.draft || n.getAttribute?.('aria-label') || '';

// Returns the fields whose saved value changed underneath an unsaved draft.
export function swapKeepingDrafts(root, content) {
  const drafts = new Map();
  for (const n of root.querySelectorAll('[data-draft]')) {
    if (isDirty(n)) drafts.set(n.dataset.draft, { value: n.value, base: n.defaultValue, conflict: 'conflict' in n.dataset });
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
    n.value = d.value;
    if (isDirty(n) && (d.conflict || norm(d.base) !== norm(n.defaultValue))) {
      n.dataset.conflict = '';
      conflicts.push(n);
    }
  }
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
  for (const n of document.querySelectorAll('[data-draft]')) {
    if (n.dataset.draft === id) n.value = n.defaultValue;
  }
}
