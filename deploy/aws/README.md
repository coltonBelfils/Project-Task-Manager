# Hosting ptm's MCP server on AWS

This deploys `ptm` as a remote MCP server: a Go Lambda function behind a Lambda Function URL, with
the SQLite database on EFS and bearer-token authentication. Any MCP client that speaks Streamable
HTTP (Claude Code, Claude Desktop, other agents) can then share one task database from any machine
or cloud session.

```
client ──HTTPS + Bearer token──▶ Lambda Function URL ──▶ ptm-lambda (arm64, provided.al2023)
                                                              │ NFS (private VPC, no internet)
                                                              ▼
                                                     EFS: /ptm/ptm.db (journal_mode=delete)
```

## Prerequisites

- AWS CLI v2 with credentials for the target account (`aws configure`, `aws sso login`, or
  `AWS_PROFILE=...`). The credentials need to create CloudFormation stacks, IAM roles, VPC
  resources, EFS, Lambda, CloudWatch log groups and one S3 bucket. Admin access on a personal
  account is simplest.
- Go (the version in `go.mod`), `zip`, `curl`, and for `seed`, `sqlite3` (all present on macOS).

## Deploy

```bash
make aws-deploy                                   # uses your default profile and region
AWS_PROFILE=personal make aws-deploy ARGS="--region us-east-1"
```

The first deploy takes about 3–5 minutes (VPC, EFS and Lambda networking). Later deploys only
update the function. The script:

1. Builds `cmd/ptm-lambda` for linux/arm64 and uploads it to a private bucket
   `ptm-deploy-<account>-<region>`, which it creates if needed. Old builds expire after 30 days.
2. Generates a random bearer token on first deploy and stores it in
   `deploy/aws/.state/<stack>-<region>.token` (gitignored, mode 600). Back it up somewhere safe,
   such as a password manager.
3. Creates or updates the CloudFormation stack (`template.yaml`), then checks `/healthz` and an
   authenticated MCP `ping`.
4. Prints the MCP URL and the `claude mcp add` command.

Then upload your existing tasks and connect a client:

```bash
make aws-seed            # snapshot ~/.local/share/ptm/ptm.db (or $PTM_DB) and upload it
make aws-info            # print the URL plus a JSON client config with the token filled in
claude mcp add --transport http --scope user ptm-remote <McpUrl> \
  --header "Authorization: Bearer $(cat deploy/aws/.state/ptm-<region>.token)"
```

## Operations

| Command | What it does |
|---|---|
| `make aws-deploy` | Build and deploy; rerun after pulling changes to update the function |
| `make aws-seed` | Upload your local database; refuses to overwrite a non-empty hosted DB unless `ARGS=--replace` |
| `make aws-backup` | Download `ptm-backup-<stack>-<timestamp>.db.gz` (gunzip it to get a normal `ptm.db`) |
| `make aws-info` | Print the endpoint, client config and the logs command |
| `make aws-destroy` | Delete the stack; **the EFS file system with your data is kept** |

Pass options with `ARGS="..."`: `--stack NAME` (to run several deployments), `--region`,
`--reserved-concurrency N`, `--allow-origin https://...`, `--default-project KEY`, `--db PATH`,
`--replace`, `--out PATH`, `--yes`. Run `deploy/aws/ptm-aws.sh help` for details.

To follow logs: `aws logs tail /aws/lambda/ptm-mcp --follow`.

To rotate the token: delete the token file and run `make aws-deploy`. A new token is generated
and old clients stop working until you update them. To accept two tokens during a rotation, put
both in the token file, comma separated.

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

The token secures the URL, but anyone who finds it can still invoke the function and spend
Lambda requests. Reserved concurrency (below) caps how much runs at once.

## Design notes

- **Single writer**: SQLite on a network filesystem must not use WAL, so the function runs with
  `PTM_JOURNAL_MODE=delete`, and EFS's POSIX locks serialize writers. The script reserves a
  concurrency of 1 when the account allows it, so only one instance ever runs. New AWS accounts
  often have a total concurrency quota of 10, which leaves nothing to reserve (Lambda keeps 100
  unreserved). In that case it deploys unreserved, and SQLite's locks plus a 5-second busy
  timeout still keep writes safe.
- **Restores across instances**: `PUT /admin/db` writes the upload next to the live file,
  validates it (`integrity_check`, the ptm schema, pending migrations), then swaps it in with an
  atomic rename. Every instance checks the file's inode before each request and reopens the
  database if it changed.
- **Data safety**: the EFS file system has `DeletionPolicy: Retain`, so deleting or replacing the
  stack never deletes your tasks. The ptm `seed` command never overwrites a database that has
  projects unless you pass `--replace`.
- **Auth**: tokens are compared in constant time against SHA-256 digests. The Function URL's
  own auth type is `NONE` because MCP clients can't sign SigV4 requests. The token is stored as a
  NoEcho CloudFormation parameter and a Lambda environment variable (encrypted at rest with the
  AWS-managed key), so anyone with `lambda:GetFunctionConfiguration` in the account can read it.
- **Claude.ai custom connectors** require OAuth rather than a static bearer header, which this
  deployment doesn't implement yet. Claude Code and other header-capable clients work today.

## Local equivalent

The same server runs locally (for example behind a Cloudflare Tunnel or Tailscale):

```bash
PTM_MCP_TOKENS="$(openssl rand -hex 32)" ptm mcp --http 127.0.0.1:8788
```
