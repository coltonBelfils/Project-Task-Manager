import './dom.js';
import test from 'node:test';
import assert from 'node:assert/strict';
import { clearDraft, isDirty, isSwapping, swapKeepingDrafts } from '../js/drafts.js';
import { el } from '../js/utils.js';

const input = (id, value = '', attrs = {}) => el('input', { value, dataset: { draft: id }, ...attrs });
const select = (id, saved) => el('select', { dataset: { draft: id } }, ['new', 'done', 'planned'].map((v) => el('option', { value: v, selected: v === saved })));
const box = (id, checked) => el('input', { type: 'checkbox', checked, dataset: { draft: id } });

function page(...fields) {
  const root = el('div', {}, fields);
  document.replaceChildren(root);
  document.activeElement = null;
  return root;
}

test('unsaved text, focus and caret survive a re-render', () => {
  const root = page(input('a', 'saved'), input('b', 'old'));
  const [a] = root.childNodes;
  Object.assign(a, { value: 'typed', selectionStart: 2, selectionEnd: 4 });
  a.focus();
  const [nextA, nextB] = [input('a', 'saved'), input('b', 'new')];
  nextA.setSelectionRange = (...range) => { nextA.range = range; };
  assert.deepEqual(swapKeepingDrafts(root, el('div', {}, [nextA, nextB])), []);
  assert.equal(nextA.value, 'typed');
  assert.equal(nextB.value, 'new', 'a field nobody edited shows the new value');
  assert.equal(document.activeElement, nextA);
  assert.deepEqual(nextA.range, [2, 4]);
  assert.equal(isSwapping(), false);
});

test('a saved value that changed under a draft is a conflict until the draft goes', () => {
  const root = page(input('a', 'v1'));
  root.childNodes[0].value = 'mine';
  const v2 = input('a', 'v2');
  assert.deepEqual(swapKeepingDrafts(root, v2), [v2]);
  const again = input('a', 'v2');
  assert.deepEqual(swapKeepingDrafts(root, again), [again], 'still a conflict on the next re-render');
  again.value = again.defaultValue;
  assert.deepEqual(swapKeepingDrafts(root, input('a', 'v3')), []);
});

test('a draft that equals the new saved value is not a draft any more', () => {
  const root = page(input('a', 'v1'));
  root.childNodes[0].value = 'v2';
  const next = input('a', 'v2');
  assert.deepEqual(swapKeepingDrafts(root, next), []);
  assert.equal(isDirty(next), false);
});

test('selects and checkboxes are drafts too', () => {
  const root = page(select('s', 'done'), box('on', false), box('off', true));
  const [s, on, off] = root.childNodes;
  assert.deepEqual([s, on, off].map(isDirty), [false, false, false]);
  s.value = 'planned';
  on.checked = true;
  off.checked = false;
  const next = [select('s', 'done'), box('on', false), box('off', true)];
  assert.deepEqual(swapKeepingDrafts(root, el('div', {}, next)), []);
  assert.deepEqual([next[0].value, next[1].checked, next[2].checked], ['planned', true, false]);
});

test('clearDraft puts the saved value back', () => {
  const root = page(input('a', 'saved'), select('s', 'done'));
  root.childNodes[0].value = 'typed';
  root.childNodes[1].value = 'new';
  clearDraft('a');
  clearDraft('s');
  assert.deepEqual(root.childNodes.map((n) => n.value), ['saved', 'done']);
});

test('a kept draft comes back after its view was left, a plain one does not', () => {
  const kept = (value) => input('kept', value, { 'data-draft-keep': '' });
  const root = page(kept('v1'), input('plain', ''));
  root.childNodes[0].value = 'half a note';
  root.childNodes[1].value = 'gone';
  swapKeepingDrafts(root, el('p', { text: 'another view' }));
  const next = [kept('v1'), input('plain', '')];
  assert.deepEqual(swapKeepingDrafts(root, el('div', {}, next)), []);
  assert.deepEqual(next.map((n) => n.value), ['half a note', '']);

  swapKeepingDrafts(root, el('p', { text: 'another view' }));
  clearDraft('kept'); // saved meanwhile
  const saved = kept('half a note');
  swapKeepingDrafts(root, saved);
  assert.equal(isDirty(saved), false);
});

test('a link or a button keeps the focus over a re-render', () => {
  const links = () => ['/a', '/b', '/a'].map((href) => el('a', { href, text: 'x' }));
  const buttons = () => ['Block', 'Cancel'].map((text) => el('button', { text }));
  const root = page(...links(), ...buttons());
  for (const i of [2, 1, 4]) {
    root.childNodes[i].focus();
    const next = document.createDocumentFragment();
    next.append(...links(), ...buttons());
    swapKeepingDrafts(root, next);
    assert.equal(document.activeElement, root.childNodes[i]);
  }
});
