# Upgrade, then go back in two steps: ovn-central first, then the node agents.
upgrade() {
    helm_upgrade "$TO_REF" "$TO_IMAGE"

    step central-back
    local from_tag=${FROM_IMAGE##*:}
    helm_upgrade "$TO_REF" "$TO_IMAGE" --set "central.image.tag=$from_tag"
    # the new nodes work with the old northd and stay with the match off
    sleep 60

    step agents-back
    local strategy wait=--wait pod i
    strategy=$(kubectl -n kube-system get ds ovs-ovn -o jsonpath='{.spec.updateStrategy.type}')
    # nothing replaces an OnDelete pod, so "--wait" would not end
    [ "$strategy" != OnDelete ] || wait=--wait=hookOnly
    helm rollback fabric 1 "$wait" --timeout 15m 2>&1 | tee -a "$OUT/helm.log"

    if [ "$strategy" = OnDelete ]; then
        # the gateway nodes last
        for i in 2 1 0; do
            pod=$(kubectl -n kube-system get pod -l app=ovs --field-selector "spec.nodeName=${NODES[$i]}" -o name)
            kubectl -n kube-system delete "$pod"
            until kubectl -n kube-system wait pod -l app=ovs --field-selector "spec.nodeName=${NODES[$i]}" \
                --for=condition=Ready --timeout=300s; do sleep 1; done
        done
    fi
    for pod in $(kubectl -n kube-system get pod -l app=ovs -o name); do
        kubectl -n kube-system exec "$pod" -c openvswitch -- ovs-vsctl remove open . external-ids fabric-hold-northd-match
    done
}
