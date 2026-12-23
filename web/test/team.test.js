import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { landingsList } from '../js/team.js';

test('the team page lists what waits to land and why', () => {
  assert.equal(landingsList({}), null);
  const text = landingsList({ pending_landings: [
    { task: 'A-1', title: 'Epic', branch: 'a-1', machine: 'mac', since: new Date().toISOString(), note: 'ptm-link on mac is not connected' },
    { task: 'A-9', title: 'Other', branch: 'a-9', machine: 'mac', since: new Date().toISOString() },
  ] }).textContent;
  for (const want of ['Waiting to land', 'A-1 Epic: a-1', 'ptm-link on mac is not connected', 'A-9 Other: a-9']) assert.ok(text.includes(want), `${want} in ${text}`);
  assert.ok(!text.includes('undefined'));
});
