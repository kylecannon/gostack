#!/usr/bin/env bash
# The rules release.yml applies to a v* tag, one subcommand each, so they run
# the same on a runner and here against made-up inputs (scripts/release_test.sh).
#
#   release.sh plan <tag> [<existing tag>...]
#       Refuses a tag that is not v<major>.<minor>.<patch> or
#       v<major>.<minor>.<patch>-<alpha|beta|rc>.<n> (exit 2). Otherwise prints,
#       one key=value per line for $GITHUB_OUTPUT:
#         version    the tag without its leading v
#         prerelease true for a tag with a hyphen
#         latest     true for a stable tag, and for a prerelease tag while no
#                    existing tag is a stable v<x>.<y>.<z>
#         tags_full  the full image's tags, space separated
#         tags_slim  the slim image's tags, space separated
#   release.sh on-main <commit> [<main ref>]
#       Prints yes when the commit is an ancestor of the main ref (default
#       refs/remotes/origin/main, spelled out so a tag named origin/main cannot
#       stand in for it), no when it is not. Exit 2 when the commit does not
#       resolve.
#   release.sh ci <owner/repo> <commit>
#       Prints the conclusion of the newest push run of ci.yml on main for the
#       commit (success, failure, ...), its status while it has not finished
#       (queued, in_progress, ...), or missing. Reads the GitHub API through gh.
#   release.sh gate <tag> <on-main yes|no> <ci conclusion>
#       Exit 0 only for a valid tag on a commit on main whose ci run concluded
#       success; otherwise prints every reason and exits 1.
#   release.sh attestations <image ref>
#       Exit 0 only when the pushed multi-arch image holds, for linux/amd64 and
#       linux/arm64 each, an attestation manifest with an SLSA provenance and an
#       SPDX SBOM predicate. Reads the registry with docker buildx imagetools.
set -euo pipefail

num='(0|[1-9][0-9]*)'
stable_re="^v$num\\.$num\\.$num\$"
release_re="^v$num\\.$num\\.$num(-(alpha|beta|rc)\\.$num)?\$"

usage() {
  awk 'NR < 4 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0" >&2
  exit 2
}

valid_tag() { [[ $1 =~ $release_re ]]; }

plan() {
  [ $# -ge 1 ] || usage
  local tag="$1" t latest=true prerelease=false version
  shift
  if ! valid_tag "$tag"; then
    echo "release: '$tag' is not v<major>.<minor>.<patch> or v<major>.<minor>.<patch>-<alpha|beta|rc>.<n>" >&2
    exit 2
  fi
  version="${tag#v}"
  if [[ $tag == *-* ]]; then
    prerelease=true
    for t in "$@"; do
      if [[ $t =~ $stable_re ]]; then
        latest=false
        break
      fi
    done
  fi
  echo "version=$version"
  echo "prerelease=$prerelease"
  echo "latest=$latest"
  if [ "$latest" = true ]; then
    echo "tags_full=$version latest"
    echo "tags_slim=$version-slim latest-slim slim"
  else
    echo "tags_full=$version"
    echo "tags_slim=$version-slim"
  fi
}

on_main() {
  [ $# -ge 1 ] || usage
  local commit ref="${2:-refs/remotes/origin/main}"
  commit="$(git rev-parse --verify --quiet --end-of-options "$1^{commit}")" || {
    echo "release: '$1' is not a commit here" >&2
    exit 2
  }
  if git merge-base --is-ancestor "$commit" "$ref"; then
    echo yes
  else
    echo no
  fi
}

ci() {
  [ $# -eq 2 ] || usage
  local repo="$1" sha
  sha="$(git rev-parse --verify --quiet --end-of-options "$2^{commit}")" || {
    echo "release: '$2' is not a commit here" >&2
    exit 2
  }
  # The newest run decides: a re-run of a red run replaces it under the same id,
  # and a later run of the same commit supersedes an older one.
  gh api "repos/$repo/actions/workflows/ci.yml/runs?head_sha=$sha&event=push&branch=main&per_page=100" \
    --jq '[.workflow_runs[] | select(.head_sha == "'"$sha"'")] | sort_by(.created_at) | last
          | if . == null then "missing" elif .status != "completed" then .status else .conclusion end'
}

gate() {
  [ $# -eq 3 ] || usage
  local tag="$1" on_main="$2" conclusion="$3" refused=0
  if valid_tag "$tag"; then
    echo "ok   tag $tag"
  else
    echo "FAIL tag '$tag' is not v<major>.<minor>.<patch> or v<major>.<minor>.<patch>-<alpha|beta|rc>.<n>"
    refused=1
  fi
  if [ "$on_main" = yes ]; then
    echo "ok   commit is on main"
  else
    echo "FAIL commit is not an ancestor of origin/main"
    refused=1
  fi
  if [ "$conclusion" = success ]; then
    echo "ok   ci concluded success"
  else
    echo "FAIL ci for the commit is '$conclusion', not success"
    refused=1
  fi
  if [ "$refused" -ne 0 ]; then
    echo "release: refused"
    return 1
  fi
  echo "release: gate passed"
}

attestations() {
  [ $# -eq 1 ] || usage
  local ref="$1" repo index att platforms fail=0 p types
  # The repository is the ref without its digest or tag. Only a colon in the
  # last path element starts a tag: host:5000/name keeps its port.
  repo="${ref%@*}"
  [[ ${repo##*/} != *:* ]] || repo="${repo%:*}"
  index="$(docker buildx imagetools inspect --raw "$ref")"
  # Each attestation manifest names the image manifest it describes.
  platforms="$(jq -r '
    (.manifests | map(select(.platform.os != "unknown")) | map({key: .digest, value: (.platform.os + "/" + .platform.architecture)}) | from_entries) as $plat
    | .manifests[] | select(.annotations["vnd.docker.reference.type"] == "attestation-manifest")
    | [.digest, ($plat[.annotations["vnd.docker.reference.digest"]] // "none")] | @tsv' <<<"$index")"
  for p in linux/amd64 linux/arm64; do
    att="$(awk -F'\t' -v p="$p" '$2 == p {print $1; exit}' <<<"$platforms")"
    if [ -z "$att" ]; then
      echo "FAIL $p has no attestation manifest"
      fail=1
      continue
    fi
    types="$(docker buildx imagetools inspect --raw "$repo@$att" | jq -r '.layers[].annotations["in-toto.io/predicate-type"] // empty')"
    if grep -q '^https://slsa.dev/provenance/' <<<"$types"; then
      echo "ok   $p provenance"
    else
      echo "FAIL $p has no SLSA provenance"
      fail=1
    fi
    if grep -q '^https://spdx.dev/Document' <<<"$types"; then
      echo "ok   $p sbom"
    else
      echo "FAIL $p has no SPDX SBOM"
      fail=1
    fi
  done
  return "$fail"
}

[ $# -ge 1 ] || usage
cmd="$1"
shift
case "$cmd" in
  plan) plan "$@" ;;
  on-main) on_main "$@" ;;
  ci) ci "$@" ;;
  gate) gate "$@" ;;
  attestations) attestations "$@" ;;
  *) usage ;;
esac
