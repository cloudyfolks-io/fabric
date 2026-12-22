# Upgrade, then go back in two steps: ovn-central first, then the node agents.
upgrade() {
    helm_upgrade "$TO_REF" "$TO_IMAGE"

    step central-back
    local from_tag=${FROM_IMAGE##*:}
    helm_upgrade "$TO_REF" "$TO_IMAGE" --set "central.image.tag=$from_tag"
    # the new nodes work with the old northd and stay with the match off
    sleep 60

    step agents-back
    helm rollback fabric 1 --wait --timeout 15m 2>&1 | tee -a "$OUT/helm.log"
}
