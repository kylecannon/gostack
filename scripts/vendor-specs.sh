#!/usr/bin/env bash
# vendor-specs.sh: vendor the API specs gostack generates code from into specs/.
#
# Sources:
#   - botocore 1.42.59 wheel from PyPI: service-2.json only (no paginators,
#     no waiters, no sdk-extras), gunzipped, for every in-scope service. Where
#     botocore ships several api-versions the latest one is taken.
#   - LocalStack checkout at ${LOCALSTACK_DIR:-../localstack}, which must be at
#     a commit starting with 8b9a79f05 (default: ../localstack, or next to the
#     main checkout when run from a linked worktree): spec-patches.json, the
#     sqs-query service-2.json and openapi.yaml. They are read from that commit
#     with `git show`, never from the working tree, so local edits cannot leak
#     into specs/.
#   - botocore 1.42.59 tag tarball from GitHub: the protocol conformance
#     fixtures tests/unit/protocols/{input,output}/{query,json}.json and the
#     protocol-tests-ignore-list.json beside them. The wheel does not ship
#     tests. They go to internal/protocol/testdata/botocore/, which the codec
#     conformance tests in internal/protocol/{query,awsjson} read.
#   - moto's IMPLEMENTATION_COVERAGE.md at the localstack/moto tag of the
#     moto-ext version LocalStack pins (the sdist does not ship it), fetched by
#     the tag's commit. parity/localstack_operations.py reads it to tell which
#     operations moto answers for a provider that falls back to moto.
#   - jsonata-js v2.3.0 tag tarball from GitHub, which must be commit
#     d19d8d7cb (read from the tarball's own commit id): the language-neutral
#     test suite test/test-suite/** and LICENSE, into specs/jsonata/. The
#     suite test in internal/jsonata reads them.
#   - localstack/lambda-runtime-init at the release LocalStack pins
#     (LAMBDA_RUNTIME_INIT_VERSION): the SHA-256 of its two release binaries,
#     which the image builds download and check against SOURCES.lock, and its
#     LICENSE, NOTICE and THIRD-PARTY-LICENSES.md from the tag tarball, into
#     specs/lambda-runtime-init/, which the images ship beside the binary.
#
# Idempotent: specs/botocore, specs/localstack, specs/jsonata,
# specs/lambda-runtime-init and the fixture
# directory are rebuilt from scratch on every run, so a re-run over unchanged sources leaves
# no git diff. Everything is staged in a temp directory first and the
# destinations are replaced only after every step has succeeded, so a failure
# partway leaves them untouched. Nothing from the downloaded wheel or tarball
# is executed; the wheel is only read as a zip archive and only named members
# are extracted from the tarball.
#
# specs/SOURCES.lock format: plain text, one record per line, '#' starts a
# comment. Records:
#   botocore_version <version>
#   botocore_wheel_sha256 <sha256 of the downloaded wheel>
#   botocore_tarball_sha256 <sha256 of the downloaded tag tarball>
#   localstack_repo <url>
#   localstack_sha <full 40-char commit sha>
#   moto_ext_version <exact moto-ext version in LocalStack's requirements-runtime.txt>
#   moto_repo <url>
#   moto_commit <full 40-char commit sha the moto_ext_version tag points at>
#   jsonata_version <jsonata-js release tag>
#   jsonata_commit <full 40-char commit sha of that tag>
#   jsonata_tarball_sha256 <sha256 of the downloaded tag tarball>
#   lambda_init_repo <url>
#   lambda_init_version <release tag>
#   lambda_init_sha256_x86_64 <sha256 of the release's aws-lambda-rie-x86_64>
#   lambda_init_sha256_arm64 <sha256 of the release's aws-lambda-rie-arm64>
#   file <sha256> <path relative to specs/>     (one per vendored file, sorted by path)
#   fixture <sha256> <path relative to the repo root>   (one per fixture, sorted by path)
set -euo pipefail

BOTOCORE_VERSION=1.42.59
BOTOCORE_TARBALL_URL=https://github.com/boto/botocore/archive/refs/tags/$BOTOCORE_VERSION.tar.gz
LOCALSTACK_REPO=https://github.com/localstack/localstack.git
LOCALSTACK_SHA_PREFIX=8b9a79f05
MOTO_REPO=https://github.com/localstack/moto.git
JSONATA_VERSION=v2.3.0
JSONATA_COMMIT=d19d8d7cb1a63d33a4a2b06abd20f42c0693f764
JSONATA_TARBALL_URL=https://github.com/jsonata-js/jsonata/archive/refs/tags/$JSONATA_VERSION.tar.gz
# LocalStack's lambda/packages.py pins this release of lambda-runtime-init.
LAMBDA_INIT_REPO=https://github.com/localstack/lambda-runtime-init
LAMBDA_INIT_VERSION=v0.1.41-pre
LAMBDA_INIT_FILES=(LICENSE NOTICE THIRD-PARTY-LICENSES.md)

# Fixtures taken from the tarball, relative to tests/unit/protocols/.
FIXTURES=(
  input/json.json input/query.json input/rest-json.json input/rest-xml.json
  output/json.json output/query.json output/rest-json.json output/rest-xml.json
  protocol-tests-ignore-list.json
)
FIXTURE_DIR=internal/protocol/testdata/botocore

# botocore service names (lambda_ -> lambda, resource_groups -> resource-groups,
# config -> config), plus apigatewayv2 because spec-patches.json patches it.
SERVICES=(
  acm apigateway apigatewayv2 cloudcontrol cloudformation cloudwatch config
  dynamodb dynamodbstreams ec2 es events firehose iam kinesis kms lambda logs
  opensearch redshift resource-groups resourcegroupstaggingapi route53
  route53resolver s3 s3control scheduler secretsmanager ses sns sqs ssm
  stepfunctions sts support swf transcribe
)

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
SPECS="$ROOT/specs"
if [ -z "${LOCALSTACK_DIR:-}" ]; then
  LOCALSTACK_DIR=$ROOT/../localstack
  if [ ! -d "$LOCALSTACK_DIR" ]; then
    # Linked worktree: look next to the main checkout instead.
    MAIN=$(dirname "$(git -C "$ROOT" rev-parse --path-format=absolute --git-common-dir)")
    LOCALSTACK_DIR=$MAIN/../localstack
  fi
fi

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# Check the LocalStack checkout before touching anything.
LS_SHA=$(git -C "$LOCALSTACK_DIR" rev-parse HEAD)
case "$LS_SHA" in
  "$LOCALSTACK_SHA_PREFIX"*) ;;
  *) echo "LocalStack at $LOCALSTACK_DIR is $LS_SHA, expected $LOCALSTACK_SHA_PREFIX*" >&2; exit 1 ;;
esac
LS_SRC=localstack-core/localstack
ls_show() { git -C "$LOCALSTACK_DIR" show "$LS_SHA:$1"; }
# The oracle image installs exactly this moto-ext release.
MOTO_EXT_VERSION=$(ls_show requirements-runtime.txt | sed -n 's/^moto-ext==\([0-9][0-9.]*\)$/\1/p')
[ -n "$MOTO_EXT_VERSION" ] ||
  { echo "no 'moto-ext==<version>' line in LocalStack requirements-runtime.txt at $LS_SHA" >&2; exit 1; }

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT

# Download the wheel (data only, never installed or imported).
if command -v pip3 >/dev/null 2>&1; then PIP=pip3; else PIP=pip; fi
"$PIP" download "botocore==$BOTOCORE_VERSION" --no-deps --only-binary=:all: -d "$TMP/dl" >/dev/null
WHEEL="$TMP/dl/botocore-$BOTOCORE_VERSION-py3-none-any.whl"
[ -f "$WHEEL" ] || { echo "wheel not found at $WHEEL" >&2; exit 1; }

# Extract service-2.json for each service, latest api-version only.
# python -I: isolated mode; the wheel is read with zipfile, never executed.
# Everything is staged under $TMP/specs; specs/ itself is touched last.
STAGE="$TMP/specs"
mkdir -p "$STAGE/botocore" "$STAGE/localstack/sqs-query/2012-11-05"
python3 -I - "$WHEEL" "$STAGE/botocore" "${SERVICES[@]}" <<'PY'
import gzip, os, re, sys, zipfile

wheel, out, services = sys.argv[1], sys.argv[2], sys.argv[3:]
z = zipfile.ZipFile(wheel)
pat = re.compile(r"^botocore/data/([^/]+)/([^/]+)/service-2\.json(\.gz)?$")
found = {}
for name in z.namelist():
    m = pat.match(name)
    if m and m.group(1) in services:
        found.setdefault(m.group(1), {})[m.group(2)] = (name, bool(m.group(3)))
missing = [s for s in services if s not in found]
if missing:
    sys.exit("services missing from wheel: " + ", ".join(missing))
for svc in services:
    ver = max(found[svc])  # api-versions are ISO dates
    name, gz = found[svc][ver]
    data = z.read(name)
    if gz:
        data = gzip.decompress(data)
    dest = os.path.join(out, svc, ver, "service-2.json")
    os.makedirs(os.path.dirname(dest), exist_ok=True)
    with open(dest, "wb") as f:
        f.write(data)
PY

# Download the tag tarball and take the protocol fixtures out of it, by name.
TARBALL="$TMP/botocore-$BOTOCORE_VERSION.tar.gz"
curl -fsSL --retry 3 -o "$TARBALL" "$BOTOCORE_TARBALL_URL"
FIXTURE_STAGE="$TMP/fixtures"
mkdir -p "$FIXTURE_STAGE"
members=()
for f in "${FIXTURES[@]}"; do members+=("botocore-$BOTOCORE_VERSION/tests/unit/protocols/$f"); done
tar -xzf "$TARBALL" -C "$FIXTURE_STAGE" --strip-components=4 "${members[@]}"
for f in "${FIXTURES[@]}"; do
  [ -s "$FIXTURE_STAGE/$f" ] || { echo "fixture $f missing from the botocore tarball" >&2; exit 1; }
done

# moto's coverage file at the commit the moto-ext tag points at (the peeled
# annotated tag), so a moved tag cannot change it unnoticed.
MOTO_COMMIT=$(git ls-remote "$MOTO_REPO" "refs/tags/$MOTO_EXT_VERSION^{}" | cut -f1)
case "$MOTO_COMMIT" in
  [0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]*) ;;
  *) echo "no tag $MOTO_EXT_VERSION in $MOTO_REPO" >&2; exit 1 ;;
esac
mkdir -p "$STAGE/moto"
curl -fsSL --retry 3 -o "$STAGE/moto/IMPLEMENTATION_COVERAGE.md" \
  "https://raw.githubusercontent.com/localstack/moto/$MOTO_COMMIT/IMPLEMENTATION_COVERAGE.md"
[ -s "$STAGE/moto/IMPLEMENTATION_COVERAGE.md" ] || { echo "moto IMPLEMENTATION_COVERAGE.md is empty" >&2; exit 1; }

# Download the jsonata-js tag tarball; take its test suite and LICENSE by name.
JSONATA_TARBALL="$TMP/jsonata-$JSONATA_VERSION.tar.gz"
curl -fsSL --retry 3 -o "$JSONATA_TARBALL" "$JSONATA_TARBALL_URL"
# Decompress to a file first: get-tar-commit-id stops reading after the first
# header, which would kill a gzip writing into a pipe with SIGPIPE.
gzip -dc "$JSONATA_TARBALL" >"$TMP/jsonata.tar"
got=$(git get-tar-commit-id <"$TMP/jsonata.tar")
[ "$got" = "$JSONATA_COMMIT" ] ||
  { echo "jsonata-js $JSONATA_VERSION tarball is commit $got, expected $JSONATA_COMMIT" >&2; exit 1; }
JSONATA_TOP="jsonata-${JSONATA_VERSION#v}"
mkdir -p "$STAGE/jsonata"
tar -xzf "$JSONATA_TARBALL" -C "$STAGE/jsonata" --strip-components=2 "$JSONATA_TOP/test/test-suite"
tar -xzf "$JSONATA_TARBALL" -C "$STAGE/jsonata" --strip-components=1 "$JSONATA_TOP/LICENSE"
{ [ -d "$STAGE/jsonata/test-suite/groups" ] && [ -d "$STAGE/jsonata/test-suite/datasets" ]; } ||
  { echo "test/test-suite missing from the jsonata-js tarball" >&2; exit 1; }

# lambda-runtime-init: the release binaries are hashed, never run; the licence
# files are taken from the tag tarball by name.
LAMBDA_INIT_DL="$TMP/lambda-runtime-init"
mkdir -p "$LAMBDA_INIT_DL" "$STAGE/lambda-runtime-init"
for arch in x86_64 arm64; do
  curl -fsSL --retry 3 -o "$LAMBDA_INIT_DL/aws-lambda-rie-$arch" \
    "$LAMBDA_INIT_REPO/releases/download/$LAMBDA_INIT_VERSION/aws-lambda-rie-$arch"
done
curl -fsSL --retry 3 -o "$LAMBDA_INIT_DL/src.tar.gz" \
  "$LAMBDA_INIT_REPO/archive/refs/tags/$LAMBDA_INIT_VERSION.tar.gz"
LAMBDA_INIT_TOP="lambda-runtime-init-${LAMBDA_INIT_VERSION#v}"
members=()
for f in "${LAMBDA_INIT_FILES[@]}"; do members+=("$LAMBDA_INIT_TOP/$f"); done
tar -xzf "$LAMBDA_INIT_DL/src.tar.gz" -C "$STAGE/lambda-runtime-init" --strip-components=1 "${members[@]}"
for f in "${LAMBDA_INIT_FILES[@]}"; do
  [ -s "$STAGE/lambda-runtime-init/$f" ] || { echo "$f missing from the lambda-runtime-init tarball" >&2; exit 1; }
done

ls_show "$LS_SRC/aws/spec-patches.json" >"$STAGE/localstack/spec-patches.json"
ls_show "$LS_SRC/aws/data/sqs-query/2012-11-05/service-2.json" >"$STAGE/localstack/sqs-query/2012-11-05/service-2.json"
ls_show "$LS_SRC/openapi.yaml" >"$STAGE/localstack/openapi.yaml"

# Write the lock file from the staged copy.
{
  echo "# specs/SOURCES.lock, written by scripts/vendor-specs.sh. Do not edit by hand."
  echo "botocore_version $BOTOCORE_VERSION"
  echo "botocore_wheel_sha256 $(sha256 "$WHEEL")"
  echo "botocore_tarball_sha256 $(sha256 "$TARBALL")"
  echo "localstack_repo $LOCALSTACK_REPO"
  echo "localstack_sha $LS_SHA"
  echo "moto_ext_version $MOTO_EXT_VERSION"
  echo "moto_repo $MOTO_REPO"
  echo "moto_commit $MOTO_COMMIT"
  echo "jsonata_version $JSONATA_VERSION"
  echo "jsonata_commit $JSONATA_COMMIT"
  echo "jsonata_tarball_sha256 $(sha256 "$JSONATA_TARBALL")"
  echo "lambda_init_repo $LAMBDA_INIT_REPO"
  echo "lambda_init_version $LAMBDA_INIT_VERSION"
  echo "lambda_init_sha256_x86_64 $(sha256 "$LAMBDA_INIT_DL/aws-lambda-rie-x86_64")"
  echo "lambda_init_sha256_arm64 $(sha256 "$LAMBDA_INIT_DL/aws-lambda-rie-arm64")"
  (cd "$STAGE" && find botocore jsonata lambda-runtime-init localstack moto -type f | LC_ALL=C sort) | while IFS= read -r f; do
    echo "file $(sha256 "$STAGE/$f") $f"
  done
  (cd "$FIXTURE_STAGE" && find . -type f | sed 's|^\./||' | LC_ALL=C sort) | while IFS= read -r f; do
    echo "fixture $(sha256 "$FIXTURE_STAGE/$f") $FIXTURE_DIR/$f"
  done
} >"$STAGE/SOURCES.lock"

# Every step succeeded: replace specs/ and the fixtures from the staged copies.
mkdir -p "$SPECS" "$ROOT/$FIXTURE_DIR"
rm -rf "$SPECS/botocore" "$SPECS/jsonata" "$SPECS/lambda-runtime-init" "$SPECS/localstack" "$SPECS/moto" \
  "$ROOT/$FIXTURE_DIR"
cp -R "$STAGE/botocore" "$STAGE/jsonata" "$STAGE/lambda-runtime-init" "$STAGE/localstack" "$STAGE/moto" \
  "$STAGE/SOURCES.lock" "$SPECS/"
cp -R "$FIXTURE_STAGE" "$ROOT/$FIXTURE_DIR"

echo "vendored $(find "$SPECS" -type f | wc -l | tr -d ' ') files into $SPECS" \
  "and $(find "$ROOT/$FIXTURE_DIR" -type f | wc -l | tr -d ' ') fixtures into $ROOT/$FIXTURE_DIR"
