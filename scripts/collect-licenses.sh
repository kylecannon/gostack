#!/usr/bin/env bash
# collect-licenses.sh BINARY OUTDIR: lay out what an image ships under
# /usr/share/licenses/gostack.
#
#   OUTDIR/LICENSE, NOTICE, LICENSES/    gostack's own files
#   OUTDIR/modules/<module path>/<file>  every LICENSE, COPYING and NOTICE file
#                                        at the root of each module in the
#                                        binary's build info (`go version -m`)
#   OUTDIR/modules/go/LICENSE            the Go toolchain's licence, which
#                                        covers the standard library linked in
#
# Run from the repository root with the module cache holding the modules (an
# image build has just downloaded them). A module with no licence file fails
# the run, so an image cannot ship a dependency without its text.
set -euo pipefail

binary=${1:?usage: collect-licenses.sh BINARY OUTDIR}
out=${2:?usage: collect-licenses.sh BINARY OUTDIR}

rm -rf "$out"
mkdir -p "$out/modules"
cp LICENSE NOTICE "$out/"
cp -R LICENSES "$out/LICENSES"

# Read the build info first so a failing `go version -m` stops the run, and an
# empty list of modules is an error rather than "0 modules".
info=$(go version -m "$binary")
deps=$(printf '%s\n' "$info" | awk '$1 == "dep" { print $2 }')
if [ -z "$deps" ]; then
  echo "collect-licenses: no modules in the build info of $binary" >&2
  exit 1
fi

count=0
while read -r path; do
  dir=$(go list -m -f '{{.Dir}}' "$path")
  found=0
  for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE*; do
    [ -f "$file" ] || continue
    mkdir -p "$out/modules/$path"
    cp "$file" "$out/modules/$path/"
    case $(basename "$file") in
      NOTICE*) ;;
      *) found=1 ;;
    esac
  done
  if [ "$found" = 0 ]; then
    echo "collect-licenses: no LICENSE, LICENCE or COPYING file in $path ($dir)" >&2
    exit 1
  fi
  count=$((count + 1))
done <<<"$deps"

mkdir -p "$out/modules/go"
cp "$(go env GOROOT)/LICENSE" "$out/modules/go/LICENSE"

echo "collect-licenses: $count modules into $out"
