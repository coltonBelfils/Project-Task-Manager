import { formatRoute } from './router.js';
import { routeOf } from './state.js';
import { el, showToast } from './utils.js';

// Pieces that several views share.

// URL().hostname keeps the brackets of an IPv6 address.
const LOOPBACK_HOSTS = new Set(['localhost', '127.0.0.1', '[::1]']);

// The address if it is safe to link to: https anywhere, http only to this computer (where T3 Code
// runs), and never javascript: or another scheme.
export function safeURL(address) {
  let url;
  try {
    url = new URL(address);
  } catch {
    return '';
  }
  return url.protocol === 'https:' || (url.protocol === 'http:' && LOOPBACK_HOSTS.has(url.hostname)) ? address : '';
}

export function fmtDuration(ms) {
  if (!Number.isFinite(ms)) return '';
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m`;
  return m % 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m / 60}h`;
}

export function relUntil(iso, now = Date.now()) {
  const ms = Date.parse(iso) - now;
  if (Number.isNaN(ms)) return iso || '';
  if (ms <= 0) return 'now';
  return ms < 60_000 ? 'in <1m' : `in ${fmtDuration(ms)}`;
}

export const tier = (t) => (t == null ? '–' : `E${t}`);

export const button = (text, onClick, cls = 'btn', attrs = {}) => el('button', { type: 'button', class: cls, text, onClick, ...attrs });

// options are values, or [value, label] pairs.
export function select(options, value, onChange, attrs = {}) {
  return el('select', { ...attrs, onChange: onChange && ((e) => onChange(e.target.value, e)) }, options.map((opt) => {
    const [v, label] = Array.isArray(opt) ? opt : [opt, opt];
    return el('option', { value: v, text: label, selected: v === value });
  }));
}

export const checkbox = (label, checked, onChange, attrs = {}) => el('label', { class: 'checkbox-inline' }, [
  el('input', { type: 'checkbox', checked, onChange: (e) => onChange(e.target.checked), ...attrs }), label,
]);

// The choice between all projects and the active one, on the pages that offer it.
export function scopeBar(state, cb) {
  if (!state.activeProjectKey) return null;
  return el('div', { class: 'filter-bar' },
    checkbox(`All projects (uncheck for ${state.activeProjectKey} only)`, state.scopeAllProjects, (all) => cb.go({ all }), { 'aria-label': 'All projects' }));
}

// A link that opens a task beside the current page, or in a new tab like any other link.
export function taskLink(key, state, cb, text = key, attrs = {}) {
  return el('a', {
    href: formatRoute({ ...routeOf(state), task: key }),
    text,
    onClick: (e) => {
      if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
      e.preventDefault();
      cb.selectTask(key);
    },
    ...attrs,
  });
}

// Runs an API action, then refreshes. An error becomes a toast; true means the action worked.
export async function runAction(cb, fn, what = '') {
  try {
    await fn();
  } catch (err) {
    showToast(`${what ? `${what}: ` : ''}${err.message}${what && err.hint && !err.message.includes(err.hint) ? ` ${err.hint}` : ''}`, true);
    return false;
  }
  await cb.refresh();
  return true;
}
