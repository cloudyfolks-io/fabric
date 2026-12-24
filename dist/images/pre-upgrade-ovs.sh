#!/bin/bash

set -euo pipefail

POD_NAMESPACE=${POD_NAMESPACE:-kube-system}

mapfile -t ovs_pods < <(kubectl -n "${POD_NAMESPACE}" get pod -l app=ovs -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')

if [ "${#ovs_pods[@]}" -eq 0 ]; then
    echo "no ovs-ovn pods found in namespace ${POD_NAMESPACE}, skip pre-upgrade ovn-match-northd-version setup"
    exit 0
fi

for pod in "${ovs_pods[@]}"; do
    echo "setting ovn-match-northd-version=true in pod ${pod}"
    if kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c openvswitch -- \
        ovs-vsctl --timeout=10 set open . external-ids:ovn-match-northd-version=true; then
        continue
    fi
    # A node whose daemons are down, as behind a crash looping pod, must not block the
    # upgrade which repairs it. start-ovs.sh sets the option when it starts them.
    if kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c openvswitch -- ovsdb-client list-dbs; then
        exit 1
    fi
    echo "warning: the database of pod ${pod} does not answer, skip it"
done
