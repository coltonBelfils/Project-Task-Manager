import test from 'node:test';
import assert from 'node:assert/strict';
import { mergeScopes, scopeOf } from '../js/live.js';

const on = (tab, extra = {}) => ({ activeTab: tab, activeProjectKey: 'AA', scopeAllProjects: true, selectedTaskKey: '', ...extra });
const all = { projects: true, view: true, task: true };
const none = { projects: false, view: false, task: false };
const api = (action, key) => ({ source: 'api', action, key });

test('a change nobody described refreshes everything', () => {
  assert.deepEqual(scopeOf({ source: 'external', action: 'db_sync' }, on('tree')), all);
  assert.deepEqual(scopeOf({}, on('tree')), all);
  assert.deepEqual(scopeOf(api('something_new', 'AA-1'), on('notes')), all);
});

test('a change to a task refreshes the counts, the task views and an open task', () => {
  for (const tab of ['tree', 'graph', 'dashboard', 'inbox', 'stale', 'dispatch', 'team']) {
    assert.deepEqual(scopeOf(api('task_completed', 'AA-1'), on(tab)), all, tab);
  }
  assert.deepEqual(scopeOf(api('task_completed', 'AA-1'), on('notes')), { projects: true, view: false, task: true });
  assert.deepEqual(scopeOf(api('team_release-task', 'AA'), on('tree')), all);
});

test('a task of another project still counts where links cross projects', () => {
  assert.deepEqual(scopeOf(api('task_completed', 'BB-1'), on('tree')), all);
  assert.equal(scopeOf(api('task_completed', 'BB-1'), on('stale', { scopeAllProjects: false })).view, true);
});

test('a comment touches only its task and the activity list', () => {
  assert.deepEqual(scopeOf(api('comment_added', 'AA-1'), on('tree', { selectedTaskKey: 'AA-1' })), { ...none, task: true });
  assert.deepEqual(scopeOf(api('comment_added', 'AA-1'), on('tree', { selectedTaskKey: 'AA-2' })), none);
  assert.equal(scopeOf(api('comment_added', 'AA-1'), on('dashboard')).view, true);
});

test('notes, team and dispatch changes touch their own page', () => {
  for (const [action, tab] of [['note_added', 'notes'], ['team_send', 'team'], ['dispatch_request', 'dispatch']]) {
    assert.deepEqual(scopeOf(api(action, 'AA'), on(tab)), { ...none, view: true }, action);
    assert.deepEqual(scopeOf(api(action, 'BB'), on(tab)), none, `${action} in another project`);
    assert.deepEqual(scopeOf(api(action, 'AA'), on('tree')), none, `${action} elsewhere`);
  }
  // The review list is made of tasks.
  for (const action of ['task_reviewed', 'task_deleted']) assert.equal(scopeOf(api(action, 'AA-1'), on('feedback')).view, true, action);
  assert.deepEqual(scopeOf(api('model_profile'), on('dispatch')), { ...none, view: true });
  assert.deepEqual(scopeOf(api('note_updated', ''), on('notes')), { ...none, view: true }, 'global note refreshes notes tab');
  assert.deepEqual(scopeOf(api('note_updated', ''), on('tree')), none, 'global note ignores other tabs');
});

test('changes that arrive together are merged', () => {
  assert.deepEqual(mergeScopes(none, { projects: true, view: false, task: false }), { projects: true, view: false, task: false });
  assert.deepEqual(mergeScopes({ projects: true, view: false, task: false }, { projects: false, view: true, task: false }), { projects: true, view: true, task: false });
});
