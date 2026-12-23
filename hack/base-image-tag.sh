#!/usr/bin/env bash
# Print the tag of the CI base image that is built from this source: base-image-tag.sh base|dpdk
# base-image.yaml publishes it from the target branches. Releases use BASE_VERSION.
set -euo pipefail
cd "$(dirname "$0")/.."

case "${1:-}" in
  base)
    paths=(dist/images/Dockerfile.base dist/images/OpenBFDD-allow-ttl-254.patch dist/images/OpenBFDD-compile.patch
      dist/images/OpenBFDD-control-hardening.patch dist/images/patches dist/images/go-deps
      dist/images/tests/ovsdb-raft-rejoin.py)
    target=base-amd64
    ;;
  dpdk)
    paths=(dist/images/Dockerfile.base-dpdk dist/images/patches dist/images/tests/ovsdb-raft-rejoin.py)
    target=base-amd64-dpdk
    ;;
  *) echo "usage: $0 base|dpdk" >&2; exit 2 ;;
esac

for path in "${paths[@]}"; do test -e "$path"; done
# The test is in the list because it runs only on an image that was just built.
recipe=$(sed -n "/^$target:/,/^\$/p" makefiles/build.mk)
test -n "$recipe"
hash=$({
  git ls-tree -r HEAD -- "${paths[@]}"
  awk '$1 == "go" || $1 == "toolchain"' go.mod
  echo "$recipe"
} | git hash-object --stdin)
echo "ci-${hash:0:20}"
