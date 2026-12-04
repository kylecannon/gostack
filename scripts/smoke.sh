#!/usr/bin/env bash
# Runs an image the way the README does and checks every built service.
#
#   scripts/smoke.sh <image>        make smoke IMAGE=<ref>
#
# The first yaml block of README.md is rendered with the image (and a random
# host port in place of 4566) and brought up. The script then checks health,
# readiness and the reported version, makes calls to each built service, and
# restarts the container on a named volume at /persisted-data to see state
# survive a kill. Containers, networks and volumes carry a unique project name
# and are removed on every exit.
#
# SMOKE_VERSION  when set and not empty, /_gostack/health must report exactly
#                this version; empty or unset skips the version check
# SMOKE_TIMEOUT  seconds to wait for "Ready." (default 90)
# SMOKE_FLUSH_WAIT  seconds to wait for saved state before the kill (default 60)
# SMOKE_AWSCLI   image that runs the calls when the image has no awslocal
#                (default amazon/aws-cli:2.27.50, only the slim image uses it)
# DOCKER         the docker binary (default docker)
#
# The host needs Docker with compose, curl, jq, awk, sed and base64. Host :4566
# is never bound: the port is published on 127.0.0.1 at a random port.

set -euo pipefail

image="${1:-${IMAGE:-}}"
[ -n "$image" ] || { echo "usage: smoke.sh <image>" >&2; exit 2; }
# The image goes into a compose file and a sed script: refuse anything that is
# not a plain image reference before it is used anywhere.
if ! [[ $image =~ ^[A-Za-z0-9][A-Za-z0-9._/:@-]*$ ]]; then
  echo "smoke: refusing image reference with characters outside A-Za-z0-9._/:@-" >&2
  exit 2
fi

docker="${DOCKER:-docker}"
timeout="${SMOKE_TIMEOUT:-90}"
awscli_image="${SMOKE_AWSCLI:-amazon/aws-cli:2.27.50}"
root="$(cd "$(dirname "$0")/.." && pwd)"
project="gostack-smoke-$$-$RANDOM"
work="$(mktemp -d)"
base="$work/compose.yml"
override="$work/persist.yml"
network="${project}_default"
# Compose names the volume <project>_<key>; the override's key is "data".
volume="${project}_data"
cli_name="${project}-cli"
port=""
out=""

dc() { "$docker" compose -p "$project" -f "$base" "$@"; }

cleanup() {
  status=$?
  trap - EXIT
  # A second Ctrl-C or a TERM must not cut the teardown short.
  trap '' INT TERM
  set +e
  "$docker" rm -f "$cli_name" >/dev/null 2>&1
  dc -f "$override" down --volumes --remove-orphans --timeout 5 >/dev/null 2>&1
  "$docker" volume rm -f "$volume" >/dev/null 2>&1
  "$docker" network rm "$network" >/dev/null 2>&1
  rm -rf "$work"
  if [ "$status" -ne 0 ]; then
    echo "smoke: FAILED"
  else
    echo "smoke: passed"
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# step <name> <function>: runs the function, prints one line, stops on failure.
step() {
  local name="$1"
  shift
  # errexit is off inside a function run as an if condition, so the command
  # substitution turns it on itself.
  local rc=0
  out="$(set -e; "$@" 2>&1)" || rc=$?
  if [ "$rc" -eq 0 ]; then
    # A step's one-line output (the version, the CLI in use) goes on its line.
    case "$out" in
      "" | *$'\n'*) echo "ok   $name" ;;
      *) echo "ok   $name: $out" ;;
    esac
  else
    echo "FAIL $name"
    printf '%s\n' "$out" | sed 's/^/     /'
    if [ -n "${base:-}" ] && [ -f "$base" ]; then
      echo "     --- container log (tail) ---"
      dc logs --no-color --tail 30 aws 2>&1 | sed 's/^/     /' || true
    fi
    exit 1
  fi
}

expect() { # expect <label> <wanted substring> <got>
  case "$3" in
    *"$2"*) ;;
    *) echo "$1: wanted '$2' in: $3"; return 1 ;;
  esac
}

# awslocal prints a deprecation banner on stderr; keep stderr only when it fails.
awslocal_quiet() {
  local err rc=0
  [ "${1:-}" = -i ] && shift
  err="$(mktemp -p "$work")"
  dc exec -T aws awslocal "$@" 2>"$err" || rc=$?
  [ "$rc" -eq 0 ] || grep -iE 'error|exception|usage' "$err" >&2 || true
  rm -f "$err"
  return "$rc"
}

# aws <args>: one awscli call against the container.
aws() {
  if [ -e "$work/awslocal" ]; then
    awslocal_quiet "$@"
  else
    "$docker" run --rm --name "$cli_name" --network "$network" \
      -e AWS_ACCESS_KEY_ID=test -e AWS_SECRET_ACCESS_KEY=test \
      -e AWS_DEFAULT_REGION=us-east-1 -e AWS_PAGER= \
      "$awscli_image" --endpoint-url http://aws:4566 "$@"
  fi
}

render() {
  awk '/^```yaml/ {on=1; next} /^```/ {if (on) exit} on' "$root/README.md" >"$base.in"
  grep -q 'image: ghcr.io/kylecannon/gostack' "$base.in" || { echo "README compose has no gostack image line"; return 1; }
  # The image and the host port are the two lines that change.
  sed -E \
    -e "s|image: ghcr.io/kylecannon/gostack.*|image: $image|" \
    -e 's|"(127\.0\.0\.1:)?4566:4566"|"127.0.0.1::4566"|' \
    "$base.in" >"$base"
  grep -qF "image: $image" "$base" || { echo "image line not substituted"; return 1; }
  grep -q '127.0.0.1::4566' "$base" || { echo "port line not substituted"; return 1; }
  cat >"$override" <<EOF
services:
  aws:
    environment:
      PERSIST_DEFAULT: "1"
    volumes:
      - data:/persisted-data
volumes:
  data:
EOF
}

up() { dc "$@" up -d; }

# ready_count prints how many "Ready." lines the container log holds. The logs
# are captured before grep reads them, so grep never closes a pipe on docker.
ready_count() {
  local logs
  logs="$(dc logs --no-color aws 2>&1 || true)"
  printf '%s\n' "$logs" | grep -c 'Ready\.' || true
}

# wait_ready [seen]: waits for more than <seen> "Ready." lines (default 0). A
# restarted container keeps its old log, so a restart passes the count it had.
wait_ready() {
  local i=0 seen="${1:-0}" state
  while [ "$i" -lt "$timeout" ]; do
    if [ "$(ready_count)" -gt "$seen" ]; then
      return 0
    fi
    state="$("$docker" inspect -f '{{.State.Status}}' "$(dc ps -aq aws)" 2>/dev/null || echo gone)"
    if [ "$state" != running ]; then
      echo "container is $state before Ready."
      return 1
    fi
    sleep 1
    i=$((i + 1))
  done
  echo "no Ready. within ${timeout}s"
  return 1
}

# Steps run in subshells, so what one learns is looked up again or kept in $work.
find_port() {
  port="$(dc port aws 4566 | head -1 | sed 's/.*://')"
  [ -n "$port" ] || { echo "no published port for 4566"; return 1; }
}

base_url() { find_port && echo "http://127.0.0.1:$port"; }

check_health() {
  local body
  body="$(curl -fsS --max-time 10 "$(base_url)/_gostack/health")" || return 1
  expect health '"status":"ok"' "$(jq -c . <<<"$body")" || return 1
  if [ -n "${SMOKE_VERSION:-}" ]; then
    local got
    got="$(jq -r .version <<<"$body")"
    [ "$got" = "$SMOKE_VERSION" ] || { echo "version is '$got', wanted '$SMOKE_VERSION'"; return 1; }
  fi
  echo "version $(jq -r .version <<<"$body")"
}

check_ready() {
  local body
  body="$(curl -fsS --max-time 10 "$(base_url)/_gostack/ready")" || return 1
  expect ready '"ready"' "$body"
}

detect_cli() {
  if dc exec -T aws awslocal --version >/dev/null 2>&1; then
    : >"$work/awslocal"
    echo "calls run with awslocal in the image"
  elif dc exec -T aws bash -c true >/dev/null 2>&1; then
    # An image with a shell is the full image: it ships awslocal, so a failure
    # to run it is the image's fault and no other CLI may stand in.
    echo "the image has bash but awslocal does not run"
    return 1
  else
    "$docker" pull -q "$awscli_image" >/dev/null || { echo "cannot pull $awscli_image"; return 1; }
    echo "calls run with $awscli_image on $network (image has no shell)"
  fi
}

svc_sqs() {
  local q body handle
  q="$(aws sqs create-queue --queue-name smoke-q --query QueueUrl --output text)"
  aws sqs send-message --queue-url "$q" --message-body direct >/dev/null
  body="$(aws sqs receive-message --queue-url "$q" --query 'Messages[0].[Body,ReceiptHandle]' --output text)"
  handle="${body#*$'\t'}"
  body="${body%%$'\t'*}"
  [ "$body" = direct ] || { echo "received '$body'"; return 1; }
  # Delete it, or it comes back to the sns step once its visibility timeout ends.
  aws sqs delete-message --queue-url "$q" --receipt-handle "$handle" >/dev/null
}

svc_sns() {
  local q arn tarn body
  q="$(aws sqs get-queue-url --queue-name smoke-q --query QueueUrl --output text)"
  arn="$(aws sqs get-queue-attributes --queue-url "$q" --attribute-names QueueArn --query Attributes.QueueArn --output text)"
  tarn="$(aws sns create-topic --name smoke-t --query TopicArn --output text)"
  aws sns subscribe --topic-arn "$tarn" --protocol sqs --notification-endpoint "$arn" >/dev/null
  aws sns publish --topic-arn "$tarn" --message via-sns >/dev/null
  body="$(aws sqs receive-message --queue-url "$q" --wait-time-seconds 5 --query 'Messages[0].Body' --output text)"
  expect sns-delivery via-sns "$body"
}

svc_s3() {
  local f="$work/obj.txt" got
  aws s3 mb s3://smoke-bucket >/dev/null
  # The object comes from stdin: the awscli container has no mount.
  printf 'hello-s3' | aws_stdin s3 cp - s3://smoke-bucket/obj.txt >/dev/null
  got="$(aws s3 ls s3://smoke-bucket)"
  expect s3-ls obj.txt "$got" || return 1
  got="$(aws s3 cp s3://smoke-bucket/obj.txt -)"
  expect s3-get hello-s3 "$got"
}

# aws_stdin keeps stdin attached for a call that reads it.
aws_stdin() {
  if [ -e "$work/awslocal" ]; then
    awslocal_quiet -i "$@"
  else
    "$docker" run --rm -i --name "$cli_name" --network "$network" \
      -e AWS_ACCESS_KEY_ID=test -e AWS_SECRET_ACCESS_KEY=test \
      -e AWS_DEFAULT_REGION=us-east-1 -e AWS_PAGER= \
      "$awscli_image" --endpoint-url http://aws:4566 "$@"
  fi
}

svc_dynamodb() {
  local got
  aws dynamodb create-table --table-name smoke-table \
    --attribute-definitions AttributeName=id,AttributeType=S \
    --key-schema AttributeName=id,KeyType=HASH --billing-mode PAY_PER_REQUEST \
    --stream-specification StreamEnabled=true,StreamViewType=NEW_AND_OLD_IMAGES >/dev/null
  aws dynamodb put-item --table-name smoke-table --item '{"id":{"S":"k1"},"v":{"S":"val1"}}' >/dev/null
  got="$(aws dynamodb get-item --table-name smoke-table --key '{"id":{"S":"k1"}}' --query Item.v.S --output text)"
  [ "$got" = val1 ] || { echo "got '$got'"; return 1; }
}

svc_dynamodbstreams() {
  local got
  got="$(aws dynamodbstreams list-streams --query 'Streams[].TableName' --output text)"
  expect list-streams smoke-table "$got"
}

# svc_kms round-trips through files where awslocal (awscli v1) runs, because v1
# takes a blob argument as raw bytes; awscli v2 takes base64.
svc_kms() {
  local key pt
  key="$(aws kms create-key --query KeyMetadata.KeyId --output text)"
  if [ -e "$work/awslocal" ]; then
    pt="$(dc exec -T aws bash -c '
      set -e
      printf secret >/tmp/pt
      awslocal kms encrypt --key-id "$1" --plaintext fileb:///tmp/pt --query CiphertextBlob --output text 2>/dev/null | base64 -d >/tmp/ct
      awslocal kms decrypt --ciphertext-blob fileb:///tmp/ct --query Plaintext --output text 2>/dev/null | base64 -d
    ' _ "$key")"
    [ "$pt" = secret ] || { echo "decrypted '$pt'"; return 1; }
  else
    local ct
    ct="$(aws kms encrypt --key-id "$key" --plaintext "$(printf secret | base64)" --query CiphertextBlob --output text)"
    pt="$(aws kms decrypt --ciphertext-blob "$ct" --query Plaintext --output text)"
    [ "$(printf '%s' "$pt" | base64 -d)" = secret ] || { echo "decrypted '$pt'"; return 1; }
  fi
}

svc_secretsmanager() {
  local got
  aws secretsmanager create-secret --name smoke-secret --secret-string s3cr3t >/dev/null
  got="$(aws secretsmanager get-secret-value --secret-id smoke-secret --query SecretString --output text)"
  [ "$got" = s3cr3t ] || { echo "got '$got'"; return 1; }
}

svc_ssm() {
  local got
  aws ssm put-parameter --name /smoke/param --type String --value pv1 >/dev/null
  got="$(aws ssm get-parameter --name /smoke/param --query Parameter.Value --output text)"
  [ "$got" = pv1 ] || { echo "got '$got'"; return 1; }
}

svc_iam() {
  local got
  aws iam create-role --role-name smoke-role \
    --assume-role-policy-document '{"Version":"2012-10-17","Statement":[]}' >/dev/null
  got="$(aws iam get-role --role-name smoke-role --query Role.Arn --output text)"
  expect role-arn arn:aws:iam::000000000000:role/smoke-role "$got"
}

svc_sts() {
  local got
  got="$(aws sts get-caller-identity --query Account --output text)"
  expect caller-identity 000000000000 "$got"
}

restart_on_volume() {
  dc down --volumes --remove-orphans --timeout 5 >/dev/null
  dc -f "$override" up -d >/dev/null
  wait_ready && find_port
}

write_state() {
  aws sqs create-queue --queue-name persist-q >/dev/null
  aws s3 mb s3://persist-bucket >/dev/null
  aws ssm put-parameter --name /persist/param --type String --value kept >/dev/null
  # State is saved on a timer after a change. Copy the volume out of the
  # container (the slim image has no shell) until every service has a file.
  local i=0 dir="$work/persisted"
  while [ "$i" -lt "${SMOKE_FLUSH_WAIT:-60}" ]; do
    rm -rf "$dir"
    mkdir -p "$dir"
    # Only the finished state file counts, never a temp or abandoned marker.
    if dc cp aws:/persisted-data/. "$dir" >/dev/null 2>&1 &&
      [ -n "$(find "$dir/sqs" \( -name store.json -o -name store.bin \) -type f 2>/dev/null | head -1)" ] &&
      [ -n "$(find "$dir/s3" \( -name store.json -o -name store.bin \) -type f 2>/dev/null | head -1)" ] &&
      [ -n "$(find "$dir/ssm" \( -name store.json -o -name store.bin \) -type f 2>/dev/null | head -1)" ]; then
      return 0
    fi
    sleep 1
    i=$((i + 1))
  done
  echo "state not saved to /persisted-data within ${i}s"
  find "$dir" 2>/dev/null | head -20
  return 1
}

kill_and_restart() {
  local seen id
  seen="$(ready_count)"
  id="$(dc ps -aq aws)"
  [ "$seen" -ge 1 ] || { echo "no Ready. in the log before the kill"; return 1; }
  "$docker" kill "$id" >/dev/null
  dc -f "$override" up -d >/dev/null
  # A recreated container starts with an empty log.
  [ "$(dc ps -aq aws)" = "$id" ] || seen=0
  wait_ready "$seen" && find_port
}

read_state() {
  local got
  got="$(aws sqs list-queues --query 'QueueUrls' --output text)"
  expect queue persist-q "$got" || return 1
  got="$(aws s3 ls)"
  expect bucket persist-bucket "$got" || return 1
  got="$(aws ssm get-parameter --name /persist/param --query Parameter.Value --output text)"
  [ "$got" = kept ] || { echo "parameter is '$got'"; return 1; }
}

echo "smoke: $image (project $project)"
step "render README compose" render
step "up" up
step "wait for Ready." wait_ready
step "GET /_gostack/health" check_health
step "GET /_gostack/ready" check_ready
step "pick the awscli that runs the calls" detect_cli
step "sqs" svc_sqs
step "sns" svc_sns
step "s3" svc_s3
step "dynamodb" svc_dynamodb
step "dynamodbstreams" svc_dynamodbstreams
step "kms" svc_kms
step "secretsmanager" svc_secretsmanager
step "ssm" svc_ssm
step "iam" svc_iam
step "sts" svc_sts

step "restart on a volume" restart_on_volume
step "write state" write_state
step "kill and start again" kill_and_restart
step "state survived" read_state
