#!/usr/bin/env bash
# Deploy and operate the hosted ptm MCP server on AWS (Lambda + Function URL + EFS).
#
# Uses only the AWS CLI v2 with whatever credentials it is configured with (AWS_PROFILE,
# AWS_ACCESS_KEY_ID/..., SSO). Run `deploy/aws/ptm-aws.sh help` for commands.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
TEMPLATE="$SCRIPT_DIR/template.yaml"
STATE_DIR="$SCRIPT_DIR/.state"
BUILD_DIR="$SCRIPT_DIR/.build"

STACK="${PTM_STACK:-ptm}"
REGION=""
RESERVED=""
REPLACE=0
OUT=""
ORIGINS="${PTM_MCP_ALLOWED_ORIGINS:-}"
DEFAULT_PROJECT="${PTM_REMOTE_PROJECT:-}"
LOCAL_DB="${PTM_DB:-$HOME/.local/share/ptm/ptm.db}"
ADMIN="${PTM_BOOTSTRAP_ADMIN:-admin}"
YES=0
PASSTHROUGH=()
# macOS sets TMPDIR with a trailing slash; normalize it so paths have no "//".
TMPDIR_CLEAN="${TMPDIR:-/tmp}"
TMPDIR_CLEAN="${TMPDIR_CLEAN%/}"

usage() {
  cat <<'EOF'
Usage: deploy/aws/ptm-aws.sh <command> [options]

Commands:
  deploy    Build the Lambda, upload it, and create/update the CloudFormation stack.
            On first deploy, generates the bootstrap admin's API token (kept in
            deploy/aws/.state/; only its SHA-256 digest is sent to AWS).
  user ...  Run `ptm user ...` against the deployment as the admin, e.g. `user add alice`.
  token ... Run `ptm token ...` against the deployment as the admin, e.g.
            `token create --user alice --name laptop` (prints the new token once).
  backup    Download a gzip snapshot of the whole hosted database (all users).
  restore   Replace the whole hosted database (all users, tokens and projects) with a local
            ptm database. Refuses to overwrite one with data unless --replace.
  info      Print the MCP URL and the admin's client configuration (includes the token).
  destroy   Delete the stack. The EFS file system (your data) is retained.
  help      Show this help.

Options:
  --stack NAME              Stack name (default: ptm, or $PTM_STACK)
  --region REGION           AWS region (default: $AWS_REGION, $AWS_DEFAULT_REGION, or the CLI profile's)
  --reserved-concurrency N  deploy: reserve N concurrent executions (default: 1 when the account
                            quota allows it, else 0 = unreserved)
  --allow-origin ORIGINS    deploy: comma-separated browser Origins to allow (default: none)
  --default-project KEY     deploy: default project for tools called without project/cwd
  --admin HANDLE            deploy: handle of the bootstrap admin (default: admin, or
                            $PTM_BOOTSTRAP_ADMIN). Use "local" to give the token to the user who
                            owns a restored local database's projects.
  --db PATH                 restore: local database (default: $PTM_DB or ~/.local/share/ptm/ptm.db)
  --replace                 restore: overwrite a hosted database that already has data
  --out PATH                backup: output file (default: ./ptm-backup-<stack>-<timestamp>.db.gz)
  --yes                     destroy: skip the confirmation prompt

Use AWS_PROFILE=<profile> to pick credentials, e.g.:
  AWS_PROFILE=personal deploy/aws/ptm-aws.sh deploy --region us-east-1
  deploy/aws/ptm-aws.sh user add alice
  deploy/aws/ptm-aws.sh token create --user alice --name laptop
EOF
}

CLEANUP=()
cleanup() {
  if ((${#CLEANUP[@]})); then
    rm -rf "${CLEANUP[@]}"
  fi
}
trap cleanup EXIT

die() { echo "error: $*" >&2; exit 1; }
note() { echo "==> $*" >&2; }

need() {
  command -v "$1" >/dev/null 2>&1 || die "$1 is required but not installed${2:+ ($2)}"
}

resolve_region() {
  if [[ -z "$REGION" ]]; then
    REGION="${AWS_REGION:-${AWS_DEFAULT_REGION:-}}"
  fi
  if [[ -z "$REGION" ]]; then
    REGION="$(aws configure get region 2>/dev/null || true)"
  fi
  [[ -n "$REGION" ]] || die "no AWS region: pass --region or set AWS_REGION"
  export AWS_REGION="$REGION" AWS_DEFAULT_REGION="$REGION"
}

check_aws() {
  need aws "https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html"
  resolve_region
  ACCOUNT="$(aws sts get-caller-identity --query Account --output text 2>/dev/null)" \
    || die "AWS credentials are not working (aws sts get-caller-identity failed). Configure them with 'aws configure' or 'aws sso login', or set AWS_PROFILE."
  note "AWS account $ACCOUNT, region $REGION, stack $STACK"
}

token_file() { echo "$STATE_DIR/$STACK-$REGION.token"; }

read_token() {
  local f
  f="$(token_file)"
  [[ -s "$f" ]] || die "no token at $f: run 'deploy' first (or restore the token file you saved)"
  tr -d '[:space:]' <"$f"
}

# ensure_token creates the bootstrap admin's API token on first deploy. Tokens from before
# multi-user support (not ptm_...) are set aside: the server no longer accepts them.
ensure_token() {
  local f
  f="$(token_file)"
  if [[ -s "$f" ]] && [[ "$(tr -d '[:space:]' <"$f")" != ptm_* ]]; then
    mv "$f" "$f.legacy"
    note "moved a pre-multi-user token aside to $f.legacy"
  fi
  if [[ ! -s "$f" ]]; then
    mkdir -p "$STATE_DIR"
    chmod 700 "$STATE_DIR"
    (umask 077 && printf 'ptm_%s\n' "$(random_hex)" >"$f")
    note "generated the bootstrap admin token in $f"
  fi
}

# token_sha256 prints the SHA-256 digest of the admin token: all AWS ever stores.
token_sha256() {
  local tok
  tok="$(read_token)"
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s' "$tok" | sha256sum | cut -d' ' -f1
  else
    printf '%s' "$tok" | shasum -a 256 | cut -d' ' -f1
  fi
}

random_hex() {
  if command -v openssl >/dev/null 2>&1; then
    openssl rand -hex 32
  else
    od -An -N32 -tx1 /dev/urandom | tr -d ' \n'
  fi
}

stack_output() {
  aws cloudformation describe-stacks --stack-name "$STACK" \
    --query "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text 2>/dev/null || true
}

base_url() {
  local url
  url="$(stack_output BaseUrl)"
  [[ -n "$url" && "$url" != "None" ]] || die "stack $STACK not found in $REGION (run 'deploy' first)"
  echo "${url%/}"
}

# auth_header_file writes the Authorization header to a private temp file (path in $HDR) so
# the token never appears in a process list; it is removed on exit.
auth_header_file() {
  local token
  token="$(read_token)"
  HDR="$(mktemp "${TMPDIR_CLEAN}/ptm-auth.XXXXXX")"
  chmod 600 "$HDR"
  CLEANUP+=("$HDR")
  printf 'Authorization: Bearer %s\n' "$token" >"$HDR"
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

ensure_bucket() {
  BUCKET="ptm-deploy-$ACCOUNT-$REGION"
  if ! aws s3api head-bucket --bucket "$BUCKET" >/dev/null 2>&1; then
    note "creating artifact bucket s3://$BUCKET"
    if [[ "$REGION" == "us-east-1" ]]; then
      aws s3api create-bucket --bucket "$BUCKET" >/dev/null
    else
      aws s3api create-bucket --bucket "$BUCKET" \
        --create-bucket-configuration "LocationConstraint=$REGION" >/dev/null
    fi
    aws s3api put-public-access-block --bucket "$BUCKET" --public-access-block-configuration \
      BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
    # Lambda copies the code at deploy time, so old artifacts are only kept briefly.
    aws s3api put-bucket-lifecycle-configuration --bucket "$BUCKET" --lifecycle-configuration \
      '{"Rules":[{"ID":"expire-artifacts","Status":"Enabled","Filter":{"Prefix":"ptm-lambda/"},"Expiration":{"Days":30},"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":1}}]}'
  fi
}

build_lambda() {
  need go "https://go.dev/dl/"
  need zip
  note "building ptm-lambda for linux/arm64"
  rm -rf "$BUILD_DIR"
  mkdir -p "$BUILD_DIR"
  (cd "$REPO_ROOT" && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w -buildid=" -o "$BUILD_DIR/bootstrap" ./cmd/ptm-lambda)
  (cd "$BUILD_DIR" && zip -q -X -9 function.zip bootstrap)
  CODE_KEY="ptm-lambda/$(sha256 "$BUILD_DIR/bootstrap").zip"
}

choose_reserved_concurrency() {
  if [[ -n "$RESERVED" ]]; then
    [[ "$RESERVED" =~ ^[0-9]+$ ]] || die "--reserved-concurrency must be a non-negative integer"
    return
  fi
  local current unreserved
  current="$(aws lambda get-function-concurrency --function-name "$STACK-mcp" \
    --query ReservedConcurrentExecutions --output text 2>/dev/null || true)"
  if [[ "$current" =~ ^[0-9]+$ ]]; then
    RESERVED="$current"
    return
  fi
  unreserved="$(aws lambda get-account-settings --query AccountLimit.UnreservedConcurrentExecutions --output text)"
  # Lambda keeps at least 100 executions unreserved, so reserving one needs 101 available.
  if [[ "$unreserved" =~ ^[0-9]+$ ]] && ((unreserved >= 101)); then
    RESERVED=1
  else
    RESERVED=0
    note "account concurrency quota ($unreserved unreserved) is too low to reserve any; deploying unreserved."
    note "SQLite on EFS still serializes writers with file locks. Request a quota increase to pin one writer later."
  fi
}

# print_client_config prints client setup; with "show-token" it inlines the token in the JSON
# example (used by `info`), otherwise it points at the token file.
print_client_config() {
  local mcp_url token
  mcp_url="$(base_url)/mcp"
  token="<contents of $(token_file)>"
  [[ "${1:-}" == "show-token" ]] && token="$(read_token)"
  cat <<EOF

ptm MCP endpoint: $mcp_url
Admin token:      $(token_file)

Claude Code (all your projects):
  claude mcp add --transport http --scope user ptm-remote $mcp_url --header "Authorization: Bearer \$(cat $(token_file))"

Any MCP client that takes JSON config (e.g. .mcp.json):
  {
    "mcpServers": {
      "ptm-remote": {
        "type": "http",
        "url": "$mcp_url",
        "headers": { "Authorization": "Bearer $token" }
      }
    }
  }

Keep the token secret: anyone holding it can act as that user. Give each person (and each
machine) its own token:
  deploy/aws/ptm-aws.sh user add alice
  deploy/aws/ptm-aws.sh token create --user alice --name laptop
Each user sees only their own projects.
EOF
}

cmd_deploy() {
  check_aws
  ensure_token
  build_lambda
  ensure_bucket
  if aws s3api head-object --bucket "$BUCKET" --key "$CODE_KEY" >/dev/null 2>&1; then
    note "artifact s3://$BUCKET/$CODE_KEY already uploaded"
  else
    note "uploading s3://$BUCKET/$CODE_KEY"
    aws s3 cp --only-show-errors "$BUILD_DIR/function.zip" "s3://$BUCKET/$CODE_KEY"
  fi
  choose_reserved_concurrency

  note "deploying CloudFormation stack $STACK (first deploy takes ~3-5 minutes: VPC, EFS, Lambda)"
  aws cloudformation deploy \
    --template-file "$TEMPLATE" \
    --stack-name "$STACK" \
    --capabilities CAPABILITY_IAM \
    --no-fail-on-empty-changeset \
    --tags app=ptm \
    --parameter-overrides \
    "CodeBucket=$BUCKET" \
    "CodeKey=$CODE_KEY" \
    "BootstrapTokenSha256=$(token_sha256)" \
    "BootstrapAdmin=$ADMIN" \
    "ReservedConcurrency=$RESERVED" \
    "AllowedOrigins=$ORIGINS" \
    "DefaultProject=$DEFAULT_PROJECT" ||
    die "stack deploy failed; see the CloudFormation console events for $STACK in $REGION"

  smoke_test
  print_client_config
  cat <<'EOF'
Run 'make aws-info' to print the JSON config with the token filled in.
EOF
}

smoke_test() {
  need curl
  local base code
  base="$(base_url)"
  note "checking $base/healthz"
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    code="$(curl -s -o /dev/null -w '%{http_code}' "$base/healthz" || true)"
    [[ "$code" == "200" ]] && break
    sleep 3
  done
  [[ "$code" == "200" ]] || die "health check failed (HTTP $code); check logs: aws logs tail $(stack_output LogGroupName) --since 10m"

  auth_header_file
  code="$(curl -s -o /dev/null -w '%{http_code}' -X POST -H @"$HDR" -H 'Content-Type: application/json' \
    --data '{"jsonrpc":"2.0","id":1,"method":"ping"}' "$base/mcp" || true)"
  [[ "$code" == "200" ]] || die "authenticated MCP ping failed (HTTP $code); check logs: aws logs tail $(stack_output LogGroupName) --since 10m"
  local me
  me="$(curl -s -H @"$HDR" "$base/v1/me" || true)"
  [[ "$me" == *'"is_admin":true'* ]] ||
    die "the bootstrap token does not authenticate as an admin: $me (was the admin demoted or its token revoked?)"
  note "deployed and healthy"
}

cmd_restore() {
  need curl
  need gzip
  need sqlite3 "ships with macOS; on Linux install the sqlite3 package"
  check_aws
  [[ -f "$LOCAL_DB" ]] || die "local database not found at $LOCAL_DB (use --db PATH)"
  local base tmpdir snap resp code size url
  base="$(base_url)"
  tmpdir="$(mktemp -d "${TMPDIR_CLEAN}/ptm-restore.XXXXXX")"
  CLEANUP+=("$tmpdir")
  snap="$tmpdir/ptm.db"

  note "snapshotting $LOCAL_DB"
  # VACUUM INTO only reads the source. Not -readonly: a read-only connection cannot open a
  # WAL database whose -shm file is absent (no process has it open), and ptm uses WAL locally.
  sqlite3 -cmd ".timeout 10000" "$LOCAL_DB" "VACUUM INTO '$snap'"
  gzip -9 "$snap"
  size="$(wc -c <"$snap.gz" | tr -d ' ')"
  # Function URL payloads are capped at 6 MB and binary bodies are base64-encoded (+33%).
  if ((size > 4400000)); then
    die "compressed snapshot is $size bytes, over the ~4.4 MB a Lambda Function URL accepts"
  fi

  url="$base/v1/admin/db"
  ((REPLACE)) && url="$url?replace=1"
  auth_header_file
  note "uploading $size bytes to $url"
  resp="$tmpdir/resp.json"
  code="$(curl -s -o "$resp" -w '%{http_code}' -X PUT -H @"$HDR" -H 'Content-Type: application/gzip' \
    --data-binary @"$snap.gz" "$url" || true)"
  if [[ "$code" == "409" ]]; then
    cat "$resp" >&2
    echo >&2
    die "the hosted database already has data. Download a backup first ('backup'), then rerun with --replace."
  fi
  [[ "$code" == "200" ]] || { cat "$resp" >&2; echo >&2; die "restore failed (HTTP $code)"; }
  note "restored: $(cat "$resp")"
  if ! grep -q '"caller_token_valid":true' "$resp"; then
    note "warning: the admin token in $(token_file) does not authenticate against the restored"
    note "database (its '$ADMIN' account is disabled or demoted there, or the token was revoked)."
  fi
  note "projects keep their owners from the uploaded database. Projects from a local single-user"
  note "ptm belong to the user 'local'; to use them remotely, create a token for that user:"
  note "  deploy/aws/ptm-aws.sh token create --user local --name laptop"
}

cmd_backup() {
  need curl
  check_aws
  local base code
  base="$(base_url)"
  [[ -n "$OUT" ]] || OUT="ptm-backup-$STACK-$(date +%Y%m%d-%H%M%S).db.gz"
  auth_header_file
  code="$(curl -s -o "$OUT" -w '%{http_code}' -H @"$HDR" "$base/v1/admin/db" || true)"
  if [[ "$code" != "200" ]]; then
    cat "$OUT" >&2 2>/dev/null || true
    rm -f "$OUT"
    die "backup failed (HTTP $code)"
  fi
  note "saved $OUT ($(wc -c <"$OUT" | tr -d ' ') bytes). Restore locally with: gunzip -k $OUT"
}

# cmd_ptm runs the ptm CLI from this checkout against the deployment, as the admin.
cmd_ptm() {
  need go "https://go.dev/dl/"
  check_aws
  local base
  base="$(base_url)"
  read_token >/dev/null
  (cd "$REPO_ROOT" && PTM_REMOTE_URL="$base" PTM_REMOTE_TOKEN="" PTM_REMOTE_TOKEN_FILE="$(token_file)" \
    go run ./cmd/ptm "$@")
}

cmd_info() {
  check_aws
  print_client_config show-token
  echo "Logs: aws logs tail $(stack_output LogGroupName) --follow --region $REGION"
}

cmd_destroy() {
  check_aws
  local fs answer
  fs="$(stack_output FileSystemId)"
  if ((!YES)); then
    read -r -p "Delete stack '$STACK' in $REGION? The EFS file system ${fs:-?} (your data) is kept. Type the stack name to confirm: " answer
    [[ "$answer" == "$STACK" ]] || die "aborted"
  fi
  note "deleting stack $STACK"
  aws cloudformation delete-stack --stack-name "$STACK"
  aws cloudformation wait stack-delete-complete --stack-name "$STACK"
  note "stack deleted. Token kept at $(token_file)."
  if [[ -n "$fs" && "$fs" != "None" ]]; then
    cat <<EOF
The EFS file system $fs still holds your database (it costs a few cents a month).
A new 'deploy' creates a new, empty file system; to carry data over, run 'backup' before
destroying and 'restore' after redeploying. To delete the old data permanently:
  aws efs delete-file-system --file-system-id $fs --region $REGION
EOF
  fi
}

main() {
  local cmd="${1:-help}"
  shift || true
  while (($#)); do
    if [[ "$cmd" == "user" || "$cmd" == "token" ]]; then
      # Everything except --stack and --region goes to the ptm CLI.
      case "$1" in
        --stack) STACK="${2:?--stack needs a value}"; shift 2 ;;
        --region) REGION="${2:?--region needs a value}"; shift 2 ;;
        *) PASSTHROUGH+=("$1"); shift ;;
      esac
      continue
    fi
    case "$1" in
      --stack) STACK="${2:?--stack needs a value}"; shift 2 ;;
      --region) REGION="${2:?--region needs a value}"; shift 2 ;;
      --reserved-concurrency) RESERVED="${2:?--reserved-concurrency needs a value}"; shift 2 ;;
      --allow-origin) ORIGINS="${2:?--allow-origin needs a value}"; shift 2 ;;
      --default-project) DEFAULT_PROJECT="${2:?--default-project needs a value}"; shift 2 ;;
      --admin) ADMIN="${2:?--admin needs a value}"; shift 2 ;;
      --db) LOCAL_DB="${2:?--db needs a value}"; shift 2 ;;
      --replace) REPLACE=1; shift ;;
      --out) OUT="${2:?--out needs a value}"; shift 2 ;;
      --yes | -y) YES=1; shift ;;
      -h | --help) usage; exit 0 ;;
      *) die "unknown option $1 (see '$0 help')" ;;
    esac
  done
  [[ "$STACK" =~ ^[A-Za-z][A-Za-z0-9-]{0,50}$ ]] || die "invalid stack name '$STACK'"
  [[ "$ADMIN" =~ ^[a-z][a-z0-9_-]{1,31}$ ]] || die "invalid --admin handle '$ADMIN'"

  case "$cmd" in
    deploy) cmd_deploy ;;
    restore) cmd_restore ;;
    seed) die "'seed' is now 'restore': it replaces the whole hosted database, all users included" ;;
    user | token) cmd_ptm "$cmd" ${PASSTHROUGH[@]+"${PASSTHROUGH[@]}"} ;;
    backup) cmd_backup ;;
    info) cmd_info ;;
    destroy) cmd_destroy ;;
    help | -h | --help) usage ;;
    *) usage >&2; exit 2 ;;
  esac
}

main "$@"
