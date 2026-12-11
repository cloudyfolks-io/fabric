package ovs

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"

	"github.com/ovn-kubernetes/libovsdb/model"
	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/klog/v2"
	"k8s.io/utils/keymutex"

	ovsclient "github.com/cloudyfolks-io/fabric/pkg/ovsdb/client"
	"github.com/cloudyfolks-io/fabric/pkg/ovsdb/ovnnb"
)

const (
	// LoadBalancerVipOwnerKeyPrefix prefixes the Load_Balancer external_ids
	// keys that record who uses a frontend on that row. One key exists per
	// (row, frontend, owner); the row itself fixes the VPC, protocol and
	// affinity. The key is "<prefix><vip>/<namespace>/<name>" and the value is
	// "<uid>|<flags>|<backends>".
	LoadBalancerVipOwnerKeyPrefix = "fabric.cloudyfolks.io/vip-owner/"

	// LoadBalancerHealthCheckManagedKey marks a Load_Balancer_Health_Check
	// that was created, or claimed by a live owner, through
	// LoadBalancerClaimVip. Its value is the UUID of the Load_Balancer row.
	// Checks without it are never deleted by the ownership code.
	LoadBalancerHealthCheckManagedKey = "fabric.cloudyfolks.io/vip-owner-managed"

	vipOwnerFlagHealthCheck = "h"
	vipOwnerFlagMappings    = "m"
)

// Claims and releases read the row and then write it, so they are serialized
// per load balancer name.
var lbVipOwnerLocks = keymutex.NewHashed(0)

// LoadBalancerVipOwner is one recorded user of a frontend on one LB row.
type LoadBalancerVipOwner struct {
	// Owner is the namespace/name of the Service.
	Owner string
	UID   string
	// Backends are the backends this owner contributes to the frontend.
	Backends []string
	// HealthCheck is set while this owner wants the frontend checked.
	HealthCheck bool
	// Mappings is set while this owner wrote ip_port_mappings for its backends.
	Mappings bool
}

// LoadBalancerVipClaim is what one owner wants from a frontend.
type LoadBalancerVipClaim struct {
	Owner       string
	UID         string
	Backends    []string
	HealthCheck bool
	// IPPortMappings are written for the owner's backends when not empty.
	IPPortMappings map[string]string
	// HealthCheckExternalIDs are set on a health check created by the claim.
	HealthCheckExternalIDs map[string]string
}

func vipOwnerKey(vip, owner string) string {
	return LoadBalancerVipOwnerKeyPrefix + vip + "/" + owner
}

func encodeVipOwner(owner LoadBalancerVipOwner) string {
	flags := ""
	if owner.HealthCheck {
		flags += vipOwnerFlagHealthCheck
	}
	if owner.Mappings {
		flags += vipOwnerFlagMappings
	}
	return owner.UID + "|" + flags + "|" + strings.Join(owner.Backends, ",")
}

func decodeVipOwner(key, value string) (vip string, owner LoadBalancerVipOwner, ok bool) {
	rest, found := strings.CutPrefix(key, LoadBalancerVipOwnerKeyPrefix)
	if !found {
		return "", owner, false
	}
	vip, name, found := strings.Cut(rest, "/")
	parts := strings.SplitN(value, "|", 3)
	if !found || vip == "" || name == "" || len(parts) != 3 || parts[0] == "" {
		return "", owner, false
	}
	owner = LoadBalancerVipOwner{
		Owner:       name,
		UID:         parts[0],
		HealthCheck: strings.Contains(parts[1], vipOwnerFlagHealthCheck),
		Mappings:    strings.Contains(parts[1], vipOwnerFlagMappings),
	}
	if parts[2] != "" {
		owner.Backends = strings.Split(parts[2], ",")
	}
	return vip, owner, true
}

// LoadBalancerVipOwners returns the recorded owners of every frontend on the
// row. Frontends without a record are absent: nothing is known about them.
func LoadBalancerVipOwners(lb *ovnnb.LoadBalancer) map[string][]LoadBalancerVipOwner {
	owners := make(map[string][]LoadBalancerVipOwner)
	if lb == nil {
		return owners
	}
	for key, value := range lb.ExternalIDs {
		if vip, owner, ok := decodeVipOwner(key, value); ok {
			owners[vip] = append(owners[vip], owner)
		}
	}
	for vip := range owners {
		slices.SortFunc(owners[vip], func(a, b LoadBalancerVipOwner) int { return strings.Compare(a.Owner, b.Owner) })
	}
	return owners
}

func backendIP(backend string) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(backend))
	if err != nil {
		return ""
	}
	return host
}

func mergedBackends(owners []LoadBalancerVipOwner) []string {
	var merged []string
	for _, owner := range owners {
		merged = append(merged, owner.Backends...)
	}
	slices.Sort(merged)
	return slices.Compact(merged)
}

// vipOwnerUpdate collects the changes of one claim or release so that they
// are sent as one transaction against the exact row that was read.
type vipOwnerUpdate struct {
	lb             *ovnnb.LoadBalancer
	deleteVips     map[string]string
	insertVips     map[string]string
	deleteIDs      map[string]string
	insertIDs      map[string]string
	deleteMappings map[string]string
	insertMappings map[string]string
	deleteChecks   []string
	insertChecks   []string
	extra          []ovsdb.Operation
}

func newVipOwnerUpdate(lb *ovnnb.LoadBalancer) *vipOwnerUpdate {
	return &vipOwnerUpdate{
		lb:         lb,
		deleteVips: map[string]string{}, insertVips: map[string]string{},
		deleteIDs: map[string]string{}, insertIDs: map[string]string{},
		deleteMappings: map[string]string{}, insertMappings: map[string]string{},
	}
}

func setMapEntry(current, deletes, inserts map[string]string, key, value string) {
	if old, found := current[key]; found {
		if old == value {
			return
		}
		deletes[key] = old
	}
	inserts[key] = value
}

func (u *vipOwnerUpdate) setBackends(vip string, backends []string) {
	if len(backends) == 0 {
		if old, found := u.lb.Vips[vip]; found {
			u.deleteVips[vip] = old
		}
		key := localExternalVIPKeyPrefix + vip
		if old, found := u.lb.ExternalIDs[key]; found {
			u.deleteIDs[key] = old
		}
		return
	}
	setMapEntry(u.lb.Vips, u.deleteVips, u.insertVips, vip, strings.Join(backends, ","))
}

func mappedBackends(owners []LoadBalancerVipOwner) []string {
	var mapped []string
	for _, owner := range owners {
		if owner.Mappings {
			mapped = append(mapped, owner.Backends...)
		}
	}
	return mapped
}

// dropUnusedMappings removes the mappings of the given backends unless
// another frontend on the row uses the IP, or a user of this frontend still
// has a mapping for it after this update (remaining).
func (u *vipOwnerUpdate) dropUnusedMappings(vip string, backends, remaining []string) {
	used := make(map[string]struct{})
	for other, value := range u.lb.Vips {
		if other == vip {
			continue
		}
		for backend := range strings.SplitSeq(value, ",") {
			used[backendIP(backend)] = struct{}{}
		}
	}
	for _, backend := range remaining {
		used[backendIP(backend)] = struct{}{}
	}
	for _, backend := range backends {
		ip := backendIP(backend)
		if _, found := used[ip]; found || ip == "" {
			continue
		}
		for key, value := range u.lb.IPPortMappings {
			if strings.Trim(key, "[]") == ip {
				u.deleteMappings[key] = value
			}
		}
	}
}

func (u *vipOwnerUpdate) setMappings(mappings map[string]string) {
	for key, value := range mappings {
		ip := strings.Trim(key, "[]")
		stored := key
		for existing := range u.lb.IPPortMappings {
			if strings.Trim(existing, "[]") == ip {
				stored = existing
				break
			}
		}
		delete(u.deleteMappings, stored)
		if stored != key {
			u.deleteMappings[stored] = u.lb.IPPortMappings[stored]
			u.insertMappings[key] = value
			continue
		}
		setMapEntry(u.lb.IPPortMappings, u.deleteMappings, u.insertMappings, key, value)
	}
	for key := range u.insertMappings {
		if u.deleteMappings[key] == u.insertMappings[key] {
			delete(u.deleteMappings, key)
			delete(u.insertMappings, key)
		}
	}
}

func (c *OVNNbClient) transactVipOwnerUpdate(u *vipOwnerUpdate) error {
	lb := u.lb
	var mutations []model.Mutation
	add := func(field any, mutator ovsdb.Mutator, value any, size int) {
		if size != 0 {
			mutations = append(mutations, model.Mutation{Field: field, Mutator: mutator, Value: value})
		}
	}
	add(&lb.Vips, ovsdb.MutateOperationDelete, u.deleteVips, len(u.deleteVips))
	add(&lb.Vips, ovsdb.MutateOperationInsert, u.insertVips, len(u.insertVips))
	add(&lb.ExternalIDs, ovsdb.MutateOperationDelete, u.deleteIDs, len(u.deleteIDs))
	add(&lb.ExternalIDs, ovsdb.MutateOperationInsert, u.insertIDs, len(u.insertIDs))
	add(&lb.IPPortMappings, ovsdb.MutateOperationDelete, u.deleteMappings, len(u.deleteMappings))
	add(&lb.IPPortMappings, ovsdb.MutateOperationInsert, u.insertMappings, len(u.insertMappings))
	add(&lb.HealthCheck, ovsdb.MutateOperationDelete, u.deleteChecks, len(u.deleteChecks))
	add(&lb.HealthCheck, ovsdb.MutateOperationInsert, u.insertChecks, len(u.insertChecks))

	ops := u.extra
	if len(mutations) != 0 {
		mutate, err := c.ovsDbClient.Where(lb).Mutate(lb, mutations...)
		if err != nil {
			return fmt.Errorf("generate operations for load balancer %s: %w", lb.Name, err)
		}
		// Creations come first so the row can reference them.
		ops = append(slices.Clone(u.extra), mutate...)
	}
	if len(ops) == 0 {
		return nil
	}
	return c.Transact("lb-vip-owner", ops)
}

// vipHealthChecks returns the health checks of the frontend that the row
// references, the one managed for this row first. Fabric v1.2.7 could attach
// two checks of one frontend to a row, which GetLoadBalancerHealthCheck
// refuses: every claim and release of that frontend would fail.
func (c *OVNNbClient) vipHealthChecks(lb *ovnnb.LoadBalancer, vip string) ([]ovnnb.LoadBalancerHealthCheck, error) {
	if len(lb.HealthCheck) == 0 {
		return nil, nil
	}
	checks, err := c.ListLoadBalancerHealthChecks(func(check *ovnnb.LoadBalancerHealthCheck) bool {
		return check.Vip == vip && slices.Contains(lb.HealthCheck, check.UUID)
	})
	if err != nil {
		return nil, fmt.Errorf("list the health checks of %s on load balancer %s: %w", vip, lb.Name, err)
	}
	sortHealthChecks(lb, checks)
	return checks, nil
}

// sortHealthChecks puts the check managed for the row first, then orders by
// UUID, so that every caller keeps the same check of a frontend.
func sortHealthChecks(lb *ovnnb.LoadBalancer, checks []ovnnb.LoadBalancerHealthCheck) {
	isManaged := func(check ovnnb.LoadBalancerHealthCheck) bool {
		return check.ExternalIDs[LoadBalancerHealthCheckManagedKey] == lb.UUID
	}
	slices.SortFunc(checks, func(a, b ovnnb.LoadBalancerHealthCheck) int {
		if isManaged(a) != isManaged(b) {
			if isManaged(a) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.UUID, b.UUID)
	})
}

// LoadBalancerDetachDuplicateHealthChecks keeps one health check per frontend
// on the row and detaches the others. Fabric v1.2.7 could attach two checks of
// one frontend to a row; OVN needs only one, and v1.2.7 itself exits in its
// startup garbage collection when it has to delete such a frontend, so the
// state must not survive a run of this version that might be rolled back.
// The check managed for the row is kept when there is one. It reports the
// number of detached checks.
func (c *OVNNbClient) LoadBalancerDetachDuplicateHealthChecks(lbName string) (int, error) {
	lbVipOwnerLocks.LockKey(lbName)
	defer func() { _ = lbVipOwnerLocks.UnlockKey(lbName) }()

	lb, err := c.GetLoadBalancer(lbName, true)
	if err != nil || lb == nil || len(lb.HealthCheck) < 2 {
		return 0, err
	}
	checks, err := c.ListLoadBalancerHealthChecks(func(check *ovnnb.LoadBalancerHealthCheck) bool {
		return slices.Contains(lb.HealthCheck, check.UUID)
	})
	if err != nil {
		return 0, fmt.Errorf("list the health checks of load balancer %s: %w", lbName, err)
	}
	byVip := make(map[string][]ovnnb.LoadBalancerHealthCheck)
	for _, check := range checks {
		byVip[check.Vip] = append(byVip[check.Vip], check)
	}
	u := newVipOwnerUpdate(lb)
	for vip, group := range byVip {
		if len(group) < 2 {
			continue
		}
		sortHealthChecks(lb, group)
		for _, duplicate := range group[1:] {
			klog.Infof("detaching duplicate health check %s of %s from load balancer %s", duplicate.UUID, vip, lbName)
			u.deleteChecks = append(u.deleteChecks, duplicate.UUID)
		}
	}
	if err = c.transactVipOwnerUpdate(u); err != nil {
		return 0, fmt.Errorf("detach duplicate health checks from load balancer %s: %w", lbName, err)
	}
	return len(u.deleteChecks), nil
}

// checkManagedElsewhere reports whether the check is managed for another
// Load_Balancer row that still references it. Such a check is not taken over:
// the marker would move back and forth between the rows.
func (c *OVNNbClient) checkManagedElsewhere(lb *ovnnb.LoadBalancer, check *ovnnb.LoadBalancerHealthCheck) (bool, error) {
	marker, found := check.ExternalIDs[LoadBalancerHealthCheckManagedKey]
	if !found || marker == lb.UUID {
		return false, nil
	}
	rows, err := c.ListLoadBalancers(func(other *ovnnb.LoadBalancer) bool {
		return other.UUID == marker && slices.Contains(other.HealthCheck, check.UUID)
	})
	if err != nil {
		return false, fmt.Errorf("list the load balancer that manages health check %s: %w", check.UUID, err)
	}
	return len(rows) != 0, nil
}

// reconcileVipHealthCheck makes the health check of the frontend follow what
// its recorded owners want. claimed is set when the caller itself wants the
// check: only then is a check created, or an existing one taken over that is
// unmarked or whose marker names a row that no longer references it.
func (c *OVNNbClient) reconcileVipHealthCheck(u *vipOwnerUpdate, vip string, wanted, claimed bool, externals map[string]string) error {
	lb := u.lb
	checks, err := c.vipHealthChecks(lb, vip)
	if err != nil {
		return err
	}
	var check *ovnnb.LoadBalancerHealthCheck
	if len(checks) != 0 {
		check = &checks[0]
	}
	managed := check != nil && check.ExternalIDs[LoadBalancerHealthCheckManagedKey] == lb.UUID
	if wanted && claimed && len(checks) > 1 {
		// A live owner wants one check for exactly this frontend on exactly
		// this row, so further checks of the frontend on the row are
		// duplicates: detach them. The table is not a root table, so a check
		// that no other row references goes with its last reference.
		for _, duplicate := range checks[1:] {
			klog.Infof("detaching duplicate health check %s of %s from load balancer %s", duplicate.UUID, vip, lb.Name)
			u.deleteChecks = append(u.deleteChecks, duplicate.UUID)
		}
	}

	switch {
	case wanted && check == nil && !claimed:
		// The user that wants the check creates it with its own settings.
		klog.V(3).Infof("health check of %s on load balancer %s is missing; its user will create it", vip, lb.Name)
	case wanted && check == nil:
		ids := maps.Clone(externals)
		if ids == nil {
			ids = map[string]string{}
		}
		ids[LoadBalancerHealthCheckManagedKey] = lb.UUID
		created := &ovnnb.LoadBalancerHealthCheck{
			UUID:        ovsclient.NamedUUID(),
			ExternalIDs: ids,
			Options: map[string]string{
				"timeout":       "20",
				"interval":      "5",
				"success_count": "3",
				"failure_count": "3",
			},
			Vip: vip,
		}
		ops, err := c.Create(created)
		if err != nil {
			return fmt.Errorf("generate operations for creating the health check of %s on %s: %w", vip, lb.Name, err)
		}
		u.extra = append(u.extra, ops...)
		u.insertChecks = append(u.insertChecks, created.UUID)
	case wanted && !managed && claimed:
		elsewhere, err := c.checkManagedElsewhere(lb, check)
		if err != nil {
			return err
		}
		if elsewhere {
			klog.V(3).Infof("health check %s of %s on load balancer %s is managed for another load balancer", check.UUID, vip, lb.Name)
			break
		}
		// A live owner asks for exactly this check on exactly this row.
		klog.Infof("health check %s of %s on load balancer %s is now owner-managed", check.UUID, vip, lb.Name)
		var mutations []model.Mutation
		if stale, found := check.ExternalIDs[LoadBalancerHealthCheckManagedKey]; found {
			mutations = append(mutations, model.Mutation{
				Field:   &check.ExternalIDs,
				Mutator: ovsdb.MutateOperationDelete,
				Value:   map[string]string{LoadBalancerHealthCheckManagedKey: stale},
			})
		}
		mutations = append(mutations, model.Mutation{
			Field:   &check.ExternalIDs,
			Mutator: ovsdb.MutateOperationInsert,
			Value:   map[string]string{LoadBalancerHealthCheckManagedKey: lb.UUID},
		})
		ops, err := c.ovsDbClient.Where(check).Mutate(check, mutations...)
		if err != nil {
			return fmt.Errorf("generate operations for claiming the health check of %s on %s: %w", vip, lb.Name, err)
		}
		u.extra = append(u.extra, ops...)
	case !wanted && managed:
		// Detach the check instead of deleting it: the table is not a root
		// table, so the check goes with its last reference, and a delete would
		// fail the whole transaction while another row still references it.
		u.deleteChecks = append(u.deleteChecks, check.UUID)
	case !wanted && check != nil:
		klog.V(3).Infof("leaving unowned health check %s of %s on load balancer %s", check.UUID, vip, lb.Name)
	}
	return nil
}

// LoadBalancerClaimVip records the owner as a user of the frontend on this
// row and programs the frontend with the backends of all its recorded users.
// A frontend that carries no record yet is taken over with the claimant's
// backends. The health check exists while any recorded user wants it.
func (c *OVNNbClient) LoadBalancerClaimVip(lbName, vip string, claim LoadBalancerVipClaim) error {
	if claim.Owner == "" || claim.UID == "" {
		return errors.New("a load balancer frontend claim needs an owner and its UID")
	}
	if strings.ContainsAny(claim.UID, "|") || vip == "" || strings.Contains(vip, "/") {
		return fmt.Errorf("invalid load balancer frontend claim for %q by %q", vip, claim.Owner)
	}
	if len(claim.Backends) == 0 {
		return fmt.Errorf("claim on %s by %s has no backends; release it instead", vip, claim.Owner)
	}

	lbVipOwnerLocks.LockKey(lbName)
	defer func() { _ = lbVipOwnerLocks.UnlockKey(lbName) }()

	lb, err := c.GetLoadBalancer(lbName, false)
	if err != nil {
		return err
	}

	backends := slices.Clone(claim.Backends)
	slices.Sort(backends)
	backends = slices.Compact(backends)
	// Only the owner's own backends get a mapping, so that a later release can
	// tell which mappings it may remove.
	mappings := make(map[string]string, len(claim.IPPortMappings))
	for key, value := range claim.IPPortMappings {
		if slices.ContainsFunc(backends, func(backend string) bool { return backendIP(backend) == strings.Trim(key, "[]") }) {
			mappings[key] = value
		}
	}
	mine := LoadBalancerVipOwner{
		Owner: claim.Owner, UID: claim.UID, Backends: backends,
		HealthCheck: claim.HealthCheck, Mappings: len(mappings) != 0,
	}
	users := []LoadBalancerVipOwner{mine}
	var previous *LoadBalancerVipOwner
	wanted := mine.HealthCheck
	for _, owner := range LoadBalancerVipOwners(lb)[vip] {
		if owner.Owner == claim.Owner {
			previous = &owner
			continue
		}
		users = append(users, owner)
		wanted = wanted || owner.HealthCheck
	}
	merged := mergedBackends(users)

	u := newVipOwnerUpdate(lb)
	u.setBackends(vip, merged)
	setMapEntry(lb.ExternalIDs, u.deleteIDs, u.insertIDs, vipOwnerKey(vip, claim.Owner), encodeVipOwner(mine))
	if previous != nil && previous.Mappings {
		u.dropUnusedMappings(vip, previous.Backends, mappedBackends(users))
	}
	u.setMappings(mappings)
	if err = c.reconcileVipHealthCheck(u, vip, wanted, claim.HealthCheck, claim.HealthCheckExternalIDs); err != nil {
		return err
	}
	if err = c.transactVipOwnerUpdate(u); err != nil {
		return fmt.Errorf("claim frontend %s on load balancer %s for %s: %w", vip, lbName, claim.Owner, err)
	}
	return nil
}

// LoadBalancerReleaseVip withdraws the owner from the frontend on this row.
// It only acts on a record written for this owner and UID: the frontend, its
// owner-managed health check and the owner's mappings go away with the last
// recorded user, and stay for the remaining ones otherwise. A frontend without
// a matching record is left untouched. It reports whether a record was removed.
func (c *OVNNbClient) LoadBalancerReleaseVip(lbName, vip, owner, uid string) (bool, error) {
	if owner == "" || uid == "" {
		return false, nil
	}

	lbVipOwnerLocks.LockKey(lbName)
	defer func() { _ = lbVipOwnerLocks.UnlockKey(lbName) }()

	lb, err := c.GetLoadBalancer(lbName, true)
	if err != nil || lb == nil {
		return false, err
	}

	var (
		mine      *LoadBalancerVipOwner
		remaining []LoadBalancerVipOwner
		wanted    bool
	)
	for _, recorded := range LoadBalancerVipOwners(lb)[vip] {
		if recorded.Owner == owner {
			mine = &recorded
			continue
		}
		remaining = append(remaining, recorded)
		wanted = wanted || recorded.HealthCheck
	}
	if mine == nil || mine.UID != uid {
		return false, nil
	}
	merged := mergedBackends(remaining)

	u := newVipOwnerUpdate(lb)
	key := vipOwnerKey(vip, owner)
	u.deleteIDs[key] = lb.ExternalIDs[key]
	u.setBackends(vip, merged)
	if mine.Mappings {
		u.dropUnusedMappings(vip, mine.Backends, mappedBackends(remaining))
	}
	if err = c.reconcileVipHealthCheck(u, vip, wanted, false, nil); err != nil {
		return false, err
	}
	if err = c.transactVipOwnerUpdate(u); err != nil {
		return false, fmt.Errorf("release frontend %s on load balancer %s for %s: %w", vip, lbName, owner, err)
	}
	return true, nil
}
