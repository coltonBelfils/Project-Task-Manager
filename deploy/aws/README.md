# Hosting ptm's MCP server on AWS

This deploys `ptm` as a multi-user remote MCP server: a Go Lambda function behind a Lambda
Function URL, with the SQLite database on EFS. Each user authenticates with their own API token
and sees only their own projects. Any MCP client that speaks Streamable HTTP (Claude Code, Claude
Desktop, other agents) can then reach your tasks from any machine or cloud session.

```
client ──HTTPS + Bearer ptm_… ──▶ Lambda Function URL ──▶ ptm-lambda (arm64, provided.al2023)
                                                              │ NFS (private VPC, no internet)
                                                              ▼
                                                     EFS: /ptm/ptm.db (journal_mode=delete)
```

## Prerequisites

- AWS CLI v2 with credentials for the target account (`aws configure`, `aws sso login`, or
  `AWS_PROFILE=...`). The credentials need to create CloudFormation stacks, IAM roles, VPC
  resources, EFS, Lambda, CloudWatch log groups and one S3 bucket. Admin access on a personal
  account is simplest.
- Go (the version in `go.mod`), `zip`, `curl`, and for `restore`, `sqlite3` (all present on macOS).

## Deploy

```bash
make aws-deploy                                   # uses your default profile and region
AWS_PROFILE=personal make aws-deploy ARGS="--region us-east-1"
```

The first deploy takes about 3–5 minutes (VPC, EFS and Lambda networking). Later deploys only
update the function. The script:

1. Builds `cmd/ptm-lambda` for linux/arm64 and uploads it to a private bucket
   `ptm-deploy-<account>-<region>`, which it creates if needed. Old builds expire after 30 days.
2. On first deploy, generates an API token for the **bootstrap admin** (handle `admin`, or
   `--admin HANDLE`) and stores it in `deploy/aws/.state/<stack>-<region>.token` (gitignored,
   mode 600). Back it up somewhere safe, such as a password manager. Only the token's SHA-256
   digest is sent to AWS: on every start the function makes sure that admin exists and holds
   that token.
3. Creates or updates the CloudFormation stack (`template.yaml`), then checks `/healthz`, an
   authenticated MCP `ping`, and that the token authenticates as an admin.
4. Prints the MCP URL and the `claude mcp add` command for the admin token.

## Users and tokens

Every project belongs to one user, and each user sees only their own projects. Another user's
project or task is reported as not found. Keys are unique per user, so two people can both have a
`PTM` project. The admin manages accounts through the script, which runs this checkout's
`ptm user` / `ptm token` commands against the deployment with the admin token:

```bash
deploy/aws/ptm-aws.sh user add alice --name "Alice"
deploy/aws/ptm-aws.sh token create --user alice --name laptop   # prints alice's token once
deploy/aws/ptm-aws.sh token list --user alice
deploy/aws/ptm-aws.sh token revoke ptm_1a2b3c4d --user alice     # by prefix or ID
deploy/aws/ptm-aws.sh user update alice --disable                # all her tokens stop working
deploy/aws/ptm-aws.sh user list
# or: make aws-user ARGS="add alice"   make aws-token ARGS="create --user alice"
```

Give each person, and ideally each machine or agent, its own token, so one can be revoked
without touching the others. Tokens can expire (`--ttl 90d`). Anyone with a token can also
manage their own tokens directly:

```bash
export PTM_REMOTE_URL=https://<id>.lambda-url.<region>.on.aws
export PTM_REMOTE_TOKEN_FILE=~/.config/ptm/token
ptm user me
ptm token create --name desktop
```

The admin is a user like any other: their MCP tools show only their own projects. Admin rights
cover account management and the whole-database backup and restore below, not other users'
tasks.

## Using your existing local tasks

A local single-user ptm keeps every project under the built-in user `local`. To move it to the
hosted server and keep using it as yourself:

```bash
make aws-backup                                   # optional: keep a copy of the hosted DB first
make aws-restore ARGS="--replace"                 # upload ~/.local/share/ptm/ptm.db (or --db PATH)
deploy/aws/ptm-aws.sh token create --user local --name laptop
```

Then connect your MCP client with the `local` token. A restore replaces the **whole** hosted
database (all users, tokens and projects), which is why it is admin only and refuses to overwrite
a database with projects or other users unless you pass `--replace`. The bootstrap admin and
token are re-registered on the restored database. If you will be the only user, you can instead
deploy with `--admin local` so the deploy token itself belongs to `local`.

Per-user import and export (moving one user's projects between databases without replacing
everything) is not supported yet.

## Connect a client

```bash
make aws-info            # print the URL plus a JSON client config with the admin token filled in
claude mcp add --transport http --scope user ptm-remote <McpUrl> \
  --header "Authorization: Bearer $(cat ~/.config/ptm/token)"
```

## Operations

| Command | What it does |
|---|---|
| `make aws-deploy` | Build and deploy; rerun after pulling changes to update the function |
| `make aws-user ARGS="..."` / `make aws-token ARGS="..."` | Manage users and tokens as the admin |
| `make aws-backup` | Download `ptm-backup-<stack>-<timestamp>.db.gz` of the whole database (gunzip it to get a normal `ptm.db`) |
| `make aws-restore` | Replace the whole hosted database with a local one; `ARGS=--replace` to overwrite existing data |
| `make aws-info` | Print the endpoint, client config and the logs command |
| `make aws-destroy` | Delete the stack; **the EFS file system with your data is kept** |

Pass options with `ARGS="..."`: `--stack NAME` (to run several deployments), `--region`,
`--reserved-concurrency N`, `--allow-origin https://...`, `--default-project KEY`,
`--admin HANDLE`, `--db PATH`, `--replace`, `--out PATH`, `--yes`. Run
`deploy/aws/ptm-aws.sh help` for details.

To follow logs (one line per request, with the user): `aws logs tail /aws/lambda/ptm-mcp --follow`.

To rotate the admin token: delete the token file and run `make aws-deploy`. A new token is
generated and its digest is registered for the same admin. The old one keeps working until you
revoke it: `token list --user admin` shows both (named `bootstrap`), then
`token revoke <old ID> --user admin`. A revoked token stays revoked across restarts and
redeploys.

## Cost

Built to stay at or near $0 for personal use:

- **Lambda**: the always-free tier (1M requests and 400k GB-seconds a month) covers far more
  than a task tracker uses.
- **Function URL**: free. There's no API Gateway, NAT gateway or load balancer, and the VPC has
  no internet route, so there are no data-processing charges.
- **EFS**: about $0.30 per GB-month for standard storage. A ptm database is a few MB, so this
  rounds to cents. Daily EFS backups (AWS Backup, on by default; turn off with the
  `EnableEfsBackups` parameter) cost a few cents more.
- **S3**: a few MB of build artifacts. **CloudWatch Logs**: one line per request, kept 14 days.

Tokens protect your data, but anyone who finds the URL can still invoke the function and spend
Lambda requests; unauthenticated requests are rejected after a single indexed lookup. Reserved
concurrency (below) caps how much runs at once.

## Design notes

- **Isolation**: the store scopes every query by the authenticated user, and SQLite triggers
  refuse parents, dependencies, references and invalidation rules that cross owners, and any
  parent cycle. A test suite calls every MCP tool, resource and prompt as one user aimed at
  another user's data, and checks that nothing leaks and nothing changes.
- **Auth**: tokens are `ptm_` plus 64 random hex characters. Only SHA-256 digests are stored, in
  the database's `api_tokens` table. CloudFormation and the Lambda environment hold only the
  bootstrap token's digest, so `lambda:GetFunctionConfiguration` access does not reveal a usable
  token. The Function URL's own auth type is `NONE` because MCP clients can't sign SigV4
  requests.
- **Single writer**: SQLite on a network filesystem must not use WAL, so the function runs with
  `PTM_JOURNAL_MODE=delete`, and EFS's POSIX locks serialize writers. The script reserves a
  concurrency of 1 when the account allows it, so only one instance ever runs. New AWS accounts
  often have a total concurrency quota of 10, which leaves nothing to reserve (Lambda keeps 100
  unreserved). In that case it deploys unreserved, and SQLite's locks plus a 5-second busy
  timeout still keep writes safe.
- **Restores across instances**: `PUT /v1/admin/db` writes the upload next to the live file,
  validates it (`integrity_check`, the ptm schema, pending migrations, the bootstrap admin),
  then swaps it in with an atomic rename. Every instance checks the file's inode before each
  request and reopens the database if it changed.
- **Agent feedback** (`ptm_feedback`) is stored in a second SQLite file beside the database on
  EFS (`ptm-feedback.db` next to `ptm.db`, or `$PTM_FEEDBACK_DB`). `GET /v1/admin/db` and
  `PUT /v1/admin/db` do not include it; back it up with
  `curl -H "Authorization: Bearer $PTM_TOKEN" $URL/v1/admin/feedback-db -o ptm-feedback.db.gz`
  (admin only). Read and triage it with `GET /v1/feedback` and `PATCH /v1/feedback/{id}`.
  The EFS daily backups cover both files.
- **Data safety**: the EFS file system has `DeletionPolicy: Retain`, so deleting or replacing the
  stack never deletes your tasks. `restore` never overwrites a database that has projects or
  other users unless you pass `--replace`.
- **Claude.ai custom connectors** require OAuth rather than a static bearer header, which this
  deployment doesn't implement yet. Claude Code and other header-capable clients work today.

## Local equivalent

The same server runs locally (for example behind a Cloudflare Tunnel or Tailscale):

```bash
ptm token create --name laptop > ~/.config/ptm/token   # a token for the local user
ptm mcp --http 127.0.0.1:8788
```
