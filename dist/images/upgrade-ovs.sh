#!/bin/bash

set -ex
set -o pipefail

OVN_DB_IPS=${OVN_DB_IPS:-}
OVN_NB_ADDR=${OVN_NB_ADDR:-}
ENABLE_SSL=${ENABLE_SSL:-false}
POD_NAMESPACE=${POD_NAMESPACE:-kube-system}
OVN_VERSION_COMPATIBILITY=${OVN_VERSION_COMPATIBILITY:-}

SSL_OPTIONS=
if [ "$ENABLE_SSL" != "false" ]; then
    SSL_OPTIONS="-p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert"
fi

function gen_conn_str {
  if [[ -z "${OVN_DB_IPS}" ]]; then
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x="tcp:[${OVN_NB_SERVICE_HOST}]:${OVN_NB_SERVICE_PORT}"
    else
      x="ssl:[${OVN_NB_SERVICE_HOST}]:${OVN_NB_SERVICE_PORT}"
    fi
  else
    t=$(echo -n "${OVN_DB_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x=$(for i in ${t}; do echo -n "tcp:[$i]:$1,"; done | sed 's/,$//')
    else
      x=$(for i in ${t}; do echo -n "ssl:[$i]:$1,"; done | sed 's/,$//')
    fi
  fi
  echo "$x"
}

nb_addr="${OVN_NB_ADDR:-$(gen_conn_str 6641)}"

# Deletes the pods of an OnDelete DaemonSet which run an old template, one node at a time.
function replace_ovs_pods {
  local ds=$1 app=$2 revision node pod
  revision=$(kubectl -n $POD_NAMESPACE get controllerrevision --no-headers |
    awk -v ds="daemonset.apps/$ds" '$2 == ds {print $3, $1}' | sort -nr | awk 'NR == 1 {print $2}')
  revision=${revision#"$ds"-}
  [ -n "$revision" ]
  for node in $(kubectl -n $POD_NAMESPACE get pod -l app=$app -o jsonpath='{.items[*].spec.nodeName}'); do
    pod=$(kubectl -n $POD_NAMESPACE get pod -l "app=$app,controller-revision-hash!=$revision" --field-selector spec.nodeName=$node -o name)
    [ -n "$pod" ] || continue
    echo "deleting $pod on node $node"
    kubectl -n $POD_NAMESPACE delete $pod
    until [ -n "$(kubectl -n $POD_NAMESPACE get pod -l app=$app,controller-revision-hash=$revision --field-selector spec.nodeName=$node -o name)" ]; do
      echo "waiting for $ds pod on node $node to be created"
      sleep 1
    done
    kubectl -n $POD_NAMESPACE wait pod --for=condition=ready -l app=$app --field-selector spec.nodeName=$node --timeout=300s
  done
}

function wait_ovs {
  local ds=$1 app=$2
  if [ "$(kubectl -n $POD_NAMESPACE get ds $ds -o jsonpath='{.spec.updateStrategy.type}')" = OnDelete ]; then
    replace_ovs_pods $ds $app
  else
    kubectl -n $POD_NAMESPACE rollout status ds/$ds
  fi
}

# Every ovn-controller must run a new pod before the databases and northd change.
wait_ovs ovs-ovn ovs
dpdk=$(kubectl -n $POD_NAMESPACE get ds ovs-ovn-dpdk --ignore-not-found -o name)
[ -z "$dpdk" ] || wait_ovs ovs-ovn-dpdk ovs-dpdk

# the chart pauses these in an upgrade, central first
kubectl -n $POD_NAMESPACE patch deploy ovn-central --type=merge -p '{"spec":{"paused":null}}'
kubectl -n $POD_NAMESPACE rollout status deploy ovn-central --timeout=600s
kubectl -n $POD_NAMESPACE patch deploy fabric-controller --type=merge -p '{"spec":{"paused":null}}'
kubectl -n $POD_NAMESPACE rollout status deploy fabric-controller --timeout=600s

while true; do
  if [ x`ovn-nbctl --db=$nb_addr $SSL_OPTIONS get NB_Global . options | grep -o 'version_compatibility='` != "x" ]; then
    value=`ovn-nbctl --db=$nb_addr $SSL_OPTIONS get NB_Global . options:version_compatibility | sed -e 's/^"//' -e 's/"$//'`
    echo "ovn NB_Global option version_compatibility is already set to $value"
    if [ "$value" = "$OVN_VERSION_COMPATIBILITY" -o "$value" = "_$OVN_VERSION_COMPATIBILITY" ]; then
      break
    fi
  fi
  echo "waiting for ovn NB_Global option version_compatibility to be set..."
  sleep 3
done

# Whether northd runs the version of every ovn-controller. The internal version is
# <package>-<SB schema>-<actions>.<minor>.
function versions_match {
  local northd pod version
  northd=$(ovn-nbctl --db=$nb_addr $SSL_OPTIONS get NB_Global . options:northd_internal_version | tr -d '"')
  for pod in $ovs_pods; do
    version=$(kubectl -n $POD_NAMESPACE exec $pod -c openvswitch -- ovn-controller --version |
      awk '/^ovn-controller /{package=$2} /^SB DB Schema /{schema=$4} END {print package "-" schema "-"}')
    if [[ "$northd" != "$version"* ]]; then
      echo "$pod runs $version, northd runs $northd"
      return 1
    fi
  done
}

function image_of {
  kubectl -n $POD_NAMESPACE get $1 -o jsonpath='{.spec.template.spec.containers[0].image}'
}

ovs_pods=$(kubectl -n $POD_NAMESPACE get pod -l 'app in (ovs,ovs-dpdk)' -o name)
# Another ovn-central image is the first step of a rollback: ovn-central goes back
# before the nodes do, and the versions stay apart.
held_back=false
attempts=100
if [ "$(image_of deploy/ovn-central)" != "$(image_of ds/ovs-ovn)" ]; then
  held_back=true
  attempts=10
fi
matched=true
until versions_match; do
  attempts=$((attempts - 1))
  if [ $attempts -le 0 ]; then
    [ $held_back = true ]
    echo "ovn-central runs another image than ovs-ovn, leaving ovn-match-northd-version off"
    matched=false
    break
  fi
  sleep 3
done

if [ $matched = true ]; then
  for pod in $ovs_pods; do
    kubectl -n $POD_NAMESPACE exec $pod -c openvswitch -- ovs-vsctl --timeout=10 \
      set open . external-ids:ovn-match-northd-version=true -- \
      remove open . external-ids fabric-hold-northd-match
  done
fi

ovn-nbctl --db=$nb_addr $SSL_OPTIONS set NB_Global . options:version_compatibility=_$OVN_VERSION_COMPATIBILITY
