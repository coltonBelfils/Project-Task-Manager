import { api } from './api.js';
import { el, relTime, showToast } from './utils.js';

export async function renderDashboard(container, state, cb) {
  container.replaceChildren(el('p', { class: 'muted', text: 'Loading dashboard...' }));
  const [projects, activity, efficiency, cost, pendingTiers] = await Promise.all([
    api.listProjects(),
    api.getActivity('', 20),
    api.getEfficiency('').catch(() => null),
    api.getCostReport('').catch(() => null),
    api.listTierChanges('pending').catch(() => []),
  ]);
  state.projects = projects;

  const frag = document.createDocumentFragment();
  if (projects.length === 0) {
    frag.append(el('div', { class: 'card' }, [
      el('h2', { text: 'Welcome to ptm' }),
      el('p', { class: 'muted', text: 'Create your first project to track atomic tasks, dependencies, user decisions, and needs_update trees.' }),
      el('button', { class: 'btn btn-primary', text: '+ Create Project', onClick: () => cb.openProjectModal() }),
    ]));
    container.replaceChildren(frag);
    return;
  }

  const grid = el('div', { class: 'card-grid' });
  for (const p of projects) {
    const card = el('div', {
      class: 'card proj-card',
      onClick: () => {
        cb.switchProject(p.key);
        cb.switchTab('tree');
      },
    }, [
      el('div', { class: 'proj-card-head' }, [
        el('strong', { text: p.name }),
        el('span', { class: 'proj-key', text: p.key }),
      ]),
      p.root_path ? el('div', { class: 'muted mono', text: p.root_path }) : null,
      el('div', { class: 'stat-row' }, [
        el('span', { class: 'badge badge-agent', text: `Ready (Agent): ${p.ready_agent}` }),
        p.ready_user > 0 ? el('span', { class: 'badge badge-user', text: `Needs You: ${p.ready_user}` }) : null,
        p.needs_update_count > 0 ? el('span', { class: 'badge badge-stale', text: `Needs Update: ${p.needs_update_count}` }) : null,
        p.in_progress_count > 0 ? el('span', { class: 'badge badge-wip', text: `In Progress: ${p.in_progress_count}` }) : null,
        el('span', { class: 'badge badge-done', text: `Done: ${p.done_count}/${p.total_tasks}` }),
      ]),
    ]);
    grid.append(card);
  }
  frag.append(grid);

  frag.append(el('h3', { text: 'Execution Efficiency' }));
  frag.append(renderEfficiency(efficiency));

  if (pendingTiers && pendingTiers.length) {
    frag.append(el('h3', { text: 'Expense Tier Changes Waiting for You' }));
    frag.append(renderPendingTiers(pendingTiers, () => renderDashboard(container, state, cb)));
  }

  frag.append(el('h3', { text: 'Cost by Model & Effort' }));
  frag.append(renderCost(cost));

  frag.append(el('h3', { text: 'Recent Activity' }));
  if (!activity.length) {
    frag.append(el('p', { class: 'muted', text: 'No activity recorded yet.' }));
  } else {
    const actList = el('div', { class: 'card' });
    for (const ev of activity) {
      actList.append(el('div', {
        style: 'display:flex;justify-content:space-between;padding:5px 0;border-bottom:1px solid var(--border);gap:10px;',
      }, [
        el('div', {}, [
          el('span', { class: `badge ${ev.actor_role === 'user' ? 'badge-user' : 'badge-neutral'}`, text: ev.actor_role }),
          ' ',
          ev.task_key ? el('a', {
            href: '#task-' + ev.task_key,
            class: 'mono',
            text: ev.task_key,
            onClick: (e) => { e.preventDefault(); cb.selectTask(ev.task_key); },
          }) : el('span', { class: 'mono', text: ev.project_key }),
          ' ',
          el('span', { text: ev.action.replaceAll('_', ' ') }),
        ]),
        el('span', { class: 'muted', text: relTime(ev.created_at) }),
      ]));
    }
    frag.append(actList);
  }

  container.replaceChildren(frag);
}

const pct = (r) => (r == null ? '–' : `${Math.round(r * 100)}%`);
const num = (n) => (n ? n.toLocaleString() : '–');

function fmtDuration(ms) {
  if (!ms) return '–';
  const m = Math.round(ms / 60000);
  if (m < 1) return `${Math.round(ms / 1000)}s`;
  return m < 60 ? `${m}m` : `${(m / 60).toFixed(1)}h`;
}

// renderEfficiency shows task attempt telemetry by difficulty and provider/model
// (the same report as ptm_audit include:["efficiency"]).
function renderEfficiency(rep) {
  if (!rep || !rep.attempts) {
    return el('p', { class: 'muted', text: 'No execution telemetry recorded yet. It accrues as agents start and finish tasks.' });
  }
  const card = el('div', { class: 'card' });
  card.append(el('div', { class: 'stat-row' }, [
    el('span', { class: 'badge badge-neutral', text: `Attempts: ${rep.attempts} on ${rep.tasks} tasks` }),
    el('span', { class: 'badge badge-done', text: `First-pass verify: ${pct(rep.first_pass_rate)} of ${rep.verified || 0}` }),
    el('span', { class: 'badge badge-neutral', text: `Done rate: ${pct(rep.done_rate)}` }),
    rep.retries ? el('span', { class: 'badge badge-wip', text: `Retries: ${rep.retries}` }) : null,
    rep.escalated ? el('span', { class: 'badge badge-stale', text: `Escalations: ${rep.escalated}` }) : null,
    el('span', { class: 'badge badge-neutral', text: `Tokens/done task: ${num(rep.tokens_per_done)}` }),
  ]));
  const head = ['Difficulty', 'Provider / model', 'Attempts', 'Tasks', 'First-pass', 'Done rate', 'Retries', 'Escalated', 'Tokens/done', 'Time'];
  const table = el('table', { class: 'eff-table' }, [
    el('thead', {}, [el('tr', {}, head.map((h) => el('th', { text: h })))]),
    el('tbody', {}, rep.rows.map((r) => el('tr', {}, [
      el('td', { text: r.difficulty || 'unset' }),
      el('td', { class: 'mono', text: [r.provider, r.model].filter(Boolean).join(' / ') || 'unknown' }),
      el('td', { text: String(r.attempts) }),
      el('td', { text: String(r.tasks) }),
      el('td', { text: r.verified ? `${pct(r.first_pass_rate)} (${r.verified})` : '–' }),
      el('td', { text: pct(r.done_rate) }),
      el('td', { text: num(r.retries) }),
      el('td', { text: num(r.escalated) }),
      el('td', { text: num(r.tokens_per_done) }),
      el('td', { text: fmtDuration(r.duration_ms) }),
    ]))),
  ]);
  card.append(el('div', { class: 'eff-scroll' }, [table]));
  return card;
}

const usd = (v) => (v == null ? '–' : `$${v.toFixed(2)}`);
const tier = (t) => (t == null ? '–' : `E${t}`);

// tierEvidence says in a line why a tier move was proposed (dispatch.TierEvidence).
function tierEvidence(ev) {
  if (!ev || !ev.samples) return '–';
  const diff = Object.entries(ev.by_difficulty || {}).map(([d, n]) => `${d} ${n}`).join(', ');
  return `${ev.samples} priced attempts${diff ? ` (${diff})` : ''}, mean ${usd(ev.mean_cost_usd)}; `
    + `observed weight ${(ev.observed_weight ?? 0).toFixed(2)} vs list ${(ev.list_weight ?? 0).toFixed(2)}`;
}

// renderPendingTiers lists the tier moves that would stop a model needing approval, with their
// evidence and the user's approve/reject (PTM-368; also ptm_next pending_tier_changes).
function renderPendingTiers(changes, reload) {
  const decide = async (c, approve) => {
    const what = `${c.provider} / ${c.model_slug}${c.effort ? ` (${c.effort})` : ''} ${tier(c.from_tier)} → E${c.to_tier}`;
    if (approve && !window.confirm(`Move ${what}? Runs on it may then go ahead without asking you.`)) return;
    try {
      await api.decideTierChange(c.id, approve);
      showToast(`${approve ? 'Approved' : 'Rejected'}: ${what}`);
    } catch (e) {
      showToast(e.message, true);
    }
    reload();
  };
  const card = el('div', { class: 'card' });
  card.append(el('p', { class: 'muted', text: 'Observed cost puts these models in a cheaper expense tier, below your approval line. Approve to move them (runs may then start without asking); reject to keep the current tier.' }));
  const table = el('table', { class: 'eff-table' }, [
    el('thead', {}, [el('tr', {}, ['Model', 'Effort', 'Move', 'Scope', 'Evidence', 'Proposed', ''].map((h) => el('th', { text: h })))]),
    el('tbody', {}, changes.map((c) => el('tr', {}, [
      el('td', { class: 'mono', text: `${c.provider} / ${c.model_slug}` }),
      el('td', { text: c.effort || '–' }),
      el('td', { text: `${tier(c.from_tier)} → E${c.to_tier}` }),
      el('td', { text: c.project_key || 'global' }),
      el('td', { text: tierEvidence(c.evidence) }),
      el('td', { text: relTime(c.created_at) }),
      el('td', {}, [
        el('button', { class: 'btn btn-primary btn-sm', text: 'Approve', onClick: () => decide(c, true) }),
        ' ',
        el('button', { class: 'btn btn-sm', text: 'Reject', onClick: () => decide(c, false) }),
      ]),
    ]))),
  ]);
  card.append(el('div', { class: 'eff-scroll' }, [table]));
  return card;
}

// renderCost shows tokens and cost per provider/model/effort with expense tiers and their
// history (the same report as ptm_audit include:["cost"] and GET /api/v1/cost).
function renderCost(rep) {
  if (!rep || !rep.attempts) {
    return el('p', { class: 'muted', text: 'No task attempts recorded yet, so there is no cost to show.' });
  }
  const card = el('div', { class: 'card' });
  card.append(el('div', { class: 'stat-row' }, [
    el('span', { class: 'badge badge-neutral', text: `Charged: ${usd(rep.reported_usd)}` }),
    el('span', { class: 'badge badge-neutral', text: `List-price estimate: ${usd(rep.estimated_usd)}` }),
    el('span', { class: 'badge badge-done', text: `Per finished task: ${usd(rep.cost_per_done)}` }),
    rep.unpriced ? el('span', { class: 'badge badge-stale', text: `Unpriced attempts: ${rep.unpriced}` }) : null,
  ]));
  card.append(el('p', { class: 'muted', text: rep.note }));
  const head = ['Provider / model', 'Effort', 'Attempts', 'Done', 'Input', 'Output', 'Cache read', 'Cache write',
    'Charged', 'Estimate', 'Per done', 'Unpriced', 'Tier'];
  const table = el('table', { class: 'eff-table' }, [
    el('thead', {}, [el('tr', {}, head.map((h) => el('th', { text: h })))]),
    el('tbody', {}, rep.rows.map((r) => el('tr', {}, [
      el('td', { class: 'mono', text: [r.provider, r.model].filter(Boolean).join(' / ') || 'unknown' }),
      el('td', { text: r.effort || '–' }),
      el('td', { text: String(r.attempts) }),
      el('td', { text: num(r.done) }),
      el('td', { text: num(r.input_tokens) }),
      el('td', { text: num(r.output_tokens) }),
      el('td', { text: num(r.cached_tokens) }),
      el('td', { text: num(r.cache_write_tokens) }),
      el('td', { text: usd(r.reported_usd) }),
      el('td', { text: usd(r.estimated_usd) }),
      el('td', { text: usd(r.cost_per_done) }),
      el('td', { text: num(r.unpriced) }),
      el('td', { text: r.pending_tier == null ? tier(r.expense_tier) : `${tier(r.expense_tier)} → E${r.pending_tier} (pending)` }),
    ]))),
  ]);
  card.append(el('div', { class: 'eff-scroll' }, [table]));
  if (rep.tier_changes && rep.tier_changes.length) {
    card.append(el('h4', { text: 'Expense tier history' }));
    const hist = el('table', { class: 'eff-table' }, [
      el('thead', {}, [el('tr', {}, ['When', 'Model', 'Effort', 'Move', 'Status', 'Scope'].map((h) => el('th', { text: h })))]),
      el('tbody', {}, rep.tier_changes.map((c) => el('tr', {}, [
        el('td', { text: relTime(c.created_at) }),
        el('td', { class: 'mono', text: `${c.provider} / ${c.model_slug}` }),
        el('td', { text: c.effort || '–' }),
        el('td', { text: `${tier(c.from_tier)} → E${c.to_tier}` }),
        el('td', { text: c.status }),
        el('td', { text: c.project_key || 'global' }),
      ]))),
    ]);
    card.append(el('div', { class: 'eff-scroll' }, [hist]));
  }
  return card;
}
