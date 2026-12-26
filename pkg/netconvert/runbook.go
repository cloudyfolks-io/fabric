package netconvert

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// RunbookFile holds the order of the move.
const RunbookFile = "runbook.md"

const steps = `
## Order

1. Back up etcd and the OVN northbound database. Use the data of the destination
   fabric-network-config ConfigMap with the plan command's -config option.
   Generate a new plan if either the configuration or the export changed.
2. Stop the old fabric-controller: scale its Deployment to 0. Nothing moves the network
   from here on. Running workloads keep their connections.
3. Upgrade the CRDs. Keep the CRDs of the old kinds and their objects: check that the
   installer does not remove a CRD that left its chart.
4. Set ` + "`dry-run: \"true\"`" + ` in the ConfigMap kube-system/fabric-network-config.
5. Apply this plan: ` + "`netconvert apply -plan DIR -dry-run`" + `, then without -dry-run. Use a
   kubeconfig of the group system:masters: the objects carry the names of their records,
   which nobody else may set.
6. Start the new fabric-controller. Dry run holds the public API writers. The underlying
   VPC controller still reconciles OVN. Review the public API logs for any proposed
   deletion or replacement of a row, route or record. The controller
   announces LoadBalancer rows that it would add, as expected: the old rows are shared
   and a public LoadBalancer has its own. Review any planned policy changes.
   The dry run names the changed fields. Inspect the rows once writes begin.
7. Remove dry-run from the ConfigMap. Check that pods keep their addresses, that
   floating IPs answer, that pods leave with their public address and that balancers
   answer. On a hub, verify the priority 31400 drops between peering ports.
   Compare each direction with the two peers' return routes. An unlisted
   source must not cross the hub. These drops must leave ordinary traffic
   to the hub and its uplink alone.
8. Delete the headless Services of the old load balancer rules, when they are still there.
   Check the balancers again.
9. Update the daemons on the nodes.
10. Only when all is well. Cleanup also removes the Vips that are named like their Subnet:
    first check that each such Subnet record with health checks has the annotation
    ` + "`fabric.cloudyfolks.io/health_check_source`" + `. ` + "`netconvert cleanup`" + ` lists what it removes,
    ` + "`netconvert cleanup -confirm`" + ` removes the finalizers and the CRDs of the old kinds.

## Rollback

Until step 10, scale the new fabric-controller to 0. Check the hub routes and
priority 31400 policies against the pre-move backup before starting the old
controller. Restore changed routes and their protections together with traffic
stopped. Never remove the drops while transit routes remain. The old controller reads the old
objects, which this conversion does not change, and the records. The new controller adds
its labels to the records it takes over. The SecurityGroup records keep their rules, so the
old controller has the rules of the day of the move: a rule changed since then is lost. It
rewrites the ACLs of a group at the next change of its record. Rows that the new controller
added stay:
remove the LoadBalancer rows whose name starts with ` + "`netapi/`" + ` when their balancer
misbehaves. After step 10 there is no way back but the backups.
`

// Runbook is the order of the move with what this plan leaves to a person.
func Runbook(r Report) string {
	var b strings.Builder
	b.WriteString("# Move to the public network API\n\nThis plan makes:\n\n")
	for _, kind := range slices.Sorted(maps.Keys(r.Converted)) {
		fmt.Fprintf(&b, "- %s: %d\n", kind, r.Converted[kind])
	}
	section := func(title string, findings []Finding) {
		if len(findings) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		for _, f := range findings {
			fmt.Fprintf(&b, "- %s: %s\n", f.Object, f.Reason)
		}
	}
	section("Blocked: Apply refuses the plan", r.Blocked)
	section("Skipped: read before the move", r.Skipped)
	b.WriteString(steps)
	return b.String()
}
