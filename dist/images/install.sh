#!/usr/bin/env bash
set -euo pipefail

REGISTRY="ghcr.io/cloudyfolks-io"
VERSION="v2.0.0-rc.1"

DEL_NON_HOST_NET_POD=${DEL_NON_HOST_NET_POD:-true}
IPV6=${IPV6:-false}
DUAL_STACK=${DUAL_STACK:-false}
ENABLE_SSL=${ENABLE_SSL:-false}
TLS_MIN_VERSION=${TLS_MIN_VERSION:-}
TLS_MAX_VERSION=${TLS_MAX_VERSION:-}
TLS_CIPHER_SUITES=${TLS_CIPHER_SUITES:-}
KUBE_OVN_TLS_ROTATION_INTERVAL=${KUBE_OVN_TLS_ROTATION_INTERVAL:-8760h}
ENABLE_VLAN=${ENABLE_VLAN:-false}
CHECK_GATEWAY=${CHECK_GATEWAY:-true}
LOGICAL_GATEWAY=${LOGICAL_GATEWAY:-false}
U2O_INTERCONNECTION=${U2O_INTERCONNECTION:-false}
ENABLE_MIRROR=${ENABLE_MIRROR:-false}
VLAN_NIC=${VLAN_NIC:-}
HW_OFFLOAD=${HW_OFFLOAD:-false}
ENABLE_LB=${ENABLE_LB:-true}
ENABLE_OVN_LB_PREFER_LOCAL=${ENABLE_OVN_LB_PREFER_LOCAL:-false}
ENABLE_NP=${ENABLE_NP:-true}
NP_ENFORCEMENT=${NP_ENFORCEMENT:-standard}
LS_DNAT_MOD_DL_DST=${LS_DNAT_MOD_DL_DST:-true}
LS_CT_SKIP_DST_LPORT_IPS=${LS_CT_SKIP_DST_LPORT_IPS:-true}
CNI_CONFIG_PRIORITY=${CNI_CONFIG_PRIORITY:-01}
ENABLE_OVN_LB_SVC=${ENABLE_OVN_LB_SVC:-false}
ENABLE_KEEP_VM_IP=${ENABLE_KEEP_VM_IP:-true}
# Only Fabric and system:masters write the objects of fabric.cloudyfolks.io.
LOCK_RECORDS=${LOCK_RECORDS:-true}
ENABLE_ARP_DETECT_IP_CONFLICT=${ENABLE_ARP_DETECT_IP_CONFLICT:-true}
ENABLE_METRICS=${ENABLE_METRICS:-true}
# comma-separated string of nodelocal DNS ip addresses
NODE_LOCAL_DNS_IP=${NODE_LOCAL_DNS_IP:-}
# comma-separated list of destination IP CIDRs that should skip conntrack processing
SKIP_CONNTRACK_DST_CIDRS=${SKIP_CONNTRACK_DST_CIDRS:-}
ENABLE_IC=${ENABLE_IC:-$(kubectl get node --show-labels | grep -qw "fabric.cloudyfolks.io/ic-gw" && echo true || echo false)}
# exchange link names of OVS bridge and the provider nic
# in the default provider-network
EXCHANGE_LINK_NAME=${EXCHANGE_LINK_NAME:-false}
# The nic to support container network can be a nic name or a group of regex
# separated by comma, if empty will use the nic that the default route use
IFACE=${IFACE:-}
# Specifies the name of the dpdk tunnel iface.
# Note that the dpdk tunnel iface and tunnel ip cidr should be different with Kubernetes api cidr, otherwise the route will be a problem.
DPDK_TUNNEL_IFACE=${DPDK_TUNNEL_IFACE:-br-phy}
ENABLE_BIND_LOCAL_IP=${ENABLE_BIND_LOCAL_IP:-true}
ENABLE_TPROXY=${ENABLE_TPROXY:-false}
OVS_VSCTL_CONCURRENCY=${OVS_VSCTL_CONCURRENCY:-100}
ENABLE_COMPACT=${ENABLE_COMPACT:-false}
SECURE_SERVING=${SECURE_SERVING:-false}
ENABLE_OVN_IPSEC=${ENABLE_OVN_IPSEC:-false}
CERT_MANAGER_IPSEC_CERT=${CERT_MANAGER_IPSEC_CERT:-false}
IPSEC_CERT_DURATION=${IPSEC_CERT_DURATION:-63072000} # 2 years in seconds
CERT_MANAGER_ISSUER_NAME=${CERT_MANAGER_ISSUER_NAME:-fabric}
ENABLE_ANP=${ENABLE_ANP:-false}
HOST_TUNNEL_SRC=${HOST_TUNNEL_SRC:-false}
OVSDB_CON_TIMEOUT=${OVSDB_CON_TIMEOUT:-3}
OVSDB_INACTIVITY_TIMEOUT=${OVSDB_INACTIVITY_TIMEOUT:-10}
ENABLE_LIVE_MIGRATION_OPTIMIZE=${ENABLE_LIVE_MIGRATION_OPTIMIZE:-true}
LEADER_ELECT_LEASE_DURATION=${LEADER_ELECT_LEASE_DURATION:-30s}
LEADER_ELECT_RENEW_DEADLINE=${LEADER_ELECT_RENEW_DEADLINE:-20s}
LEADER_ELECT_RETRY_PERIOD=${LEADER_ELECT_RETRY_PERIOD:-6s}

function ovn_central_tls_env {
  cat <<EOF
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: TLS_MIN_VERSION
              value: "$TLS_MIN_VERSION"
            - name: TLS_MAX_VERSION
              value: "$TLS_MAX_VERSION"
            - name: TLS_CIPHER_SUITES
              value: "$TLS_CIPHER_SUITES"
EOF
}

# Single-replica ovn-central mode: deploy a single Deployment-managed pod with
# OVN DB stored on a PVC, so the pod can drift to another node on host failure.
# When enabled, NODE_IPS/OVN_DB_IPS are passed empty so clients fall back to the
# ovn-nb / ovn-sb Service ClusterIPs auto-injected via OVN_*_SERVICE_HOST.
ENABLE_SINGLE_REPLICA_OVN=${ENABLE_SINGLE_REPLICA_OVN:-false}
OVN_CENTRAL_PVC_SIZE=${OVN_CENTRAL_PVC_SIZE:-10Gi}
# Empty means use the cluster's default StorageClass. For real cross-node drift
# pick one that supports cross-node attach (NFS-CSI, Ceph RBD, cloud EBS, ...).
OVN_CENTRAL_STORAGE_CLASS=${OVN_CENTRAL_STORAGE_CLASS:-}

# Service exposure for ovn-nb / ovn-sb / ovn-northd. Default ClusterIP is
# only reachable from inside the cluster. Switch to LoadBalancer (or NodePort)
# to expose the OVN DB to data-plane components running outside the
# management cluster (e.g. Kamaji-style separated control/data planes).
OVN_CENTRAL_SERVICE_TYPE=${OVN_CENTRAL_SERVICE_TYPE:-ClusterIP}
OVN_CENTRAL_LB_IP=${OVN_CENTRAL_LB_IP:-}
OVN_CENTRAL_EXTERNAL_TRAFFIC_POLICY=${OVN_CENTRAL_EXTERNAL_TRAFFIC_POLICY:-}

PROBE_HTTP_SCHEME="HTTP"
if [ "$SECURE_SERVING" = "true" ]; then
  PROBE_HTTP_SCHEME="HTTPS"
fi

# debug
DEBUG_WRAPPER=${DEBUG_WRAPPER:-}
RUN_AS_USER=65534 # run as nobody
if [ "$ENABLE_OVN_IPSEC" = "true" -o -n "$DEBUG_WRAPPER" ]; then
  RUN_AS_USER=0
fi

KUBELET_DIR=${KUBELET_DIR:-/var/lib/kubelet}
LOG_DIR=${LOG_DIR:-/var/log}

CNI_CONF_DIR="/etc/cni/net.d"
CNI_BIN_DIR="/opt/cni/bin"

IMAGE_PULL_POLICY="IfNotPresent"
POD_CIDR="10.16.0.0/16"                     # Do NOT overlap with NODE/SVC/JOIN CIDR
POD_GATEWAY="10.16.0.1"
SVC_CIDR="10.96.0.0/12"                     # Do NOT overlap with NODE/POD/JOIN CIDR
JOIN_CIDR="100.64.0.0/16"                   # Do NOT overlap with NODE/POD/SVC CIDR
PINGER_EXTERNAL_ADDRESS="1.1.1.1"           # Pinger check external ip probe
PINGER_EXTERNAL_DOMAIN="cloudyfolks.com."         # Pinger check external domain probe
SVC_YAML_IPFAMILYPOLICY=""
if [ "$IPV6" = "true" ]; then
  POD_CIDR="fd00:10:16::/112"               # Do NOT overlap with NODE/SVC/JOIN CIDR
  POD_GATEWAY="fd00:10:16::1"
  SVC_CIDR="fd00:10:96::/108"               # Do NOT overlap with NODE/POD/JOIN CIDR
  JOIN_CIDR="fd00:100:64::/112"             # Do NOT overlap with NODE/POD/SVC CIDR
  PINGER_EXTERNAL_ADDRESS="2606:4700:4700::1111"
  PINGER_EXTERNAL_DOMAIN="google.com."
fi
if [ "$DUAL_STACK" = "true" ]; then
  POD_CIDR="10.16.0.0/16,fd00:10:16::/112"               # Do NOT overlap with NODE/SVC/JOIN CIDR
  POD_GATEWAY="10.16.0.1,fd00:10:16::1"
  SVC_CIDR="10.96.0.0/12,fd00:10:96::/108"               # Do NOT overlap with NODE/POD/JOIN CIDR
  JOIN_CIDR="100.64.0.0/16,fd00:100:64::/112"            # Do NOT overlap with NODE/POD/SVC CIDR
  PINGER_EXTERNAL_ADDRESS="1.1.1.1,2606:4700:4700::1111"
  PINGER_EXTERNAL_DOMAIN="google.com."
  SVC_YAML_IPFAMILYPOLICY="ipFamilyPolicy: PreferDualStack"
fi

EXCLUDE_IPS=""                                    # EXCLUDE_IPS for default subnet
LABEL="node-role.kubernetes.io/control-plane"     # The node label to deploy OVN DB
DEPRECATED_LABEL="node-role.kubernetes.io/master" # The node label to deploy OVN DB in earlier versions
NETWORK_TYPE="geneve"                             # vlan or (geneve or vxlan)
TUNNEL_TYPE="geneve"                              # geneve or vxlan. ATTENTION: some networkpolicy cannot take effect when using vxlan
POD_NIC_TYPE="veth-pair"                          # veth-pair or internal-port

# VLAN Config only take effect when NETWORK_TYPE is vlan
VLAN_INTERFACE_NAME=""
VLAN_ID="100"

if [ "$ENABLE_VLAN" = "true" ]; then
  NETWORK_TYPE="vlan"
  if [ "$VLAN_NIC" != "" ]; then
    VLAN_INTERFACE_NAME="$VLAN_NIC"
  fi
fi

# hybrid dpdk
HYBRID_DPDK="false"
DPDK_TAG="${VERSION}-dpdk"
DPDK_CPU="1000m"                        # Default CPU configuration for if --dpdk-cpu flag is not included
DPDK_MEMORY="2Gi"                       # Default Memory configuration for it --dpdk-memory flag is not included

# performance
GC_INTERVAL=360
INSPECT_INTERVAL=20

display_help() {
    echo "Usage: $0 [option...]"
    echo
    echo "  -h, --help               Print Help (this message) and exit"
    echo "  --with-hybrid-dpdk       Install fabric with nodes which run ovs-dpdk or ovs-kernel"
    echo "  --dpdk-tag=<tag>         Specify the tag of DPDK image, default is $DPDK_TAG"
    echo "  --dpdk-cpu=<amount>m     Configure DPDK to use a specific amount of CPU"
    echo "  --dpdk-memory=<amount>Gi Configure DPDK to use a specific amount of memory"
    echo
    exit 0
}

if [ -n "${1-}" ]
then
  set +u
  while :; do
    case $1 in
      -h|--help)
        display_help
      ;;
      --with-hybrid-dpdk)
        HYBRID_DPDK="true"
      ;;
      --dpdk-tag)
        DPDK_TAG="${1#*=}"
      ;;
      --dpdk-cpu=*)
        DPDK_CPU="${1#*=}"
        if [[ $DPDK_CPU =~ ^[0-9]+(m)$ ]]
        then
           echo "CPU $DPDK_CPU"
        else
           echo "$DPDK_CPU is not valid, please use the format --dpdk-cpu=<amount>m"
           exit 1
        fi
      ;;
      --dpdk-memory=*)
        DPDK_MEMORY="${1#*=}"
        if [[ $DPDK_MEMORY =~ ^[0-9]+(Gi)$ ]]
        then
           echo "MEMORY $DPDK_MEMORY"
        else
           echo "$DPDK_MEMORY is not valid, please use the format --dpdk-memory=<amount>Gi"
           exit 1
        fi
      ;;
      -?*)
        echo "Unknown argument $1"
        exit 1
      ;;
      *) break
    esac
    shift
  done
  set -u
fi

echo "-------------------------------"
echo "fabric Version:       $VERSION"
echo "Default Network Mode: $NETWORK_TYPE"
if [[ $NETWORK_TYPE = "vlan" ]];then
  echo "Default Vlan Nic:     $VLAN_INTERFACE_NAME"
  echo "Default Vlan ID:      $VLAN_ID"
fi
echo "Default Subnet CIDR:  $POD_CIDR"
echo "Join Subnet CIDR:     $JOIN_CIDR"
echo "Enable SVC LB:        $ENABLE_LB"
echo "Enable Networkpolicy: $ENABLE_NP"
echo "Enable Mirror:        $ENABLE_MIRROR"
echo "-------------------------------"

if [[ $ENABLE_SSL = "true" ]];then
  echo "[Step 0/6] Generate SSL key and cert"
  exist=$(kubectl get secret -n kube-system fabric-tls --ignore-not-found)
  if [[ $exist == "" ]];then
    if command -v docker &> /dev/null; then
      docker run --rm -v "$PWD":/etc/ovn $REGISTRY/fabric:$VERSION bash generate-ssl.sh
    elif command -v ctr &> /dev/null; then
      ctr image pull $REGISTRY/fabric:$VERSION
      ctr run --rm --mount type=bind,src="$PWD",dst=/etc/ovn,options=rbind:rw $REGISTRY/fabric:$VERSION 0 bash generate-ssl.sh
    else
      echo "ERROR: No docker or ctr found"
      exit 1
    fi
    kubectl create secret generic -n kube-system fabric-tls --from-file=cacert=cacert.pem --from-file=cert=ovn-cert.pem --from-file=key=ovn-privkey.pem
    rm -rf cakey.pem cacert.pem ovn-cert.pem ovn-privkey.pem ovn-req.pem
  fi
  echo "-------------------------------"
  echo ""
fi

echo "[Step 1/6] Label fabric-master node and label datapath type"
count=$(kubectl get no -l$LABEL --no-headers | wc -l)
node_label="$LABEL"
if [ "${count}" -eq 0 ]; then
  count=$(kubectl get no -l$DEPRECATED_LABEL --no-headers | wc -l)
  node_label="$DEPRECATED_LABEL"
  if [ "${count}" -eq 0 ]; then
    echo "ERROR: No node with label $LABEL or $DEPRECATED_LABEL found"
    exit 1
  fi
fi
kubectl label no -l$node_label fabric/role=master --overwrite

echo "-------------------------------"
echo ""

echo "[Step 2/6] Install OVN components"
addresses=$(kubectl get no -lfabric/role=master --no-headers -o wide | awk '{print $6}' | tr \\n ',' | sed 's/,$//')
count=$(kubectl get no -lfabric/role=master --no-headers | wc -l)

# Reject in-place OVN_CENTRAL_MODE switches that would silently drop the live
# OVN DB. Mirror the Helm chart's lookup-based guard so install.sh users get
# the same protection. The Deployment's host-config-ovn volume tells us
# whether the existing release is raft (hostPath) or single (PVC).
if kubectl get deployment -n kube-system ovn-central >/dev/null 2>&1; then
  existing_host_path=$(kubectl get deployment -n kube-system ovn-central \
    -o jsonpath='{.spec.template.spec.volumes[?(@.name=="host-config-ovn")].hostPath.path}' 2>/dev/null)
  existing_pvc=$(kubectl get deployment -n kube-system ovn-central \
    -o jsonpath='{.spec.template.spec.volumes[?(@.name=="host-config-ovn")].persistentVolumeClaim.claimName}' 2>/dev/null)
  if [ "$ENABLE_SINGLE_REPLICA_OVN" = "true" ] && [ -n "$existing_host_path" ]; then
    echo "ERROR: Refusing to switch in place from raft cluster mode (hostPath /etc/ovn) to single-replica mode (PVC)."
    echo "       The new ovn-central pod would start against an empty PVC and lose all live OVN state."
    echo "       Migrate explicitly: backup the DB, kubectl delete deployment ovn-central, then re-run install.sh."
    exit 1
  fi
  if [ "$ENABLE_SINGLE_REPLICA_OVN" != "true" ] && [ -n "$existing_pvc" ]; then
    echo "ERROR: Refusing to switch in place from single-replica mode (PVC) to raft cluster mode (hostPath)."
    echo "       The cluster-mode ovn-central would start without the PVC-backed DB. Migrate explicitly."
    exit 1
  fi
fi

if [ "$ENABLE_SINGLE_REPLICA_OVN" = "true" ]; then
  # In single-replica mode the OVN DB lives on a PVC, so NODE_IPS/OVN_DB_IPS
  # must be empty (clients use the Service ClusterIPs) and the Deployment runs
  # exactly one pod.
  addresses=""
  count=1
  echo "Install ovn-central as a single-replica Deployment backed by PVC ovn-central-data"
else
  echo "Install OVN DB in $addresses"
fi

# Pre-compute the YAML fragments that differ between cluster and single mode.
# These are injected into the ovn.yaml HEREDOC below via ${VAR} expansion.
if [ "$ENABLE_SINGLE_REPLICA_OVN" = "true" ]; then
  OVN_NB_LEADER_SELECTOR=""
  OVN_SB_LEADER_SELECTOR=""
  OVN_NORTHD_LEADER_SELECTOR=""
  OVN_CENTRAL_STRATEGY_BODY="    type: Recreate"
  OVN_CENTRAL_AFFINITY_BLOCK="      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels:
                  app: ovn-central
              topologyKey: kubernetes.io/hostname"
  OVN_CENTRAL_CONFIG_VOLUME="        - name: host-config-ovn
          persistentVolumeClaim:
            claimName: ovn-central-data"
  OVN_CENTRAL_PVC_BLOCK="---
kind: PersistentVolumeClaim
apiVersion: v1
metadata:
  name: ovn-central-data
  namespace: kube-system
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: ${OVN_CENTRAL_PVC_SIZE}"
  if [ -n "${OVN_CENTRAL_STORAGE_CLASS}" ]; then
    OVN_CENTRAL_PVC_BLOCK="${OVN_CENTRAL_PVC_BLOCK}
  storageClassName: \"${OVN_CENTRAL_STORAGE_CLASS}\""
  fi
else
  OVN_NB_LEADER_SELECTOR='    ovn-nb-leader: "true"'
  OVN_SB_LEADER_SELECTOR='    ovn-sb-leader: "true"'
  OVN_NORTHD_LEADER_SELECTOR='    ovn-northd-leader: "true"'
  OVN_CENTRAL_STRATEGY_BODY="    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
    type: RollingUpdate"
  OVN_CENTRAL_AFFINITY_BLOCK="      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels:
                  app: ovn-central
              topologyKey: kubernetes.io/hostname"
  OVN_CENTRAL_CONFIG_VOLUME="        - name: host-config-ovn
          hostPath:
            path: /etc/origin/ovn"
  OVN_CENTRAL_PVC_BLOCK=""
fi

# Optional LoadBalancer / NodePort tweaks for the three ovn-central Services.
OVN_CENTRAL_LB_BLOCK=""
if [ "$OVN_CENTRAL_SERVICE_TYPE" = "LoadBalancer" ] && [ -n "$OVN_CENTRAL_LB_IP" ]; then
  OVN_CENTRAL_LB_BLOCK="  loadBalancerIP: \"$OVN_CENTRAL_LB_IP\""
fi
OVN_CENTRAL_ETP_BLOCK=""
if { [ "$OVN_CENTRAL_SERVICE_TYPE" = "LoadBalancer" ] || [ "$OVN_CENTRAL_SERVICE_TYPE" = "NodePort" ]; } && [ -n "$OVN_CENTRAL_EXTERNAL_TRAFFIC_POLICY" ]; then
  OVN_CENTRAL_ETP_BLOCK="  externalTrafficPolicy: $OVN_CENTRAL_EXTERNAL_TRAFFIC_POLICY"
fi
# MetalLB shared-IP annotation for the three Services so they can colocate on
# the same loadBalancerIP. Harmless on non-MetalLB providers.
OVN_CENTRAL_SVC_ANNOTATIONS=""
if [ "$OVN_CENTRAL_SERVICE_TYPE" = "LoadBalancer" ] && [ -n "$OVN_CENTRAL_LB_IP" ]; then
  OVN_CENTRAL_SVC_ANNOTATIONS="  annotations:
    metallb.universe.tf/allow-shared-ip: fabric-central"
fi
# externalOvnCentral.endpoint is a single IP, so all three OVN Services must
# land on the same VIP. Without an explicit loadBalancerIP cloud LB controllers
# assign three separate IPs and tenant clusters can only reach one of NB/SB/
# northd. Mirror the Helm chart's fabric.validateService guard here.
if [ "$OVN_CENTRAL_SERVICE_TYPE" = "LoadBalancer" ] && [ -z "$OVN_CENTRAL_LB_IP" ]; then
  echo "ERROR: OVN_CENTRAL_SERVICE_TYPE=LoadBalancer requires OVN_CENTRAL_LB_IP to be set so the three OVN Services share a single VIP."
  echo "       Pick a VIP, configure your LB controller to assign it (MetalLB allow-shared-ip annotation is emitted automatically), then re-run install.sh."
  exit 1
fi

# /etc/ovn is mounted from a PVC in single-replica mode. Some backends (e.g.
# root-squashed NFS, which the docs recommend for failover) reject chown by
# root, so make the OVN DB directory's chown best-effort there. ovn-central
# runs as `nobody` and creates new files with the right owner regardless.
if [ "$ENABLE_SINGLE_REPLICA_OVN" = "true" ]; then
  OVN_CENTRAL_INIT_CHOWN_CMD="chown -R nobody: /var/run/ovn /var/log/ovn && (chown -R nobody: /etc/ovn 2>/dev/null || echo 'chown /etc/ovn skipped (likely root-squashed NFS); ovn will write as nobody anyway')"
else
  OVN_CENTRAL_INIT_CHOWN_CMD="chown -R nobody: /var/run/ovn /etc/ovn /var/log/ovn"
fi

# BEGIN GENERATED FABRIC CRD BUNDLE
cat <<'EOF' > fabric-crd.yaml
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: bgp-confs.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: BgpConf
    listKind: BgpConfList
    plural: bgp-confs
    singular: bgp-conf
  scope: Cluster
  versions:
  - name: v1
    schema:
      openAPIV3Schema:
        description: |-
          BgpConf configures the per-node FRR agent. IPv6 is not supported:
          neighbour addresses, the router id and the advertise filter must all
          be IPv4, and the agent rejects the configuration otherwise.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              advertiseFilter:
                items:
                  type: string
                type: array
              bfd:
                description: |-
                  BFD sets the BFD timers of every peer with bfd: true. Without it, or
                  for a field left out, FRR uses its defaults: detect multiplier 3,
                  receive and transmit intervals 300 ms.
                properties:
                  detectMultiplier:
                    description: |-
                      DetectMultiplier is the number of control packets that may be missed
                      before the session goes down.
                    format: int32
                    maximum: 255
                    minimum: 2
                    type: integer
                  receiveIntervalMs:
                    description: |-
                      ReceiveIntervalMs is the shortest interval, in milliseconds, at which
                      this node wants to receive control packets.
                    format: int32
                    maximum: 60000
                    minimum: 10
                    type: integer
                  transmitIntervalMs:
                    description: |-
                      TransmitIntervalMs is the shortest interval, in milliseconds, at which
                      this node sends control packets.
                    format: int32
                    maximum: 60000
                    minimum: 10
                    type: integer
                type: object
              connectTime:
                type: string
              ebgpMultiHop:
                type: boolean
              gracefulRestart:
                type: boolean
              holdTime:
                type: string
              keepaliveTime:
                type: string
              localASN:
                format: int64
                maximum: 4294967295
                minimum: 0
                type: integer
              neighbours:
                items:
                  type: string
                type: array
              nodeSelector:
                additionalProperties:
                  type: string
                type: object
              password:
                type: string
              passwordSecretRef:
                description: |-
                  PasswordSecretRef names the Secret with the session password. The agent
                  reads it, so the password is not in the configuration. It wins over
                  password.
                properties:
                  key:
                    description: Key is "password" when empty.
                    type: string
                  name:
                    minLength: 1
                    type: string
                  namespace:
                    minLength: 1
                    type: string
                required:
                - name
                - namespace
                type: object
              peerASN:
                format: int64
                maximum: 4294967295
                minimum: 0
                type: integer
              peers:
                items:
                  properties:
                    address:
                      minLength: 1
                      type: string
                    asn:
                      format: int64
                      maximum: 4294967295
                      minimum: 0
                      type: integer
                    bfd:
                      type: boolean
                  required:
                  - address
                  type: object
                type: array
              redistributeTables:
                items:
                  format: int32
                  maximum: 65535
                  minimum: 1
                  type: integer
                type: array
              routerId:
                description: |-
                  RouterID is the BGP router id of the node that owns this address.
                  Every BGP speaker needs its own router id, so the agent of any other
                  node ignores it, reports that in its node status and uses the IPv4
                  InternalIP of its node. The annotation
                  fabric.cloudyfolks.io/bgp_router_id on a Node sets the id of that
                  node and wins over this field.
                type: string
            type: object
          status:
            description: |-
              BgpConfStatus reports what every FRR agent that this configuration
              selects did with it.
            properties:
              nodes:
                items:
                  properties:
                    lastUpdateTime:
                      format: date-time
                      type: string
                    message:
                      type: string
                    node:
                      type: string
                    serial:
                      description: Serial of the configuration the agent last rendered.
                      type: string
                    state:
                      enum:
                      - Applied
                      - Pending
                      - Failed
                      type: string
                  required:
                  - node
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - node
                x-kubernetes-list-type: map
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: bgpconfigurations.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: BGPConfiguration
    listKind: BGPConfigurationList
    plural: bgpconfigurations
    shortNames:
    - bgpconf
    singular: bgpconfiguration
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.localASN
      name: LocalASN
      type: integer
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: BGPConfiguration configures BGP of the nodes.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              advertiseFilter:
                items:
                  maxLength: 43
                  type: string
                maxItems: 64
                type: array
                x-kubernetes-list-type: atomic
              bfd:
                description: The BFD timers of the peers with bfd.
                properties:
                  detectMultiplier:
                    format: int32
                    maximum: 255
                    minimum: 2
                    type: integer
                  receiveIntervalMs:
                    format: int32
                    maximum: 60000
                    minimum: 10
                    type: integer
                  transmitIntervalMs:
                    format: int32
                    maximum: 60000
                    minimum: 10
                    type: integer
                type: object
              connectTime:
                type: string
              ebgpMultiHop:
                type: boolean
              gracefulRestart:
                type: boolean
              holdTime:
                type: string
              keepaliveTime:
                type: string
              localASN:
                format: int64
                maximum: 4294967295
                minimum: 1
                type: integer
              nodeSelector:
                additionalProperties:
                  type: string
                maxProperties: 16
                type: object
              passwordRef:
                description: The Secret with the session password.
                properties:
                  key:
                    default: password
                    maxLength: 253
                    type: string
                  name:
                    maxLength: 253
                    minLength: 1
                    type: string
                  namespace:
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                - namespace
                type: object
              peers:
                items:
                  description: BGPPeer is one BGP neighbour.
                  properties:
                    address:
                      maxLength: 45
                      type: string
                      x-kubernetes-validations:
                      - message: address must be an IPv4 address
                        rule: isIP(self) && ip(self).family() == 4
                    asn:
                      format: int64
                      maximum: 4294967295
                      minimum: 1
                      type: integer
                    bfd:
                      type: boolean
                  required:
                  - address
                  - asn
                  type: object
                maxItems: 64
                minItems: 1
                type: array
                x-kubernetes-list-map-keys:
                - address
                x-kubernetes-list-type: map
              redistributeTables:
                items:
                  format: int64
                  maximum: 65535
                  minimum: 1
                  type: integer
                maxItems: 64
                type: array
                x-kubernetes-list-type: set
            required:
            - localASN
            - peers
            type: object
          status:
            description: The observed state.
            properties:
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              nodes:
                items:
                  description: BGPNodeStatus is the state of the speaker of one node.
                  properties:
                    lastUpdateTime:
                      format: date-time
                      type: string
                    message:
                      type: string
                    node:
                      type: string
                    serial:
                      description: The serial of the configuration the speaker last
                        rendered.
                      type: string
                    state:
                      enum:
                      - Applied
                      - Pending
                      - Failed
                      type: string
                  required:
                  - node
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - node
                x-kubernetes-list-type: map
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
            type: object
        required:
        - spec
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: dns-zones.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: DNSZone
    listKind: DNSZoneList
    plural: dns-zones
    singular: dns-zone
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.vpc
      name: Vpc
      type: string
    - jsonPath: .status.activeRecords
      name: Records
      type: integer
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              records:
                items:
                  properties:
                    ips:
                      items:
                        type: string
                      minItems: 1
                      type: array
                    name:
                      minLength: 1
                      type: string
                  required:
                  - ips
                  - name
                  type: object
                type: array
              vpc:
                minLength: 1
                type: string
            required:
            - vpc
            type: object
          status:
            properties:
              activeRecords:
                format: int64
                type: integer
              conditions:
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: dnszones.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: DNSZone
    listKind: DNSZoneList
    plural: dnszones
    shortNames:
    - zone
    singular: dnszone
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.zone
      name: Zone
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: DNSZone is a private DNS zone of a project.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              records:
                items:
                  description: DNSRecord is the addresses of a name.
                  properties:
                    ips:
                      items:
                        maxLength: 45
                        type: string
                      maxItems: 16
                      minItems: 1
                      type: array
                      x-kubernetes-list-type: set
                      x-kubernetes-validations:
                      - message: ips takes IP addresses
                        rule: self.all(x, isIP(x))
                    name:
                      description: The name in the zone.
                      maxLength: 253
                      minLength: 1
                      type: string
                  required:
                  - ips
                  - name
                  type: object
                maxItems: 1000
                type: array
                x-kubernetes-list-map-keys:
                - name
                x-kubernetes-list-type: map
              zone:
                description: The domain of the zone.
                maxLength: 253
                minLength: 1
                pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$
                type: string
            required:
            - zone
            type: object
          status:
            description: The observed state.
            properties:
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: egressgateways.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: EgressGateway
    listKind: EgressGatewayList
    plural: egressgateways
    shortNames:
    - egw
    singular: egressgateway
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.externalNetworkRef.name
      name: External
      type: string
    - jsonPath: .status.networks
      name: Networks
      type: integer
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: EgressGateway is the shared way out to the internet.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              addresses:
                description: The pool. A block of identities leaves with one of them.
                items:
                  maxLength: 45
                  type: string
                maxItems: 32
                minItems: 1
                type: array
                x-kubernetes-list-type: set
                x-kubernetes-validations:
                - message: addresses takes IP addresses
                  rule: self.all(x, isIP(x))
              blockedPorts:
                default:
                - 25
                description: Outgoing TCP ports that are dropped.
                items:
                  format: int32
                  maximum: 65535
                  minimum: 1
                  type: integer
                maxItems: 64
                type: array
                x-kubernetes-list-type: set
              externalNetworkRef:
                description: Where the public addresses are.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: externalNetworkRef is immutable
                  rule: self == oldSelf
              networkSelector:
                description: The namespaces of the Networks served. Empty selects
                  all. Absent selects none.
                properties:
                  matchExpressions:
                    description: matchExpressions is a list of label selector requirements.
                      The requirements are ANDed.
                    items:
                      description: |-
                        A label selector requirement is a selector that contains values, a key, and an operator that
                        relates the key and values.
                      properties:
                        key:
                          description: key is the label key that the selector applies
                            to.
                          type: string
                        operator:
                          description: |-
                            operator represents a key's relationship to a set of values.
                            Valid operators are In, NotIn, Exists and DoesNotExist.
                          type: string
                        values:
                          description: |-
                            values is an array of string values. If the operator is In or NotIn,
                            the values array must be non-empty. If the operator is Exists or DoesNotExist,
                            the values array must be empty. This array is replaced during a strategic
                            merge patch.
                          items:
                            type: string
                          type: array
                          x-kubernetes-list-type: atomic
                      required:
                      - key
                      - operator
                      type: object
                    type: array
                    x-kubernetes-list-type: atomic
                  matchLabels:
                    additionalProperties:
                      type: string
                    description: |-
                      matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                      map is equivalent to an element of matchExpressions, whose key field is "key", the
                      operator is "In", and the values array contains only "value". The requirements are ANDed.
                    type: object
                type: object
                x-kubernetes-map-type: atomic
              portBlockPrefix:
                default: 26
                description: The size of one block of the identity range.
                format: int32
                maximum: 32
                minimum: 8
                type: integer
              viaRef:
                description: The shared services ExternalNetwork whose identities
                  are the sources.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: viaRef is immutable
                  rule: self == oldSelf
            required:
            - addresses
            - externalNetworkRef
            - viaRef
            type: object
          status:
            description: The observed state.
            properties:
              addresses:
                description: |-
                  The pool addresses that the gateway holds. They are written before anything uses them,
                  and they stay while a change is refused or not programmed yet.
                items:
                  type: string
                type: array
                x-kubernetes-list-type: set
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              networks:
                description: The number of Networks served.
                format: int32
                type: integer
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              routerAddress:
                description: The address of the egress router on the shared network.
                  A value in the status never changes.
                type: string
            type: object
        required:
        - spec
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: elasticips.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: ElasticIP
    listKind: ElasticIPList
    plural: elasticips
    shortNames:
    - eip
    singular: elasticip
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.addresses
      name: Addresses
      type: string
    - jsonPath: .spec.target.name
      name: Target
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: ElasticIP is a public address of a project.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              address:
                description: A fixed address. Empty means one is allocated.
                maxLength: 45
                type: string
                x-kubernetes-validations:
                - message: address must be an IP address
                  rule: isIP(self)
                - message: address is immutable
                  rule: self == oldSelf
              externalNetworkRef:
                description: Where the address comes from. Empty means the default
                  ExternalNetwork.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: externalNetworkRef is immutable
                  rule: self == oldSelf
              portForwards:
                description: Single ports of the address that go to workloads.
                items:
                  description: PortForward sends one port of an ElasticIP to a workload.
                  properties:
                    port:
                      format: int32
                      maximum: 65535
                      minimum: 1
                      type: integer
                    protocol:
                      default: TCP
                      description: ForwardProtocol is the protocol of a port forward
                        or of a listener.
                      enum:
                      - TCP
                      - UDP
                      - SCTP
                      type: string
                    target:
                      description: WorkloadRef names what has or receives an address.
                      properties:
                        address:
                          description: An address of the Subnet, with kind Address.
                          maxLength: 45
                          type: string
                          x-kubernetes-validations:
                          - message: address must be an IP address
                            rule: isIP(self)
                        kind:
                          description: Pod, VirtualMachine, PrivateIP or Address.
                          enum:
                          - Pod
                          - VirtualMachine
                          - PrivateIP
                          - Address
                          type: string
                        name:
                          description: The name of the Pod, VirtualMachine or PrivateIP.
                          maxLength: 253
                          minLength: 1
                          type: string
                        subnetRef:
                          description: The Subnet of the interface, when the workload
                            has several. Required with kind Address.
                          properties:
                            name:
                              description: The name of the object.
                              maxLength: 63
                              minLength: 1
                              type: string
                          required:
                          - name
                          type: object
                      required:
                      - kind
                      type: object
                      x-kubernetes-validations:
                      - message: kind Address takes subnetRef and address, every other
                          kind takes name
                        rule: 'self.kind == ''Address'' ? has(self.address) && has(self.subnetRef)
                          && !has(self.name) : has(self.name) && !has(self.address)'
                    targetPort:
                      description: Default is port.
                      format: int32
                      maximum: 65535
                      minimum: 1
                      type: integer
                  required:
                  - port
                  - target
                  type: object
                maxItems: 64
                type: array
                x-kubernetes-list-map-keys:
                - protocol
                - port
                x-kubernetes-list-type: map
              target:
                description: The workload that gets all traffic of the address and
                  leaves with it.
                properties:
                  address:
                    description: An address of the Subnet, with kind Address.
                    maxLength: 45
                    type: string
                    x-kubernetes-validations:
                    - message: address must be an IP address
                      rule: isIP(self)
                  kind:
                    description: Pod, VirtualMachine, PrivateIP or Address.
                    enum:
                    - Pod
                    - VirtualMachine
                    - PrivateIP
                    - Address
                    type: string
                  name:
                    description: The name of the Pod, VirtualMachine or PrivateIP.
                    maxLength: 253
                    minLength: 1
                    type: string
                  subnetRef:
                    description: The Subnet of the interface, when the workload has
                      several. Required with kind Address.
                    properties:
                      name:
                        description: The name of the object.
                        maxLength: 63
                        minLength: 1
                        type: string
                    required:
                    - name
                    type: object
                required:
                - kind
                type: object
                x-kubernetes-validations:
                - message: kind Address takes subnetRef and address, every other kind
                    takes name
                  rule: 'self.kind == ''Address'' ? has(self.address) && has(self.subnetRef)
                    && !has(self.name) : has(self.name) && !has(self.address)'
            type: object
            x-kubernetes-validations:
            - message: set at most one of target and portForwards
              rule: '!(has(self.target) && has(self.portForwards))'
            - message: externalNetworkRef is immutable
              rule: has(self.externalNetworkRef) == has(oldSelf.externalNetworkRef)
            - message: address is immutable
              rule: has(self.address) == has(oldSelf.address)
          status:
            description: The observed state.
            properties:
              addresses:
                description: The claim on the address. A value in the status never
                  changes.
                items:
                  type: string
                type: array
                x-kubernetes-list-type: atomic
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              externalNetwork:
                type: string
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              usedBy:
                description: The gateways and balancers that use the address.
                items:
                  description: KindName names an object by kind and name.
                  properties:
                    kind:
                      type: string
                    name:
                      type: string
                  required:
                  - kind
                  - name
                  type: object
                type: array
                x-kubernetes-list-type: atomic
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: externalnetworks.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: ExternalNetwork
    listKind: ExternalNetworkList
    plural: externalnetworks
    shortNames:
    - extnet
    singular: externalnetwork
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.cidrs
      name: CIDRs
      type: string
    - jsonPath: .spec.vlanId
      name: VLAN
      type: integer
    - jsonPath: .spec.purpose
      name: Purpose
      type: string
    - jsonPath: .spec.announce
      name: Announce
      type: string
    - jsonPath: .spec.default
      name: Default
      type: boolean
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: ExternalNetwork is a network outside of the overlay that addresses
          come from.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              allowedNamespaces:
                default:
                  from: All
                description: The namespaces that may use the network. Default is all.
                properties:
                  from:
                    default: Same
                    description: Same, Selector or All.
                    enum:
                    - Same
                    - Selector
                    - All
                    type: string
                  selector:
                    description: The labels of the namespaces, with from Selector.
                    properties:
                      matchExpressions:
                        description: matchExpressions is a list of label selector
                          requirements. The requirements are ANDed.
                        items:
                          description: |-
                            A label selector requirement is a selector that contains values, a key, and an operator that
                            relates the key and values.
                          properties:
                            key:
                              description: key is the label key that the selector
                                applies to.
                              type: string
                            operator:
                              description: |-
                                operator represents a key's relationship to a set of values.
                                Valid operators are In, NotIn, Exists and DoesNotExist.
                              type: string
                            values:
                              description: |-
                                values is an array of string values. If the operator is In or NotIn,
                                the values array must be non-empty. If the operator is Exists or DoesNotExist,
                                the values array must be empty. This array is replaced during a strategic
                                merge patch.
                              items:
                                type: string
                              type: array
                              x-kubernetes-list-type: atomic
                          required:
                          - key
                          - operator
                          type: object
                        type: array
                        x-kubernetes-list-type: atomic
                      matchLabels:
                        additionalProperties:
                          type: string
                        description: |-
                          matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                          map is equivalent to an element of matchExpressions, whose key field is "key", the
                          operator is "In", and the values array contains only "value". The requirements are ANDed.
                        type: object
                    type: object
                    x-kubernetes-map-type: atomic
                type: object
                x-kubernetes-validations:
                - message: set selector with from Selector and only then
                  rule: (has(self.from) && self.from == 'Selector') == has(self.selector)
              announce:
                default: L2
                description: How addresses are announced.
                enum:
                - L2
                - BGP
                type: string
              bgpTransitRef:
                description: The ExternalNetwork that carries the router ports, with
                  announce BGP.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
              cidrs:
                items:
                  maxLength: 43
                  type: string
                maxItems: 8
                minItems: 1
                type: array
                x-kubernetes-list-type: set
                x-kubernetes-validations:
                - message: cidrs must be canonical CIDRs
                  rule: self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)
              default:
                description: The network that is used when none is named. One per
                  purpose Addresses.
                type: boolean
              excludeIPs:
                items:
                  maxLength: 92
                  type: string
                maxItems: 64
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: excludeIPs takes addresses and ranges a..b
                  rule: self.all(x, x.split('..').size() <= 2 && x.split('..').all(p,
                    isIP(p)))
              gateways:
                description: One gateway per address family.
                items:
                  maxLength: 45
                  type: string
                maxItems: 2
                minItems: 1
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: gateways takes IP addresses
                  rule: self.all(g, isIP(g))
                - message: gateways has one address per family
                  rule: self.size() < 2 || !isIP(self[0]) || !isIP(self[1]) || ip(self[0]).family()
                    != ip(self[1]).family()
              ipv6Delegation:
                description: Public IPv6 that Subnets get.
                properties:
                  prefix:
                    maxLength: 49
                    type: string
                    x-kubernetes-validations:
                    - message: prefix must be an IPv6 prefix of /64 or shorter
                      rule: isCIDR(self) && cidr(self).ip().family() == 6 && cidr(self).prefixLength()
                        <= 64
                    - message: prefix is immutable
                      rule: self == oldSelf
                  subnetPrefixLength:
                    default: 64
                    format: int32
                    maximum: 64
                    minimum: 56
                    type: integer
                required:
                - prefix
                type: object
              providerNetworkRef:
                description: The ProviderNetwork that carries the network.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: providerNetworkRef is immutable
                  rule: self == oldSelf
              purpose:
                default: Addresses
                description: What the network is for.
                enum:
                - Addresses
                - Transit
                - SharedServices
                type: string
                x-kubernetes-validations:
                - message: purpose is immutable
                  rule: self == oldSelf
              serviceSelector:
                description: The Services of type LoadBalancer that take addresses
                  here.
                properties:
                  matchExpressions:
                    description: matchExpressions is a list of label selector requirements.
                      The requirements are ANDed.
                    items:
                      description: |-
                        A label selector requirement is a selector that contains values, a key, and an operator that
                        relates the key and values.
                      properties:
                        key:
                          description: key is the label key that the selector applies
                            to.
                          type: string
                        operator:
                          description: |-
                            operator represents a key's relationship to a set of values.
                            Valid operators are In, NotIn, Exists and DoesNotExist.
                          type: string
                        values:
                          description: |-
                            values is an array of string values. If the operator is In or NotIn,
                            the values array must be non-empty. If the operator is Exists or DoesNotExist,
                            the values array must be empty. This array is replaced during a strategic
                            merge patch.
                          items:
                            type: string
                          type: array
                          x-kubernetes-list-type: atomic
                      required:
                      - key
                      - operator
                      type: object
                    type: array
                    x-kubernetes-list-type: atomic
                  matchLabels:
                    additionalProperties:
                      type: string
                    description: |-
                      matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                      map is equivalent to an element of matchExpressions, whose key field is "key", the
                      operator is "In", and the values array contains only "value". The requirements are ANDed.
                    type: object
                type: object
                x-kubernetes-map-type: atomic
              sharedServices:
                description: SharedServices is a network that many Networks attach
                  to. Each gets one identity address.
                properties:
                  attachClusterRouter:
                    description: The router of the cluster attaches too, so that platform
                      pods can serve here.
                    type: boolean
                  identityRange:
                    description: The addresses that become identities.
                    maxLength: 43
                    type: string
                    x-kubernetes-validations:
                    - message: identityRange must be a CIDR
                      rule: isCIDR(self)
                  reachableCIDRs:
                    description: The ranges that every member reaches. All other addresses
                      of the network cannot reach each other.
                    items:
                      maxLength: 43
                      type: string
                    maxItems: 16
                    type: array
                    x-kubernetes-list-type: atomic
                    x-kubernetes-validations:
                    - message: reachableCIDRs takes CIDRs
                      rule: self.all(c, isCIDR(c))
                required:
                - identityRange
                type: object
              vlanId:
                description: 0 means untagged.
                format: int32
                maximum: 4094
                minimum: 0
                type: integer
            required:
            - cidrs
            type: object
            x-kubernetes-validations:
            - message: providerNetworkRef is required without announce BGP
              rule: has(self.providerNetworkRef) || self.announce == 'BGP'
            - message: providerNetworkRef is immutable
              rule: has(self.providerNetworkRef) == has(oldSelf.providerNetworkRef)
            - message: vlanId is immutable
              rule: '(has(self.vlanId) ? self.vlanId : 0) == (has(oldSelf.vlanId)
                ? oldSelf.vlanId : 0)'
            - message: gateways is required without announce BGP
              rule: has(self.gateways) || self.announce == 'BGP'
            - message: gateways must be inside cidrs
              rule: '!has(self.gateways) || self.gateways.all(g, !isIP(g) || self.cidrs.exists(c,
                isCIDR(c) && cidr(c).containsIP(g)))'
            - message: announce BGP needs bgpTransitRef
              rule: self.announce != 'BGP' || has(self.bgpTransitRef)
            - message: set sharedServices with purpose SharedServices and only then
              rule: (self.purpose == 'SharedServices') == has(self.sharedServices)
            - message: identityRange must be inside cidrs
              rule: '!has(self.sharedServices) || !isCIDR(self.sharedServices.identityRange)
                || self.cidrs.exists(c, isCIDR(c) && cidr(c).containsCIDR(self.sharedServices.identityRange))'
          status:
            description: The observed state.
            properties:
              available:
                format: int64
                type: integer
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              inUse:
                format: int64
                type: integer
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              ovnName:
                type: string
            type: object
        required:
        - spec
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: internetgateways.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: InternetGateway
    listKind: InternetGatewayList
    plural: internetgateways
    shortNames:
    - igw
    singular: internetgateway
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.networkRef.name
      name: Network
      type: string
    - jsonPath: .spec.elasticIPRef.name
      name: ElasticIP
      type: string
    - jsonPath: .status.address
      name: Address
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: InternetGateway is the way out of a Network with a public address
          of its own.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              elasticIPRef:
                description: LocalRef names an object of the same namespace, or a
                  cluster object.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
              networkRef:
                description: LocalRef names an object of the same namespace, or a
                  cluster object.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: networkRef is immutable
                  rule: self == oldSelf
              subnetRefs:
                description: Empty means the whole Network.
                items:
                  description: LocalRef names an object of the same namespace, or
                    a cluster object.
                  properties:
                    name:
                      description: The name of the object.
                      maxLength: 63
                      minLength: 1
                      type: string
                  required:
                  - name
                  type: object
                maxItems: 64
                type: array
                x-kubernetes-list-type: atomic
            required:
            - elasticIPRef
            - networkRef
            type: object
          status:
            description: The observed state.
            properties:
              address:
                description: The public address in use.
                type: string
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ipallocations.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: IPAllocation
    listKind: IPAllocationList
    plural: ipallocations
    shortNames:
    - ipa
    singular: ipallocation
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.ownerName
      name: Owner
      type: string
    - jsonPath: .spec.addresses
      name: Addresses
      type: string
    - jsonPath: .spec.subnetRef.name
      name: Subnet
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: IPAllocation shows the addresses of a workload. It is in the
          namespace of the workload.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              addresses:
                items:
                  maxLength: 45
                  type: string
                maxItems: 2
                type: array
                x-kubernetes-list-type: atomic
              mac:
                maxLength: 17
                type: string
              nodeName:
                maxLength: 253
                type: string
              ownerKind:
                maxLength: 63
                type: string
              ownerName:
                maxLength: 253
                type: string
              podName:
                description: The pod that has the interface now.
                maxLength: 253
                type: string
              subnetRef:
                description: ObjectRef names an object that may be in another namespace.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                  namespace:
                    description: The namespace of the object. Empty means the namespace
                      of the referrer.
                    maxLength: 63
                    type: string
                required:
                - name
                type: object
            required:
            - addresses
            - ownerKind
            - ownerName
            - subnetRef
            type: object
        required:
        - spec
        type: object
    served: true
    storage: true
    subresources: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ippools.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: IPPool
    listKind: IPPoolList
    plural: ippools
    shortNames:
    - ippool
    singular: ippool
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.subnet
      name: Subnet
      type: string
    - jsonPath: .spec.enableAddressSet
      name: enableAddressSet
      type: boolean
    - jsonPath: .spec.ips
      name: IPs
      type: string
    - jsonPath: .status.v4UsingIPs
      name: V4Used
      type: number
    - jsonPath: .status.v4AvailableIPs
      name: V4Available
      type: number
    - jsonPath: .status.v6UsingIPs
      name: V6Used
      type: number
    - jsonPath: .status.v6AvailableIPs
      name: V6Available
      type: number
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              enableAddressSet:
                default: false
                description: EnableAddressSet to work with policy-based routing and
                  ACL
                type: boolean
              ips:
                description: IP addresses or ranges in the pool (IPv4/IPv6 addresses
                  or CIDR ranges)
                items:
                  type: string
                type: array
              namespaces:
                description: Namespaces that can use this IP pool
                items:
                  type: string
                type: array
              subnet:
                description: Subnet name for the IP pool. This field is immutable.
                type: string
            required:
            - ips
            - subnet
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              v4AvailableIPRange:
                description: Available IPv4 address range
                type: string
              v4AvailableIPs:
                description: Number of available IPv4 addresses
                type: number
              v4UsingIPRange:
                description: IPv4 address range in use
                type: string
              v4UsingIPs:
                description: Number of using IPv4 addresses
                type: number
              v6AvailableIPRange:
                description: Available IPv6 address range
                type: string
              v6AvailableIPs:
                description: Number of available IPv6 addresses
                type: number
              v6UsingIPRange:
                description: IPv6 address range in use
                type: string
              v6UsingIPs:
                description: Number of using IPv6 addresses
                type: number
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ippools.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: IPPool
    listKind: IPPoolList
    plural: ippools
    shortNames:
    - pool
    singular: ippool
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.subnetRef.name
      name: Subnet
      type: string
    - jsonPath: .spec.ips
      name: IPs
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: IPPool is a set of addresses of a Subnet.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              ips:
                description: Addresses, ranges a..b and CIDRs.
                items:
                  maxLength: 92
                  type: string
                maxItems: 256
                minItems: 1
                type: array
                x-kubernetes-list-type: set
                x-kubernetes-validations:
                - message: ips takes addresses, ranges a..b and CIDRs
                  rule: self.all(x, isCIDR(x) || (x.split('..').size() <= 2 && x.split('..').all(p,
                    isIP(p))))
              subnetRef:
                description: LocalRef names an object of the same namespace, or a
                  cluster object.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
            required:
            - ips
            - subnetRef
            type: object
          status:
            description: The observed state.
            properties:
              addresses:
                items:
                  description: AddressUsage counts the addresses of one family.
                  properties:
                    family:
                      description: IPv4 or IPv6.
                      type: string
                    total:
                      format: int64
                      type: integer
                    used:
                      format: int64
                      type: integer
                  required:
                  - family
                  type: object
                type: array
                x-kubernetes-list-type: atomic
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ips.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: IP
    listKind: IPList
    plural: ips
    shortNames:
    - ip
    singular: ip
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.v4IpAddress
      name: V4IP
      type: string
    - jsonPath: .spec.v6IpAddress
      name: V6IP
      type: string
    - jsonPath: .spec.macAddress
      name: Mac
      type: string
    - jsonPath: .spec.nodeName
      name: Node
      type: string
    - jsonPath: .spec.subnet
      name: Subnet
      type: string
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              attachIps:
                description: Additional IP addresses from attached subnets
                items:
                  type: string
                type: array
              attachMacs:
                description: MAC addresses for attached IPs
                items:
                  type: string
                type: array
              attachSubnets:
                description: Additional attached subnets
                items:
                  type: string
                type: array
              containerID:
                description: Container ID
                type: string
              ipAddress:
                description: IP address (deprecated, use v4IpAddress or v6IpAddress)
                type: string
              macAddress:
                description: MAC address for the primary IP
                type: string
              namespace:
                description: Namespace of the pod
                type: string
              nodeName:
                description: Node name where the pod resides
                type: string
              podName:
                description: Pod name that this IP belongs to
                type: string
              podType:
                description: Pod type (e.g., pod, vm)
                type: string
              subnet:
                description: Primary subnet name for the IP. This field is immutable
                  after creation.
                type: string
              v4IpAddress:
                description: IPv4 address
                type: string
              v6IpAddress:
                description: IPv6 address
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: loadbalancer-pools.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: LoadBalancerPool
    listKind: LoadBalancerPoolList
    plural: loadbalancer-pools
    singular: loadbalancer-pool
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.subnet
      name: Subnet
      type: string
    - jsonPath: .spec.announce
      name: Announce
      type: string
    - jsonPath: .spec.default
      name: Default
      type: boolean
    - jsonPath: .status.available
      name: Available
      type: integer
    - jsonPath: .status.inUse
      name: InUse
      type: integer
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              announce:
                default: l2
                enum:
                - l2
                - bgp
                type: string
              default:
                type: boolean
              serviceSelector:
                description: |-
                  A label selector is a label query over a set of resources. The result of matchLabels and
                  matchExpressions are ANDed. An empty label selector matches all objects. A null
                  label selector matches no objects.
                properties:
                  matchExpressions:
                    description: matchExpressions is a list of label selector requirements.
                      The requirements are ANDed.
                    items:
                      description: |-
                        A label selector requirement is a selector that contains values, a key, and an operator that
                        relates the key and values.
                      properties:
                        key:
                          description: key is the label key that the selector applies
                            to.
                          type: string
                        operator:
                          description: |-
                            operator represents a key's relationship to a set of values.
                            Valid operators are In, NotIn, Exists and DoesNotExist.
                          type: string
                        values:
                          description: |-
                            values is an array of string values. If the operator is In or NotIn,
                            the values array must be non-empty. If the operator is Exists or DoesNotExist,
                            the values array must be empty. This array is replaced during a strategic
                            merge patch.
                          items:
                            type: string
                          type: array
                          x-kubernetes-list-type: atomic
                      required:
                      - key
                      - operator
                      type: object
                    type: array
                    x-kubernetes-list-type: atomic
                  matchLabels:
                    additionalProperties:
                      type: string
                    description: |-
                      matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                      map is equivalent to an element of matchExpressions, whose key field is "key", the
                      operator is "In", and the values array contains only "value". The requirements are ANDed.
                    type: object
                type: object
                x-kubernetes-map-type: atomic
              subnet:
                minLength: 1
                type: string
            required:
            - subnet
            type: object
          status:
            properties:
              available:
                format: int64
                type: integer
              conditions:
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              inUse:
                format: int64
                type: integer
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: loadbalancers.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: LoadBalancer
    listKind: LoadBalancerList
    plural: loadbalancers
    shortNames:
    - flb
    singular: loadbalancer
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.vpc
      name: vpc
      type: string
    - jsonPath: .status.vip
      name: vip
      type: string
    - jsonPath: .status.ports
      name: port(s)
      type: string
    - jsonPath: .status.service
      name: service
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: |-
          LoadBalancer is the one L4 balancer object: the frontend field picks
          the OVN realization. A literal vip attaches to the VPC's switches
          (the SwitchLBRule shape); an ovnEip attaches to the router and uses
          the EIP's public address as the VIP (the RouterLBRule shape).
          Exactly one frontend field must be set.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              endpoints:
                items:
                  type: string
                type: array
              frontend:
                properties:
                  ovnEip:
                    type: string
                  vip:
                    type: string
                type: object
              namespace:
                type: string
              ports:
                items:
                  properties:
                    name:
                      type: string
                    port:
                      format: int32
                      type: integer
                    protocol:
                      type: string
                    targetPort:
                      format: int32
                      type: integer
                  type: object
                type: array
              selector:
                items:
                  type: string
                type: array
              sessionAffinity:
                type: string
              vpc:
                type: string
            type: object
          status:
            properties:
              conditions:
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              ports:
                type: string
              service:
                type: string
              vip:
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: loadbalancers.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: LoadBalancer
    listKind: LoadBalancerList
    plural: loadbalancers
    shortNames:
    - lb
    singular: loadbalancer
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.address
      name: Address
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: LoadBalancer spreads connections of an address over targets.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              frontend:
                description: Where clients connect.
                properties:
                  elasticIPRef:
                    description: A public address.
                    properties:
                      name:
                        description: The name of the object.
                        maxLength: 63
                        minLength: 1
                        type: string
                    required:
                    - name
                    type: object
                  internal:
                    description: An address of a Subnet.
                    properties:
                      address:
                        description: A fixed address. Empty means one is allocated.
                        maxLength: 45
                        type: string
                        x-kubernetes-validations:
                        - message: address must be an IP address
                          rule: isIP(self)
                      subnetRef:
                        description: Another namespace is permitted only for LoadBalancers
                          of platform namespaces.
                        properties:
                          name:
                            description: The name of the object.
                            maxLength: 63
                            minLength: 1
                            type: string
                          namespace:
                            description: The namespace of the object. Empty means
                              the namespace of the referrer.
                            maxLength: 63
                            type: string
                        required:
                        - name
                        type: object
                    required:
                    - subnetRef
                    type: object
                type: object
                x-kubernetes-validations:
                - message: frontend is immutable
                  rule: self == oldSelf
                - message: set exactly one of elasticIPRef and internal
                  rule: has(self.elasticIPRef) != has(self.internal)
              listeners:
                items:
                  description: Listener is one port of a LoadBalancer.
                  properties:
                    healthCheck:
                      default: {}
                      description: HealthCheck takes a target out that does not answer.
                      properties:
                        enabled:
                          default: true
                          type: boolean
                        failureThreshold:
                          default: 3
                          format: int32
                          minimum: 1
                          type: integer
                        intervalSeconds:
                          default: 5
                          format: int32
                          minimum: 1
                          type: integer
                        successThreshold:
                          default: 3
                          format: int32
                          minimum: 1
                          type: integer
                        timeoutSeconds:
                          default: 20
                          format: int32
                          minimum: 1
                          type: integer
                      type: object
                    port:
                      format: int32
                      maximum: 65535
                      minimum: 1
                      type: integer
                    protocol:
                      default: TCP
                      description: ForwardProtocol is the protocol of a port forward
                        or of a listener.
                      enum:
                      - TCP
                      - UDP
                      - SCTP
                      type: string
                    sessionAffinity:
                      default: None
                      enum:
                      - None
                      - ClientIP
                      type: string
                    targetPort:
                      format: int32
                      maximum: 65535
                      minimum: 1
                      type: integer
                    targets:
                      description: Targets are the backends of a listener. No target
                        at all answers nothing.
                      properties:
                        members:
                          items:
                            description: WorkloadRef names what has or receives an
                              address.
                            properties:
                              address:
                                description: An address of the Subnet, with kind Address.
                                maxLength: 45
                                type: string
                                x-kubernetes-validations:
                                - message: address must be an IP address
                                  rule: isIP(self)
                              kind:
                                description: Pod, VirtualMachine, PrivateIP or Address.
                                enum:
                                - Pod
                                - VirtualMachine
                                - PrivateIP
                                - Address
                                type: string
                              name:
                                description: The name of the Pod, VirtualMachine or
                                  PrivateIP.
                                maxLength: 253
                                minLength: 1
                                type: string
                              subnetRef:
                                description: The Subnet of the interface, when the
                                  workload has several. Required with kind Address.
                                properties:
                                  name:
                                    description: The name of the object.
                                    maxLength: 63
                                    minLength: 1
                                    type: string
                                required:
                                - name
                                type: object
                            required:
                            - kind
                            type: object
                            x-kubernetes-validations:
                            - message: kind Address takes subnetRef and address, every
                                other kind takes name
                              rule: 'self.kind == ''Address'' ? has(self.address)
                                && has(self.subnetRef) && !has(self.name) : has(self.name)
                                && !has(self.address)'
                          maxItems: 256
                          type: array
                          x-kubernetes-list-type: atomic
                          x-kubernetes-validations:
                          - message: members are pods and virtual machines
                            rule: self.all(m, m.kind in ['Pod','VirtualMachine'])
                        selector:
                          description: Pods of the namespace of the LoadBalancer.
                          properties:
                            matchExpressions:
                              description: matchExpressions is a list of label selector
                                requirements. The requirements are ANDed.
                              items:
                                description: |-
                                  A label selector requirement is a selector that contains values, a key, and an operator that
                                  relates the key and values.
                                properties:
                                  key:
                                    description: key is the label key that the selector
                                      applies to.
                                    type: string
                                  operator:
                                    description: |-
                                      operator represents a key's relationship to a set of values.
                                      Valid operators are In, NotIn, Exists and DoesNotExist.
                                    type: string
                                  values:
                                    description: |-
                                      values is an array of string values. If the operator is In or NotIn,
                                      the values array must be non-empty. If the operator is Exists or DoesNotExist,
                                      the values array must be empty. This array is replaced during a strategic
                                      merge patch.
                                    items:
                                      type: string
                                    type: array
                                    x-kubernetes-list-type: atomic
                                required:
                                - key
                                - operator
                                type: object
                              type: array
                              x-kubernetes-list-type: atomic
                            matchLabels:
                              additionalProperties:
                                type: string
                              description: |-
                                matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                                map is equivalent to an element of matchExpressions, whose key field is "key", the
                                operator is "In", and the values array contains only "value". The requirements are ANDed.
                              type: object
                          type: object
                          x-kubernetes-map-type: atomic
                      type: object
                      x-kubernetes-validations:
                      - message: set at most one of selector and members
                        rule: '!(has(self.selector) && has(self.members))'
                  required:
                  - port
                  - targetPort
                  - targets
                  type: object
                maxItems: 64
                minItems: 1
                type: array
                x-kubernetes-list-map-keys:
                - port
                - protocol
                x-kubernetes-list-type: map
            required:
            - frontend
            - listeners
            type: object
          status:
            description: The observed state.
            properties:
              address:
                description: The address of the frontend.
                type: string
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              listeners:
                items:
                  description: ListenerStatus counts the targets of a listener.
                  properties:
                    healthy:
                      format: int32
                      type: integer
                    port:
                      format: int32
                      type: integer
                    protocol:
                      description: ForwardProtocol is the protocol of a port forward
                        or of a listener.
                      enum:
                      - TCP
                      - UDP
                      - SCTP
                      type: string
                    total:
                      format: int32
                      type: integer
                  required:
                  - port
                  - protocol
                  type: object
                type: array
                x-kubernetes-list-type: atomic
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: networkpeerings.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: NetworkPeering
    listKind: NetworkPeeringList
    plural: networkpeerings
    shortNames:
    - peering
    singular: networkpeering
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.networkRef.name
      name: Network
      type: string
    - jsonPath: .spec.peerRef.name
      name: Peer
      type: string
    - jsonPath: .status.phase
      name: Phase
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: NetworkPeering connects two Networks.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              exports:
                description: |-
                  What the peer may reach through this Network beyond its own ranges. Empty means
                  nothing. A default route makes the peer leave through this Network.
                items:
                  maxLength: 43
                  type: string
                maxItems: 64
                type: array
                x-kubernetes-list-type: set
                x-kubernetes-validations:
                - message: exports must be canonical CIDRs
                  rule: self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)
              networkRef:
                description: LocalRef names an object of the same namespace, or a
                  cluster object.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: networkRef is immutable
                  rule: self == oldSelf
              peerRef:
                description: The other Network.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                  namespace:
                    description: The namespace of the object. Empty means the namespace
                      of the referrer.
                    maxLength: 63
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: peerRef is immutable
                  rule: self == oldSelf
              routes:
                description: |-
                  Remote ranges to import. Empty means all the ranges of the peer. A range outside of
                  them is imported only when it is named here and the NetworkPeering of the peer
                  exports a range that contains it. What another peer of that Network sends here through
                  it is dropped unless a range here names its source; a default route names nobody.
                items:
                  maxLength: 43
                  type: string
                maxItems: 64
                type: array
                x-kubernetes-list-type: set
                x-kubernetes-validations:
                - message: routes must be canonical CIDRs
                  rule: self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)
            required:
            - networkRef
            - peerRef
            type: object
          status:
            description: The observed state.
            properties:
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              connectCIDR:
                description: The addresses of the link between the two routers. A
                  value in the status never changes.
                type: string
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              phase:
                enum:
                - PendingAcceptance
                - Active
                type: string
              routes:
                description: The ranges the router reaches through the peering.
                items:
                  type: string
                type: array
                x-kubernetes-list-type: atomic
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: networks.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: Network
    listKind: NetworkList
    plural: networks
    shortNames:
    - net
    singular: network
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.cidrs
      name: CIDRs
      type: string
    - jsonPath: .spec.internetAccess
      name: Internet
      type: string
    - jsonPath: .status.egress
      name: Egress
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: Network is a private network with its own router.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              allowedNamespaces:
                description: The namespaces whose Subnets may be in this Network.
                properties:
                  from:
                    default: Same
                    description: Same, Selector or All.
                    enum:
                    - Same
                    - Selector
                    - All
                    type: string
                  selector:
                    description: The labels of the namespaces, with from Selector.
                    properties:
                      matchExpressions:
                        description: matchExpressions is a list of label selector
                          requirements. The requirements are ANDed.
                        items:
                          description: |-
                            A label selector requirement is a selector that contains values, a key, and an operator that
                            relates the key and values.
                          properties:
                            key:
                              description: key is the label key that the selector
                                applies to.
                              type: string
                            operator:
                              description: |-
                                operator represents a key's relationship to a set of values.
                                Valid operators are In, NotIn, Exists and DoesNotExist.
                              type: string
                            values:
                              description: |-
                                values is an array of string values. If the operator is In or NotIn,
                                the values array must be non-empty. If the operator is Exists or DoesNotExist,
                                the values array must be empty. This array is replaced during a strategic
                                merge patch.
                              items:
                                type: string
                              type: array
                              x-kubernetes-list-type: atomic
                          required:
                          - key
                          - operator
                          type: object
                        type: array
                        x-kubernetes-list-type: atomic
                      matchLabels:
                        additionalProperties:
                          type: string
                        description: |-
                          matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                          map is equivalent to an element of matchExpressions, whose key field is "key", the
                          operator is "In", and the values array contains only "value". The requirements are ANDed.
                        type: object
                    type: object
                    x-kubernetes-map-type: atomic
                type: object
                x-kubernetes-validations:
                - message: set selector with from Selector and only then
                  rule: (has(self.from) && self.from == 'Selector') == has(self.selector)
              cidrs:
                description: The ranges of the network. They do not overlap. Ranges
                  are added, never removed.
                items:
                  maxLength: 43
                  type: string
                maxItems: 8
                minItems: 1
                type: array
                x-kubernetes-list-type: set
                x-kubernetes-validations:
                - message: cidrs must be canonical CIDRs
                  rule: self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)
                - message: cidrs must not overlap
                  rule: self.all(a, !isCIDR(a) || self.exists_one(b, isCIDR(b) &&
                    (cidr(a).containsCIDR(b) || cidr(b).containsCIDR(a))))
                - message: a CIDR cannot be removed
                  rule: oldSelf.all(c, c in self)
              externalNetworkRefs:
                description: The ExternalNetworks the router attaches to. Empty means
                  the default one, attached only when something needs it.
                items:
                  description: LocalRef names an object of the same namespace, or
                    a cluster object.
                  properties:
                    name:
                      description: The name of the object.
                      maxLength: 63
                      minLength: 1
                      type: string
                  required:
                  - name
                  type: object
                maxItems: 8
                type: array
                x-kubernetes-list-type: atomic
              internetAccess:
                default: Shared
                description: Shared leaves by the shared egress when no gateway of
                  its own exists. Private has no way out.
                enum:
                - Shared
                - Private
                type: string
              staticRoutes:
                description: Routes of the router. Never a default route.
                items:
                  description: StaticRoute sends a range to a next hop inside the
                    Network.
                  properties:
                    cidr:
                      description: The destination.
                      maxLength: 43
                      type: string
                      x-kubernetes-validations:
                      - message: cidr must be a canonical CIDR and not a default route
                        rule: isCIDR(self) && string(cidr(self).masked()) == self
                          && cidr(self).prefixLength() != 0
                    nextHop:
                      description: An address inside spec.cidrs.
                      maxLength: 45
                      type: string
                      x-kubernetes-validations:
                      - message: nextHop must be an IP address
                        rule: isIP(self)
                  required:
                  - cidr
                  - nextHop
                  type: object
                maxItems: 64
                type: array
                x-kubernetes-list-map-keys:
                - cidr
                x-kubernetes-list-type: map
            required:
            - cidrs
            type: object
            x-kubernetes-validations:
            - message: nextHop of a static route must be inside cidrs
              rule: '!has(self.staticRoutes) || self.staticRoutes.all(r, self.cidrs.exists(c,
                isCIDR(c) && isIP(r.nextHop) && cidr(c).containsIP(r.nextHop)))'
          status:
            description: The observed state.
            properties:
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              dedicatedSources:
                description: Ranges and addresses that leave with a public address
                  of their own.
                items:
                  type: string
                type: array
                x-kubernetes-list-type: atomic
              egress:
                description: How the Network reaches the internet.
                enum:
                - None
                - Shared
                - Dedicated
                - Private
                type: string
              externalAddresses:
                description: The addresses of the router on ExternalNetworks.
                items:
                  description: ExternalAddress is an address of a router on an ExternalNetwork.
                  properties:
                    address:
                      type: string
                    externalNetwork:
                      type: string
                    mac:
                      type: string
                  required:
                  - address
                  - externalNetwork
                  type: object
                type: array
                x-kubernetes-list-type: atomic
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              ovnName:
                description: The name of the OVN router and of its Vpc record.
                type: string
              sharedServices:
                description: The identity of the Network on each shared services network.
                  A value in the status never changes.
                items:
                  description: SharedServicesAttachment is the identity of a Network
                    on a shared services network.
                  properties:
                    externalNetwork:
                      type: string
                    identity:
                      type: string
                  required:
                  - externalNetwork
                  - identity
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - externalNetwork
                x-kubernetes-list-type: map
              subnets:
                description: The Subnets of the Network.
                items:
                  description: NetworkSubnet is a Subnet of a Network.
                  properties:
                    cidr:
                      type: string
                    name:
                      type: string
                    namespace:
                      type: string
                  required:
                  - name
                  - namespace
                  type: object
                type: array
                x-kubernetes-list-type: atomic
              vrfID:
                description: The VRF of the router. A value in the status never changes.
                format: int32
                type: integer
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ovn-dnat-rules.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: OvnDnatRule
    listKind: OvnDnatRuleList
    plural: ovn-dnat-rules
    shortNames:
    - odnat
    singular: ovn-dnat-rule
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.vpc
      name: Vpc
      type: string
    - jsonPath: .spec.ovnEip
      name: Eip
      type: string
    - jsonPath: .status.protocol
      name: Protocol
      type: string
    - jsonPath: .status.v4Eip
      name: V4Eip
      type: string
    - jsonPath: .status.v6Eip
      name: V6Eip
      type: string
    - jsonPath: .status.v4Ip
      name: V4Ip
      type: string
    - jsonPath: .status.v6Ip
      name: V6Ip
      type: string
    - jsonPath: .status.internalPort
      name: InternalPort
      type: string
    - jsonPath: .status.externalPort
      name: ExternalPort
      type: string
    - jsonPath: .spec.ipName
      name: IpName
      type: string
    - jsonPath: .status.ready
      name: Ready
      type: boolean
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              externalPort:
                description: External port number
                type: string
              internalPort:
                description: Internal port number to forward traffic to
                type: string
              ipName:
                description: IP resource name
                type: string
              ipType:
                description: IP type (e.g., ipv4, ipv6, dual)
                type: string
              ovnEip:
                description: OVN EIP name for DNAT rule
                type: string
              protocol:
                description: Protocol type (TCP or UDP)
                type: string
              v4Ip:
                description: IPv4 address for DNAT
                type: string
              v6Ip:
                description: IPv6 address for DNAT
                type: string
              vpc:
                description: VPC name. This field is immutable after creation.
                type: string
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              externalPort:
                description: ExternalPort is the external port of the DNAT rule
                type: string
              internalPort:
                description: InternalPort is the internal port of the DNAT rule
                type: string
              ipName:
                description: IP resource name
                type: string
              protocol:
                description: Protocol of the DNAT rule
                type: string
              ready:
                description: Indicates whether the DNAT rule is ready
                type: boolean
              v4Eip:
                description: V4Eip is the IPv4 EIP address
                type: string
              v4Ip:
                description: V4Ip is the IPv4 address of the DNAT rule
                type: string
              v6Eip:
                description: V6Eip is the IPv6 EIP address
                type: string
              v6Ip:
                description: V6Ip is the IPv6 address of the DNAT rule
                type: string
              vpc:
                description: VPC name where the DNAT rule is configured
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ovn-eips.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: OvnEip
    listKind: OvnEipList
    plural: ovn-eips
    shortNames:
    - oeip
    singular: ovn-eip
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.v4Ip
      name: V4IP
      type: string
    - jsonPath: .status.v6Ip
      name: V6IP
      type: string
    - jsonPath: .status.macAddress
      name: Mac
      type: string
    - jsonPath: .status.type
      name: Type
      type: string
    - jsonPath: .status.nat
      name: Nat
      type: string
    - jsonPath: .status.ready
      name: Ready
      type: boolean
    - jsonPath: .spec.externalSubnet
      name: ExternalSubnet
      type: string
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              externalSubnet:
                description: External subnet name. This field is immutable after creation.
                type: string
              macAddress:
                description: MAC address for the EIP
                type: string
              type:
                description: Type of the OVN EIP (e.g., normal, distributed)
                type: string
              v4Ip:
                description: IPv4 address for the EIP
                type: string
              v6Ip:
                description: IPv6 address for the EIP
                type: string
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              macAddress:
                description: MAC address assigned to the EIP
                type: string
              nat:
                description: NAT configuration status
                type: string
              ready:
                description: Indicates whether the EIP is ready
                type: boolean
              type:
                description: Type of the OVN EIP
                type: string
              v4Ip:
                description: IPv4 address assigned to the EIP
                type: string
              v6Ip:
                description: IPv6 address assigned to the EIP
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ovn-fips.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: OvnFip
    listKind: OvnFipList
    plural: ovn-fips
    shortNames:
    - ofip
    singular: ovn-fip
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.vpc
      name: Vpc
      type: string
    - jsonPath: .spec.type
      name: Type
      type: string
    - jsonPath: .status.v4Eip
      name: V4Eip
      type: string
    - jsonPath: .status.v6Eip
      name: V6Eip
      type: string
    - jsonPath: .status.v4Ip
      name: V4Ip
      type: string
    - jsonPath: .status.v6Ip
      name: V6Ip
      type: string
    - jsonPath: .status.ready
      name: Ready
      type: boolean
    - jsonPath: .spec.ipType
      name: IpType
      type: string
    - jsonPath: .spec.ipName
      name: IpName
      type: string
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              ipName:
                description: IP resource name
                type: string
              ipType:
                description: IP type (e.g., ipv4, ipv6, dual)
                type: string
              ovnEip:
                description: OVN EIP name to use for floating IP
                type: string
              type:
                description: FIP type
                type: string
              v4Ip:
                description: IPv4 address for the floating IP
                type: string
              v6Ip:
                description: IPv6 address for the floating IP
                type: string
              vpc:
                description: VPC name. This field is immutable after creation.
                type: string
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              macAddress:
                description: MacAddress of the FIP
                type: string
              ready:
                description: Indicates whether the FIP rule is ready
                type: boolean
              v4Eip:
                description: V4Eip is the IPv4 EIP address
                type: string
              v4Ip:
                description: V4Ip is the IPv4 address of the FIP
                type: string
              v6Eip:
                description: V6Eip is the IPv6 EIP address
                type: string
              v6Ip:
                description: V6Ip is the IPv6 address of the FIP
                type: string
              vpc:
                description: VPC name where the FIP is configured
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: ovn-snat-rules.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: OvnSnatRule
    listKind: OvnSnatRuleList
    plural: ovn-snat-rules
    shortNames:
    - osnat
    singular: ovn-snat-rule
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.vpc
      name: Vpc
      type: string
    - jsonPath: .status.v4Eip
      name: V4Eip
      type: string
    - jsonPath: .status.v6Eip
      name: V6Eip
      type: string
    - jsonPath: .status.v4IpCidr
      name: V4IpCidr
      type: string
    - jsonPath: .status.v6IpCidr
      name: V6IpCidr
      type: string
    - jsonPath: .status.ready
      name: Ready
      type: boolean
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              ipName:
                description: IP resource name
                type: string
              ovnEip:
                description: OVN EIP name for SNAT rule
                type: string
              v4IpCidr:
                description: IPv4 CIDR for SNAT
                type: string
              v6IpCidr:
                description: IPv6 CIDR for SNAT
                type: string
              vpc:
                description: VPC name. This field is immutable after creation.
                type: string
              vpcSubnet:
                description: VPC subnet name for SNAT
                type: string
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              ready:
                description: Indicates whether the SNAT rule is ready
                type: boolean
              v4Eip:
                description: V4Eip is the IPv4 EIP address
                type: string
              v4IpCidr:
                description: V4IpCidr is the IPv4 CIDR of the SNAT rule
                type: string
              v6Eip:
                description: V6Eip is the IPv6 EIP address
                type: string
              v6IpCidr:
                description: V6IpCidr is the IPv6 CIDR of the SNAT rule
                type: string
              vpc:
                description: VPC name where the SNAT rule is configured
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: privateips.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: PrivateIP
    listKind: PrivateIPList
    plural: privateips
    shortNames:
    - pip
    singular: privateip
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.subnetRef.name
      name: Subnet
      type: string
    - jsonPath: .status.addresses
      name: Addresses
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: PrivateIP is a reserved address of a Subnet.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              address:
                description: A fixed address. Empty means one is allocated.
                maxLength: 45
                type: string
                x-kubernetes-validations:
                - message: address must be an IP address
                  rule: isIP(self)
                - message: address is immutable
                  rule: self == oldSelf
              holders:
                description: The workloads that may use the address.
                items:
                  description: WorkloadRef names what has or receives an address.
                  properties:
                    address:
                      description: An address of the Subnet, with kind Address.
                      maxLength: 45
                      type: string
                      x-kubernetes-validations:
                      - message: address must be an IP address
                        rule: isIP(self)
                    kind:
                      description: Pod, VirtualMachine, PrivateIP or Address.
                      enum:
                      - Pod
                      - VirtualMachine
                      - PrivateIP
                      - Address
                      type: string
                    name:
                      description: The name of the Pod, VirtualMachine or PrivateIP.
                      maxLength: 253
                      minLength: 1
                      type: string
                    subnetRef:
                      description: The Subnet of the interface, when the workload
                        has several. Required with kind Address.
                      properties:
                        name:
                          description: The name of the object.
                          maxLength: 63
                          minLength: 1
                          type: string
                      required:
                      - name
                      type: object
                  required:
                  - kind
                  type: object
                  x-kubernetes-validations:
                  - message: kind Address takes subnetRef and address, every other
                      kind takes name
                    rule: 'self.kind == ''Address'' ? has(self.address) && has(self.subnetRef)
                      && !has(self.name) : has(self.name) && !has(self.address)'
                maxItems: 8
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: holders are pods and virtual machines
                  rule: self.all(h, h.kind in ['Pod','VirtualMachine'])
              subnetRef:
                description: LocalRef names an object of the same namespace, or a
                  cluster object.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: subnetRef is immutable
                  rule: self == oldSelf
            required:
            - subnetRef
            type: object
            x-kubernetes-validations:
            - message: address is immutable
              rule: has(self.address) == has(oldSelf.address)
          status:
            description: The observed state.
            properties:
              addresses:
                items:
                  type: string
                type: array
                x-kubernetes-list-type: atomic
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              mac:
                type: string
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: provider-networks.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: ProviderNetwork
    listKind: ProviderNetworkList
    plural: provider-networks
    shortNames:
    - pn
    singular: provider-network
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.defaultInterface
      name: DefaultInterface
      type: string
    - jsonPath: .status.ready
      name: Ready
      type: boolean
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              autoCreateVlanSubinterfaces:
                description: Automatically create VLAN subinterfaces
                type: boolean
              customInterfaces:
                description: Custom interface configurations for specific nodes
                items:
                  properties:
                    interface:
                      description: Interface name
                      maxLength: 15
                      pattern: ^[^/\s]+$
                      type: string
                    nodes:
                      description: Nodes that use this custom interface
                      items:
                        type: string
                      type: array
                  type: object
                type: array
              defaultInterface:
                description: Default interface name for the provider network. This
                  field is immutable after creation.
                maxLength: 15
                pattern: ^[^/\s]+$
                type: string
              exchangeLinkName:
                description: Exchange link name between host and container
                type: boolean
              excludeNodes:
                description: Nodes to exclude from this provider network
                items:
                  type: string
                type: array
              nodeSelector:
                description: Node selector for targeting specific nodes
                properties:
                  matchExpressions:
                    description: matchExpressions is a list of label selector requirements.
                      The requirements are ANDed.
                    items:
                      description: |-
                        A label selector requirement is a selector that contains values, a key, and an operator that
                        relates the key and values.
                      properties:
                        key:
                          description: key is the label key that the selector applies
                            to.
                          type: string
                        operator:
                          description: |-
                            operator represents a key's relationship to a set of values.
                            Valid operators are In, NotIn, Exists and DoesNotExist.
                          type: string
                        values:
                          description: |-
                            values is an array of string values. If the operator is In or NotIn,
                            the values array must be non-empty. If the operator is Exists or DoesNotExist,
                            the values array must be empty. This array is replaced during a strategic
                            merge patch.
                          items:
                            type: string
                          type: array
                          x-kubernetes-list-type: atomic
                      required:
                      - key
                      - operator
                      type: object
                    type: array
                    x-kubernetes-list-type: atomic
                  matchLabels:
                    additionalProperties:
                      type: string
                    description: |-
                      matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                      map is equivalent to an element of matchExpressions, whose key field is "key", the
                      operator is "In", and the values array contains only "value". The requirements are ANDed.
                    type: object
                type: object
                x-kubernetes-map-type: atomic
              preserveVlanInterfaces:
                description: |-
                  Keep every kernel VLAN interface <interface>.<id> of the provider
                  interface as a host interface, as for vlanInterfaces.
                type: boolean
              vlanInterfaces:
                description: |-
                  Host VLAN interfaces of the provider interface (e.g., bond0.10 for the
                  management network of a host with one bond). They stay kernel VLAN
                  devices with their addresses and routes: the kernel delivers their VLAN
                  before OVS, so they keep working, also through an ovs-ovn restart,
                  while the provider interface is a bridge port. Their VLAN ids stay off
                  the bridge trunk and must not be VLANs of the provider network. An OVS
                  internal port that an older version made for one is removed, and its
                  addresses and routes go back to the VLAN interface.
                items:
                  type: string
                type: array
            required:
            - defaultInterface
            type: object
          status:
            properties:
              conditions:
                description: |-
                  Conditions represents the latest state of the object
                  Conditions of nodes in the provider network
                items:
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    node:
                      description: Node name
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              notReadyNodes:
                description: Nodes that are not ready
                items:
                  type: string
                type: array
              ready:
                description: Whether the provider network is ready
                type: boolean
              readyNodes:
                description: Nodes that are ready
                items:
                  type: string
                type: array
              vlans:
                description: VLANs in use by this provider network
                items:
                  type: string
                type: array
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: providernetworks.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: ProviderNetwork
    listKind: ProviderNetworkList
    plural: providernetworks
    shortNames:
    - pnet
    singular: providernetwork
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.defaultInterface
      name: Interface
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: ProviderNetwork is the physical network that nodes are wired
          to.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              autoCreateVlanSubinterfaces:
                type: boolean
              customInterfaces:
                description: Nodes with another interface.
                items:
                  description: CustomInterface is the interface of some nodes.
                  properties:
                    interface:
                      maxLength: 15
                      minLength: 1
                      pattern: ^[^/\s]+$
                      type: string
                    nodes:
                      items:
                        maxLength: 253
                        type: string
                      maxItems: 256
                      minItems: 1
                      type: array
                      x-kubernetes-list-type: set
                  required:
                  - interface
                  - nodes
                  type: object
                maxItems: 64
                type: array
                x-kubernetes-list-type: atomic
              defaultInterface:
                description: The interface of a node.
                maxLength: 15
                minLength: 1
                pattern: ^[^/\s]+$
                type: string
                x-kubernetes-validations:
                - message: defaultInterface is immutable
                  rule: self == oldSelf
              exchangeLinkName:
                type: boolean
              excludeNodes:
                items:
                  maxLength: 253
                  type: string
                maxItems: 256
                type: array
                x-kubernetes-list-type: set
              nodeSelector:
                description: |-
                  A label selector is a label query over a set of resources. The result of matchLabels and
                  matchExpressions are ANDed. An empty label selector matches all objects. A null
                  label selector matches no objects.
                properties:
                  matchExpressions:
                    description: matchExpressions is a list of label selector requirements.
                      The requirements are ANDed.
                    items:
                      description: |-
                        A label selector requirement is a selector that contains values, a key, and an operator that
                        relates the key and values.
                      properties:
                        key:
                          description: key is the label key that the selector applies
                            to.
                          type: string
                        operator:
                          description: |-
                            operator represents a key's relationship to a set of values.
                            Valid operators are In, NotIn, Exists and DoesNotExist.
                          type: string
                        values:
                          description: |-
                            values is an array of string values. If the operator is In or NotIn,
                            the values array must be non-empty. If the operator is Exists or DoesNotExist,
                            the values array must be empty. This array is replaced during a strategic
                            merge patch.
                          items:
                            type: string
                          type: array
                          x-kubernetes-list-type: atomic
                      required:
                      - key
                      - operator
                      type: object
                    type: array
                    x-kubernetes-list-type: atomic
                  matchLabels:
                    additionalProperties:
                      type: string
                    description: |-
                      matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                      map is equivalent to an element of matchExpressions, whose key field is "key", the
                      operator is "In", and the values array contains only "value". The requirements are ANDed.
                    type: object
                type: object
                x-kubernetes-map-type: atomic
              preserveVlanInterfaces:
                type: boolean
              vlanInterfaces:
                items:
                  maxLength: 15
                  pattern: ^[a-zA-Z0-9_-]+\.[0-9]{1,4}$
                  type: string
                maxItems: 256
                type: array
                x-kubernetes-list-type: set
            required:
            - defaultInterface
            type: object
          status:
            description: The observed state.
            properties:
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              notReadyNodes:
                items:
                  type: string
                type: array
                x-kubernetes-list-type: atomic
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              readyNodes:
                items:
                  type: string
                type: array
                x-kubernetes-list-type: atomic
              vlans:
                items:
                  format: int32
                  type: integer
                type: array
                x-kubernetes-list-type: atomic
            type: object
        required:
        - spec
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: routepolicies.gateway.network.cloudyfolks.io
spec:
  group: gateway.network.cloudyfolks.io
  names:
    kind: RoutePolicy
    listKind: RoutePolicyList
    plural: routepolicies
    shortNames:
    - rpol
    singular: routepolicy
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.ancestors[*].conditions[?(@.type=="Accepted")].status
      name: Accepted
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: |-
          RoutePolicy adds what the Gateway API has no field for to HTTPRoutes. Of two policies with
          the same target the older one counts. A policy that names a rule replaces the policy of
          the route for that rule as a whole: the rule keeps no limit, source list or denied path of
          it. A rule answers 500 when the policy that counts for it is invalid. All rules of a route
          answer 500 when a policy names a rule that the route does not have.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              allowedSourceCIDRs:
                description: Only these source networks may use the route. Others
                  get 403.
                items:
                  maxLength: 43
                  type: string
                maxItems: 64
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: allowedSourceCIDRs takes CIDRs
                  rule: self.all(c, isCIDR(c))
              deniedPathRegexes:
                description: |-
                  RE2 expressions on the raw request path. A match gets 403. Envoy matches bytes: \p, \P
                  and escapes above \xFF make the policy invalid.
                items:
                  maxLength: 256
                  type: string
                maxItems: 8
                type: array
                x-kubernetes-list-type: atomic
              rateLimit:
                description: Limit per source address, counted on each Envoy by itself.
                properties:
                  burst:
                    format: int32
                    minimum: 1
                    type: integer
                  requestsPerSecond:
                    format: int32
                    minimum: 1
                    type: integer
                required:
                - burst
                - requestsPerSecond
                type: object
              targetRefs:
                description: HTTPRoutes of the namespace of the policy. sectionName
                  names a rule.
                items:
                  description: |-
                    LocalPolicyTargetReferenceWithSectionName identifies an API object to apply a
                    direct policy to. This should be used as part of Policy resources that can
                    target single resources. For more information on how this policy attachment
                    mode works, and a sample Policy resource, refer to the policy attachment
                    documentation for Gateway API.

                    Note: This should only be used for direct policy attachment when references
                    to SectionName are actually needed. In all other cases,
                    LocalPolicyTargetReference should be used.
                  properties:
                    group:
                      description: Group is the group of the target resource.
                      maxLength: 253
                      pattern: ^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$
                      type: string
                    kind:
                      description: Kind is kind of the target resource.
                      maxLength: 63
                      minLength: 1
                      pattern: ^[a-zA-Z]([-a-zA-Z0-9]*[a-zA-Z0-9])?$
                      type: string
                    name:
                      description: Name is the name of the target resource.
                      maxLength: 253
                      minLength: 1
                      type: string
                    sectionName:
                      description: |-
                        SectionName is the name of a section within the target resource. When
                        unspecified, this targetRef targets the entire resource. In the following
                        resources, SectionName is interpreted as the following:

                        * Gateway: Listener name
                        * HTTPRoute: HTTPRouteRule name
                        * Service: Port name

                        If a SectionName is specified, but does not exist on the targeted object,
                        the Policy must fail to attach, and the policy implementation should record
                        a `ResolvedRefs` or similar Condition in the Policy's status.
                      maxLength: 253
                      minLength: 1
                      pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$
                      type: string
                  required:
                  - group
                  - kind
                  - name
                  type: object
                maxItems: 8
                minItems: 1
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: targetRefs takes HTTPRoutes
                  rule: self.all(t, t.group == 'gateway.networking.k8s.io' && t.kind
                    == 'HTTPRoute')
            required:
            - targetRefs
            type: object
          status:
            description: The observed state.
            properties:
              ancestors:
                description: |-
                  Ancestors is a list of ancestor resources (usually Gateways) that are
                  associated with the policy, and the status of the policy with respect to
                  each ancestor. When this policy attaches to a parent, the controller that
                  manages the parent and the ancestors MUST add an entry to this list when
                  the controller first sees the policy and SHOULD update the entry as
                  appropriate when the relevant ancestor is modified.

                  Note that choosing the relevant ancestor is left to the Policy designers;
                  an important part of Policy design is designing the right object level at
                  which to namespace this status.

                  Note also that implementations MUST ONLY populate ancestor status for
                  the Ancestor resources they are responsible for. Implementations MUST
                  use the ControllerName field to uniquely identify the entries in this list
                  that they are responsible for.

                  Note that to achieve this, the list of PolicyAncestorStatus structs
                  MUST be treated as a map with a composite key, made up of the AncestorRef
                  and ControllerName fields combined.

                  A maximum of 16 ancestors will be represented in this list. An empty list
                  means the Policy is not relevant for any ancestors.

                  If this slice is full, implementations MUST NOT add further entries.
                  Instead they MUST consider the policy unimplementable and signal that
                  on any related resources such as the ancestor that would be referenced
                  here. For example, if this list was full on BackendTLSPolicy, no
                  additional Gateways would be able to reference the Service targeted by
                  the BackendTLSPolicy.
                items:
                  description: |-
                    PolicyAncestorStatus describes the status of a route with respect to an
                    associated Ancestor.

                    Ancestors refer to objects that are either the Target of a policy or above it
                    in terms of object hierarchy. For example, if a policy targets a Service, the
                    Policy's Ancestors are, in order, the Service, the HTTPRoute, the Gateway, and
                    the GatewayClass. Almost always, in this hierarchy, the Gateway will be the most
                    useful object to place Policy status on, so we recommend that implementations
                    SHOULD use Gateway as the PolicyAncestorStatus object unless the designers
                    have a _very_ good reason otherwise.

                    In the context of policy attachment, the Ancestor is used to distinguish which
                    resource results in a distinct application of this policy. For example, if a policy
                    targets a Service, it may have a distinct result per attached Gateway.

                    Policies targeting the same resource may have different effects depending on the
                    ancestors of those resources. For example, different Gateways targeting the same
                    Service may have different capabilities, especially if they have different underlying
                    implementations.

                    For example, in BackendTLSPolicy, the Policy attaches to a Service that is
                    used as a backend in a HTTPRoute that is itself attached to a Gateway.
                    In this case, the relevant object for status is the Gateway, and that is the
                    ancestor object referred to in this status.

                    Note that a parent is also an ancestor, so for objects where the parent is the
                    relevant object for status, this struct SHOULD still be used.

                    This struct is intended to be used in a slice that's effectively a map,
                    with a composite key made up of the AncestorRef and the ControllerName.
                  properties:
                    ancestorRef:
                      description: |-
                        AncestorRef corresponds with a ParentRef in the spec that this
                        PolicyAncestorStatus struct describes the status of.
                      properties:
                        group:
                          default: gateway.networking.k8s.io
                          description: |-
                            Group is the group of the referent.
                            When unspecified, "gateway.networking.k8s.io" is inferred.
                            To set the core API group (such as for a "Service" kind referent),
                            Group must be explicitly set to "" (empty string).

                            Support: Core
                          maxLength: 253
                          pattern: ^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$
                          type: string
                        kind:
                          default: Gateway
                          description: |-
                            Kind is kind of the referent.

                            There are two kinds of parent resources with "Core" support:

                            * Gateway (Gateway conformance profile)
                            * Service (Mesh conformance profile, ClusterIP Services only)

                            Support for other resources is Implementation-Specific.
                          maxLength: 63
                          minLength: 1
                          pattern: ^[a-zA-Z]([-a-zA-Z0-9]*[a-zA-Z0-9])?$
                          type: string
                        name:
                          description: |-
                            Name is the name of the referent.

                            Support: Core
                          maxLength: 253
                          minLength: 1
                          type: string
                        namespace:
                          description: |-
                            Namespace is the namespace of the referent. When unspecified, this refers
                            to the local namespace of the Route.

                            Note that there are specific rules for ParentRefs which cross namespace
                            boundaries. Cross-namespace references are only valid if they are explicitly
                            allowed by something in the namespace they are referring to. For example:
                            Gateway has the AllowedRoutes field, and ReferenceGrant provides a
                            generic way to enable any other kind of cross-namespace reference.

                            <gateway:experimental:description>
                            ParentRefs from a Route to a Service in the same namespace are "producer"
                            routes, which apply default routing rules to inbound connections from
                            any namespace to the Service.

                            ParentRefs from a Route to a Service in a different namespace are
                            "consumer" routes, and these routing rules are only applied to outbound
                            connections originating from the same namespace as the Route, for which
                            the intended destination of the connections are a Service targeted as a
                            ParentRef of the Route.
                            </gateway:experimental:description>

                            Support: Core
                          maxLength: 63
                          minLength: 1
                          pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$
                          type: string
                        port:
                          description: |-
                            Port is the network port this Route targets. It can be interpreted
                            differently based on the type of parent resource.

                            When the parent resource is a Gateway, this targets all listeners
                            listening on the specified port that also support this kind of Route(and
                            select this Route). It's not recommended to set `Port` unless the
                            networking behaviors specified in a Route must apply to a specific port
                            as opposed to a listener(s) whose port(s) may be changed. When both Port
                            and SectionName are specified, the name and port of the selected listener
                            must match both specified values.

                            <gateway:experimental:description>
                            When the parent resource is a Service, this targets a specific port in the
                            Service spec. When both Port (experimental) and SectionName are specified,
                            the name and port of the selected port must match both specified values.
                            </gateway:experimental:description>

                            Implementations MAY choose to support other parent resources.
                            Implementations supporting other types of parent resources MUST clearly
                            document how/if Port is interpreted.

                            For the purpose of status, an attachment is considered successful as
                            long as the parent resource accepts it partially. For example, Gateway
                            listeners can restrict which Routes can attach to them by Route kind,
                            namespace, or hostname. If 1 of 2 Gateway listeners accept attachment
                            from the referencing Route, the Route MUST be considered successfully
                            attached. If no Gateway listeners accept attachment from this Route,
                            the Route MUST be considered detached from the Gateway.

                            Support: Extended
                          format: int32
                          maximum: 65535
                          minimum: 1
                          type: integer
                        sectionName:
                          description: |-
                            SectionName is the name of a section within the target resource. In the
                            following resources, SectionName is interpreted as the following:

                            * Gateway: Listener name. When both Port (experimental) and SectionName
                            are specified, the name and port of the selected listener must match
                            both specified values.
                            * Service: Port name. When both Port (experimental) and SectionName
                            are specified, the name and port of the selected listener must match
                            both specified values.

                            Implementations MAY choose to support attaching Routes to other resources.
                            If that is the case, they MUST clearly document how SectionName is
                            interpreted.

                            When unspecified (empty string), this will reference the entire resource.
                            For the purpose of status, an attachment is considered successful if at
                            least one section in the parent resource accepts it. For example, Gateway
                            listeners can restrict which Routes can attach to them by Route kind,
                            namespace, or hostname. If 1 of 2 Gateway listeners accept attachment from
                            the referencing Route, the Route MUST be considered successfully
                            attached. If no Gateway listeners accept attachment from this Route, the
                            Route MUST be considered detached from the Gateway.

                            Support: Core
                          maxLength: 253
                          minLength: 1
                          pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$
                          type: string
                      required:
                      - name
                      type: object
                    conditions:
                      description: |-
                        Conditions describes the status of the Policy with respect to the given Ancestor.

                        <gateway:util:excludeFromCRD>

                        Notes for implementors:

                        Conditions are a listType `map`, which means that they function like a
                        map with a key of the `type` field _in the k8s apiserver_.

                        This means that implementations must obey some rules when updating this
                        section.

                        * Implementations MUST perform a read-modify-write cycle on this field
                          before modifying it. That is, when modifying this field, implementations
                          must be confident they have fetched the most recent version of this field,
                          and ensure that changes they make are on that recent version.
                        * Implementations MUST NOT remove or reorder Conditions that they are not
                          directly responsible for. For example, if an implementation sees a Condition
                          with type `special.io/SomeField`, it MUST NOT remove, change or update that
                          Condition.
                        * Implementations MUST always _merge_ changes into Conditions of the same Type,
                          rather than creating more than one Condition of the same Type.
                        * Implementations MUST always update the `observedGeneration` field of the
                          Condition to the `metadata.generation` of the Gateway at the time of update creation.
                        * If the `observedGeneration` of a Condition is _greater than_ the value the
                          implementation knows about, then it MUST NOT perform the update on that Condition,
                          but must wait for a future reconciliation and status update. (The assumption is that
                          the implementation's copy of the object is stale and an update will be re-triggered
                          if relevant.)

                        </gateway:util:excludeFromCRD>
                      items:
                        description: Condition contains details for one aspect of
                          the current state of this API Resource.
                        properties:
                          lastTransitionTime:
                            description: |-
                              lastTransitionTime is the last time the condition transitioned from one status to another.
                              This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                            format: date-time
                            type: string
                          message:
                            description: |-
                              message is a human readable message indicating details about the transition.
                              This may be an empty string.
                            maxLength: 32768
                            type: string
                          observedGeneration:
                            description: |-
                              observedGeneration represents the .metadata.generation that the condition was set based upon.
                              For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                              with respect to the current state of the instance.
                            format: int64
                            minimum: 0
                            type: integer
                          reason:
                            description: |-
                              reason contains a programmatic identifier indicating the reason for the condition's last transition.
                              Producers of specific condition types may define expected values and meanings for this field,
                              and whether the values are considered a guaranteed API.
                              The value should be a CamelCase string.
                              This field may not be empty.
                            maxLength: 1024
                            minLength: 1
                            pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                            type: string
                          status:
                            description: status of the condition, one of True, False,
                              Unknown.
                            enum:
                            - "True"
                            - "False"
                            - Unknown
                            type: string
                          type:
                            description: type of condition in CamelCase or in foo.example.com/CamelCase.
                            maxLength: 316
                            pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                            type: string
                        required:
                        - lastTransitionTime
                        - message
                        - reason
                        - status
                        - type
                        type: object
                      maxItems: 8
                      minItems: 1
                      type: array
                      x-kubernetes-list-map-keys:
                      - type
                      x-kubernetes-list-type: map
                    controllerName:
                      description: |-
                        ControllerName is a domain/path string that indicates the name of the
                        controller that wrote this status. This corresponds with the
                        controllerName field on GatewayClass.

                        Example: "example.net/gateway-controller".

                        The format of this field is DOMAIN "/" PATH, where DOMAIN and PATH are
                        valid Kubernetes names
                        (https://kubernetes.io/docs/concepts/overview/working-with-objects/names/#names).

                        Controllers MUST populate this field when writing status. Controllers should ensure that
                        entries to status populated with their ControllerName are cleaned up when they are no
                        longer necessary.
                      maxLength: 253
                      minLength: 1
                      pattern: ^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\/[A-Za-z0-9\/\-._~%!$&'()*+,;=:]+$
                      type: string
                  required:
                  - ancestorRef
                  - conditions
                  - controllerName
                  type: object
                maxItems: 16
                type: array
                x-kubernetes-list-type: atomic
            required:
            - ancestors
            type: object
        required:
        - spec
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: router-lb-rules.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: RouterLBRule
    listKind: RouterLBRuleList
    plural: router-lb-rules
    shortNames:
    - rlr
    singular: router-lb-rule
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.ovnEip
      name: ovnEip
      type: string
    - jsonPath: .spec.vpc
      name: vpc
      type: string
    - jsonPath: .status.ports
      name: port(s)
      type: string
    - jsonPath: .status.service
      name: service
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              endpoints:
                items:
                  type: string
                type: array
              namespace:
                type: string
              ovnEip:
                type: string
              ports:
                items:
                  properties:
                    name:
                      type: string
                    port:
                      format: int32
                      type: integer
                    protocol:
                      type: string
                    targetPort:
                      format: int32
                      type: integer
                  type: object
                type: array
              selector:
                items:
                  type: string
                type: array
              sessionAffinity:
                type: string
              vpc:
                type: string
            type: object
          status:
            properties:
              conditions:
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              ports:
                type: string
              service:
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: security-groups.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: SecurityGroup
    listKind: SecurityGroupList
    plural: security-groups
    shortNames:
    - sg
    singular: security-group
  scope: Cluster
  versions:
  - name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              allowSameGroupTraffic:
                description: Allow traffic between pods in the same security group
                type: boolean
              egressRules:
                description: Egress traffic rules for the security group
                items:
                  properties:
                    ipVersion:
                      description: IP version (IPv4 or IPv6)
                      type: string
                    localAddress:
                      description: Local address or CIDR
                      type: string
                    policy:
                      description: Policy action (allow, pass or deny)
                      type: string
                    portRangeMax:
                      description: End of port range (1-65535)
                      type: integer
                    portRangeMin:
                      description: Start of port range (1-65535)
                      type: integer
                    priority:
                      description: Rule priority (1-16384)
                      type: integer
                    protocol:
                      description: Protocol (tcp, udp, icmp, or all)
                      enum:
                      - ""
                      - all
                      - icmp
                      - tcp
                      - udp
                      type: string
                    remoteAddress:
                      description: Remote address or CIDR
                      type: string
                    remoteSecurityGroup:
                      description: Remote security group name
                      type: string
                    remoteType:
                      description: Type of remote (address, cidr, or securityGroup)
                      type: string
                    sourcePortRangeMax:
                      description: End of source port range (1-65535)
                      type: integer
                    sourcePortRangeMin:
                      description: Start of source port range (1-65535)
                      type: integer
                  type: object
                type: array
              ingressRules:
                description: Ingress traffic rules for the security group
                items:
                  properties:
                    ipVersion:
                      description: IP version (IPv4 or IPv6)
                      type: string
                    localAddress:
                      description: Local address or CIDR
                      type: string
                    policy:
                      description: Policy action (allow, pass or deny)
                      type: string
                    portRangeMax:
                      description: End of port range (1-65535)
                      type: integer
                    portRangeMin:
                      description: Start of port range (1-65535)
                      type: integer
                    priority:
                      description: Rule priority (1-16384)
                      type: integer
                    protocol:
                      description: Protocol (tcp, udp, icmp, or all)
                      enum:
                      - ""
                      - all
                      - icmp
                      - tcp
                      - udp
                      type: string
                    remoteAddress:
                      description: Remote address or CIDR
                      type: string
                    remoteSecurityGroup:
                      description: Remote security group name
                      type: string
                    remoteType:
                      description: Type of remote (address, cidr, or securityGroup)
                      type: string
                    sourcePortRangeMax:
                      description: End of source port range (1-65535)
                      type: integer
                    sourcePortRangeMin:
                      description: Start of source port range (1-65535)
                      type: integer
                  type: object
                type: array
              tier:
                description: ACL tier to which the rules are added
                type: integer
            type: object
          status:
            properties:
              allowSameGroupTraffic:
                description: Current allow same group traffic setting
                type: boolean
              egressLastSyncSuccess:
                description: Last egress sync success status
                type: boolean
              egressMd5:
                description: MD5 hash of egress rules
                type: string
              ingressLastSyncSuccess:
                description: Last ingress sync success status
                type: boolean
              ingressMd5:
                description: MD5 hash of ingress rules
                type: string
              observedGeneration:
                format: int64
                type: integer
              portGroup:
                description: OVN port group name
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: securitygroups.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: SecurityGroup
    listKind: SecurityGroupList
    plural: securitygroups
    shortNames:
    - secgroup
    singular: securitygroup
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: SecurityGroup filters the ports that name it.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              egress:
                description: Rules for traffic from a port.
                items:
                  description: EgressRule matches traffic from a port.
                  properties:
                    action:
                      default: Allow
                      description: RuleAction says what a rule does with a packet
                        it matches.
                      enum:
                      - Allow
                      - Deny
                      type: string
                    ports:
                      description: One port "22" or one range "80-443". Empty means
                        every port.
                      maxLength: 11
                      pattern: ^[0-9]{1,5}(-[0-9]{1,5})?$
                      type: string
                      x-kubernetes-validations:
                      - message: ports are 1 to 65535, the lower one first
                        rule: '!self.matches(''^[0-9]{1,5}(-[0-9]{1,5})?$'') || (self.split(''-'').all(p,
                          int(p) >= 1 && int(p) <= 65535) && int(self.split(''-'')[0])
                          <= int(self.split(''-'')[self.split(''-'').size() - 1]))'
                    priority:
                      default: 500
                      description: Lower is evaluated first. At equal priority Deny
                        wins.
                      format: int32
                      maximum: 1000
                      minimum: 1
                      type: integer
                    protocol:
                      default: All
                      description: RuleProtocol is the protocol that a rule matches.
                      enum:
                      - All
                      - TCP
                      - UDP
                      - SCTP
                      - ICMP
                      type: string
                    to:
                      description: Peer is the other end of a rule.
                      properties:
                        cidr:
                          maxLength: 43
                          type: string
                          x-kubernetes-validations:
                          - message: cidr must be a CIDR
                            rule: isCIDR(self)
                        securityGroupRef:
                          description: A SecurityGroup of the same namespace.
                          properties:
                            name:
                              description: The name of the object.
                              maxLength: 63
                              minLength: 1
                              type: string
                          required:
                          - name
                          type: object
                      type: object
                      x-kubernetes-validations:
                      - message: set exactly one of cidr and securityGroupRef
                        rule: has(self.cidr) != has(self.securityGroupRef)
                  required:
                  - to
                  type: object
                  x-kubernetes-validations:
                  - message: ports needs protocol TCP, UDP or SCTP
                    rule: '!has(self.ports) || self.protocol in [''TCP'',''UDP'',''SCTP'']'
                maxItems: 100
                type: array
                x-kubernetes-list-type: atomic
              ingress:
                description: Rules for traffic towards a port.
                items:
                  description: IngressRule matches traffic towards a port.
                  properties:
                    action:
                      default: Allow
                      description: RuleAction says what a rule does with a packet
                        it matches.
                      enum:
                      - Allow
                      - Deny
                      type: string
                    from:
                      description: Peer is the other end of a rule.
                      properties:
                        cidr:
                          maxLength: 43
                          type: string
                          x-kubernetes-validations:
                          - message: cidr must be a CIDR
                            rule: isCIDR(self)
                        securityGroupRef:
                          description: A SecurityGroup of the same namespace.
                          properties:
                            name:
                              description: The name of the object.
                              maxLength: 63
                              minLength: 1
                              type: string
                          required:
                          - name
                          type: object
                      type: object
                      x-kubernetes-validations:
                      - message: set exactly one of cidr and securityGroupRef
                        rule: has(self.cidr) != has(self.securityGroupRef)
                    ports:
                      description: One port "22" or one range "80-443". Empty means
                        every port.
                      maxLength: 11
                      pattern: ^[0-9]{1,5}(-[0-9]{1,5})?$
                      type: string
                      x-kubernetes-validations:
                      - message: ports are 1 to 65535, the lower one first
                        rule: '!self.matches(''^[0-9]{1,5}(-[0-9]{1,5})?$'') || (self.split(''-'').all(p,
                          int(p) >= 1 && int(p) <= 65535) && int(self.split(''-'')[0])
                          <= int(self.split(''-'')[self.split(''-'').size() - 1]))'
                    priority:
                      default: 500
                      description: Lower is evaluated first. At equal priority Deny
                        wins.
                      format: int32
                      maximum: 1000
                      minimum: 1
                      type: integer
                    protocol:
                      default: All
                      description: RuleProtocol is the protocol that a rule matches.
                      enum:
                      - All
                      - TCP
                      - UDP
                      - SCTP
                      - ICMP
                      type: string
                  required:
                  - from
                  type: object
                  x-kubernetes-validations:
                  - message: ports needs protocol TCP, UDP or SCTP
                    rule: '!has(self.ports) || self.protocol in [''TCP'',''UDP'',''SCTP'']'
                maxItems: 100
                type: array
                x-kubernetes-list-type: atomic
            type: object
          status:
            description: The observed state.
            properties:
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              ovnName:
                description: The name of the group in OVN. It is the value of the
                  security_groups annotation.
                type: string
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: subnets.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: Subnet
    listKind: SubnetList
    plural: subnets
    shortNames:
    - subnet
    singular: subnet
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.provider
      name: Provider
      type: string
    - jsonPath: .spec.vpc
      name: Vpc
      type: string
    - jsonPath: .spec.vlan
      name: Vlan
      type: string
    - jsonPath: .spec.protocol
      name: Protocol
      type: string
    - jsonPath: .spec.cidrBlock
      name: CIDR
      type: string
    - jsonPath: .spec.private
      name: Private
      type: boolean
    - jsonPath: .spec.natOutgoing
      name: NAT
      type: boolean
    - jsonPath: .spec.default
      name: Default
      type: boolean
    - jsonPath: .spec.gatewayType
      name: GatewayType
      type: string
    - jsonPath: .status.v4usingIPs
      name: V4Used
      type: number
    - jsonPath: .status.v4availableIPs
      name: V4Available
      type: number
    - jsonPath: .status.v6usingIPs
      name: V6Used
      type: number
    - jsonPath: .status.v6availableIPs
      name: V6Available
      type: number
    - jsonPath: .spec.excludeIps
      name: ExcludeIPs
      type: string
    - jsonPath: .status.u2oInterconnectionIP
      name: U2OInterconnectionIP
      type: string
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              acls:
                description: ACL rules for the subnet.
                items:
                  properties:
                    action:
                      type: string
                    direction:
                      type: string
                    match:
                      type: string
                    priority:
                      type: integer
                  type: object
                type: array
              allowEWTraffic:
                description: Allow east-west traffic across subnets.
                type: boolean
              allowSubnets:
                description: Allowed subnets for east-west traffic.
                items:
                  type: string
                type: array
              cidrBlock:
                description: CIDR block for the subnet. Immutable after creation.
                type: string
              default:
                description: Whether this is the default subnet.
                type: boolean
              dhcpV4Options:
                description: DHCPv4 options UUID.
                type: string
              dhcpV6Options:
                description: DHCPv6 options UUID.
                type: string
              disableGatewayCheck:
                description: Disable gateway readiness check.
                type: boolean
              disableInterConnection:
                description: Disable interconnection for the subnet.
                type: boolean
              enableDHCP:
                description: Enable DHCP for the subnet.
                type: boolean
              enableEcmp:
                description: Enable ECMP for centralized gateway.
                type: boolean
              enableExternalLBAddress:
                description: Enable external LB address support.
                type: boolean
              enableIPv6RA:
                description: Enable IPv6 Router Advertisement.
                type: boolean
              enableLb:
                description: Enable LoadBalancer on this subnet.
                type: boolean
              enableMulticastSnoop:
                description: Enable multicast snoop.
                type: boolean
              excludeIps:
                description: IP addresses to exclude from allocation.
                items:
                  type: string
                type: array
              externalEgressGateway:
                description: External egress gateway IPs.
                type: string
              gateway:
                description: Gateway IP address for the subnet.
                type: string
              gatewayNode:
                description: Gateway node(s) for centralized gateway type.
                type: string
              gatewayNodeSelectors:
                description: Selectors to choose gateway nodes.
                items:
                  description: |-
                    A label selector is a label query over a set of resources. The result of matchLabels and
                    matchExpressions are ANDed. An empty label selector matches all objects. A null
                    label selector matches no objects.
                  properties:
                    matchExpressions:
                      description: matchExpressions is a list of label selector requirements.
                        The requirements are ANDed.
                      items:
                        description: |-
                          A label selector requirement is a selector that contains values, a key, and an operator that
                          relates the key and values.
                        properties:
                          key:
                            description: key is the label key that the selector applies
                              to.
                            type: string
                          operator:
                            description: |-
                              operator represents a key's relationship to a set of values.
                              Valid operators are In, NotIn, Exists and DoesNotExist.
                            type: string
                          values:
                            description: |-
                              values is an array of string values. If the operator is In or NotIn,
                              the values array must be non-empty. If the operator is Exists or DoesNotExist,
                              the values array must be empty. This array is replaced during a strategic
                              merge patch.
                            items:
                              type: string
                            type: array
                            x-kubernetes-list-type: atomic
                        required:
                        - key
                        - operator
                        type: object
                      type: array
                      x-kubernetes-list-type: atomic
                    matchLabels:
                      additionalProperties:
                        type: string
                      description: |-
                        matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                        map is equivalent to an element of matchExpressions, whose key field is "key", the
                        operator is "In", and the values array contains only "value". The requirements are ANDed.
                      type: object
                  type: object
                  x-kubernetes-map-type: atomic
                type: array
              gatewayType:
                description: Gateway type (distributed or centralized).
                type: string
              ipv6RAConfigs:
                description: IPv6 RA configuration options.
                type: string
              logicalGateway:
                description: Enable logical gateway.
                type: boolean
              mtu:
                description: MTU for pods in this subnet.
                format: int32
                type: integer
              namespaceSelectors:
                description: Namespace label selectors to associate with this subnet.
                items:
                  description: |-
                    A label selector is a label query over a set of resources. The result of matchLabels and
                    matchExpressions are ANDed. An empty label selector matches all objects. A null
                    label selector matches no objects.
                  properties:
                    matchExpressions:
                      description: matchExpressions is a list of label selector requirements.
                        The requirements are ANDed.
                      items:
                        description: |-
                          A label selector requirement is a selector that contains values, a key, and an operator that
                          relates the key and values.
                        properties:
                          key:
                            description: key is the label key that the selector applies
                              to.
                            type: string
                          operator:
                            description: |-
                              operator represents a key's relationship to a set of values.
                              Valid operators are In, NotIn, Exists and DoesNotExist.
                            type: string
                          values:
                            description: |-
                              values is an array of string values. If the operator is In or NotIn,
                              the values array must be non-empty. If the operator is Exists or DoesNotExist,
                              the values array must be empty. This array is replaced during a strategic
                              merge patch.
                            items:
                              type: string
                            type: array
                            x-kubernetes-list-type: atomic
                        required:
                        - key
                        - operator
                        type: object
                      type: array
                      x-kubernetes-list-type: atomic
                    matchLabels:
                      additionalProperties:
                        type: string
                      description: |-
                        matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                        map is equivalent to an element of matchExpressions, whose key field is "key", the
                        operator is "In", and the values array contains only "value". The requirements are ANDed.
                      type: object
                  type: object
                  x-kubernetes-map-type: atomic
                type: array
              namespaces:
                description: List of namespaces associated with this subnet.
                items:
                  type: string
                type: array
              natOutgoing:
                description: Enable NAT outgoing for the subnet.
                type: boolean
              natOutgoingPolicyRules:
                description: NAT outgoing policy rules.
                items:
                  properties:
                    action:
                      type: string
                    match:
                      properties:
                        dstIPs:
                          type: string
                        srcIPs:
                          type: string
                      type: object
                  type: object
                type: array
              nodeNetwork:
                description: Node network name for underlay.
                type: string
              policyRoutingPriority:
                description: Policy routing priority.
                format: int32
                type: integer
              policyRoutingTableID:
                description: Policy routing table ID.
                format: int32
                type: integer
              private:
                description: Whether the subnet is private.
                type: boolean
              protocol:
                description: Network protocol (IPv4, IPv6, or Dual). Immutable after
                  creation.
                type: string
              provider:
                description: Provider network name.
                type: string
              routeTable:
                description: Route table associated with the subnet.
                type: string
              transit:
                description: |-
                  A transit switch: it gets no router port, no cluster load balancers and no Subnet
                  ACLs. Whoever uses it attaches the routers. Set it when the subnet is created: turning
                  it on later leaves the routes and ACLs of before.
                type: boolean
              u2oFeatures:
                description: Feature configurations for underlay to overlay interconnection.
                properties:
                  overlayOnlyRouting:
                    description: OverlayOnlyRouting controls whether only overlay
                      CIDRs use U2O routing.
                    type: boolean
                type: object
              u2oInterconnection:
                description: Enable underlay to overlay interconnection.
                type: boolean
              u2oInterconnectionIP:
                description: Underlay to overlay interconnection IP.
                type: string
              vips:
                description: Virtual IP addresses for the subnet.
                items:
                  type: string
                type: array
              vlan:
                description: VLAN ID or provider network name.
                type: string
              vpc:
                description: VPC name for the subnet. Immutable after creation.
                type: string
            type: object
          status:
            properties:
              activateGateway:
                type: string
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              dhcpV4OptionsUUID:
                type: string
              dhcpV6OptionsUUID:
                type: string
              mcastQuerierIP:
                type: string
              mcastQuerierMAC:
                type: string
              natOutgoingPolicyRules:
                description: NAT outgoing policy rules.
                items:
                  properties:
                    action:
                      type: string
                    match:
                      properties:
                        dstIPs:
                          type: string
                        srcIPs:
                          type: string
                      type: object
                    ruleID:
                      type: string
                  type: object
                type: array
              u2oInterconnectionIP:
                description: Underlay to overlay interconnection IP.
                type: string
              u2oInterconnectionMAC:
                type: string
              u2oInterconnectionVPC:
                type: string
              v4availableIPrange:
                type: string
              v4availableIPs:
                type: number
              v4usingIPrange:
                type: string
              v4usingIPs:
                type: number
              v6availableIPrange:
                type: string
              v6availableIPs:
                type: number
              v6usingIPrange:
                type: string
              v6usingIPs:
                type: number
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: subnets.network.cloudyfolks.io
spec:
  group: network.cloudyfolks.io
  names:
    kind: Subnet
    listKind: SubnetList
    plural: subnets
    shortNames:
    - snet
    singular: subnet
  scope: Namespaced
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.networkRef.name
      name: Network
      type: string
    - jsonPath: .spec.cidrs
      name: CIDRs
      type: string
    - jsonPath: .status.conditions[?(@.type=="Ready")].status
      name: Ready
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        description: Subnet is a range of a Network that pods attach to.
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            description: The wanted state.
            properties:
              allowedNamespaces:
                description: The namespaces whose pods may attach.
                properties:
                  from:
                    default: Same
                    description: Same, Selector or All.
                    enum:
                    - Same
                    - Selector
                    - All
                    type: string
                  selector:
                    description: The labels of the namespaces, with from Selector.
                    properties:
                      matchExpressions:
                        description: matchExpressions is a list of label selector
                          requirements. The requirements are ANDed.
                        items:
                          description: |-
                            A label selector requirement is a selector that contains values, a key, and an operator that
                            relates the key and values.
                          properties:
                            key:
                              description: key is the label key that the selector
                                applies to.
                              type: string
                            operator:
                              description: |-
                                operator represents a key's relationship to a set of values.
                                Valid operators are In, NotIn, Exists and DoesNotExist.
                              type: string
                            values:
                              description: |-
                                values is an array of string values. If the operator is In or NotIn,
                                the values array must be non-empty. If the operator is Exists or DoesNotExist,
                                the values array must be empty. This array is replaced during a strategic
                                merge patch.
                              items:
                                type: string
                              type: array
                              x-kubernetes-list-type: atomic
                          required:
                          - key
                          - operator
                          type: object
                        type: array
                        x-kubernetes-list-type: atomic
                      matchLabels:
                        additionalProperties:
                          type: string
                        description: |-
                          matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                          map is equivalent to an element of matchExpressions, whose key field is "key", the
                          operator is "In", and the values array contains only "value". The requirements are ANDed.
                        type: object
                    type: object
                    x-kubernetes-map-type: atomic
                type: object
                x-kubernetes-validations:
                - message: set selector with from Selector and only then
                  rule: (has(self.from) && self.from == 'Selector') == has(self.selector)
              bandwidth:
                description: The default and the highest bandwidth of a port.
                properties:
                  defaultMbps:
                    description: The limit of a port that asks for none.
                    properties:
                      egress:
                        description: From the port.
                        format: int32
                        maximum: 1000000
                        minimum: 0
                        type: integer
                      ingress:
                        description: Towards the port.
                        format: int32
                        maximum: 1000000
                        minimum: 0
                        type: integer
                    type: object
                  maxMbps:
                    description: The highest limit a port may ask for.
                    properties:
                      egress:
                        description: From the port.
                        format: int32
                        maximum: 1000000
                        minimum: 0
                        type: integer
                      ingress:
                        description: Towards the port.
                        format: int32
                        maximum: 1000000
                        minimum: 0
                        type: integer
                    type: object
                type: object
              cidrs:
                description: One range per address family, inside the ranges of the
                  Network.
                items:
                  maxLength: 43
                  type: string
                maxItems: 2
                minItems: 1
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: cidrs must be canonical CIDRs
                  rule: self.all(c, isCIDR(c) && string(cidr(c).masked()) == c)
                - message: cidrs has one range per address family
                  rule: self.size() < 2 || !isCIDR(self[0]) || !isCIDR(self[1]) ||
                    cidr(self[0]).ip().family() != cidr(self[1]).ip().family()
                - message: cidrs is immutable
                  rule: self == oldSelf
              default:
                description: |-
                  Pods of the namespace of the Subnet that name no Subnet attach to it. A namespace
                  has one: the oldest, a younger one is refused.
                type: boolean
              dhcp:
                description: DHCP of the Subnet.
                properties:
                  dnsServers:
                    items:
                      maxLength: 45
                      type: string
                    maxItems: 4
                    type: array
                    x-kubernetes-list-type: atomic
                    x-kubernetes-validations:
                    - message: dnsServers takes IP addresses
                      rule: self.all(x, isIP(x))
                  enabled:
                    type: boolean
                  mtu:
                    format: int32
                    maximum: 9000
                    minimum: 576
                    type: integer
                required:
                - enabled
                type: object
              dnsZoneRefs:
                description: The DNSZones of the namespace that ports of the Subnet
                  resolve.
                items:
                  description: LocalRef names an object of the same namespace, or
                    a cluster object.
                  properties:
                    name:
                      description: The name of the object.
                      maxLength: 63
                      minLength: 1
                      type: string
                  required:
                  - name
                  type: object
                maxItems: 8
                type: array
                x-kubernetes-list-type: atomic
              excludeIPs:
                description: 'Addresses that are never allocated: "a" or "a..b".'
                items:
                  maxLength: 92
                  type: string
                maxItems: 64
                type: array
                x-kubernetes-list-type: atomic
                x-kubernetes-validations:
                - message: excludeIPs takes addresses and ranges a..b
                  rule: self.all(x, x.split('..').size() <= 2 && x.split('..').all(p,
                    isIP(p)))
              gateway:
                description: The gateway address. Default is the first address of
                  the range.
                maxLength: 45
                type: string
                x-kubernetes-validations:
                - message: gateway must be an IP address
                  rule: isIP(self)
              isolated:
                description: No traffic between ports and none to other Subnets.
                type: boolean
              isolationExceptions:
                description: What an isolated Subnet still allows.
                properties:
                  from:
                    description: Ranges that may open connections to ports of the
                      Subnet.
                    items:
                      maxLength: 43
                      type: string
                    maxItems: 32
                    type: array
                    x-kubernetes-list-type: atomic
                    x-kubernetes-validations:
                    - message: from takes CIDRs
                      rule: self.all(c, isCIDR(c))
                  to:
                    description: |-
                      Ranges that ports of the Subnet may open connections to. Removing a range does not close
                      the open connections to Services that it allowed. They close when no range is left.
                    items:
                      maxLength: 43
                      type: string
                    maxItems: 32
                    type: array
                    x-kubernetes-list-type: atomic
                    x-kubernetes-validations:
                    - message: to takes CIDRs
                      rule: self.all(c, isCIDR(c))
                type: object
              networkRef:
                description: The Network of the Subnet.
                properties:
                  name:
                    description: The name of the object.
                    maxLength: 63
                    minLength: 1
                    type: string
                  namespace:
                    description: The namespace of the object. Empty means the namespace
                      of the referrer.
                    maxLength: 63
                    type: string
                required:
                - name
                type: object
                x-kubernetes-validations:
                - message: networkRef is immutable
                  rule: self == oldSelf
              publicIPv6:
                description: Gives the Subnet a public IPv6 range.
                type: boolean
            required:
            - cidrs
            - networkRef
            type: object
            x-kubernetes-validations:
            - message: publicIPv6 is immutable
              rule: (has(self.publicIPv6) && self.publicIPv6) == (has(oldSelf.publicIPv6)
                && oldSelf.publicIPv6)
            - message: with publicIPv6 cidrs has no IPv6 range
              rule: '!has(self.publicIPv6) || !self.publicIPv6 || self.cidrs.all(c,
                isCIDR(c) && cidr(c).ip().family() == 4)'
            - message: gateway must be inside cidrs
              rule: '!has(self.gateway) || !isIP(self.gateway) || self.cidrs.exists(c,
                isCIDR(c) && cidr(c).containsIP(self.gateway))'
            - message: isolationExceptions needs isolated
              rule: '!has(self.isolationExceptions) || (has(self.isolated) && self.isolated)'
          status:
            description: The observed state.
            properties:
              addresses:
                items:
                  description: AddressUsage counts the addresses of one family.
                  properties:
                    family:
                      description: IPv4 or IPv6.
                      type: string
                    total:
                      format: int64
                      type: integer
                    used:
                      format: int64
                      type: integer
                  required:
                  - family
                  type: object
                type: array
                x-kubernetes-list-type: atomic
              attachment:
                description: The NetworkAttachmentDefinition of the Subnet, when Multus
                  is installed.
                type: string
              conditions:
                description: Accepted and Ready.
                items:
                  description: Condition contains details for one aspect of the current
                    state of this API Resource.
                  properties:
                    lastTransitionTime:
                      description: |-
                        lastTransitionTime is the last time the condition transitioned from one status to another.
                        This should be when the underlying condition changed.  If that is not known, then using the time when the API field changed is acceptable.
                      format: date-time
                      type: string
                    message:
                      description: |-
                        message is a human readable message indicating details about the transition.
                        This may be an empty string.
                      maxLength: 32768
                      type: string
                    observedGeneration:
                      description: |-
                        observedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9, the condition is out of date
                        with respect to the current state of the instance.
                      format: int64
                      minimum: 0
                      type: integer
                    reason:
                      description: |-
                        reason contains a programmatic identifier indicating the reason for the condition's last transition.
                        Producers of specific condition types may define expected values and meanings for this field,
                        and whether the values are considered a guaranteed API.
                        The value should be a CamelCase string.
                        This field may not be empty.
                      maxLength: 1024
                      minLength: 1
                      pattern: ^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$
                      type: string
                    status:
                      description: status of the condition, one of True, False, Unknown.
                      enum:
                      - "True"
                      - "False"
                      - Unknown
                      type: string
                    type:
                      description: type of condition in CamelCase or in foo.example.com/CamelCase.
                      maxLength: 316
                      pattern: ^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$
                      type: string
                  required:
                  - lastTransitionTime
                  - message
                  - reason
                  - status
                  - type
                  type: object
                type: array
                x-kubernetes-list-map-keys:
                - type
                x-kubernetes-list-type: map
              observedGeneration:
                description: The generation of the spec that the status reports.
                format: int64
                type: integer
              ovnName:
                description: The name of the OVN switch and of its Subnet record.
                  It is the value of the logical_switch annotation.
                type: string
              publicCIDR:
                description: The delegated public IPv6 range. A value in the status
                  never changes.
                type: string
              publicGateway:
                type: string
            type: object
        required:
        - spec
        type: object
        x-kubernetes-validations:
        - message: the name must be a DNS label of at most 63 characters
          rule: size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: switch-lb-rules.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: SwitchLBRule
    listKind: SwitchLBRuleList
    plural: switch-lb-rules
    shortNames:
    - slr
    singular: switch-lb-rule
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.vip
      name: vip
      type: string
    - jsonPath: .status.ports
      name: port(s)
      type: string
    - jsonPath: .status.service
      name: service
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              endpoints:
                items:
                  type: string
                type: array
              namespace:
                type: string
              ports:
                items:
                  properties:
                    name:
                      description: Port name
                      type: string
                    port:
                      description: Service port number (1-65535)
                      format: int32
                      type: integer
                    protocol:
                      description: Protocol (TCP or UDP)
                      type: string
                    targetPort:
                      description: Target port number (1-65535)
                      format: int32
                      type: integer
                  type: object
                type: array
              selector:
                items:
                  type: string
                type: array
              sessionAffinity:
                type: string
              vip:
                type: string
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              ports:
                description: Configured ports
                type: string
              service:
                description: Associated service name
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: vips.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: Vip
    listKind: VipList
    plural: vips
    shortNames:
    - vip
    singular: vip
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.namespace
      name: Namespace
      type: string
    - jsonPath: .status.v4ip
      name: V4IP
      type: string
    - jsonPath: .status.v6ip
      name: V6IP
      type: string
    - jsonPath: .status.mac
      name: Mac
      type: string
    - jsonPath: .spec.subnet
      name: Subnet
      type: string
    - jsonPath: .status.type
      name: Type
      type: string
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              attachSubnets:
                description: Additional subnets to attach
                items:
                  type: string
                type: array
              macAddress:
                description: MAC address for the VIP
                type: string
              namespace:
                description: Namespace where the VIP is created. This field is immutable
                  after creation.
                type: string
              selector:
                description: Pod names to be selected by this VIP
                items:
                  type: string
                type: array
              subnet:
                description: Subnet name for the VIP. This field is immutable after
                  creation.
                type: string
              type:
                description: Type of VIP. This field is immutable after creation.
                type: string
              v4ip:
                description: 'usage type: switch lb vip, allowed address pair vip
                  by default'
                type: string
              v6ip:
                description: Specific IPv6 address to use (optional, will be allocated
                  if not specified)
                type: string
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              mac:
                description: MAC address associated with the VIP
                type: string
              selector:
                description: Pod names selected by this VIP
                items:
                  type: string
                type: array
              type:
                description: Type of VIP (e.g., Layer2, HealthCheck)
                type: string
              v4ip:
                description: Allocated IPv4 address
                type: string
              v6ip:
                description: Allocated IPv6 address
                type: string
            type: object
        type: object
    served: true
    storage: true
    subresources: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: vlans.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: Vlan
    listKind: VlanList
    plural: vlans
    shortNames:
    - vlan
    singular: vlan
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .spec.id
      name: ID
      type: string
    - jsonPath: .spec.provider
      name: Provider
      type: string
    - jsonPath: .status.conflict
      name: conflict
      type: boolean
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              id:
                description: VLAN ID (0-4095). This field is immutable after creation.
                maximum: 4095
                minimum: 0
                type: integer
              provider:
                description: Provider network name. This field is immutable after
                  creation.
                type: string
              providerInterfaceName:
                description: 'Deprecated: in favor of provider'
                type: string
              vlanId:
                description: deprecated fields, use ID & Provider instead
                maximum: 4095
                minimum: 0
                type: integer
            required:
            - provider
            type: object
          status:
            properties:
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              conflict:
                description: Whether there is a conflict with this VLAN
                type: boolean
              subnets:
                description: List of subnet names using this VLAN
                items:
                  type: string
                type: array
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
---
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  annotations:
    controller-gen.kubebuilder.io/version: v0.20.1
  name: vpcs.fabric.cloudyfolks.io
spec:
  group: fabric.cloudyfolks.io
  names:
    kind: Vpc
    listKind: VpcList
    plural: vpcs
    shortNames:
    - vpc
    singular: vpc
  scope: Cluster
  versions:
  - additionalPrinterColumns:
    - jsonPath: .status.enableExternal
      name: EnableExternal
      type: boolean
    - jsonPath: .status.enableBfd
      name: EnableBfd
      type: boolean
    - jsonPath: .status.standby
      name: Standby
      type: boolean
    - jsonPath: .status.subnets
      name: Subnets
      type: string
    - jsonPath: .status.extraExternalSubnets
      name: ExtraExternalSubnets
      type: string
    - jsonPath: .spec.namespaces
      name: Namespaces
      type: string
    - jsonPath: .status.defaultLogicalSwitch
      name: DefaultSubnet
      type: string
    - jsonPath: .metadata.creationTimestamp
      name: Age
      type: date
    name: v1
    schema:
      openAPIV3Schema:
        properties:
          apiVersion:
            description: |-
              APIVersion defines the versioned schema of this representation of an object.
              Servers should convert recognized schemas to the latest internal value, and
              may reject unrecognized values.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#resources
            type: string
          kind:
            description: |-
              Kind is a string value representing the REST resource this object represents.
              Servers may infer this from the endpoint the client submits requests to.
              Cannot be updated.
              In CamelCase.
              More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#types-kinds
            type: string
          metadata:
            type: object
          spec:
            properties:
              bfdPort:
                description: |-
                  optional BFD LRP configuration
                  currently the LRP is used for vpc external gateway only
                properties:
                  enabled:
                    default: false
                    description: Enable BFD port
                    type: boolean
                  ip:
                    description: ip address(es) of the BFD port
                    type: string
                  nodeSelector:
                    description: |-
                      Optional node selector used to select the nodes where the BFD LRP will be hosted.
                      If not specified, at most 3 nodes will be selected.
                    properties:
                      matchExpressions:
                        description: matchExpressions is a list of label selector
                          requirements. The requirements are ANDed.
                        items:
                          description: |-
                            A label selector requirement is a selector that contains values, a key, and an operator that
                            relates the key and values.
                          properties:
                            key:
                              description: key is the label key that the selector
                                applies to.
                              type: string
                            operator:
                              description: |-
                                operator represents a key's relationship to a set of values.
                                Valid operators are In, NotIn, Exists and DoesNotExist.
                              type: string
                            values:
                              description: |-
                                values is an array of string values. If the operator is In or NotIn,
                                the values array must be non-empty. If the operator is Exists or DoesNotExist,
                                the values array must be empty. This array is replaced during a strategic
                                merge patch.
                              items:
                                type: string
                              type: array
                              x-kubernetes-list-type: atomic
                          required:
                          - key
                          - operator
                          type: object
                        type: array
                        x-kubernetes-list-type: atomic
                      matchLabels:
                        additionalProperties:
                          type: string
                        description: |-
                          matchLabels is a map of {key,value} pairs. A single {key,value} in the matchLabels
                          map is equivalent to an element of matchExpressions, whose key field is "key", the
                          operator is "In", and the values array contains only "value". The requirements are ANDed.
                        type: object
                    type: object
                    x-kubernetes-map-type: atomic
                type: object
              defaultSubnet:
                description: The default subnet name for the VPC
                type: string
              dynamicRouting:
                description: optional OVN dynamic routing configuration
                properties:
                  enabled:
                    default: false
                    type: boolean
                  externalSubnet:
                    description: |-
                      Name of the external subnet whose gateway LRP address is the BGP
                      next hop of every advertised route. Required when the VPC has more
                      than one external subnet. Must be one of the external subnets of
                      the VPC: an entry of extraExternalSubnets, or the default external
                      subnet when extraExternalSubnets is empty.
                    type: string
                  localOnly:
                    description: |-
                      Advertise chassis-specific routes (NAT/LB IPs) only from the chassis
                      where the backing port is bound.
                    type: boolean
                  maintainVrf:
                    description: |-
                      Let ovn-controller create and maintain a VRF device that owns the
                      routing table vrfId on the gateway chassis. Leave it false with the
                      fabric-frr agent: FRR redistributes the table with table-direct, which
                      follows route changes only in a table that no VRF device owns. Set it
                      only for an external FRR that runs one BGP instance per VRF.
                    type: boolean
                  redistribute:
                    description: |-
                      Route types to advertise. Must be set explicitly when enabled:
                      OVN would otherwise default to advertising connected and static
                      routes, silently exposing internal subnets to the fabric.
                    items:
                      enum:
                      - connected
                      - connected-as-host
                      - static
                      - nat
                      - lb
                      type: string
                    type: array
                    x-kubernetes-list-type: set
                  vrfId:
                    description: |-
                      Linux routing table id used by the VRF.
                      Required when dynamic routing is enabled and unique across VPCs.
                      253, 254 and 255 are reserved by the host routing tables.
                    format: int64
                    maximum: 4294967295
                    minimum: 1
                    type: integer
                    x-kubernetes-validations:
                    - message: vrfId 253, 254 and 255 are reserved by the host routing
                        tables
                      rule: self < 253 || self > 255
                  vrfName:
                    description: |-
                      Name of the VRF used to advertise and learn routes.
                      Must be a valid Linux interface name.
                      Defaults to "ovnvrf" plus the vrf table id.
                    maxLength: 15
                    pattern: ^[^/\s]+$
                    type: string
                type: object
                x-kubernetes-validations:
                - message: redistribute must be set explicitly when dynamic routing
                    is enabled
                  rule: '!self.enabled || (has(self.redistribute) && self.redistribute.size()
                    > 0)'
                - message: vrfId must be set when dynamic routing is enabled
                  rule: '!self.enabled || has(self.vrfId)'
              enableBfd:
                description: Enable BFD (Bidirectional Forwarding Detection) for the
                  VPC
                type: boolean
              enableExternal:
                description: Enable external network access for the VPC
                type: boolean
              extraExternalSubnets:
                description: Extra external subnets for provider-network VLAN. Immutable
                  after creation.
                items:
                  type: string
                type: array
              namespaces:
                description: List of namespaces that can use this VPC
                items:
                  type: string
                type: array
              policyRoutes:
                description: Policy routes for the VPC.
                items:
                  properties:
                    action:
                      description: Action of the policy route
                      type: string
                    match:
                      description: Match of the policy route
                      type: string
                    nextHopIP:
                      description: NextHopIP is an optional parameter. It needs to
                        be provided only when 'action' is 'reroute'.
                      type: string
                    priority:
                      description: Priority of the policy route (0-32767)
                      type: integer
                  type: object
                type: array
              staticRoutes:
                description: Static routes for the VPC.
                items:
                  properties:
                    bfdId:
                      type: string
                    cidr:
                      type: string
                    ecmpMode:
                      type: string
                    nextHopIP:
                      type: string
                    policy:
                      type: string
                    routeTable:
                      type: string
                  type: object
                type: array
              vpcPeerings:
                description: VPC peering configurations.
                items:
                  properties:
                    localConnectIP:
                      type: string
                    remoteVpc:
                      type: string
                  type: object
                type: array
            type: object
            x-kubernetes-validations:
            - message: dynamic routing requires enableExternal
              rule: '!has(self.dynamicRouting) || !self.dynamicRouting.enabled ||
                (has(self.enableExternal) && self.enableExternal)'
          status:
            properties:
              bfdPort:
                properties:
                  ip:
                    description: BFD port IP address
                    type: string
                  name:
                    description: BFD port name
                    type: string
                  nodes:
                    description: Nodes where BFD port is deployed
                    items:
                      type: string
                    type: array
                type: object
              conditions:
                description: Conditions represents the latest state of the object
                items:
                  description: Condition describes the state of an object at a certain
                    point.
                  properties:
                    lastTransitionTime:
                      description: Last time the condition transitioned from one status
                        to another.
                      format: date-time
                      type: string
                    lastUpdateTime:
                      description: Last time the condition was probed
                      format: date-time
                      type: string
                    message:
                      description: A human readable message indicating details about
                        the transition.
                      type: string
                    observedGeneration:
                      description: |-
                        ObservedGeneration represents the .metadata.generation that the condition was set based upon.
                        For instance, if .metadata.generation is currently 12, but the .status.conditions[x].observedGeneration is 9,
                        the condition is out of date with respect to the current state of the instance.
                      format: int64
                      type: integer
                    reason:
                      description: The reason for the condition's last transition.
                      type: string
                    status:
                      description: Status of the condition, one of True, False, Unknown.
                      type: string
                    type:
                      description: Type of condition.
                      type: string
                  type: object
                type: array
              default:
                description: Whether this is the default VPC.
                type: boolean
              defaultLogicalSwitch:
                type: string
              enableBfd:
                type: boolean
              enableExternal:
                type: boolean
              externalPorts:
                description: ExternalPorts are the router ports on external subnets.
                  Each keeps the address of its port.
                items:
                  description: VpcExternalPort is the router port of a Vpc on an external
                    subnet.
                  properties:
                    ip:
                      description: IP is one address, or one of each family separated
                        by a comma.
                      type: string
                    mac:
                      type: string
                    subnet:
                      type: string
                  type: object
                type: array
              extraExternalSubnets:
                description: Extra external subnets for provider-network VLAN. Immutable
                  after creation.
                items:
                  type: string
                type: array
              router:
                type: string
              sctpLoadBalancer:
                type: string
              sctpSessionLoadBalancer:
                type: string
              standby:
                type: boolean
              subnets:
                items:
                  type: string
                type: array
              tcpLoadBalancer:
                type: string
              tcpSessionLoadBalancer:
                type: string
              udpLoadBalancer:
                type: string
              udpSessionLoadBalancer:
                type: string
              vpcPeerings:
                description: VPC peering configurations.
                items:
                  type: string
                type: array
            type: object
        type: object
    served: true
    storage: true
    subresources:
      status: {}
EOF
# END GENERATED FABRIC CRD BUNDLE

cat <<EOF > ovn-ovs-sa.yaml
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ovn-ovs
  namespace: kube-system
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  annotations:
    rbac.authorization.k8s.io/system-only: "true"
  name: system:ovn-ovs
rules:
  - apiGroups:
      - ""
    resources:
      - pods
    verbs:
      - get
      - patch
  - apiGroups:
      - ""
    resources:
      - services
    verbs:
      - get
  - apiGroups:
      - discovery.k8s.io
    resources:
      - endpointslices
    verbs:
      - list
  - apiGroups:
      - apps
    resources:
      - controllerrevisions
    verbs:
      - get
      - list
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ovn-ovs
roleRef:
  name: system:ovn-ovs
  kind: ClusterRole
  apiGroup: rbac.authorization.k8s.io
subjects:
  - kind: ServiceAccount
    name: ovn-ovs
    namespace: kube-system
EOF

cat <<EOF > fabric-sa.yaml
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ovn
  namespace: kube-system
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  annotations:
    rbac.authorization.k8s.io/system-only: "true"
  name: system:ovn
rules:
  - apiGroups:
      - "network.cloudyfolks.io"
      - "gateway.network.cloudyfolks.io"
    resources:
      - "*"
    verbs:
      - get
      - list
      - watch
      - create
      - update
      - patch
      - delete
  - apiGroups:
      - "fabric.cloudyfolks.io"
    resources:
      - vpcs
      - vpcs/status
      - loadbalancer-pools
      - loadbalancer-pools/status
      - subnets
      - subnets/status
      - ippools
      - ippools/status
      - ips
      - vips
      - vips/status
      - vlans
      - vlans/status
      - provider-networks
      - provider-networks/status
      - security-groups
      - security-groups/status
      - ovn-eips
      - ovn-fips
      - ovn-snat-rules
      - ovn-eips/status
      - ovn-fips/status
      - ovn-snat-rules/status
      - ovn-dnat-rules
      - ovn-dnat-rules/status
      - switch-lb-rules
      - switch-lb-rules/status
      - router-lb-rules
      - router-lb-rules/status
      - loadbalancers
      - loadbalancers/status
      - dns-zones
      - dns-zones/status
      - bgp-confs
      - bgp-confs/status
    verbs:
      - create
      - get
      - list
      - update
      - patch
      - watch
      - delete
  - apiGroups:
      - ""
    resources:
      - pods
      - namespaces
    verbs:
      - get
      - list
      - patch
      - watch
  - apiGroups:
      - ""
    resources:
      - nodes
    verbs:
      - get
      - list
      - patch
      - update
      - watch
  - apiGroups:
      - ""
    resources:
      - pods/exec
    verbs:
      - create
  - apiGroups:
      - "k8s.cni.cncf.io"
    resources:
      - network-attachment-definitions
    verbs:
      - get
      - list
      - watch
      - create
      - update
      - patch
      - delete
  - apiGroups:
      - ""
      - networking.k8s.io
    resources:
      - networkpolicies
      - configmaps
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - networking.k8s.io
    resources:
      - servicecidrs
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - ""
    resources:
      - configmaps
    verbs:
      - create
      - update
      - patch
      - delete
  - apiGroups:
      - monitoring.coreos.com
    resources:
      - servicemonitors
    verbs:
      - create
      - get
      - list
      - watch
      - update
      - patch
      - delete
  - apiGroups:
      - apps
    resources:
      - daemonsets
    verbs:
      - get
  - apiGroups:
      - apps
    resources:
      - deployments
      - deployments/scale
    verbs:
      - get
      - list
      - watch
      - create
      - update
      - delete
  - apiGroups:
      - ""
    resources:
      - services
      - services/status
    verbs:
      - get
      - list
      - update
      - patch
      - create
      - delete
      - watch
  - apiGroups:
      - ""
    resources:
      - endpoints
    verbs:
      - create
      - update
      - get
      - list
      - watch
  - apiGroups:
      - discovery.k8s.io
    resources:
      - endpointslices
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - metallb.io
    resources:
      - servicel2statuses
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - apps
    resources:
      - statefulsets
    verbs:
      - get
      - list
      - create
      - delete
      - update
  - apiGroups:
      - ""
    resources:
      - events
    verbs:
      - create
      - patch
      - update
  - apiGroups:
      - coordination.k8s.io
    resources:
      - leases
    verbs:
      - create
      - update
      - patch
      - get
      - watch
  - apiGroups:
      - "kubevirt.io"
    resources:
      - virtualmachines
      - virtualmachineinstances
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - "policy.networking.k8s.io"
    resources:
      - adminnetworkpolicies
      - baselineadminnetworkpolicies
      - clusternetworkpolicies
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - authentication.k8s.io
    resources:
      - tokenreviews
    verbs:
      - create
  - apiGroups:
      - authorization.k8s.io
    resources:
      - subjectaccessreviews
    verbs:
      - create
  - apiGroups:
      - "certificates.k8s.io"
    resources:
      - "certificatesigningrequests"
    verbs:
      - "get"
      - "list"
      - "watch"
  - apiGroups:
    - certificates.k8s.io
    resources:
    - certificatesigningrequests/status
    - certificatesigningrequests/approval
    verbs:
    - update
  - apiGroups:
    - ""
    resources:
    - secrets
    verbs:
    - get
    - create
  - apiGroups:
    - ""
    resourceNames:
    - fabric-tls
    resources:
    - secrets
    verbs:
    - update
  - apiGroups:
    - certificates.k8s.io
    resourceNames:
    - fabric.cloudyfolks.io/signer
    resources:
    - signers
    verbs:
    - approve
    - sign
  - apiGroups:
      - kubevirt.io
    resources:
      - virtualmachineinstancemigrations
    verbs:
      - "list"
      - "watch"
      - "get"
  - apiGroups:
      - apiextensions.k8s.io
    resources:
      - customresourcedefinitions
    verbs:
      - get
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ovn
roleRef:
  name: system:ovn
  kind: ClusterRole
  apiGroup: rbac.authorization.k8s.io
subjects:
  - kind: ServiceAccount
    name: ovn
    namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: ovn
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: extension-apiserver-authentication-reader
subjects:
  - kind: ServiceAccount
    name: ovn
    namespace: kube-system
EOF

cat <<EOF > fabric-cni-sa.yaml
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: fabric-cni
  namespace: kube-system
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  annotations:
    rbac.authorization.k8s.io/system-only: "true"
  name: system:fabric-cni
rules:
  - apiGroups:
      - "fabric.cloudyfolks.io"
    resources:
      - subnets
      - vlans
      - provider-networks
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - ""
      - "fabric.cloudyfolks.io"
    resources:
      - ovn-eips
      - ovn-eips/status
      - nodes
      - nodes/status
      - pods
      - services
    verbs:
      - get
      - list
      - patch
      - watch
  - apiGroups:
      - "fabric.cloudyfolks.io"
    resources:
      - ips
    verbs:
      - get
      - update
  - apiGroups:
      - ""
    resources:
      - events
    verbs:
      - create
      - patch
      - update
  - apiGroups:
      - ""
    resources:
      - configmaps
    verbs:
      - get
      - list
      - watch
  - apiGroups:
      - authentication.k8s.io
    resources:
      - tokenreviews
    verbs:
      - create
  - apiGroups:
      - authorization.k8s.io
    resources:
      - subjectaccessreviews
    verbs:
      - create
  - apiGroups:
      - "certificates.k8s.io"
    resources:
      - "certificatesigningrequests"
    verbs:
      - "create"
      - "get"
      - "list"
      - "watch"
      - "delete"
  - apiGroups:
      - networking.k8s.io
    resources:
      - servicecidrs
    verbs:
      - get
      - list
      - watch
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: secret-reader-ovn-ipsec
  namespace: kube-system
rules:
- apiGroups:
    - ""
  resources:
    - "secrets"
  resourceNames:
    - "ovn-ipsec-ca"
  verbs:
    - "get"
    - "list"
    - "watch"
- apiGroups:
    - "cert-manager.io"
  resources:
    - "certificaterequests"
  verbs:
    - "get"
    - "list"
    - "create"
    - "delete"
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: fabric-cni
roleRef:
  name: system:fabric-cni
  kind: ClusterRole
  apiGroup: rbac.authorization.k8s.io
subjects:
  - kind: ServiceAccount
    name: fabric-cni
    namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: fabric-cni
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: extension-apiserver-authentication-reader
subjects:
  - kind: ServiceAccount
    name: fabric-cni
    namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: fabric-cni-secret-reader
  namespace: kube-system
subjects:
- kind: ServiceAccount
  name: fabric-cni
  namespace: kube-system
roleRef:
  kind: Role
  name: secret-reader-ovn-ipsec
  apiGroup: rbac.authorization.k8s.io
EOF

cat <<EOF > fabric-app-sa.yaml
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: fabric-app
  namespace: kube-system
automountServiceAccountToken: false
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  annotations:
    rbac.authorization.k8s.io/system-only: "true"
  name: system:fabric-app
rules:
  - apiGroups:
      - ""
    resources:
      - pods
      - nodes
    verbs:
      - get
      - list
  - apiGroups:
      - apps
    resources:
      - daemonsets
    verbs:
      - get
  - apiGroups:
      - authentication.k8s.io
    resources:
      - tokenreviews
    verbs:
      - create
  - apiGroups:
      - authorization.k8s.io
    resources:
      - subjectaccessreviews
    verbs:
      - create
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: fabric-app
roleRef:
  name: system:fabric-app
  kind: ClusterRole
  apiGroup: rbac.authorization.k8s.io
subjects:
  - kind: ServiceAccount
    name: fabric-app
    namespace: kube-system
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: fabric-app
  namespace: kube-system
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: extension-apiserver-authentication-reader
subjects:
  - kind: ServiceAccount
    name: fabric-app
    namespace: kube-system
EOF

cat <<'EOF' > fabric-network-roles.yaml
# The tenant kinds of network.cloudyfolks.io. The admin kinds and the records are in
# neither role, and no role writes a status: controllers trust it.
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: fabric-network-view
  labels:
    rbac.authorization.k8s.io/aggregate-to-view: "true"
rules:
  - apiGroups: ["network.cloudyfolks.io"]
    resources:
      - dnszones
      - elasticips
      - internetgateways
      - ipallocations
      - ippools
      - loadbalancers
      - networkpeerings
      - networks
      - privateips
      - securitygroups
      - subnets
    verbs: ["get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: fabric-network-edit
  labels:
    rbac.authorization.k8s.io/aggregate-to-admin: "true"
    rbac.authorization.k8s.io/aggregate-to-edit: "true"
rules:
  - apiGroups: ["network.cloudyfolks.io"]
    resources:
      - dnszones
      - elasticips
      - internetgateways
      - ippools
      - loadbalancers
      - networkpeerings
      - networks
      - privateips
      - securitygroups
      - subnets
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"]
  # Fabric writes these.
  - apiGroups: ["network.cloudyfolks.io"]
    resources:
      - ipallocations
    verbs: ["get", "list", "watch"]
EOF

cat <<'EOF' > fabric-record-name-policy.yaml
# The annotation makes Fabric adopt a record by its name, so on an object of a tenant
# it would reach the network of another.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: fabric-record-name
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["network.cloudyfolks.io"]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE"]
        resources: ["*/*"]
  validations:
    - expression: >-
        'system:masters' in request.userInfo.groups ||
        object.?metadata.?annotations[?'network.cloudyfolks.io/record-name'].orValue('') ==
        (oldObject == null ? '' : oldObject.?metadata.?annotations[?'network.cloudyfolks.io/record-name'].orValue(''))
      message: only system:masters sets, changes or removes the annotation network.cloudyfolks.io/record-name
      reason: Forbidden
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: fabric-record-name
spec:
  policyName: fabric-record-name
  validationActions: ["Deny"]
EOF

cat <<'EOF' > fabric-record-lock-policy.yaml
# The records are the state of the engine. Only Fabric writes them. Kubernetes still
# deletes those that lost their owner or their namespace.
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: fabric-records
spec:
  failurePolicy: Fail
  matchConstraints:
    resourceRules:
      - apiGroups: ["fabric.cloudyfolks.io"]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE", "DELETE"]
        resources: ["*/*"]
      - apiGroups: ["network.cloudyfolks.io"]
        apiVersions: ["*"]
        operations: ["CREATE", "UPDATE", "DELETE"]
        resources: ["ipallocations", "ipallocations/*"]
  variables:
    - name: fabric
      expression: >-
        request.userInfo.username in [
        'system:serviceaccount:kube-system:ovn',
        'system:serviceaccount:kube-system:fabric-cni',
        'system:serviceaccount:kube-system:fabric-frr',
        'system:serviceaccount:kube-system:fabric-post-delete-hook']
    - name: garbageCollector
      expression: >-
        request.userInfo.username in [
        'system:kube-controller-manager',
        'system:serviceaccount:kube-system:generic-garbage-collector']
  validations:
    - expression: >-
        'system:masters' in request.userInfo.groups ||
        variables.fabric ||
        (variables.garbageCollector && request.operation != 'CREATE') ||
        (request.userInfo.username == 'system:serviceaccount:kube-system:namespace-controller' && request.operation == 'DELETE')
      message: only Fabric writes this object, use the kinds of network.cloudyfolks.io
      reason: Forbidden
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: fabric-records
spec:
  policyName: fabric-records
  validationActions: ["Deny"]
EOF

kubectl apply -f fabric-network-roles.yaml
kubectl apply -f fabric-record-name-policy.yaml
if [ "$LOCK_RECORDS" = "true" ]; then
  kubectl apply -f fabric-record-lock-policy.yaml
else
  kubectl delete --ignore-not-found -f fabric-record-lock-policy.yaml
fi
kubectl apply -f fabric-crd.yaml
kubectl apply -f ovn-ovs-sa.yaml
kubectl apply -f fabric-sa.yaml
kubectl apply -f fabric-cni-sa.yaml
kubectl apply -f fabric-app-sa.yaml

cat <<EOF > ovn.yaml
${OVN_CENTRAL_PVC_BLOCK}
---
kind: Service
apiVersion: v1
metadata:
  name: ovn-nb
  namespace: kube-system
${OVN_CENTRAL_SVC_ANNOTATIONS}
spec:
  ports:
    - name: ovn-nb
      protocol: TCP
      port: 6641
      targetPort: 6641
  type: ${OVN_CENTRAL_SERVICE_TYPE}
${OVN_CENTRAL_LB_BLOCK}
${OVN_CENTRAL_ETP_BLOCK}
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: ovn-central
${OVN_NB_LEADER_SELECTOR}
  sessionAffinity: None

---
kind: Service
apiVersion: v1
metadata:
  name: ovn-sb
  namespace: kube-system
${OVN_CENTRAL_SVC_ANNOTATIONS}
spec:
  ports:
    - name: ovn-sb
      protocol: TCP
      port: 6642
      targetPort: 6642
  type: ${OVN_CENTRAL_SERVICE_TYPE}
${OVN_CENTRAL_LB_BLOCK}
${OVN_CENTRAL_ETP_BLOCK}
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: ovn-central
${OVN_SB_LEADER_SELECTOR}
  sessionAffinity: None

---
kind: Service
apiVersion: v1
metadata:
  name: ovn-northd
  namespace: kube-system
${OVN_CENTRAL_SVC_ANNOTATIONS}
spec:
  ports:
    - name: ovn-northd
      protocol: TCP
      port: 6643
      targetPort: 6643
  type: ${OVN_CENTRAL_SERVICE_TYPE}
${OVN_CENTRAL_LB_BLOCK}
${OVN_CENTRAL_ETP_BLOCK}
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: ovn-central
${OVN_NORTHD_LEADER_SELECTOR}
  sessionAffinity: None
---
kind: Deployment
apiVersion: apps/v1
metadata:
  name: ovn-central
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      OVN components: northd, nb and sb.
spec:
  replicas: $count
  strategy:
${OVN_CENTRAL_STRATEGY_BODY}
  selector:
    matchLabels:
      app: ovn-central
  template:
    metadata:
      labels:
        app: ovn-central
        component: network
        type: infra
    spec:
      tolerations:
        - effect: NoSchedule
          operator: Exists
        - effect: NoExecute
          operator: Exists
        - key: CriticalAddonsOnly
          operator: Exists
${OVN_CENTRAL_AFFINITY_BLOCK}
      priorityClassName: system-cluster-critical
      serviceAccountName: ovn-ovs
      automountServiceAccountToken: true
      hostNetwork: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      initContainers:
        - name: hostpath-init
          image: "$REGISTRY/fabric:$VERSION"
          command:
            - sh
            - -c
            - "$OVN_CENTRAL_INIT_CHOWN_CMD"
          securityContext:
            allowPrivilegeEscalation: true
            capabilities:
              drop:
                - ALL
            privileged: true
            runAsUser: 0
          volumeMounts:
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /etc/ovn
              name: host-config-ovn
            - mountPath: /var/log/ovn
              name: host-log-ovn
      containers:
        - name: ovn-central
          image: "$REGISTRY/fabric:$VERSION"
          imagePullPolicy: $IMAGE_PULL_POLICY
          command:
          - bash
          - /fabric/start-db.sh
          securityContext:
            runAsUser: ${RUN_AS_USER}
            privileged: false
            capabilities:
              add:
                - NET_BIND_SERVICE
                - SYS_NICE
          env:
$(ovn_central_tls_env)
            - name: NODE_IPS
              value: "$addresses"
            - name: POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: POD_IPS
              valueFrom:
                fieldRef:
                  fieldPath: status.podIPs
            - name: ENABLE_BIND_LOCAL_IP
              value: "$ENABLE_BIND_LOCAL_IP"
            - name: DEBUG_WRAPPER
              value: "$DEBUG_WRAPPER"
            - name: PROBE_INTERVAL
              value: "180000"
            - name: OVN_NORTHD_PROBE_INTERVAL
              value: "5000"
            - name: OVN_LEADER_PROBE_INTERVAL
              value: "5"
            - name: OVN_NORTHD_N_THREADS
              value: "1"
            - name: ENABLE_COMPACT
              value: "$ENABLE_COMPACT"
          resources:
            requests:
              cpu: 300m
              memory: 300Mi
            limits:
              cpu: 4
              memory: 4Gi
              ephemeral-storage: 1Gi
          volumeMounts:
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /etc/ovn
              name: host-config-ovn
            - mountPath: /var/log/ovn
              name: host-log-ovn
            - mountPath: /etc/localtime
              name: localtime
              readOnly: true
            - mountPath: /var/run/tls
              name: fabric-tls
          readinessProbe:
            exec:
              command:
                - bash
                - /fabric/ovn-healthcheck.sh
            periodSeconds: 15
            timeoutSeconds: 45
          livenessProbe:
            exec:
              command:
                - bash
                - /fabric/ovn-healthcheck.sh
                - liveness
            initialDelaySeconds: 30
            periodSeconds: 15
            failureThreshold: 10
            timeoutSeconds: 45
      nodeSelector:
        kubernetes.io/os: "linux"
        fabric/role: "master"
      volumes:
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
${OVN_CENTRAL_CONFIG_VOLUME}
        - name: host-log-ovn
          hostPath:
            path: $LOG_DIR/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls
EOF

kubectl apply -f ovn.yaml

cat <<EOF > ovs-ovn-ds.yaml
kind: DaemonSet
apiVersion: apps/v1
metadata:
  name: ovs-ovn
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      This daemon set launches the openvswitch daemon.
spec:
  selector:
    matchLabels:
      app: ovs
  # a new pod which crashes shortly after it was ready must not move the rollout on
  minReadySeconds: 30
  updateStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 0
  template:
    metadata:
      labels:
        app: ovs
        component: network
        type: infra
    spec:
      tolerations:
        - effect: NoSchedule
          operator: Exists
        - effect: NoExecute
          operator: Exists
        - key: CriticalAddonsOnly
          operator: Exists
      priorityClassName: system-node-critical
      serviceAccountName: ovn-ovs
      automountServiceAccountToken: true
      hostNetwork: true
      hostPID: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      initContainers:
        - name: hostpath-init
          image: "$REGISTRY/fabric:$VERSION"
          command:
            - sh
            - -xec
            - |
              chmod +t /usr/local/sbin
              chown -R nobody: /var/run/ovn /var/log/ovn /etc/openvswitch /var/run/openvswitch /var/log/openvswitch
              iptables -V
              /usr/share/openvswitch/scripts/ovs-ctl load-kmod
          securityContext:
            allowPrivilegeEscalation: true
            capabilities:
              drop:
                - ALL
            privileged: true
            runAsUser: 0
          volumeMounts:
            - mountPath: /lib/modules
              name: host-modules
              readOnly: true
            - mountPath: /usr/local/sbin
              name: usr-local-sbin
            - mountPath: /var/log/ovn
              name: host-log-ovn
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /etc/openvswitch
              name: host-config-openvswitch
            - mountPath: /var/run/openvswitch
              name: host-run-ovs
            - mountPath: /var/log/openvswitch
              name: host-log-ovs
      containers:
        - name: openvswitch
          image: "$REGISTRY/fabric:$VERSION"
          imagePullPolicy: $IMAGE_PULL_POLICY
          command:
          - /fabric/start-ovs.sh
          securityContext:
            runAsUser: ${RUN_AS_USER}
            privileged: false
            capabilities:
              add:
                - NET_ADMIN
                - NET_BIND_SERVICE
                - NET_RAW
                - SYS_NICE
                - SYS_ADMIN
          env:
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: HW_OFFLOAD
              value: "$HW_OFFLOAD"
            - name: TUNNEL_TYPE
              value: "$TUNNEL_TYPE"
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: OVN_DB_IPS
              value: "$addresses"
            - name: DEBUG_WRAPPER
              value: "$DEBUG_WRAPPER"
            - name: OVN_REMOTE_PROBE_INTERVAL
              value: "10000"
            - name: OVN_REMOTE_OPENFLOW_INTERVAL
              value: "180"
          volumeMounts:
            - mountPath: /usr/local/sbin
              name: usr-local-sbin
            - mountPath: /lib/modules
              name: host-modules
              readOnly: true
            - mountPath: /var/run/openvswitch
              name: host-run-ovs
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /etc/openvswitch
              name: host-config-openvswitch
            - mountPath: /var/log/openvswitch
              name: host-log-ovs
            - mountPath: /var/log/ovn
              name: host-log-ovn
            - mountPath: /etc/localtime
              name: localtime
              readOnly: true
            - mountPath: /var/run/tls
              name: fabric-tls
            - mountPath: /var/run/containerd
              name: cruntime
              readOnly: true
          readinessProbe:
            exec:
              command:
                - bash
                - /fabric/ovs-healthcheck.sh
            initialDelaySeconds: 10
            periodSeconds: 5
            timeoutSeconds: 45
          livenessProbe:
            exec:
              command:
                - bash
                - /fabric/ovs-healthcheck.sh
            initialDelaySeconds: 60
            periodSeconds: 5
            failureThreshold: 5
            timeoutSeconds: 45
          resources:
            requests:
              cpu: 200m
              memory: 200Mi
            limits:
              cpu: "2"
              memory: 1000Mi
              ephemeral-storage: 1Gi
      nodeSelector:
        kubernetes.io/os: "linux"
      volumes:
        - name: usr-local-sbin
          emptyDir: {}
        - name: host-modules
          hostPath:
            path: /lib/modules
        - name: host-run-ovs
          hostPath:
            path: /run/openvswitch
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
        - name: host-config-openvswitch
          hostPath:
            path: /etc/origin/openvswitch
        - name: host-log-ovs
          hostPath:
            path: $LOG_DIR/openvswitch
        - name: host-log-ovn
          hostPath:
            path: $LOG_DIR/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - hostPath:
            path: /var/run/containerd
          name: cruntime
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls
EOF

kubectl apply -f ovs-ovn-ds.yaml

if $HYBRID_DPDK; then
cat <<EOF > ovs-ovn-dpdk-ds.yaml
kind: DaemonSet
apiVersion: apps/v1
metadata:
  name: ovs-ovn-dpdk
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      This daemon set launches the openvswitch daemon.
spec:
  selector:
    matchLabels:
      app: ovs-dpdk
  updateStrategy:
    type: OnDelete
  template:
    metadata:
      labels:
        app: ovs-dpdk
        component: network
        type: infra
    spec:
      tolerations:
      - operator: Exists
      priorityClassName: system-node-critical
      serviceAccountName: ovn-ovs
      automountServiceAccountToken: true
      hostNetwork: true
      hostPID: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: openvswitch
          image: "$REGISTRY/fabric:${DPDK_TAG}"
          imagePullPolicy: $IMAGE_PULL_POLICY
          command: ["/fabric/start-ovs-dpdk-v2.sh"]
          securityContext:
            runAsUser: 0
            privileged: true
          env:
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: HW_OFFLOAD
              value: "$HW_OFFLOAD"
            - name: TUNNEL_TYPE
              value: "$TUNNEL_TYPE"
            - name: DPDK_TUNNEL_IFACE
              value: "$DPDK_TUNNEL_IFACE"
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: OVN_DB_IPS
              value: "$addresses"
            - name: OVN_REMOTE_PROBE_INTERVAL
              value: "10000"
            - name: OVN_REMOTE_OPENFLOW_INTERVAL
              value: "180"
          volumeMounts:
            - mountPath: /opt/ovs-config
              name: host-config-ovs
            - name: shareddir
              mountPath: $KUBELET_DIR/pods
            - name: hugepage
              mountPath: /dev/hugepages
            - mountPath: /lib/modules
              name: host-modules
              readOnly: true
            - mountPath: /var/run/openvswitch
              name: host-run-ovs
              mountPropagation: HostToContainer
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /sys
              name: host-sys
            - mountPath: /etc/openvswitch
              name: host-config-openvswitch
            - mountPath: /etc/ovn
              name: host-config-ovn
            - mountPath: $LOG_DIR/openvswitch
              name: host-log-ovs
            - mountPath: $LOG_DIR/ovn
              name: host-log-ovn
            - mountPath: /etc/localtime
              name: localtime
              readOnly: true
            - mountPath: /var/run/tls
              name: fabric-tls
          readinessProbe:
            exec:
              command:
                - bash
                - /fabric/ovs-healthcheck.sh
            periodSeconds: 5
            timeoutSeconds: 45
          livenessProbe:
            exec:
              command:
                - bash
                - /fabric/ovs-healthcheck.sh
            initialDelaySeconds: 60
            periodSeconds: 5
            failureThreshold: 5
            timeoutSeconds: 45
          resources:
            requests:
              cpu: 200m
              hugepages-2Mi: 1Gi
              memory: 200Mi
            limits:
              cpu: 1000m
              hugepages-2Mi: 1Gi
              memory: 800Mi
              ephemeral-storage: 1Gi
      nodeSelector:
        kubernetes.io/os: "linux"
        fabric.cloudyfolks.io/ovs_dp_type: "userspace"
      volumes:
        - name: host-config-ovs
          hostPath:
            path: /opt/ovs-config
            type: DirectoryOrCreate
        - name: shareddir
          hostPath:
            path: $KUBELET_DIR/pods
            type: ''
        - name: hugepage
          emptyDir:
            medium: HugePages
        - name: host-modules
          hostPath:
            path: /lib/modules
        - name: host-run-ovs
          hostPath:
            path: /run/openvswitch
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
        - name: host-sys
          hostPath:
            path: /sys
        - name: host-config-openvswitch
          hostPath:
            path: /etc/origin/openvswitch
        - name: host-config-ovn
          hostPath:
            path: /etc/origin/ovn
        - name: host-log-ovs
          hostPath:
            path: $LOG_DIR/openvswitch
        - name: host-log-ovn
          hostPath:
            path: $LOG_DIR/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls
EOF
kubectl apply -f ovs-ovn-dpdk-ds.yaml
fi
kubectl rollout status deployment/ovn-central -n kube-system --timeout 300s
kubectl rollout status daemonset/ovs-ovn -n kube-system --timeout 120s
echo "-------------------------------"
echo ""

echo "[Step 3/6] Install fabric"

cat <<EOF > fabric.yaml
---
kind: Deployment
apiVersion: apps/v1
metadata:
  name: fabric-controller
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      fabric controller
spec:
  replicas: $count
  selector:
    matchLabels:
      app: fabric-controller
  strategy:
    rollingUpdate:
      maxSurge: 0%
      maxUnavailable: 100%
    type: RollingUpdate
  template:
    metadata:
      labels:
        app: fabric-controller
        component: network
        type: infra
    spec:
      tolerations:
        - effect: NoSchedule
          operator: Exists
        - key: CriticalAddonsOnly
          operator: Exists
      affinity:
        nodeAffinity:
          preferredDuringSchedulingIgnoredDuringExecution:
          - preference:
              matchExpressions:
              - key: "fabric.cloudyfolks.io/ic-gw"
                operator: NotIn
                values:
                - "true"
            weight: 100
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels:
                  app: fabric-controller
              topologyKey: kubernetes.io/hostname
      priorityClassName: system-cluster-critical
      serviceAccountName: ovn
      automountServiceAccountToken: true
      hostNetwork: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      initContainers:
        - name: hostpath-init
          image: "$REGISTRY/fabric:$VERSION"
          command:
            - sh
            - -c
            - "chown -R nobody: /var/log/fabric"
          securityContext:
            allowPrivilegeEscalation: true
            capabilities:
              drop:
                - ALL
            privileged: true
            runAsUser: 0
          volumeMounts:
            - name: fabric-log
              mountPath: /var/log/fabric
      containers:
        - name: fabric-controller
          image: "$REGISTRY/fabric:$VERSION"
          imagePullPolicy: $IMAGE_PULL_POLICY
          args:
          - /fabric/start-controller.sh
          - --leader-elect-lease-duration=$LEADER_ELECT_LEASE_DURATION
          - --leader-elect-renew-deadline=$LEADER_ELECT_RENEW_DEADLINE
          - --leader-elect-retry-period=$LEADER_ELECT_RETRY_PERIOD
          - --default-cidr=$POD_CIDR
          - --default-gateway=$POD_GATEWAY
          - --default-gateway-check=$CHECK_GATEWAY
          - --default-logical-gateway=$LOGICAL_GATEWAY
          - --default-u2o-interconnection=$U2O_INTERCONNECTION
          - --default-exclude-ips=$EXCLUDE_IPS
          - --node-switch-cidr=$JOIN_CIDR
          - --service-cluster-ip-range=$SVC_CIDR
          - --network-type=$NETWORK_TYPE
          - --default-interface-name=$VLAN_INTERFACE_NAME
          - --default-exchange-link-name=$EXCHANGE_LINK_NAME
          - --default-vlan-id=$VLAN_ID
          - --ls-dnat-mod-dl-dst=$LS_DNAT_MOD_DL_DST
          - --ls-ct-skip-dst-lport-ips=$LS_CT_SKIP_DST_LPORT_IPS
          - --pod-nic-type=$POD_NIC_TYPE
          - --enable-lb=$ENABLE_LB
          - --enable-ovn-lb-prefer-local=$ENABLE_OVN_LB_PREFER_LOCAL
          - --enable-np=$ENABLE_NP
          - --np-enforcement=$NP_ENFORCEMENT
          - --logtostderr=false
          - --alsologtostderr=true
          - --gc-interval=$GC_INTERVAL
          - --inspect-interval=$INSPECT_INTERVAL
          - --log_file=/var/log/fabric/fabric-controller.log
          - --log_file_max_size=200
          - --enable-ovn-lb-svc=$ENABLE_OVN_LB_SVC
          - --keep-vm-ip=$ENABLE_KEEP_VM_IP
          - --enable-metrics=$ENABLE_METRICS
          - --node-local-dns-ip=$NODE_LOCAL_DNS_IP
          - --skip-conntrack-dst-cidrs=$SKIP_CONNTRACK_DST_CIDRS
          - --enable-ovn-ipsec=$ENABLE_OVN_IPSEC
          - --cert-manager-ipsec-cert=$CERT_MANAGER_IPSEC_CERT
          - --secure-serving=${SECURE_SERVING}
          - --enable-anp=$ENABLE_ANP
          - --ovsdb-con-timeout=$OVSDB_CON_TIMEOUT
          - --ovsdb-inactivity-timeout=$OVSDB_INACTIVITY_TIMEOUT
          - --enable-live-migration-optimize=$ENABLE_LIVE_MIGRATION_OPTIMIZE
          securityContext:
            runAsUser: ${RUN_AS_USER}
            privileged: false
            capabilities:
              add:
                - NET_BIND_SERVICE
                - NET_RAW
          env:
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: KUBE_OVN_TLS_ROTATION_INTERVAL
              value: "$KUBE_OVN_TLS_ROTATION_INTERVAL"
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: OVN_DB_IPS
              value: "$addresses"
            - name: POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: POD_IPS
              valueFrom:
                fieldRef:
                  fieldPath: status.podIPs
            - name: ENABLE_BIND_LOCAL_IP
              value: "$ENABLE_BIND_LOCAL_IP"
          volumeMounts:
            - mountPath: /etc/localtime
              name: localtime
              readOnly: true
            - mountPath: /var/log/fabric
              name: fabric-log
            # ovn-ic log directory
            - mountPath: /var/log/ovn
              name: ovn-log
            - mountPath: /var/run/tls
              name: fabric-tls
          readinessProbe:
            httpGet:
              port: 10660
              path: /readyz
              scheme: ${PROBE_HTTP_SCHEME}
            periodSeconds: 3
            timeoutSeconds: 5
          livenessProbe:
            httpGet:
              port: 10660
              path: /livez
              scheme: ${PROBE_HTTP_SCHEME}
            initialDelaySeconds: 300
            periodSeconds: 7
            failureThreshold: 5
            timeoutSeconds: 5
          resources:
            requests:
              cpu: 200m
              memory: 200Mi
            limits:
              cpu: 1000m
              memory: 1Gi
              ephemeral-storage: 1Gi
      nodeSelector:
        kubernetes.io/os: "linux"
        fabric/role: master
      volumes:
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: fabric-log
          hostPath:
            path: $LOG_DIR/fabric
        - name: ovn-log
          hostPath:
            path: $LOG_DIR/ovn
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls

---
kind: DaemonSet
apiVersion: apps/v1
metadata:
  name: fabric-cni
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      This daemon set launches the fabric cni daemon.
spec:
  selector:
    matchLabels:
      app: fabric-cni
  template:
    metadata:
      labels:
        app: fabric-cni
        component: network
        type: infra
    spec:
      tolerations:
        - effect: NoSchedule
          operator: Exists
        - effect: NoExecute
          operator: Exists
        - key: CriticalAddonsOnly
          operator: Exists
      priorityClassName: system-node-critical
      serviceAccountName: fabric-cni
      automountServiceAccountToken: true
      hostNetwork: true
      hostPID: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      initContainers:
      - name: hostpath-init
        image: "$REGISTRY/fabric:$VERSION"
        command:
          - sh
          - -xec
          - |
            chmod +t /usr/local/sbin
            iptables -V
        securityContext:
          allowPrivilegeEscalation: true
          capabilities:
            drop:
              - ALL
          privileged: true
          runAsUser: 0
        volumeMounts:
          - name: usr-local-sbin
            mountPath: /usr/local/sbin
          - mountPath: /run/xtables.lock
            name: xtables-lock
            readOnly: false
          - mountPath: /var/run/netns
            name: host-ns
            readOnly: false
          - name: fabric-log
            mountPath: /var/log/fabric
      - name: install-cni
        image: "$REGISTRY/fabric:$VERSION"
        imagePullPolicy: $IMAGE_PULL_POLICY
        command:
          - /fabric/install-cni.sh
          - --cni-conf-name=${CNI_CONFIG_PRIORITY}-fabric.conflist
        env:
          - name: POD_IPS
            valueFrom:
              fieldRef:
                fieldPath: status.podIPs
        securityContext:
          runAsUser: 0
          privileged: true
        volumeMounts:
          - mountPath: /opt/cni/bin
            name: cni-bin
          - mountPath: /etc/cni/net.d
            name: cni-conf
          - mountPath: /usr/local/bin
            name: local-bin
      containers:
      - name: cni-server
        image: "$REGISTRY/fabric:$VERSION"
        imagePullPolicy: $IMAGE_PULL_POLICY
        command:
          - bash
          - /fabric/start-cniserver.sh
        args:
          - --enable-mirror=$ENABLE_MIRROR
          - --enable-arp-detect-ip-conflict=$ENABLE_ARP_DETECT_IP_CONFLICT
          - --encap-checksum=true
          - --service-cluster-ip-range=$SVC_CIDR
          - --iface=${IFACE}
          - --dpdk-tunnel-iface=${DPDK_TUNNEL_IFACE}
          - --network-type=$TUNNEL_TYPE
          - --default-interface-name=$VLAN_INTERFACE_NAME
          - --logtostderr=false
          - --alsologtostderr=true
          - --log_file=/var/log/fabric/fabric-cni.log
          - --log_file_max_size=200
          - --enable-metrics=$ENABLE_METRICS
          - --kubelet-dir=$KUBELET_DIR
          - --enable-tproxy=$ENABLE_TPROXY
          - --ovs-vsctl-concurrency=$OVS_VSCTL_CONCURRENCY
          - --secure-serving=${SECURE_SERVING}
          - --enable-ovn-ipsec=$ENABLE_OVN_IPSEC
          - --cert-manager-ipsec-cert=$CERT_MANAGER_IPSEC_CERT
          - --ovn-ipsec-cert-duration=$IPSEC_CERT_DURATION
          - --cert-manager-issuer-name=$CERT_MANAGER_ISSUER_NAME
          - --host-tunnel-src=$HOST_TUNNEL_SRC
        securityContext:
          runAsUser: 0
          privileged: false
          capabilities:
            add:
              - NET_ADMIN
              - NET_BIND_SERVICE
              - NET_RAW
              - SYS_ADMIN
              - SYS_NICE
              - SYS_PTRACE
        env:
          - name: ENABLE_SSL
            value: "$ENABLE_SSL"
          - name: POD_IP
            valueFrom:
              fieldRef:
                fieldPath: status.podIP
          - name: NODE_NAME
            valueFrom:
              fieldRef:
                fieldPath: spec.nodeName
          - name: POD_IPS
            valueFrom:
              fieldRef:
                fieldPath: status.podIPs
          - name: POD_NAME
            valueFrom:
              fieldRef:
                fieldPath: metadata.name
          - name: POD_NAMESPACE
            valueFrom:
              fieldRef:
                fieldPath: metadata.namespace
          - name: ENABLE_BIND_LOCAL_IP
            value: "$ENABLE_BIND_LOCAL_IP"
          - name: DBUS_SYSTEM_BUS_ADDRESS
            value: "unix:path=/host/var/run/dbus/system_bus_socket"
        volumeMounts:
          - name: usr-local-sbin
            mountPath: /usr/local/sbin
          - name: host-modules
            mountPath: /lib/modules
            readOnly: true
          - mountPath: /run/xtables.lock
            name: xtables-lock
            readOnly: false
          - name: shared-dir
            mountPath: $KUBELET_DIR/pods
          - mountPath: /etc/openvswitch
            name: systemid
            readOnly: true
          - mountPath: /etc/ovs_ipsec_keys
            name: ovs-ipsec-keys
          - mountPath: /run/openvswitch
            name: host-run-ovs
            mountPropagation: HostToContainer
          - mountPath: /run/ovn
            name: host-run-ovn
          - mountPath: /host/var/run/dbus
            name: host-dbus
            mountPropagation: HostToContainer
          - mountPath: /var/run/netns
            name: host-ns
            mountPropagation: HostToContainer
          - mountPath: /var/log/fabric
            name: fabric-log
          - mountPath: /var/log/openvswitch
            name: host-log-ovs
          - mountPath: /var/log/ovn
            name: host-log-ovn
          - mountPath: /etc/localtime
            name: localtime
            readOnly: true
        livenessProbe:
          failureThreshold: 3
          initialDelaySeconds: 30
          periodSeconds: 7
          successThreshold: 1
          httpGet:
            port: 10665
            path: /livez
            scheme: ${PROBE_HTTP_SCHEME}
          timeoutSeconds: 5
        readinessProbe:
          failureThreshold: 3
          periodSeconds: 7
          successThreshold: 1
          httpGet:
            port: 10665
            path: /readyz
            scheme: ${PROBE_HTTP_SCHEME}
          timeoutSeconds: 5
        resources:
          requests:
            cpu: 100m
            memory: 100Mi
          limits:
            cpu: 1000m
            memory: 1Gi
            ephemeral-storage: 1Gi
      nodeSelector:
        kubernetes.io/os: "linux"
      volumes:
        - name: usr-local-sbin
          emptyDir: {}
        - name: host-modules
          hostPath:
            path: /lib/modules
        - name: xtables-lock
          hostPath:
            path: /run/xtables.lock
            type: FileOrCreate
        - name: shared-dir
          hostPath:
            path: $KUBELET_DIR/pods
        - name: systemid
          hostPath:
            path: /etc/origin/openvswitch
        - name: ovs-ipsec-keys
          hostPath:
            path: /etc/origin/ovs_ipsec_keys
        - name: host-run-ovs
          hostPath:
            path: /run/openvswitch
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
        - name: cni-conf
          hostPath:
            path: $CNI_CONF_DIR
        - name: cni-bin
          hostPath:
            path: $CNI_BIN_DIR
        - name: host-ns
          hostPath:
            path: /var/run/netns
        - name: host-dbus
          hostPath:
            path: /var/run/dbus
        - name: host-log-ovs
          hostPath:
            path: $LOG_DIR/openvswitch
        - name: fabric-log
          hostPath:
            path: $LOG_DIR/fabric
        - name: host-log-ovn
          hostPath:
            path: $LOG_DIR/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: local-bin
          hostPath:
            path: /usr/local/bin

---
kind: Deployment
apiVersion: apps/v1
metadata:
  name: fabric-monitor
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      Metrics for OVN components: northd, nb and sb.
spec:
  replicas: 1
  strategy:
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 1
    type: RollingUpdate
  selector:
    matchLabels:
      app: fabric-monitor
  template:
    metadata:
      labels:
        app: fabric-monitor
        component: network
        type: infra
    spec:
      tolerations:
        - effect: NoSchedule
          operator: Exists
        - key: CriticalAddonsOnly
          operator: Exists
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels:
                  app: fabric-monitor
              topologyKey: kubernetes.io/hostname
      priorityClassName: system-cluster-critical
      serviceAccountName: fabric-app
      automountServiceAccountToken: true
      hostNetwork: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      initContainers:
        - name: hostpath-init
          image: "$REGISTRY/fabric:$VERSION"
          command:
            - sh
            - -c
            - "chown -R nobody: /var/log/fabric"
          securityContext:
            allowPrivilegeEscalation: true
            capabilities:
              drop:
                - ALL
            privileged: true
            runAsUser: 0
          volumeMounts:
            - name: fabric-log
              mountPath: /var/log/fabric
      containers:
        - name: fabric-monitor
          image: "$REGISTRY/fabric:$VERSION"
          imagePullPolicy: $IMAGE_PULL_POLICY
          command: ["/fabric/start-ovn-monitor.sh"]
          args:
          - --secure-serving=${SECURE_SERVING}
          - --log_file=/var/log/fabric/fabric-monitor.log
          - --logtostderr=false
          - --alsologtostderr=true
          - --log_file_max_size=200
          - --enable-metrics=$ENABLE_METRICS
          securityContext:
            runAsUser: ${RUN_AS_USER}
            privileged: false
            capabilities:
              add:
                - NET_BIND_SERVICE
          env:
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: POD_IPS
              valueFrom:
                fieldRef:
                  fieldPath: status.podIPs
            - name: ENABLE_BIND_LOCAL_IP
              value: "$ENABLE_BIND_LOCAL_IP"
          resources:
            requests:
              cpu: 200m
              memory: 200Mi
            limits:
              cpu: 200m
              memory: 200Mi
              ephemeral-storage: 1Gi
          volumeMounts:
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /etc/ovn
              name: host-config-ovn
            - mountPath: /var/log/ovn
              name: host-log-ovn
              readOnly: true
            - mountPath: /etc/localtime
              name: localtime
              readOnly: true
            - mountPath: /var/run/tls
              name: fabric-tls
            - mountPath: /var/log/fabric
              name: fabric-log
          livenessProbe:
            failureThreshold: 3
            initialDelaySeconds: 30
            periodSeconds: 7
            successThreshold: 1
            httpGet:
              port: 10661
              path: /livez
              scheme: ${PROBE_HTTP_SCHEME}
            timeoutSeconds: 5
          readinessProbe:
            failureThreshold: 3
            initialDelaySeconds: 30
            periodSeconds: 7
            successThreshold: 1
            httpGet:
              port: 10661
              path: /readyz
              scheme: ${PROBE_HTTP_SCHEME}
            timeoutSeconds: 5
      nodeSelector:
        kubernetes.io/os: "linux"
        fabric/role: "master"
      volumes:
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
        - name: host-config-ovn
          hostPath:
            path: /etc/origin/ovn
        - name: host-log-ovn
          hostPath:
            path: $LOG_DIR/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls
        - name: fabric-log
          hostPath:
            path: $LOG_DIR/fabric
---
kind: Service
apiVersion: v1
metadata:
  name: fabric-monitor
  namespace: kube-system
  labels:
    app: fabric-monitor
spec:
  ports:
    - name: metrics
      port: 10661
  type: ClusterIP
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: fabric-monitor
  sessionAffinity: None
---
kind: Service
apiVersion: v1
metadata:
  name: fabric-controller
  namespace: kube-system
  labels:
    app: fabric-controller
spec:
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: fabric-controller
  ports:
    - port: 10660
      name: metrics
---
kind: Service
apiVersion: v1
metadata:
  name: fabric-cni
  namespace: kube-system
  labels:
    app: fabric-cni
spec:
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: fabric-cni
  ports:
    - port: 10665
      name: metrics
EOF

kubectl apply -f fabric.yaml
kubectl rollout status deployment/fabric-controller -n kube-system --timeout 300s
kubectl rollout status daemonset/fabric-cni -n kube-system --timeout 300s

if $ENABLE_IC; then

cat <<EOF > ovn-ic-controller.yaml
kind: Deployment
apiVersion: apps/v1
metadata:
  name: ovn-ic-controller
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      OVN IC Controller
spec:
  replicas: 1
  strategy:
    rollingUpdate:
      maxSurge: 0
      maxUnavailable: 1
    type: RollingUpdate
  selector:
    matchLabels:
      app: ovn-ic-controller
  template:
    metadata:
      labels:
        app: ovn-ic-controller
        component: network
        type: infra
    spec:
      tolerations:
        - effect: NoSchedule
          operator: Exists
        - effect: NoExecute
          operator: Exists
        - key: CriticalAddonsOnly
          operator: Exists
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels:
                  app: ovn-ic-controller
              topologyKey: kubernetes.io/hostname
      priorityClassName: system-cluster-critical
      serviceAccountName: ovn
      automountServiceAccountToken: true
      hostNetwork: true
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: ovn-ic-controller
          image: "$REGISTRY/fabric:$VERSION"
          imagePullPolicy: $IMAGE_PULL_POLICY
          command: ["/fabric/start-ic-controller.sh"]
          args:
          - --log_file=/var/log/fabric/fabric-ic-controller.log
          - --log_file_max_size=200
          - --logtostderr=false
          - --alsologtostderr=true
          securityContext:
            runAsUser: ${RUN_AS_USER}
            privileged: false
            capabilities:
              add:
                - NET_BIND_SERVICE
                - SYS_NICE
          env:
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: OVN_DB_IPS
              value: "$addresses"
          resources:
            requests:
              cpu: 300m
              memory: 200Mi
            limits:
              cpu: 3
              memory: 1Gi
              ephemeral-storage: 1Gi
          volumeMounts:
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /var/log/ovn
              name: host-log-ovn
            - mountPath: /etc/localtime
              name: localtime
            - mountPath: /var/run/tls
              name: fabric-tls
            - mountPath: /var/log/fabric
              name: fabric-log
      nodeSelector:
        kubernetes.io/os: "linux"
        fabric/role: "master"
      volumes:
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
        - name: host-log-ovn
          hostPath:
            path: /var/log/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: fabric-log
          hostPath:
            path: /var/log/fabric
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls
EOF
kubectl apply -f ovn-ic-controller.yaml
kubectl rollout status deployment/ovn-ic-controller -n kube-system --timeout 60s
fi

echo "-------------------------------"
echo ""

echo "Check to delete multus pods to reload CNI config"
nad_count=$(
  kubectl get network-attachment-definitions.k8s.cni.cncf.io -A --no-headers 2>/dev/null \
    | wc -l || true
)
nad_count=${nad_count:-0}
if [[ "$nad_count" -gt 0 ]]; then
  echo "Detected $nad_count NetworkAttachmentDefinition(s), restarting Multus pods..."
  kubectl delete pod -n kube-system -l app=multus || true
  kubectl wait --for=condition=Ready pod -n kube-system -l app=multus --timeout=60s
fi

if [ "$DEL_NON_HOST_NET_POD" = "true" ]; then
  echo "[Step 4/6] Delete pod that not in host network mode"
  for ns in $(kubectl get ns --no-headers -o custom-columns=NAME:.metadata.name); do
    for pod in $(kubectl get pod --no-headers -n "$ns" --field-selector spec.restartPolicy=Always -o custom-columns=NAME:.metadata.name,HOST:spec.hostNetwork | awk '{if ($2!="true") print $1}'); do
      kubectl delete pod "$pod" -n "$ns" --ignore-not-found --wait=false
    done
  done
fi

kubectl rollout status deployment/coredns -n kube-system --timeout 300s
while true; do
  pods=(`kubectl get pod -n kube-system -l app=fabric-pinger --template '{{range .items}}{{if .metadata.deletionTimestamp}}{{.metadata.name}}{{"\n"}}{{end}}{{end}}'`)
  if [ ${#pods[@]} -eq 0 ]; then
    break
  fi
  echo "Waiting for ${pods[@]} to be deleted..."
  sleep 1
done

echo "Install fabric-pinger"
cat <<EOF > fabric-pinger.yaml
---
kind: Service
apiVersion: v1
metadata:
  name: fabric-pinger
  namespace: kube-system
  labels:
    app: fabric-pinger
spec:
  ${SVC_YAML_IPFAMILYPOLICY}
  selector:
    app: fabric-pinger
  ports:
    - port: 8080
      name: metrics

---
kind: DaemonSet
apiVersion: apps/v1
metadata:
  name: fabric-pinger
  namespace: kube-system
  annotations:
    kubernetes.io/description: |
      This daemon set launches the pinger daemon.
spec:
  selector:
    matchLabels:
      app: fabric-pinger
  updateStrategy:
    type: RollingUpdate
  template:
    metadata:
      labels:
        app: fabric-pinger
        component: network
        type: infra
    spec:
      priorityClassName: system-node-critical
      serviceAccountName: fabric-app
      automountServiceAccountToken: true
      hostPID: false
      securityContext:
        seccompProfile:
          type: RuntimeDefault
      initContainers:
        - name: hostpath-init
          image: "$REGISTRY/fabric:$VERSION"
          command:
            - sh
            - -c
            - "chown -R nobody: /var/log/fabric"
          securityContext:
            allowPrivilegeEscalation: true
            capabilities:
              drop:
                - ALL
            privileged: true
            runAsUser: 0
          volumeMounts:
            - name: fabric-log
              mountPath: /var/log/fabric
      containers:
        - name: pinger
          image: "$REGISTRY/fabric:$VERSION"
          command:
          - /fabric/fabric-pinger
          args:
          - --external-address=$PINGER_EXTERNAL_ADDRESS
          - --external-dns=$PINGER_EXTERNAL_DOMAIN
          - --logtostderr=false
          - --alsologtostderr=true
          - --log_file=/var/log/fabric/fabric-pinger.log
          - --log_file_max_size=200
          - --enable-metrics=$ENABLE_METRICS
          imagePullPolicy: $IMAGE_PULL_POLICY
          securityContext:
            runAsUser: ${RUN_AS_USER}
            privileged: false
            capabilities:
              add:
                - NET_BIND_SERVICE
                - NET_RAW
          env:
            - name: ENABLE_SSL
              value: "$ENABLE_SSL"
            - name: POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: HOST_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.hostIP
            - name: POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
          volumeMounts:
            - mountPath: /var/run/openvswitch
              name: host-run-ovs
            - mountPath: /var/run/ovn
              name: host-run-ovn
            - mountPath: /etc/openvswitch
              name: host-config-openvswitch
            - mountPath: /var/log/openvswitch
              name: host-log-ovs
              readOnly: true
            - mountPath: /var/log/ovn
              name: host-log-ovn
              readOnly: true
            - mountPath: /var/log/fabric
              name: fabric-log
            - mountPath: /etc/localtime
              name: localtime
              readOnly: true
            - mountPath: /var/run/tls
              name: fabric-tls
          resources:
            requests:
              cpu: 100m
              memory: 100Mi
            limits:
              cpu: 200m
              memory: 400Mi
              ephemeral-storage: 1Gi
          livenessProbe:
            httpGet:
              path: /metrics
              port: 8080
            initialDelaySeconds: 15
            periodSeconds: 20
          readinessProbe:
            httpGet:
              path: /metrics
              port: 8080
            initialDelaySeconds: 5
            periodSeconds: 10
      nodeSelector:
        kubernetes.io/os: "linux"
      volumes:
        - name: host-run-ovs
          hostPath:
            path: /run/openvswitch
        - name: host-run-ovn
          hostPath:
            path: /run/ovn
        - name: host-config-openvswitch
          hostPath:
            path: /etc/origin/openvswitch
        - name: host-log-ovs
          hostPath:
            path: $LOG_DIR/openvswitch
        - name: fabric-log
          hostPath:
            path: $LOG_DIR/fabric
        - name: host-log-ovn
          hostPath:
            path: $LOG_DIR/ovn
        - name: localtime
          hostPath:
            path: /etc/localtime
        - name: fabric-tls
          secret:
            optional: true
            secretName: fabric-tls
EOF

kubectl apply -f fabric-pinger.yaml
kubectl rollout status daemonset/fabric-pinger -n kube-system --timeout 120s
sleep 1
kubectl wait pod --for=condition=Ready -l app=fabric-pinger -n kube-system --timeout 120s
echo "-------------------------------"
echo ""

echo "[Step 5/6] Add kubectl plugin PATH"

if ! sh -c "echo \":$PATH:\" | grep -q \":/usr/local/bin:\""; then
  echo "Tips:Please join the /usr/local/bin to your PATH. Temporarily, we do it for this execution."
  export PATH=/usr/local/bin:$PATH
  echo "-------------------------------"
  echo ""
fi

echo "[Step 6/6] Run network diagnose"
KUBECTL_KO_DIR=${KUBECTL_KO_DIR:-/usr/local/bin}
kubectl cp kube-system/"$(kubectl -n kube-system get pods -o wide | grep cni | awk '{print $1}' | awk 'NR==1{print}')":/fabric/kubectl-ko "$KUBECTL_KO_DIR/kubectl-ko"
chmod +x "$KUBECTL_KO_DIR/kubectl-ko"
# show pod status in kube-system namespace before diagnose
kubectl get pod -n kube-system -o wide
kubectl ko diagnose all

echo "-------------------------------"
echo "
                    ,,,,
                    ,::,
                   ,,::,,,,
            ,,,,,::::::::::::,,,,,
         ,,,::::::::::::::::::::::,,,
       ,,::::::::::::::::::::::::::::,,
     ,,::::::::::::::::::::::::::::::::,,
    ,::::::::::::::::::::::::::::::::::::,
   ,:::::::::::::,,   ,,:::::,,,::::::::::,
 ,,:::::::::::::,       ,::,     ,:::::::::,
 ,:::::::::::::,   :x,  ,::  :,   ,:::::::::,
,:::::::::::::::,  ,,,  ,::, ,,  ,::::::::::,
,:::::::::::::::::,,,,,,:::::,,,,::::::::::::,    ,:,   ,:,            ,xx,                            ,:::::,   ,:,     ,:: :::,    ,x
,::::::::::::::::::::::::::::::::::::::::::::,    :x: ,:xx:        ,   :xx,                          :xxxxxxxxx, :xx,   ,xx:,xxxx,   :x
,::::::::::::::::::::::::::::::::::::::::::::,    :xxxxx:,  ,xx,  :x:  :xxx:x::,  ::xxxx:           :xx:,  ,:xxx  :xx, ,xx: ,xxxxx:, :x
,::::::::::::::::::::::::::::::::::::::::::::,    :xxxxx,   :xx,  :x:  :xxx,,:xx,:xx:,:xx, ,,,,,,,,,xxx,    ,xx:   :xx:xx:  ,xxx,:xx::x
,::::::,,::::::::,,::::::::,,:::::::,,,::::::,    :x:,xxx:  ,xx,  :xx  :xx:  ,xx,xxxxxx:, ,xxxxxxx:,xxx:,  ,xxx,    :xxx:   ,xxx, :xxxx
,::::,    ,::::,   ,:::::,   ,,::::,    ,::::,    :x:  ,:xx,,:xx::xxxx,,xxx::xx: :xx::::x: ,,,,,,   ,xxxxxxxxx,     ,xx:    ,xxx,  :xxx
,::::,    ,::::,    ,::::,    ,::::,    ,::::,    ,:,    ,:,  ,,::,,:,  ,::::,,   ,:::::,            ,,:::::,        ,,      :x:    ,::
,::::,    ,::::,    ,::::,    ,::::,    ,::::,
 ,,,,,    ,::::,    ,::::,    ,::::,    ,:::,             ,,,,,,,,,,,,,
          ,::::,    ,::::,    ,::::,    ,:::,        ,,,:::::::::::::::,
          ,::::,    ,::::,    ,::::,    ,::::,  ,,,,:::::::::,,,,,,,:::,
          ,::::,    ,::::,    ,::::,     ,::::::::::::,,,,,
           ,,,,     ,::::,     ,,,,       ,,,::::,,,,
                    ,::::,
                    ,,::,
"
echo "Thank you for choosing fabric!
Read the documentation at https://github.com/cloudyfolks-io/fabric
If you have any question, please file an issue https://github.com/cloudyfolks-io/fabric/issues/new/choose"
