# Set up ptm in a repository

Do this when the user asks you to set up, install or refresh ptm in a repository. It is safe to repeat. You write the files; all you need is this MCP connection. Don't install or run a `ptm` command.

1. **Project.** Call `ptm_project {action: "list"}`. If this repository has no project yet, agree on a key with the user and call `ptm_project {action: "create", key, name}`. Use that key wherever this text says `{{PROJECT}}`.
2. **AGENTS.md** in the repository root. Put the block under "AGENTS.md section" in it, markers included:
   - If the markers `<!-- ptm:start -->` and `<!-- ptm:end -->` are there, replace everything from one to the other.
   - If there is a ptm section without markers, replace its standard text and keep anything written for this repository.
   - Otherwise add the block at the end, creating the file if needed.
   - If the repository has a `CLAUDE.md` that does not include AGENTS.md, add a line `@AGENTS.md` to it.
3. **Skill.** Replace every existing `ptm/SKILL.md` in the repository's skill folders (`.agents/skills`, `.claude/skills`, `.codex/skills`) with the text under "Skill file". If there is none, create `.agents/skills/ptm/SKILL.md`.
<!-- remote:start -->
4. **Remove what needs a local ptm.** This ptm server is hosted, so nothing in the repository may depend on a `ptm` command:
   - Delete hooks whose command runs `ptm prime` from `.claude/settings.json`, `.claude/settings.local.json` and `.agents/hooks.json`. Leave all other hooks and settings alone. You don't need a replacement: the server's instructions and AGENTS.md already tell agents to call `ptm_next`.
   - If `.mcp.json` or `.codex/config.toml` has a `ptm` server that runs the command `ptm`, it would use a different, local database. Remove that entry if the hosted connection is configured outside the repository; otherwise ask the user. Never write an API token into a repository file.
<!-- remote:end -->

If agents work together here, also add the hooks under "Team message hooks".

Then tell the user which files you changed, and that open agent sessions need a restart to read them. Don't commit unless they ask.

## Team message hooks

These let `ptm-link`, a small program on the user's machine, hand agents messages while they work and check their edits against other agents' files. Add them if the user wants agents to work together here, or if `command -v ptm-link` finds it on this machine. Without `ptm-link` they do nothing. They replace none of the existing hooks: merge each event's entries into the file, and replace only older entries that run `ptm-link hook`. Git worktrees get these files only once they are committed, so tell the user that.

`.claude/settings.json`:

````json
{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "if command -v ptm-link >/dev/null; then ptm-link hook claude -p {{PROJECT}}; fi",
            "timeout": 5
          }
        ]
      }
    ],
    "UserPromptSubmit": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "if command -v ptm-link >/dev/null; then ptm-link hook claude -p {{PROJECT}}; fi",
            "timeout": 5
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "matcher": "Edit|Write|MultiEdit|NotebookEdit",
        "hooks": [
          {
            "type": "command",
            "command": "if command -v ptm-link >/dev/null; then ptm-link hook claude -p {{PROJECT}}; fi",
            "timeout": 5
          }
        ]
      }
    ],
    "PostToolUse": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "if command -v ptm-link >/dev/null; then ptm-link hook claude -p {{PROJECT}}; fi",
            "timeout": 5
          }
        ]
      }
    ],
    "Stop": [
      {
        "hooks": [
          {
            "type": "command",
            "command": "if command -v ptm-link >/dev/null; then ptm-link hook claude -p {{PROJECT}}; fi",
            "timeout": 5
          }
        ]
      }
    ]
  }
}
````

`.agents/hooks.json` (Antigravity):

````json
{
  "ptm-link": {
    "PreInvocation": [
      {
        "type": "command",
        "command": "if command -v ptm-link >/dev/null; then ptm-link hook antigravity -p {{PROJECT}}; else echo '{}'; fi",
        "timeout": 5
      }
    ],
    "PreToolUse": [
      {
        "matcher": "*",
        "hooks": [
          {
            "type": "command",
            "command": "if command -v ptm-link >/dev/null; then ptm-link hook antigravity -p {{PROJECT}}; else echo '{\"decision\":\"allow\"}'; fi",
            "timeout": 5
          }
        ]
      }
    ],
    "Stop": [
      {
        "type": "command",
        "command": "if command -v ptm-link >/dev/null; then ptm-link hook antigravity -p {{PROJECT}}; else echo '{\"decision\":\"\"}'; fi",
        "timeout": 5
      }
    ]
  }
}
````

`.codex/hooks.json` (Codex): the same as for Claude Code, with `hook codex` in the commands, the `PreToolUse` matcher `apply_patch|Edit|Write`, and one more event, `Interrupt`, like `Stop`.

## AGENTS.md section

````markdown
<!-- ptm:start -->
{{SNIPPET}}
<!-- ptm:end -->
````

## Skill file

````markdown
{{SKILL}}
````
