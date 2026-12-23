# An upgrade whose new ovs-ovn pods crash loop, then "helm upgrade" again.
# Use it with a to-ref and a to-image which upgrade the node agents first.
# shellcheck source=hack/upgrade-test/nodes-first.sh
source "$LIB/nodes-first.sh"

upgrade() {
    if helm_upgrade "$TO_REF" "$TO_IMAGE" --set ovsOvn.resources.limits.memory=25Mi \
        --set ovsOvn.resources.requests.memory=25Mi --timeout 4m; then
        fail "the upgrade with a too small memory limit did not fail"
    fi
    step failed
    kubectl -n kube-system get pod -l app=ovs -o wide >"$OUT/failed-pods.txt"

    step retry
    helm_upgrade "$TO_REF" "$TO_IMAGE"
    check_node_order
}
