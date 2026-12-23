#!/usr/bin/env bash
# Runs pre-upgrade-ovs.sh with a node whose daemons are down, against a stub kubectl.
set -euo pipefail

images_dir=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

mkdir "$tmp/bin"
cat >"$tmp/bin/kubectl" <<'STUB'
#!/bin/sh
# kubectl -n <namespace> get pod ... | exec <pod> -c openvswitch -- <command> ...
[ "$3" = get ] && { printf 'healthy\ndead\ncrashing\nlast\n'; exit 0; }
pod=$4
shift 7
case $pod in
dead | crashing) exit 1 ;;
esac
[ "$1" = ovs-vsctl ] || exit 0
[ -f "$STATE/$pod-refuses" ] && exit 1
echo "$pod" >>"$STATE/set"
STUB
chmod +x "$tmp/bin/kubectl"
export STATE="$tmp" PATH="$tmp/bin:$PATH"

bash "$images_dir/pre-upgrade-ovs.sh" >/dev/null || { echo "FAIL: a dead node stopped the hook" >&2; exit 1; }
[ "$(tr '\n' ' ' <"$tmp/set")" = "healthy last " ] || { echo "FAIL: set on: $(cat "$tmp/set")" >&2; exit 1; }

touch "$tmp/healthy-refuses"
if bash "$images_dir/pre-upgrade-ovs.sh" >/dev/null; then
    echo "FAIL: a running database which refuses the option did not stop the hook" >&2
    exit 1
fi
echo ok
