#!/usr/bin/env bash
# Print the tag of the CI base image that is built from this source: base-image-tag.sh base|dpdk
# base-image.yaml publishes it from the target branches. Releases use BASE_VERSION.
set -euo pipefail
cd "$(dirname "$0")/.."

case "${1:-}" in
  base)
    paths=(dist/images/Dockerfile.base dist/images/OpenBFDD-allow-ttl-254.patch dist/images/OpenBFDD-compile.patch
      dist/images/OpenBFDD-control-hardening.patch dist/images/patches dist/images/go-deps)
    ;;
  dpdk) paths=(dist/images/Dockerfile.base-dpdk dist/images/patches) ;;
  *) echo "usage: $0 base|dpdk" >&2; exit 2 ;;
esac

for path in "${paths[@]}"; do test -e "$path"; done
hash=$({ git ls-tree -r HEAD -- "${paths[@]}"; awk '$1 == "go"' go.mod; } | git hash-object --stdin)
echo "ci-${hash:0:20}"
