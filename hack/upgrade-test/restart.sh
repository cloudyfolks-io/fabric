# Upgrade to the same images with a changed pod annotation: every component restarts.
upgrade() {
    local mark args=() component
    mark=$(date +%s)
    for component in ovsOvn central controller agent monitor pinger; do
        args+=(--set-string "$component.podAnnotations.upgrade-test=$mark")
    done
    helm_upgrade "$TO_REF" "$TO_IMAGE" "${args[@]}"
}
