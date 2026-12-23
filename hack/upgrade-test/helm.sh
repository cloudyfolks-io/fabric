# Plain "helm upgrade" to the new chart and image.
upgrade() {
    helm_upgrade "$TO_REF" "$TO_IMAGE"
}
