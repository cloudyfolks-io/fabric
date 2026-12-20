#!/bin/bash
set -euo pipefail
shopt -s expand_aliases

alias ovn-ctl="${OVN_CTL:-/usr/share/ovn/scripts/ovn-ctl}"

ENABLE_SSL=${ENABLE_SSL:-false}

# The liveness probe runs this script with the argument "liveness". A member
# that is a candidate disconnected from the cluster cannot reach a quorum, for
# example while the whole fabric is down. Restarting it does not help and the
# restart backoff delays the election once the fabric is back, so the liveness
# probe fails for that state only after it lasted OVN_CANDIDATE_GRACE seconds.
# The readiness probe still fails at once.
MODE=${1:-readiness}
OVN_CANDIDATE_GRACE=${OVN_CANDIDATE_GRACE:-600}
OVN_HEALTHCHECK_STATE_DIR=${OVN_HEALTHCHECK_STATE_DIR:-/var/run/ovn}

# candidate_too_long DB: true when DB has been a disconnected candidate for
# longer than the grace period of the liveness probe (always for readiness).
candidate_too_long() {
    [[ "${MODE}" != "liveness" ]] && return 0
    local since_file="${OVN_HEALTHCHECK_STATE_DIR}/healthcheck-candidate-since-$1" now since
    now=$(date +%s)
    if [[ ! -s "${since_file}" ]]; then
        echo "${now}" > "${since_file}"
    fi
    since=$(cat "${since_file}")
    if (( now - since >= OVN_CANDIDATE_GRACE )); then
        return 0
    fi
    echo "$1 is a disconnected candidate since $(( now - since ))s (grace ${OVN_CANDIDATE_GRACE}s)"
    return 1
}

# candidate_cleared DB: forget the start of a disconnected candidacy.
candidate_cleared() {
    rm -f "${OVN_HEALTHCHECK_STATE_DIR}/healthcheck-candidate-since-$1"
}

ovn-ctl status_northd
ovn-ctl status_ovnnb | grep -q '^running'
ovn-ctl status_ovnsb | grep -q '^running'

# Standalone (single-replica) mode has no raft cluster, so `cluster/status` is
# not applicable. Fall back to a storage-status check on each local DB.
if [[ -z "${NODE_IPS:-}" ]]; then
    nb_storage=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl ovsdb-server/get-db-storage-status OVN_Northbound)
    sb_storage=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl ovsdb-server/get-db-storage-status OVN_Southbound)
    if echo "${nb_storage}" | grep -q "inconsistent"; then
        echo "nb health check failed: ${nb_storage}"
        exit 1
    fi
    if echo "${sb_storage}" | grep -q "inconsistent"; then
        echo "sb health check failed: ${sb_storage}"
        exit 1
    fi
    exit 0
fi

nb_status=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound | grep Status)
sb_status=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl cluster/status OVN_Southbound | grep Status)
nb_role=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound | grep Role)
sb_role=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl cluster/status OVN_Southbound | grep Role)

if ! echo ${nb_status} | grep -v "failed"; then
    echo "nb health check failed"
    exit 1
fi
if ! echo ${sb_status} | grep -v "failed"; then
    echo "sb health check failed"
    exit 1
fi

if echo ${nb_status} | grep "disconnected" && echo ${nb_role} | grep "candidate"; then
    if candidate_too_long nb; then
        echo "nb health check failed"
        exit 1
    fi
else
    candidate_cleared nb
fi
if echo ${sb_status} | grep "disconnected" && echo ${sb_role} | grep "candidate"; then
    if candidate_too_long sb; then
        echo "sb health check failed"
        exit 1
    fi
else
    candidate_cleared sb
fi

if echo ${nb_status} | grep -q "joining"; then
    echo "nb health check failed: stuck in joining state"
    exit 1
fi
if echo ${sb_status} | grep -q "joining"; then
    echo "sb health check failed: stuck in joining state"
    exit 1
fi
