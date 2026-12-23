import test from 'node:test';
import assert from 'node:assert/strict';
import { formatRoute, parseRoute } from '../js/router.js';

const parse = (url) => {
  const u = new URL(url, 'http://ptm');
  return parseRoute(u.pathname, u.search);
};

test('routes survive a round trip', () => {
  for (const [url, route] of [
    ['/projects/AA/tree', { tab: 'tree', project: 'AA', all: false, task: '' }],
    ['/projects/AA/graph?task=BB-7', { tab: 'graph', project: 'AA', all: false, task: 'BB-7' }],
    ['/projects/AA/inbox', { tab: 'inbox', project: 'AA', all: false, task: '' }],
    ['/inbox?task=AA-1', { tab: 'inbox', project: '', all: true, task: 'AA-1' }],
    ['/dashboard', { tab: 'dashboard', project: '', all: true, task: '' }],
    ['/feedback', { tab: 'feedback', project: '', all: true, task: '' }],
  ]) {
    assert.deepEqual(parse(url), route);
    assert.equal(formatRoute(route), url);
  }
});

test('the project is left out of the address where the view covers all of them', () => {
  assert.equal(formatRoute({ tab: 'dashboard', project: 'AA', all: false, task: '' }), '/dashboard');
  assert.equal(formatRoute({ tab: 'stale', project: 'AA', all: true, task: '' }), '/stale');
  assert.equal(formatRoute({ tab: 'tree', project: '', all: true, task: '' }), '/tree', 'no project exists yet');
});

test('loose addresses are read as meant, and unknown ones are refused', () => {
  assert.deepEqual(parse('/projects/aa/?task=bb-7'), { tab: 'tree', project: 'AA', all: false, task: 'BB-7' });
  assert.equal(parse('/projects/AA/nonsense').tab, 'tree');
  for (const url of ['/', '/nonsense', '/projects', '/projects/AA/tree/more', '/projects/%E0%A4%A/tree']) assert.equal(parse(url), null, url);
});
