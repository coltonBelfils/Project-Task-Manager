# ptm-link updates itself from the server

Date: 2026-12-09. Epic PTM-221.

## Why

The user does not want to rerun the ptm-link install command on every computer after each new
build. ptm-link should keep itself current with what the server publishes.

## Goals and non-goals

- Goal: every running ptm-link moves to the published build for its OS and architecture without
  anyone touching the computer, soon after `make publish-link`.
- Goal: a ptm-link too old to do this is flagged, so the user knows to reinstall it once.
- Non-goal: versioning, channels or rollbacks. The published file is the version.
- Anti-goal: running anything that did not come from the user's own ptm server, or that does not
  match the hash the server stated.

## Approaches

1. **Offer on the live stream (chosen).** ptm-link already holds one stream to the server. It
   sends its OS and architecture; the server answers with the published build's SHA-256 on
   connect and when the file changes. Immediate, no extra traffic.
2. Periodic polling by ptm-link: slower, duplicates the stream.
3. Notify only: keeps the manual step the user wants gone.

## Design

- `GET /v1/team/stream?os=&arch=`: the server sends `{type: "update", update: {file, sha256}}`
  with the first keep-alive and whenever the published file's hash changes (checked every 15 s,
  cached by size and mtime). A stream without `os` is an old ptm-link: counted as outdated.
- ptm-link compares the offer with the SHA-256 of its own executable. If different: download
  `/link/<file>` from the same server, verify the hash, write it next to the executable and rename
  it over, run `<new> hooks` to refresh agent hooks, then restart in place with `exec` (same PID,
  so systemd and launchd see nothing). Network failures are retried three times; a wrong hash or
  an HTTP error is not.
- Opt-out per computer: `~/.config/ptm/link-no-update` or `$PTM_LINK_NO_UPDATE`; also off for a
  program run from the temp directory (`go run`).
- MCP: `ptm_next` leads with an `update_link` notice and `ptm_team ping` reports "connected, but
  outdated" while an old ptm-link is connected from the caller's computer.

## Left to the builder

Log wording, retry timing, and the size cap on downloads (128 MiB).

## Draining before the restart (PTM-449)

The restart execs the new program, which drops in-memory API worker conversations and
uncollected results and would orphan script processes. So after the download, `ptm-link`
refuses `script.run` and `runner.launch` with `LINK_UPDATING`, and restarts only once no link
command is in flight and its in-process runners have nothing running or uncollected. After 35
minutes it cancels what is left first. The orchestrator keeps a refused run `queued` and
launches it on a later tick; it is not a failed attempt.
