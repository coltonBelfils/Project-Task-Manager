// Headless browser tests for the Web UI. No npm packages: Node 22+ talks to Chromium over the
// DevTools protocol, and every run uses a fresh temporary database.
//
//   make test-e2e            (set CHROME=/path/to/chrome if it is not found)
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { existsSync, mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';

const PTM = resolve(process.env.PTM_BIN || 'bin/ptm');
const CHROME = process.env.CHROME || [
  '/usr/bin/chromium', '/usr/bin/chromium-browser', '/usr/bin/google-chrome',
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
].find(existsSync);
if (!CHROME) throw new Error('Chromium not found; set CHROME=/path/to/chrome');

const dir = mkdtempSync(join(tmpdir(), 'ptm-e2e-'));
// Drop every inherited PTM_* variable so a test can never reach a real or remote database.
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith('PTM_')));
Object.assign(env, { HOME: dir, PTM_DB: join(dir, 'ptm.db') });
const cli = (...args) => {
  const out = JSON.parse(execFileSync(PTM, [...args, '--json'], { env, cwd: dir, encoding: 'utf8' }));
  return out.data;
};

// Calls one MCP tool on the same database. mcp returns its result, mcpText everything the agent reads.
const mcpText = async (name, args) => {
  const input = JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name, arguments: args } });
  const { result } = JSON.parse(execFileSync(PTM, ['mcp'], { env, cwd: dir, encoding: 'utf8', input: `${input}\n` }));
  if (result.isError) throw new Error(result.content[0].text);
  return result.content.map((c) => c.text).join('\n');
};
const mcp = async (name, args) => JSON.parse((await mcpText(name, args)).split('\n[ptm message')[0]);
// What agents do to tasks while the page is open.
const add = (project, title, fields = {}) => mcp('ptm_add', { project, title, ...fields });
const show = (task) => mcp('ptm_show', { task });
const update = (task, fields) => mcp('ptm_update', { task, ...fields });

const children = [];
// Starts a process and resolves with the first match of pattern in its output.
function start(cmd, args, pattern) {
  const p = spawn(cmd, args, { env, cwd: dir });
  children.push(p);
  return new Promise((done, reject) => {
    let out = '';
    const onData = (d) => {
      out += d;
      const m = out.match(pattern);
      if (m) done(m[1]);
    };
    p.stdout.on('data', onData);
    p.stderr.on('data', onData);
    p.on('error', reject);
    p.on('exit', () => reject(new Error(`${cmd} exited early:\n${out}`)));
  });
}

async function openPage(wsURL) {
  const ws = new WebSocket(wsURL);
  await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject; });
  let id = 0;
  const pending = new Map();
  const page = { errors: [] };
  page.send = (method, params = {}) => new Promise((resolve, reject) => {
    pending.set(++id, { resolve, reject });
    ws.send(JSON.stringify({ id, method, params }));
  });
  ws.onmessage = ({ data }) => {
    const m = JSON.parse(data);
    if (m.id) {
      const p = pending.get(m.id);
      pending.delete(m.id);
      if (m.error) p.reject(new Error(m.error.message));
      else p.resolve(m.result);
    } else if (m.method === 'Runtime.exceptionThrown') {
      const d = m.params.exceptionDetails;
      page.errors.push(d.exception?.description || d.text);
    } else if (m.method === 'Log.entryAdded' && m.params.entry.source === 'security') {
      page.errors.push(m.params.entry.text); // the page broke its own Content-Security-Policy
    } else if (m.method === 'Page.javascriptDialogOpening') {
      // They block the page; the UI asks in its own dialogs (js/ask.js).
      page.errors.push(`browser dialog: ${m.params.message}`);
      page.send('Page.handleJavaScriptDialog', { accept: false });
    }
  };
  page.eval = async (expression) => {
    const r = await page.send('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true });
    if (r.exceptionDetails) throw new Error(`${r.exceptionDetails.exception?.description}\nin: ${expression}`);
    return r.result.value;
  };
  page.until = async (expression, what = expression) => {
    const deadline = Date.now() + 8000;
    while (Date.now() < deadline) {
      if (await page.eval(`Boolean(${expression})`)) return;
      await new Promise((r) => setTimeout(r, 40));
    }
    throw new Error(`timed out waiting for: ${what}`);
  };
  page.type = (text) => page.send('Input.insertText', { text });
  page.key = async (key, modifiers = 0) => {
    const base = { key, modifiers, code: key.length === 1 ? `Key${key.toUpperCase()}` : key };
    if (key === 'Enter') Object.assign(base, { windowsVirtualKeyCode: 13, text: '\r' });
    else if (key === 'Tab') base.windowsVirtualKeyCode = 9;
    else if (key.length === 1 && !modifiers) base.text = key;
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', ...base });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key, modifiers });
  };
  // Focuses a field, selects its content and types over it.
  page.fill = async (selector, text) => {
    await page.until(`document.querySelector(${JSON.stringify(selector)})`);
    await page.eval(`{ const f = document.querySelector(${JSON.stringify(selector)}); f.focus(); f.select(); }`);
    await page.type(text);
  };
  page.click = async (selector, text = '') => {
    const find = `[...document.querySelectorAll(${JSON.stringify(selector)})].find((n) => n.textContent.includes(${JSON.stringify(text)}))`;
    await page.until(find, `${selector} "${text}"`);
    await page.eval(`setTimeout(() => ${find}.click()), 0`); // a dialog would block eval
    await new Promise((r) => setTimeout(r, 30));
  };
  // Answers the page's next question: text fills in its field, true confirms, false dismisses.
  page.answer = async (answer) => {
    await page.until(`document.querySelector('.dialog-ask[open]')`, 'a question');
    if (typeof answer === 'string') await page.fill('.dialog-ask textarea', answer);
    await page.click(`.dialog-ask ${answer === false ? '[type=button]' : '[type=submit]'}`);
    await page.until(`!document.querySelector('.dialog-ask')`, 'the question to close');
  };
  await page.send('Page.enable');
  await page.send('Runtime.enable');
  await page.send('Log.enable');
  return page;
}

const $ = (s) => `document.querySelector(${JSON.stringify(s)})`;
const draft = (id) => `[data-draft="${id}"]`;
const text = (s) => `(${$(s)}?.textContent || '')`;
const inspecting = (key) => `document.getElementById('inspector-body').dataset.taskKey === '${key}'`;
const tab = (name) => `[data-tab="${name}"]`;
const CTRL = 2;

let page;
let server;
let url;
async function startServer() {
  const port = url ? new URL(url).port : '0';
  const started = start(PTM, ['serve', '--port', port], /(http:\/\/\S+)/);
  server = children.at(-1);
  url = await started;
}
async function stopServer() {
  const stopped = new Promise((r) => server.on('exit', r));
  server.kill();
  await stopped;
}
const tests = {
  async 'creates a project and tasks'() {
    await page.click('#btn-new-project');
    await page.fill('#form-project [name=name]', 'Alpha');
    await page.fill('#form-project [name=key]', 'AA');
    await page.click('#form-project [type=submit]');
    await page.until(`${text('#project-list')}.includes('AA')`);
    await page.fill(draft('quick-add:AA'), 'First task');
    await page.key('Enter');
    await page.until(`${text('#main-content')}.includes('First task')`);
    assert.equal(await page.eval(`${$(draft('quick-add:AA'))}.value`), '');
    cli('project', 'create', 'Beta', '--key', 'BB');
    await add('BB', 'Beta parent'); // BB-1
  },

  async 'shows writes by agents live and keeps unsaved text'() {
    await page.click('.tree-title', 'First task');
    await page.until(inspecting('AA-1'));
    await page.fill(draft('comment:AA-1'), 'half a comm');
    await page.fill(draft('quick-add:AA'), 'half a title');
    await page.fill(draft('title:AA-1'), 'My unsaved title');
    await add('AA', 'From an agent'); // AA-2
    await page.until(`${text('#main-content')}.includes('From an agent')`);
    assert.equal(await page.eval(`${$(draft('comment:AA-1'))}.value`), 'half a comm');
    assert.equal(await page.eval(`${$(draft('quick-add:AA'))}.value`), 'half a title');
    assert.equal(await page.eval('document.activeElement.dataset.draft'), 'title:AA-1');
    assert.equal((await show('AA-1')).title, 'First task', 'a live refresh must not save half-typed text');

    await update('AA-1', { title: 'Agent title' });
    await page.until(`${text('#inspector-body')}.includes('Changed elsewhere while you were editing: title')`);
    assert.equal(await page.eval(`${$(draft('title:AA-1'))}.value`), 'My unsaved title');
    await page.click('#inspector-body button', 'Discard my edits');
    await page.until(`${$(draft('title:AA-1'))}.value === 'Agent title'`);
  },

  async 'saves inspector fields only when they changed'() {
    const before = (await show('AA-1')).version;
    for (const f of ['title', 'file_refs', 'tags', 'parent']) {
      await page.eval(`${$(draft(`${f}:AA-1`))}.focus()`);
      await page.eval('document.activeElement.blur()');
    }
    await page.fill(draft('tags:AA-1'), 'ui, web');
    await page.eval('document.activeElement.blur()');
    await page.until(`${$(draft('tags:AA-1'))}.defaultValue === 'ui, web'`);
    const t = await show('AA-1');
    assert.deepEqual([...t.tags].sort(), ['ui', 'web']);
    assert.equal(t.version, before + 1);
    // A rejected edit reports the error and puts the old value back.
    await page.fill(draft('parent:AA-1'), 'AA-999');
    await page.eval('document.activeElement.blur()');
    await page.until(`${text('#toast-container')}.includes('AA-999')`);
    await page.until(`${$(draft('parent:AA-1'))}.value === ''`);
  },

  async 'shows what an update replaced in the task history'() {
    await page.click('#inspector-body summary', 'History');
    await page.until(`${text('#inspector-body')}.includes('task updated: tags')`);
    assert.ok(await page.eval(`${text('#inspector-body')}.includes('First task')`), 'the old title');
    await update('AA-1', { description: 'A plan' });
    await page.until(`${text('#inspector-body')}.includes('task updated: description')`); // still open after the refresh
  },

  async 'blocks, unblocks and cancels from the inspector'() {
    await page.click('#inspector-body button', 'Block');
    await page.answer(false);
    assert.equal((await show('AA-1')).status, 'todo', 'dismissing changes nothing');
    await page.click('#inspector-body button', 'Block');
    await page.answer('vendor reply');
    await page.until(`${text('.stale-banner')}.includes('vendor reply')`);
    await page.click('#inspector-body button', 'Unblock');
    await page.until(`!${$('.stale-banner')}`);
    await page.click('#inspector-body button', 'Cancel Task');
    await page.answer('not needed');
    await page.until(`${text('#inspector-body')}.includes('Reopen')`);
    assert.equal((await show('AA-1')).status, 'cancelled');
  },

  async 'filters the tree and hides empty toggles'() {
    await page.until(`!${text('#main-content')}.includes('Agent title')`);
    await page.eval(`{ const s = ${$('[aria-label="Status filter"]')}; s.value = 'cancelled'; s.dispatchEvent(new Event('change')); }`);
    await page.until(`${text('.tree-list')}.includes('Agent title') && !${text('.tree-list')}.includes('From an agent')`);
    await page.eval(`{ const s = ${$('[aria-label="Status filter"]')}; s.value = 'open'; s.dispatchEvent(new Event('change')); }`);
  },

  async 'resolves a stale decision from the inbox after confirming'() {
    await add('AA', 'Pick a colour', { owner_role: 'user', kind: 'decision' }); // AA-3
    await update('AA-2', { add_deps: ['AA-3'] });
    await update('AA-3', { flag_stale: 'palette changed' });
    await update('AA-3', { description: 'Blue or green' });
    await page.click(tab('inbox'));
    await page.until(`${text('.inbox-card')}?.includes('Text changed by') && ${text('.inbox-card')}.includes('Blue or green')`);
    await page.fill(draft('resolve:AA-3'), 'Blue');
    await page.key('Enter');
    await page.answer(false);
    assert.equal((await show('AA-3')).status, 'todo', 'declining keeps the task open');
    await page.eval(`${$(draft('resolve:AA-3'))}.focus()`);
    await page.key('Enter');
    await page.answer(true);
    await page.until(`${text('#main-content')}.includes('Nothing waiting on you')`);
    assert.equal((await show('AA-3')).resolution, 'Blue');
  },

  async 'triages stale tasks'() {
    await update('AA-2', { flag_stale: 'api changed' });
    await page.click(tab('stale'));
    await page.until(`${text('#main-content')}.includes('api changed')`);
    await page.click('#main-content button', 'Clear Subtree');
    await page.until(`${text('#main-content')}.includes('Everything is up to date')`);
    assert.equal((await show('AA-2')).needs_update, false);
  },

  async 'command palette opens a task in another project'() {
    await page.click(tab('tree'));
    await page.until(`${text('#main-content')}.includes('From an agent')`);
    await page.key('k', CTRL);
    await page.until(`${$('#dialog-cmd')}.open`);
    await page.fill('#cmd-input', 'Beta parent');
    await page.click('.cmd-item', 'BB-1');
    await page.until(inspecting('BB-1'));
    await page.until(`${text('#main-content')}.includes('Beta parent') && !${text('#main-content')}.includes('From an agent')`);
  },

  async 'a subtask form picks the project of its parent'() {
    await page.click('.proj-btn', 'AA');
    await page.until(`${text('#main-content')}.includes('From an agent')`);
    await page.click('#inspector-body button', '+ Add Subtask');
    await page.until(`${$('#dialog-task')}.open`);
    assert.equal(await page.eval(`${$('#task-modal-project')}.value`), 'BB');
    await page.eval(`${$('#dialog-task')}.close()`);
  },

  async 'shortcuts ignore modifiers and open dialogs'() {
    await page.eval('document.activeElement.blur()');
    await page.key('n', CTRL);
    assert.equal(await page.eval(`${$('#dialog-task')}.open`), false);
    await page.click('#btn-new-project');
    await page.until(`${$('#dialog-project')}.open`);
    await page.eval(`${$('#dialog-project [type=submit]')}.focus()`);
    await page.key('n');
    assert.equal(await page.eval(`${$('#dialog-task')}.open`), false);
    await page.eval(`${$('#dialog-project')}.close()`);
    await page.eval('document.activeElement.blur()');
    await page.key('n');
    await page.until(`${$('#dialog-task')}.open`);
    await page.eval(`${$('#dialog-task')}.close()`);
  },

  async 'search covers all projects on global views'() {
    await page.click(tab('dashboard'));
    await page.fill('#global-search', 'Beta');
    await page.until(`${text('#main-content')}.includes('Beta parent') && ${text('#view-subtitle')} === 'All Projects'`);
    await page.eval(`{ const s = ${$('#global-search')}; s.value = ''; s.dispatchEvent(new Event('input')); }`);
  },

  async 'adds a staleness rule, draws it and removes it'() {
    await page.click('.proj-btn', 'AA');
    await page.click(tab('tree'));
    await add('AA', 'Rule source'); // AA-4
    await page.click('.tree-title', 'From an agent');
    await page.until(inspecting('AA-2'));
    await page.fill(draft('rule_when:AA-2'), 'AA-4');
    await page.fill(draft('rule_reason:AA-2'), 'API will change');
    await page.key('Enter');
    await page.until(`${text('#inspector-body')}.includes('Stale when AA-4 is done')`);
    await page.click(tab('graph'));
    await page.until(`document.querySelectorAll('.graph-edge-makes_stale').length === 1`);
    await page.eval(`[...document.querySelectorAll('.graph-toolbar label')].find((n) => n.textContent === 'Staleness rules').click()`);
    await page.until(`!document.querySelector('.graph-edge-makes_stale')`);
    assert.deepEqual((await mcp('ptm_done', { task: 'AA-4', resolution: 'done' })).flagged_stale, ['AA-2']);
    await page.until(`${text('#inspector-body')}.includes('AA-4 was completed: API will change')`);
    await page.click('#inspector-body [title="Remove rule"]');
    await page.until(`!${text('#inspector-body')}.includes('Stale when AA-4')`);
  },

  async 'reads, adds, edits and archives notes'() {
    const note = (args) => mcp('ptm_note', { project: 'AA', ...args });
    const shown = async (id) => { const r = await note({ action: 'show', id }); return r.note || r; };
    const { id } = await note({ action: 'add', title: 'Release steps', body: 'Run **make install**', tags: ['ops'] }).then((r) => r.note || r);
    await page.click(tab('notes'));
    await page.until(`${text('.note-body strong')} === 'make install'`);

    await page.click('.note-new');
    await page.fill('.note-form [name=title]', 'Uses <b>SQLite</b>');
    await page.fill('.note-form [name=body]', 'WAL mode');
    await page.eval(`${$('.note-form [name=pinned]')}.click()`);
    await page.click('.note-form [type=submit]');
    await page.until(`${text('.note-card.is-pinned h3')} === 'Uses <b>SQLite</b>'`);

    await page.fill('[aria-label="Filter notes"]', 'wal');
    await page.until(`document.querySelectorAll('.note-card:not(.hidden)').length === 1`);
    await page.fill('[aria-label="Filter notes"]', ' ');
    await page.until(`document.querySelectorAll('.note-card:not(.hidden)').length === 2`);

    // An agent changes the note mid-edit: the text typed here stays, and saving waits for a choice.
    await page.click(`[aria-label="Edit note ${id}"]`);
    await page.fill('.note-form [name=body]', 'Run make deploy');
    await note({ action: 'update', id, body: 'Agent text', tags: ['agent'] });
    await page.until(`${text('.note-form .stale-banner')}.includes('changed while you were editing')`);
    assert.equal(await page.eval(`${$('.note-form [name=body]')}.value`), 'Run make deploy');
    assert.equal(await page.eval(`${$('.note-form [name=tags]')}.value`), 'agent');
    assert.equal(await page.eval('document.activeElement.name'), 'body');
    assert.equal(await page.eval(`${$('.note-form [type=submit]')}.disabled`), true);
    // Drafts also survive a visit to another page.
    await page.click(tab('tree'));
    await page.until(`${$('.tree-list')}`);
    await page.click(tab('notes'));
    await page.until(`${$('.note-form [name=body]')}?.value === 'Run make deploy'`);
    if (process.env.NOTES_SCREENSHOT) {
      const { data } = await page.send('Page.captureScreenshot');
      (await import('node:fs')).writeFileSync(process.env.NOTES_SCREENSHOT, Buffer.from(data, 'base64'));
    }
    await page.click('.note-form button', 'Keep my edits');
    await page.click('.note-form [type=submit]');
    await page.until(`!${$('.note-form')} && ${text('#main-content')}.includes('Run make deploy')`);
    const saved = await shown(id);
    assert.equal(saved.body, 'Run make deploy');
    assert.deepEqual(saved.tags, ['agent'], 'fields left alone keep the newer version');

    // Discarding goes back to the saved note.
    await page.click(`[aria-label="Edit note ${id}"]`);
    await page.fill('.note-form [name=title]', 'Never mind');
    await page.click('.note-form button', 'Cancel');
    await page.until(`!${$('.note-form')} && !${text('#main-content')}.includes('Never mind')`);

    await page.click(`[aria-label="Archive note ${id}"]`);
    await page.answer(true);
    await page.until(`!${$(`[data-note-id="${id}"]`)} || ${$(`[data-note-id="${id}"]`)}.classList.contains('hidden')`);
    assert.equal((await shown(id)).archived, true);
    await page.click('[aria-label="Show archived notes"]');
    await page.until(`!${$(`[data-note-id="${id}"]`)}.classList.contains('hidden') && !${$(`[aria-label="Edit note ${id}"]`)}`);
    await page.click(`[aria-label="Restore note ${id}"]`);
    await page.until(`${$(`[aria-label="Edit note ${id}"]`)}`);
    assert.ok(!(await shown(id)).archived);
  },

  async 'shows the agent team, and sends messages as the user'() {
    const { name } = await mcp('ptm_team', { action: 'join', project: 'AA' }).then((r) => ({ name: r.agent }));
    const { key } = await add('AA', 'Team task', { file_refs: ['src/a.go'] });
    await mcp('ptm_start', { task: key, agent: name });
    await mcp('ptm_team', { action: 'send', agent: name, message: 'Renaming <b>StartTask</b>' });
    await page.click(tab('team'));
    await page.until(`${text('.team-agent')}?.includes(${JSON.stringify(name)}) && ${text('.team-agent')}.includes('Team task')`);
    assert.ok(await page.eval(`${text('.team-log')}.includes('Renaming <b>StartTask</b>')`));
    // A half-typed message survives an update from an agent.
    await page.fill(draft('team:AA'), 'Hold on');
    await mcp('ptm_team', { action: 'send', agent: name, message: 'Second' });
    await page.until(`${text('.team-log')}.includes('Second')`);
    assert.equal(await page.eval(`document.querySelector('${draft('team:AA')}').value`), 'Hold on');
    await page.key('Enter');
    await page.until(`${text('.team-log .from-user')}?.includes('Hold on')`);
    assert.equal(await page.eval(`document.querySelector('${draft('team:AA')}').value`), '');
    // Git workflow is on by default: switch it off, then back on.
    assert.ok(await page.eval(`document.querySelector('[aria-label^="Git workflow"]').checked`), 'git flow starts on');
    await page.eval(`document.querySelector('[aria-label^="Git workflow"]').click()`);
    await page.until(`!document.querySelector('[aria-label^="Git workflow"]').checked`);
    await page.eval(`document.querySelector('[aria-label^="Git workflow"]').click()`);
    await page.until(`document.querySelector('[aria-label^="Git workflow"]').checked`);
    const got = await mcpText('ptm_next', { project: 'AA', agent: name });
    assert.ok(got.includes('git_flow') && got.includes('from the user, on the ptm team page') && got.includes('Hold on'));
    if (process.env.TEAM_SCREENSHOT) {
      const { data } = await page.send('Page.captureScreenshot');
      (await import('node:fs')).writeFileSync(process.env.TEAM_SCREENSHOT, Buffer.from(data, 'base64'));
    }
    await update(key, { action: 'cancel', agent: name });
  },

  async 'explains dispatch, previews a ready task and saves settings'() {
    const { key } = await add('AA', 'Dispatchable task', { description: 'Do the thing.', acceptance_criteria: 'It works.',
      file_refs: ['src/d.go'], difficulty: 'easy', verify_cmds: ['true'] });
    const slug = 'odd|model/v1';
    await page.eval(`import('/js/api.js').then(({ api }) => api.saveDispatchModel({ band: 4, provider: 'testprov', model_slug: '${slug}', effort: 'low', locality: 'cloud', enabled: true }))`);
    await page.click(tab('dispatch'));
    await page.until(`${text('.dispatch-summary')}.includes('Mode') && ${text('#main-content')}.includes('Nothing is running')`);
    // The ready task is offered by key with its title.
    await page.until(`[...document.querySelectorAll('#dispatch-ready-tasks option')].some((o) => o.value === '${key}' && o.label.includes('Dispatchable task'))`);
    await page.click('.dispatch-section > summary', 'How dispatch works');
    await page.until(`${text('#main-content')}.includes('Band 1–9')`);
    // Entering a key previews the plan straight away; with no ptm-link machine it says why it can't start.
    await page.fill('[aria-label="Task to dispatch"]', key);
    await page.key('Enter');
    await page.until(`${text('.dispatch-plan')}.includes('Dispatchable task')`);
    assert.ok(await page.eval(`${text('.dispatch-plan')}.includes("Can't start now")`), await page.eval(text('.dispatch-plan')));
    // A model picked by hand reaches the planner as it is, whatever characters its slug has.
    await page.click('.dispatch-sub > summary', 'Advanced');
    await page.eval(`{ const s = ${$('[aria-label="Model"]')}; s.value = [...s.options].find((o) => o.textContent.includes('${slug}')).value; s.dispatchEvent(new Event('change')); }`);
    const planned = `performance.getEntriesByType('resource').map((e) => new URL(e.name)).filter((u) => u.pathname.endsWith('/dispatch/plan')).at(-1)?.searchParams`;
    await page.until(`${planned}?.get('model')`);
    assert.deepEqual(await page.eval(`['provider', 'model', 'effort'].map((k) => ${planned}.get(k))`), ['testprov', slug, 'low']);
    await page.until(`${$('[aria-label="Model"]')}?.selectedOptions[0].textContent.includes('${slug}')`); // still picked after the re-render
    await page.eval(`{ const s = ${$('[aria-label="Model"]')}; s.value = ''; s.dispatchEvent(new Event('change')); }`);
    // A request the server has not carried out yet is listed in plain words.
    cli('--actor', 'user', 'dispatch', 'run', key, '-p', 'AA');
    await page.until(`${text('.dispatch-requests')}.includes('queued')`);
    // Settings are grouped, collapsed, and save.
    await page.click('.dispatch-section > summary', 'Settings');
    await page.fill('[aria-label="Soft parallel cap"]', '3');
    await page.click('.dispatch-section button', 'Save settings');
    await page.until(`${text('#toast-container')}.includes('Dispatch settings saved')`);
    await page.until(`${$('[aria-label="Soft parallel cap"]')}?.value === '3' && ${$('.dispatch-section[open]')}`);
    if (process.env.DISPATCH_SCREENSHOT) {
      const { data } = await page.send('Page.captureScreenshot', { captureBeyondViewport: true });
      (await import('node:fs')).writeFileSync(process.env.DISPATCH_SCREENSHOT, Buffer.from(data, 'base64'));
    }
  },

  async 'links a thread on this computer from the team page'() {
    const { agent } = await mcp('ptm_team', { action: 'join', project: 'AA' });
    // Only ptm-link reports thread addresses, so put one into the page's copy of the reply.
    await page.eval(`{
      const real = window.fetch;
      window.restoreFetch = () => { window.fetch = real; };
      window.fetch = async (path, opts) => {
        const resp = await real(path, opts);
        if (!path.endsWith('/team')) return resp;
        const json = await resp.json();
        for (const a of json.data.status.agents) a.thread_url = a.name === ${JSON.stringify(agent)} ? 'http://localhost:3773/t/1' : 'javascript:alert(1)';
        return new Response(JSON.stringify(json));
      };
    }`);
    await page.click(tab('team'));
    await page.until(`${$('.team-agent a')}`);
    assert.deepEqual(await page.eval(`[...document.querySelectorAll('.team-agent a')].map((a) => a.href)`), ['http://localhost:3773/t/1']);
    await page.eval('restoreFetch()');
  },

  async 'reviews agent feedback'() {
    cli('project', 'create', 'ptm itself', '--key', 'PTM');
    const report = (summary, fields = {}) => mcp('ptm_feedback', { category: 'bug', severity: 'high', summary, tool: 'ptm_add', ...fields });
    await report('Confusing reply', { details: 'It said nothing' });
    await report('Confusing reply');
    await report('Too chatty');
    await report('Third report');
    await page.click(tab('feedback'));
    const shows = (...parts) => page.until(`${JSON.stringify(parts)}.every((p) => ${text('#main-content')}.includes(p))`, `page with ${parts}`);
    await shows('PTM-1', 'Confusing reply', 'It said nothing', 'bug', 'high', 'Reported 2×', 'Captured context', 'Too chatty');

    // A reason being typed survives other pages and live changes.
    const reason = '[aria-label="Reason for PTM-2"]';
    await page.fill(reason, 'as intended');
    await page.click(tab('dashboard'));
    await shows('To Review: 3');
    await page.click(tab('feedback'));
    await page.until(`${$(reason)}?.value === 'as intended'`);

    await page.click('[aria-label="Accept PTM-1"]');
    await page.until(`!${text('#main-content')}.includes('Confusing reply')`);
    await page.click('[aria-label="Reject PTM-2"]');
    await page.until(`!${text('#main-content')}.includes('Too chatty')`);
    assert.equal((await show('PTM-1')).effective_state, 'ready');
    const rejected = await show('PTM-2');
    assert.deepEqual([rejected.status, rejected.resolution], ['cancelled', 'as intended']);

    // The task beside the page offers the same review.
    await page.click('.feedback-title');
    await page.until(`${text('#inspector-drawer')}.includes('In review')`);
    await page.click('#inspector-drawer button', 'Accept');
    await shows('Nothing to review');

    await page.click('.proj-btn', 'PTM');
    await page.click(tab('tree'));
    await page.until(`${text('.tree-list')}.includes('Confusing reply') && ${text('.tree-list')}.includes('Third report') && !${text('.tree-list')}.includes('Too chatty')`);
    await page.click('.proj-btn', 'AA');
  },

  async 'has an address for every page, and Back and Forward follow them'() {
    const at = (path) => page.until(`location.pathname + location.search === ${JSON.stringify(path)}`, `address ${path}`);
    const back = () => page.eval('history.back()');
    const closed = `${$('#inspector-drawer')}.classList.contains('hidden')`;
    await page.click('.proj-btn', 'BB');
    await page.click(tab('tree'));
    await page.click('.tree-title', 'Beta parent');
    await page.until(inspecting('BB-1'));
    await at('/projects/BB/tree?task=BB-1');
    await page.click('#inspector-body [title="Close inspector"]');
    await at('/projects/BB/tree');
    await page.click(tab('graph'));
    await page.until(`${text('#view-title')} === 'Dependency Graph' && ${$('.graph-node')}`);
    await page.click(tab('inbox'));
    await at('/inbox');
    await page.click('[aria-label="All projects"]');
    await at('/projects/BB/inbox');
    await page.click('.proj-btn', 'AA');
    await at('/projects/AA/inbox');

    await back();
    await page.until(`${text('.proj-btn.active')}.includes('BB')`);
    await back();
    await at('/inbox');
    await page.until(`${$('[aria-label="All projects"]')}?.checked`);
    await back();
    await page.until(`${text('#view-title')} === 'Dependency Graph'`);
    await back();
    await page.until(`${closed} && ${text('.tree-list')}.includes('Beta parent')`);
    await back();
    await page.until(`${inspecting('BB-1')} && !${closed}`);
    await page.eval('history.forward()');
    await page.until(closed);
  },

  async 'opens a page and a task from their address'() {
    await page.open('/projects/BB/graph?task=AA-2');
    await page.until(`${text('#view-title')} === 'Dependency Graph' && ${inspecting('AA-2')} && ${text('.proj-btn.active')}.includes('BB')`);
    assert.equal(await page.eval(`${$('.chip a')}?.getAttribute('href')`), '/projects/BB/graph?task=AA-3');
    await page.open('/projects/GONE/tree');
    await page.until(`${text('#toast-container')}.includes('There is no project GONE')`);
    await page.until(`location.pathname === '/projects/AA/tree' && ${$('.tree-row')}`);
    // An address without a page opens the last one.
    await page.click(tab('notes'));
    await page.until(`${text('#view-title')} === 'Notes'`);
    await page.open('/');
    await page.until(`location.pathname === '/projects/AA/notes' && ${$('.note-new')}`);
  },

  async 'blocks a task until a date'() {
    await page.click('.proj-btn', 'AA');
    await page.click(tab('tree'));
    await page.click('.tree-title', 'From an agent');
    await page.until(inspecting('AA-2'));
    await page.click('#inspector-body button', 'Block');
    await page.until(`${$('.dialog-ask[open]')}`);
    await page.eval(`{ const s = ${$('.dialog-ask select')}; s.value = 'date'; s.dispatchEvent(new Event('change')); }`);
    await page.eval(`${$('.dialog-ask [name=wait_target]')}.value = '2099-01-02'`);
    await page.click('.dialog-ask [type=submit]');
    await page.until(`${text('.stale-banner')}.includes('2099-01-02')`);
    const t = await show('AA-2');
    assert.deepEqual([t.wait_kind, t.wait_target], ['date', '2099-01-02']);
    await page.click('#inspector-body button', 'Unblock');
    await page.until(`!${text('#inspector-body')}.includes('Waiting until')`);
  },

  async 'opens tasks and projects by keyboard, and goes back to where it was'() {
    // Tabs until the focused element matches.
    const tabTo = async (selector, has = '') => {
      for (let i = 0; i < 80; i++) {
        await page.key('Tab');
        if (await page.eval(`document.activeElement.matches(${JSON.stringify(selector)}) && document.activeElement.textContent.includes(${JSON.stringify(has)})`)) return;
      }
      throw new Error(`Tab never reached ${selector} "${has}"`);
    };
    const { key } = await add('AA', 'Keyboard parent');
    await add('AA', 'Keyboard child', { parent: key });
    await page.click(tab('dashboard'));
    await page.until(`${$('.proj-card')}`);
    await tabTo('.proj-card a', 'Alpha');
    assert.notEqual(await page.eval(`getComputedStyle(document.activeElement.closest('.proj-card')).outlineStyle`), 'none', 'a focus ring');
    await page.key('Enter');
    await page.until(`${text('.tree-list')}.includes('Keyboard child')`);

    await tabTo('.tree-row [aria-expanded]');
    await page.key('Enter');
    await page.until(`!${text('.tree-list')}.includes('Keyboard child')`);
    assert.equal(await page.eval(`document.activeElement.getAttribute('aria-expanded')`), 'false', 'the toggle keeps the focus');
    await page.key('Enter');
    await tabTo('.tree-row a', 'Keyboard child');
    assert.notEqual(await page.eval(`getComputedStyle(document.activeElement.closest('.tree-row')).outlineStyle`), 'none', 'a focus ring');
    await page.key('Enter');
    await page.until(`${text('#inspector-body')}.includes('Keyboard child') || ${$('#inspector-body input')}?.value === 'Keyboard child'`);
    assert.equal(await page.eval('document.activeElement.id'), 'inspector-drawer');
    await add('AA', 'Arrived meanwhile');
    await page.until(`${text('.tree-list')}.includes('Arrived meanwhile')`);
    await page.key('Escape');
    await page.until(`${$('#inspector-drawer')}.classList.contains('hidden')`);
    assert.equal(await page.eval('document.activeElement.textContent'), 'Keyboard child');
    await update(key, { action: 'cancel' });
  },

  async 'renders task text as Markdown, and every inspector field has a name'() {
    const { key } = await add('AA', 'Long text', { description: Array.from({ length: 60 }, (_, i) => `Paragraph ${i}`).join('\n\n'),
      acceptance_criteria: '1. builds\n2. see https://ci.example/run' });
    await update(key, { comment: 'uses `WAL`' });
    await page.click('.tree-title', 'Long text');
    await page.until(inspecting(key));
    assert.equal(await page.eval(`document.querySelectorAll('#inspector-body ol > li').length`), 2);
    assert.equal(await page.eval(`${$('#inspector-body ol a')}.href`), 'https://ci.example/run');
    assert.ok(await page.eval(`[...document.querySelectorAll('#inspector-body code')].some((n) => n.textContent === 'WAL')`));
    await page.click('#inspector-body button', 'Edit');
    const unnamed = `[...document.querySelectorAll('#inspector-body :is(input, textarea, select)')].filter((n) => !n.labels.length && !n.getAttribute('aria-label')).map((n) => n.outerHTML)`;
    assert.deepEqual(await page.eval(unnamed), []);
    await page.click('#inspector-body button', 'Preview');

    // A live update neither scrolls nor flashes.
    await page.eval(`{ window.flashed = false; new MutationObserver(() => { if (!document.querySelector('.tree-row') || /Loading/.test(document.body.innerText)) window.flashed = true; }).observe(document.body, { childList: true, subtree: true }); }`);
    await page.eval(`${$('#inspector-drawer')}.scrollTop = 500`);
    await page.eval(`{ const m = ${$('#main-content')}; m.style.maxHeight = '150px'; m.scrollTop = 60; }`);
    await update(key, { comment: 'second one' });
    await add('AA', 'Below the fold');
    await page.until(`${text('#inspector-body')}.includes('second one') && ${text('.tree-list')}.includes('Below the fold')`);
    assert.deepEqual(await page.eval(`[${$('#inspector-drawer')}.scrollTop, ${$('#main-content')}.scrollTop, window.flashed]`), [500, 60, false]);
    await page.eval(`${$('#main-content')}.style.maxHeight = ''`);
    await update(key, { action: 'cancel' });
    await page.click('#inspector-body [title="Close inspector"]');
  },

  async 'command palette reaches every page'() {
    await page.key('k', CTRL);
    await page.until(`${$('#dialog-cmd')}.open`);
    const pages = await page.eval(`[...document.querySelectorAll('.cmd-item')].filter((n) => n.textContent.startsWith('Go to')).length`);
    assert.equal(pages, await page.eval(`document.querySelectorAll('.nav-item').length`));
    await page.click('.cmd-item', 'Dispatch');
    await page.until(`${text('#view-title')} === 'Dispatch'`);
    await page.click(tab('tree'));
  },

  async 'forgets a picked dispatch task when the project changes'() {
    await page.click('.proj-btn', 'AA');
    await page.click(tab('dispatch'));
    await page.fill('[aria-label="Task to dispatch"]', 'AA-2');
    await page.key('Enter');
    await page.until(`${$('.dispatch-plan')}`);
    await page.fill('[aria-label="Task to dispatch"]', ' ');
    await page.key('Enter');
    await page.until(`!${$('.dispatch-plan')}`, 'an emptied task box to drop its plan');
    await page.fill('[aria-label="Task to dispatch"]', 'AA-2');
    await page.key('Enter');
    await page.until(`${$('.dispatch-plan')}`);
    await page.click('.proj-btn', 'BB');
    await page.until(`${text('#view-subtitle')}.startsWith('BB') && !${$('.dispatch-plan')} && ${$('[aria-label="Task to dispatch"]')}?.value === ''`);
    await page.click('.proj-btn', 'AA');
  },

  async 'deletes a task after asking, and Back does not return to it'() {
    const { key } = await add('AA', 'Short-lived');
    await page.click(tab('tree'));
    await page.click('.tree-title', 'Short-lived');
    await page.until(inspecting(key));
    await page.click('#inspector-body button', 'Delete');
    await page.until(`${$('.dialog-ask[open]')}`);
    if (process.env.ASK_SCREENSHOT) {
      const { data } = await page.send('Page.captureScreenshot');
      (await import('node:fs')).writeFileSync(process.env.ASK_SCREENSHOT, Buffer.from(data, 'base64'));
    }
    await page.key('Enter');
    await page.until(`!${$('.dialog-ask')}`);
    assert.equal((await show(key)).title, 'Short-lived', 'Enter does not confirm a deletion');
    await page.click('#inspector-body button', 'Delete');
    await page.answer(true);
    await page.until(`!${text('.tree-list')}.includes('Short-lived') && !location.search`);
  },

  async 'draws the graph, with cancelled tasks distinct'() {
    await page.click(tab('graph'));
    await page.until(`document.querySelectorAll('.graph-node').length >= 2`);
    assert.ok(await page.eval(`${text('.graph-node.is-cancelled')}.includes('AA-1 · agent · cancelled')`));
    assert.ok(await page.eval(`document.querySelector('.graph-node').getBoundingClientRect().width > 20`));
  },

  async 'catches up after the server was away'() {
    await page.click(tab('tree'));
    await page.until(`${$('.tree-list')}`);
    await stopServer();
    await page.until(`${text('#sse-label')} === 'Reconnecting...'`);
    await add('AA', 'Added while away');
    await startServer();
    await page.until(`${text('#sse-label')} === 'Live sync' && ${text('.tree-list')}.includes('Added while away')`);
  },

  async 'asks to sign in again when the session has ended'() {
    await stopServer();
    for (const t of cli('token', 'list')) cli('token', 'revoke', String(t.id));
    await startServer();
    await page.until(`${$('#dialog-login')}.open && ${text('#sse-label')} === 'Signed out'`);
  },
};

// Removes the temporary folder. Chromium's helpers can write to the profile for a moment after the
// browser has exited, and rmSync's own retries never list a folder again, so each try starts over.
// A folder left behind is no failed test.
async function removeDir() {
  for (let tries = 0; ; tries++) {
    try {
      return rmSync(dir, { recursive: true, force: true });
    } catch (err) {
      if (tries >= 50) return console.warn(`could not remove ${dir}: ${err.message}`);
      await new Promise((r) => setTimeout(r, 100));
    }
  }
}

let failed = 0;
try {
  await startServer();
  const devtools = await start(CHROME, [
    '--headless=new', '--no-sandbox', '--disable-gpu', '--remote-debugging-port=0',
    `--user-data-dir=${join(dir, 'chrome')}`, '--window-size=1400,900', 'about:blank',
  ], /DevTools listening on ws:\/\/([^/]+)\//);
  const targets = await (await fetch(`http://${devtools}/json`)).json();
  page = await openPage(targets.find((t) => t.type === 'page').webSocketDebuggerUrl);
  page.open = async (path) => {
    await page.send('Page.navigate', { url: url.replace(/\/$/, '') + path });
    await page.until(`document.readyState === 'complete'`);
  };
  await page.open('/');
  // Nothing loads until you sign in with an API token.
  const signIn = (token) => page.eval(`{ const f = document.getElementById('form-login'); f.elements.token.value = ${JSON.stringify(token)}; f.requestSubmit(); }`);
  await page.until(`document.getElementById('dialog-login')?.open`);
  await signIn('ptm_wrong');
  await page.until(`${text('#login-error')}?.includes('not accepted')`);
  await signIn(cli('token', 'create', '--name', 'e2e').token);
  await page.until(`${text('#sse-label')} === 'Live sync' && !document.getElementById('dialog-login').open`);
  for (const [name, fn] of Object.entries(tests)) {
    try {
      await fn();
      assert.deepEqual(page.errors, [], 'uncaught page errors');
      console.log(`ok   ${name}`);
    } catch (err) {
      failed++;
      console.log(`FAIL ${name}\n${err.stack}`);
      break; // later tests build on earlier ones
    }
  }
  if (process.env.SCREENSHOT) {
    const { data } = await page.send('Page.captureScreenshot');
    (await import('node:fs')).writeFileSync(process.env.SCREENSHOT, Buffer.from(data, 'base64'));
  }
} finally {
  await Promise.all(children.map((p) => new Promise((r) => {
    if (p.exitCode !== null || p.signalCode !== null) return r();
    p.removeAllListeners('exit');
    p.on('exit', r);
    p.kill();
  })));
  await removeDir();
}
process.exit(failed ? 1 : 0);
