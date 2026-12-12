import { api } from './api.js';
import { el, relTime, showToast } from './utils.js';

// The dispatch tab (PTM-401): live runs with their controls, the requests waiting for the ptm MCP
// server, a plan preview before dispatching a task, the project's dispatch settings, machines and
// the model ladder. Starting and controlling runs records a request; the MCP server carries it
// out within seconds and the page updates over SSE.

// Kept outside the DOM so live re-renders keep what the user picked.
const view = { task: '', band: '', model: '', plan: null, planFor: '', showFinished: false, showModels: false };

const button = (text, onClick, cls = 'btn btn-xs') => el('button', { type: 'button', class: cls, text, onClick });

const RISK_CLASS = { R0: 'badge-neutral', R1: 'badge-neutral', R2: 'badge-stale', R3: 'badge-user' };
const STATE_CLASS = {
  running: 'badge-wip', launching: 'badge-wip', verifying: 'badge-wip', merging: 'badge-wip',
  awaiting_approval: 'badge-user', paused_rate_limit: 'badge-stale', orphaned: 'badge-stale', resolving_conflict: 'badge-stale',
  escalating: 'badge-stale', failing_over: 'badge-stale', succeeded: 'badge-done', failed: 'badge-blocked', cancelled: 'badge-neutral',
};
const TERMINAL = new Set(['succeeded', 'failed', 'cancelled']);

const tier = (t) => (t == null ? '–' : `E${t}`);
const modelName = (r) => (r.execution_mode === 'script' ? 'script' : [r.provider, r.model].filter(Boolean).join(' / '));
const safeURL = (u) => (/^https:\/\//.test(u || '') ? u : '');

function riskBadge(level) {
  if (!level) return null;
  const title = { R2: 'Soft gate: confirm in supervised mode', R3: 'Needs your approval' }[level] || 'Autonomous';
  return el('span', { class: `badge ${RISK_CLASS[level] || 'badge-neutral'}`, text: level, title });
}

// target turns the band/model pickers into a request payload.
function target() {
  const out = {};
  if (view.band) out.band = Number(view.band);
  if (view.model) {
    const [provider, model, effort] = view.model.split('|');
    Object.assign(out, { provider, model, effort });
  }
  return out;
}

function runRow(r, act, cb) {
  const url = safeURL(r.thread_url);
  const live = !TERMINAL.has(r.state);
  const controls = [];
  if (live) {
    controls.push(button('Cancel', () => {
      const reason = window.prompt(`Cancel run ${r.id} of ${r.task_key}? Its work stays committed on ${r.task_branch || 'the task branch'}.\nReason (optional):`, '');
      if (reason !== null) act(`run ${r.id} cancel`, () => api.dispatchRunAction(r.id, 'cancel', { reason }));
    }));
    if (r.role !== 'consult' && r.execution_mode !== 'script') {
      controls.push(button('Redirect', () => {
        const band = window.prompt(`Move run ${r.id} (band ${r.band}, ${modelName(r)}) to which band (1-9)? It continues in the same worktree.`, String(Math.min(9, r.band + 1)));
        if (band) act(`run ${r.id} redirect`, () => api.dispatchRunAction(r.id, 'redirect', { band: Number(band) }));
      }));
    }
  } else if (r.state === 'failed' || r.state === 'cancelled') {
    controls.push(button('Retry', () => act(`run ${r.id} retry`, () => api.dispatchRunAction(r.id, 'retry', {}))));
  }
  return el('tr', {}, [
    el('td', { class: 'mono', text: String(r.id) }),
    el('td', {}, [button(r.task_key, () => cb.selectTask(r.task_key), 'chip')]),
    el('td', {}, [el('span', { class: `badge ${STATE_CLASS[r.state] || 'badge-neutral'}`, text: r.state.replace(/_/g, ' ') })]),
    el('td', {}, [riskBadge(r.risk_level), r.approval_task_key ? button(r.approval_task_key, () => cb.selectTask(r.approval_task_key), 'chip') : null]),
    el('td', { text: r.execution_mode === 'script' ? '0' : String(r.band) }),
    el('td', { class: 'mono', text: [modelName(r), r.effort].filter(Boolean).join(' @ ') }),
    el('td', { text: [r.machine, r.role === 'consult' ? (r.purpose === 'review' ? 'reviewer' : 'consult') : '', r.purpose === 'review' ? '' : r.move].filter(Boolean).join(' · ') || '–' }),
    el('td', { class: 'mono', text: r.task_branch || '–' }),
    el('td', { text: r.verify_attempts ? String(r.verify_attempts) : '–' }),
    el('td', {}, [url ? el('a', { href: url, target: '_blank', rel: 'noopener', text: 'Thread' }) : '–']),
    el('td', { class: 'dispatch-note', text: r.status_note || r.summary || '', title: r.status_note || '' }),
    el('td', { text: relTime(r.updated_at) }),
    el('td', {}, controls),
  ]);
}

function runsTable(runs, act, cb) {
  if (!runs.length) return el('p', { class: 'muted', text: 'None.' });
  const head = ['Run', 'Task', 'State', 'Risk', 'Band', 'Model', 'Where', 'Branch', 'Verify', 'Thread', 'Note', 'Updated', ''];
  return el('div', { class: 'eff-scroll' }, [el('table', { class: 'eff-table dispatch-table' }, [
    el('thead', {}, [el('tr', {}, head.map((h) => el('th', { text: h })))]),
    el('tbody', {}, runs.map((r) => runRow(r, act, cb))),
  ])]);
}

function requestsList(reqs, cb) {
  const shown = reqs.filter((q) => q.state === 'pending' || q.state === 'working' || q.state === 'failed').slice(0, 10);
  if (!shown.length) return null;
  return el('div', { class: 'card' }, [
    el('h4', { text: 'Requests' }),
    ...shown.map((q) => el('div', { class: 'team-head' }, [
      el('span', { class: `badge ${q.state === 'failed' ? 'badge-blocked' : 'badge-wip'}`, text: q.state }),
      el('strong', { text: q.action }),
      q.task_key ? button(q.task_key, () => cb.selectTask(q.task_key), 'chip') : null,
      q.run_id ? el('span', { class: 'muted', text: `run ${q.run_id}` }) : null,
      el('span', { class: q.state === 'failed' ? '' : 'muted', text: q.error || (q.state === 'pending' ? 'waiting for the ptm MCP server' : 'in progress') }),
      el('span', { class: 'muted', text: relTime(q.updated_at) }),
    ])),
  ]);
}

function planCard(plan, info) {
  const card = el('div', { class: 'card' });
  if (info) {
    const bits = [info.status, info.difficulty, info.effective_state].filter(Boolean).join(' · ');
    card.append(el('div', { class: 'team-head' }, [el('strong', { text: `${info.key}: ${info.title}` }), el('span', { class: 'muted', text: bits })]));
    if (info.blocked_by?.length) card.append(el('div', { class: 'muted', text: `Waits on ${info.blocked_by.join(', ')}.` }));
    if (info.readiness_gaps?.length) card.append(el('div', { class: 'muted', text: `Not ready for a small model: ${info.readiness_gaps.join('; ')}.` }));
  }
  if (plan.deferred) {
    card.append(el('p', {}, [el('span', { class: 'badge badge-blocked', text: plan.defer_code }), ` ${plan.defer_reason}`]));
    if (plan.resume_at) card.append(el('p', { class: 'muted', text: `Earliest cooldown ends ${plan.resume_at}.` }));
    return card;
  }
  card.append(el('div', { class: 'team-head' }, [
    el('span', { text: `${plan.execution_mode.replace(/_/g, ' ')}, band ${plan.band}` }),
    plan.needs_approval ? el('span', { class: 'badge badge-user', text: 'R3: needs your approval' }) : null,
  ]));
  card.append(el('table', { class: 'eff-table' }, [
    el('thead', {}, [el('tr', {}, ['Machine', 'Adapter', 'Model', 'Effort', 'Tier', 'Approval'].map((h) => el('th', { text: h })))]),
    el('tbody', {}, (plan.candidates || []).map((c, i) => el('tr', { class: i === 0 ? 'dispatch-first' : '' }, [
      el('td', { text: c.machine }),
      el('td', { text: c.adapter }),
      el('td', { class: 'mono', text: `${c.profile.provider} / ${c.profile.model_slug}` }),
      el('td', { text: c.profile.effort || '–' }),
      el('td', { text: tier(c.profile.expense_tier) }),
      el('td', { text: c.needs_approval ? 'ask' : '' }),
    ]))),
  ]));
  for (const r of plan.reasons || []) card.append(el('div', { class: 'muted', text: r }));
  if (plan.overlaps?.length) card.append(el('div', { class: 'muted', text: `Overlaps: ${plan.overlaps.map((o) => o.task_key || o.agent || '').join(', ')}` }));
  return card;
}

function dispatchForm(project, profiles, act, cb) {
  const taskInput = el('input', { type: 'text', placeholder: `${project}-12`, value: view.task, 'aria-label': 'Task to dispatch', class: 'input' });
  taskInput.addEventListener('input', () => { view.task = taskInput.value.trim().toUpperCase(); });
  const bandSel = el('select', { 'aria-label': 'Band' }, [
    el('option', { value: '', text: 'Band: router picks' }),
    ...[1, 2, 3, 4, 5, 6, 7, 8, 9].map((b) => el('option', { value: String(b), text: `Band ${b}`, selected: view.band === String(b) })),
  ]);
  bandSel.addEventListener('change', () => { view.band = bandSel.value; });
  const seen = new Set();
  const modelOpts = [];
  for (const p of profiles) {
    if (!p.enabled) continue;
    const v = `${p.provider}|${p.model_slug}|${p.effort || ''}`;
    if (seen.has(v)) continue;
    seen.add(v);
    modelOpts.push(el('option', { value: v, text: `B${p.band} ${p.provider} / ${p.model_slug}${p.effort ? ` @ ${p.effort}` : ''} (${tier(p.expense_tier)})`, selected: view.model === v }));
  }
  const modelSel = el('select', { 'aria-label': 'Model' }, [el('option', { value: '', text: 'Model: router picks' }), ...modelOpts]);
  modelSel.addEventListener('change', () => { view.model = modelSel.value; });

  const preview = async () => {
    if (!view.task) return showToast('Enter a task key first.', true);
    try {
      const out = await api.dispatchPlan(project, view.task, target());
      view.plan = out;
      view.planFor = view.task;
      await cb.refresh();
    } catch (err) {
      showToast(err.message, true);
    }
  };
  const start = () => {
    if (!view.task) return showToast('Enter a task key first.', true);
    act(`dispatch ${view.task}`, () => api.dispatchRuns(project, { task: view.task, ...target() }));
  };
  const card = el('div', { class: 'card' }, [
    el('h4', { text: 'Dispatch a task' }),
    el('div', { class: 'team-head' }, [taskInput, bandSel, modelSel, button('Preview', preview), button('Dispatch', start, 'btn btn-xs btn-primary')]),
  ]);
  if (view.plan && view.planFor === view.task) card.append(planCard(view.plan.plan, view.plan.task));
  return card;
}

function settingsCard(project, ds, act) {
  const f = {};
  const num = (name, label, min, max, step = '1') => {
    f[name] = el('input', { type: 'number', min: String(min), max: String(max), step, value: String(ds[name] ?? ''), 'aria-label': label, class: 'input dispatch-num' });
    return el('label', { class: 'team-toggle' }, [label, f[name]]);
  };
  const check = (name, label) => {
    f[name] = el('input', { type: 'checkbox', checked: Boolean(ds[name]) });
    return el('label', { class: 'team-toggle' }, [f[name], label]);
  };
  f.mode = el('select', { 'aria-label': 'Mode' }, ['manual', 'supervised', 'auto'].map((m) => el('option', { value: m, text: m, selected: ds.mode === m })));
  const save = () => {
    const patch = {
      mode: f.mode.value,
      dispatch_paused: f.dispatch_paused.checked,
      allow_training_free_tiers: f.allow_training_free_tiers.checked,
    };
    for (const k of ['soft_parallel_runs', 'max_parallel_runs', 'approve_from_expense', 'max_verify_retries', 'max_escalations', 'max_failovers', 'consult_band', 'review_band_offset', 'start_band_target', 'explore_rate', 'explore_daily_cap']) {
      if (f[k].value !== '') patch[k] = Number(f[k].value);
    }
    if (patch.mode === 'auto' && ds.mode !== 'auto' && !window.confirm('Auto mode starts ready, worker-ready tasks by itself, on free (E0) models only, up to the hard parallel cap, and lets soft-gated (R2) steps go ahead without asking. Turn it on?')) return;
    act('save dispatch settings', () => api.patchDispatchSettings(project, patch));
  };
  return el('div', { class: 'card' }, [
    el('h4', { text: 'Settings' }),
    el('div', { class: 'team-head' }, [el('label', { class: 'team-toggle', title: 'manual: you start every run. supervised: you also confirm soft-gated (R2) steps. auto: ready, worker-ready tasks start by themselves on free models.' }, ['Mode', f.mode]), check('dispatch_paused', 'Paused (no new launches)'),
      check('allow_training_free_tiers', 'Allow models that train on the code they are sent')]),
    el('div', { class: 'team-head' }, [num('soft_parallel_runs', 'Soft parallel cap (R2)', 1, 50), num('max_parallel_runs', 'Hard parallel cap (R3)', 1, 50),
      num('approve_from_expense', 'Approve from tier', 0, 6)]),
    el('div', { class: 'team-head' }, [num('max_verify_retries', 'Verify retries', 0, 10), num('max_escalations', 'Escalations', 0, 5),
      num('max_failovers', 'Failovers', 0, 20), num('consult_band', 'Consult band', 1, 9),
      num('review_band_offset', 'Reviewer bands above the worker', 0, 8)]),
    el('div', { class: 'team-head' }, [num('start_band_target', 'Starting-band target pass rate', 0.05, 1, '0.05'),
      num('explore_rate', 'Explore one band lower (share of first runs)', 0, 0.5, '0.05'),
      num('explore_daily_cap', 'Exploring runs per day', 0, 100),
      el('span', { class: 'muted', text: 'Learned starting bands: ' + (Object.keys(ds.start_bands || {}).length
        ? ['trivial', 'easy', 'medium', 'hard', 'expert'].filter((d) => ds.start_bands[d]).map((d) => `${d} → ${ds.start_bands[d]}`).join(', ')
        : 'none yet (difficulty defaults)') })]),
    el('div', { class: 'team-head' }, [button('Save settings', save, 'btn btn-xs btn-primary'),
      el('span', { class: 'muted', text: ds.default ? 'Defaults (never changed).' : `Saved ${relTime(ds.updated_at)}.` })]),
  ]);
}

function machinesCard(machines) {
  return el('div', { class: 'card' }, [
    el('h4', { text: 'Machines' }),
    machines.length ? null : el('p', { class: 'muted', text: 'No ptm-link machine has reported yet. Install ptm-link on a computer with your agents.' }),
    ...machines.map((m) => {
      let adapters = [];
      try { adapters = (Array.isArray(m.adapters) ? m.adapters : []).filter((a) => a.available).map((a) => a.adapter); } catch { adapters = []; }
      return el('div', { class: 'team-head' }, [
        el('span', { class: `team-dot ${m.dispatch_enabled ? 'busy' : 'stale'}` }),
        el('strong', { text: m.machine }),
        el('span', { class: 'muted', text: [`${m.os || '?'}/${m.arch || '?'}`, `up to ${m.max_concurrency} runs`, adapters.join(', '),
          m.dispatch_enabled ? '' : 'opted out of dispatch', `reported ${relTime(m.updated_at)}`].filter(Boolean).join(' · ') }),
      ]);
    }),
  ]);
}

function modelsCard(models, act) {
  const cooling = (models.health || []).filter((h) => h.state !== 'healthy');
  const card = el('div', { class: 'card' }, [
    el('div', { class: 'team-head' }, [
      el('h4', { text: 'Models' }),
      button(view.showModels ? 'Hide ladder' : `Show ladder (${models.profiles.length})`, () => { view.showModels = !view.showModels; act('', null); }),
    ]),
    ...cooling.map((h) => el('div', { class: 'team-head' }, [
      el('span', { class: 'badge badge-stale', text: h.state.replace(/_/g, ' ') }),
      el('strong', { text: h.provider }),
      el('span', { class: 'muted', text: [h.cooldown_until ? `until ${h.cooldown_until}` : '', h.status_note].filter(Boolean).join(' · ') }),
    ])),
    cooling.length ? null : el('p', { class: 'muted', text: 'No provider is cooling down.' }),
  ]);
  if (view.showModels) {
    card.append(el('div', { class: 'eff-scroll' }, [el('table', { class: 'eff-table' }, [
      el('thead', {}, [el('tr', {}, ['Model', 'Effort', 'Band', 'Tier', 'Scope', ''].map((h) => el('th', { text: h })))]),
      el('tbody', {}, models.profiles.map((p) => el('tr', { class: p.enabled ? '' : 'muted' }, [
        el('td', { class: 'mono', text: `${p.provider} / ${p.model_slug}` }),
        el('td', { text: p.effort || '–' }),
        el('td', { text: String(p.band) }),
        el('td', { text: tier(p.expense_tier) }),
        el('td', { text: p.project_key || 'global' }),
        el('td', {}, [button(p.enabled ? 'Disable' : 'Enable', () => act(`${p.enabled ? 'disable' : 'enable'} ${p.model_slug}`,
          () => api.saveDispatchModel({ ...p, enabled: !p.enabled })))]),
      ]))),
    ])]));
  }
  return card;
}

export async function renderDispatchView(container, state, cb) {
  const project = state.activeProjectKey;
  if (!project) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Choose a project first.' }));
    return;
  }
  const [runs, reqs, ds, machines, models] = await Promise.all([
    api.dispatchRunsList(project),
    api.dispatchRequests(project),
    api.dispatchSettings(project),
    api.dispatchMachines(),
    api.dispatchModels(project),
  ]);
  const act = async (what, fn) => {
    if (!fn) return cb.refresh();
    try {
      await fn();
      await cb.refresh();
    } catch (err) {
      showToast(`${what}: ${err.message}${err.hint ? ` ${err.hint}` : ''}`, true);
    }
    return null;
  };
  const live = runs.filter((r) => !TERMINAL.has(r.state));
  const finished = runs.filter((r) => TERMINAL.has(r.state));
  const needsYou = live.filter((r) => r.state === 'awaiting_approval');
  // PTM-420: a run on a task without verify_cmds waits for the user's review before it merges.
  const inReview = live.filter((r) => r.error_code === 'AWAITING_REVIEW');
  // PTM-428: before that, a reviewer model two bands above the worker looks at the diff.
  const reviewers = live.filter((r) => r.role === 'consult' && r.purpose === 'review');

  container.replaceChildren(
    ds.dispatch_paused ? el('div', { class: 'card' }, [el('strong', { text: 'Dispatch is paused for this project: nothing new launches.' })]) : null,
    needsYou.length ? el('div', { class: 'card' }, [
      el('strong', { text: `${needsYou.length} run(s) wait for your approval. ` }),
      'Resolve the approval decision to launch, or cancel it to drop the run: ',
      ...needsYou.map((r) => button(r.approval_task_key || r.task_key, () => cb.selectTask(r.approval_task_key || r.task_key), 'chip')),
    ]) : null,
    inReview.length ? el('div', { class: 'card' }, [
      el('strong', { text: `${inReview.length} run(s) wait for your review before they merge. ` }),
      'Their tasks have no verify_cmds, so nothing tested the change. Read the diff, then resolve the review decision to merge, or cancel it to stop the run: ',
      ...inReview.map((r) => button(r.approval_task_key || r.task_key, () => cb.selectTask(r.approval_task_key || r.task_key), 'chip')),
    ]) : null,
    reviewers.length ? el('div', { class: 'card' }, [
      el('strong', { text: `${reviewers.length} reviewer run(s) are reading a change before it merges. ` }),
      'An approval merges it, requested changes go back to the worker, and a deferral comes to you as a review decision: ',
      ...reviewers.map((r) => button(`${r.task_key} · ${modelName(r)}`, () => cb.selectTask(r.task_key), 'chip')),
    ]) : null,
    dispatchForm(project, models.profiles, act, cb),
    requestsList(reqs, cb),
    el('h3', { text: `Running now (${live.length})` }),
    runsTable(live, act, cb),
    el('div', { class: 'team-head' }, [
      el('h3', { text: `Finished (${finished.length})` }),
      button(view.showFinished ? 'Hide' : 'Show', () => { view.showFinished = !view.showFinished; act('', null); }),
      button('Cost by model', () => cb.switchTab('dashboard')),
    ]),
    view.showFinished ? runsTable(finished, act, cb) : null,
    settingsCard(project, ds, act),
    machinesCard(machines),
    modelsCard(models, act),
  );
}
