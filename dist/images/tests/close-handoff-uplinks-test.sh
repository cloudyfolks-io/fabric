#!/usr/bin/env bash
# Exercise the exact pre-vswitchd hook against an OVS command stub.
set -euo pipefail

script=$(cd "$(dirname "$0")/.." && pwd)/start-ovs.sh
restart=$(grep -n 'ovs-ctl restart --no-ovsdb-server' "$script" | cut -d: -f1)
call=$(grep -n '^close_handoff_uplinks$' "$script" | cut -d: -f1)
[[ "$call" -lt "$restart" ]]
service_call=$(grep -n '^detach_handoff_services$' "$script" | cut -d: -f1)
[[ "$service_call" -gt "$call" && "$service_call" -lt "$restart" ]]
eval "$(sed -n '/^function close_handoff_uplinks/,/^}/p' "$script")"
service_hook=$(sed -n '/^function detach_handoff_services/,/^}/p' "$script")

function ovs-vsctl() {
  case "$*" in
    '--no-wait --data=bare --no-heading --columns=_uuid find Port external_ids:fabric-handoff-dc!=""')
      if [[ "$state" == unavailable ]]; then return 1; fi
      if [[ "$state" != disabled && "$state" != service ]]; then echo old; fi ;;
    '--no-wait get Port old external_ids:fabric-handoff-dc') printf '"%s"\n' "$state" ;;
    '--no-wait --timeout=5 wait-until Port old external_ids:fabric-handoff-dc=101 -- add Port old trunks 0 -- remove Port old trunks 101')
      echo closed ;;
    '--no-wait --data=bare --no-heading --columns=_uuid find Interface external_ids:fabric-handoff-service!=""')
      if [[ "$state" == unavailable ]]; then return 1; fi
      if [[ "$state" != disabled ]]; then echo registered; fi ;;
    '--no-wait get Interface registered name external_ids:fabric-handoff-service external_ids:iface-id type')
      case "$state" in
        missing) return 1 ;;
        invalid) printf '%s\n' fhvABCDEFGHIJKL '"123-abc"' unrelated '""' ;;
        internal) printf '%s\n' fhvABCDEFGHIJKL '"123-abc"' fabric-vip-192-0-2-2-1 internal ;;
        *) printf '%s\n' fhvABCDEFGHIJKL '"123-abc"' fabric-vip-192-0-2-2-1 '""' ;;
      esac ;;
    '--no-wait --timeout=5 wait-until Interface registered name="fhvABCDEFGHIJKL" type="" external_ids:fabric-handoff-service="123-abc" external_ids:iface-id="fabric-vip-192-0-2-2-1" -- wait-until Port fhvABCDEFGHIJKL interfaces=registered -- del-port br-int fhvABCDEFGHIJKL')
      if [[ "$state" == changed ]]; then return 1; fi
      echo detached ;;
    *) echo "unexpected ovs-vsctl $*" >&2; return 1 ;;
  esac
}

# Run each case under its own errexit, as in the actual startup script.
run_case() {
  bash -euc "$(declare -f ovs-vsctl close_handoff_uplinks); state=\$1; close_handoff_uplinks" _ "$1"
}

result=$(run_case disabled)
[[ "$result" == "" ]]
result=$(run_case 101)
[[ "$result" == closed ]]
for bad in 0 4095 0101 unavailable; do
  if run_case "$bad" 2>/dev/null; then
    echo "expected startup to abort on $bad" >&2
    exit 1
  fi
done

run_service() {
  bash -euc "$(declare -f ovs-vsctl); $service_hook; state=\$1; detach_handoff_services" _ "$1"
}
result=$(run_service disabled)
[[ "$result" == "" ]]
result=$(run_service service)
[[ "$result" == detached ]]
for bad in unavailable missing invalid internal changed; do
  if run_service "$bad" 2>/dev/null; then
    echo "expected service startup to abort on $bad" >&2
    exit 1
  fi
done

dpdk=$(dirname "$script")/start-ovs-dpdk-v2.sh
restart=$(grep -n 'ovs-ctl restart --no-ovsdb-server' "$dpdk" | cut -d: -f1)
check=$(grep -n '^handoff_ports=' "$dpdk" | cut -d: -f1)
[[ "$check" -lt "$restart" ]]
block=$(sed -n '/^handoff_ports=/,/^fi$/p' "$dpdk")
run_dpdk() {
  bash -euc "$(declare -f ovs-vsctl); state=\$1; $block" _ "$1"
}
run_dpdk disabled
if run_dpdk 101 2>/dev/null || run_dpdk service 2>/dev/null; then
  echo "DPDK accepted a persisted gateway handoff" >&2
  exit 1
fi
echo PASS
