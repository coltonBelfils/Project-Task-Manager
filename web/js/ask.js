import { el, setupDialogLightDismissFallback } from './utils.js';

// Shows a question in a <dialog> and resolves with answer() when it is confirmed, or null when it
// is dismissed (Cancel, Escape, a click outside).
function ask({ title, message, ok, danger, field, answer }) {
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
      field ? el('label', {}, [field.label, field.node]) : null,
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
    (field?.node || (danger ? cancel : form.querySelector('[type=submit]'))).focus();
  });
}

// Resolves with true or false.
export const askConfirm = async (options) => (await ask({ ok: 'Continue', ...options, answer: () => true })) === true;

// Resolves with the trimmed text, or null when dismissed.
export function askText({ label, value = '', required = false, ...options }) {
  const node = el('textarea', { rows: 3, required, text: value });
  node.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) {
      e.preventDefault();
      node.form.requestSubmit();
    }
  });
  return ask({ ok: 'Save', ...options, field: { label, node }, answer: () => node.value.trim() });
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
