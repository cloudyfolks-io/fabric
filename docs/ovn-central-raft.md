# ovn-central raft operations

ovn-central runs the OVN NB and SB databases as two raft clusters, one member
per master in `NODE_IPS` of the `ovn-central` Deployment. Fabric never removes
a member by itself. This page lists the checks and the steps for the cases
that need an operator.

In the pod, `/etc/ovn` is the host directory `/etc/origin/ovn`. It holds the
database files (`ovnnb_db.db`, `ovnsb_db.db`) and the raft header backups
(`ovnnb_db.hdr`, `ovnsb_db.hdr`) that the leader checker writes on every probe.

## Check the clusters

```bash
kubectl ko nb status     # cluster/status of OVN_Northbound on the leader
kubectl ko sb status
kubectl ko nb stale      # stale members of OVN_Northbound, changes nothing
kubectl ko sb stale
```

A healthy cluster on 3 masters lists 3 servers under `Servers:`, one of them
the leader, and every member reports the same `Cluster ID`. Compare the
`Cluster ID` on every master: a different ID means a second cluster was
bootstrapped (see "A master starts a new cluster" below).

`stale` reports two kinds of member:

| Reason | Meaning |
|---|---|
| `not-configured` | Its address is not in `NODE_IPS`: a master that was removed or replaced, or a master whose IP changed. |
| `replaced` | Another member uses the same address, and this one is not the server that runs there now (its ID is not the `cluster/sid` of a running ovn-central pod). The database of that master was wiped and it joined again under a new server ID. |

A configured member that is only down (node powered off, pod pending) is not
stale. Do not kick it: it rejoins when it comes back.

A stale member counts towards the quorum. With 3 live members and 1 stale
member, the cluster has 4 members and needs 3 for a majority, so one more
failure stops all writes. Remove stale members as soon as they appear.

## Remove a stale member

```bash
kubectl ko nb kick <address>   # for example ssl:[10.0.0.12]:6643
kubectl ko sb kick <address>
```

`stale` prints the full command for each member: by address for a
`not-configured` member, by server ID for a `replaced` one. Kick one member at a time,
and wait until `kubectl ko nb status` no longer lists it before the next one.
Run both NB and SB: they are separate clusters.

For a `replaced` member, use the server ID, not the address: the address is
shared with the live member.

## Replace a master

1. Drain the old master. The `ovn-central` PodDisruptionBudget lets one
   member go at a time.
2. Update the master list (`NODE_IPS` of `ovn-central`, which Bedrock sets
   from the master IPs) and the replica count, so that the new master gets a
   pod.
3. When the new pod is running, `kubectl ko nb status` lists 4 servers. Kick
   the old master with the address that `kubectl ko nb stale` reports as
   `not-configured`, then the same for `sb`.
4. Check that both clusters list 3 servers with one leader.

## A master's IP changes

The pod exits at start while its new IP is not in `NODE_IPS`, and its
database still names the old address. Handle it as a replacement: update
`NODE_IPS`, kick the old address from the leader, wipe `/etc/origin/ovn` on
that master so it joins again with the new address, and restart its
ovn-central pod.

## A master's database is lost or wiped

- Only `ovn*_db.db` lost, `ovn*_db.hdr` kept: the pod rejoins with its old
  server ID from the header. Nothing to do.
- Whole `/etc/origin/ovn` wiped: the pod joins as a new member under a new
  server ID. `stale` then reports the old ID as `replaced`; kick it by server
  ID.

## A master starts a new cluster

The first master in `NODE_IPS` creates a new cluster when it has no database
and cannot reach any other member at start. Wiping `/etc/origin/ovn` on that
master while the others are unreachable therefore produces a second cluster
with a different `Cluster ID`. To recover:

1. Scale the pod of that master down, or delete it and keep it from starting.
2. Wipe `/etc/origin/ovn` on that master again.
3. Make sure it can reach at least one other member, then start it. It joins
   the existing cluster.
4. Kick the member it left behind, if `stale` reports one.

## Election timer

The Fabric image uses a 5000 ms raft election timer (OVN upstream uses
1000 ms). Set `central.electionTimer` (milliseconds) to change it. The leader
checker on the leader moves the timer one step per probe, at most doubling it
each time, and the value is kept in the raft log. `0`, the default, keeps the
current timer. Check the result with `kubectl ko nb status`
(`Election timer:`).

## Backup and restore

`kubectl ko nb backup` and `kubectl ko sb backup` convert the database file of
the leader into a standalone file and copy it to the current directory.

For scheduled backups, take a consistent online snapshot from the leader
instead:

```bash
# in the ovn-central pod labelled ovn-nb-leader=true
ovsdb-client backup unix:/var/run/ovn/ovnnb_db.sock OVN_Northbound > ovnnb_db.backup
# in the ovn-central pod labelled ovn-sb-leader=true
ovsdb-client backup unix:/var/run/ovn/ovnsb_db.sock OVN_Southbound > ovnsb_db.backup
```

From outside the pod, connect to the NB and SB ports of the leader
(`ssl:<ip>:6641` and `ssl:<ip>:6642` with TLS, using `--private-key`,
`--certificate` and `--ca-cert` with the key, certificate and CA that
ovn-central mounts at `/var/run/tls`; `tcp:` without).
The output is a standalone database. Check a backup with
`ovsdb-tool db-name` and `ovsdb-tool show-log`.

To restore after losing every member, stop ovn-central on all masters, create
a new cluster from the backup on the first master
(`ovsdb-tool create-cluster /etc/ovn/ovnnb_db.db ovnnb_db.backup <local raft address>`,
the same for SB), remove `/etc/origin/ovn` on the other masters and start
them so they join. The SB can also be left empty: ovn-northd rebuilds it from
the NB, and ovn-controller registers every chassis again.
