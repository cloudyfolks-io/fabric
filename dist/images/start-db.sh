#!/bin/bash
set -eo pipefail

DEBUG_WRAPPER=${DEBUG_WRAPPER:-}
ENABLE_COMPACT=${ENABLE_COMPACT:-false}
PROBE_INTERVAL=${PROBE_INTERVAL:-180000}
OVN_ELECTION_TIMER=${OVN_ELECTION_TIMER:-0}
OVN_NORTHD_N_THREADS=${OVN_NORTHD_N_THREADS:-1}
OVN_NORTHD_PROBE_INTERVAL=${OVN_NORTHD_PROBE_INTERVAL:-5000}
OVN_VERSION_COMPATIBILITY=${OVN_VERSION_COMPATIBILITY:-}
readonly UUID_RE='[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}'
DEBUG_OPT="--ovn-northd-wrapper=$DEBUG_WRAPPER --ovsdb-nb-wrapper=$DEBUG_WRAPPER --ovsdb-sb-wrapper=$DEBUG_WRAPPER"

echo "PROBE_INTERVAL is set to $PROBE_INTERVAL"
echo "OVN_LEADER_PROBE_INTERVAL is set to $OVN_LEADER_PROBE_INTERVAL"
echo "OVN_NORTHD_N_THREADS is set to $OVN_NORTHD_N_THREADS"
echo "ENABLE_COMPACT is set to $ENABLE_COMPACT"

# https://bugs.launchpad.net/neutron/+bug/1776778
if grep -q "3.10.0-862" /proc/version
then
    echo "kernel version 3.10.0-862 has a nat related bug that will affect ovs function, please update to a version greater than 3.10.0-898"
    exit 1
fi

# https://bugs.launchpad.net/ubuntu/+source/linux/+bug/1794232
if [ ! -f "/proc/net/if_inet6" ] && grep -q "3.10" /proc/version ; then
    echo "geneve requires ipv6, please add ipv6.disable=0 to kernel follow the instruction below:"
    echo "
vi /etc/default/grub
find GRUB_CMDLINE_LINUX=  and change ipv6.disable=1 to ipv6.disable=0
grub2-mkconfig -o /boot/grub2/grub.cfg
reboot
cat /proc/cmdline"
    exit 1
fi

DB_CLUSTER_ADDR=${DB_CLUSTER_ADDR:-${POD_IP}}
NB_PORT=${NB_PORT:-6641}
SB_PORT=${SB_PORT:-6642}
NB_CLUSTER_PORT=${NB_CLUSTER_PORT:-6643}
SB_CLUSTER_PORT=${SB_CLUSTER_PORT:-6644}
ENABLE_SSL=${ENABLE_SSL:-false}
ENABLE_BIND_LOCAL_IP=${ENABLE_BIND_LOCAL_IP:-false}
TLS_MIN_VERSION=${TLS_MIN_VERSION:-}
TLS_MAX_VERSION=${TLS_MAX_VERSION:-}
TLS_CIPHER_SUITES=${TLS_CIPHER_SUITES:-}

echo "ENABLE_SSL is set to $ENABLE_SSL"
echo "ENABLE_BIND_LOCAL_IP is set to $ENABLE_BIND_LOCAL_IP"

DB_ADDR=::
DB_ADDRESSES=::
if [[ $ENABLE_BIND_LOCAL_IP == "true" ]]; then
    DB_ADDR="$POD_IP"
    DB_ADDRESSES="$POD_IPS"
fi

SSL_OPTIONS=
if [ "$ENABLE_SSL" != "false" ]; then
    SSL_OPTIONS="-p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert"
fi

. /fabric/ovn-db-ssl-options.sh
. /usr/share/openvswitch/scripts/ovs-lib || exit 1

function random_str {
    echo $RANDOM | md5sum | head -c 6
}

function gen_listen_addr {
    if [[ "$ENABLE_SSL" == "false" ]]; then
        echo "ptcp:$2:[$1]"
    else
        echo "pssl:$2:[$1]"
    fi
}

function format_ovsdb_addr {
    if [[ "$1" =~ ^[0-9.]+$ || "$1" == *:* ]]; then
        echo "[$1]"
    else
        echo "$1"
    fi
}

function expand_k8s_svc_addr {
    if [[ "$1" != *.svc ]]; then
        echo "$1"
        return
    fi

    local fqdn
    fqdn=$(getent hosts "$1" | awk -v addr="$1" '{ for (i = 2; i <= NF; i++) { if ($i ~ "^" addr "\\.") { print $i; exit } } }')
    if [[ -z "$fqdn" ]]; then
        echo "ERROR! failed to resolve Kubernetes service address $1 to a FQDN" >&2
        exit 1
    fi
    echo "$fqdn"
}

function normalize_raft_addrs {
    local old_db_cluster_addr="$DB_CLUSTER_ADDR"
    DB_CLUSTER_ADDR="$(expand_k8s_svc_addr "$DB_CLUSTER_ADDR")"
    POD_IP="$(expand_k8s_svc_addr "${POD_IP:-}")"
    if [[ -n "$old_db_cluster_addr" && "${POD_IP:-}" == "$old_db_cluster_addr" ]]; then
        POD_IP="$DB_CLUSTER_ADDR"
    fi

    local addrs=$(echo -n "${NODE_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    local normalized=()
    for addr in ${addrs}; do
        normalized=(${normalized[*]} "$(expand_k8s_svc_addr "$addr")")
    done
    NODE_IPS="$(IFS=,; echo "${normalized[*]}")"
}

function gen_conn_addr {
    if [[ "$ENABLE_SSL" == "false" ]]; then
        echo "tcp:$(format_ovsdb_addr "$1"):$2"
    else
        echo "ssl:$(format_ovsdb_addr "$1"):$2"
    fi
}

function gen_conn_str {
    t=$(echo -n "${NODE_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    if [[ "$ENABLE_SSL" == "false" ]]; then
        x=$(for i in ${t}; do echo -n "tcp:$(format_ovsdb_addr "$i"):$1",; done| sed 's/,$//')
    else
        x=$(for i in ${t}; do echo -n "ssl:$(format_ovsdb_addr "$i"):$1",; done| sed 's/,$//')
    fi
    echo "$x"
}

function get_leader_addr {
    # Always use first node ip as leader, this option only take effect
    # when first bootstrap the cluster.
    t=$(echo -n "${NODE_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    echo -n "${t}" | cut -f 1 -d " "
}

function ovndb_query_database {
    local db=""
    local db_eval=""
    case $1 in
    nb)
        db=OVN_Northbound
        db_eval="NB"
        ;;
    sb)
        db=OVN_Southbound
        db_eval="SB"
        ;;
    *)
        echo "invalid database: $1"
        exit 1
        ;;
    esac

    eval port="\$${db_eval}_PORT"
    local query
    case "$3" in
    leader)
        query='["_Server",{"table":"Database","where":[["name","==","'$db'"]],"columns":["leader"],"op":"select"}]'
        ;;
    cid)
        query='["_Server",{"table":"Database","where":[["name","==","'$db'"]],"columns":["cid"],"op":"select"}]'
        ;;
    *)
        echo "invalid database query field: $3"
        return 2
        ;;
    esac

    if [[ "$ENABLE_SSL" == "false" ]]; then
        timeout 10 ovsdb-client query "$(gen_conn_addr "$2" "$port")" "$query"
    else
        timeout 10 ovsdb-client $SSL_OPTIONS query "$(gen_conn_addr "$2" "$port")" "$query"
    fi
}

function ovndb_query_leader {
    ovndb_query_database "$1" "$2" leader
}

function ovndb_query_cluster_id {
    local result
    result=$(ovndb_query_database "$1" "$2" cid) || return 1
    grep -oEm1 "$UUID_RE" <<< "$result"
}

function is_valid_uuid {
    local uuid="${1,,}"
    [[ "$uuid" =~ ^${UUID_RE}$ ]] && \
        [[ "$uuid" != "00000000-0000-0000-0000-000000000000" ]]
}

function get_live_cluster_id {
    local db_type="$1"
    local require_quorum="${2:-false}"
    local live_cid=""
    local total_nodes=0
    local live_nodes=0
    local node_ip
    for node_ip in ${NODE_IPS//,/ }; do
        ((total_nodes += 1))
        if [[ "$node_ip" == "$DB_CLUSTER_ADDR" ]]; then
            continue
        fi

        local cid=""
        cid=$(ovndb_query_cluster_id "$db_type" "$node_ip" 2>/dev/null || true)
        if ! is_valid_uuid "$cid"; then
            continue
        fi
        ((live_nodes += 1))
        cid="${cid,,}"
        if [[ -n "$live_cid" && "$live_cid" != "$cid" ]]; then
            echo "conflicting live cluster IDs $live_cid and $cid for $db_type" >&2
            return 2
        fi
        live_cid="$cid"
    done

    if [[ -z "$live_cid" ]]; then
        return 1
    fi
    if [[ "$require_quorum" == "true" ]] && ((live_nodes < total_nodes / 2 + 1)); then
        echo "only $live_nodes of $((total_nodes / 2 + 1)) required $db_type peers are reachable" >&2
        return 1
    fi
    echo "$live_cid"
}

function has_live_leader {
    local node_ip
    for node_ip in ${NODE_IPS//,/ }; do
        if [[ "$node_ip" != "$DB_CLUSTER_ADDR" ]] && [[ $(ovndb_query_leader "$1" "$node_ip" 2>/dev/null) =~ "true" ]]; then
            return 0
        fi
    done
    return 1
}

function quit {
    local status=$?
    /usr/share/ovn/scripts/ovn-ctl stop_northd || echo "failed to stop northd during cleanup" >&2
    exit "$status"
}

function is_clustered {
    for i in $(echo -n "${NODE_IPS}" | sed 's/,/ /g'); do
      nb_leader=$(ovndb_query_leader nb $i)
      if [[ $nb_leader =~ "true" ]]; then
        return 0
      fi
    done
  return 1
}

# is_clustered looks for a northbound leader only, and the members of a cluster
# can be up and between two leaders. Without a database, the first node would
# then create a second cluster beside them.
function refuse_second_cluster {
    local db_type
    for db_type in nb sb; do
        [[ ! -e "/etc/ovn/ovn${db_type}_db.db" ]] || continue
        local live_status=0
        get_live_cluster_id "$db_type" >/dev/null || live_status=$?
        if [[ $live_status -ne 1 ]]; then
            echo "ERROR! other masters run a $db_type cluster and this node has no $db_type database; not creating a second cluster, waiting for a leader to join" >&2
            return 1
        fi
    done
}

function set_nb_version_compatibility() {
    if [[ -z "$OVN_VERSION_COMPATIBILITY" ]]; then
        return 0
    fi

    local -a nbctl_args=() tls_args=()
    if [[ -n "$NODE_IPS" ]]; then
        read -r -a tls_args <<< "$SSL_OPTIONS"
        nbctl_args=("--db=$(gen_conn_str "$NB_PORT")" "${tls_args[@]}")
    fi

    local options value
    options=$(ovn-nbctl "${nbctl_args[@]}" get NB_Global . options) || return
    if [[ "$options" == *version_compatibility=* ]]; then
        value=$(ovn-nbctl "${nbctl_args[@]}" get NB_Global . options:version_compatibility | sed -e 's/^"//' -e 's/"$//') || return
        if [[ "$value" == "$OVN_VERSION_COMPATIBILITY" || "$value" == "_$OVN_VERSION_COMPATIBILITY" ]]; then
            return 0
        fi
    fi

    echo "setting ovn NB_Global option version_compatibility to $OVN_VERSION_COMPATIBILITY"
    ovn-nbctl "${nbctl_args[@]}" set NB_Global . "options:version_compatibility=$OVN_VERSION_COMPATIBILITY"
}

if [[ -n "${NODE_IPS:-}" ]]; then
    normalize_raft_addrs
fi

function archive_recovery_file {
    local source_file="$1"
    local backup_base="$2"
    local suffix="$3"
    local description="$4"
    if [[ ! -e "$source_file" ]]; then
        return 0
    fi

    local backup_file="$backup_base.$suffix-$(date +%s)-$(random_str)"
    echo "backup $description $source_file to $backup_file"
    mv "$source_file" "$backup_file"
}

# Without its raft header and a live cluster, the first node creates a new
# cluster. Another node can only join one.
function may_discard_raft_header {
    if [[ "$(get_leader_addr)" != "$DB_CLUSTER_ADDR" ]] || get_live_cluster_id "$1" >/dev/null 2>&1; then
        return 0
    fi
    echo "ERROR! $2 is unusable, no live cluster is reachable and this node would create a new cluster; keeping it, remove it by hand only if no cluster exists" >&2
    return 1
}

function rejoin_db_from_raft_header() {
    local db_file="$1"
    local hdr_file="$2"
    local db_name="$3"
    local db_type="$4"
    local local_addr="$5"
    shift 5
    local remote_addr=("$@")

    if [[ ${#remote_addr[@]} -eq 0 ]]; then
        echo "cannot rejoin cluster from raft header file $hdr_file without a remote address"
        may_discard_raft_header "$db_type" "$hdr_file" || return 2
        archive_recovery_file "$hdr_file" "$hdr_file" invalid "unusable raft header file" || return 2
        return 1
    fi

    local header_cid=""
    local server_id=""
    header_cid=$(sed -nE 's/.*"cluster_id"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$hdr_file" | head -n 1)
    server_id=$(sed -nE 's/.*"server_id"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$hdr_file" | head -n 1)
    header_cid="${header_cid,,}"
    server_id="${server_id,,}"
    if ! is_valid_uuid "$server_id"; then
        echo "raft header file $hdr_file has a missing or zero server ID"
        may_discard_raft_header "$db_type" "$hdr_file" || return 2
        archive_recovery_file "$hdr_file" "$hdr_file" invalid "unusable raft header file" || return 2
        return 1
    fi

    local live_cid=""
    local lookup_status=0
    local max_lookup_attempts=7
    local attempt
    for ((attempt = 1; attempt <= max_lookup_attempts; attempt++)); do
        lookup_status=0
        live_cid=$(get_live_cluster_id "$db_type") || lookup_status=$?
        if [[ $lookup_status -ne 1 || $attempt -eq $max_lookup_attempts ]]; then
            break
        fi
        echo "no reachable $db_type cluster found, retrying live cluster ID lookup ($attempt/$max_lookup_attempts)" >&2
        sleep 10
    done
    if [[ $lookup_status -eq 2 ]]; then
        return 2
    fi

    if is_valid_uuid "$header_cid" && { [[ $lookup_status -eq 1 ]] || [[ "$header_cid" == "$live_cid" ]]; }; then
        echo "generating new db file $db_file from raft header file $hdr_file"
        if ovsdb-tool rejoin-cluster "$db_file" "$hdr_file" "$local_addr" "${remote_addr[@]}"; then
            return 0
        fi
        echo "failed to generate db file $db_file from raft header file $hdr_file"
        archive_recovery_file "$db_file" "$db_file" failed-rejoin "database file left by failed rejoin" || return 2
    else
        echo "raft header cluster ID ${header_cid:-<missing>} does not match live cluster ID $live_cid"
    fi

    if [[ $lookup_status -eq 1 ]]; then
        may_discard_raft_header "$db_type" "$hdr_file" || return 2
        echo "no reachable $db_name cluster found; continue with clean bootstrap"
        archive_recovery_file "$hdr_file" "$hdr_file" invalid "unusable raft header file" || return 2
        return 1
    fi

    local db_rejoin="$db_file.rejoin-$(date +%s)-$(random_str)"
    echo "rejoining $db_name cluster $live_cid with server ID $server_id"
    if ! ovsdb-tool --cid "$live_cid" --sid "$server_id" join-cluster "$db_rejoin" "$db_name" "$local_addr" "${remote_addr[@]}"; then
        echo "failed to rejoin $db_name cluster $live_cid with server ID $server_id"
        archive_recovery_file "$db_rejoin" "$db_file" failed-rejoin "database file left by failed join" || return 2
        return 2
    fi

    echo "use database file $db_rejoin"
    mv "$db_rejoin" "$db_file" || return 2
    archive_recovery_file "$hdr_file" "$hdr_file" invalid "unusable raft header file" || return 2
    return 0
}

# A crash can leave the last write unfinished: zeros, a part of a header line,
# or a record whose body is short or ends in zeros. That record was never
# synced, so no member has counted on it, and ovsdb-server overwrites it. Only
# the records before it have to pass check-cluster.
function check_interrupted_tail {
    local prefix
    local status=0
    prefix=$(mktemp) || return 1
    python3 -I - "$1" "$prefix" <<'PY' || status=$?
import hashlib, re, sys

with open(sys.argv[1], "rb") as source, open(sys.argv[2], "wb") as prefix:
    records = 0
    while True:
        header = source.readline(128)
        match = re.fullmatch(rb"OVSDB CLUSTER ([1-9][0-9]*) ([0-9a-f]{40})\n", header)
        body = source.read(int(match[1])) if match else b""
        if not match or len(body) != int(match[1]) or hashlib.sha1(body).hexdigest().encode() != match[2]:
            break
        prefix.write(header + body)
        records += 1
    if match:
        body += source.read()
        # With a wrong length in its header, a record swallows the ones after it.
        unfinished = len(body.rstrip(b"\0")) < int(match[1]) and b"\nOVSDB CLUSTER " not in body
    else:
        tail = (header + source.read()).rstrip(b"\0")
        unfinished = b"OVSDB CLUSTER ".startswith(tail) or re.fullmatch(rb"OVSDB CLUSTER [1-9][0-9]*( [0-9a-f]{0,40})?", tail)
    sys.exit(0 if records and unfinished else 1)
PY
    if [[ $status -eq 0 ]]; then
        ovsdb-tool check-cluster "$prefix" >&2 || status=$?
    fi
    rm -f "$prefix"
    return $status
}

# check-cluster rejects a database that create-cluster wrote and no server has
# opened, as after a restore from backup: one snapshot record at index 1.
function is_unstarted_cluster_database {
    python3 -I - "$1" <<'PY'
import hashlib, json, re, sys

with open(sys.argv[1], "rb") as source:
    match = re.fullmatch(rb"OVSDB CLUSTER ([1-9][0-9]*) ([0-9a-f]{40})\n", source.readline(128))
    if not match:
        sys.exit(1)
    body = source.read(int(match[1]) + 1)
if len(body) != int(match[1]) or hashlib.sha1(body).hexdigest().encode() != match[2]:
    sys.exit(1)
header = json.loads(body)
sys.exit(0 if header.get("prev_index") == 1 and header.get("prev_term") == 1 else 1)
PY
}

function rebuild_clustered_database_from_raft_header {
    local db_file="$1"
    local hdr_file="$2"
    local db_name="$3"
    local db_type="$4"
    local local_addr="$5"
    shift 5
    local remote_addr=("$@")

    if [[ ! -s "$hdr_file" || ${#remote_addr[@]} -eq 0 ]]; then
        echo "ERROR! cannot rebuild $db_name without a raft header and peers; keeping $db_file unchanged" >&2
        return 1
    fi

    local header_cid=""
    local server_id=""
    header_cid=$(sed -nE 's/.*"cluster_id"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$hdr_file" | head -n 1)
    server_id=$(sed -nE 's/.*"server_id"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/p' "$hdr_file" | head -n 1)
    header_cid="${header_cid,,}"
    server_id="${server_id,,}"
    if ! is_valid_uuid "$header_cid" || ! is_valid_uuid "$server_id"; then
        echo "ERROR! raft header $hdr_file has an invalid cluster or server ID; keeping $db_file unchanged" >&2
        return 1
    fi

    # A damaged file may not yield its IDs. When it does, they must agree.
    local file_cid=""
    local file_sid=""
    file_cid=$(ovsdb-tool db-cid "$db_file" 2>/dev/null || true)
    file_sid=$(ovsdb-tool db-sid "$db_file" 2>/dev/null || true)
    if { is_valid_uuid "$file_cid" && [[ "${file_cid,,}" != "$header_cid" ]]; } || \
        { is_valid_uuid "$file_sid" && [[ "${file_sid,,}" != "$server_id" ]]; }; then
        echo "ERROR! raft header $hdr_file does not belong to $db_file; keeping both unchanged" >&2
        return 1
    fi

    local live_cid=""
    if ! live_cid=$(get_live_cluster_id "$db_type" true) || ! has_live_leader "$db_type"; then
        echo "ERROR! no live $db_type cluster with quorum is reachable; keeping $db_file unchanged" >&2
        return 1
    fi
    if [[ "$header_cid" != "$live_cid" ]]; then
        echo "ERROR! raft header cluster ID $header_cid does not match live cluster ID $live_cid; keeping $db_file unchanged" >&2
        return 1
    fi

    local db_new="$db_file.rejoin-$(date +%s)-$(random_str)"
    echo "rebuilding $db_name from raft header $hdr_file with server ID $server_id"
    if ! ovsdb-tool rejoin-cluster "$db_new" "$hdr_file" "$local_addr" "${remote_addr[@]}" || [[ ! -s "$db_new" ]]; then
        echo "ERROR! failed to create a clean $db_name member; keeping $db_file unchanged" >&2
        rm -f "$db_new"
        return 1
    fi

    # Link, then rename over: the database path is never empty.
    local db_backup="$db_file.backup-$(date +%s)-$(random_str)"
    echo "backup $db_file to $db_backup"
    if ! ln "$db_file" "$db_backup" || ! mv "$db_new" "$db_file"; then
        echo "ERROR! failed to install the rebuilt database $db_file; the original is kept" >&2
        rm -f "$db_new"
        return 1
    fi
}

function recover_clustered_database {
    local db_file="$1"
    local hdr_file="$2"
    local db_name="$3"
    local db_type="$4"
    local local_addr="$5"
    shift 5
    local remote_addr=("$@")

    local message
    local status=0
    message=$(ovsdb-tool check-cluster "$db_file" 2>&1) || status=$?
    if grep -Fxq "$db_file has not joined the cluster, omitting" <<< "$message"; then
        local birth_time
        birth_time=$(stat --format=%W "$db_file")
        local now
        now=$(date +%s)
        # Without a leader to join, ovsdb-server resumes the pending join.
        if ((now - birth_time >= 120)) && has_live_leader "$db_type"; then
            echo "ovn db file $db_file exists for more than 120s, archive it."
            archive_recovery_file "$db_file" "$db_file" failed-join "database file" || return 1
            archive_recovery_file "$hdr_file" "$hdr_file" invalid "stale raft header file" || return 1
        fi
    elif [[ $status -ne 0 ]]; then
        echo "$message" >&2
        if [[ "$message" == *"all logs are empty"* ]] && is_unstarted_cluster_database "$db_file"; then
            local live_status=0
            get_live_cluster_id "$db_type" >/dev/null || live_status=$?
            if [[ $live_status -ne 1 ]]; then
                echo "ERROR! $db_file is a new cluster that was never started, but another master already runs a $db_type cluster; keeping it unchanged" >&2
                return 1
            fi
            echo "$db_file is new and was never started" >&2
            return 0
        fi
        if check_interrupted_tail "$db_file"; then
            echo "the last write to $db_file was cut off, ovsdb-server recovers it" >&2
            return 0
        fi
        rebuild_clustered_database_from_raft_header "$db_file" "$hdr_file" "$db_name" "$db_type" "$local_addr" "${remote_addr[@]}" || return 1
    fi
}

function create_local_config {
    local db_type="$1"
    local db_eval="$2"
    local config_db="/etc/ovn/ovn${db_type}_local_config.db"
    test -e "$config_db" && rm -f "$config_db"
    ovsdb-tool create "$config_db" /usr/share/openvswitch/local-config.ovsschema
    eval port="\$${db_eval}_PORT"

    local index=0
    local ip
    for ip in ${DB_ADDRESSES//,/ }; do
        local addr
        addr="$(gen_listen_addr "$ip" "$port")"
        if [[ $index -eq 0 ]]; then
            ovsdb-tool transact "$config_db" '[
                "Local_Config",
                {"op": "insert", "table": "Config", "row": {"connections": ["named-uuid", "nameduuid"]}},
                {"op": "insert", "table": "Connection", "uuid-name": "nameduuid", "row": {"target": "'$addr'"}}
            ]'
        else
            ovsdb-tool transact "$config_db" '[
                "Local_Config",
                {"op": "insert", "table": "Connection", "uuid-name": "nameduuid", "row": {"target": "'$addr'"}},
                {"op": "mutate", "table": "Config", "where": [], "mutations": [["connections", "insert", ["set", [["named-uuid", "nameduuid"]]]]]}
            ]'
        fi
        index=$((index + 1))
    done
}

# Check the existing database before it starts. A damaged cluster member is
# rebuilt only from its raft header and a live quorum.
function ovn_db_pre_start() {
    local db=""
    local db_eval=""
    case $1 in
    nb)
        db=OVN_Northbound
        db_eval=NB
        ;;
    sb)
        db=OVN_Southbound
        db_eval=SB
        ;;
    *)
        echo "invalid database: $1"
        exit 1
        ;;
    esac

    eval port="\$${db_eval}_CLUSTER_PORT"
    local local_addr
    local_addr="$(gen_conn_addr "$DB_CLUSTER_ADDR" "$port")"
    echo "local address: $local_addr"

    local remote_addr=()
    local node_ip
    for node_ip in ${NODE_IPS//,/ }; do
        if [[ "$node_ip" != "$DB_CLUSTER_ADDR" ]]; then
            remote_addr+=("$(gen_conn_addr "$node_ip" "$port")")
        fi
    done
    echo "remote addresses: ${remote_addr[*]}"

    local db_file="/etc/ovn/ovn${1}_db.db"
    local hdr_file="/etc/ovn/ovn${1}_db.hdr"
    # A power loss can leave an empty file. It holds nothing, so the member
    # rejoins as with a missing file. Without a header it is not clear that
    # another member has the data.
    if [[ -e "$db_file" && ! -s "$db_file" && -s "$hdr_file" ]]; then
        echo "db file $db_file is empty, removing it"
        rm -f "$db_file" || return 1
    fi

    if [[ -e "$db_file" ]]; then
        local actual_db_name=""
        if ! actual_db_name=$(ovsdb-tool db-name "$db_file") || [[ "$actual_db_name" != "$db" ]]; then
            echo "ERROR! $db_file is not a readable $db database (found: ${actual_db_name:-none}); keeping it unchanged" >&2
            return 1
        fi
    fi

    if [[ ! -e "$db_file" && -e "$hdr_file" ]]; then
        echo "db file $db_file is missing, while raft header file $hdr_file exists."
        local rejoin_status=0
        rejoin_db_from_raft_header "$db_file" "$hdr_file" "$db" "$1" "$local_addr" "${remote_addr[@]}" || rejoin_status=$?
        if [[ $rejoin_status -eq 0 ]]; then
            # The local config holds the client listener (DB_ADDR). A host that
            # rejoins after a reset can have another address than when the old
            # file was written: without a new file the database listens on the
            # old address, and no client reaches it.
            create_local_config "$1" "$db_eval"
            return 0
        elif [[ $rejoin_status -ne 1 ]]; then
            return 1
        fi
    fi

    if [[ -e "$db_file" ]]; then
        if ovsdb-tool db-is-clustered "$db_file"; then
            recover_clustered_database "$db_file" "$hdr_file" "$db" "$1" "$local_addr" "${remote_addr[@]}" || return 1
        elif ! ovsdb-tool db-is-standalone "$db_file"; then
            echo "ERROR! cannot determine the storage model of $db_file; keeping it unchanged" >&2
            return 1
        fi
    fi
    create_local_config "$1" "$db_eval"
}

trap quit EXIT
if [[ "$ENABLE_SSL" == "false" ]]; then
    if [[ -z "$NODE_IPS" ]]; then
        # Standalone (single-replica) mode. The pod can drift between nodes when
        # backed by a PV, so clean up any leftover sockets/pids on the host before
        # starting ovsdb-server.
        rm -f /var/run/ovn/*.pid /var/run/ovn/*.ctl 2>/dev/null || true
        /usr/share/ovn/scripts/ovn-ctl --ovn-northd-n-threads="${OVN_NORTHD_N_THREADS}" restart_northd
        ovn-nbctl --no-leader-only set-connection ptcp:"${NB_PORT}":["${DB_ADDR}"]
        ovn-nbctl --no-leader-only set Connection . inactivity_probe=${PROBE_INTERVAL}
        ovn-nbctl --no-leader-only set NB_Global . options:northd_probe_interval=${OVN_NORTHD_PROBE_INTERVAL}
        ovn-nbctl --no-leader-only set NB_Global . options:use_logical_dp_groups=true
        set_nb_version_compatibility

        ovn-sbctl --no-leader-only set-connection ptcp:"${SB_PORT}":["${DB_ADDR}"]
        ovn-sbctl --no-leader-only set Connection . inactivity_probe=${PROBE_INTERVAL}
    else
        if ! echo "$NODE_IPS" | tr ',' '\n' | grep '^'`echo "$DB_CLUSTER_ADDR" | sed 's/\./\\\./g'`'$'; then
            echo "ERROR! host ip $DB_CLUSTER_ADDR not in env NODE_IPS $NODE_IPS"
            exit 1
        fi
        /usr/share/ovn/scripts/ovn-ctl stop_northd
        ovn_db_pre_start nb
        ovn_db_pre_start sb

        nb_leader_addr=$(get_leader_addr nb)
        sb_leader_addr=$(get_leader_addr sb)
        set +eo pipefail
        is_clustered
        result=$?
        set -eo pipefail
        # leader up only when no cluster and on the first/only node
        if [[ ${result} -eq 1 && "$nb_leader_addr" == "$DB_CLUSTER_ADDR" ]]; then
            refuse_second_cluster
            ovn_ctl_args="$DEBUG_OPT \
                --db-nb-create-insecure-remote=yes \
                --db-sb-create-insecure-remote=yes \
                --db-nb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-sb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-nb-cluster-local-port=$NB_CLUSTER_PORT \
                --db-sb-cluster-local-port=$SB_CLUSTER_PORT \
                --db-nb-addr=[$DB_ADDR] \
                --db-sb-addr=[$DB_ADDR] \
                --db-nb-port=$NB_PORT \
                --db-sb-port=$SB_PORT \
                --db-nb-use-remote-in-db=no \
                --db-sb-use-remote-in-db=no \
                --ovn-northd-nb-db=$(gen_conn_str 6641) \
                --ovn-northd-sb-db=$(gen_conn_str 6642) "
            # Start ovn-northd, ovn-nb and ovn-sb
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                start_nb_ovsdb -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnnb_local_config.db
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                start_sb_ovsdb -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnsb_local_config.db
            set_nb_version_compatibility
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                --ovn-manage-ovsdb=no --ovn-northd-n-threads="${OVN_NORTHD_N_THREADS}" start_northd
            ovn-nbctl --no-leader-only set NB_Global . options:inactivity_probe=${PROBE_INTERVAL}
            ovn-sbctl --no-leader-only set SB_Global . options:inactivity_probe=${PROBE_INTERVAL}
            ovn-nbctl --no-leader-only set NB_Global . options:northd_probe_interval=${OVN_NORTHD_PROBE_INTERVAL}
            ovn-nbctl --no-leader-only set NB_Global . options:use_logical_dp_groups=true
        else
            # known leader always first
            set +eo pipefail
            if [ ${result} -eq 0 ]; then
                t=$(echo -n "${NODE_IPS}" | sed 's/,/ /g')
                for i in ${t};
                do
                    nb_leader=$(ovndb_query_leader nb $i)
                    if [[ $nb_leader =~ "true" ]]
                    then
                        nb_leader_addr=${i}
                        break
                    fi
                done
                for i in ${t};
                do
                    sb_leader=$(ovndb_query_leader sb $i)
                    if [[ $sb_leader =~ "true" ]]
                    then
                        sb_leader_addr=${i}
                        break
                    fi
                done
            fi
            set -eo pipefail
            # otherwise go to first node
            ovn_ctl_args="$DEBUG_OPT \
                --db-nb-create-insecure-remote=yes \
                --db-sb-create-insecure-remote=yes \
                --db-nb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-sb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-nb-cluster-remote-addr=$(format_ovsdb_addr "$nb_leader_addr") \
                --db-sb-cluster-remote-addr=$(format_ovsdb_addr "$sb_leader_addr") \
                --db-nb-cluster-local-port=$NB_CLUSTER_PORT \
                --db-sb-cluster-local-port=$SB_CLUSTER_PORT \
                --db-nb-cluster-remote-port=$NB_CLUSTER_PORT \
                --db-sb-cluster-remote-port=$SB_CLUSTER_PORT \
                --db-nb-addr=[$DB_ADDR] \
                --db-sb-addr=[$DB_ADDR] \
                --db-nb-port=$NB_PORT \
                --db-sb-port=$SB_PORT \
                --db-nb-use-remote-in-db=no \
                --db-sb-use-remote-in-db=no \
                --ovn-northd-nb-db=$(gen_conn_str 6641) \
                --ovn-northd-sb-db=$(gen_conn_str 6642)"
            # Start ovn-northd, ovn-nb and ovn-sb
            /usr/share/ovn/scripts/ovn-ctl \
                $ovn_ctl_args \
                start_nb_ovsdb \
                -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnnb_local_config.db
            /usr/share/ovn/scripts/ovn-ctl \
                $ovn_ctl_args \
                start_sb_ovsdb \
                -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnsb_local_config.db
            set_nb_version_compatibility
            /usr/share/ovn/scripts/ovn-ctl \
                $ovn_ctl_args \
                --ovn-manage-ovsdb=no \
                --ovn-northd-n-threads="${OVN_NORTHD_N_THREADS}" \
                start_northd
        fi
    fi
else
    if [[ -z "$NODE_IPS" ]]; then
        # Standalone (single-replica) mode. Same rationale as the non-SSL branch:
        # clean up stale sockets/pids so a drifted pod can come up on a new node.
        rm -f /var/run/ovn/*.pid /var/run/ovn/*.ctl 2>/dev/null || true
        /usr/share/ovn/scripts/ovn-ctl $(ovn_db_ssl_args /var/run/tls) \
            --ovn-northd-n-threads="${OVN_NORTHD_N_THREADS}" \
            restart_northd
        ovn-nbctl --no-leader-only $SSL_OPTIONS set-connection pssl:"${NB_PORT}":["${DB_ADDR}"]
        ovn-nbctl --no-leader-only $SSL_OPTIONS set Connection . inactivity_probe=${PROBE_INTERVAL}
        ovn-nbctl --no-leader-only $SSL_OPTIONS set NB_Global . options:use_logical_dp_groups=true
        set_nb_version_compatibility

        ovn-sbctl --no-leader-only $SSL_OPTIONS set-connection pssl:"${SB_PORT}":["${DB_ADDR}"]
        ovn-sbctl --no-leader-only $SSL_OPTIONS set Connection . inactivity_probe=${PROBE_INTERVAL}
    else
        if ! echo "$NODE_IPS" | tr ',' '\n' | grep '^'`echo "$DB_CLUSTER_ADDR" | sed 's/\./\\\./g'`'$'; then
            echo "ERROR! host ip $DB_CLUSTER_ADDR not in env NODE_IPS $NODE_IPS"
            exit 1
        fi
        /usr/share/ovn/scripts/ovn-ctl stop_northd
        ovn_db_pre_start nb
        ovn_db_pre_start sb

        nb_leader_addr=$(get_leader_addr nb)
        sb_leader_addr=$(get_leader_addr sb)
        set +eo pipefail
        is_clustered
        result=$?
        set -eo pipefail
        if [[ ${result} -eq 1  &&  "$nb_leader_addr" == "${DB_CLUSTER_ADDR}" ]]; then
            refuse_second_cluster
            ovn_ctl_args="$DEBUG_OPT
                $(ovn_db_ssl_args /var/run/tls) \
                --db-nb-cluster-local-proto=ssl \
                --db-sb-cluster-local-proto=ssl \
                --db-nb-cluster-remote-proto=ssl \
                --db-sb-cluster-remote-proto=ssl \
                --db-nb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-sb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-nb-addr=[$DB_ADDR] \
                --db-sb-addr=[$DB_ADDR] \
                --db-nb-port=$NB_PORT \
                --db-sb-port=$SB_PORT \
                --db-nb-use-remote-in-db=no \
                --db-sb-use-remote-in-db=no \
                --ovn-northd-nb-db=$(gen_conn_str 6641) \
                --ovn-northd-sb-db=$(gen_conn_str 6642)"
            # Start ovn-northd, ovn-nb and ovn-sb
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                start_nb_ovsdb -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnnb_local_config.db
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                start_sb_ovsdb -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnsb_local_config.db
            set_nb_version_compatibility
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                --ovn-manage-ovsdb=no --ovn-northd-n-threads="${OVN_NORTHD_N_THREADS}" start_northd
            ovn-nbctl --no-leader-only $SSL_OPTIONS set NB_Global . options:northd_probe_interval=${OVN_NORTHD_PROBE_INTERVAL}
            ovn-nbctl --no-leader-only $SSL_OPTIONS set NB_Global . options:use_logical_dp_groups=true
        else
            # get leader if cluster exists
            set +eo pipefail
            if [[ ${result} -eq 0 ]]; then
                t=$(echo -n "${NODE_IPS}" | sed 's/,/ /g')
                for i in ${t};
                do
                    nb_leader=$(ovndb_query_leader nb $i)
                    if [[ $nb_leader =~ "true" ]]
                    then
                      nb_leader_addr=${i}
                      break
                    fi
                done
                for i in ${t};
                do
                    sb_leader=$(ovndb_query_leader sb $i)
                    if [[ $sb_leader =~ "true" ]]
                    then
                      sb_leader_addr=${i}
                      break
                    fi
                done
            fi
            set -eo pipefail
            ovn_ctl_args="$DEBUG_OPT
                $(ovn_db_ssl_args /var/run/tls) \
                --db-nb-cluster-local-proto=ssl \
                --db-sb-cluster-local-proto=ssl \
                --db-nb-cluster-remote-proto=ssl \
                --db-sb-cluster-remote-proto=ssl \
                --db-nb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-sb-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR") \
                --db-nb-cluster-remote-addr=$(format_ovsdb_addr "$nb_leader_addr") \
                --db-sb-cluster-remote-addr=$(format_ovsdb_addr "$sb_leader_addr") \
                --db-nb-cluster-local-port=$NB_CLUSTER_PORT \
                --db-sb-cluster-local-port=$SB_CLUSTER_PORT \
                --db-nb-cluster-remote-port=$NB_CLUSTER_PORT \
                --db-sb-cluster-remote-port=$SB_CLUSTER_PORT \
                --db-nb-addr=[$DB_ADDR] \
                --db-sb-addr=[$DB_ADDR] \
                --db-nb-port=$NB_PORT \
                --db-sb-port=$SB_PORT \
                --db-nb-use-remote-in-db=no \
                --db-sb-use-remote-in-db=no \
                --ovn-northd-nb-db=$(gen_conn_str 6641) \
                --ovn-northd-sb-db=$(gen_conn_str 6642)"
            # Start ovn-northd, ovn-nb and ovn-sb
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                start_nb_ovsdb -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnnb_local_config.db
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                start_sb_ovsdb -- \
                --remote=db:Local_Config,Config,connections \
                /etc/ovn/ovnsb_local_config.db
            set_nb_version_compatibility
            /usr/share/ovn/scripts/ovn-ctl $ovn_ctl_args \
                --ovn-manage-ovsdb=no --ovn-northd-n-threads="${OVN_NORTHD_N_THREADS}" start_northd
        fi
    fi
fi

# Reclaim heap memory after compaction
# https://www.mail-archive.com/ovs-dev@openvswitch.org/msg48853.html
ovn-appctl -t /var/run/ovn/ovnnb_db.ctl ovsdb-server/memory-trim-on-compaction on
ovn-appctl -t /var/run/ovn/ovnsb_db.ctl ovsdb-server/memory-trim-on-compaction on

if [[ "$ENABLE_SSL" == "true" ]]; then
    bash /fabric/fabric-tls-reload.sh ovn-central &
fi

chmod 600 /etc/ovn/*
/fabric/fabric-leader-checker \
    --probeInterval=${OVN_LEADER_PROBE_INTERVAL} \
    --enableCompact=${ENABLE_COMPACT} \
    --electionTimer=${OVN_ELECTION_TIMER} \
    --remoteAddresses="${NODE_IPS}"
