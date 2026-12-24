# FEP-0001: LoadBalancer Services

- Status: accepted
- Replaces: the lb-svc pod path (`--enable-lb-svc`)

## Summary

fabric implements Kubernetes `Service type=LoadBalancer` natively:
IPs come from ExternalNetworks, OVN balances on the VPC router, and the
VIP is announced by OVN ARP/GARP or by BGP through the FRR agent. No
per-service workloads. The `vpc-nat-gateway` image retires at the end
of the rollout.

## Goals

- A LoadBalancer Service gets an external IP from an ExternalNetwork, reachable
  from outside the cluster, balanced across endpoints, with
  `status.loadBalancer.ingress` set.
- Client source IP preserved by default.
- Works in the default VPC and in custom VPCs.
- Coexists with MetalLB or a cloud controller through
  `loadBalancerClass`.

## Non-goals

- `externalTrafficPolicy: Local` semantics before the OVN 26.03
  rebase.
- VIPs on networks that are not OVN provider networks.
- L7.

## API

### ExternalNetwork (cluster-scoped, `network.cloudyfolks.io/v1`)

```yaml
apiVersion: network.cloudyfolks.io/v1
kind: ExternalNetwork
metadata:
  name: public
spec:
  providerNetworkRef:
    name: vlan
  vlanId: 100
  cidrs: [203.0.113.0/24]
  gateways: [203.0.113.1]
  announce: L2 | BGP
  serviceSelector: {}          # optional labelSelector
  default: true
  allowedNamespaces:
    from: All
```

Networks with purpose `Addresses` serve Services. A network with purpose
`SharedServices` serves only a Service that names it or already has an
address in it; its selector and `default` do not count. Networks with
purpose `Transit` serve none. Addresses come
from the IPAM of the Subnet record of the network (`status.ovnName`), so
fabric keeps one IPAM.

A Service takes its network in this order: the one that the annotation
names, the one that holds its current address, one whose
`serviceSelector` matches (a default one first, then the oldest), the
default one without a selector. The network must permit the namespace.

A Service keeps the address of its status. It takes another one only when
`ips` or `address-pool` asks for it, and only after the new one is free and
claimed. Otherwise the old address stays and a condition says why.

### Service contract

| Field / annotation | Semantics |
|---|---|
| `spec.loadBalancerClass` | fabric claims `fabric.cloudyfolks.io/loadbalancer`, or unset when the controller runs with `--default-load-balancer-class` |
| `lb.fabric.cloudyfolks.io/address-pool` | ExternalNetwork name; unset selects as above |
| `lb.fabric.cloudyfolks.io/ips` | requested IP(s), comma-separated for dual-stack |
| `lb.fabric.cloudyfolks.io/allow-shared-ip` | sharing key; same key may share a VIP when ports do not overlap |
| `spec.sessionAffinity: ClientIP` | OVN `affinity_timeout` |
| `status.loadBalancer.ingress` | the durable claim of the address; IPAM takes it again after a restart |

The Service's VPC is the namespace's VPC. The VPC router must be on the
ExternalNetwork (l2) or redistribute `lb` (bgp); the controller reports a condition
when it is not and does not patch the Vpc itself.

## Datapath

1. Claim an address in the Subnet record of the ExternalNetwork under
   the key `Service/<namespace>/<name>`. Services that share an address
   have one claim.
2. Attach the VPC's shared LBs to the VPC router (the RouterLBRule
   attach path).
3. Write `vip:port -> endpoints` rows, `ip_port_mappings`, and OVN
   health checks through the endpoint-slice path. Reject port
   conflicts with other claimed Services.
4. ARP: the localnet LRP's default `neighbor_responder=reachable`
   answers on the gateway chassis. The controller sets
   `nat-addresses="router"` on the provider switch's router port so
   NAT and LB VIPs are announced by GARP on gateway failover.

## Announcement modes

- `announce: L2`: OVN ARP responder + GARP. Zero extra components.
  Requires L2 adjacency; failover is gateway-chassis failover.
- `announce: BGP`: OVN writes the VIP host route into the VPC VRF and
  the FRR agent redistributes it with the LRP as next hop. Gated by
  `redistribute: lb` on the VPC. ECMP-capable; no L2 requirement.

## Conformance behavior

| Contract point | v1 behavior |
|---|---|
| Client source IP | always preserved (DNAT-only router LB) |
| `externalTrafficPolicy: Local` | accepted, behaves as Cluster, condition + Event state it; real Local with OVN 26.03 `options:distributed` |
| Dual-stack | follows the families of the ExternalNetwork |
| Zero endpoints | `reject=true`: RST / ICMP unreachable |
| Health checks | OVN Service_Monitor; TCP/UDP; OVN-port backends only |

## Known limits

- Traffic centralizes on the VPC's gateway chassis until the OVN
  26.03 rebase.
- OVN LB group selection does not offload on ConnectX-class NICs.
- SCTP is balanced without health checks.

## Rollout

1. Ships behind `--enable-ovn-lb-svc`; the pod path is deprecated.
2. Next release: default on.
3. Following release: the pod path, `lb-svc.sh`, the
   `vpc-nat-gateway` image, and the `ovn-vpc-nat-config` ConfigMap
   are removed.

## Alternatives considered

- Keep the lb-svc pod: per-service privileged appliance; contradicts
  the product definition.
- Require MetalLB: mandatory second controller; cannot serve VIPs on
  OVN provider VLANs nodes are not attached to. Stays supported
  alongside fabric via `loadBalancerClass`.
- Switch-attached LB: OVN never answers ARP for a VIP on a bare
  logical switch.
