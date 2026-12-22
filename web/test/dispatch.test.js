import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { renderDispatchView } from '../js/dispatch.js';

const run = (id, extra) => ({ id, task_key: `AA-${id}`, state: 'running', execution_mode: 'single_agent', provider: 'claude', model: 'haiku',
  created_at: '2026-12-22T10:00:00Z', updated_at: '2026-12-22T10:00:00Z', ...extra });

async function render(runs, machines = []) {
  const main = document.createElement('div');
  await renderDispatchView(main, { activeProjectKey: 'AA' }, { selectTask() {}, load: {
    dispatchRunsList: async () => runs,
    dispatchRequests: async () => [],
    dispatchSettings: async () => ({ mode: 'manual' }),
    dispatchMachines: async () => machines,
    dispatchModels: async () => ({ profiles: [], health: [] }),
    getNext: async () => ({ ready_agent: [], in_progress: [] }),
  } });
  return main.textContent;
}

test('a run whose change waits for the user links the review decision, not its launch approval', async () => {
  const text = await render([run(1, { state: 'verifying', phase: 'awaiting_review', approval_task_key: 'AA-8', review_task_key: 'AA-9' })]);
  assert.match(text, /1 run\(s\) need your review.*to stop: AA-9/);
  assert.match(text, /decision AA-8.*decision AA-9/);
});

test('a run that a reviewer reads needs nothing from the user yet', async () => {
  assert.doesNotMatch(await render([run(1, { state: 'verifying', phase: 'reviewing' })]), /need your review/);
});

test('only connected machines that take dispatched work count as available', async () => {
  const m = (machine, extra) => ({ machine, os: 'linux', arch: 'arm64', max_concurrency: 2, dispatch_enabled: true, adapters: [], updated_at: '2026-12-22T10:00:00Z', ...extra });
  const text = await render([], [m('here'), m('gone', { disconnected_at: '2026-12-20T10:00:00Z' }), m('out', { dispatch_enabled: false })]);
  assert.match(text, /Machines1 available/);
  assert.match(text, /1 machine\(s\) available/);
  assert.match(text, /gone[^]*offline since/);
  assert.match(await render([], [m('gone', { disconnected_at: '2026-12-20T10:00:00Z' })]), /Machinesnone/);
});
