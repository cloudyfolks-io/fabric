#!/bin/bash
set -euo pipefail
shopt -s expand_aliases

# A newer pod of this node has taken over the daemons. The DaemonSet rollout goes on
# to the next node when an old pod turns unready, also while the newer pod crash
# loops, so report healthy for as long as that pod exists.
if [ -f /tmp/ovs-ovn-owner ]; then
  owner=$(cat /var/run/openvswitch/ovs-ovn-owner 2>/dev/null || true)
  if [ -n "$owner" ] && [ "$owner" != "$(cat /tmp/ovs-ovn-owner)" ]; then
    # --request-timeout would make kubectl ignore the in-cluster config
    state=$(timeout 10 kubectl -n "$POD_NAMESPACE" get pod "$owner" -o jsonpath='alive{.metadata.deletionTimestamp}' 2>/dev/null || true)
    if [ "$state" = alive ]; then
      echo "superseded by pod $owner"
      exit 0
    fi
  fi
fi

OVN_DB_IPS=${OVN_DB_IPS:-}
ENABLE_SSL=${ENABLE_SSL:-false}

function gen_conn_str {
  if [[ -z "${OVN_DB_IPS}" ]]; then
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x="tcp:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    else
      x="ssl:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    fi
  else
    t=$(echo -n "${OVN_DB_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x=$(for i in ${t}; do echo -n "tcp:[$i]:$1",; done| sed 's/,$//')
    else
      x=$(for i in ${t}; do echo -n "ssl:[$i]:$1",; done| sed 's/,$//')
    fi
  fi
  echo "$x"
}

# echo Connecting OVN SB "$(gen_conn_str 6642)"
if [[ "$ENABLE_SSL" == "false" ]]; then
  ovsdb-client list-dbs
else
  ovsdb-client -p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert list-dbs
fi
alias ovs-ctl='/usr/share/openvswitch/scripts/ovs-ctl'
alias ovn-ctl='/usr/share/ovn/scripts/ovn-ctl'

ovs-ctl status
ovn-ctl status_controller

# check if ovn-controller can write to ovn sb db
file="/var/log/ovn/ovn-controller.log"
if [ -e $file ]
then
  result=$(tail -6 $file 2>/dev/null || true)
  if [[ "$result" =~ "clustered database server has stale data" ]]
  then
    echo "check write to ovn sb db, clustered database server has stale data, run sb-cluster-state-reset command to restore"
    pid=$(cat /var/run/ovn/ovn-controller.pid)
    ovn-appctl -t /var/run/ovn/ovn-controller.$pid.ctl sb-cluster-state-reset
    echo "finish exec cmd sb-cluster-state-reset"
  else
    echo "check write to ovn sb db success"
  fi
fi
