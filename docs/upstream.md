# Kube-OVN as a source of fixes

fabric does not merge from Kube-OVN. The code is too different, and the
API will differ more. Kube-OVN is read as a source of bug fixes.

| | |
|---|---|
| Imported commit | `507af9be` (master of 2026-08-17, before the tag v1.17.0) |
| Last version reviewed | v1.17.5 (2026-12-19) |

## Review a new release

1. List the commits between the last reviewed version and the new tag.
   Leave out documentation, CI, dependency updates and features that fabric
   does not have.
2. Read each remaining commit for the problem that it solves. Look for the
   same problem in the code of fabric. Do not apply the diff.
3. Write the fix for fabric, with a test that fails without it. Name the
   upstream commit in the commit message.
4. If a fix changes what happens to existing objects, say so in the pull
   request.
5. Update the version above and the list below.

OVN and OVS are followed directly, not through Kube-OVN. Compare
`dist/images/patches` with the patches in the upstream `Dockerfile.base` on
each review.

## Known and not ported

| Upstream commit | Problem | Why not |
|---|---|---|
| `7aaf9004` | A member that lost its database and joined again leaves its old server ID in the cluster. The ID counts towards the quorum until it is kicked by hand. | A wrong automatic removal can cost the quorum. The manual procedure is in [ovn-central-raft.md](ovn-central-raft.md). |
| `6429a05c`, `47c262c0` | Two workers can create the same switch, router or load balancer twice. | Not seen in fabric. |
| `2fb725d8` | Deleting a duplicate cluster policy frees the priority of the one in use. | Low impact. |
| `96306858`, `67d51d80` | Clean-up and refresh of AdminNetworkPolicy. | Off by default. |
| `fac394e1` | An OvnEip can stay not ready after a restart between two status updates. | Low impact. |
| `0ff6a05f`, `00fd89ec` | Missing validation in the CRDs. | The API changes anyway. |
| `6c1902b9`, `90f32fa4` | IPv6 addresses in gateway node lists and in hosted control planes. | Part of the IPv6 work. |
| `e8179f7e` | The controller exits after a database outage of about 75 seconds during a TLS rotation. | It starts again by itself. |
| `cd906bbc` (in part) | A named port of a policy has one number for all selected Pods. An egress rule to another namespace looks the name up in the namespace of the policy. | Needs a port set for each Pod. |
| `2b3e29f6` (in part) | Two ClusterNetworkPolicies cannot have the same priority: the second one is refused with an error. | Low impact. |
| `1300baa5` | The OVS Pod has the capability `SYS_ADMIN` without need. | To do with the OVS upgrade. |
| `03cd4b20`, `01ede3f5`, `53baa757` | Small problems with a standalone OVN database. | Low impact. |
| `42474850`, `84f9f7e9` | fabric as a secondary CNI. | Off by default. |
| `20d47d40`, `6c2c7c31`, `70780c1f` | Probes through the transparent proxy. | Off by default. |
| `ad10f798` | Gateways and routes of OVN interconnection. | Not in use. |
