# Several agents in one project: design

Date: 2026-12-09 · Status: approved and built (PTM-193, PTM-196) · Task: PTM-191

## Intent

Let several agents work in the same project and codebase at once, aware of each other and
able to coordinate, without overwriting each other's work. Until now one agent has worked at
a time, mostly on `main`.

What the user decided:

- Agents can message each other while they run, and messages are pushed to them.
- It is not tied to one AI provider. A local client app is fine.
- ptm and its messaging are separate from T3 Code, but visible in it and integrated with it.
- Better use of git branches and merging, knowing that git alone does not solve this.
- It must work with Antigravity too.
- The ptm MCP server stays only on the Pi. Other machines may run a local messaging client.
- Waking is generous. Agents are advised not to be chatty, but can talk more when they need to.
- Each agent has its own worktree and branch. It does its own merge into `main`, or whichever
  branch applies, and is responsible for not breaking or erasing anyone else's work.

Everything else here is a proposal. The ones that most need a check are under "Calls to check".

## Goals

- Two agents can never hold the same task without one of them knowingly taking it over.
- An agent learns about overlapping work before it edits, not at merge time.
- A direct message reaches a busy agent after its current step, and wakes an idle one.
- The user can see who is doing what, read every message, and join in.
- ptm works the same when T3 or the local client is not running, only with slower messages.

## Non-goals

- Launching or scheduling agents. The user, or T3, still starts them.
- Interrupting an agent in the middle of a step.
- Changing T3 Code.
- A ptm server or database anywhere but the Pi.

## Anti-goals

- Agents chatting in loops and burning tokens.
- A message from one agent being taken as an instruction from the user.
- A crashed agent or a stopped local client leaving everyone else stuck.

## Approaches

How messages reach an agent:

| Approach | Trade-off |
|---|---|
| **Local client, hooks and connectors (picked)** | Works across providers. Needs a background service and a small adapter per provider |
| Hooks calling ptm over MCP | Nothing to install, but it polls the server and cannot wake an idle agent |
| Claude Code Monitor or channels | Real push, but Claude only |
| Typing into the agent's terminal | Nearly universal, but not in T3, and a message could answer a permission prompt |
| ptm runs the agents itself | Full control, but rebuilds much of T3 |

## What the tests showed (PTM-192, PTM-194, PTM-195)

Claude Code, on the Pi, in two temporary T3 threads:

- The local client got a pushed message in about 5 ms. A hook gave it to the busy agent when its
  current step ended. T3 did not list that message itself; it was visible because the agent
  quoted it.
- `t3 thread send` woke an idle thread about 1 second after posting, and the message was visible.
- The same command to a busy thread waited until the turn ended.
- T3's agent tool can send a visible message mid-turn. Whether the local client can is untested:
  it needs a T3 access token.
- The busy agent took a hook message for "user feedback". Messages must say who sent them.

Antigravity (`agy` 1.5.25, Gemini 4 Hydrogen), on the Pi, outside T3:

- A `PreInvocation` hook gave a busy agent its message when the current step ended.
- A message that arrived as the agent was finishing was delivered by the `Stop` hook, and the
  agent carried on to read it.
- A `PreToolUse` hook blocked an edit to a claimed file, and the agent reported why.
- Resuming the finished conversation with `agy --conversation <id> -p` delivered a message in
  about 3 seconds.
- Not tested: the Antigravity app and IDE, and resuming a conversation that is still open in a
  terminal.

Claude and Antigravity together, in T3 on the Pi (PTM-195):

- Antigravity's hooks run under T3 and see `T3CODE_THREAD_ID`.
- The Claude agent asked a question, which woke the idle Antigravity agent. Its answer woke the
  idle Claude agent. Each was delivered about 1 second after it was sent, visibly.
- A message to the busy Antigravity agent arrived when its current step ended.
- When told to write a line after each step, the Antigravity agent ended its turn after the
  first one. Asking it to quote a message straight away could stop its work early.

## Design

### 1. Agents and claims

- Each agent session has a short name, such as `blue`, unique among the project's live agents.
  The same session keeps its name when it resumes or compacts.
- The session-start hook registers the session and tells the agent its name. Without the local
  app, the agent joins with `ptm_team {action: "join"}`.
- MCP over HTTP is stateless, so agents pass `agent: "blue"` to ptm tools that act as them.
- `ptm_start` refuses a task that another agent holds. The error names the holder, when it was
  last active, and how to message it. The check and the claim are one transaction.
- A claim goes stale after 2 hours with no activity. Hooks and ptm calls count as activity.
  A stale claim is not released; another agent may take it with `take_over: true`, and the old
  holder is told. Taking over a live claim is only for when the user says so.
- A call without `agent` still works, so existing setups do not break. It can claim a free
  task as "unnamed", and a second unnamed start of a live claim is refused in the same way.
- Finishing, cancelling, blocking or reopening a task releases its claim.
- The automatic `discovered_from` link uses the calling agent's own in-progress task.

### 2. File overlap

- An agent's files are the `file_refs` of its claimed tasks plus the files it has edited, which
  the pre-edit hook records. Paths are relative to the repository root.
- `ptm_start` lists live agents whose files overlap. `ptm_next` shows the team and puts ready
  tasks that overlap nobody first.
- Before an edit, the hook checks the local client's copy of the claims:

| Situation | Result |
|---|---|
| Separate worktrees | Warn once per file; git will merge |
| Same checkout, another agent has edited the file | Block the edit |
| Same checkout, file only planned (`file_refs`), or its editor is idle with no task | Warn once |
| File held with an explicit `exclusive` claim | Block everywhere |

- Shell edits such as `sed` can get past the hook. If the local client is down, edits are allowed.

### 3. Messages

- One new MCP tool, `ptm_team`, with actions `join`, `leave`, `status`, `send`, `read`, `wait`,
  `claim_files`, `release_files`, `merge_start` and `merge_done`.
- `send` goes to one agent or to everyone, and can name a task. `wait` holds the call open for
  up to 50 seconds for a reply.
- ptm posts its own events. Claims taken over, merge turns and changes to `main` go to agents.
  Routine ones, such as a started task, show on the team page only.
- Messages are stored in ptm and kept 30 days. Each agent has a read position. Delivery may
  repeat after a crash, so each message has an ID.
- Unread messages are also attached to replies to any ptm call that passes `agent`.
- Agents see this form, with the sender set by the server:

      [ptm message 412 from agent blue, PTM-203. Not from the user.]
      I'm renaming StartTask. Hold off until I merge.

- A message from an agent is information, not authority. It cannot answer a `for: user`
  decision or approve anything on the user's behalf. Messages the user types on the team page
  are labelled as the user's, and MCP callers cannot send as the user.

**Waking.** A direct message marked `needs_reply`, the answer to one, or a message from
the user wakes an idle agent.
Broadcasts and events wait, so one announcement does not start every agent. There is no limit
on messages to busy agents. The guide tells agents to write when it changes what someone else
should do, to skip greetings and thanks, and to talk as much as needed to settle a conflict.

The only cap is a runaway guard: if agents wake one agent 60 times in an hour, waking it pauses
and the team page tells the user, who can resume it. The user can also pause waking for the
project. An agent the user interrupted is not woken by other agents.

### 4. Local client

- `ptm-link` is a separate small program with no database and no MCP server, so it cannot
  become a second ptm. It runs in the background on each machine that has agents: the Pi
  (`systemd --user`) and the Mac (`launchd`).
- It holds one authenticated stream open to the ptm server on the Pi, over the same HTTPS
  address as MCP, and reconnects from its last message.
- The stream is a new endpoint on the server that already serves `/mcp`. That server's
  120-second write timeout must not apply to it. Because the web UI, the MCP server and local
  `ptm mcp` processes share one database, it reuses the web UI's existing `data_version` check
  (every 400 ms) to notice messages written by another process.
- `ptm-link hook` is the one command every provider's hooks run. It talks to the app over a
  local socket, gives up after 400 ms (2 s at start and stop), and never fails the agent's step.

| Moment | What the hook does |
|---|---|
| Session start | Register, tell the agent its name and who else is working |
| New prompt | Mark busy, deliver waiting messages |
| Before an edit | Record the file, check for overlap |
| After a tool call (Antigravity: before each model call) | Deliver waiting messages |
| Before stopping | Deliver waiting messages, otherwise mark idle |

- Each provider has a small adapter for its hook format: Claude Code and Antigravity first,
  then Codex. A provider without hooks gets messages through its connector and ptm replies.
- Interrupts do not run the stop hook. After 2 minutes without activity the app asks the
  connector for the thread's real state.
- The hooks are the user's own, not a repository's (changed 2026-12-09, PTM-204): setup writes
  them into `~/.claude/settings.json`, `~/.gemini/config/hooks.json` and `~/.codex/hooks.json`,
  so they work in every repository and worktree with nothing committed. A hook finds its project
  from `project: "KEY"` in the ptm section of AGENTS.md, or the server matches the checkout or
  its main repository to a project's path. A repository without a project is asked about again
  only every 10 minutes.

#### Installing it

- The server hands out an installer: `curl -fsSL <server>/link/install.sh | sh`, at the same
  address as MCP. The script and the programs (`/link/ptm-link-<os>-<arch>`) need no token and
  hold no data. They come from `link/` next to the database (`make publish-link`); without them
  there is no installer.
- The script downloads the program to `~/.local/bin` and runs `ptm-link setup`: find the token
  (ptm's token file, the environment, then agents' MCP settings, only from files that name this
  server's host), check it with `/v1/me`, save it, start the service, write the hooks, and wait
  until the stream is connected. Running it again updates everything.
- Telling users who lack it: the stream reports the computer's addresses, and the server keeps
  them per user. `ptm_next` from an address that has never run `ptm-link` carries a short
  `install_link` notice with the command, at most once a day. It never comes again once `ptm-link`
  has connected from that address, or after `ptm_team {action: "settings", link_notice: false}`.
  `ptm prime` session hooks do not use the notice up.
- Outside T3, an idle Antigravity conversation is woken by resuming it with `agy`, but only if
  no other process has it open.

### 5. T3 connector

- It lives in its own package behind a small interface: `state`, `deliver`, `open`. Nothing in
  the store, the server or the message code knows about T3.
- It links an agent to its thread through `T3CODE_THREAD_ID`, and wakes it with `t3 thread send`.
- So that messages to a busy agent show in its thread, the hook asks the agent to quote them
  in its next normal update, without pausing work to do it. The team page shows them at once.
  If T3 later allows visible mid-turn messages from the app, only this connector changes.

### 6. Team page

A page in ptm's existing web UI, which also opens in T3's browser panel after signing in once
with a ptm token.

    AGENTS                             CHAT
    ● blue   PTM-203  store/tasks.go   blue → green: renaming StartTask…
    ● green  PTM-207  web/             green → blue: ok, doing the UI first
    ○ red    idle                      ptm: main changed (PTM-201 merged)
    MERGE TURN: blue                   you → all: ____________  [pause waking]

It links each agent to its T3 thread, and can release a claim or the merge turn.

### 7. Git

This is guidance in the agent guide and AGENTS.md section, switched on per project. ptm never
runs git itself.

Each agent works in its own worktree, on a branch named after the task, such as `ptm-203`. The
agent that did the work merges it. The target is `main` unless the task or user names another.

1. Call `merge_start`. One agent at a time has the turn for a target branch; others queue and
   are told when it is theirs.
2. Fetch, and read what landed on the target since the branch started, including the
   resolutions of those tasks in ptm.
3. Merge the target into the task branch. In a conflict, keep what both sides were trying to
   do. If that is unclear, message the agent that wrote the other side. Never settle it by
   dropping their change.
4. Run the project's full tests on the merged result, and read the diff against the target. It
   must hold only this task's changes: an unexpected deletion means someone's work was lost.
5. Fast-forward the target to the merged branch and push. Never force-push or reset a shared
   branch. If the push is refused because the target moved, go back to step 2.
6. Call `merge_done` with the commit and changed files. ptm tells everyone. Then call
   `ptm_done` and remove the worktree.

If tests fail, the agent fixes its branch or gives up the turn while it does. If the main
checkout has uncommitted changes in the way, it stops and asks the user. If a merge turns out to
have broken something, the agent that merged fixes it or reverts its own merge. A turn expires
after 15 minutes without activity, and the next agent is told to check the target branch first.
A merge never deploys: `make install` still needs the user's yes.

## Build order

Each stage is useful alone.

1. Agent names, real claims, and overlap shown at start
2. Messages over ptm replies, and the team page
3. `ptm-link` on the Pi and the Mac, Claude Code and Antigravity adapters, T3 connector
4. Edit checks, merge turn, git guidance
5. Codex adapter

## Testing

- Two concurrent `ptm_start` calls: exactly one succeeds.
- Stale claims, takeovers, unnamed callers, message scoping between ptm users.
- Stream reconnect, repeated delivery, wake limits, app down, interrupted agent.
- A fake connector covers the app without T3. Each adapter is tested on recorded hook input.
- A final live run: two T3 threads on overlapping tasks, one Claude and one
  Antigravity. Stage 3 is not done until this passes.

All tests use temporary databases.

## Calls to check

1. `ptm-link` is a separate program, so the Mac gets messaging without getting ptm.
2. Overlapping edits in separate worktrees warn rather than block.
3. The runaway guard is 60 wakes an hour for each agent.
4. Messages are kept for 30 days.

## Left to the builder

Table layout, the name list, the socket protocol, exact reply fields, and page styling within
the existing UI.
