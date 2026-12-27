# Release

`.github/workflows/release.yaml` is the only release path. It builds and
pushes the images to `ghcr.io/cloudyfolks-io`, packages the Helm chart,
pushes it to `oci://ghcr.io/cloudyfolks-io/charts` and makes the GitHub
release. Nothing is released from a workstation.

## Kubernetes version

Fabric needs Kubernetes 1.31 or newer: its CRDs check addresses with CEL
functions of 1.31. The chart (`kubeVersion`) and `install.sh` refuse an older
cluster.

## The kinds of the NAT and balancer rules

`OvnEip`, `OvnFip`, `OvnSnatRule`, `OvnDnatRule`, `SwitchLBRule`,
`RouterLBRule`, `Vip`, `LoadBalancerPool` and the `LoadBalancer` of
`fabric.cloudyfolks.io` are gone. The public network API
(`network.cloudyfolks.io`) replaces them. A cluster that has such objects
moves them with `netconvert`: `netconvert plan` writes a runbook with the order.

- Convert before the new `fabric-controller` starts. The controller reads
  existing `Vip` objects to reserve their addresses and `OvnEip` objects to
  recover router ports. It no longer reconciles the old rules, so other
  addresses need their public objects before the allocator starts.
- Keep the Service UIDs and status in the export. For each Service-owned
  `OvnEip`, the converter checks the original Service, its address assignment
  and the listeners of all Services sharing it. A failed allocation condition
  can hide an address that is still serving traffic. Repair the claim with
  the old controller, then stop it and regenerate the plan from a fresh export.
  Separate any floating IP or NAT rule using that same address before conversion.
  Keep `--enable-ovn-lb-svc=true` enabled. If the plan lists a Service with
  no explicit class, keep `--default-load-balancer-class=true` as well.
- The controller does not delete the rows of these objects. The headless
  Services of old balancer rules keep their frontends until somebody deletes
  them.
- `netconvert` blocks an `OvnDnatRule`. Delete it with the old controller, or
  accept that its `Load_Balancer` row stays.
- `helm upgrade` keeps the old CRDs. `netconvert cleanup -confirm` removes
  them with their objects, as the last step.

## Base image

`dist/images/Dockerfile` starts from `ghcr.io/cloudyfolks-io/fabric-base`.
The file `BASE_VERSION` holds the tag of that base image. The workflow
builds the base image from `dist/images/Dockerfile.base` and
`dist/images/Dockerfile.base-dpdk` when the registry has no image for the
tag in `BASE_VERSION`. It pushes these tags:

- `fabric-base:<BASE_VERSION>` for amd64 and arm64
- `fabric-base:<BASE_VERSION>-debug` for amd64 and arm64
- `fabric-base:<BASE_VERSION>-amd64-legacy`
- `fabric-base:<BASE_VERSION>-dpdk`

To ship a new base image, change `BASE_VERSION` in the same pull request as
the change to the base Dockerfiles. The next tag push or `workflow_dispatch`
run builds and pushes the new base tags before it builds the `fabric` image.

CI does not wait for a release. When a change to the base inputs is merged,
`.github/workflows/base-image.yaml` publishes `fabric-base:ci-<hash>`, where
`hack/base-image-tag.sh` makes the hash from the inputs. It builds the ones of
`main` again every week, because the Dockerfiles follow the OVS and OVN branches. Releases
never use these tags. CI pulls the tags of `BASE_VERSION`, or the `ci-` tags
when a release has not published them yet. It builds the base image only when
neither fits, which is the case in a pull request that changes the base inputs.

The base images build OVS branch-3.7 and OVN branch-26.03. The commits are
`OVS_COMMIT` and `OVN_COMMIT` in the base Dockerfiles, and the patches are in
`dist/images/patches`. The DPDK image builds with DPDK 25.11.2.

## Upgrade from OVS 3.5 and OVN 25.03

One `helm upgrade` of the chart makes this upgrade. It upgrades ovn-controller
on every node first and then the databases and northd, which is the order OVN
documents.

Back up first:

- Compact both databases on each ovn-central pod:
  `ovn-appctl -t /var/run/ovn/ovnnb_db.ctl ovsdb-server/compact`, and the same
  with `ovnsb_db.ctl`. OVN asks for it because it removes the STT tunnel type.
- Take an `ovsdb-client backup` of the NB and SB databases, see
  [ovn-central-raft.md](ovn-central-raft.md#backup-and-restore). A clustered
  database is converted without a backup. For a standalone database, `ovn-ctl`
  leaves a `<db>.backup<version>-<checksum>` file next to it.

Run the upgrade:

- Do not use `--atomic` or `--rollback-on-failure`. They roll every component
  back at once. See the way back below.
- Set `--timeout` long enough for the ovs-ovn rollout over all nodes and for
  ovn-central. The post-upgrade hook runs inside it.
- Do not add nodes during the upgrade. A new node has no hold, so its
  ovn-controller applies nothing until northd is upgraded.
- When the ovs-ovn DaemonSet uses `OnDelete`, do not use `--wait`. Helm 4 waits
  for the DaemonSet, and only the post-upgrade hook, which runs after the wait,
  replaces its pods. Use `--wait=hookOnly`.
- The pre-upgrade hook needs a running openvswitch container on every node. A
  retry, while ovn-central is still paused, goes on without a node which has
  none.
- The pre-upgrade hook skips a running pod whose Open vSwitch database does not
  answer, as behind a crash looping pod. That node gets no hold, so its new
  ovn-controller can apply nothing until northd is upgraded.
- A node which is down stops the pre-upgrade hook and the ovs-ovn rollout.
  Bring it back, or delete its Node object, and run `helm upgrade` again.

The order works like this:

1. The pre-upgrade hook sets `external-ids:fabric-hold-northd-match` in the
   Open vSwitch database of every node. A node with the hold starts its new
   ovn-controller with `ovn-match-northd-version=false`. A node which still runs
   the old image keeps `true`.
2. The chart pauses ovn-central and fabric-controller. ovs-ovn and fabric-cni
   roll.
3. The post-upgrade hook waits for ovs-ovn, resumes ovn-central and then
   fabric-controller. With `OnDelete`, it deletes the outdated ovs-ovn pods one
   node at a time.
4. When northd runs the version of every ovn-controller, the hook sets
   `ovn-match-northd-version=true` and removes the hold. Nothing restarts.

If the upgrade fails, ovn-central and fabric-controller can stay paused and the
nodes keep the hold. Correct the cause and run `helm upgrade` again.

The hooks and the pause exist only in `installMode: full` with
`ovsOvn.upgrade.enabled` and without `central.hcp.enabled`, and only for
`helm upgrade`. A tool which applies the output of `helm template` renders no
pause. Without them, for example with a hosted control plane, do the steps by
hand:

1. In every ovs-ovn pod:
   `ovs-vsctl set open . external-ids:fabric-hold-northd-match=true`
2. Upgrade ovs-ovn and wait until every node runs the new pod. When one release
   holds ovn-central too, keep the old images of ovn-central and
   fabric-controller with `--set central.image.tag=v1.2.9` and
   `--set controller.image.tag=v1.2.9`. With `OnDelete`, delete the ovs-ovn
   pods node by node.
3. Upgrade ovn-central, then fabric-controller: run `helm upgrade` without the
   two settings.
4. In every ovs-ovn pod:
   `ovs-vsctl set open . external-ids:ovn-match-northd-version=true -- remove open . external-ids fabric-hold-northd-match`

`helm upgrade --no-hooks` in `installMode: full` still pauses ovn-central and
fabric-controller. After step 2, resume them in this order, each with
`kubectl -n kube-system rollout resume deploy <name>`.

The chart does not upgrade an external OVN-IC server, whose schemas also change.

### What the test shows

`hack/upgrade-test.sh` runs the upgrade from v1.2.9 on a kind cluster of three
nodes under traffic. The times are the longest wait until every node sees a
change which is made during the upgrade. The last two columns hold the ovs-ovn
rollout for 60 s on each node (`NODE_PAUSE=60`), to stand for a region with more
nodes. "All at once" is the same images without the order. "All at once" is one
run without the rollout delay and two runs with it. "Nodes first" is three runs
without the delay, with Helm 4.2 and Helm 3.22, and one run with it.

| | all at once | nodes first | all at once, 60 s per node | nodes first, 60 s per node |
|---|---|---|---|---|
| new pod reachable from every node | 28 s | 21 to 26 s | 158 to 159 s | 21 s |
| Service backend change | 24 s | 2 to 8 s | 117 to 122 s | 5 s |
| network policy change | 7 s | 1 to 7 s | 50 to 124 s | 3 s |

Without an upgrade, a new pod takes 7 to 9 s and the other changes take about
1 s. All at once, the waits grow with the time of the node rollout, because a
node whose ovn-controller does not match northd applies no change.

With the nodes first:

- No denied connection succeeds.
- With `RollingUpdate`, a node restarts ovs-vswitchd once. Traffic of that node
  stops for up to 1.4 s and a long TCP connection pauses for up to 2 s. A restart
  of ovs-ovn without a version change does the same. Gateway and NAT traffic are
  not in these limits.
- With `OnDelete`, the old pod goes before the new one starts. In a run on a busy
  host, new connections of the node failed for up to 4.3 s and long ones paused
  for up to 6.8 s.
- In ten deletions of the ovs-ovn pod on the active gateway node of a VPC,
  SNAT and DNAT failed for new connections for up to 1.8 s and long
  connections paused for up to 3.6 s. The test did not move a gateway away
  first, see
  [Move the VPC gateways off a node before maintenance](#move-the-vpc-gateways-off-a-node-before-maintenance).
- One SNAT connection of a custom VPC pauses for up to 3.5 s in the first
  seconds of some runs, also all at once.
- One of the runs resets one inbound DNAT connection during the node rollout.
- In some runs a fabric-cni pod restarts once, because it starts while
  ovsdb-server on its node restarts.

A new ovs-ovn pod which crash loops stops the traffic of its node. The running
pods of v1.2.9 have a health check which lets the rollout reach every node, see
[ovs-ovn rollout](#ovs-ovn-rollout). With a memory limit of 25Mi, traffic of all
three nodes stopped for 263 s, until `helm upgrade` ran again with a correct limit.
That retry finished the upgrade. A second test stopped one node before another
`helm upgrade`: the pre-upgrade hook failed and changed nothing, and after the
deletion of its Node object the upgrade finished.

`hack/upgrade-test.sh --upgrade retry` runs the failed upgrade and the retry.

Not tested: the steps by hand, a hosted control plane, DPDK, a node which goes
down during the upgrade, KubeVirt VMs and live migration, TLS, IPv6, OVN-IC,
real network cards and switches, and databases of real size.

### Running workloads

From the sources of OVS and OVN, not from the test:

- The ovs-ovn restart also resets BFD on the tunnels of the node. The chart does
  not upgrade the gateway nodes in a chosen order.
- A new load balancer health check starts as offline, so a new backend gets
  traffic after its first successful probe.
- `ovs-vsctl` fails when ovs-vswitchd cannot apply a new port or bridge.

A node whose ovn-controller has the match on and another version than northd
keeps its old view of the network. It learns no new MAC address. If its ovs-ovn
pod or its host restarts in that state, ovn-controller installs no flows and the
workloads of the node lose the network until the versions match. The hold
prevents this state.

An LB affinity session can move to another backend once, when northd is
upgraded.

With a node-local DNS address set, DNS traffic of a subnet which has a network
policy or another ACL goes through conntrack. Without conntrack the policy
drops the DNS replies.

An IPv6 ECMP route or policy route takes all its next hops once ovn-controller
runs the new version. Connections can move to another next hop at that time.

### Way back

If the upgrade fails before ovn-central is resumed, `helm rollback` is enough.
Check both before the rollback:

- `kubectl -n kube-system get deploy ovn-central -o jsonpath='{.spec.paused}'`
  prints `true`.
- `ovn-northd --version` in every ovn-central pod prints the old version. A
  retry pauses an upgraded ovn-central again.

A rollback from a half-done `RollingUpdate` interrupts the node which has an old
and a new ovs-ovn pod, because its old openvswitch container restarts. In two
runs new connections of that node failed for up to 10.5 s, long connections
paused for up to 6.8 s, and the node saw a new pod after up to 49 s.

After ovn-central runs the new version, go back in two steps, ovn-central first:

1. `helm upgrade` with the new chart and `--set central.image.tag=v1.2.9`. The
   nodes keep the hold, because the versions stay apart.
2. `helm rollback` to the revision of v1.2.9.

With `OnDelete`, the rollback replaces no ovs-ovn pod and `--wait` does not
finish. Use `--wait=hookOnly` in step 2. Then delete the ovs-ovn pods node by
node, the gateway nodes last, and check `ovn-controller --version` in each new
pod.

After a rollback to v1.2.9, remove the hold on every node. A newer image which
is applied later without the hooks would keep the version match off:

    ovs-vsctl remove open . external-ids fabric-hold-northd-match

`hack/upgrade-test.sh --upgrade rollback` runs this way back. The restart of the
gateway node cuts inbound DNAT and outbound SNAT connections, see above. While
v1.2.9 ovs-ovn pods restart, a connection which a network policy denies can
succeed.

Leave a version with another OVN in these two steps also between later
releases. A single rollback puts the old ovn-controller on the nodes while the
new northd runs. An old ovn-controller cannot read the flows of a new northd.

In a clustered ovn-central the schema stays converted and the old northd works
on it. In a standalone ovn-central, restore the database backups before old
images start: the old `ovn-ctl` replaces a converted SB database with an empty
one.

## ovs-ovn rollout

A new ovs-ovn pod takes over the daemons of its node. When it crash loops,
that node has no traffic until a good version runs, and the rollout stops
there: the pod it replaces reports ready while the new pod exists, and a new
pod counts as available after 30 s.

Go back first, with `helm rollback` or with `helm upgrade` to a good version.
The pre-upgrade hook skips a pod whose database does not answer. Do not delete
the crash looping pod and do not restart its node before that. The DaemonSet
controller then no longer counts the node against `maxSurge` and can put the
bad version on a second node. With `ovsOvn.updateStrategy.maxSurge=0` and
`maxUnavailable=1` the bad version stays on one node also then, but every
upgrade stops the traffic of a node for longer, because the old pod stops
before the new one starts.

Not covered:

- The rollout which installs this health check, because the running pods still
  have the old one. Only `maxSurge=0` with `maxUnavailable=1` holds it.
- The `ovs-ovn-dpdk` DaemonSet. Only the 30 s apply to it.
- `OnDelete`. The post-upgrade hook replaces the pods and goes to the next node
  as soon as the new pod is ready. It does not wait the 30 s. Only a pod which
  never gets ready stops it. A version which crashes after that reaches every
  node.

## x86 E2E gate rollout

1. Drain gate and dispatcher runs from the old revision, including queued
   retries. Do not rerun old workflow revisions during rollout.
2. Install `.github/workflows/x86-e2e-invalidate-v1.yaml`, its control code,
   the verifier, gate and sender together on `main`. Enable the v1 workflow.
3. Only then create numeric release branches from upgraded code, or upgrade an
   existing release through its normal PR checks. The release selection check
   and push sender verify the active v1 receiver on `main`. An old release
   sender still addresses its old gate; installing a receiver cannot redirect it.

Keep the v1 endpoint and verifier available until all v1 senders are retired.
Install the receiver with optional `pushedRef`, `pushedSHA` and `forcedPush` inputs on
`main` before enabling senders that include them. Earlier v1 senders omit
these inputs; the upgraded receiver still checks the current branch tip.
The pre-v1 `baseRefresh` endpoint checks that tip too. The push-aware sender
and release selector require the `--push-runtime` receipt. At one pinned
default-branch revision, the verifier checks the exact Git blobs for the
workflow (including input declarations, checkout and invocation), handler,
and its three repository imports. A schema-only verifier cannot issue this
receipt. The new verifier still serves the no-argument receipt to old callers
when the installed files match. New senders pass the verified revision in
`verifiedReceiverSHA`; the receiver checks its own workflow SHA before invoking
the handler. If `main` moved between verification and dispatch, rerun the
base-update sender against the new receiver. Earlier v1 senders omit this input.

Before changing any pinned file, qualify the complete replacement set. Deploy
verifiers accepting both complete sets on `main` and enabled release branches
before switching the receiver on `main`. Retire the old set after rollout.
Upgrade schema-only release senders before relying on the stronger check.
For a delayed delivery on the same branch, keeping a newer success requires
proof that the current tip descends from the pushed revision. After an
ambiguous force-push, authorize again for the current target.
Introduce incompatible changes under a new endpoint version.

If the receiver was disabled or rollout was interrupted, restore it first,
then rerun the failed base-update sender to reconcile existing fixed checks.
Upgrade the branch-bound executor and catalog on each release before accepting
fresh approvals there.

## Health-check source address

The controller probes the backends of a rule Service from one address per
Subnet and records it in the annotation
`fabric.cloudyfolks.io/health_check_source` of that Subnet. It releases the
address when the Subnet is deleted and no health check refers to it.

The controller reconciles no `Vip`. It takes the address of a `Vip` which is
named like the Subnet into that record, so a running health check keeps its
source. It reserves the addresses of the other existing `Vip` objects and keeps
their switch ports. A reserved address counts as used, so a Subnet waits for its
`Vip` objects before it is deleted. It releases the `Vip` which is named like the
Subnet by itself, once no health check refers to the Subnet.

The controller does not remove the finalizers of a `Vip`. To delete one, remove
its finalizers by hand. The controller releases its address when it next counts
the addresses of the Subnet, and at the latest at its next start.

A controller of v1.2.x does not read the annotation. After a rollback it probes
from the `Vip` of the Subnet, and creates one with another address when there is
none.

## Allowed address pairs by Vip name

The controller ignores the pod annotation `fabric.cloudyfolks.io/aaps`, and it
does not update `virtual-parents` of the switch port of a `Vip`. A `Vip` with a
`selector` no longer follows its pods. A `PrivateIP` with holders replaces this.

For an offline conversion, pass `netconvert plan -config FILE` the `data` map
of the destination `kube-system/fabric-network-config` ConfigMap in YAML or JSON.
The plan checks transit, address reservations and port security with those values.
Without that file it uses the defaults of a fresh Fabric install. Review the
platform namespaces before applying the plan. A workload cannot grant its own
namespace an exemption.

An operator can list exact existing Subnet ranges in `retained-subnet-cidrs`.
The adopted router must already have the range on a switch. This does not let
tenants allocate new Subnets outside policy or use the platform or router links.
For a router with no Subnets, the planner selects usable ranges from its SNAT
rules. Shared services still translate their private source ranges independently.
The plan blocks conflicting SNAT addresses and peering links whose two existing
addresses cannot be kept on one IPv4 /30.

For a converted gateway or floating IP, the controller checks the old router
and translation against OVN before adopting or retiring an unowned NAT row.
If the same tuple appears twice, a row belongs to multiple routers, or it
carries a policy the old controller did not create, the controller reports
`AddressInUse` and leaves the transaction unapplied. Check the conflicting
rows and their owners before retrying the migration.

`netconvert` makes a `PrivateIP` of each `Vip` which is not named like its
Subnet, with the address and MAC of the `Vip`. Its holders are the virtual
machines and pods whose living pods name the `Vip`. Read `Skipped` in the plan:

- A stopped virtual machine runs no pod, so it is no holder.
- A pod which does not match the `selector` of the `Vip`, or names a `Vip`
  without `spec.namespace`, is no holder.

Add to `spec.holders` each of them which needs the address.

Follow the order of the runbook in the plan. While the controller is in dry run,
a port security update keeps the address on the pods which are virtual parents
of the `Vip` port. After that, the holders of the `PrivateIP` decide. Without the
`PrivateIP` objects, the next port security update removes the address from a pod
with port security, and the traffic of that address stops.

## Load balancer frontend ownership

Every Service that programs a frontend (`address:port`) on an OVN
`Load_Balancer` row records itself in that row's `external_ids`:

    fabric.cloudyfolks.io/vip-owner/<address:port>/<namespace>/<name> = <uid>|<flags>|<backends>

The row fixes the VPC, protocol and session affinity, so a record is scoped to
all of them. The frontend holds the backends of all recorded Services. A
Service withdraws only its own record; the frontend, its health check and the
`ip_port_mappings` of its backends go away with the last record. A health
check that the controller created or took over for a recorded Service carries
`fabric.cloudyfolks.io/vip-owner-managed=<Load_Balancer UUID>`.

Rows without these markers are never deleted by the controller, whatever
their name, address or port:

- A frontend that predates the records gets one when its Service next has
  backends and is reconciled. The controller reconciles all Services at start.
- A frontend whose Service was deleted, or lost all backends, before the
  upgraded controller reconciled it keeps its old backends and has no record.
  Garbage collection no longer removes frontends by address and port. Remove
  such a frontend by hand after checking that nothing uses it.
- An existing health check is marked only when a live Service asks for a
  check on exactly that row and frontend. An unmarked check stays when that
  Service opts out or goes away.

Rolling back to a controller without the records leaves the records in
place. That controller rewrites frontends without updating them. Before
rolling forward again, delete the `fabric.cloudyfolks.io/vip-owner/` keys from
the `Load_Balancer` rows, or accept that a record of a still-existing Service
may add its recorded backends to a shared frontend until that Service is
reconciled. Records of Services that no longer exist are removed by garbage
collection at start.

v1.2.7 and v1.2.8 can attach two health checks of one frontend to a row,
and their startup garbage collection exits when it has to delete such a frontend.
Garbage collection at start therefore keeps one check per frontend on
every row, the one marked for the row first, and detaches the others.
Before rolling back to v1.2.7 or v1.2.8, let the newer controller finish one start
(`finish to gc load balancers` in its log), then check that no row has
two checks for one `vip`. This prints nothing when the rollback is safe:

    for lb in $(ovn-nbctl --bare --columns=name list Load_Balancer); do
      for hc in $(ovn-nbctl --bare get Load_Balancer "$lb" health_check | tr -d '[],'); do
        ovn-nbctl --bare get Load_Balancer_Health_Check "$hc" vip
      done | sort | uniq -d | sed "s|^|$lb |"
    done

A health check marked for another row that still references it is left
to that row. A marked check is detached, not deleted: OVSDB removes it
with its last reference.

Two things are not covered by the records and need a decision before shared
frontends are relied on:

- `ip_port_mappings` has one value per backend address on a row. Two users
  that want different values for one backend address (a health-check source
  and the local-backend masquerade source, for example) overwrite each other.
- The controller is the only writer it knows about. A claim or release is one
  transaction against the row it read, serialized per row inside one
  controller process, without an OVSDB `wait` on the row.

## Health-check default

`fabric.cloudyfolks.io/service_health_check` turns the checks of a Service off
only when it is the literal `false`. A missing, empty or other value leaves
them on for the native load balancer's allocated ingress addresses and for
verified Service VIPs once the Service has backends, if at least one of
these addresses is IPv4. So on dual stack the
IPv6 addresses are checked too. A frontend with only IPv6 addresses is never
checked. A public `LoadBalancer` says it for each listener in
`healthCheck.enabled`, and `netconvert` sets it to `false` where the old
object had the annotation `false`.

The native allocator records the Service UID, addresses, VPC and listeners in
the `fabric.cloudyfolks.io/LoadBalancerAllocated` condition. An edit that
conflicts with a shared listener cannot add backends to that listener.
Fabric keeps the reservation for the previous port but stops forwarding
when the Service no longer declares that port. Restoring it lets Fabric
reconcile its current backends. Cleanup uses the VPC recorded at allocation
even if a Service update removes the VPC annotation.
If another controller replaces an assigned ingress address, Fabric keeps
the old reservation until it withdraws its OVN frontends. It leaves the
other controller's ingress entries in place.
`fabric.cloudyfolks.io/LoadBalancerReady` reports the latest attempt. A
failed move can leave Ready false while the previously assigned address
still serves traffic. On upgrade, Fabric recognizes a successful legacy
assignment that names the ingress addresses and the pool or external network.

A requester cannot allocate an address by setting `router_lb_vip` or
`switch_lb_vip`. Where the native allocator or tenant policy applies,
legacy headless Services retain only the frontends that OVN records for
the same Service UID.
For a checked ClusterIP, set the annotation to the address Kubernetes
assigned to that Service.

## Gateway failover announcements

The switch port that connects a VPC router to an external subnet gets
`nat-addresses=router` and `exclude-lb-vips-from-garp=true` when the VPC has
no dynamic routing (l2 mode). After a gateway failover, ovn-controller on the
new gateway chassis then sends gratuitous ARPs for the EIP, FIP and SNAT
addresses as well as for the router port address. Upstream routers and ToR
switches learn the new location at once.

- Existing routers get the options at the first VPC sync after the upgrade.
- VPCs with dynamic routing are not changed: BGP announces their addresses.
- Load balancer addresses attached to the router are not announced. A
  Service of type LoadBalancer on an ExternalNetwork announced by L2 still sets
  `nat-addresses=router` without the exclusion, which announces them.
- A setting written by someone else (L2 load balancer addresses or an explicit address list) is
  left as it is. Turning the announcement off removes only the pair above.
- A distributed FIP is announced with its own MAC from the chassis that hosts
  its port, the same place that answers ARP for it today.
- A provider bridge lets the patch port to `br-int` take a learned MAC back at
  once. Another port takes a MAC over only after the entry was idle for 10 s,
  so a frame that a hairpin switch sends back does not move it.
- This also covers the frames of local pods on an underlay subnet, which use
  the same patch port. A pod without port security that sends with the MAC of
  the physical gateway takes that MAC on its node at once. Turn on port
  security for pods that you do not trust.

Check on real switches: the hardware test T9 in the datacenter readiness plan.

## Gateway failover on provider uplink loss

OVN picks the active gateway chassis of a VPC with BFD between the chassis
over the Geneve tunnels. The tunnels run on the management network, so a
gateway node that loses only its provider uplink stayed the active gateway
and its EIP, FIP and SNAT addresses black-holed.

fabric-daemon now samples every second the carrier of the interface of each
provider network ready on its node (the `<pn>.provider-network.cloudyfolks.io/interface`
label) and sets the node label `<pn>.provider-network.cloudyfolks.io/uplink_down=true`
at the first sample without carrier. It removes the label after the carrier
has been back for 10 s, so a flapping link does not move the gateways back
and forth. The controller gives a node with that label the lowest gateway
priority on every external subnet whose VLAN belongs to that provider
network, and OVN moves the gateway to the next node; the new gateway sends
the gratuitous ARPs of the section above. The node stays a member, so when
every gateway node lost its uplink nothing changes.

Limits:

- Only the carrier is checked. A Linux bond has a carrier while one of its
  links has one (set `miimon`), and a VLAN interface follows its lower
  device. A link that is up but does not forward (VLAN removed from the
  trunk, a switch that keeps the port up, a wrong LACP partner) is not
  detected.
- An interface that is not a kernel network device (DPDK) is not checked.
- Recovery moves the gateways back to their usual node, which is a second
  short interruption: OVN gateway priorities are preemptive.
- VPCs with `enableBfd` (dynamic routing with ECMP) keep their members as
  they are: BGP withdraws the routes of a node that lost its peers.
- Distributed FIPs are served by the chassis of their VM, not by the
  gateway, and do not move.
- Detection takes up to 1 s, then the label, the VPC sync, northd and
  ovn-controller: measure the total on real switches (S1-27 of the switch
  simulation plan).

## Move the VPC gateways off a node before maintenance

Move the external gateways away before you restart `ovs-ovn` on a gateway node,
drain it or reboot it. A drain alone does not move them, and it does not stop
`ovs-ovn`. Another external gateway node must be Ready.

1. Hold the gateways off the node. Any value except `not-ready` keeps the hold
   until you change it.

   ```bash
   kubectl label node <node> fabric.cloudyfolks.io/gateway-hold=maintenance
   ```

2. Wait until the chassis of the node lists no `cr-` port other than the ones
   that the hold does not move (see the list below).

   ```bash
   kubectl ko sbctl show
   ```

3. Do the maintenance.
4. Give the hold to `fabric-daemon`. It removes the label after the node has
   been able to carry gateways for `--gateway-ready-hold` (30 s), and the
   gateways move back.

   ```bash
   kubectl label node <node> fabric.cloudyfolks.io/gateway-hold=not-ready --overwrite
   ```

The hold does not move:

- The gateways of a router port with BFD sessions (a VPC with `enableBfd`),
  whose priorities follow those sessions. Their `cr-<vpc>-<subnet>` ports stay.
- The BFD port of a VPC with `bfdPort`. Its `cr-bfd@<vpc>` port stays on the
  nodes of that port: those of `bfdPort.nodeSelector`, or without a selector
  the first three nodes by name which have an OVN chassis.
- A centralized subnet gateway of the default VPC (`gatewayNode`).
- A distributed FIP, which its VM's node serves.

A restart of `ovs-ovn` on the active gateway without the hold moves the gateway
to another node and back.

## Cut a release

1. Set the new version in `VERSION`, for example `v1.1.0`.
2. Run `make sync-version`. It copies `VERSION` into the chart image
   tags, the chart version, the chart appVersion and the CRD subchart
   version. `make verify-version` runs in CI and fails when they drift.
   Then run `helm-docs` in `charts/fabric` to regenerate `README.md`
   from `values.yaml`. CI does not check the chart README.
3. Commit both changes and merge them to `main`.
4. Push the tag: `git tag v1.1.0 && git push origin v1.1.0`.

The tag push starts the workflow. It refuses to publish when the chart
version does not match the tag.

## Test build

Run the workflow with `workflow_dispatch` to build and push a
`dev-<short sha>` image and a `0.0.0-dev-<short sha>` chart. This makes
no GitHub release and no tag.
