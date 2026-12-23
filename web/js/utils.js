export function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') node.className = v;
    else if (k === 'text') node.textContent = v;
    else if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2).toLowerCase(), v);
    else if (k === 'style') node.style.cssText = v; // the page's policy refuses a style attribute
    else if (k === 'dataset') Object.assign(node.dataset, v);
    else if (v === true) node.setAttribute(k, '');
    else node.setAttribute(k, String(v));
  }
  for (const c of (Array.isArray(children) ? children : [children])) {
    if (c === undefined || c === null || c === false) continue;
    node.append(typeof c === 'string' ? document.createTextNode(c) : c);
  }
  return node;
}

export function showToast(message, isError = false) {
  const container = document.getElementById('toast-container');
  const t = el('div', { class: `toast ${isError ? 'error' : ''}`, text: message });
  container.append(t);
  setTimeout(() => t.remove(), 3800);
}

export function relTime(iso) {
  if (!iso) return '';
  const parsed = Date.parse(iso);
  if (Number.isNaN(parsed)) return iso;
  const diffSec = Math.max(0, Math.round((Date.now() - parsed) / 1000));
  if (diffSec < 60) return `${diffSec}s ago`;
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`;
  return `${Math.floor(diffSec / 86400)}d ago`;
}

export function setupDialogLightDismissFallback(dialog) {
  if ('closedBy' in HTMLDialogElement.prototype) return;
  dialog.addEventListener('click', (event) => {
    if (event.target !== dialog) return;
    const rect = dialog.getBoundingClientRect();
    const inside =
      rect.top <= event.clientY &&
      event.clientY <= rect.top + rect.height &&
      rect.left <= event.clientX &&
      event.clientX <= rect.left + rect.width;
    if (!inside) dialog.close();
  });
}

export function makeTaskBadges(task) {
  const badges = [];
  badges.push(el('span', {
    class: `badge ${task.owner_role === 'user' ? 'badge-user' : 'badge-agent'}`,
    text: task.owner_role === 'user' ? 'User' : 'Agent',
  }));
  if (task.kind && task.kind !== 'task') {
    badges.push(el('span', { class: 'badge badge-neutral', text: task.kind }));
  }
  badges.push(el('span', { class: 'badge badge-neutral', text: `P${task.priority}` }));
  if (task.difficulty) {
    badges.push(el('span', { class: `badge badge-diff-${task.difficulty}`, text: task.difficulty }));
  }
  if (task.review) badges.push(el('span', { class: 'badge badge-user', text: 'In review' }));
  if (task.needs_update) {
    badges.push(el('span', {
      class: 'badge badge-stale',
      text: task.needs_update_source === 'propagated' ? 'Needs Update (inherited)' : 'Needs Update',
    }));
  }
  if (task.effective_state === 'blocked_by_deps' && task.blocking_deps?.length) {
    badges.push(el('span', {
      class: 'badge badge-blocked',
      text: `Blocked: ${task.blocking_deps.map((d) => d.key).join(', ')}`,
    }));
  } else if (task.effective_state === 'blocked_external') {
    badges.push(el('span', { class: 'badge badge-blocked', text: 'Blocked (ext)' }));
  }
  if (task.unblocks_count > 0 && task.status !== 'done' && task.status !== 'cancelled') {
    badges.push(el('span', { class: 'badge badge-wip', text: `Unblocks ${task.unblocks_count}` }));
  }
  return badges;
}
