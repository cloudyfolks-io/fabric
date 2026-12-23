#!/bin/bash

set -euo pipefail

POD_NAMESPACE=${POD_NAMESPACE:-kube-system}

# The hold keeps ovn-match-northd-version off on a node from the start of its new
# ovs-ovn pod until the post-upgrade hook sees the new northd. A pod of an older
# image ignores the hold and keeps the match on, so that it freezes instead of
# reading the flows of a newer northd.
# A pod which does not run is skipped when another pod of its node takes the
# hold. A paused ovn-central is an upgrade which did not finish: then a node
# without any running pod does not stop the retry which repairs it.
# A running pod whose database does not answer is skipped too: no daemon of its
# node runs, as behind a crash looping pod, and the upgrade is what repairs it.
paused=$(kubectl -n "${POD_NAMESPACE}" get deploy ovn-central --ignore-not-found -o jsonpath='{.spec.paused}')
for app in ovs ovs-dpdk; do
    start=/fabric/start-ovs.sh
    [ "${app}" = ovs ] || start=/fabric/start-ovs-dpdk-v2.sh
    # the pods of a node share one database, so the newest comes last and decides
    pods=$(kubectl -n "${POD_NAMESPACE}" get pod -l "app=${app}" --sort-by=.metadata.creationTimestamp \
        -o jsonpath='{range .items[*]}{.metadata.name},{.spec.nodeName},{.status.containerStatuses[?(@.name=="openvswitch")].state.running.startedAt}{"\n"}{end}')
    held=" "
    stopped=()
    while IFS=, read -r pod node running; do
        # a pod without a node has nothing to hold
        [ -n "${node}" ] || continue
        if [ -z "${running}" ]; then
            stopped+=("${pod},${node}")
            continue
        fi
        echo "holding ovn-match-northd-version in pod ${pod}"
        if ! kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c openvswitch -- bash -ec '
            ovs-vsctl --timeout=10 set open . external-ids:fabric-hold-northd-match=true
            if grep -q fabric-hold-northd-match "$1"; then
                ovs-vsctl --timeout=10 set open . external-ids:ovn-match-northd-version=false
                # a node which is already behind applies nothing until a recompute
                ovn-appctl -t ovn-controller recompute || true
            else
                ovs-vsctl --timeout=10 set open . external-ids:ovn-match-northd-version=true
            fi' bash "${start}" </dev/null; then
            # a failing exec ends the hook here, as for a node which is down
            database=$(kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c openvswitch -- sh -c \
                'ovsdb-client --timeout=10 list-dbs >/dev/null 2>&1 && echo up || echo down' </dev/null)
            [ "${database}" = down ] || exit 1
            echo "warning: the database of pod ${pod} does not answer, going on without setting its hold"
        fi
        held+="${node} "
    done <<<"${pods}"
    for entry in ${stopped[@]+"${stopped[@]}"}; do
        pod=${entry%,*}
        node=${entry#*,}
        [[ "${held}" != *" ${node} "* ]] || continue
        if [ "${paused}" != true ]; then
            echo "node ${node} has no running openvswitch container (pod ${pod}), repair it first" >&2
            exit 1
        fi
        echo "node ${node} has no running openvswitch container, going on without setting its hold"
    done
done
