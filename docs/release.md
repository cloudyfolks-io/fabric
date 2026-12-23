# Release

`.github/workflows/release.yaml` is the only release path. It builds and
pushes the images to `ghcr.io/cloudyfolks-io`, packages the Helm chart,
pushes it to `oci://ghcr.io/cloudyfolks-io/charts` and makes the GitHub
release. Nothing is released from a workstation.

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
Pull request CI builds the base image only when the base inputs change.
Other CI runs pull the published tags with `make pull-base`.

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

## Upgrade from v1.2.9 to v1.2.10

The numbers below come from kind clusters of three nodes, all of them masters,
on a shared and busy host. OVS stays 3.5.6 and OVN stays 25.03.4 at the same
commits, so no database schema changes.

### Before

- `helm upgrade` waits for the ovs-ovn rollout. It took about 45 s for each
  node and up to three minutes for three nodes. Give `--timeout` enough time for all
  nodes.
- This rollout is not guarded against a new ovs-ovn pod which crash loops,
  because the running pods have the old health check. It can reach a second
  node. Watch the first node. `ovsOvn.updateStrategy.maxSurge=0` with
  `maxUnavailable=1` holds a bad version on one node, with a longer traffic
  stop on each node.
- v1.2.9 can leave the old VLAN tag on a localnet port when the `vlan` of its
  subnet changes, for example when the subnet goes back to a Vlan which it used
  before. v1.2.10 moves such a port to the VLAN of its subnet when the new
  fabric-controller starts, and the subnet loses its network if the switches or
  the hosts still expect the old tag. Compare the `tag` of each
  port `localnet.<subnet>` with the `id` of the Vlan of that subnet. An `id` of
  0 means no tag, shown as `[]`.

  ```bash
  kubectl ko nbctl --columns=name,tag find logical_switch_port type=localnet
  kubectl get subnet -o custom-columns=NAME:.metadata.name,VLAN:.spec.vlan
  kubectl get vlan -o custom-columns=NAME:.metadata.name,ID:.spec.id
  ```

  Where they differ, make the network ready for the VLAN of the subnet, or set
  the `vlan` of the subnet to a Vlan which has the tag of the port.
- A NetworkPolicy rule with a port name opens nothing when the pods give that
  name more than one port number or protocol. Give such ports one number, or
  name the number in the policy.
- The base allow ACLs of security groups (ARP, neighbour discovery, DHCP) move
  from priority 2005 to 18484. A subnet ACL with a priority between 2006 and
  18483 no longer overrides them on the ports of a security group.
- The chart grants the rights to approve and sign certificate requests only
  with `features.enableOvnIpsec`.

### During

- `helm upgrade` replaces ovn-central, fabric-controller and fabric-cni at the
  same time, and ovs-ovn node by node.
- A new pod can wait up to 40 s for its network while the controller restarts.
- Long connections stopped for up to 1.9 s in two upgrades from v1.2.9.
  Upgrades from a later build of the 1.2 line reached 3.8 s, once on every
  connection of one node.
- A gateway which moves to a node that still runs v1.2.9 can have the long stop
  of v1.2.9, up to 17 s in tests. v1.2.9 also has the
  [gateway hold](#move-the-vpc-gateways-off-a-node-before-maintenance), but a
  planned move can stop traffic for about 7 s there.

### After

- With a node-local DNS address set, DNS traffic of a subnet which has a network
  policy or another ACL goes through conntrack. v1.2.9 drops the DNS replies to
  a pod whose policy has ingress rules.
- An IPv6 ECMP route or policy route takes all its next hops once
  ovn-controller runs the new version. Connections can move to another next hop
  at that time. The next hop depends on the source address only.
- A VPC with `bfdPort` orders the nodes of `bfd@<vpc>` by name. The active node
  can move once at the first sync. Without a node selector the members are the
  first three nodes by name which have an OVN chassis, so they can change too.

### Way back

Use `helm rollback`. A `helm upgrade` to the v1.2.9 chart runs its old
pre-upgrade hook, which fails when the daemons of a node are down. The rollback
took 90 s on three nodes, and long connections stopped for up to 1.9 s. While
it runs and afterwards, the faults of v1.2.9 are back: a restarting
ovn-controller can let denied connections through, a gateway restart can stop
traffic for 17 s, and the node-local DNS and IPv6 ECMP faults above return.

v1.2.10 sets `tag_request` on each localnet port with a VLAN tag, and v1.2.9
does not change it. After a rollback, a new VLAN id of a Vlan, or a new `vlan`
of a subnet, has no effect on the tag of these ports. Clear it on each of them:

```bash
kubectl ko nbctl --bare --columns=name find logical_switch_port type=localnet
kubectl ko nbctl clear logical_switch_port localnet.<subnet> tag_request
```

A change which was made before that needs the tag set by hand:
`kubectl ko nbctl set logical_switch_port localnet.<subnet> tag=<id>`.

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

## Managed health-check VIP rollback

Before rolling back to a controller without managed probe VIP cleanup, stop
creating new probes and drain the existing managed probes with the current
controller. Managed VIPs carry `fabric.cloudyfolks.io/probe-vip-users`.
Resolve pending allocations or remove their consumers, then wait for the
controller to clear terminating managed VIPs and their
`fabric.cloudyfolks.io/controller` finalizers. Leave finalizer removal to the
controller so it can release the corresponding IPAM reservations first.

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
  Service opts out or goes away. So does a probe VIP without
  `fabric.cloudyfolks.io/probe-vip-users`.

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

Fabric and its converters do not agree on what an omitted setting means.

- Fabric: `fabric.cloudyfolks.io/service_health_check` turns checks off only
  when it is the literal `false`. A missing, empty or other value leaves
  checks on for the IPv4 addresses of a `SwitchLBRule` or `RouterLBRule`
  frontend once it has backends. IPv6 frontends are never checked. A
  `LoadBalancer` parent forwards the annotation to its child only when it is
  not empty.
- Bedrock: a listener without `healthCheck` renders a direct rule with
  `service_health_check: "false"`. The Network API planner has no
  health-check field, so every listener it plans is rendered that way.

A listener that omits the setting in Fabric and is converted without one is
therefore switched from checked to unchecked. Fabric keeps its default: it is
what every existing listener that omits the setting runs with. Record the
intended setting of each listener and set it explicitly on both sides before
converting it.

Decision for fresh installs (December 2026): Fabric keeps "omitted means
checked", and Bedrock writes the annotation explicitly, `"true"` or `"false"`,
for every listener. `TestHealthCheckSettingContractOnEveryPath` pins the
contract for a `SwitchLBRule`, a `RouterLBRule`, a `LoadBalancer` with a VIP
or an EIP frontend, and a Service annotated directly: omitted and `"true"` are
checked, `"false"` is not, and every change reaches the generated Service.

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
  LoadBalancerPool in l2 mode still sets `nat-addresses=router` without the
  exclusion, which announces them as before.
- A setting written by someone else (a pool or an explicit address list) is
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
  nodes of that port: those of `bfdPort.nodeSelector`, or three nodes without
  a selector.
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
