#!/usr/bin/env bash
# Runs ovs-healthcheck.sh of a pod whose daemons a newer pod took over, against stubs.
set -euo pipefail

images_dir=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

mkdir "$tmp/bin"
# no daemon of this pod runs
printf '#!/bin/sh\nexit 1\n' >"$tmp/bin/ovsdb-client"
cat >"$tmp/bin/kubectl" <<'STUB'
#!/bin/sh
# with a flag before the verb, kubectl does not read the in-cluster config
[ "$1 $3 $4 $5" = "-n get pod ovs-ovn-new" ] || exit 1
[ -f "$STATE/pod" ] || exit 1
cat "$STATE/pod"
STUB
chmod +x "$tmp/bin/"*
export STATE="$tmp" POD_NAMESPACE=kube-system PATH="$tmp/bin:$PATH"

sed -e "s#/tmp/ovs-ovn-owner#$tmp/mine#g" -e "s#/var/run/openvswitch/ovs-ovn-owner#$tmp/owner#g" \
    "$images_dir/ovs-healthcheck.sh" >"$tmp/check.sh"

expect() {
    local want=$1 got=ready
    bash "$tmp/check.sh" >/dev/null 2>&1 || got=unready
    [ "$got" = "$want" ] || { echo "FAIL: $2: $got, want $want" >&2; exit 1; }
}

expect unready "a pod without a record"
echo ovs-ovn-old >"$tmp/mine"
echo ovs-ovn-old >"$tmp/owner"
expect unready "the owner with dead daemons"
echo ovs-ovn-new >"$tmp/owner"
printf alive >"$tmp/pod"
expect ready "superseded by a pod which exists"
printf 'alive2026-12-23T00:00:00Z' >"$tmp/pod"
expect unready "superseded by a pod which is being deleted"
rm "$tmp/pod"
expect unready "superseded by a pod which is gone"
echo ok
