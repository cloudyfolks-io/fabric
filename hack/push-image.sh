#!/usr/bin/env bash
# Usage: push-image.sh IMAGE
# Docker asks the registry for every layer right after its upload. For about a second, GHCR sometimes does not
# know the layer yet, and Docker stops with "unknown blob". The layer is stored by then, so every try gets further.
set -euo pipefail

for _ in {1..10}; do
  if docker push "$1"; then
    exit
  fi
  sleep 10
done
exit 1
