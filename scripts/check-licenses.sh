#!/usr/bin/env bash
# check-licenses.sh IMAGE: fail unless IMAGE holds gostack's LICENSE, NOTICE and
# a licence file for every module in the gostack binary's build info.
#
# The binary is copied out of the image and its build info read with
# `go version -m`, so the check compares what the image ships against what is
# linked into the image's own binary. Needs Docker and Go; no shell in the image.
set -euo pipefail

image=${1:?usage: check-licenses.sh IMAGE}
docker=${DOCKER:-docker}
root=usr/share/licenses/gostack
work=$(mktemp -d)
container=
cleanup() {
  [ -z "$container" ] || $docker rm -f "$container" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT

container=$($docker create "$image")
$docker cp "$container:/usr/local/bin/gostack" "$work/gostack"
$docker export "$container" | tar -x -C "$work" "$root"

fail=0
for file in LICENSE NOTICE LICENSES/Apache-2.0.txt; do
  if [ ! -s "$work/$root/$file" ]; then
    echo "check-licenses: $image has no $root/$file" >&2
    fail=1
  fi
done

info=$(go version -m "$work/gostack")
deps=$(printf '%s\n' "$info" | awk '$1 == "dep" { print $2 }')

count=0
while read -r path; do
  [ -n "$path" ] || continue
  count=$((count + 1))
  if [ -z "$(find "$work/$root/modules/$path" -maxdepth 1 -type f \
      \( -name 'LICENSE*' -o -name 'LICENCE*' -o -name 'COPYING*' \) 2>/dev/null)" ]; then
    echo "check-licenses: $image has no licence file for $path" >&2
    fail=1
  fi
done <<<"$deps"

if [ "$count" = 0 ]; then
  echo "check-licenses: no modules in the build info of $image" >&2
  fail=1
fi

[ "$fail" = 0 ] && echo "check-licenses: $image ships LICENSE, NOTICE and $count module licences"
exit "$fail"
