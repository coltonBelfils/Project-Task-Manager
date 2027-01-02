import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { renderDispatchView } from '../js/dispatch.js';

const run = (id, extra) => ({ id, task_key: `AA-${id}`, state: 'running', execution_mode: 'single_agent', provider: 'claude', model: 'haiku',
  created_at: '2026-12-22T10:00:00Z', updated_at: '2026-12-22T10:00:00Z', ...extra });

async function render(runs, machines = [], settings = { mode: 'manual' }) {
  const main = document.createElement('div');
  await renderDispatchView(main, { activeProjectKey: 'AA' }, { selectTask() {}, load: {
    dispatchRunsList: async () => runs,
    dispatchRequests: async () => [],
    dispatchSettings: async () => settings,
    dispatchMachines: async () => machines,
    dispatchModels: async () => ({ profiles: [], health: [] }),
    getNext: async () => ({ ready_agent: [], in_progress: [] }),
  } });
  return main;
}

test('a run whose change waits for the user links the review decision, not its launch approval', async () => {
  const text = (await render([run(1, { state: 'verifying', phase: 'awaiting_review', approval_task_key: 'AA-8', review_task_key: 'AA-9' })])).textContent;
  assert.match(text, /1 run\(s\) need your review.*to stop: AA-9/);
  assert.match(text, /decision AA-8.*decision AA-9/);
});

test('a run that a reviewer reads needs nothing from the user yet', async () => {
  assert.doesNotMatch((await render([run(1, { state: 'verifying', phase: 'reviewing' })])).textContent, /need your review/);
});

test('only connected machines that take dispatched work count as available', async () => {
  const m = (machine, extra) => ({ machine, os: 'linux', arch: 'arm64', max_concurrency: 2, dispatch_enabled: true, adapters: [], updated_at: '2026-12-22T10:00:00Z', ...extra });
  const text = (await render([], [m('here'), m('gone', { disconnected_at: '2026-12-20T10:00:00Z' }), m('out', { dispatch_enabled: false })])).textContent;
  assert.match(text, /Machines1 available/);
  assert.match(text, /1 machine\(s\) available/);
  assert.match(text, /gone[^]*offline since/);
  assert.match((await render([], [m('gone', { disconnected_at: '2026-12-20T10:00:00Z' })])).textContent, /Machinesnone/);
});

test('active and finished runs show spawned-by and read-only badges only when set', async () => {
  const main = await render([
    run(1, { state: 'running', requested_by_agent: 'ivory', meta: { read_only: true } }),
    run(2, { state: 'running' }),
    run(3, { state: 'succeeded', requested_by_agent: 'cedar', meta: { read_only: true } }),
    run(4, { state: 'succeeded' }),
  ]);
  const text = main.textContent;
  assert.equal((text.match(/spawned by ivory/g) || []).length, 1);
  assert.equal((text.match(/spawned by cedar/g) || []).length, 1);
  assert.equal((text.match(/read-only/g) || []).length, 2);
  assert.equal(main.querySelectorAll('[style]').length, 0);
});

test('settings section exposes all four agent dispatch limit inputs without inline styles', async () => {
  const main = await render([], [], {
    mode: 'manual',
    agent_approve_from_expense: 3,
    agent_max_active_runs: 2,
    agent_max_spawns_per_hour: 7,
    agent_max_pending_approvals: 4,
  });
  const byDraft = new Map(main.querySelectorAll('input').map((el) => [el.getAttribute('data-draft'), el.value]));
  assert.equal(byDraft.get('dispatch-agent_approve_from_expense:AA'), '3');
  assert.equal(byDraft.get('dispatch-agent_max_active_runs:AA'), '2');
  assert.equal(byDraft.get('dispatch-agent_max_spawns_per_hour:AA'), '7');
  assert.equal(byDraft.get('dispatch-agent_max_pending_approvals:AA'), '4');
  assert.match(main.textContent, /Agent-spawned runs/);
  assert.equal(main.querySelectorAll('[style]').length, 0);
});

test('capacity section flags unconfigured machine harnesses without inline styles', async () => {
  const machines = [{
    machine: 'MacBookAir',
    os: 'darwin',
    arch: 'arm64',
    max_concurrency: 4,
    dispatch_enabled: true,
    adapters: [],
    harnesses: [
      { harness: 'antigravity', name: 'Antigravity', installed: true, status: 'ok' },
      { harness: 'claude', name: 'Claude Code', installed: true, status: 'missing' },
      { harness: 'codex', name: 'Codex', installed: false, status: 'not_installed' },
      { harness: 't3', name: 'T3 Code', installed: true, status: 'inherited' },
    ],
    updated_at: '2026-12-22T10:00:00Z',
  }];
  const main = await render([], machines);
  const text = main.textContent;
  assert.match(text, /1 harness needs MCP setup/);
  assert.match(text, /Antigravity: ok/);
  assert.match(text, /Claude Code: missing/);
  assert.match(text, /Run ptm-link doctor --fix on MacBookAir/);
  assert.doesNotMatch(text, /Codex/);
  assert.doesNotMatch(text, /T3 Code/);
  assert.equal(main.querySelectorAll('[style]').length, 0);
});
