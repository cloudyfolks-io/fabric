#!/usr/bin/env bash
# Runs restore_provider_bridge_flows of the OVS start scripts against stub ovs-vsctl and ovs-ofctl.
set -euo pipefail

images_dir=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export STATE="$tmp/state"

mkdir "$tmp/bin"
cat >"$tmp/bin/ovs-vsctl" <<'STUB'
#!/bin/sh
case "$*" in
"--if-exists get open . external-ids:ovn-bridge-mappings") cat "$STATE/mappings" ;;
"br-exists "*) [ -f "$STATE/$2.flows" ] || exit 2 ;;
*) echo "unexpected ovs-vsctl $*" >&2; exit 1 ;;
esac
STUB
cat >"$tmp/bin/ovs-ofctl" <<'STUB'
#!/bin/sh
case "$1" in
--timeout=*) shift ;;
*) echo "ovs-ofctl without a time limit" >&2; exit 1 ;;
esac
case "$1" in
dump-flows)
  cat "$STATE/$2.flows"
  # a stale flow sync removes the flow that was just added
  if [ -f "$STATE/$2.wipe" ] && grep -q NORMAL "$STATE/$2.flows"; then
    : >"$STATE/$2.flows"
    rm "$STATE/$2.wipe"
  fi
  ;;
add-flow)
  echo "$2 $3" >>"$STATE/added"
  echo " cookie=0x0, table=0, priority=0 actions=NORMAL" >>"$STATE/$2.flows"
  if [ -f "$STATE/$2.wipe" ]; then
    : >"$STATE/$2.flows"
    rm "$STATE/$2.wipe"
  fi
  ;;
esac
STUB
printf '#!/bin/sh\nexit 0\n' >"$tmp/bin/sleep"
chmod +x "$tmp/bin"/*
export PATH="$tmp/bin:$PATH"

failed=0

setup() {
  rm -rf "$STATE"
  mkdir "$STATE"
  : >"$STATE/added"
  : >"$STATE/mappings"
}

check() {
  local want=$1 got
  got=$(cat "$STATE/added")
  if [ "$got" != "$want" ]; then
    echo "FAIL $script: $name: added flows: '$got', want '$want'"
    failed=1
  fi
}

run() {
  bash -c 'set -euo pipefail; eval "$1"; shift; restore_provider_bridge_flows "$@"' _ "$fn" "$@" >/dev/null
}

for script in start-ovs.sh start-ovs-dpdk-v2.sh; do
  fn=$(sed -n '/^function restore_provider_bridge_flows/,/^}/p' "$images_dir/$script")
  if [ -z "$fn" ]; then
    echo "FAIL $script: restore_provider_bridge_flows is not defined"
    failed=1
    continue
  fi
  # it has to run after ovs-vswitchd has been restarted
  restart=$(grep -n 'ovs-ctl restart --no-ovsdb-server' "$images_dir/$script" | cut -d: -f1)
  call=$(grep -nE '^restore_provider_bridge_flows' "$images_dir/$script" | cut -d: -f1)
  if [ -z "$call" ] || [ "$call" -le "$restart" ]; then
    echo "FAIL $script: restore_provider_bridge_flows is not called after the ovs-vswitchd restart"
    failed=1
  fi

  name="empty bridge"
  setup
  echo '"provider:br-provider,vlan10:eth0.10,again:br-provider"' >"$STATE/mappings"
  : >"$STATE/br-provider.flows"
  : >"$STATE/eth0.10.flows"
  run
  check $'br-provider priority=0,actions=NORMAL\neth0.10 priority=0,actions=NORMAL'

  name="flow already present"
  setup
  echo '"provider:br-provider"' >"$STATE/mappings"
  echo " cookie=0x0, table=0, priority=0 actions=NORMAL" >"$STATE/br-provider.flows"
  run
  check ""

  name="only agent flows present"
  setup
  echo '"provider:br-provider"' >"$STATE/mappings"
  echo " cookie=0x1000, table=0, priority=10000,tcp actions=output:1" >"$STATE/br-provider.flows"
  run
  check "br-provider priority=0,actions=NORMAL"

  name="flow removed after being added"
  setup
  echo '"provider:br-provider"' >"$STATE/mappings"
  : >"$STATE/br-provider.flows"
  : >"$STATE/br-provider.wipe"
  run
  check $'br-provider priority=0,actions=NORMAL\nbr-provider priority=0,actions=NORMAL'

  name="no provider bridge"
  setup
  run
  check ""

  name="mapped bridge does not exist"
  setup
  echo '"gone:br-gone,provider:br-provider"' >"$STATE/mappings"
  : >"$STATE/br-provider.flows"
  run
  check "br-provider priority=0,actions=NORMAL"

  name="extra bridge"
  setup
  : >"$STATE/br-phy.flows"
  run br-phy
  check "br-phy priority=0,actions=NORMAL"
done

[ "$failed" -eq 0 ] && echo PASS
exit "$failed"
