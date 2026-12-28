#!/bin/bash
set -euo pipefail



HW_OFFLOAD=${HW_OFFLOAD:-false}
ENABLE_SSL=${ENABLE_SSL:-false}
OVN_DB_IPS=${OVN_DB_IPS:-}
OVN_SB_ADDR=${OVN_SB_ADDR:-}
TUNNEL_TYPE=${TUNNEL_TYPE:-geneve}
FLOW_LIMIT=${FLOW_LIMIT:-10}
DEBUG_WRAPPER=${DEBUG_WRAPPER:-}
OVN_REMOTE_PROBE_INTERVAL=${OVN_REMOTE_PROBE_INTERVAL:-10000}
OVN_REMOTE_OPENFLOW_INTERVAL=${OVN_REMOTE_OPENFLOW_INTERVAL:-180}

echo "OVN_REMOTE_PROBE_INTERVAL is set to $OVN_REMOTE_PROBE_INTERVAL"
echo "OVN_REMOTE_OPENFLOW_INTERVAL is set to $OVN_REMOTE_OPENFLOW_INTERVAL"

# https://bugs.launchpad.net/neutron/+bug/1776778
if grep -q "3.10.0-862" /proc/version
then
    echo "kernel version 3.10.0-862 has a nat related bug that will affect ovs function, please update to a version greater than 3.10.0-898"
    exit 1
fi

# https://bugs.launchpad.net/ubuntu/+source/linux/+bug/1794232
if [ ! -f "/proc/net/if_inet6" ] && grep -q "3.10" /proc/version ; then
    echo "geneve requires ipv6, please add ipv6.disable=0 to kernel follow the instruction below:"
    echo "
vi /etc/default/grub
find GRUB_CMDLINE_LINUX=  and change ipv6.disable=1 to ipv6.disable=0
grub2-mkconfig -o /boot/grub2/grub.cfg
reboot
cat /proc/cmdline"
    exit 1
fi

function cgroup_match {
  if [ $1 -le 0 ]; then
    return 1
  fi
  hash1=$(md5sum /proc/"$1"/cgroup | awk '{print $1}')
  hash2=$(md5sum /proc/"$2"/cgroup | awk '{print $1}')
  test -n "$hash1" -a "x$hash1" = "x$hash2"
}

function quit {
  set -x
  gen_name=$(kubectl -n "${POD_NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.metadata.generateName}')
  revision_hash=$(kubectl -n "${POD_NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.metadata.labels.controller-revision-hash}')
  revision=$(kubectl -n "${POD_NAMESPACE}" get controllerrevision "${gen_name}${revision_hash}" --ignore-not-found -o jsonpath='{.revision}')
  ds_name=${gen_name%-}
  latest_revision=$(kubectl -n "${POD_NAMESPACE}" get controllerrevision --no-headers | awk '$2 == "daemonset.apps/'$ds_name'" {print $3}' | sort -nr | head -n1)
  if [ "x$revision" = "x" -o "x$latest_revision" = "x$revision" ]; then
    # stop ovn-controller/ovs only when the processes are in the same cgroup
    pid=$((/usr/share/ovn/scripts/ovn-ctl status_controller || printf '\n0') | tail -n1 | awk '{print $NF}')
    if cgroup_match "${pid}" self; then
      /usr/share/ovn/scripts/grace_stop_ovn_controller
    fi
    pid=$((/usr/share/openvswitch/scripts/ovs-ctl status || printf '\novsdb-server 0') | grep ovsdb-server | tail -n1 | awk '{print $NF}')
    if cgroup_match "${pid}" self; then
      /usr/share/openvswitch/scripts/ovs-ctl --no-ovs-vswitchd stop
    fi
    pid=$((/usr/share/openvswitch/scripts/ovs-ctl status || printf '\novs-vswitchd 0') | grep ovs-vswitchd | tail -n1 | awk '{print $NF}')
    if cgroup_match "${pid}" self; then
      /usr/share/openvswitch/scripts/ovs-ctl --no-ovsdb-server stop
    fi
  fi

  exit 0
}
trap quit EXIT

# update links to point to the iptables binaries
iptables -V

# From here on this pod owns the daemons of the node. The pod it replaces has to stay
# ready meanwhile, see ovs-healthcheck.sh.
echo "${POD_NAME}" | tee /tmp/ovs-ovn-owner >/var/run/openvswitch/ovs-ovn-owner

# Start ovsdb
/usr/share/openvswitch/scripts/ovs-ctl restart --no-ovs-vswitchd --system-id=random --ovsdb-server-wrapper="${DEBUG_WRAPPER}"
# Restrict the number of pthreads ovs-vswitchd creates to reduce the
# amount of RSS it uses on hosts with many cores
# https://bugzilla.redhat.com/show_bug.cgi?id=1571379
# https://bugzilla.redhat.com/show_bug.cgi?id=1572797
if [[ $(nproc) -gt 12 ]]; then
    ovs-vsctl --no-wait set Open_vSwitch . other_config:n-revalidator-threads=4
    ovs-vsctl --no-wait set Open_vSwitch . other_config:n-handler-threads=10
fi

if [ "$HW_OFFLOAD" = "true" ]; then
  ovs-vsctl --no-wait set open_vswitch . other_config:hw-offload=true
else
  ovs-vsctl --no-wait set open_vswitch . other_config:hw-offload=false
fi

# avoid warnings caused by ovs-vsctl
ovsdb_server_ctl="/var/run/openvswitch/ovsdb-server.$(cat /var/run/openvswitch/ovsdb-server.pid).ctl"
ovs-appctl -t "$ovsdb_server_ctl" vlog/set jsonrpc:file:err
ovs-appctl -t "$ovsdb_server_ctl" vlog/set reconnect:file:err

function handle_underlay_bridges() {
  bridges=($(ovs-vsctl --no-heading --columns=name find bridge external-ids:vendor=kube-ovn))
  for br in "${bridges[@]}"; do
    if ! ip link show "$br" >/dev/null; then
      # the bridge does not exist, leave it to be handled by fabric-cni
      echo "deleting ovs bridge $br"
      ovs-vsctl --no-wait del-br "$br"
    fi
  done

  bridges=($(ovs-vsctl --no-heading --columns=name find bridge external-ids:vendor=kube-ovn external-ids:exchange-link-name=true))
  for br in "${bridges[@]}"; do
    if [ -z $(ip link show $br type openvswitch 2>/dev/null || true) ]; then
      # the bridge does not exist, leave it to be handled by fabric-cni
      echo "deleting ovs bridge $br"
      ovs-vsctl --no-wait del-br "$br"
    fi
  done
}

function restore_provider_bridge_flows() {
  local br flows i
  # the mappings name every provider bridge, whatever vendor tag it carries
  for br in $(ovs-vsctl --if-exists get open . external-ids:ovn-bridge-mappings | tr -d '"' | tr ',' '\n' | cut -s -d: -f2 | sort -u) "$@"; do
    ovs-vsctl br-exists "$br" || continue
    for i in 1 2 3 4 5 6 7 8 9 10; do
      if flows=$(ovs-ofctl --timeout=5 dump-flows "$br" table=0); then
        # leave the loop only once the flow is seen, the agent flow sync may replace the table meanwhile
        if grep -qE 'priority=0,? actions=NORMAL$' <<<"$flows"; then
          continue 2
        fi
        echo "restoring default flow on provider bridge $br"
        ovs-ofctl --timeout=5 add-flow "$br" priority=0,actions=NORMAL || true
      fi
      sleep 1
    done
    echo "failed to restore default flow on provider bridge $br"
  done
}

# OVSDB may persist an active handoff across a reboot. The kernel filters
# do not survive, so close the DC VLAN before starting the datapath. The
# gateway agent can add it again only with both filters and a new permit.
function close_handoff_uplinks() {
  local ports port value dc
  ports=$(ovs-vsctl --no-wait --data=bare --no-heading --columns=_uuid find Port 'external_ids:fabric-handoff-dc!=""')
  for port in $ports; do
    value=$(ovs-vsctl --no-wait get Port "$port" external_ids:fabric-handoff-dc)
    if [[ ! $value =~ ^\"([1-9][0-9]{0,3})\"$ ]] || (( BASH_REMATCH[1] >= 4095 )); then
      echo "invalid DC handoff VLAN '$value' on $port" >&2
      return 1
    fi
    dc=${BASH_REMATCH[1]}
    # An empty trunk set admits every VLAN. Keep VLAN 0 even on drift.
    ovs-vsctl --no-wait --timeout=5 wait-until Port "$port" external_ids:fabric-handoff-dc="$dc" \
      -- add Port "$port" trunks 0 -- remove Port "$port" trunks "$dc"
  done
}

# A service system port survives a reboot in OVSDB, but its TC filters
# disappear with the veth. Only the listener can reattach after arming.
# Recheck both ownership markers and the one-interface port in the same
# transaction. Refuse to start on drift instead of deleting a foreign port.
function detach_handoff_services() {
  local interfaces id values name uid iface kind
  local -a fields
  interfaces=$(ovs-vsctl --no-wait --data=bare --no-heading --columns=_uuid find Interface 'external_ids:fabric-handoff-service!=""')
  for id in $interfaces; do
    values=$(ovs-vsctl --no-wait get Interface "$id" name external_ids:fabric-handoff-service external_ids:iface-id type)
    read -ra fields <<<"${values//$'\n'/ }"
    if (( ${#fields[@]} != 4 )); then
      echo "invalid service handoff interface $id" >&2
      return 1
    fi
    name=${fields[0]//\"/}
    uid=${fields[1]//\"/}
    iface=${fields[2]//\"/}
    kind=${fields[3]}
    if [[ ! $name =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,14}$ ||
          ! $uid =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,252}$ ||
          ! $iface =~ ^fabric-vip-([0-9]{1,3}-){4}[1-9][0-9]?$ ||
          ( $kind != '""' && $kind != system ) ]]; then
      echo "invalid service handoff identity on $id" >&2
      return 1
    fi
    ovs-vsctl --no-wait --timeout=5 wait-until Interface "$id" "name=\"$name\"" "type=$kind" \
      "external_ids:fabric-handoff-service=\"$uid\"" "external_ids:iface-id=\"$iface\"" \
      -- wait-until Port "$name" "interfaces=$id" -- del-port br-int "$name"
  done
}

close_handoff_uplinks
detach_handoff_services
handle_underlay_bridges

# Start vswitchd. restart will automatically set/unset flow-restore-wait which is not what we want
/usr/share/openvswitch/scripts/ovs-ctl restart --no-ovsdb-server --system-id=random --no-mlockall --ovs-vswitchd-wrapper="$DEBUG_WRAPPER"
/usr/share/openvswitch/scripts/ovs-ctl --protocol=udp --dport=6081 enable-protocol

# an ovs-vswitchd restart that could not save the flows leaves standalone bridges empty
restore_provider_bridge_flows

function gen_conn_str {
  if [[ -z "${OVN_DB_IPS}" ]]; then
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x="tcp:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    else
      x="ssl:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    fi
  else
    t=$(echo -n "${OVN_DB_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    local port=${1:-${KUBE_OVN_SB_PORT:-6642}}
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x=$(for i in ${t}; do echo -n "tcp:[$i]:${port}",; done| sed 's/,$//')
    else
      x=$(for i in ${t}; do echo -n "ssl:[$i]:${port}",; done| sed 's/,$//')
    fi
  fi
  echo "$x"
}
# Set remote ovn-sb for ovn-controller to connect to
ovs-vsctl set open . external-ids:ovn-remote="${OVN_SB_ADDR:-$(gen_conn_str "${KUBE_OVN_SB_PORT:-6642}")}"
ovs-vsctl set open . external-ids:ovn-remote-probe-interval="${OVN_REMOTE_PROBE_INTERVAL}"
ovs-vsctl set open . external-ids:ovn-openflow-probe-interval="${OVN_REMOTE_OPENFLOW_INTERVAL}"

# An upgrade sets the hold on every node until northd runs the version of this
# ovn-controller. With the match on, ovn-controller applies nothing until then.
if [[ -n "$(ovs-vsctl --if-exists get open . external-ids:fabric-hold-northd-match)" ]]; then
  ovs-vsctl set open . external-ids:ovn-match-northd-version="false"
else
  ovs-vsctl set open . external-ids:ovn-match-northd-version="true"
fi
ovs-vsctl set open . external-ids:ovn-encap-type="${TUNNEL_TYPE}"
ovs-vsctl set open . external-ids:hostname="${NODE_NAME}"

# Start ovn-controller
if [[ "$ENABLE_SSL" == "false" ]]; then
  /usr/share/ovn/scripts/ovn-ctl --ovn-controller-wrapper="$DEBUG_WRAPPER" restart_controller
else
  /usr/share/ovn/scripts/ovn-ctl --ovn-controller-ssl-key=/var/run/tls/key --ovn-controller-ssl-cert=/var/run/tls/cert --ovn-controller-ssl-ca-cert=/var/run/tls/cacert --ovn-controller-wrapper="$DEBUG_WRAPPER" restart_controller
  bash /fabric/fabric-tls-reload.sh ovs &
fi

chmod 600 /etc/openvswitch/*
tail --follow=name --retry /var/log/ovn/ovn-controller.log
