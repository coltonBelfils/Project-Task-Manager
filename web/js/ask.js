import { select } from './ui.js';
import { el, setupDialogLightDismissFallback } from './utils.js';

// Shows a question in a <dialog> and resolves with answer() when it is confirmed, or null when it
// is dismissed (Cancel, Escape, a click outside).
function ask({ title, message, ok, danger, fields = [], answer }) {
  return new Promise((resolve) => {
    let result = null;
    const cancel = el('button', { type: 'button', class: 'btn', text: 'Cancel', onClick: () => dialog.close() });
    const form = el('form', {
      class: 'modal-form',
      onSubmit: (e) => {
        e.preventDefault();
        result = answer();
        dialog.close();
      },
    }, [
      el('div', { class: 'modal-header' }, el('h2', { id: 'dialog-ask-title', text: title })),
      message ? el('p', { id: 'dialog-ask-message', class: 'ask-message', text: message }) : null,
      ...fields.map((f) => el('label', {}, [f.label, f.node])),
      el('div', { class: 'modal-footer' }, [
        cancel,
        el('button', { type: 'submit', class: `btn ${danger ? 'btn-danger' : 'btn-primary'}`, text: ok }),
      ]),
    ]);
    const dialog = el('dialog', {
      class: 'dialog-ask',
      closedby: 'any',
      'aria-labelledby': 'dialog-ask-title',
      'aria-describedby': message ? 'dialog-ask-message' : null,
      onClose: () => {
        dialog.remove();
        resolve(result);
      },
    }, form);
    setupDialogLightDismissFallback(dialog);
    document.body.append(dialog);
    dialog.showModal();
    // Enter must not confirm something that cannot be undone.
    (fields[0]?.node || (danger ? cancel : form.querySelector('[type=submit]'))).focus();
  });
}

// Resolves with true or false.
export const askConfirm = async (options) => (await ask({ ok: 'Continue', ...options, answer: () => true })) === true;

// Resolves with the trimmed text, or null when dismissed.
export function askText({ label, value = '', required = false, ...options }) {
  const node = textBox({ required, text: value });
  return ask({ ok: 'Save', ...options, fields: [{ label, node }], answer: () => node.value.trim() });
}

// Enter confirms, Shift+Enter starts a new line.
const textBox = (attrs) => el('textarea', {
  rows: 3,
  onKeydown: (e) => {
    if (e.key !== 'Enter' || e.shiftKey || e.isComposing) return;
    e.preventDefault();
    e.target.form.requestSubmit();
  },
  ...attrs,
});

// The waits that ptm checks and ends by itself: what to type for each.
const WAITS = {
  date: { name: 'A date', label: 'Until', type: 'date' },
  gh_pr: { name: 'A GitHub pull request', label: 'Pull request: number, or owner/repo#number' },
  gh_run: { name: 'A GitHub workflow run', label: 'Workflow run: id, or owner/repo#id' },
};

// Asks what a task waits for. Resolves with { reason, wait_kind, wait_target }, or null.
export function askBlock(key) {
  const reason = textBox({ required: true });
  const target = el('input', { name: 'wait_target', autocomplete: 'off' });
  const targetLabel = el('span');
  const reasonLabel = el('span', { text: 'Reason' });
  const kind = select([['', 'Something else'], ...Object.entries(WAITS).map(([k, w]) => [k, w.name])], '', (k) => {
    const wait = WAITS[k];
    target.parentNode.hidden = !wait;
    target.required = Boolean(wait);
    target.type = wait?.type || 'text';
    target.value = '';
    targetLabel.textContent = wait?.label || '';
    reason.required = !wait;
    reasonLabel.textContent = wait ? 'Reason (optional). ptm unblocks the task by itself.' : 'Reason';
  }, { name: 'wait_kind' });
  const asked = ask({
    title: `Block ${key}`,
    ok: 'Block',
    fields: [{ label: 'What is it waiting for?', node: kind }, { label: targetLabel, node: target }, { label: reasonLabel, node: reason }],
    answer: () => ({ reason: reason.value.trim(), wait_kind: kind.value, wait_target: target.value.trim() }),
  });
  target.parentNode.hidden = true;
  reason.focus();
  return asked;
}

// Runs fn(ackStale). If the server refuses because a task needs an update, asks whether to
// go ahead and retries with the acknowledgement. Returns null when the user declines.
export async function confirmStale(fn) {
  try {
    return await fn(false);
  } catch (err) {
    if (err.code !== 'GUARDRAIL_NEEDS_UPDATE') throw err;
    if (!await askConfirm({ title: 'This task needs an update', message: err.message, ok: 'Continue anyway' })) return null;
    return fn(true);
  }
}
