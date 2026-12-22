#!/bin/bash

set -euo pipefail

POD_NAMESPACE=${POD_NAMESPACE:-kube-system}

# The hold keeps ovn-match-northd-version off on a node from the start of its new
# ovs-ovn pod until the post-upgrade hook sees the new northd. A pod of an older
# image ignores the hold and keeps the match on, so that it freezes instead of
# reading the flows of a newer northd.
for app in ovs ovs-dpdk; do
    start=/fabric/start-ovs.sh
    [ "${app}" = ovs ] || start=/fabric/start-ovs-dpdk-v2.sh
    pods=$(kubectl -n "${POD_NAMESPACE}" get pod -l "app=${app}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
    for pod in ${pods}; do
        echo "holding ovn-match-northd-version in pod ${pod}"
        kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c openvswitch -- bash -ec '
            ovs-vsctl --timeout=10 set open . external-ids:fabric-hold-northd-match=true
            if grep -q fabric-hold-northd-match "$1"; then
                ovs-vsctl --timeout=10 set open . external-ids:ovn-match-northd-version=false
                # a node which is already behind applies nothing until a recompute
                ovn-appctl -t ovn-controller recompute || true
            else
                ovs-vsctl --timeout=10 set open . external-ids:ovn-match-northd-version=true
            fi' bash "${start}"
    done
done
