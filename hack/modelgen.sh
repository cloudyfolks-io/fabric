#! /usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

# the commits which dist/images/Dockerfile.base builds
OVS_COMMIT=$(sed -n 's/^ARG OVS_COMMIT=//p' dist/images/Dockerfile.base)
OVN_COMMIT=$(sed -n 's/^ARG OVN_COMMIT=//p' dist/images/Dockerfile.base)

# download vswitch/nb/sb schema files
curl -sSf -L --retry 5 -o vswitch.ovsschema \
    https://raw.githubusercontent.com/openvswitch/ovs/${OVS_COMMIT}/vswitchd/vswitch.ovsschema
curl -sSf -L --retry 5 -o ovn-nb.ovsschema \
    https://raw.githubusercontent.com/ovn-org/ovn/${OVN_COMMIT}/ovn-nb.ovsschema
curl -sSf -L --retry 5 -o ovn-sb.ovsschema \
    https://raw.githubusercontent.com/ovn-org/ovn/${OVN_COMMIT}/ovn-sb.ovsschema

# remove old generated files
rm -rfv pkg/ovsdb/vswitch pkg/ovsdb/ovnnb pkg/ovsdb/ovnsb

# generate go code from vswitch/nb/sb schema files
go tool github.com/ovn-kubernetes/libovsdb/cmd/modelgen \
    -p vswitch -o pkg/ovsdb/vswitch vswitch.ovsschema
go tool github.com/ovn-kubernetes/libovsdb/cmd/modelgen \
    -p ovnnb -o pkg/ovsdb/ovnnb ovn-nb.ovsschema
go tool github.com/ovn-kubernetes/libovsdb/cmd/modelgen \
    -p ovnsb -o pkg/ovsdb/ovnsb ovn-sb.ovsschema

# remove downloaded schema files
rm -fv vswitch.ovsschema ovn-nb.ovsschema ovn-sb.ovsschema

# add generated files to git
git add pkg/ovsdb/vswitch pkg/ovsdb/ovnnb pkg/ovsdb/ovnsb
