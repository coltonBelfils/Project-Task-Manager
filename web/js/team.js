import { api } from './api.js';
import { askConfirm } from './ask.js';
import { clearDraft } from './drafts.js';
import { onProjectChange } from './state.js';
import { button, relUntil, runAction, safeURL, select } from './ui.js';
import { el, relTime } from './utils.js';

// Kept outside the DOM so the re-render after every change does not lose them.
const view = { to: '', scroll: 0 };

onProjectChange(() => Object.assign(view, { to: '', scroll: 0 }));

const threadLink = (address) => {
  const url = safeURL(address);
  return url ? el('a', { href: url, target: '_blank', rel: 'noopener', text: 'Open thread' }) : null;
};

const messageButton = (agent, cb) => button('Message', async () => {
  view.to = agent;
  await cb.redraw();
  document.querySelector('[data-draft^="team:"]')?.focus();
});

function agentCard(a, act, cb) {
  const state = a.stale ? 'gone quiet' : (a.state === 'rate_limited' ? 'rate limited' : a.state);
  const files = (a.files || []).map((f) => f.path + (f.exclusive ? ' (exclusive)' : ''));
  let limitLine = '';
  if (a.status_note && a.resume_at) limitLine = `${a.status_note} (${relUntil(a.resume_at)})`;
  else if (a.status_note) limitLine = a.status_note;
  else if (a.resume_at) limitLine = `Resets ${relUntil(a.resume_at)}`;
  return el('div', { class: 'card team-agent' }, [
    el('div', { class: 'team-head' }, [
      el('span', { class: `team-dot ${a.stale ? 'stale' : a.state}` }),
      el('strong', { text: a.name }),
      el('span', { class: 'muted', text: [state, a.provider, a.machine].filter(Boolean).join(' · ') }),
      threadLink(a.thread_url),
      messageButton(a.name, cb),
      (a.tasks || []).length ? null : button('Remove', () => act('remove', { agent: a.name })),
    ]),
    ...(a.tasks || []).map((t) => taskRow(t, act, cb)),
    files.length ? el('div', { class: 'muted team-files', text: `Files: ${files.slice(0, 12).join(', ')}${files.length > 12 ? ` and ${files.length - 12} more` : ''}` }) : null,
    el('div', { class: 'muted', text: `Last active ${relTime(a.last_active_at)}` }),
    limitLine ? el('div', { class: 'muted', text: limitLine }) : null,
    a.wake_error ? el('div', { class: 'muted', text: `Last wake failed: ${a.wake_error}` }) : null,
    a.state === 'rate_limited' && !a.wake_paused ? el('div', { class: 'team-head' }, [
      el('span', { text: a.resume_at ? `Provider rate/token limit hit; wakes paused until reset (${relUntil(a.resume_at)}).` : 'Provider rate/token limit hit; automated wakes paused.' }),
      button('Resume', () => act('resume', { agent: a.name })),
    ]) : null,
    a.wake_paused ? el('div', { class: 'team-head' }, [
      el('span', { text: 'Other agents woke it too often, so waking it is paused.' }),
      button('Resume', () => act('resume', { agent: a.name })),
    ]) : null,
  ]);
}

// A session that finished its work and left the team. A message from the user brings it back.
function finishedCard(a, cb) {
  return el('div', { class: 'card team-agent' }, [
    el('div', { class: 'team-head' }, [
      el('span', { class: 'team-dot stale' }),
      el('strong', { text: a.name }),
      el('span', { class: 'muted', text: ['finished', a.provider, a.machine].filter(Boolean).join(' · ') }),
      threadLink(a.thread_url),
      messageButton(a.name, cb),
    ]),
    el('div', { class: 'muted', text: `Finished ${relTime(a.last_active_at)}` }),
  ]);
}

const taskRow = (t, act, cb) => el('div', { class: 'team-head' }, [
  button(t.key, () => cb.selectTask(t.key), 'chip'),
  el('span', { text: t.title }),
  button('Release', async () => {
    if (await askConfirm({ title: `Release ${t.key}?`, message: 'It is taken away from the agent working on it and put back to todo.', ok: 'Release' })) act('release-task', { task: t.key });
  }),
]);

function messageRow(m) {
  const who = m.from_role === 'user' ? 'you' : (m.from || 'ptm');
  const head = `${who} → ${m.to || 'everyone'}`;
  return el('div', { class: `team-msg from-${m.from_role}` }, [
    el('div', { class: 'muted' }, [
      el('strong', { text: m.kind === 'log' ? 'ptm' : head }),
      ` ${[m.task, m.needs_reply ? 'needs a reply' : '', relTime(m.created_at)].filter(Boolean).join(' · ')}`,
    ]),
    el('div', { class: 'team-body', text: m.body }),
  ]);
}

// landingsList names the finished parents whose branch has not landed yet, or is null (PTM-913).
export function landingsList(status) {
  const landings = status.pending_landings || [];
  if (!landings.length) return null;
  return el('div', {}, [
    el('h3', { text: 'Waiting to land' }),
    el('p', { class: 'muted', text: 'All their subtasks are done. ptm merges each branch into its parent branch as soon as it can.' }),
    ...landings.map((l) => el('div', { class: 'team-head' }, [
      el('span', { text: `${l.task} ${l.title}: ${l.branch}, since ${relTime(l.since)}${l.note ? `. ${l.note}` : ''}` }),
    ])),
  ]);
}

export async function renderTeamView(container, state, cb) {
  const project = state.activeProjectKey;
  if (!project) {
    container.replaceChildren(el('p', { class: 'muted', text: 'Choose a project first.' }));
    return;
  }
  const { status, messages } = await cb.load.getTeam(project);
  const act = (action, body) => runAction(cb, () => api.teamAction(project, action, body));

  const agents = el('section', { class: 'team-agents' }, [
    el('h3', { text: 'Agents' }),
    ...status.agents.map((a) => agentCard(a, act, cb)),
    status.agents.length ? null : el('p', { class: 'muted', text: 'No agents here. They appear when they join the team.' }),
  ]);
  if (status.claimed_without_agent?.length) {
    agents.append(el('div', { class: 'card' }, [
      el('div', { class: 'muted', text: 'In progress, held by no agent on the team' }),
      ...status.claimed_without_agent.map((t) => taskRow(t, act, cb)),
    ]));
  }
  const finished = status.finished || [];
  if (finished.length) {
    agents.append(el('h3', { text: 'Finished sessions' }),
      el('p', { class: 'muted', text: 'They finished their work and left the team. Agents cannot reach them; a message from you brings one back.' }),
      ...finished.map((a) => finishedCard(a, cb)));
  }
  agents.append(el('h3', { text: 'Merge turn' }));
  for (const t of status.merge_turns) {
    agents.append(el('div', { class: 'team-head team-turn' }, [
      el('span', { text: `${t.branch}: ${t.agent} ${t.active ? `is merging (since ${relTime(t.started_at)})` : 'is waiting'}` }),
      button('Release', () => act('release-turn', { agent: t.agent, branch: t.branch })),
    ]));
  }
  if (!status.merge_turns.length) agents.append(el('p', { class: 'muted', text: 'Nobody is merging.' }));

  const landings = landingsList(status);
  if (landings) agents.append(landings);

  const toggle = (label, key) => {
    const box = el('input', { type: 'checkbox', 'aria-label': label, onChange: (e) => act('settings', { [key]: e.target.checked }) });
    box.checked = status[key];
    return el('label', { class: 'team-toggle' }, [box, label]);
  };
  // merge_strategy is direct or pr (PTM-472); the checkbox shows pr.
  const prToggle = () => {
    const label = 'Pull requests: merges open a PR instead of pushing to the parent branch (for protected branches)';
    const box = el('input', { type: 'checkbox', 'aria-label': label, onChange: (e) => act('settings', { merge_strategy: e.target.checked ? 'pr' : 'direct' }) });
    box.checked = status.merge_strategy === 'pr';
    return el('label', { class: 'team-toggle' }, [box, label]);
  };
  agents.append(el('h3', { text: 'Settings' }),
    toggle('Pause waking: agents cannot start each other', 'wake_paused'),
    toggle('Git workflow: own worktree and branch, one merge at a time', 'git_flow'),
    prToggle());

  // column-reverse keeps the newest message in sight, so messages go in newest first.
  const log = el('div', { class: 'team-log', tabindex: '0', role: 'log', 'aria-label': 'Team messages', onScroll: (e) => { view.scroll = e.target.scrollTop; } },
    messages.slice().reverse().map(messageRow));
  if (!messages.length) log.append(el('p', { class: 'muted', text: 'No messages yet.' }));
  if (view.scroll) requestAnimationFrame(() => requestAnimationFrame(() => { log.scrollTop = view.scroll; }));

  if (![...status.agents, ...finished].some((a) => a.name === view.to)) view.to = '';
  const to = select([['', 'Everyone'], ...status.agents.map((a) => [a.name, a.name]), ...finished.map((a) => [a.name, `${a.name} (finished)`])],
    view.to, (v) => { view.to = v; }, { 'aria-label': 'Send to' });
  const draft = `team:${project}`;
  const form = el('form', {
    class: 'resolve-inline',
    onSubmit: async (e) => {
      e.preventDefault();
      const message = e.target.elements.message.value.trim();
      if (!message) return;
      clearDraft(draft);
      view.scroll = 0;
      if (!await act('send', { to: view.to, message })) {
        const field = document.querySelector(`[data-draft="${draft}"]`);
        if (field && !field.value) field.value = message;
      }
    },
  }, [
    to,
    el('input', { name: 'message', placeholder: 'Message as you', 'aria-label': 'Message', autocomplete: 'off', dataset: { draft } }),
    el('button', { type: 'submit', class: 'btn btn-primary', text: 'Send' }),
  ]);
  container.replaceChildren(el('div', { class: 'team' }, [
    agents,
    el('section', { class: 'team-chat' }, [
      el('h3', { text: 'Messages' }), log, form,
      el('p', { class: 'muted', text: 'A message to one agent wakes it if it is idle, or brings back a finished session. A message to everyone does not.' }),
    ]),
  ]));
}
