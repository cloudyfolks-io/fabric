# Dynamic routing

A VPC with `spec.dynamicRouting.enabled` advertises its EIPs to the
physical network over BGP. OVN writes the routes of the VPC into the
Linux routing table `vrfId` on the chassis that binds the external
gateway LRP. The `fabric-frr` agent on that chassis renders the FRR
configuration that redistributes the table into one BGP session set.

## What the agent renders

The agent renders one `router bgp <localAsn>` instance per node. Inside
its `address-family ipv4 unicast` it writes one line per VPC:

```
redistribute table-direct <vrfId> route-map KUBE-OVN-NH-<vpc>
```

`table-direct` reads the kernel table with id `vrfId` directly. FRR
never installs the routes of that table into the default table and
never creates a BGP instance per VRF. Adding or removing a VPC changes
one line and applies with `frr-reload.py`. The FRR container never
restarts for a configuration change, so the BGP sessions of the other
VPCs on the chassis stay up.

The route-map `KUBE-OVN-NH-<vpc>` sets the next hop of every route of
the VPC to the address of the external gateway LRP of that VPC. The
peer then forwards traffic for an EIP to the LRP of the owning VPC.

The outbound route-map `KUBE-OVN-OUT` permits the entries of
`spec.advertiseFilter` on the BgpConf, the CIDR of every subnet behind
a load balancer pool with `announce: bgp`, and the CIDR of every subnet
that a `nat` type OvnEip draws from. The pool and EIP subnets enter the
prefix-list as `ge 32 le 32`, so only host routes leave the chassis.

A VPC with dynamic routing and one external subnet, the default
external subnet or one entry in `spec.extraExternalSubnets`, advertises
through the LRP of that subnet. A VPC with more than one entry in
`spec.extraExternalSubnets` names the subnet whose LRP is the BGP next
hop in `spec.dynamicRouting.externalSubnet`. The controller rejects
more than one entry without that field, and rejects a field value that
is not one of the entries. The agent takes the LRP of the named subnet
and skips the VPC with a warning when `status.externalPorts` of the VPC has
no address for that LRP, or
when no subnet is named and the VPC carries more than one gateway LRP.

`vrfId` must be at or below 65535. That is the highest table id
`table-direct` addresses. The controller rejects a higher value.

The agent does not import routes from the peer into the VPC tables.
Egress traffic of a VPC follows the static routes of the VPC through
the external subnet gateway. A VPC that needs a route to a prefix
behind the peer declares it in `spec.staticRoutes`.

## NAT gateway ports

A VPC with `spec.dynamicRouting.externalSubnet` carries one distributed
gateway LRP per external subnet. northd resolves the gateway port of a
NAT rule that names none by the LRP whose network holds the external
IP of the rule. An EIP of a routed VPC is drawn from a pool subnet that
is not attached to the router, so no LRP network holds it, and northd
marks the rule invalid: it renders no NAT flows and no `Advertised_Route`
row for it, and logs `Unable to determine gateway_port for NAT with
external_ip`.

The controller therefore writes `gateway_port` on every `dnat_and_snat`
row of an OvnFip and every `snat` row of an OvnSnatRule of such a VPC.
The value is the LRP `<vpc>-<externalSubnet>`, the same LRP that
carries the BGP next hop. The controller requeues the rule until that
LRP exists, and sets the column on an existing row at the next
reconcile of the rule. An OvnDnatRule is a load balancer, not a NAT
row, and needs no gateway port. A VPC without dynamic routing, or
without `externalSubnet`, keeps `gateway_port` empty and leaves the
choice to northd.

## Where each redistribute mode lands

The controller does not set `dynamic-routing-redistribute` on the
logical router. It sets the option on each LRP of the router. The
`nat` and `lb` modes go on the LRPs of the subnets of the VPC. The
`static` and `connected` modes go on every LRP, the external gateway
LRP included. A VPC that carries no subnet therefore advertises no
EIP and no VIP.

northd advertises through an LRP that carries the `nat` or `lb` mode
the NAT addresses and the load balancer VIPs of every router that
shares the peer logical switch with that LRP, so the external gateway
LRP of a VPC would carry the EIPs of every other VPC on the shared
external switch. FRR keeps one BGP route per prefix across all
`table-direct` tables, so a prefix that two tables hold leaves BGP as
soon as either table is flushed, and a gateway node that loses one VPC
would withdraw the EIPs of the other.

## Router id, BFD timers and password

Every node that a BgpConf selects runs its own BGP speaker and needs its
own router id. The agent of a node takes, in order:

1. the annotation `fabric.cloudyfolks.io/bgp_router_id` on the Node;
2. `spec.routerId`, only on the node that owns that address;
3. the IPv4 `InternalIP` of the node.

A `spec.routerId` that is not an address of the node is ignored, and
the node entry in the BgpConf status says so. The agent cannot see the
other nodes, so two annotations with the same value are not detected:
give each node its own.

`spec.bfd` sets the timers of every peer with `bfd: true`:

| Field | Range | FRR default |
|---|---|---|
| `spec.bfd.detectMultiplier` | 2-255 | 3 |
| `spec.bfd.receiveIntervalMs` | 10-60000 ms | 300 |
| `spec.bfd.transmitIntervalMs` | 10-60000 ms | 300 |

The agent renders them into one FRR BFD profile, `KUBE-OVN-BFD`, and
points the peers with BFD at it. Without `spec.bfd` it renders plain
`neighbor <peer> bfd`, as before. A field left out keeps the FRR
default. The peer detects a failure after about
`detectMultiplier x max(local transmit, peer receive)`.

`spec.password` is the TCP-MD5 key of every peer. It must be one word of
at most 80 bytes without white space or control characters: FRR takes
one word and Linux refuses a longer key. The agent rejects any other
value, and the node status of the BgpConf reports it without the
password. The password is stored in the BgpConf itself, which is
cluster scoped: limit who may read `bgp-confs`. The agent writes it to
`frr.conf` with mode 0600, and the reload script redacts it from the
errors it reports.

`spec.passwordSecretRef` names a Secret with the password instead, so
that the BgpConf does not hold it. It wins over `spec.password`. The key
is `password` unless `key` names another one. The chart lets the agent
get the Secrets of the namespace of Fabric, so the Secret lives there.
The agent reads it on every reconcile. While it cannot read it, the node
keeps the configuration it has and its status says why.

## BGPConfiguration

The `BGPConfiguration` of `network.cloudyfolks.io` is the public form of
a BgpConf. Fabric writes the BgpConf of the same name, or the one that
the annotation `network.cloudyfolks.io/record-name` names, and copies
its node status back. `spec.passwordRef` is the only way to set a
password, and there is no router id: set the annotation on the Node. An
existing BgpConf that Fabric takes over keeps its `routerId`. One that
holds a password is not taken over until `spec.passwordRef` names a
Secret. One that has a `nodeSelector` is not taken over until the
configuration sets `spec.nodeSelector`.

`spec.passwordRef` must name a Secret in the namespace of Fabric. A
configuration without `spec.nodeSelector` selects no node. The status
lists only the nodes that `spec.nodeSelector` matches, and the
configuration is not Ready while none of them reports.

## Host tables

`spec.redistributeTables` on the BgpConf lists kernel routing tables
of the node that the agent redistributes in the default VRF, without a
next-hop rewrite: FRR advertises their routes with the node as the
next hop. The advertise filter still decides what leaves the node, so
a table entry outside the filter advertises nothing.

The tables carry addresses that an external manager writes on the node
that owns them. kube-vip in routing-table mode is the shape this is
for: it writes the VIP of a LoadBalancer service into a table on the
elected node, the agent advertises the /32 from that node, and the
peer moves the VIP when the election moves. A table id must stay
outside the vrfId of every routed VPC and outside the kernel's
reserved tables 253-255; the agent rejects the configuration
otherwise.

## VRF devices and `maintainVrf`

Leave `maintainVrf` at its default, `false`, on a VPC that the agent
advertises. ovn-controller then writes the routes of the VPC into the
plain kernel table `vrfId` and no VRF device exists. FRR follows every
route add and delete in such a table, so an EIP appears on the peer
when it is created and disappears when it is withdrawn or when the
gateway LRP moves to another chassis.

`maintainVrf: true` makes ovn-controller create a VRF device that owns
table `vrfId`. zebra then files the routes under that VRF, and
`table-direct` only copies them once, when the line is configured: a
route added or removed later never reaches BGP (`zebra/redistribute.c`,
`zebra_redistribute_is_table_direct`). The agent therefore skips a VPC
whose VRF device exists on the chassis and logs a warning that names
the device. Set `maintainVrf: true` only for an external FRR that runs
one BGP instance per VRF with `redistribute kernel`.

The agent renders the `table-direct` line for every VPC that carries a
dynamic routing spec, a `vrfId`, an external port in
`status.externalPorts` and no VRF device. A table that is empty on a chassis advertises nothing and
produces no error.

## Stale tables

ovn-controller writes the routes of a routed VPC into the kernel table
`vrfId` and does not clear the old table when the id changes, so a
renumbered VPC leaves its routes behind. FRR keeps one BGP route per
prefix across all `table-direct` tables, and the stale copy can win
with the next hop of whatever VPC owns the old id now.

The agent therefore purges, on every reconcile, IPv4 routes of the OVN
routing protocol (84) from tables inside the table-direct range that
no routed VPC owns and that the BgpConf does not name in
`redistributeTables`; the kernel's reserved tables 253-255 are never
touched. After a purge the agent re-asserts the same prefix in the
table of its owner, because zebra drops the shared BGP route when
either copy is withdrawn.

## Metrics

The agent serves Prometheus metrics on its `--pprof-port`, `10668` by
default. The chart exposes that port as `metrics` on the headless
Service `fabric-frr`, so a Prometheus that discovers endpoints by
Service name scrapes every agent. The agent refreshes the gauges on
every reconcile, on the reassert ticker and on each object event.

| Metric | Labels | Meaning |
| --- | --- | --- |
| `fabric_frr_bgp_peer_up` | `peer`, `node` | `1` when the BGP session to the peer is `Established`, `0` otherwise. One series per neighbour of the BgpConf, a peer that FRR does not report is `0`. |
| `fabric_frr_bgp_peer_prefixes_advertised` | `peer`, `node` | Number of prefixes sent to the peer, `pfxSnt` of `show bgp summary json`. |
| `fabric_frr_vpc_advertised_prefixes` | `vpc`, `node` | Number of prefixes in the BGP table of the chassis whose next hop is the external gateway LRP of the VPC, counted from `show bgp ipv4 unicast json`. The route-map `KUBE-OVN-NH-<vpc>` sets that next hop, so this is what the VPC contributes to BGP before the outbound filter. |
| `fabric_frr_vpc_table_routes` | `vpc`, `table`, `node` | Number of IPv4 routes in the kernel table `vrfId` of the VPC, read over netlink. |

`node` is the name of the node the agent runs on.

The agent container has no `vtysh` and no FRR socket. The reload loop
in the FRR container runs `vtysh -c 'show bgp summary json'` and
`vtysh -c 'show bgp ipv4 unicast json'` every five seconds while the
`bgpd` socket exists, and writes the output to
`.fabric-frr-bgp-summary.json` and `.fabric-frr-bgp-routes.json` in the
shared `/etc/frr`. The agent reads those files on reconcile and ignores
a file older than thirty seconds, so a stopped FRR container reports
every peer as down within that window. Without a `router bgp` block in
the rendered configuration the agent reads no snapshot.
