import { api } from './api.js';
import { askConfirm } from './ask.js';
import { onProjectChange } from './state.js';
import { button as anyButton, fmtDuration, runAction, safeURL, select, tier } from './ui.js';
import { el, relTime, showToast } from './utils.js';

// The dispatch tab (PTM-401, usability pass PTM-502): what is running and what waits on you first,
// then starting a run from a ready task, then the finished runs, settings and capacity, each
// collapsed until wanted. Starting and controlling runs records a request; the ptm MCP server
// carries it out within seconds and the page updates over SSE.

// Kept outside the DOM so live re-renders keep what the user picked, typed and opened.
const view = {
  task: '', band: '', model: '', plan: null, planFor: '', planBusy: false,
  cancelFor: 0, redirectFor: 0,
  open: { finished: false, settings: false, capacity: false, help: false, advanced: false, candidates: false, ladder: false },
};

// A run's plan, picked task and open forms belong to the project they were made in.
onProjectChange(() => {
  pick('');
  Object.assign(view, { band: '', model: '', cancelFor: 0, redirectFor: 0 });
});

let planSeq = 0; // a plan that was asked for before the last pick is dropped

function pick(task) {
  planSeq++;
  Object.assign(view, { task, plan: null, planFor: '', planBusy: false });
}

const button = (text, onClick, cls = 'btn btn-xs', attrs = {}) => anyButton(text, onClick, cls, attrs);

// A <details> whose open state survives re-renders.
function section(key, summary, children, cls = 'card dispatch-section') {
  const d = el('details', { class: cls, open: view.open[key] }, [el('summary', {}, summary), ...children]);
  d.addEventListener('toggle', () => { view.open[key] = d.open; });
  return d;
}

const RISK = {
  R0: { cls: 'badge-neutral', text: 'R0: runs on its own' },
  R1: { cls: 'badge-neutral', text: 'R1: runs on its own' },
  R2: { cls: 'badge-stale', text: 'R2: in supervised mode, you confirm it first' },
  R3: { cls: 'badge-user', text: 'R3: needs your approval' },
};

// Each state in plain words: what is happening, and whether you need to act.
const STATES = {
  launching: ['badge-wip', 'starting', 'Starting the agent on its machine.'],
  running: ['badge-wip', 'running', 'The agent is working on the task.'],
  verifying: ['badge-wip', 'checking', "Running the task's verify commands on the agent's work."],
  merging: ['badge-wip', 'merging', 'The work passed its checks and is being merged.'],
  awaiting_approval: ['badge-user', 'needs approval', 'Waiting for your approval before it starts.'],
  paused_rate_limit: ['badge-stale', 'rate limited', 'The model hit its usage limit. The run continues when the limit resets.'],
  orphaned: ['badge-stale', 'lost contact', 'The machine running it stopped reporting. It resumes if the machine comes back; otherwise cancel or retry it.'],
  resolving_conflict: ['badge-stale', 'merge conflict', 'Its work conflicts with what landed meanwhile, and the agent is resolving it.'],
  escalating: ['badge-stale', 'moving up', 'An attempt failed, so the run is moving to a stronger model.'],
  failing_over: ['badge-stale', 'switching provider', 'The model hit a limit, so the run continues on another provider.'],
  succeeded: ['badge-done', 'succeeded', 'Finished and merged.'],
  failed: ['badge-blocked', 'failed', 'Stopped without finishing. Its committed work stays on the task branch.'],
  cancelled: ['badge-neutral', 'cancelled', 'Cancelled. Its committed work stays on the task branch.'],
};
const BANDS = [1, 2, 3, 4, 5, 6, 7, 8, 9];
const TERMINAL = new Set(['succeeded', 'failed', 'cancelled']);

const MODES = {
  manual: 'You start every run yourself.',
  supervised: 'You start runs, and you also confirm soft-gated (R2) steps.',
  auto: 'Ready, worker-ready tasks start by themselves on free (E0) models, up to the hard parallel cap.',
};

const modelName = (r) => (r.execution_mode === 'script' ? 'script' : [r.provider, r.model].filter(Boolean).join(' / '));
function stateBadge(s) {
  const [cls, text, title] = STATES[s] || ['badge-neutral', s.replace(/_/g, ' '), ''];
  return el('span', { class: `badge ${cls}`, text, title });
}

function riskBadge(level) {
  if (!level) return null;
  const r = RISK[level] || RISK.R0;
  return el('span', { class: `badge ${r.cls}`, text: level, title: r.text });
}

const elapsed = (fromISO, toISO) => fmtDuration((toISO ? Date.parse(toISO) : Date.now()) - Date.parse(fromISO));

// target turns the Advanced band/model pickers into a request payload.
function target() {
  const out = {};
  if (view.band) out.band = Number(view.band);
  if (view.model) {
    const [provider, model, effort] = JSON.parse(view.model);
    Object.assign(out, { provider, model, effort });
  }
  return out;
}

// ---- Top: summary strip and the one card of things that wait on you ----

// available machines are connected and take dispatched work.
const available = (m) => m.dispatch_enabled && !m.disconnected_at;

function summaryStrip(ds, live, needsCount, machines, cooling) {
  const usable = machines.filter(available);
  const pill = (label, value, cls = '', title = '') => el('div', { class: `dispatch-pill ${cls}`, title }, [
    el('span', { class: 'dispatch-pill-label', text: label }), el('strong', { text: value }),
  ]);
  return el('div', { class: 'dispatch-summary' }, [
    pill('Mode', ds.dispatch_paused ? `${ds.mode}, paused` : ds.mode, ds.dispatch_paused ? 'warn' : '',
      ds.dispatch_paused ? 'Paused: nothing new launches until you unpause it in Settings.' : MODES[ds.mode] || ''),
    pill('Active runs', String(live.length)),
    pill('Waiting on you', String(needsCount), needsCount ? 'user' : ''),
    pill('Machines', usable.length ? `${usable.length} available` : 'none', usable.length ? '' : 'warn',
      usable.length ? usable.map((m) => `${m.machine} (reported ${relTime(m.updated_at)})`).join('\n') : 'No connected ptm-link machine accepts dispatched runs. Runs cannot start until one does.'),
    pill('Rate limited', cooling.length ? cooling.map((h) => h.provider).join(', ') : 'none', cooling.length ? 'warn' : '',
      cooling.length ? 'These providers are cooling down; the router skips them until then.' : 'No provider is cooling down.'),
  ]);
}

function needsYouCard(approvals, reviews, failedReqs, cb) {
  if (!approvals.length && !reviews.length && !failedReqs.length) return null;
  const chip = (key) => button(key, () => cb.selectTask(key), 'chip');
  const row = (lead, text, chips) => el('div', { class: 'dispatch-need' }, [el('strong', { text: lead }), ` ${text} `, ...chips]);
  return el('div', { class: 'card dispatch-needs' }, [
    el('h4', { text: 'Waiting on you' }),
    approvals.length ? row(`${approvals.length} run(s) need approval to start.`,
      'Open the approval decision and resolve it to launch, or cancel it to drop the run:',
      approvals.map((r) => chip(r.approval_task_key || r.task_key))) : null,
    reviews.length ? row(`${reviews.length} run(s) need your review before they merge.`,
      'Their tasks have no verify commands, so nothing tested the change. Read the diff, then resolve the review decision to merge or cancel it to stop:',
      reviews.map((r) => chip(r.review_task_key || r.task_key))) : null,
    ...failedReqs.map((q) => row(`A ${q.action} request failed:`, q.error || 'no reason given.', q.task_key ? [chip(q.task_key)] : [])),
  ]);
}

// ---- Start a run ----

function deferHint(plan) {
  switch (plan.defer_code) {
    case 'NO_MACHINE': return 'No machine can run it. Start ptm-link on a computer with your agents (see Machines and models below), or check that it has not opted out of dispatch.';
    case 'MACHINE_OFFLINE': return 'Start ptm-link on one of these computers (or wake it up), then try again.';
    case 'ALL_COOLING': return `Every model that fits is rate limited${plan.resume_at ? ` until ${new Date(plan.resume_at).toLocaleString()}` : ''}. Wait, or pick another band under Advanced.`;
    case 'NO_BAND_CANDIDATES': return `No enabled model is in band ${plan.band}. Pick another band under Advanced, or enable a model in the ladder below.`;
    case 'FILE_OVERLAP': return 'Another run or agent is working in the same files. Start this once that work lands, so the two do not collide.';
    default: return '';
  }
}

function planCard(plan, info) {
  const card = el('div', { class: 'dispatch-plan' });
  if (info) {
    card.append(el('div', { class: 'team-head' }, [
      el('strong', { text: `${info.key}: ${info.title}` }),
      el('span', { class: 'muted', text: [info.status?.replace(/_/g, ' '), info.difficulty].filter(Boolean).join(' · ') }),
    ]));
    if (info.blocked_by?.length) card.append(el('p', { class: 'dispatch-warn', text: `It waits on ${info.blocked_by.join(', ')}, which must finish first.` }));
    if (info.readiness_gaps?.length) {
      card.append(el('p', { class: 'muted', text: `A small model may struggle with it: ${info.readiness_gaps.join('; ')}. Fill these in on the task, or let the router pick a stronger model.` }));
    }
  }
  if (plan.deferred) {
    card.append(el('p', {}, [el('span', { class: 'badge badge-blocked', text: "Can't start now" }), ` ${plan.defer_reason || ''}`]));
    const hint = deferHint(plan);
    if (hint) card.append(el('p', { class: 'muted', text: hint }));
    return card;
  }
  const first = (plan.candidates || [])[0];
  const what = plan.execution_mode === 'script' ? "It runs the task's verify commands as a script" : 'An agent works on it';
  const sentence = first
    ? `${what} on ${first.machine}${plan.execution_mode === 'script' ? '' : `, using ${first.profile.provider} / ${first.profile.model_slug}${first.profile.effort ? ` at ${first.profile.effort} effort` : ''}`}.`
    : `${what}.`;
  card.append(el('p', { class: 'dispatch-sentence', text: sentence }));
  const facts = [];
  if (plan.execution_mode !== 'script') facts.push(`Band ${plan.band} of 9${plan.explored_from ? ` (trying one band below ${plan.explored_from} to learn whether it is enough)` : ''}`);
  if (first && plan.execution_mode !== 'script') facts.push(`cost tier ${tier(first.profile.expense_tier)}${first.profile.expense_tier === 0 ? ' (free)' : ''}`);
  if ((plan.candidates || []).length > 1) facts.push(`${plan.candidates.length - 1} fallback(s) if it hits a limit`);
  if (facts.length) card.append(el('p', { class: 'muted', text: `${facts.join(' · ')}.` }));
  card.append(plan.needs_approval
    ? el('p', {}, [el('span', { class: 'badge badge-user', text: 'Needs your approval' }), ' Starting it files an approval decision; the run launches once you resolve it.'])
    : el('p', { class: 'muted', text: 'It starts right away; you can cancel it at any time.' }));
  for (const r of plan.reasons || []) card.append(el('div', { class: 'muted', text: r }));
  if (plan.overlaps?.length) card.append(el('p', { class: 'dispatch-warn', text: `Works in the same files as ${plan.overlaps.map((o) => o.task_key || o.agent || '').filter(Boolean).join(', ')}.` }));
  if (plan.candidates?.length) {
    card.append(section('candidates', 'All candidates, in the order they are tried', [el('div', { class: 'eff-scroll' }, [el('table', { class: 'eff-table' }, [
      el('thead', {}, [el('tr', {}, ['Machine', 'Runner', 'Model', 'Effort', 'Cost tier', 'Approval'].map((h) => el('th', { text: h })))]),
      el('tbody', {}, plan.candidates.map((c, i) => el('tr', { class: i === 0 ? 'dispatch-first' : '' }, [
        el('td', { text: c.machine }),
        el('td', { text: c.adapter }),
        el('td', { class: 'mono', text: c.profile ? `${c.profile.provider} / ${c.profile.model_slug}` : '–' }),
        el('td', { text: c.profile?.effort || '–' }),
        el('td', { text: tier(c.profile?.expense_tier) }),
        el('td', { text: c.needs_approval ? 'you approve' : '' }),
      ]))),
    ])])], 'dispatch-sub'));
  }
  return card;
}

function startCard(project, profiles, ready, act, cb) {
  const listId = 'dispatch-ready-tasks';
  const taskInput = el('input', {
    type: 'text', list: listId, placeholder: ready.length ? 'Type a task key or pick a ready task' : `${project}-12`,
    value: view.task, 'aria-label': 'Task to dispatch', class: 'input dispatch-task', dataset: { draft: `dispatch-task:${project}` }, autocomplete: 'off',
  });
  const datalist = el('datalist', { id: listId }, ready.map((t) => el('option', {
    value: t.key, label: `${t.title}${t.worker_ready ? '' : ' (needs more detail for a small model)'}`,
  })));

  const preview = async () => {
    const asked = ++planSeq;
    view.planBusy = true;
    try {
      const plan = await api.dispatchPlan(project, view.task, target());
      if (asked !== planSeq) return; // another task, band, model or project was picked meanwhile
      Object.assign(view, { plan, planFor: view.task });
    } catch (err) {
      if (asked !== planSeq) return;
      view.plan = null;
      showToast(err.message, true);
    }
    view.planBusy = false;
    await cb.redraw();
  };
  const choose = () => {
    const v = taskInput.value.trim().toUpperCase();
    if (v === view.task && (view.planFor === v || view.planBusy)) return;
    pick(v);
    // The choice is saved now, so a re-render shows it rather than what was typed.
    taskInput.defaultValue = v;
    taskInput.value = v;
    if (v) preview();
    else cb.redraw();
  };
  taskInput.addEventListener('input', () => {
    const v = taskInput.value.trim().toUpperCase();
    // Picking from the list fills the whole key at once: preview it straight away.
    if (ready.some((t) => t.key === v)) choose();
  });
  taskInput.addEventListener('change', choose);
  taskInput.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); choose(); } });

  const override = (name) => (v) => {
    view[name] = v;
    if (view.task) preview();
  };
  const bandSel = select([['', 'Router picks the band'],
    ...BANDS.map((b) => [String(b), `Band ${b}${b === 1 ? ' (cheapest)' : b === 9 ? ' (strongest)' : ''}`])], view.band, override('band'), { 'aria-label': 'Band' });
  const modelOpts = new Map();
  for (const p of profiles) {
    if (!p.enabled) continue;
    const v = JSON.stringify([p.provider, p.model_slug, p.effort || '']); // see target()
    if (!modelOpts.has(v)) modelOpts.set(v, `${p.provider} / ${p.model_slug}${p.effort ? ` @ ${p.effort}` : ''} (band ${p.band}, ${tier(p.expense_tier)})`);
  }
  const modelSel = select([['', 'Router picks the model'], ...modelOpts], view.model, override('model'), { 'aria-label': 'Model' });

  const plan = view.plan && view.planFor === view.task ? view.plan : null;
  const canStart = plan && !plan.plan.deferred;
  const start = () => act(`dispatch ${view.task}`, async () => {
    await api.dispatchRuns(project, { task: view.task, ...target() });
    showToast(plan?.plan.needs_approval ? `Approval requested for ${view.task}.` : `Starting ${view.task}.`);
    pick('');
  });
  const overridden = Boolean(view.band || view.model);

  return el('div', { class: 'card dispatch-start' }, [
    el('h4', { text: 'Start a run' }),
    el('p', { class: 'muted', text: 'Pick a task and ptm shows which model and machine would take it. Nothing starts until you press Start.' }),
    el('div', { class: 'team-head' }, [
      taskInput, datalist,
      canStart ? button(plan.plan.needs_approval ? 'Ask for approval' : 'Start', start, 'btn btn-xs btn-primary') : null,
      view.planBusy ? el('span', { class: 'muted', text: 'Planning…' }) : null,
      view.task && !view.planBusy ? button('Clear', () => { pick(''); cb.redraw(); }) : null,
    ]),
    section('advanced', overridden ? 'Advanced (overridden)' : 'Advanced: choose the band or model yourself', [
      el('div', { class: 'team-head' }, [bandSel, modelSel]),
      el('p', { class: 'muted', text: 'Leave both on the router unless you know better: it starts from what has worked for tasks of this difficulty and climbs to stronger models when a run fails.' }),
    ], 'dispatch-sub'),
    plan ? planCard(plan.plan, plan.task) : null,
  ]);
}

// ---- Runs ----

function runControls(r, act, cb) {
  const show = (form) => {
    Object.assign(view, form);
    cb.redraw();
  };
  const live = !TERMINAL.has(r.state);
  if (view.cancelFor === r.id) {
    const reason = el('input', { type: 'text', class: 'input', placeholder: 'Reason (optional)', 'aria-label': 'Cancel reason', dataset: { draft: `cancel-reason:${r.id}` } });
    return el('div', { class: 'dispatch-inline' }, [
      el('span', { text: `Cancel this run? Its committed work stays on ${r.task_branch || 'the task branch'}.` }), reason,
      button('Cancel run', () => act(`cancel run ${r.id}`, async () => {
        await api.dispatchRunAction(r.id, 'cancel', { reason: reason.value });
        view.cancelFor = 0;
      }), 'btn btn-xs btn-danger'),
      button('Keep running', () => show({ cancelFor: 0 })),
    ]);
  }
  if (view.redirectFor === r.id) {
    const sel = select(BANDS.filter((b) => b !== r.band).map((b) => [String(b), `Band ${b}${b > r.band ? ' (stronger)' : ' (cheaper)'}`]),
      String(r.band < 9 ? r.band + 1 : 8), null, { 'aria-label': 'New band', dataset: { draft: `new-band:${r.id}` } });
    return el('div', { class: 'dispatch-inline' }, [
      el('span', { text: `Move to another model band (now ${r.band}). It continues in the same worktree.` }), sel,
      button('Move', () => act(`redirect run ${r.id}`, async () => {
        await api.dispatchRunAction(r.id, 'redirect', { band: Number(sel.value) });
        view.redirectFor = 0;
      }), 'btn btn-xs btn-primary'),
      button('Back', () => show({ redirectFor: 0 })),
    ]);
  }
  const out = [];
  if (live) {
    if (r.role !== 'consult' && r.execution_mode !== 'script') {
      out.push(button('Change model', () => show({ redirectFor: r.id, cancelFor: 0 }), 'btn btn-xs', { title: 'Move the run to a stronger or cheaper band' }));
    }
    out.push(button('Cancel', () => show({ cancelFor: r.id, redirectFor: 0 })));
  } else if (r.state === 'failed' || r.state === 'cancelled') {
    out.push(button('Retry', () => act(`retry run ${r.id}`, () => api.dispatchRunAction(r.id, 'retry', {}))));
  }
  return out.length ? el('div', { class: 'team-head' }, out) : null;
}

function runCard(r, titles, act, cb) {
  const url = safeURL(r.thread_url);
  const isReview = r.role === 'consult' && r.purpose === 'review';
  const role = isReview ? 'Reviewer' : r.role === 'consult' ? 'Diagnosing a failure' : '';
  const where = [r.execution_mode === 'script' ? 'script' : `${modelName(r)}${r.effort ? ` @ ${r.effort}` : ''}`,
    r.execution_mode === 'script' ? '' : `band ${r.band}`, r.machine ? `on ${r.machine}` : ''].filter(Boolean).join(' · ');
  const [, , meaning] = STATES[r.state] || [];
  const facts = [
    r.state === 'awaiting_approval' ? `waiting since ${relTime(r.created_at)}`
      : r.started_at ? `running ${elapsed(r.started_at)}` : `queued ${relTime(r.created_at)}`,
    r.verify_attempts ? `${r.verify_attempts} verify attempt(s)` : '',
    r.attempt_num > 1 ? `attempt ${r.attempt_num}` : '',
    r.task_branch ? `branch ${r.task_branch}` : '',
    `updated ${relTime(r.updated_at)}`,
  ].filter(Boolean);
  return el('div', { class: `card dispatch-run${r.state === 'awaiting_approval' ? ' needs' : ''}` }, [
    el('div', { class: 'team-head' }, [
      button(r.task_key, () => cb.selectTask(r.task_key), 'chip'),
      el('strong', { class: 'dispatch-run-title', text: titles.get(r.task_key) || '' }),
      stateBadge(r.state), riskBadge(r.risk_level),
      role ? el('span', { class: 'badge badge-agent', text: role }) : null,
      r.meta?.read_only ? el('span', { class: 'badge badge-neutral', text: 'read-only', title: 'Read-only run: verifies or reviews without editing or merging.' }) : null,
      r.requested_by_agent ? el('span', { class: 'badge badge-agent', text: `spawned by ${r.requested_by_agent}`, title: `Dispatched by agent ${r.requested_by_agent}.` }) : null,
      el('span', { class: 'muted dispatch-run-id', text: `run ${r.id}` }),
    ]),
    el('div', { class: 'muted', text: where }),
    meaning ? el('div', { text: meaning }) : null,
    r.status_note || r.summary ? el('div', { class: 'dispatch-note', text: r.status_note || r.summary }) : null,
    el('div', { class: 'team-head muted' }, [facts.join(' · '), url ? el('a', { href: url, target: '_blank', rel: 'noopener', text: 'Open thread' }) : null,
      ...[r.approval_task_key, r.review_task_key].filter(Boolean).map((key) => button(`decision ${key}`, () => cb.selectTask(key), 'chip'))]),
    runControls(r, act, cb),
  ]);
}

function finishedTable(runs, titles, act, cb) {
  const rows = runs.slice(0, 30);
  return el('div', { class: 'eff-scroll' }, [el('table', { class: 'eff-table dispatch-table' }, [
    el('thead', {}, [el('tr', {}, ['Task', 'Result', 'Model', 'Took', 'Finished', 'Summary', ''].map((h) => el('th', { text: h })))]),
    el('tbody', {}, rows.map((r) => el('tr', {}, [
      el('td', {}, [button(r.task_key, () => cb.selectTask(r.task_key), 'chip'), ' ', el('span', { class: 'muted', text: titles.get(r.task_key) || '' })]),
      el('td', {}, [
        stateBadge(r.state),
        r.meta?.read_only ? ' ' : null,
        r.meta?.read_only ? el('span', { class: 'badge badge-neutral', text: 'read-only', title: 'Read-only run: verifies or reviews without editing or merging.' }) : null,
        r.requested_by_agent ? ' ' : null,
        r.requested_by_agent ? el('span', { class: 'badge badge-agent', text: `spawned by ${r.requested_by_agent}`, title: `Dispatched by agent ${r.requested_by_agent}.` }) : null,
      ]),
      el('td', { class: 'mono', text: modelName(r) }),
      el('td', { text: r.started_at ? elapsed(r.started_at, r.finished_at || r.updated_at) : '–' }),
      el('td', { text: relTime(r.finished_at || r.updated_at) }),
      el('td', { class: 'dispatch-note', text: r.summary || r.status_note || '', title: r.summary || r.status_note || '' }),
      el('td', {}, [runControls(r, act, cb)]),
    ]))),
  ])]);
}

function pendingRequests(reqs) {
  const shown = reqs.filter((q) => q.state === 'pending' || q.state === 'working').slice(0, 10);
  if (!shown.length) return null;
  return el('div', { class: 'card dispatch-requests' }, [
    el('div', { class: 'muted', text: 'Being carried out by the ptm server (usually within a few seconds):' }),
    ...shown.map((q) => el('div', { class: 'team-head' }, [
      el('span', { class: 'badge badge-wip', text: q.state === 'pending' ? 'queued' : 'working' }),
      el('strong', { text: q.action }),
      q.task_key ? el('span', { class: 'mono', text: q.task_key }) : null,
      q.run_id ? el('span', { class: 'muted', text: `run ${q.run_id}` }) : null,
      el('span', { class: 'muted', text: relTime(q.updated_at) }),
    ])),
  ]);
}

// ---- Settings, capacity, help ----

function settingsSection(project, ds, act) {
  const f = {};
  const draft = (name) => ({ draft: `dispatch-${name}:${project}` }); // a live update keeps unsaved changes
  const num = (name, label, hint, min, max, step = '1') => {
    f[name] = el('input', { type: 'number', min: String(min), max: String(max), step, value: String(ds[name] ?? ''), 'aria-label': label, class: 'input dispatch-num', dataset: draft(name) });
    return el('label', { class: 'dispatch-field' }, [el('span', { class: 'dispatch-field-label', text: label }), f[name], el('span', { class: 'muted', text: hint })]);
  };
  const check = (name, label, hint) => {
    f[name] = el('input', { type: 'checkbox', checked: Boolean(ds[name]), dataset: draft(name) });
    return el('label', { class: 'dispatch-check' }, [f[name], el('span', {}, [el('strong', { text: label }), el('span', { class: 'muted', text: ` ${hint}` })])]);
  };
  const modeRadios = Object.entries(MODES).map(([m, hint]) => {
    const input = el('input', { type: 'radio', name: 'dispatch-mode', value: m, checked: ds.mode === m, dataset: draft(`mode-${m}`) });
    return el('label', { class: 'dispatch-check' }, [input, el('span', {}, [el('strong', { text: m }), el('span', { class: 'muted', text: ` ${hint}` })])]);
  });
  const group = (title, children) => el('fieldset', { class: 'dispatch-group' }, [el('legend', { text: title }), ...children]);
  const save = async () => {
    const mode = modeRadios.map((l) => l.querySelector('input')).find((i) => i.checked)?.value || ds.mode;
    const patch = { mode, dispatch_paused: f.dispatch_paused.checked, allow_training_free_tiers: f.allow_training_free_tiers.checked };
    for (const k of ['soft_parallel_runs', 'max_parallel_runs', 'approve_from_expense', 'agent_approve_from_expense', 'agent_max_active_runs', 'agent_max_spawns_per_hour', 'agent_max_pending_approvals', 'max_verify_retries', 'max_escalations', 'max_failovers', 'consult_band', 'review_band_offset', 'start_band_target', 'explore_rate', 'explore_daily_cap']) {
      if (f[k].value !== '') patch[k] = Number(f[k].value);
    }
    if (patch.mode === 'auto' && ds.mode !== 'auto' && !await askConfirm({
      title: 'Turn on auto mode?',
      message: 'It starts ready, worker-ready tasks by itself, on free (E0) models only, up to the hard parallel cap, and lets soft-gated (R2) steps go ahead without asking.',
      ok: 'Turn it on',
    })) return;
    act('save dispatch settings', async () => {
      await api.patchDispatchSettings(project, patch);
      showToast('Dispatch settings saved.');
    });
  };
  const learned = Object.keys(ds.start_bands || {}).length
    ? ['trivial', 'easy', 'medium', 'hard', 'expert'].filter((d) => ds.start_bands[d]).map((d) => `${d} → band ${ds.start_bands[d]}`).join(', ')
    : 'none yet, so each difficulty uses its default band';
  return section('settings', [el('strong', { text: 'Settings' }), el('span', { class: 'muted', text: ` ${ds.mode}${ds.dispatch_paused ? ', paused' : ''} · ${ds.default ? 'defaults' : `saved ${relTime(ds.updated_at)}`}` })], [
    group('How runs start', [...modeRadios,
      check('dispatch_paused', 'Pause dispatch', 'Nothing new launches; running runs carry on.'),
      check('allow_training_free_tiers', 'Allow models that train on what they are sent', 'Some free tiers keep your code for training. Off keeps them out of the plan.')]),
    group('Limits and approval', [
      num('soft_parallel_runs', 'Soft parallel cap', 'Above this many runs at once, a new run counts as R2 (supervised mode asks you).', 1, 50),
      num('max_parallel_runs', 'Hard parallel cap', 'Above this many, a new run is R3 and always needs your approval.', 1, 50),
      num('approve_from_expense', 'Approve from cost tier', 'Runs on models at this tier or dearer (E0 free … E5) need your approval.', 0, 6)]),
    group('Agent-spawned runs', [
      num('agent_approve_from_expense', 'Agent approve from cost tier', 'Agent-spawned runs at this tier or dearer need your approval (0 asks even for E0, 6 defers to the project line).', 0, 6),
      num('agent_max_active_runs', 'Agent max active runs', 'Concurrent active runs one agent may hold at once (0 disables agent spawning).', 0, 100),
      num('agent_max_spawns_per_hour', 'Agent max spawns per hour', 'Maximum agent-spawned runs per project per hour (0 disables agent spawning).', 0, 1000),
      num('agent_max_pending_approvals', 'Agent max pending approvals', 'Maximum runs waiting for your approval per project before agents pause spawning.', 0, 50)]),
    group('When a run fails', [
      num('max_verify_retries', 'Verify retries', 'How often the agent may fix its work after the verify commands fail.', 0, 10),
      num('max_escalations', 'Escalations', 'How many times a failing run may move to a stronger band.', 0, 5),
      num('max_failovers', 'Failovers', 'How many times a rate-limited run may switch provider.', 0, 20),
      num('consult_band', 'Diagnosis band', 'The band of the model that diagnoses a failure before a retry.', 1, 9)]),
    group('Review and learning', [
      num('review_band_offset', 'Reviewer bands above the worker', 'A reviewer this many bands stronger reads the diff before it merges.', 0, 8),
      num('start_band_target', 'Starting-band pass rate', 'The share of first runs a band must pass to become the starting band for a difficulty.', 0.05, 1, '0.05'),
      num('explore_rate', 'Explore rate', 'The share of first runs tried one band lower, to learn whether a cheaper model is enough.', 0, 0.5, '0.05'),
      num('explore_daily_cap', 'Exploring runs per day', 'At most this many exploring runs a day.', 0, 100),
      el('p', { class: 'muted', text: `Learned starting bands: ${learned}.` })]),
    el('div', { class: 'team-head' }, [button('Save settings', save, 'btn btn-xs btn-primary')]),
  ]);
}

function machineHarnesses(m) {
  return Array.isArray(m.harnesses)
    ? m.harnesses.filter((h) => h.installed && h.status !== 'inherited' && h.status !== 'not_installed')
    : [];
}

const harnessNeedsSetup = (h) => h.status !== 'ok' || (h.detail || '').includes('out of sync');

function capacitySection(machines, models, act) {
  const usable = machines.filter(available).length;
  const enabled = models.profiles.filter((p) => p.enabled).length;
  let harnessIssues = 0;
  const machineRows = machines.map((m) => {
    let adapters = [];
    try { adapters = (Array.isArray(m.adapters) ? m.adapters : []).filter((a) => a.available).map((a) => a.adapter); } catch { adapters = []; }
    const harnesses = machineHarnesses(m);
    const bad = harnesses.filter(harnessNeedsSetup);
    harnessIssues += bad.length;
    return el('div', { class: 'dispatch-machine' }, [
      el('div', { class: 'team-head' }, [
        el('span', { class: `team-dot ${available(m) ? 'busy' : 'stale'}` }),
        el('strong', { text: m.machine }),
        el('span', { class: 'muted', text: [`${m.os || '?'}/${m.arch || '?'}`, `up to ${m.max_concurrency} runs`, adapters.length ? `runs ${adapters.join(', ')}` : '',
          m.dispatch_enabled ? '' : 'opted out of dispatch', m.disconnected_at ? `offline since ${relTime(m.disconnected_at)}` : '', `reported ${relTime(m.updated_at)}`].filter(Boolean).join(' · ') }),
      ]),
      harnesses.length ? el('div', { class: 'dispatch-harnesses' }, [
        ...harnesses.map((h) => {
          const warn = harnessNeedsSetup(h);
          const label = warn ? `${h.name}: ${h.status === 'ok' ? 'profile out of sync' : h.status.replace(/_/g, ' ')}` : `${h.name}: ok`;
          return el('span', { class: `badge ${warn ? 'badge-stale' : 'badge-neutral'}`, title: h.detail || h.config || '', text: label });
        }),
        bad.length ? el('span', { class: 'muted', text: `Run ptm-link doctor --fix on ${m.machine}` }) : null,
      ]) : null,
    ]);
  });
  const cooling = (models.health || []).filter((h) => h.state !== 'healthy');
  const issueNote = harnessIssues ? ` · ${harnessIssues} harness${harnessIssues === 1 ? ' needs' : 'es need'} MCP setup` : '';
  return section('capacity', [el('strong', { text: 'Machines and models' }), el('span', { class: 'muted', text: ` ${usable} machine(s) available · ${enabled} model(s) enabled${cooling.length ? ` · ${cooling.length} rate limited` : ''}${issueNote}` })], [
    el('h4', { text: 'Machines' }),
    machines.length ? null : el('p', { class: 'muted', text: 'No ptm-link machine has reported yet. Install ptm-link on a computer with your agents; runs start there.' }),
    ...machineRows,
    el('h4', { text: 'Rate limits' }),
    cooling.length ? null : el('p', { class: 'muted', text: 'No provider is cooling down.' }),
    ...cooling.map((h) => el('div', { class: 'team-head' }, [
      el('span', { class: 'badge badge-stale', text: h.state.replace(/_/g, ' ') }),
      el('strong', { text: h.provider }),
      el('span', { class: 'muted', text: [h.cooldown_until ? `until ${new Date(h.cooldown_until).toLocaleString()}` : '', h.status_note].filter(Boolean).join(' · ') }),
    ])),
    section('ladder', `Model ladder (${models.profiles.length})`, [
      el('p', { class: 'muted', text: 'Every model the router may pick, by band. Disable one to keep it out of plans.' }),
      el('div', { class: 'eff-scroll' }, [el('table', { class: 'eff-table' }, [
        el('thead', {}, [el('tr', {}, ['Model', 'Effort', 'Band', 'Cost tier', 'Scope', ''].map((h) => el('th', { text: h })))]),
        el('tbody', {}, [...models.profiles].sort((a, b) => a.band - b.band).map((p) => el('tr', { class: p.enabled ? '' : 'muted' }, [
          el('td', { class: 'mono', text: `${p.provider} / ${p.model_slug}` }),
          el('td', { text: p.effort || '–' }),
          el('td', { text: String(p.band) }),
          el('td', { text: tier(p.expense_tier) }),
          el('td', { text: p.project_key || 'all projects' }),
          el('td', {}, [button(p.enabled ? 'Disable' : 'Enable', () => act(`${p.enabled ? 'disable' : 'enable'} ${p.model_slug}`,
            () => api.saveDispatchModel({ ...p, enabled: !p.enabled })))]),
        ]))),
      ])]),
    ], 'dispatch-sub'),
  ]);
}

function helpSection() {
  const item = (term, text) => el('div', { class: 'dispatch-term' }, [el('strong', { text: term }), el('span', { text: ` ${text}` })]);
  return section('help', el('strong', { text: 'How dispatch works' }), [
    el('p', { text: 'Dispatch hands a ready task to an AI agent on one of your machines running ptm-link. The agent works in its own git worktree; when it finishes, the task\'s verify commands check the work, a reviewer may read the diff, and it merges. Failures get diagnosed and retried, on a stronger model if needed.' }),
    item('Band 1–9:', 'how capable (and usually how costly) a model is. 1 is the cheapest useful model, 9 the strongest. The router starts at the band that has worked for tasks of that difficulty.'),
    item('Cost tier E0–E5:', 'what a model costs to use. E0 is free; runs at or above the approval tier in Settings wait for you.'),
    item('Risk R0–R3:', 'how much a step can go wrong. R0 and R1 run on their own, R2 asks you in supervised mode, R3 always asks.'),
    item('Worker-ready:', 'the task has enough detail (description, acceptance criteria, files) for a small model to do it.'),
    item('Modes:', 'manual (you start every run), supervised (you also confirm R2 steps), auto (ready tasks start by themselves on free models).'),
  ]);
}

export async function renderDispatchView(container, state, cb) {
  const project = state.activeProjectKey;
  if (!project) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Choose a project first.' }));
    return;
  }
  const [runs, reqs, ds, machines, models, next] = await Promise.all([
    cb.load.dispatchRunsList(project),
    cb.load.dispatchRequests(project),
    cb.load.dispatchSettings(project),
    cb.load.dispatchMachines(),
    cb.load.dispatchModels(project),
    cb.load.getNext(project, 100).catch(() => null),
  ]);
  const act = (what, fn) => runAction(cb, fn, what);
  const ready = (next?.ready_agent || []).filter((t) => t.kind !== 'epic');
  const titles = new Map([...ready, ...(next?.in_progress || [])].map((t) => [t.key, t.title]));
  const live = runs.filter((r) => !TERMINAL.has(r.state));
  const finished = runs.filter((r) => TERMINAL.has(r.state));
  const approvals = live.filter((r) => r.state === 'awaiting_approval');
  // PTM-420: a run on a task without verify_cmds waits for the user's review before it merges.
  const reviews = live.filter((r) => r.phase === 'awaiting_review');
  const failedReqs = reqs.filter((q) => q.state === 'failed').slice(0, 5);
  const cooling = (models.health || []).filter((h) => h.state !== 'healthy');
  // Runs that need the user first, then the rest by most recent activity.
  live.sort((a, b) => (b.state === 'awaiting_approval') - (a.state === 'awaiting_approval') || b.updated_at.localeCompare(a.updated_at));

  // replaceChildren would print a null as the text "null".
  container.replaceChildren(...[
    summaryStrip(ds, live, approvals.length + reviews.length, machines, cooling),
    needsYouCard(approvals, reviews, failedReqs, cb),
    el('h3', { class: 'dispatch-h', text: `Active runs (${live.length})` }),
    live.length ? el('div', { class: 'dispatch-runs' }, live.map((r) => runCard(r, titles, act, cb)))
      : el('p', { class: 'muted', text: 'Nothing is running. Start a run below.' }),
    pendingRequests(reqs),
    startCard(project, models.profiles, ready, act, cb),
    section('finished', [el('strong', { text: `Finished (${finished.length})` }), finished.length > 30 ? el('span', { class: 'muted', text: ' · latest 30' }) : null,
      ' ', button('Cost by model', (e) => { e.preventDefault(); cb.switchTab('dashboard'); })],
    [finished.length ? finishedTable(finished, titles, act, cb) : el('p', { class: 'muted', text: 'No finished runs yet.' })]),
    settingsSection(project, ds, act),
    capacitySection(machines, models, act),
    helpSection(),
  ].filter(Boolean));
}
