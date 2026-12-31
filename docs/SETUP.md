# Set up ptm in a repository

Do this when the user asks you to set up, install or refresh ptm in a repository. It is safe to repeat. You write the files; all you need is this MCP connection. Don't install or run a `ptm` command.

1. **Project.** Call `ptm_project {action: "list"}`. If this repository has no project yet, agree on a key with the user and call `ptm_project {action: "create", key, name}`. Use that key wherever this text says `{{PROJECT}}`.
2. **AGENTS.md** in the repository root. Put the block under "AGENTS.md section" in it, markers included:
   - If the markers `<!-- ptm:start -->` and `<!-- ptm:end -->` are there, replace everything from one to the other.
   - If there is a ptm section without markers, replace its standard text and keep anything written for this repository.
   - Otherwise add the block at the end, creating the file if needed.
   - If the repository has a `CLAUDE.md` that does not include AGENTS.md, add a line `@AGENTS.md` to it.
3. **Skills.** Replace every existing copy of each bundled skill (`ptm/SKILL.md`, `engineering-craft/SKILL.md`, `ui-ux-craft/SKILL.md`) in the repository's skill folders (`.agents/skills`, `.claude/skills`, `.codex/skills`) with the text under the skill sections below. For any skill not yet present in the repository, create it under `.agents/skills/<skill>/SKILL.md`.
4. **Remove what older versions of ptm left.**
   - Delete hooks whose command runs `ptm prime` from `.claude/settings.json`, `.claude/settings.local.json` and `.agents/hooks.json`. Leave all other hooks and settings alone. You don't need a replacement: the server's instructions and AGENTS.md already tell agents to call `ptm_next`. (The command is retired and does nothing, so a hook you miss is harmless.)
<!-- remote:start -->
   - This ptm server is hosted, so nothing in the repository may depend on a `ptm` command. If `.mcp.json` or `.codex/config.toml` has a `ptm` server that runs the command `ptm`, it would use a different, local database. Remove that entry if the hosted connection is configured outside the repository; otherwise ask the user. Never write an API token into a repository file.
<!-- remote:end -->

Team messages need nothing in the repository: `ptm-link`, which the user installs on their computer, brings its own hooks. Remove older hooks that run `ptm-link hook` from the repository's settings files.

Then tell the user which files you changed, and that open agent sessions need a restart to read them. Don't commit unless they ask.

## AGENTS.md section

````markdown
<!-- ptm:start -->
{{SNIPPET}}
<!-- ptm:end -->
````

## Skill file (`ptm/SKILL.md`)

````markdown
{{SKILL}}
````

## Skill file (`engineering-craft/SKILL.md`)

````markdown
{{ENGINEERING_CRAFT_SKILL}}
````

## Skill file (`ui-ux-craft/SKILL.md`)

````markdown
{{UI_UX_CRAFT_SKILL}}
````
