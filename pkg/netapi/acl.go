package netapi

// ACL priorities of the public API, and of the engine where they share a switch or a port
// group. A higher number wins. Rules of tenants stay between ACLPrioritySecurityGroupRuleFirst
// and ACLPrioritySecurityGroupRuleLast; everything above is for the platform.
const (
	// ACLPrioritySharedServicesDrop closes a shared services network between its members.
	ACLPrioritySharedServicesDrop = 2000
	// ACLPrioritySecurityGroupDrop drops what no rule of a group allows.
	ACLPrioritySecurityGroupDrop = 2003
	// ACLPrioritySecurityGroupRuleFirst to ACLPrioritySecurityGroupRuleLast hold the rules of
	// SecurityGroups, see SecurityGroupRulePriority.
	ACLPrioritySecurityGroupRuleFirst = 2100
	ACLPrioritySecurityGroupRuleLast  = 4099
	// ACLPrioritySecurityGroupBase keeps ARP, ND and DHCP of a port with a group.
	ACLPrioritySecurityGroupBase = 18484
	// ACLPriorityIsolationDrop, Allow and Base make a Subnet isolated.
	ACLPriorityIsolationDrop  = 20000
	ACLPriorityIsolationAllow = 20500
	ACLPriorityIsolationBase  = 21000
	// ACLPriorityPlatformAllow is above every rule of a tenant: traffic of the platform
	// gateway from the transit range to a backend port.
	ACLPriorityPlatformAllow = 22000
)

// Priorities of the router policies of the platform gateway on the router of a VPC, above
// the policy of the engine at 31000.
const (
	// RouterPolicyPriorityGatewayReply lets replies to the transit range pass every reroute.
	RouterPolicyPriorityGatewayReply = 31500
	// RouterPolicyPriorityGatewayForged drops a transit source from a port that is not the
	// transit port.
	RouterPolicyPriorityGatewayForged = 31600
)

// RouterPolicyPriorityPeeringTransit drops, on the router of a Network that others reach
// ranges through, what would come to a peer that did not take the sender.
const RouterPolicyPriorityPeeringTransit = 31400

// SecurityGroupRulePriority is the OVN priority of a rule. A lower rule priority, 1 to
// 1000, is evaluated first, and at equal priority a deny wins.
func SecurityGroupRulePriority(priority int32, deny bool) int {
	p := ACLPrioritySecurityGroupRuleFirst + int(1000-priority)*2
	if deny {
		p++
	}
	return p
}
