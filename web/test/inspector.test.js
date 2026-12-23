import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { historyList } from '../js/inspector.js';

const event = (action, payload = {}) => ({ action, payload, actor_role: 'agent', actor_name: 'amber', created_at: new Date().toISOString() });

test('the history shows which fields an update changed and what they held', () => {
  const list = historyList([
    event('task_updated', { key: 'A-1', fields: ['description', 'file_refs', 'priority'], previous: { description: 'the old plan', file_refs: ['a.go', 'b.go'] } }),
    event('task_updated', { key: 'A-1', fields: ['title'], previous: { title: '' } }),
    event('task_started', { key: 'A-1' }),
  ]);
  const [update, title, start] = list.childNodes;
  assert.match(update.textContent, /amber.*task updated: description, file refs, priority/);
  const old = update.querySelectorAll('details');
  assert.deepEqual(old.map((d) => d.querySelector('pre').textContent), ['the old plan', 'a.go\nb.go']);
  assert.match(old[0].textContent, /Description before/);
  assert.equal(title.querySelector('pre').textContent, '(empty)');
  assert.match(start.textContent, /task started/);
  assert.equal(start.querySelectorAll('details').length, 0);
});

test('a task without events says so', () => {
  assert.match(historyList([]).textContent, /No activity/);
});
