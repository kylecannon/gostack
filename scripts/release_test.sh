#!/usr/bin/env bash
# Tests scripts/release.sh plan, on-main and gate against made-up tags, a
# throwaway git repository and given ci conclusions. Needs git; no network.
#
#   scripts/release_test.sh        make release-check
set -euo pipefail

release="$(cd "$(dirname "$0")" && pwd)/release.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
pass=0
fail=0

# check <name> <wanted exit> <wanted output substring> <command...>
check() {
  local name="$1" want_rc="$2" want_out="$3" out rc=0
  shift 3
  out="$("$@" 2>&1)" || rc=$?
  if [ "$rc" -eq "$want_rc" ] && [[ $out == *"$want_out"* ]]; then
    pass=$((pass + 1))
    echo "ok   $name"
  else
    fail=$((fail + 1))
    echo "FAIL $name: exit $rc (wanted $want_rc), wanted '$want_out' in:"
    printf '%s\n' "$out" | sed 's/^/     /'
  fi
}

# exact: like check, but the whole output must be want_out, so an extra tag
# printed after the wanted lines fails.
exact() {
  local name="$1" want_rc="$2" want_out="$3" out rc=0
  shift 3
  out="$("$@" 2>&1)" || rc=$?
  if [ "$rc" -eq "$want_rc" ] && [ "$out" = "$want_out" ]; then
    pass=$((pass + 1))
    echo "ok   $name"
  else
    fail=$((fail + 1))
    echo "FAIL $name: exit $rc (wanted $want_rc), wanted exactly:"
    printf '%s\n' "$want_out" | sed 's/^/     /'
    echo "     got:"
    printf '%s\n' "$out" | sed 's/^/     /'
  fi
}

# plan: the version, and which tags move.
exact "alpha with no tags moves latest" 0 $'version=0.0.1-alpha.1\nprerelease=true\nlatest=true\ntags_full=0.0.1-alpha.1 latest\ntags_slim=0.0.1-alpha.1-slim latest-slim slim' \
  "$release" plan v0.0.1-alpha.1
check "alpha with only prerelease tags moves latest" 0 "latest=true" \
  "$release" plan v0.0.1-alpha.2 v0.0.1-alpha.1 v0.0.1-rc.1
exact "alpha after a stable tag leaves latest" 0 $'version=0.0.2-alpha.1\nprerelease=true\nlatest=false\ntags_full=0.0.2-alpha.1\ntags_slim=0.0.2-alpha.1-slim' \
  "$release" plan v0.0.2-alpha.1 v0.0.1-alpha.1 v0.0.1
exact "stable moves latest" 0 $'version=0.0.1\nprerelease=false\nlatest=true\ntags_full=0.0.1 latest\ntags_slim=0.0.1-slim latest-slim slim' \
  "$release" plan v0.0.1
check "stable moves latest after a newer stable" 0 "latest=true" \
  "$release" plan v0.0.1 v0.1.0
check "beta and rc are prereleases" 0 "prerelease=true" "$release" plan v1.2.3-beta.4
check "rc.0 is valid" 0 "version=1.2.3-rc.0" "$release" plan v1.2.3-rc.0
check "a non-v tag is not stable" 0 "latest=true" "$release" plan v0.0.1-alpha.1 0.0.1 v0.0.1-foo
for bad in v0.0.1-foo v0.0.1-foo.1 v0.0.1-rc1 v0.0.1-RC.1 v0.0.1-rc.1.2 v0.0.1-rc.01 \
  v0.1 0.0.1 v01.0.0 v0.0.1+build v '' 'v0.0.1 '; do
  check "plan refuses '$bad'" 2 "is not v<major>" "$release" plan "$bad"
done

# on-main: ancestry against a main ref.
git -C "$work" init -q -b main
git -C "$work" -c user.name=t -c user.email=t@t commit -q --allow-empty -m one
on_main="$(git -C "$work" rev-parse HEAD)"
git -C "$work" switch -q -c side
git -C "$work" -c user.name=t -c user.email=t@t commit -q --allow-empty -m two
off_main="$(git -C "$work" rev-parse HEAD)"
git -C "$work" switch -q main
check "commit on main" 0 yes env GIT_DIR="$work/.git" "$release" on-main "$on_main" main
check "commit off main" 0 no env GIT_DIR="$work/.git" "$release" on-main "$off_main" main
check "unknown commit" 2 "is not a commit here" env GIT_DIR="$work/.git" "$release" on-main deadbeef main
git -C "$work" update-ref refs/remotes/origin/main "$on_main"
git -C "$work" tag origin/main "$off_main"
check "default ref is the remote main, not a tag named origin/main" 0 no env GIT_DIR="$work/.git" "$release" on-main "$off_main"
check "default ref finds a commit on the remote main" 0 yes env GIT_DIR="$work/.git" "$release" on-main "$on_main"

# gate: every reason is named, and only all three pass.
check "gate passes" 0 "release: gate passed" "$release" gate v0.0.1-alpha.1 yes success
check "gate refuses a commit off main" 1 "FAIL commit is not an ancestor of origin/main" "$release" gate v0.0.1-alpha.1 no success
check "gate refuses red ci" 1 "FAIL ci for the commit is 'failure', not success" "$release" gate v0.0.1-alpha.1 yes failure
check "gate refuses running ci" 1 "FAIL ci for the commit is 'in_progress', not success" "$release" gate v0.0.1-alpha.1 yes in_progress
check "gate refuses missing ci" 1 "FAIL ci for the commit is 'missing', not success" "$release" gate v0.0.1-alpha.1 yes missing
check "gate refuses a bad tag" 1 "FAIL tag 'v0.0.1-foo' is not" "$release" gate v0.0.1-foo yes success

echo "release_test: $pass passed, $fail failed"
[ "$fail" -eq 0 ] && [ "$pass" -gt 0 ]
