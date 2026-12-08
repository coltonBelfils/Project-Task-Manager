export function el(tag, attrs = {}, children = []) {
  const node = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') node.className = v;
    else if (k === 'text') node.textContent = v;
    else if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2).toLowerCase(), v);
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

// Pure DOM Markdown renderer — zero innerHTML usage so untrusted task text cannot cause XSS.
export function renderMarkdownDOM(text) {
  const frag = document.createDocumentFragment();
  if (!text || !text.trim()) {
    frag.append(el('p', { class: 'muted', text: '(empty)' }));
    return frag;
  }

  const lines = text.split('\n');
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (line.startsWith('```')) {
      const codeLines = [];
      i++;
      while (i < lines.length && !lines[i].startsWith('```')) {
        codeLines.push(lines[i]);
        i++;
      }
      frag.append(el('pre', {}, el('code', { text: codeLines.join('\n') })));
      i++;
      continue;
    }
    if (/^#{1,4}\s+/.test(line)) {
      const level = line.match(/^(#+)/)[1].length;
      const h = document.createElement(`h${Math.min(level + 2, 6)}`);
      appendInlineMarkdown(h, line.replace(/^#+\s+/, ''));
      frag.append(h);
      i++;
      continue;
    }
    if (/^[-*]\s+/.test(line)) {
      const ul = el('ul');
      while (i < lines.length && /^[-*]\s+/.test(lines[i])) {
        const li = el('li');
        appendInlineMarkdown(li, lines[i].replace(/^[-*]\s+/, ''));
        ul.append(li);
        i++;
      }
      frag.append(ul);
      continue;
    }
    if (line.trim() === '') {
      i++;
      continue;
    }
    const p = el('p');
    appendInlineMarkdown(p, line);
    frag.append(p);
    i++;
  }
  return frag;
}

function appendInlineMarkdown(parent, text) {
  const tokenRe = /(`[^`]+`|\*\*[^*]+\*\*)/g;
  let last = 0;
  let match;
  while ((match = tokenRe.exec(text)) !== null) {
    if (match.index > last) {
      parent.append(document.createTextNode(text.slice(last, match.index)));
    }
    const tok = match[0];
    if (tok.startsWith('`')) {
      parent.append(el('code', { text: tok.slice(1, -1) }));
    } else if (tok.startsWith('**')) {
      parent.append(el('strong', { text: tok.slice(2, -2) }));
    }
    last = tokenRe.lastIndex;
  }
  if (last < text.length) {
    parent.append(document.createTextNode(text.slice(last)));
  }
}

export function showToast(message, isError = false) {
  const container = document.getElementById('toast-container');
  const t = el('div', { class: `toast ${isError ? 'error' : ''}`, text: message });
  container.append(t);
  setTimeout(() => t.remove(), 3800);
}

// Runs fn(ackStale). If the server refuses because a task needs an update, asks whether to
// go ahead and retries with the acknowledgement. Returns null when the user declines.
export async function confirmStale(fn) {
  try {
    return await fn(false);
  } catch (err) {
    if (err.code !== 'GUARDRAIL_NEEDS_UPDATE') throw err;
    if (!confirm(`${err.message}\n\nContinue anyway?`)) return null;
    return fn(true);
  }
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
