#!/usr/bin/env bash
# Upgrade Fabric on a kind cluster under traffic and report the outages.
#
#   hack/upgrade-test.sh [options]
#     --name NAME          cluster upg-NAME (default: test)
#     --from-ref REF       git ref or directory of the chart to install (default: v1.2.9)
#     --from-image IMAGE   local or pullable image to install (default: the released v1.2.9)
#     --to-ref REF         chart of the upgrade (default: from-ref)
#     --to-image IMAGE     image of the upgrade (default: from-image)
#     --upgrade FILE       file which defines upgrade(), or a name in hack/upgrade-test/
#                          (helm, nodes-first, restart, retry, rollback; default: helm)
#     --out DIR            logs and report.md (default: ./upgrade-test-out)
#     --keep               leave the cluster and the containers
#
# HELM_ARGS="..." is added to the install and to every upgrade, MASTERS=1 labels
# only the first node as a master. The report fails on an outage above MAX_GAP
# (3 s) and on a change which a node sees after more than MAX_CHANGE (15 s).
# NODE_PAUSE=SECONDS holds the ovs-ovn rollout that long after each node, to
# stand for a region with many nodes.
#
# upgrade() runs under traffic. It marks its phases with "step NAME" and uses
# "helm_upgrade REF IMAGE [helm arguments]", so a rollback or another order of
# the components is another file.
#
# Needs a Linux host with Docker, kind, kubectl, helm, jq and python3. It uses
# only its own kubeconfig, below the output directory.
set -Eeuo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
LIB=$ROOT/hack/upgrade-test
NAME=test
FROM_REF=v1.2.9
FROM_IMAGE=ghcr.io/cloudyfolks-io/fabric:v1.2.9
TO_REF=""
TO_IMAGE=""
UPGRADE=helm
OUT=$PWD/upgrade-test-out
KEEP=false
NODE_IMAGE=${NODE_IMAGE:-kindest/node:v1.36.1}
BASELINE=${BASELINE:-60}
SETTLE=${SETTLE:-60}
CHANGE_TIMEOUT=${CHANGE_TIMEOUT:-600}
MASTERS=${MASTERS:-3}
read -ra HELM_EXTRA <<<"${HELM_ARGS:-}"
export PROBE_INTERVAL=${PROBE_INTERVAL:-0.2}

while [ $# -gt 0 ]; do
    case $1 in
    --name) NAME=$2 ;;
    --from-ref) FROM_REF=$2 ;;
    --from-image) FROM_IMAGE=$2 ;;
    --to-ref) TO_REF=$2 ;;
    --to-image) TO_IMAGE=$2 ;;
    --upgrade) UPGRADE=$2 ;;
    --out) OUT=$2 ;;
    --keep)
        KEEP=true
        shift
        continue
        ;;
    *)
        echo "unknown option $1" >&2
        exit 2
        ;;
    esac
    shift 2
done
TO_REF=${TO_REF:-$FROM_REF}
TO_IMAGE=${TO_IMAGE:-$FROM_IMAGE}
[ -f "$UPGRADE" ] || UPGRADE=$LIB/$UPGRADE.sh
# shellcheck source=hack/upgrade-test/helm.sh
source "$UPGRADE"

CLUSTER=upg-$NAME
NODES=("$CLUSTER-control-plane" "$CLUSTER-worker" "$CLUSTER-worker2")
OUTSIDE=$CLUSTER-out
EXT_NET=$CLUSTER-ext
NS=upg

rm -rf "$OUT"
mkdir -p "$OUT/probes" "$OUT/conf" "$OUT/nodes"
OUT=$(cd "$OUT" && pwd)
export KUBECONFIG=$OUT/kubeconfig
: >"$OUT/steps.log"
: >"$OUT/events.log"
: >"$OUT/failures.txt"
cat >"$OUT/args.txt" <<EOF
from $FROM_REF $FROM_IMAGE
to $TO_REF $TO_IMAGE
upgrade $(basename "$UPGRADE")${NODE_PAUSE:+, node pause $NODE_PAUSE s}, $MASTERS masters${HELM_ARGS:+, $HELM_ARGS}
EOF

now() { date +%s.%3N; }
step() {
    echo "$(now) $*" >>"$OUT/steps.log"
    echo "$(date +%T) == $*"
}
fail() {
    echo "$*" >>"$OUT/failures.txt"
    echo "FAIL: $*" >&2
}
k() { kubectl -n "$NS" "$@"; }

cleanup() {
    status=$?
    trap - EXIT ERR INT TERM
    set +e
    [ $status -eq 0 ] || echo "exit status $status"
    jobs -p | xargs -r kill 2>/dev/null
    if [ "$KEEP" = false ]; then
        kind delete cluster --name "$CLUSTER"
        docker rm -f "$OUTSIDE" >/dev/null 2>&1
        docker network rm "$EXT_NET" >/dev/null 2>&1
    fi
    exit $status
}

image_parts() {
    local repo=${1%:*}
    REGISTRY=${repo%/*}
    REPOSITORY=${repo##*/}
    TAG=${1##*:}
}

declare -A LOADED LINES_AT

load_image() {
    [ -z "${LOADED[$1]:-}" ] || return 0
    LOADED[$1]=1
    docker image inspect "$1" >/dev/null 2>&1 || docker pull "$1"
    kind load docker-image --name "$CLUSTER" "$1" && return
    local node
    for node in "${NODES[@]}"; do
        docker save "$1" | docker exec -i "$node" ctr -n k8s.io images import -
    done
}

chart_dir() {
    if [ -d "$1" ]; then
        echo "$1"
        return
    fi
    local dir=$OUT/chart/${1//\//-}
    if [ ! -d "$dir" ]; then
        mkdir -p "$dir"
        git -C "$ROOT" archive "$1" charts/fabric | tar -x -C "$dir"
    fi
    echo "$dir/charts/fabric"
}

# A copy of the chart with another minReadySeconds of ovs-ovn. A patch of the
# live DaemonSet conflicts with the server-side apply of the upgrade.
paused_chart() {
    local dir=$OUT/paused-chart file
    rm -rf "$dir"
    cp -r "$1" "$dir"
    file=$dir/templates/ovs-ovn/ovs-ovn-daemonset.yaml
    awk -v seconds="$NODE_PAUSE" '/^  minReadySeconds:/ {next} {print} /^spec:/ {print "  minReadySeconds: " seconds; found++} END {exit found != 1}' \
        "$file" >"$file.new"
    mv "$file.new" "$file"
    echo "$dir"
}

helm_chart() {
    local verb=$1 ref=$2 image=$3 chart
    shift 3
    chart=$(chart_dir "$ref")
    if [ -n "${NODE_PAUSE:-}" ] && [ "$verb" = upgrade ]; then
        chart=$(paused_chart "$chart")
    fi
    image_parts "$image"
    helm "$verb" fabric "$chart" --wait --timeout 15m \
        --set "global.registry.address=$REGISTRY" \
        --set "global.images.fabric.repository=$REPOSITORY" \
        --set "global.images.fabric.tag=$TAG" \
        --set api.lockRecords=false "${HELM_EXTRA[@]}" "$@"
}

helm_upgrade() {
    step "helm-upgrade $1 $2"
    load_image "$2"
    helm_chart upgrade "$@" 2>&1 | tee -a "$OUT/helm.log"
}

wait_rollouts() {
    local object
    for object in deploy/ovn-central ds/ovs-ovn deploy/fabric-controller ds/fabric-cni deploy/fabric-monitor ds/fabric-pinger; do
        # "rollout status" knows no OnDelete
        if [ "$(kubectl -n kube-system get "$object" -o jsonpath='{.spec.updateStrategy.type}')" = OnDelete ]; then
            kubectl -n kube-system wait pod -l app=ovs --for=condition=Ready --timeout=900s || return
        else
            kubectl -n kube-system rollout status "$object" --timeout=900s || return
        fi
    done
}

create_cluster() {
    local node
    cat >"$OUT/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: ipvs
  podSubnet: 10.16.0.0/16
  serviceSubnet: 10.96.0.0/12
nodes:
EOF
    local i=0
    for node in control-plane worker worker; do
        printf '  - role: %s\n    image: %s\n' "$node" "$NODE_IMAGE" >>"$OUT/kind.yaml"
        [ $((i++)) -ge "$MASTERS" ] || printf '    labels:\n      fabric/role: master\n' >>"$OUT/kind.yaml"
    done
    kind create cluster --name "$CLUSTER" --config "$OUT/kind.yaml"
    for node in "${NODES[@]}"; do
        docker exec "$node" sed -i 's/LimitNOFILE=infinity/LimitNOFILE=4096/' /etc/systemd/system/containerd.service
        docker exec "$node" systemctl daemon-reload
        docker exec "$node" systemctl restart containerd
    done
    kubectl taint node --all node-role.kubernetes.io/control-plane- || true
}

create_outside() {
    local x node mac
    for x in $(seq 30 60); do
        docker network create --subnet "172.$x.0.0/24" --ip-range "172.$x.0.0/26" --gateway "172.$x.0.1" "$EXT_NET" >/dev/null 2>&1 && break
    done
    EXT_PREFIX=$(docker network inspect "$EXT_NET" | jq -r '.[0].IPAM.Config[0].Subnet' | cut -d. -f1-3)
    for node in "${NODES[@]}"; do
        docker network connect "$EXT_NET" "$node"
    done
    mac=$(docker inspect "${NODES[0]}" | jq -r ".[0].NetworkSettings.Networks[\"$EXT_NET\"].MacAddress")
    EXT_IF=$(docker exec "${NODES[0]}" ip -j link | jq -r ".[] | select(.address == \"$mac\") | .ifname")

    docker run -d --name "$OUTSIDE" --network kind --cap-add NET_ADMIN --user 0 -v "$LIB/probe.py:/probe.py:ro" \
        --entrypoint python3 "$FROM_IMAGE" /probe.py serve outside >/dev/null
    docker network connect "$EXT_NET" "$OUTSIDE"
    OUT_KIND_IP=$(docker inspect "$OUTSIDE" | jq -r '.[0].NetworkSettings.Networks.kind.IPAddress')
    OUT_EXT_IP=$(docker inspect "$OUTSIDE" | jq -r ".[0].NetworkSettings.Networks[\"$EXT_NET\"].IPAddress")
    mac=$(docker inspect "$OUTSIDE" | jq -r ".[0].NetworkSettings.Networks[\"$EXT_NET\"].MacAddress")
    x=$(docker exec "$OUTSIDE" ip -j link | jq -r ".[] | select(.address == \"$mac\") | .ifname")
    # the far end of VLAN 100 and the gateway of the underlay subnet
    docker exec "$OUTSIDE" sh -c "ip link add link $x name $x.100 type vlan id 100 && ip addr add 10.200.0.1/24 dev $x.100 && ip link set $x.100 up"
}

# pod NAME NODE_INDEX [annotation value] [labels]
pod() {
    cat <<EOF
---
apiVersion: v1
kind: Pod
metadata:
  name: $1
  namespace: $NS
  labels: {${4:-}}
  annotations: {${3:-}}
spec:
  nodeName: ${NODES[$2]}
  terminationGracePeriodSeconds: 2
  containers:
    - name: probe
      image: $FROM_IMAGE
      command: ["python3", "/probe/probe.py", "serve", "$1"]
      volumeMounts:
        - {name: probe, mountPath: /probe}
        - {name: log, mountPath: /var/log/upgrade-test}
  volumes:
    - name: probe
      configMap: {name: probe}
    - name: log
      hostPath: {path: /var/log/upgrade-test}
EOF
}

subnet() {
    printf '%s\n' --- "apiVersion: fabric.cloudyfolks.io/v1" "kind: Subnet" "metadata: {name: $1}" "spec: $2"
}

on_switch() { echo "fabric.cloudyfolks.io/logical_switch: $1"; }

create_networks() {
    local i excluded="$EXT_PREFIX.1..$EXT_PREFIX.63"
    kubectl apply -f - <<EOF
apiVersion: fabric.cloudyfolks.io/v1
kind: ProviderNetwork
metadata: {name: external}
spec: {defaultInterface: $EXT_IF}
EOF
    kubectl wait provider-network external --for=jsonpath='{.status.ready}'=true --timeout=180s
    {
        printf '%s\n' "apiVersion: fabric.cloudyfolks.io/v1" "kind: Vlan" "metadata: {name: untagged}" "spec: {id: 0, provider: external}"
        printf '%s\n' --- "apiVersion: fabric.cloudyfolks.io/v1" "kind: Vlan" "metadata: {name: vlan100}" "spec: {id: 100, provider: external}"
        subnet external "{vlan: untagged, cidrBlock: $EXT_PREFIX.0/24, gateway: $EXT_PREFIX.1, excludeIps: [\"$excluded\"]}"
        subnet vlan100 "{vlan: vlan100, cidrBlock: 10.200.0.0/24, gateway: 10.200.0.1, excludeIps: [\"10.200.0.1..10.200.0.9\"]}"
        subnet central "{cidrBlock: 10.17.0.0/16, gatewayType: centralized, gatewayNode: ${NODES[1]}, natOutgoing: true}"
    } | kubectl apply -f -
    for i in 0 1; do
        kubectl label node "${NODES[$i]}" --overwrite fabric.cloudyfolks.io/external-gw=true
    done
    kubectl wait subnet external vlan100 central --for=condition=Ready --timeout=180s
    {
        cat <<EOF
apiVersion: fabric.cloudyfolks.io/v1
kind: Vpc
metadata: {name: vpc1}
spec:
  enableExternal: true
  staticRoutes:
    - {cidr: 0.0.0.0/0, nextHopIP: $EXT_PREFIX.1, policy: policyDst}
EOF
        subnet vpcsub "{vpc: vpc1, cidrBlock: 10.18.0.0/24, gateway: 10.18.0.1}"
    } | kubectl apply -f -
    kubectl wait subnet vpcsub --for=condition=Ready --timeout=180s
}

create_workloads() {
    kubectl create namespace "$NS"
    k create configmap probe --from-file="$LIB/probe.py"
    {
        local i n
        for i in 0 1 2; do
            n=n$((i + 1))
            pod "server-$n" $i "" "app: server"
            pod "agent-$n" $i "" "role: agent"
            pod "central-$n" $i "$(on_switch central)" "role: central"
            pod "vpc-$n" $i "$(on_switch vpcsub)"
            pod "vlan-$n" $i "$(on_switch vlan100)"
        done
        pod guarded 2 "" "app: guarded"
        pod toggle 1 "" "app: toggle"
        pod blue 0 "" "app: flip, color: blue"
        pod green 1 "" "app: flip, color: green"
        cat <<EOF
---
apiVersion: v1
kind: Service
metadata: {name: svc, namespace: $NS}
spec:
  selector: {app: server}
  ports:
    - {name: tcp, port: 8000, protocol: TCP}
    - {name: udp, port: 8001, protocol: UDP}
---
apiVersion: v1
kind: Service
metadata: {name: flip, namespace: $NS}
spec:
  selector: {app: flip, color: blue}
  ports:
    - {name: tcp, port: 8000, protocol: TCP}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: guarded, namespace: $NS}
spec:
  podSelector: {matchLabels: {app: guarded}}
  ingress:
    - from: [{podSelector: {matchLabels: {role: agent}}}]
EOF
        toggle_policy allow
    } | kubectl apply -f -
    k wait pod --all --for=condition=Ready --timeout=300s
    create_nat
}

toggle_policy() {
    local ingress='[]'
    [ "$1" = deny ] || ingress='[{from: [{podSelector: {matchLabels: {role: agent}}}]}]'
    cat <<EOF
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: toggle, namespace: $NS}
spec:
  podSelector: {matchLabels: {app: toggle}}
  policyTypes: [Ingress]
  ingress: $ingress
EOF
}

create_nat() {
    local eip
    for eip in snat fip dnat; do
        printf '%s\n' --- "apiVersion: fabric.cloudyfolks.io/v1" "kind: OvnEip" "metadata: {name: $eip}" "spec: {externalSubnet: external, type: nat}"
    done | kubectl apply -f -
    kubectl wait ovn-eip snat fip dnat --for=jsonpath='{.status.ready}'=true --timeout=180s
    kubectl apply -f - <<EOF
apiVersion: fabric.cloudyfolks.io/v1
kind: OvnSnatRule
metadata: {name: snat}
spec: {ovnEip: snat, vpcSubnet: vpcsub}
---
apiVersion: fabric.cloudyfolks.io/v1
kind: OvnFip
metadata: {name: fip}
spec: {ovnEip: fip, ipName: vpc-n3.$NS, type: distributed}
---
apiVersion: fabric.cloudyfolks.io/v1
kind: OvnDnatRule
metadata: {name: dnat}
spec: {ovnEip: dnat, ipName: vpc-n2.$NS, protocol: tcp, internalPort: "8000", externalPort: "8080"}
EOF
    kubectl wait ovn-snat-rule/snat ovn-fip/fip ovn-dnat-rule/dnat --for=jsonpath='{.status.ready}'=true --timeout=180s
}

ip_of() { k get pod "$1" -o jsonpath='{.status.podIP}'; }

# every "tcp" also gets a long-lived connection, named long:...
both() {
    echo "$1 tcp $2 $3"
    echo "long:$1 long $2 $3"
}

write_probe_conf() {
    local i j n m svc dns
    svc=$(k get svc svc -o jsonpath='{.spec.clusterIP}')
    dns=$(kubectl -n kube-system get svc kube-dns -o jsonpath='{.spec.clusterIP}')
    declare -A ips
    for i in server central vpc vlan; do
        for n in n1 n2 n3; do
            ips[$i-$n]=$(ip_of "$i-$n")
        done
    done
    local guarded
    guarded=$(ip_of guarded)
    for i in 1 2 3; do
        n=n$i
        {
            for j in 1 2 3; do
                m=n$j
                echo "p2p-udp:$n>$m udp ${ips[server-$m]} 8001"
                echo "long:p2p:$n>$m long ${ips[server-$m]} 8000"
            done
            both "svc-tcp:$n" "$svc" 8000
            echo "svc-udp:$n udp $svc 8001"
            echo "svc-udp-fragmented:$n frag $svc 8001"
            both "out-distributed-gw:$n" "$OUT_KIND_IP" 8000
            echo "policy-allow:$n tcp $guarded 8000"
            echo "dns:$n dns $dns svc.$NS.svc.cluster.local"
        } >"$OUT/conf/agent-$n"
        {
            both "out-central-gw:$n" "$OUT_KIND_IP" 8000
            echo "deny:$n tcp $guarded 8000"
        } >"$OUT/conf/central-$n"
        {
            for j in 1 2 3; do
                [ $i = $j ] || echo "vpc-p2p:$n>n$j udp ${ips[vpc-n$j]} 8001"
            done
            # vpc-n3 has the distributed floating IP, the others leave through the SNAT of the gateway
            if [ $i = 3 ]; then
                both "vpc-fip-out:$n" "$OUT_EXT_IP" 8000
            else
                both "vpc-snat-out:$n" "$OUT_EXT_IP" 8000
            fi
        } >"$OUT/conf/vpc-$n"
        {
            for j in 1 2 3; do
                [ $i = $j ] || echo "vlan-p2p:$n>n$j udp ${ips[vlan-n$j]} 8001"
            done
            both "vlan-out:$n" 10.200.0.1 8000
        } >"$OUT/conf/vlan-$n"
    done
    {
        both "in-fip:n3" "$(kubectl get ovn-eip fip -o jsonpath='{.status.v4Ip}')" 8000
        both "in-dnat:n2" "$(kubectl get ovn-eip dnat -o jsonpath='{.status.v4Ip}')" 8080
        for n in n1 n2 n3; do
            both "in-vlan:$n" "${ips[vlan-$n]}" 8000
        done
    } >"$OUT/conf/outside"
}

start_probes() {
    local conf name
    for conf in "$OUT"/conf/*; do
        name=$(basename "$conf")
        if [ "$name" = outside ]; then
            docker cp "$conf" "$OUTSIDE:/tmp/probe.conf"
            docker exec -d -e "PROBE_INTERVAL=$PROBE_INTERVAL" "$OUTSIDE" python3 /probe.py run /tmp/probe.conf /tmp/probe.log
        else
            k exec -i "$name" -- sh -c 'cat >/tmp/probe.conf' <"$conf"
            k exec "$name" -- sh -c "PROBE_INTERVAL=$PROBE_INTERVAL nohup python3 /probe/probe.py run /tmp/probe.conf /var/log/upgrade-test/$name.log >/tmp/probe.err 2>&1 &"
        fi
    done
}

collect_probes() {
    local node
    for node in "${NODES[@]}"; do
        docker cp "$node:/var/log/upgrade-test/." "$OUT/probes/"
    done
    docker cp "$OUTSIDE:/tmp/probe.log" "$OUT/probes/outside.log"
}

# Every probe must work, and every denied one fail, before the measurement starts.
check_probes_work() {
    local try bad
    for try in $(seq 12); do
        sleep 10
        collect_probes
        bad=$(cat "$OUT"/conf/* | awk '{print $1}' | python3 -c '
import glob, sys, time
names = sys.stdin.read().split()
seen = {}
since = time.time() - 6
for path in glob.glob(sys.argv[1] + "/*.log"):
    for line in open(path):
        parts = line.split("\t")
        if len(parts) == 4 and float(parts[0]) > since:
            seen.setdefault(parts[1], []).append(parts[2])
for name in names:
    want = "fail" if name.startswith("deny:") else "ok"
    if not seen.get(name) or set(seen[name]) != {want}:
        print(name)
' "$OUT/probes")
        [ -z "$bad" ] && return
        echo "probes not ready (try $try): $(echo "$bad" | tr '\n' ' ')"
    done
    echo "probes never worked: $bad" >&2
    return 1
}

event() { echo "$1 $2 $3 $4 ${5:-}" >>"$OUT/events.log"; }

since() { python3 -c "print('%.1f' % ($2 - $1))"; }

# observe KIND T0 NODE probe-wait-arguments...
observe() {
    local kind=$1 t0=$2 n=$3 at
    shift 3
    if at=$(k exec "agent-$n" -- python3 /probe/probe.py wait "$@" </dev/null 2>/dev/null); then
        event "$t0" "$kind" "$n" "$(since "$t0" "$at")"
    else
        event "$t0" "$kind" "$n" timeout
    fi
}

on_all_nodes() {
    local n
    for n in n1 n2 n3; do
        observe "$1" "$2" "$n" "${@:3}" &
    done
    wait
}

watch_new_pod() {
    local name=$1 node=$2 t0 ip="" n=n$(($2 + 1))
    t0=$(now)
    pod "$name" "$node" | kubectl create -f - >/dev/null || {
        event "$t0" pod-create "$n" timeout
        return
    }
    while [ -z "$ip" ] && [ "$(($(date +%s) - ${t0%.*}))" -lt "$CHANGE_TIMEOUT" ]; do
        sleep 0.2
        ip=$(ip_of "$name" 2>/dev/null || true)
    done
    if [ -z "$ip" ]; then
        event "$t0" pod-ip "$n" timeout "$name"
        return
    fi
    event "$t0" pod-ip "$n" "$(since "$t0" "$(now)")" "$name"
    on_all_nodes "new-pod-reached" "$t0" tcp "$ip" 8000 "$CHANGE_TIMEOUT"
}

delete_pod() {
    local t0
    t0=$(now)
    if k delete pod "$1" --wait --timeout="${CHANGE_TIMEOUT}s" >/dev/null; then
        event "$t0" pod-delete "$2" "$(since "$t0" "$(now)")" "$1"
    else
        event "$t0" pod-delete "$2" timeout "$1"
    fi
}

# false also after the script was killed: a loop which lived on would change the
# cluster of the next run in the same output directory
running() { [ ! -f "$OUT/stop" ] && kill -0 $$ 2>/dev/null; }

pod_changes() {
    local i=0 old
    declare -A watcher
    while running; do
        watch_new_pod "new-$i" $((i % 3)) &
        watcher[$i]=$!
        old=$((i - 6))
        # a pod which some node does not reach yet stays, so that the wait can end
        if [ $old -ge 0 ] && ! kill -0 "${watcher[$old]}" 2>/dev/null; then
            delete_pod "new-$old" "n$((old % 3 + 1))" &
        fi
        i=$((i + 1))
        sleep 5
    done
    wait
}

service_changes() {
    local ip color=green
    ip=$(k get svc flip -o jsonpath='{.spec.clusterIP}')
    while running; do
        local t0
        t0=$(now)
        k patch svc flip -p "{\"spec\":{\"selector\":{\"color\":\"$color\"}}}" >/dev/null
        on_all_nodes service-backend "$t0" tcp "$ip" 8000 "$CHANGE_TIMEOUT" --peer "$color"
        [ "$color" = green ] && color=blue || color=green
        sleep 8
    done
}

policy_changes() {
    local ip state=deny t0
    ip=$(ip_of toggle)
    while running; do
        t0=$(now)
        toggle_policy $state | kubectl apply -f - >/dev/null
        if [ $state = deny ]; then
            on_all_nodes policy-deny "$t0" tcp "$ip" 8000 "$CHANGE_TIMEOUT" --fail 3
            state=allow
        else
            on_all_nodes policy-allow "$t0" tcp "$ip" 8000 "$CHANGE_TIMEOUT"
            state=deny
        fi
        sleep 8
    done
}

kube_system_restarts() {
    kubectl get pods -A -o json | jq -r '.items[] | .metadata.name as $p | .status.containerStatuses[]? | select(.restartCount > 0) | "\($p)/\(.name): \(.restartCount) restarts"'
}

logs_of() {
    local i node
    for i in 0 1 2; do
        node=${NODES[$i]}
        mkdir -p "$1/n$((i + 1))"
        docker cp "$node:/var/log/ovn/." "$1/n$((i + 1))/" 2>/dev/null || true
        docker cp "$node:/var/log/openvswitch/." "$1/n$((i + 1))/" 2>/dev/null || true
        docker cp "$node:/var/log/fabric/." "$1/n$((i + 1))/" 2>/dev/null || true
    done
    for node in $(kubectl -n kube-system get pod -l app=fabric-controller -o name); do
        kubectl -n kube-system logs "$node" -c fabric-controller >"$1/${node#pod/}.log"
    done
}

# error lines of the four programs, without the parts which differ between repeats
errors_in() {
    grep -hE '\|(ERR|EMER)\||^E[0-9]{4} ' "$@" 2>/dev/null |
        sed -E 's/^[0-9T:.Z-]+\|[0-9]+\|//; s/^E[0-9]{4} [0-9:.]+ +[0-9]+ //; s/[0-9a-f]{8}-[0-9a-f-]{27}/UUID/g; s/[0-9]+/N/g' |
        cut -c1-200 | sort | uniq -c | sort -rn
}

check_end() {
    local f pod n file loops
    exec 3>"$OUT/checks.md"
    echo "## Versions" >&3
    echo '```' >&3
    for pod in $(kubectl -n kube-system get pod -l app=ovs -o name); do
        echo "$(kubectl -n kube-system get "$pod" -o jsonpath='{.spec.nodeName}'): $(kubectl -n kube-system exec "$pod" -c openvswitch -- sh -c 'ovs-vswitchd --version | head -1; ovn-controller --version | head -1' | tr '\n' ' ')" >&3
    done
    for pod in $(kubectl -n kube-system get pod -l app=ovn-central -o name); do
        echo "$(kubectl -n kube-system get "$pod" -o jsonpath='{.spec.nodeName}'): $(kubectl -n kube-system exec "$pod" -c ovn-central -- sh -c 'ovn-northd --version | head -1')" >&3
    done
    printf '%s\n' '```' "## Database clusters" '```' >&3
    for pod in $(kubectl -n kube-system get pod -l app=ovn-central -o name); do
        for f in "ovnnb_db OVN_Northbound" "ovnsb_db OVN_Southbound"; do
            file=$(kubectl -n kube-system exec "$pod" -c ovn-central -- ovs-appctl -t "/var/run/ovn/${f% *}.ctl" cluster/status "${f#* }" || echo "no answer")
            echo "$pod ${f#* }: $(echo "$file" | grep -E '^(Status|Role|Leader|Term):' | tr '\n' ' ')" >&3
            echo "$file" | grep -q '^Status: cluster member' || fail "$pod ${f#* } is not a cluster member"
            echo "$file" | grep -qE '^Leader: unknown' && fail "$pod ${f#* } knows no leader"
        done
    done
    printf '%s\n' '```' "## Restarts" '```' >&3
    # without those of the setup
    loops=$(kube_system_restarts | grep -vxFf "$OUT/restarts-before.txt" || true)
    echo "${loops:-none}" >&3
    [ -z "$loops" ] || fail "containers restarted: $(echo "$loops" | tr '\n' ' ')"
    echo '```' >&3

    echo "## Errors" >&3
    echo "A message which appears 6 times or more in the last ${SETTLE}s is an error loop." >&3
    logs_of "$OUT/nodes"
    for f in ovn-controller ovn-northd fabric-controller fabric-cni; do
        echo "$f, whole run, most frequent:" >&3
        echo '```' >&3
        if [ $f = fabric-controller ]; then
            errors_in "$OUT"/nodes/fabric-controller-*.log | head -8 >&3 || true
            loops=$(for pod in $(kubectl -n kube-system get pod -l app=fabric-controller -o name); do kubectl -n kube-system logs "$pod" -c fabric-controller --since="${SETTLE}s"; done | errors_in - | awk '$1 >= 6' || true)
        else
            errors_in "$OUT"/nodes/n*/"$f".log | head -8 >&3 || true
            loops=""
            for n in n1 n2 n3; do
                file=$OUT/nodes/$n/$f.log
                [ -f "$file" ] || continue
                loops+=$(tail -n +"$((${LINES_AT[$n/$f]:-0} + 1))" "$file" | errors_in - | awk -v n=$n '$1 >= 6 {print n": "$0}' || true)
            done
        fi
        echo '```' >&3
        [ -z "$loops" ] || fail "error loop in $f: $(echo "$loops" | head -3 | tr '\n' ' ')"
    done
    exec 3>&-
}

trap cleanup EXIT
trap 'exit 1' INT TERM
trap 'echo "line $LINENO: $BASH_COMMAND" >&2' ERR

step setup
create_cluster
load_image "$FROM_IMAGE"
# loaded now, so that the upgrade does not wait for an image
load_image "$TO_IMAGE"
helm_chart install "$FROM_REF" "$FROM_IMAGE" >"$OUT/helm.log"
wait_rollouts
kubectl -n kube-system rollout status deploy/coredns --timeout=300s
create_outside
create_networks
create_workloads
write_probe_conf
start_probes
check_probes_work

kube_system_restarts >"$OUT/restarts-before.txt"
step baseline
python3 "$LIB/watch.py" >"$OUT/rollout.log" &
WATCHER=$!
pod_changes &
CHANGES=($!)
service_changes &
CHANGES+=($!)
policy_changes &
CHANGES+=($!)
sleep "$BASELINE"

step upgrade
# a subshell outside of any "||", so that a failed command still ends upgrade() there
set +e
(
    set -e
    upgrade
)
upgraded=$?
set -e
[ $upgraded -eq 0 ] || fail "upgrade() failed with status $upgraded"
step rollout-wait
wait_rollouts || fail "rollout did not finish"
step settle
sleep "$SETTLE"
for n in 1 2 3; do
    for f in ovn-controller ovn-northd fabric-cni; do
        dir=ovn
        [ $f != fabric-cni ] || dir=fabric
        LINES_AT[n$n/$f]=$(docker exec "${NODES[$((n - 1))]}" sh -c "cat /var/log/$dir/$f.log 2>/dev/null | wc -l")
    done
done
sleep "$SETTLE"
touch "$OUT/stop"
step drain
wait "${CHANGES[@]}" || fail "a change loop failed"
step stop
kill $WATCHER

collect_probes
check_end
k get pods -o wide >"$OUT/pods.txt"
python3 "$LIB/report.py" "$OUT" && result=0 || result=1
echo "report: $OUT/report.md"
sed -n '/^## Result/,/^## Steps/p' "$OUT/report.md"
exit $result
