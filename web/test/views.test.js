import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { layout } from '../js/graph.js';
import { computeVisibleSet } from '../js/tree.js';
import { renderInboxView } from '../js/inbox.js';
import { renderFeedbackView } from '../js/feedback.js';
import { renderCost } from '../js/dashboard.js';
import { renderNotesView } from '../js/notes.js';

const node = (key, extra = {}, children = []) => ({ key, title: `Title of ${key}`, status: 'todo', owner_role: 'agent', kind: 'task', effective_state: 'ready', children, ...extra });
const filters = (extra = {}) => ({ status: 'open', owner: '', kind: '', difficulty: '', staleOnly: false, readyOnly: false, query: '', ...extra });
const visible = (tree, extra) => [...computeVisibleSet(tree, filters(extra))].sort();

test('the tree shows matching tasks and the parents above them', () => {
  const tree = [
    node('A-1', { status: 'done' }, [node('A-2', { status: 'done' }, [node('A-3')]), node('A-4', { status: 'cancelled' })]),
    node('A-5', { owner_role: 'user', kind: 'decision', difficulty: 'hard', needs_update: true, effective_state: 'blocked_by_deps' }),
    node('A-6', { status: 'blocked', effective_state: 'blocked_external' }),
  ];
  assert.deepEqual(visible(tree), ['A-1', 'A-2', 'A-3', 'A-5', 'A-6']);
  assert.deepEqual(visible(tree, { status: 'all' }).length, 6);
  assert.deepEqual(visible(tree, { status: 'cancelled' }), ['A-1', 'A-4']);
  assert.deepEqual(visible([node('A-7', { status: 'cancelled', review: 'pending' }), ...tree], { status: 'in_review' }), ['A-7']);
  assert.deepEqual(visible([node('A-7', { status: 'cancelled', review: 'pending' }), ...tree], { status: 'cancelled' }), ['A-1', 'A-4']);
  assert.deepEqual(visible(tree, { status: 'blocked' }), ['A-5', 'A-6'], 'waiting on a dependency counts as blocked');
  assert.deepEqual(visible(tree, { readyOnly: true }), ['A-1', 'A-2', 'A-3']);
  for (const only of [{ owner: 'user' }, { kind: 'decision' }, { difficulty: 'hard' }, { staleOnly: true }, { query: 'a-5' }, { query: 'OF A-5' }]) {
    assert.deepEqual(visible(tree, only), ['A-5'], JSON.stringify(only));
  }
});

test('the graph puts every task right of what it waits on, without overlaps', () => {
  const keys = ['A', 'B', 'C', 'D', 'E', 'F'];
  const edges = [['A', 'B'], ['B', 'C'], ['A', 'C'], ['A', 'D'], ['E', 'F']].map(([from, to]) => ({ from, to, type: 'depends_on' }));
  edges.push({ from: 'C', to: 'A', type: 'reference' }, { from: 'A', to: 'elsewhere', type: 'depends_on' });
  const pos = layout(keys.map((key) => ({ key })), edges);
  assert.equal(pos.size, keys.length);
  for (const e of edges.slice(0, 5)) assert.ok(pos.get(e.from).x < pos.get(e.to).x, `${e.from} before ${e.to}`);
  const cols = Object.groupBy(keys, (k) => pos.get(k).x);
  for (const col of Object.values(cols)) {
    const ys = col.map((k) => pos.get(k).y).sort((a, b) => a - b);
    for (let i = 1; i < ys.length; i++) assert.ok(ys[i] - ys[i - 1] >= 75.9, `overlap in ${col}`);
    assert.ok(ys[0] >= 39.9);
  }
});

test('the graph still places tasks that wait on each other', () => {
  const pos = layout([{ key: 'A' }, { key: 'B' }], [{ from: 'A', to: 'B', type: 'parent' }, { from: 'B', to: 'A', type: 'depends_on' }]);
  for (const p of pos.values()) assert.ok(Number.isFinite(p.x) && Number.isFinite(p.y));
});

test('the inbox says which blocked parent a question sits under', async () => {
  const item = (key, extra = {}) => ({ key, title: `Title of ${key}`, kind: 'decision', waiting_tasks: [], ...extra });
  const container = document.createElement('div');
  await renderInboxView(container, { scopeAllProjects: false, activeProjectKey: 'A' }, {
    load: { getUserQueue: async () => [item('A-1', { under_block: { key: 'A-9', reason: 'waiting for the vendor' } }), item('A-2')] },
  });
  const cards = container.childNodes.filter((n) => /Title of/.test(n.textContent));
  assert.equal(cards.length, 2);
  assert.match(cards[0].textContent, /A-9.*blocked.*waiting for the vendor/);
  assert.doesNotMatch(cards[1].textContent, /blocked/);
});

test('the cost panel lists the models without a price and their tokens', () => {
  const rep = { attempts: 0, rows: [], tier_changes: [], note: 'n',
    unpriced_models: [{ provider: 'agy', model: 'mystery-1', input_tokens: 12, output_tokens: 3, cached_tokens: 45, cache_write_tokens: 0 }] };
  const text = renderCost(rep).textContent;
  assert.match(text, /Models without a price/);
  assert.match(text, /agy \/ mystery-1/);
  assert.match(text, /45/);
  assert.doesNotMatch(renderCost({ ...rep, attempts: 1, unpriced_models: undefined }).textContent, /without a price/);
});

test('the feedback page shows what a report says, and offers a review only where there is a task', async () => {
  const report = (id, extra = {}) => ({ id, task: `PTM-${id}`, category: 'docs', severity: 'low', count: 1, summary: `Summary ${id}`, reporter: 'alice', created_at: '2026-12-23T10:00:00Z', ...extra });
  const render = async (reports) => {
    const container = document.createElement('div');
    await renderFeedbackView(container, { projects: [] }, { load: { listFeedback: async () => reports } });
    return container;
  };
  const page = await render([
    report(1),
    report(2, { tool: 'ptm_find', category: 'bug', severity: 'high', count: 3, details: 'On page two.', suggestion: 'Sort it.', context: { calls: ['ptm_find'] } }),
    report(3, { task: undefined }),
  ]);
  const [first, second, , general] = page.childNodes; // the most reported tool comes first
  assert.match(first.textContent, /ptm_find.*3×/);
  for (const want of ['PTM-2', 'bug', 'high', 'Reported 3×', 'Summary 2', 'alice', 'On page two.', 'Sort it.', 'calls']) assert.ok(second.textContent.includes(want), want);
  assert.match(general.textContent, /Summary 1/);
  assert.equal(page.querySelectorAll('input').length, 2, 'the report without a task has no review form');
  assert.match((await render([])).textContent, /Nothing to review/);
});

test('the notes view renders project and global notes with audience, mute, and reset controls', async () => {
  const now = '2026-12-31T10:00:00Z';
  const projNotes = [{ id: 1, project_key: 'AA', title: 'Local gotcha', body: 'Use temp dir', tags: ['test'], updated_at: now }];
  const globalNotes = [
    { id: 2, global: true, builtin_key: 'engineering-craft', customized: true, audience: 'lead', pinned: true, muted: true, title: 'Engineering Craft', body: 'Craft body', updated_at: now },
    { id: 3, global: true, builtin_key: 'worker-craft', customized: false, audience: 'worker', pinned: true, title: 'Worker Craft', body: 'Worker body', updated_at: now },
  ];
  const container = document.createElement('div');
  await renderNotesView(container, { activeProjectKey: 'AA' }, {
    load: { listNotes: async () => projNotes, listGlobalNotes: async () => globalNotes },
    refresh: async () => {},
  });
  const text = container.textContent;
  for (const want of ['Project Notes (AA)', 'Local gotcha', 'Shared Across All Projects', 'Engineering Craft', 'Lead', 'Customized', 'Muted in AA', 'Unmute in AA', 'Reset to default', 'Worker Craft', 'Workers', 'Built-in', 'Mute in AA']) {
    assert.ok(text.includes(want), `missing ${want} in: ${text}`);
  }
  const resetButtons = container.querySelectorAll('button').filter((b) => b.textContent === 'Reset to default');
  assert.equal(resetButtons.length, 1, 'Reset to default appears only on customized or archived built-ins');

  // With no active project, global notes still render cleanly.
  const noProj = document.createElement('div');
  await renderNotesView(noProj, { activeProjectKey: '' }, {
    load: { listNotes: async () => [], listGlobalNotes: async () => globalNotes },
    refresh: async () => {},
  });
  assert.doesNotMatch(noProj.textContent, /Project Notes/);
  assert.match(noProj.textContent, /Shared Across All Projects/);
  assert.match(noProj.textContent, /Engineering Craft/);
  assert.doesNotMatch(noProj.textContent, /Mute in /);
});
