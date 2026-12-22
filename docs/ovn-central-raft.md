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
3. Make sure that the other members have a leader and that it can reach them,
   then start it. It joins the existing cluster.
4. Kick the member it left behind, if `stale` reports one.

## When ovn-central refuses to start

At start the pod checks both databases. When it cannot repair one without
risking data, it exits with an `ERROR!` line, changes nothing and restarts in a
loop. Find the line with:

```bash
kubectl -n kube-system logs <ovn-central pod> -c ovn-central | grep -E 'ERROR|ovsdb-tool:'
```

The text below is for the northbound database. For the southbound one, use
`ovnsb`, `OVN_Southbound`, `sb` and port `6644` in place of `ovnnb`,
`OVN_Northbound`, `nb` and `6643`.

**With TLS (`ENABLE_SSL=true` on ovn-central), write `ssl:` in place of `tcp:` in
every raft address**, also in `create-cluster`. A member with a `tcp:` address
cannot form a cluster with members that use `ssl:`.

The shell commands on database files, `ovs-appctl` and `ovsdb-client` were run
against the Fabric image with OVS 3.5, on a three-member cluster over `tcp:`
in containers. The `kubectl` commands, the helper pod and TLS were not run.

### Work on the files of one master

The crashing pod runs no database server, so its files are not in use. Open a
shell on them with a helper pod on that node. It uses the host network, because
Fabric cannot connect a new pod while ovn-central is down:

```bash
image=$(kubectl -n kube-system get deploy ovn-central -o jsonpath='{.spec.template.spec.containers[0].image}')
kubectl -n kube-system apply -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ovn-db-helper
spec:
  nodeName: <node>
  hostNetwork: true
  restartPolicy: Never
  tolerations:
    - operator: Exists
  containers:
    - name: helper
      image: $image
      command: ["sleep", "3600"]
      securityContext:
        runAsUser: 0
      volumeMounts:
        - name: ovn
          mountPath: /etc/ovn
  volumes:
    - name: ovn
      hostPath:
        path: /etc/origin/ovn
EOF
kubectl -n kube-system exec -it ovn-db-helper -- bash
```

In that shell, **always copy the files first**, and run every later command
from the same directory:

```bash
cd /etc/ovn
d=recovery-$(date +%Y%m%d-%H%M%S); mkdir $d; cp -a ovn?b_db.* $d/
```

When you are done, give the files back to ovn-central:

```bash
chown -R 65534:65534 /etc/ovn
```

Then leave the shell, delete the helper pod, and delete the ovn-central pod of
that node so that it starts again at once.

### Kick a member before it joins as new

Several cases below remove the files of a member. Remove its old server ID
first, in the ovn-central pod of the leader (label `ovn-nb-leader=true`):

```bash
ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound
ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/kick OVN_Northbound "tcp:[<node IP>]:6643"
```

With TLS the address starts with `ssl:`. Use it as `cluster/status` prints it.

### Damaged member, healthy quorum, no usable header

```
ERROR! cannot rebuild OVN_Northbound without a raft header and peers; keeping /etc/ovn/ovnnb_db.db unchanged
ERROR! raft header /etc/ovn/ovnnb_db.hdr has an invalid cluster or server ID; keeping /etc/ovn/ovnnb_db.db unchanged
```

The database is damaged, and the header backup that would rebuild it is
missing or broken. The other members hold all data. Write a new header from the
damaged file, which keeps the server ID:

```bash
ovsdb-tool db-raft-header ovnnb_db.db > /tmp/hdr && cp /tmp/hdr ovnnb_db.hdr
```

The pod then rebuilds the database by itself. If `db-raft-header` fails, kick
the member (above) and remove its files, so that it joins as a new member:

```bash
rm ovnnb_db.db ovnnb_db.hdr
```

### Unreadable database

```
ERROR! /etc/ovn/ovnnb_db.db is not a readable OVN_Northbound database (found: none); keeping it unchanged
```

The start of the file is damaged, another file is in its place, or the file is
empty and `ovnnb_db.hdr` is missing. If the other
members are healthy and `ovnnb_db.hdr` exists, move the file away. The pod
rejoins from the header:

```bash
mv ovnnb_db.db $d/ovnnb_db.db.unreadable
```

Without a header, kick the member first and remove its files as above.

### Damaged member, no quorum

```
only 1 of 2 required nb peers are reachable
ERROR! no live nb cluster with quorum is reachable; keeping /etc/ovn/ovnnb_db.db unchanged
```

The member can only be rebuilt from a working cluster, and too few of the
others run. Bring them back, then delete this pod. It rebuilds itself. No file
command is needed.

If the other members are lost for good, recover from the best copy. Stop
ovn-central (`kubectl -n kube-system scale deploy ovn-central --replicas=0`),
open a helper on each master that still has files, copy them, and check each:

```bash
ovsdb-tool check-cluster ovnnb_db.db && echo check-ok
```

On the master with the newest copy that passes, turn it into a backup file and
continue with [Restore](#backup-and-restore):

```bash
ovsdb-tool cluster-to-standalone $d/ovnnb_db.backup ovnnb_db.db
```

Changes that only the lost members had are gone. If no copy passes, see the
next two cases for cutting a damaged record off a copy.

### Damaged single-node database

```
ERROR! cannot rebuild OVN_Northbound without a raft header and peers; keeping /etc/ovn/ovnnb_db.db unchanged
```

There is no other member to copy from. Restore from a backup if you have one.
If not, salvage the records before the damaged one. **Every change from the
damaged record on is lost.** The `ovsdb-tool:` line above the error gives a
byte offset. On a copy, cut the file in front of that record:

```bash
cp ovnnb_db.db $d/work.db
ovsdb-tool check-cluster $d/work.db
m=$(ovsdb-tool check-cluster $d/work.db 2>&1 | sed -nE 's/.* bytes starting at offset ([0-9]+) .*/\1/p')
n=$(grep -abo '^OVSDB CLUSTER ' $d/work.db | awk -F: -v m="$m" '$1<m{s=$1} END{print s}')
echo "cut at $n, records dropped: $(tail -c +$((n+1)) $d/work.db | grep -ac '^OVSDB CLUSTER ')"
truncate -s "$n" $d/work.db
ovsdb-tool check-cluster $d/work.db && echo check-ok
```

If the message is `parse error at offset N in header line` instead, use `n=N`.
If the check passes, or fails only with `all logs are empty`, make a new
database from the copy:

```bash
ovsdb-tool cluster-to-standalone $d/ovnnb_db.backup $d/work.db
rm ovnnb_db.db ovnnb_db.hdr
ovsdb-tool create-cluster ovnnb_db.db $d/ovnnb_db.backup "tcp:[<node IP>]:6643"
```

`all logs are empty` means that the cut removed every change since the last
compaction. What is left is the state at that compaction.

### Damaged tail on all members after a power cut

```
ovsdb-tool: syntax error: /etc/ovn/ovnnb_db.db: parse error at offset 20989 in header line "..."
ERROR! no live nb cluster with quorum is reachable; keeping /etc/ovn/ovnnb_db.db unchanged
```

or, with a last record that has its full length but wrong content:

```
ovsdb-tool: syntax error: /etc/ovn/ovnnb_db.db: 20 bytes starting at offset 21896 have SHA-1 hash ... but should have hash ...
ERROR! no live nb cluster with quorum is reachable; keeping /etc/ovn/ovnnb_db.db unchanged
```

Every member stopped in the middle of a write, so none can start and serve the
others. A last write that was only cut off (zeros, a part of a header line, or a
record whose body is short or ends in zeros) does not stop the start. Repair **every member**, each on its own helper.

For `parse error`:

```bash
cp ovnnb_db.db $d/work.db
n=$(ovsdb-tool check-cluster $d/work.db 2>&1 | sed -nE 's/.*parse error at offset ([0-9]+) in header line.*/\1/p')
echo "records after the damage: $(tail -c +$((n+1)) $d/work.db | grep -ac '^OVSDB CLUSTER ')"
```

This must print `0`. For `SHA-1 hash`:

```bash
cp ovnnb_db.db $d/work.db
m=$(ovsdb-tool check-cluster $d/work.db 2>&1 | sed -nE 's/.* bytes starting at offset ([0-9]+) .*/\1/p')
n=$(grep -abo '^OVSDB CLUSTER ' $d/work.db | awk -F: -v m="$m" '$1<m{s=$1} END{print s}')
echo "records from the damage on: $(tail -c +$((n+1)) $d/work.db | grep -ac '^OVSDB CLUSTER ')"
```

This must print `1`. A higher number means that the damage is not only at the
end: do not cut, and recover from the best copy (no quorum, above). Otherwise
cut the copy and install it:

```bash
truncate -s "$n" $d/work.db
ovsdb-tool check-cluster $d/work.db && echo check-ok && cp $d/work.db ovnnb_db.db
```

### Header does not match the file or the cluster

```
ERROR! raft header /etc/ovn/ovnnb_db.hdr does not belong to /etc/ovn/ovnnb_db.db; keeping both unchanged
ERROR! raft header cluster ID <old> does not match live cluster ID <live>; keeping /etc/ovn/ovnnb_db.db unchanged
```

Compare the file, the header and the running cluster:

```bash
ovsdb-tool db-cid ovnnb_db.db
ovsdb-tool db-sid ovnnb_db.db
grep -E 'cluster_id|server_id' ovnnb_db.hdr
```

and in the pod of the leader:

```bash
ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/cid OVN_Northbound
```

If `db-cid` equals the cluster ID of the leader, only the header is stale.
Replace it, and the pod rebuilds the database:

```bash
ovsdb-tool db-raft-header ovnnb_db.db > /tmp/hdr && cp /tmp/hdr ovnnb_db.hdr
```

If `db-cid` differs, the file is from another cluster (see "A master starts a
new cluster"). First make sure that the running cluster is the one with your
data, for example with `kubectl ko nbctl ls-list`. If it is empty or new, this
file can be the only good copy: do not remove it, stop ovn-central on every master
and recover from the best copy ("Damaged member, no quorum"). If the running
cluster is the right one, kick this node's address if the leader lists it, then:

```bash
rm ovnnb_db.db ovnnb_db.hdr
```

### First master without a database, no leader

```
ERROR! other masters run a nb cluster and this node has no nb database; not creating a second cluster, waiting for a leader to join
```

The other masters answer, but they have no leader yet. Usually an election is
running, and the pod joins at a later restart. If it stays like this, too few
members run for a majority: bring the missing ones back. If they are lost for
good, recover from the best copy (see "Damaged member, no quorum").

### New database while a cluster runs

```
ERROR! /etc/ovn/ovnnb_db.db is a new cluster that was never started, but another master already runs a nb cluster; keeping it unchanged
```

`create-cluster` was run on this master, and another master still serves the
database. Starting both would give two clusters. To keep the running cluster,
kick this node's address if the leader lists it, then remove the file, and the
pod joins:

```bash
rm -f ovnnb_db.db ovnnb_db.hdr
```

To restore the backup instead, stop ovn-central on every master first and follow
[Restore](#restore-after-losing-every-member) from step 1.

### First master, unusable header, no live cluster

```
ERROR! /etc/ovn/ovnnb_db.hdr is unusable, no live cluster is reachable and this node would create a new cluster; keeping it, remove it by hand only if no cluster exists
```

The first master has no database, and its header cannot rebuild one. Without
another member to join, it would start a second, empty cluster. Start
ovn-central on the other masters, then delete this pod. It joins them.

It can join under a new server ID, and then the leader lists two members with
its address. Kick the old one by server ID. The live ID is the one that this
pod reports:

```bash
# in the pod of the first master
ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/sid OVN_Northbound
# in the pod of the leader
ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound
ovs-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/kick OVN_Northbound <old server ID>
```

If no cluster exists on any master, [restore](#backup-and-restore) from a
backup. Only if there is none and you accept empty databases: stop ovn-central,
and on **every master** copy and then remove both databases and both headers.
Removing only one database leaves the other one without a quorum.

```bash
rm -f ovn?b_db.db ovn?b_db.hdr
```

### Other errors

These were not reproduced. `failed to create a clean ... member` and `failed to
install the rebuilt database` leave the original in place: check free space on
the node and delete the pod. `cannot determine the storage model` means that
`ovsdb-tool` cannot read the file: treat it as an unreadable database.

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

### Restore after losing every member

Stop ovn-central on all masters
(`kubectl -n kube-system scale deploy ovn-central --replicas=0`). Open a helper
pod (see "Work on the files of one master") on each master.

1. On every master, copy the files, then remove both databases **and both
   headers**. A header that stays makes the node try to rejoin the old cluster.

   ```bash
   cd /etc/ovn
   d=recovery-$(date +%Y%m%d-%H%M%S); mkdir $d; cp -a ovn?b_db.* $d/
   rm -f ovn?b_db.db ovn?b_db.hdr
   ```

2. On the first master in `NODE_IPS`, put the backup file in `/etc/ovn` (for
   example `kubectl cp`), and create the new cluster from it. With TLS
   (`ENABLE_SSL=true`), write `ssl:` in place of `tcp:`, or the other masters
   cannot join:

   ```bash
   ovsdb-tool db-name ovnnb_db.backup
   ovsdb-tool create-cluster ovnnb_db.db ovnnb_db.backup "tcp:[<node IP>]:6643"
   chown -R 65534:65534 /etc/ovn
   ```

   For SB, use `ovnsb_db.backup` and port `6644`, or leave it out: the SB then
   starts empty, ovn-northd rebuilds it from the NB, and ovn-controller
   registers every chassis again. `check-cluster` reports `all logs are empty` for the new file
   until the server has started. That is expected.

3. Scale ovn-central up again. The first master starts the new cluster and the
   others join it.
