# "helm upgrade" of a chart which upgrades the node agents first, and a check that
# it did. Use it with a to-ref and a to-image of such a chart.
upgrade() {
    helm_upgrade "$TO_REF" "$TO_IMAGE"
    check_node_order
}

check_node_order() {
    local agents central pod state
    # watch.py looks once a second
    sleep 2
    agents=$(awk '$2 == "ovs-ovn" && $4 == "ready" {t = $1} END {print t}' "$OUT/rollout.log")
    central=$(awk -v from="$(awk '$2 == "upgrade" {print $1}' "$OUT/steps.log")" \
        '$1 > from && $2 == "ovn-central" && $4 == "deleting" {print $1; exit}' "$OUT/rollout.log")
    echo "last ovs-ovn pod ready at $agents, first ovn-central pod deleting at $central" | tee "$OUT/order.txt"
    python3 -c "import sys; sys.exit(not $agents <= $central)" || fail "ovn-central changed before every ovs-ovn pod was ready"
    for pod in $(kubectl -n kube-system get pod -l app=ovs -o name); do
        state=$(kubectl -n kube-system exec "$pod" -c openvswitch -- ovs-vsctl get open . external-ids | tr -d '"')
        case $state in
        *fabric-hold-northd-match*) fail "$pod still holds the northd version match" ;;
        *ovn-match-northd-version=true*) ;;
        *) fail "$pod does not match the northd version" ;;
        esac
    done
}
